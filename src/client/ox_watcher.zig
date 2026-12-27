//! open-xiaoai 日志监视器（Round 2 任务书 §6）。
//!
//! 通用 `FileTail`：复制 NativeWakeMonitor（system/lx06.zig:227）的轮转追踪
//! （头 64B 指纹代替 statx inode，Linux 4.9 兼容）+ 首次打开跳到文件尾 +
//! 部分行缓冲模式；不同点是按行回调而非内嵌分类逻辑。
//!
//! 两份业务监视器：
//!   - `KwsLogMonitor`（audit §4.1）：`/tmp/open-xiaoai/kws.log`，行格式
//!     `<时间戳数字>@<唤醒词>`；时间戳相同去重；`__STARTED__` 为服务启动标记
//!   - `InstructionMonitor`（audit §4.2）：`/tmp/mico_aivs_lab/instruction.log`；
//!     只把 `namespace=SpeechRecognizer`（忽略大小写）且 `name=RecognizeResult`
//!     且 `is_final=true` 的行发成 `{"NewLine":"<整行原文>"}`（服务端按此形态
//!     解析，audit §4.2 行 244「最简且被所有版本服务端接受」）

const std = @import("std");
const lx06 = @import("../system/lx06.zig");

// ---------------------------------------------------------------------------
// 通用 FileTail
// ---------------------------------------------------------------------------

pub const FileTail = struct {
    path: []const u8,
    /// 旧文件前缀快照（≤64B）。追加只动尾部、前缀不变；截断/轮转重写会
    /// 改写前缀。比 NativeWakeMonitor 的「头 64B hash」多容忍**小文件追加**
    /// （hash 在文件 <64B 时追加必变，会误判轮转、重放全文件）。
    prefix_buf: [64]u8 = undefined,
    prefix_len: usize = 0,
    offset: u64 = 0,
    initialized: bool = false,
    partial: [8192]u8 = undefined,
    partial_len: usize = 0,

    pub fn init(path: []const u8) FileTail {
        return .{ .path = path };
    }

    /// 轮询一次：新完整行逐条回调 `onLine(ctx, line)`（line 是 partial 缓冲
    /// 视图，回调内须同步消费完）。轮转（truncate/前缀改写）自动从头追。
    pub fn pollLines(
        self: *FileTail,
        io: std.Io,
        ctx: anytype,
        comptime onLine: fn (@TypeOf(ctx), line: []const u8) void,
    ) void {
        const dir = std.Io.Dir.cwd();
        const file = dir.openFile(io, self.path, .{}) catch return;
        defer file.close(io);
        const size = lx06.NativeWakeMonitor.fileSizeCompat(io, file) catch return;

        var head_buf: [64]u8 = undefined;
        const head_n = if (size > 0) (file.readPositionalAll(io, &head_buf, 0) catch 0) else 0;

        if (!self.initialized) {
            // 首次成功打开：记录前缀快照 + 跳到文件尾（tail 语义，audit §4.1 行 224）
            const plen = @min(head_n, self.prefix_buf.len);
            @memcpy(self.prefix_buf[0..plen], head_buf[0..plen]);
            self.prefix_len = plen;
            self.offset = size;
            self.initialized = true;
            return;
        }
        // 轮转/截断判定：文件变短，或旧前缀被改写（截断后重写为同长度也命中）
        var rotated = size < self.offset;
        if (!rotated and self.prefix_len > 0 and size > 0) {
            const cmp_len = @min(self.prefix_len, head_n);
            if (cmp_len > 0 and !std.mem.eql(u8, head_buf[0..cmp_len], self.prefix_buf[0..cmp_len])) {
                rotated = true;
            }
        }
        if (rotated) {
            // 文件轮转或被截断（audit §4.2 行 245：支持 rotation/truncate 重开）
            const plen = @min(head_n, self.prefix_buf.len);
            @memcpy(self.prefix_buf[0..plen], head_buf[0..plen]);
            self.prefix_len = plen;
            self.offset = 0;
            self.partial_len = 0;
        }
        if (size == self.offset) return;

        var buf: [4096]u8 = undefined;
        while (self.offset < size) {
            const n = file.readPositionalAll(io, &buf, self.offset) catch break;
            if (n == 0) break;
            self.offset += n;
            for (buf[0..n]) |ch| {
                if (ch == '\n') {
                    onLine(ctx, self.partial[0..self.partial_len]);
                    self.partial_len = 0;
                } else if (self.partial_len < self.partial.len) {
                    self.partial[self.partial_len] = ch;
                    self.partial_len += 1;
                }
            }
        }
        // 前缀快照推进（文件长大后重新截取当前头 64B，保持对后续改写敏感）
        const new_plen = @min(head_n, self.prefix_buf.len);
        if (new_plen > self.prefix_len) {
            @memcpy(self.prefix_buf[0..new_plen], head_buf[0..new_plen]);
            self.prefix_len = new_plen;
        }
    }
};

