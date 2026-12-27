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

pub const MUTE_STAT_ID = "__ox_mute_stat";

pub const MuteStatResult = struct {
    stdout: []const u8,
    exit_code: i32,
};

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

    /// stop_tts 单调计数（评审 P1-6：bool 只能触发一次本地打断，服务端
    /// 连发两次 stop_tts 时第二次会被吞；上层比对计数差触发）。
    stop_tts_count: u64 = 0,
    /// finish_dialog 单调计数（服务端退出对话/唤醒超时时下发，主循环熄灭灯环回待命）。
    finish_dialog_count: u64 = 0,
    /// 系统停播脚本（mphelper pause）已提交、待 ox 线程立即触发
    /// 异步 mute_stat 探测上报 Paused（评审 P1-7 / Echo P2-2）。
    system_pause_pending: bool = false,
    /// 异步 mphelper mute_stat 探测槽（audit §4.3 持续 200ms 非阻塞轮询）。
    mute_stat_in_flight: bool = false,
    mute_stat_ready: bool = false,
    mute_stat_buf: [64]u8 = undefined,
    mute_stat_len: usize = 0,
    mute_stat_exit_code: i32 = 0,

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
    /// 内部派生脚本（`<id>-sys` / `MUTE_STAT_ID`，ShellCompletion.internal）
    /// 不回包；`MUTE_STAT_ID` 结果缓存供 playing 状态轮询读取。
    pub fn pump(self: *Bridge, conn: *ox_conn.Conn) void {
        while (self.runner.pump()) |c| {
            if (c.internal) {
                if (std.mem.eql(u8, c.id, MUTE_STAT_ID)) {
                    const n = @min(c.stdout.len, self.mute_stat_buf.len);
                    @memcpy(self.mute_stat_buf[0..n], c.stdout[0..n]);
                    self.mute_stat_len = n;
                    self.mute_stat_exit_code = c.exit_code;
                    self.mute_stat_ready = true;
                    self.mute_stat_in_flight = false;
                }
                continue; // 内部脚本不回包（服务端曾容忍丢弃并打日志）
            }
            self.sendShellResponse(conn, c) catch |err| {
                // 发送失败 = 连接已断；丢弃完成事件（pending 已由 conn 侧清理）
                std.log.debug("ox_rpc: shell response send failed: {s}", .{@errorName(err)});
                return;
            };
        }
    }

    /// 提交一次非阻塞 `mphelper mute_stat` 探测（Echo P2-2 / audit §4.3）。
    /// `urgent=true`（stop_tts 后）仅需 1 空槽；常规轮询预留 2 槽给业务 run_shell。
    pub fn requestMuteStatProbe(self: *Bridge, urgent: bool) bool {
        if (!self.exec_shell or self.mute_stat_in_flight) return false;
        var active: usize = 0;
        for (&self.runner.tasks) |*t| {
            if (t.active) active += 1;
        }
        const reserve: usize = if (urgent) 1 else 2;
        if (active + reserve > ox_shell.MAX_CONCURRENT) return false;
        _ = self.runner.submitInternal(MUTE_STAT_ID, "mphelper mute_stat") catch return false;
        self.mute_stat_in_flight = true;
        return true;
    }

    /// 消费已完成的异步 `mphelper mute_stat` 结果（拷贝到 out，避免悬空视图）。
    pub fn takeMuteStatResult(self: *Bridge, out: []u8) ?MuteStatResult {
        if (!self.mute_stat_ready) return null;
        self.mute_stat_ready = false;
        const n = @min(self.mute_stat_len, out.len);
        @memcpy(out[0..n], self.mute_stat_buf[0..n]);
        return .{ .stdout = out[0..n], .exit_code = self.mute_stat_exit_code };
    }

    fn onRequestTrampoline(ctx: *anyopaque, conn: *ox_conn.Conn, req_json: []const u8) void {
        const self: *Bridge = @ptrCast(@alignCast(ctx));
        self.onRequest(conn, req_json);
    }

    /// 入站 Request 分派（同步返回；run_shell 只提交不等待）。
    pub fn onRequest(self: *Bridge, conn: *ox_conn.Conn, req_json: []const u8) void {
        self.onRequestInner(conn, req_json) catch |err| {
            // 兜底：出错也回 code=-1（audit §2.3 行 105 handler 出错语义）
            var id_buf: [64]u8 = undefined;
            const id = bridgeErrRequestId(self.gpa, req_json, &id_buf) orelse "";
            var buf: [256]u8 = undefined;
            var msg_buf: [128]u8 = undefined;
            const msg = std.fmt.bufPrint(&msg_buf, "{s}", .{@errorName(err)}) catch "internal error";
            const resp = ox.encodeResponseErr(id, msg, &buf) catch return;
            conn.sendText(resp) catch {};
        };
    }

    fn onRequestInner(self: *Bridge, conn: *ox_conn.Conn, req_json: []const u8) !void {
        // 顶层字段解析走 std.json（评审 P1-9：jsonStringField 全文搜「首个
        // "id"」——payload 脚本里含 "\"id\":" 字样会劫持提取，且匹配依赖
        // 键出现顺序；结构化解析一并解除）
        const parsed = try std.json.parseFromSlice(std.json.Value, self.gpa, req_json, .{});
        defer parsed.deinit();
        if (parsed.value != .object) return error.NotARequest;
        const req_val = parsed.value.object.get("Request") orelse return error.NotARequest;
        if (req_val != .object) return error.NotARequest;
        const req = req_val.object;
        const id = jsonStr(req, "id") orelse "";
        const cmd = jsonStr(req, "command") orelse "";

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
            // payload 已由 std.json 完整反转义（\n、\"、\uXXXX 代理对等），
            // 直接作为脚本送 /bin/sh -c（取代手写 unescapeJson 链）
            const script: []const u8 = if (req.get("payload")) |pv| switch (pv) {
                .string => |st| st,
                else => "",
            } else "";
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
            // 本地打断先行且必达（评审 P1-6：旧序里 submitInternal 抛错会
            // 连本地 interrupt 一起跳过）；单调计数取代 bool，连发不吞
            if (self.aplay) |p| _ = p.interrupt();
            self.stop_tts_count += 1;
            self.last_action = .stop_tts;
            if (self.last_stop_tts_system) {
                // 有管理中的播放才追加系统停播（audit §2.5 行 133 + §8.5）。
                // 契约「一 id 一 Response」：系统停播脚本以派生 id（<id>-sys）
                // 经 submitInternal 静默提交——完成不回发 Response。best-effort：
                // 8 槽满时放弃（本地杀进程已生效），不再让错误冒泡吞掉
                // code=0 回复；id 过长放不下派生缓冲同样放弃。
                var sys_id_buf: [42]u8 = undefined;
                if (std.fmt.bufPrint(&sys_id_buf, "{s}-sys", .{id})) |sys_id| {
                    if (self.runner.submitInternal(sys_id, ox_shell.STOP_TTS_SYSTEM_SCRIPT)) |_| {
                        self.system_pause_pending = true; // 供 playing 上报按需探测 Paused
                    } else |_| {
                        std.log.debug("ox_rpc: stop_tts 系统停播脚本提交失败（槽满），跳过", .{});
                    }
                } else |_| {
                    std.log.debug("ox_rpc: stop_tts id 过长（{d}B），放弃系统停播脚本", .{id.len});
                }
            }
            try conn.sendText(try ox.encodeResponseOk(id, &resp_buf));
            return;
        }
        if (std.mem.eql(u8, cmd, "start_play")) {
            self.playing = true;
            if (self.aplay) |p| p.playing.store(true, .release);
            self.last_action = .{ .start_play = ox.parseAudioConfig(req.get("payload"), 24000) };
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
            self.last_action = .{ .start_recording = ox.parseAudioConfig(req.get("payload"), 16000) };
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
            const is_finish = std.mem.eql(u8, cmd, "finish_dialog");
            self.last_action = if (is_finish) .finish_dialog else .continue_dialog;
            if (is_finish) self.finish_dialog_count += 1;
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
        try out.appendSlice(self.gpa, "{\"Response\":{\"id\":");
        // id 统一 JSON 转义（评审 P1-9：含引号的 id 原样直插产出非法 JSON）
        try appendJsonEscaped(&out, self.gpa, c.id);
        try out.appendSlice(self.gpa, ",\"data\":{\"stdout\":");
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

/// ObjectMap 字符串字段提取（std.json 结构化路径）。
fn jsonStr(obj: std.json.ObjectMap, key: []const u8) ?[]const u8 {
    const v = obj.get(key) orelse return null;
    if (v != .string) return null;
    return v.string;
}

/// 错误兜底回包的 id 尽力提取（std.json；拷贝进 out_buf 后再释放 arena，
/// 避免返回已释放切片导致 UAF/segfault）。失败返回 null 用空 id。
fn bridgeErrRequestId(gpa: std.mem.Allocator, req_json: []const u8, out_buf: []u8) ?[]const u8 {
    const parsed = std.json.parseFromSlice(std.json.Value, gpa, req_json, .{}) catch return null;
    defer parsed.deinit();
    if (parsed.value != .object) return null;
    const req_val = parsed.value.object.get("Request") orelse return null;
    if (req_val != .object) return null;
    const id = jsonStr(req_val.object, "id") orelse return null;
    const n = @min(id.len, out_buf.len);
    @memcpy(out_buf[0..n], id[0..n]);
    return out_buf[0..n];
}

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

test "isMediaCommand 全表" {
    try std.testing.expect(isMediaCommand("stop_tts"));
    try std.testing.expect(isMediaCommand("finish_dialog"));
    try std.testing.expect(!isMediaCommand("get_version"));
    try std.testing.expect(!isMediaCommand("run_shell"));
}

test "finish_dialog 递增单调计数并更新 last_action" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    var conn = ox_conn.Conn.init(io, gpa, 0xF14);
    defer conn.deinit();
    bridge.attach(&conn);

    bridge.onRequest(&conn, "{\"Request\":{\"command\":\"finish_dialog\",\"id\":\"fd-1\"}}");
    try std.testing.expectEqual(@as(u64, 1), bridge.finish_dialog_count);
    try std.testing.expectEqual(ox.RpcAction.finish_dialog, bridge.last_action.?);

    bridge.onRequest(&conn, "{\"Request\":{\"command\":\"finish_dialog\",\"id\":\"fd-2\"}}");
    try std.testing.expectEqual(@as(u64, 2), bridge.finish_dialog_count);
}

