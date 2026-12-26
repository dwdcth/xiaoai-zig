//! open-xiaoai run_shell 执行器与 stop_tts 进程管理器（Round 2 任务书 §1/§2）。
//!
//! 契约（docs/audit/open-xiaoai-protocol.md）：
//!   - §2.5 行 132：普通脚本超时 10s、输出截断 512KB；含 `tts_play.sh` 或
//!     `miplayer` 的脚本走可打断通道、超时 10 分钟
//!   - §1.3 行 57：`player_get_play_status` / `mphelper mute_stat` 标记 quiet 静默执行
//!   - §2.4 行 123 警告：绝不能在读循环路径内同步等待子进程——本执行器全部
//!     异步：`submit` 立即返回，`pump` 非阻塞推进（poll + WNOHANG 收尸）
//!   - §2.5 行 133：stop_tts 杀当前 tts_play.sh/miplayer；有管理中的播放时才发
//!     `mphelper pause` + `ubus call mediaplayer player_stop '{}'`（§8.5 轻打断）
//!
//! 系统原语（进程组长 spawn / 组 kill / 非阻塞收尸）来自 lx06.zig 薄封装。

const std = @import("std");
const lx06 = @import("../system/lx06.zig");

pub const TIMEOUT_NORMAL_MS: i64 = 10_000; // audit §2.5
pub const TIMEOUT_TTS_MS: i64 = 10 * 60_000; // audit §2.5
pub const OUTPUT_MAX: usize = 512 * 1024; // audit §9.4 行 453（stdout/stderr 各自）
pub const MAX_CONCURRENT: usize = 8;

/// 脚本三态分类。
pub const ShellClass = enum {
    /// 普通脚本：10s 超时。
    normal,
    /// 含 tts_play.sh / miplayer：10min 超时、可被 stop_tts 打断（audit §2.5 行 132）。
    tts,
    /// 高频例行查询：静默执行不打日志（audit §1.3 行 57，音乐模块每秒一次）。
    quiet,
};

pub const TTS_MARKERS = [_][]const u8{ "tts_play.sh", "miplayer" };
pub const QUIET_MARKERS = [_][]const u8{ "player_get_play_status", "mphelper mute_stat" };

/// tts 判定优先于 quiet（同命中时按可打断通道处理更安全）。
pub fn classifyScript(script: []const u8) ShellClass {
    for (TTS_MARKERS) |m| {
        if (std.mem.indexOf(u8, script, m) != null) return .tts;
    }
    for (QUIET_MARKERS) |m| {
        if (std.mem.indexOf(u8, script, m) != null) return .quiet;
    }
    return .normal;
}

pub fn timeoutForClass(class: ShellClass) i64 {
    return switch (class) {
        .normal, .quiet => TIMEOUT_NORMAL_MS,
        .tts => TIMEOUT_TTS_MS,
    };
}

/// 一笔在途 shell 任务。
pub const ShellTask = struct {
    active: bool = false,
    id: [64]u8 = undefined,
    id_len: usize = 0,
    pid: std.posix.pid_t = 0,
    stdout_fd: std.posix.fd_t = -1,
    stderr_fd: std.posix.fd_t = -1,
    class: ShellClass = .normal,
    deadline_ns: i128 = 0,
    timed_out: bool = false,
    killed: bool = false,
    reaped: bool = false,
    exit_code_store: u32 = 0,
    /// 内部派生脚本（如 stop_tts 的 <id>-sys 系统停播）：完成不回发
    /// Response（ShellCompletion.internal 透传，Bridge.pump 过滤）。
    internal: bool = false,
    /// 累积输出（gpa 增长，OUTPUT_MAX 截断）。
    out: std.ArrayList(u8) = .empty,
    err: std.ArrayList(u8) = .empty,

    pub fn idSlice(self: *const ShellTask) []const u8 {
        return self.id[0..self.id_len];
    }
};

