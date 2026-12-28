//! 流式 RNN-T 紧凑 Beam 解码 + Aho-Corasick 音素前缀树关键词唤醒（Phase 2 收官）。
//!
//! 严格对齐 sherpa-onnx `ContextGraph` + `TransducerKeywordDecoder` 语义：
//!   - 词表：263 音素（sherpa-onnx-kws-zipformer-zh-en-3M `tokens.txt` 静态内嵌）
//!   - Aho-Corasick 自动机：支持 `phonemes [:boost] [#threshold] @label` 行格式，
//!     预置 `docs/audit/lx06-dsp-protocol.md` F.3 节全量 14 行词表（8 条豆包多变体 + 6 条退出短语）
//!   - 热路径 `decodeFrames()` 零堆分配：固定 8 路 beam（`MAX_ACTIVE_PATHS=8`）

const std = @import("std");
const zipformer = @import("zipformer.zig");
const fbank_mod = @import("fbank.zig");
const weights_mod = @import("weights.zig");

pub const VOCAB_SIZE: usize = zipformer.VOCAB_SIZE; // 263
pub const BLANK_ID: u16 = 0;
pub const UNK_ID: u16 = 2;
pub const MAX_ACTIVE_PATHS: usize = 8;
pub const MAX_HYP_TOKENS: usize = 32;
pub const DEFAULT_KEYWORDS_SCORE: f32 = 2.6;
pub const DEFAULT_KEYWORDS_THRESHOLD: f32 = 0.10;

/// sherpa-onnx-kws-zipformer-zh-en-3M 完整 263 音素词表（与 tokens.txt 逐行一致）。
pub const TOKENS = [VOCAB_SIZE][]const u8{
    "<blk>", "<sos/eos>", "<unk>", "AA0",  "AA1", "AA2", "AE0", "AE1", "AE2",  "AH0",
    "AH1",   "AH2",       "AO0",   "AO1",  "AO2", "AW0", "AW1", "AW2", "AY0",  "AY1",
    "AY2",   "B",         "CH",    "D",    "DH",  "EH0", "EH1", "EH2", "ER0",  "ER1",
    "ER2",   "EY0",       "EY1",   "EY2",  "F",   "G",   "HH",  "IH0", "IH1",  "IH2",
    "IY0",   "IY1",       "IY2",   "JH",   "K",   "L",   "M",   "N",   "NG",   "OW0",
    "OW1",   "OW2",       "OY0",   "OY1",  "OY2", "P",   "R",   "S",   "SH",   "T",
    "TH",    "UH0",       "UH1",   "UH2",  "UW0", "UW1", "UW2", "V",   "W",    "Y",
    "Z",     "ZH",        "a",     "ai",   "an",  "ang", "ao",  "b",   "c",    "ch",
    "d",     "e",         "ei",    "en",   "eng", "er",  "f",   "g",   "h",    "hm",
    "i",     "ia",        "ian",   "iang", "iao", "ie",  "in",  "ing", "iu",
    "ià",
    "iàn",
    "iàng",
    "iào",
    "iá",
    "ián",
    "iáng",
    "iáo",
    "iè",
    "ié",
    "iòng",
    "ióng",
    "iù",
    "iú",
    "iā",
    "iān",
    "iāng",
    "iāo",
    "iē",
    "iě",
    "iōng",
    "iū",
    "iǎ",
    "iǎn",
    "iǎng",
    "iǎo",
    "iǒng",
    "iǔ",
    "j",     "k",         "l",     "m",    "n",   "o",   "ong", "ou",  "p",    "q",
    "r",     "s",         "sh",    "t",    "u",   "ua",  "uai", "uan", "uang", "ue",
    "ui",    "un",        "uo",
    "uà",
    "uài",
    "uàn",
    "uàng",
    "uá",
    "uái",
    "uán",
    "uáng",
    "uè",
    "ué",
    "uì",
    "uí",
    "uò",
    "uó",
    "uā",
    "uāi",
    "uān",
    "uāng",
    "uē",
    "uě",
    "uī",
    "uō",
    "uǎ",
    "uǎi",
    "uǎn",
    "uǎng",
    "uǐ",
    "uǒ",
    "w",     "x",         "y",     "z",    "zh",
    "à",
    "ài",
    "àn",
    "àng",
    "ào",
    "á",
    "ái",
    "án",
    "áng",
    "áo",
    "è",
    "èi",
    "èn",
    "èng",
    "èr",
    "é",
    "éi",
    "én",
    "éng",
    "ér",
    "ì",
    "ìn",
    "ìng",
    "í",
    "ín",
    "íng",
    "ò",
    "òng",
    "òu",
    "ó",
    "óng",
    "óu",
    "ù",
    "ùn",
    "ú",
    "ún",
    "üè",
    "üě",
    "ā",
    "āi",
    "ān",
    "āng",
    "āo",
    "ē",
    "ēi",
    "ēn",
    "ēng",
    "ě",
    "ěi",
    "ěn",
    "ěng",
    "ěr",
    "ī",
    "īn",
    "īng",
    "ń",
    "ň",
    "ō",
    "ōng",
    "ōu",
    "ū",
    "ūn",
    "ǎ",
    "ǎi",
    "ǎn",
    "ǎng",
    "ǎo",
    "ǐ",
    "ǐn",
    "ǐng",
    "ǒ",
    "ǒng",
    "ǒu",
    "ǔ",
    "ǔn",
    "ǘ",
    "ǚ",
    "ǜ",
    "ǹ",
    "ḿ",
};

/// 内置 6 条退出指令（自定义唤醒词时自动保留，除非用户已显式编写 @结束）。
pub const DEFAULT_EXIT_KEYWORDS_TXT =
    \\b ì z uǐ #0.65 @结束
    \\b ié sh uō l e #0.55 @结束
    \\t íng x ià #0.65 @结束
    \\g uān b ì #0.65 @结束
    \\z ài j iàn #0.65 @结束
    \\t uì x ià #0.65 @结束
    \\
;

/// LX06 默认 14 行部署词表（docs/audit/lx06-dsp-protocol.md F.3 节）：
/// 仅用完整 8 音素双词（防半词抢先 Reset 毁掉第二遍"豆包"并致电视误唤醒）。
pub const DEFAULT_KEYWORDS_TXT =
    \\d òu b āo d òu b āo :2.5 #0.10 @豆包豆包
    \\d òu b ao d òu b ao :2.5 #0.10 @豆包豆包
    \\d òu b āo d òu b ao :2.5 #0.10 @豆包豆包
    \\d òu b ao d òu b āo :2.5 #0.10 @豆包豆包
    \\d ōu b āo d òu b āo :2.2 #0.18 @豆包豆包
    \\d òu b āo d ōu b āo :2.2 #0.18 @豆包豆包
    \\d òu b ǎo d òu b āo :2.2 #0.18 @豆包豆包
    \\d òu b āo d òu b ǎo :2.2 #0.18 @豆包豆包
    \\
++ DEFAULT_EXIT_KEYWORDS_TXT;

