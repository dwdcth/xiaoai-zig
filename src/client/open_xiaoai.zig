//! open-xiaoai 服务端 WebSocket 客户端（Phase 4）。
//!
//! 严格对齐 `docs/audit/open-xiaoai-protocol.md` 与勘误 #7：
//!   - 根路径 WebSocket（默认 `:4399`），URL query `?u=&p=` / `?username=&password=` 提取 HTTP Basic Auth
//!   - 单键顶层信封：`{"Request":...}` / `{"Response":...}` / `{"Event":...}` / `{"Stream":...}`
//!   - **勘误 #7**：`Stream` 走 WebSocket **Binary 帧**，载荷是 **JSON 文本、音频 base64 在
//!     `bytes` 字段、线格式为裸 Stream 本体（无 `{"Stream":{...}}` 外层信封，
//!     `.refs/.../connect/data.go:113-120` `ParseStreamMessage` 只解裸本体；解码侧双格式兼容）**
//!   - 完整支持 9 个客户端 RPC command（`get_version`/`run_shell`/`stop_tts`/`start_play`/`stop_play`/
//!     `start_recording`/`stop_recording`/`continue_dialog`/`finish_dialog`）
//!   - 完整支持 `-switch` 多服务端语音切换（默认切换词 `小智模式,对话模式`）与 1s→30s 指数退避

const std = @import("std");
const lx06 = @import("../system/lx06.zig");

pub const CLIENT_VERSION = "1.0.0";
pub const DEFAULT_PORT: u16 = 4399;
pub const BACKOFF_MIN_MS: u32 = 1000;
pub const BACKOFF_MAX_MS: u32 = 30000;

// ---------------------------------------------------------------------------
// 1. URL 解析与 HTTP Basic Auth 提取
// ---------------------------------------------------------------------------

pub const ParsedWsUrl = struct {
    tls: bool,
    host: []const u8,
    port: u16,
    path: []const u8,
    username: []const u8 = "",
    password: []const u8 = "",
};

pub fn parseWsUrl(url: []const u8) !ParsedWsUrl {
    var tls = false;
    var rest = url;
    if (std.mem.startsWith(u8, rest, "ws://")) {
        rest = rest[5..];
    } else if (std.mem.startsWith(u8, rest, "wss://")) {
        tls = true;
        rest = rest[6..];
    } else return error.InvalidScheme;

    // 拆分 query（本地提取凭据，不发给服务端）
    var query: []const u8 = "";
    if (std.mem.indexOfScalar(u8, rest, '?')) |qi| {
        query = rest[qi + 1 ..];
        rest = rest[0..qi];
    }

    var path: []const u8 = "/";
    if (std.mem.indexOfScalar(u8, rest, '/')) |si| {
        path = rest[si..];
        rest = rest[0..si];
    }

    var host = rest;
    var port: u16 = if (tls) 443 else DEFAULT_PORT;
    if (std.mem.lastIndexOfScalar(u8, rest, ':')) |ci| {
        host = rest[0..ci];
        port = try std.fmt.parseInt(u16, rest[ci + 1 ..], 10);
    }
    if (host.len == 0) return error.MissingHost;

    var user: []const u8 = "";
    var pass: []const u8 = "";
    var qit = std.mem.splitScalar(u8, query, '&');
    while (qit.next()) |kv| {
        const eq = std.mem.indexOfScalar(u8, kv, '=') orelse continue;
        const k = kv[0..eq];
        const v = kv[eq + 1 ..];
        if (std.mem.eql(u8, k, "u") or std.mem.eql(u8, k, "username")) user = v else if (std.mem.eql(u8, k, "p") or std.mem.eql(u8, k, "password")) pass = v;
    }

    return .{
        .tls = tls,
        .host = host,
        .port = port,
        .path = path,
        .username = user,
        .password = pass,
    };
}

/// 生成 `Basic <base64(user:pass)>`（若无凭据返回 null）。
pub fn formatBasicAuth(user: []const u8, pass: []const u8, out_buf: []u8) !?[]const u8 {
    if (user.len == 0 or pass.len == 0) return null;
    var raw_buf: [256]u8 = undefined;
    const raw = try std.fmt.bufPrint(&raw_buf, "{s}:{s}", .{ user, pass });
    const enc_len = std.base64.standard.Encoder.calcSize(raw.len);
    if (6 + enc_len > out_buf.len) return error.NoSpaceLeft;
    @memcpy(out_buf[0..6], "Basic ");
    _ = std.base64.standard.Encoder.encode(out_buf[6 .. 6 + enc_len], raw);
    return out_buf[0 .. 6 + enc_len];
}

// ---------------------------------------------------------------------------
// 2. RFC 6455 轻量 WebSocket 帧编解码（供 open-xiaoai 与 doubao_o2 复用）
// ---------------------------------------------------------------------------

pub const WsOpcode = enum(u4) {
    cont = 0x0,
    text = 0x1,
    binary = 0x2,
    close = 0x8,
    ping = 0x9,
    pong = 0xA,
    _,
};

pub const WsFrame = struct {
    fin: bool,
    opcode: WsOpcode,
    payload: []u8,
};

