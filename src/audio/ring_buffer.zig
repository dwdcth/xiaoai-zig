//! SPSC 无锁字节环形缓冲。
//!
//! 用途：`arecord` 子进程读线程（唯一生产者）→ DSP/KWS 流水线线程（唯一消费者）。
//! 约束：
//!   - 容量必须为 2 的幂（用掩码取模，避免除法）。
//!   - 计数器用 u64：32 位 armv7 目标上 usize(u32) 计数在 ~47 分钟
//!     （1.5MB/s @ 48k/8ch/S32）就会回绕，u64 消除该隐患。
//!   - 零分配：后备缓冲由调用方提供（启动时一次性分配，之后绝不 malloc）。

const std = @import("std");

pub const Error = error{NotPowerOfTwo};

pub const RingBuffer = struct {
    buf: []u8,
    mask: usize,
    /// 消费者游标（只被消费者推进；用 usize + 无符号回绕差 tail -% head，兼顾 aarch64 与 32 位 arm 原子宽度）
    head: std.atomic.Value(usize) align(std.atomic.cache_line) = .init(0),
    /// 生产者游标（只被生产者推进）
    tail: std.atomic.Value(usize) align(std.atomic.cache_line) = .init(0),

    /// `backing.len` 必须是 2 的幂。
    pub fn init(backing: []u8) Error!RingBuffer {
        if (backing.len == 0 or (backing.len & (backing.len - 1)) != 0) {
            return Error.NotPowerOfTwo;
        }
        return .{ .buf = backing, .mask = backing.len - 1 };
    }

    /// 当前可写字节数（消费者视角之外的空闲空间；两侧皆可调）。
    /// 游标一律 atomic load（评审 P1-10：主循环与 ox 线程并发直读 .raw
    /// 是数据竞争）。head 先采样（游标单调）：writable 在生产者激进推进的
    /// 瞬间可能略微低估，钳到 0 不下溢。
    pub fn writable(self: *const RingBuffer) usize {
        const head = self.head.load(.monotonic);
        const tail = self.tail.load(.monotonic);
        const used = tail -% head;
        return if (used >= self.buf.len) 0 else self.buf.len - used;
    }

    /// 当前可读字节数（同上，atomic load；瞬时近似值，钳到缓冲容量防抢占撕裂）。
    pub fn readable(self: *const RingBuffer) usize {
        const head = self.head.load(.monotonic);
        const tail = self.tail.load(.monotonic);
        const used = tail -% head;
        return @min(used, self.buf.len);
    }

    /// 生产者写入：拷贝 `src` 中尽量多的字节，返回实际写入数。
    /// 单写者调用；发布用 release 保证消费者看到数据后才看到新 tail。
    pub fn write(self: *RingBuffer, src: []const u8) usize {
        const head = self.head.load(.acquire); // 最新消费者进度
        const used = self.tail.raw -% head;
        const free = self.buf.len - used;
        const n = @min(src.len, free);
        if (n == 0) return 0;

        const start: usize = self.tail.raw & self.mask;
        const first = @min(n, self.buf.len - start);
        @memcpy(self.buf[start .. start + first], src[0..first]);
        if (n > first) {
            @memcpy(self.buf[0 .. n - first], src[first..n]);
        }
        self.tail.store(self.tail.raw +% n, .release);
        return n;
    }

    /// 消费者读取：填充 `dst` 中尽量多的字节，返回实际读取数。
    /// 单读者调用；release 保证读完数据后才公布新 head（生产者据此复用空间）。
    pub fn read(self: *RingBuffer, dst: []u8) usize {
        const tail = self.tail.load(.acquire); // 最新生产者进度
        const avail = tail -% self.head.raw;
        const n = @min(dst.len, avail);
        if (n == 0) return 0;

        const start: usize = self.head.raw & self.mask;
        const first = @min(n, self.buf.len - start);
        @memcpy(dst[0..first], self.buf[start .. start + first]);
        if (n > first) {
            @memcpy(dst[first..n], self.buf[0 .. n - first]);
        }
        self.head.store(self.head.raw +% n, .release);
        return n;
    }
};

// ---------------------------------------------------------------------------
// 单元测试（native host）
// ---------------------------------------------------------------------------

test "init rejects non-power-of-two capacity" {
    var backing: [100]u8 = undefined;
    try std.testing.expectError(Error.NotPowerOfTwo, RingBuffer.init(&backing));
}

test "write then read roundtrip, no wraparound" {
    var backing: [64]u8 = undefined;
    var rb = try RingBuffer.init(&backing);

    const payload = "hello xiaoai-zig"; // 16 字节
    const written = rb.write(payload);
    try std.testing.expectEqual(@as(usize, 16), written);
    try std.testing.expectEqual(@as(usize, 16), rb.readable());
    try std.testing.expectEqual(@as(usize, 48), rb.writable());

    var out: [16]u8 = undefined;
    const read_n = rb.read(&out);
    try std.testing.expectEqual(@as(usize, 16), read_n);
    try std.testing.expectEqualStrings("hello xiaoai-zig", &out);
    try std.testing.expectEqual(@as(usize, 0), rb.readable());
    try std.testing.expectEqual(@as(usize, 64), rb.writable());
}