pub fn tokenId(sym: []const u8) ?u16 {
    for (TOKENS, 0..) |t, i| {
        if (std.mem.eql(u8, t, sym)) return @intCast(i);
    }
    return null;
}

/// 将单音节数字声调拼音（如 `dou4`、`xiao3`、`zhi4`、`nv3`、`jue2`、`er2`）或已有音素
/// 转换为 Zipformer 263 词表中的 1~2 个音素符号（声母 + 带调韵母）。
pub fn writePinyinSyllable(raw: []const u8, force_neutral: bool, w: *std.Io.Writer) !void {
    if (raw.len == 0) return error.InvalidPinyin;
    // 若本身已是 263 词表内的合法音素（英文 CMU 或已带调拼音），直接原样输出
    if (tokenId(raw) != null) {
        try w.writeAll(raw);
        return;
    }

    // 剥离末尾数字声调（0..5，5 视作轻声 0）
    var tone: u8 = 0;
    var body = raw;
    const last_ch = body[body.len - 1];
    if (last_ch >= '0' and last_ch <= '5') {
        tone = if (last_ch == '5') 0 else (last_ch - '0');
        body = body[0 .. body.len - 1];
    }
    if (force_neutral) tone = 0;
    if (body.len == 0) return error.InvalidPinyin;

    // 统一小写至栈缓冲（最多 12 字节）
    var low_buf: [12]u8 = undefined;
    if (body.len > low_buf.len) return error.InvalidPinyin;
    for (body, 0..) |ch, i| low_buf[i] = std.ascii.toLower(ch);
    const low = low_buf[0..body.len];

    // 切分声母（先查双字母 zh/ch/sh，再查单字母）
    var init_s: []const u8 = "";
    var fin_s: []const u8 = low;
    if (low.len >= 2 and (std.mem.eql(u8, low[0..2], "zh") or
        std.mem.eql(u8, low[0..2], "ch") or
        std.mem.eql(u8, low[0..2], "sh")))
    {
        init_s = low[0..2];
        fin_s = low[2..];
    } else {
        const c0 = low[0];
        const is_init = switch (c0) {
            'b', 'p', 'm', 'f', 'd', 't', 'n', 'l', 'g', 'k', 'h', 'j', 'q', 'x', 'r', 'z', 'c', 's', 'y', 'w' => true,
            else => false,
        };
        if (is_init and low.len >= 2) {
            init_s = low[0..1];
            fin_s = low[1..];
        }
    }

    // 规范化常见拼音书写差异（v->ü, you->y+ou, wei->w+ei, wen->w+en, weng->w+eng 等）
    var norm_buf: [16]u8 = undefined;
    const norm_fin = normalizeFinal(fin_s, &norm_buf);

    // 声母先输出
    if (init_s.len > 0) {
        if (tokenId(init_s) == null) return error.InvalidPinyin;
        try w.writeAll(init_s);
        try w.writeByte(' ');
    }

    // 给韵母标调并在 TOKENS 中校验（若特定声调缺席则自动回退轻声韵母）
    var toned_buf: [20]u8 = undefined;
    const toned = applyToneMark(norm_fin, tone, &toned_buf);
    if (tokenId(toned) != null) {
        try w.writeAll(toned);
        return;
    }
    if (tone != 0) {
        const neutral = applyToneMark(norm_fin, 0, &toned_buf);
        if (tokenId(neutral) != null) {
            try w.writeAll(neutral);
            return;
        }
    }
    return error.InvalidPinyin;
}

fn normalizeFinal(fin: []const u8, buf: []u8) []const u8 {
    // 兼容 iou->iu, uei->ui, uen->un, v->ü
    if (std.mem.eql(u8, fin, "iou")) return "iu";
    if (std.mem.eql(u8, fin, "uei")) return "ui";
    if (std.mem.eql(u8, fin, "uen")) return "un";
    var pos: usize = 0;
    for (fin) |ch| {
        if (ch == 'v') {
            buf[pos] = 0xC3;
            buf[pos + 1] = 0xBC; // UTF-8 'ü'
            pos += 2;
        } else {
            buf[pos] = ch;
            pos += 1;
        }
    }
    return buf[0..pos];
}

fn toneVowel(base: u8, tone: u8) []const u8 {
    return switch (base) {
        'a' => switch (tone) {
            1 => "ā",
            2 => "á",
            3 => "ǎ",
            4 => "à",
            else => "a",
        },
        'o' => switch (tone) {
            1 => "ō",
            2 => "ó",
            3 => "ǒ",
            4 => "ò",
            else => "o",
        },
        'e' => switch (tone) {
            1 => "ē",
            2 => "é",
            3 => "ě",
            4 => "è",
            else => "e",
        },
        'i' => switch (tone) {
            1 => "ī",
            2 => "í",
            3 => "ǐ",
            4 => "ì",
            else => "i",
        },
        'u' => switch (tone) {
            1 => "ū",
            2 => "ú",
            3 => "ǔ",
            4 => "ù",
            else => "u",
        },
        'v' => switch (tone) {
            1 => "ǖ",
            2 => "ǘ",
            3 => "ǚ",
            4 => "ǜ",
            else => "ü",
        },
        else => "",
    };
}

/// 按汉语拼音标调规则（a/e 优先 -> ou 标 o -> 否则最后一个元音）生成 UTF-8 带调韵母。
fn applyToneMark(fin: []const u8, tone: u8, out: []u8) []const u8 {
    if (tone == 0) {
        @memcpy(out[0..fin.len], fin);
        return out[0..fin.len];
    }
    // 找目标元音字节位置（标记 'v' 表示 2 字节 UTF-8 'ü'）
    var target_pos: ?usize = null;
    var target_len: usize = 1;
    var target_ch: u8 = 0;

    // 规则 1：a / e 优先
    for (fin, 0..) |ch, i| {
        if (ch == 'a' or ch == 'e') {
            target_pos = i;
            target_len = 1;
            target_ch = ch;
            break;
        }
    }
    // 规则 2：ou 标在 o
    if (target_pos == null) {
        if (std.mem.indexOf(u8, fin, "ou")) |oi| {
            target_pos = oi;
            target_len = 1;
            target_ch = 'o';
        }
    }
    // 规则 3：最后一个元音（含 UTF-8 ü = 0xC3 0xBC）
    if (target_pos == null) {
        var i: usize = 0;
        while (i < fin.len) {
            if (fin[i] == 0xC3 and i + 1 < fin.len and fin[i + 1] == 0xBC) {
                target_pos = i;
                target_len = 2;
                target_ch = 'v';
                i += 2;
            } else {
                if (fin[i] == 'o' or fin[i] == 'i' or fin[i] == 'u') {
                    target_pos = i;
                    target_len = 1;
                    target_ch = fin[i];
                }
                i += 1;
            }
        }
    }

    const tp = target_pos orelse {
        @memcpy(out[0..fin.len], fin);
        return out[0..fin.len];
    };
    const rep = toneVowel(target_ch, tone);
    var p: usize = 0;
    @memcpy(out[p .. p + tp], fin[0..tp]);
    p += tp;
    @memcpy(out[p .. p + rep.len], rep);
    p += rep.len;
    const tail = fin[tp + target_len ..];
    @memcpy(out[p .. p + tail.len], tail);
    p += tail.len;
    return out[0..p];
}

