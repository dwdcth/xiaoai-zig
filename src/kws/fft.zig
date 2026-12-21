//! 512 点 FFT 与 256 点半长实数 RFFT 功率谱（Fbank / Voiceprint 前端专用）。
//!
//! 优化（V3 + P4）：
//!   - 旋转因子表合并为单一 256 点表（2,048 B），较原 `[9]Stage`（18,504 B）省 16.1 KiB `.rodata`
//!   - `rfft512Power` 采用奇偶打包 256 点复数 FFT + 共轭对称解混叠，蝶形运算量减半（提速 ~1.8×）

const std = @import("std");

pub const N: usize = 512;
const HALF: usize = N / 2; // 256

const TwiddleTable = struct {
    wr: [HALF]f32,
    wi: [HALF]f32,
};

const twiddles: TwiddleTable = blk: {
    @setEvalBranchQuota(1 << 16);
    var t: TwiddleTable = undefined;
    for (0..HALF) |k| {
        const ang = std.math.pi * 2.0 * @as(f64, @floatFromInt(k)) / @as(f64, N);
        t.wr[k] = @floatCast(@cos(ang));
        t.wi[k] = @floatCast(-@sin(ang));
    }
    break :blk t;
};

const rev512: [N]u16 = blk: {
    @setEvalBranchQuota(1 << 16);
    var t: [N]u16 = undefined;
    for (0..N) |i| {
        var r: u16 = 0;
        var v = i;
        for (0..9) |_| {
            r = (r << 1) | @as(u16, @intCast(v & 1));
            v >>= 1;
        }
        t[i] = r;
    }
    break :blk t;
};

const rev256: [HALF]u8 = blk: {
    @setEvalBranchQuota(1 << 15);
    var t: [HALF]u8 = undefined;
    for (0..HALF) |i| {
        var r: u8 = 0;
        var v = i;
        for (0..8) |_| {
            r = (r << 1) | @as(u8, @intCast(v & 1));
            v >>= 1;
        }
        t[i] = r;
    }
    break :blk t;
};

/// 就地 512 点复数 FFT：`re`/`im` 为 N 点复序列（inverse=false 为正变换，无归一化）。
pub fn fft(re: *[N]f32, im: *[N]f32, inverse: bool) void {
    for (0..N) |i| {
        const j = rev512[i];
        if (j > i) {
            std.mem.swap(f32, &re[i], &re[j]);
            std.mem.swap(f32, &im[i], &im[j]);
        }
    }

    var half: usize = 1;
    while (half < N) : (half <<= 1) {
        const step = HALF / half;
        var base: usize = 0;
        while (base < N) : (base += half * 2) {
            for (0..half) |k| {
                const idx = k * step;
                const wr = twiddles.wr[idx];
                const wi = if (inverse) -twiddles.wi[idx] else twiddles.wi[idx];
                const lo = base + k;
                const hi = lo + half;
                const tr = re[hi] * wr - im[hi] * wi;
                const ti = re[hi] * wi + im[hi] * wr;
                re[hi] = re[lo] - tr;
                im[hi] = im[lo] - ti;
                re[lo] += tr;
                im[lo] += ti;
            }
        }
    }
}

/// 就地 256 点复数正变换（复用 512 点主表偶数步长，零额外常量表）。
fn fft256(re: *[HALF]f32, im: *[HALF]f32) void {
    for (0..HALF) |i| {
        const j = rev256[i];
        if (j > i) {
            std.mem.swap(f32, &re[i], &re[j]);
            std.mem.swap(f32, &im[i], &im[j]);
        }
    }

    var half: usize = 1;
    while (half < HALF) : (half <<= 1) {
        const step = N / (half * 2); // 在 512 表中的步长（= 256 / half）
        var base: usize = 0;
        while (base < HALF) : (base += half * 2) {
            for (0..half) |k| {
                const idx = k * step;
                const wr = twiddles.wr[idx];
                const wi = twiddles.wi[idx];
                const lo = base + k;
                const hi = lo + half;
                const tr = re[hi] * wr - im[hi] * wi;
                const ti = re[hi] * wi + im[hi] * wr;
                re[hi] = re[lo] - tr;
                im[hi] = im[lo] - ti;
                re[lo] += tr;
                im[lo] += ti;
            }
        }
    }
}

