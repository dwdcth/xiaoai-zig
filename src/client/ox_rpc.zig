//! open-xiaoai RPC 服务端角色接线（Round 2 任务书 §3）。
//!
//! `Bridge` 挂到 `ox_conn.Conn.request_sink` 后，9 个客户端 command 走真实执行
//! （audit §2.5 全表）：
//!   - `get_version` / 未知命令 → 委托 `open_xiaoai.dispatchRequest`（纯编码路径）
//!   - `run_shell` → `ox_shell.ShellRunner` 异步提交（**不在读循环内同步等待**，
//!     audit §2.4 行 123 死锁警告），完成事件由 `Bridge.pump` 组装 Response 回发
//!   - `stop_tts` → `stopTtsShell`（杀 tts/miplayer 进程组）+ 有管理中播放时追加
//!     `STOP_TTS_SYSTEM_SCRIPT`（audit §2.5 行 133）+ 本地 `AplayPlayer.interrupt`
//!     并存
//!   - `start_play`/`stop_play` → `ox_media.PlayFrameQueue` 启停 + AplayPlayer 控制
//!   - `start_recording`/`stop_recording` → `ox_media.RecordUplink` 启停
//!     （stop 时冲尾帧）
//!   - `continue_dialog`/`finish_dialog` → noop 后端直接 code=0（audit §2.5 行
//!     138-139：仅 usock 模式有意义）
//!
//! Response 形态与 `dispatchRequest` 输出同构（`{"Response":{"id":...,"data":...}}`）。

const std = @import("std");
const ox = @import("open_xiaoai.zig");
const ox_conn = @import("ox_conn.zig");
const ox_shell = @import("ox_shell.zig");
const ox_media = @import("ox_media.zig");
const lx06 = @import("../system/lx06.zig");