/// pump 产出的一条完成事件。`stdout`/`stderr` 视图指向 runner 内部
/// completion 缓冲，**仅在下一次 pump 前有效**，上层须立即组装 Response。
pub const ShellCompletion = struct {
    id: []const u8,
    stdout: []const u8,
    stderr: []const u8,
    exit_code: i32,
    timed_out: bool,
    class: ShellClass,
    /// 内部派生脚本标记（submitInternal 提交）：上层不回发 Response。
    internal: bool = false,
};

/// 异步 shell 执行器：submit 立即返回、pump 非阻塞推进。
/// 调用方在**读循环之外**的每一轮主循环里调 pump（如 ox_rpc.Bridge.pump），
/// 从不在收包路径内同步等待子进程（audit §2.4 行 123 死锁警告）。
pub const ShellRunner = struct {
    io: std.Io,
    gpa: std.mem.Allocator,
    tasks: [MAX_CONCURRENT]ShellTask = @splat(.{}),
    /// 完成事件的稳定输出缓冲（上层立即消费；超出截断）。
    comp_stdout: [8192]u8 = undefined,
    comp_stderr: [2048]u8 = undefined,
    comp_id: [64]u8 = undefined,
    /// 供测试观察的计数。
    submitted: u64 = 0,
    completed: u64 = 0,
    timed_out_count: u64 = 0,
    killed_count: u64 = 0,

    pub fn init(io: std.Io, gpa: std.mem.Allocator) ShellRunner {
        return .{ .io = io, .gpa = gpa };
    }

    fn nowNs(self: *const ShellRunner) i128 {
        return std.Io.Clock.real.now(self.io).nanoseconds;
    }

    fn freeSlot(self: *ShellRunner) ?usize {
        for (&self.tasks, 0..) |*t, i| {
            if (!t.active) return i;
        }
        return null;
    }

    /// 提交脚本：分类 → 进程组长 spawn → 登记（立即返回槽位号）。
    /// `timeout_override_ms` 供测试注入短超时；null 走分类默认档。
    pub fn submit(
        self: *ShellRunner,
        id: []const u8,
        script: []const u8,
        timeout_override_ms: ?i64,
    ) !usize {
        const idx = self.freeSlot() orelse return error.TooManyShellTasks;
        const t = &self.tasks[idx];
        const class = classifyScript(script);

        const child = try lx06.spawnShellPgid(self.io, script);
        errdefer lx06.killProcessGroup(child.id orelse 0);

        t.* = .{
            .active = true,
            .pid = child.id orelse 0,
            .stdout_fd = if (child.stdout) |f| f.handle else -1,
            .stderr_fd = if (child.stderr) |f| f.handle else -1,
            .class = class,
            .deadline_ns = self.nowNs() +
                (timeout_override_ms orelse timeoutForClass(class)) * std.time.ns_per_ms,
        };
        t.id_len = @min(id.len, t.id.len);
        @memcpy(t.id[0..t.id_len], id[0..t.id_len]);
        self.submitted += 1;
        return idx;
    }

    /// 提交内部派生脚本：同 submit，但完成任务不回发 Response（Bridge
    /// 侧按 ShellCompletion.internal 静默丢弃——服务端不再打
    /// 「unexpected response dropped」容忍日志）。
    pub fn submitInternal(self: *ShellRunner, id: []const u8, script: []const u8) !usize {
        const idx = try self.submit(id, script, null);
        self.tasks[idx].internal = true;
        return idx;
    }

    /// 非阻塞推进一轮：读就绪输出、超时杀组、收尸。完成一笔即返回其
    /// ShellCompletion；无完成返回 null。多笔同轮完成时逐次 pump 取出。
    pub fn pump(self: *ShellRunner) ?ShellCompletion {
        for (&self.tasks) |*t| {
            if (!t.active) continue;
            self.collectOutput(t);
            if (!t.killed and self.nowNs() >= t.deadline_ns) {
                // 超时：杀进程组（audit §9.4 行 452「取消时 exit_code=-1」）
                lx06.killProcessGroup(t.pid);
                t.killed = true;
                t.timed_out = true;
                self.timed_out_count += 1;
            }
            if (!t.reaped) {
                if (lx06.tryReap(t.pid)) |code| {
                    t.reaped = true;
                    t.exit_code_store = code;
                } else {
                    continue; // 仍在运行（含 kill 后收尸延迟），下轮再看
                }
            }
            if (self.drainClosedPipes(t)) {
                return self.finishTask(t);
            }
        }
        return null;
    }

    /// poll 两个输出管，把就绪数据并入任务缓冲（OUTPUT_MAX 截断）。
    fn collectOutput(self: *ShellRunner, t: *ShellTask) void {
        var fds: [2]std.posix.pollfd = undefined;
        var n_fds: usize = 0;
        if (t.stdout_fd >= 0) {
            fds[n_fds] = .{ .fd = t.stdout_fd, .events = std.posix.POLL.IN, .revents = 0 };
            n_fds += 1;
        }
        if (t.stderr_fd >= 0) {
            fds[n_fds] = .{ .fd = t.stderr_fd, .events = std.posix.POLL.IN, .revents = 0 };
            n_fds += 1;
        }
        if (n_fds == 0) return;
        const ready = lx06.pollReadable(fds[0..n_fds], 0) catch return;
        if (ready == 0) return;
        var buf: [4096]u8 = undefined;
        for (fds[0..n_fds]) |pfd| {
            if (pfd.revents & (std.posix.POLL.IN | std.posix.POLL.HUP | std.posix.POLL.ERR) == 0) continue;
            const list: *std.ArrayList(u8) = if (pfd.fd == t.stdout_fd) &t.out else &t.err;
            if (list.items.len >= OUTPUT_MAX) continue;
            const n = lx06.readReady(pfd.fd, &buf) catch 0;
            if (n == 0) continue;
            const take = @min(n, OUTPUT_MAX - list.items.len);
            list.appendSlice(self.gpa, buf[0..take]) catch {};
        }
    }

    /// 进程已死后逐管读到 EOF 并关闭；两管全关返回 true。
    fn drainClosedPipes(self: *ShellRunner, t: *ShellTask) bool {
        var fds: [2]std.posix.pollfd = undefined;
        var n_fds: usize = 0;
        if (t.stdout_fd >= 0) {
            fds[n_fds] = .{ .fd = t.stdout_fd, .events = std.posix.POLL.IN, .revents = 0 };
            n_fds += 1;
        }
        if (t.stderr_fd >= 0) {
            fds[n_fds] = .{ .fd = t.stderr_fd, .events = std.posix.POLL.IN, .revents = 0 };
            n_fds += 1;
        }
        if (n_fds == 0) return true;
        const ready = lx06.pollReadable(fds[0..n_fds], 0) catch return false;
        if (ready == 0) return false; // 缓冲里还有数据没到（管未 EOF）
        var buf: [256]u8 = undefined;
        for (fds[0..n_fds]) |pfd| {
            const n = lx06.readReady(pfd.fd, &buf) catch 0;
            if (n > 0) {
                const list: *std.ArrayList(u8) = if (pfd.fd == t.stdout_fd) &t.out else &t.err;
                if (list.items.len < OUTPUT_MAX) {
                    const take = @min(n, OUTPUT_MAX - list.items.len);
                    list.appendSlice(self.gpa, buf[0..take]) catch {};
                }
                return false; // 还有余量，下轮确认 EOF
            }
            // n == 0：EOF，关闭该管
            _ = std.posix.system.close(pfd.fd);
            if (pfd.fd == t.stdout_fd) t.stdout_fd = -1 else t.stderr_fd = -1;
        }
        return t.stdout_fd < 0 and t.stderr_fd < 0;
    }

    fn finishTask(self: *ShellRunner, t: *ShellTask) ShellCompletion {
        const stdout = t.out.items;
        const stderr = t.err.items;
        const out_n = @min(stdout.len, self.comp_stdout.len);
        const err_n = @min(stderr.len, self.comp_stderr.len);
        @memcpy(self.comp_stdout[0..out_n], stdout[0..out_n]);
        @memcpy(self.comp_stderr[0..err_n], stderr[0..err_n]);
        const id_n = t.id_len;
        @memcpy(self.comp_id[0..id_n], t.id[0..id_n]);
        const timed_out = t.timed_out;
        const class = t.class;
        const internal = t.internal;
        var code: i32 = @intCast(t.exit_code_store);
        if (timed_out) code = -1; // audit §9.4 行 452：取消时 exit_code=-1
        if (t.killed) self.killed_count += 1;
        t.out.deinit(self.gpa);
        t.err.deinit(self.gpa);
        t.* = .{};
        self.completed += 1;
        return .{
            .id = self.comp_id[0..id_n],
            .stdout = self.comp_stdout[0..out_n],
            .stderr = self.comp_stderr[0..err_n],
            .exit_code = code,
            .timed_out = timed_out,
            .class = class,
            .internal = internal,
        };
    }

    /// 是否有 tts/miplayer 类任务在管（stop_tts 的「有管理中的播放」判定）。
    pub fn hasTtsActive(self: *const ShellRunner) bool {
        for (&self.tasks) |*t| {
            if (t.active and t.class == .tts) return true;
        }
        return false;
    }

    /// 杀掉全部 tts 类任务（stop_tts 主动作）。返回杀掉笔数。
    pub fn killTts(self: *ShellRunner) usize {
        var n: usize = 0;
        for (&self.tasks) |*t| {
            if (t.active and t.class == .tts and !t.killed) {
                lx06.killProcessGroup(t.pid);
                t.killed = true;
                t.timed_out = true; // 被打断视作超时路径（exit_code=-1）
                n += 1;
            }
        }
        return n;
    }

    /// 全量清理（断连/退出时）。槽位由后续 pump 收尾。
    pub fn killAll(self: *ShellRunner) void {
        for (&self.tasks) |*t| {
            if (!t.active or t.killed) continue;
            lx06.killProcessGroup(t.pid);
            t.killed = true;
            t.timed_out = true;
        }
    }

    pub fn deinit(self: *ShellRunner) void {
        self.killAll();
        for (&self.tasks) |*t| {
            if (!t.active) continue;
            if (t.stdout_fd >= 0) _ = std.posix.system.close(t.stdout_fd);
            if (t.stderr_fd >= 0) _ = std.posix.system.close(t.stderr_fd);
            _ = lx06.tryReap(t.pid);
            t.out.deinit(self.gpa);
            t.err.deinit(self.gpa);
            t.* = .{};
        }
    }
};