/// 将 config.ini `[wakeup] keywords` 字符串编译为标准 Aho-Corasick 词表文本。
/// 支持用 `;` 或换行分隔多条规则，每条支持：
///   1) 友好拼音写法：`小智小智=xiao3 zhi4 xiao3 zhi4`（自动转 263 音素 + 生成儿童/老人轻声容错变体）
///   2) 原生音素写法：`HH EY1 S IH1 R IY0 :2.2 #0.15 @HEY_SIRI`
/// 若未显式包含 `@结束`，自动附带内置 6 条退出指令。
pub fn compileKeywordsConfig(spec: []const u8, out: []u8) ![]const u8 {
    return compileKeywordsConfigWithThreshold(spec, DEFAULT_KEYWORDS_THRESHOLD, out);
}

pub fn compileKeywordsConfigWithThreshold(spec: []const u8, default_threshold: f32, out: []u8) ![]const u8 {
    const trimmed_all = std.mem.trim(u8, spec, " \t\r\n;");
    if (trimmed_all.len == 0) {
        if (DEFAULT_KEYWORDS_TXT.len > out.len) return error.BufferTooSmall;
        @memcpy(out[0..DEFAULT_KEYWORDS_TXT.len], DEFAULT_KEYWORDS_TXT);
        return out[0..DEFAULT_KEYWORDS_TXT.len];
    }

    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    var compiled_entries: usize = 0;
    var has_exit = false;

    var entries = std.mem.tokenizeAny(u8, trimmed_all, ";\n");
    while (entries.next()) |raw_entry| {
        const entry = std.mem.trim(u8, raw_entry, " \t\r");
        if (entry.len == 0 or entry[0] == '#') continue;

        if (std.mem.indexOfScalar(u8, entry, '=')) |eq| {
            // 友好写法：词名=pin1 yin1 ... [可附带 :score #threshold]
            const label = std.mem.trim(u8, entry[0..eq], " \t");
            const rhs = std.mem.trim(u8, entry[eq + 1 ..], " \t");
            if (label.len == 0 or rhs.len == 0) return error.InvalidKeywordEntry;
            if (std.mem.eql(u8, label, "结束")) has_exit = true;

            // 先检查并收集音节与可选修饰符（:boost / #threshold）
            var default_th_buf: [16]u8 = undefined;
            const default_th_s = try std.fmt.bufPrint(&default_th_buf, "#{d:.2}", .{default_threshold});
            var variant_th_buf: [16]u8 = undefined;
            const variant_th_s = try std.fmt.bufPrint(&variant_th_buf, "#{d:.2}", .{@max(@as(f32, 0.15), default_threshold)});
            var syls: [24][]const u8 = undefined;
            var n_syl: usize = 0;
            var boost_s: []const u8 = ":2.5";
            var thresh_s: []const u8 = default_th_s;
            var it = std.mem.tokenizeAny(u8, rhs, " \t");
            while (it.next()) |tok| {
                if (tok[0] == ':') {
                    boost_s = tok;
                } else if (tok[0] == '#') {
                    thresh_s = tok;
                } else {
                    if (n_syl >= syls.len) return error.KeywordTooLong;
                    syls[n_syl] = tok;
                    n_syl += 1;
                }
            }
            if (n_syl == 0) return error.InvalidKeywordEntry;

            // 1) 主带调音素行
            for (syls[0..n_syl], 0..) |s, si| {
                if (si > 0) try w.writeByte(' ');
                try writePinyinSyllable(s, false, w);
            }
            try w.print(" {s} {s} @{s}\n", .{ boost_s, thresh_s, label });

            // 2) 自动生成儿童/老人轻声容错变体（仅对纯中文多音节词且末音节带调时生成）
            if (n_syl >= 2 and !std.ascii.isUpper(syls[0][0])) {
                for (syls[0..n_syl], 0..) |s, si| {
                    if (si > 0) try w.writeByte(' ');
                    // 偶数位音节放宽为轻声（对齐默认豆包豆包变体策略）
                    try writePinyinSyllable(s, (si & 1) == 1, w);
                }
                try w.print(" :2.2 {s} @{s}\n", .{ variant_th_s, label });
            }
            compiled_entries += 1;
        } else {
            // 原生音素行（至少含一个有效音素）
            if (std.mem.indexOf(u8, entry, "@结束") != null) has_exit = true;
            var it = std.mem.tokenizeAny(u8, entry, " \t");
            var tok_cnt: usize = 0;
            while (it.next()) |tok| {
                if (tok[0] == '@' or tok[0] == ':' or tok[0] == '#') continue;
                if (tokenId(tok) == null) return error.InvalidPinyin;
                tok_cnt += 1;
            }
            if (tok_cnt == 0) return error.InvalidKeywordEntry;
            try w.print("{s}\n", .{entry});
            compiled_entries += 1;
        }
    }
    if (compiled_entries == 0) return error.InvalidKeywordEntry;
    if (!has_exit) try w.writeAll(DEFAULT_EXIT_KEYWORDS_TXT);
    return out[0..fbs.end];
}

// ---------------------------------------------------------------------------
// Aho-Corasick 音素前缀树（ContextGraph）
// ---------------------------------------------------------------------------

pub const TrieEdge = struct {
    token: u16,
    target: u16,
};

pub const TrieNode = struct {
    token: i32 = -1, // 根节点为 -1
    token_score: f32 = 0,
    node_score: f32 = 0,
    output_score: f32 = 0,
    level: u16 = 0,
    ac_threshold: f32 = 0,
    is_end: bool = false,
    fail: u16 = 0,
    output: ?u16 = null,
    keyword_id: i16 = -1,
    phrase: []const u8 = "",
    /// 紧凑边列表（节点平均出度 1..4，线性扫描极快且零哈希表开销）
    edges_start: u32 = 0,
    edges_len: u16 = 0,
};

