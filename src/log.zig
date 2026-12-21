//! 极简无锁 stderr 日志输出（规避 std.debug.print 拉入 18.2 KB std.Progress.global_progress）。

const std = @import("std");
const builtin = @import("builtin");

pub fn writeRaw(bytes: []const u8) void {
    if (builtin.is_test or builtin.os.tag != .linux) {
        std.debug.print("{s}", .{bytes});
        return;
    }
    var pos: usize = 0;
    while (pos < bytes.len) {
        const rc = std.os.linux.write(2, bytes[pos..].ptr, bytes.len - pos);
        const s: isize = @bitCast(rc);
        if (s <= 0) break;
        pos += @intCast(s);
    }
}

pub fn print(comptime fmt: []const u8, args: anytype) void {
    if (builtin.is_test or builtin.os.tag != .linux) {
        std.debug.print(fmt, args);
        return;
    }
    var buf: [512]u8 = undefined;
    const msg = std.fmt.bufPrint(&buf, fmt, args) catch |err| switch (err) {
        error.NoSpaceLeft => buf[0..],
    };
    writeRaw(msg);
}