/// 编码客户端发送帧（RFC 6455 强制 MASK=1）。返回写入 `out` 的总字节数。
pub fn encodeWsClientFrame(
    opcode: WsOpcode,
    payload: []const u8,
    mask_key: [4]u8,
    out: []u8,
) !usize {
    var pos: usize = 0;
    const hdr_len: usize = 2 + (if (payload.len < 126) @as(usize, 0) else if (payload.len <= 0xFFFF) @as(usize, 2) else @as(usize, 8)) + 4;
    if (hdr_len + payload.len > out.len) return error.NoSpaceLeft;

    out[pos] = 0x80 | @as(u8, @backingInt(opcode));
    pos += 1;
    if (payload.len < 126) {
        out[pos] = 0x80 | @as(u8, @intCast(payload.len));
        pos += 1;
    } else if (payload.len <= 0xFFFF) {
        out[pos] = 0x80 | 126;
        pos += 1;
        std.mem.writeInt(u16, out[pos..][0..2], @intCast(payload.len), .big);
        pos += 2;
    } else {
        out[pos] = 0x80 | 127;
        pos += 1;
        std.mem.writeInt(u64, out[pos..][0..8], @intCast(payload.len), .big);
        pos += 8;
    }
    @memcpy(out[pos..][0..4], &mask_key);
    pos += 4;
    for (payload, 0..) |b, i| out[pos + i] = b ^ mask_key[i & 3];
    return pos + payload.len;
}

/// 解码完整单帧（返回消耗字节数与帧视图；若带 mask 就地解掩码）。
/// `plen` 先判上界：防伪造 64 位长度做 `pos + len` 溢出/超额分配（评审 P2-11）。
pub const MAX_WS_PAYLOAD: u64 = 16 * 1024 * 1024;

pub fn decodeWsFrame(buf: []u8) !struct { frame: WsFrame, consumed: usize } {
    if (buf.len < 2) return error.IncompleteFrame;
    const fin = (buf[0] & 0x80) != 0;
    const opcode: WsOpcode = @fromBackingInt(@intCast(@as(u4, @truncate(buf[0] & 0x0F))));
    const masked = (buf[1] & 0x80) != 0;
    var plen: u64 = buf[1] & 0x7F;
    var pos: usize = 2;
    if (plen == 126) {
        if (buf.len < pos + 2) return error.IncompleteFrame;
        plen = std.mem.readInt(u16, buf[pos..][0..2], .big);
        pos += 2;
    } else if (plen == 127) {
        if (buf.len < pos + 8) return error.IncompleteFrame;
        plen = std.mem.readInt(u64, buf[pos..][0..8], .big);
        pos += 8;
    }
    if (plen > MAX_WS_PAYLOAD) return error.FrameTooLarge;
    var mask_key: [4]u8 = .{ 0, 0, 0, 0 };
    if (masked) {
        if (buf.len < pos + 4) return error.IncompleteFrame;
        @memcpy(&mask_key, buf[pos..][0..4]);
        pos += 4;
    }
    const len_u: usize = @intCast(plen);
    if (buf.len < pos + len_u) return error.IncompleteFrame;
    const payload = buf[pos .. pos + len_u];
    if (masked) {
        for (payload, 0..) |*b, i| b.* ^= mask_key[i & 3];
    }
    return .{
        .frame = .{ .fin = fin, .opcode = opcode, .payload = payload },
        .consumed = pos + len_u,
    };
}

// ---------------------------------------------------------------------------
// 3. 单键 JSON 信封 + Binary JSON/base64 Stream 编解码（勘误 #7）
// ---------------------------------------------------------------------------

pub const PlayingState = enum {
    Playing,
    Paused,
    Idle,
};

pub fn formatUuidV4(seed: u64, out: *[36]u8) []const u8 {
    var prng = std.Random.DefaultPrng.init(seed);
    var b: [16]u8 = undefined;
    prng.random().bytes(&b);
    b[6] = (b[6] & 0x0F) | 0x40;
    b[8] = (b[8] & 0x3F) | 0x80;
    const hex = "0123456789abcdef";
    const groups = [_]usize{ 4, 2, 2, 2, 6 };
    var p: usize = 0;
    var bi: usize = 0;
    for (groups, 0..) |g, gi| {
        if (gi > 0) {
            out[p] = '-';
            p += 1;
        }
        for (0..g) |_| {
            out[p] = hex[b[bi] >> 4];
            out[p + 1] = hex[b[bi] & 0x0F];
            p += 2;
            bi += 1;
        }
    }
    return out[0..36];
}

/// JSON 字符串字面量转义写入（id/msg/keyword 等插值域，评审 P1-9：含引号/
/// 反斜杠/控制字符的插值原样 `{s}` 进串会产出非法 JSON）。
pub fn writeJsonStr(w: *std.Io.Writer, s: []const u8) !void {
    try w.writeByte('"');
    for (s) |c| {
        switch (c) {
            '"' => try w.writeAll("\\\""),
            '\\' => try w.writeAll("\\\\"),
            '\n' => try w.writeAll("\\n"),
            '\r' => try w.writeAll("\\r"),
            '\t' => try w.writeAll("\\t"),
            else => if (c < 0x20) {
                try w.print("\\u{x:0>4}", .{c});
            } else {
                try w.writeByte(c);
            },
        }
    }
    try w.writeByte('"');
}

pub fn encodeResponseOk(id: []const u8, out: []u8) ![]const u8 {
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"Response\":{\"id\":");
    try writeJsonStr(w, id);
    try w.writeAll(",\"code\":0,\"msg\":\"success\"}}");
    return out[0..fbs.end];
}