pub const ContextGraph = struct {
    nodes: std.ArrayList(TrieNode) = .empty,
    /// 构建期动态边表；finalize 后展平到 flat_edges 供热路径零指针跳转查询
    build_edges: std.ArrayList(std.ArrayList(TrieEdge)) = .empty,
    flat_edges: std.ArrayList(TrieEdge) = .empty,
    phrases_arena: std.heap.ArenaAllocator,
    default_score: f32 = DEFAULT_KEYWORDS_SCORE,
    default_threshold: f32 = DEFAULT_KEYWORDS_THRESHOLD,
    num_keywords: u16 = 0,

    pub fn init(gpa: std.mem.Allocator, default_score: f32, default_threshold: f32) !ContextGraph {
        var cg = ContextGraph{
            .phrases_arena = std.heap.ArenaAllocator.init(gpa),
            .default_score = default_score,
            .default_threshold = default_threshold,
        };
        errdefer cg.deinit(gpa);
        try cg.nodes.append(gpa, .{ .token = -1, .fail = 0 });
        try cg.build_edges.append(gpa, .empty);
        return cg;
    }

    pub fn deinit(self: *ContextGraph, gpa: std.mem.Allocator) void {
        for (self.build_edges.items) |*e| e.deinit(gpa);
        self.build_edges.deinit(gpa);
        self.flat_edges.deinit(gpa);
        self.nodes.deinit(gpa);
        self.phrases_arena.deinit();
    }

    /// 解析 sherpa-onnx `keywords.txt` 文本并构建完整 Aho-Corasick 自动机。
    pub fn buildFromText(self: *ContextGraph, gpa: std.mem.Allocator, text: []const u8) !void {
        var line_it = std.mem.splitScalar(u8, text, '\n');
        var tok_buf: [MAX_HYP_TOKENS]u16 = undefined;
        while (line_it.next()) |raw_line| {
            const line = std.mem.trim(u8, raw_line, " \t\r");
            if (line.len == 0 or line[0] == '#' or line[0] == ';') continue;

            var n_tok: usize = 0;
            var boost: f32 = 0;
            var threshold: f32 = 0;
            var phrase: []const u8 = "";

            var it = std.mem.tokenizeAny(u8, line, " \t");
            while (it.next()) |part| {
                if (part[0] == ':') {
                    boost = std.fmt.parseFloat(f32, part[1..]) catch 0;
                } else if (part[0] == '#') {
                    threshold = std.fmt.parseFloat(f32, part[1..]) catch 0;
                } else if (part[0] == '@') {
                    phrase = part[1..];
                } else {
                    if (tokenId(part)) |tid| {
                        if (n_tok < MAX_HYP_TOKENS) {
                            tok_buf[n_tok] = tid;
                            n_tok += 1;
                        }
                    } else {
                        return error.UnknownToken;
                    }
                }
            }
            if (n_tok == 0) continue;
            const label = if (phrase.len > 0)
                try self.phrases_arena.allocator().dupe(u8, phrase)
            else
                "";
            try self.addKeyword(gpa, tok_buf[0..n_tok], boost, threshold, label);
        }
        try self.finalize(gpa);
    }

    pub fn addKeyword(
        self: *ContextGraph,
        gpa: std.mem.Allocator,
        tokens: []const u16,
        score_in: f32,
        threshold_in: f32,
        phrase: []const u8,
    ) !void {
        const score = if (score_in == 0) self.default_score else score_in;
        const threshold = if (threshold_in == 0) self.default_threshold else threshold_in;
        const kw_id: i16 = @intCast(self.num_keywords);
        self.num_keywords += 1;

        var cur: u16 = 0;
        for (tokens, 0..) |tok, j| {
            const is_last = (j + 1 == tokens.len);
            const cur_node_score = self.nodes.items[cur].node_score;
            if (self.findBuildEdge(cur, tok)) |next_id| {
                const nd = &self.nodes.items[next_id];
                const ts = @max(score, nd.token_score);
                nd.token_score = ts;
                const ns = cur_node_score + ts;
                nd.node_score = ns;
                const is_end = is_last or nd.is_end;
                nd.is_end = is_end;
                nd.output_score = if (is_end) ns else 0;
                if (is_last) {
                    nd.phrase = phrase;
                    nd.ac_threshold = threshold;
                    nd.keyword_id = kw_id;
                }
                cur = next_id;
            } else {
                const next_id: u16 = @intCast(self.nodes.items.len);
                const ns = cur_node_score + score;
                try self.nodes.append(gpa, .{
                    .token = tok,
                    .token_score = score,
                    .node_score = ns,
                    .output_score = if (is_last) ns else 0,
                    .level = @intCast(j + 1),
                    .ac_threshold = if (is_last) threshold else 0,
                    .is_end = is_last,
                    .fail = 0,
                    .output = null,
                    .keyword_id = if (is_last) kw_id else -1,
                    .phrase = if (is_last) phrase else "",
                });
                try self.build_edges.append(gpa, .empty);
                try self.build_edges.items[cur].append(gpa, .{ .token = tok, .target = next_id });
                cur = next_id;
            }
        }
    }

    fn findBuildEdge(self: *const ContextGraph, state: u16, tok: u16) ?u16 {
        for (self.build_edges.items[state].items) |e| {
            if (e.token == tok) return e.target;
        }
        return null;
    }

    /// BFS 填充 Aho-Corasick fail 指针与 output 后缀链接，并展平边表。
    pub fn finalize(self: *ContextGraph, gpa: std.mem.Allocator) !void {
        // 1) 展平边表
        self.flat_edges.clearRetainingCapacity();
        for (self.build_edges.items, 0..) |*el, i| {
            self.nodes.items[i].edges_start = @intCast(self.flat_edges.items.len);
            self.nodes.items[i].edges_len = @intCast(el.items.len);
            try self.flat_edges.appendSlice(gpa, el.items);
        }

        // 2) BFS 构建 fail 与 output 链（与 sherpa-onnx ContextGraph::FillFailOutput 一致）
        var queue: std.ArrayList(u16) = .empty;
        defer queue.deinit(gpa);
        var qhead: usize = 0;

        for (self.edgesOf(0)) |e| {
            self.nodes.items[e.target].fail = 0;
            try queue.append(gpa, e.target);
        }

        while (qhead < queue.items.len) : (qhead += 1) {
            const cur = queue.items[qhead];
            const cur_edges = self.edgesOf(cur);
            for (cur_edges) |e| {
                var fail = self.nodes.items[cur].fail;
                if (self.nextEdge(fail, e.token)) |t| {
                    fail = t;
                } else {
                    fail = self.nodes.items[fail].fail;
                    while (self.nextEdge(fail, e.token) == null) {
                        if (self.nodes.items[fail].token == -1) break;
                        fail = self.nodes.items[fail].fail;
                    }
                    if (self.nextEdge(fail, e.token)) |t| fail = t;
                }
                self.nodes.items[e.target].fail = fail;

                // output 后缀链接
                var out_s: ?u16 = fail;
                while (out_s) |os| {
                    if (self.nodes.items[os].is_end) break;
                    if (self.nodes.items[os].token == -1) {
                        out_s = null;
                        break;
                    }
                    out_s = self.nodes.items[os].fail;
                }
                self.nodes.items[e.target].output = out_s;
                if (out_s) |os| {
                    self.nodes.items[e.target].output_score += self.nodes.items[os].output_score;
                }
                try queue.append(gpa, e.target);
            }
        }
    }

    inline fn edgesOf(self: *const ContextGraph, state: u16) []const TrieEdge {
        const nd = &self.nodes.items[state];
        return self.flat_edges.items[nd.edges_start .. nd.edges_start + nd.edges_len];
    }

    inline fn nextEdge(self: *const ContextGraph, state: u16, tok: u16) ?u16 {
        for (self.edgesOf(state)) |e| {
            if (e.token == tok) return e.target;
        }
        return null;
    }

    pub const StepResult = struct {
        score: f32,
        next_state: u16,
        matched_state: ?u16,
    };

    /// 与 sherpa-onnx `ContextGraph::ForwardOneStep(state, token, strict_mode=true)` 逐行一致。
    pub fn forwardOneStep(self: *const ContextGraph, state: u16, token: u16) StepResult {
        var node: u16 = 0;
        var score: f32 = 0;
        if (self.nextEdge(state, token)) |nxt| {
            node = nxt;
            score = self.nodes.items[node].token_score;
        } else {
            node = self.nodes.items[state].fail;
            while (self.nextEdge(node, token) == null) {
                if (self.nodes.items[node].token == -1) break;
                node = self.nodes.items[node].fail;
            }
            if (self.nextEdge(node, token)) |nxt| {
                node = nxt;
            }
            score = self.nodes.items[node].node_score - self.nodes.items[state].node_score;
        }
        const nd = &self.nodes.items[node];
        const matched: ?u16 = if (nd.is_end) node else nd.output;
        return .{
            .score = score + nd.output_score,
            .next_state = node,
            .matched_state = matched,
        };
    }

    pub fn isMatched(self: *const ContextGraph, state: u16) ?u16 {
        const nd = &self.nodes.items[state];
        if (nd.is_end) return state;
        return nd.output;
    }
};