// ---------------------------------------------------------------------------
// KWS 唤醒日志监视器（audit §4.1）
// ---------------------------------------------------------------------------

pub const KwsLogMonitor = struct {
    /// 同轮多命中小队列深度（评审 P1-8：单暂存槽在同轮多条命中时丢行）。
    pub const PENDING_SLOTS: usize = 8;

    tail: FileTail,
    last_ts: [24]u8 = undefined,
    last_ts_len: usize = 0,
    kw_buf: [64]u8 = undefined,
    kw_len: usize = 0,
    /// 未上报命中小队列（FIFO；一轮 poll 只返回一个，其余留到后续轮次）。
    pending_kw_bufs: [PENDING_SLOTS][64]u8 = undefined,
    pending_kw_lens: [PENDING_SLOTS]usize = @splat(0),
    pending_head: usize = 0,
    pending_count: usize = 0,
    /// 队列满后丢弃计数（测试观察）。
    pending_dropped: u64 = 0,
    /// 去重计数（测试观察）。
    deduped: u64 = 0,

    pub fn init(path: []const u8) KwsLogMonitor {
        return .{ .tail = FileTail.init(path) };
    }

    /// 解析一行 `ts@kw`：有效新唤醒返回关键词视图（指向 kw_buf，下次 poll 失效）；
    /// `__STARTED__`（服务启动标记）、同时间戳重复、格式不符均返回 null。
    pub fn feedLine(self: *KwsLogMonitor, line: []const u8) ?[]const u8 {
        const trimmed = std.mem.trim(u8, line, " \t\r");
        if (trimmed.len == 0) return null;
        if (std.mem.eql(u8, trimmed, "__STARTED__")) return null; // audit §4.1 行 224
        const at = std.mem.indexOfScalar(u8, trimmed, '@') orelse return null;
        const ts = trimmed[0..at];
        if (ts.len == 0 or ts.len > self.last_ts.len) return null;
        // 时间戳须为数字（audit §4.1「<时间戳数字>@<唤醒词>」）
        for (ts) |c| {
            if (c < '0' or c > '9') return null;
        }
        if (self.last_ts_len == ts.len and std.mem.eql(u8, ts, self.last_ts[0..self.last_ts_len])) {
            self.deduped += 1; // 同时间戳去重（audit §4.1 行 224）
            return null;
        }
        @memcpy(self.last_ts[0..ts.len], ts);
        self.last_ts_len = ts.len;
        const kw = trimmed[at + 1 ..];
        const n = @min(kw.len, self.kw_buf.len);
        @memcpy(self.kw_buf[0..n], kw[0..n]);
        self.kw_len = n;
        return self.kw_buf[0..self.kw_len];
    }

    /// 轮询一次文件；有未上报命中时返回关键词视图（一轮一个，不丢行）。
    pub fn poll(self: *KwsLogMonitor, io: std.Io) ?[]const u8 {
        // 先吐出队列头部
        if (self.pending_count > 0) {
            const n = self.pending_kw_lens[self.pending_head];
            @memcpy(self.kw_buf[0..n], self.pending_kw_bufs[self.pending_head][0..n]);
            self.kw_len = n;
            self.pending_kw_lens[self.pending_head] = 0;
            self.pending_head = (self.pending_head + 1) % PENDING_SLOTS;
            self.pending_count -= 1;
            return self.kw_buf[0..self.kw_len];
        }
        const Ctx = struct {
            mon: *KwsLogMonitor,
            fn onLine(c: @This(), line: []const u8) void {
                if (c.mon.feedLine(line)) |kw| c.mon.enqueuePending(kw);
            }
        };
        self.tail.pollLines(io, Ctx{ .mon = self }, Ctx.onLine);
        if (self.pending_count > 0) {
            const n = self.pending_kw_lens[self.pending_head];
            @memcpy(self.kw_buf[0..n], self.pending_kw_bufs[self.pending_head][0..n]);
            self.kw_len = n;
            self.pending_kw_lens[self.pending_head] = 0;
            self.pending_head = (self.pending_head + 1) % PENDING_SLOTS;
            self.pending_count -= 1;
            return self.kw_buf[0..self.kw_len];
        }
        return null;
    }

    fn enqueuePending(self: *KwsLogMonitor, kw: []const u8) void {
        if (self.pending_count >= PENDING_SLOTS) {
            self.pending_dropped += 1;
            return;
        }
        const tail = (self.pending_head + self.pending_count) % PENDING_SLOTS;
        const n = @min(kw.len, self.pending_kw_bufs[tail].len);
        @memcpy(self.pending_kw_bufs[tail][0..n], kw[0..n]);
        self.pending_kw_lens[tail] = n;
        self.pending_count += 1;
    }
};

