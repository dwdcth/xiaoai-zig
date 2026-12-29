//! 48k→16k 降采样（Phase 3）：31-tap 对称 Kaiser 低通 FIR（beta=6.0, fc=7kHz@48k）
//! + 3:1 抽取（相位 0）+ 一阶 51Hz 直流阻断 HPF：`y = 0.99(x - x') + 0.98y'`（R=0.980）。
//!
//! 严格对齐 docs/audit/lx06-dsp-protocol.md B 节：
//!   - 7 活动槽位：slot 0..5 -> 麦 ch0..ch5（缩放 1/2^s32_shift，shift∈[8,16]），
//!     slot 6 -> 功放回采 ch7（固定 1/65536 = 高 16 位 >>16），ch6 输出置 0。
//!   - 仅麦通道串联 51Hz HPF；回采 ch7 走同一 31 阶线性相位 FIR（0 样本群延迟对齐）。

const std = @import("std");

pub const TAPS: usize = 31;
pub const HIST: usize = TAPS - 1; // 30
pub const DECIM: usize = 3; // 48000 / 3 = 16000
pub const NUM_CHANNELS: usize = 8;
pub const NUM_SLOTS: usize = 7; // ch0..ch5 + ch7
/// 一阶高通系数（audit B.3 节）
pub const HPF_INPUT_COEF: f32 = 0.99;
pub const HPF_FEEDBACK_COEF: f32 = 0.98;
/// 最大单次输入帧数（90ms @ 48k = 4320）
pub const MAX_IN_FRAMES: usize = 4320;

/// 31-tap 对称 Kaiser 低通 FIR 半表（beta=6.0, fc=7kHz @ 48kHz，h[k] = h[30-k]，Σh = 1.0）。
/// 逐值抄自 docs/audit/lx06-dsp-protocol.md B.1 节。
pub const FIR_HALF = [16]f32{
    0.00029172,  0.00022267,  -0.00107668, -0.00316846,
    -0.00317253, 0.00209102,  0.01108221,  0.01494100,
    0.00316705,  -0.02381165, -0.04621450, -0.03265999,
    0.03637192,  0.14646270,  0.24957953,  0.29178795,
};

fn floatToS16(v: f32) i16 {
    const c = std.math.clamp(v, -32768.0, 32767.0);
    return @intFromFloat(@round(c));
}

/// 单通道简单状态占位（向后兼容旧单测）。
pub const Resampler = struct {
    history: [HIST]f32 = @splat(0),
    phase: u2 = 0,
};

