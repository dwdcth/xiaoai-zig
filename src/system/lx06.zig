//! LX06 系统对接（Phase 4）：aplay 播放队列、ubus LED/音量、原生小爱共存与 run_shell。
//!
//! 严格对齐 `docs/audit/lx06-dsp-protocol.md` G 节与 `open-xiaoai-protocol.md` §8：
//!   - `AplayPlayer`：aplay 24kHz/16kHz 流式 stdin 播放 + 512 块长故事缓冲 + 代际瞬时停播（~80ms）
//!   - `LedController`：`ubus -t 1 call led show/shut '{"L":1|2|3}'`，原生让位仅 shut L2/L3（不熄灭小爱蓝环）
//!   - `NativeWakeMonitor`：`/tmp/log/messages` 30ms 轮询 + inode/size 轮转追踪 + 3s 去重 + 2s 重武装，
//!     且明确忽略 1.94.41 流式播报日志（`SpeakStream` / `FinishStream`）不误触发
//!   - `runShell`：`sh -c` 捕获 stdout/stderr（上限 512KB）+ 可打断 TTS/miplayer 进程组

const std = @import("std");
const builtin = @import("builtin");
const aec_agc = @import("../audio/aec_agc.zig");

/// 播放子系统常量
pub const PLAYBACK_CHUNK_BYTES: usize = 3200; // 100ms @ 16k mono S16LE
pub const PLAYBACK_QUEUE_SLOTS: usize = 512; // 512+ chunk 长故事防截断（audit I.1）
pub const SHELL_OUTPUT_MAX: usize = 512 * 1024;
pub const NATIVE_POLL_MS: u32 = 30;
pub const NATIVE_DEDUP_MS: u64 = 3000;
pub const NATIVE_HOLD_MS: u64 = 2000;

pub const YieldPolicy = struct {
    /// 检测到原生唤醒后停播的时限
    stop_playback_ms: u32 = 80,
    /// 让位后重新武装本地唤醒的静默期
    rearm_delay_ms: u32 = 2000,
    /// 同一唤醒事件去重窗口
    dedup_window_ms: u32 = 3000,
};

// ---------------------------------------------------------------------------
// 1. LED 灯环控制（ubus call led show/shut {"L":1..3}）
// ---------------------------------------------------------------------------

pub const LedMode = enum(u8) {
    off = 0,
    listen = 1, // L1 蓝色聆听
    think = 2, // L2 思考动画
    speak = 3, // L3 播报动画
};

