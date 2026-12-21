//! arecord 子进程管道采集（Phase 3）。
//!
//! 精确参数（已依 docs/audit/lx06-dsp-protocol.md A 节勘误）：
//!   `arecord -D noop -f S32_LE -r 48000 -c 8 --buffer-size 6144 --period-size 768`
//!   管道 F_SETPIPE_SZ 1MB；应用 chunk 4320 帧（90ms）；dispatch 队列 <= 16。
//!   ch0..ch5 = 六麦 R=3.50cm 六边形（+150/+90/+30/-30/-90/-150°）；
//!   ch6 预留；ch7 = 回采参考（取**高 16 位**，`>>16`，非 SPEC 早期假设的右移 8）。
//!   ch3 bug 根因 = OH2P 把 4 号实体麦当回采导致 WebRTC 自消人声。

const std = @import("std");
pub const RingBuffer = @import("ring_buffer.zig").RingBuffer;

pub const CaptureParams = struct {
    /// ALSA 设备名（LX06 asound.conf 别名 noop）
    alsa_device: []const u8 = "noop",
    sample_rate: u32 = 48000,
    channels: u16 = 8,
    /// s32 右移档位：14=原厂 / 13=+6dB 推荐 / 12=极高（合法范围 8..16）
    s32_shift: u5 = 13,
    /// 管道缓冲字节
    pipe_size_bytes: usize = 1 << 20,
};

test "capture params defaults match LX06 native format" {
    const p = CaptureParams{};
    try std.testing.expectEqualStrings("noop", p.alsa_device);
    try std.testing.expectEqual(@as(u32, 48000), p.sample_rate);
    try std.testing.expectEqual(@as(u16, 8), p.channels);
    try std.testing.expectEqual(@as(u5, 13), p.s32_shift);
}
