//! 统一会话路由状态机（Phase 4）。
//!
//! 协调三大后端与本地离线唤醒：
//!   - 唤醒词 B / 默认（`@豆包豆包`） -> `doubao_o2`（支持连续追问 vs「在呢」双模式与播报中打断）
//!   - 唤醒词 A / `-switch` 切换词    -> `open_xiaoai_chat` / `open_xiaoai_music` / `open_xiaoai_gemini`
//!   - 原生「小爱同学」               -> `native_xiaoai_yield`（~80ms 停播 + L2/L3 LED 让位 + 2s 自动重武装）
//!   - 本地退出词（`@结束`）           -> 立即停播并回 `idle`

const std = @import("std");
const lx06 = @import("../system/lx06.zig");
const decoder = @import("../kws/decoder.zig");

/// 同一唤醒词 800ms 内防重复触发（audit F.2）
pub const MIN_TRIGGER_INTERVAL_MS: u64 = 800;

pub const Backend = enum {
    idle,
    open_xiaoai_chat,
    open_xiaoai_music,
    open_xiaoai_gemini,
    doubao_o2,
    /// 原生小爱接管期间（让位态，2s 后自动重武装）
    native_xiaoai_yield,
};

pub const RouterEffects = struct {
    interrupt_playback: bool = false,
    cancel_cloud_response: bool = false,
    close_session: bool = false,
    start_doubao_session: bool = false,
    say_hello_if_silent: bool = false,
    switch_open_xiaoai: bool = false,
    led_mode: ?lx06.LedMode = null,
    native_led_takeover: bool = false,
};

pub const Router = struct {
    current: Backend = .idle,
    default_backend: Backend = .doubao_o2,
    exit_playback_threshold: f32 = 0.75,
    last_trigger_ms: u64 = 0,
    yield_until_ms: u64 = 0,
    ai_speaking: bool = false,

    pub fn route(self: *Router, to: Backend) void {
        self.current = to;
    }

    /// 处理原生「小爱同学」唤醒（来自 `/tmp/log/messages`）：
    /// 立刻停播 + 取消云端回复 + 仅 shut L2/L3 保留小爱蓝环 + 进入 2s 让位屏蔽窗。
    pub fn onNativeXiaoAiWake(self: *Router, now_ms: u64) RouterEffects {
        self.current = .native_xiaoai_yield;
        self.ai_speaking = false;
        self.yield_until_ms = now_ms + lx06.NATIVE_HOLD_MS;
        return .{
            .interrupt_playback = true,
            .cancel_cloud_response = true,
            .close_session = true,
            .native_led_takeover = true,
        };
    }

    /// 周期性时钟推进：2s 原生让位窗到期后自动重武装回 `idle`（恢复"豆包豆包"双唤醒待命）。
    pub fn tick(self: *Router, now_ms: u64) void {
        if (self.current == .native_xiaoai_yield and now_ms >= self.yield_until_ms) {
            self.current = .idle;
        }
    }

    /// 处理本地 Zipformer KWS 命中事件（唤醒词 / 退出词 / 播报打断）。
    pub fn onKwsHit(self: *Router, hit: decoder.KeywordHit, now_ms: u64) RouterEffects {
        self.tick(now_ms);
        // 原生小爱让位 2s 窗口内屏蔽本地唤醒
        if (self.current == .native_xiaoai_yield) return .{};

        // 800ms 触发节流
        if (self.last_trigger_ms != 0 and now_ms -| self.last_trigger_ms < MIN_TRIGGER_INTERVAL_MS) {
            return .{};
        }

        // 1) 退出词（`@结束`）：仅在会话活跃时生效且须过 exit_playback_threshold
        if (hit.is_exit) {
            if (self.current == .idle) return .{};
            if (hit.score < self.exit_playback_threshold) return .{};
            self.last_trigger_ms = now_ms;
            self.current = .idle;
            self.ai_speaking = false;
            return .{
                .interrupt_playback = true,
                .cancel_cloud_response = true,
                .close_session = true,
                .led_mode = .off,
            };
        }

        self.last_trigger_ms = now_ms;

        // 2) open-xiaoai 专属唤醒/切换标签
        if (std.mem.indexOf(u8, hit.phrase, "小智") != null or
            std.mem.indexOf(u8, hit.phrase, "音乐") != null)
        {
            self.current = .open_xiaoai_chat;
            self.ai_speaking = false;
            return .{
                .interrupt_playback = true,
                .switch_open_xiaoai = true,
                .led_mode = .listen,
            };
        }

        // 3) 播报中再次唤醒 -> Barge-in 打断并直接进入聆听
        if (self.current == .doubao_o2 and self.ai_speaking) {
            self.ai_speaking = false;
            return .{
                .interrupt_playback = true,
                .cancel_cloud_response = true,
                .led_mode = .listen,
            };
        }

        // 4) 空闲态唤醒 -> 若默认后端为 open-xiaoai 则拉起 open-xiaoai 会话，若为豆包 O2 则置 start_doubao_session
        self.current = self.default_backend;
        return .{
            .interrupt_playback = true,
            .start_doubao_session = (self.default_backend == .doubao_o2),
            .switch_open_xiaoai = (self.default_backend == .open_xiaoai_chat),
            .say_hello_if_silent = true,
            .led_mode = .listen,
        };
    }

    pub fn onAiSpeaking(self: *Router, speaking: bool) ?lx06.LedMode {
        self.ai_speaking = speaking;
        if (self.current == .idle or self.current == .native_xiaoai_yield) return null;
        return if (speaking) .speak else .listen;
    }
};