pub const LedController = struct {
    current: LedMode = .off,
    inflight_pid: std.posix.pid_t = 0,

    pub fn formatUbusCmd(action: enum { show, shut }, layer: u8, buf: []u8) ![]const u8 {
        const act_str = switch (action) {
            .show => "show",
            .shut => "shut",
        };
        return std.fmt.bufPrint(buf, "ubus -t 1 call led {s} '{{\"L\":{d}}}'", .{ act_str, layer });
    }

    fn spawnAsync(self: *LedController, io: std.Io, argv: []const []const u8) void {
        if (self.inflight_pid > 0) {
            if (tryReap(self.inflight_pid) == null) {
                _ = std.posix.kill(self.inflight_pid, .KILL) catch {};
                reapBlocking(self.inflight_pid);
            }
            self.inflight_pid = 0;
        }
        if (std.process.spawn(io, .{
            .argv = argv,
            .stdin = .ignore,
            .stdout = .ignore,
            .stderr = .ignore,
        })) |child| {
            self.inflight_pid = child.id orelse 0;
        } else |_| {}
    }

    pub fn reapIfDone(self: *LedController) void {
        if (self.inflight_pid > 0 and tryReap(self.inflight_pid) != null) {
            self.inflight_pid = 0;
        }
    }

    /// 切换灯环状态：异步 spawn ubus，主音频循环 0ms 阻塞。
    pub fn setMode(self: *LedController, io: std.Io, mode: LedMode) void {
        if (mode == self.current) return;
        if (mode == .off) {
            const old_json = layerJson(@backingInt(self.current));
            self.spawnAsync(io, &.{ "/bin/ubus", "-t", "1", "call", "led", "shut", old_json });
        } else if (self.current == .off) {
            const new_json = layerJson(@backingInt(mode));
            self.spawnAsync(io, &.{ "/bin/ubus", "-t", "1", "call", "led", "show", new_json });
        } else {
            const cmd = layerSwitchCmd(@backingInt(self.current), @backingInt(mode));
            self.spawnAsync(io, &.{ "/bin/sh", "-c", cmd });
        }
        self.current = mode;
    }

    /// 原生小爱接管恢复：若当前在 think/speak，仅 shut L2/L3，**绝不熄灭原生小爱的 L1 蓝色聆听灯环**！
    pub fn nativeTakeover(self: *LedController, io: std.Io) bool {
        const had_overlay = (self.current == .think or self.current == .speak);
        if (had_overlay) {
            self.spawnAsync(io, &.{
                "/bin/sh",
                "-c",
                "/bin/ubus -t 1 call led shut '{\"L\":2}' >/dev/null 2>&1; /bin/ubus -t 1 call led shut '{\"L\":3}' >/dev/null 2>&1",
            });
        }
        self.current = .off;
        return had_overlay;
    }

    /// 强制关闭本客户端控制的 L1/L2/L3 灯层并归位 .off（即使重启后软件态已是 .off 也能熄灭残留蓝环，不碰麦克风静音红灯）。
    pub fn forceOff(self: *LedController, io: std.Io) void {
        self.spawnAsync(io, &.{
            "/bin/sh",
            "-c",
            "/bin/ubus -t 1 call led shut '{\"L\":1}' >/dev/null 2>&1; /bin/ubus -t 1 call led shut '{\"L\":2}' >/dev/null 2>&1; /bin/ubus -t 1 call led shut '{\"L\":3}' >/dev/null 2>&1",
        });
        self.current = .off;
    }

    fn layerJson(l: u8) []const u8 {
        return switch (l) {
            1 => "{\"L\":1}",
            2 => "{\"L\":2}",
            3 => "{\"L\":3}",
            else => "{\"L\":1}",
        };
    }

    fn layerSwitchCmd(old_l: u8, new_l: u8) []const u8 {
        return switch (old_l) {
            1 => switch (new_l) {
                2 => "/bin/ubus -t 1 call led shut '{\"L\":1}' >/dev/null 2>&1; /bin/ubus -t 1 call led show '{\"L\":2}' >/dev/null 2>&1",
                3 => "/bin/ubus -t 1 call led shut '{\"L\":1}' >/dev/null 2>&1; /bin/ubus -t 1 call led show '{\"L\":3}' >/dev/null 2>&1",
                else => "/bin/ubus -t 1 call led shut '{\"L\":1}' >/dev/null 2>&1",
            },
            2 => switch (new_l) {
                1 => "/bin/ubus -t 1 call led shut '{\"L\":2}' >/dev/null 2>&1; /bin/ubus -t 1 call led show '{\"L\":1}' >/dev/null 2>&1",
                3 => "/bin/ubus -t 1 call led shut '{\"L\":2}' >/dev/null 2>&1; /bin/ubus -t 1 call led show '{\"L\":3}' >/dev/null 2>&1",
                else => "/bin/ubus -t 1 call led shut '{\"L\":2}' >/dev/null 2>&1",
            },
            else => switch (new_l) {
                1 => "/bin/ubus -t 1 call led shut '{\"L\":3}' >/dev/null 2>&1; /bin/ubus -t 1 call led show '{\"L\":1}' >/dev/null 2>&1",
                2 => "/bin/ubus -t 1 call led shut '{\"L\":3}' >/dev/null 2>&1; /bin/ubus -t 1 call led show '{\"L\":2}' >/dev/null 2>&1",
                else => "/bin/ubus -t 1 call led shut '{\"L\":3}' >/dev/null 2>&1",
            },
        };
    }
};

// ---------------------------------------------------------------------------
// 2. 音量控制（mysoftvol / mphelper）
// ---------------------------------------------------------------------------

