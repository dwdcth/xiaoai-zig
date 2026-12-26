//! open-xiaoai 客户端连接运行时（Phase 4）。
//!
//! 在 `open_xiaoai.zig`（编解码层，保持不动）之上补齐「传输生命周期」：
//!   - TCP 拨号（10s 超时，docs/audit/open-xiaoai-protocol.md:61）
//!   - ws:// 明文 RFC 6455 Upgrade 握手，读 101 并校验 Sec-WebSocket-Accept
//!   - Basic Auth 头由 URL query 凭据生成（audit:45-49）
//!   - 收发循环：对端 ping 自动回 pong（audit:56）、text/binary 分片重组、
//!     单键信封分发（audit:77 `handler.go:122-154` 同款规则）
//!   - pending RPC 表：**先注册再发送**防快响应竞态（audit:108 `rpc.go:119-125`）、
//!     默认 10s 超时（audit:108 `rpc.go:134-137`）、无匹配 id 响应丢弃（audit:109）
//!   - 1s→30s 指数退避重连（audit:62 `main.go:325-332`），成功即复位
//!   - 被顶替容忍：服务端单设备语义，旧连接被 CloseNow 顶掉后客户端读到
//!     close/RST 即安静走重连（audit:63）
//!   - 收到服务端 Request 自动 `dispatchRequest` 并回复（9 个 command 全集）
//!
//! 编解码全部消费 `open_xiaoai.zig`：parseWsUrl / formatBasicAuth /
//! encodeWsClientFrame / decodeWsFrame / formatUuidV4 / encodeStreamJson /
//! decodeStreamJson / dispatchRequest / Client(退避+切换状态机)。
//!
//! 本文件是纯库：自带内嵌 loopback mock 服务端的集成测试；对端冒烟入口
//! 在 `src/ox_smoke.zig`（`zig build ox-smoke`）。

const std = @import("std");
const ox = @import("open_xiaoai.zig");
const lx06 = @import("../system/lx06.zig");
const log = @import("../log.zig");

pub const DIAL_TIMEOUT_MS: i64 = 10_000; // audit:61「拨号超时 10s」
pub const RPC_TIMEOUT_MS: i64 = 10_000; // audit:108「CallRemote 默认 10000ms」
pub const MAX_PENDING_RPC: usize = 16;
pub const RX_BUF_SIZE: usize = 64 * 1024; // 单帧上限：音乐 RPC / Stream 帧 ~4KB，余量充足
pub const FRAG_BUF_SIZE: usize = 64 * 1024; // 分片重组上限
pub const HANDSHAKE_BUF_SIZE: usize = 4096;
pub const WS_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"; // RFC 6455 §1.3

// ---------------------------------------------------------------------------
// 1. 握手层（纯函数，可单测）
// ---------------------------------------------------------------------------

/// 构造 ws:// 明文 Upgrade 请求。`host_hdr` 应为 `host[:port]`；
/// `auth_opt` 为 `formatBasicAuth` 的结果（URL query 凭据，audit:45-49）。
pub fn buildUpgradeRequest(
    path: []const u8,
    host_hdr: []const u8,
    key_b64: []const u8,
    auth_opt: ?[]const u8,
    out: []u8,
) ![]const u8 {
    if (auth_opt) |auth| {
        return std.fmt.bufPrint(out, "GET {s} HTTP/1.1\r\n" ++
            "Host: {s}\r\n" ++
            "Upgrade: websocket\r\n" ++
            "Connection: Upgrade\r\n" ++
            "Sec-WebSocket-Key: {s}\r\n" ++
            "Sec-WebSocket-Version: 13\r\n" ++
            "Authorization: {s}\r\n" ++
            "\r\n", .{ path, host_hdr, key_b64, auth });
    }
    return std.fmt.bufPrint(out, "GET {s} HTTP/1.1\r\n" ++
        "Host: {s}\r\n" ++
        "Upgrade: websocket\r\n" ++
        "Connection: Upgrade\r\n" ++
        "Sec-WebSocket-Key: {s}\r\n" ++
        "Sec-WebSocket-Version: 13\r\n" ++
        "\r\n", .{ path, host_hdr, key_b64 });
}

/// RFC 6455 §1.3：Accept = base64(SHA1(key ++ GUID))，恰好 28 字符。
pub fn computeAccept(key_b64: []const u8, out: *[28]u8) []const u8 {
    var sha = std.crypto.hash.Sha1.init(.{});
    sha.update(key_b64);
    sha.update(WS_GUID);
    var digest: [20]u8 = undefined;
    sha.final(&digest);
    return std.base64.standard.Encoder.encode(out, &digest);
}

pub const HandshakeInfo = struct {
    status: u16,
    accept: ?[28]u8 = null,
    /// 含结尾 `\r\n\r\n` 的响应头总长；其后字节可能已紧跟 WS 帧，须转入收缓冲。
    consumed: usize,
};

/// 解析服务端握手响应：状态行 + 大小写不敏感提取 `Sec-WebSocket-Accept`。
pub fn parseHandshakeResponse(buf: []const u8) !HandshakeInfo {
    const end = std.mem.indexOf(u8, buf, "\r\n\r\n") orelse return error.IncompleteHandshake;
    const head = buf[0..end];
    var lines = std.mem.splitSequence(u8, head, "\r\n");
    const status_line = lines.next() orelse return error.BadHandshake;
    if (!std.mem.startsWith(u8, status_line, "HTTP/1.")) return error.BadHandshake;
    const sp1 = std.mem.indexOfScalar(u8, status_line, ' ') orelse return error.BadHandshake;
    const sp2 = std.mem.indexOfScalarPos(u8, status_line, sp1 + 1, ' ') orelse status_line.len;
    const status = std.fmt.parseInt(u16, status_line[sp1 + 1 .. sp2], 10) catch return error.BadHandshake;

    var accept: ?[28]u8 = null;
    while (lines.next()) |line| {
        const colon = std.mem.indexOfScalar(u8, line, ':') orelse continue;
        if (std.ascii.eqlIgnoreCase(std.mem.trim(u8, line[0..colon], " \t"), "Sec-WebSocket-Accept")) {
            const v = std.mem.trim(u8, line[colon + 1 ..], " \t");
            if (v.len != 28) return error.BadAcceptLength;
            var buf28: [28]u8 = undefined;
            @memcpy(&buf28, v);
            accept = buf28;
        }
    }
    return .{ .status = status, .accept = accept, .consumed = end + 4 };
}

// ---------------------------------------------------------------------------
// 2. 出站消息编码（信封构造，编码层原语仍来自 open_xiaoai.zig）
// ---------------------------------------------------------------------------

/// 构造客户端 → 服务端的 Request 信封（audit:97 `data.go:33-44`，payload omitempty）。
/// id/command 走统一 JSON 转义（评审 P1-9）。
pub fn encodeRequestJson(
    id: []const u8,
    command: []const u8,
    payload_json: ?[]const u8,
    out: []u8,
) ![]const u8 {
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"Request\":{\"id\":");
    try ox.writeJsonStr(w, id);
    try w.writeAll(",\"command\":");
    try ox.writeJsonStr(w, command);
    if (payload_json) |p| {
        try w.print(",\"payload\":{s}}}}}", .{p});
    } else {
        try w.writeAll("}}");
    }
    return out[0..fbs.end];
}