pub fn encodeResponseErr(id: []const u8, msg: []const u8, out: []u8) ![]const u8 {
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"Response\":{\"id\":");
    try writeJsonStr(w, id);
    try w.writeAll(",\"code\":-1,\"msg\":");
    try writeJsonStr(w, msg);
    try w.writeAll("}}");
    return out[0..fbs.end];
}

pub fn encodeResponseDataRaw(id: []const u8, raw_json_data: []const u8, out: []u8) ![]const u8 {
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"Response\":{\"id\":");
    try writeJsonStr(w, id);
    try w.print(",\"data\":{s}}}}}", .{raw_json_data});
    return out[0..fbs.end];
}

pub fn encodeEventKws(id: []const u8, keyword: []const u8, out: []u8) ![]const u8 {
    return encodeEventKwsWithSpeaker(id, keyword, "", "", out);
}

/// 扩展 kws 事件编码，向后兼容附加端侧声纹 speaker_id 与 speaker_group。
pub fn encodeEventKwsWithSpeaker(
    id: []const u8,
    keyword: []const u8,
    speaker_id: []const u8,
    speaker_group: []const u8,
    out: []u8,
) ![]const u8 {
    return encodeEventKwsEx(id, keyword, speaker_id, speaker_group, false, out);
}

/// 扩展 kws 事件编码，额外在外放打断唤醒时附加 `"was_playing":true` 供服务端启用排空抑制。
pub fn encodeEventKwsEx(
    id: []const u8,
    keyword: []const u8,
    speaker_id: []const u8,
    speaker_group: []const u8,
    was_playing: bool,
    out: []u8,
) ![]const u8 {
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"Event\":{\"id\":");
    try writeJsonStr(w, id);
    try w.writeAll(",\"event\":\"kws\",\"data\":{\"Type\":\"Keyword\",\"Keyword\":");
    try writeJsonStr(w, keyword);
    if (speaker_id.len > 0) {
        try w.writeAll(",\"speaker_id\":");
        try writeJsonStr(w, speaker_id);
    }
    if (speaker_group.len > 0) {
        try w.writeAll(",\"speaker_group\":");
        try writeJsonStr(w, speaker_group);
    }
    if (was_playing) {
        try w.writeAll(",\"was_playing\":true");
    }
    try w.writeAll("}}}");
    return out[0..fbs.end];
}

pub fn encodeEventPlaying(id: []const u8, st: PlayingState, out: []u8) ![]const u8 {
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"Event\":{\"id\":");
    try writeJsonStr(w, id);
    // @tagName 是受控枚举字面量（Playing/Paused/Idle），无需转义
    try w.print(",\"event\":\"playing\",\"data\":\"{s}\"}}}}", .{@tagName(st)});
    return out[0..fbs.end];
}

/// 编码 Stream（用于 WebSocket **Binary 帧**，内容是 JSON + base64 `bytes`，勘误 #7）。
///
/// 线格式为**裸 Stream 本体**：`{"id":...,"tag":...,"bytes":"<base64>"}`——
/// Go 端 binary 帧直接 json 序列化 `Stream` 结构体，不经 AppMessage 信封
/// （`.refs/open-xiaoai/apps/client/services/connect/data.go:113-120`
/// `ParseStreamMessage` 只解裸本体；发送侧对称）。
pub fn encodeStreamJson(id: []const u8, tag: []const u8, raw_bytes: []const u8, gpa: std.mem.Allocator) ![]u8 {
    const b64_len = std.base64.standard.Encoder.calcSize(raw_bytes.len);
    const b64 = try gpa.alloc(u8, b64_len);
    defer gpa.free(b64);
    _ = std.base64.standard.Encoder.encode(b64, raw_bytes);
    // id/tag 走统一 JSON 转义（评审 P1-9）
    var out: std.ArrayList(u8) = .empty;
    errdefer out.deinit(gpa);
    try out.appendSlice(gpa, "{\"id\":");
    try appendJsonEscaped(&out, gpa, id);
    try out.appendSlice(gpa, ",\"tag\":");
    try appendJsonEscaped(&out, gpa, tag);
    try out.appendSlice(gpa, ",\"bytes\":\"");
    try out.appendSlice(gpa, b64);
    try out.appendSlice(gpa, "\"}");
    return out.toOwnedSlice(gpa);
}

pub const DecodedStream = struct {
    tag: []u8,
    bytes: []u8,

    pub fn deinit(self: *DecodedStream, gpa: std.mem.Allocator) void {
        gpa.free(self.tag);
        gpa.free(self.bytes);
    }
};

/// 解码 Binary 帧中的 Stream JSON 并把 base64 `bytes` 还原为裸 PCM。
/// 双格式兼容接收：裸本体 `{"id":...}`（契约/服务端现行）或旧外层
/// `{"Stream":{...}}`（本仓库历史格式）。
pub fn decodeStreamJson(json_bytes: []const u8, gpa: std.mem.Allocator) !DecodedStream {
    const parsed = try std.json.parseFromSlice(std.json.Value, gpa, json_bytes, .{});
    defer parsed.deinit();
    if (parsed.value != .object) return error.NotAStreamMessage;
    const root = parsed.value.object;
    const st_obj = if (root.get("Stream")) |st_val| st_val.object else root;
    const tag_str = (st_obj.get("tag") orelse return error.MissingTag).string;
    const b64_str = (st_obj.get("bytes") orelse return error.MissingBytes).string;

    const dec_len = try std.base64.standard.Decoder.calcSizeForSlice(b64_str);
    const pcm = try gpa.alloc(u8, dec_len);
    errdefer gpa.free(pcm);
    try std.base64.standard.Decoder.decode(pcm, b64_str);

    const tag_copy = try gpa.dupe(u8, tag_str);
    return .{ .tag = tag_copy, .bytes = pcm };
}