/// LX06 8 声道 48kHz S32_LE -> 16kHz S16_LE 降采样器（P5 优化：8 通道横向 @Vector(8,f32) 单遍顺序计算）。
/// - 消除原 17.4 KB work 数组（降为 1 KB 环形窗口）
/// - 消除 7 遍跨步 8 的缓存未命中，一次顺序加载 32B 帧并行计算 ch0..ch5 + ch7
pub const Lx06Decimator48To16 = struct {
    const V8F = @Vector(8, f32);
    const V8I32 = @Vector(8, i32);

    hist: [HIST]V8F = @splat(@splat(0.0)),
    hp_x_prev: V8F = @splat(0.0),
    hp_y_prev: V8F = @splat(0.0),
    s32_shift: u5 = 13,

    pub fn init(s32_shift: u5) Lx06Decimator48To16 {
        return .{ .s32_shift = std.math.clamp(s32_shift, 8, 16) };
    }

    pub fn reset(self: *Lx06Decimator48To16) void {
        self.hist = @splat(@splat(0.0));
        self.hp_x_prev = @splat(0.0);
        self.hp_y_prev = @splat(0.0);
    }

    /// 降采样 48kHz 8ch S32_LE -> 16kHz 8ch S16_LE（输入帧数须为 3 的倍数且 <= MAX_IN_FRAMES）。
    /// 返回产出的 16kHz 帧数（in_frames / 3）。
    pub fn process(
        self: *Lx06Decimator48To16,
        in_s32_8ch: []const i32,
        out_s16_8ch: []i16,
    ) usize {
        const in_frames = in_s32_8ch.len / NUM_CHANNELS;
        if (in_frames < DECIM) return 0;
        const usable_in = (in_frames / DECIM) * DECIM;
        const out_frames = usable_in / DECIM;
        std.debug.assert(usable_in <= MAX_IN_FRAMES);
        std.debug.assert(out_s16_8ch.len >= out_frames * NUM_CHANNELS);

        const safe_shift: u5 = std.math.clamp(self.s32_shift, 8, 16);
        const mic_scale: f32 = 1.0 / @as(f32, @floatFromInt(@as(u32, 1) << safe_shift));
        const ref_scale: f32 = 1.0 / 65536.0; // ch7 高 16 位（>>16）
        const v_scale = V8F{ mic_scale, mic_scale, mic_scale, mic_scale, mic_scale, mic_scale, 0.0, ref_scale };
        const hpf_mask = @Vector(8, bool){ true, true, true, true, true, true, false, false };

        var ring: [32]V8F = undefined;
        for (0..HIST) |i| ring[i] = self.hist[i];
        var xp = self.hp_x_prev;
        var yp = self.hp_y_prev;

        var in_idx: usize = 0;
        for (0..out_frames) |o| {
            const base = (o * DECIM) & 31;
            // 先仅写入 sub=0，避免 sub=2 覆盖最老抽头 ring[base]（x[-30]）
            const raw0: V8I32 = in_s32_8ch[in_idx * NUM_CHANNELS ..][0..8].*;
            ring[(base + HIST) & 31] = @as(V8F, @floatFromInt(raw0)) * v_scale;

            // 8 通道并行 31-tap 对称 Kaiser FIR（严格线性相位，窗口 ring[base..base+30]）
            var acc: V8F = @as(V8F, @splat(FIR_HALF[15])) * ring[(base + 15) & 31];
            inline for (0..15) |k| {
                const sym = ring[(base + k) & 31] + ring[(base + 30 - k) & 31];
                acc = @mulAdd(V8F, @splat(FIR_HALF[k]), sym, acc);
            }

            // FIR 计算完成后再补写 sub=1,2 供下一帧使用
            inline for (1..DECIM) |sub| {
                const raw: V8I32 = in_s32_8ch[(in_idx + sub) * NUM_CHANNELS ..][0..8].*;
                ring[(base + HIST + sub) & 31] = @as(V8F, @floatFromInt(raw)) * v_scale;
            }
            in_idx += DECIM;

            // ch0..ch5 过 51Hz HPF；ch6=0；ch7 保持线性相位 0 样本群延迟对齐
            const hpf_y = @as(V8F, @splat(HPF_INPUT_COEF)) * (acc - xp) + @as(V8F, @splat(HPF_FEEDBACK_COEF)) * yp;
            xp = acc;
            yp = @select(f32, hpf_mask, hpf_y, @as(V8F, @splat(0.0)));
            const final_v = @select(f32, hpf_mask, hpf_y, acc);

            const clamped = @min(@max(@round(final_v), @as(V8F, @splat(-32768.0))), @as(V8F, @splat(32767.0)));
            const out_v: @Vector(8, i16) = @intFromFloat(clamped);
            out_s16_8ch[o * NUM_CHANNELS ..][0..8].* = out_v;
        }

        const end_base = (out_frames * DECIM) & 31;
        for (0..HIST) |i| self.hist[i] = ring[(end_base + i) & 31];
        self.hp_x_prev = xp;
        self.hp_y_prev = yp;
        return out_frames;
    }
};

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "resampler state starts neutral and phase advances modulo DECIM" {
    var r = Resampler{};
    try std.testing.expectEqual(@as(u2, 0), r.phase);
    try std.testing.expectEqual(@as(u32, 16000), 48000 / DECIM);
    r.phase +|= 1;
    try std.testing.expectEqual(@as(u2, 1), r.phase);
}

