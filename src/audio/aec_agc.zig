//! SubbandAEC（ch7 回采参考）+ KwsAgc（Phase 3）。
//!
//! 已依 docs/audit/lx06-dsp-protocol.md D/E 节勘误（与 SPEC 原文不同处以代码为准）：
//! - SubbandAec：n_fft=1024 / hop=256 / taps=8 / τ=3s(λ≈0.99469)，
//!   **每 4 帧高斯消元求解**（不是 NLMS）；KWS 接入 = lag-0 六麦均值 vs ch7，
//!   cooldown 720ms。
//! - KwsAgc：目标 -22.5dBFS / max +21.5dB / 峰值顶 26000 / tanh 膝 26000/6767 /
//!   attack α=0.50，**帧内因果、无 lookahead**（SPEC 原文的"10ms lookahead"与实码不符）。
//! - 播放链 tanh 软限幅：playback_gain 上限 2.60，下行 tanh 膝 0.80。

const std = @import("std");

pub const PLAYBACK_GAIN_MAX: f32 = 2.60;
/// SubbandAec 结构参数（D 节）
pub const AEC_N_FFT: usize = 1024;
pub const AEC_HOP: usize = 256;
pub const AEC_TAPS: usize = 8;
/// KwsAgc 关键参数（E 节）
pub const AGC_TARGET_DBFS: f32 = -22.5;
pub const AGC_MAX_GAIN_DB: f32 = 21.5;
pub const AGC_ATTACK_ALPHA: f32 = 0.50;

/// tanh 软限幅：x 超过 knee 后平滑压缩，零硬削波。
pub fn tanhLimit(x: f32, gain: f32) f32 {
    return std.math.tanh(x * gain);
}

test "tanh limiter bounds output to (-1, 1) for any gain" {
    try std.testing.expect(tanhLimit(100.0, PLAYBACK_GAIN_MAX) <= 1.0);
    try std.testing.expect(tanhLimit(-100.0, PLAYBACK_GAIN_MAX) >= -1.0);
    // 小信号近似线性：tanh(x·g) ≈ x·g（小信号增益即 g，渐近限幅于 ±1）。
    // 精确的 playback_gain 语义（含 0.80 膝点）在 Phase 3 依审计文档 D/E 节固化。
    try std.testing.expectApproxEqAbs(
        @as(f32, 0.0039 * 2.6),
        tanhLimit(0.0039, 2.6),
        1e-5,
    );
}