// ---------------------------------------------------------------------------
// 4. 9 个客户端 RPC Command 全集分发器 + `-switch` 端点轮换
// ---------------------------------------------------------------------------

pub const AudioConfig = struct {
    pcm: []const u8 = "noop",
    channels: u16 = 1,
    bits_per_sample: u16 = 16,
    sample_rate: u32 = 16000,
    period_size: u32 = 320,
    buffer_size: u32 = 1280,
};

pub const RpcAction = union(enum) {
    none,
    start_play: AudioConfig,
    stop_play,
    start_recording: AudioConfig,
    stop_recording,
    stop_tts,
    continue_dialog,
    finish_dialog,
};

pub const RpcDispatchResult = struct {
    response_json: []u8,
    action: RpcAction = .none,

    pub fn deinit(self: *RpcDispatchResult, gpa: std.mem.Allocator) void {
        gpa.free(self.response_json);
    }
};

/// 完整实现 open-xiaoai 9 个 command（audit §2.5）。
/// `exec_shell`: 单测时可传 false 避免外部子进程副作用，真机传 true 走 `lx06.runShell`。
pub fn dispatchRequest(io: ?std.Io, req_json: []const u8, gpa: std.mem.Allocator) !RpcDispatchResult {
    const parsed = try std.json.parseFromSlice(std.json.Value, gpa, req_json, .{});
    defer parsed.deinit();
    const req = (parsed.value.object.get("Request") orelse return error.NotARequest).object;
    const id = (req.get("id") orelse return error.MissingId).string;
    const cmd = (req.get("command") orelse return error.MissingCommand).string;

    var buf: [512]u8 = undefined;
    if (std.mem.eql(u8, cmd, "get_version")) {
        const s = try encodeResponseDataRaw(id, "\"" ++ CLIENT_VERSION ++ "\"", &buf);
        return .{ .response_json = try gpa.dupe(u8, s) };
    }
    if (std.mem.eql(u8, cmd, "run_shell")) {
        const script = if (req.get("payload")) |pv| switch (pv) {
            .string => |st| st,
            else => "",
        } else "";
        if (io == null) {
            const s = try encodeResponseDataRaw(id, "{\"stdout\":\"\",\"stderr\":\"\",\"exit_code\":0}", &buf);
            return .{ .response_json = try gpa.dupe(u8, s) };
        }
        var sr = try lx06.runShell(io.?, script, gpa);
        defer sr.deinit(gpa);
        var out_json: std.ArrayList(u8) = .empty;
        errdefer out_json.deinit(gpa);
        try out_json.appendSlice(gpa, "{\"Response\":{\"id\":\"");
        try out_json.appendSlice(gpa, id);
        try out_json.appendSlice(gpa, "\",\"data\":{\"stdout\":");
        try appendJsonEscaped(&out_json, gpa, sr.stdout);
        try out_json.appendSlice(gpa, ",\"stderr\":");
        try appendJsonEscaped(&out_json, gpa, sr.stderr);
        // Zig 格式串里 `}}` 转义为字面 `}`：data/Response/根三层闭合需 3 个
        // `}`（{d} 收尾 1 个 + 6 个花括号字符，与 ox_rpc.sendShellResponse
        // 同构）。此前漏第 3 个 `}`——输出 JSON 在 exit_code 后截断，对端
        // json.Unmarshal 报 "unexpected end of JSON input"（评审 P0-1）。
        try out_json.print(gpa, ",\"exit_code\":{d}}}}}}}", .{sr.exit_code});
        return .{ .response_json = try out_json.toOwnedSlice(gpa) };
    }
    if (std.mem.eql(u8, cmd, "stop_tts")) {
        const s = try encodeResponseOk(id, &buf);
        return .{ .response_json = try gpa.dupe(u8, s), .action = .stop_tts };
    }
    if (std.mem.eql(u8, cmd, "start_play")) {
        const ac = parseAudioConfig(req.get("payload"), 24000);
        const s = try encodeResponseOk(id, &buf);
        return .{ .response_json = try gpa.dupe(u8, s), .action = .{ .start_play = ac } };
    }
    if (std.mem.eql(u8, cmd, "stop_play")) {
        const s = try encodeResponseOk(id, &buf);
        return .{ .response_json = try gpa.dupe(u8, s), .action = .stop_play };
    }
    if (std.mem.eql(u8, cmd, "start_recording")) {
        const ac = parseAudioConfig(req.get("payload"), 16000);
        const s = try encodeResponseOk(id, &buf);
        return .{ .response_json = try gpa.dupe(u8, s), .action = .{ .start_recording = ac } };
    }
    if (std.mem.eql(u8, cmd, "stop_recording")) {
        const s = try encodeResponseOk(id, &buf);
        return .{ .response_json = try gpa.dupe(u8, s), .action = .stop_recording };
    }
    if (std.mem.eql(u8, cmd, "continue_dialog")) {
        const s = try encodeResponseOk(id, &buf);
        return .{ .response_json = try gpa.dupe(u8, s), .action = .continue_dialog };
    }
    if (std.mem.eql(u8, cmd, "finish_dialog")) {
        const s = try encodeResponseOk(id, &buf);
        return .{ .response_json = try gpa.dupe(u8, s), .action = .finish_dialog };
    }

    var msg_buf: [128]u8 = undefined;
    const msg = std.fmt.bufPrint(&msg_buf, "command not found: {s}", .{cmd}) catch "command not found";
    const s = try encodeResponseErr(id, msg, &buf);
    return .{ .response_json = try gpa.dupe(u8, s) };
}