/// stop_tts 系统停播脚本（audit §2.5 行 133 + §8.5 轻打断：仅当确有
/// 管理中的播放才追加）：`mphelper pause` + `player_stop`。
pub const STOP_TTS_SYSTEM_SCRIPT = "mphelper pause ; ubus -S call mediaplayer player_stop '{}'";

/// stop_tts 的 shell 侧动作：杀全部 tts 类任务。返回杀掉笔数；
/// 调用方据此决定是否追加 STOP_TTS_SYSTEM_SCRIPT（>0 时追加）。
/// 本地 AplayPlayer.interrupt 由调用方另行触发（并存，audit §2.5 行 133）。
pub fn stopTtsShell(runner: *ShellRunner) usize {
    return runner.killTts();
}

// ---------------------------------------------------------------------------
// 单元测试（macOS/Linux 均跑真子进程）
// ---------------------------------------------------------------------------

test "classifyScript 三态：tts 优先、quiet 例行、普通默认" {
    try std.testing.expectEqual(ShellClass.tts, classifyScript("/usr/sbin/tts_play.sh '已连接'"));
    try std.testing.expectEqual(ShellClass.tts, classifyScript("miplayer -f http://a/b.mp3"));
    try std.testing.expectEqual(ShellClass.quiet, classifyScript("ubus -t 2 call mediaplayer player_get_play_status"));
    try std.testing.expectEqual(ShellClass.quiet, classifyScript("mphelper mute_stat"));
    try std.testing.expectEqual(ShellClass.normal, classifyScript("echo hi"));
    // 同时命中 tts 与 quiet → tts（可打断通道优先）
    try std.testing.expectEqual(ShellClass.tts, classifyScript("tts_play.sh x && mphelper mute_stat"));
    try std.testing.expectEqual(@as(i64, 10_000), timeoutForClass(.normal));
    try std.testing.expectEqual(@as(i64, 600_000), timeoutForClass(.tts));
}

