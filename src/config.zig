//! 运行时配置：`/data/xiaoai-zig/config.ini` 零分配静态缓冲解析（Phase 4）。
//!
//! 完整对齐 `docs/audit/lx06-dsp-protocol.md` I.1 节与 `open-xiaoai` 多服务端参数。

const std = @import("std");

pub const MAX_SERVERS: usize = 8;
pub const MAX_INI_BYTES: usize = 16 * 1024;

pub const Config = struct {
    /// arecord 设备名（LX06 asound.conf 共享录音别名 noop）
    alsa_device: []const u8 = "noop",
    /// s32_shift 增益档位：14=原厂, 13=+6dB, 12=+12dB 远场推荐（安全范围 12..14，禁止 <=11 防削波）
    s32_shift: u5 = 13,
    /// 播放增益（tanh 0.80 膝点软限幅，默认 2.60，合法范围 (0, 3.0]）
    playback_gain: f32 = 2.60,

    // --- KWS 唤醒 ---
    kws_agc: bool = true,
    kws_debug_phones: bool = false,
    kws_threshold: f32 = 0.10,
    kws_score: f32 = 2.6,
    exit_playback_threshold: f32 = 0.75,
    /// 唤醒后远场上行增益过渡起点 RMS 与上限（s32_shift=12 推荐 quiet=78 / max=13.5）
    asr_gain_quiet_rms: f32 = 78.0,
    asr_gain_max: f32 = 13.5,
    /// 两级唤醒与远场声学热调参数（对齐 Wave 21 实测最优默认值）
    owner_wake_idle: f32 = 0.20,
    owner_wake_play: f32 = 0.22,
    guest_wake_idle: f32 = 0.34,
    guest_wake_play: f32 = 0.36,
    wake_delay_idle_ms: u32 = 280,
    wake_delay_play_ms: u32 = 340,
    cont_skip_hold_ms: u32 = 200,
    cont_skip_msq: u32 = 260_000,
    kws_agc_max: f32 = 22.0,
    kws_agc_target: f32 = 0.085,
    ambient_floor_mult: f32 = 1.38,
    /// 自定义唤醒词（单行分号分隔，如 `小智小智=xiao3 zhi4 xiao3 zhi4; 豆包豆包=dou4 bao1 dou4 bao1`；留空走默认词表）
    keywords: []const u8 = "",
    keywords_file: []const u8 = "",
    say_hello: []const u8 = "在呢",
    weights_path: []const u8 = "",
    graph_path: []const u8 = "",

    // --- 豆包 O2 实时语音 ---
    doubao_protocol: []const u8 = "o2",
    doubao_url: []const u8 = "wss://openspeech.bytedance.com/api/v3/realtime/dialogue",
    doubao_api_key: []const u8 = "",
    doubao_appkey: []const u8 = "PlgvMymc7f3tQnJ6",
    doubao_token: []const u8 = "",
    doubao_voice: []const u8 = "zh_female_vv_jupiter_bigtts",
    doubao_bot_name: []const u8 = "豆包",
    doubao_system_role: []const u8 = "你是豆包，一个友善简洁的家庭语音助手。",
    doubao_speaking_style: []const u8 = "语气温暖自然、简明清晰。",
    doubao_end_smooth_window_ms: u32 = 2500,
    doubao_websearch_api_key: []const u8 = "",
    doubao_websearch_type: []const u8 = "web",
    ca_cert_path: []const u8 = "/data/xiaoai-zig/ca-certificates.crt",

    // --- 会话控制 ---
    idle_seconds: u32 = 120,
    smart_turn: bool = true,
    smart_turn_complete_ms: u32 = 1200,

    // --- open-xiaoai 多服务端 ---
    open_xiaoai_servers_buf: [MAX_SERVERS][]const u8 = @splat(""),
    open_xiaoai_server_count: usize = 0,
    open_xiaoai_servers: []const []const u8 = &.{},
    switch_mode: bool = false,
    switch_keywords: []const u8 = "小智模式,对话模式",

    // --- 声纹与人群识别（老人/小孩/家庭成员） ---
    voiceprint_enabled: bool = true,
    voiceprint_file: []const u8 = "/data/xiaoai-zig/voiceprints.dat",
    voiceprint_threshold: f32 = 0.72,
    vp_wake_sim: f32 = 0.84,
    voiceprint_auto_prompt: bool = true,

    // --- 内置局域网网页配置后台 ---
    web_enabled: bool = true,
    web_port: u16 = 8080,
    web_password: []const u8 = "",

    pub fn validate(self: *const Config) !void {
        if (self.s32_shift < 12 or self.s32_shift > 14) return error.InvalidS32Shift;
        if (self.playback_gain <= 0.0 or self.playback_gain > 3.0) return error.InvalidPlaybackGain;
        if (self.kws_threshold <= 0.0 or self.kws_threshold > 1.0) return error.InvalidKwsThreshold;
        if (self.kws_score < 1.5 or self.kws_score > 4.0) return error.InvalidKwsScore;
        if (self.asr_gain_quiet_rms < 10.0 or self.asr_gain_quiet_rms > 200.0) return error.InvalidAsrGainQuietRms;
        if (self.asr_gain_max < 8.0 or self.asr_gain_max > 18.0) return error.InvalidAsrGainMax;
        if (self.vp_wake_sim < 0.50 or self.vp_wake_sim > 0.98) return error.InvalidVpWakeSim;
        if (self.owner_wake_idle < 0.10 or self.owner_wake_idle > 0.80) return error.InvalidOwnerWakeIdle;
        if (self.owner_wake_play < 0.10 or self.owner_wake_play > 0.80) return error.InvalidOwnerWakePlay;
        if (self.guest_wake_idle < 0.15 or self.guest_wake_idle > 0.90) return error.InvalidGuestWakeIdle;
        if (self.guest_wake_play < 0.15 or self.guest_wake_play > 0.90) return error.InvalidGuestWakePlay;
        if (self.wake_delay_idle_ms < 50 or self.wake_delay_idle_ms > 1000) return error.InvalidWakeDelayIdleMs;
        if (self.wake_delay_play_ms < 50 or self.wake_delay_play_ms > 1000) return error.InvalidWakeDelayPlayMs;
        if (self.cont_skip_hold_ms < 50 or self.cont_skip_hold_ms > 600) return error.InvalidContSkipHoldMs;
        if (self.cont_skip_msq < 1000 or self.cont_skip_msq > 5_000_000) return error.InvalidContSkipMsq;
        if (self.kws_agc_max < 8.0 or self.kws_agc_max > 30.0) return error.InvalidKwsAgcMax;
        if (self.kws_agc_target < 0.03 or self.kws_agc_target > 0.20) return error.InvalidKwsAgcTarget;
        if (self.ambient_floor_mult < 1.05 or self.ambient_floor_mult > 3.00) return error.InvalidAmbientFloorMult;
        if (self.exit_playback_threshold < 0.30 or self.exit_playback_threshold > 1.0) return error.InvalidExitThreshold;
        if (self.doubao_end_smooth_window_ms < 500 or self.doubao_end_smooth_window_ms > 50000) return error.InvalidSmoothWindow;
        if (self.smart_turn_complete_ms < 300 or self.smart_turn_complete_ms > 10000) return error.InvalidSmartTurnMs;
        if (self.idle_seconds < 1 or self.idle_seconds > 900) return error.InvalidIdleSeconds;
        if (self.voiceprint_threshold < 0.30 or self.voiceprint_threshold > 0.99) return error.InvalidVoiceprintThreshold;
        if (self.web_enabled and self.web_port == 0) return error.InvalidWebPort;
    }

    pub fn servers(self: *const Config) []const []const u8 {
        if (self.open_xiaoai_server_count > 0) {
            return self.open_xiaoai_servers_buf[0..self.open_xiaoai_server_count];
        }
        return self.open_xiaoai_servers;
    }

    /// 零分配解析 INI 文本（切片直接指向 `ini_text` 缓冲区，调用方负责保持 `ini_text` 存活）。
    pub fn parseIni(ini_text: []const u8) !Config {
        var cfg = Config{};
        var section: []const u8 = "";

        var lines = std.mem.splitScalar(u8, ini_text, '\n');
        while (lines.next()) |raw_line| {
            const trimmed = std.mem.trim(u8, raw_line, " \t\r");
            if (trimmed.len == 0 or trimmed[0] == '#' or trimmed[0] == ';') continue;

            if (trimmed[0] == '[') {
                if (std.mem.indexOfScalar(u8, trimmed, ']')) |end_i| {
                    section = std.mem.trim(u8, trimmed[1..end_i], " \t");
                }
                continue;
            }

            const eq = std.mem.indexOfScalar(u8, trimmed, '=') orelse continue;
            const key = std.mem.trim(u8, trimmed[0..eq], " \t");
            var val = std.mem.trim(u8, trimmed[eq + 1 ..], " \t");
            // 剥去成对引号
            if (val.len >= 2 and ((val[0] == '"' and val[val.len - 1] == '"') or
                (val[0] == '\'' and val[val.len - 1] == '\'')))
            {
                val = val[1 .. val.len - 1];
            }

            if (std.mem.eql(u8, section, "realtime")) {
                if (std.mem.eql(u8, key, "protocol")) cfg.doubao_protocol = val else if (std.mem.eql(u8, key, "url")) cfg.doubao_url = val else if (std.mem.eql(u8, key, "api_key")) cfg.doubao_api_key = val else if (std.mem.eql(u8, key, "app_key")) cfg.doubao_appkey = val else if (std.mem.eql(u8, key, "voice")) cfg.doubao_voice = val else if (std.mem.eql(u8, key, "bot_name")) cfg.doubao_bot_name = val else if (std.mem.eql(u8, key, "system_role")) cfg.doubao_system_role = val else if (std.mem.eql(u8, key, "speaking_style")) cfg.doubao_speaking_style = val else if (std.mem.eql(u8, key, "ca_cert")) cfg.ca_cert_path = val;
            } else if (std.mem.eql(u8, section, "realtime.o2")) {
                if (std.mem.eql(u8, key, "voice")) cfg.doubao_voice = val else if (std.mem.eql(u8, key, "end_smooth_window_ms")) cfg.doubao_end_smooth_window_ms = try std.fmt.parseInt(u32, val, 10) else if (std.mem.eql(u8, key, "websearch_api_key")) cfg.doubao_websearch_api_key = val else if (std.mem.eql(u8, key, "websearch_type")) cfg.doubao_websearch_type = val;
            } else if (std.mem.eql(u8, section, "wakeup")) {
                if (std.mem.eql(u8, key, "kws_agc")) cfg.kws_agc = parseBool(val) else if (std.mem.eql(u8, key, "kws_debug_phones")) cfg.kws_debug_phones = parseBool(val) else if (std.mem.eql(u8, key, "say_hello")) cfg.say_hello = val else if (std.mem.eql(u8, key, "keywords")) cfg.keywords = val else if (std.mem.eql(u8, key, "keywords_file")) cfg.keywords_file = val else if (std.mem.eql(u8, key, "s32_shift")) cfg.s32_shift = try std.fmt.parseInt(u5, val, 10) else if (std.mem.eql(u8, key, "kws_threshold")) cfg.kws_threshold = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "kws_score")) cfg.kws_score = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "asr_gain_quiet_rms")) cfg.asr_gain_quiet_rms = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "asr_gain_max")) cfg.asr_gain_max = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "owner_wake_idle")) cfg.owner_wake_idle = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "owner_wake_play")) cfg.owner_wake_play = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "guest_wake_idle")) cfg.guest_wake_idle = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "guest_wake_play")) cfg.guest_wake_play = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "wake_delay_idle_ms")) cfg.wake_delay_idle_ms = try std.fmt.parseInt(u32, val, 10) else if (std.mem.eql(u8, key, "wake_delay_play_ms")) cfg.wake_delay_play_ms = try std.fmt.parseInt(u32, val, 10) else if (std.mem.eql(u8, key, "cont_skip_hold_ms")) cfg.cont_skip_hold_ms = try std.fmt.parseInt(u32, val, 10) else if (std.mem.eql(u8, key, "cont_skip_msq")) cfg.cont_skip_msq = try std.fmt.parseInt(u32, val, 10) else if (std.mem.eql(u8, key, "kws_agc_max")) cfg.kws_agc_max = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "kws_agc_target")) cfg.kws_agc_target = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "ambient_floor_mult")) cfg.ambient_floor_mult = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "exit_playback_threshold")) cfg.exit_playback_threshold = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "weights_path")) cfg.weights_path = val else if (std.mem.eql(u8, key, "graph_path")) cfg.graph_path = val;
            } else if (std.mem.eql(u8, section, "conversation")) {
                if (std.mem.eql(u8, key, "idle_seconds")) cfg.idle_seconds = try std.fmt.parseInt(u32, val, 10) else if (std.mem.eql(u8, key, "smart_turn")) cfg.smart_turn = parseBool(val) else if (std.mem.eql(u8, key, "smart_turn_complete_ms")) cfg.smart_turn_complete_ms = try std.fmt.parseInt(u32, val, 10);
            } else if (std.mem.eql(u8, section, "audio")) {
                if (std.mem.eql(u8, key, "alsa_device")) cfg.alsa_device = val else if (std.mem.eql(u8, key, "playback_gain")) cfg.playback_gain = try std.fmt.parseFloat(f32, val);
            } else if (std.mem.eql(u8, section, "open_xiaoai")) {
                if (std.mem.eql(u8, key, "server") or std.mem.eql(u8, key, "servers")) {
                    var it = std.mem.tokenizeAny(u8, val, ", ");
                    while (it.next()) |u| {
                        if (cfg.open_xiaoai_server_count < MAX_SERVERS) {
                            cfg.open_xiaoai_servers_buf[cfg.open_xiaoai_server_count] = u;
                            cfg.open_xiaoai_server_count += 1;
                        }
                    }
                } else if (std.mem.eql(u8, key, "switch")) cfg.switch_mode = parseBool(val) else if (std.mem.eql(u8, key, "switch_keywords")) cfg.switch_keywords = val;
            } else if (std.mem.eql(u8, section, "voiceprint")) {
                if (std.mem.eql(u8, key, "enabled")) cfg.voiceprint_enabled = parseBool(val) else if (std.mem.eql(u8, key, "file")) cfg.voiceprint_file = val else if (std.mem.eql(u8, key, "threshold")) cfg.voiceprint_threshold = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "vp_wake_sim")) cfg.vp_wake_sim = try std.fmt.parseFloat(f32, val) else if (std.mem.eql(u8, key, "auto_prompt")) cfg.voiceprint_auto_prompt = parseBool(val);
            } else if (std.mem.eql(u8, section, "web")) {
                if (std.mem.eql(u8, key, "enabled")) cfg.web_enabled = parseBool(val) else if (std.mem.eql(u8, key, "port")) cfg.web_port = try std.fmt.parseInt(u16, val, 10) else if (std.mem.eql(u8, key, "password")) cfg.web_password = val;
            }
        }
        try cfg.validate();
        return cfg;
    }

    /// 序列化为标准 config.ini 文本（供网页配置页落盘保存；清洗单行字段防换行注入）。
    pub fn serializeIni(self: *const Config, out: []u8) ![]const u8 {
        var fbs = std.Io.Writer.fixed(out);
        const w = &fbs;
        try w.writeAll("[realtime]\nprotocol = ");
        try writeCleanLine(w, self.doubao_protocol);
        try w.writeAll("\nurl = ");
        try writeCleanLine(w, self.doubao_url);
        try w.writeAll("\napi_key = ");
        try writeCleanLine(w, self.doubao_api_key);
        try w.writeAll("\napp_key = ");
        try writeCleanLine(w, self.doubao_appkey);
        try w.writeAll("\nbot_name = ");
        try writeCleanLine(w, self.doubao_bot_name);
        try w.writeAll("\nsystem_role = ");
        try writeCleanLine(w, self.doubao_system_role);
        try w.writeAll("\nspeaking_style = ");
        try writeCleanLine(w, self.doubao_speaking_style);
        try w.writeAll("\nca_cert = ");
        try writeCleanLine(w, self.ca_cert_path);
        try w.writeAll("\n\n[realtime.o2]\nvoice = ");
        try writeCleanLine(w, self.doubao_voice);
        try w.print("\nend_smooth_window_ms = {d}\nwebsearch_api_key = ", .{self.doubao_end_smooth_window_ms});
        try writeCleanLine(w, self.doubao_websearch_api_key);
        try w.writeAll("\nwebsearch_type = ");
        try writeCleanLine(w, self.doubao_websearch_type);
        try w.print(
            "\n\n[wakeup]\ns32_shift = {d}\nkws_agc = {s}\nkws_debug_phones = {s}\nkws_threshold = {d:.2}\nkws_score = {d:.2}\n" ++
                "asr_gain_quiet_rms = {d:.1}\nasr_gain_max = {d:.1}\nowner_wake_idle = {d:.2}\nowner_wake_play = {d:.2}\n" ++
                "guest_wake_idle = {d:.2}\nguest_wake_play = {d:.2}\nwake_delay_idle_ms = {d}\nwake_delay_play_ms = {d}\n" ++
                "cont_skip_hold_ms = {d}\ncont_skip_msq = {d}\nkws_agc_max = {d:.1}\nkws_agc_target = {d:.3}\n" ++
                "ambient_floor_mult = {d:.2}\nexit_playback_threshold = {d:.2}\nsay_hello = ",
            .{
                self.s32_shift,
                if (self.kws_agc) "on" else "off",
                if (self.kws_debug_phones) "on" else "off",
                self.kws_threshold,
                self.kws_score,
                self.asr_gain_quiet_rms,
                self.asr_gain_max,
                self.owner_wake_idle,
                self.owner_wake_play,
                self.guest_wake_idle,
                self.guest_wake_play,
                self.wake_delay_idle_ms,
                self.wake_delay_play_ms,
                self.cont_skip_hold_ms,
                self.cont_skip_msq,
                self.kws_agc_max,
                self.kws_agc_target,
                self.ambient_floor_mult,
                self.exit_playback_threshold,
            },
        );
        try writeCleanLine(w, self.say_hello);
        try w.writeAll("\nkeywords = ");
        // 将多行唤醒词统一折叠为单行分号分隔，保证 config.ini 格式整洁
        var kw_first = true;
        var kw_it = std.mem.tokenizeAny(u8, self.keywords, "\r\n;");
        while (kw_it.next()) |raw_k| {
            const k = std.mem.trim(u8, raw_k, " \t");
            if (k.len == 0) continue;
            if (!kw_first) try w.writeAll("; ");
            kw_first = false;
            try writeCleanLine(w, k);
        }
        try w.writeAll("\nkeywords_file = ");
        try writeCleanLine(w, self.keywords_file);
        try w.print(
            "\n\n[conversation]\nidle_seconds = {d}\nsmart_turn = {s}\nsmart_turn_complete_ms = {d}\n\n[audio]\nalsa_device = ",
            .{
                self.idle_seconds,
                if (self.smart_turn) "on" else "off",
                self.smart_turn_complete_ms,
            },
        );
        try writeCleanLine(w, self.alsa_device);
        try w.print("\nplayback_gain = {d:.2}\n\n[open_xiaoai]\nservers = ", .{self.playback_gain});
        const srvs = self.servers();
        for (srvs, 0..) |srv, i| {
            if (i > 0) try w.writeAll(",");
            try writeCleanLine(w, srv);
        }
        try w.print("\nswitch = {s}\nswitch_keywords = ", .{if (self.switch_mode) "on" else "off"});
        try writeCleanLine(w, self.switch_keywords);
        try w.print("\n\n[voiceprint]\nenabled = {s}\nfile = ", .{if (self.voiceprint_enabled) "on" else "off"});
        try writeCleanLine(w, self.voiceprint_file);
        try w.print("\nthreshold = {d:.2}\nvp_wake_sim = {d:.2}\nauto_prompt = {s}\n\n[web]\nenabled = {s}\nport = {d}\npassword = ", .{
            self.voiceprint_threshold,
            self.vp_wake_sim,
            if (self.voiceprint_auto_prompt) "on" else "off",
            if (self.web_enabled) "on" else "off",
            self.web_port,
        });
        try writeCleanLine(w, self.web_password);
        try w.writeByte('\n');
        return out[0..fbs.end];
    }
};