/// 构造 Event 信封（audit:115 `data.go:65-93`；`data` 可为裸 JSON 字符串/对象）。
pub fn encodeEventJson(
    id: []const u8,
    event: []const u8,
    data_json: ?[]const u8,
    out: []u8,
) ![]const u8 {
    var fbs = std.Io.Writer.fixed(out);
    const w = &fbs;
    try w.writeAll("{\"Event\":{\"id\":");
    try ox.writeJsonStr(w, id);
    try w.writeAll(",\"event\":");
    try ox.writeJsonStr(w, event);
    if (data_json) |d| {
        try w.print(",\"data\":{s}}}}}", .{d});
    } else {
        try w.writeAll("}}");
    }
    return out[0..fbs.end];
}

/// 零分配提取 JSON 顶层简单字符串字段（`"key":"value"`，与 doubao_o2 同款策略）。
pub fn jsonStringField(json: []const u8, key: []const u8) ?[]const u8 {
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
// 3. pending RPC 表
// ---------------------------------------------------------------------------

pub const PendingEntry = struct {
    active: bool = false,
    id: [36]u8 = undefined,
    /// 绝对截止时刻（real clock ns）；0 表示未设置。
    deadline_ns: i128 = 0,
    /// 已配对到的完整 Response JSON（gpa 所有，调用方经 waitRemote 取走并释放）。
    resp: ?[]u8 = null,
    done: bool = false,
    timed_out: bool = false,
};

// ---------------------------------------------------------------------------
// 4. 入站事件
// ---------------------------------------------------------------------------

/// `pump` 返回的一条入站语义事件。所有视图均指向 Conn 内部缓冲，
/// **只在下一次 pump 前有效**。
pub const Inbound = union(enum) {
    /// 服务端 Request 已被 `dispatchRequest` 自动处理并回复；`action`
    /// （start_play / stop_tts / ...）留给上层执行实际播放/录音启停。
    handled_request: struct {
        id: []const u8,
        command: []const u8,
        action: ox.RpcAction,
    },
    /// 服务端 Response：`matched=true` 表示配对到了 pending RPC，可 waitRemote 取结果。
    response: struct {
        id: []const u8,
        matched: bool,
    },
    /// 服务端 Event（协议上服务端不发，兼容层保留；audit:119 Event 是客户端→服务端单向）。
    event: struct {
        name: []const u8,
    },
    /// Binary 帧 Stream（勘误 #7：帧载荷是 JSON+base64，已解出裸 PCM）。
    stream: struct {
        tag: []const u8,
        bytes: []const u8,
    },
    /// 对端关闭（收到 close 帧）或连接断掉（EOF/RST，典型即被新连接顶替，audit:63）。
    /// `clean` = close status 1000/1001（audit:64）；被顶替/复位则 clean=false。
    closed: struct {
        code: u16,
        clean: bool,
    },
};

// ---------------------------------------------------------------------------
// 5. 单连接生命周期
// ---------------------------------------------------------------------------

pub const Conn = struct {
    io: std.Io,
    gpa: std.mem.Allocator,
    /// run_shell 是否真执行子进程（真机 true；测试走空回显避免副作用）。
    exec_shell: bool = false,

    stream: ?std.Io.net.Stream = null,
    prng: std.Random.DefaultPrng,

    /// RPC 服务端角色钩子（Round 2 接线）：设置后入站 Request 全权委托
    /// （含回复）。默认 null 走 `open_xiaoai.dispatchRequest` 同步路径。
    /// **约定**：sink 内不得调用 `pump`/`waitRemote`（req_json 视图位于
    /// rx_buf，pump 会移动它）；需要的字段须先拷贝（audit §2.4 行 123）。
    request_sink_ctx: ?*anyopaque = null,
    request_sink: ?*const fn (ctx: *anyopaque, conn: *Conn, req_json: []const u8) void = null,

    rx_buf: [RX_BUF_SIZE]u8 = undefined,
    rx_len: usize = 0,

    frag_buf: [FRAG_BUF_SIZE]u8 = undefined,
    frag_len: usize = 0,
    frag_text: bool = false,
    in_frag: bool = false,

    req_id_buf: [64]u8 = undefined,
    req_id_len: usize = 0,
    req_cmd_buf: [64]u8 = undefined,
    req_cmd_len: usize = 0,
    resp_id_buf: [64]u8 = undefined,
    resp_id_len: usize = 0,
    evt_buf: [64]u8 = undefined,
    evt_len: usize = 0,

    stream_owned: ?ox.DecodedStream = null,

    pending: [MAX_PENDING_RPC]PendingEntry = @splat(.{}),

    /// 最近一次握手使用的 Sec-WebSocket-Key（测试观察用）。
    last_key_b64: [24]u8 = undefined,

    pub fn init(io: std.Io, gpa: std.mem.Allocator, seed: u64) Conn {
        return .{
            .io = io,
            .gpa = gpa,
            .prng = std.Random.DefaultPrng.init(seed),
        };
    }

    fn nowNs(self: *const Conn) i128 {
        return std.Io.Clock.real.now(self.io).nanoseconds;
    }

    /// TCP 拨号 + ws:// 明文 Upgrade + 101/Accept 校验。
    /// wss:// 由 TLS 层负责（参见 doubao_o2.TlsConn），本运行时仅明文。
    pub fn connect(self: *Conn, url_text: []const u8) !void {
        const parsed = try ox.parseWsUrl(url_text);
        if (parsed.tls) return error.TlsNotSupportedHere;

        // Basic Auth 头（URL query 凭据，本地提取、query 不上送，audit:41,45-49）
        var auth_buf: [384]u8 = undefined;
        const auth_hdr = try ox.formatBasicAuth(parsed.username, parsed.password, &auth_buf);

        // Sec-WebSocket-Key：16 随机字节 base64（24 字符）
        var key_raw: [16]u8 = undefined;
        self.prng.random().bytes(&key_raw);
        const key_b64 = std.base64.standard.Encoder.encode(&self.last_key_b64, &key_raw);

        // TCP 拨号。契约要求 10s 超时（audit:61），但 Zig 0.17.1 std.Io 的
        // Threaded 实现对带 timeout 的 connect 直接 @panic("TODO implement
        // netConnectIpPosix with timeout")——传 .none 退化为阻塞 connect，
        // 由 OS 级 TCP SYN 超时兜底；std 落地后恢复 DIAL_TIMEOUT_MS。
        try std.Io.net.HostName.validate(parsed.host);
        const hn: std.Io.net.HostName = .{ .bytes = parsed.host };
        self.stream = try hn.connect(self.io, parsed.port, .{ .mode = .stream });
        errdefer {
            self.stream.?.close(self.io);
            self.stream = null;
        }

        var host_hdr_buf: [256]u8 = undefined;
        const host_hdr = try std.fmt.bufPrint(&host_hdr_buf, "{s}:{d}", .{ parsed.host, parsed.port });

        var req_buf: [1024]u8 = undefined;
        const req = try buildUpgradeRequest(parsed.path, host_hdr, key_b64, auth_hdr, &req_buf);
        try self.writeAll(req);

        // 读响应头直到 \r\n\r\n（服务器可能紧跟 WS 帧，剩余字节转入 rx_buf）
        var hbuf: [HANDSHAKE_BUF_SIZE]u8 = undefined;
        var hlen: usize = 0;
        while (true) {
            if (std.mem.indexOf(u8, hbuf[0..hlen], "\r\n\r\n") != null) break;
            if (hlen == hbuf.len) return error.HandshakeResponseTooLarge;
            const n = try self.readRawTimeout(hbuf[hlen..], DIAL_TIMEOUT_MS);
            if (n == 0) return error.DisconnectedDuringHandshake;
            hlen += n;
        }
        const info = try parseHandshakeResponse(hbuf[0..hlen]);
        switch (info.status) {
            101 => {},
            401 => return error.Unauthorized, // audit:50「401 + WWW-Authenticate」
            else => return error.HandshakeRejected,
        }
        const got = info.accept orelse return error.MissingSecWebSocketAccept;
        var expect: [28]u8 = undefined;
        if (!std.mem.eql(u8, computeAccept(key_b64, &expect), &got)) {
            return error.AcceptMismatch;
        }
        // 头后残余字节直接进收缓冲（快响应场景）
        const rest = hlen - info.consumed;
        if (rest > 0) {
            @memcpy(self.rx_buf[0..rest], hbuf[info.consumed..hlen]);
            self.rx_len = rest;
        }
    }

    pub fn connected(self: *const Conn) bool {
        return self.stream != null;
    }

    /// 是否有在途 RPC（供重连判定「断开时有无未完成请求」）。
    pub fn hasPendingRpc(self: *const Conn) bool {
        for (self.pending) |e| if (e.active and !e.done and !e.timed_out) return true;
        return false;
    }

    // ---- 底层读写 ----

    fn writeAll(self: *Conn, bytes: []const u8) !void {
        const st = self.stream orelse return error.NotConnected;
        var off: usize = 0;
        while (off < bytes.len) {
            const result = try self.io.operate(.{ .net_write = .{
                .socket_handle = st.socket.handle,
                .data = &.{bytes[off..]},
            } });
            off += try result.net_write;
        }
    }

    const ReadOutcome = union(enum) { timeout, eof, n: usize };

    fn readRawOutcome(self: *Conn, buf: []u8, timeout_ms: i64) !ReadOutcome {
        const st = self.stream orelse return error.NotConnected;
        var iov: [1][]u8 = .{buf};
        const result = self.io.operateTimeout(
            .{ .net_read = .{
                .socket_handle = st.socket.handle,
                .data = &iov,
            } },
            .{ .duration = .{
                .raw = std.Io.Duration.fromMilliseconds(timeout_ms),
                .clock = .real,
            } },
        ) catch |err| switch (err) {
            error.Timeout => return .timeout,
            else => |e| return e,
        };
        const rr = try result.net_read;
        if (rr.data_len == 0) return .eof;
        return .{ .n = rr.data_len };
    }

    fn readRawTimeout(self: *Conn, buf: []u8, timeout_ms: i64) !usize {
        return switch (try self.readRawOutcome(buf, timeout_ms)) {
            .timeout, .eof => 0,
            .n => |n| n,
        };
    }

    fn consumeBytes(self: *Conn, n: usize) void {
        const remaining = self.rx_len - n;
        if (remaining > 0) std.mem.copyForwards(u8, self.rx_buf[0..remaining], self.rx_buf[n..self.rx_len]);
        self.rx_len = remaining;
    }

    // ---- 帧发送 ----

    fn sendFrame(self: *Conn, opcode: ox.WsOpcode, payload: []const u8) !void {
        const out = try self.gpa.alloc(u8, payload.len + 14); // 2 + 8 + 4 = 最大帧头
        defer self.gpa.free(out);
        var mask: [4]u8 = undefined;
        self.prng.random().bytes(&mask);
        const n = try ox.encodeWsClientFrame(opcode, payload, mask, out);
        try self.writeAll(out[0..n]);
    }

    /// 发送 text 帧（Request/Response/Event 信封）。
    pub fn sendText(self: *Conn, envelope_json: []const u8) !void {
        try self.sendFrame(.text, envelope_json);
    }

    /// 发送 binary 帧 Stream（勘误 #7：JSON+base64 包装）。
    pub fn sendStreamPcm(self: *Conn, id: []const u8, tag: []const u8, pcm: []const u8) !void {
        const json_payload = try ox.encodeStreamJson(id, tag, pcm, self.gpa);
        defer self.gpa.free(json_payload);
        try self.sendFrame(.binary, json_payload);
    }

    fn sendPong(self: *Conn, payload: []const u8) !void {
        std.debug.assert(payload.len <= 125); // RFC 6455 控制帧上限，对端 ping 已保证
        try self.sendFrame(.pong, payload);
    }

    /// 主动关闭：发 close 帧后关 TCP，并作废全部 pending。
    pub fn close(self: *Conn, code: u16) void {
        if (self.stream) |st| {
            var payload: [2]u8 = undefined;
            std.mem.writeInt(u16, &payload, code, .big);
            self.sendFrame(.close, &payload) catch {};
            st.close(self.io);
            self.stream = null;
        }
        self.resetSession();
    }

    /// 断开后的会话清理：作废旧连接上所有 pending RPC（audit:63）。
    pub fn resetSession(self: *Conn) void {
        self.rx_len = 0;
        self.frag_len = 0;
        self.in_frag = false;
        if (self.stream_owned) |*s| s.deinit(self.gpa);
        self.stream_owned = null;
        for (&self.pending) |*e| {
            if (e.resp) |r| self.gpa.free(r);
            e.* = .{};
        }
    }

    pub fn deinit(self: *Conn) void {
        self.close(1000);
    }

    // ---- 收发循环 ----

    /// 处理入站流量直到产出一条事件或超时。
    /// - 对端 ping 自动回 pong（audit:56），不产生事件；
    /// - 服务端 Request 自动 dispatch 并回复；
    /// - pending RPC 超时在此惰性扫描标记；
    /// - 返回 null 表示超时无事件；连接断开/对端 close 返回 `.closed`
    ///   （不返回错误），调用方据此走重连（被顶替容忍，audit:63）。
    ///
    /// **死锁警告**（audit:123）：绝不能在上层处理 `handled_request` 时同步
    /// `waitRemote` 自己发出的 RPC——服务端事件处理是单 worker 队列。
    pub fn pump(self: *Conn, timeout_ms: i64) !?Inbound {
        if (self.stream == null) return error.NotConnected;
        const deadline_ns = self.nowNs() + timeout_ms * std.time.ns_per_ms;
        while (true) {
            if (try self.processBuffer()) |ev| return ev;
            self.scanPendingTimeouts();
            const remaining_ms: i64 = @intCast(@max(
                0,
                @divTrunc(deadline_ns - self.nowNs(), std.time.ns_per_ms),
            ));
            if (remaining_ms <= 0) return null;
            const outcome = self.readRawOutcome(
                self.rx_buf[self.rx_len..],
                @min(remaining_ms, 250),
            ) catch |err| switch (err) {
                // 被顶替的常见形态：服务端 CloseNow 直接 RST
                error.ConnectionResetByPeer => return self.dropConnection(),
                else => |e| return e,
            };
            switch (outcome) {
                .timeout => {},
                // 无 close 帧直接断（顶替/RST）
                .eof => return self.dropConnection(),
                .n => |n| self.rx_len += n,
            }
        }
    }

    /// EOF/RST 断开：关 socket、作废全部 pending（audit:63），返回 closed 事件。
    fn dropConnection(self: *Conn) Inbound {
        if (self.stream) |st| {
            st.close(self.io);
            self.stream = null;
        }
        self.resetSession();
        return .{ .closed = .{ .code = 0, .clean = false } };
    }

    fn scanPendingTimeouts(self: *Conn) void {
        const now = self.nowNs();
        for (&self.pending) |*e| {
            if (e.active and !e.done and !e.timed_out and e.deadline_ns != 0 and now >= e.deadline_ns) {
                e.timed_out = true; // 响应若迟到会被配对分支拒绝，等效丢弃
            }
        }
    }

    /// 尝试从 rx_buf 解出一帧并处理。null = 无完整帧，或帧已内部消化（ping/pong/分片中）。
    fn processBuffer(self: *Conn) !?Inbound {
        while (self.rx_len > 0) {
            const dec = ox.decodeWsFrame(self.rx_buf[0..self.rx_len]) catch |err| switch (err) {
                error.IncompleteFrame => return null,
                else => |e| return e,
            };
            const payload_len = dec.frame.payload.len;
            const consumed = dec.consumed;
            switch (dec.frame.opcode) {
                .ping => {
                    var ping_buf: [125]u8 = undefined;
                    const pl = @min(payload_len, ping_buf.len);
                    @memcpy(ping_buf[0..pl], dec.frame.payload[0..pl]);
                    self.consumeBytes(consumed);
                    try self.sendPong(ping_buf[0..pl]);
                    continue;
                },
                .pong => {
                    self.consumeBytes(consumed);
                    continue;
                },
                .close => {
                    var code: u16 = 1005; // RFC 6455：无 status 即 1005
                    if (dec.frame.payload.len >= 2) {
                        code = std.mem.readInt(u16, dec.frame.payload[0..2], .big);
                    }
                    self.consumeBytes(consumed);
                    const clean = (code == 1000 or code == 1001); // audit:64
                    // 礼貌回 close（尽力而为）后关闭 TCP
                    if (self.stream) |st| {
                        var reply: [2]u8 = undefined;
                        std.mem.writeInt(u16, &reply, 1000, .big);
                        self.sendFrame(.close, &reply) catch {};
                        st.close(self.io);
                        self.stream = null;
                    }
                    self.resetSession();
                    return .{ .closed = .{ .code = code, .clean = clean } };
                },
                .text, .binary => {
                    if (!dec.frame.fin) {
                        // 分片首帧：拷入聚合缓冲
                        if (self.frag_len + payload_len > self.frag_buf.len) return error.FrameTooLarge;
                        @memcpy(self.frag_buf[self.frag_len..][0..payload_len], dec.frame.payload);
                        self.frag_len += payload_len;
                        self.frag_text = dec.frame.opcode == .text;
                        self.in_frag = true;
                        self.consumeBytes(consumed);
                        continue;
                    }
                    // 完整单帧：先处理（payload 仍是 rx_buf 内稳定视图）再消费
                    const ev = try self.handleMessage(
                        dec.frame.opcode == .text,
                        dec.frame.payload,
                    );
                    self.consumeBytes(consumed);
                    if (ev) |e| return e;
                    continue;
                },
                .cont => {
                    if (!self.in_frag) return error.UnexpectedContinuation;
                    if (self.frag_len + payload_len > self.frag_buf.len) return error.FrameTooLarge;
                    @memcpy(self.frag_buf[self.frag_len..][0..payload_len], dec.frame.payload);
                    self.frag_len += payload_len;
                    self.consumeBytes(consumed);
                    if (dec.frame.fin) {
                        const is_text = self.frag_text;
                        const total = self.frag_len;
                        self.in_frag = false;
                        self.frag_len = 0;
                        // 聚合完成：直接以 frag_buf 为载荷处理（视图在下次分片前稳定）
                        const ev = try self.handleMessage(is_text, self.frag_buf[0..total]);
                        if (ev) |e| return e;
                        continue;
                    }
                    continue;
                },
                else => {
                    self.consumeBytes(consumed);
                    continue;
                },
            }
        }
        return null;
    }

    /// 处理一条完整 text（单键信封 JSON）或 binary（Stream JSON+base64）消息。
    /// `payload` 必须是调用方保证稳定的缓冲视图。
    fn handleMessage(self: *Conn, is_text: bool, payload: []const u8) !?Inbound {
        if (!is_text) {
            // 勘误 #7：binary 帧载荷是 JSON，bytes 为 base64 PCM
            if (self.stream_owned) |*s| s.deinit(self.gpa);
            self.stream_owned = try ox.decodeStreamJson(payload, self.gpa);
            return .{ .stream = .{
                .tag = self.stream_owned.?.tag,
                .bytes = self.stream_owned.?.bytes,
            } };
        }

        // 单键信封（audit:81-90）：跳过空白与 '{' 后比对首个键
        var i: usize = 0;
        while (i < payload.len and (payload[i] == ' ' or payload[i] == '\t' or
            payload[i] == '\n' or payload[i] == '\r' or payload[i] == '{')) : (i += 1)
        {}
        if (i < payload.len and payload[i] == '"') i += 1;

        if (std.mem.startsWith(u8, payload[i..], "Request")) {
            const id = jsonStringField(payload, "id") orelse "";
            const cmd = jsonStringField(payload, "command") orelse "";
            self.req_id_len = @min(id.len, self.req_id_buf.len);
            @memcpy(self.req_id_buf[0..self.req_id_len], id[0..self.req_id_len]);
            self.req_cmd_len = @min(cmd.len, self.req_cmd_buf.len);
            @memcpy(self.req_cmd_buf[0..self.req_cmd_len], cmd[0..self.req_cmd_len]);

            // RPC 服务端角色钩子（Round 2 接线）：委托 Bridge（run_shell 异步、
            // 媒体动作真实执行）；未挂载时回落同步 dispatchRequest
            if (self.request_sink) |sink| {
                sink(self.request_sink_ctx.?, self, payload);
                return .{
                    .handled_request = .{
                        .id = self.req_id_buf[0..self.req_id_len],
                        .command = self.req_cmd_buf[0..self.req_cmd_len],
                        .action = .none, // action 已由 Bridge 直接执行
                    },
                };
            }
            var r = try ox.dispatchRequest(
                if (self.exec_shell) self.io else null,
                payload,
                self.gpa,
            );
            defer r.deinit(self.gpa);
            try self.sendText(r.response_json);
            return .{ .handled_request = .{
                .id = self.req_id_buf[0..self.req_id_len],
                .command = self.req_cmd_buf[0..self.req_cmd_len],
                .action = r.action,
            } };
        }
        if (std.mem.startsWith(u8, payload[i..], "Response")) {
            const id = jsonStringField(payload, "id") orelse "";
            self.resp_id_len = @min(id.len, self.resp_id_buf.len);
            @memcpy(self.resp_id_buf[0..self.resp_id_len], id[0..self.resp_id_len]);
            // 配对 pending（audit:109：无匹配 id 的响应直接丢弃）
            var matched = false;
            if (self.matchPending(id)) |idx| {
                self.pending[idx].resp = try self.gpa.dupe(u8, payload);
                self.pending[idx].done = true;
                matched = true;
            }
            return .{ .response = .{
                .id = self.resp_id_buf[0..self.resp_id_len],
                .matched = matched,
            } };
        }
        if (std.mem.startsWith(u8, payload[i..], "Event")) {
            const name = jsonStringField(payload, "event") orelse "";
            self.evt_len = @min(name.len, self.evt_buf.len);
            @memcpy(self.evt_buf[0..self.evt_len], name[0..self.evt_len]);
            return .{ .event = .{ .name = self.evt_buf[0..self.evt_len] } };
        }
        // Stream 走 binary 帧（勘误 #7）；text 帧里的未知信封静默丢弃
        log.print("ox_conn: 未知信封，丢弃 {d}B text 消息\n", .{payload.len});
        return null;
    }

    // ---- pending RPC（先注册再发送，audit:108）----

    /// Response → pending 配对：精确 id 匹配；兼容旧服务端固定回 "0" 的
    /// 响应（评审 P2-11：id=="0" 时配对最早一笔等待中的调用）。
    fn matchPending(self: *Conn, id: []const u8) ?usize {
        for (&self.pending, 0..) |*e, i| {
            if (e.active and !e.done and !e.timed_out and std.mem.eql(u8, id, &e.id)) return i;
        }
        if (std.mem.eql(u8, id, "0")) {
            for (&self.pending, 0..) |*e, i| {
                if (e.active and !e.done and !e.timed_out) return i;
            }
        }
        return null;
    }

    /// 发起一次 RPC：生成 UUID v4 id → **先**登记 pending 表 **再**写 socket
    /// （防快响应竞态，audit:108 `rpc.go:119-125`）。返回 pending 索引。
    pub fn beginRemoteCall(
        self: *Conn,
        command: []const u8,
        payload_json: ?[]const u8,
        timeout_ms: i64,
    ) !usize {
        var idx: usize = MAX_PENDING_RPC;
        for (&self.pending, 0..) |*e, i| {
            if (!e.active) {
                idx = i;
                break;
            }
        }
        if (idx == MAX_PENDING_RPC) return error.TooManyPendingRpcs;

        var seed: u64 = undefined;
        self.prng.random().bytes(std.mem.asBytes(&seed));
        var id_buf: [36]u8 = undefined;
        const id = ox.formatUuidV4(seed, &id_buf);

        // 1) 先注册
        self.pending[idx] = .{
            .active = true,
            .deadline_ns = self.nowNs() + timeout_ms * std.time.ns_per_ms,
        };
        @memcpy(self.pending[idx].id[0..36], id[0..36]);
        // 发送失败即清槽（评审 P2-11：errdefer 防 pending 槽位泄漏——
        // 槽满错误 TooManyPendingRpcs 会随后所有 RPC 全部拒发）
        errdefer self.pending[idx] = .{};
        // 2) 再发送
        var req_buf: [512]u8 = undefined;
        const req = try encodeRequestJson(self.pending[idx].id[0..36], command, payload_json, &req_buf);
        try self.sendText(req);
        return idx;
    }

    pub const RemoteStatus = enum { idle, waiting, done, timed_out };

    pub fn remoteStatus(self: *const Conn, idx: usize) RemoteStatus {
        const e = &self.pending[idx];
        if (!e.active) return .idle;
        if (e.timed_out) return .timed_out;
        if (e.done) return .done;
        return .waiting;
    }

    /// 泵收发循环直到 RPC 配对完成 / 超时 / 连接断开。
    /// 返回 gpa 分配的完整 Response JSON，调用方负责 free。
    /// 注意（audit:123）：不得在 handled_request 处理路径内调用（会饿死读循环）。
    pub fn waitRemote(self: *Conn, idx: usize, extra_timeout_ms: i64) ![]u8 {
        const deadline_ns = self.nowNs() + extra_timeout_ms * std.time.ns_per_ms;
        while (true) {
            const e = &self.pending[idx];
            if (e.timed_out) {
                if (e.resp) |r| self.gpa.free(r);
                e.* = .{};
                return error.RpcTimeout;
            }
            if (e.done) {
                const r = e.resp orelse unreachable;
                e.resp = null;
                e.* = .{};
                return r;
            }
            const remaining_ms: i64 = @intCast(@max(
                0,
                @divTrunc(deadline_ns - self.nowNs(), std.time.ns_per_ms),
            ));
            if (remaining_ms <= 0) {
                if (e.resp) |r| self.gpa.free(r);
                e.* = .{};
                return error.RpcTimeout;
            }
            const ev = try self.pump(@min(remaining_ms, 250));
            if (ev) |e2| {
                switch (e2) {
                    .closed => {
                        // 连接断开：作废全部 pending（audit:63）
                        self.resetSession();
                        return error.Disconnected;
                    },
                    else => {}, // 其余事件在这里被「亲见」；语义化处理留给上层 pump
                }
            }
        }
    }

    /// 取消一笔在途 RPC（如 stop_tts 后不再等）。
    pub fn cancelRemote(self: *Conn, idx: usize) void {
        const e = &self.pending[idx];
        if (e.resp) |r| self.gpa.free(r);
        e.* = .{};
    }
};

// ---------------------------------------------------------------------------
// 6. 重连外壳（1s→30s 退避，复用 open_xiaoai.Client 状态机）
// ---------------------------------------------------------------------------

/// 包装 `open_xiaoai.Client` 的退避与 `-switch` 端点轮换（编码层既有状态机，
/// audit:62「初始 1s、×2、上限 30s、成功重置」；audit §7 切换模式）。
pub const ReconnectDriver = struct {
    client: ox.Client = .{},

    pub fn init(urls: []const []const u8, switch_mode: bool, switch_keywords: []const u8) ReconnectDriver {
        return .{ .client = .{
            .servers = urls,
            .switch_mode = switch_mode,
            .switch_keywords = switch_keywords,
        } };
    }

    pub fn activeUrl(self: *const ReconnectDriver) []const u8 {
        return self.client.activeUrl();
    }

    /// 连接成功：重置退避为 1s。
    pub fn markConnected(self: *ReconnectDriver) void {
        self.client.onConnectSuccess();
    }

    /// 连接失败/断开：返回下次应等待的退避毫秒（1000 → 2000 → … → 30000）。
    pub fn markDisconnected(self: *ReconnectDriver) u32 {
        return self.client.nextBackoffMs();
    }

    /// `-switch` 切换词本地匹配（audit:352-353），命中即轮换到下一服务端。
    pub fn maybeSwitch(self: *ReconnectDriver, user_text: []const u8) bool {
        return self.client.checkSwitchInstruction(user_text);
    }
};

/// 按退避睡眠（供重连循环；测试注入短退避时直接换 `std.Thread.sleep`）。
pub fn backoffSleep(io: std.Io, ms: u32) void {
    const t: std.Io.Timeout = .{ .duration = .{
        .raw = std.Io.Duration.fromMilliseconds(ms),
        .clock = .real,
    } };
    t.sleep(io) catch {};
}

// ---------------------------------------------------------------------------
// 单元测试：纯函数 + loopback mock 服务端全链路
// ---------------------------------------------------------------------------

test "buildUpgradeRequest 带鉴权与无鉴权两种形态" {
    var buf: [640]u8 = undefined;
    const with_auth = try buildUpgradeRequest(
        "/",
        "192.168.1.10:4399",
        "dGhlIHNhbXBsZSBub25jZQ==",
        "Basic YWRtaW46c2VjcmV0",
        &buf,
    );
    try std.testing.expect(std.mem.indexOf(u8, with_auth, "GET / HTTP/1.1\r\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, with_auth, "Host: 192.168.1.10:4399\r\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, with_auth, "Upgrade: websocket\r\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, with_auth, "Connection: Upgrade\r\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, with_auth, "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n") != null);
    try std.testing.expect(std.mem.indexOf(u8, with_auth, "Authorization: Basic YWRtaW46c2VjcmV0\r\n") != null);
    try std.testing.expect(std.mem.endsWith(u8, with_auth, "\r\n\r\n"));

    const no_auth = try buildUpgradeRequest("/", "h:1", "k", null, &buf);
    try std.testing.expect(std.mem.indexOf(u8, no_auth, "Authorization") == null);
}

test "computeAccept 匹配 RFC 6455 标准向量" {
    var out: [28]u8 = undefined;
    try std.testing.expectEqualStrings(
        "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=",
        computeAccept("dGhlIHNhbXBsZSBub25jZQ==", &out),
    );
}

test "parseHandshakeResponse 提取状态与 Accept、拒绝 401/缺失" {
    var expect: [28]u8 = undefined;
    const acc = computeAccept("dGhlIHNhbXBsZSBub25jZQ==", &expect);
    var buf: [512]u8 = undefined;
    const resp = try std.fmt.bufPrint(&buf, "HTTP/1.1 101 Switching Protocols\r\n" ++
        "UPGRADE: WebSocket\r\n" ++
        "Connection: upgrade\r\n" ++
        "sec-websocket-accept: {s}\r\n" ++
        "\r\n" ++ "GARBAGE-FRAME-BYTES", .{acc});
    const info = try parseHandshakeResponse(resp);
    try std.testing.expectEqual(@as(u16, 101), info.status);
    try std.testing.expectEqualStrings(acc, &info.accept.?);
    try std.testing.expectEqual(@as(usize, resp.len - 19), info.consumed); // 头长（不含 19B 尾巴）

    const resp401 = "HTTP/1.1 401 Unauthorized\r\nWWW-Authenticate: Basic realm=\"open-xiaoai\"\r\n\r\n";
    const info401 = try parseHandshakeResponse(resp401);
    try std.testing.expectEqual(@as(u16, 401), info401.status);
    try std.testing.expect(info401.accept == null);

    try std.testing.expectError(error.IncompleteHandshake, parseHandshakeResponse("HTTP/1.1 101"));
}

test "encodeRequestJson / encodeEventJson 信封形态" {
    var buf: [512]u8 = undefined;
    try std.testing.expectEqualStrings(
        "{\"Request\":{\"id\":\"1\",\"command\":\"get_version\"}}",
        try encodeRequestJson("1", "get_version", null, &buf),
    );
    try std.testing.expectEqualStrings(
        "{\"Request\":{\"id\":\"2\",\"command\":\"run_shell\",\"payload\":\"echo hi\"}}",
        try encodeRequestJson("2", "run_shell", "\"echo hi\"", &buf),
    );
    try std.testing.expectEqualStrings(
        "{\"Event\":{\"id\":\"3\",\"event\":\"playing\",\"data\":\"Playing\"}}",
        try encodeEventJson("3", "playing", "\"Playing\"", &buf),
    );
}

test "encodeRequestJson / encodeEventJson 插值转义产出合法 JSON（P1-9 回归）" {
    const gpa = std.testing.allocator;
    var buf: [512]u8 = undefined;
    const j = try encodeRequestJson("i\"d\\x", "cm\"d", null, &buf);
    const p = try std.json.parseFromSlice(std.json.Value, gpa, j, .{});
    defer p.deinit();
    const req = p.value.object.get("Request").?;
    try std.testing.expectEqualStrings("i\"d\\x", req.object.get("id").?.string);
    try std.testing.expectEqualStrings("cm\"d", req.object.get("command").?.string);

    const j2 = try encodeEventJson("e\"v", "instruction", "\"d\"", &buf);
    const p2 = try std.json.parseFromSlice(std.json.Value, gpa, j2, .{});
    defer p2.deinit();
    try std.testing.expectEqualStrings("e\"v", p2.value.object.get("Event").?.object.get("id").?.string);
}

test "beginRemoteCall 发送失败 errdefer 清 pending 槽（P2-11 回归）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var conn = Conn.init(io, gpa, 0xE11);
    defer conn.deinit();
    // 未连接：sendText → NotConnected，注册的 pending 槽必须被 errdefer 清掉
    try std.testing.expectError(error.NotConnected, conn.beginRemoteCall("get_version", null, 1000));
    try std.testing.expect(!conn.hasPendingRpc());
}

