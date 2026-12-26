//! 火山引擎豆包 O2 实时语音 WebSocket/TLS 客户端（Phase 4）。
//!
//! 严格对齐 `docs/audit/lx06-dsp-protocol.md` H 节与勘误 #6：
//!   - 端点：`wss://openspeech.bytedance.com/api/v3/realtime/dialogue`（`std.crypto.tls.Client` 零 OpenSSL）
//!   - 鉴权头：`X-Api-Key` / `X-Api-Resource-Id: volc.speech.dialog` / `X-Api-App-Key: PlgvMymc7f3tQnJ6`
//!   - **勘误 #6**：上行固定 **`640 B / 20 ms` 16kHz 单声道 S16_LE 裸 PCM**（EventId=200，非 Opus）；
//!     下行 `352` 事件为 **`24 kHz 单声道 S16_LE` 裸 PCM**
//!   - 完整二进制帧编解码、会话生命周期（1→50→100→150→200/300/400→102→2）、`websearch`、
//!     以及本地取消围栏（`response.cancel` 播报打断）

const std = @import("std");
const open_xiaoai = @import("open_xiaoai.zig");

pub const DEFAULT_URL = "wss://openspeech.bytedance.com/api/v3/realtime/dialogue";
pub const DEFAULT_RESOURCE_ID = "volc.speech.dialog";
pub const DEFAULT_APP_KEY = "PlgvMymc7f3tQnJ6";
pub const UPLINK_PCM_BYTES: usize = 640; // 20ms @ 16kHz mono S16_LE (320 samples)
pub const DOWNLINK_SAMPLE_RATE: u32 = 24000;

pub const MessageType = enum(u4) {
    full_client_request = 0x1,
    audio_only_request = 0x2,
    full_server_response = 0x9,
    audio_only_response = 0xB,
    error_info = 0xF,
    _,
};

pub const Serialization = enum(u4) {
    raw = 0x0,
    json = 0x1,
    _,
};

pub const Compression = enum(u4) {
    none = 0x0,
    gzip = 0x1,
    _,
};

pub const EventId = enum(u32) {
    start_connection = 1,
    finish_connection = 2,
    connection_started = 50,
    connection_failed = 51,
    connection_finished = 52,
    start_session = 100,
    finish_session = 102,
    session_started = 150,
    session_finished = 152,
    session_failed = 153,
    usage = 154,
    task_request = 200,
    say_hello = 300,
    tts_start = 350,
    tts_response = 352,
    tts_ended = 359,
    end_asr = 400,
    asr_info = 450,
    asr_response = 451,
    asr_ended = 459,
    chat_response = 550,
    chat_ended = 559,
    dialog_common_error = 599,
    _,

    pub fn isConnectionScoped(self: EventId) bool {
        return switch (self) {
            .start_connection, .finish_connection, .connection_started, .connection_failed, .connection_finished => true,
            else => false,
        };
    }
};

// ---------------------------------------------------------------------------
// 1. O2 二进制帧编解码（audit H.2）
// ---------------------------------------------------------------------------

pub const DecodedFrame = struct {
    msg_type: MessageType,
    serialization: Serialization,
    compression: Compression,
    event_id: EventId,
    error_code: u32 = 0,
    session_id: []const u8 = "",
    payload: []const u8 = "",
};

/// 编码 O2 客户端二进制帧（`byte0=0x11`, `flags=0x4` 含 event）。
pub fn encodeFrame(
    msg_type: MessageType,
    serialization: Serialization,
    event_id: EventId,
    session_id: ?[]const u8,
    payload: []const u8,
    out: []u8,
) !usize {
    const need_sid = !event_id.isConnectionScoped();
    const sid = session_id orelse "";
    const total = 4 + 4 + (if (need_sid) 4 + sid.len else 0) + 4 + payload.len;
    if (total > out.len) return error.NoSpaceLeft;

    var p: usize = 0;
    out[p] = 0x11; // version=1, header_size=1*4B
    out[p + 1] = (@as(u8, @backingInt(msg_type)) << 4) | 0x04; // flags=0x4 (has event)
    out[p + 2] = (@as(u8, @backingInt(serialization)) << 4) | 0x00; // compression=none
    out[p + 3] = 0x00;
    p += 4;

    std.mem.writeInt(u32, out[p..][0..4], @backingInt(event_id), .big);
    p += 4;

    if (need_sid) {
        std.mem.writeInt(u32, out[p..][0..4], @intCast(sid.len), .big);
        p += 4;
        @memcpy(out[p .. p + sid.len], sid);
        p += sid.len;
    }

    std.mem.writeInt(u32, out[p..][0..4], @intCast(payload.len), .big);
    p += 4;
    @memcpy(out[p .. p + payload.len], payload);
    p += payload.len;
    return p;
}

