//! 固定形状 4D 张量工具：维度、步进、ONNX 多向广播。
//!
//! 约定：dims 右填充 1（[M,K] -> {1,1,M,K}；[B,M,K] -> {B,1,M,K}）。
//! 广播维（自身 1 且输出非 1）步长置 0 —— 迭代时天然重复取同一元素。

const std = @import("std");

pub const Dims = [4]u32;

pub fn numel(d: Dims) usize {
    return @as(usize, d[0]) * d[1] * d[2] * d[3];
}

pub fn fromSlice(s: []const u32) Dims {
    var d: Dims = .{ 1, 1, 1, 1 };
    for (s, 0..) |v, i| {
        if (i < 4) d[i] = if (v == 0) 1 else v;
    }
    return d;
}

pub fn eq(a: Dims, b: Dims) bool {
    return std.mem.eql(u32, &a, &b);
}

/// 行主序步长（dims 全部 >= 1）。
pub fn strides(d: Dims) [4]usize {
    var st: [4]usize = .{ 1, 1, 1, 1 };
    st[3] = 1;
    st[2] = d[3];
    st[1] = d[2] * d[3];
    st[0] = d[1] * d[2] * d[3];
    return st;
}

/// ONNX 多向广播输出形状。
pub fn bcastOut(a: Dims, b: Dims) Dims {
    var o: Dims = undefined;
    for (0..4) |k| {
        o[k] = if (a[k] == b[k] or b[k] == 1) a[k] else b[k];
    }
    return o;
}

/// 广播步长：self[k]==1 且 out[k]!=1 → 0（重复取）。
pub fn bcastStrides(self: Dims, out: Dims) [4]usize {
    var st = strides(self);
    for (0..4) |k| {
        if (self[k] == 1 and out[k] != 1) st[k] = 0;
    }
    return st;
}

/// 沿 out 形状迭代，回调收 (线性输出索引, 索引各维)。
pub fn iterOut(out: Dims, ctx: anytype, comptime f: fn (@TypeOf(ctx), usize, [4]usize) void) void {
    const st = strides(out);
    var idx: [4]usize = .{ 0, 0, 0, 0 };
    var i: usize = 0;
    const n = numel(out);
    while (i < n) : (i += 1) {
        f(ctx, i, idx);
        // 最后一维递增进位
        var k: usize = 4;
        while (k > 0) {
            k -= 1;
            idx[k] += 1;
            if (idx[k] < out[k]) break;
            idx[k] = 0;
        }
        _ = st;
    }
}

pub fn linearIdx(idx: [4]usize, st: [4]usize) usize {
    return idx[0] * st[0] + idx[1] * st[1] + idx[2] * st[2] + idx[3] * st[3];
}

test "broadcast strides for bias add" {
    const a: Dims = .{ 1, 8, 128, 1 };
    const b: Dims = .{ 1, 1, 128, 1 };
    const out = bcastOut(a, b);
    const sb = bcastStrides(b, out);
    // b 沿 T 维广播：步长0
    try std.testing.expectEqual(@as(usize, 0), sb[1]);
}

test "broadcast mismatched trailing dims" {
    const c: Dims = .{ 16, 1, 97, 1 };
    const d: Dims = .{ 1, 1, 1, 4 };
    const out = bcastOut(c, d);
    try std.testing.expectEqual(Dims{ 16, 1, 97, 4 }, out);
}