pub const VolumeControl = struct {
    pub fn setVolume(io: std.Io, vol_0_100: u8) void {
        const clamped = @min(vol_0_100, 100);
        var buf: [16]u8 = undefined;
        const s = std.fmt.bufPrint(&buf, "{d}", .{clamped}) catch return;
        execQuiet(io, &.{ "/usr/bin/mphelper", "volume_set", s });
    }

    pub fn setMysoftvol(io: std.Io, pct_0_100: u8) void {
        const clamped = @min(pct_0_100, 100);
        var buf: [16]u8 = undefined;
        const s = std.fmt.bufPrint(&buf, "{d}%", .{clamped}) catch return;
        execQuiet(io, &.{ "/usr/bin/amixer", "sset", "mysoftvol", s });
    }
};

// ---------------------------------------------------------------------------
// 3. aplay 流式 PCM 播放队列（512 块防长故事截断 + 代际瞬时打断）
// ---------------------------------------------------------------------------

pub const AplayConfig = struct {
    pcm_device: []const u8 = "default", // LX06 无 Playback PCM（audit H.5）
    sample_rate: u32 = 24000,
    channels: u16 = 1,
    bits_per_sample: u16 = 16,
    period_size: u32 = 480,
    buffer_size: u32 = 1920,
    playback_gain: f32 = 2.60,
};

pub const AplayPlayer = struct {
    cfg: AplayConfig = .{},
    child: ?std.process.Child = null,
    io: ?std.Io = null,
    stdin_fd: std.posix.fd_t = -1,
    generation: std.atomic.Value(u32) = .init(0),
    playing: std.atomic.Value(bool) = .init(false),
    queued_chunks: std.atomic.Value(u32) = .init(0),

    pub fn init(cfg: AplayConfig) AplayPlayer {
        return .{ .cfg = cfg };
    }

    pub fn start(self: *AplayPlayer, io: std.Io) !void {
        if (self.stdin_fd >= 0) return;
        var fmt_b: [16]u8 = undefined;
        var rate_b: [16]u8 = undefined;
        var ch_b: [8]u8 = undefined;
        var bsz_b: [16]u8 = undefined;
        var psz_b: [16]u8 = undefined;

        const fmt_s = try std.fmt.bufPrint(&fmt_b, "S{d}_LE", .{self.cfg.bits_per_sample});
        const rate_s = try std.fmt.bufPrint(&rate_b, "{d}", .{self.cfg.sample_rate});
        const ch_s = try std.fmt.bufPrint(&ch_b, "{d}", .{self.cfg.channels});
        const bsz_s = try std.fmt.bufPrint(&bsz_b, "{d}", .{self.cfg.buffer_size});
        const psz_s = try std.fmt.bufPrint(&psz_b, "{d}", .{self.cfg.period_size});

        const argv = [_][]const u8{
            "/usr/bin/aplay", "--quiet",           "-t",            "raw",
            "-D",             self.cfg.pcm_device, "-f",            fmt_s,
            "-r",             rate_s,              "-c",            ch_s,
            "--buffer-size",  bsz_s,               "--period-size", psz_s,
            "-",
        };
        const child = try std.process.spawn(io, .{
            .argv = &argv,
            .stdin = .pipe,
            .stdout = .ignore,
            .stderr = .ignore,
        });
        self.io = io;
        self.child = child;
        self.stdin_fd = child.stdin.?.handle;
        self.playing.store(true, .release);
    }

    /// 写入一段 S16LE PCM（经过 playback_gain + 0.80 膝点 tanh 软限幅）；若代际已失效直接丢弃。
    pub fn writePcmS16(self: *AplayPlayer, io: std.Io, gen: u32, pcm_bytes: []const u8, scratch: []i16) !void {
        if (gen != self.generation.load(.acquire)) return;
        if (self.stdin_fd < 0) try self.start(io);
        const n_samples = pcm_bytes.len / 2;
        var pos: usize = 0;
        while (pos < n_samples) {
            if (gen != self.generation.load(.acquire)) return;
            const take = @min(scratch.len, n_samples - pos);
            for (0..take) |i| {
                const b = pcm_bytes[(pos + i) * 2 ..][0..2];
                scratch[i] = std.mem.readInt(i16, b, .little);
            }
            aec_agc.scalePcmS16InPlace(scratch[0..take], self.cfg.playback_gain);
            const raw = std.mem.sliceAsBytes(scratch[0..take]);
            const stdin_file = (self.child orelse return error.NotRunning).stdin orelse return error.NotRunning;
            stdin_file.writeStreamingAll(io, raw) catch |err| {
                self.stop();
                return err;
            };
            pos += take;
        }
    }

    /// 瞬时打断播放（递增代际 + 终止 aplay，满足 ~80ms 退让）。
    pub fn interrupt(self: *AplayPlayer) u32 {
        const new_gen = self.generation.fetchAdd(1, .acq_rel) + 1;
        self.stop();
        return new_gen;
    }

    pub fn stop(self: *AplayPlayer) void {
        self.playing.store(false, .release);
        self.queued_chunks.store(0, .release);
        if (self.child) |*ch| {
            // 先关闭 stdin 写端打破 aplay 的 pipe_wait 阻塞；Zig 0.17 Child.kill 先 SIGTERM+wait4
            // 后才关管道，而 ALSA aplay 在 SA_RESTART 下处理 SIGTERM 会回到 read(stdin) 导致与主线程死锁。
            if (ch.stdin) |stdin| {
                if (self.io) |io| stdin.close(io);
                ch.stdin = null;
            }
            if (ch.id) |pid| {
                if (builtin.os.tag == .linux or builtin.os.tag == .macos) {
                    _ = std.posix.kill(pid, .KILL) catch {};
                }
            }
            if (self.io) |io| {
                if (ch.id != null and (builtin.os.tag == .linux or builtin.os.tag == .macos)) {
                    _ = ch.wait(io) catch {};
                } else {
                    ch.kill(io);
                }
            }
            self.child = null;
        }
        self.stdin_fd = -1;
    }
};

