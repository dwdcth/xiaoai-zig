//! 火山引擎豆包 O2 实时语音 WebSocket/TLS 客户端（Phase 4）。
//!
//! 协议契约见 docs/audit/lx06-dsp-protocol.md 的 H 节：URL/鉴权头、
//! 上行音频格式、下行事件 JSON（ASR 部分/对话/TTS 起止/websearch）、
//! 会话生命周期。双模式唤醒（连续追问 vs「在呢」提示）与播报中打断。

const std = @import("std");

pub const Session = struct {
    appkey: []const u8,
    token: []const u8,
    connected: bool = false,

    // TODO(Phase 4): TLS 握手、事件泵、上行音频分片、中断(barge-in)处理。
};

test "session starts disconnected" {
    const s = Session{ .appkey = "k", .token = "t" };
    try std.testing.expect(!s.connected);
}
