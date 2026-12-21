//! XGF1 平坦图解释器：KWS 三图（encoder/decoder/joiner）运行时。
//!
//! 产物来自 tools/flatten_onnx.py（ONNX 常量折叠 + 固定形状）。
//! 初始化：解析 XGF1 -> 按名绑定 XZW1 权重 -> 内联常量拷入 arena ->
//! 预分配全部输入/输出/中间缓冲。run() 热路径零分配、零字符串查找。
//!
//! 数值注记：DQL 用精确除法（规范语义）；ORT ARM SIMD 用近似倒数，平点
//! ±1 LSB 差异的有界包络见 tools/flatten_onnx.py（encoder ~0.06 = std 4%）。

const std = @import("std");
const t = @import("tensor_ops.zig");
const weights_mod = @import("weights.zig");
const kernels = @import("simd_kernels.zig");

pub const Error = error{ BadMagic, Malformed, WeightNotFound, Unsupported, OutOfMemory };

pub const DType = enum(u8) { f32 = 0, u8 = 1, i8 = 2, i32 = 3, i64 = 4, bool = 5 };

pub const Op = enum(u8) {
    MatMul, MatMulInteger, Gemm, DynamicQuantizeLinear, Conv,
    Add, Sub, Mul, Div, Neg, Abs, Exp, Log, Sqrt,
    Sigmoid, Tanh, Relu, Softmax, Max, Min, Clip, Pow,
    Where, Equal, Greater, GreaterOrEqual, Less, LessOrEqual,
    Cast, Transpose, Reshape, Unsqueeze, Squeeze, Concat,
    Slice, Gather, GatherElements, Expand, Tile, Shape,
    Range, ConstantOfShape, ReduceMean, ReduceSum, Identity,
};

const Src = enum(u8) { input = 0, xz = 1, inline_data = 2, runtime = 3 };

const TensorDef = struct {
    name: []const u8 = "",
    name_off: u32 = 0,
    name_len: u32 = 0,
    src: Src,
    dtype: DType,
    dims: t.Dims,
    /// 真实逻辑维数（<4 时轴参数需换算到左填充位）
    ndim: u32 = 4,
    offset: u64,
    size: u64,
};

/// 逻辑轴 -> 左填充轴：ax < ndim 时右移 (4-ndim)。
fn adjAxis(ndim: u32, ax: i32) usize {
    const axu: i32 = if (ax < 0) ax + @as(i32, @intCast(ndim)) else ax;
    const shift: i32 = 4 - @as(i32, @intCast(ndim));
    return @intCast(axu + shift);
}

const Node = struct {
    op: Op,
    ins: []u32,
    outs: []u32,
    attr: []const u8,
};

pub const Val = union(enum) {
    f: []f32,
    u8v: []u8,
    i8v: []i8,
    i32v: []i32,
    i64v: []i64,
    bv: []bool,

    pub fn len(self: Val) usize {
        return switch (self) {
            inline else => |v| v.len,
        };
    }
};

pub const Section = struct {
    name: []const u8,
    defs: []TensorDef,
    nodes: []Node,
    bufs: []Val,
    arena: std.heap.ArenaAllocator,

    pub fn deinit(self: *Section) void {
        self.arena.deinit();
    }

    pub fn inputIndex(self: *const Section, name: []const u8) ?usize {
        for (self.defs, 0..) |*d, i| {
            if (d.src == .input and std.mem.eql(u8, d.name, name)) return i;
        }
        return null;
    }

    pub fn tensorIndex(self: *const Section, name: []const u8) ?usize {
        for (self.defs, 0..) |*d, i| {
            if (std.mem.eql(u8, d.name, name)) return i;
        }
        return null;
    }

    /// 运行整节。输入槽位需调用方预先写入。
    pub fn run(self: *Section) Error!void {
        for (self.nodes) |*nd| try execNode(self, nd);
    }
};

pub const Graph = struct {
    blob: []const u8,
    strings: []const u8,
    payload: []const u8,
    sections: [3]Section,
    arena: std.heap.ArenaAllocator,

    pub fn deinit(self: *Graph) void {
        for (&self.sections) |*s| s.deinit();
        self.arena.deinit();
    }

    pub fn section(self: *Graph, name: []const u8) ?*Section {
        for (&self.sections) |*s| {
            if (std.mem.eql(u8, s.name, name)) return s;
        }
        return null;
    }

    pub fn parse(blob: []const u8, gpa: std.mem.Allocator, wz: *const weights_mod.Weights) Error!Graph {
        if (blob.len < 32 or !std.mem.eql(u8, blob[0..4], "XGF1")) return Error.BadMagic;
        if (blob[6] != 3) return Error.Malformed;
        const strings_bytes: usize = @intCast(std.mem.readInt(u64, blob[12..20], .little));
        const payload_bytes: usize = @intCast(std.mem.readInt(u64, blob[20..28], .little));

        var g = Graph{
            .blob = blob,
            .strings = &.{},
            .payload = &.{},
            .sections = undefined,
            .arena = std.heap.ArenaAllocator.init(gpa),
        };
        errdefer g.arena.deinit();
        const a = g.arena.allocator();

        const sec_names = [_][]const u8{ "encoder", "decoder", "joiner" };
        var defs_by_sec: [3][]TensorDef = undefined;
        var nodes_by_sec: [3][]Node = undefined;
        var strings_start: usize = 0;

        var p: usize = 32;
        for (0..3) |si| {
            if (p + 14 > blob.len) return Error.Malformed;
            p += 6; // name_off(u32)+name_len(u16)
            const n_tensors: usize = std.mem.readInt(u16, blob[p..][0..2], .little);
            const n_nodes: usize = std.mem.readInt(u32, blob[p + 2 ..][0..4], .little);
            p += 10; // n_tensors(u16)+n_nodes(u32)+rsvd(u32)

            const defs = try a.alloc(TensorDef, n_tensors);
            for (defs) |*d| {
                if (p + 43 > blob.len) return Error.Malformed;
                const name_off = std.mem.readInt(u32, blob[p..][0..4], .little);
                const name_len = std.mem.readInt(u32, blob[p + 4 ..][0..4], .little);
                d.src = toEnum(Src, blob[p + 8]) orelse return Error.Malformed;
                d.dtype = toEnum(DType, blob[p + 9]) orelse return Error.Malformed;
                d.ndim = if (blob[p + 10] == 0) 4 else blob[p + 10];
                var dims: t.Dims = .{ 1, 1, 1, 1 };
                // 条目布局：<IIBBB>(11B: name_off,name_len,src,dtype,pad) + 4I dims + QQ
                for (0..4) |k| {
                    const v = std.mem.readInt(u32, blob[p + 11 + 4 * k ..][0..4], .little);
                    dims[k] = if (v == 0) 1 else v;
                }
                d.dims = dims;
                d.offset = std.mem.readInt(u64, blob[p + 27 ..][0..8], .little);
                d.size = std.mem.readInt(u64, blob[p + 35 ..][0..8], .little);
                d.name_off = name_off;
                d.name_len = name_len;
                p += 43;
            }

            const nodes = try a.alloc(Node, n_nodes);
            for (nodes) |*nd| {
                if (p + 4 > blob.len) return Error.Malformed;
                nd.op = toEnum(Op, blob[p]) orelse return Error.Malformed;
                const n_in: usize = blob[p + 1];
                const n_out: usize = blob[p + 2];
                const attr_len: usize = blob[p + 3];
                p += 4;
                nd.ins = try a.alloc(u32, n_in);
                for (nd.ins) |*iv| {
                    if (p + 4 > blob.len) return Error.Malformed;
                    const raw = std.mem.readInt(u32, blob[p..][0..4], .little);
                    iv.* = if (raw == 0xFFFF) std.math.maxInt(u32) else raw;
                    p += 4;
                }
                nd.outs = try a.alloc(u32, n_out);
                for (nd.outs) |*ov| {
                    if (p + 4 > blob.len) return Error.Malformed;
                    ov.* = std.mem.readInt(u32, blob[p..][0..4], .little);
                    p += 4;
                }
                if (p + attr_len > blob.len) return Error.Malformed;
                nd.attr = blob[p .. p + attr_len];
                p += attr_len;
            }

            defs_by_sec[si] = defs;
            nodes_by_sec[si] = nodes;
        }

        if (p + strings_bytes + payload_bytes > blob.len) return Error.Malformed;
        strings_start = p;
        g.strings = blob[strings_start .. strings_start + strings_bytes];
        g.payload = blob[strings_start + strings_bytes .. strings_start + strings_bytes + payload_bytes];

        for (0..3) |si| {
            var s = Section{
                .name = sec_names[si],
                .defs = defs_by_sec[si],
                .nodes = nodes_by_sec[si],
                .bufs = &.{},
                .arena = std.heap.ArenaAllocator.init(gpa),
            };
            const sa = s.arena.allocator();
            s.bufs = try sa.alloc(Val, s.defs.len);

            // 1) 计算每个张量的最后使用节点索引，为 .runtime 中间张量启用生命周期缓冲复用池
            const PINNED: usize = std.math.maxInt(usize);
            const NO_USE: usize = std.math.maxInt(usize) - 1;
            const last_use = try gpa.alloc(usize, s.defs.len);
            defer gpa.free(last_use);
            @memset(last_use, NO_USE);

            for (s.nodes, 0..) |nd, ni| {
                for (nd.ins) |ti| {
                    if (ti < s.defs.len) last_use[ti] = ni;
                }
            }
            // 绑定名称、固定输入/权重/内联常量，并钉住所有外部可见输出与汇点张量
            for (s.defs, 0..) |*d, ti| {
                d.name = g.strings[d.name_off .. d.name_off + d.name_len];
                const n = t.numel(d.dims);
                switch (d.src) {
                    .input => {
                        s.bufs[ti] = try allocVal(sa, d.dtype, n);
                        last_use[ti] = PINNED;
                    },
                    .inline_data => {
                        if (d.offset + d.size > g.payload.len) return Error.Malformed;
                        const bytes = g.payload[@intCast(d.offset)..][0..@intCast(d.size)];
                        s.bufs[ti] = try borrowOrCopyVal(sa, d.dtype, bytes, n);
                        last_use[ti] = PINNED;
                    },
                    .xz => {
                        const rec = wz.find(d.name) orelse {
                            std.debug.print("weight not in XZW1: {s}\n", .{d.name});
                            return Error.WeightNotFound;
                        };
                        if (d.dtype == .f32 and rec.dtype == .fp16) {
                            // decoder 三大件在 XZW1 中为 fp16 存储：加载期升回 f32
                            s.bufs[ti] = try upF16ToF32(sa, wz.bytes(rec), n);
                        } else {
                            // XZW1 权重 64B 对齐，直接零拷贝引用只读 mmap（省 ~4.3 MiB 匿名 RSS）
                            s.bufs[ti] = try borrowOrCopyVal(sa, d.dtype, wz.bytes(rec), n);
                        }
                        last_use[ti] = PINNED;
                    },
                    .runtime => {
                        if (last_use[ti] == NO_USE or isSectionOutputName(d.name)) {
                            last_use[ti] = PINNED;
                        }
                    },
                }
            }

            // 2) 按拓扑序为 .runtime 张量分配/复用池化槽位（严格 free_at < ni 避免同节点读写别名）
            const PoolSlot = struct {
                dtype: DType,
                cap: usize,
                free_at: usize,
                val: Val,
            };
            var pool: std.ArrayListUnmanaged(PoolSlot) = .empty;
            defer pool.deinit(gpa);
            const assigned = try gpa.alloc(bool, s.defs.len);
            defer gpa.free(assigned);
            @memset(assigned, false);

            for (s.nodes, 0..) |nd, ni| {
                for (nd.outs) |ti| {
                    if (ti >= s.defs.len or assigned[ti]) continue;
                    const d = &s.defs[ti];
                    if (d.src != .runtime) continue;
                    const n = t.numel(d.dims);
                    if (last_use[ti] == PINNED) {
                        s.bufs[ti] = try allocVal(sa, d.dtype, n);
                        assigned[ti] = true;
                        continue;
                    }
                    // 最佳适配查找已释放槽位（free_at < ni 保证绝不与当前节点任何输入别名）
                    var best: ?usize = null;
                    for (pool.items, 0..) |slot, pi| {
                        if (slot.dtype == d.dtype and slot.free_at < ni and slot.cap >= n) {
                            if (best == null or slot.cap < pool.items[best.?].cap) best = pi;
                        }
                    }
                    if (best) |pi| {
                        pool.items[pi].free_at = last_use[ti];
                        s.bufs[ti] = sliceVal(pool.items[pi].val, n);
                    } else {
                        const v = try allocVal(sa, d.dtype, n);
                        try pool.append(gpa, .{
                            .dtype = d.dtype,
                            .cap = n,
                            .free_at = last_use[ti],
                            .val = v,
                        });
                        s.bufs[ti] = v;
                    }
                    assigned[ti] = true;
                }
            }
            // 兜底未被任何节点写出的 .runtime 张量
            for (s.defs, 0..) |*d, ti| {
                if (d.src == .runtime and !assigned[ti]) {
                    s.bufs[ti] = try allocVal(sa, d.dtype, t.numel(d.dims));
                }
            }
            g.sections[si] = s;
        }
        return g;
    }
};