test "ShellRunner 异步执行 echo 并产出 completion" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var runner = ShellRunner.init(io, gpa);
    defer runner.deinit();

    _ = try runner.submit("shell-1", "echo hi_ox", null);
    try std.testing.expectEqual(@as(u64, 1), runner.submitted);

    // 异步轮询直至完成（绝不阻塞等待）
    var completion: ?ShellCompletion = null;
    var spins: usize = 0;
    while (spins < 500) : (spins += 1) {
        completion = runner.pump();
        if (completion != null) break;
        ox_sleep(2);
    }
    const c = completion orelse return error.ShellDidNotComplete;
    try std.testing.expectEqualStrings("shell-1", c.id);
    try std.testing.expect(std.mem.indexOf(u8, c.stdout, "hi_ox") != null);
    try std.testing.expectEqual(@as(i32, 0), c.exit_code);
    try std.testing.expect(!c.timed_out);
    try std.testing.expectEqual(@as(u64, 1), runner.completed);
}

test "ShellRunner 超时杀进程组：exit_code=-1、timed_out 置位" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var runner = ShellRunner.init(io, gpa);
    defer runner.deinit();

    _ = try runner.submit("slow-1", "sleep 30", 150);

    var completion: ?ShellCompletion = null;
    var spins: usize = 0;
    while (spins < 1000) : (spins += 1) {
        completion = runner.pump();
        if (completion != null) break;
        ox_sleep(5);
    }
    const c = completion orelse return error.TimeoutKillDidNotComplete;
    try std.testing.expect(c.timed_out);
    try std.testing.expectEqual(@as(i32, -1), c.exit_code);
    try std.testing.expectEqual(@as(u64, 1), runner.timed_out_count);
}

