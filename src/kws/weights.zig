//! XZW1 权重包加载器：解析 tools/export_kws_weights.py 产出的平铺二进制。
//!
//! 布局（全部小端，64B 对齐）：
//!   [0..64)    Header: magic "XZW1" u16 ver u16 flags u32 n_records
//!              u32 names_bytes u64 payload_bytes u64 rsvd(截断到 64B)
//!   [64 .. 64+64n)  Record × n（56B 有效 + 填充）:
//!              u32 name_off u32 name_len u32 dtype u32 ndim
//!              [4]i32 dims u32×2 rsvd u64 offset u64 size
//!   名字表（64 对齐）→ payload（64 对齐）
//! 加载后零拷贝：find() 返回 payload 切片视图（生产环境 mmap，测试直接读文件）。

const std = @import("std");
pub const meta = @import("model_meta.zig");

pub const Error = error{ BadMagic, Malformed, NotFound, OutOfMemory };

pub const Header = struct {
    magic: [4]u8,
    version: u16,
    flags: u16,
    num_records: u32,
    names_bytes: u32,
    payload_bytes: u64,
};

pub const Record = struct {
    name: []const u8,
    dtype: meta.DType,
    ndim: u32,
    dims: [4]i32,
    offset: u64,
    size: u64,
};

pub const Weights = struct {
    blob: []const u8,
    header: Header,
    names: []const u8,
    payload: []const u8,
    records: []Record,
    arena: std.heap.ArenaAllocator,

    pub fn deinit(self: *Weights) void {
        self.arena.deinit();
    }

    /// `blob` 生命周期须覆盖 Weights（mmap 或调用方持有的内存）。
    pub fn parse(blob: []const u8, gpa: std.mem.Allocator) Error!Weights {
        if (blob.len < 64) return Error.Malformed;
        if (!std.mem.eql(u8, blob[0..4], "XZW1")) return Error.BadMagic;

        const header = Header{
            .magic = blob[0..4].*,
            .version = std.mem.readInt(u16, blob[4..6], .little),
            .flags = std.mem.readInt(u16, blob[6..8], .little),
            .num_records = std.mem.readInt(u32, blob[8..12], .little),
            .names_bytes = std.mem.readInt(u32, blob[12..16], .little),
            .payload_bytes = std.mem.readInt(u64, blob[16..24], .little),
        };

        var w = Weights{
            .blob = blob,
            .header = header,
            .names = undefined,
            .payload = undefined,
            .records = &.{},
            .arena = std.heap.ArenaAllocator.init(gpa),
        };
        errdefer w.arena.deinit();

        const n: usize = header.num_records;
        const names_start = 64 + 64 * n;
        if (names_start + header.names_bytes > blob.len) return Error.Malformed;
        w.names = blob[names_start .. names_start + header.names_bytes];

        const payload_start_raw = names_start + header.names_bytes;
        const pad = (64 - (payload_start_raw % 64)) % 64;
        const payload_start = payload_start_raw + pad;
        const payload_bytes: usize = @intCast(header.payload_bytes);
        if (payload_start + payload_bytes > blob.len) return Error.Malformed;
        w.payload = blob[payload_start .. payload_start + payload_bytes];

        w.records = try w.arena.allocator().alloc(Record, n);
        for (0..n) |i| {
            const base = 64 + i * 64;
            const noff = std.mem.readInt(u32, blob[base..][0..4], .little);
            const nlen = std.mem.readInt(u32, blob[base + 4 ..][0..4], .little);
            if (noff + nlen > w.names.len) return Error.Malformed;
            var dims: [4]i32 = undefined;
            for (0..4) |d| {
                dims[d] = std.mem.readInt(i32, blob[base + 16 + 4 * d ..][0..4], .little);
            }
            const dt_byte = blob[base + 8];
            const dtype: meta.DType = switch (dt_byte) {
                0 => .fp32,
                1 => .int8,
                2 => .fp16,
                3 => .pc_i8,
                else => return Error.Malformed,
            };
            w.records[i] = .{
                .name = w.names[noff .. noff + nlen],
                .dtype = dtype,
                .ndim = std.mem.readInt(u32, blob[base + 12 ..][0..4], .little),
                .dims = dims,
                .offset = std.mem.readInt(u64, blob[base + 40 ..][0..8], .little),
                .size = std.mem.readInt(u64, blob[base + 48 ..][0..8], .little),
            };
        }
        return w;
    }

    /// 按名查找（名字有序 -> 二分）。
    pub fn find(self: *const Weights, name: []const u8) ?Record {
        var lo: usize = 0;
        var hi: usize = self.records.len;
        while (lo < hi) {
            const mid = lo + (hi - lo) / 2;
            switch (std.mem.order(u8, self.records[mid].name, name)) {
                .eq => return self.records[mid],
                .lt => lo = mid + 1,
                .gt => hi = mid,
            }
        }
        return null;
    }

    /// 张量 payload 字节切片。
    pub fn bytes(self: *const Weights, rec: Record) []const u8 {
        return self.payload[@intCast(rec.offset)..][0..@intCast(rec.size)];
    }
};

// ---------------------------------------------------------------------------
// 单元测试（对照 comptime 清单 model_meta.zig 与磁盘上的真实打包文件）
// ---------------------------------------------------------------------------

test "parse XZW1 blob and cross-check against comptime manifest" {
    const path = "build/packed/kws_weights.bin";
    const dir = std.Io.Dir.cwd();
    dir.access(std.testing.io, path, .{}) catch return error.SkipZigTest;

    const file = try dir.openFile(std.testing.io, path, .{});
    defer file.close(std.testing.io);
    const size = (try file.stat(std.testing.io)).size;
    const mmap = try std.posix.mmap(null, size, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, file.handle, 0);
    defer std.posix.munmap(mmap);

    var w = try Weights.parse(mmap, std.testing.allocator);
    defer w.deinit();

    try std.testing.expectEqual(@as(u32, @intCast(meta.tensor_count)), w.header.num_records);

    // comptime 清单逐项对照：名字可查、dtype/ndim/dims/offset/size 完全一致
    for (meta.tensors) |t| {
        const rec = w.find(t.name) orelse {
            std.debug.print("missing tensor in blob: {s}\n", .{t.name});
            return error.NotFound;
        };
        try std.testing.expectEqual(t.dtype, rec.dtype);
        try std.testing.expectEqual(t.ndim, rec.ndim);
        try std.testing.expectEqualSlices(i32, &t.dims, &rec.dims);
        try std.testing.expectEqual(t.offset, rec.offset);
        try std.testing.expectEqual(t.size, rec.size);
        // payload 越界检查
        try std.testing.expect(rec.offset + rec.size <= w.payload.len);
    }

    // 抽查一个已知量化权重：payload 长度与 size 一致（dtype 已由清单校验覆盖）
    if (w.find("enc.encoder.encoders.0.layers.0.conv_module1.in_proj.q5115")) |rec| {
        try std.testing.expect(rec.dtype == .int8);
        try std.testing.expect(w.bytes(rec).len == rec.size);
    }
}

test "parse rejects garbage with BadMagic" {
    var junk: [256]u8 = @splat(0xAA);
    try std.testing.expectError(Error.BadMagic, Weights.parse(&junk, std.testing.allocator));
}
