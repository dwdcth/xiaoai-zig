//! 80 维 Kaldi mel Fbank 前端（Phase 2）。
//!
//! 规格：16kHz / 25ms 窗 / 10ms 移帧 / Povey 窗 / 预加重 0.97 /
//! 512 点实 FFT / 80 mel 滤波器组。输出对齐 sherpa-onnx zipformer 前端
//! （训练侧特征规格以 docs/audit/lx06-dsp-protocol.md 的 F 节复核）。

const std = @import("std");

pub const FRAME_MS: u32 = 25;
pub const HOP_MS: u32 = 10;
pub const SAMPLE_RATE: u32 = 16000;
pub const FRAME_LEN: usize = SAMPLE_RATE * FRAME_MS / 1000; // 400
pub const HOP_LEN: usize = SAMPLE_RATE * HOP_MS / 1000; // 160
pub const FFT_SIZE: usize = 512;
pub const NUM_MEL_BINS: usize = 80;

test "fbank geometry constants" {
    try std.testing.expectEqual(@as(usize, 400), FRAME_LEN);
    try std.testing.expectEqual(@as(usize, 160), HOP_LEN);
    try std.testing.expect(FFT_SIZE >= FRAME_LEN); // 零填充到 512
}
