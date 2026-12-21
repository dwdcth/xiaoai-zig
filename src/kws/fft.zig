//! 512 点复数 FFT（迭代 radix-2 Cooley-Tukey），Fbank 前端专用。
//! 运行时零分配：旋转因子 comptime 生成。

const std = @import("std");

pub const N: usize = 512;

/// 就地 FFT：`re`/`im` 为 N 点复序列。inverse=false 为正变换（无归一化，
/// 与 kiss-fft/kaldi 一致——归一化差异由调用方处理）。
pub fn fft(re: *[N]f32, im: *[N]f32, inverse: bool) void {
    // 位反转置换
    const rev = comptime blk: {
        var t: [N]u16 = undefined;
        @setEvalBranchQuota(1 << 16);
        for (0..N) |i| {
            var r: u16 = 0;
            var v = i;
            for (0..9) |_| { // log2(512) = 9
                r = (r << 1) | (v & 1);
                v >>= 1;
            }
            t[i] = r;
        }
        break :blk t;
    };
    for (0..N) |i| {
        const j = rev[i];
        if (j > i) {
            std.mem.swap(f32, &re[i], &re[j]);
            std.mem.swap(f32, &im[i], &im[j]);
        }
    }

    // 蝶形：comptime 常量表（wr/wi 按值内嵌，无指针逃逸）
    for (&stages) |*st| {
        const half = st.half;
        for (0..N / (half * 2)) |block| {
            const base = block * half * 2;
            for (0..half) |k| {
                const wr = st.wr[k];
                const wi = if (inverse) -st.wi[k] else st.wi[k];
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

const Stage = struct { half: usize, wr: [N / 2]f32, wi: [N / 2]f32 };

fn buildTwiddles() [9]Stage {
    @setEvalBranchQuota(1 << 16);
    var stg: [9]Stage = undefined;
    var s: usize = 0;
    var half: usize = 1;
    while (half < N) : (half *= 2) {
        stg[s] = .{ .half = half, .wr = undefined, .wi = undefined };
        const step = N / (half * 2);
        for (0..half) |k| {
            const ang = std.math.pi * 2.0 * @as(f64, @floatFromInt(k * step)) / @as(f64, N);
            stg[s].wr[k] = @floatCast(@cos(ang));
            stg[s].wi[k] = @floatCast(-@sin(ang));
        }
        s += 1;
    }
    return stg;
}

/// comptime 常量物化（按值返回 -> .rodata）
const stages = buildTwiddles();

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

    // 朴素 DFT 对照（f64 累加）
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

test "fft roundtrip: forward then inverse recovers input" {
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
}
