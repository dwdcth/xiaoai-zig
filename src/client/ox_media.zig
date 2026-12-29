//! open-xiaoai 媒体桥（Round 2 任务书 §4/§5/§7）。
//!
//!   - `PlayFrameQueue`：play 下行丢帧队列（audit §3.3 行 195：100 深度 channel
//!     缓冲语义——满了直接丢帧，不阻塞读循环；**不改 AplayPlayer 本体**）
//!   - `RecordUplink`：record 上行分块桥（audit §3.2 行 183-185：16k S16 累积
//!     到 `buffer_size × bytesPerFrame = 1280 样本 × 2B = 2560B`（80ms）才发一帧，
//!     裸格式 Stream 由 open_xiaoai.encodeStreamJson / ox_conn.sendStreamPcm 发送）
//!   - `parseMuteStat` / `PlayingMonitor`：playing 状态轮询解析（audit §4.3 行 249：
//!     `mphelper mute_stat` stdout 含 "1"→Playing、"2"→Paused、否则 Idle；
//!     只在变化时上报，200ms 节律由调用方驱动）

const std = @import("std");
const builtin = @import("builtin");
const ox = @import("open_xiaoai.zig");

comptime {
    // LX06（ARM LE）与全部宿主平台均小端；大端目标需补样本翻转
    if (builtin.cpu.arch.endian() != .little) @compileError("RecordUplink 仅支持小端目标");
}

// ---------------------------------------------------------------------------
// 4. play 下行丢帧队列（100 槽语义，audit §3.3）
// ---------------------------------------------------------------------------

pub const PLAY_QUEUE_DEPTH: usize = 100;

/// 下行 PCM 帧环形队列：满则丢弃（audit §3.3「满了直接丢帧」）。
/// 每帧是 gpa 深拷贝，pop 出的切片由消费方写入播放管道后 free。
pub const PlayFrameQueue = struct {
    slots: [PLAY_QUEUE_DEPTH]?[]u8 = @splat(null),
    head: usize = 0,
    count: usize = 0,
    dropped: u64 = 0,
    pushed: u64 = 0,
    popped: u64 = 0,

    /// 入队一帧；队列满时丢弃并返回 false（不覆盖、不阻塞）。
    pub fn push(self: *PlayFrameQueue, gpa: std.mem.Allocator, pcm: []const u8) !bool {
        self.pushed += 1;
        if (self.count == PLAY_QUEUE_DEPTH) {
            self.dropped += 1;
            return false;
        }
        const copy = try gpa.dupe(u8, pcm);
        const tail = (self.head + self.count) % PLAY_QUEUE_DEPTH;
        self.slots[tail] = copy;
        self.count += 1;
        return true;
    }

    /// 出队一帧（调用方负责 free 返回切片）。
    pub fn pop(self: *PlayFrameQueue) ?[]u8 {
        if (self.count == 0) return null;
        const frame = self.slots[self.head];
        self.slots[self.head] = null;
        self.head = (self.head + 1) % PLAY_QUEUE_DEPTH;
        self.count -= 1;
        self.popped += 1;
        return frame;
    }

    pub fn len(self: *const PlayFrameQueue) usize {
        return self.count;
    }

    pub fn deinit(self: *PlayFrameQueue, gpa: std.mem.Allocator) void {
        while (self.pop()) |frame| gpa.free(frame);
        self.* = .{};
    }
};

// ---------------------------------------------------------------------------
// 5. record 上行桥：1280 样本（80ms）分块（audit §3.2）
// ---------------------------------------------------------------------------

/// 默认配置下 1280 帧 × 2 字节 = 2560 字节/帧 ≈ 80ms@16kHz（audit §3.2 行 184）。
pub const RECORD_CHUNK_BYTES: usize = 2560;