test "start_play payload 结构化解析进 last_action（P1-9）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    var conn = ox_conn.Conn.init(io, gpa, 0xB1A);
    defer conn.deinit();
    bridge.attach(&conn);

    // 键序任意、数值齐全（连接未建立 sendText 失败走 err 兜底，但
    // playing/last_action 在发送前已置位，可观察）
    bridge.onRequest(
        &conn,
        "{\"Request\":{\"command\":\"start_play\",\"payload\":{\"channels\":2,\"bits_per_sample\":16,\"sample_rate\":22050,\"period_size\":441,\"buffer_size\":1764},\"id\":\"cfg-1\"}}",
    );
    const ac = bridge.last_action.?.start_play;
    try std.testing.expectEqual(@as(u32, 22050), ac.sample_rate);
    try std.testing.expectEqual(@as(u16, 2), ac.channels);
    try std.testing.expectEqual(@as(u32, 441), ac.period_size);
    try std.testing.expectEqual(@as(u32, 1764), ac.buffer_size);
    try std.testing.expect(bridge.playing);

    bridge.onRequest(&conn, "{\"Request\":{\"id\":\"cfg-2\",\"command\":\"start_play\"}}");
    try std.testing.expectEqual(@as(u32, 24000), bridge.last_action.?.start_play.sample_rate);
}