pub const Bridge = struct {
    io: std.Io,
    gpa: std.mem.Allocator,
    /// run_shell 是否真起子进程（false = 委托 dispatchRequest 空回显，供无副作用测试）。
    exec_shell: bool = true,
    /// 本地播放器（可选挂载；stop_tts/stop_play 时与 shell 侧并存打断）。
    aplay: ?*lx06.AplayPlayer = null,

    runner: ox_shell.ShellRunner,
    play_queue: ox_media.PlayFrameQueue = .{},
    record: ox_media.RecordUplink = .{},
    recording: bool = false,
    playing: bool = false,

    /// 测试观察：最近一次收到的媒体动作。
    last_action: ?ox.RpcAction = null,
    /// 测试观察：stop_tts 杀掉的 tts 任务数。
    last_stop_tts_killed: usize = 0,
    /// 测试观察：stop_tts 是否追加了系统停播脚本。
    last_stop_tts_system: bool = false,

    pub fn init(io: std.Io, gpa: std.mem.Allocator) Bridge {
        return .{ .io = io, .gpa = gpa, .runner = ox_shell.ShellRunner.init(io, gpa) };
    }

    pub fn deinit(self: *Bridge) void {
        self.runner.deinit();
        self.play_queue.deinit(self.gpa);
    }

    /// 挂载到连接（此后入站 Request 全权由 Bridge 处理并回复）。
    pub fn attach(self: *Bridge, conn: *ox_conn.Conn) void {
        conn.request_sink_ctx = @ptrCast(self);
        conn.request_sink = onRequestTrampoline;
    }

    /// 主循环每轮调用：推进异步 shell 完成事件并回发 Response。
    /// **不得**在 request_sink 回调内调用（读循环重入，audit §2.4 行 123）。
    /// 内部派生脚本（`<id>-sys`，ShellCompletion.internal）静默丢弃。
    pub fn pump(self: *Bridge, conn: *ox_conn.Conn) void {
        while (self.runner.pump()) |c| {
            if (c.internal) continue; // 内部脚本不回包（服务端曾容忍丢弃并打日志）
            self.sendShellResponse(conn, c) catch |err| {
                // 发送失败 = 连接已断；丢弃完成事件（pending 已由 conn 侧清理）
                std.log.debug("ox_rpc: shell response send failed: {s}", .{@errorName(err)});
                return;
            };
        }
    }

    fn onRequestTrampoline(ctx: *anyopaque, conn: *ox_conn.Conn, req_json: []const u8) void {
        const self: *Bridge = @ptrCast(@alignCast(ctx));
        self.onRequest(conn, req_json);
    }

    /// 入站 Request 分派（同步返回；run_shell 只提交不等待）。
    pub fn onRequest(self: *Bridge, conn: *ox_conn.Conn, req_json: []const u8) void {
        self.onRequestInner(conn, req_json) catch |err| {
            // 兜底：出错也回 code=-1（audit §2.3 行 105 handler 出错语义）
            const id = ox_conn.jsonStringField(req_json, "id") orelse "";
            var buf: [256]u8 = undefined;
            var msg_buf: [128]u8 = undefined;
            const msg = std.fmt.bufPrint(&msg_buf, "{s}", .{@errorName(err)}) catch "internal error";
            const resp = ox.encodeResponseErr(id, msg, &buf) catch return;
            conn.sendText(resp) catch {};
        };
    }

    fn onRequestInner(self: *Bridge, conn: *ox_conn.Conn, req_json: []const u8) !void {
        const cmd = ox_conn.jsonStringField(req_json, "command") orelse "";
        const id = ox_conn.jsonStringField(req_json, "id") orelse "";

        // 纯编码路径：get_version 与未知命令（audit §2.5 行 141 not found）
        if (std.mem.eql(u8, cmd, "get_version") or
            (!std.mem.eql(u8, cmd, "run_shell") and !isMediaCommand(cmd)))
        {
            var r = try ox.dispatchRequest(null, req_json, self.gpa);
            defer r.deinit(self.gpa);
            try conn.sendText(r.response_json);
            return;
        }

        if (std.mem.eql(u8, cmd, "run_shell")) {
            if (!self.exec_shell) {
                // 无副作用模式（与 dispatchRequest(io=null) 同构）
                var r = try ox.dispatchRequest(null, req_json, self.gpa);
                defer r.deinit(self.gpa);
                try conn.sendText(r.response_json);
                return;
            }
            const raw = ox_conn.jsonStringField(req_json, "payload") orelse "";
            if (raw.len == 0) {
                var buf: [256]u8 = undefined;
                try conn.sendText(try ox.encodeResponseErr(id, "empty script", &buf));
                return;
            }
            // 反转义（二阶段只读检查 #2）：jsonStringField 只跳过转义序列不
            // 还原（返回切片保留字面 `\n`/`\"` 两字符），脚本须还原真实字节
            // 再送 /bin/sh -c——否则 player_play_url '{"url":...}' 的内嵌转义
            // 引号会带字面反斜杠进 shell。转义恒不扩张：常规脚本走栈缓冲零
            // 分配，超长（>1KB）脚本退堆兜底。
            var sbuf: [1024]u8 = undefined;
            var heap: ?[]u8 = null;
            defer {
                if (heap) |h| self.gpa.free(h);
            }
            const script: []const u8 = unescapeJson(&sbuf, raw) orelse blk: {
                const hb = try self.gpa.alloc(u8, raw.len);
                heap = hb;
                break :blk hb[0..unescapeInto(hb, raw)];
            };
            // 异步提交：先登记再返回（audit §2.4 行 123：读循环内绝不等待）
            _ = try self.runner.submit(id, script, null);
            return;
        }

        // ---- 媒体命令（同步执行 + 立即 code=0，audit §2.5 行 134-139）----
        var resp_buf: [128]u8 = undefined;
        if (std.mem.eql(u8, cmd, "stop_tts")) {
            const had_tts = self.runner.hasTtsActive();
            self.last_stop_tts_killed = ox_shell.stopTtsShell(&self.runner);
            self.last_stop_tts_system = had_tts and self.exec_shell;
            if (self.last_stop_tts_system) {
                // 有管理中的播放才追加系统停播（audit §2.5 行 133 + §8.5）。
                // 契约「一 id 一 Response」：系统停播脚本以派生 id（<id>-sys）
                // 经 submitInternal 静默提交——完成不回发 Response，不再与
                // 下方 stop_tts 本体的 encodeResponseOk(id) 撞车。id 过长放
                // 不下派生缓冲时放弃系统停播脚本（本地杀进程已生效，仅缺
                // 系统侧轻打断）。
                var sys_id_buf: [42]u8 = undefined;
                if (std.fmt.bufPrint(&sys_id_buf, "{s}-sys", .{id})) |sys_id| {
                    _ = try self.runner.submitInternal(sys_id, ox_shell.STOP_TTS_SYSTEM_SCRIPT);
                } else |_| {
                    std.log.debug("ox_rpc: stop_tts id 过长（{d}B），放弃系统停播脚本", .{id.len});
                }
            }
            // 与本地 AplayPlayer.interrupt 并存
            if (self.aplay) |p| _ = p.interrupt();
            self.last_action = .stop_tts;
            try conn.sendText(try ox.encodeResponseOk(id, &resp_buf));
            return;
        }
        if (std.mem.eql(u8, cmd, "start_play")) {
            self.playing = true;
            if (self.aplay) |p| p.playing.store(true, .release);
            self.last_action = .{ .start_play = parseAudioConfigFromJson(req_json, 24000) };
            try conn.sendText(try ox.encodeResponseOk(id, &resp_buf));
            return;
        }
        if (std.mem.eql(u8, cmd, "stop_play")) {
            self.playing = false;
            self.play_queue.deinit(self.gpa); // 丢弃未播帧
            if (self.aplay) |p| _ = p.interrupt();
            self.last_action = .stop_play;
            try conn.sendText(try ox.encodeResponseOk(id, &resp_buf));
            return;
        }
        if (std.mem.eql(u8, cmd, "start_recording")) {
            self.recording = true;
            self.last_action = .{ .start_recording = parseAudioConfigFromJson(req_json, 16000) };
            try conn.sendText(try ox.encodeResponseOk(id, &resp_buf));
            return;
        }
        if (std.mem.eql(u8, cmd, "stop_recording")) {
            self.recording = false;
            self.last_action = .stop_recording;
            // 尾帧冲刷由上层在下一轮 record flush 时机处理（此处只翻状态位）
            try conn.sendText(try ox.encodeResponseOk(id, &resp_buf));
            return;
        }
        if (std.mem.eql(u8, cmd, "continue_dialog") or std.mem.eql(u8, cmd, "finish_dialog")) {
            // noop 后端：仅 usock 模式有意义（audit §2.5 行 138-139）
            self.last_action = if (std.mem.eql(u8, cmd, "continue_dialog")) .continue_dialog else .finish_dialog;
            try conn.sendText(try ox.encodeResponseOk(id, &resp_buf));
            return;
        }
        unreachable; // isMediaCommand 已覆盖
    }

    /// run_shell 完成事件 → Response（与 dispatchRequest 的 run_shell 输出同构：
    /// `{"Response":{"id":...,"data":{"stdout":...,"stderr":...,"exit_code":N}}}`）。
    fn sendShellResponse(self: *Bridge, conn: *ox_conn.Conn, c: ox_shell.ShellCompletion) !void {
        var out: std.ArrayList(u8) = .empty;
        defer out.deinit(self.gpa);
        try out.appendSlice(self.gpa, "{\"Response\":{\"id\":\"");
        try out.appendSlice(self.gpa, c.id);
        try out.appendSlice(self.gpa, "\",\"data\":{\"stdout\":");
        try appendJsonEscaped(&out, self.gpa, c.stdout);
        try out.appendSlice(self.gpa, ",\"stderr\":");
        try appendJsonEscaped(&out, self.gpa, c.stderr);
        // Zig 格式串里 `}}` 转义为字面 `}`：data/Response/根三层闭合需 3 个
        // `}`（6 个花括号字符）。此前只写 4 字符（2 个 `}`）——输出 JSON 在
        // exit_code 后截断，server-go json.Unmarshal 报 "unexpected end of
        // JSON input"（mock 只做子串断言所以单测从没抓到）。
        try out.print(self.gpa, ",\"exit_code\":{d}}}}}}}", .{c.exit_code});
        try conn.sendText(out.items);
    }
};