test "ShellRunner killTts 只杀 tts 类：quiet 任务不受波及" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var runner = ShellRunner.init(io, gpa);
    defer runner.deinit();

    // 脚本带 tts_play.sh / mphelper mute_stat 字样触发分类（# 后为 sh 注释）
    _ = try runner.submit("tts-1", "sleep 30 # tts_play.sh", 60_000);
    _ = try runner.submit("quiet-1", "sleep 30 # mphelper mute_stat", 60_000);
    try std.testing.expect(runner.hasTtsActive());

    ox_sleep(10); // 让子进程真正起来
    const killed = runner.killTts();
    try std.testing.expectEqual(@as(usize, 1), killed);

    var got_tts_done = false;
    var spins: usize = 0;
    while (spins < 600) : (spins += 1) {
        if (runner.pump()) |c| {
            try std.testing.expectEqualStrings("tts-1", c.id);
            try std.testing.expect(c.timed_out);
            got_tts_done = true;
            break;
        }
        ox_sleep(5);
    }
    try std.testing.expect(got_tts_done);
    try std.testing.expect(!runner.hasTtsActive());
    // quiet 仍 active（未被 stop_tts 波及）
    var quiet_alive = false;
    for (&runner.tasks) |*t| {
        if (t.active and std.mem.eql(u8, t.idSlice(), "quiet-1")) quiet_alive = true;
    }
    try std.testing.expect(quiet_alive);
}

test "stopTtsShell 无 tts 任务时返回 0" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var runner = ShellRunner.init(io, gpa);
    defer runner.deinit();
    try std.testing.expectEqual(@as(usize, 0), stopTtsShell(&runner));
}

/// 测试用毫秒睡眠（0.17 无 std.Thread.sleep，走 Io.Timeout.sleep）。
fn ox_sleep(ms: u64) void {
    const t: std.Io.Timeout = .{ .duration = .{
        .raw = std.Io.Duration.fromMilliseconds(@intCast(ms)),
        .clock = .real,
    } };
    t.sleep(std.testing.io) catch {};
}