test "run_shell 顶层 id 提取不受 payload 内嵌字段干扰（P1-9 回归）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;
    var conn = ox_conn.Conn.init(io, gpa, 0xB1B);
    defer conn.deinit();
    bridge.attach(&conn);

    // payload 脚本内嵌 "\"id\":\"fake\"" 字样：jsonStringField 全文搜索
    // 会把 id 提取成 "fake"；std.json 结构化解析不受影响
    bridge.onRequest(
        &conn,
        "{\"Request\":{\"command\":\"run_shell\",\"payload\":\"echo \\\"id\\\":\\\"fake\\\"\",\"id\":\"real-1\"}}",
    );
    var task_id: ?[]const u8 = null;
    for (&bridge.runner.tasks) |*t| {
        if (t.active) task_id = t.idSlice();
    }
    try std.testing.expectEqualStrings("real-1", task_id.?);
}

test "stop_tts：8 槽满 submitInternal 失败不吞本地打断与计数（P1-6 回归）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;
    var player = lx06.AplayPlayer.init(.{});
    bridge.aplay = &player;
    const gen0 = player.generation.load(.acquire);

    // 1 个 tts + 7 个 quiet = 8 槽全满（killed 的 tts 任务仍占槽至收尸）
    _ = try bridge.runner.submit("tts-hold", "sleep 30 # tts_play.sh", 60_000);
    for (0..7) |i| {
        var idb: [16]u8 = undefined;
        const fid = try std.fmt.bufPrint(&idb, "fill-{d}", .{i});
        _ = try bridge.runner.submit(fid, "sleep 30 # mphelper mute_stat", 60_000);
    }

    var conn = ox_conn.Conn.init(io, gpa, 0xB1C);
    defer conn.deinit();
    bridge.attach(&conn);
    bridge.onRequest(&conn, "{\"Request\":{\"id\":\"st-1\",\"command\":\"stop_tts\"}}");

    // 旧序：try submitInternal 先抛 TooManyShellTasks → aplay.interrupt/
    // last_action 全被跳过。新序：本地打断与计数必达，系统停播脚本跳过。
    try std.testing.expect(player.generation.load(.acquire) > gen0);
    try std.testing.expectEqual(@as(u64, 1), bridge.stop_tts_count);
    try std.testing.expect(bridge.last_action != null);
    try std.testing.expect(bridge.last_action.? == .stop_tts);
    try std.testing.expectEqual(@as(u64, 8), bridge.runner.submitted); // 槽满未新增

    // 单调计数：连发第二次 stop_tts 计数递增（bool 实现只会触发一次）
    bridge.onRequest(&conn, "{\"Request\":{\"id\":\"st-2\",\"command\":\"stop_tts\"}}");
    try std.testing.expectEqual(@as(u64, 2), bridge.stop_tts_count);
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

