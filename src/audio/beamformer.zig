//! LX06 六麦波束成形（Phase 3）。
//!
//! 已依 docs/audit/lx06-dsp-protocol.md C 节勘误：
//! - 六麦角度：+150/+90/+30/-30/-90/-150°（ch0 从 +150° 起，非 0° 均分）。
//! - DSB 延迟：`d = 2.0 + proj·(16000/343)`（样本，含基线偏移 2.0）；
//!   心形 rear 延迟 ≈ 4.72..4.83 样本；EQ 一阶 `st = 0.45(f - r) + 0.82·st`。
//! - TV 噪声判定：漏桶 250 帧（2.5s）+ 三段 ratio 门限（4.0e-5 / 2.2 / 1.5e-5 / 1.8）。
//! - 安静 DOA 择优：`best_e > 8.0e-6 且 > min×1.35`；方向切换 10ms crossfade。

const std = @import("std");

/// 阵列半径（米）——6 麦正六边形。
pub const ARRAY_RADIUS_M: f32 = 0.0350;
pub const NUM_MICS: usize = 6;
pub const NUM_DIRECTIONS: usize = 12; // 30° 步进
pub const SOUND_SPEED_MPS: f32 = 343.0;
/// DSB 延迟基线偏移（样本）
pub const DELAY_BASELINE: f32 = 2.0;

/// ch0..ch5 在正六边形上的角度（度），与 C 节坐标表一致。
pub const MIC_ANGLES_DEG = [NUM_MICS]f32{ 150.0, 90.0, 30.0, -30.0, -90.0, -150.0 };

test "array geometry: hexagon mic angles and max aperture delay" {
    try std.testing.expectEqual(@as(f32, 150.0), MIC_ANGLES_DEG[0]);
    try std.testing.expectEqual(@as(f32, -150.0), MIC_ANGLES_DEG[5]);
    // 最大孔径延迟上界（对面麦，直径 7cm）：0.07/343 ≈ 204us ≈ 3.26 样本@16k，
    // 加基线 2.0 后仍在 31-tap FIR 支持范围内。
    const max_delay_samples = 2.0 * ARRAY_RADIUS_M / SOUND_SPEED_MPS * 16000.0;
    try std.testing.expect(max_delay_samples < 4.0);
}
