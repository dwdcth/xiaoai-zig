//! arecord 子进程管道采集（Phase 3）。
//!
//! 精确参数（已依 docs/audit/lx06-dsp-protocol.md A 节勘误）：
//!   `arecord --quiet -t raw -D noop -f S32_LE -r 48000 -c 8 --buffer-size 6144 --period-size 768`
//!   管道 F_SETPIPE_SZ 先试 1MB、失败回退 512KB；应用 chunk 4320 帧（90ms = 138240 B）；
//!   ch0..ch5 = 六麦 R=3.50cm 六边形（+150/+90/+30/-30/-90/-150°）；
//!   ch6 预留；ch7 = 回采参考（取**高 16 位**，`>>16`）。

const std = @import("std");
const builtin = @import("builtin");
pub const RingBuffer = @import("ring_buffer.zig").RingBuffer;

pub const NATIVE_SAMPLE_RATE: u32 = 48000;
pub const NATIVE_CHANNELS: usize = 8;
pub const BYTES_PER_SAMPLE: usize = 4; // S32_LE
pub const BYTES_PER_FRAME: usize = NATIVE_CHANNELS * BYTES_PER_SAMPLE; // 32 B
pub const PERIOD_FRAMES: usize = 768; // 16ms = 2× LX06 dsnoop period 384
pub const PERIOD_BYTES: usize = PERIOD_FRAMES * BYTES_PER_FRAME; // 24576 B
pub const BUFFER_FRAMES: usize = 6144; // 128ms
pub const CHUNK_FRAMES_48K: usize = 4320; // 90ms @ 48k -> 1440 帧 @ 16k
pub const CHUNK_BYTES_48K: usize = CHUNK_FRAMES_48K * BYTES_PER_FRAME; // 138240 B

/// Linux F_SETPIPE_SZ（在非 Linux 宿主机仅作占位）
const LINUX_F_SETPIPE_SZ: i32 = 1031;

pub const CaptureParams = struct {
    /// ALSA 设备名（LX06 asound.conf 别名 noop）
    alsa_device: []const u8 = "noop",
    sample_rate: u32 = NATIVE_SAMPLE_RATE,
    channels: u16 = NATIVE_CHANNELS,
    buffer_size: u32 = BUFFER_FRAMES,
    period_size: u32 = PERIOD_FRAMES,
    /// s32 右移档位：14=原厂 / 13=+6dB 推荐 / 12=极高（合法范围 8..16）
    s32_shift: u5 = 13,
    /// 管道缓冲字节（先试 1MB，失败回退 512KB）
    pipe_size_bytes: usize = 1 << 20,

    pub fn validate(self: CaptureParams) !void {
        if (self.s32_shift < 8 or self.s32_shift > 16) return error.InvalidS32Shift;
        if (self.sample_rate == 0 or self.channels == 0) return error.InvalidAudioFormat;
    }
};

/// 提取 48k/8ch/S32_LE 交错帧中的 ch7 功放回采（取**高 16 位** `>> 16`，勘误 #1）。
pub fn extractRefCh7S32(interleaved_s32: []const i32, out_ref: []i16) usize {
    const frames = @min(interleaved_s32.len / NATIVE_CHANNELS, out_ref.len);
    for (0..frames) |i| {
        const raw = interleaved_s32[i * NATIVE_CHANNELS + 7];
        out_ref[i] = @intCast(std.math.clamp(raw >> 16, -32768, 32767));
    }
    return frames;
}