// ---------------------------------------------------------------------------
// 流式 RNN-T 紧凑 Beam 解码器（零堆分配热路径）
// ---------------------------------------------------------------------------

pub const KeywordHit = struct {
    phrase: []const u8,
    score: f32,
    keyword_id: i16,
    frame_offset: u32,
    is_exit: bool,
};

const Hypothesis = struct {
    /// 已发射音素序列（固定前 2 位为 [-1, 0]，后续追加非空音素）
    ys: [MAX_HYP_TOKENS]i64 = blk: {
        var a: [MAX_HYP_TOKENS]i64 = @splat(0);
        a[0] = -1;
        a[1] = 0;
        break :blk a;
    },
    ys_len: u8 = 2,
    ys_probs: [MAX_HYP_TOKENS]f32 = @splat(0),
    probs_len: u8 = 0,
    log_prob: f32 = 0,
    context_state: u16 = 0,
    num_trailing_blanks: u16 = 0,

    fn resetBlank(self: *Hypothesis) void {
        self.ys[0] = -1;
        self.ys[1] = 0;
        self.ys_len = 2;
        self.probs_len = 0;
    }

    fn context(self: *const Hypothesis) [2]i64 {
        return .{ self.ys[self.ys_len - 2], self.ys[self.ys_len - 1] };
    }

    fn sameTokens(self: *const Hypothesis, other: *const Hypothesis) bool {
        if (self.ys_len != other.ys_len) return false;
        return std.mem.eql(i64, self.ys[0..self.ys_len], other.ys[0..other.ys_len]);
    }
};

fn logAdd(a: f32, b: f32) f32 {
    const hi = @max(a, b);
    const lo = @min(a, b);
    if (lo == -std.math.inf(f32)) return hi;
    return hi + @log(1.0 + @exp(lo - hi));
}