// ---------------------------------------------------------------------------
// 指令日志监视器（audit §4.2）
// ---------------------------------------------------------------------------

pub const InstructionMonitor = struct {
    /// 同轮多命中小队列深度（评审 P1-8：单暂存槽同轮多条最终识别行会丢行）。
    pub const PENDING_SLOTS: usize = 8;

    tail: FileTail,
    gpa: std.mem.Allocator,
    line_buf: [4096]u8 = undefined,
    line_len: usize = 0,
    /// 未上报命中行小队列（FIFO；一轮 poll 返回一个，不丢行）。
    pending_bufs: [PENDING_SLOTS][4096]u8 = undefined,
    pending_lens: [PENDING_SLOTS]usize = @splat(0),
    pending_head: usize = 0,
    pending_count: usize = 0,
    /// 队列满后丢弃计数（测试观察）。
    pending_dropped: u64 = 0,
    lines_seen: u64 = 0,
    lines_matched: u64 = 0,

    pub fn init(path: []const u8, gpa: std.mem.Allocator) InstructionMonitor {
        return .{ .tail = FileTail.init(path), .gpa = gpa };
    }

    /// 就地初始化（消除 ~45 KiB 按值返回栈拷贝）。
    pub fn initInPlace(self: *InstructionMonitor, path: []const u8, gpa: std.mem.Allocator) void {
        self.tail = FileTail.init(path);
        self.gpa = gpa;
        self.line_len = 0;
        @memset(&self.pending_lens, 0);
        self.pending_head = 0;
        self.pending_count = 0;
        self.pending_dropped = 0;
        self.lines_seen = 0;
        self.lines_matched = 0;
    }

    /// 判定固件识别日志行是否为最终识别结果（audit §4.2 行 243）：
    /// `header.namespace == "SpeechRecognizer"`（忽略大小写）且
    /// `header.name == "RecognizeResult"` 且 `payload.is_final == true`。
    ///
    /// std.json 结构化判定（评审 P1-8）：旧全文子串搜索会把**正文里**
    /// 含 "true"/"is_final" 字样的行误判为最终识别结果。
    pub fn isFinalInstructionLine(gpa: std.mem.Allocator, line: []const u8) bool {
        const parsed = std.json.parseFromSlice(std.json.Value, gpa, line, .{}) catch return false;
        defer parsed.deinit();
        if (parsed.value != .object) return false;
        const header_val = parsed.value.object.get("header") orelse return false;
        if (header_val != .object) return false;
        const header = header_val.object;
        const ns = header.get("namespace") orelse return false;
        if (ns != .string) return false;
        if (!std.ascii.eqlIgnoreCase(ns.string, "SpeechRecognizer")) return false;
        const name = header.get("name") orelse return false;
        if (name != .string or !std.mem.eql(u8, name.string, "RecognizeResult")) return false;
        const payload_val = parsed.value.object.get("payload") orelse return false;
        if (payload_val != .object) return false;
        const is_final = payload_val.object.get("is_final") orelse return false;
        if (is_final != .bool or !is_final.bool) return false;
        return true;
    }

    /// 轮询一次文件；命中最终识别行返回**整行原文**视图（指向 line_buf，
    /// 下次 poll 失效），供 `newLineDataJson` 组装 Event。一轮只返回一个，
    /// 其余命中行入小队列留待后续轮次——不丢行。
    pub fn poll(self: *InstructionMonitor, io: std.Io) ?[]const u8 {
        if (self.pending_count > 0) {
            const n = self.pending_lens[self.pending_head];
            @memcpy(self.line_buf[0..n], self.pending_bufs[self.pending_head][0..n]);
            self.line_len = n;
            self.pending_lens[self.pending_head] = 0;
            self.pending_head = (self.pending_head + 1) % PENDING_SLOTS;
            self.pending_count -= 1;
            return self.line_buf[0..self.line_len];
        }
        const Ctx = struct {
            mon: *InstructionMonitor,
            fn onLine(c: @This(), line: []const u8) void {
                c.mon.lines_seen += 1;
                if (!isFinalInstructionLine(c.mon.gpa, line)) return;
                c.mon.lines_matched += 1;
                c.mon.enqueuePending(line);
            }
        };
        self.tail.pollLines(io, Ctx{ .mon = self }, Ctx.onLine);
        if (self.pending_count > 0) {
            const n = self.pending_lens[self.pending_head];
            @memcpy(self.line_buf[0..n], self.pending_bufs[self.pending_head][0..n]);
            self.line_len = n;
            self.pending_lens[self.pending_head] = 0;
            self.pending_head = (self.pending_head + 1) % PENDING_SLOTS;
            self.pending_count -= 1;
            return self.line_buf[0..self.line_len];
        }
        return null;
    }

    fn enqueuePending(self: *InstructionMonitor, line: []const u8) void {
        if (self.pending_count >= PENDING_SLOTS) {
            self.pending_dropped += 1;
            return;
        }
        const tail = (self.pending_head + self.pending_count) % PENDING_SLOTS;
        const n = @min(line.len, self.pending_bufs[tail].len);
        @memcpy(self.pending_bufs[tail][0..n], line[0..n]);
        self.pending_lens[tail] = n;
        self.pending_count += 1;
    }
};