fn isSectionOutputName(name: []const u8) bool {
    return std.mem.startsWith(u8, name, "new_") or
        std.mem.eql(u8, name, "encoder_out") or
        std.mem.eql(u8, name, "decoder_out") or
        std.mem.eql(u8, name, "logit");
}

fn sliceVal(v: Val, n: usize) Val {
    return switch (v) {
        .f => |s| .{ .f = s[0..n] },
        .u8v => |s| .{ .u8v = s[0..n] },
        .i8v => |s| .{ .i8v = s[0..n] },
        .i32v => |s| .{ .i32v = s[0..n] },
        .i64v => |s| .{ .i64v = s[0..n] },
        .bv => |s| .{ .bv = s[0..n] },
    };
}

/// 零拷贝借用只读权重/内联常量（满足对齐时直接切片 mmap，否则拷贝到 arena）。
/// 约束：算子执行路径严格只读 ins[*]，绝不写只读权重。
fn borrowOrCopyVal(a: std.mem.Allocator, dt: DType, bytes: []const u8, n: usize) Error!Val {
    if (bytes.len < n * dtypeSize(dt)) return Error.Malformed;
    const addr = @intFromPtr(bytes.ptr);
    switch (dt) {
        .u8 => return .{ .u8v = @constCast(bytes[0..n]) },
        .i8 => return .{ .i8v = @constCast(@as([*]const i8, @ptrCast(bytes.ptr))[0..n]) },
        .f32 => if (addr % @alignOf(f32) == 0) {
            return .{ .f = @constCast(@as([*]const f32, @ptrCast(@alignCast(bytes.ptr)))[0..n]) };
        },
        .i32 => if (addr % @alignOf(i32) == 0) {
            return .{ .i32v = @constCast(@as([*]const i32, @ptrCast(@alignCast(bytes.ptr)))[0..n]) };
        },
        .i64 => if (addr % @alignOf(i64) == 0) {
            return .{ .i64v = @constCast(@as([*]const i64, @ptrCast(@alignCast(bytes.ptr)))[0..n]) };
        },
        .bool => return .{ .bv = @constCast(@as([*]const bool, @ptrCast(bytes.ptr))[0..n]) },
    }
    return copyVal(a, dt, bytes, n);
}

fn allocVal(a: std.mem.Allocator, dt: DType, n: usize) Error!Val {
    return switch (dt) {
        .f32 => .{ .f = try a.alloc(f32, n) },
        .u8 => .{ .u8v = try a.alloc(u8, n) },
        .i8 => .{ .i8v = try a.alloc(i8, n) },
        .i32 => .{ .i32v = try a.alloc(i32, n) },
        .i64 => .{ .i64v = try a.alloc(i64, n) },
        .bool => .{ .bv = try a.alloc(bool, n) },
    };
}

fn copyVal(a: std.mem.Allocator, dt: DType, bytes: []const u8, n: usize) Error!Val {
    if (bytes.len < n * dtypeSize(dt)) return Error.Malformed;
    return switch (dt) {
        .f32 => blk: {
            const dst = try a.alloc(f32, n);
            @memcpy(dst, @as([*]align(1) const f32, @ptrCast(bytes.ptr))[0..n]);
            break :blk .{ .f = dst };
        },
        .u8 => blk: {
            const dst = try a.alloc(u8, n);
            @memcpy(dst, bytes[0..n]);
            break :blk .{ .u8v = dst };
        },
        .i8 => blk: {
            const dst = try a.alloc(i8, n);
            @memcpy(dst, @as([*]align(1) const i8, @ptrCast(bytes.ptr))[0..n]);
            break :blk .{ .i8v = dst };
        },
        .i32 => blk: {
            const dst = try a.alloc(i32, n);
            @memcpy(dst, @as([*]align(1) const i32, @ptrCast(bytes.ptr))[0..n]);
            break :blk .{ .i32v = dst };
        },
        .i64 => blk: {
            const dst = try a.alloc(i64, n);
            @memcpy(dst, @as([*]align(1) const i64, @ptrCast(bytes.ptr))[0..n]);
            break :blk .{ .i64v = dst };
        },
        .bool => blk: {
            const dst = try a.alloc(bool, n);
            @memcpy(dst, @as([*]align(1) const bool, @ptrCast(bytes.ptr))[0..n]);
            break :blk .{ .bv = dst };
        },
    };
}


fn toEnum(comptime E: type, v: u8) ?E {
    // 本项目所有负载枚举均为稠密 0..n-1
    if (v >= @typeInfo(E).@"enum".field_values.len) return null;
    return @enumFromInt(v);
}

fn upF16ToF32(a: std.mem.Allocator, bytes: []const u8, n: usize) Error!Val {
    const dst = try a.alloc(f32, n);
    const src = @as([*]align(1) const f16, @ptrCast(bytes.ptr))[0..n];
    for (src, dst) |v, *o| o.* = @floatCast(v);
    return .{ .f = dst };
}

fn dtypeSize(dt: DType) usize {
    return switch (dt) {
        .f32 => 4, .u8 => 1, .i8 => 1, .i32 => 4, .i64 => 8, .bool => 1,
    };
}

// ---------------------------------------------------------------------------
// 执行器
// ---------------------------------------------------------------------------

fn get(s: *Section, idx: u32) ?Val {
    if (idx == std.math.maxInt(u32)) return null;
    return s.bufs[idx];
}

fn dimsOf(s: *Section, idx: u32) t.Dims {
    if (idx == std.math.maxInt(u32)) return .{ 1, 1, 1, 1 };
    return s.defs[idx].dims;
}

fn out(s: *Section, nd: *Node, k: usize) Val {
    return s.bufs[nd.outs[k]];
}