fn isMediaCommand(cmd: []const u8) bool {
    const media_cmds = [_][]const u8{
        "stop_tts",       "start_play",      "stop_play",     "start_recording",
        "stop_recording", "continue_dialog", "finish_dialog",
    };
    for (media_cmds) |m| {
        if (std.mem.eql(u8, cmd, m)) return true;
    }
    return false;
}

/// 从请求 JSON 的 payload 提取 AudioConfig（零依赖复刻 open_xiaoai.parseAudioConfig
/// 语义；这里只看得到原始 req JSON 而非解析后的 Value）。
fn parseAudioConfigFromJson(req_json: []const u8, default_rate: u32) ox.AudioConfig {
    var ac = ox.AudioConfig{ .sample_rate = default_rate };
    // 粗提取数字字段（payload 里非负整数）
    const fields = [_]struct { key: []const u8, set: enum { ch, bits, rate, period, buf } }{
        .{ .key = "channels", .set = .ch },
        .{ .key = "bits_per_sample", .set = .bits },
        .{ .key = "sample_rate", .set = .rate },
        .{ .key = "period_size", .set = .period },
        .{ .key = "buffer_size", .set = .buf },
    };
    for (fields) |f| {
        var kb: [32]u8 = undefined;
        const pat = std.fmt.bufPrint(&kb, "\"{s}\":", .{f.key}) catch continue;
        const p = std.mem.indexOf(u8, req_json, pat) orelse continue;
        var j = p + pat.len;
        while (j < req_json.len and (req_json[j] == ' ' or req_json[j] == '\t')) : (j += 1) {}
        const start = j;
        while (j < req_json.len and req_json[j] >= '0' and req_json[j] <= '9') : (j += 1) {}
        if (j == start) continue;
        const v = std.fmt.parseInt(u32, req_json[start..j], 10) catch continue;
        if (v == 0) continue;
        switch (f.set) {
            .ch => ac.channels = @intCast(v),
            .bits => ac.bits_per_sample = @intCast(v),
            .rate => ac.sample_rate = v,
            .period => ac.period_size = v,
            .buf => ac.buffer_size = v,
        }
    }
    return ac;
}