// ---------------------------------------------------------------------------
// 4. 原生小爱唤醒监听（/tmp/log/messages 30ms 轮询 + 1.94.41 流式日志防误判）
// ---------------------------------------------------------------------------

pub const NativeEvent = enum {
    none,
    wake,
    dialog_end,
};

pub const NativeWakeMonitor = struct {
    log_path: []const u8 = "/tmp/log/messages",
    policy: YieldPolicy = .{},
    last_inode: u64 = 0,
    offset: u64 = 0,
    initialized: bool = false,
    last_wake_ms: u64 = 0,
    hold_until_ms: u64 = 0,
    partial: [16 * 1024]u8 = undefined,
    partial_len: usize = 0,

    /// 就地初始化（消除 16.5 KB .rodata 静态零模板拷贝）。
    pub fn initInPlace(self: *NativeWakeMonitor) void {
        self.log_path = "/tmp/log/messages";
        self.policy = .{};
        self.last_inode = 0;
        self.offset = 0;
        self.initialized = false;
        self.last_wake_ms = 0;
        self.hold_until_ms = 0;
        self.partial_len = 0;
    }

    /// 判定单行日志是否为原生「小爱同学」真实唤醒或结束事件（audit G.1）。
    /// 兼容 1.94.41：流式播报 Speak / SpeakStream / FinishStream 绝不误判为唤醒。
    pub fn classifyLine(line: []const u8) NativeEvent {
        // 明确排除 1.94.41 原生流式 TTS 日志
        if (std.mem.indexOf(u8, line, "SpeakStream") != null or
            std.mem.indexOf(u8, line, "FinishStream") != null)
        {
            return .none;
        }
        // LX06 原生唤醒模式串
        if (std.mem.indexOf(u8, line, "mipns-xiaomi[") != null) {
            if (std.mem.indexOf(u8, line, "real wakeup--") != null or
                std.mem.indexOf(u8, line, "send real_wakeup event") != null)
            {
                return .wake;
            }
            if (std.mem.indexOf(u8, line, "dialog finish!") != null or
                std.mem.indexOf(u8, line, "asr timeout!") != null)
            {
                return .dialog_end;
            }
        }
        if (std.mem.indexOf(u8, line, "mico_aivs_lab[") != null and
            std.mem.indexOf(u8, line, "WAKEUP_REAL:") != null)
        {
            return .wake;
        }
        // OH2P 兼容
        if (std.mem.indexOf(u8, line, "wakeup.sh: asrstart") != null) return .wake;
        if (std.mem.indexOf(u8, line, "wakeup.sh: asrend") != null) return .dialog_end;
        return .none;
    }

    /// 喂入一行文本（带 3s 去重 + 2s hold 重武装，供文件轮询和单测共用）。
    pub fn feedLine(self: *NativeWakeMonitor, line: []const u8, now_ms: u64) NativeEvent {
        const ev = classifyLine(line);
        if (ev == .wake) {
            if (self.last_wake_ms != 0 and now_ms -| self.last_wake_ms < self.policy.dedup_window_ms) {
                return .none; // 3s 内去重
            }
            self.last_wake_ms = now_ms;
            self.hold_until_ms = now_ms + self.policy.rearm_delay_ms;
            return .wake;
        }
        return ev;
    }

    /// 是否处于原生唤醒后的 2s 静默屏蔽窗内（阻塞本地 KWS 与云端上行）。
    pub fn isBlocked(self: *const NativeWakeMonitor, now_ms: u64) bool {
        return now_ms < self.hold_until_ms;
    }

    /// Linux 4.9 兼容文件长度查询（绕过 Zig 0.17 `file.stat` 硬调 `statx` 在 4.9 内核返回 ENOSYS 的问题）。
    pub fn fileSizeCompat(io: std.Io, file: std.Io.File) !u64 {
        if (builtin.os.tag == .linux) {
            const linux = std.os.linux;
            if (@sizeOf(usize) == 8) {
                const rc = linux.lseek(file.handle, 0, linux.SEEK.END);
                if (linux.errno(rc) != .SUCCESS) return error.Unexpected;
                return rc;
            } else {
                var res: linux.off_t = 0;
                const rc = linux.llseek(file.handle, 0, &res, linux.SEEK.END);
                if (linux.errno(rc) != .SUCCESS or res < 0) return error.Unexpected;
                return @intCast(res);
            }
        }
        return (try file.stat(io)).size;
    }

    /// 轮询一次 `/tmp/log/messages`（追踪文件头签名与截断轮转，兼容 Linux 4.9，首次打开跳到文件尾）。
    pub fn pollFile(self: *NativeWakeMonitor, io: std.Io, now_ms: u64) NativeEvent {
        const dir = std.Io.Dir.cwd();
        const file = dir.openFile(io, self.log_path, .{}) catch return .none;
        defer file.close(io);
        const size = fileSizeCompat(io, file) catch return .none;

        // 用文件首 64 字节指纹代替 statx inode，全内核/全架构检测日志轮转
        var head_buf: [64]u8 = undefined;
        const head_n = if (size > 0) (file.readPositionalAll(io, &head_buf, 0) catch 0) else 0;
        const head_sig: u64 = if (head_n > 0) std.hash.Wyhash.hash(0, head_buf[0..head_n]) else 0;

        if (!self.initialized) {
            self.last_inode = head_sig;
            self.offset = size; // 首次跳过历史日志
            self.initialized = true;
            return .none;
        }
        if (size < self.offset or (head_sig != 0 and self.last_inode != 0 and head_sig != self.last_inode)) {
            // 文件轮转或被截断
            self.last_inode = head_sig;
            self.offset = 0;
            self.partial_len = 0;
        } else if (self.last_inode == 0 and head_sig != 0) {
            self.last_inode = head_sig;
        }
        if (size == self.offset) return .none;

        var buf: [4096]u8 = undefined;
        var out_ev: NativeEvent = .none;
        while (self.offset < size) {
            const n = file.readPositionalAll(io, &buf, self.offset) catch break;
            if (n == 0) break;
            self.offset += n;
            for (buf[0..n]) |ch| {
                if (ch == '\n') {
                    const ev = self.feedLine(self.partial[0..self.partial_len], now_ms);
                    if (ev == .wake) out_ev = .wake else if (out_ev == .none and ev == .dialog_end) out_ev = .dialog_end;
                    self.partial_len = 0;
                } else if (self.partial_len < self.partial.len) {
                    self.partial[self.partial_len] = ch;
                    self.partial_len += 1;
                }
            }
        }
        return out_ev;
    }
};