pub const KeywordDecoder = struct {
    hyps: [MAX_ACTIVE_PATHS]Hypothesis = undefined,
    num_hyps: usize = 0,
    frame_offset: u32 = 0,
    max_active_paths: usize = MAX_ACTIVE_PATHS,
    num_trailing_blanks: u16 = 0,

    // 热路径复用的固定工作缓冲（零堆分配）
    prev: [MAX_ACTIVE_PATHS]Hypothesis = undefined,
    logprobs: [MAX_ACTIVE_PATHS * VOCAB_SIZE]f32 = undefined,
    scores: [MAX_ACTIVE_PATHS * VOCAB_SIZE]f32 = undefined,

    // KWS_DEBUG_PHONES=1 临时音素诊断缓冲（默认关闭，零堆分配）
    debug_enabled: bool = false,
    debug_toks: [24]u16 = @splat(0),
    debug_toks_len: u8 = 0,
    debug_blanks: u16 = 0,

    /// 就地初始化（V2 优化：消除 23.3 KB .rodata 零模板）。
    pub fn initInPlace(self: *KeywordDecoder) void {
        self.frame_offset = 0;
        self.max_active_paths = MAX_ACTIVE_PATHS;
        self.num_trailing_blanks = 0;
        self.debug_enabled = false;
        self.debug_toks_len = 0;
        self.debug_blanks = 0;
        self.reset();
    }

    /// 导出并清空 debug_toks 中的活跃音素序列（空格分隔，零堆分配）。
    pub fn takeDebugPhones(self: *KeywordDecoder, dst: []u8) []const u8 {
        if (self.debug_toks_len == 0) return "";
        var pos: usize = 0;
        for (self.debug_toks[0..self.debug_toks_len]) |tid| {
            if (tid >= VOCAB_SIZE) continue;
            const tok = TOKENS[tid];
            if (pos > 0) {
                if (pos + 1 > dst.len) break;
                dst[pos] = ' ';
                pos += 1;
            }
            if (pos + tok.len > dst.len) break;
            @memcpy(dst[pos .. pos + tok.len], tok);
            pos += tok.len;
        }
        self.debug_toks_len = 0;
        self.debug_blanks = 0;
        return dst[0..pos];
    }

    pub fn init() KeywordDecoder {
        var d: KeywordDecoder = undefined;
        d.initInPlace();
        return d;
    }

    pub fn reset(self: *KeywordDecoder) void {
        self.hyps[0] = .{};
        self.num_hyps = 1;
    }

    /// Step 1：计算单条活跃假设的声学 log-softmax（保持 `logprobs` 纯声学）与含 Aho-Corasick 偏置的剪枝分 `scores`。
    fn fillRowScores(
        self: *KeywordDecoder,
        h: usize,
        logits: []const f32,
        cg: *const ContextGraph,
    ) void {
        const lp_row = self.logprobs[h * VOCAB_SIZE ..][0..VOCAB_SIZE];
        const sc_row = self.scores[h * VOCAB_SIZE ..][0..VOCAB_SIZE];

        var mx: f32 = logits[0];
        for (logits[1..]) |v| mx = @max(mx, v);
        var sum_exp: f32 = 0;
        for (logits) |v| sum_exp += @exp(v - mx);
        const lse = mx + @log(sum_exp);
        const base_lp = self.prev[h].log_prob;
        const cur_state = self.prev[h].context_state;

        if (cur_state == 0) {
            for (0..VOCAB_SIZE) |k| {
                const lp = logits[k] - lse;
                lp_row[k] = lp;
                sc_row[k] = base_lp + lp;
            }
            // 快速路径：根节点仅直连出边具有非零 token_score（不含 terminal output_score 爆发项防 p=0.000 劫持）
            for (cg.edgesOf(0)) |e| {
                if (e.token != BLANK_ID and e.token != UNK_ID and e.token < VOCAB_SIZE) {
                    const nd = &cg.nodes.items[e.target];
                    sc_row[e.token] += nd.token_score;
                }
            }
        } else {
            for (0..VOCAB_SIZE) |k| {
                const lp = logits[k] - lse;
                lp_row[k] = lp;
                var ctx_s: f32 = 0;
                if (k != BLANK_ID and k != UNK_ID) {
                    const cres = cg.forwardOneStep(cur_state, @intCast(k));
                    ctx_s = cres.score - cg.nodes.items[cres.next_state].output_score;
                }
                sc_row[k] = base_lp + lp + ctx_s;
            }
        }
    }

    /// Steps 2–4：在已计入 `ctx_score` 的 `scores` 上选 Top-K、扩展合并，并检查全部活跃假设的纯声学触发条件。
    fn advanceBeam(
        self: *KeywordDecoder,
        cg: *const ContextGraph,
        frame_abs: u32,
    ) ?KeywordHit {
        const n_prev = self.num_hyps;
        // 2) 选 top-K（K <= MAX_ACTIVE_PATHS）
        const total = n_prev * VOCAB_SIZE;
        const k_take = @min(self.max_active_paths, total);
        var top_idx: [MAX_ACTIVE_PATHS]usize = undefined;
        var top_val: [MAX_ACTIVE_PATHS]f32 = undefined;
        var filled: usize = 0;
        for (0..total) |idx| {
            const val = self.scores[idx];
            if (filled < k_take) {
                var pos = filled;
                while (pos > 0 and val > top_val[pos - 1]) : (pos -= 1) {
                    top_val[pos] = top_val[pos - 1];
                    top_idx[pos] = top_idx[pos - 1];
                }
                top_val[pos] = val;
                top_idx[pos] = idx;
                filled += 1;
            } else if (val > top_val[k_take - 1]) {
                var pos = k_take - 1;
                while (pos > 0 and val > top_val[pos - 1]) : (pos -= 1) {
                    top_val[pos] = top_val[pos - 1];
                    top_idx[pos] = top_idx[pos - 1];
                }
                top_val[pos] = val;
                top_idx[pos] = idx;
            }
        }

        // 3) 扩展假设 + Aho-Corasick 状态推进 + 相同前缀去重合并（logAdd）
        // 注意：self.scores[flat_k] 已在 Step 1 剪枝前计入 ctx_score，切勿重复相加。
        var next_count: usize = 0;
        for (0..filled) |ti| {
            const flat_k = top_idx[ti];
            const h_idx = flat_k / VOCAB_SIZE;
            const new_tok: u16 = @intCast(flat_k % VOCAB_SIZE);

            var nh = self.prev[h_idx];
            if (new_tok != BLANK_ID and new_tok != UNK_ID) {
                if (nh.ys_len < MAX_HYP_TOKENS) {
                    nh.ys[nh.ys_len] = new_tok;
                    nh.ys_len += 1;
                }
                if (nh.probs_len < MAX_HYP_TOKENS) {
                    nh.ys_probs[nh.probs_len] = @exp(self.logprobs[flat_k]);
                    nh.probs_len += 1;
                }
                nh.num_trailing_blanks = 0;
                const cres = cg.forwardOneStep(nh.context_state, new_tok);
                nh.context_state = cres.next_state;
                if (cg.nodes.items[nh.context_state].token == -1) {
                    nh.resetBlank();
                }
            } else {
                nh.num_trailing_blanks +|= 1;
            }
            nh.log_prob = self.scores[flat_k];

            // 合并相同 ys 的假设（与 sherpa-onnx Hypotheses::Add 一致）
            var merged = false;
            for (0..next_count) |m| {
                if (self.hyps[m].sameTokens(&nh)) {
                    const total_lp = logAdd(self.hyps[m].log_prob, nh.log_prob);
                    if (nh.log_prob > self.hyps[m].log_prob) {
                        self.hyps[m] = nh;
                    }
                    self.hyps[m].log_prob = total_lp;
                    merged = true;
                    break;
                }
            }
            if (!merged and next_count < MAX_ACTIVE_PATHS) {
                self.hyps[next_count] = nh;
                next_count += 1;
            }
        }
        self.num_hyps = next_count;

        if (self.debug_enabled and filled > 0) {
            const top_tok: u16 = @intCast(top_idx[0] % VOCAB_SIZE);
            if (top_tok != BLANK_ID and top_tok != UNK_ID) {
                if (self.debug_toks_len >= self.debug_toks.len) {
                    std.mem.copyForwards(u16, self.debug_toks[0 .. self.debug_toks.len - 1], self.debug_toks[1..]);
                    self.debug_toks_len = @intCast(self.debug_toks.len - 1);
                }
                self.debug_toks[self.debug_toks_len] = top_tok;
                self.debug_toks_len += 1;
                self.debug_blanks = 0;
            } else {
                self.debug_blanks +|= 1;
            }
        }

        // 4) 仅检查当前得分最优假设（与 sherpa-onnx GetMostProbable 一致），防止低分残影假设（如 p=0.000 拼凑）抢先误触
        if (self.num_hyps > 0) {
            var best_i: usize = 0;
            for (1..self.num_hyps) |i| {
                if (self.hyps[i].log_prob > self.hyps[best_i].log_prob) best_i = i;
            }
            const hyp = &self.hyps[best_i];
            if (cg.isMatched(hyp.context_state)) |mstate_id| {
                const ms = &cg.nodes.items[mstate_id];
                const lvl: usize = ms.level;
                if (lvl > 0 and hyp.probs_len >= lvl and hyp.num_trailing_blanks > self.num_trailing_blanks) {
                    var sum_p: f32 = 0;
                    const start = hyp.probs_len - lvl;
                    for (hyp.ys_probs[start .. start + lvl]) |p| sum_p += p;
                    const mean_p = sum_p / @as(f32, @floatFromInt(lvl));
                    if (mean_p >= ms.ac_threshold) {
                        const out_hit: KeywordHit = .{
                            .phrase = ms.phrase,
                            .score = mean_p,
                            .keyword_id = ms.keyword_id,
                            .frame_offset = frame_abs,
                            .is_exit = std.mem.eql(u8, ms.phrase, "结束"),
                        };
                        self.reset();
                        return out_hit;
                    }
                }
            }
        }
        return null;
    }

    /// 对一帧组 encoder 输出（num_frames × 320）运行紧凑 beam 解码。
    /// 命中唤醒词时自动 reset beam 并返回 KeywordHit。
    pub fn decodeFrames(
        self: *KeywordDecoder,
        zf: *zipformer.Zipformer,
        enc_out: []const f32,
        cg: *const ContextGraph,
    ) !?KeywordHit {
        const num_frames = enc_out.len / zipformer.ENC_DIM;
        var hit: ?KeywordHit = null;

        for (0..num_frames) |t| {
            const enc_frame = enc_out[t * zipformer.ENC_DIM ..][0..zipformer.ENC_DIM];
            const n_prev = self.num_hyps;
            for (0..n_prev) |h| self.prev[h] = self.hyps[h];

            // 1) 对每条活跃假设跑 decoder + joiner + log_softmax（剪枝前计入 ctx_score）
            for (0..n_prev) |h| {
                const dec_out = try zf.runDecoder(self.prev[h].context());
                const logits = try zf.runJoiner(enc_frame, dec_out);
                self.fillRowScores(h, logits, cg);
            }

            if (self.advanceBeam(cg, self.frame_offset + @as(u32, @intCast(t)))) |h| {
                if (hit == null) hit = h;
            }
        }
        self.frame_offset += @intCast(num_frames);
        return hit;
    }
};