/// 从 instruction.log 行 JSON 提取识别文本（payload.results[0].text），
/// 供 `-switch` 切换词在**识别文本**而非整行原始 JSON 上匹配（评审 P1-7）。
/// 解析失败或缺失返回 null（调用方回落整行匹配）。
pub fn extractInstructionText(line: []const u8, gpa: std.mem.Allocator, out: []u8) ?[]const u8 {
    const parsed = std.json.parseFromSlice(std.json.Value, gpa, line, .{}) catch return null;
    defer parsed.deinit();
    if (parsed.value != .object) return null;
    const payload_val = parsed.value.object.get("payload") orelse return null;
    if (payload_val != .object) return null;
    const results = payload_val.object.get("results") orelse return null;
    if (results != .array or results.array.items.len == 0) return null;
    const first = results.array.items[0];
    if (first != .object) return null;
    const text = first.object.get("text") orelse return null;
    if (text != .string) return null;
    const n = @min(text.string.len, out.len);
    @memcpy(out[0..n], text.string[0..n]);
    return out[0..n];
}

/// 组装 Event 的 data JSON：`{"NewLine":"<整行原文>"}`（audit §4.2 行 237；
/// 行内引号/反斜杠/控制字符按 JSON 转义）。
/// 空间不足时截断，但**只按 UTF-8 码点边界截**且保证输出是合法 JSON
/// （评审 P1-8：按字节硬切会把多字节汉字切成残字节，破坏对端解码）。
pub fn newLineDataJson(line: []const u8, out: []u8) ![]const u8 {
    if (out.len < 13) return error.NoSpaceLeft;
    @memcpy(out[0..12], "{\"NewLine\":\"");
    var pos: usize = 12;
    var i: usize = 0;
    while (i < line.len) {
        const c = line[i];
        if (c < 0x80) {
            i += 1;
            const esc: []const u8 = switch (c) {
                '"' => "\\\"",
                '\\' => "\\\\",
                '\n' => "\\n",
                '\r' => "\\r",
                '\t' => "\\t",
                else => "",
            };
            if (esc.len > 0) {
                if (pos + esc.len + 2 > out.len) break;
                @memcpy(out[pos..][0..esc.len], esc);
                pos += esc.len;
            } else if (c < 0x20) {
                if (pos + 6 + 2 > out.len) break;
                const hex = "0123456789abcdef";
                out[pos] = '\\';
                out[pos + 1] = 'u';
                out[pos + 2] = '0';
                out[pos + 3] = '0';
                out[pos + 4] = hex[c >> 4];
                out[pos + 5] = hex[c & 0xF];
                pos += 6;
            } else {
                if (pos + 1 + 2 > out.len) break;
                out[pos] = c;
                pos += 1;
            }
            continue;
        }
        // 多字节码点：整段放得下才拷，放不下即在码点边界截断
        const seq: usize = std.unicode.utf8ByteSequenceLength(c) catch 1;
        const avail = @min(seq, line.len - i); // 尾部残缺序列按实际长度处理
        if (pos + avail + 2 > out.len) break;
        @memcpy(out[pos..][0..avail], line[i..][0..avail]);
        pos += avail;
        i += avail;
    }
    if (pos + 2 > out.len) return error.NoSpaceLeft;
    out[pos] = '"';
    out[pos + 1] = '}';
    return out[0 .. pos + 2];
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

/// 测试辅助：向路径真追加字节（positional 写到 EOF，不动 seek 位置，
/// 保持 FileTail 的头指纹不变——覆盖式重写会被误判为轮转）。
fn appendToFile(io: std.Io, path: []const u8, bytes: []const u8) !void {
    const dir = std.Io.Dir.cwd();
    const f = try dir.openFile(io, path, .{ .mode = .read_write });
    defer f.close(io);
    const size = try lx06.NativeWakeMonitor.fileSizeCompat(io, f);
    try f.writePositionalAll(io, bytes, size);
}

/// 测试辅助：覆盖式重建文件（模拟日志轮转）。
fn rotateFile(io: std.Io, path: []const u8, bytes: []const u8) !void {
    const f = try std.Io.Dir.cwd().createFile(io, path, .{});
    defer f.close(io);
    try f.writePositionalAll(io, bytes, 0);
}

test "KwsLogMonitor.feedLine：ts@kw 解析、同 ts 去重、STARTED 跳过、非数字 ts 拒绝" {
    var m = KwsLogMonitor.init("/nonexistent");

    try std.testing.expectEqualStrings("小爱同学", m.feedLine("1764048000123@小爱同学").?);
    // 同时间戳重复 → null
    try std.testing.expectEqual(@as(?[]const u8, null), m.feedLine("1764048000123@小爱同学"));
    try std.testing.expectEqual(@as(?[]const u8, null), m.feedLine("1764048000123@其他词"));
    try std.testing.expectEqual(@as(u64, 2), m.deduped);
    // 不同时间戳 → 新命中
    try std.testing.expectEqualStrings("小智模式", m.feedLine("1764048009999@小智模式").?);
    // 启动标记与空行
    try std.testing.expectEqual(@as(?[]const u8, null), m.feedLine("__STARTED__"));
    try std.testing.expectEqual(@as(?[]const u8, null), m.feedLine(""));
    try std.testing.expectEqual(@as(?[]const u8, null), m.feedLine("no-at-sign"));
    try std.testing.expectEqual(@as(?[]const u8, null), m.feedLine("abc@非数字时间戳"));
}

test "InstructionMonitor.isFinalInstructionLine（std.json 判定）与 newLineDataJson" {
    const gpa = std.testing.allocator;
    const good =
        \\{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"今天天气怎么样"}]}}
    ;
    const ns_upper =
        \\{"header":{"namespace":"speechrecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[]}}
    ;
    const not_final =
        \\{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":false,"results":[]}}
    ;
    const other_ns =
        \\{"header":{"namespace":"TTS","name":"Speak"},"payload":{}}
    ;
    // 正文含 "true"/"is_final" 子串但 payload.is_final=false：旧全文搜索
    // 误判为最终识别行（评审 P1-8 根因）
    const text_contains_true =
        \\{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":false,"results":[{"text":"把 is_final 设为 true 试试"}]}}
    ;
    const is_final_string_not_bool =
        \\{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":"true"}}
    ;
    try std.testing.expect(InstructionMonitor.isFinalInstructionLine(gpa, good));
    try std.testing.expect(InstructionMonitor.isFinalInstructionLine(gpa, ns_upper)); // 忽略大小写
    try std.testing.expect(!InstructionMonitor.isFinalInstructionLine(gpa, not_final));
    try std.testing.expect(!InstructionMonitor.isFinalInstructionLine(gpa, other_ns));
    try std.testing.expect(!InstructionMonitor.isFinalInstructionLine(gpa, text_contains_true));
    try std.testing.expect(!InstructionMonitor.isFinalInstructionLine(gpa, is_final_string_not_bool));
    try std.testing.expect(!InstructionMonitor.isFinalInstructionLine(gpa, "not json at all"));

    var out: [256]u8 = undefined;
    const j = try newLineDataJson("plain", &out);
    try std.testing.expectEqualStrings("{\"NewLine\":\"plain\"}", j);
    const j2 = try newLineDataJson("含\"引号\"与\\反斜杠", &out);
    try std.testing.expect(std.mem.indexOf(u8, j2, "\\\"") != null);
    try std.testing.expect(std.mem.indexOf(u8, j2, "\\\\") != null);
}

test "newLineDataJson 截断按 UTF-8 码点边界且输出合法 JSON（P1-8 回归）" {
    const gpa = std.testing.allocator;
    // 「汉」= E6 BC A2 三字节：out 卡在会切进码点中间的尺寸
    var line_buf: [64]u8 = undefined;
    var n: usize = 0;
    while (n < 21) : (n += 1) {
        @memcpy(line_buf[n * 3 ..][0..3], "汉");
    }
    const line = line_buf[0 .. 21 * 3];

    var out: [13 + 3 * 10 + 2]u8 = undefined; // 前缀 12 + 10 个汉字 30B + 收尾 2 = 44B（out 留 1B 余量逼出截断分支）
    const j = try newLineDataJson(line, &out);
    // 恰好完整放下 10 个汉字后，第 11 个放不下（3+2 > 余量）在码点边界截断
    const body = j[12 .. j.len - 2];
    try std.testing.expectEqual(@as(usize, 30), body.len);
    // 输出是合法 JSON（std.json 往返）且内容为合法 UTF-8——按字节硬切的
    // 旧实现在此两处都会失败（残缺码点/对端解码错乱）
    const parsed = try std.json.parseFromSlice(std.json.Value, gpa, j, .{});
    defer parsed.deinit();
    try std.testing.expectEqualStrings(body, parsed.value.object.get("NewLine").?.string);
    try std.testing.expect(std.unicode.utf8ValidateSlice(body));

    // 更小的 out：截得更短，仍是合法 JSON + 合法 UTF-8
    var out2: [13 + 3 * 4 + 2]u8 = undefined;
    const j2 = try newLineDataJson(line, &out2);
    const body2 = j2[12 .. j2.len - 2];
    try std.testing.expect(std.unicode.utf8ValidateSlice(body2));
    const parsed2 = try std.json.parseFromSlice(std.json.Value, gpa, j2, .{});
    defer parsed2.deinit();
    try std.testing.expectEqualStrings(body2, parsed2.value.object.get("NewLine").?.string);
}

test "extractInstructionText：results[0].text 提取（P1-7 回归）" {
    var buf: [256]u8 = undefined;
    const line =
        \\{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"切换到客厅模式"}]}}
    ;
    const text = extractInstructionText(line, std.testing.allocator, &buf).?;
    try std.testing.expectEqualStrings("切换到客厅模式", text);

    // 切换词只出现在其他字段（非 text）：提取出的文本不含它——
    // 整行原始 JSON 匹配会误命中，文本匹配不会
    const line2 =
        \\{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"今天天气怎么样"}],"note":"切换到客厅模式"}}
    ;
    const text2 = extractInstructionText(line2, std.testing.allocator, &buf).?;
    try std.testing.expect(std.mem.indexOf(u8, text2, "切换到") == null);

    try std.testing.expect(extractInstructionText("not json", std.testing.allocator, &buf) == null);
    try std.testing.expect(extractInstructionText(
        \\{"payload":{"results":[]}}
    , std.testing.allocator, &buf) == null);
}