test "matchPending：精确 id 匹配 + 旧服务端 \"0\" 兼容（P2-11 回归）" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    var conn = Conn.init(io, gpa, 0xE12);
    defer conn.deinit();

    // 手工登记一笔 pending（id 全 0 的 UUID 形态）
    conn.pending[0] = .{ .active = true, .deadline_ns = 0 };
    @memset(&conn.pending[0].id, '0');

    // 精确匹配（36 个 '0'）
    try std.testing.expectEqual(@as(?usize, 0), conn.matchPending(&conn.pending[0].id));
    // 错误 id → null
    try std.testing.expectEqual(@as(?usize, null), conn.matchPending("no-such-id-12345678901234567890ab"));
    // 旧服务端固定回 "0"：配对最早等待中的调用
    try std.testing.expectEqual(@as(?usize, 0), conn.matchPending("0"));
    // 已完成/超时的槽不参与
    conn.pending[0].done = true;
    try std.testing.expectEqual(@as(?usize, null), conn.matchPending("0"));
}

test "jsonStringField 提取与缺失" {
    try std.testing.expectEqualStrings(
        "abc-123",
        jsonStringField("{\"Response\":{\"id\":\"abc-123\",\"code\":0}}", "id").?,
    );
    try std.testing.expect(jsonStringField("{\"Response\":{}}", "id") == null);
}