fn execNode(s: *Section, nd: *Node) Error!void {
    const ins = nd.ins;
    switch (nd.op) {
        .Identity, .Reshape, .Unsqueeze, .Squeeze => {
            // 拷贝到独立输出缓冲，避免指针别名导致流式状态回拷重叠或被上游覆写
            copyValRange(s.bufs[ins[0]], s.bufs[nd.outs[0]], 0, 0, s.bufs[nd.outs[0]].len());
        },
        .MatMul => {
            const A = get(s, ins[0]).?.f;
            const B = get(s, ins[1]).?.f;
            const C = out(s, nd, 0).f;
            const da = dimsOf(s, ins[0]);
            const db = dimsOf(s, ins[1]);
            const a_batch = da[0] * da[1];
            const b_batch = db[0] * db[1];
            const batch = @max(a_batch, b_batch);
            const m = da[2];
            const k = da[3];
            const n = db[3];
            const a_broadcast = a_batch == 1;
            const b_broadcast = b_batch == 1;
            var b: usize = 0;
            while (b < batch) : (b += 1) {
                const ap = if (a_broadcast) A else A[b * m * k ..][0 .. m * k];
                const bp = if (b_broadcast) B else B[b * k * n ..][0 .. k * n];
                matmul2(ap, bp, C[b * m * n ..][0 .. m * n], m, k, n);
            }
        },
        .MatMulInteger => {
            const a = get(s, ins[0]).?.u8v;
            const B = get(s, ins[1]).?.i8v;
            const C = out(s, nd, 0).i32v;
            const da = dimsOf(s, ins[0]);
            const db = dimsOf(s, ins[1]);
            const m = da[2];
            const k = da[3];
            const n = db[3];
            const azp: i32 = if (ins.len > 2) (if (get(s, ins[2])) |z| @as(i32, z.u8v[0]) else 0) else 0;
            const bzp: i32 = if (ins.len > 3) (if (get(s, ins[3])) |z| @as(i32, z.i8v[0]) else 0) else 0;
            const batch = da[0] * da[1];
            const Vec16I8 = @Vector(16, i8);
            const Vec16I16 = @Vector(16, i16);
            const Vec16I32 = @Vector(16, i32);
            var b: usize = 0;
            if (bzp == 0) {
                // 对称 int8 权重快路径：4 行 × 16 列无分支寄存器分块，消除分支误预测并降 B 带宽 4×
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
                            var acc0: Vec16I32 = @splat(0);
                            var acc1: Vec16I32 = @splat(0);
                            var acc2: Vec16I32 = @splat(0);
                            var acc3: Vec16I32 = @splat(0);
                            for (0..k) |kk| {
                                const vb16: Vec16I16 = @as(Vec16I8, B[kk * n + j ..][0..16].*);
                                const av0: i16 = @intCast(@as(i32, ar0[kk]) - azp);
                                const av1: i16 = @intCast(@as(i32, ar1[kk]) - azp);
                                const av2: i16 = @intCast(@as(i32, ar2[kk]) - azp);
                                const av3: i16 = @intCast(@as(i32, ar3[kk]) - azp);
                                acc0 += @as(Vec16I32, @as(Vec16I16, @splat(av0)) * vb16);
                                acc1 += @as(Vec16I32, @as(Vec16I16, @splat(av1)) * vb16);
                                acc2 += @as(Vec16I32, @as(Vec16I16, @splat(av2)) * vb16);
                                acc3 += @as(Vec16I32, @as(Vec16I16, @splat(av3)) * vb16);
                            }
                            cr0[j..][0..16].* = acc0;
                            cr1[j..][0..16].* = acc1;
                            cr2[j..][0..16].* = acc2;
                            cr3[j..][0..16].* = acc3;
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
                            var acc: Vec16I32 = @splat(0);
                            for (0..k) |kk| {
                                const vb16: Vec16I16 = @as(Vec16I8, B[kk * n + j ..][0..16].*);
                                const av: i16 = @intCast(@as(i32, ar[kk]) - azp);
                                acc += @as(Vec16I32, @as(Vec16I16, @splat(av)) * vb16);
                            }
                            cr[j..][0..16].* = acc;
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
            } else {
                @memset(C, 0);
                const v_bzp: Vec16I32 = @splat(bzp);
                while (b < batch) : (b += 1) {
                    const ab = a[b * m * k ..][0 .. m * k];
                    const Cb = C[b * m * n ..][0 .. m * n];
                    var i: usize = 0;
                    while (i < m) : (i += 1) {
                        const ar = ab[i * k ..][0..k];
                        const cr = Cb[i * n ..][0..n];
                        for (0..k) |kk| {
                            const av: i32 = @as(i32, ar[kk]) - azp;
                            if (av == 0) continue;
                            const v_av: Vec16I32 = @splat(av);
                            const br = B[kk * n ..][0..n];
                            var j: usize = 0;
                            while (j + 16 <= n) : (j += 16) {
                                const vb: Vec16I8 = br[j..][0..16].*;
                                const vc: Vec16I32 = cr[j..][0..16].*;
                                cr[j..][0..16].* = vc + v_av * (@as(Vec16I32, vb) - v_bzp);
                            }
                            while (j < n) : (j += 1) {
                                cr[j] += av * (@as(i32, br[j]) - bzp);
                            }
                        }
                    }
                }
            }
        },
        .Gemm => {
            const A = get(s, ins[0]).?.f;
            const B = get(s, ins[1]).?.f;
            const C0 = if (ins.len > 2) (if (get(s, ins[2])) |c| c.f else null) else null;
            const Y = out(s, nd, 0).f;
            const ta = nd.attr[0] == 1;
            const tb = nd.attr[1] == 1;
            const da = dimsOf(s, ins[0]);
            const db = dimsOf(s, ins[1]);
            const m = if (ta) da[3] else da[2];
            const k = if (ta) da[2] else da[3];
            const n = if (tb) db[2] else db[3];
            var i: usize = 0;
            while (i < m) : (i += 1) {
                var j: usize = 0;
                while (j < n) : (j += 1) {
                    var acc: f32 = 0;
                    var q: usize = 0;
                    while (q < k) : (q += 1) {
                        const av = if (ta) A[q * m + i] else A[i * k + q];
                        const bv = if (tb) B[j * k + q] else B[q * n + j];
                        acc += av * bv;
                    }
                    if (C0) |c| acc += c[j];
                    Y[i * n + j] = acc;
                }
            }
        },
        .DynamicQuantizeLinear => {
            const x = get(s, ins[0]).?.f;
            const q = out(s, nd, 0).u8v;
            const sc = out(s, nd, 1).f;
            const zp = out(s, nd, 2).u8v;
            const r = kernels.dynamicQuantizeLinear(x, q);
            sc[0] = r.scale;
            zp[0] = r.zp;
        },
        .Conv => try execConv(s, nd),
        .Add, .Sub, .Mul, .Div, .Max, .Min, .Pow => try binArith(s, nd),
        .Neg, .Abs, .Exp, .Log, .Sqrt, .Sigmoid, .Tanh, .Relu => {
            const xv = get(s, ins[0]).?;
            switch (xv) {
                .f => |x| {
                    const y = out(s, nd, 0).f;
                    const V4 = @Vector(4, f32);
                    var i: usize = 0;
                    switch (nd.op) {
                        .Exp => {
                            while (i + 4 <= x.len) : (i += 4) y[i..][0..4].* = fastExp4(x[i..][0..4].*);
                            while (i < x.len) : (i += 1) y[i] = @exp(x[i]);
                        },
                        .Log => {
                            while (i + 4 <= x.len) : (i += 4) y[i..][0..4].* = fastLog4(x[i..][0..4].*);
                            while (i < x.len) : (i += 1) y[i] = @log(x[i]);
                        },
                        .Sigmoid => {
                            const ones: V4 = @splat(1.0);
                            while (i + 4 <= x.len) : (i += 4) {
                                const vx: V4 = x[i..][0..4].*;
                                y[i..][0..4].* = ones / (ones + fastExp4(-vx));
                            }
                            while (i < x.len) : (i += 1) y[i] = 1.0 / (1.0 + @exp(-x[i]));
                        },
                        .Neg => {
                            while (i + 4 <= x.len) : (i += 4) y[i..][0..4].* = -@as(V4, x[i..][0..4].*);
                            while (i < x.len) : (i += 1) y[i] = -x[i];
                        },
                        .Abs => {
                            while (i + 4 <= x.len) : (i += 4) y[i..][0..4].* = @abs(@as(V4, x[i..][0..4].*));
                            while (i < x.len) : (i += 1) y[i] = @abs(x[i]);
                        },
                        .Relu => {
                            const z4: V4 = @splat(0.0);
                            while (i + 4 <= x.len) : (i += 4) y[i..][0..4].* = @max(@as(V4, x[i..][0..4].*), z4);
                            while (i < x.len) : (i += 1) y[i] = @max(x[i], 0);
                        },
                        else => {
                            for (x, y) |v, *o| o.* = switch (nd.op) {
                                .Sqrt => @sqrt(v),
                                .Tanh => std.math.tanh(v),
                                else => unreachable,
                            };
                        },
                    }
                },
                .i64v => |x| {
                    const y = out(s, nd, 0).i64v;
                    for (x, y) |v, *o| o.* = switch (nd.op) {
                        .Neg => -v,
                        .Abs => if (v < 0) -v else v,
                        .Relu => @max(v, 0),
                        else => return Error.Unsupported,
                    };
                },
                else => return Error.Unsupported,
            }
        },
        .Softmax => {
            const ax: i32 = std.mem.readInt(i32, nd.attr[0..4], .little);
            const x = get(s, ins[0]).?.f;
            const y = out(s, nd, 0).f;
            const d = dimsOf(s, ins[0]);
            const axu = adjAxis(s.defs[ins[0]].ndim, ax);
            const st = t.strides(d);
            // 归约沿 axu，其余维保持
            var od = d;
            od[axu] = 1;
            const ost = t.strides(od);
            const total = t.numel(od);
            var i: usize = 0;
            while (i < total) : (i += 1) {
                const idx2 = decompose(i, ost, od);
                const base = t.linearIdx(idx2, st);
                var mx: f32 = x[base];
                for (1..d[axu]) |q| {
                    var iq = idx2;
                    iq[axu] = q;
                    const v = x[t.linearIdx(iq, st)];
                    mx = @max(mx, v);
                }
                var sum: f32 = 0;
                for (0..d[axu]) |q| {
                    var iq = idx2;
                    iq[axu] = q;
                    const p = t.linearIdx(iq, st);
                    const e = @exp(x[p] - mx);
                    y[p] = e;
                    sum += e;
                }
                for (0..d[axu]) |q| {
                    var iq = idx2;
                    iq[axu] = q;
                    y[t.linearIdx(iq, st)] /= sum;
                }
            }
        },
        .Clip => {
            const xv = get(s, ins[0]).?;
            switch (xv) {
                .f => |x| {
                    const lo: ?f32 = if (ins.len > 1) (if (get(s, ins[1])) |v| v.f[0] else null) else null;
                    const hi: ?f32 = if (ins.len > 2) (if (get(s, ins[2])) |v| v.f[0] else null) else null;
                    const y = out(s, nd, 0).f;
                    for (x, y) |v, *o| {
                        var r = v;
                        if (lo) |l| r = @max(r, l);
                        if (hi) |h| r = @min(r, h);
                        o.* = r;
                    }
                },
                .i64v => |x| {
                    const lo: ?i64 = if (ins.len > 1) (if (get(s, ins[1])) |v| v.i64v[0] else null) else null;
                    const hi: ?i64 = if (ins.len > 2) (if (get(s, ins[2])) |v| v.i64v[0] else null) else null;
                    const y = out(s, nd, 0).i64v;
                    for (x, y) |v, *o| {
                        var r = v;
                        if (lo) |l| r = @max(r, l);
                        if (hi) |h| r = @min(r, h);
                        o.* = r;
                    }
                },
                else => return Error.Unsupported,
            }
        },
        .Where => try execWhere(s, nd),
        .Equal, .Greater, .GreaterOrEqual, .Less, .LessOrEqual => try execCmp(s, nd),
        .Cast => try execCast(s, nd),
        .Transpose => try execTranspose(s, nd),
        .Concat => try execConcat(s, nd),
        .Slice => try execSlice(s, nd),
        .Gather => try execGather(s, nd),
        .GatherElements => try execGatherElements(s, nd),
        .Expand => try execExpand(s, nd),
        .Tile => try execTile(s, nd),
        .Shape => {
            const d = dimsOf(s, ins[0]);
            const y = out(s, nd, 0).i64v;
            // 左填充 pad4：真实维在 d[4-ndim .. 4]
            const ndim = s.defs[ins[0]].ndim;
            const shift: usize = 4 - ndim;
            for (0..y.len) |k| y[k] = if (shift + k < 4) d[shift + k] else 1;
        },
        .Range => {
            // 输入 (start, limit, delta) 标量；输出 i64 或 f32
            const st_ = get(s, ins[0]).?;
            switch (out(s, nd, 0)) {
                .i64v => |y| {
                    const start = st_.i64v[0];
                    const limit = get(s, ins[1]).?.i64v[0];
                    const delta = get(s, ins[2]).?.i64v[0];
                    var v = start;
                    var i: usize = 0;
                    while ((delta > 0 and v < limit) or (delta < 0 and v > limit)) : (i += 1) {
                        if (i >= y.len) break;
                        y[i] = v;
                        v += delta;
                    }
                },
                .f => |y| {
                    const start = st_.f[0];
                    const limit = get(s, ins[1]).?.f[0];
                    const delta = get(s, ins[2]).?.f[0];
                    var v = start;
                    var i: usize = 0;
                    while ((delta > 0 and v < limit) or (delta < 0 and v > limit)) : (i += 1) {
                        if (i >= y.len) break;
                        y[i] = v;
                        v += delta;
                    }
                },
                else => return Error.Unsupported,
            }
        },
        .ConstantOfShape => {
            const shape = get(s, ins[0]).?.i64v;
            _ = nd.attr[0];
            const payload_val = std.mem.readInt(u64, nd.attr[1..9], .little);
            const n: usize = blk: {
                var c: usize = 1;
                for (shape) |v| {
                    if (v > 0) c *= @intCast(v);
                }
                break :blk c;
            };
            switch (out(s, nd, 0)) {
                .f => |y| {
                    const bits: u32 = @truncate(payload_val);
                    const v: f32 = @bitCast(bits);
                    for (y[0..n]) |*o| o.* = v;
                },
                .i64v => |y| {
                    const iv: i64 = @bitCast(payload_val);
                    for (y[0..n]) |*o| o.* = iv;
                },
                .bv => |y| {
                    for (y[0..n]) |*o| o.* = (payload_val != 0);
                },
                .i32v => |y| {
                    const iv: i32 = @truncate(@as(i64, @bitCast(payload_val)));
                    for (y[0..n]) |*o| o.* = iv;
                },
                else => return Error.Unsupported,
            }
        },
        .ReduceMean, .ReduceSum => try execReduce(s, nd),
    }
}