test "FileTail 追加/轮转/部分行（真实文件 IO）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    // 每个测试进程独立临时路径（测试串行，无冲突）
    var path_buf: [128]u8 = undefined;
    const path = try std.fmt.bufPrint(&path_buf, "/tmp/ox_tail_test_{d}.log", .{std.Thread.getCurrentId()});

    const dir = std.Io.Dir.cwd();
    defer dir.deleteFile(io, path) catch {};
    try rotateFile(io, path, "line1\nline2\n");

    const Capture = struct {
        lines: std.ArrayList([]u8) = .empty,
        fn onLine(self: *@This(), line: []const u8) void {
            self.lines.append(gpa, gpa.dupe(u8, line) catch return) catch {};
        }
    };
    var cap = Capture{};
    defer {
        for (cap.lines.items) |l| gpa.free(l);
        cap.lines.deinit(gpa);
    }

    var tail = FileTail.init(path);
    // 首次 poll：跳到文件尾，不回放历史（tail 语义）
    tail.pollLines(io, &cap, Capture.onLine);
    try std.testing.expectEqual(@as(usize, 0), cap.lines.items.len);

    // 追加：一次无换行部分行 + 一次补换行 → 恰好两条完整行
    try appendToFile(io, path, "line3");
    tail.pollLines(io, &cap, Capture.onLine);
    try std.testing.expectEqual(@as(usize, 0), cap.lines.items.len); // 部分行未换行不触发
    try appendToFile(io, path, " with tail\nline4\n");
    tail.pollLines(io, &cap, Capture.onLine);
    try std.testing.expectEqual(@as(usize, 2), cap.lines.items.len);
    try std.testing.expectEqualStrings("line3 with tail", cap.lines.items[0]);
    try std.testing.expectEqualStrings("line4", cap.lines.items[1]);

    // 轮转：截断重写 → offset 复位，新行完整可得
    try rotateFile(io, path, "fresh1\n");
    tail.pollLines(io, &cap, Capture.onLine);
    try std.testing.expectEqual(@as(usize, 3), cap.lines.items.len);
    try std.testing.expectEqualStrings("fresh1", cap.lines.items[2]);
}