/// 解码 O2 服务端二进制帧（audit H.2）。
pub fn decodeFrame(data: []const u8) !DecodedFrame {
    if (data.len < 4) return error.FrameTooShort;
    const hdr_bytes: usize = @as(usize, data[0] & 0x0F) * 4;
    if (hdr_bytes < 4 or data.len < hdr_bytes) return error.BadHeader;

    const msg_type: MessageType = @fromBackingInt(@intCast(@as(u4, @truncate(data[1] >> 4))));
    const flags: u4 = @truncate(data[1] & 0x0F);
    const serialization: Serialization = @fromBackingInt(@intCast(@as(u4, @truncate(data[2] >> 4))));
    const compression: Compression = @fromBackingInt(@intCast(@as(u4, @truncate(data[2] & 0x0F))));

    var p: usize = hdr_bytes;
    var err_code: u32 = 0;
    if (msg_type == .error_info) {
        if (p + 4 > data.len) return error.FrameTooShort;
        err_code = std.mem.readInt(u32, data[p..][0..4], .big);
        p += 4;
        var payload: []const u8 = "";
        if (p + 4 <= data.len) {
            const plen: usize = std.mem.readInt(u32, data[p..][0..4], .big);
            p += 4;
            if (p + plen <= data.len) payload = data[p .. p + plen];
        }
        return .{
            .msg_type = msg_type,
            .serialization = serialization,
            .compression = compression,
            .event_id = .dialog_common_error,
            .error_code = err_code,
            .payload = payload,
        };
    }

    // flags 低 2 位为 01 或 11 时带 4B sequence
    if ((flags & 0x03) == 0x01 or (flags & 0x03) == 0x03) {
        if (p + 4 > data.len) return error.FrameTooShort;
        p += 4;
    }

    var event_id: EventId = @fromBackingInt(@intCast(0));
    if ((flags & 0x04) != 0) {
        if (p + 4 > data.len) return error.FrameTooShort;
        event_id = @fromBackingInt(@intCast(std.mem.readInt(u32, data[p..][0..4], .big)));
        p += 4;
    }

    var sid: []const u8 = "";
    if (!event_id.isConnectionScoped()) {
        if (p + 4 > data.len) return error.FrameTooShort;
        const slen: usize = std.mem.readInt(u32, data[p..][0..4], .big);
        p += 4;
        if (p + slen > data.len) return error.FrameTooShort;
        sid = data[p .. p + slen];
        p += slen;
    }

    var payload: []const u8 = "";
    if (p + 4 <= data.len) {
        const plen: usize = std.mem.readInt(u32, data[p..][0..4], .big);
        p += 4;
        if (p + plen > data.len) return error.FrameTooShort;
        payload = data[p .. p + plen];
    }

    return .{
        .msg_type = msg_type,
        .serialization = serialization,
        .compression = compression,
        .event_id = event_id,
        .session_id = sid,
        .payload = payload,
    };
}

// ---------------------------------------------------------------------------
// 2. 会话配置 JSON & 上行音频帧封装（audit H.3 / H.4）
// ---------------------------------------------------------------------------

pub const SessionConfig = struct {
    api_key: []const u8 = "",
    app_key: []const u8 = DEFAULT_APP_KEY,
    voice: []const u8 = "zh_female_vv_jupiter_bigtts",
    bot_name: []const u8 = "豆包",
    system_role: []const u8 = "你是豆包，一个友善简洁的家庭语音助手。",
    speaking_style: []const u8 = "语气温暖自然、简明清晰。",
    end_smooth_window_ms: u32 = 2500,
    websearch_api_key: []const u8 = "",
    websearch_type: []const u8 = "web",
};

/// 构造 `StartSession (100)` JSON 载荷（含 `pcm_s16le 24000 mono` 与可选 `websearch`）。
pub fn buildStartSessionJson(cfg: SessionConfig, out: []u8) ![]const u8 {
    return buildStartSessionJsonWithSpeaker(cfg, "", out);
}