pub const WakeGateParams = struct {
    vp_wake_sim: f32 = 0.84,
    owner_wake_idle: f32 = 0.20,
    owner_wake_play: f32 = 0.22,
    guest_wake_idle: f32 = 0.34,
    guest_wake_play: f32 = 0.36,
};

/// 两级高灵敏远场召回 + 声纹分级门控（支持 Config 热调）：
/// - 已注册主人声纹且 similarity >= vp_wake_sim：安静态 owner_wake_idle，外放态 owner_wake_play；
/// - 未注册 / 无声纹库 / 低相似度串音：安静态 guest_wake_idle，外放态 guest_wake_play。
pub fn playbackWakeMinScoreTuned(
    aec_active: bool,
    has_voiceprints: bool,
    speaker_registered: bool,
    similarity: f32,
    params: WakeGateParams,
) f32 {
    if (has_voiceprints and speaker_registered and similarity >= params.vp_wake_sim) {
        return if (aec_active) params.owner_wake_play else params.owner_wake_idle;
    }
    return if (aec_active) params.guest_wake_play else params.guest_wake_idle;
}

pub fn playbackWakeMinScoreWithSim(
    aec_active: bool,
    has_voiceprints: bool,
    speaker_registered: bool,
    similarity: f32,
) f32 {
    return playbackWakeMinScoreTuned(aec_active, has_voiceprints, speaker_registered, similarity, .{});
}

pub fn playbackWakeMinScore(aec_active: bool, has_voiceprints: bool, speaker_registered: bool) f32 {
    const sim: f32 = if (has_voiceprints and speaker_registered) 1.0 else 0.0;
    return playbackWakeMinScoreWithSim(aec_active, has_voiceprints, speaker_registered, sim);
}

/// 唤醒后「我在/在呢」连说跳过判定（支持 Config 热调）：
/// - 必须距唤醒命中 >= hold_ms（避开「智」字尾音与早期房间混响）；
/// - 门限按 s32_shift 缩放：shift<=12 为 base_msq_shift12，shift==13 为 /4，shift>=14 为 /16；外放期再 ×8；
/// - 必须未处于明显衰减态（mean_sq * 10 >= prev_raw_msq * 8）才判定为真连说。
pub fn shouldSkipWakeSoundTuned(
    elapsed_ms: u64,
    mean_sq: u64,
    prev_raw_msq: u64,
    s32_shift: u5,
    hw_playing: bool,
    hold_ms: u64,
    base_msq_shift12: u64,
) bool {
    if (elapsed_ms < hold_ms) return false;
    const base_thresh: u64 = if (s32_shift <= 12) base_msq_shift12 else if (s32_shift == 13) base_msq_shift12 / 4 else base_msq_shift12 / 16;
    const eff_thresh: u64 = if (hw_playing) base_thresh * 8 else base_thresh;
    if (mean_sq < eff_thresh) return false;
    return mean_sq * 10 >= prev_raw_msq * 8;
}