fn writeCleanLine(w: *std.Io.Writer, s: []const u8) !void {
    for (s) |ch| {
        try w.writeByte(if (ch == '\r' or ch == '\n') ' ' else ch);
    }
}

fn parseBool(v: []const u8) bool {
    return std.ascii.eqlIgnoreCase(v, "on") or
        std.ascii.eqlIgnoreCase(v, "true") or
        std.mem.eql(u8, v, "1") or
        std.ascii.eqlIgnoreCase(v, "yes");
}

test "default config is zero-dependency constructible" {
    const c = Config{};
    try c.validate();
    try std.testing.expectEqual(@as(u5, 13), c.s32_shift);
    try std.testing.expectEqualStrings("noop", c.alsa_device);
    try std.testing.expectApproxEqAbs(@as(f32, 2.60), c.playback_gain, 1e-5);
}

test "parseIni parses sections, values, servers and enforces bounds" {
    const sample =
        \\# LX06 xiaoai-zig config
        \\[realtime]
        \\protocol = o2
        \\api_key = test-key-123
        \\bot_name = 豆包
        \\[realtime.o2]
        \\end_smooth_window_ms = 2200
        \\websearch_api_key = ws-key-999
        \\[wakeup]
        \\s32_shift = 12
        \\kws_agc = on
        \\kws_threshold = 0.12
        \\[audio]
        \\playback_gain = 2.40
        \\[open_xiaoai]
        \\servers = ws://192.168.1.10:4399, ws://192.168.1.10:4400
        \\switch = true
        \\switch_keywords = 小智模式,对话模式
    ;
    const cfg = try Config.parseIni(sample);
    try std.testing.expectEqualStrings("test-key-123", cfg.doubao_api_key);
    try std.testing.expectEqual(@as(u32, 2200), cfg.doubao_end_smooth_window_ms);
    try std.testing.expectEqualStrings("ws-key-999", cfg.doubao_websearch_api_key);
    try std.testing.expectEqual(@as(u5, 12), cfg.s32_shift);
    try std.testing.expectApproxEqAbs(@as(f32, 2.40), cfg.playback_gain, 1e-5);
    try std.testing.expect(cfg.switch_mode);
    try std.testing.expectEqual(@as(usize, 2), cfg.servers().len);
    try std.testing.expectEqualStrings("ws://192.168.1.10:4399", cfg.servers()[0]);
    try std.testing.expectEqualStrings("ws://192.168.1.10:4400", cfg.servers()[1]);

    // 越界参数必须拒绝（含 s32_shift <= 11 禁用及 Wave 22 远场调参边界）
    try std.testing.expectError(error.InvalidPlaybackGain, Config.parseIni("[audio]\nplayback_gain = 4.5\n"));
    try std.testing.expectError(error.InvalidS32Shift, Config.parseIni("[wakeup]\ns32_shift = 11\n"));
    try std.testing.expectError(error.InvalidVpWakeSim, Config.parseIni("[voiceprint]\nvp_wake_sim = 0.99\n"));
    try std.testing.expectError(error.InvalidKwsAgcMax, Config.parseIni("[wakeup]\nkws_agc_max = 35.0\n"));
    try std.testing.expectError(error.InvalidContSkipMsq, Config.parseIni("[wakeup]\ncont_skip_msq = 100\n"));

    // serializeIni 单行清洗防 CRLF 换行注入伪造 [section]/key
    var evil = Config{};
    evil.say_hello = "在呢\n[web]\npassword = hacked\r\n";
    evil.doubao_api_key = "k1\nfake=1";
    var evil_buf: [4096]u8 = undefined;
    const evil_ini = try evil.serializeIni(&evil_buf);
    try std.testing.expect(std.mem.indexOf(u8, evil_ini, "\n[web]\npassword = hacked") == null);
    try std.testing.expect(std.mem.indexOf(u8, evil_ini, "\nfake=1") == null);
    const parsed_evil = try Config.parseIni(evil_ini);
    try std.testing.expectEqualStrings("", parsed_evil.web_password);

    // serializeIni -> parseIni 往返一致（含 [web]、[voiceprint] 与全部 Wave 22 字段）
    var ser_buf: [4096]u8 = undefined;
    const ini_out = try cfg.serializeIni(&ser_buf);
    const cfg2 = try Config.parseIni(ini_out);
    try std.testing.expectEqualStrings(cfg.doubao_api_key, cfg2.doubao_api_key);
    try std.testing.expectEqual(cfg.web_port, cfg2.web_port);
    try std.testing.expectApproxEqAbs(cfg.voiceprint_threshold, cfg2.voiceprint_threshold, 1e-4);
    try std.testing.expectApproxEqAbs(cfg.vp_wake_sim, cfg2.vp_wake_sim, 1e-4);
    try std.testing.expectEqual(cfg.cont_skip_msq, cfg2.cont_skip_msq);
    try std.testing.expectApproxEqAbs(cfg.kws_agc_max, cfg2.kws_agc_max, 1e-4);
    try std.testing.expectApproxEqAbs(cfg.kws_agc_target, cfg2.kws_agc_target, 1e-4);
    try std.testing.expectApproxEqAbs(cfg.ambient_floor_mult, cfg2.ambient_floor_mult, 1e-4);
}
