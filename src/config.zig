//! 运行时配置：/data/xiaoai/config.ini 解析（Phase 4 落地，对齐 lx06 config.ini 语义）。

const std = @import("std");

pub const Config = struct {
    /// arecord 设备名（LX06 asound.conf 的 8ch shm 采集插件别名）
    alsa_device: []const u8 = "default",
    /// s32_shift 增益档位：14=儿童/远场, 13=标准, 12=近场响亮（Phase 3 审计确认语义）
    s32_shift: u5 = 13,
    /// 豆包 O2 appkey / access token
    doubao_appkey: []const u8 = "",
    doubao_token: []const u8 = "",
    /// open-xiaoai 服务端 URL 列表（-switch 多服务端切换）
    open_xiaoai_servers: []const []const u8 = &.{},
    /// 播放增益（tanh 软限幅上限 2.60）
    playback_gain: f32 = 1.0,

    // TODO(Phase 4): ini 解析器（零分配、启动时一次性读入静态缓冲）。
};

test "default config is zero-dependency constructible" {
    const c = Config{};
    try std.testing.expectEqual(@as(u5, 13), c.s32_shift);
}