/// 异步 arecord 子进程采集器：后台读线程把 48k/8ch/S32_LE 裸 PCM 推入 SPSC RingBuffer。
pub const ArecordCapture = struct {
    params: CaptureParams,
    ring: RingBuffer,
    running: std.atomic.Value(bool) = .init(false),
    overruns: std.atomic.Value(u32) = .init(0),
    dropped_bytes: std.atomic.Value(u64) = .init(0),
    child_pid: std.posix.pid_t = -1,
    stdout_fd: std.posix.fd_t = -1,
    reader_thread: ?std.Thread = null,

    pub fn init(params: CaptureParams, ring_backing: []u8) !ArecordCapture {
        try params.validate();
        return .{
            .params = params,
            .ring = try RingBuffer.init(ring_backing),
        };
    }

    /// 尝试扩容匿名管道缓冲（Linux F_SETPIPE_SZ：先试 1MB，失败回退 512KB）。
    fn tryGrowPipe(fd: std.posix.fd_t, target: usize) void {
        if (builtin.os.tag != .linux) return;
        const c = std.os.linux;
        const rc1 = c.fcntl(fd, LINUX_F_SETPIPE_SZ, target);
        if (@as(isize, @bitCast(rc1)) < 0) {
            _ = c.fcntl(fd, LINUX_F_SETPIPE_SZ, @as(usize, 512 * 1024));
        }
    }

    /// 启动 arecord 子进程与后台读线程（仅 Linux/POSIX 运行时使用）。
    pub fn start(self: *ArecordCapture) !void {
        if (self.running.load(.acquire)) return;
        const pipe_fds = try std.posix.pipe();
        errdefer {
            std.posix.close(pipe_fds[0]);
            std.posix.close(pipe_fds[1]);
        }
        tryGrowPipe(pipe_fds[0], self.params.pipe_size_bytes);

        const pid = try std.posix.fork();
        if (pid == 0) {
            // 子进程：stdout 重定向到管道写端，exec arecord
            std.posix.close(pipe_fds[0]);
            std.posix.dup2(pipe_fds[1], std.posix.STDOUT_FILENO) catch std.posix.exit(127);
            std.posix.close(pipe_fds[1]);

            var dev_buf: [64]u8 = undefined;
            var rate_buf: [16]u8 = undefined;
            var ch_buf: [8]u8 = undefined;
            var bsz_buf: [16]u8 = undefined;
            var psz_buf: [16]u8 = undefined;

            const dev_z = std.fmt.bufPrintZ(&dev_buf, "{s}", .{self.params.alsa_device}) catch std.posix.exit(127);
            const rate_z = std.fmt.bufPrintZ(&rate_buf, "{d}", .{self.params.sample_rate}) catch std.posix.exit(127);
            const ch_z = std.fmt.bufPrintZ(&ch_buf, "{d}", .{self.params.channels}) catch std.posix.exit(127);
            const eff_buf = if (self.params.sample_rate >= 48000) @max(self.params.buffer_size, BUFFER_FRAMES) else self.params.buffer_size;
            const bsz_z = std.fmt.bufPrintZ(&bsz_buf, "{d}", .{eff_buf}) catch std.posix.exit(127);
            const psz_z = std.fmt.bufPrintZ(&psz_buf, "{d}", .{self.params.period_size}) catch std.posix.exit(127);

            const argv = [_:null]?[*:0]const u8{
                "/usr/bin/arecord",
                "--quiet",
                "-t",
                "raw",
                "-D",
                dev_z.ptr,
                "-f",
                "S32_LE",
                "-r",
                rate_z.ptr,
                "-c",
                ch_z.ptr,
                "--buffer-size",
                bsz_z.ptr,
                "--period-size",
                psz_z.ptr,
                null,
            };
            const envp = [_:null]?[*:0]const u8{ "PATH=/usr/bin:/bin", null };
            const err = std.posix.execveZ("/usr/bin/arecord", &argv, &envp);
            _ = err;
            std.posix.exit(127);
        }

        // 父进程：关闭写端，拉起读线程
        std.posix.close(pipe_fds[1]);
        self.child_pid = pid;
        self.stdout_fd = pipe_fds[0];
        self.running.store(true, .release);
        self.reader_thread = try std.Thread.spawn(.{}, readLoop, .{self});
    }

    pub fn stop(self: *ArecordCapture) void {
        self.running.store(false, .release);
        if (self.child_pid > 0) {
            std.posix.kill(self.child_pid, std.posix.SIG.TERM) catch {};
        }
        if (self.stdout_fd >= 0) {
            std.posix.close(self.stdout_fd);
            self.stdout_fd = -1;
        }
        if (self.reader_thread) |th| {
            th.join();
            self.reader_thread = null;
        }
        if (self.child_pid > 0) {
            _ = std.posix.waitpid(self.child_pid, 0);
            self.child_pid = -1;
        }
    }

    fn readLoop(self: *ArecordCapture) void {
        var tmp: [PERIOD_BYTES]u8 = undefined;
        while (self.running.load(.acquire)) {
            const n = std.posix.read(self.stdout_fd, &tmp) catch break;
            if (n == 0) break;
            const wrote = self.ring.write(tmp[0..n]);
            if (wrote < n) {
                _ = self.dropped_bytes.fetchAdd(n - wrote, .monotonic);
                _ = self.overruns.fetchAdd(1, .monotonic);
            }
        }
    }

    /// 消费者从环形缓冲读取一整块 90ms（4320 帧 = 138240 B）原始 S32_LE 数据。
    /// 若尚不足一整块返回 false（非阻塞）。
    pub fn readChunk48k(self: *ArecordCapture, out_bytes: *[CHUNK_BYTES_48K]u8) bool {
        if (self.ring.readable() < CHUNK_BYTES_48K) return false;
        const got = self.ring.read(out_bytes);
        return got == CHUNK_BYTES_48K;
    }
};