test "wraparound across buffer boundary preserves data" {
    var backing: [16]u8 = undefined;
    var rb = try RingBuffer.init(&backing);

    // 先填充 13 字节再读掉 13 字节，把生产者游标推到靠近末尾。
    _ = rb.write("0123456789abc");
    var scratch: [13]u8 = undefined;
    try std.testing.expectEqual(@as(usize, 13), rb.read(&scratch));

    // 现在写 10 字节，必然跨越缓冲末尾回绕。
    _ = rb.write("WXYZwxyz01");
    var out: [10]u8 = undefined;
    try std.testing.expectEqual(@as(usize, 10), rb.read(&out));
    try std.testing.expectEqualStrings("WXYZwxyz01", &out);
}

test "write caps at free space and read caps at available data" {
    var backing: [8]u8 = undefined;
    var rb = try RingBuffer.init(&backing);

    try std.testing.expectEqual(@as(usize, 8), rb.write("0123456789abcdef")); // 只能写 8
    try std.testing.expectEqual(@as(usize, 0), rb.writable());

    var out: [16]u8 = undefined;
    try std.testing.expectEqual(@as(usize, 8), rb.read(&out)); // 只能读 8
    try std.testing.expectEqualStrings("01234567", out[0..8]);
}

test "readable/writable 并发直读安全且静置守恒（P1-10 回归）" {
    // 生产/消费线程运转期间另一线程直读两个计数（旧 .raw 直读是数据
    // 竞争）；静置（join 后）严格守恒 readable + writable == 容量。
    var backing: [1024]u8 = undefined;
    var rb = try RingBuffer.init(&backing);

    var stop = std.atomic.Value(bool).init(false);
    const Worker = struct {
        fn run(r: *RingBuffer, stop_flag: *std.atomic.Value(bool)) void {
            var buf: [7]u8 = undefined;
            var n: usize = 0;
            while (n < 20000 and !stop_flag.load(.acquire)) : (n += 1) {
                _ = r.write(&buf);
                _ = r.read(&buf);
            }
        }
    };
    const t = try std.Thread.spawn(.{}, Worker.run, .{ &rb, &stop });
    var joined = false;
    // defer join：即使断言提前返回，也先停下并回收工作线程，防止栈释放后写坏后续测试
    defer if (!joined) {
        stop.store(true, .release);
        t.join();
    };
    var i: usize = 0;
    while (i < 20000) : (i += 1) {
        try std.testing.expect(rb.readable() <= backing.len);
        try std.testing.expect(rb.writable() <= backing.len);
    }
    stop.store(true, .release);
    t.join(); // 先停下再断言守恒（线程在跑时两计数是瞬时近似值）
    joined = true;
    try std.testing.expectEqual(backing.len, rb.readable() + rb.writable());
}

test "SPSC multithreaded hammering keeps every byte intact" {
    var backing: [1 << 14]u8 = undefined; // 16 KiB
    var rb = try RingBuffer.init(&backing);

    const total: usize = 1 << 20; // 1 MiB 总量，远大于缓冲 -> 反复回绕
    // 消费者提前退出（校验失败）时通知生产者停转，避免 join 挂死。
    var abort = std.atomic.Value(bool).init(false);

    const Producer = struct {
        fn run(r: *RingBuffer, stop: *std.atomic.Value(bool)) void {
            var prng = std.Random.DefaultPrng.init(0xC0FFEE);
            const rnd = prng.random();
            var sent: usize = 0;
            var next: u8 = 0;
            while (sent < total and !stop.load(.acquire)) {
                var chunk: [97]u8 = undefined; // 质数大小块，逼出各种错位
                const fill = rnd.intRangeAtMost(usize, 1, chunk.len);
                var v: u8 = next;
                for (chunk[0..fill]) |*b| {
                    b.* = v;
                    v +%= 1;
                }
                const n = r.write(chunk[0..fill]);
                // 关键：环形满时 write 只接受前 n 字节，未被接受的部分
                // 必须回退计数器，下轮重新生成，否则字节序列出现跳号。
                if (n > 0) {
                    sent += n;
                    next +%= @intCast(n);
                }
            }
        }
    };

    const Consumer = struct {
        fn run(r: *RingBuffer, stop: *std.atomic.Value(bool)) !void {
            defer stop.store(true, .release);
            var received: usize = 0;
            var expect: u8 = 0;
            while (received < total) {
                var chunk: [131]u8 = undefined;
                const n = r.read(&chunk);
                if (n > 0) {
                    for (chunk[0..n]) |b| {
                        try std.testing.expectEqual(expect, b);
                        expect +%= 1;
                    }
                    received += n;
                }
            }
        }
    };

    const t = try std.Thread.spawn(.{}, Producer.run, .{ &rb, &abort });
    // 生产者用线程跑；消费者在当前线程执行。
    // defer join 保证：即使消费侧校验失败提前退出，也先等生产者停下
    // （由 abort 标志触发），再离开测试作用域释放栈上缓冲。
    defer t.join();
    try Consumer.run(&rb, &abort);
}