/// 累积 S16 样本流，满 2560B（1280 样本）自动成帧交给 `emit`。
/// 主循环把 kws_mono（16k 单声道 S16）逐轮喂入即可。
pub const RecordUplink = struct {
    acc: [RECORD_CHUNK_BYTES]u8 = undefined,
    acc_len: usize = 0,
    frames_emitted: u64 = 0,
    /// 发生过分块时 emit 的帧数（测试观察）。
    last_emit_count: usize = 0,

    /// 喂入一段 S16LE 样本（小端就地转字节），成帧时以 `emit(ctx, frame)`
    /// 回调发出（frame 是 2560B 稳定视图，emit 内须同步消费完）。
    pub fn pushSamples(
        self: *RecordUplink,
        samples: []const i16,
        ctx: anytype,
        comptime emit: fn (@TypeOf(ctx), frame: *const [RECORD_CHUNK_BYTES]u8) void,
    ) usize {
        const bytes = std.mem.sliceAsBytes(samples);
        const emitted = self.appendBytes(bytes, ctx, emit);
        self.last_emit_count = emitted;
        return emitted;
    }

    fn appendBytes(
        self: *RecordUplink,
        bytes: []const u8,
        ctx: anytype,
        comptime emit: fn (@TypeOf(ctx), frame: *const [RECORD_CHUNK_BYTES]u8) void,
    ) usize {
        var emitted: usize = 0;
        var rest = bytes;
        while (rest.len > 0) {
            const take = @min(rest.len, self.acc.len - self.acc_len);
            @memcpy(self.acc[self.acc_len..][0..take], rest[0..take]);
            self.acc_len += take;
            rest = rest[take..];
            if (self.acc_len == self.acc.len) {
                emit(ctx, &self.acc);
                self.acc_len = 0;
                self.frames_emitted += 1;
                emitted += 1;
            }
        }
        return emitted;
    }

    /// 尾帧冲刷（stop_recording 时；不足 2560B 也发出）。
    /// 无残余返回 0。
    pub fn flush(
        self: *RecordUplink,
        ctx: anytype,
        comptime emit: fn (@TypeOf(ctx), frame: []const u8) void,
    ) usize {
        if (self.acc_len == 0) return 0;
        emit(ctx, self.acc[0..self.acc_len]);
        self.acc_len = 0;
        self.frames_emitted += 1;
        return 1;
    }
};

// ---------------------------------------------------------------------------
// 7. playing 状态轮询（audit §4.3）
// ---------------------------------------------------------------------------

/// `mphelper mute_stat` stdout 解析：取首个非空行，严格匹配 `"1"`→Playing、`"2"`→Paused、其余 Idle
/// （避免错误信息如 `"err=12"` 被子串误判为 Playing）。
pub fn parseMuteStat(stdout: []const u8) ox.PlayingState {
    var lines = std.mem.splitScalar(u8, stdout, '\n');
    while (lines.next()) |raw| {
        const line = std.mem.trim(u8, raw, " \t\r");
        if (line.len == 0) continue;
        if (std.mem.eql(u8, line, "1")) return .Playing;
        if (std.mem.eql(u8, line, "2")) return .Paused;
        return .Idle;
    }
    return .Idle;
}

/// 变化边沿检测器：只在状态变化时返回新状态（audit §4.3「只在变化时上报」；
/// 200ms 轮询节律由调用方驱动）。
pub const PlayingMonitor = struct {
    last: ?ox.PlayingState = null,
    changes: u64 = 0,

    pub fn observe(self: *PlayingMonitor, stdout: []const u8) ?ox.PlayingState {
        const st = parseMuteStat(stdout);
        if (self.last == null or self.last.? != st) {
            self.last = st;
            self.changes += 1;
            return st;
        }
        return null;
    }

    pub fn state(self: *const PlayingMonitor) ?ox.PlayingState {
        return self.last;
    }
};

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "PlayFrameQueue：FIFO 顺序、100 槽满丢弃、计数正确" {
    const gpa = std.testing.allocator;
    var q = PlayFrameQueue{};
    defer q.deinit(gpa);

    // 100 槽全进
    var payload: [16]u8 = undefined;
    for (0..100) |i| {
        @memset(&payload, @intCast(i % 251));
        payload[0] = @intCast(i); // 首字节序号
        try std.testing.expect(try q.push(gpa, &payload));
    }
    try std.testing.expectEqual(@as(usize, 100), q.len());

    // 第 101~105 帧被丢弃
    for (0..5) |_| {
        try std.testing.expect(!try q.push(gpa, &payload));
    }
    try std.testing.expectEqual(@as(u64, 5), q.dropped);
    try std.testing.expectEqual(@as(usize, 100), q.len());

    // FIFO：首字节序号 0..99
    for (0..100) |i| {
        const f = q.pop().?;
        defer gpa.free(f);
        try std.testing.expectEqual(@as(u8, @intCast(i)), f[0]);
    }
    try std.testing.expectEqual(@as(?[]u8, null), q.pop());
    try std.testing.expectEqual(@as(u64, 100), q.popped);

    // 腾出空间后可再进
    try std.testing.expect(try q.push(gpa, "abc"));
    q.deinit(gpa);
}