/// JSON 字符串转义追加（与 open_xiaoai.appendJsonEscaped 同构；后者为私有 fn）。
fn appendJsonEscaped(list: *std.ArrayList(u8), gpa: std.mem.Allocator, s: []const u8) !void {
    try list.append(gpa, '"');
    for (s) |c| {
        switch (c) {
            '"' => try list.appendSlice(gpa, "\\\""),
            '\\' => try list.appendSlice(gpa, "\\\\"),
            '\n' => try list.appendSlice(gpa, "\\n"),
            '\r' => try list.appendSlice(gpa, "\\r"),
            '\t' => try list.appendSlice(gpa, "\\t"),
            else => if (c < 0x20) try list.print(gpa, "\\u{x:0>4}", .{c}) else try list.append(gpa, c),
        }
    }
    try list.append(gpa, '"');
}

/// JSON 字符串字面量反转义：`jsonStringField` 只跳过转义序列不还原，返回
/// 切片保留字面 `\n`/`\"` 两字符——本函数补上还原。覆盖 `\" \\ \/ \b \f
/// \n \r \t \uXXXX`（含 UTF-16 代理对合并；未配对代理按 U+FFFD）；未知
/// 转义与孤立尾部 `\` 原样保留（shell 脚本里另有意图的反斜杠写法不误伤）。
/// 转义恒不扩张：输出长度 ≤ 输入长度。`buf.len < s.len` 时返回 null
/// （放不下，调用方退堆兜底）。
fn unescapeJson(buf: []u8, s: []const u8) ?[]const u8 {
    if (buf.len < s.len) return null;
    return buf[0..unescapeInto(buf, s)];
}

