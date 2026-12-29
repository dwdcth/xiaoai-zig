//! 内置局域网网页配置与家庭声纹管理后台（HTTP/1.1，零外部依赖）。
//!
//! 浏览器访问 `http://<音箱IP>:8080`：
//!   - 实时监控：6 麦声源方向、抗电视状态、AEC/AGC、推理延迟与丢包、最近说话人/人群识别
//!   - 声纹管理：网页一键触发 3 秒 6 麦波束录音注册（老人/小孩/成年男/成年女 + 专属人设）、
//!               2 秒现场声纹测试、家庭成员删除与 XVP1 持久化
//!   - 可视化配置：读写并校验 `/data/xiaoai-zig/config.ini`，保存后热重载主循环参数
//!   - 可选口令保护（[web] password 非空时校验 X-Auth-Token）

const std = @import("std");
const config_mod = @import("config.zig");
const vp_mod = @import("kws/voiceprint.zig");
const decoder_mod = @import("kws/decoder.zig");
const log = @import("log.zig");

pub const MAX_REQ_BYTES: usize = 16 * 1024;
pub const REC_MAX_SAMPLES: usize = 16000 * 3; // 最长 3 秒 16kHz 录音

pub const LiveMetrics = struct {
    chunks: u64 = 0,
    steps: u64 = 0,
    dsp_ms: u64 = 0,
    enc_ms: u64 = 0,
    dec_ms: u64 = 0,
    overruns: u32 = 0,
    active_dir: u8 = 0,
    tv_mode: bool = false,
    aec_db: f32 = 0,
    agc_gain: f32 = 1.0,
    native_blocked: bool = false,
    last_wake_buf: [64]u8 = @splat(0),
    last_wake_len: usize = 0,
    last_wake_score: f32 = 0,
    last_speaker: vp_mod.MatchResult = .{},
    last_prompt_buf: [512]u8 = @splat(0),
    last_prompt_len: usize = 0,

    // open-xiaoai 客户端连接状态（Round 4：主循环 1s 从 OxRuntime.view 拷贝）
    ox_connected: bool = false,
    ox_recording: bool = false,
    ox_url_buf: [96]u8 = @splat(0),
    ox_url_len: usize = 0,
    ox_backoff_ms: u32 = 0,
    ox_reconnects: u64 = 0,
    ox_record_frames: u64 = 0,
    ox_play_frames: u64 = 0,

    pub fn setWake(self: *LiveMetrics, phrase: []const u8, score: f32) void {
        const n = @min(phrase.len, self.last_wake_buf.len);
        @memcpy(self.last_wake_buf[0..n], phrase[0..n]);
        self.last_wake_len = n;
        self.last_wake_score = score;
    }

    pub fn setSpeaker(self: *LiveMetrics, m: vp_mod.MatchResult, prompt: []const u8) void {
        self.last_speaker = m;
        const n = @min(prompt.len, self.last_prompt_buf.len);
        @memcpy(self.last_prompt_buf[0..n], prompt[0..n]);
        self.last_prompt_len = n;
    }
};

/// 主音频循环与 HTTP 后台线程共享状态（全部静态缓冲，热路径零堆分配）。
pub const SharedState = struct {
    mu: std.Io.Mutex = .init,
    version: []const u8 = "0.7.0",
    config_path_buf: [256]u8 = undefined,
    config_path_len: usize = 0,
    vp_path_buf: [256]u8 = undefined,
    vp_path_len: usize = 0,

    ini_buf: [config_mod.MAX_INI_BYTES]u8 = undefined,
    ini_len: usize = 0,
    password_buf: [64]u8 = undefined,
    password_len: usize = 0,
    vp_threshold: f32 = 0.72,
    vp_enabled: bool = true,
    vp_auto_prompt: bool = true,

    metrics: LiveMetrics = .{},
    vp_bank: vp_mod.VoiceprintBank = undefined,

    // 音频主循环热重载 / 快捷动作标志
    config_dirty: std.atomic.Value(bool) = .init(false),
    action_led_test: std.atomic.Value(bool) = .init(false),
    action_restore: std.atomic.Value(bool) = .init(false),

    // 网页触发的 6 麦波束声纹录制缓冲（undefined 避免 96KB 零模板进 .rodata）
    rec_active: std.atomic.Value(bool) = .init(false),
    rec_done: std.atomic.Value(bool) = .init(false),
    rec_target: usize = 0,
    rec_collected: usize = 0,
    rec_pcm: [REC_MAX_SAMPLES]i16 = undefined,

    pub fn init(
        self: *SharedState,
        cfg: *const config_mod.Config,
        cfg_path: []const u8,
        version: []const u8,
    ) void {
        self.mu = .init;
        self.version = version;
        self.metrics = .{};
        self.vp_bank.clear();
        self.config_dirty = .init(false);
        self.action_led_test = .init(false);
        self.action_restore = .init(false);
        self.rec_active = .init(false);
        self.rec_done = .init(false);
        self.rec_target = 0;
        self.rec_collected = 0;
        self.setConfigPath(cfg_path);
        self.setVpPath(cfg.voiceprint_file);
        self.syncFromConfig(cfg);
    }

    pub fn setConfigPath(self: *SharedState, p: []const u8) void {
        const eff = if (p.len > 0) p else "/data/xiaoai-zig/config.ini";
        const n = @min(eff.len, self.config_path_buf.len);
        @memcpy(self.config_path_buf[0..n], eff[0..n]);
        self.config_path_len = n;
    }

    pub fn setVpPath(self: *SharedState, p: []const u8) void {
        const eff = if (p.len > 0) p else "/data/xiaoai-zig/voiceprints.dat";
        const n = @min(eff.len, self.vp_path_buf.len);
        @memcpy(self.vp_path_buf[0..n], eff[0..n]);
        self.vp_path_len = n;
    }

    pub fn syncFromConfig(self: *SharedState, cfg: *const config_mod.Config) void {
        if (cfg.serializeIni(&self.ini_buf)) |s| {
            self.ini_len = s.len;
        } else |_| {}
        const pw_n = @min(cfg.web_password.len, self.password_buf.len);
        @memcpy(self.password_buf[0..pw_n], cfg.web_password[0..pw_n]);
        self.password_len = pw_n;
        self.vp_threshold = cfg.voiceprint_threshold;
        self.vp_enabled = cfg.voiceprint_enabled;
        self.vp_auto_prompt = cfg.voiceprint_auto_prompt;
        self.setVpPath(cfg.voiceprint_file);
    }

    /// 供主音频线程调用：当网页正在录制声纹时，把 6 麦波束输出拷贝进录制缓冲。
    pub fn feedRecordingAudio(self: *SharedState, io: std.Io, pcm_16k: []const i16) void {
        if (!self.rec_active.load(.acquire)) return;
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        if (!self.rec_active.load(.monotonic)) return;
        const remain = self.rec_target -| self.rec_collected;
        const take = @min(remain, pcm_16k.len);
        if (take > 0) {
            @memcpy(self.rec_pcm[self.rec_collected..][0..take], pcm_16k[0..take]);
            self.rec_collected += take;
        }
        if (self.rec_collected >= self.rec_target) {
            self.rec_active.store(false, .release);
            self.rec_done.store(true, .release);
        }
    }
};

// ---------------------------------------------------------------------------
// HTTP/1.1 服务端线程
// ---------------------------------------------------------------------------