test "RecordUplink：1280 样本整块成帧、跨轮累积、尾帧冲刷" {
    const Capture = struct {
        frames: usize = 0,
        frame_bytes: usize = 0,
        partial_lens: std.ArrayList(usize) = .empty,
        total: usize = 0,

        fn onFrame(self: *@This(), frame: *const [RECORD_CHUNK_BYTES]u8) void {
            self.frames += 1;
            self.frame_bytes += frame.len;
            self.total += frame.len;
        }
        fn onPartial(self: *@This(), frame: []const u8) void {
            self.partial_lens.append(std.testing.allocator, frame.len) catch {};
            self.total += frame.len;
        }
    };
    var cap = Capture{};
    defer cap.partial_lens.deinit(std.testing.allocator);

    var up = RecordUplink{};

    // 1) 整块：恰好 1280 样本 → 1 帧
    var buf1: [1280]i16 = undefined;
    @memset(&buf1, 0x0101);
    try std.testing.expectEqual(@as(usize, 1), up.pushSamples(&buf1, &cap, Capture.onFrame));
    try std.testing.expectEqual(@as(usize, 0), up.acc_len);

    // 2) 跨轮：500 + 780 = 1280 → 1 帧（第二轮末尾恰好）
    var buf2: [500]i16 = undefined;
    var buf3: [780]i16 = undefined;
    try std.testing.expectEqual(@as(usize, 0), up.pushSamples(&buf2, &cap, Capture.onFrame));
    try std.testing.expectEqual(@as(usize, 500 * 2), up.acc_len);
    try std.testing.expectEqual(@as(usize, 1), up.pushSamples(&buf3, &cap, Capture.onFrame));
    try std.testing.expectEqual(@as(usize, 0), up.acc_len);

    // 3) 超量：3000 样本 = 6000B → 2 帧余 880B
    var buf4: [3000]i16 = undefined;
    try std.testing.expectEqual(@as(usize, 2), up.pushSamples(&buf4, &cap, Capture.onFrame));
    try std.testing.expectEqual(@as(usize, 6000 - 2 * RECORD_CHUNK_BYTES), up.acc_len);

    // 4) 尾帧冲 flush（880B 一段）+ 空冲刷
    try std.testing.expectEqual(@as(usize, 1), up.flush(&cap, Capture.onPartial));
    try std.testing.expectEqual(@as(usize, 0), up.flush(&cap, Capture.onPartial));
    try std.testing.expectEqual(@as(usize, 1), cap.partial_lens.items.len);
    try std.testing.expectEqual(@as(usize, 880), cap.partial_lens.items[0]);

    // 整帧 4（1+1+2）+ 尾帧 1
    try std.testing.expectEqual(@as(u64, 5), up.frames_emitted);
    // 总字节守恒：(1280 + 1280 + 3000) 样本 × 2B = 11120
    try std.testing.expectEqual(@as(usize, 11120), cap.total);
}

test "parseMuteStat 三态与 PlayingMonitor 变化边沿" {
    try std.testing.expectEqual(ox.PlayingState.Playing, parseMuteStat("1\n"));
    try std.testing.expectEqual(ox.PlayingState.Paused, parseMuteStat("2"));
    try std.testing.expectEqual(ox.PlayingState.Idle, parseMuteStat(""));
    try std.testing.expectEqual(ox.PlayingState.Idle, parseMuteStat("other"));
    try std.testing.expectEqual(ox.PlayingState.Idle, parseMuteStat("err=12\n"));
    try std.testing.expectEqual(ox.PlayingState.Idle, parseMuteStat("mphelper: error 1"));
    try std.testing.expectEqual(ox.PlayingState.Playing, parseMuteStat("  \n 1 \r\n"));

    var m = PlayingMonitor{};
    try std.testing.expectEqual(ox.PlayingState.Playing, m.observe("1").?);
    try std.testing.expectEqual(@as(u64, 1), m.changes);
    var m2 = PlayingMonitor{};
    try std.testing.expectEqual(ox.PlayingState.Playing, m2.observe("1").?);
    try std.testing.expectEqual(@as(?ox.PlayingState, null), m2.observe("1")); // 不变不上报
    try std.testing.expectEqual(@as(?ox.PlayingState, null), m2.observe("1"));
    try std.testing.expectEqual(ox.PlayingState.Paused, m2.observe("2").?);
    try std.testing.expectEqual(ox.PlayingState.Idle, m2.observe("").?);
    try std.testing.expectEqual(@as(?ox.PlayingState, null), m2.observe(""));
    try std.testing.expectEqual(@as(u64, 3), m2.changes);
}