/// 格式化 arecord 命令行字符串（供日志/单测验证参数精确对齐审计 A.1）。
pub fn formatArecordCmd(params: CaptureParams, buf: []u8) ![]const u8 {
    const eff_buf = if (params.sample_rate >= 48000) @max(params.buffer_size, BUFFER_FRAMES) else params.buffer_size;
    return std.fmt.bufPrint(
        buf,
        "arecord --quiet -t raw -D {s} -f S32_LE -r {d} -c {d} --buffer-size {d} --period-size {d}",
        .{ params.alsa_device, params.sample_rate, params.channels, eff_buf, params.period_size },
    );
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "capture params defaults match LX06 native format" {
    const p = CaptureParams{};
    try p.validate();
    try std.testing.expectEqualStrings("noop", p.alsa_device);
    try std.testing.expectEqual(@as(u32, 48000), p.sample_rate);
    try std.testing.expectEqual(@as(u16, 8), p.channels);
    try std.testing.expectEqual(@as(u5, 13), p.s32_shift);

    var cmd_buf: [256]u8 = undefined;
    const cmd = try formatArecordCmd(p, &cmd_buf);
    try std.testing.expectEqualStrings(
        "arecord --quiet -t raw -D noop -f S32_LE -r 48000 -c 8 --buffer-size 6144 --period-size 768",
        cmd,
    );

    const bad = CaptureParams{ .s32_shift = 7 };
    try std.testing.expectError(error.InvalidS32Shift, bad.validate());
}

test "extractRefCh7S32 takes high 16 bits (>>16) and ignores ch3/low bits" {
    var frame: [16]i32 = @splat(0);
    // 帧 0：ch3 放人声干扰，ch7 高 16 位放 +12345、低 16 位放垃圾 0x7777
    frame[3] = 0x5555_0000;
    frame[7] = (@as(i32, 12345) << 16) | 0x7777;
    // 帧 1：ch7 高 16 位放 -4321
    frame[8 + 7] = @as(i32, -4321) << 16;

    var out: [2]i16 = undefined;
    const n = extractRefCh7S32(&frame, &out);
    try std.testing.expectEqual(@as(usize, 2), n);
    try std.testing.expectEqual(@as(i16, 12345), out[0]);
    try std.testing.expectEqual(@as(i16, -4321), out[1]);
}
