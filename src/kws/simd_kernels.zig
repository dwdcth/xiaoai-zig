//! KWS SIMD 内核：int8 GEMM / DepthwiseConv1d / BiasNorm / SwooshL·R / Softmax。
//!
//! Phase 1 先落地最底层的 `dotI8`（int8 点积）并验证 `@Vector` 跨编译目标行为；
//! Phase 2 在此之上铺 tiled int8 GEMM 与其余算子。
//!
//! 实现教训（已在 0.17.1 实测）：
//!   i8 向量直接 `@reduce(.Add)` 会在 16 lane 后回绕（3*4*16=192 → -64），
//!   必须**先行加宽**：i8→i16 乘（127*127=16129 恰好放进 i16 正区间），
//!   再 i16→i32 归约（32 lane * 16129 < 2^31，安全）。

const std = @import("std");

/// 单条 int8 点积（K = a.len = b.len，需为 32 的倍数；尾部由调用方处理）。
/// `bias` 为进入累加器的初始值（GEMM 的 C 残差）。
pub fn dotI8(a: []const i8, b: []const i8, bias: i32) i32 {
    std.debug.assert(a.len == b.len);
    var acc: i32 = bias;
    var i: usize = 0;

    // 32 lane 主循环（aarch64 NEON 一次 ymm 语义；armv7 拆两条 q 寄存器）
    const VecI8 = @Vector(32, i8);
    const VecI16 = @Vector(32, i16);
    const VecI32 = @Vector(32, i32);
    while (i + 32 <= a.len) : (i += 32) {
        const va: VecI8 = a[i..][0..32].*;
        const vb: VecI8 = b[i..][0..32].*;
        // 加宽到 i16 后乘法：结果必然落在 [-16129, 16129]，无溢出。
        const prod: VecI16 = @as(VecI16, va) * @as(VecI16, vb);
        // 归约前再升 i32：32 lane 极值和 516128 < 2^31。
        const wide: VecI32 = prod;
        acc += @reduce(.Add, wide);
    }

    // 标量尾部（K 非 32 对齐时）
    while (i < a.len) : (i += 1) {
        acc += @as(i32, a[i]) * @as(i32, b[i]);
    }
    return acc;
}

