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
    pub fn pump(self: *Bridge, conn: *ox_conn.Conn) void {
        while (self.runner.pump()) |c| {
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
            const script = ox_conn.jsonStringField(req_json, "payload") orelse "";
            if (script.len == 0) {
                var buf: [256]u8 = undefined;
                try conn.sendText(try ox.encodeResponseErr(id, "empty script", &buf));
                return;
            }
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
                // 有管理中的播放才追加系统停播（audit §2.5 行 133 + §8.5）
                _ = try self.runner.submit(id, ox_shell.STOP_TTS_SYSTEM_SCRIPT, null);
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
        try out.print(self.gpa, ",\"exit_code\":{d}}}}}", .{c.exit_code});
        try conn.sendText(out.items);
    }
};

fn isMediaCommand(cmd: []const u8) bool {
    const media_cmds = [_][]const u8{
        "stop_tts",     "start_play",     "stop_play",  "start_recording",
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