fn unescapeInto(buf: []u8, s: []const u8) usize {
    var w: usize = 0;
    var r: usize = 0;
    while (r < s.len) {
        const c = s[r];
        if (c != '\\' or r + 1 >= s.len) { // 孤立尾部 '\' 原样保留
            buf[w] = c;
            w += 1;
            r += 1;
            continue;
        }
        r += 1; // 消费转义符 '\'，s[r] 为被转义字符
        switch (s[r]) {
            '"', '\\', '/' => {
                buf[w] = s[r];
                w += 1;
                r += 1;
            },
            'b' => {
                buf[w] = 0x08;
                w += 1;
                r += 1;
            },
            'f' => {
                buf[w] = 0x0C;
                w += 1;
                r += 1;
            },
            'n' => {
                buf[w] = '\n';
                w += 1;
                r += 1;
            },
            'r' => {
                buf[w] = '\r';
                w += 1;
                r += 1;
            },
            't' => {
                buf[w] = '\t';
                w += 1;
                r += 1;
            },
            'u' => {
                // \uXXXX：4 位十六进制；高代理后跟 \uDC00-DFFF 时合并为
                // 4 字节 UTF-8；残缺/非法十六进制原样保留（'\' + 'u'）。
                if (r + 5 <= s.len) {
                    if (std.fmt.parseInt(u16, s[r + 1 .. r + 5], 16)) |cp| {
                        if (tryPairSurrogate(s, r + 5, cp)) |lo| {
                            appendUtf8(buf, &w, 0x10000 + (@as(u21, cp - 0xD800) << 10) + (lo - 0xDC00));
                            r += 11; // 两个 \uXXXX 共 12 字节（首 '\' 已消费）
                            continue;
                        }
                        if (cp >= 0xD800 and cp <= 0xDFFF) {
                            appendUtf8(buf, &w, 0xFFFD); // 未配对代理：替换字符
                            r += 5;
                            continue;
                        }
                        appendUtf8(buf, &w, cp);
                        r += 5;
                        continue;
                    } else |_| {}
                }
                buf[w] = '\\';
                buf[w + 1] = 'u';
                w += 2;
                r += 1;
            },
            else => { // 未知转义：原样保留（'\' + 字符）
                buf[w] = '\\';
                buf[w + 1] = s[r];
                w += 2;
                r += 1;
            },
        }
    }
    return w;
}

/// `\uXXXX`（高代理）后紧跟 `\uDC00-DFFF`（低代理）时返回低代理值。
fn tryPairSurrogate(s: []const u8, pos: usize, hi: u16) ?u16 {
    if (hi < 0xD800 or hi > 0xDBFF) return null;
    if (pos + 6 > s.len) return null;
    if (s[pos] != '\\' or s[pos + 1] != 'u') return null;
    const lo = std.fmt.parseInt(u16, s[pos + 2 .. pos + 6], 16) catch return null;
    if (lo < 0xDC00 or lo > 0xDFFF) return null;
    return lo;
}

fn appendUtf8(buf: []u8, w: *usize, cp: u21) void {
    if (cp <= 0x7F) {
        buf[w.*] = @intCast(cp);
        w.* += 1;
    } else if (cp <= 0x7FF) {
        buf[w.*] = @intCast(0xC0 | (cp >> 6));
        buf[w.* + 1] = @intCast(0x80 | (cp & 0x3F));
        w.* += 2;
    } else if (cp <= 0xFFFF) {
        buf[w.*] = @intCast(0xE0 | (cp >> 12));
        buf[w.* + 1] = @intCast(0x80 | ((cp >> 6) & 0x3F));
        buf[w.* + 2] = @intCast(0x80 | (cp & 0x3F));
        w.* += 3;
    } else {
        buf[w.*] = @intCast(0xF0 | (cp >> 18));
        buf[w.* + 1] = @intCast(0x80 | ((cp >> 12) & 0x3F));
        buf[w.* + 2] = @intCast(0x80 | ((cp >> 6) & 0x3F));
        buf[w.* + 3] = @intCast(0x80 | (cp & 0x3F));
        w.* += 4;
    }
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "isMediaCommand 与 parseAudioConfigFromJson 粗提取" {
    try std.testing.expect(isMediaCommand("stop_tts"));
    try std.testing.expect(isMediaCommand("finish_dialog"));
    try std.testing.expect(!isMediaCommand("get_version"));
    try std.testing.expect(!isMediaCommand("run_shell"));

    const req = "{\"Request\":{\"id\":\"1\",\"command\":\"start_recording\",\"payload\":{\"channels\":1,\"bits_per_sample\":16,\"sample_rate\":16000,\"period_size\":360,\"buffer_size\":1440}}}";
    const ac = parseAudioConfigFromJson(req, 16000);
    try std.testing.expectEqual(@as(u32, 360), ac.period_size);
    try std.testing.expectEqual(@as(u32, 1440), ac.buffer_size);
    try std.testing.expectEqual(@as(u16, 16), ac.bits_per_sample);

    const ac2 = parseAudioConfigFromJson("{\"Request\":{\"id\":\"1\",\"command\":\"start_play\"}}", 24000);
    try std.testing.expectEqual(@as(u32, 24000), ac2.sample_rate);
}

test "Bridge loopback：run_shell 异步执行 → Response 含 stdout（真子进程）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        .rpc_script = "\"echo hello_bridge\"",
        .response_marker = "hello_bridge",
    };
    const th = try std.Thread.spawn(.{}, ox_conn.MockServer.run, .{&m});
    const port = try ox_conn.waitForMockPort(&m, io);

    var conn = ox_conn.Conn.init(io, gpa, 0xB0B);
    defer conn.deinit();
    var url_buf: [128]u8 = undefined;
    try conn.connect(try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}", .{port}));

    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;
    bridge.attach(&conn);

    // 泵循环：mock 发 run_shell → Bridge 异步提交 → pump 收完成 → Response 回发。
    // mock 收到 Response 后发 close；conn.pump 对已断连接返回 NotConnected → break。
    const deadline = std.Io.Clock.real.now(io).nanoseconds + 5 * std.time.ns_per_s;
    while (std.Io.Clock.real.now(io).nanoseconds < deadline) {
        _ = conn.pump(100) catch break;
        bridge.pump(&conn);
    }
    th.join();
    try std.testing.expect(m.fail == null);
    try std.testing.expect(m.got_pong);
    try std.testing.expect(m.got_response);
    try std.testing.expect(bridge.runner.completed >= 1);
}

