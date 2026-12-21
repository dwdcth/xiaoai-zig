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