pub const Server = struct {
    io: std.Io,
    state: *SharedState,
    port: u16,
    running: std.atomic.Value(bool) = .init(false),
    thread: ?std.Thread = null,

    pub fn start(self: *Server) !void {
        if (self.running.load(.acquire)) return;
        self.running.store(true, .release);
        self.thread = try std.Thread.spawn(.{}, serveLoop, .{self});
    }

    fn serveLoop(self: *Server) void {
        const addr = std.Io.net.IpAddress.parseIp4("0.0.0.0", self.port) catch return;
        var listener = addr.listen(self.io, .{ .reuse_address = true }) catch |err| {
            log.print("[web] listen :{d} failed: {any}\n", .{ self.port, err });
            return;
        };
        defer listener.deinit(self.io);
        log.print("[web] UI ready at http://0.0.0.0:{d}/\n", .{self.port});

        while (self.running.load(.acquire)) {
            var stream = listener.accept(self.io) catch continue;
            handleConnection(self.io, self.state, &stream);
            stream.close(self.io);
        }
    }
};

fn handleConnection(io: std.Io, state: *SharedState, stream: *std.Io.net.Stream) void {
    var rbuf: [4096]u8 = undefined;
    var wbuf: [4096]u8 = undefined;
    var reader = stream.reader(io, &rbuf);
    var writer = stream.writer(io, &wbuf);

    var req_buf: [MAX_REQ_BYTES]u8 = undefined;
    const req_len = readHttpRequest(&reader.interface, &req_buf) orelse return;
    const req = parseRequest(req_buf[0..req_len]) orelse {
        sendResponse(&writer.interface, "400 Bad Request", "text/plain", "bad request");
        return;
    };

    // 静态首页免鉴权（构建期预 gzip 压缩，音箱端零解压开销，省 ~9.3KB .rodata 与 60% Wi-Fi 流量）
    if (std.mem.eql(u8, req.method, "GET") and
        (std.mem.eql(u8, req.path, "/") or std.mem.eql(u8, req.path, "/index.html")))
    {
        sendGzipHtml(&writer.interface);
        return;
    }

    // 鉴权检查（仅当 [web] password 非空时生效）
    if (!checkAuth(io, state, req.auth_token)) {
        sendResponse(&writer.interface, "401 Unauthorized", "application/json; charset=utf-8", "{\"ok\":false,\"error\":\"auth_required\"}");
        return;
    }

    // POST 写接口轻量同源 CSRF 校验（无 Origin 放行；带 Origin 但 host 不一致拒绝 403）
    if (std.mem.eql(u8, req.method, "POST") and !checkSameOrigin(req.origin, req.host)) {
        sendResponse(&writer.interface, "403 Forbidden", "application/json; charset=utf-8", "{\"ok\":false,\"error\":\"csrf_blocked\"}");
        return;
    }

    var resp_buf: [24 * 1024]u8 = undefined;
    if (std.mem.eql(u8, req.method, "GET") and std.mem.eql(u8, req.path, "/api/status")) {
        const body = buildStatusJson(io, state, &resp_buf) catch "{\"ok\":false}";
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else if (std.mem.eql(u8, req.method, "GET") and std.mem.eql(u8, req.path, "/api/config")) {
        const body = buildConfigJson(io, state, &resp_buf) catch "{\"ok\":false}";
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else if (std.mem.eql(u8, req.method, "POST") and std.mem.eql(u8, req.path, "/api/config")) {
        const body = handleSaveConfig(io, state, req.body, &resp_buf);
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else if (std.mem.eql(u8, req.method, "GET") and std.mem.eql(u8, req.path, "/api/voiceprints")) {
        const body = buildVoiceprintsJson(io, state, &resp_buf) catch "{\"ok\":false}";
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else if (std.mem.eql(u8, req.method, "POST") and std.mem.eql(u8, req.path, "/api/voiceprints/enroll")) {
        const body = handleEnrollVoiceprint(io, state, req.body, &resp_buf);
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else if (std.mem.eql(u8, req.method, "POST") and std.mem.eql(u8, req.path, "/api/voiceprints/test")) {
        const body = handleTestVoiceprint(io, state, &resp_buf);
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else if (std.mem.eql(u8, req.method, "POST") and std.mem.eql(u8, req.path, "/api/voiceprints/delete")) {
        const body = handleDeleteVoiceprint(io, state, req.body, &resp_buf);
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else if (std.mem.eql(u8, req.method, "POST") and std.mem.eql(u8, req.path, "/api/action")) {
        const body = handleAction(state, req.body);
        sendResponse(&writer.interface, "200 OK", "application/json; charset=utf-8", body);
    } else {
        sendResponse(&writer.interface, "404 Not Found", "application/json; charset=utf-8", "{\"ok\":false,\"error\":\"not_found\"}");
    }
}

fn sendGzipHtml(w: *std.Io.Writer) void {
    w.print(
        "HTTP/1.1 200 OK\r\n" ++
            "Content-Type: text/html; charset=utf-8\r\n" ++
            "Content-Encoding: gzip\r\n" ++
            "Vary: Accept-Encoding\r\n" ++
            "Content-Length: {d}\r\n" ++
            "Connection: close\r\nCache-Control: no-cache\r\n\r\n",
        .{INDEX_HTML_GZ.len},
    ) catch return;
    w.writeAll(INDEX_HTML_GZ) catch return;
    w.flush() catch {};
}

fn sendResponse(w: *std.Io.Writer, status: []const u8, ctype: []const u8, body: []const u8) void {
    w.print(
        "HTTP/1.1 {s}\r\nContent-Type: {s}\r\nContent-Length: {d}\r\nConnection: close\r\nCache-Control: no-store\r\n\r\n",
        .{ status, ctype, body.len },
    ) catch return;
    w.writeAll(body) catch return;
    w.flush() catch {};
}

fn readHttpRequest(r: *std.Io.Reader, buf: []u8) ?usize {
    var total: usize = 0;
    var header_end: ?usize = null;
    var content_len: usize = 0;

    while (total < buf.len) {
        const chunk = r.peekGreedy(1) catch break;
        if (chunk.len == 0) break;
        const take = @min(chunk.len, buf.len - total);
        @memcpy(buf[total..][0..take], chunk[0..take]);
        r.toss(take);
        total += take;

        if (header_end == null) {
            if (std.mem.indexOf(u8, buf[0..total], "\r\n\r\n")) |idx| {
                header_end = idx + 4;
                content_len = parseContentLength(buf[0..idx]);
            }
        }
        if (header_end) |he| {
            if (total >= he + content_len) return @min(total, he + content_len);
        }
    }
    return if (header_end != null) total else null;
}

fn parseContentLength(headers: []const u8) usize {
    var lines = std.mem.splitSequence(u8, headers, "\r\n");
    while (lines.next()) |line| {
        if (line.len > 15 and std.ascii.eqlIgnoreCase(line[0..15], "content-length:")) {
            const v = std.mem.trim(u8, line[15..], " \t");
            return std.fmt.parseInt(usize, v, 10) catch 0;
        }
    }
    return 0;
}

pub const HttpRequest = struct {
    method: []const u8,
    path: []const u8,
    host: []const u8 = "",
    origin: []const u8 = "",
    auth_token: []const u8,
    body: []const u8,
};

pub fn parseRequest(raw: []const u8) ?HttpRequest {
    const hdr_end = std.mem.indexOf(u8, raw, "\r\n\r\n") orelse return null;
    const hdrs = raw[0..hdr_end];
    const body = raw[hdr_end + 4 ..];

    var lines = std.mem.splitSequence(u8, hdrs, "\r\n");
    const first = lines.next() orelse return null;
    var parts = std.mem.splitScalar(u8, first, ' ');
    const method = parts.next() orelse return null;
    const raw_target = parts.next() orelse return null;
    const path = if (std.mem.indexOfScalar(u8, raw_target, '?')) |q| raw_target[0..q] else raw_target;

    var host: []const u8 = "";
    var origin: []const u8 = "";
    var token: []const u8 = "";
    while (lines.next()) |line| {
        if (line.len > 13 and std.ascii.eqlIgnoreCase(line[0..13], "x-auth-token:")) {
            token = std.mem.trim(u8, line[13..], " \t");
        } else if (line.len > 5 and std.ascii.eqlIgnoreCase(line[0..5], "host:")) {
            host = std.mem.trim(u8, line[5..], " \t");
        } else if (line.len > 7 and std.ascii.eqlIgnoreCase(line[0..7], "origin:")) {
            origin = std.mem.trim(u8, line[7..], " \t");
        }
    }
    return .{ .method = method, .path = path, .host = host, .origin = origin, .auth_token = token, .body = body };
}

fn extractHostAndPort(authority: []const u8, default_port: []const u8) struct { host: []const u8, port: []const u8 } {
    const a = std.mem.trim(u8, authority, " \t");
    if (a.len == 0) return .{ .host = "", .port = "" };
    if (a[0] == '[') {
        const end = std.mem.indexOfScalar(u8, a, ']') orelse return .{ .host = "", .port = "" };
        const host = a[1..end];
        const rest = a[end + 1 ..];
        if (rest.len == 0) return .{ .host = host, .port = default_port };
        if (rest[0] == ':' and rest.len > 1) return .{ .host = host, .port = rest[1..] };
        return .{ .host = "", .port = "" };
    }
    if (std.mem.lastIndexOfScalar(u8, a, ':')) |ci| {
        const p = a[ci + 1 ..];
        return .{ .host = a[0..ci], .port = if (p.len > 0) p else default_port };
    }
    return .{ .host = a, .port = default_port };
}

fn isAllowedLanHost(host: []const u8) bool {
    if (host.len == 0) return false;
    if (std.ascii.eqlIgnoreCase(host, "localhost")) return true;
    if (std.Io.net.IpAddress.parseIp4(host, 0)) |_| return true else |_| {}
    if (std.Io.net.IpAddress.parseIp6(host, 0)) |_| return true else |_| {}
    // 单段主机名（不含 '.'）或局域网 mDNS/LAN 后缀，阻断外部公网域名 DNS rebinding
    if (std.mem.indexOfScalar(u8, host, '.') == null) return true;
    if (host.len > 6 and std.ascii.eqlIgnoreCase(host[host.len - 6 ..], ".local")) return true;
    if (host.len > 4 and std.ascii.eqlIgnoreCase(host[host.len - 4 ..], ".lan")) return true;
    return false;
}

pub fn checkSameOrigin(origin: []const u8, host: []const u8) bool {
    const orig = std.mem.trim(u8, origin, " \t");
    if (orig.len == 0) return true;
    const scheme_end = std.mem.indexOf(u8, orig, "://") orelse return false;
    const scheme = orig[0..scheme_end];
    const orig_default_port: []const u8 = if (std.ascii.eqlIgnoreCase(scheme, "https"))
        "443"
    else if (std.ascii.eqlIgnoreCase(scheme, "http"))
        "80"
    else
        return false;
    const after_scheme = orig[scheme_end + 3 ..];
    const end = std.mem.indexOfAny(u8, after_scheme, "/?#") orelse after_scheme.len;
    const orig_hp = extractHostAndPort(after_scheme[0..end], orig_default_port);
    const req_hp = extractHostAndPort(host, "80");
    if (orig_hp.host.len == 0 or req_hp.host.len == 0) return false;
    if (!isAllowedLanHost(req_hp.host)) return false;
    return std.ascii.eqlIgnoreCase(orig_hp.host, req_hp.host) and
        std.mem.eql(u8, orig_hp.port, req_hp.port);
}

fn constTimeEql(a: []const u8, b: []const u8) bool {
    var diff: u8 = @intFromBool(a.len != b.len);
    const max_len = @max(a.len, b.len);
    for (0..max_len) |i| {
        const ca: u8 = if (i < a.len) a[i] else 0;
        const cb: u8 = if (i < b.len) b[i] else 0;
        diff |= ca ^ cb;
    }
    return diff == 0;
}

fn checkAuth(io: std.Io, state: *SharedState, token: []const u8) bool {
    state.mu.lockUncancelable(io);
    defer state.mu.unlock(io);
    if (state.password_len == 0) return true;
    return constTimeEql(state.password_buf[0..state.password_len], token);
}

// ---------------------------------------------------------------------------
// API 处理函数
// ---------------------------------------------------------------------------

fn buildStatusJson(io: std.Io, state: *SharedState, out: []u8) ![]const u8 {
    state.mu.lockUncancelable(io);
    const m = state.metrics;
    const vp_cnt = state.vp_bank.count();
    const rec = state.rec_active.load(.acquire);
    const ver = state.version;
    state.mu.unlock(io);

    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.print(
        "{{\"ok\":true,\"version\":\"{s}\",\"chunks\":{d},\"steps\":{d}," ++
            "\"dsp_ms\":{d},\"enc_ms\":{d},\"dec_ms\":{d},\"overruns\":{d}," ++
            "\"dir\":{d},\"tv_mode\":{s},\"aec_db\":{d:.1},\"agc_gain\":{d:.2}," ++
            "\"native_blocked\":{s},\"recording\":{s},\"voiceprint_count\":{d}," ++
            "\"last_wake\":\"",
        .{
            ver,
            m.chunks,
            m.steps,
            m.dsp_ms,
            m.enc_ms,
            m.dec_ms,
            m.overruns,
            m.active_dir,
            if (m.tv_mode) "true" else "false",
            m.aec_db,
            m.agc_gain,
            if (m.native_blocked) "true" else "false",
            if (rec) "true" else "false",
            vp_cnt,
        },
    );
    try writeJsonStr(w, m.last_wake_buf[0..m.last_wake_len]);
    try w.print(
        "\",\"last_wake_score\":{d:.3},\"speaker\":{{\"registered\":{s},\"name\":\"",
        .{ m.last_wake_score, if (m.last_speaker.is_registered) "true" else "false" },
    );
    try writeJsonStr(w, m.last_speaker.name());
    try w.print(
        "\",\"group\":\"{s}\",\"group_zh\":\"{s}\",\"acoustic_group_zh\":\"{s}\"," ++
            "\"similarity\":{d:.3},\"f0_hz\":{d:.1},\"elderly_score\":{d:.2},\"prompt\":\"",
        .{
            m.last_speaker.group.code(),
            m.last_speaker.group.zhLabel(),
            m.last_speaker.acoustic_group.zhLabel(),
            m.last_speaker.similarity,
            m.last_speaker.f0_median_hz,
            m.last_speaker.elderly_score,
        },
    );
    try writeJsonStr(w, m.last_prompt_buf[0..m.last_prompt_len]);
    // open-xiaoai 连接状态（Round 4 注入；主循环 1s 从 OxRuntime.view 拷贝而来）
    try w.print(
        "\"}},\"ox_connected\":{s},\"ox_recording\":{s},\"ox_url\":\"",
        .{
            if (m.ox_connected) "true" else "false",
            if (m.ox_recording) "true" else "false",
        },
    );
    // ox_url 输出脱敏（评审 P2-11）：剥掉 query 里的 Basic Auth 凭据
    // （ws://host:port/?u=admin&p=secret → ws://host:port/）
    var ox_url_view: []const u8 = m.ox_url_buf[0..m.ox_url_len];
    if (std.mem.indexOfScalar(u8, ox_url_view, '?')) |qi| ox_url_view = ox_url_view[0..qi];
    try writeJsonStr(w, ox_url_view);
    try w.print(
        "\",\"ox_backoff_ms\":{d},\"ox_reconnects\":{d},\"ox_record_frames\":{d},\"ox_play_frames\":{d}}}",
        .{ m.ox_backoff_ms, m.ox_reconnects, m.ox_record_frames, m.ox_play_frames },
    );
    return out[0..fbs.end];
}

fn buildConfigJson(io: std.Io, state: *SharedState, out: []u8) ![]const u8 {
    state.mu.lockUncancelable(io);
    var ini_copy: [config_mod.MAX_INI_BYTES]u8 = undefined;
    const ilen = state.ini_len;
    @memcpy(ini_copy[0..ilen], state.ini_buf[0..ilen]);
    state.mu.unlock(io);

    const cfg = config_mod.Config.parseIni(ini_copy[0..ilen]) catch config_mod.Config{};
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"ok\":true,\"config\":{");
    try writeKvStr(w, "api_key", maskSecret(cfg.doubao_api_key), true);
    try writeKvStr(w, "app_key", cfg.doubao_appkey, false);
    try writeKvStr(w, "voice", cfg.doubao_voice, false);
    try writeKvStr(w, "bot_name", cfg.doubao_bot_name, false);
    try writeKvStr(w, "system_role", cfg.doubao_system_role, false);
    try writeKvStr(w, "speaking_style", cfg.doubao_speaking_style, false);
    try writeKvStr(w, "websearch_api_key", maskSecret(cfg.doubao_websearch_api_key), false);
    try w.print(",\"end_smooth_window_ms\":{d},\"s32_shift\":{d},\"kws_agc\":{s},\"kws_debug_phones\":{s}," ++
        "\"kws_threshold\":{d:.2},\"kws_score\":{d:.2},\"asr_gain_quiet_rms\":{d:.1},\"asr_gain_max\":{d:.1}," ++
        "\"vp_wake_sim\":{d:.2},\"owner_wake_idle\":{d:.2},\"owner_wake_play\":{d:.2}," ++
        "\"guest_wake_idle\":{d:.2},\"guest_wake_play\":{d:.2}," ++
        "\"wake_delay_idle_ms\":{d},\"wake_delay_play_ms\":{d},\"cont_skip_hold_ms\":{d},\"cont_skip_msq\":{d}," ++
        "\"kws_agc_max\":{d:.1},\"kws_agc_target\":{d:.3},\"ambient_floor_mult\":{d:.2}," ++
        "\"exit_playback_threshold\":{d:.2}," ++
        "\"playback_gain\":{d:.2},\"idle_seconds\":{d},\"smart_turn\":{s},\"smart_turn_complete_ms\":{d}", .{
        cfg.doubao_end_smooth_window_ms,
        cfg.s32_shift,
        if (cfg.kws_agc) "true" else "false",
        if (cfg.kws_debug_phones) "true" else "false",
        cfg.kws_threshold,
        cfg.kws_score,
        cfg.asr_gain_quiet_rms,
        cfg.asr_gain_max,
        cfg.vp_wake_sim,
        cfg.owner_wake_idle,
        cfg.owner_wake_play,
        cfg.guest_wake_idle,
        cfg.guest_wake_play,
        cfg.wake_delay_idle_ms,
        cfg.wake_delay_play_ms,
        cfg.cont_skip_hold_ms,
        cfg.cont_skip_msq,
        cfg.kws_agc_max,
        cfg.kws_agc_target,
        cfg.ambient_floor_mult,
        cfg.exit_playback_threshold,
        cfg.playback_gain,
        cfg.idle_seconds,
        if (cfg.smart_turn) "true" else "false",
        cfg.smart_turn_complete_ms,
    });
    try writeKvStr(w, "say_hello", cfg.say_hello, false);
    try writeKvStr(w, "keywords", cfg.keywords, false);
    try writeKvStr(w, "alsa_device", cfg.alsa_device, false);
    // open_xiaoai servers 拼成逗号串
    try w.writeAll(",\"servers\":\"");
    for (cfg.servers(), 0..) |s, i| {
        if (i > 0) try w.writeByte(',');
        try writeJsonStr(w, s);
    }
    try w.print("\",\"switch\":{s}", .{if (cfg.switch_mode) "true" else "false"});
    try writeKvStr(w, "switch_keywords", cfg.switch_keywords, false);
    try w.print(",\"voiceprint_enabled\":{s},\"voiceprint_threshold\":{d:.2},\"voiceprint_auto_prompt\":{s}," ++
        "\"web_port\":{d}", .{
        if (cfg.voiceprint_enabled) "true" else "false",
        cfg.voiceprint_threshold,
        if (cfg.voiceprint_auto_prompt) "true" else "false",
        cfg.web_port,
    });
    try writeKvStr(w, "web_password", maskSecret(cfg.web_password), false);
    try w.writeAll("}}");
    return out[0..fbs.end];
}

fn applyConfigField(cfg: *config_mod.Config, k: []const u8, val: []const u8) void {
    if (std.mem.eql(u8, k, "api_key")) {
        if (!std.mem.eql(u8, val, SECRET_MASK)) cfg.doubao_api_key = val;
    } else if (std.mem.eql(u8, k, "app_key")) cfg.doubao_appkey = val else if (std.mem.eql(u8, k, "voice")) cfg.doubao_voice = val else if (std.mem.eql(u8, k, "bot_name")) cfg.doubao_bot_name = val else if (std.mem.eql(u8, k, "system_role")) cfg.doubao_system_role = val else if (std.mem.eql(u8, k, "speaking_style")) cfg.doubao_speaking_style = val else if (std.mem.eql(u8, k, "websearch_api_key")) {
        if (!std.mem.eql(u8, val, SECRET_MASK)) cfg.doubao_websearch_api_key = val;
    } else if (std.mem.eql(u8, k, "end_smooth_window_ms")) cfg.doubao_end_smooth_window_ms = std.fmt.parseInt(u32, val, 10) catch cfg.doubao_end_smooth_window_ms else if (std.mem.eql(u8, k, "s32_shift")) cfg.s32_shift = std.fmt.parseInt(u5, val, 10) catch cfg.s32_shift else if (std.mem.eql(u8, k, "kws_agc")) cfg.kws_agc = isTruthy(val) else if (std.mem.eql(u8, k, "kws_debug_phones")) cfg.kws_debug_phones = isTruthy(val) else if (std.mem.eql(u8, k, "kws_threshold")) cfg.kws_threshold = std.fmt.parseFloat(f32, val) catch cfg.kws_threshold else if (std.mem.eql(u8, k, "kws_score")) cfg.kws_score = std.fmt.parseFloat(f32, val) catch cfg.kws_score else if (std.mem.eql(u8, k, "asr_gain_quiet_rms")) cfg.asr_gain_quiet_rms = std.fmt.parseFloat(f32, val) catch cfg.asr_gain_quiet_rms else if (std.mem.eql(u8, k, "asr_gain_max")) cfg.asr_gain_max = std.fmt.parseFloat(f32, val) catch cfg.asr_gain_max else if (std.mem.eql(u8, k, "vp_wake_sim")) cfg.vp_wake_sim = std.fmt.parseFloat(f32, val) catch cfg.vp_wake_sim else if (std.mem.eql(u8, k, "owner_wake_idle")) cfg.owner_wake_idle = std.fmt.parseFloat(f32, val) catch cfg.owner_wake_idle else if (std.mem.eql(u8, k, "owner_wake_play")) cfg.owner_wake_play = std.fmt.parseFloat(f32, val) catch cfg.owner_wake_play else if (std.mem.eql(u8, k, "guest_wake_idle")) cfg.guest_wake_idle = std.fmt.parseFloat(f32, val) catch cfg.guest_wake_idle else if (std.mem.eql(u8, k, "guest_wake_play")) cfg.guest_wake_play = std.fmt.parseFloat(f32, val) catch cfg.guest_wake_play else if (std.mem.eql(u8, k, "wake_delay_idle_ms")) cfg.wake_delay_idle_ms = std.fmt.parseInt(u32, val, 10) catch cfg.wake_delay_idle_ms else if (std.mem.eql(u8, k, "wake_delay_play_ms")) cfg.wake_delay_play_ms = std.fmt.parseInt(u32, val, 10) catch cfg.wake_delay_play_ms else if (std.mem.eql(u8, k, "cont_skip_hold_ms")) cfg.cont_skip_hold_ms = std.fmt.parseInt(u32, val, 10) catch cfg.cont_skip_hold_ms else if (std.mem.eql(u8, k, "cont_skip_msq")) cfg.cont_skip_msq = std.fmt.parseInt(u32, val, 10) catch cfg.cont_skip_msq else if (std.mem.eql(u8, k, "kws_agc_max")) cfg.kws_agc_max = std.fmt.parseFloat(f32, val) catch cfg.kws_agc_max else if (std.mem.eql(u8, k, "kws_agc_target")) cfg.kws_agc_target = std.fmt.parseFloat(f32, val) catch cfg.kws_agc_target else if (std.mem.eql(u8, k, "ambient_floor_mult")) cfg.ambient_floor_mult = std.fmt.parseFloat(f32, val) catch cfg.ambient_floor_mult else if (std.mem.eql(u8, k, "exit_playback_threshold")) cfg.exit_playback_threshold = std.fmt.parseFloat(f32, val) catch cfg.exit_playback_threshold else if (std.mem.eql(u8, k, "say_hello")) cfg.say_hello = val else if (std.mem.eql(u8, k, "keywords")) cfg.keywords = val else if (std.mem.eql(u8, k, "playback_gain")) cfg.playback_gain = std.fmt.parseFloat(f32, val) catch cfg.playback_gain else if (std.mem.eql(u8, k, "idle_seconds")) cfg.idle_seconds = std.fmt.parseInt(u32, val, 10) catch cfg.idle_seconds else if (std.mem.eql(u8, k, "smart_turn")) cfg.smart_turn = isTruthy(val) else if (std.mem.eql(u8, k, "smart_turn_complete_ms")) cfg.smart_turn_complete_ms = std.fmt.parseInt(u32, val, 10) catch cfg.smart_turn_complete_ms else if (std.mem.eql(u8, k, "servers")) {
        cfg.open_xiaoai_server_count = 0;
        var it = std.mem.tokenizeAny(u8, val, ", ");
        while (it.next()) |u| {
            if (cfg.open_xiaoai_server_count < config_mod.MAX_SERVERS) {
                cfg.open_xiaoai_servers_buf[cfg.open_xiaoai_server_count] = u;
                cfg.open_xiaoai_server_count += 1;
            }
        }
    } else if (std.mem.eql(u8, k, "switch")) cfg.switch_mode = isTruthy(val) else if (std.mem.eql(u8, k, "switch_keywords")) cfg.switch_keywords = val else if (std.mem.eql(u8, k, "voiceprint_enabled")) cfg.voiceprint_enabled = isTruthy(val) else if (std.mem.eql(u8, k, "voiceprint_threshold")) cfg.voiceprint_threshold = std.fmt.parseFloat(f32, val) catch cfg.voiceprint_threshold else if (std.mem.eql(u8, k, "voiceprint_auto_prompt")) cfg.voiceprint_auto_prompt = isTruthy(val) else if (std.mem.eql(u8, k, "web_port")) cfg.web_port = std.fmt.parseInt(u16, val, 10) catch cfg.web_port else if (std.mem.eql(u8, k, "web_password")) {
        if (!std.mem.eql(u8, val, SECRET_MASK)) cfg.web_password = val;
    }
}

fn decodeJsonStringInto(src: []const u8, pos: *usize, dst: []u8) ![]u8 {
    var i = pos.*;
    if (i >= src.len or src[i] != '"') return error.InvalidJson;
    i += 1;
    var o: usize = 0;
    while (i < src.len) {
        const ch = src[i];
        i += 1;
        if (ch == '"') {
            pos.* = i;
            return dst[0..o];
        }
        if (o >= dst.len) return error.BufferTooSmall;
        if (ch == '\\') {
            if (i >= src.len) return error.InvalidJson;
            const esc = src[i];
            i += 1;
            dst[o] = switch (esc) {
                '"' => '"',
                '\\' => '\\',
                '/' => '/',
                'n' => '\n',
                'r' => '\r',
                't' => '\t',
                'u' => {
                    if (i + 4 > src.len) return error.InvalidJson;
                    const cp = std.fmt.parseInt(u21, src[i .. i + 4], 16) catch return error.InvalidJson;
                    i += 4;
                    var ubuf: [4]u8 = undefined;
                    const ulen = std.unicode.utf8Encode(cp, &ubuf) catch return error.InvalidJson;
                    if (o + ulen > dst.len) return error.BufferTooSmall;
                    @memcpy(dst[o..][0..ulen], ubuf[0..ulen]);
                    o += ulen;
                    continue;
                },
                else => esc,
            };
            o += 1;
        } else {
            dst[o] = ch;
            o += 1;
        }
    }
    return error.InvalidJson;
}

fn skipJsonWs(src: []const u8, pos: *usize) void {
    while (pos.* < src.len and (src[pos.*] == ' ' or src[pos.*] == '\t' or src[pos.*] == '\r' or src[pos.*] == '\n')) : (pos.* += 1) {}
}

fn applyFlatJsonConfig(cfg: *config_mod.Config, body: []const u8, pool: []u8) !void {
    var pos: usize = 0;
    var pool_pos: usize = 0;
    skipJsonWs(body, &pos);
    if (pos >= body.len or body[pos] != '{') return error.InvalidJson;
    pos += 1;
    while (pos < body.len) {
        skipJsonWs(body, &pos);
        if (pos >= body.len) return error.InvalidJson;
        if (body[pos] == '}') return;
        const key = try decodeJsonStringInto(body, &pos, pool[pool_pos..]);
        pool_pos += key.len;
        skipJsonWs(body, &pos);
        if (pos >= body.len or body[pos] != ':') return error.InvalidJson;
        pos += 1;
        skipJsonWs(body, &pos);
        if (pos >= body.len) return error.InvalidJson;
        var val: []const u8 = "";
        if (body[pos] == '"') {
            val = try decodeJsonStringInto(body, &pos, pool[pool_pos..]);
            pool_pos += val.len;
        } else {
            const start = pos;
            while (pos < body.len and body[pos] != ',' and body[pos] != '}') : (pos += 1) {}
            val = std.mem.trim(u8, body[start..pos], " \t\r\n");
            if (val.len == 0 or val[0] == '{' or val[0] == '[') return error.InvalidJson;
        }
        applyConfigField(cfg, key, val);
        skipJsonWs(body, &pos);
        if (pos < body.len and body[pos] == ',') {
            pos += 1;
            continue;
        }
        if (pos < body.len and body[pos] == '}') return;
        return error.InvalidJson;
    }
    return error.InvalidJson;
}

fn handleSaveConfig(io: std.Io, state: *SharedState, body: []const u8, out: []u8) []const u8 {
    // 拷贝当前 INI 作为基准，叠加表单中提交的字段，校验后落盘并置热重载标志
    state.mu.lockUncancelable(io);
    var base_ini: [config_mod.MAX_INI_BYTES]u8 = undefined;
    const base_len = state.ini_len;
    @memcpy(base_ini[0..base_len], state.ini_buf[0..base_len]);
    var cfg_path_buf: [256]u8 = undefined;
    const cfg_path_len = state.config_path_len;
    @memcpy(cfg_path_buf[0..cfg_path_len], state.config_path_buf[0..cfg_path_len]);
    state.mu.unlock(io);

    var cfg = config_mod.Config.parseIni(base_ini[0..base_len]) catch config_mod.Config{};

    // 解码表单或扁平 JSON 字段存入临时静态池（确保 cfg 切片在 serializeIni 前有效）
    var pool: [12 * 1024]u8 = undefined;
    var pool_pos: usize = 0;
    const trimmed_body = std.mem.trim(u8, body, " \t\r\n");
    if (trimmed_body.len > 0 and trimmed_body[0] == '{') {
        applyFlatJsonConfig(&cfg, trimmed_body, &pool) catch {
            return "{\"ok\":false,\"error\":\"invalid_json\"}";
        };
    } else {
        var pairs = std.mem.splitScalar(u8, body, '&');
        while (pairs.next()) |pair| {
            const eq = std.mem.indexOfScalar(u8, pair, '=') orelse continue;
            const k = pair[0..eq];
            const raw_v = pair[eq + 1 ..];
            const val = urlDecodeInto(raw_v, pool[pool_pos..]) catch continue;
            pool_pos += val.len;
            applyConfigField(&cfg, k, val);
        }
    }

    cfg.validate() catch |err| {
        return std.fmt.bufPrint(out, "{{\"ok\":false,\"error\":\"校验失败: {s}\"}}", .{@errorName(err)}) catch "{\"ok\":false}";
    };

    // 若填写了自定义唤醒词，保存前先编译校验拼音/音素合法性（杜绝拼写错导致唤醒失效）
    var kw_check_buf: [8192]u8 = undefined;
    if (std.mem.trim(u8, cfg.keywords, " \t\r\n;").len > 0) {
        _ = decoder_mod.compileKeywordsConfig(cfg.keywords, &kw_check_buf) catch |err| {
            return std.fmt.bufPrint(out, "{{\"ok\":false,\"error\":\"唤醒词拼音格式错误: {s}（示例: 小智小智=xiao3 zhi4 xiao3 zhi4）\"}}", .{@errorName(err)}) catch "{\"ok\":false}";
        };
    }

    var new_ini: [config_mod.MAX_INI_BYTES]u8 = undefined;
    const serialized = cfg.serializeIni(&new_ini) catch return "{\"ok\":false,\"error\":\"serialize_failed\"}";

    // 原子写盘保存（tmp + rename）；任一步失败必须报错且不更新内存态，杜绝假成功
    const path = cfg_path_buf[0..cfg_path_len];
    var tmp_path_buf: [270]u8 = undefined;
    const tmp_path = std.fmt.bufPrint(&tmp_path_buf, "{s}.tmp", .{path}) catch return "{\"ok\":false,\"error\":\"save_failed\"}";
    const tmp_file = std.Io.Dir.cwd().createFile(io, tmp_path, .{ .truncate = true }) catch return "{\"ok\":false,\"error\":\"save_failed\"}";
    var write_ok = true;
    tmp_file.writeStreamingAll(io, serialized) catch {
        write_ok = false;
    };
    tmp_file.close(io);
    if (!write_ok) {
        std.Io.Dir.cwd().deleteFile(io, tmp_path) catch {};
        return "{\"ok\":false,\"error\":\"save_failed\"}";
    }
    if (!std.mem.eql(u8, tmp_path, path)) {
        std.Io.Dir.cwd().rename(tmp_path, std.Io.Dir.cwd(), path, io) catch {
            std.Io.Dir.cwd().deleteFile(io, tmp_path) catch {};
            return "{\"ok\":false,\"error\":\"save_failed\"}";
        };
    }

    state.mu.lockUncancelable(io);
    @memcpy(state.ini_buf[0..serialized.len], serialized);
    state.ini_len = serialized.len;
    state.syncFromConfig(&cfg);
    state.mu.unlock(io);
    state.config_dirty.store(true, .release);

    return std.fmt.bufPrint(out, "{{\"ok\":true,\"saved_to\":\"{s}\"}}", .{path}) catch "{\"ok\":true}";
}

fn buildVoiceprintsJson(io: std.Io, state: *SharedState, out: []u8) ![]const u8 {
    state.mu.lockUncancelable(io);
    const bank = state.vp_bank;
    state.mu.unlock(io);

    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"ok\":true,\"profiles\":[");
    var first = true;
    for (&bank.profiles) |*p| {
        if (!p.used) continue;
        if (!first) try w.writeByte(',');
        first = false;
        try w.writeAll("{\"name\":\"");
        try writeJsonStr(w, p.name());
        try w.print("\",\"group\":\"{s}\",\"group_zh\":\"{s}\",\"f0_hz\":{d:.1},\"samples\":{d},\"prompt\":\"", .{
            p.group.code(), p.group.zhLabel(), p.f0_median_hz, p.sample_count,
        });
        try writeJsonStr(w, p.customPrompt());
        try w.writeAll("\"}");
    }
    try w.writeAll("]}");
    return out[0..fbs.end];
}

/// 阻塞等待主音频线程从 6 麦波束通道录制指定毫秒的干净 16kHz 语音（最长超时 5s）。
fn captureLiveVoice(io: std.Io, state: *SharedState, target_samples: usize, out_pcm: []i16) usize {
    const want = @min(target_samples, @min(REC_MAX_SAMPLES, out_pcm.len));
    state.mu.lockUncancelable(io);
    state.rec_target = want;
    state.rec_collected = 0;
    state.rec_done.store(false, .release);
    state.rec_active.store(true, .release);
    state.mu.unlock(io);

    var waited_ms: u32 = 0;
    while (waited_ms < 5500) : (waited_ms += 50) {
        if (state.rec_done.load(.acquire)) break;
        std.Io.sleep(io, .fromMilliseconds(50), .awake) catch {};
    }

    state.mu.lockUncancelable(io);
    state.rec_active.store(false, .release);
    const got = @min(state.rec_collected, out_pcm.len);
    if (got > 0) @memcpy(out_pcm[0..got], state.rec_pcm[0..got]);
    state.mu.unlock(io);
    return got;
}

fn handleEnrollVoiceprint(io: std.Io, state: *SharedState, body: []const u8, out: []u8) []const u8 {
    var name_buf: [vp_mod.MAX_NAME_LEN]u8 = undefined;
    var name: []const u8 = "";
    var group_buf: [32]u8 = undefined;
    var group_s: []const u8 = "unknown";
    var prompt_buf: [vp_mod.MAX_PROMPT_LEN]u8 = undefined;
    var prompt: []const u8 = "";

    var pairs = std.mem.splitScalar(u8, body, '&');
    while (pairs.next()) |pair| {
        const eq = std.mem.indexOfScalar(u8, pair, '=') orelse continue;
        const k = pair[0..eq];
        const v = pair[eq + 1 ..];
        if (std.mem.eql(u8, k, "name")) name = urlDecodeInto(v, &name_buf) catch "" else if (std.mem.eql(u8, k, "group")) group_s = urlDecodeInto(v, &group_buf) catch "unknown" else if (std.mem.eql(u8, k, "prompt")) prompt = urlDecodeInto(v, &prompt_buf) catch "";
    }
    if (name.len == 0) return "{\"ok\":false,\"error\":\"请填写成员姓名\"}";

    // 从音箱 6 麦波束通道实时录制 3 秒语音
    var pcm: [REC_MAX_SAMPLES]i16 = undefined;
    const got = captureLiveVoice(io, state, 16000 * 3, &pcm);
    if (got < 4000) return "{\"ok\":false,\"error\":\"录音超时，请确认音频采集运行中\"}";

    const feat = vp_mod.extractFeatures(pcm[0..got], null);
    if (!feat.valid) return "{\"ok\":false,\"error\":\"未检测到有效人声，请靠近音箱清晰说 2~3 秒\"}";

    const grp = vp_mod.SpeakerGroup.fromCode(group_s);
    state.mu.lockUncancelable(io);
    const idx = state.vp_bank.enroll(name, grp, prompt, &feat) catch |err| {
        state.mu.unlock(io);
        return std.fmt.bufPrint(out, "{{\"ok\":false,\"error\":\"注册失败: {s}\"}}", .{@errorName(err)}) catch "{\"ok\":false}";
    };
    const p = state.vp_bank.profiles[idx];
    var vp_path: [256]u8 = undefined;
    const vp_plen = state.vp_path_len;
    @memcpy(vp_path[0..vp_plen], state.vp_path_buf[0..vp_plen]);
    state.vp_bank.saveToFile(io, vp_path[0..vp_plen]) catch {};
    state.mu.unlock(io);

    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    w.writeAll("{\"ok\":true,\"name\":\"") catch return "{\"ok\":true}";
    writeJsonStr(w, p.name()) catch return "{\"ok\":true}";
    w.print(
        "\",\"group\":\"{s}\",\"group_zh\":\"{s}\",\"acoustic_group_zh\":\"{s}\",\"f0_hz\":{d:.1},\"elderly_score\":{d:.2},\"samples\":{d}}}",
        .{
            p.group.code(),
            p.group.zhLabel(),
            feat.acoustic_group.zhLabel(),
            feat.f0_median_hz,
            feat.elderly_score,
            p.sample_count,
        },
    ) catch return "{\"ok\":true}";
    return out[0..fbs.end];
}

fn handleTestVoiceprint(io: std.Io, state: *SharedState, out: []u8) []const u8 {
    var pcm: [16000 * 2]i16 = undefined;
    const got = captureLiveVoice(io, state, 16000 * 2, &pcm);
    if (got < 3200) return "{\"ok\":false,\"error\":\"录音超时\"}";

    const feat = vp_mod.extractFeatures(pcm[0..got], null);
    if (!feat.valid) return "{\"ok\":false,\"error\":\"未检测到清晰语音，请对着音箱说句话再试\"}";

    state.mu.lockUncancelable(io);
    const bank = state.vp_bank;
    const th = state.vp_threshold;
    state.mu.unlock(io);

    const m = bank.identify(&feat, th);
    var pbuf: [512]u8 = undefined;
    const prompt = vp_mod.formatSpeakerPrompt(&m, &pbuf);

    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    w.print(
        "{{\"ok\":true,\"registered\":{s},\"name\":\"",
        .{if (m.is_registered) "true" else "false"},
    ) catch return "{\"ok\":false}";
    writeJsonStr(w, m.name()) catch return "{\"ok\":false}";
    w.print(
        "\",\"group\":\"{s}\",\"group_zh\":\"{s}\",\"acoustic_group_zh\":\"{s}\"," ++
            "\"similarity\":{d:.3},\"f0_hz\":{d:.1},\"elderly_score\":{d:.2},\"prompt\":\"",
        .{
            m.group.code(),
            m.group.zhLabel(),
            m.acoustic_group.zhLabel(),
            m.similarity,
            m.f0_median_hz,
            m.elderly_score,
        },
    ) catch return "{\"ok\":false}";
    writeJsonStr(w, prompt) catch return "{\"ok\":false}";
    w.writeAll("\",\"scores\":[") catch return "{\"ok\":false}";
    var first = true;
    for (&bank.profiles) |*p| {
        if (!p.used) continue;
        if (!first) w.writeByte(',') catch {};
        first = false;
        const sc = vp_mod.VoiceprintBank.scoreProfile(p, &feat);
        w.writeAll("{\"name\":\"") catch {};
        writeJsonStr(w, p.name()) catch {};
        w.print("\",\"group_zh\":\"{s}\",\"score\":{d:.3}}}", .{ p.group.zhLabel(), sc }) catch {};
    }
    w.writeAll("]}") catch return "{\"ok\":false}";
    return out[0..fbs.end];
}

fn handleDeleteVoiceprint(io: std.Io, state: *SharedState, body: []const u8, out: []u8) []const u8 {
    var name_buf: [vp_mod.MAX_NAME_LEN]u8 = undefined;
    var name: []const u8 = "";
    var pairs = std.mem.splitScalar(u8, body, '&');
    while (pairs.next()) |pair| {
        const eq = std.mem.indexOfScalar(u8, pair, '=') orelse continue;
        if (std.mem.eql(u8, pair[0..eq], "name")) {
            name = urlDecodeInto(pair[eq + 1 ..], &name_buf) catch "";
        }
    }
    if (name.len == 0) return "{\"ok\":false,\"error\":\"missing_name\"}";

    state.mu.lockUncancelable(io);
    const removed = state.vp_bank.removeByName(name);
    if (removed) {
        state.vp_bank.saveToFile(io, state.vp_path_buf[0..state.vp_path_len]) catch {};
    }
    state.mu.unlock(io);
    return std.fmt.bufPrint(out, "{{\"ok\":{s}}}", .{if (removed) "true" else "false"}) catch "{\"ok\":true}";
}

fn handleAction(state: *SharedState, body: []const u8) []const u8 {
    if (std.mem.indexOf(u8, body, "cmd=led_test") != null) {
        state.action_led_test.store(true, .release);
        return "{\"ok\":true,\"msg\":\"已触发灯环自检\"}";
    }
    if (std.mem.indexOf(u8, body, "cmd=restore_native") != null) {
        state.action_restore.store(true, .release);
        return "{\"ok\":true,\"msg\":\"已切回纯原厂小爱状态\"}";
    }
    if (std.mem.indexOf(u8, body, "cmd=reload") != null) {
        state.config_dirty.store(true, .release);
        return "{\"ok\":true,\"msg\":\"已触发热重载\"}";
    }
    return "{\"ok\":false,\"error\":\"unknown_cmd\"}";
}

// ---------------------------------------------------------------------------
// 编解码工具
// ---------------------------------------------------------------------------

const SECRET_MASK = "***";

fn maskSecret(s: []const u8) []const u8 {
    return if (s.len > 0) SECRET_MASK else "";
}

fn isTruthy(v: []const u8) bool {
    return std.ascii.eqlIgnoreCase(v, "true") or
        std.ascii.eqlIgnoreCase(v, "on") or
        std.mem.eql(u8, v, "1");
}

pub fn urlDecodeInto(src: []const u8, dst: []u8) ![]u8 {
    var i: usize = 0;
    var o: usize = 0;
    while (i < src.len) {
        if (o >= dst.len) return error.BufferTooSmall;
        if (src[i] == '+') {
            dst[o] = ' ';
            o += 1;
            i += 1;
        } else if (src[i] == '%' and i + 2 < src.len) {
            const hi = hexVal(src[i + 1]) orelse {
                dst[o] = src[i];
                o += 1;
                i += 1;
                continue;
            };
            const lo = hexVal(src[i + 2]) orelse {
                dst[o] = src[i];
                o += 1;
                i += 1;
                continue;
            };
            dst[o] = (hi << 4) | lo;
            o += 1;
            i += 3;
        } else {
            dst[o] = src[i];
            o += 1;
            i += 1;
        }
    }
    return dst[0..o];
}

fn hexVal(c: u8) ?u8 {
    return switch (c) {
        '0'...'9' => c - '0',
        'a'...'f' => c - 'a' + 10,
        'A'...'F' => c - 'A' + 10,
        else => null,
    };
}

fn writeJsonStr(w: *std.Io.Writer, s: []const u8) !void {
    for (s) |ch| {
        switch (ch) {
            '"' => try w.writeAll("\\\""),
            '\\' => try w.writeAll("\\\\"),
            '\n' => try w.writeAll("\\n"),
            '\r' => try w.writeAll("\\r"),
            '\t' => try w.writeAll("\\t"),
            else => if (ch >= 0x20) try w.writeByte(ch),
        }
    }
}

fn writeKvStr(w: *std.Io.Writer, key: []const u8, val: []const u8, first: bool) !void {
    if (!first) try w.writeByte(',');
    try w.print("\"{s}\":\"", .{key});
    try writeJsonStr(w, val);
    try w.writeByte('"');
}

// ---------------------------------------------------------------------------
// 内嵌局域网单页中文 Web UI（构建期预 gzip 压缩，源码见 src/assets/index.html）
// ---------------------------------------------------------------------------

pub const INDEX_HTML_GZ = @embedFile("assets/index.html.gz");

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "HTTP request parser and UTF-8 URL decoder handle Chinese form fields" {
    const raw =
        "POST /api/voiceprints/enroll?foo=1 HTTP/1.1\r\n" ++
        "Host: 192.168.1.100:8080\r\n" ++
        "X-Auth-Token: secret123\r\n" ++
        "Content-Length: 39\r\n\r\n" ++
        "name=%E7%88%B7%E7%88%B7&group=elderly&x=a+b";
    const req = parseRequest(raw).?;
    try std.testing.expectEqualStrings("POST", req.method);
    try std.testing.expectEqualStrings("/api/voiceprints/enroll", req.path);
    try std.testing.expectEqualStrings("secret123", req.auth_token);

    var dec: [64]u8 = undefined;
    const got = try urlDecodeInto("%E7%88%B7%E7%88%B7+1", &dec);
    try std.testing.expectEqualStrings("爷爷 1", got);
}

test "web SharedState builds valid status, config and voiceprints JSON" {
    const io = std.testing.io;
    var st: SharedState = undefined;
    const cfg = config_mod.Config{};
    st.init(&cfg, "build/packed/.test_web_cfg.ini", "0.6.0");
    st.metrics.active_dir = 4;
    st.metrics.setWake("豆包豆包", 0.88);

    var buf: [8192]u8 = undefined;
    const sjson = try buildStatusJson(io, &st, &buf);
    try std.testing.expect(std.mem.indexOf(u8, sjson, "\"dir\":4") != null);
    try std.testing.expect(std.mem.indexOf(u8, sjson, "豆包豆包") != null);

    const cjson = try buildConfigJson(io, &st, &buf);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"s32_shift\":13") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"kws_debug_phones\":false") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"asr_gain_quiet_rms\":78.0") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"asr_gain_max\":13.5") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"vp_wake_sim\":0.84") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"cont_skip_msq\":260000") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"kws_agc_max\":22.0") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"ambient_floor_mult\":1.38") != null);
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"web_port\":8080") != null);

    const vjson = try buildVoiceprintsJson(io, &st, &buf);
    try std.testing.expectEqualStrings("{\"ok\":true,\"profiles\":[]}", vjson);

    // 验证预压缩 Web UI 为合法 gzip 流且体积极小
    try std.testing.expect(INDEX_HTML_GZ.len > 100 and INDEX_HTML_GZ.len < 8192);
    try std.testing.expectEqual(@as(u8, 0x1f), INDEX_HTML_GZ[0]);
    try std.testing.expectEqual(@as(u8, 0x8b), INDEX_HTML_GZ[1]);

    // 密钥脱敏："***" 掩码 + 保留原值 + 写盘失败不污染内存态 + 同源 CSRF 校验
    var sec_cfg = config_mod.Config{};
    sec_cfg.doubao_api_key = "real-api-key";
    sec_cfg.doubao_websearch_api_key = "real-ws-key";
    sec_cfg.web_password = "real-password";
    var sec_st: SharedState = undefined;
    const tmp_cfg_path = "build/packed/.test_web_secret.ini";
    defer std.Io.Dir.cwd().deleteFile(io, tmp_cfg_path) catch {};
    sec_st.init(&sec_cfg, tmp_cfg_path, "0.7.0");
    const masked_json = try buildConfigJson(io, &sec_st, &buf);
    try std.testing.expect(std.mem.indexOf(u8, masked_json, "real-api-key") == null);
    try std.testing.expect(std.mem.indexOf(u8, masked_json, "real-ws-key") == null);
    try std.testing.expect(std.mem.indexOf(u8, masked_json, "real-password") == null);
    try std.testing.expect(std.mem.indexOf(u8, masked_json, "\"api_key\":\"***\"") != null);

    var out_buf: [1024]u8 = undefined;
    const save_resp = handleSaveConfig(io, &sec_st, "api_key=%2A%2A%2A&websearch_api_key=%2A%2A%2A&web_password=%2A%2A%2A&say_hello=hi", &out_buf);
    try std.testing.expect(std.mem.indexOf(u8, save_resp, "\"ok\":true") != null);
    const saved_cfg = try config_mod.Config.parseIni(sec_st.ini_buf[0..sec_st.ini_len]);
    try std.testing.expectEqualStrings("real-api-key", saved_cfg.doubao_api_key);
    try std.testing.expectEqualStrings("real-ws-key", saved_cfg.doubao_websearch_api_key);
    try std.testing.expectEqualStrings("real-password", saved_cfg.web_password);

    // 扁平 JSON POST /api/config 解析与热更新（含字符串/数字/布尔/密钥脱敏保护）
    const json_body =
        "{\"api_key\":\"***\",\"vp_wake_sim\":0.86,\"owner_wake_idle\":0.19,\"owner_wake_play\":0.23," ++
        "\"guest_wake_idle\":0.35,\"guest_wake_play\":0.38,\"wake_delay_idle_ms\":260,\"wake_delay_play_ms\":320," ++
        "\"cont_skip_hold_ms\":180,\"cont_skip_msq\":240000,\"kws_agc_max\":24.0,\"kws_agc_target\":0.095," ++
        "\"ambient_floor_mult\":1.42,\"kws_debug_phones\":true,\"say_hello\":\"\\u5728\\u5462\"}";
    const jsave_resp = handleSaveConfig(io, &sec_st, json_body, &out_buf);
    try std.testing.expect(std.mem.indexOf(u8, jsave_resp, "\"ok\":true") != null);
    const jcfg = try config_mod.Config.parseIni(sec_st.ini_buf[0..sec_st.ini_len]);
    try std.testing.expectEqualStrings("real-api-key", jcfg.doubao_api_key);
    try std.testing.expectApproxEqAbs(@as(f32, 0.86), jcfg.vp_wake_sim, 1e-4);
    try std.testing.expectEqual(@as(u32, 240000), jcfg.cont_skip_msq);
    try std.testing.expectApproxEqAbs(@as(f32, 24.0), jcfg.kws_agc_max, 1e-4);
    try std.testing.expectApproxEqAbs(@as(f32, 0.095), jcfg.kws_agc_target, 1e-4);
    try std.testing.expectApproxEqAbs(@as(f32, 1.42), jcfg.ambient_floor_mult, 1e-4);
    try std.testing.expect(jcfg.kws_debug_phones);
    try std.testing.expectEqualStrings("在呢", jcfg.say_hello);

    sec_st.setConfigPath("/nonexistent/dir/config.ini");
    sec_st.config_dirty.store(false, .release);
    const fail_resp = handleSaveConfig(io, &sec_st, "say_hello=should_not_apply", &out_buf);
    try std.testing.expect(std.mem.indexOf(u8, fail_resp, "\"error\":\"save_failed\"") != null);
    try std.testing.expect(!sec_st.config_dirty.load(.acquire));

    try std.testing.expect(checkSameOrigin("", "192.168.5.13:8080"));
    try std.testing.expect(checkSameOrigin("http://192.168.5.13:8080", "192.168.5.13:8080"));
    try std.testing.expect(checkSameOrigin("http://localhost:8080", "localhost:8080"));
    try std.testing.expect(checkSameOrigin("http://lx06.local:8080", "lx06.local:8080"));
    try std.testing.expect(!checkSameOrigin("http://192.168.5.13:9999", "192.168.5.13:8080"));
    try std.testing.expect(!checkSameOrigin("http://evil.example:8080", "evil.example:8080"));
    try std.testing.expect(!checkSameOrigin("http://evil.example", "192.168.5.13:8080"));
    try std.testing.expect(constTimeEql("abc123", "abc123"));
    try std.testing.expect(!constTimeEql("abc123", "abc124"));
    try std.testing.expect(!constTimeEql("abc123", "abc1234"));
}
