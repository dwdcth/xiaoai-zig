//! LX06 系统对接（Phase 4）：aplay 播放队列、ubus LED/音量、原生小爱共存。
//!
//! - aplay 流式 PCM 播放（512+ chunk 长故事队列）。
//! - `ubus call` LED 三态环控制 + 音量加减同步。
//! - `/tmp/log/messages` 监听原生「小爱同学」唤醒：~80ms 停播、恢复 LED、
//!   让位、2s 后重武装。模式串与调用细节见 docs/audit/lx06-dsp-protocol.md 的 G 节。

const std = @import("std");

/// 播放子系统的固定 chunk 规格（Phase 4 审计后可能调整）。
pub const PLAYBACK_CHUNK_BYTES: usize = 3200; // 100ms @ 16k mono s16le

pub const YieldPolicy = struct {
    /// 检测到原生唤醒后停播的时限
    stop_playback_ms: u32 = 80,
    /// 让位后重新武装本地唤醒的静默期
    rearm_delay_ms: u32 = 2000,
};

test "yield policy timing constants" {
    const p = YieldPolicy{};
    try std.testing.expectEqual(@as(u32, 80), p.stop_playback_ms);
    try std.testing.expectEqual(@as(u32, 2000), p.rearm_delay_ms);
}