test "31-tap Kaiser FIR has unit DC gain and >70 dB stopband attenuation at 12 kHz" {
    var dc: f64 = FIR_HALF[15];
    for (0..15) |k| dc += 2.0 * @as(f64, FIR_HALF[k]);
    try std.testing.expectApproxEqAbs(@as(f64, 1.0), dc, 1e-4);

    // 验证 1 kHz 通带（~0 dB）与 12 kHz 阻带（> 70 dB 衰减）
    var dec = Lx06Decimator48To16.init(14);
    var in_buf: [900 * NUM_CHANNELS]i32 = @splat(0);
    var out_buf: [300 * NUM_CHANNELS]i16 = @splat(0);

    // 1 kHz 注入 ch0（移位 14 -> 原始 10000 << 14）
    for (0..900) |i| {
        const s = @sin(2.0 * std.math.pi * 1000.0 * @as(f32, @floatFromInt(i)) / 48000.0);
        in_buf[i * NUM_CHANNELS + 0] = @as(i32, @intFromFloat(s * 10000.0)) << 14;
    }
    const n1 = dec.process(&in_buf, &out_buf);
    try std.testing.expectEqual(@as(usize, 300), n1);
    var rms_pass: f64 = 0;
    for (100..300) |o| {
        const v: f64 = @floatFromInt(out_buf[o * NUM_CHANNELS + 0]);
        rms_pass += v * v;
    }
    rms_pass = @sqrt(rms_pass / 200.0);
    try std.testing.expect(rms_pass > 6500.0 and rms_pass < 7500.0); // 10000/sqrt(2) ≈ 7071

    // 12 kHz 注入 ch0 -> 应被阻带强衰减 > 70 dB
    dec.reset();
    @memset(&in_buf, 0);
    for (0..900) |i| {
        const s = @sin(2.0 * std.math.pi * 12000.0 * @as(f32, @floatFromInt(i)) / 48000.0);
        in_buf[i * NUM_CHANNELS + 0] = @as(i32, @intFromFloat(s * 10000.0)) << 14;
    }
    _ = dec.process(&in_buf, &out_buf);
    var rms_stop: f64 = 0;
    for (100..300) |o| {
        const v: f64 = @floatFromInt(out_buf[o * NUM_CHANNELS + 0]);
        rms_stop += v * v;
    }
    rms_stop = @sqrt(rms_stop / 200.0);
    const atten_db = 20.0 * @log10(rms_pass / @max(rms_stop, 1e-6));
    try std.testing.expect(atten_db > 70.0);
}

test "decimator removes DC on mics while preserving DC/phase on ch7 loopback" {
    var dec = Lx06Decimator48To16.init(14);
    var in_buf: [2400 * NUM_CHANNELS]i32 = @splat(0);
    var out_buf: [800 * NUM_CHANNELS]i16 = @splat(0);

    for (0..2400) |i| {
        in_buf[i * NUM_CHANNELS + 0] = @as(i32, 8000) << 14; // 麦 DC 偏置
        in_buf[i * NUM_CHANNELS + 7] = @as(i32, 8000) << 16; // ch7 高 16 位 DC
    }
    _ = dec.process(&in_buf, &out_buf);
    // 经过 800 帧 (50ms) HPF 后 ch0 DC 趋近于 0，ch7 保持 8000，ch6 为 0
    try std.testing.expect(@abs(out_buf[799 * NUM_CHANNELS + 0]) < 10);
    try std.testing.expect(@abs(out_buf[799 * NUM_CHANNELS + 7] - 8000) <= 2);
    try std.testing.expectEqual(@as(i16, 0), out_buf[799 * NUM_CHANNELS + 6]);
}

test "31-tap Kaiser FIR impulse response is causal and strictly symmetric on ch7" {
    var dec = Lx06Decimator48To16.init(14);
    var in_buf: [150 * NUM_CHANNELS]i32 = @splat(0);
    var out_buf: [50 * NUM_CHANNELS]i16 = @splat(0);

    // 第 60 帧 (o=20, sub=0) 注入 ch7 单位冲激 10000 << 16
    in_buf[60 * NUM_CHANNELS + 7] = @as(i32, 10000) << 16;
    const n = dec.process(&in_buf, &out_buf);
    try std.testing.expectEqual(@as(usize, 50), n);

    // 严格因果：o=0..19（t < 60）全为 0，无未来样本前瞻
    for (0..20) |o| {
        try std.testing.expectEqual(@as(i16, 0), out_buf[o * NUM_CHANNELS + 7]);
    }
    // 冲激响应首尾与中心精确对齐（o=20 对应 FIR_HALF[0]，o=25 对应 FIR_HALF[15]，o=30 对应 FIR_HALF[0]）
    const expected_edge: i16 = @intFromFloat(@round(@as(f32, 10000.0) * FIR_HALF[0]));
    const expected_center: i16 = @intFromFloat(@round(@as(f32, 10000.0) * FIR_HALF[15]));
    try std.testing.expect(@abs(out_buf[20 * NUM_CHANNELS + 7] - expected_edge) <= 1);
    try std.testing.expect(@abs(out_buf[25 * NUM_CHANNELS + 7] - expected_center) <= 1);
    try std.testing.expect(@abs(out_buf[30 * NUM_CHANNELS + 7] - expected_edge) <= 1);
    // 严格对称：out[20 + j] == out[30 - j]（j = 0..5）
    for (0..5) |j| {
        const a = out_buf[(20 + j) * NUM_CHANNELS + 7];
        const b = out_buf[(30 - j) * NUM_CHANNELS + 7];
        try std.testing.expect(@abs(a - b) <= 1);
    }
    // 冲激结束后归零
    for (31..50) |o| {
        try std.testing.expectEqual(@as(i16, 0), out_buf[o * NUM_CHANNELS + 7]);
    }
}