fn fastExp4(x: @Vector(4, f32)) @Vector(4, f32) {
    const V4 = @Vector(4, f32);
    const I4 = @Vector(4, i32);
    const underflow = x < @as(V4, @splat(-87.33654));
    const xc = @min(@max(x, @as(V4, @splat(-87.33654))), @as(V4, @splat(88.72283)));
    const kf = @round(xc * @as(V4, @splat(1.4426950408889634)));
    // Cody-Waite 双精度拆分 ln(2) 避免大 |x| 相减精度损失
    var r = @mulAdd(V4, kf, @splat(-0.693359375), xc);
    r = @mulAdd(V4, kf, @splat(2.1219444e-4), r);
    // 6 阶 Horner 多项式：[-ln2/2, ln2/2] 上最大误差 < 1.5e-7（接近 fp32 1 ULP）
    var p: V4 = @splat(1.3888889e-3);
    p = @mulAdd(V4, p, r, @splat(8.333334e-3));
    p = @mulAdd(V4, p, r, @splat(4.1666668e-2));
    p = @mulAdd(V4, p, r, @splat(1.6666667e-1));
    p = @mulAdd(V4, p, r, @splat(0.5));
    p = @mulAdd(V4, p, r, @splat(1.0));
    p = @mulAdd(V4, p, r, @splat(1.0));
    const ki: I4 = @intFromFloat(kf);
    const pow2k: V4 = @bitCast((ki + @as(I4, @splat(127))) << @as(@Vector(4, u5), @splat(23)));
    return @select(f32, underflow, @as(V4, @splat(0.0)), p * pow2k);
}

fn fastLog4(x: @Vector(4, f32)) @Vector(4, f32) {
    const V4 = @Vector(4, f32);
    const I4 = @Vector(4, i32);
    const U4 = @Vector(4, u32);
    const xp = @max(x, @as(V4, @splat(1.1754944e-38)));
    const xu: U4 = @bitCast(xp);
    var e: I4 = @as(I4, @intCast(xu >> @as(@Vector(4, u5), @splat(23)))) - @as(I4, @splat(127));
    var m: V4 = @bitCast((xu & @as(U4, @splat(0x007FFFFF))) | @as(U4, @splat(0x3F800000)));
    const gt = m > @as(V4, @splat(1.41421356));
    m = @select(f32, gt, m * @as(V4, @splat(0.5)), m);
    e = @select(i32, gt, e + @as(I4, @splat(1)), e);
    const ones: V4 = @splat(1.0);
    const tv = (m - ones) / (m + ones);
    const t2 = tv * tv;
    // atanh 级数到 t^7：最大绝对误差 < 3e-8（全 fp32 精度）
    var poly: V4 = @splat(1.0 / 7.0);
    poly = @mulAdd(V4, poly, t2, @splat(1.0 / 5.0));
    poly = @mulAdd(V4, poly, t2, @splat(1.0 / 3.0));
    poly = @mulAdd(V4, poly, t2, ones);
    const ln_m = (tv + tv) * poly;
    return @mulAdd(V4, @as(V4, @floatFromInt(e)), @splat(0.6931471805599453), ln_m);
}

fn matmul2(A: []const f32, B: []const f32, C: []f32, m: usize, k: usize, n: usize) void {
    // 4 行 × 8 列寄存器分块 GEMM：4 条独立 NEON FMA 链，内层 k 零读写 C、B 带宽降 4×
    const Vec8F = @Vector(8, f32);
    var i: usize = 0;
    while (i + 4 <= m) : (i += 4) {
        const a0 = A[i * k ..][0..k];
        const a1 = A[(i + 1) * k ..][0..k];
        const a2 = A[(i + 2) * k ..][0..k];
        const a3 = A[(i + 3) * k ..][0..k];
        const c0 = C[i * n ..][0..n];
        const c1 = C[(i + 1) * n ..][0..n];
        const c2 = C[(i + 2) * n ..][0..n];
        const c3 = C[(i + 3) * n ..][0..n];
        var j: usize = 0;
        while (j + 8 <= n) : (j += 8) {
            var acc0: Vec8F = @splat(0);
            var acc1: Vec8F = @splat(0);
            var acc2: Vec8F = @splat(0);
            var acc3: Vec8F = @splat(0);
            for (0..k) |q| {
                const vb: Vec8F = B[q * n + j ..][0..8].*;
                acc0 = @mulAdd(Vec8F, @splat(a0[q]), vb, acc0);
                acc1 = @mulAdd(Vec8F, @splat(a1[q]), vb, acc1);
                acc2 = @mulAdd(Vec8F, @splat(a2[q]), vb, acc2);
                acc3 = @mulAdd(Vec8F, @splat(a3[q]), vb, acc3);
            }
            c0[j..][0..8].* = acc0;
            c1[j..][0..8].* = acc1;
            c2[j..][0..8].* = acc2;
            c3[j..][0..8].* = acc3;
        }
        if (j < n) {
            @memset(c0[j..n], 0);
            @memset(c1[j..n], 0);
            @memset(c2[j..n], 0);
            @memset(c3[j..n], 0);
            for (0..k) |q| {
                const br = B[q * n ..][0..n];
                for (j..n) |jj| {
                    const bv = br[jj];
                    c0[jj] += a0[q] * bv;
                    c1[jj] += a1[q] * bv;
                    c2[jj] += a2[q] * bv;
                    c3[jj] += a3[q] * bv;
                }
            }
        }
    }
    while (i < m) : (i += 1) {
        const ar = A[i * k ..][0..k];
        const cr = C[i * n ..][0..n];
        var j: usize = 0;
        while (j + 8 <= n) : (j += 8) {
            var acc: Vec8F = @splat(0);
            for (0..k) |q| {
                const vb: Vec8F = B[q * n + j ..][0..8].*;
                acc = @mulAdd(Vec8F, @splat(ar[q]), vb, acc);
            }
            cr[j..][0..8].* = acc;
        }
        if (j < n) {
            @memset(cr[j..n], 0);
            for (0..k) |q| {
                const av = ar[q];
                const br = B[q * n ..][0..n];
                for (j..n) |jj| cr[jj] += av * br[jj];
            }
        }
    }
}