// ---------------------------------------------------------------------------
// 5. Shell 命令执行（供 open-xiaoai run_shell / stop_tts）
// ---------------------------------------------------------------------------

pub const ShellResult = struct {
    stdout: []u8,
    stderr: []u8,
    exit_code: i32,

    pub fn deinit(self: *ShellResult, gpa: std.mem.Allocator) void {
        gpa.free(self.stdout);
        gpa.free(self.stderr);
    }
};

pub fn runShell(io: std.Io, script: []const u8, gpa: std.mem.Allocator) !ShellResult {
    const res = try std.process.run(gpa, io, .{
        .argv = &.{ "/bin/sh", "-c", script },
        .stdout_limit = .limited(SHELL_OUTPUT_MAX),
        .stderr_limit = .limited(SHELL_OUTPUT_MAX),
    });
    const code: i32 = switch (res.term) {
        .exited => |c| @intCast(c),
        else => -1,
    };
    return .{
        .stdout = res.stdout,
        .stderr = res.stderr,
        .exit_code = code,
    };
}

fn execQuiet(io: std.Io, args: []const []const u8) void {
    var child = std.process.spawn(io, .{
        .argv = args,
        .stdin = .ignore,
        .stdout = .ignore,
        .stderr = .ignore,
    }) catch return;
    _ = child.wait(io) catch child.kill(io);
}