/// 从 payload Value 提取 AudioConfig（数值带上界防护，超界保留默认）。
pub fn parseAudioConfig(val_opt: ?std.json.Value, default_rate: u32) AudioConfig {
    var ac = AudioConfig{ .sample_rate = default_rate };
    const v = val_opt orelse return ac;
    if (v != .object) return ac;
    const o = v.object;
    // 数值上界防护（评审 P2-11）：非法大数保留默认值，而非 @intCast 溢出 panic
    if (o.get("channels")) |x| if (x == .integer and x.integer > 0 and x.integer <= std.math.maxInt(u16)) {
        ac.channels = @intCast(x.integer);
    };
    if (o.get("bits_per_sample")) |x| if (x == .integer and x.integer > 0 and x.integer <= std.math.maxInt(u16)) {
        ac.bits_per_sample = @intCast(x.integer);
    };
    if (o.get("sample_rate")) |x| if (x == .integer and x.integer > 0 and x.integer <= std.math.maxInt(u32)) {
        ac.sample_rate = @intCast(x.integer);
    };
    if (o.get("period_size")) |x| if (x == .integer and x.integer > 0 and x.integer <= std.math.maxInt(u32)) {
        ac.period_size = @intCast(x.integer);
    };
    if (o.get("buffer_size")) |x| if (x == .integer and x.integer > 0 and x.integer <= std.math.maxInt(u32)) {
        ac.buffer_size = @intCast(x.integer);
    };
    return ac;
}

fn appendJsonEscaped(list: *std.ArrayList(u8), gpa: std.mem.Allocator, s: []const u8) !void {
    try list.append(gpa, '"');
    for (s) |c| {
        switch (c) {
            '"' => try list.appendSlice(gpa, "\\\""),
            '\\' => try list.appendSlice(gpa, "\\\\"),
            '\n' => try list.appendSlice(gpa, "\\n"),
            '\r' => try list.appendSlice(gpa, "\\r"),
            '\t' => try list.appendSlice(gpa, "\\t"),
            else => if (c < 0x20) try list.print(gpa, "\\u{x:0>4}", .{c}) else try list.append(gpa, c),
        }
    }
    try list.append(gpa, '"');
}

/// 分隔符在 `buf[i]`（须为码点边界）处的字节长度：ASCII `,` 为 1、
/// 全角 `，`（EF BC 8C）为 3；非分隔符返回 0。
fn sepLenAt(buf: []const u8, i: usize) usize {
    if (buf[i] == ',') return 1;
    if (buf.len - i >= 3 and std.mem.eql(u8, buf[i .. i + 3], "，")) return 3;
    return 0;
}

/// 以 `,` / `，` 切分关键词列表的码点感知迭代器。
///
/// 取代 `std.mem.tokenizeAny(u8, list, ",，")`：后者把分隔符当**字节
/// 集合**——`，` = EF BC 8C 的三个字节散入集合后，任何含这些字节的
/// 汉字（如「式」E5 BC 8F、「区」E5 8C BA）都会被从中间切开，产生
/// 「…模\xE5」「\x8F」这类残缺 token，切换词匹配随之错乱（e2e P2-4
/// 唯一 FAIL 的根因）。本迭代器沿码点边界扫描，只在完整码点处比较
/// 分隔符，多字节字符永不被切开；非法引导字节退化为单字节前进
/// （容错不 panic，尾部截断序列钳制到缓冲末尾）。
pub const KeywordIter = struct {
    buf: []const u8,
    i: usize = 0,

    /// 下一个 token（未 trim，调用方按需 trim " \t"）；耗尽返回 null。
    /// 连续分隔符视为一个，不产出空 token（与 tokenizeAny 语义一致）。
    pub fn next(self: *KeywordIter) ?[]const u8 {
        while (self.i < self.buf.len) {
            const s = sepLenAt(self.buf, self.i);
            if (s == 0) break;
            self.i += s;
        }
        if (self.i >= self.buf.len) return null;
        const start = self.i;
        while (self.i < self.buf.len) {
            if (sepLenAt(self.buf, self.i) > 0) break;
            const step = std.unicode.utf8ByteSequenceLength(self.buf[self.i]) catch 1;
            self.i = @min(self.buf.len, self.i + step);
        }
        return self.buf[start..self.i];
    }
};

pub fn splitKeywords(list: []const u8) KeywordIter {
    return .{ .buf = list };
}