// ---------------------------------------------------------------------------
// 单元测试：Aho-Corasick + 14 行词表 + test_wavs 端到端唤醒命中
// ---------------------------------------------------------------------------

test "ContextGraph parses all 14 LX06 default keywords and matches via Aho-Corasick" {
    const gpa = std.testing.allocator;
    var cg = try ContextGraph.init(gpa, DEFAULT_KEYWORDS_SCORE, DEFAULT_KEYWORDS_THRESHOLD);
    defer cg.deinit(gpa);
    try cg.buildFromText(gpa, DEFAULT_KEYWORDS_TXT);

    try std.testing.expectEqual(@as(u16, 14), cg.num_keywords);

    // 喂入 "d òu b āo d òu b āo" 应命中 "@豆包豆包"
    const seq = [_][]const u8{ "d", "òu", "b", "āo", "d", "òu", "b", "āo" };
    var st: u16 = 0;
    for (seq) |sym| {
        const res = cg.forwardOneStep(st, tokenId(sym).?);
        st = res.next_state;
    }
    const mid = cg.isMatched(st) orelse return error.TestUnexpectedResult;
    try std.testing.expectEqualStrings("豆包豆包", cg.nodes.items[mid].phrase);
    try std.testing.expectEqual(@as(u16, 8), cg.nodes.items[mid].level);
    try std.testing.expectApproxEqAbs(@as(f32, 0.10), cg.nodes.items[mid].ac_threshold, 1e-6);

    // 喂入噪音前缀 + 退出词 "t íng x ià" 应经 fail 链回退并命中 "@结束"
    const seq2 = [_][]const u8{ "d", "òu", "t", "íng", "x", "ià" };
    st = 0;
    for (seq2) |sym| {
        const res = cg.forwardOneStep(st, tokenId(sym).?);
        st = res.next_state;
    }
    const mid2 = cg.isMatched(st) orelse return error.TestUnexpectedResult;
    try std.testing.expectEqualStrings("结束", cg.nodes.items[mid2].phrase);
    try std.testing.expectApproxEqAbs(@as(f32, 0.65), cg.nodes.items[mid2].ac_threshold, 1e-6);
}

fn readWavPcmS16(io: std.Io, path: []const u8, gpa: std.mem.Allocator) ![]i16 {
    const raw = try std.Io.Dir.cwd().readFileAlloc(io, path, gpa, .limited(4 << 20));
    defer gpa.free(raw);
    // 查找 RIFF WAVE 中的 "data" chunk
    var pos: usize = 12;
    while (pos + 8 <= raw.len) {
        const id = raw[pos .. pos + 4];
        const sz = std.mem.readInt(u32, raw[pos + 4 ..][0..4], .little);
        if (std.mem.eql(u8, id, "data")) {
            const payload = raw[pos + 8 .. @min(raw.len, pos + 8 + sz)];
            const n = payload.len / 2;
            const out = try gpa.alloc(i16, n);
            for (0..n) |i| out[i] = std.mem.readInt(i16, payload[i * 2 ..][0..2], .little);
            return out;
        }
        pos += 8 + sz + (sz & 1);
    }
    return error.InvalidWav;
}

test "end-to-end KWS spots keywords on test_wavs (en_0.wav + zh_0.wav)" {
    const gpa = std.testing.allocator;
    const dir = std.Io.Dir.cwd();
    const wz_path = "build/packed/kws_weights.bin";
    const g_path = "build/packed/kws_graph.flat.bin";
    const model_dir = ".refs/models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20/test_wavs";
    dir.access(std.testing.io, wz_path, .{}) catch return error.SkipZigTest;
    dir.access(std.testing.io, g_path, .{}) catch return error.SkipZigTest;
    dir.access(std.testing.io, model_dir ++ "/en_0.wav", .{}) catch return error.SkipZigTest;

    // 1) 加载 XZW1 + XGF1
    const wf = try dir.openFile(std.testing.io, wz_path, .{});
    const wmap = try std.posix.mmap(null, (try wf.stat(std.testing.io)).size, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, wf.handle, 0);
    wf.close(std.testing.io);
    defer std.posix.munmap(wmap);
    var wz = try weights_mod.Weights.parse(wmap, gpa);
    defer wz.deinit();

    const gf = try dir.openFile(std.testing.io, g_path, .{});
    const gmap = try std.posix.mmap(null, (try gf.stat(std.testing.io)).size, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, gf.handle, 0);
    gf.close(std.testing.io);
    defer std.posix.munmap(gmap);

    var zf = try zipformer.Zipformer.init(gmap, &wz, gpa);
    defer zf.deinit();

    // 2) 加载 test_wavs/keywords.txt（使用工程标定默认值 score=2.6, threshold=0.10）
    const kw_txt = try dir.readFileAlloc(std.testing.io, model_dir ++ "/keywords.txt", gpa, .limited(64 << 10));
    defer gpa.free(kw_txt);
    var cg = try ContextGraph.init(gpa, DEFAULT_KEYWORDS_SCORE, DEFAULT_KEYWORDS_THRESHOLD);
    defer cg.deinit(gpa);
    try cg.buildFromText(gpa, kw_txt);

    // 3) 端到端全链路验证（PCM -> Fbank -> Zipformer -> RNN-T Beam + Aho-Corasick）：
    //    - en_0.wav：英文正样本 -> 命中 @LIGHT_UP（命中即早停，兼顾 Debug 单测耗时）
    //    - zh_6.wav：中文正样本 -> 命中 @朱丽楠
    //    - zh_0.wav（前 3s）：中文负样本 -> 零误唤醒
    const cases = [_]struct { wav: []const u8, want: ?[]const u8, max_samples: usize }{
        .{ .wav = model_dir ++ "/en_0.wav", .want = "LIGHT_UP", .max_samples = 16000 * 7 },
        .{ .wav = model_dir ++ "/zh_6.wav", .want = "朱丽楠", .max_samples = 16000 * 4 },
        .{ .wav = model_dir ++ "/zh_0.wav", .want = null, .max_samples = 16000 * 3 },
    };

    var chunk_buf: [zipformer.CHUNK_SIZE * fbank_mod.NUM_BINS]f32 = undefined;
    for (cases) |c| {
        const pcm_full = try readWavPcmS16(std.testing.io, c.wav, gpa);
        defer gpa.free(pcm_full);
        const pcm = pcm_full[0..@min(pcm_full.len, c.max_samples)];

        // 按实时 90ms (1440 样本) 流式喂入 + 末尾 0.8s 静音 flush
        var tail_zeros: [12800]i16 = @splat(0);

        zf.reset();
        var dec = KeywordDecoder.init();
        var chunker = zipformer.FbankChunker{};
        var found: ?KeywordHit = null;

        const streams = [_][]const i16{ pcm, &tail_zeros };
        outer: for (streams) |sbuf| {
            var pos: usize = 0;
            while (pos < sbuf.len) {
                const n = chunker.acceptPcmS16(sbuf[pos..@min(sbuf.len, pos + 1440)]);
                pos += n;
                while (chunker.popChunk(&chunk_buf)) {
                    const enc_out = try zf.runEncoderChunk(&chunk_buf);
                    if (try dec.decodeFrames(&zf, enc_out, &cg)) |h| {
                        found = h;
                        break :outer;
                    }
                }
            }
        }

        if (c.want) |want_phrase| {
            const hit = found orelse {
                std.debug.print("KWS MISS on {s} (expected {s})\n", .{ c.wav, want_phrase });
                return error.TestUnexpectedResult;
            };
            std.debug.print("KWS HIT {s} -> @{s} (score={d:.3}, frame={d})\n", .{ c.wav, hit.phrase, hit.score, hit.frame_offset });
            try std.testing.expectEqualStrings(want_phrase, hit.phrase);
        } else {
            if (found) |h| {
                std.debug.print("KWS FALSE POSITIVE on {s} -> @{s} (score={d:.3})\n", .{ c.wav, h.phrase, h.score });
                return error.TestUnexpectedResult;
            }
            std.debug.print("KWS NEGATIVE OK {s} (0 false positives)\n", .{c.wav});
        }
    }
}