pub fn shouldSkipWakeSound(
    elapsed_ms: u64,
    mean_sq: u64,
    prev_raw_msq: u64,
    s32_shift: u5,
    hw_playing: bool,
) bool {
    return shouldSkipWakeSoundTuned(elapsed_ms, mean_sq, prev_raw_msq, s32_shift, hw_playing, 200, 260_000);
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "router transitions between backends" {
    var r = Router{};
    try std.testing.expectEqual(Backend.idle, r.current);
    r.route(.doubao_o2);
    try std.testing.expectEqual(Backend.doubao_o2, r.current);
    r.route(.native_xiaoai_yield);
    try std.testing.expectEqual(Backend.native_xiaoai_yield, r.current);
}

test "router full coexistence lifecycle: wake -> barge-in -> native yield 2s -> re-arm -> exit" {
    var r = Router{};
    const wake_hit = decoder.KeywordHit{ .phrase = "豆包豆包", .score = 0.85, .keyword_id = 0, .frame_offset = 10, .is_exit = false };

    // 1) 空闲唤醒进入豆包 O2
    const e1 = r.onKwsHit(wake_hit, 1000);
    try std.testing.expectEqual(Backend.doubao_o2, r.current);
    try std.testing.expect(e1.start_doubao_session);
    try std.testing.expectEqual(lx06.LedMode.listen, e1.led_mode.?);

    // 2) 播报中打断（barge-in）
    _ = r.onAiSpeaking(true);
    const e2 = r.onKwsHit(wake_hit, 2500);
    try std.testing.expect(e2.interrupt_playback and e2.cancel_cloud_response);
    try std.testing.expect(!r.ai_speaking);

    // 3) 喊「小爱同学」原生让位 -> 停播 + L2/L3 恢复 + 2s 屏蔽窗
    const e3 = r.onNativeXiaoAiWake(4000);
    try std.testing.expectEqual(Backend.native_xiaoai_yield, r.current);
    try std.testing.expect(e3.interrupt_playback and e3.native_led_takeover and e3.close_session);

    // 2s 内屏蔽本地唤醒
    const blocked = r.onKwsHit(wake_hit, 5500);
    try std.testing.expect(!blocked.start_doubao_session);
    try std.testing.expectEqual(Backend.native_xiaoai_yield, r.current);

    // 2s 后自动重武装，再次喊「豆包豆包」立刻恢复
    const e4 = r.onKwsHit(wake_hit, 6500);
    try std.testing.expectEqual(Backend.doubao_o2, r.current);
    try std.testing.expect(e4.start_doubao_session);

    // 4) 低置信退出词被拦截，高置信退出词结束会话
    const low_exit = decoder.KeywordHit{ .phrase = "结束", .score = 0.50, .keyword_id = 8, .frame_offset = 20, .is_exit = true };
    _ = r.onKwsHit(low_exit, 8000);
    try std.testing.expectEqual(Backend.doubao_o2, r.current);

    const hi_exit = decoder.KeywordHit{ .phrase = "结束", .score = 0.85, .keyword_id = 8, .frame_offset = 30, .is_exit = true };
    const e5 = r.onKwsHit(hi_exit, 9500);
    try std.testing.expectEqual(Backend.idle, r.current);
    try std.testing.expect(e5.close_session and e5.interrupt_playback);
}

test "playbackWakeMinScoreWithSim tiered owner vs guest gates across idle and playback" {
    // 已注册主人声纹且 sim >= 0.84：安静态 0.20，外放态 0.22
    try std.testing.expectEqual(@as(f32, 0.20), playbackWakeMinScoreWithSim(false, true, true, 0.84));
    try std.testing.expectEqual(@as(f32, 0.22), playbackWakeMinScoreWithSim(true, true, true, 0.868));
    try std.testing.expect(0.24 >= playbackWakeMinScoreWithSim(true, true, true, 0.918));

    // 已注册但低相似串音/绘本（sim < 0.84）：按访客严格门槛（安静 0.34，外放 0.36）
    try std.testing.expectEqual(@as(f32, 0.34), playbackWakeMinScoreWithSim(false, true, true, 0.839));
    try std.testing.expectEqual(@as(f32, 0.36), playbackWakeMinScoreWithSim(true, true, true, 0.826));
    try std.testing.expect(0.30 < playbackWakeMinScoreWithSim(false, true, true, 0.746));

    // 无声纹库 / 未匹配访客：静默期 0.34，外放期 0.36
    try std.testing.expectEqual(@as(f32, 0.34), playbackWakeMinScore(false, false, false));
    try std.testing.expectEqual(@as(f32, 0.34), playbackWakeMinScore(false, true, false));
    try std.testing.expectEqual(@as(f32, 0.36), playbackWakeMinScore(true, false, false));
    try std.testing.expectEqual(@as(f32, 0.36), playbackWakeMinScore(true, true, false));
    try std.testing.expect(0.376 >= playbackWakeMinScoreWithSim(true, true, false, 0.75));
}

test "shouldSkipWakeSound blocks tail reverb decay and enforces 200ms hold" {
    // 95ms 早期尾音即便高达 386787 也不跳过
    try std.testing.expect(!shouldSkipWakeSound(95, 386_787, 300_000, 12, false));
    try std.testing.expect(!shouldSkipWakeSound(199, 300_000, 300_000, 12, false));
    // 200ms 后但处于混响衰减态（mean_sq < 0.8 * prev）不跳过
    try std.testing.expect(!shouldSkipWakeSound(220, 270_000, 400_000, 12, false));
    // 200ms 后旧门限 105856..259999 不跳过（shift=12 门限 260000）
    try std.testing.expect(!shouldSkipWakeSound(220, 180_000, 150_000, 12, false));
    // 真正的持续高能连说 (>=260000 且未明显衰减) 才跳过
    try std.testing.expect(shouldSkipWakeSound(220, 280_000, 260_000, 12, false));
    // 外放期门限 ×8 (2,080,000)
    try std.testing.expect(!shouldSkipWakeSound(250, 1_500_000, 1_400_000, 12, true));
    try std.testing.expect(shouldSkipWakeSound(250, 2_200_000, 2_000_000, 12, true));
    // shift=13 / shift=14 按 /4 与 /16 缩放门限（260000 -> 65000 / 16250）
    try std.testing.expect(!shouldSkipWakeSound(220, 64_999, 60_000, 13, false));
    try std.testing.expect(shouldSkipWakeSound(220, 65_000, 65_000, 13, false));
    try std.testing.expect(!shouldSkipWakeSound(220, 16_249, 10_000, 14, false));
    try std.testing.expect(shouldSkipWakeSound(220, 16_250, 16_250, 14, false));
}

test "default wake word routes to open_xiaoai_chat when doubao_o2 is not default" {
    const wake_hit = decoder.KeywordHit{ .phrase = "豆包豆包", .score = 0.85, .keyword_id = 0, .frame_offset = 10, .is_exit = false };

    var r_ox = Router{ .default_backend = .open_xiaoai_chat };
    const e_ox = r_ox.onKwsHit(wake_hit, 1000);
    try std.testing.expectEqual(Backend.open_xiaoai_chat, r_ox.current);
    try std.testing.expect(e_ox.switch_open_xiaoai);
    try std.testing.expect(!e_ox.start_doubao_session);

    var r_db = Router{ .default_backend = .doubao_o2 };
    const e_db = r_db.onKwsHit(wake_hit, 1000);
    try std.testing.expectEqual(Backend.doubao_o2, r_db.current);
    try std.testing.expect(e_db.start_doubao_session);
    try std.testing.expect(!e_db.switch_open_xiaoai);
}