// ---- loopback mock 服务端（同文件内嵌的「自写临时 mock」，pub 供 ox_rpc 联调复用）----

pub const MockServer = struct {
    io: std.Io,
    gpa: std.mem.Allocator,
    port: std.atomic.Value(u16) = .init(0),
    fail: ?[]const u8 = null, // mock 内部断言失败原因（静态串）
    got_pong: bool = false,
    got_response: bool = false,
    got_auth: bool = false,
    key_ok: bool = false,
    /// 收到的 Response 里应包含的 stdout 标记（rpc_script 模式断言用）。
    response_marker: []const u8 = "1.0.0",
    /// 行为开关
    close_after: bool = true, // 处理完即发 close(1000)
    hard_drop: bool = false, // 不发 close 直接断 TCP（顶替模拟，audit:63）
    reject_auth: bool = false, // 回 401
    initial_delay_ms: u64 = 0, // 握手完成后的静默期（让客户端先走自己的路径）
    /// 非 null 时：发 run_shell Request（payload = 该脚本）代替 get_version。
    /// 注意 script 须为**合法 JSON 字符串字面量**（含引号与转义）。
    rpc_script: ?[]const u8 = null,
    /// 非 null 时：原样发送该 Request JSON（优先于 rpc_script；供任意 command 联调）。
    rpc_json: ?[]const u8 = null,
    /// true 时：发完 Stream 帧后先等收到一条客户端 record 上行（binary 帧，
    /// 8s 超时兜底）再走 close 流程——供 ox_runtime loopback 全链路测试
    /// （否则 close_after 在同一 tick 内断开，recording 刚置位连接就没了）。
    wait_record_then_close: bool = false,
    /// readServerFrame 的跨调用遗留字节（一条 TCP 流上多帧交错时保留未消费部分）
    pending_len: usize = 0,

    fn failNow(m: *MockServer, reason: []const u8) void {
        if (m.fail == null) m.fail = reason;
    }

    fn writeAllTo(m: *MockServer, st: std.Io.net.Stream, bytes: []const u8) !void {
        var off: usize = 0;
        while (off < bytes.len) {
            const result = try m.io.operate(.{ .net_write = .{
                .socket_handle = st.socket.handle,
                .data = &.{bytes[off..]},
            } });
            off += try result.net_write;
        }
    }

    /// 服务端发帧（RFC 6455：服务端帧不 mask）。
    fn sendServerFrame(m: *MockServer, st: std.Io.net.Stream, opcode: ox.WsOpcode, payload: []const u8) !void {
        var hdr: [10]u8 = undefined;
        var hlen: usize = 0;
        hdr[0] = 0x80 | @as(u8, @backingInt(opcode));
        if (payload.len < 126) {
            hdr[1] = @intCast(payload.len);
            hlen = 2;
        } else {
            hdr[1] = 126;
            std.mem.writeInt(u16, hdr[2..4], @intCast(payload.len), .big);
            hlen = 4;
        }
        try m.writeAllTo(st, hdr[0..hlen]);
        try m.writeAllTo(st, payload);
    }

    /// 读一帧（客户端帧必 mask，复用 open_xiaoai 解码器就地解掩码）。
    /// 未消费字节保留在 `rbuf[0..m.pending_len]` 供下次调用继续。
    fn readServerFrame(m: *MockServer, st: std.Io.net.Stream, rbuf: []u8, timeout_ms: i64) !ox.WsFrame {
        const deadline = std.Io.Clock.real.now(m.io).nanoseconds +
            timeout_ms * std.time.ns_per_ms;
        while (true) {
            if (ox.decodeWsFrame(rbuf[0..m.pending_len])) |dec| {
                const f = dec.frame;
                const consumed = dec.consumed;
                const remaining = m.pending_len - consumed;
                if (remaining > 0) std.mem.copyForwards(u8, rbuf[0..remaining], rbuf[consumed..m.pending_len]);
                m.pending_len = remaining;
                return f;
            } else |err| switch (err) {
                error.IncompleteFrame => {},
                else => |e| return e,
            }
            const remaining_ms: i64 = @intCast(@max(
                0,
                @divTrunc(deadline - std.Io.Clock.real.now(m.io).nanoseconds, std.time.ns_per_ms),
            ));
            if (remaining_ms <= 0) return error.Timeout;
            var iov: [1][]u8 = .{rbuf[m.pending_len..]};
            const result = m.io.operateTimeout(
                .{ .net_read = .{
                    .socket_handle = st.socket.handle,
                    .data = &iov,
                } },
                .{ .duration = .{
                    .raw = std.Io.Duration.fromMilliseconds(remaining_ms),
                    .clock = .real,
                } },
            ) catch |err| switch (err) {
                error.Timeout => return error.Timeout,
                else => |e| return e,
            };
            const rr = try result.net_read;
            if (rr.data_len == 0) return error.EndOfStream;
            m.pending_len += rr.data_len;
        }
    }

    /// 读帧直到出现目标类型（跳过期间到达的其他帧，如客户端在途 RPC Request）。
    fn expectServerFrame(
        m: *MockServer,
        st: std.Io.net.Stream,
        rbuf: []u8,
        want: ox.WsOpcode,
        timeout_ms: i64,
    ) !ox.WsFrame {
        var tries: usize = 0;
        while (tries < 8) : (tries += 1) {
            const f = m.readServerFrame(st, rbuf, timeout_ms) catch |err| return err;
            if (f.opcode == want) return f;
        }
        return error.Timeout;
    }

    pub fn run(m: *MockServer) void {
        m.runInner() catch |err| {
            if (m.fail == null and err != error.ConnectionResetByPeer and
                err != error.EndOfStream and err != error.Timeout)
            {
                log.print("mock-server: {s}\n", .{@errorName(err)});
            }
        };
    }

    fn runInner(m: *MockServer) !void {
        var bind_port: u16 = 24300;
        var server: ?std.Io.net.Server = null;
        var attempts: u8 = 0;
        while (attempts < 20) : (attempts += 1) {
            const addr = std.Io.net.IpAddress.parse("127.0.0.1", bind_port) catch unreachable;
            if (addr.listen(m.io, .{ .reuse_address = true })) |s| {
                server = s;
                break;
            } else |_| {
                bind_port += 1;
            }
        }
        var srv = server orelse return error.NoPortAvailable;
        defer srv.deinit(m.io);
        m.port.store(bind_port, .release);

        const st = srv.accept(m.io) catch |e| return e;
        defer st.close(m.io);

        // ---- HTTP 握手 ----
        var hbuf: [2048]u8 = undefined;
        var hlen: usize = 0;
        while (std.mem.indexOf(u8, hbuf[0..hlen], "\r\n\r\n") == null) {
            if (hlen == hbuf.len) return error.RequestTooLarge;
            const deadline = std.Io.Clock.real.now(m.io).nanoseconds + 5 * std.time.ns_per_s;
            while (hlen < hbuf.len) {
                const remaining_ms: i64 = @intCast(@max(
                    0,
                    @divTrunc(deadline - std.Io.Clock.real.now(m.io).nanoseconds, std.time.ns_per_ms),
                ));
                if (remaining_ms <= 0) return error.Timeout;
                var iov: [1][]u8 = .{hbuf[hlen..]};
                const result = m.io.operateTimeout(
                    .{ .net_read = .{
                        .socket_handle = st.socket.handle,
                        .data = &iov,
                    } },
                    .{ .duration = .{
                        .raw = std.Io.Duration.fromMilliseconds(remaining_ms),
                        .clock = .real,
                    } },
                ) catch |err| switch (err) {
                    error.Timeout => return error.Timeout,
                    else => |e| return e,
                };
                const rr = try result.net_read;
                if (rr.data_len == 0) return error.EndOfStream;
                hlen += rr.data_len;
                if (std.mem.indexOf(u8, hbuf[0..hlen], "\r\n\r\n") != null) break;
            }
        }
        const req = hbuf[0..hlen];
        if (std.mem.indexOf(u8, req, "Authorization: Basic YWRtaW46c2VjcmV0") != null) m.got_auth = true;

        if (m.reject_auth) {
            const resp = "HTTP/1.1 401 Unauthorized\r\nWWW-Authenticate: Basic realm=\"open-xiaoai\"\r\n\r\n";
            try m.writeAllTo(st, resp);
            return;
        }

        var key: [24]u8 = undefined;
        if (std.mem.indexOf(u8, req, "Sec-WebSocket-Key: ")) |p| {
            if (p + 43 > req.len) return error.MissingKey;
            @memcpy(&key, req[p + 19 .. p + 43]); // "Sec-WebSocket-Key: " 长 19，key 为 24 字符
            var expect_acc: [28]u8 = undefined;
            const acc = computeAccept(&key, &expect_acc);
            var resp_buf: [256]u8 = undefined;
            const resp = try std.fmt.bufPrint(&resp_buf, "HTTP/1.1 101 Switching Protocols\r\n" ++
                "Upgrade: websocket\r\n" ++
                "Connection: Upgrade\r\n" ++
                "Sec-WebSocket-Accept: {s}\r\n\r\n", .{acc});
            try m.writeAllTo(st, resp);
            m.key_ok = true;
        } else return error.MissingKey;

        if (m.initial_delay_ms > 0) {
            backoffSleep(m.io, @intCast(m.initial_delay_ms));
        }

        var rbuf: [16384]u8 = undefined;
        m.pending_len = 0;

        // ---- 1) 发 ping("hb")，期待 pong ----
        try m.sendServerFrame(st, .ping, "hb");
        if (m.expectServerFrame(st, &rbuf, .pong, 5000)) |pong| {
            if (std.mem.eql(u8, pong.payload, "hb")) m.got_pong = true;
        } else |err| switch (err) {
            error.Timeout, error.EndOfStream, error.ConnectionResetByPeer => return,
            else => return err,
        }

        // ---- 2) 发 RPC Request，期待自动 Response ----
        var req_buf: [512]u8 = undefined;
        const req_text = if (m.rpc_json) |j| j else if (m.rpc_script) |script| blk: {
            // run_shell 的 payload 是 JSON 字符串（脚本全文，audit §2.5 行 132）
            break :blk try std.fmt.bufPrint(&req_buf, "{{\"Request\":{{\"id\":\"req-1\",\"command\":\"run_shell\",\"payload\":{s}}}}}", .{script});
        } else "{\"Request\":{\"id\":\"req-1\",\"command\":\"get_version\"}}";
        try m.sendServerFrame(st, .text, req_text);
        if (m.expectServerFrame(st, &rbuf, .text, 5000)) |rf| {
            if (std.mem.indexOf(u8, rf.payload, "\"Response\"") != null and
                std.mem.indexOf(u8, rf.payload, "req-1") != null and
                std.mem.indexOf(u8, rf.payload, m.response_marker) != null)
            {
                m.got_response = true;
            } else m.failNow("response payload mismatch");
        } else |err| switch (err) {
            error.Timeout, error.EndOfStream, error.ConnectionResetByPeer => return,
            else => return err,
        }

        // ---- 3) 发 binary Stream（勘误 #7 / Round 2 裁决：裸 Stream 本体 + base64 PCM，
        //         与 server-go / Go 客户端 ParseStreamMessage 一致） ----
        try m.sendServerFrame(st, .binary, "{\"id\":\"s1\",\"tag\":\"play\",\"bytes\":\"AAECAwQ=\"}");

        if (m.hard_drop) {
            // 模拟被顶替：直接断 TCP 不发 close（服务端 CloseNow 语义，audit:63）
            return;
        }
        if (m.wait_record_then_close) {
            _ = m.expectServerFrame(st, &rbuf, .binary, 8000) catch {};
        }

        if (m.close_after) {
            var close_payload: [2]u8 = undefined;
            std.mem.writeInt(u16, &close_payload, 1000, .big);
            try m.sendServerFrame(st, .close, &close_payload);
            // 等 client 回 close（尽力而为）
            _ = m.readServerFrame(st, &rbuf, 2000) catch {};
        }
    }
};