fn binArith(s: *Section, nd: *Node) Error!void {
    const av = get(s, nd.ins[0]).?;
    const bv = get(s, nd.ins[1]).?;
    const cv = out(s, nd, 0);
    const da = dimsOf(s, nd.ins[0]);
    const db = dimsOf(s, nd.ins[1]);

    if (av == .f and bv == .f and cv == .f) {
        const x = av.f;
        const y = bv.f;
        const z = cv.f;
        if (x.len == y.len) {
            vecArithF(nd.op, x, y, z);
            return;
        }
        if (y.len == 1) {
            vecArithFScalarR(nd.op, x, y[0], z);
            return;
        }
        if (x.len == 1) {
            vecArithFScalarL(nd.op, x[0], y, z);
            return;
        }
        const o = t.bcastOut(da, db);
        const stx = t.bcastStrides(da, o);
        const sty = t.bcastStrides(db, o);
        const o0 = o[0];
        const o1 = o[1];
        const o2 = o[2];
        const o3 = o[3];
        var zi: usize = 0;
        for (0..o0) |a0| {
            const x0 = a0 * stx[0];
            const y0 = a0 * sty[0];
            for (0..o1) |a1| {
                const x1 = x0 + a1 * stx[1];
                const y1 = y0 + a1 * sty[1];
                for (0..o2) |a2| {
                    const x2 = x1 + a2 * stx[2];
                    const y2 = y1 + a2 * sty[2];
                    if (stx[3] == 1 and sty[3] == 1) {
                        vecArithF(nd.op, x[x2..][0..o3], y[y2..][0..o3], z[zi..][0..o3]);
                    } else if (stx[3] == 1 and sty[3] == 0) {
                        vecArithFScalarR(nd.op, x[x2..][0..o3], y[y2], z[zi..][0..o3]);
                    } else if (stx[3] == 0 and sty[3] == 1) {
                        vecArithFScalarL(nd.op, x[x2], y[y2..][0..o3], z[zi..][0..o3]);
                    } else {
                        for (0..o3) |a3| {
                            z[zi + a3] = arithF(nd.op, x[x2 + a3 * stx[3]], y[y2 + a3 * sty[3]]);
                        }
                    }
                    zi += o3;
                }
            }
        }
        return;
    }
    if (av == .i64v and bv == .i64v and cv == .i64v) {
        const x = av.i64v;
        const y = bv.i64v;
        const z = cv.i64v;
        if (x.len == y.len) {
            for (0..z.len) |i| z[i] = try arithI(nd.op, x[i], y[i]);
            return;
        }
        if (y.len == 1) {
            for (0..z.len) |i| z[i] = try arithI(nd.op, x[i], y[0]);
            return;
        }
        if (x.len == 1) {
            for (0..z.len) |i| z[i] = try arithI(nd.op, x[0], y[i]);
            return;
        }
        const o = t.bcastOut(da, db);
        const stx = t.bcastStrides(da, o);
        const sty = t.bcastStrides(db, o);
        var zi: usize = 0;
        for (0..o[0]) |a0| {
            const x0 = a0 * stx[0];
            const y0 = a0 * sty[0];
            for (0..o[1]) |a1| {
                const x1 = x0 + a1 * stx[1];
                const y1 = y0 + a1 * sty[1];
                for (0..o[2]) |a2| {
                    const x2 = x1 + a2 * stx[2];
                    const y2 = y1 + a2 * sty[2];
                    for (0..o[3]) |a3| {
                        z[zi] = try arithI(nd.op, x[x2 + a3 * stx[3]], y[y2 + a3 * sty[3]]);
                        zi += 1;
                    }
                }
            }
        }
        return;
    }
    return Error.Unsupported;
}

fn vecArithF(op: Op, x: []const f32, y: []const f32, z: []f32) void {
    const V4 = @Vector(4, f32);
    var i: usize = 0;
    switch (op) {
        .Add => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) + @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = x[i] + y[i];
        },
        .Sub => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) - @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = x[i] - y[i];
        },
        .Mul => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) * @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = x[i] * y[i];
        },
        .Div => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) / @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = x[i] / y[i];
        },
        else => {
            for (0..z.len) |k| z[k] = arithF(op, x[k], y[k]);
        },
    }
}

fn vecArithFScalarR(op: Op, x: []const f32, yv: f32, z: []f32) void {
    const V4 = @Vector(4, f32);
    const vy: V4 = @splat(yv);
    var i: usize = 0;
    switch (op) {
        .Add => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) + vy;
            while (i < z.len) : (i += 1) z[i] = x[i] + yv;
        },
        .Sub => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) - vy;
            while (i < z.len) : (i += 1) z[i] = x[i] - yv;
        },
        .Mul => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) * vy;
            while (i < z.len) : (i += 1) z[i] = x[i] * yv;
        },
        .Div => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = @as(V4, x[i..][0..4].*) / vy;
            while (i < z.len) : (i += 1) z[i] = x[i] / yv;
        },
        else => {
            for (0..z.len) |k| z[k] = arithF(op, x[k], yv);
        },
    }
}

fn vecArithFScalarL(op: Op, xv: f32, y: []const f32, z: []f32) void {
    const V4 = @Vector(4, f32);
    const vx: V4 = @splat(xv);
    var i: usize = 0;
    switch (op) {
        .Add => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = vx + @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = xv + y[i];
        },
        .Sub => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = vx - @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = xv - y[i];
        },
        .Mul => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = vx * @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = xv * y[i];
        },
        .Div => {
            while (i + 4 <= z.len) : (i += 4) z[i..][0..4].* = vx / @as(V4, y[i..][0..4].*);
            while (i < z.len) : (i += 1) z[i] = xv / y[i];
        },
        else => {
            for (0..z.len) |k| z[k] = arithF(op, xv, y[k]);
        },
    }
}

fn arithF(op: Op, x: f32, y: f32) f32 {
    return switch (op) {
        .Add => x + y,
        .Sub => x - y,
        .Mul => x * y,
        .Div => x / y,
        .Max => @max(x, y),
        .Min => @min(x, y),
        .Pow => std.math.pow(f32, x, y),
        else => unreachable,
    };
}

fn arithI(op: Op, x: i64, y: i64) Error!i64 {
    return switch (op) {
        .Add => x + y,
        .Sub => x - y,
        .Mul => x * y,
        .Div => if (y == 0) 0 else @divTrunc(x, y), // ONNX 整数除：向零截断
        else => Error.Unsupported,
    };
}

fn decompose(i: usize, st: [4]usize, dims: t.Dims) [4]usize {
    // 行主序：从最大步长（k=0）向下除（广播维步长为 0，天然安全：
    // rem 已被高位整除干净）
    var idx: [4]usize = .{ 0, 0, 0, 0 };
    var rem = i;
    var k: usize = 0;
    while (k < 4) : (k += 1) {
        if (dims[k] > 1 and st[k] > 0) {
            idx[k] = rem / st[k];
            rem -= idx[k] * st[k];
        }
    }
    return idx;
}

fn execCmp(s: *Section, nd: *Node) Error!void {
    const av = get(s, nd.ins[0]).?;
    const bv = get(s, nd.ins[1]).?;
    const c = out(s, nd, 0).bv;
    const da = dimsOf(s, nd.ins[0]);
    const db = dimsOf(s, nd.ins[1]);

    const Ctx = struct {
        op: Op,
        a: Val,
        b: Val,
        da: t.Dims,
        db: t.Dims,
        o: t.Dims,
        c: []bool,
        sta: [4]usize,
        stb: [4]usize,

        fn emit(self: *@This(), i: usize, idx: [4]usize) void {
            const x: i64 = switch (self.a) {
                .i64v => |v| v[t.linearIdx(idx, self.sta)],
                .f => |v| @intFromFloat(v[t.linearIdx(idx, self.sta)] * 1024.0),
                else => 0,
            };
            const y: i64 = switch (self.b) {
                .i64v => |v| v[t.linearIdx(idx, self.stb)],
                .f => |v| @intFromFloat(v[t.linearIdx(idx, self.stb)] * 1024.0),
                else => 0,
            };
            self.c[i] = switch (self.op) {
                .Equal => x == y,
                .Greater => x > y,
                .GreaterOrEqual => x >= y,
                .Less => x < y,
                .LessOrEqual => x <= y,
                else => false,
            };
        }
    };

    if (av == .f and bv == .f) {
        // f32 精确比较
        const x = av.f;
        const y = bv.f;
        if (x.len == y.len) {
            for (0..c.len) |i| c[i] = cmpF(nd.op, x[i], y[i]);
            return;
        }
        if (y.len == 1) {
            for (0..c.len) |i| c[i] = cmpF(nd.op, x[i], y[0]);
            return;
        }
        if (x.len == 1) {
            for (0..c.len) |i| c[i] = cmpF(nd.op, x[0], y[i]);
            return;
        }
        const o = t.bcastOut(da, db);
        const stz = t.strides(o);
        const sta = t.bcastStrides(da, o);
        const stb = t.bcastStrides(db, o);
        var i: usize = 0;
        while (i < c.len) : (i += 1) {
            const idx = decompose(i, stz, o);
            c[i] = cmpF(nd.op, x[t.linearIdx(idx, sta)], y[t.linearIdx(idx, stb)]);
        }
        return;
    }
    if (av == .i64v and bv == .i64v) {
        const x = av.i64v;
        const y = bv.i64v;
        if (x.len == y.len) {
            for (0..c.len) |i| c[i] = cmpI(nd.op, x[i], y[i]);
            return;
        }
        if (y.len == 1) {
            for (0..c.len) |i| c[i] = cmpI(nd.op, x[i], y[0]);
            return;
        }
        if (x.len == 1) {
            for (0..c.len) |i| c[i] = cmpI(nd.op, x[0], y[i]);
            return;
        }
        const o = t.bcastOut(da, db);
        const stz = t.strides(o);
        const sta = t.bcastStrides(da, o);
        const stb = t.bcastStrides(db, o);
        var i: usize = 0;
        while (i < c.len) : (i += 1) {
            const idx = decompose(i, stz, o);
            c[i] = cmpI(nd.op, x[t.linearIdx(idx, sta)], y[t.linearIdx(idx, stb)]);
        }
        return;
    }
    // 一般广播（混类型）
    var ctx = Ctx{
        .op = nd.op,
        .a = av,
        .b = bv,
        .da = da,
        .db = db,
        .o = t.bcastOut(da, db),
        .c = c,
        .sta = t.bcastStrides(da, t.bcastOut(da, db)),
        .stb = t.bcastStrides(db, t.bcastOut(da, db)),
    };
    const stz = t.strides(ctx.o);
    var i: usize = 0;
    while (i < c.len) : (i += 1) {
        ctx.emit(i, decompose(i, stz, ctx.o));
    }
}

