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

/// ONNX DynamicQuantizeLinear（per-tensor，u8 量化）：
///   scale = (max(max_x,0) − min(min_x,0)) / 255
///   zp    = clamp(round(−min/scale), 0, 255)   （scale==0 时全 0）
///   q     = clamp(round(x/scale) + zp, 0, 255)
pub fn dynamicQuantizeLinear(x: []const f32, out: []u8) struct { scale: f32, zp: u8 } {
    std.debug.assert(x.len == out.len);
    var mx: f32 = 0;
    var mn: f32 = 0;
    for (x) |v| {
        mx = @max(mx, v);
        mn = @min(mn, v);
    }
    const scale = (mx - mn) / 255.0;
    if (scale == 0) {
        @memset(out, 0);
        return .{ .scale = 0, .zp = 0 };
    }
    const inv: f32 = 1.0 / scale;
    const zpf: f32 = @round(std.math.clamp(-mn * inv, 0, 255));
    const zp: u8 = @intFromFloat(zpf);
    for (x, out) |v, *o| {
        const q = @round(v * inv) + zpf;
        o.* = @intFromFloat(std.math.clamp(q, 0, 255));
    }
    return .{ .scale = scale, .zp = zp };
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
    const az: i32 = azp;
    const wz: i32 = wzp;
    for (0..m) |mi| {
        const arow = a[mi * k ..][0..k];
        const crow = c[mi * n ..][0..n];
        for (0..n) |ni| {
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
    n: usize, ci: usize, co: usize,
    h: usize, ww: usize, kh: usize, kw: usize,
    sh: usize, sw: usize, ph: usize, pw: usize,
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