test "KwsLogMonitor.poll 全链路（真实文件 IO + ts 去重）" {
    const io = std.testing.io;

    var path_buf: [128]u8 = undefined;
    const path = try std.fmt.bufPrint(&path_buf, "/tmp/ox_kws_test_{d}.log", .{std.Thread.getCurrentId()});
    const dir = std.Io.Dir.cwd();
    defer dir.deleteFile(io, path) catch {};

    var m = KwsLogMonitor.init(path);
    // 文件不存在 → 安静返回 null（尚未初始化）
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));
    try std.testing.expect(!m.tail.initialized);

    // 历史内容（服务启动标记）先于 monitor 生效：首开跳尾不回放
    try rotateFile(io, path, "__STARTED__\n");
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));
    try std.testing.expect(m.tail.initialized);

    // 新唤醒行逐事件追加（真实时序：KWS 服务每次唤醒写一行）
    try appendToFile(io, path, "1764048000123@小爱同学\n");
    try std.testing.expectEqualStrings("小爱同学", m.poll(io).?);
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));

    // 同时间戳重复写入 → 去重
    try appendToFile(io, path, "1764048000123@小爱同学\n");
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));

    // 不同时间戳 → 新命中
    try appendToFile(io, path, "1764048100000@小智模式\n");
    try std.testing.expectEqualStrings("小智模式", m.poll(io).?);
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));
    try std.testing.expectEqual(@as(u64, 1), m.deduped);
}