pub fn waitForMockPort(m: *MockServer, io: std.Io) !u16 {
    var spins: usize = 0;
    while (spins < 5000) : (spins += 1) {
        const p = m.port.load(.acquire);
        if (p != 0) return p;
        backoffSleep(io, 1);
    }
    return error.MockServerStartTimeout;
}

test "ox_conn loopback 全链路：握手+Accept 校验+Basic Auth+ping/pong+RPC 自动回复+Stream+干净关闭" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var m = MockServer{ .io = io, .gpa = gpa };
    const th = try std.Thread.spawn(.{}, MockServer.run, .{&m});
    const port = try waitForMockPort(&m, io);

    var conn = Conn.init(io, gpa, 0xC0FFEE);
    defer conn.deinit();
    // URL query 凭据走 Basic Auth（audit:41,45-49）
    var url_buf: [128]u8 = undefined;
    const url = try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}/?u=admin&p=secret", .{port});
    try conn.connect(url);

    var saw_request = false;
    var saw_stream = false;
    var saw_close = false;
    var rounds: usize = 0;
    while (rounds < 20 and (!saw_request or !saw_stream or !saw_close)) : (rounds += 1) {
        const ev = try conn.pump(3000);
        if (ev) |e| switch (e) {
            .handled_request => |hr| {
                saw_request = true;
                try std.testing.expectEqualStrings("get_version", hr.command);
            },
            .stream => |s| {
                saw_stream = true;
                try std.testing.expectEqualStrings("play", s.tag);
                try std.testing.expectEqualSlices(u8, &[_]u8{ 0, 1, 2, 3, 4 }, s.bytes);
            },
            .closed => |c| {
                saw_close = true;
                try std.testing.expect(c.clean); // close(1000)
                try std.testing.expectEqual(@as(u16, 1000), c.code);
            },
            else => {},
        };
    }
    try std.testing.expect(saw_request and saw_stream and saw_close);
    try std.testing.expect(!conn.connected());

    th.join();
    try std.testing.expect(m.fail == null);
    try std.testing.expect(m.got_auth);
    try std.testing.expect(m.key_ok);
    try std.testing.expect(m.got_pong);
    try std.testing.expect(m.got_response);
}