fn cmpF(op: Op, x: f32, y: f32) bool {
    return switch (op) {
        .Equal => x == y,
        .Greater => x > y,
        .GreaterOrEqual => x >= y,
        .Less => x < y,
        .LessOrEqual => x <= y,
        else => false,
    };
}

fn cmpI(op: Op, x: i64, y: i64) bool {
    return switch (op) {
        .Equal => x == y,
        .Greater => x > y,
        .GreaterOrEqual => x >= y,
        .Less => x < y,
        .LessOrEqual => x <= y,
        else => false,
    };
}

fn execWhere(s: *Section, nd: *Node) Error!void {
    const cond = get(s, nd.ins[0]).?.bv;
    const av = get(s, nd.ins[1]).?;
    const bv = get(s, nd.ins[2]).?;
    const yv = out(s, nd, 0);
    const dc = dimsOf(s, nd.ins[0]);
    const da = dimsOf(s, nd.ins[1]);
    const db = dimsOf(s, nd.ins[2]);

    const o = t.bcastOut(t.bcastOut(da, db), dc);
    const stz = t.strides(o);
    const stc = t.bcastStrides(dc, o);
    const sta = t.bcastStrides(da, o);
    const stb = t.bcastStrides(db, o);

    var i: usize = 0;
    const n = t.numel(o);
    while (i < n) : (i += 1) {
        const idx = decompose(i, stz, o);
        const cv = cond[t.linearIdx(idx, stc)];
        if (yv == .f) {
            yv.f[i] = if (cv) av.f[t.linearIdx(idx, sta)] else bv.f[t.linearIdx(idx, stb)];
        } else if (yv == .i64v) {
            yv.i64v[i] = if (cv) av.i64v[t.linearIdx(idx, sta)] else bv.i64v[t.linearIdx(idx, stb)];
        } else if (yv == .bv) {
            yv.bv[i] = if (cv) av.bv[t.linearIdx(idx, sta)] else bv.bv[t.linearIdx(idx, stb)];
        } else return Error.Unsupported;
    }
}

fn execCast(s: *Section, nd: *Node) Error!void {
    const x = get(s, nd.ins[0]).?;
    const y = out(s, nd, 0);
    const n = y.len();
    var i: usize = 0;
    while (i < n) : (i += 1) {
        const f: f64 = switch (x) {
            .f => |v| v[i],
            .u8v => |v| @floatFromInt(v[i]),
            .i8v => |v| @floatFromInt(v[i]),
            .i32v => |v| @floatFromInt(v[i]),
            .i64v => |v| @floatFromInt(v[i]),
            .bv => |v| if (v[i]) 1.0 else 0.0,
        };
        switch (y) {
            .f => |v| v[i] = @floatCast(f),
            .u8v => |v| v[i] = @intFromFloat(f),
            .i8v => |v| v[i] = @intFromFloat(f),
            .i32v => |v| v[i] = @intFromFloat(f),
            .i64v => |v| v[i] = @intFromFloat(f),
            .bv => |v| v[i] = (f != 0.0),
        }
    }
}

fn execTranspose(s: *Section, nd: *Node) Error!void {
    const x = get(s, nd.ins[0]).?.f;
    const y = out(s, nd, 0).f;
    const d = dimsOf(s, nd.ins[0]);
    const od = dimsOf(s, nd.outs[0]);
    const ndim = s.defs[nd.ins[0]].ndim;
    const shift: usize = 4 - ndim;
    var perm: [4]usize = .{ 0, 1, 2, 3 };
    {
        var k: usize = 0;
        while (k < ndim) : (k += 1) {
            const pv = std.mem.readInt(i32, nd.attr[4 * k ..][0..4], .little);
            if (pv >= 0) {
                perm[shift + k] = @as(usize, @intCast(pv)) + shift;
            }
        }
    }
    const st = t.strides(d);
    const ost = t.strides(od);
    var ia: usize = 0;
    while (ia < d[0]) : (ia += 1) {
        var ib: usize = 0;
        while (ib < d[1]) : (ib += 1) {
            var ic: usize = 0;
            while (ic < d[2]) : (ic += 1) {
                var idd: usize = 0;
                while (idd < d[3]) : (idd += 1) {
                    const src = t.linearIdx(.{ ia, ib, ic, idd }, st);
                    const si: [4]usize = .{ ia, ib, ic, idd };
                    const oi: [4]usize = .{ si[perm[0]], si[perm[1]], si[perm[2]], si[perm[3]] };
                    y[t.linearIdx(oi, ost)] = x[src];
                }
            }
        }
    }
}

fn execConcat(s: *Section, nd: *Node) Error!void {
    const ax: i32 = std.mem.readInt(i32, nd.attr[0..4], .little);
    const axu = adjAxis(s.defs[nd.ins[0]].ndim, ax);
    const y = out(s, nd, 0);
    const od = dimsOf(s, nd.outs[0]);

    // 沿 axu 轴拆为 outer × axis_dim × inner，每片连续 @memcpy（零除法）
    var outer: usize = 1;
    for (0..axu) |k| outer *= od[k];
    var inner: usize = 1;
    for (axu + 1 .. 4) |k| inner *= od[k];
    const out_stride = od[axu] * inner;

    var offset: usize = 0;
    for (nd.ins) |ii| {
        const x = get(s, ii) orelse continue;
        const d = dimsOf(s, ii);
        const chunk = d[axu] * inner;
        for (0..outer) |o_i| {
            const src_off = o_i * chunk;
            const dst_off = o_i * out_stride + offset * inner;
            copyValRange(x, y, src_off, dst_off, chunk);
        }
        offset += d[axu];
    }
}

fn execSlice(s: *Section, nd: *Node) Error!void {
    const x = get(s, nd.ins[0]).?;
    const d = dimsOf(s, nd.ins[0]);
    const y = out(s, nd, 0);
    const starts = get(s, nd.ins[1]).?.i64v;
    const axes_opt = if (nd.ins.len > 3) get(s, nd.ins[3]) else null;
    const steps_opt = if (nd.ins.len > 4) get(s, nd.ins[4]) else null;

    var st_arr: [4]isize = .{ 0, 0, 0, 0 };
    var step_arr: [4]isize = .{ 1, 1, 1, 1 };
    const x_ndim = s.defs[nd.ins[0]].ndim;
    for (0..starts.len) |q| {
        const raw_ax: i32 = if (axes_opt) |av| @intCast(av.i64v[q]) else @intCast(q);
        const ax: usize = adjAxis(x_ndim, raw_ax);
        const dim: i64 = @intCast(d[ax]);
        const step: i64 = if (steps_opt) |sv| (if (q < sv.i64v.len) sv.i64v[q] else 1) else 1;
        var st_i = starts[q];
        // ONNX Opset 13 Slice 规范夹紧（防 -INT64_MAX 溢出/死循环）
        if (step > 0) {
            if (st_i < -dim) st_i = 0 else if (st_i < 0) st_i += dim;
            st_i = std.math.clamp(st_i, 0, dim);
        } else {
            if (st_i < -dim) st_i = -1 else if (st_i < 0) st_i += dim;
            st_i = std.math.clamp(st_i, -1, dim - 1);
        }
        st_arr[ax] = @intCast(st_i);
        step_arr[ax] = @intCast(step);
    }

    const yd = dimsOf(s, nd.outs[0]);
    const xst = t.strides(d);
    var yi: usize = 0;
    for (0..yd[0]) |a0| {
        const x0: usize = @intCast(st_arr[0] + @as(isize, @intCast(a0)) * step_arr[0]);
        const o0 = x0 * xst[0];
        for (0..yd[1]) |a1| {
            const x1: usize = @intCast(st_arr[1] + @as(isize, @intCast(a1)) * step_arr[1]);
            const o1 = o0 + x1 * xst[1];
            for (0..yd[2]) |a2| {
                const x2: usize = @intCast(st_arr[2] + @as(isize, @intCast(a2)) * step_arr[2]);
                const o2 = o1 + x2 * xst[2];
                if (step_arr[3] == 1) {
                    const src = o2 + @as(usize, @intCast(st_arr[3]));
                    copyValRange(x, y, src, yi, yd[3]);
                    yi += yd[3];
                } else {
                    for (0..yd[3]) |a3| {
                        const x3: usize = @intCast(st_arr[3] + @as(isize, @intCast(a3)) * step_arr[3]);
                        const src = o2 + x3;
                        switch (y) {
                            .f => |v| v[yi] = x.f[src],
                            .u8v => |v| v[yi] = x.u8v[src],
                            .i8v => |v| v[yi] = x.i8v[src],
                            .i32v => |v| v[yi] = x.i32v[src],
                            .i64v => |v| v[yi] = x.i64v[src],
                            .bv => |v| v[yi] = x.bv[src],
                        }
                        yi += 1;
                    }
                }
            }
        }
    }
}