test "InstructionMonitor.poll 全链路（真实文件 IO + 过滤 + 同轮多行不丢）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var path_buf: [128]u8 = undefined;
    const path = try std.fmt.bufPrint(&path_buf, "/tmp/ox_instr_test_{d}.log", .{std.Thread.getCurrentId()});
    const dir = std.Io.Dir.cwd();
    defer dir.deleteFile(io, path) catch {};

    var m = InstructionMonitor.init(path, gpa);
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));

    const noise = "{\"header\":{\"namespace\":\"TTS\",\"name\":\"Speak\"},\"payload\":{}}";
    const final_line = "{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"播放周杰伦\"}]}}";
    const final_line2 = "{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"来一首七里香\"}]}}";
    const final_line3 = "{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"停一下\"}]}}";
    // 噪声行先做历史基线（首开跳尾），识别行随后追加
    try rotateFile(io, path, noise ++ "\n");
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));
    try appendToFile(io, path, final_line ++ "\n");
    const line = m.poll(io).?; // 最终识别行命中
    try std.testing.expect(std.mem.indexOf(u8, line, "RecognizeResult") != null);
    try std.testing.expect(std.mem.indexOf(u8, line, "播放周杰伦") != null);
    try std.testing.expectEqual(@as(u64, 1), m.lines_seen); // 噪声行在跳尾基线中，未被读
    try std.testing.expectEqual(@as(u64, 1), m.lines_matched);

    // 同一轮追加多条最终识别行：一次 poll 只吐一个，其余进小队列，
    // 后续 poll 逐条吐出——绝不丢行（评审 P1-8 回归；旧单暂存槽直接丢）
    try appendToFile(io, path, final_line2 ++ "\n" ++ final_line3 ++ "\n");
    const l2 = m.poll(io).?;
    try std.testing.expect(std.mem.indexOf(u8, l2, "来一首七里香") != null);
    const l3 = m.poll(io).?;
    try std.testing.expect(std.mem.indexOf(u8, l3, "停一下") != null);
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));
    try std.testing.expectEqual(@as(u64, 0), m.pending_dropped);
    try std.testing.expectEqual(@as(u64, 3), m.lines_matched);

    // NewLine Event 组装：整行原文转义
    var out: [2048]u8 = undefined;
    const data_json = try newLineDataJson(line, &out);
    try std.testing.expect(std.mem.startsWith(u8, data_json, "{\"NewLine\":\"{\\\"header\\\""));
}