test "Bridge loopback：stop_tts 无 tts 任务时 code=0 且不追加系统停播脚本" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        .rpc_json = "{\"Request\":{\"id\":\"req-1\",\"command\":\"stop_tts\"}}",
        .response_marker = "\"code\":0",
    };
    const th = try std.Thread.spawn(.{}, ox_conn.MockServer.run, .{&m});
    const port = try ox_conn.waitForMockPort(&m, io);

    var conn = ox_conn.Conn.init(io, gpa, 0xB0C);
    defer conn.deinit();
    var url_buf: [128]u8 = undefined;
    try conn.connect(try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}", .{port}));

    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;
    bridge.attach(&conn);

    const deadline = std.Io.Clock.real.now(io).nanoseconds + 5 * std.time.ns_per_s;
    while (std.Io.Clock.real.now(io).nanoseconds < deadline) {
        _ = conn.pump(100) catch break;
        bridge.pump(&conn);
    }
    th.join();
    try std.testing.expect(m.fail == null);
    try std.testing.expect(m.got_response);
    try std.testing.expectEqual(@as(usize, 0), bridge.last_stop_tts_killed);
    try std.testing.expect(!bridge.last_stop_tts_system);
    // stop_tts 未产生任何 shell 提交（无 tts 任务）
    try std.testing.expectEqual(@as(u64, 0), bridge.runner.submitted);
}

test "stop_tts 有 tts 任务时：系统停播脚本用派生 id 提交（一 id 一 Response）" {
    // 二阶段只读检查 #1 回归：stop_tts 曾用本体 id 提交
    // STOP_TTS_SYSTEM_SCRIPT，sendShellResponse 完成后再回同 id Response
    // → 服务端 dupResp 告警。修复后提交 id 派生为 <id>-sys；id 过长放
    // 不下派生缓冲时放弃提交。直调 handler 断言任务表（连接未建立时
    // sendText → NotConnected，err 兜底回包同样无害——提交先于回包发生）。
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;

    // 预置在管 tts 任务（stop_tts 的「有管理中的播放」判定）
    _ = try bridge.runner.submit("tts-hold", "sleep 30 # tts_play.sh", null);

    var conn = ox_conn.Conn.init(io, gpa, 0xB0D);
    defer conn.deinit();
    bridge.attach(&conn);

    // 场景 1：常规 id → sys 任务登记为 <id>-sys，本体 id 不再被占用
    bridge.onRequest(&conn, "{\"Request\":{\"id\":\"req-9\",\"command\":\"stop_tts\"}}");
    try std.testing.expect(bridge.last_stop_tts_system);
    try std.testing.expectEqual(@as(usize, 1), bridge.last_stop_tts_killed);
    try std.testing.expectEqual(@as(u64, 2), bridge.runner.submitted); // tts-hold + 系统停播
    var sys_seen = false;
    var orig_seen = false;
    var sys_internal = false;
    for (&bridge.runner.tasks) |*t| {
        if (!t.active) continue;
        if (std.mem.eql(u8, t.idSlice(), "req-9-sys")) {
            sys_seen = true;
            sys_internal = t.internal; // 内部脚本须带静默标记（不回发 Response）
        }
        if (std.mem.eql(u8, t.idSlice(), "req-9")) orig_seen = true;
    }
    try std.testing.expect(sys_seen);
    try std.testing.expect(!orig_seen);
    try std.testing.expect(sys_internal);

    // 场景 2：超长 id（45B + "-sys" 放不下 [42] 派生缓冲）→ 放弃系统停播脚本
    bridge.onRequest(&conn, "{\"Request\":{\"id\":\"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\",\"command\":\"stop_tts\"}}");
    try std.testing.expect(bridge.last_stop_tts_system); // 仍有 tts 任务在管（意图为真）
    try std.testing.expectEqual(@as(u64, 2), bridge.runner.submitted); // 未新增提交
}