// ---------------------------------------------------------------------------
// 5b. open-xiaoai 媒体桥系统薄封装（Round 2 任务书：进程组 spawn / kill / 收尸）
//     策略层（超时档位、quiet 分类、异步泵）在 src/client/ox_shell.zig。
// ---------------------------------------------------------------------------

/// 以独立进程组长 spawn `/bin/sh -c <script>`（SpawnOptions.pgid=0 → 子进程
/// setpgid(0,0)，进程组 id == 子 pid），stdout/stderr 走管道。返回的 Child
/// 仅取 `.id`/`.stdout.handle`/`.stderr.handle` 三个字段——收尸与终止由
/// `tryReap`/`killProcessGroup` 负责，**不得**再调该 Child 的 wait/kill
/// （会与手动 waitpid 竞争）。
pub fn spawnShellPgid(io: std.Io, script: []const u8) !std.process.Child {
    return try std.process.spawn(io, .{
        .argv = &.{ "/bin/sh", "-c", script },
        .stdin = .ignore,
        .stdout = .pipe,
        .stderr = .pipe,
        .pgid = 0,
    });
}

/// 杀整个进程组（SIGKILL）再补杀组长，容错处理组已消失。
pub fn killProcessGroup(pid: std.posix.pid_t) void {
    if (pid <= 0) return;
    const pgid: std.posix.pid_t = -pid;
    _ = std.posix.kill(pgid, .KILL) catch {};
    _ = std.posix.kill(pid, .KILL) catch {};
}

/// 零 fork 的内核 ALSA 播放状态快筛（< 5 µs）。
pub const AlsaHwState = enum { closed, open_idle, running, unavailable };

pub fn probeAlsaPlaybackHw(io: std.Io) AlsaHwState {
    if (builtin.os.tag != .linux) return .unavailable;
    const f = std.Io.Dir.cwd().openFile(io, "/proc/asound/card0/pcm0p/sub0/status", .{}) catch
        return .unavailable;
    defer f.close(io);
    var buf: [64]u8 = undefined;
    const n = f.readPositionalAll(io, &buf, 0) catch return .unavailable;
    const slice = buf[0..n];
    if (std.mem.startsWith(u8, slice, "closed")) return .closed;
    if (std.mem.indexOf(u8, slice, "RUNNING") != null) return .running;
    return .open_idle;
}

