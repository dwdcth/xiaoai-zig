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
    tail: FileTail,
    last_ts: [24]u8 = undefined,
    last_ts_len: usize = 0,
    kw_buf: [64]u8 = undefined,
    kw_len: usize = 0,
    /// 上轮文件轮询中暂存的未上报命中（一轮 poll 只返回一个，
    /// 其余命中留到下轮——不丢行）。
    pending_kw_buf: [64]u8 = undefined,
    pending_kw_len: usize = 0,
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
        // 先吐出上轮暂存
        if (self.pending_kw_len > 0) {
            @memcpy(self.kw_buf[0..self.pending_kw_len], self.pending_kw_buf[0..self.pending_kw_len]);
            self.kw_len = self.pending_kw_len;
            self.pending_kw_len = 0;
            return self.kw_buf[0..self.kw_len];
        }
        const Ctx = struct {
            mon: *KwsLogMonitor,
            fn onLine(c: @This(), line: []const u8) void {
                if (c.mon.pending_kw_len > 0) {
                    _ = c.mon.feedLine(line); // 仍推进去重状态
                    return;
                }
                if (c.mon.feedLine(line)) |kw| {
                    @memcpy(c.mon.pending_kw_buf[0..kw.len], kw);
                    c.mon.pending_kw_len = kw.len;
                }
            }
        };
        self.tail.pollLines(io, Ctx{ .mon = self }, Ctx.onLine);
        if (self.pending_kw_len > 0) {
            @memcpy(self.kw_buf[0..self.pending_kw_len], self.pending_kw_buf[0..self.pending_kw_len]);
            self.kw_len = self.pending_kw_len;
            self.pending_kw_len = 0;
            return self.kw_buf[0..self.kw_len];
        }
        return null;
    }
};

// ---------------------------------------------------------------------------
// 指令日志监视器（audit §4.2）
// ---------------------------------------------------------------------------

pub const InstructionMonitor = struct {
    tail: FileTail,
    line_buf: [4096]u8 = undefined,
    line_len: usize = 0,
    /// 上轮暂存的未上报命中行（一轮 poll 返回一个，不丢行）。
    pending_buf: [4096]u8 = undefined,
    pending_len: usize = 0,
    lines_seen: u64 = 0,
    lines_matched: u64 = 0,

    pub fn init(path: []const u8) InstructionMonitor {
        return .{ .tail = FileTail.init(path) };
    }

    /// 判定固件识别日志行是否为最终识别结果：`namespace=SpeechRecognizer`
    /// （忽略大小写）且 `name=RecognizeResult` 且 `is_final=true`（audit §4.2 行 243）。
    pub fn isFinalInstructionLine(line: []const u8) bool {
        // namespace 值忽略大小写匹配 SpeechRecognizer（audit §4.2 行 243）
        var has_ns = false;
        var i: usize = 0;
        while (std.mem.indexOfPos(u8, line, i, "namespace")) |p| {
            const rest = line[p + "namespace".len ..];
            var j: usize = 0;
            while (j < rest.len and (rest[j] == ' ' or rest[j] == ':' or rest[j] == '"' or rest[j] == '\'' or rest[j] == ',')) : (j += 1) {}
            if (j + "SpeechRecognizer".len <= rest.len and
                std.ascii.eqlIgnoreCase(rest[j .. j + "SpeechRecognizer".len], "SpeechRecognizer"))
            {
                has_ns = true;
                break;
            }
            i = p + 1;
        }
        if (!has_ns) return false;
        if (std.mem.indexOf(u8, line, "RecognizeResult") == null) return false;
        // is_final 必须为 true
        if (std.mem.indexOf(u8, line, "is_final")) |p| {
            const rest = line[p..];
            if (std.mem.indexOf(u8, rest, "true") == null) return false;
        } else return false;
        return true;
    }

    /// 轮询一次文件；命中最终识别行返回**整行原文**视图（指向 line_buf，
    /// 下次 poll 失效），供 `newLineDataJson` 组装 Event。一轮只返回一个，
    /// 其余命中行暂存到下轮——不丢行。
    pub fn poll(self: *InstructionMonitor, io: std.Io) ?[]const u8 {
        if (self.pending_len > 0) {
            const n = self.pending_len;
            @memcpy(self.line_buf[0..n], self.pending_buf[0..n]);
            self.line_len = n;
            self.pending_len = 0;
            return self.line_buf[0..self.line_len];
        }
        const Ctx = struct {
            mon: *InstructionMonitor,
            fn onLine(c: @This(), line: []const u8) void {
                c.mon.lines_seen += 1;
                if (!isFinalInstructionLine(line)) return;
                c.mon.lines_matched += 1;
                if (c.mon.pending_len > 0) return; // 已有暂存，本轮后续命中留待下轮
                const n = @min(line.len, c.mon.pending_buf.len);
                @memcpy(c.mon.pending_buf[0..n], line[0..n]);
                c.mon.pending_len = n;
            }
        };
        self.tail.pollLines(io, Ctx{ .mon = self }, Ctx.onLine);
        if (self.pending_len > 0) {
            const n = self.pending_len;
            @memcpy(self.line_buf[0..n], self.pending_buf[0..n]);
            self.line_len = n;
            self.pending_len = 0;
            return self.line_buf[0..self.line_len];
        }
        return null;
    }
};

