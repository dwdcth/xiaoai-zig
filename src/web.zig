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
    version: []const u8 = "0.6.0",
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
            std.debug.print("[web] listen :{d} failed: {any}\n", .{ self.port, err });
            return;
        };
        defer listener.deinit(self.io);
        std.debug.print("[web] UI ready at http://0.0.0.0:{d}/\n", .{self.port});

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

    // 静态首页免鉴权（由页面内口令框携带 X-Auth-Token 访问 /api/*）
    if (std.mem.eql(u8, req.method, "GET") and
        (std.mem.eql(u8, req.path, "/") or std.mem.eql(u8, req.path, "/index.html")))
    {
        sendResponse(&writer.interface, "200 OK", "text/html; charset=utf-8", INDEX_HTML);
        return;
    }

    // 鉴权检查（仅当 [web] password 非空时生效）
    if (!checkAuth(io, state, req.auth_token)) {
        sendResponse(&writer.interface, "401 Unauthorized", "application/json; charset=utf-8", "{\"ok\":false,\"error\":\"auth_required\"}");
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

    var token: []const u8 = "";
    while (lines.next()) |line| {
        if (line.len > 13 and std.ascii.eqlIgnoreCase(line[0..13], "x-auth-token:")) {
            token = std.mem.trim(u8, line[13..], " \t");
        }
    }
    return .{ .method = method, .path = path, .auth_token = token, .body = body };
}