fn execGather(s: *Section, nd: *Node) Error!void {
    const ax: i32 = std.mem.readInt(i32, nd.attr[0..4], .little);
    const axu = adjAxis(s.defs[nd.ins[0]].ndim, ax);
    const x = get(s, nd.ins[0]).?;
    const idx = get(s, nd.ins[1]).?.i64v;
    const y = out(s, nd, 0);
    const d = dimsOf(s, nd.ins[0]);

    const outer: usize = blk: {
        var v: usize = 1;
        for (0..axu) |k| v *= d[k];
        break :blk v;
    };
    const inner: usize = blk: {
        var v: usize = 1;
        // Gather 语义：inner = 轴之后的维积（轴自身不计）
        for (axu + 1..4) |k| v *= d[k];
        break :blk v;
    };
    const idx_n = idx.len;

    for (0..outer) |o| {
        for (0..idx_n) |q| {
            var src_idx = idx[q];
            if (src_idx < 0) src_idx += @intCast(d[axu]);
            const src_base = (o * d[axu] + @as(usize, @intCast(src_idx))) * inner;
            const dst_base = (o * idx_n + q) * inner;
            const y_len = y.len();
            if (dst_base + inner > y_len) {
                std.debug.print("GATHER DST OOB: out={s} y.len={d} idx_n={d} inner={d} data={s} ndim={d} d={any} ax={d}\n", .{ s.defs[nd.outs[0]].name, y_len, idx_n, inner, s.defs[nd.ins[0]].name, s.defs[nd.ins[0]].ndim, d, std.mem.readInt(i32, nd.attr[0..4], .little) });
                return Error.Malformed;
            }
            if (src_base + inner > x.len()) {
                std.debug.print("GATHER OOB: data={s} ndim={d} axu={d} d={any} idx={d} src_base={d} inner={d}\n", .{ s.defs[nd.ins[0]].name, s.defs[nd.ins[0]].ndim, axu, d, idx[q], src_base, inner });
                return Error.Malformed;
            }
            copyValRange(x, y, src_base, dst_base, inner);
        }
    }
}

fn copyValRange(x: Val, y: Val, src: usize, dst: usize, n: usize) void {
    switch (y) {
        .f => |v| @memcpy(v[dst .. dst + n], x.f[src .. src + n]),
        .u8v => |v| @memcpy(v[dst .. dst + n], x.u8v[src .. src + n]),
        .i8v => |v| @memcpy(v[dst .. dst + n], x.i8v[src .. src + n]),
        .i32v => |v| @memcpy(v[dst .. dst + n], x.i32v[src .. src + n]),
        .i64v => |v| @memcpy(v[dst .. dst + n], x.i64v[src .. src + n]),
        .bv => |v| @memcpy(v[dst .. dst + n], x.bv[src .. src + n]),
    }
}

fn execGatherElements(s: *Section, nd: *Node) Error!void {
    const ax: i32 = std.mem.readInt(i32, nd.attr[0..4], .little);
    const axu = adjAxis(s.defs[nd.ins[0]].ndim, ax);
    const x = get(s, nd.ins[0]).?;
    const idx = get(s, nd.ins[1]).?.i64v;
    const y = out(s, nd, 0);
    const d = dimsOf(s, nd.ins[0]);
    const st = t.strides(d);
    const idx_d = dimsOf(s, nd.ins[1]);
    const idx_st = t.strides(idx_d);

    var i: usize = 0;
    while (i < idx.len) : (i += 1) {
        const yidx = decompose(i, idx_st, idx_d);
        var xidx = yidx;
        var src_idx = idx[i];
        if (src_idx < 0) src_idx += @intCast(d[axu]);
        xidx[axu] = @intCast(src_idx);
        const src = t.linearIdx(xidx, st);
        switch (y) {
            .f => |v| v[i] = x.f[src],
            .i64v => |v| v[i] = x.i64v[src],
            .u8v => |v| v[i] = x.u8v[src],
            else => return Error.Unsupported,
        }
    }
}

fn execExpand(s: *Section, nd: *Node) Error!void {
    const x = get(s, nd.ins[0]).?;
    const y = out(s, nd, 0);
    const da = dimsOf(s, nd.ins[0]);
    const od = dimsOf(s, nd.outs[0]);
    const stx = t.bcastStrides(da, od);
    const sty = t.strides(od);
    var i: usize = 0;
    while (i < y.len()) : (i += 1) {
        const idx = decompose(i, sty, od);
        const src = t.linearIdx(idx, stx);
        switch (y) {
            .f => |v| v[i] = x.f[src],
            .i64v => |v| v[i] = x.i64v[src],
            .bv => |v| v[i] = x.bv[src],
            else => return Error.Unsupported,
        }
    }
}

fn execTile(s: *Section, nd: *Node) Error!void {
    const x = get(s, nd.ins[0]).?;
    const reps = get(s, nd.ins[1]).?.i64v;
    const y = out(s, nd, 0);
    const d = dimsOf(s, nd.ins[0]);
    const od = dimsOf(s, nd.outs[0]);
    const sty = t.strides(od);
    const stx = t.strides(d);
    var i: usize = 0;
    while (i < y.len()) : (i += 1) {
        const yidx = decompose(i, sty, od);
        var xidx: [4]usize = .{ 0, 0, 0, 0 };
        for (0..4) |k| {
            xidx[k] = yidx[k] % @max(d[k], 1);
        }
        _ = reps;
        const src = t.linearIdx(xidx, stx);
        switch (y) {
            .f => |v| v[i] = x.f[src],
            .i64v => |v| v[i] = x.i64v[src],
            .bv => |v| v[i] = x.bv[src],
            else => return Error.Unsupported,
        }
    }
}

fn execReduce(s: *Section, nd: *Node) Error!void {
    const x = get(s, nd.ins[0]).?.f;
    const y = out(s, nd, 0).f;
    const d = dimsOf(s, nd.ins[0]);

    var axis: usize = 3;
    if (nd.op == .ReduceMean) {
        const ax: i32 = std.mem.readInt(i32, nd.attr[0..4], .little);
        axis = adjAxis(s.defs[nd.ins[0]].ndim, ax);
    } else {
        // ReduceSum：axes 经输入（opset 13）；单轴
        if (get(s, nd.ins[1])) |v| {
            if (v == .i64v and v.i64v.len > 0) {
                axis = adjAxis(s.defs[nd.ins[0]].ndim, @intCast(v.i64v[0]));
            }
        }
    }

    var od = d;
    od[axis] = 1;
    const total = t.numel(od);
    const st = t.strides(d);
    const ost = t.strides(od);
    var i: usize = 0;
    while (i < total) : (i += 1) {
        const oidx = decompose(i, ost, od);
        var acc: f32 = if (nd.op == .ReduceMean) 0 else 0;
        for (0..d[axis]) |q| {
            var xidx = oidx;
            xidx[axis] = q;
            const v = x[t.linearIdx(xidx, st)];
            if (nd.op == .ReduceMean) {
                acc += v;
            } else {
                acc += v;
            }
        }
        y[i] = if (nd.op == .ReduceMean) acc / @as(f32, @floatFromInt(d[axis])) else acc;
    }
}