/// 构造带声纹/人群说话人上下文的 `StartSession (100)` JSON 载荷（自动安全转义 JSON 字符串）。
pub fn buildStartSessionJsonWithSpeaker(cfg: SessionConfig, speaker_prompt: []const u8, out: []u8) ![]const u8 {
    const ws_enabled = cfg.websearch_api_key.len > 0;
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.print(
        "{{\"asr\":{{\"extra\":{{\"enable_custom_vad\":true,\"end_smooth_window_ms\":{d}}}}}," ++
            "\"tts\":{{\"speaker\":\"",
        .{cfg.end_smooth_window_ms},
    );
    try writeJsonEscaped(w, cfg.voice);
    try w.writeAll("\",\"audio_config\":{\"format\":\"pcm_s16le\",\"sample_rate\":24000,\"channel\":1}}},\"dialog\":{\"bot_name\":\"");
    try writeJsonEscaped(w, cfg.bot_name);
    try w.writeAll("\",\"system_role\":\"");
    try writeJsonEscaped(w, cfg.system_role);
    if (speaker_prompt.len > 0) {
        try w.writeAll(" ");
        try writeJsonEscaped(w, speaker_prompt);
    }
    try w.writeAll("\",\"speaking_style\":\"");
    try writeJsonEscaped(w, cfg.speaking_style);
    try w.print(
        "\",\"extra\":{{\"model\":\"1.2.1.1\",\"input_mod\":\"keep_alive\"," ++
            "\"enable_user_query_exit\":true,\"enable_music\":true," ++
            "\"enable_volc_websearch\":{s},\"volc_websearch_type\":\"",
        .{if (ws_enabled) "true" else "false"},
    );
    try writeJsonEscaped(w, cfg.websearch_type);
    try w.writeAll("\",\"volc_websearch_api_key\":\"");
    try writeJsonEscaped(w, cfg.websearch_api_key);
    try w.writeAll("\"}}}}");
    return out[0..fbs.end];
}

fn writeJsonEscaped(w: *std.Io.Writer, s: []const u8) !void {
    for (s) |ch| {
        switch (ch) {
            '"' => try w.writeAll("\\\""),
            '\\' => try w.writeAll("\\\\"),
            '\n' => try w.writeAll("\\n"),
            '\r' => try w.writeAll("\\r"),
            '\t' => try w.writeAll("\\t"),
            else => if (ch >= 0x20) try w.writeByte(ch),
        }
    }
}

/// 构造 `SayHello (300)` JSON 载荷（无紧跟提问时的「在呢」应答）。
pub fn buildSayHelloJson(content: []const u8, out: []u8) ![]const u8 {
    return std.fmt.bufPrint(out, "{{\"content\":\"{s}\"}}", .{content});
}

/// 编码一帧 640B/20ms 16kHz mono S16_LE 裸 PCM 上行音频（EventId=200，勘误 #6）。
pub fn encodeUplinkAudioFrame(session_id: []const u8, pcm_640b: []const u8, out: []u8) !usize {
    return encodeFrame(.audio_only_request, .raw, .task_request, session_id, pcm_640b, out);
}

// ---------------------------------------------------------------------------
// 3. 会话状态机（含本地取消围栏 + TLS/WebSocket 握手请求构造）
// ---------------------------------------------------------------------------

pub const DownlinkEvent = union(enum) {
    ignored,
    connection_started,
    session_started,
    session_closed,
    asr_started: []const u8, // question_id
    asr_delta: []const u8,
    asr_completed: []const u8,
    chat_delta: []const u8,
    chat_done,
    tts_audio_24k: []const u8, // 24kHz mono S16_LE raw PCM
    tts_done,
    err: u32,
};