/// 组装 Event 的 data JSON：`{"NewLine":"<整行原文>"}`（audit §4.2 行 237；
/// 行内引号/反斜杠/控制字符按 JSON 转义）。
pub fn newLineDataJson(line: []const u8, out: []u8) ![]const u8 {
    if (out.len < 13) return error.NoSpaceLeft;
    @memcpy(out[0..12], "{\"NewLine\":\"");
    var pos: usize = 12;
    for (line) |c| {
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
        } else {
            if (c < 0x20) {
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
        }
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

test "InstructionMonitor.isFinalInstructionLine 与 newLineDataJson" {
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
    try std.testing.expect(InstructionMonitor.isFinalInstructionLine(good));
    try std.testing.expect(InstructionMonitor.isFinalInstructionLine(ns_upper)); // 忽略大小写
    try std.testing.expect(!InstructionMonitor.isFinalInstructionLine(not_final));
    try std.testing.expect(!InstructionMonitor.isFinalInstructionLine(other_ns));

    var out: [256]u8 = undefined;
    const j = try newLineDataJson("plain", &out);
    try std.testing.expectEqualStrings("{\"NewLine\":\"plain\"}", j);
    const j2 = try newLineDataJson("含\"引号\"与\\反斜杠", &out);
    try std.testing.expect(std.mem.indexOf(u8, j2, "\\\"") != null);
    try std.testing.expect(std.mem.indexOf(u8, j2, "\\\\") != null);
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

test "InstructionMonitor.poll 全链路（真实文件 IO + 过滤）" {
    const io = std.testing.io;

    var path_buf: [128]u8 = undefined;
    const path = try std.fmt.bufPrint(&path_buf, "/tmp/ox_instr_test_{d}.log", .{std.Thread.getCurrentId()});
    const dir = std.Io.Dir.cwd();
    defer dir.deleteFile(io, path) catch {};

    var m = InstructionMonitor.init(path);
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));

    const noise = "{\"header\":{\"namespace\":\"TTS\",\"name\":\"Speak\"},\"payload\":{}}";
    const final_line = "{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"播放周杰伦\"}]}}";
    // 噪声行先做历史基线（首开跳尾），识别行随后追加
    try rotateFile(io, path, noise ++ "\n");
    try std.testing.expectEqual(@as(?[]const u8, null), m.poll(io));
    try appendToFile(io, path, final_line ++ "\n");
    const line = m.poll(io).?; // 最终识别行命中
    try std.testing.expect(std.mem.indexOf(u8, line, "RecognizeResult") != null);
    try std.testing.expect(std.mem.indexOf(u8, line, "播放周杰伦") != null);
    try std.testing.expectEqual(@as(u64, 1), m.lines_seen); // 噪声行在跳尾基线中，未被读
    try std.testing.expectEqual(@as(u64, 1), m.lines_matched);

    // NewLine Event 组装：整行原文转义
    var out: [2048]u8 = undefined;
    const data_json = try newLineDataJson(line, &out);
    try std.testing.expect(std.mem.startsWith(u8, data_json, "{\"NewLine\":\"{\\\"header\\\""));
}