test "Bridge loopback：run_shell 转义脚本反转义后真实执行（真子进程）" {
    // 二阶段只读检查 #2 回归：payload 的 \n 不反转义时 /bin/sh -c 收到
    // 的是字面反斜杠+n（单行「echo Anecho B」）；反转义后成为两行命令，
    // stdout 是真实两行（Response 里再序列化为 A\nB）。
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        // JSON 字面量里的 \n（两字符）：jsonStringField 保留原样，
        // Bridge 反转义后才送 /bin/sh -c
        .rpc_script = "\"echo A\\necho B\"",
        .response_marker = "A\\nB",
    };
    const th = try std.Thread.spawn(.{}, ox_conn.MockServer.run, .{&m});
    const port = try ox_conn.waitForMockPort(&m, io);

    var conn = ox_conn.Conn.init(io, gpa, 0xB0E);
    defer conn.deinit();
    var url_buf: [128]u8 = undefined;
    try conn.connect(try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}", .{port}));

    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;
    bridge.attach(&conn);

    // 泵循环：mock 发转义脚本 run_shell → Bridge 反转义 + 异步提交 → pump
    // 收完成 → Response 回发（stdout 两行）。mock 收到 Response 后 close。
    const deadline = std.Io.Clock.real.now(io).nanoseconds + 5 * std.time.ns_per_s;
    while (std.Io.Clock.real.now(io).nanoseconds < deadline) {
        _ = conn.pump(100) catch break;
        bridge.pump(&conn);
    }
    th.join();
    try std.testing.expect(m.fail == null);
    try std.testing.expect(m.got_pong);
    try std.testing.expect(m.got_response);
    try std.testing.expect(bridge.runner.completed >= 1);
}

test "unescapeJson：标准转义表、内嵌引号、代理对、未知转义、放不下返回 null" {
    var buf: [256]u8 = undefined;

    // 标准转义表
    try std.testing.expectEqualStrings("a\nb\tc\rd", unescapeJson(&buf, "a\\nb\\tc\\rd").?);
    try std.testing.expectEqualStrings("x\x08y\x0Cz\"q\\w/", unescapeJson(&buf, "x\\by\\fz\\\"q\\\\w\\/").?);
    // 内嵌转义引号（player_play_url 用例，二阶段只读检查 #2 原文场景）
    try std.testing.expectEqualStrings(
        "player_play_url '{\"url\":\"http://a/b.wav\",\"type\":1}'",
        unescapeJson(&buf, "player_play_url '{\\\"url\\\":\\\"http://a/b.wav\\\",\\\"type\\\":1}'").?,
    );
    // \uXXXX BMP 与代理对合并（U+1F600）；未配对代理 → U+FFFD
    try std.testing.expectEqualStrings(&[_]u8{ 0xE6, 0x97, 0xA5 }, unescapeJson(&buf, "\\u65e5").?);
    try std.testing.expectEqualStrings(&[_]u8{ 0xF0, 0x9F, 0x98, 0x80 }, unescapeJson(&buf, "\\ud83d\\ude00").?);
    try std.testing.expectEqualStrings(&[_]u8{ 0xEF, 0xBF, 0xBD }, unescapeJson(&buf, "\\ud83d").?);
    // 残缺/非法十六进制：原样保留
    try std.testing.expectEqualStrings("\\uzzzz", unescapeJson(&buf, "\\uzzzz").?);
    // 未知转义与孤立尾部 '\' 原样保留
    try std.testing.expectEqualStrings("a\\xb\\", unescapeJson(&buf, "a\\xb\\").?);
    // 放不下（buf.len < s.len）→ null
    var tiny: [3]u8 = undefined;
    try std.testing.expect(unescapeJson(&tiny, "abcd") == null);
}