test "ox_conn loopback：401 拒绝鉴权" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var m = MockServer{ .io = io, .gpa = gpa, .reject_auth = true };
    const th = try std.Thread.spawn(.{}, MockServer.run, .{&m});
    const port = try waitForMockPort(&m, io);

    var conn = Conn.init(io, gpa, 7);
    var url_buf: [128]u8 = undefined;
    const url = try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}/?u=admin&p=bad", .{port});
    try std.testing.expectError(error.Unauthorized, conn.connect(url));
    conn.deinit();
    th.join();
    try std.testing.expect(m.fail == null);
}

test "ox_conn loopback：被顶替（无 close 帧直接断）→ closed(clean=false)，在途 RPC 作废" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    var m = MockServer{ .io = io, .gpa = gpa, .hard_drop = true };
    const th = try std.Thread.spawn(.{}, MockServer.run, .{&m});
    const port = try waitForMockPort(&m, io);

    var conn = Conn.init(io, gpa, 99);
    var url_buf: [128]u8 = undefined;
    const url = try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}", .{port});
    try conn.connect(url);

    // 制造一笔在途 RPC：其 Request 帧会先于 mock 的 ping 到达服务端读缓冲，
    // mock 的 expectServerFrame(.pong) 会跳过它（验证交错容错）
    const idx = try conn.beginRemoteCall("get_version", null, RPC_TIMEOUT_MS);
    try std.testing.expectEqual(Conn.RemoteStatus.waiting, conn.remoteStatus(idx));

    var got_closed = false;
    var rounds: usize = 0;
    while (rounds < 20 and !got_closed) : (rounds += 1) {
        const ev = try conn.pump(3000);
        if (ev) |e| switch (e) {
            .closed => |c| {
                got_closed = true;
                try std.testing.expect(!c.clean); // 直接断 TCP ≠ 干净关闭
            },
            else => {},
        };
    }
    try std.testing.expect(got_closed);
    // pending 已被 resetSession 作废（audit:63「作废旧连接上所有 pending RPC」）
    try std.testing.expectEqual(Conn.RemoteStatus.idle, conn.remoteStatus(idx));
    try std.testing.expect(!conn.hasPendingRpc());

    th.join();
    try std.testing.expect(m.fail == null);
    try std.testing.expect(m.got_pong);
    try std.testing.expect(m.got_response);
}