pub const Session = struct {
    appkey: []const u8 = DEFAULT_APP_KEY,
    token: []const u8 = "", // X-Api-Key
    cfg: SessionConfig = .{},
    session_id_buf: [36]u8 = @splat(0),
    session_id_len: usize = 0,
    connected: bool = false,
    session_ready: bool = false,
    /// 本地取消围栏（audit H.4/H.5）：打断后抑制旧回复的 352/550，直到新 question_id 到来才放行
    canceled: bool = false,
    current_question_id: [64]u8 = @splat(0),
    current_question_len: usize = 0,
    /// 当前识别到的说话人声纹/人群提示词（由 KWS 唤醒瞬间注入）
    speaker_prompt_buf: [512]u8 = @splat(0),
    speaker_prompt_len: usize = 0,

    pub fn setSpeakerPrompt(self: *Session, prompt: []const u8) void {
        const n = @min(prompt.len, self.speaker_prompt_buf.len);
        @memcpy(self.speaker_prompt_buf[0..n], prompt[0..n]);
        self.speaker_prompt_len = n;
    }

    pub fn buildStartSessionPayload(self: *const Session, out: []u8) ![]const u8 {
        return buildStartSessionJsonWithSpeaker(self.cfg, self.speaker_prompt_buf[0..self.speaker_prompt_len], out);
    }

    pub fn init(cfg: SessionConfig, seed: u64) Session {
        var s = Session{
            .appkey = cfg.app_key,
            .token = cfg.api_key,
            .cfg = cfg,
        };
        _ = open_xiaoai.formatUuidV4(seed, &s.session_id_buf);
        s.session_id_len = 36;
        return s;
    }

    pub fn sessionId(self: *const Session) []const u8 {
        return self.session_id_buf[0..self.session_id_len];
    }

    /// 构造 wss HTTP Upgrade 握手请求（含 O2 必选 3 头）。
    pub fn buildWsUpgradeRequest(self: *const Session, host: []const u8, path: []const u8, ws_key_b64: []const u8, out: []u8) ![]const u8 {
        return std.fmt.bufPrint(
            out,
            "GET {s} HTTP/1.1\r\n" ++
                "Host: {s}\r\n" ++
                "Upgrade: websocket\r\n" ++
                "Connection: Upgrade\r\n" ++
                "Sec-WebSocket-Key: {s}\r\n" ++
                "Sec-WebSocket-Version: 13\r\n" ++
                "X-Api-Key: {s}\r\n" ++
                "X-Api-Resource-Id: " ++ DEFAULT_RESOURCE_ID ++ "\r\n" ++
                "X-Api-App-Key: {s}\r\n\r\n",
            .{ path, host, ws_key_b64, self.token, self.appkey },
        );
    }

    /// 本地打断围栏（播报中喊豆包/退出/原生小爱接管时调用）。
    pub fn cancelResponse(self: *Session) void {
        self.canceled = true;
    }

    /// 建立纯 Zig `std.crypto.tls.Client` + WebSocket Upgrade 连接（零 OpenSSL）。
    pub const TlsConn = struct {
        stream: std.Io.net.Stream,
        net_rbuf: [std.crypto.tls.Client.min_buffer_len]u8 = undefined,
        net_wbuf: [std.crypto.tls.Client.min_buffer_len]u8 = undefined,
        tls_rbuf: [std.crypto.tls.Client.min_buffer_len]u8 = undefined,
        tls_wbuf: [std.crypto.tls.Client.min_buffer_len]u8 = undefined,
        net_reader: std.Io.net.Stream.Reader = undefined,
        net_writer: std.Io.net.Stream.Writer = undefined,
        tls_client: std.crypto.tls.Client = undefined,
        ca_bundle: std.crypto.Certificate.Bundle = .empty,
        ca_lock: std.Io.RwLock = .init,

        pub fn connect(
            self: *TlsConn,
            sess: *const Session,
            gpa: std.mem.Allocator,
            io: std.Io,
            url: []const u8,
            ca_path: []const u8,
        ) !void {
            const parsed = try open_xiaoai.parseWsUrl(url);
            try std.Io.net.HostName.validate(parsed.host);
            const hn: std.Io.net.HostName = .{ .bytes = parsed.host };
            self.stream = try hn.connect(io, parsed.port, .{ .mode = .stream });
            errdefer self.stream.close(io);

            self.net_reader = self.stream.reader(io, &self.net_rbuf);
            self.net_writer = self.stream.writer(io, &self.net_wbuf);

            const now_ts = std.Io.Clock.real.now(io);
            var has_ca = false;
            if (ca_path.len > 0) {
                if (self.ca_bundle.addCertsFromFilePathAbsolute(gpa, io, now_ts, ca_path)) |_| {
                    has_ca = true;
                } else |_| {}
            }
            if (!has_ca) {
                self.ca_bundle.rescan(gpa, io, now_ts) catch {};
                has_ca = self.ca_bundle.bytes.items.len > 0;
            }

            var entropy: [std.crypto.tls.Client.entropy_len]u8 = undefined;
            io.random(&entropy);

            self.tls_client = try std.crypto.tls.Client.init(
                &self.net_reader.interface,
                &self.net_writer.interface,
                .{
                    .host = .{ .explicit = parsed.host },
                    .ca = if (has_ca) .{ .bundle = .{
                        .gpa = gpa,
                        .io = io,
                        .lock = &self.ca_lock,
                        .bundle = &self.ca_bundle,
                    } } else .no_verification,
                    .read_buffer = &self.tls_rbuf,
                    .write_buffer = &self.tls_wbuf,
                    .entropy = &entropy,
                    .realtime_now = now_ts,
                },
            );

            // 发送 RFC 6455 WebSocket Upgrade 请求（带 X-Api-Key / X-Api-Resource-Id / X-Api-App-Key）
            var req_buf: [1024]u8 = undefined;
            const req = try sess.buildWsUpgradeRequest(parsed.host, parsed.path, "dGhlIHNhbXBsZSBub25jZQ==", &req_buf);
            try self.tls_client.writer.writeAll(req);
            try self.tls_client.writer.flush();
            try self.net_writer.interface.flush();
        }

        pub fn deinit(self: *TlsConn, gpa: std.mem.Allocator, io: std.Io) void {
            self.stream.close(io);
            self.ca_bundle.deinit(gpa);
        }
    };

    /// 处理一条解码后的下行 O2 二进制帧，返回高层语义事件。
    pub fn onDownlinkFrame(self: *Session, f: DecodedFrame) DownlinkEvent {
        if (f.msg_type == .error_info) return .{ .err = f.error_code };
        switch (f.event_id) {
            .connection_started => {
                self.connected = true;
                return .connection_started;
            },
            .session_started => {
                self.session_ready = true;
                self.canceled = false;
                return .session_started;
            },
            .session_finished => {
                self.session_ready = false;
                return .session_closed;
            },
            .connection_failed, .session_failed, .dialog_common_error => {
                return .{ .err = @backingInt(f.event_id) };
            },
            .asr_info => {
                // 新一轮用户提问到达：解除取消围栏
                self.canceled = false;
                const qid = extractJsonStringField(f.payload, "question_id") orelse "";
                const n = @min(qid.len, self.current_question_id.len);
                @memcpy(self.current_question_id[0..n], qid[0..n]);
                self.current_question_len = n;
                return .{ .asr_started = self.current_question_id[0..n] };
            },
            .asr_response => {
                const txt = extractJsonStringField(f.payload, "text") orelse "";
                return .{ .asr_delta = txt };
            },
            .asr_ended => {
                const txt = extractJsonStringField(f.payload, "text") orelse "";
                return .{ .asr_completed = txt };
            },
            .tts_start => {
                if (extractJsonStringField(f.payload, "question_id")) |qid| {
                    if (qid.len > 0 and !std.mem.eql(u8, qid, self.current_question_id[0..self.current_question_len])) {
                        self.canceled = false;
                    }
                }
                return .ignored;
            },
            .tts_response => {
                if (self.canceled) return .ignored;
                return .{ .tts_audio_24k = f.payload };
            },
            .tts_ended => {
                if (self.canceled) return .ignored;
                return .tts_done;
            },
            .chat_response => {
                if (self.canceled) return .ignored;
                const c = extractJsonStringField(f.payload, "content") orelse "";
                return .{ .chat_delta = c };
            },
            .chat_ended => {
                if (self.canceled) return .ignored;
                return .chat_done;
            },
            else => return .ignored,
        }
    }
};