/// 非阻塞收尸：仍在运行返回 null；已退出返回 exit code（信号终止按 0xFF）。
/// 与 `spawnShellPgid` 配对使用（不能与 Child.wait 混用）。
pub fn tryReap(pid: std.posix.pid_t) ?u32 {
    if (pid <= 0) return null;
    if (builtin.os.tag == .linux) {
        const linux = std.os.linux;
        var status: i32 = 0;
        const rc = linux.wait4(pid, &status, linux.W.NOHANG, null);
        if (linux.errno(rc) != .SUCCESS) return 0xFF;
        if (rc == 0) return null;
        const s: u32 = @bitCast(status);
        if (s == 0) return 0;
        return if (linux.W.IFEXITED(s)) linux.W.EXITSTATUS(s) else 0xFF;
    } else {
        var status: c_int = 0;
        const rc = std.c.waitpid(pid, &status, std.c.W.NOHANG);
        if (rc == 0) return null; // 仍在运行
        if (rc < 0) return 0xFF; // ECHILD 等：当已退出处理，避免僵尸循环
        const s: u32 = @bitCast(status);
        if (s == 0) return 0;
        if (std.c.W.IFEXITED(s)) return std.c.W.EXITSTATUS(s);
        return 0xFF;
    }
}

/// 阻塞收尸（deinit/退出路径专用；评审 P1-4 防僵尸）。EINTR 重试，
/// ECHILD（已被 pump 收掉）等其余情况直接返回，绝不挂死。
pub fn reapBlocking(pid: std.posix.pid_t) void {
    if (pid <= 0) return;
    if (builtin.os.tag == .linux) {
        const linux = std.os.linux;
        var status: i32 = 0;
        while (true) {
            const rc = linux.wait4(pid, &status, 0, null);
            if (rc == @as(usize, @intCast(pid))) return;
            if (linux.errno(rc) == .INTR) continue;
            return;
        }
    } else {
        var status: c_int = 0;
        while (true) {
            const rc = std.c.waitpid(pid, &status, 0);
            if (rc == pid) return; // 收到了
            if (rc < 0 and std.posix.errno(rc) == .INTR) continue;
            return; // ECHILD 等：无此子进程（已收）或不可等待
        }
    }
}

/// 把 fd 置 O_NONBLOCK（评审 P0-3：输出管道非阻塞化，杜绝未就绪阻塞读
/// 卡死 ox 线程）。失败返回 false（调用方退化为「严格 revents 检查 + 单读」路径）。
pub fn setNonblocking(fd: std.posix.fd_t) bool {
    if (builtin.os.tag == .linux) {
        const linux = std.os.linux;
        const fl = linux.fcntl(fd, linux.F.GETFL, @as(usize, 0));
        if (linux.errno(fl) != .SUCCESS) return false;
        const nb: usize = @as(u32, @bitCast(linux.O{ .NONBLOCK = true }));
        const rc = linux.fcntl(fd, linux.F.SETFL, fl | nb);
        return linux.errno(rc) == .SUCCESS;
    } else {
        const rc = std.c.fcntl(fd, std.posix.F.GETFL);
        if (rc < 0) return false;
        // 全平台 O 均为 packed struct(u32)：位掩码经 bitCast 取出
        const nb: c_int = @intCast(@as(u32, @bitCast(std.posix.O{ .NONBLOCK = true })));
        return std.c.fcntl(fd, std.posix.F.SETFL, @as(c_int, @truncate(rc)) | nb) >= 0;
    }
}

/// 清除 fd 的 O_NONBLOCK 标志，恢复阻塞模式（供非阻塞 TCP connect 完成后复位）。
pub fn setBlocking(fd: std.posix.fd_t) bool {
    if (builtin.os.tag == .linux) {
        const linux = std.os.linux;
        const fl = linux.fcntl(fd, linux.F.GETFL, @as(usize, 0));
        if (linux.errno(fl) != .SUCCESS) return false;
        const nb: usize = @as(u32, @bitCast(linux.O{ .NONBLOCK = true }));
        const rc = linux.fcntl(fd, linux.F.SETFL, fl & ~nb);
        return linux.errno(rc) == .SUCCESS;
    } else {
        const rc = std.c.fcntl(fd, std.posix.F.GETFL);
        if (rc < 0) return false;
        const nb: c_int = @intCast(@as(u32, @bitCast(std.posix.O{ .NONBLOCK = true })));
        return std.c.fcntl(fd, std.posix.F.SETFL, @as(c_int, @truncate(rc)) & ~nb) >= 0;
    }
}

/// 等待任一 fd 可读（posix.poll 薄封装），返回就绪 fd 数。
pub fn pollReadable(fds: []std.posix.pollfd, timeout_ms: i32) !usize {
    return std.posix.poll(fds, timeout_ms);
}