/// 客户端管理器（支持 `-switch` 多端点切换与 1s→30s 重连退避）。
pub const Client = struct {
    server_url: []const u8 = "",
    servers: []const []const u8 = &.{},
    current_index: usize = 0,
    switch_mode: bool = false,
    switch_keywords: []const u8 = "小智模式,对话模式",
    backoff_ms: u32 = BACKOFF_MIN_MS,
    connected: bool = false,
    recording: bool = false,
    playing: bool = false,

    pub fn activeUrl(self: *const Client) []const u8 {
        if (self.servers.len > 0) return self.servers[self.current_index % self.servers.len];
        return self.server_url;
    }

    /// 本地匹配 `-switch-keywords`（默认「小智模式,对话模式」）；命中返回 true 并切到下一个服务端。
    pub fn checkSwitchInstruction(self: *Client, user_text: []const u8) bool {
        if (!self.switch_mode or self.servers.len <= 1) return false;
        var it = splitKeywords(self.switch_keywords);
        while (it.next()) |kw| {
            const k = std.mem.trim(u8, kw, " \t");
            if (k.len > 0 and std.mem.indexOf(u8, user_text, k) != null) {
                self.current_index = (self.current_index + 1) % self.servers.len;
                self.connected = false;
                return true;
            }
        }
        return false;
    }

    pub fn onConnectSuccess(self: *Client) void {
        self.connected = true;
        self.backoff_ms = BACKOFF_MIN_MS;
    }

    pub fn nextBackoffMs(self: *Client) u32 {
        const cur = self.backoff_ms;
        self.backoff_ms = @min(BACKOFF_MAX_MS, self.backoff_ms * 2);
        return cur;
    }
};

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "client carries server url" {
    const c = Client{ .server_url = "ws://192.168.1.10:4399" };
    try std.testing.expect(c.server_url.len > 0);
}

test "parseWsUrl extracts Basic Auth from query and strips credentials" {
    const u = try parseWsUrl("ws://192.168.1.10:4399/?u=admin&p=secret123");
    try std.testing.expect(!u.tls);
    try std.testing.expectEqualStrings("192.168.1.10", u.host);
    try std.testing.expectEqual(@as(u16, 4399), u.port);
    try std.testing.expectEqualStrings("/", u.path);
    try std.testing.expectEqualStrings("admin", u.username);
    try std.testing.expectEqualStrings("secret123", u.password);

    var abuf: [128]u8 = undefined;
    const hdr = (try formatBasicAuth(u.username, u.password, &abuf)).?;
    try std.testing.expectEqualStrings("Basic YWRtaW46c2VjcmV0MTIz", hdr);
}

test "WebSocket Binary Stream encodes JSON with base64 bytes (Erratum #7)" {
    const gpa = std.testing.allocator;
    const sample_pcm = [_]u8{ 0x01, 0x02, 0xFE, 0x7F, 0x00, 0x80 };
    var uuid_buf: [36]u8 = undefined;
    const id = formatUuidV4(0x1234, &uuid_buf);

    const json_payload = try encodeStreamJson(id, "record", &sample_pcm, gpa);
    defer gpa.free(json_payload);

    // 裸 Stream 本体：不得带 {"Stream":{...}} 外层信封（Round 2 协议裁决，
    // 与 Go 端 ParseStreamMessage 对齐）
    try std.testing.expect(std.mem.indexOf(u8, json_payload, "\"Stream\"") == null);
    try std.testing.expect(std.mem.startsWith(u8, json_payload, "{\"id\":\""));

    // 封装成 RFC 6455 Binary 帧并回环解码
    var wire: [512]u8 = undefined;
    const n = try encodeWsClientFrame(.binary, json_payload, .{ 0x12, 0x34, 0x56, 0x78 }, &wire);
    const dec_frame = try decodeWsFrame(wire[0..n]);
    try std.testing.expectEqual(WsOpcode.binary, dec_frame.frame.opcode);

    var st = try decodeStreamJson(dec_frame.frame.payload, gpa);
    defer st.deinit(gpa);
    try std.testing.expectEqualStrings("record", st.tag);
    try std.testing.expectEqualSlices(u8, &sample_pcm, st.bytes);

    // 解码侧双格式兼容：旧外层 {"Stream":{...}} 也能解
    var legacy_buf: [256]u8 = undefined;
    const legacy = try std.fmt.bufPrint(&legacy_buf, "{{\"Stream\":{{\"id\":\"x\",\"tag\":\"play\",\"bytes\":\"AAEC\"}}}}", .{});
    var st2 = try decodeStreamJson(legacy, gpa);
    defer st2.deinit(gpa);
    try std.testing.expectEqualStrings("play", st2.tag);
    try std.testing.expectEqualSlices(u8, &[_]u8{ 0, 1, 2 }, st2.bytes);
}