/// 零分配提取 JSON 中简单字符串字段（`"key":"value"`），满足热路径低开销解析。
fn extractJsonStringField(json: []const u8, key: []const u8) ?[]const u8 {
    var pat_buf: [64]u8 = undefined;
    const pat = std.fmt.bufPrint(&pat_buf, "\"{s}\"", .{key}) catch return null;
    const pos = std.mem.indexOf(u8, json, pat) orelse return null;
    var p = pos + pat.len;
    while (p < json.len and (json[p] == ' ' or json[p] == ':' or json[p] == '\t')) : (p += 1) {}
    if (p >= json.len or json[p] != '"') return null;
    p += 1;
    const start = p;
    while (p < json.len) : (p += 1) {
        if (json[p] == '\\' and p + 1 < json.len) {
            p += 1;
            continue;
        }
        if (json[p] == '"') return json[start..p];
    }
    return null;
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "session starts disconnected" {
    const s = Session{ .appkey = "k", .token = "t" };
    try std.testing.expect(!s.connected);
}

test "O2 binary frame codec roundtrips StartConnection, StartSession(websearch) and 640B S16 uplink" {
    var wire: [2048]u8 = undefined;

    // 1) StartConnection (1): 连接级事件无 session_id
    const n1 = try encodeFrame(.full_client_request, .json, .start_connection, null, "{}", &wire);
    const d1 = try decodeFrame(wire[0..n1]);
    try std.testing.expectEqual(EventId.start_connection, d1.event_id);
    try std.testing.expectEqualStrings("", d1.session_id);
    try std.testing.expectEqualStrings("{}", d1.payload);

    // 2) StartSession (100): 会话级 JSON（含 websearch + 24kHz pcm_s16le）
    var json_buf: [1024]u8 = undefined;
    const cfg = SessionConfig{
        .api_key = "ak-test",
        .websearch_api_key = "ws-test",
    };
    const js = try buildStartSessionJson(cfg, &json_buf);
    try std.testing.expect(std.mem.indexOf(u8, js, "\"enable_volc_websearch\":true") != null);
    try std.testing.expect(std.mem.indexOf(u8, js, "\"sample_rate\":24000") != null);

    var sess = Session.init(cfg, 0xCAFE);
    const n2 = try encodeFrame(.full_client_request, .json, .start_session, sess.sessionId(), js, &wire);
    const d2 = try decodeFrame(wire[0..n2]);
    try std.testing.expectEqual(EventId.start_session, d2.event_id);
    try std.testing.expectEqualStrings(sess.sessionId(), d2.session_id);
    try std.testing.expectEqualStrings(js, d2.payload);

    // 3) 640B / 20ms S16LE 裸 PCM 上行（EventId=200，非 Opus）
    var pcm640: [UPLINK_PCM_BYTES]u8 = undefined;
    for (&pcm640, 0..) |*b, i| b.* = @truncate(i);
    const n3 = try encodeUplinkAudioFrame(sess.sessionId(), &pcm640, &wire);
    const d3 = try decodeFrame(wire[0..n3]);
    try std.testing.expectEqual(MessageType.audio_only_request, d3.msg_type);
    try std.testing.expectEqual(Serialization.raw, d3.serialization);
    try std.testing.expectEqual(EventId.task_request, d3.event_id);
    try std.testing.expectEqual(@as(usize, 640), d3.payload.len);
}

test "O2 cancel fence suppresses stale 352 TTS audio until new question_id arrives" {
    var sess = Session.init(.{ .api_key = "ak" }, 42);
    const tts_bytes = [_]u8{ 0x11, 0x22, 0x33, 0x44 };
    const f352 = DecodedFrame{
        .msg_type = .audio_only_response,
        .serialization = .raw,
        .compression = .none,
        .event_id = .tts_response,
        .payload = &tts_bytes,
    };

    // 正常状态放行 24kHz TTS
    switch (sess.onDownlinkFrame(f352)) {
        .tts_audio_24k => |p| try std.testing.expectEqualSlices(u8, &tts_bytes, p),
        else => return error.TestUnexpectedResult,
    }

    // 播报打断 -> 置本地围栏，拦截旧回复残余 352 帧
    sess.cancelResponse();
    try std.testing.expectEqual(DownlinkEvent.ignored, sess.onDownlinkFrame(f352));

    // 新一轮 450 AsrInfo 到达 -> 解除围栏，后续 352 正常放行
    const f450 = DecodedFrame{
        .msg_type = .full_server_response,
        .serialization = .json,
        .compression = .none,
        .event_id = .asr_info,
        .payload = "{\"question_id\":\"q-002\"}",
    };
    switch (sess.onDownlinkFrame(f450)) {
        .asr_started => |q| try std.testing.expectEqualStrings("q-002", q),
        else => return error.TestUnexpectedResult,
    }
    switch (sess.onDownlinkFrame(f352)) {
        .tts_audio_24k => |p| try std.testing.expectEqual(@as(usize, 4), p.len),
        else => return error.TestUnexpectedResult,
    }
}