test "ox_conn pending RPC：先注册再发送 + 超时作废" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;

    // initial_delay 让 mock 在客户端 80ms RPC 超时窗口内保持静默
    var m = MockServer{ .io = io, .gpa = gpa, .initial_delay_ms = 1200 };
    const th = try std.Thread.spawn(.{}, MockServer.run, .{&m});
    const port = try waitForMockPort(&m, io);

    var conn = Conn.init(io, gpa, 5);
    var url_buf: [128]u8 = undefined;
    const url = try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}", .{port});
    try conn.connect(url);
    defer conn.deinit();

    // mock 不会响应 nonexistent_cmd；80ms 短超时验证超时路径
    const idx = try conn.beginRemoteCall("nonexistent_cmd", null, 80);
    try std.testing.expectEqual(Conn.RemoteStatus.waiting, conn.remoteStatus(idx));
    try std.testing.expectError(error.RpcTimeout, conn.waitRemote(idx, 2000));
    try std.testing.expectEqual(Conn.RemoteStatus.idle, conn.remoteStatus(idx));

    th.join();
    try std.testing.expect(m.fail == null);
}

test "ReconnectDriver 退避 1s→30s 与成功复位" {
    const urls = [_][]const u8{ "ws://a:4399", "ws://b:4400" };
    var d = ReconnectDriver.init(&urls, false, "小智模式,对话模式");
    try std.testing.expectEqualStrings("ws://a:4399", d.activeUrl());
    try std.testing.expectEqual(@as(u32, 1000), d.markDisconnected());
    try std.testing.expectEqual(@as(u32, 2000), d.markDisconnected());
    try std.testing.expectEqual(@as(u32, 4000), d.markDisconnected());
    d.markConnected();
    try std.testing.expectEqual(@as(u32, 1000), d.markDisconnected());
    // 连续失败封顶 30s（audit:62）
    var i: usize = 0;
    while (i < 10) : (i += 1) _ = d.markDisconnected();
    try std.testing.expectEqual(@as(u32, 30000), d.markDisconnected());
}
