//! open-xiaoai 服务端 WebSocket 客户端（Phase 4）。
//!
//! 协议契约见 docs/audit/open-xiaoai-protocol.md：
//! 音频上行/下行帧格式、RPC 信封、播放状态上报、音乐联动、-switch 多服务端。
//! Phase 4 用 std.Io.net + std.crypto.Tls 实现，零 OpenSSL。

const std = @import("std");

pub const Client = struct {
    server_url: []const u8,

    // TODO(Phase 4): connect/handshake、RPC 信封收发、音频上下行、
    //                播放状态上报、音乐指令集、多服务端热切换。
};

test "client carries server url" {
    const c = Client{ .server_url = "ws://192.168.1.10:8000/xiaoai" };
    try std.testing.expect(c.server_url.len > 0);
}