fn execConv(s: *Section, nd: *Node) Error!void {
    // attr: group, sh, sw, ph0, pw0, ph1, pw1, dilh, dilw（9×i32）
    var v: [9]i32 = undefined;
    for (0..9) |k| v[k] = std.mem.readInt(i32, nd.attr[4 * k ..][0..4], .little);
    const group: usize = @intCast(v[0]);
    const sh: usize = @intCast(v[1]);
    const sw: usize = @intCast(v[2]);
    const ph0: usize = @intCast(v[3]);
    const pw0: usize = @intCast(v[4]);
    const ph1: usize = @intCast(v[5]);
    const pw1: usize = @intCast(v[6]);
    const dilh: usize = @intCast(v[7]);
    const dilw: usize = @intCast(v[8]);

    const xv = get(s, nd.ins[0]).?.f;
    const wv = get(s, nd.ins[1]).?.f;
    const bv = if (nd.ins.len > 2) (if (get(s, nd.ins[2])) |b| b.f else null) else null;
    const yv = out(s, nd, 0).f;

    const dx0 = dimsOf(s, nd.ins[0]);
    const dw0 = dimsOf(s, nd.ins[1]);
    const dy0 = dimsOf(s, nd.outs[0]);
    // Conv1d 3D 张量 [N,Ci,L] 左填充为 {1,N,Ci,L}；encode_attr 将 1D 参数映射到 H 轴（W=1）
    const is_1d = s.defs[nd.ins[0]].ndim == 3;
    const dx: t.Dims = if (is_1d) .{ dx0[1], dx0[2], dx0[3], 1 } else dx0;
    const dw: t.Dims = if (is_1d) .{ dw0[1], dw0[2], dw0[3], 1 } else dw0;
    const dy: t.Dims = if (is_1d) .{ dy0[1], dy0[2], dy0[3], 1 } else dy0;

    const n = dx[0];
    const ci = dx[1];
    const hi = dx[2];
    const wi = dx[3];
    const co = dy[1];
    const ho = dy[2];
    const wo = dy[3];
    const kh = dw[2];
    const kw = dw[3];
    const ci_g = ci / group;
    const co_g = co / group;

    // 快路径 1：1×1 无填充无步长标准卷积（Zipformer ConvNeXt pw1/pw2，占全部浮点 MAC 的 64%）
    // 等价于 Y[co, ho*wo] = W[co, ci] @ X[ci, ho*wo] + bias
    if (group == 1 and kh == 1 and kw == 1 and sh == 1 and sw == 1 and
        ph0 == 0 and pw0 == 0 and ph1 == 0 and pw1 == 0)
    {
        const hw = ho * wo;
        for (0..n) |b| {
            const xb = xv[b * ci * hw ..][0 .. ci * hw];
            const yb = yv[b * co * hw ..][0 .. co * hw];
            matmul2(wv[0 .. co * ci], xb, yb, co, ci, hw);
            if (bv) |bb| {
                const V8 = @Vector(8, f32);
                for (0..co) |oc| {
                    const row = yb[oc * hw ..][0..hw];
                    const vb: V8 = @splat(bb[oc]);
                    var j: usize = 0;
                    while (j + 8 <= hw) : (j += 8) row[j..][0..8].* = @as(V8, row[j..][0..8].*) + vb;
                    while (j < hw) : (j += 1) row[j] += bb[oc];
                }
            }
        }
        return;
    }

    // 快路径 2：外层通道+核循环、内层沿连续 wo 轴 8-lane NEON FMA 累加（覆盖 3×3 embed、7×7 dw、1D depthwise）
    const V8 = @Vector(8, f32);
    const hw_o = ho * wo;
    const hw_i = hi * wi;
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
                                // 有效 oj 满足 ph/pw 边界：pw0 <= oj + k_off_w < wi + pw0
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
                                // 无分支 stride=2 快路径（embed conv2/conv3: 15.2M MACs）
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

// ---------------------------------------------------------------------------
// 黄金向量测试
// ---------------------------------------------------------------------------

test "XGF1 interpreter matches golden encoder/decoder/joiner" {
    const gpa = std.testing.allocator;
    const dir = std.Io.Dir.cwd();

    const wz_path = "build/packed/kws_weights.bin";
    const g_path = "build/packed/kws_graph.flat.bin";
    const bin_path = "build/packed/golden/golden.bin";
    const json_path = "build/packed/golden/golden.json";
    dir.access(std.testing.io, wz_path, .{}) catch return error.SkipZigTest;
    dir.access(std.testing.io, g_path, .{}) catch return error.SkipZigTest;

    // 加载权重与图
    const wf = try dir.openFile(std.testing.io, wz_path, .{});
    const wsize = (try wf.stat(std.testing.io)).size;
    const wmap = try std.posix.mmap(null, wsize, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, wf.handle, 0);
    wf.close(std.testing.io);
    defer std.posix.munmap(wmap);
    var wz = try weights_mod.Weights.parse(wmap, gpa);
    defer wz.deinit();

    const gf = try dir.openFile(std.testing.io, g_path, .{});
    const gsize = (try gf.stat(std.testing.io)).size;
    const gmap = try std.posix.mmap(null, gsize, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, gf.handle, 0);
    gf.close(std.testing.io);
    defer std.posix.munmap(gmap);
    var graph = try Graph.parse(gmap, gpa, &wz);
    defer graph.deinit();

    // 黄金数据
    const json_bytes = try dir.readFileAlloc(std.testing.io, json_path, gpa, .limited(1 << 20));
    defer gpa.free(json_bytes);
    const parsed = try std.json.parseFromSlice(std.json.Value, gpa, json_bytes, .{});
    defer parsed.deinit();
    const gfile = try dir.openFile(std.testing.io, bin_path, .{});
    const gmap2 = try std.posix.mmap(null, (try gfile.stat(std.testing.io)).size, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, gfile.handle, 0);
    gfile.close(std.testing.io);
    defer std.posix.munmap(gmap2);

    const sec = graph.section("encoder").?;
    const x_i = sec.inputIndex("x").?;
    const pl_i = sec.inputIndex("processed_lens").?;
    const enc_out_i = sec.tensorIndex("encoder_out").?;

    // 状态输入名 -> new_* 输出名映射（滚动）
    var max_mean_drift: f64 = 0;
    var min_cos_sim: f64 = 1.0;
    var tight_steps: usize = 0;
    var first_entry: ?std.json.ObjectMap.Entry = null;

    const root = parsed.value.object;
    var it = root.iterator();
    var steps_done: usize = 0;
    while (it.next()) |entry| {
        if (first_entry == null) first_entry = entry;
        const sections = entry.value_ptr.object;
        // fbank 黄金矩阵
        const fb_sec = sections.get("fbank").?.object;
        const fb_off: usize = @intCast(fb_sec.get("offset").?.integer);
        const fb_rows: usize = @intCast(fb_sec.get("shape").?.array.items[0].integer);
        const golden_fb = @as([*]align(1) const f32, @ptrCast(gmap2.ptr + fb_off))[0 .. fb_rows * 80];
        const eo_sec = sections.get("enc_out").?.object;
        const eo_off: usize = @intCast(eo_sec.get("offset").?.integer);
        const golden_eo = @as([*]align(1) const f32, @ptrCast(gmap2.ptr + eo_off))[0 .. 6 * 8 * 320];

        // 清零全部缓存输入
        for (sec.defs, 0..) |*d, ti| {
            if (d.src == .input and ti != x_i) {
                switch (sec.bufs[ti]) {
                    .f => |v| @memset(v, 0),
                    .i64v => |v| @memset(v, 0),
                    else => {},
                }
            }
        }
        sec.bufs[pl_i].i64v[0] = 0;

        const nsteps = @min(@as(usize, 6), (fb_rows - 45) / 32 + 1);
        var step: usize = 0;
        while (step < nsteps) : (step += 1) {
            // x = fbank[step*32 .. step*32+45]
            const xslice = golden_fb[step * 32 * 80 ..][0 .. 45 * 80];
            @memcpy(sec.bufs[x_i].f, xslice);
            try sec.run();
            // 对比 encoder_out：mean_abs、cosine similarity 与单步峰值包络
            const got = sec.bufs[enc_out_i].f;
            const want = golden_eo[step * 8 * 320 ..][0 .. 8 * 320];
            var dmax: f32 = 0;
            var dsum: f64 = 0;
            var dot: f64 = 0;
            var ng: f64 = 0;
            var nw: f64 = 0;
            for (got, want) |gv, wv| {
                dmax = @max(dmax, @abs(gv - wv));
                dsum += @abs(@as(f64, gv) - @as(f64, wv));
                dot += @as(f64, gv) * @as(f64, wv);
                ng += @as(f64, gv) * @as(f64, gv);
                nw += @as(f64, wv) * @as(f64, wv);
            }
            const dmean = dsum / @as(f64, @floatFromInt(got.len));
            const cos = dot / (@sqrt(ng) * @sqrt(nw));
            max_mean_drift = @max(max_mean_drift, dmean);
            min_cos_sim = @min(min_cos_sim, cos);
            if (dmax < 0.11) tight_steps += 1;
            // 滚动状态：new_* 输出 -> 去前缀输入
            var namebuf: [128]u8 = undefined;
            for (sec.defs, 0..) |*d, ti| {
                if (d.src != .input or ti == x_i or ti == pl_i) continue;
                if (d.name.len + 4 > namebuf.len) continue;
                @memcpy(namebuf[0..4], "new_");
                @memcpy(namebuf[4 .. 4 + d.name.len], d.name);
                const newname = namebuf[0 .. 4 + d.name.len];
                if (sec.tensorIndex(newname)) |oi| {
                    const dst = sec.bufs[ti];
                    const srcv = sec.bufs[oi];
                    switch (dst) {
                        .f => |v| @memcpy(v, srcv.f),
                        .i64v => |v| @memcpy(v, srcv.i64v),
                        else => {},
                    }
                }
            }
            // processed_lens
            if (sec.tensorIndex("new_processed_lens")) |oi| {
                sec.bufs[pl_i].i64v[0] = sec.bufs[oi].i64v[0];
            }
        }
        steps_done += nsteps;
    }
    std.debug.print("encoder golden: {d} rolling steps ({d}/{d} max<0.11), max_mean={d:.4}, min_cos={d:.5}\n", .{
        steps_done, tight_steps, steps_done, max_mean_drift, min_cos_sim,
    });
    try std.testing.expect(steps_done >= 12);
    try std.testing.expect(max_mean_drift < 0.09);
    try std.testing.expect(min_cos_sim > 0.998);

    // decoder：y=[-1,0] 确定性（XZW1 中 decoder 权重以 fp16 存储，固有精度 ~1e-3）
    const dsec = graph.section("decoder").?;
    const y_i = dsec.inputIndex("y").?;
    dsec.bufs[y_i].i64v[0] = -1;
    dsec.bufs[y_i].i64v[1] = 0;
    try dsec.run();
    const dec_out_i = dsec.tensorIndex("decoder_out").?;
    const got_dec = dsec.bufs[dec_out_i].f;
    // golden dec_out（两 wav 相同）：取第一条
    const first = first_entry.?;
    const do_sec = first.value_ptr.object.get("dec_out").?.object;
    const do_off: usize = @intCast(do_sec.get("offset").?.integer);
    const golden_dec = @as([*]align(1) const f32, @ptrCast(gmap2.ptr + do_off))[0..320];
    var ddec: f32 = 0;
    for (got_dec, golden_dec) |gv, wv| ddec = @max(ddec, @abs(gv - wv));
    std.debug.print("decoder drift (fp16 weights) = {e}\n", .{ddec});
    try std.testing.expect(ddec < 2e-3);

    // joiner：golden encoder_out[:,0,:] + golden decoder_out -> logits
    // （与 Python flatten_onnx 比特一致；相对 ORT ARM 近似倒数 DQL 差 ~0.0097 且 argmax 一致）
    const jsec = graph.section("joiner").?;
    const j_e_i = jsec.inputIndex("encoder_out").?;
    const j_d_i = jsec.inputIndex("decoder_out").?;
    {
        const eo_sec2 = first.value_ptr.object.get("enc_out").?.object;
        const eo_off2: usize = @intCast(eo_sec2.get("offset").?.integer);
        const g_eo = @as([*]align(1) const f32, @ptrCast(gmap2.ptr + eo_off2))[0..320];
        @memcpy(jsec.bufs[j_e_i].f, g_eo);
    }
    @memcpy(jsec.bufs[j_d_i].f, golden_dec[0..320]);
    try jsec.run();
    const lg_i = jsec.tensorIndex("logit").?;
    const got_lg = jsec.bufs[lg_i].f;
    const lg_sec = first.value_ptr.object.get("logits").?.object;
    const lg_off: usize = @intCast(lg_sec.get("offset").?.integer);
    const golden_lg = @as([*]align(1) const f32, @ptrCast(gmap2.ptr + lg_off))[0..263];
    var dlg: f32 = 0;
    var argmax_got: usize = 0;
    var argmax_want: usize = 0;
    for (got_lg, golden_lg, 0..) |gv, wv, idx| {
        dlg = @max(dlg, @abs(gv - wv));
        if (gv > got_lg[argmax_got]) argmax_got = idx;
        if (wv > golden_lg[argmax_want]) argmax_want = idx;
    }
    std.debug.print("joiner drift = {e}, argmax got={d} want={d}\n", .{ dlg, argmax_got, argmax_want });
    try std.testing.expect(dlg < 0.02);
    try std.testing.expectEqual(argmax_want, argmax_got);
}

// cache-bust: 数据文件非构建输入，需源变化触发重跑