test "compileKeywordsConfig converts pinyin shorthand & raw phonemes and builds ContextGraph" {
    var buf: [4096]u8 = undefined;
    const compiled = try compileKeywordsConfig(
        "小智小智=xiao3 zhi4 xiao3 zhi4; 你好女儿=ni3 hao3 nv3 er2; L AY1 T AH1 P :2.2 #0.15 @LIGHT_UP",
        &buf,
    );
    try std.testing.expect(std.mem.indexOf(u8, compiled, "x iǎo zh ì x iǎo zh ì :2.5 #0.10 @小智小智") != null);
    try std.testing.expect(std.mem.indexOf(u8, compiled, "x iǎo zh i x iǎo zh i :2.2 #0.15 @小智小智") != null);
    try std.testing.expect(std.mem.indexOf(u8, compiled, "n ǐ h ǎo n ǚ ér :2.5 #0.10 @你好女儿") != null);
    try std.testing.expect(std.mem.indexOf(u8, compiled, "L AY1 T AH1 P :2.2 #0.15 @LIGHT_UP") != null);
    // 自动附带内置 6 条退出指令
    try std.testing.expect(std.mem.indexOf(u8, compiled, "@结束") != null);

    // 编译产物必须能直接构建 Aho-Corasick ContextGraph
    const gpa = std.testing.allocator;
    var cg = try ContextGraph.init(gpa, DEFAULT_KEYWORDS_SCORE, DEFAULT_KEYWORDS_THRESHOLD);
    defer cg.deinit(gpa);
    try cg.buildFromText(gpa, compiled);
    try std.testing.expect(cg.num_keywords >= 11);

    // 非法拼音必须返回错误
    try std.testing.expectError(error.InvalidPinyin, compileKeywordsConfig("坏词=xyz9", &buf));

    // 自定义 kws_threshold=0.22 时主词条与自动轻声变体均不得残留硬编码 #0.10 / #0.15
    const compiled_hi = try compileKeywordsConfigWithThreshold(
        "小智小智=xiao3 zhi4 xiao3 zhi4",
        0.22,
        &buf,
    );
    try std.testing.expect(std.mem.indexOf(u8, compiled_hi, "#0.22 @小智小智") != null);
    try std.testing.expect(std.mem.indexOf(u8, compiled_hi, "#0.10") == null);
    try std.testing.expect(std.mem.indexOf(u8, compiled_hi, "#0.15") == null);
    try std.testing.expect(std.mem.indexOf(u8, compiled_hi, ":2.2 #0.22 @小智小智") != null);
}

test "KeywordDecoder applies ContextGraph bias before top-K pruning and preserves pure acoustic prob" {
    const gpa = std.testing.allocator;
    var cg = try ContextGraph.init(gpa, 2.5, 0.05);
    defer cg.deinit(gpa);
    const tok_a = tokenId("x").?;
    const tok_b = tokenId("iǎo").?;
    try cg.addKeyword(gpa, &.{ tok_a, tok_b }, 2.5, 0.05, "小");
    try cg.finalize(gpa);

    var dec = KeywordDecoder.init();
    var logits: [VOCAB_SIZE]f32 = @splat(-20.0);

    // 帧 0/1：9 个诱饵 token 的声学 logit 均高于 target_tok（target_tok = -1.75，blk = -0.5，诱饵 = -1.7；
    // 经 log_softmax 后 lp(target) ≈ -2.64 -> p ≈ 0.0716 >= 0.05，而 9 个诱饵 lp ≈ -2.59 > -2.64）；
    // 若剪枝前不加 ctx_score=+2.5，target_tok 会直接被 9 个诱饵 + <blk> 挤出 Top-8。
    const step_toks = [_]u16{ tok_a, tok_b };
    for (step_toks, 0..) |target_tok, frame_idx| {
        @memset(&logits, -20.0);
        logits[BLANK_ID] = -0.5;
        var decoys: usize = 0;
        var k: u16 = 2;
        while (decoys < 9 and k < VOCAB_SIZE) : (k += 1) {
            if (k == tok_a or k == tok_b) continue;
            logits[k] = -1.7;
            decoys += 1;
        }
        logits[target_tok] = -1.75;

        const n_prev = dec.num_hyps;
        for (0..n_prev) |h| dec.prev[h] = dec.hyps[h];
        for (0..n_prev) |h| dec.fillRowScores(h, &logits, &cg);
        // 校验：logprobs 必须保持纯声学概率（< -2.6），scores 对目标 token 已计入 +2.5 偏置
        if (frame_idx == 0) {
            try std.testing.expect(dec.logprobs[tok_a] < -2.6);
            try std.testing.expectApproxEqAbs(dec.logprobs[tok_a] + 2.5, dec.scores[tok_a], 1e-4);
        }
        try std.testing.expect(dec.advanceBeam(&cg, @intCast(frame_idx)) == null);
    }

    // 帧 2：强 <blk> 结束，触发匹配，且命中分数为纯声学平均概率（< 0.12），不混入 ctx_score
    @memset(&logits, -20.0);
    logits[BLANK_ID] = 0.0;
    const n_prev = dec.num_hyps;
    for (0..n_prev) |h| dec.prev[h] = dec.hyps[h];
    for (0..n_prev) |h| dec.fillRowScores(h, &logits, &cg);
    const hit = dec.advanceBeam(&cg, 2) orelse return error.TestUnexpectedResult;
    try std.testing.expectEqualStrings("小", hit.phrase);
    try std.testing.expect(hit.score >= 0.05 and hit.score < 0.12);
}