/// 512 点纯实数输入功率谱（257 点）：打包为 256 点复数 FFT + 共轭对称解混叠，蝶形减半。
pub fn rfft512Power(real_in: *const [N]f32, power_out: *[HALF + 1]f32) void {
    var zr: [HALF]f32 = undefined;
    var zi: [HALF]f32 = undefined;
    for (0..HALF) |n| {
        zr[n] = real_in[2 * n];
        zi[n] = real_in[2 * n + 1];
    }
    fft256(&zr, &zi);

    const dc = zr[0] + zi[0];
    const nyq = zr[0] - zi[0];
    power_out[0] = dc * dc;
    power_out[HALF] = nyq * nyq;

    // 共轭对称解混叠：k = 1..128（f64 局部解混叠保 log-Mel 极小能量 bin 精度 < 5e-4）
    for (1..HALF / 2 + 1) |k| {
        const nk = HALF - k;
        const zkr: f64 = zr[k];
        const zki: f64 = zi[k];
        const znkr: f64 = zr[nk];
        const znki: f64 = zi[nk];
        const er = 0.5 * (zkr + znkr);
        const ei = 0.5 * (zki - znki);
        const or_ = 0.5 * (zki + znki);
        const oi = -0.5 * (zkr - znkr);

        const wr: f64 = twiddles.wr[k];
        const wi: f64 = twiddles.wi[k];
        const tr = or_ * wr - oi * wi;
        const ti = or_ * wi + oi * wr;

        const xk_r = er + tr;
        const xk_i = ei + ti;
        power_out[k] = @floatCast(xk_r * xk_r + xk_i * xk_i);

        if (k < HALF / 2) {
            const xnk_r = er - tr;
            const xnk_i = -ei + ti;
            power_out[nk] = @floatCast(xnk_r * xnk_r + xnk_i * xnk_i);
        }
    }
}

test "fft matches naive DFT on random signal" {
    var prng = std.Random.DefaultPrng.init(0xF77);
    const rnd = prng.random();

    var re: [N]f32 = undefined;
    var im: [N]f32 = undefined;
    for (&re) |*x| x.* = rnd.float(f32) * 2 - 1;
    for (&im) |*x| x.* = rnd.float(f32) * 2 - 1;
    const want_re = re;
    const want_im = im;

    fft(&re, &im, false);

    const probe = [_]usize{ 0, 1, 7, 100, 256, 511 };
    for (probe) |k| {
        var sr: f64 = 0;
        var si: f64 = 0;
        for (0..N) |t| {
            const ang = -std.math.pi * 2.0 * @as(f64, @floatFromInt(t * k)) / @as(f64, N);
            const c = @cos(ang);
            const s2 = @sin(ang);
            sr += @as(f64, want_re[t]) * c - @as(f64, want_im[t]) * s2;
            si += @as(f64, want_re[t]) * s2 + @as(f64, want_im[t]) * c;
        }
        try std.testing.expectApproxEqAbs(@as(f32, @floatCast(sr)), re[k], 2e-3);
        try std.testing.expectApproxEqAbs(@as(f32, @floatCast(si)), im[k], 2e-3);
    }
}

test "fft roundtrip and rfft512Power matches full 512-pt complex FFT" {
    var prng = std.Random.DefaultPrng.init(0x1A2B);
    const rnd = prng.random();
    var re: [N]f32 = undefined;
    var im: [N]f32 = undefined;
    for (&re) |*x| x.* = rnd.float(f32) * 2 - 1;
    for (&im) |*x| x.* = rnd.float(f32) * 2 - 1;
    const orig_re = re;
    const orig_im = im;

    fft(&re, &im, false);
    fft(&re, &im, true);
    for (0..N) |i| {
        try std.testing.expectApproxEqAbs(orig_re[i], re[i] / N, 1e-4);
        try std.testing.expectApproxEqAbs(orig_im[i], im[i] / N, 1e-4);
    }

    // 验证 rfft512Power 与完整 512 点复 FFT 功率谱一致
    var p_fast: [HALF + 1]f32 = undefined;
    rfft512Power(&orig_re, &p_fast);
    var ref_re = orig_re;
    var ref_im: [N]f32 = @splat(0);
    fft(&ref_re, &ref_im, false);
    for (0..HALF + 1) |k| {
        const want = ref_re[k] * ref_re[k] + ref_im[k] * ref_im[k];
        try std.testing.expectApproxEqAbs(want, p_fast[k], 1e-2);
    }
}