/// 标量参考实现：黄金对照用（也是任意长度回退路径）。
pub fn dotI8Scalar(a: []const i8, b: []const i8, bias: i32) i32 {
    std.debug.assert(a.len == b.len);
    var acc: i32 = bias;
    for (a, b) |x, y| acc += @as(i32, x) * @as(i32, y);
    return acc;
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "dotI8 matches scalar reference on random data" {
    var prng = std.Random.DefaultPrng.init(0xBEEF);
    const rnd = prng.random();

    var a: [256]i8 = undefined;
    var b: [256]i8 = undefined;
    for (&a) |*x| x.* = rnd.intRangeAtMost(i8, -128, 127);
    for (&b) |*x| x.* = rnd.intRangeAtMost(i8, -128, 127);

    // 32 对齐长度 + 非 32 对齐长度都验证
    for ([_]usize{ 32, 64, 128, 256, 100, 251 }) |len| {
        const got = dotI8(a[0..len], b[0..len], 7);
        const want = dotI8Scalar(a[0..len], b[0..len], 7);
        try std.testing.expectEqual(want, got);
    }
}

test "dotI8 extreme values do not overflow i32 accumulator" {
    // 256 lane 全极值：256 * 16384 = 4_194_304 << 2^31，必须精确。
    const a: [256]i8 = @splat(127);
    const b: [256]i8 = @splat(127);
    try std.testing.expectEqual(@as(i32, 127 * 127 * 256), dotI8(&a, &b, 0));

    const c: [256]i8 = @splat(-128);
    const d: [256]i8 = @splat(127);
    try std.testing.expectEqual(@as(i32, -128 * 127 * 256), dotI8(&c, &d, 0));
}

test "dotI8 saturating-widening lesson regression (i8 direct reduce wraps)" {
    // 16 lane * (3*4) = 192：若错误地在 i8/i16 窄域归约会得到回绕值。
    // 固化正确行为：i32 域精确等于 192。
    const a: [32]i8 = @splat(3);
    const b: [32]i8 = @splat(4);
    try std.testing.expectEqual(@as(i32, 32 * 12), dotI8(&a, &b, 0));
}

// ===========================================================================
// Zipformer 算子层（Phase 2 后半）：ONNX 语义逐条对齐
// ===========================================================================

/// ONNX DynamicQuantizeLinear（per-tensor，u8 量化，P3 8-lane NEON 向量化）：
///   scale = (max(max_x,0) − min(min_x,0)) / 255
///   zp    = clamp(round(−min/scale), 0, 255)   （scale==0 时全 0）
///   q     = clamp(round(x/scale) + zp, 0, 255)
pub fn dynamicQuantizeLinear(x: []const f32, out: []u8) struct { scale: f32, zp: u8 } {
    std.debug.assert(x.len == out.len);
    const V8F = @Vector(8, f32);
    var vmax: V8F = @splat(0.0);
    var vmin: V8F = @splat(0.0);
    var i: usize = 0;
    while (i + 8 <= x.len) : (i += 8) {
        const v: V8F = x[i..][0..8].*;
        vmax = @max(vmax, v);
        vmin = @min(vmin, v);
    }
    var mx: f32 = @reduce(.Max, vmax);
    var mn: f32 = @reduce(.Min, vmin);
    while (i < x.len) : (i += 1) {
        mx = @max(mx, x[i]);
        mn = @min(mn, x[i]);
    }
    const scale = (mx - mn) / 255.0;
    if (scale == 0) {
        @memset(out, 0);
        return .{ .scale = 0, .zp = 0 };
    }
    const inv: f32 = 1.0 / scale;
    const zpf: f32 = @round(std.math.clamp(-mn * inv, 0, 255));
    const zp: u8 = @intFromFloat(zpf);
    const v_inv: V8F = @splat(inv);
    const v_zp: V8F = @splat(zpf);
    const v_lo: V8F = @splat(0.0);
    const v_hi: V8F = @splat(255.0);
    i = 0;
    while (i + 8 <= x.len) : (i += 8) {
        const v: V8F = x[i..][0..8].*;
        const qf = @min(@max(@round(v * v_inv) + v_zp, v_lo), v_hi);
        const qi: @Vector(8, u32) = @intFromFloat(qf);
        const qb: @Vector(8, u8) = @truncate(qi);
        out[i..][0..8].* = qb;
    }
    while (i < x.len) : (i += 1) {
        const q = @round(x[i] * inv) + zpf;
        out[i] = @intFromFloat(std.math.clamp(q, 0, 255));
    }
    return .{ .scale = scale, .zp = zp };
}

/// 热路径对称 int8 MatMulInteger（bzp == 0）：4 行 × 16 列寄存器分块 + NEON smlal 扩宽乘加。
/// 单独以 .ReleaseFast 编译，由 LLVM 自动生成无溢出的 smlal.4s / smlal2.4s 流水线。
pub fn matMulIntegerSym(
    a: []const u8,
    azp: i32,
    B: []const i8,
    C: []i32,
    batch: usize,
    m: usize,
    k: usize,
    n: usize,
) void {
    const V8I8 = @Vector(8, i8);
    const V8I16 = @Vector(8, i16);
    const V8I32 = @Vector(8, i32);
    var b: usize = 0;
    while (b < batch) : (b += 1) {
        const ab = a[b * m * k ..][0 .. m * k];
        const Cb = C[b * m * n ..][0 .. m * n];
        var i: usize = 0;
        while (i + 4 <= m) : (i += 4) {
            const ar0 = ab[i * k ..][0..k];
            const ar1 = ab[(i + 1) * k ..][0..k];
            const ar2 = ab[(i + 2) * k ..][0..k];
            const ar3 = ab[(i + 3) * k ..][0..k];
            const cr0 = Cb[i * n ..][0..n];
            const cr1 = Cb[(i + 1) * n ..][0..n];
            const cr2 = Cb[(i + 2) * n ..][0..n];
            const cr3 = Cb[(i + 3) * n ..][0..n];
            var j: usize = 0;
            while (j + 16 <= n) : (j += 16) {
                var acc0_lo: V8I32 = @splat(0);
                var acc0_hi: V8I32 = @splat(0);
                var acc1_lo: V8I32 = @splat(0);
                var acc1_hi: V8I32 = @splat(0);
                var acc2_lo: V8I32 = @splat(0);
                var acc2_hi: V8I32 = @splat(0);
                var acc3_lo: V8I32 = @splat(0);
                var acc3_hi: V8I32 = @splat(0);
                for (0..k) |kk| {
                    const br = B[kk * n + j ..];
                    const vb_lo: V8I32 = @as(V8I16, @as(V8I8, br[0..8].*));
                    const vb_hi: V8I32 = @as(V8I16, @as(V8I8, br[8..16].*));
                    const av0: V8I32 = @as(V8I16, @splat(@as(i16, @intCast(@as(i32, ar0[kk]) - azp))));
                    const av1: V8I32 = @as(V8I16, @splat(@as(i16, @intCast(@as(i32, ar1[kk]) - azp))));
                    const av2: V8I32 = @as(V8I16, @splat(@as(i16, @intCast(@as(i32, ar2[kk]) - azp))));
                    const av3: V8I32 = @as(V8I16, @splat(@as(i16, @intCast(@as(i32, ar3[kk]) - azp))));
                    acc0_lo += av0 * vb_lo;
                    acc0_hi += av0 * vb_hi;
                    acc1_lo += av1 * vb_lo;
                    acc1_hi += av1 * vb_hi;
                    acc2_lo += av2 * vb_lo;
                    acc2_hi += av2 * vb_hi;
                    acc3_lo += av3 * vb_lo;
                    acc3_hi += av3 * vb_hi;
                }
                cr0[j..][0..8].* = acc0_lo;
                cr0[j + 8 ..][0..8].* = acc0_hi;
                cr1[j..][0..8].* = acc1_lo;
                cr1[j + 8 ..][0..8].* = acc1_hi;
                cr2[j..][0..8].* = acc2_lo;
                cr2[j + 8 ..][0..8].* = acc2_hi;
                cr3[j..][0..8].* = acc3_lo;
                cr3[j + 8 ..][0..8].* = acc3_hi;
            }
            if (j < n) {
                @memset(cr0[j..n], 0);
                @memset(cr1[j..n], 0);
                @memset(cr2[j..n], 0);
                @memset(cr3[j..n], 0);
                for (0..k) |kk| {
                    const av0: i32 = @as(i32, ar0[kk]) - azp;
                    const av1: i32 = @as(i32, ar1[kk]) - azp;
                    const av2: i32 = @as(i32, ar2[kk]) - azp;
                    const av3: i32 = @as(i32, ar3[kk]) - azp;
                    const br = B[kk * n ..][0..n];
                    for (j..n) |jj| {
                        const bv: i32 = br[jj];
                        cr0[jj] += av0 * bv;
                        cr1[jj] += av1 * bv;
                        cr2[jj] += av2 * bv;
                        cr3[jj] += av3 * bv;
                    }
                }
            }
        }
        while (i < m) : (i += 1) {
            const ar = ab[i * k ..][0..k];
            const cr = Cb[i * n ..][0..n];
            var j: usize = 0;
            while (j + 16 <= n) : (j += 16) {
                var acc_lo: V8I32 = @splat(0);
                var acc_hi: V8I32 = @splat(0);
                for (0..k) |kk| {
                    const br = B[kk * n + j ..];
                    const vb_lo: V8I32 = @as(V8I16, @as(V8I8, br[0..8].*));
                    const vb_hi: V8I32 = @as(V8I16, @as(V8I8, br[8..16].*));
                    const av: V8I32 = @as(V8I16, @splat(@as(i16, @intCast(@as(i32, ar[kk]) - azp))));
                    acc_lo += av * vb_lo;
                    acc_hi += av * vb_hi;
                }
                cr[j..][0..8].* = acc_lo;
                cr[j + 8 ..][0..8].* = acc_hi;
            }
            if (j < n) {
                @memset(cr[j..n], 0);
                for (0..k) |kk| {
                    const av: i32 = @as(i32, ar[kk]) - azp;
                    const br = B[kk * n ..][0..n];
                    for (j..n) |jj| cr[jj] += av * @as(i32, br[jj]);
                }
            }
        }
    }
}

/// 热路径 L1 面板打包 6×8 NEON FMA 浮点 GEMM（用于 MatMul、1×1 Pointwise Conv 与 im2col 卷积）。
/// 将 B 按 KC×8 面板连续打包进 12 KB L1 常驻缓冲，消除跨步访存与 32~96× 重复 DRAM 抖动！
pub fn matmulF32(A: []const f32, B: []const f32, C: []f32, m: usize, k: usize, n: usize) void {
    const Vec8F = @Vector(8, f32);
    const Vec4F = @Vector(4, f32);
    const KC: usize = 384; // 384×8×4B = 12 KB，完整覆盖 pw1(128)/pw2(384)/conv7(288) 单遍零回读！
    var pb: [KC * 8]f32 = undefined;

    var k0: usize = 0;
    while (k0 < k) : (k0 += KC) {
        const kb = @min(KC, k - k0);
        const first_k = (k0 == 0);

        // 1) 主路径：每次打包 B[k0..k0+kb, j..j+8] 到 L1 连续缓冲，外层 j 内层 6 行并行 FMA
        var j: usize = 0;
        while (j + 8 <= n) : (j += 8) {
            for (0..kb) |q| {
                pb[q * 8 ..][0..8].* = B[(k0 + q) * n + j ..][0..8].*;
            }

            var i: usize = 0;
            while (i + 6 <= m) : (i += 6) {
                const a0 = A[i * k + k0 ..][0..kb];
                const a1 = A[(i + 1) * k + k0 ..][0..kb];
                const a2 = A[(i + 2) * k + k0 ..][0..kb];
                const a3 = A[(i + 3) * k + k0 ..][0..kb];
                const a4 = A[(i + 4) * k + k0 ..][0..kb];
                const a5 = A[(i + 5) * k + k0 ..][0..kb];
                const c0 = C[i * n + j ..][0..8];
                const c1 = C[(i + 1) * n + j ..][0..8];
                const c2 = C[(i + 2) * n + j ..][0..8];
                const c3 = C[(i + 3) * n + j ..][0..8];
                const c4 = C[(i + 4) * n + j ..][0..8];
                const c5 = C[(i + 5) * n + j ..][0..8];
                var acc0: Vec8F = if (first_k) @splat(0) else c0.*;
                var acc1: Vec8F = if (first_k) @splat(0) else c1.*;
                var acc2: Vec8F = if (first_k) @splat(0) else c2.*;
                var acc3: Vec8F = if (first_k) @splat(0) else c3.*;
                var acc4: Vec8F = if (first_k) @splat(0) else c4.*;
                var acc5: Vec8F = if (first_k) @splat(0) else c5.*;
                for (0..kb) |q| {
                    const vb: Vec8F = pb[q * 8 ..][0..8].*;
                    acc0 = @mulAdd(Vec8F, @splat(a0[q]), vb, acc0);
                    acc1 = @mulAdd(Vec8F, @splat(a1[q]), vb, acc1);
                    acc2 = @mulAdd(Vec8F, @splat(a2[q]), vb, acc2);
                    acc3 = @mulAdd(Vec8F, @splat(a3[q]), vb, acc3);
                    acc4 = @mulAdd(Vec8F, @splat(a4[q]), vb, acc4);
                    acc5 = @mulAdd(Vec8F, @splat(a5[q]), vb, acc5);
                }
                c0.* = acc0;
                c1.* = acc1;
                c2.* = acc2;
                c3.* = acc3;
                c4.* = acc4;
                c5.* = acc5;
            }
            while (i + 2 <= m) : (i += 2) {
                const a0 = A[i * k + k0 ..][0..kb];
                const a1 = A[(i + 1) * k + k0 ..][0..kb];
                const c0 = C[i * n + j ..][0..8];
                const c1 = C[(i + 1) * n + j ..][0..8];
                var acc0: Vec8F = if (first_k) @splat(0) else c0.*;
                var acc1: Vec8F = if (first_k) @splat(0) else c1.*;
                for (0..kb) |q| {
                    const vb: Vec8F = pb[q * 8 ..][0..8].*;
                    acc0 = @mulAdd(Vec8F, @splat(a0[q]), vb, acc0);
                    acc1 = @mulAdd(Vec8F, @splat(a1[q]), vb, acc1);
                }
                c0.* = acc0;
                c1.* = acc1;
            }
            if (i < m) {
                const ar = A[i * k + k0 ..][0..kb];
                const cr = C[i * n + j ..][0..8];
                var acc: Vec8F = if (first_k) @splat(0) else cr.*;
                for (0..kb) |q| {
                    const vb: Vec8F = pb[q * 8 ..][0..8].*;
                    acc = @mulAdd(Vec8F, @splat(ar[q]), vb, acc);
                }
                cr.* = acc;
            }
        }

        // 2) 4 列向量尾部
        if (j + 4 <= n) {
            for (0..kb) |q| {
                pb[q * 4 ..][0..4].* = B[(k0 + q) * n + j ..][0..4].*;
            }
            var i: usize = 0;
            while (i + 4 <= m) : (i += 4) {
                const a0 = A[i * k + k0 ..][0..kb];
                const a1 = A[(i + 1) * k + k0 ..][0..kb];
                const a2 = A[(i + 2) * k + k0 ..][0..kb];
                const a3 = A[(i + 3) * k + k0 ..][0..kb];
                const c0 = C[i * n + j ..][0..4];
                const c1 = C[(i + 1) * n + j ..][0..4];
                const c2 = C[(i + 2) * n + j ..][0..4];
                const c3 = C[(i + 3) * n + j ..][0..4];
                var acc0: Vec4F = if (first_k) @splat(0) else c0.*;
                var acc1: Vec4F = if (first_k) @splat(0) else c1.*;
                var acc2: Vec4F = if (first_k) @splat(0) else c2.*;
                var acc3: Vec4F = if (first_k) @splat(0) else c3.*;
                for (0..kb) |q| {
                    const vb: Vec4F = pb[q * 4 ..][0..4].*;
                    acc0 = @mulAdd(Vec4F, @splat(a0[q]), vb, acc0);
                    acc1 = @mulAdd(Vec4F, @splat(a1[q]), vb, acc1);
                    acc2 = @mulAdd(Vec4F, @splat(a2[q]), vb, acc2);
                    acc3 = @mulAdd(Vec4F, @splat(a3[q]), vb, acc3);
                }
                c0.* = acc0;
                c1.* = acc1;
                c2.* = acc2;
                c3.* = acc3;
            }
            while (i < m) : (i += 1) {
                const ar = A[i * k + k0 ..][0..kb];
                const cr = C[i * n + j ..][0..4];
                var acc: Vec4F = if (first_k) @splat(0) else cr.*;
                for (0..kb) |q| {
                    const vb: Vec4F = pb[q * 4 ..][0..4].*;
                    acc = @mulAdd(Vec4F, @splat(ar[q]), vb, acc);
                }
                cr.* = acc;
            }
            j += 4;
        }

        // 3) 0..3 列标量尾部
        if (j < n) {
            for (0..m) |i| {
                const ar = A[i * k + k0 ..][0..kb];
                const cr = C[i * n ..][0..n];
                if (first_k) @memset(cr[j..n], 0);
                for (0..kb) |q| {
                    const av = ar[q];
                    const br = B[(k0 + q) * n ..][0..n];
                    for (j..n) |jj| cr[jj] += av * br[jj];
                }
            }
        }
    }
}

/// 热路径 8-lane NEON FMA 卷积内核（覆盖 Embedder 3×3、7×7 dw 与 1D depthwise）。
pub fn conv2dF32(
    xv: []const f32,
    wv: []const f32,
    bv: ?[]const f32,
    yv: []f32,
    n: usize,
    ci: usize,
    hi: usize,
    wi: usize,
    co: usize,
    ho: usize,
    wo: usize,
    kh: usize,
    kw: usize,
    group: usize,
    sh: usize,
    sw: usize,
    ph0: usize,
    pw0: usize,
    dilh: usize,
    dilw: usize,
) void {
    const V8 = @Vector(8, f32);
    const ci_g = ci / group;
    const co_g = co / group;
    const hw_o = ho * wo;
    const hw_i = hi * wi;

    // 快路径：标准非分组 2D 卷积 (conv.7: 13.3M MACs, conv.4: 1.9M MACs)
    // 按单输出行 oi 做 L1 常驻 8 对齐 im2col -> 6×8 NEON FMA GEMM，消除全部标量尾列与 128× 重复读输入！
    const k_dim = ci * kh * kw;
    const wo_pad = (wo + 7) & ~@as(usize, 7);
    if (group == 1 and ci >= 8 and co >= 16 and kh * kw > 1 and
        k_dim * wo_pad <= 7168 and co * wo_pad <= 4096)
    {
        var col_buf: [7168]f32 = undefined;
        var out_buf: [4096]f32 = undefined;
        const col = col_buf[0 .. k_dim * wo_pad];
        const out_row = out_buf[0 .. co * wo_pad];

        for (0..n) |b| {
            for (0..ho) |oi| {
                // 1) 将本输出行所需的 [ci*kh*kw, wo_pad] 感受野一次性打包进 L1 缓冲（尾部补 0 对齐 8 列）
                var kr: usize = 0;
                for (0..ci) |ic| {
                    const x_ic = xv[(b * ci + ic) * hw_i ..][0..hw_i];
                    for (0..kh) |ki| {
                        const ih_pad = oi * sh + ki * dilh;
                        const h_ok = ih_pad >= ph0 and ih_pad < hi + ph0;
                        const x_row = if (h_ok) x_ic[(ih_pad - ph0) * wi ..][0..wi] else x_ic[0..wi];
                        for (0..kw) |kj| {
                            const dst_k = col[kr * wo_pad ..][0..wo_pad];
                            kr += 1;
                            if (!h_ok) {
                                @memset(dst_k, 0);
                                continue;
                            }
                            const k_off_w = kj * dilw;
                            if (pw0 == 0 and sw == 1 and (wo - 1) + k_off_w < wi) {
                                @memcpy(dst_k[0..wo], x_row[k_off_w..][0..wo]);
                            } else if (pw0 == 0 and sw == 2 and (wo - 1) * 2 + k_off_w < wi) {
                                const xr = x_row[k_off_w..];
                                for (0..wo) |oj| dst_k[oj] = xr[oj * 2];
                            } else {
                                for (0..wo) |oj| {
                                    const iw_pad = oj * sw + k_off_w;
                                    dst_k[oj] = if (iw_pad >= pw0 and iw_pad < wi + pw0) x_row[iw_pad - pw0] else 0;
                                }
                            }
                            if (wo_pad > wo) @memset(dst_k[wo..wo_pad], 0);
                        }
                    }
                }
                // 2) W[co, k_dim] @ col[k_dim, wo_pad] -> out_row[co, wo_pad]（零标量尾列 6×8 NEON FMA）
                matmulF32(wv[0 .. co * k_dim], col, out_row, co, k_dim, wo_pad);
                // 3) 加偏置并写回 NCHW 输出行（仅取前 wo 有效列）
                for (0..co) |oc| {
                    const dst_y = yv[(b * co + oc) * hw_o + oi * wo ..][0..wo];
                    const src_y = out_row[oc * wo_pad ..][0..wo];
                    if (bv) |bb| {
                        const bval = bb[oc];
                        const vb: V8 = @splat(bval);
                        var oj: usize = 0;
                        while (oj + 8 <= wo) : (oj += 8) dst_y[oj..][0..8].* = @as(V8, src_y[oj..][0..8].*) + vb;
                        while (oj < wo) : (oj += 1) dst_y[oj] = src_y[oj] + bval;
                    } else {
                        @memcpy(dst_y, src_y);
                    }
                }
            }
        }
        return;
    }

    for (0..n) |b| {
        for (0..co) |oc| {
            const y_oc = yv[(b * co + oc) * hw_o ..][0..hw_o];
            const bval: f32 = if (bv) |bb| bb[oc] else 0;
            @memset(y_oc, bval);

            const g_i = oc / co_g;
            for (0..ci_g) |ic| {
                const cic = g_i * ci_g + ic;
                const x_ic = xv[(b * ci + cic) * hw_i ..][0..hw_i];
                const w_base = (oc * ci_g + ic) * kh * kw;
                for (0..kh) |ki| {
                    const k_off_h = ki * dilh;
                    for (0..kw) |kj| {
                        const wval = wv[w_base + ki * kw + kj];
                        const vw: V8 = @splat(wval);
                        const k_off_w = kj * dilw;
                        for (0..ho) |oi| {
                            const ih_pad = oi * sh + k_off_h;
                            if (ih_pad < ph0 or ih_pad >= hi + ph0) continue;
                            const ihh = ih_pad - ph0;
                            const x_row = x_ic[ihh * wi ..][0..wi];
                            const y_row = y_oc[oi * wo ..][0..wo];
                            if (sw == 1) {
                                const oj_start: usize = if (k_off_w < pw0) pw0 - k_off_w else 0;
                                const max_w = wi + pw0;
                                if (k_off_w >= max_w) continue;
                                const oj_end: usize = @min(wo, max_w - k_off_w);
                                if (oj_start >= oj_end) continue;
                                const x_off = oj_start + k_off_w - pw0;
                                var oj = oj_start;
                                while (oj + 8 <= oj_end) : (oj += 8) {
                                    const vx: V8 = x_row[x_off + (oj - oj_start) ..][0..8].*;
                                    const vy: V8 = y_row[oj..][0..8].*;
                                    y_row[oj..][0..8].* = @mulAdd(V8, vw, vx, vy);
                                }
                                while (oj < oj_end) : (oj += 1) {
                                    y_row[oj] += wval * x_row[oj + k_off_w - pw0];
                                }
                            } else if (pw0 == 0 and sw == 2 and wo > 0 and (wo - 1) * 2 + k_off_w < wi) {
                                const xr = x_row[k_off_w..];
                                var oj: usize = 0;
                                while (oj + 4 <= wo) : (oj += 4) {
                                    const vx = @Vector(4, f32){ xr[oj * 2], xr[oj * 2 + 2], xr[oj * 2 + 4], xr[oj * 2 + 6] };
                                    const vy: @Vector(4, f32) = y_row[oj..][0..4].*;
                                    y_row[oj..][0..4].* = @mulAdd(@Vector(4, f32), @splat(wval), vx, vy);
                                }
                                while (oj < wo) : (oj += 1) {
                                    y_row[oj] += wval * xr[oj * 2];
                                }
                            } else {
                                for (0..wo) |oj| {
                                    const iw_pad = oj * sw + k_off_w;
                                    if (iw_pad < pw0 or iw_pad >= wi + pw0) continue;
                                    y_row[oj] += wval * x_row[iw_pad - pw0];
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

/// MatMulInteger（u8 激活 × i8 权重 + 双零点补偿）：
///   c[m,n] = Σ_k (a[m,k] − azp)·(w[k,n] − wzp)
/// 全程 i32 累加（19×127×255 << 2^31 安全）。
pub fn matMulInteger(
    a: []const u8, // [M,K]
    azp: u8,
    w: []const i8, // [K,N]
    wzp: i8,
    c: []i32, // [M,N]
    m: usize,
    k: usize,
    n: usize,
) void {
    const V8I8 = @Vector(8, i8);
    const V8I16 = @Vector(8, i16);
    const V8I32 = @Vector(8, i32);
    const az: i32 = azp;
    const wz_i16: i16 = wzp;
    const wz_v: V8I16 = @splat(wz_i16);
    const wz: i32 = wzp;

    var mi: usize = 0;
    while (mi < m) : (mi += 1) {
        const arow = a[mi * k ..][0..k];
        const crow = c[mi * n ..][0..n];
        var ni: usize = 0;
        while (ni + 16 <= n) : (ni += 16) {
            var acc_lo: V8I32 = @splat(0);
            var acc_hi: V8I32 = @splat(0);
            for (0..k) |ki| {
                const av_i16: i16 = @intCast(@as(i32, arow[ki]) - az);
                const av: V8I32 = @as(V8I16, @splat(av_i16));
                const wr = w[ki * n + ni ..];
                const wb_lo: V8I16 = @as(V8I8, wr[0..8].*);
                const wb_hi: V8I16 = @as(V8I8, wr[8..16].*);
                acc_lo += av * @as(V8I32, wb_lo - wz_v);
                acc_hi += av * @as(V8I32, wb_hi - wz_v);
            }
            crow[ni..][0..8].* = acc_lo;
            crow[ni + 8 ..][0..8].* = acc_hi;
        }
        while (ni + 8 <= n) : (ni += 8) {
            var acc: V8I32 = @splat(0);
            for (0..k) |ki| {
                const av_i16: i16 = @intCast(@as(i32, arow[ki]) - az);
                const av: V8I32 = @as(V8I16, @splat(av_i16));
                const wb: V8I16 = @as(V8I8, w[ki * n + ni ..][0..8].*);
                acc += av * @as(V8I32, wb - wz_v);
            }
            crow[ni..][0..8].* = acc;
        }
        while (ni < n) : (ni += 1) {
            var acc: i32 = 0;
            for (0..k) |ki| {
                const av: i32 = @as(i32, arow[ki]) - az;
                const wv: i32 = @as(i32, w[ki * n + ni]) - wz;
                acc += av * wv;
            }
            crow[ni] = acc;
        }
    }
}

/// 量化线性层完整语义：y = dequant(MatMulInteger(DQL(x), w)) + bias
/// （对应图中 DQL → MatMulInteger → Cast → Mul(x_scale*w_scale) → Add(bias)）。
pub fn quantLinear(
    x: []const f32, // [M,K]
    w: []const i8, // [K,N]
    w_scale: f32,
    w_zp: i8,
    bias: []const f32, // [N]
    y: []f32, // [M,N]
    m: usize,
    k: usize,
    n: usize,
    qbuf: []u8, // [M*K] 临时量化缓冲（调用方持有，零分配）
    cbuf: []i32, // [M*N] 整数累加缓冲
) void {
    const d = dynamicQuantizeLinear(x, qbuf[0..x.len]);
    matMulInteger(qbuf, d.zp, w, w_zp, cbuf, m, k, n);
    const ds = d.scale * w_scale;
    for (0..m) |mi| {
        for (0..n) |ni| {
            y[mi * n + ni] = @as(f32, @floatFromInt(cbuf[mi * n + ni])) * ds + bias[ni];
        }
    }
}

/// f32 线性层（fp32 权重路径，转置权重布局 [K,N] 行主序）。
pub fn linearF32(
    x: []const f32, // [M,K]
    w: []const f32, // [K,N]
    bias: []const f32, // [N]
    y: []f32, // [M,N]
    m: usize,
    k: usize,
    n: usize,
) void {
    for (0..m) |mi| {
        const xr = x[mi * k ..][0..k];
        const yr = y[mi * n ..][0..n];
        @memcpy(yr, bias);
        for (0..k) |ki| {
            const xv = xr[ki];
            const wr = w[ki * n ..][0..n];
            for (0..n) |ni| yr[ni] += xv * wr[ni];
        }
    }
}

/// BiasNorm（zipformer2 语义）：
///   y = (x − bias) · rsqrt(mean((x−bias)²) + eps) · exp(log_scale)
/// mean 沿通道维。eps 待黄金对齐阶段定值（icefall 默认 1e-5 量级）。
pub fn biasNorm(x: []f32, bias: []const f32, log_scale: f32, eps: f32, dim: usize) void {
    const ls = @exp(log_scale);
    var i: usize = 0;
    while (i < x.len) : (i += dim) {
        const row = x[i .. i + dim];
        var acc: f32 = 0;
        for (0..dim) |d| {
            row[d] -= bias[d];
            acc += row[d] * row[d];
        }
        const inv = 1.0 / @sqrt(acc / @as(f32, @floatFromInt(dim)) + eps);
        for (row) |*v| v.* = v.* * inv * ls;
    }
}

/// 数值稳定 softmax（in-place，沿最后一维）。
pub fn softmax(x: []f32, dim: usize) void {
    var i: usize = 0;
    while (i < x.len) : (i += dim) {
        const row = x[i .. i + dim];
        var mx = row[0];
        for (row) |v| mx = @max(mx, v);
        var sum: f32 = 0;
        for (row) |*v| {
            v.* = @exp(v.* - mx);
            sum += v.*;
        }
        const inv = 1.0 / sum;
        for (row) |*v| v.* *= inv;
    }
}

/// Swoosh 激活族：swoosh(x) = scale · x · sigmoid(x·beta − alpha)
/// （icefall SwooshL: scale≈0.0817, beta=1, alpha≈4? 具体常数由打包权重
/// 中的 enc.CONST.* 与黄金对齐阶段锁定；此处参数化）。
pub fn swoosh(x: []f32, scale: f32, beta: f32, alpha: f32) void {
    for (x) |*v| {
        const s = 1.0 / (1.0 + @exp(-(v.* * beta - alpha)));
        v.* = v.* * s * scale;
    }
}

/// 因果 depthwise conv1d：y[t,c] = Σ_k x[t−k,c]·w[c,k] + b[c]（k=0 为当前帧）。
pub fn depthwiseCausal(
    x: []const f32, // [T,C]
    w: []const f32, // [C,K]
    b: []const f32, // [C]
    y: []f32, // [T,C]
    t_len: usize,
    c_dim: usize,
    k_len: usize,
) void {
    for (0..t_len) |t| {
        for (0..c_dim) |c| {
            var acc = b[c];
            const kk = @min(k_len, t + 1);
            for (0..kk) |k| {
                acc += x[(t - k) * c_dim + c] * w[c * k_len + k];
            }
            y[t * c_dim + c] = acc;
        }
    }
}

/// NCHW Conv2d（embed 前端用；stride/pad 由调用方给出）。
pub fn conv2d(
    x: []const f32, // [N,Ci,H,W]
    w: []const f32, // [Co,Ci,KH,KW]
    b: []const f32, // [Co]
    y: []f32, // [N,Co,Ho,Wo]
    n: usize,
    ci: usize,
    co: usize,
    h: usize,
    ww: usize,
    kh: usize,
    kw: usize,
    sh: usize,
    sw: usize,
    ph: usize,
    pw: usize,
) void {
    const ho = (h + 2 * ph - kh) / sh + 1;
    const wo = (ww + 2 * pw - kw) / sw + 1;
    for (0..n) |bi| {
        for (0..co) |oc| {
            const wbase = oc * ci * kh * kw;
            for (0..ho) |oi| {
                for (0..wo) |oj| {
                    var acc = b[oc];
                    const ih_base = oi * sh;
                    const iw_base = oj * sw;
                    for (0..ci) |ic| {
                        for (0..kh) |ki| {
                            const ih = ih_base + ki;
                            if (ih < ph or ih >= h + ph) continue;
                            const ihh = ih - ph;
                            for (0..kw) |kj| {
                                const iw = iw_base + kj;
                                if (iw < pw or iw >= ww + pw) continue;
                                const iww = iw - pw;
                                acc += x[((bi * ci + ic) * h + ihh) * ww + iww] *
                                    w[wbase + ic * kh * kw + ki * kw + kj];
                            }
                        }
                    }
                    y[((bi * co + oc) * ho + oi) * wo + oj] = acc;
                }
            }
        }
    }
}

// ---------------------------------------------------------------------------
// 对照 ORT/NumPy 算子黄金（tools/export_op_golden.py 产物）的测试
// ---------------------------------------------------------------------------

const OpGolden = struct {
    mmap: []align(std.heap.page_size_min) const u8,
    json: std.json.Parsed(std.json.Value),

    fn load() !?OpGolden {
        const dir = std.Io.Dir.cwd();
        const bin_path = "build/packed/golden/ops.bin";
        const json_path = "build/packed/golden/ops.json";
        dir.access(std.testing.io, bin_path, .{}) catch return null;
        const gpa = std.testing.allocator;
        const json_bytes = try dir.readFileAlloc(std.testing.io, json_path, gpa, .limited(1 << 20));
        defer gpa.free(json_bytes);
        const parsed = try std.json.parseFromSlice(std.json.Value, gpa, json_bytes, .{});
        const f = try dir.openFile(std.testing.io, bin_path, .{});
        errdefer f.close(std.testing.io);
        const size = (try f.stat(std.testing.io)).size;
        const mmap = try std.posix.mmap(null, size, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, f.handle, 0);
        f.close(std.testing.io);
        return .{ .mmap = mmap, .json = parsed };
    }

    fn f32s(self: *const OpGolden, key: []const u8) []align(1) const f32 {
        const sec = self.json.value.object.get(key).?;
        const off: usize = @intCast(sec.object.get("offset").?.integer);
        const cnt: usize = @intCast(@divTrunc(sec.object.get("size").?.integer, 4));
        return @as([*]align(1) const f32, @ptrCast(self.mmap.ptr + off))[0..cnt];
    }

    fn u8s(self: *const OpGolden, key: []const u8) []const u8 {
        const sec = self.json.value.object.get(key).?;
        const off: usize = @intCast(sec.object.get("offset").?.integer);
        const cnt: usize = @intCast(sec.object.get("size").?.integer);
        return self.mmap[off .. off + cnt];
    }

    fn i64s(self: *const OpGolden, key: []const u8) []align(1) const i64 {
        const sec = self.json.value.object.get(key).?;
        const off: usize = @intCast(sec.object.get("offset").?.integer);
        const cnt: usize = @intCast(@divTrunc(sec.object.get("size").?.integer, 8));
        return @as([*]align(1) const i64, @ptrCast(self.mmap.ptr + off))[0..cnt];
    }

    fn copyF32(comptime n: usize, src: []align(1) const f32) [n]f32 {
        var buf: [n]f32 = undefined;
        @memcpy(&buf, src[0..n]);
        return buf;
    }

    fn deinit(self: *const OpGolden) void {
        std.posix.munmap(self.mmap);
        const mut_self = @constCast(self);
        mut_self.json.deinit();
    }
};

test "dynamicQuantizeLinear matches ORT reference" {
    const g = (try OpGolden.load()) orelse return error.SkipZigTest;
    defer g.deinit();
    const xbuf = OpGolden.copyF32(37, g.f32s("dql_in"));
    const x = xbuf[0..];
    const want_q = g.u8s("dql_out");
    const want_scale = g.f32s("dql_scale")[0];
    const want_zp = g.u8s("dql_zp")[0];

    var q: [37]u8 = undefined;
    const r = dynamicQuantizeLinear(x, &q);
    try std.testing.expectApproxEqAbs(want_scale, r.scale, 1e-9);
    try std.testing.expectEqual(want_zp, r.zp);
    for (want_q, q) |w, got| try std.testing.expectEqual(w, got);
}

test "matMulInteger zero-point compensation matches ORT" {
    const g = (try OpGolden.load()) orelse return error.SkipZigTest;
    defer g.deinit();
    const a = g.u8s("mmi_a");
    const w = g.u8s("mmi_w");
    const azp = g.u8s("mmi_azp")[0];
    const wzp: i8 = @bitCast(g.u8s("mmi_wzp")[0]);
    const want = g.i64s("mmi_c");

    var c: [4 * 6]i32 = undefined;
    const wq: []const i8 = @as([*]align(1) const i8, @ptrCast(w.ptr))[0..w.len];
    matMulInteger(a, azp, wq, wzp, &c, 4, 19, 6);
    for (want, c) |wv, gv| try std.testing.expectEqual(@as(i32, @intCast(wv)), gv);
}

test "conv2d matches ORT (stride/pad variants)" {
    const g = (try OpGolden.load()) orelse return error.SkipZigTest;
    defer g.deinit();
    // c0: 1x1x43x80 -> 1x8x41x78 (stride 1,1 pad 0)
    {
        const xbuf = OpGolden.copyF32(1 * 1 * 43 * 80, g.f32s("conv2d_c0_x"));
        const wbuf = OpGolden.copyF32(8 * 1 * 3 * 3, g.f32s("conv2d_c0_w"));
        const bbuf = OpGolden.copyF32(8, g.f32s("conv2d_c0_b"));
        const x = xbuf[0..];
        const w = wbuf[0..];
        const b = bbuf[0..];
        const want = g.f32s("conv2d_c0_y");
        var y: [8 * 41 * 78]f32 = undefined;
        conv2d(x, w, b, &y, 1, 1, 8, 43, 80, 3, 3, 1, 1, 0, 0);
        for (want, y) |wv, gv| try std.testing.expectApproxEqAbs(wv, gv, 1e-4);
    }
    // c1: 1x8x43x80 -> 1x32x41x39 (stride 1,2 pad 0)
    {
        const xbuf = OpGolden.copyF32(1 * 8 * 43 * 80, g.f32s("conv2d_c1_x"));
        const wbuf = OpGolden.copyF32(32 * 8 * 3 * 3, g.f32s("conv2d_c1_w"));
        const bbuf = OpGolden.copyF32(32, g.f32s("conv2d_c1_b"));
        const x = xbuf[0..];
        const w = wbuf[0..];
        const b = bbuf[0..];
        const want = g.f32s("conv2d_c1_y");
        var y: [32 * 41 * 39]f32 = undefined;
        conv2d(x, w, b, &y, 1, 8, 32, 43, 80, 3, 3, 1, 2, 0, 0);
        for (want, y) |wv, gv| try std.testing.expectApproxEqAbs(wv, gv, 1e-4);
    }
}

test "depthwiseCausal matches numpy reference" {
    const g = (try OpGolden.load()) orelse return error.SkipZigTest;
    defer g.deinit();
    const xbuf = OpGolden.copyF32(23 * 6, g.f32s("dw_x"));
    const wbuf = OpGolden.copyF32(6 * 15, g.f32s("dw_w"));
    const bbuf = OpGolden.copyF32(6, g.f32s("dw_b"));
    const x = xbuf[0..];
    const w = wbuf[0..];
    const b = bbuf[0..];
    const want = g.f32s("dw_y");
    var y: [23 * 6]f32 = undefined;
    depthwiseCausal(x, w, b, &y, 23, 6, 15);
    for (want, y) |wv, gv| try std.testing.expectApproxEqAbs(wv, gv, 1e-5);
}

test "quantLinear composes DQL+MMI within drift bound" {
    // 合成测试：随机 f32 输入经完整量化线性层后与 f32 直接乘积比较，
    // 量化噪声界限：|err| <= K * 0.5 * (x_scale*w_scale) 峰值近似。
    var prng = std.Random.DefaultPrng.init(0x5EED);
    const rnd = prng.random();
    const M = 3;
    const K = 19;
    const N = 6;
    var x: [M * K]f32 = undefined;
    var wf: [K * N]f32 = undefined;
    for (&x) |*v| v.* = rnd.float(f32) * 2 - 1;
    for (&wf) |*v| v.* = rnd.float(f32) - 0.5;
    var bias: [N]f32 = @splat(0.01);

    // int8 化权重（scale = max|w|/127）
    var wmax: f32 = 0;
    for (wf) |v| wmax = @max(wmax, @abs(v));
    const w_scale = wmax / 127.0;
    var wq: [K * N]i8 = undefined;
    for (wf, &wq) |v, *q| q.* = @intFromFloat(@round(v / w_scale));

    var y: [M * N]f32 = undefined;
    var qbuf: [M * K]u8 = undefined;
    var cbuf: [M * N]i32 = undefined;
    quantLinear(&x, &wq, w_scale, 0, &bias, &y, M, K, N, &qbuf, &cbuf);

    var yref: [M * N]f32 = undefined;
    linearF32(&x, &wf, &bias, &yref, M, K, N);
    for (y, yref) |gv, rv| {
        const d = @abs(gv - rv);
        try std.testing.expect(d < 0.5); // 19-tap 量化噪声上界宽松校验
    }
}
