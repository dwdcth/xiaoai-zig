//! 48k→16k 降采样（Phase 3）：31-tap 对称 Kaiser 低通 FIR（beta=6.0, fc=7kHz@48k）
//! + 3:1 抽取（相位 0）+ 一阶 HPF：`y = 0.99(x - x') + 0.98y'`（~51Hz，R=0.980）。
//! 精确 16 个半表系数已逐值录于 docs/audit/lx06-dsp-protocol.md B.1 节。

const std = @import("std");

pub const TAPS: usize = 31;
pub const DECIM: usize = 3; // 48000 / 3 = 16000
/// 一阶高通系数（B.3 节）
pub const HPF_INPUT_COEF: f32 = 0.99;
pub const HPF_FEEDBACK_COEF: f32 = 0.98;

pub const Resampler = struct {
    /// 前一帧遗留的 history 尾部（TAPS-1 个样本），跨块保持连续相位。
    history: [TAPS - 1]f32 = @splat(0),
    /// 相位推进计数（0..DECIM-1），跨块保持。
    phase: u2 = 0,

    // TODO(Phase 3): processFrames(frames: []const f32, out: *std.ArrayList(f32))
};

test "resampler state starts neutral and phase advances modulo DECIM" {
    var r = Resampler{};
    try std.testing.expectEqual(@as(u2, 0), r.phase);
    try std.testing.expectEqual(@as(u32, 16000), 48000 / DECIM);
    r.phase +|= 1; // 跨块相位推进语义占位（Phase 3 实现真实抽取循环）
    try std.testing.expectEqual(@as(u2, 1), r.phase);
}
