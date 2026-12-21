//! 统一会话路由状态机（Phase 4）。
//!
//! 三个后端按唤醒词/切换指令路由：
//!   - 唤醒词 A / 切换指令 -> open-xiaoai（Chat / Music / Gemini）
//!   - 唤醒词 B / 默认     -> 豆包 O2 实时语音
//!   - 原生「小爱同学」     -> 让位原生固件（~80ms 停播 + LED 恢复 + 2s 重武装）

const std = @import("std");

pub const Backend = enum {
    idle,
    open_xiaoai_chat,
    open_xiaoai_music,
    open_xiaoai_gemini,
    doubao_o2,
    /// 原生小爱接管期间（让位态）
    native_xiaoai_yield,
};

pub const Router = struct {
    current: Backend = .idle,

    pub fn route(self: *Router, to: Backend) void {
        // TODO(Phase 4): 会话拆除/建立、播放队列冲刷、LED 状态迁移。
        self.current = to;
    }
};

test "router transitions between backends" {
    var r = Router{};
    try std.testing.expectEqual(Backend.idle, r.current);
    r.route(.doubao_o2);
    try std.testing.expectEqual(Backend.doubao_o2, r.current);
    r.route(.native_xiaoai_yield);
    try std.testing.expectEqual(Backend.native_xiaoai_yield, r.current);
}