test "dispatchRequest handles all 9 RPC commands and rejects unknown command" {
    const gpa = std.testing.allocator;
    const cmds = [_]struct { req: []const u8, expect_substr: []const u8 }{
        .{ .req = "{\"Request\":{\"id\":\"1\",\"command\":\"get_version\"}}", .expect_substr = "\"1.0.0\"" },
        .{ .req = "{\"Request\":{\"id\":\"2\",\"command\":\"run_shell\",\"payload\":\"echo hi\"}}", .expect_substr = "\"exit_code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"3\",\"command\":\"stop_tts\"}}", .expect_substr = "\"code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"4\",\"command\":\"start_play\",\"payload\":{\"sample_rate\":24000}}}", .expect_substr = "\"code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"5\",\"command\":\"stop_play\"}}", .expect_substr = "\"code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"6\",\"command\":\"start_recording\",\"payload\":{\"sample_rate\":16000}}}", .expect_substr = "\"code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"7\",\"command\":\"stop_recording\"}}", .expect_substr = "\"code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"8\",\"command\":\"continue_dialog\"}}", .expect_substr = "\"code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"9\",\"command\":\"finish_dialog\"}}", .expect_substr = "\"code\":0" },
        .{ .req = "{\"Request\":{\"id\":\"10\",\"command\":\"bogus_cmd\"}}", .expect_substr = "\"code\":-1" },
    };
    for (cmds) |c| {
        var r = try dispatchRequest(null, c.req, gpa);
        defer r.deinit(gpa);
        try std.testing.expect(std.mem.indexOf(u8, r.response_json, c.expect_substr) != null);
    }
}

test "Client -switch rotates endpoints on keyword and applies exponential backoff" {
    const urls = [_][]const u8{ "ws://192.168.1.10:4399", "ws://192.168.1.10:4400" };
    var c = Client{ .servers = &urls, .switch_mode = true };
    try std.testing.expectEqualStrings("ws://192.168.1.10:4399", c.activeUrl());
    try std.testing.expect(!c.checkSwitchInstruction("今天天气怎么样"));
    try std.testing.expect(c.checkSwitchInstruction("帮我切换到小智模式"));
    try std.testing.expectEqualStrings("ws://192.168.1.10:4400", c.activeUrl());
    try std.testing.expect(c.checkSwitchInstruction("进入对话模式"));
    try std.testing.expectEqualStrings("ws://192.168.1.10:4399", c.activeUrl());

    try std.testing.expectEqual(@as(u32, 1000), c.nextBackoffMs());
    try std.testing.expectEqual(@as(u32, 2000), c.nextBackoffMs());
    c.onConnectSuccess();
    try std.testing.expectEqual(@as(u32, 1000), c.nextBackoffMs());
}

test "splitKeywords：中英文逗号混合列表按码点切分不产生残字节" {
    // 「式」E5 BC 8F 与「，」EF BC 8C 共享字节 BC——旧 tokenizeAny 按
    // 字节匹配分隔符，会把「小智模式」切成「小智模\xE5」+「\x8F」
    // （e2e P2-4 根因）。码点感知切分必须产出完整关键词。
    var it = splitKeywords("小智模式，对话模式, 唤醒小明，");
    try std.testing.expectEqualStrings("小智模式", it.next().?);
    try std.testing.expectEqualStrings("对话模式", it.next().?);
    try std.testing.expectEqualStrings(" 唤醒小明", it.next().?); // 前导空格保留：trim 是调用方职责
    try std.testing.expectEqual(@as(?[]const u8, null), it.next());

    // 连续分隔符 / 纯分隔符 / 空列表：不产出任何 token
    var it2 = splitKeywords("，，,,");
    try std.testing.expectEqual(@as(?[]const u8, null), it2.next());
    var it3 = splitKeywords("");
    try std.testing.expectEqual(@as(?[]const u8, null), it3.next());
}

test "checkSwitchInstruction 回归：两个汉字服务器的切换词不被字节级切开（e2e P2-4）" {
    // e2e 二阶段 P2-4 实测场景：切换词列表经 tokenizeAny 按字节切分后
    // 产生「\x8F」残片，识别文本里「叫」（E5 8F 8A，含 8F 字节）这类
    // 普通汉字即误命中切换词（错切到另一台服务器）。码点感知切分后：
    // 该命中的命中，普通对话不再误触发。
    const urls = [_][]const u8{ "ws://192.168.1.10:4399", "ws://192.168.1.11:4399" };
    var c = Client{
        .servers = &urls,
        .switch_mode = true,
        .switch_keywords = "切换到客厅模式，切换到书房模式",
    };
    try std.testing.expect(c.checkSwitchInstruction("好的，切换到客厅模式"));
    try std.testing.expectEqualStrings("ws://192.168.1.11:4399", c.activeUrl());
    // 「叫」E5 8F 8A 含 8F 字节：旧实现在此误命中残片「\x8F」而切换
    try std.testing.expect(!c.checkSwitchInstruction("帮我叫个闹钟"));
    try std.testing.expectEqualStrings("ws://192.168.1.11:4399", c.activeUrl());
    // 全角逗号分隔的第二个关键词完整可命中
    try std.testing.expect(c.checkSwitchInstruction("请帮我切换到书房模式"));
    try std.testing.expectEqualStrings("ws://192.168.1.10:4399", c.activeUrl());
}