/// 就绪 fd 上的非持久读（posix.read；poll 已保证不阻塞）。
pub fn readReady(fd: std.posix.fd_t, buf: []u8) !usize {
    return std.posix.read(fd, buf);
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "yield policy timing constants" {
    const p = YieldPolicy{};
    try std.testing.expectEqual(@as(u32, 80), p.stop_playback_ms);
    try std.testing.expectEqual(@as(u32, 2000), p.rearm_delay_ms);
    try std.testing.expectEqual(@as(u32, 3000), p.dedup_window_ms);
}

test "NativeWakeMonitor detects LX06 wakeups, deduplicates 3s, holds 2s, ignores 1.94.41 SpeakStream" {
    var mon = NativeWakeMonitor{};

    // 1.94.41 原生流式播报日志绝不误触发
    try std.testing.expectEqual(
        NativeEvent.none,
        mon.feedLine("Dec 21 15:00:01 LX06 mico_aivs_lab[2548]: SpeakStream chunk=3 FinishStream", 10_000),
    );

    // mipns-xiaomi real wakeup-- 触发唤醒
    try std.testing.expectEqual(
        NativeEvent.wake,
        mon.feedLine("Dec 21 15:00:05 LX06 mipns-xiaomi[1268]: real wakeup-- score=0.92", 15_000),
    );
    try std.testing.expect(mon.isBlocked(16_500)); // 2s hold 内阻塞
    try std.testing.expect(!mon.isBlocked(17_001)); // 2s 后自动重武装

    // 3s 内 mico_aivs_lab 紧跟的 WAKEUP_REAL: 必须被去重
    try std.testing.expectEqual(
        NativeEvent.none,
        mon.feedLine("Dec 21 15:00:06 LX06 mico_aivs_lab[2548]: WAKEUP_REAL: xiaoi", 16_000),
    );
    // 超过 3s 后再次唤醒可正常触发
    try std.testing.expectEqual(
        NativeEvent.wake,
        mon.feedLine("Dec 21 15:00:09 LX06 mico_aivs_lab[2548]: WAKEUP_REAL: xiaoi", 18_500),
    );
    try std.testing.expectEqual(
        NativeEvent.dialog_end,
        mon.feedLine("Dec 21 15:00:12 LX06 mipns-xiaomi[1268]: dialog finish!", 21_000),
    );
}

test "LedController command formatting and nativeTakeover preserves L1 ring" {
    var buf: [64]u8 = undefined;
    const cmd = try LedController.formatUbusCmd(.show, 2, &buf);
    try std.testing.expectEqualStrings("ubus -t 1 call led show '{\"L\":2}'", cmd);

    var led = LedController{ .current = .listen };
    // 在 listen 态让位不触发 L2/L3 shut，且回 off 记账
    try std.testing.expect(!led.nativeTakeover(std.testing.io));
    try std.testing.expectEqual(LedMode.off, led.current);
}

test "runShell executes sh -c and captures stdout and exit code" {
    var res = try runShell(std.testing.io, "echo hello_lx06", std.testing.allocator);
    defer res.deinit(std.testing.allocator);
    try std.testing.expectEqual(@as(i32, 0), res.exit_code);
    try std.testing.expectEqualStrings("hello_lx06\n", res.stdout);
}

test "AplayPlayer stop terminates SIGTERM-ignoring pipe reader without deadlock" {
    const io = std.testing.io;
    const child = try std.process.spawn(io, .{
        .argv = &.{ "/bin/sh", "-c", "trap '' TERM; cat > /dev/null" },
        .stdin = .pipe,
        .stdout = .ignore,
        .stderr = .ignore,
    });
    var player = AplayPlayer.init(.{});
    player.io = io;
    player.child = child;
    player.stdin_fd = child.stdin.?.handle;
    player.playing.store(true, .release);

    _ = player.interrupt();
    try std.testing.expect(!player.playing.load(.acquire));
    try std.testing.expect(player.child == null);
    try std.testing.expectEqual(@as(std.posix.fd_t, -1), player.stdin_fd);
}