test "Bridge loopback：run_shell 转义脚本经 std.json 还原后真实执行（真子进程）" {
    // payload 的 \n 由 std.json 结构化解析还原成真实换行送 /bin/sh -c
    // （原手写 unescapeJson 链的等价行为），stdout 是真实两行。
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        // JSON 字面量里的 \n（两字符）：std.json 解析还原为换行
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

test "requestMuteStatProbe 异步探测不回发 Response 且回传结果（Echo P2-2）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var bridge = Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;
    var conn = ox_conn.Conn.init(io, gpa, 0xB0F);
    defer conn.deinit();

    // 使用受控内部任务模拟 mphelper 输出（避免依赖宿主机安装 mphelper）
    _ = try bridge.runner.submitInternal(MUTE_STAT_ID, "echo 2");
    bridge.mute_stat_in_flight = true;

    var buf: [64]u8 = undefined;
    var res: ?MuteStatResult = null;
    var spins: usize = 0;
    while (spins < 500) : (spins += 1) {
        bridge.pump(&conn);
        res = bridge.takeMuteStatResult(&buf);
        if (res != null) break;
        std.Io.sleep(io, .fromMilliseconds(5), .awake) catch {};
    }
    const r = res orelse return error.MuteStatDidNotComplete;
    try std.testing.expect(!bridge.mute_stat_in_flight);
    try std.testing.expectEqual(@as(i32, 0), r.exit_code);
    try std.testing.expectEqual(ox.PlayingState.Paused, ox_media.parseMuteStat(r.stdout));
    try std.testing.expect(bridge.takeMuteStatResult(&buf) == null);
}