test "dispatchRequest run_shell 真执行路径输出合法 JSON（std.json 往返，P0-1 回归）" {
    const gpa = std.testing.allocator;
    // 真 shell 路径（io != null）：老代码格式串漏第 3 个 `}`，输出在
    // exit_code 后截断——std.json 解析必失败
    var r = try dispatchRequest(
        std.testing.io,
        "{\"Request\":{\"id\":\"rs-1\",\"command\":\"run_shell\",\"payload\":\"echo p0fix\"}}",
        gpa,
    );
    defer r.deinit(gpa);
    try std.testing.expect(std.mem.endsWith(u8, r.response_json, "}}}"));

    const parsed = try std.json.parseFromSlice(std.json.Value, gpa, r.response_json, .{});
    defer parsed.deinit();
    try std.testing.expect(parsed.value == .object);
    const resp = parsed.value.object.get("Response").?;
    try std.testing.expectEqualStrings("rs-1", resp.object.get("id").?.string);
    const data = resp.object.get("data").?.object;
    try std.testing.expect(std.mem.indexOf(u8, data.get("stdout").?.string, "p0fix") != null);
    try std.testing.expectEqual(@as(i64, 0), data.get("exit_code").?.integer);

    // 空 shell 路径（io == null）同做往返校验
    var r2 = try dispatchRequest(null, "{\"Request\":{\"id\":\"rs-2\",\"command\":\"run_shell\",\"payload\":\"x\"}}", gpa);
    defer r2.deinit(gpa);
    const parsed2 = try std.json.parseFromSlice(std.json.Value, gpa, r2.response_json, .{});
    defer parsed2.deinit();
    const resp2 = parsed2.value.object.get("Response").?;
    try std.testing.expectEqualStrings("rs-2", resp2.object.get("id").?.string);
    try std.testing.expectEqual(@as(i64, 0), resp2.object.get("data").?.object.get("exit_code").?.integer);
}

test "Response/Event 编码器插值统一 JSON 转义（P1-9 回归）" {
    const gpa = std.testing.allocator;
    var buf: [256]u8 = undefined;

    // id/msg 含引号、反斜杠、换行：老代码 {s} 直插产出非法 JSON
    const j_err = try encodeResponseErr("i\"d", "ms\"g\\x\ny", &buf);
    const p1 = try std.json.parseFromSlice(std.json.Value, gpa, j_err, .{});
    defer p1.deinit();
    const resp = p1.value.object.get("Response").?;
    try std.testing.expectEqualStrings("i\"d", resp.object.get("id").?.string);
    try std.testing.expectEqualStrings("ms\"g\\x\ny", resp.object.get("msg").?.string);
    try std.testing.expectEqual(@as(i64, -1), resp.object.get("code").?.integer);

    const j_kws = try encodeEventKws("id1", "唤\"醒\\词", &buf);
    const p2 = try std.json.parseFromSlice(std.json.Value, gpa, j_kws, .{});
    defer p2.deinit();
    const ev = p2.value.object.get("Event").?;
    try std.testing.expectEqualStrings("kws", ev.object.get("event").?.string);
    try std.testing.expectEqualStrings("唤\"醒\\词", ev.object.get("data").?.object.get("Keyword").?.string);
    try std.testing.expect(ev.object.get("data").?.object.get("was_playing") == null);

    const j_kws_pb = try encodeEventKwsEx("id2", "小智小智", "我", "adult_male", true, &buf);
    const p2b = try std.json.parseFromSlice(std.json.Value, gpa, j_kws_pb, .{});
    defer p2b.deinit();
    try std.testing.expectEqual(true, p2b.value.object.get("Event").?.object.get("data").?.object.get("was_playing").?.bool);

    const j_ok = try encodeResponseOk("plain", &buf);
    const p3 = try std.json.parseFromSlice(std.json.Value, gpa, j_ok, .{});
    defer p3.deinit();
    try std.testing.expectEqual(@as(i64, 0), p3.value.object.get("Response").?.object.get("code").?.integer);

    // Stream 编码器 id/tag 转义往返
    const j_stream = try encodeStreamJson("i\"d", "ta\"g", &[_]u8{ 1, 2 }, gpa);
    defer gpa.free(j_stream);
    const p4 = try std.json.parseFromSlice(std.json.Value, gpa, j_stream, .{});
    defer p4.deinit();
    try std.testing.expectEqualStrings("i\"d", p4.value.object.get("id").?.string);
    try std.testing.expectEqualStrings("ta\"g", p4.value.object.get("tag").?.string);
}

test "decodeWsFrame 巨型 plen 上界防护（P2-11 回归）" {
    // 伪造 64 位长度 2^40：先于 IncompleteFrame/溢出报 FrameTooLarge
    var frame: [10]u8 = undefined;
    frame[0] = 0x82;
    frame[1] = 0x80 | 127;
    var huge: u64 = 1 << 40;
    std.mem.writeInt(u64, frame[2..10], huge, .big);
    try std.testing.expectError(error.FrameTooLarge, decodeWsFrame(&frame));
    huge = 4;
    std.mem.writeInt(u64, frame[2..10], huge, .big);
    try std.testing.expectError(error.IncompleteFrame, decodeWsFrame(&frame));
}

test "parseAudioConfig 数值上界防护（P2-11 回归）" {
    // 非法大数（超 u16/u32）保留默认值，不 panic
    const parsed = try std.json.parseFromSlice(
        std.json.Value,
        std.testing.allocator,
        "{\"channels\":70000,\"bits_per_sample\":99999,\"sample_rate\":5000000000,\"period_size\":4294967296,\"buffer_size\":3}",
        .{},
    );
    defer parsed.deinit();
    const ac = parseAudioConfig(parsed.value, 24000);
    try std.testing.expectEqual(@as(u16, 1), ac.channels);
    try std.testing.expectEqual(@as(u16, 16), ac.bits_per_sample);
    try std.testing.expectEqual(@as(u32, 24000), ac.sample_rate);
    try std.testing.expectEqual(@as(u32, 320), ac.period_size);
    try std.testing.expectEqual(@as(u32, 3), ac.buffer_size);
}