fn checkAuth(io: std.Io, state: *SharedState, token: []const u8) bool {
    state.mu.lockUncancelable(io);
    defer state.mu.unlock(io);
    if (state.password_len == 0) return true;
    return std.mem.eql(u8, state.password_buf[0..state.password_len], token);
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
    try w.writeAll("\"}}");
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
    try writeKvStr(w, "api_key", cfg.doubao_api_key, true);
    try writeKvStr(w, "app_key", cfg.doubao_appkey, false);
    try writeKvStr(w, "voice", cfg.doubao_voice, false);
    try writeKvStr(w, "bot_name", cfg.doubao_bot_name, false);
    try writeKvStr(w, "system_role", cfg.doubao_system_role, false);
    try writeKvStr(w, "speaking_style", cfg.doubao_speaking_style, false);
    try writeKvStr(w, "websearch_api_key", cfg.doubao_websearch_api_key, false);
    try w.print(",\"end_smooth_window_ms\":{d},\"s32_shift\":{d},\"kws_agc\":{s}," ++
        "\"kws_threshold\":{d:.2},\"kws_score\":{d:.2},\"exit_playback_threshold\":{d:.2}," ++
        "\"playback_gain\":{d:.2},\"idle_seconds\":{d},\"smart_turn\":{s},\"smart_turn_complete_ms\":{d}", .{
        cfg.doubao_end_smooth_window_ms,
        cfg.s32_shift,
        if (cfg.kws_agc) "true" else "false",
        cfg.kws_threshold,
        cfg.kws_score,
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
    try writeKvStr(w, "web_password", cfg.web_password, false);
    try w.writeAll("}}");
    return out[0..fbs.end];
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

    // 解码表单字段存入临时静态池（确保 cfg 切片在 serializeIni 前有效）
    var pool: [12 * 1024]u8 = undefined;
    var pool_pos: usize = 0;

    var pairs = std.mem.splitScalar(u8, body, '&');
    while (pairs.next()) |pair| {
        const eq = std.mem.indexOfScalar(u8, pair, '=') orelse continue;
        const k = pair[0..eq];
        const raw_v = pair[eq + 1 ..];
        const val = urlDecodeInto(raw_v, pool[pool_pos..]) catch continue;
        pool_pos += val.len;

        if (std.mem.eql(u8, k, "api_key")) cfg.doubao_api_key = val
        else if (std.mem.eql(u8, k, "app_key")) cfg.doubao_appkey = val
        else if (std.mem.eql(u8, k, "voice")) cfg.doubao_voice = val
        else if (std.mem.eql(u8, k, "bot_name")) cfg.doubao_bot_name = val
        else if (std.mem.eql(u8, k, "system_role")) cfg.doubao_system_role = val
        else if (std.mem.eql(u8, k, "speaking_style")) cfg.doubao_speaking_style = val
        else if (std.mem.eql(u8, k, "websearch_api_key")) cfg.doubao_websearch_api_key = val
        else if (std.mem.eql(u8, k, "end_smooth_window_ms")) cfg.doubao_end_smooth_window_ms = std.fmt.parseInt(u32, val, 10) catch cfg.doubao_end_smooth_window_ms
        else if (std.mem.eql(u8, k, "s32_shift")) cfg.s32_shift = std.fmt.parseInt(u5, val, 10) catch cfg.s32_shift
        else if (std.mem.eql(u8, k, "kws_agc")) cfg.kws_agc = isTruthy(val)
        else if (std.mem.eql(u8, k, "kws_threshold")) cfg.kws_threshold = std.fmt.parseFloat(f32, val) catch cfg.kws_threshold
        else if (std.mem.eql(u8, k, "kws_score")) cfg.kws_score = std.fmt.parseFloat(f32, val) catch cfg.kws_score
        else if (std.mem.eql(u8, k, "exit_playback_threshold")) cfg.exit_playback_threshold = std.fmt.parseFloat(f32, val) catch cfg.exit_playback_threshold
        else if (std.mem.eql(u8, k, "say_hello")) cfg.say_hello = val
        else if (std.mem.eql(u8, k, "keywords")) cfg.keywords = val
        else if (std.mem.eql(u8, k, "playback_gain")) cfg.playback_gain = std.fmt.parseFloat(f32, val) catch cfg.playback_gain
        else if (std.mem.eql(u8, k, "idle_seconds")) cfg.idle_seconds = std.fmt.parseInt(u32, val, 10) catch cfg.idle_seconds
        else if (std.mem.eql(u8, k, "smart_turn")) cfg.smart_turn = isTruthy(val)
        else if (std.mem.eql(u8, k, "smart_turn_complete_ms")) cfg.smart_turn_complete_ms = std.fmt.parseInt(u32, val, 10) catch cfg.smart_turn_complete_ms
        else if (std.mem.eql(u8, k, "servers")) {
            cfg.open_xiaoai_server_count = 0;
            var it = std.mem.tokenizeAny(u8, val, ", ");
            while (it.next()) |u| {
                if (cfg.open_xiaoai_server_count < config_mod.MAX_SERVERS) {
                    cfg.open_xiaoai_servers_buf[cfg.open_xiaoai_server_count] = u;
                    cfg.open_xiaoai_server_count += 1;
                }
            }
        } else if (std.mem.eql(u8, k, "switch")) cfg.switch_mode = isTruthy(val)
        else if (std.mem.eql(u8, k, "switch_keywords")) cfg.switch_keywords = val
        else if (std.mem.eql(u8, k, "voiceprint_enabled")) cfg.voiceprint_enabled = isTruthy(val)
        else if (std.mem.eql(u8, k, "voiceprint_threshold")) cfg.voiceprint_threshold = std.fmt.parseFloat(f32, val) catch cfg.voiceprint_threshold
        else if (std.mem.eql(u8, k, "voiceprint_auto_prompt")) cfg.voiceprint_auto_prompt = isTruthy(val)
        else if (std.mem.eql(u8, k, "web_port")) cfg.web_port = std.fmt.parseInt(u16, val, 10) catch cfg.web_port
        else if (std.mem.eql(u8, k, "web_password")) cfg.web_password = val;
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

    // 写盘保存
    const path = cfg_path_buf[0..cfg_path_len];
    if (std.Io.Dir.cwd().createFile(io, path, .{ .truncate = true })) |f| {
        defer f.close(io);
        f.writeStreamingAll(io, serialized) catch {};
    } else |_| {}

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
        if (std.mem.eql(u8, k, "name")) name = urlDecodeInto(v, &name_buf) catch ""
        else if (std.mem.eql(u8, k, "group")) group_s = urlDecodeInto(v, &group_buf) catch "unknown"
        else if (std.mem.eql(u8, k, "prompt")) prompt = urlDecodeInto(v, &prompt_buf) catch "";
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

    return std.fmt.bufPrint(
        out,
        "{{\"ok\":true,\"name\":\"{s}\",\"group\":\"{s}\",\"group_zh\":\"{s}\"," ++
            "\"acoustic_group_zh\":\"{s}\",\"f0_hz\":{d:.1},\"elderly_score\":{d:.2},\"samples\":{d}}}",
        .{
            p.name(),
            p.group.code(),
            p.group.zhLabel(),
            feat.acoustic_group.zhLabel(),
            feat.f0_median_hz,
            feat.elderly_score,
            p.sample_count,
        },
    ) catch "{\"ok\":true}";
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
// 内嵌局域网单页中文 Web UI（零外部 CDN，手机/桌面自适应）
// ---------------------------------------------------------------------------

pub const INDEX_HTML =
    \\<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">
    \\<meta name="viewport" content="width=device-width,initial-scale=1">
    \\<title>xiaoai-zig · LX06 音箱控制台</title>
    \\<style>
    \\:root{--bg:#0f172a;--card:#1e293b;--bd:#334155;--tx:#e2e8f0;--mut:#94a3b8;--pri:#38bdf8;--ok:#34d399;--warn:#fbbf24;--err:#f87171}
    \\*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--tx);font:14px/1.5 -apple-system,BlinkMacSystemFont,"PingFang SC",sans-serif}
    \\.wrap{max-width:880px;margin:0 auto;padding:16px}
    \\header{display:flex;justify-content:space-between;align-items:center;margin-bottom:14px;flex-wrap:wrap;gap:8px}
    \\h1{margin:0;font-size:19px}small{color:var(--mut)}
    \\.tabs{display:flex;gap:8px;margin-bottom:14px;flex-wrap:wrap}
    \\.tab{padding:8px 14px;border:1px solid var(--bd);background:var(--card);color:var(--tx);border-radius:8px;cursor:pointer}
    \\.tab.on{background:var(--pri);color:#0f172a;border-color:var(--pri);font-weight:600}
    \\.pane{display:none}.pane.on{display:block}
    \\.card{background:var(--card);border:1px solid var(--bd);border-radius:12px;padding:16px;margin-bottom:14px}
    \\.card h2{margin:0 0 12px;font-size:15px;color:#f8fafc}
    \\.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:10px}
    \\.stat{background:#0f172a;border:1px solid var(--bd);border-radius:8px;padding:10px}
    \\.stat .k{font-size:12px;color:var(--mut)}.stat .v{font-size:18px;font-weight:700;margin-top:2px}
    \\.row{display:grid;grid-template-columns:1fr 1fr;gap:10px}@media(max-width:640px){.row{grid-template-columns:1fr}}
    \\label{display:block;font-size:12px;color:var(--mut);margin:8px 0 4px}
    \\input,select,textarea{width:100%;padding:8px 10px;border-radius:8px;border:1px solid var(--bd);background:#0f172a;color:var(--tx);font:inherit}
    \\textarea{min-height:66px;resize:vertical}
    \\.btn{padding:9px 14px;border:0;border-radius:8px;cursor:pointer;font-weight:600;background:var(--pri);color:#0f172a}
    \\.btn.sec{background:#334155;color:var(--tx)}.btn.ok{background:var(--ok);color:#052e16}.btn.err{background:var(--err);color:#450a0a}
    \\.btn:disabled{opacity:.5;cursor:not-allowed}
    \\.btns{display:flex;gap:8px;flex-wrap:wrap;margin-top:12px}
    \\.tag{display:inline-block;padding:2px 8px;border-radius:99px;font-size:12px;background:#334155;margin-left:6px}
    \\.tag.child{background:#f59e0b33;color:#fbbf24}.tag.elderly{background:#a78bfa33;color:#c4b5fd}
    \\.tag.adult_female{background:#f472b633;color:#f9a8d4}.tag.adult_male{background:#38bdf833;color:#7dd3fc}
    \\table{width:100%;border-collapse:collapse;font-size:13px}th,td{padding:8px;border-bottom:1px solid var(--bd);text-align:left}
    \\.msg{padding:10px 12px;border-radius:8px;margin-top:10px;display:none}.msg.ok{display:block;background:#064e3b;color:#a7f3d0}.msg.err{display:block;background:#7f1d1d;color:#fecaca}
    \\.bar{height:8px;background:#0f172a;border-radius:4px;overflow:hidden;margin-top:4px}.bar>i{display:block;height:100%;background:var(--pri)}
    \\</style></head><body><div class="wrap">
    \\<header><div><h1>xiaoai-zig · LX06 6麦音箱控制台</h1><small id="ver">连接中...</small></div>
    \\<div class="btns" style="margin:0"><button class="btn sec" onclick="setToken()">口令</button><button class="btn sec" onclick="loadAll()">刷新</button></div></header>
    \\<div class="tabs">
    \\<button class="tab on" onclick="sw(0,this)">实时监控</button>
    \\<button class="tab" onclick="sw(1,this)">声纹与老人/小孩识别</button>
    \\<button class="tab" onclick="sw(2,this)">大模型与音频配置</button>
    \\</div>
    \\<div id="p0" class="pane on">
    \\<div class="card"><h2>当前识别到的说话人（自动同步给大模型）</h2>
    \\<div id="spk" style="font-size:16px;font-weight:600">等待唤醒或测试...</div>
    \\<div id="spkPrompt" style="margin-top:6px;color:var(--mut);font-size:13px"></div></div>
    \\<div class="card"><h2>6 麦 DSP 与 Zipformer KWS 实时遥测</h2><div class="grid">
    \\<div class="stat"><div class="k">声源方位 (0..11)</div><div class="v" id="st_dir">-</div></div>
    \\<div class="stat"><div class="k">抗电视心形零点</div><div class="v" id="st_tv">-</div></div>
    \\<div class="stat"><div class="k">音频丢包 Overruns</div><div class="v" id="st_ov">-</div></div>
    \\<div class="stat"><div class="k">AEC 抑制 / AGC</div><div class="v" id="st_aec">-</div></div>
    \\<div class="stat"><div class="k">最近唤醒词</div><div class="v" id="st_wake">-</div></div>
    \\<div class="stat"><div class="k">已注册家庭声纹</div><div class="v" id="st_vp">-</div></div>
    \\</div><div class="btns">
    \\<button class="btn sec" onclick="act('led_test')">灯环测试</button>
    \\<button class="btn sec" onclick="act('reload')">热重载配置</button>
    \\<button class="btn err" onclick="act('restore_native')">熄灯/让位原生小爱</button>
    \\</div><div id="m0" class="msg"></div></div></div>
    \\<div id="p1" class="pane">
    \\<div class="card"><h2>录入家庭成员声纹（直接用音箱 6 麦波束录制 3 秒）</h2>
    \\<div class="row">
    \\<div><label>成员称呼（同名再录自动多样本融合）</label><input id="vp_name" placeholder="例如：爷爷 / 小明 / 妈妈"></div>
    \\<div><label>人群身份（供模型自动切换老人/儿童回复风格）</label>
    \\<select id="vp_group"><option value="unknown">自动声学识别（推荐）</option>
    \\<option value="child">小孩 / 儿童</option><option value="elderly">老人 / 长辈</option>
    \\<option value="adult_female">成年女性</option><option value="adult_male">成年男性</option></select></div></div>
    \\<label>专属人设提示词（选填，大模型认出该成员后自动遵循）</label>
    \\<input id="vp_prompt" placeholder="例如：喜欢听京剧和天气预报，说话慢一点；或：今年6岁喜欢恐龙故事">
    \\<div class="btns">
    \\<button class="btn ok" id="btnEnr" onclick="enroll()">🎙 开始录制 3 秒并注册</button>
    \\<button class="btn" id="btnTst" onclick="testVp()">🧪 2 秒现场识别测试</button>
    \\</div><div id="m1" class="msg"></div><div id="tstRes" style="margin-top:10px"></div></div>
    \\<div class="card"><h2>已注册家庭声纹档案（最多 16 人）</h2>
    \\<table><thead><tr><th>成员</th><th>人群</th><th>基频 F0</th><th>样本</th><th>专属提示</th><th>操作</th></tr></thead>
    \\<tbody id="vpList"></tbody></table></div></div>
    \\<div id="p2" class="pane"><form id="cf" onsubmit="saveCfg(event)">
    \\<div class="card"><h2>豆包 O2 实时语音大模型</h2><div class="row">
    \\<div><label>火山 X-Api-Key</label><input name="api_key" type="password" placeholder="填写后启用豆包实时对话"></div>
    \\<div><label>音色 Speaker</label><input name="voice"></div>
    \\<div><label>助手称呼</label><input name="bot_name"></div>
    \\<div><label>联网搜索 API Key（选填）</label><input name="websearch_api_key" type="password"></div>
    \\</div><label>基础人设 System Role</label><textarea name="system_role"></textarea>
    \\<label>说话风格 Speaking Style</label><input name="speaking_style"></div>
    \\<div class="card"><h2>自定义唤醒词（写入 config.ini，保存即热生效，免重启）</h2>
    \\<small style="color:var(--mut)">每行一条或用分号 ; 分隔；留空使用默认「豆包豆包」。中文写 <b>词名=带声调拼音</b>（自动生成儿童/老人轻声变体），英文写 CMU 音素；自动保留 6 条退出指令。</small>
    \\<div class="btns" style="margin:8px 0">
    \\<button type="button" class="btn sec" style="padding:5px 10px;font-size:12px" onclick="addKw('豆包豆包=dou4 bao1 dou4 bao1')">+ 豆包豆包</button>
    \\<button type="button" class="btn sec" style="padding:5px 10px;font-size:12px" onclick="addKw('小智小智=xiao3 zhi4 xiao3 zhi4')">+ 小智小智</button>
    \\<button type="button" class="btn sec" style="padding:5px 10px;font-size:12px" onclick="addKw('你好小美=ni3 hao3 xiao3 mei3')">+ 你好小美</button>
    \\<button type="button" class="btn sec" style="padding:5px 10px;font-size:12px" onclick="addKw('你好贾维斯=ni3 hao3 jia3 wei2 si1')">+ 你好贾维斯</button>
    \\<button type="button" class="btn sec" style="padding:5px 10px;font-size:12px" onclick="addKw('HH EY1 S IH1 R IY0 :2.2 #0.15 @HEY_SIRI')">+ Hey Siri</button>
    \\<button type="button" class="btn sec" style="padding:5px 10px;font-size:12px" onclick="clrKw()">恢复默认</button>
    \\</div>
    \\<textarea name="keywords" id="kwBox" placeholder="例如：\n小智小智=xiao3 zhi4 xiao3 zhi4\n豆包豆包=dou4 bao1 dou4 bao1"></textarea>
    \\</div>
    \\<div class="card"><h2>6 麦唤醒、声纹与音频增益</h2><div class="row">
    \\<div><label>麦克风增益 s32_shift (14=原厂, 13=儿童/远场推荐, 12=极高)</label><input name="s32_shift" type="number" min="8" max="16"></div>
    \\<div><label>播放音量增益 playback_gain (0.1~3.0)</label><input name="playback_gain" type="number" step="0.05" min="0.1" max="3.0"></div>
    \\<div><label>唤醒阈值 kws_threshold (0.05~0.50)</label><input name="kws_threshold" type="number" step="0.01"></div>
    \\<div><label>声纹匹配阈值 voiceprint_threshold (0.50~0.95)</label><input name="voiceprint_threshold" type="number" step="0.01"></div>
    \\<div><label>唤醒应答词 say_hello</label><input name="say_hello"></div>
    \\<div><label>KWS 因果 AGC / 声纹开关 / 自动注入大模型</label>
    \\<div style="display:flex;gap:12px;padding-top:6px">
    \\<label style="margin:0"><input type="checkbox" name="kws_agc" style="width:auto"> AGC</label>
    \\<label style="margin:0"><input type="checkbox" name="voiceprint_enabled" style="width:auto"> 声纹</label>
    \\<label style="margin:0"><input type="checkbox" name="voiceprint_auto_prompt" style="width:auto"> 自动注入</label>
    \\</div></div></div></div>
    \\<div class="card"><h2>open-xiaoai 与网页后台</h2><div class="row">
    \\<div><label>open-xiaoai 服务端列表（逗号分隔）</label><input name="servers" placeholder="ws://192.168.1.10:4399"></div>
    \\<div><label>多服务切换词</label><input name="switch_keywords"></div>
    \\<div><label>网页访问口令（留空免密）</label><input name="web_password" type="password"></div>
    \\<div><label>网页端口（重启生效）</label><input name="web_port" type="number"></div>
    \\</div><div class="btns"><button class="btn ok" type="submit">保存配置并热生效</button></div>
    \\<div id="m2" class="msg"></div></div></form></div></div>
    \\<script>
    \\const $=id=>document.getElementById(id);
    \\const esc=s=>String(s||'').replace(/[&<>"]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));
    \\let tok=localStorage.getItem('x_tok')||'';
    \\function sw(i,b){document.querySelectorAll('.pane').forEach((p,k)=>p.classList.toggle('on',k===i));document.querySelectorAll('.tab').forEach(t=>t.classList.remove('on'));b.classList.add('on')}
    \\function msg(id,txt,ok){const e=$(id);e.textContent=txt;e.className='msg '+(ok?'ok':'err')}
    \\function setToken(){const v=prompt('请输入网页访问口令（留空清除）',tok);if(v!==null){tok=v;localStorage.setItem('x_tok',v);loadAll()}}
    \\async function api(u,body){const opt={method:body?'POST':'GET',headers:{'X-Auth-Token':tok}};if(body){opt.headers['Content-Type']='application/x-www-form-urlencoded';opt.body=new URLSearchParams(body)}
    \\const r=await fetch(u,opt);const j=await r.json();if(r.status===401){setToken();throw 'auth'}return j}
    \\async function loadStatus(){try{const s=await api('/api/status');$('ver').textContent='v'+s.version+(s.recording?' · 正在录音...':' · 运行正常');
    \\$('st_dir').textContent=s.dir*30+'° (#'+s.dir+')';$('st_tv').textContent=s.tv_mode?'已开启':'静音/常规';
    \\$('st_ov').textContent=s.overruns;$('st_aec').textContent=s.aec_db+' dB / '+s.agc_gain+'x';
    \\$('st_wake').textContent=s.last_wake?(s.last_wake+' ('+s.last_wake_score+')'):'暂无';$('st_vp').textContent=s.voiceprint_count+' 人';
    \\const sp=s.speaker;if(sp&&sp.f0_hz>0){$('spk').innerHTML=(sp.registered?('家庭成员：'+esc(sp.name)):'未注册访客')+'<span class="tag '+esc(sp.group)+'">'+esc(sp.group_zh)+'</span>'
    \\+' <small style="font-weight:400">F0='+sp.f0_hz+'Hz'+(sp.registered?(' · 相似度='+sp.similarity):(' · 老龄指数='+sp.elderly_score))+'</small>';
    \\$('spkPrompt').textContent=sp.prompt||'（未触发特定人群人设注入）'}}catch(e){}}
    \\async function loadCfg(){try{const r=await api('/api/config');const c=r.config;const f=$('cf');
    \\for(const k in c){const el=f.elements[k];if(!el)continue;if(el.type==='checkbox')el.checked=!!c[k];
    \\else if(k==='keywords')el.value=(c[k]||'').split(';').map(x=>x.trim()).filter(Boolean).join('\n');
    \\else el.value=c[k]??''}}catch(e){}}
    \\function addKw(line){const b=$('kwBox');const cur=b.value.split(/\n|;/).map(x=>x.trim()).filter(Boolean);if(!cur.includes(line))cur.push(line);b.value=cur.join('\n')}
    \\function clrKw(){$('kwBox').value=''}
    \\async function saveCfg(ev){ev.preventDefault();const f=$('cf');const d={};
    \\for(const el of f.elements){if(!el.name)continue;d[el.name]=el.type==='checkbox'?(el.checked?'true':'false'):el.value}
    \\try{const r=await api('/api/config',d);msg('m2',r.ok?('已保存至 '+r.saved_to+' 并热生效'):('保存失败：'+r.error),r.ok);if(r.ok&&d.web_password!==undefined){tok=d.web_password;localStorage.setItem('x_tok',tok)}}catch(e){msg('m2','请求失败',false)}}
    \\async function loadVp(){try{const r=await api('/api/voiceprints');const tb=$('vpList');tb.innerHTML='';
    \\if(!r.profiles.length){tb.innerHTML='<tr><td colspan="6" style="color:var(--mut)">尚未录入家庭声纹（仍可自动零样本识别老人/小孩）</td></tr>';return}
    \\for(const p of r.profiles){const tr=document.createElement('tr');
    \\tr.innerHTML='<td><b>'+esc(p.name)+'</b></td><td><span class="tag '+esc(p.group)+'">'+esc(p.group_zh)+'</span></td><td>'+p.f0_hz+' Hz</td><td>'+p.samples+'</td><td>'+esc(p.prompt||'-')+'</td><td><button class="btn err" style="padding:4px 8px;font-size:12px" data-n="'+esc(p.name)+'">删除</button></td>';
    \\tr.querySelector('button').onclick=e=>delVp(e.target.dataset.n);tb.appendChild(tr)}}catch(e){}}
    \\async function enroll(){const n=$('vp_name').value.trim();if(!n){msg('m1','请先填写成员称呼',false);return}
    \\$('btnEnr').disabled=true;msg('m1','请现在对着音箱清晰说话 3 秒（例如：豆包豆包，今天天气怎么样）...',true);
    \\try{const r=await api('/api/voiceprints/enroll',{name:n,group:$('vp_group').value,prompt:$('vp_prompt').value.trim()});
    \\msg('m1',r.ok?('注册成功！'+r.name+'（'+r.group_zh+'，F0='+r.f0_hz+'Hz，累计 '+r.samples+' 次样本）'):('失败：'+r.error),r.ok);loadVp();loadStatus()}catch(e){msg('m1','录制请求异常',false)}finally{$('btnEnr').disabled=false}}
    \\async function testVp(){$('btnTst').disabled=true;msg('m1','请现在对着音箱说句话（录制 2 秒）...',true);
    \\try{const r=await api('/api/voiceprints/test',{go:'1'});
    \\if(!r.ok){msg('m1','测试失败：'+r.error,false);return}
    \\msg('m1','识别完成：'+(r.registered?('命中「'+r.name+'」'):'未注册访客')+' · 人群='+r.group_zh+' (F0='+r.f0_hz+'Hz)',true);
    \\let h='<div style="font-size:13px;color:var(--mut)">注入大模型提示：'+esc(r.prompt||'无')+'</div>';
    \\for(const s of r.scores){const pct=Math.max(0,Math.min(100,Math.round(s.score*100)));h+='<div style="margin-top:6px">'+esc(s.name)+' ('+esc(s.group_zh)+') : <b>'+s.score+'</b><div class="bar"><i style="width:'+pct+'%"></i></div></div>'}
    \\$('tstRes').innerHTML=h;loadStatus()}catch(e){msg('m1','测试请求异常',false)}finally{$('btnTst').disabled=false}}
    \\async function delVp(n){if(!confirm('确定删除成员「'+n+'」？'))return;await api('/api/voiceprints/delete',{name:n});loadVp();loadStatus()}
    \\async function act(c){const r=await api('/api/action',{cmd:c});msg('m0',r.msg||r.error,r.ok)}
    \\function loadAll(){loadStatus();loadCfg();loadVp()}
    \\loadAll();setInterval(loadStatus,3000);
    \\</script></body></html>
;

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
    try std.testing.expect(std.mem.indexOf(u8, cjson, "\"web_port\":8080") != null);

    const vjson = try buildVoiceprintsJson(io, &st, &buf);
    try std.testing.expectEqualStrings("{\"ok\":true,\"profiles\":[]}", vjson);
}
