//! open-xiaoai 客户端独立线程运行时（Round 4：main.zig 最终集成层）。
//!
//! 线程边界（跨线程只走原子量与 SPSC 环，主循环 90ms 热路径无锁无堆）：
//!   - **主音频循环**（调用方 = main.zig）：
//!     `pushRecordPcm`（SPSC 写）· `readPlayPcm`（SPSC 读）· `requestConnect`/
//!     `requestDispose`（原子命令）· `applyConfig`（mu 保护配置快照）·
//!     `viewNow`（1s 展示快照）· `noteLocalPlaying`（播放状态上报）
//!   - **ox 线程**（本模块 `threadMain`，std.Thread.spawn）：
//!     `ox_conn.Conn` + `ox_rpc.Bridge`（9 命令 RPC 服务端角色）+
//!     `ReconnectDriver`（退避重连 + `-switch` 端点轮换）+
//!     watcher 三件套（kws.log 唤醒 / instruction.log 识别 /
//!     playing 变化边沿）+ `RecordUplink` 1280 样本分块上行
//!
//! 音频通道（语义均与 `.refs/open-xiaoai` Go 客户端对齐）：
//!   - record 上行环（64KB ≈ 2s @16k S16）：主循环持续推入；`!recording`
//!     时 ox 线程每轮排空——`startRecording` 之前的麦克风数据不上行
//!     （Go 客户端同款语义）；主循环只写完整样本对（环满截断不破坏
//!     16-bit 样本流对齐）
//!   - play 下行环（64KB ≈ 1.4s @24k S16）：tag=play 的 Stream PCM 直接入
//!     环，环满丢弃（audit §3.3「满了直接丢帧」），主循环消费到 AplayPlayer
//!
//! 命令语义：
//!   - `requestConnect`：唤醒词 A 命中（router `switch_open_xiaoai`）→
//!     真实拨号当前 activeUrl；断线后自动退避重连（1s→2s→…→backoff_cap_ms）
//!   - `requestDispose`：原生「小爱同学」让位 / `@结束` 退出词（router
//!     `close_session`）→ close(1000) 断开并清除重连意图（会话 dispose）
//!   - `applyConfig`：启动时与网页配置热重载时同步 servers/switch 参数
//!     （字符串深拷贝进本结构静态缓冲，不引用主循环 ini 缓冲）
//!
//! 媒体边沿（播放执行权全在主循环侧，ox 线程只发意图）：
//!   start_play → `play_rate`/`play_active` 置位（主循环启动 AplayPlayer 并
//!   对齐采样率）；stop_play → `media_stop_request` + 意图清除；stop_tts →
//!   `media_stop_request` 一轮一次（打断当前代，会话可继续）

const std = @import("std");
const config_mod = @import("../config.zig");
const audio = @import("../audio/ring_buffer.zig");
const ox = @import("open_xiaoai.zig");
const ox_conn = @import("ox_conn.zig");
const ox_rpc = @import("ox_rpc.zig");
const ox_media = @import("ox_media.zig");
const ox_watcher = @import("ox_watcher.zig");
const lx06 = @import("../system/lx06.zig");
const log = @import("../log.zig");

pub const MAX_URL: usize = 256;
pub const MAX_SWITCH_KW: usize = 128;
/// record 上行环：2^16 = 65536B ≈ 2.05s @16k S16（须为 2 的幂）
pub const RECORD_RING_BYTES: usize = 64 * 1024;
/// play 下行环：2^16 ≈ 1.37s @24k S16（环满丢弃 = audit §3.3 丢帧语义）
pub const PLAY_RING_BYTES: usize = 64 * 1024;
/// watcher 三件套轮询节律（kws.log / instruction.log / playing 边沿）
pub const WATCHER_POLL_MS: u64 = 200;

/// web/UI 展示快照（`mu` 保护；ox 线程写、任意线程读）。
pub const OxView = struct {
    connected: bool = false,
    recording: bool = false,
    playing: bool = false,
    url_buf: [MAX_URL]u8 = @splat(0),
    url_len: usize = 0,
    backoff_ms: u32 = 0,
    /// 成功连接计数（含首次；dispose 后停止增长即「不再自动重连」的判定）
    reconnects: u64 = 0,
    record_frames: u64 = 0,
    play_frames: u64 = 0,
    dropped_play_bytes: u64 = 0,
    last_event_buf: [48]u8 = @splat(0),
    last_event_len: usize = 0,

    pub fn url(self: *const OxView) []const u8 {
        return self.url_buf[0..self.url_len];
    }

    pub fn lastEvent(self: *const OxView) []const u8 {
        return self.last_event_buf[0..self.last_event_len];
    }
};

pub const OxRuntime = struct {
    io: std.Io,
    gpa: std.mem.Allocator,
    thread: ?std.Thread = null,
    stop_flag: std.atomic.Value(bool) = .init(false),
    /// run_shell 是否真起子进程（真机 true；无副作用测试置 false）
    exec_shell: bool = true,
    /// 重连退避上限（真机 30s；测试注入 ~50ms 加速）
    backoff_cap_ms: u32 = 30_000,
    /// watcher/playing 轮询节律（测试可调小）
    watcher_poll_ms: u64 = WATCHER_POLL_MS,
    /// 日志监听路径（真机默认 /tmp/mico_aivs_lab/instruction.log 与 /tmp/open-xiaoai/kws.log）
    instr_log_path: []const u8 = "/tmp/mico_aivs_lab/instruction.log",
    kws_log_path: []const u8 = "/tmp/open-xiaoai/kws.log",

    // ---- 命令（主循环 → ox 线程；原子标志）----
    connect_requested: std.atomic.Value(bool) = .init(false),
    dispose_requested: std.atomic.Value(bool) = .init(false),
    cfg_dirty: std.atomic.Value(bool) = .init(false),
    local_kws_pending: std.atomic.Value(bool) = .init(false),
    local_kws_mu: std.Io.Mutex = .init,
    local_kws_buf: [64]u8 = undefined,
    local_kws_len: usize = 0,
    local_kws_spk_buf: [32]u8 = undefined,
    local_kws_spk_len: usize = 0,
    local_kws_grp_buf: [16]u8 = undefined,
    local_kws_grp_len: usize = 0,
    local_kws_was_playing: bool = false,
    /// 本地唤醒后 2.5s 建连握手窗内保留最多 61,440B (~1.92s @16kHz) 预滚语音不排空（u32 兼容 arm32 原子操作）
    kws_preroll_hold_active: std.atomic.Value(bool) = .init(false),
    kws_preroll_hold_until_ms: std.atomic.Value(u32) = .init(0),
    /// 唤醒命中瞬间 record_ring 生产者游标：消费者据此精确裁掉唤醒词及其前序旧音频
    kws_prewake_tail: std.atomic.Value(usize) = .init(0),
    kws_trim_prewake: std.atomic.Value(bool) = .init(false),

    // ---- 配置快照（cfg_mu 保护；主循环写、ox 线程读后重建 driver）----
    cfg_mu: std.Io.Mutex = .init,
    url_bufs: [config_mod.MAX_SERVERS][MAX_URL]u8 = undefined,
    url_lens: [config_mod.MAX_SERVERS]usize = @splat(0),
    url_count: usize = 0,
    switch_mode: bool = false,
    switch_kw_buf: [MAX_SWITCH_KW]u8 = undefined,
    switch_kw_len: usize = 0,

    // ---- 音频通道（SPSC ring；主循环 = record 生产者 / play 消费者）----
    record_ring_backing: ?[]u8 = null,
    play_ring_backing: ?[]u8 = null,
    record_ring: audio.RingBuffer = undefined,
    play_ring: audio.RingBuffer = undefined,

    // ---- 媒体状态（ox 线程写、主循环读；播放执行权全在主循环侧）----
    play_rate: std.atomic.Value(u32) = .init(24000),
    /// 完整 AudioConfig 透传（评审 P1-7：主循环起 aplay 需全量参数，
    /// 采样率变化须重启对齐）。
    play_channels: std.atomic.Value(u16) = .init(1),
    play_bits: std.atomic.Value(u16) = .init(16),
    play_period: std.atomic.Value(u32) = .init(480),
    play_buffer: std.atomic.Value(u32) = .init(1920),
    play_active: std.atomic.Value(bool) = .init(false),
    /// stop_tts / stop_play 到达：主循环据此对 AplayPlayer 执行一次 interrupt
    media_stop_request: std.atomic.Value(bool) = .init(false),
    /// finish_dialog 到达：主循环关闭灯环并回到待命
    dialog_finish_request: std.atomic.Value(bool) = .init(false),
    /// 主循环上报的本地播放状态（aplay.playing；playing 边沿事件源）
    playing_local: std.atomic.Value(bool) = .init(false),
    /// 本地唤醒已立即执行 mphelper pause：ox 线程立刻上报 Paused，不等 200ms 轮询
    local_pause_pending: std.atomic.Value(bool) = .init(false),

    // ---- 展示快照（mu 保护；ox 线程写、任意线程读）----
    mu: std.Io.Mutex = .init,
    view: OxView = .{},

    // ------------------------------------------------------------------
    // 主循环侧 API
    // ------------------------------------------------------------------

    pub fn init(self: *OxRuntime, io: std.Io, gpa: std.mem.Allocator) !void {
        const rr = try gpa.alloc(u8, RECORD_RING_BYTES);
        errdefer gpa.free(rr);
        const pr = try gpa.alloc(u8, PLAY_RING_BYTES);
        self.* = .{
            .io = io,
            .gpa = gpa,
            .record_ring_backing = rr,
            .play_ring_backing = pr,
            .record_ring = audio.RingBuffer.init(rr) catch unreachable,
            .play_ring = audio.RingBuffer.init(pr) catch unreachable,
        };
    }

    /// 释放环后备缓冲（线程须先 shutdown）。
    pub fn deinitBacking(self: *OxRuntime) void {
        if (self.record_ring_backing) |b| self.gpa.free(b);
        if (self.play_ring_backing) |b| self.gpa.free(b);
        self.record_ring_backing = null;
        self.play_ring_backing = null;
    }

    /// 启动 ox 独立线程（std.Thread.spawn 模式；幂等）。
    pub fn start(self: *OxRuntime) !void {
        if (self.thread != null) return;
        self.stop_flag.store(false, .release);
        self.thread = try std.Thread.spawn(.{}, threadMain, .{self});
    }

    /// 停止线程并 join（阻塞至多 ~1 个泵周期 + 尾部清理）。
    pub fn shutdown(self: *OxRuntime) void {
        self.stop_flag.store(true, .release);
        if (self.thread) |t| {
            t.join();
            self.thread = null;
        }
    }

    /// 唤醒词 A / 切换词命中：真实拨号当前 activeUrl（断开后自动退避重连）。
    pub fn requestConnect(self: *OxRuntime) void {
        self.connect_requested.store(true, .release);
    }

    /// 本地唤醒命中后已同步发起 mphelper pause：立即上报 Paused（不等 200ms mute_stat 轮询）。
    pub fn notifyLocalPlaybackPaused(self: *OxRuntime) void {
        self.local_pause_pending.store(true, .release);
    }

    /// 原生让位 / 退出词：close(1000) 断开并停止重连意图（会话 dispose）。
    pub fn requestDispose(self: *OxRuntime) void {
        self.dispose_requested.store(true, .release);
    }

    /// 本地 KWS 命中（如「小智小智」）：挂起一条 kws Event（可选附带声纹 speaker_id/group），
    /// 并打开 2s 预滚语音保留窗口防建连期间连说丢字。
    pub fn notifyLocalKws(self: *OxRuntime, io: std.Io, phrase: []const u8) void {
        self.notifyLocalKwsWithSpeaker(io, phrase, "", "");
    }

    pub fn notifyLocalKwsWithSpeaker(
        self: *OxRuntime,
        io: std.Io,
        phrase: []const u8,
        speaker_id: []const u8,
        speaker_group: []const u8,
    ) void {
        self.notifyLocalKwsEx(io, phrase, speaker_id, speaker_group, false);
    }

    pub fn notifyLocalKwsEx(
        self: *OxRuntime,
        io: std.Io,
        phrase: []const u8,
        speaker_id: []const u8,
        speaker_group: []const u8,
        was_playing: bool,
    ) void {
        self.local_kws_mu.lockUncancelable(io);
        const n = @min(phrase.len, self.local_kws_buf.len);
        @memcpy(self.local_kws_buf[0..n], phrase[0..n]);
        self.local_kws_len = n;
        const sn = @min(speaker_id.len, self.local_kws_spk_buf.len);
        @memcpy(self.local_kws_spk_buf[0..sn], speaker_id[0..sn]);
        self.local_kws_spk_len = sn;
        const gn = @min(speaker_group.len, self.local_kws_grp_buf.len);
        @memcpy(self.local_kws_grp_buf[0..gn], speaker_group[0..gn]);
        self.local_kws_grp_len = gn;
        self.local_kws_was_playing = was_playing;
        self.local_kws_mu.unlock(io);
        // 外放打断唤醒（was_playing=true）不回退预滚，避免把唤醒前 140ms 伴奏塞进上行流；
        // 安静态（was_playing=false）维持 4480B (140ms) 零停顿连说保护。
        const head = self.record_ring.head.load(.acquire);
        const tail = self.record_ring.tail.load(.monotonic);
        const avail = tail -% head;
        const back: usize = if (was_playing) 0 else (@min(avail, 4480) & ~@as(usize, 1));
        self.kws_prewake_tail.store(tail -% back, .release);
        self.kws_trim_prewake.store(true, .release);
        self.kws_preroll_hold_until_ms.store(@truncate(nowMs(io) +% 2500), .release);
        self.kws_preroll_hold_active.store(true, .release);
        self.local_kws_pending.store(true, .release);
    }

    fn flushLocalKws(self: *OxRuntime, io: std.Io, conn: *ox_conn.Conn) void {
        if (!conn.connected()) return;
        if (!self.local_kws_pending.swap(false, .acq_rel)) return;
        var buf: [64]u8 = undefined;
        var spk_buf: [32]u8 = undefined;
        var grp_buf: [16]u8 = undefined;
        self.local_kws_mu.lockUncancelable(io);
        const n = self.local_kws_len;
        @memcpy(buf[0..n], self.local_kws_buf[0..n]);
        const sn = self.local_kws_spk_len;
        @memcpy(spk_buf[0..sn], self.local_kws_spk_buf[0..sn]);
        const gn = self.local_kws_grp_len;
        @memcpy(grp_buf[0..gn], self.local_kws_grp_buf[0..gn]);
        const was_playing = self.local_kws_was_playing;
        self.local_kws_mu.unlock(io);
        sendKwsEvent(conn, buf[0..n], spk_buf[0..sn], grp_buf[0..gn], was_playing) catch {
            // 发送失败（刚断线）：重新挂起供下次重连补发
            self.local_kws_pending.store(true, .release);
        };
    }

    /// 主循环：把 16k 单声道 S16 喂上行环（未录音时由 ox 线程排空）。
    /// 只写完整样本对：环满截断不破坏 16-bit 样本流对齐。
    pub fn pushRecordPcm(self: *OxRuntime, samples: []const i16) void {
        const bytes = std.mem.sliceAsBytes(samples);
        const even_len = bytes.len / 2 * 2;
        _ = self.record_ring.write(bytes[0..even_len]);
    }

    /// 主循环：读出一段 play 下行 PCM（写往 AplayPlayer）。
    pub fn readPlayPcm(self: *OxRuntime, dst: []u8) usize {
        return self.play_ring.read(dst);
    }

    /// 主循环：play 环是否已有数据（播放启动判定用）。
    pub fn playHasData(self: *const OxRuntime) bool {
        return self.play_ring.readable() > 0;
    }

    /// 主循环：上报本地播放状态（playing 变化边沿事件的源）。
    pub fn noteLocalPlaying(self: *OxRuntime, playing: bool) void {
        self.playing_local.store(playing, .release);
    }

    /// 主循环：同步配置快照（启动时与网页热重载时；深拷贝，ini 缓冲可自由回收）。
    pub fn applyConfig(self: *OxRuntime, io: std.Io, cfg: *const config_mod.Config) void {
        self.cfg_mu.lockUncancelable(io);
        defer self.cfg_mu.unlock(io);
        const srvs = cfg.servers();
        self.url_count = @min(srvs.len, config_mod.MAX_SERVERS);
        for (srvs[0..self.url_count], 0..) |s, i| {
            const n = @min(s.len, MAX_URL);
            @memcpy(self.url_bufs[i][0..n], s[0..n]);
            self.url_lens[i] = n;
        }
        self.switch_mode = cfg.switch_mode;
        const sk = @min(cfg.switch_keywords.len, MAX_SWITCH_KW);
        @memcpy(self.switch_kw_buf[0..sk], cfg.switch_keywords[0..sk]);
        self.switch_kw_len = sk;
        self.cfg_dirty.store(true, .release);
    }

    /// 任意线程：取展示快照（mu 内深拷贝到 out）。
    pub fn viewNow(self: *OxRuntime, io: std.Io, out: *OxView) void {
        self.mu.lockUncancelable(io);
        out.* = self.view;
        self.mu.unlock(io);
    }

    // ------------------------------------------------------------------
    // ox 线程主体
    // ------------------------------------------------------------------

    fn threadMain(self: *OxRuntime) void {
        // Conn（rx/frag 各 64KB 缓冲）与 Bridge 堆分配，防线程栈超限
        const conn = self.gpa.create(ox_conn.Conn) catch return;
        defer self.gpa.destroy(conn);
        var seed_bytes: [8]u8 = undefined;
        self.io.random(&seed_bytes);
        conn.* = ox_conn.Conn.init(self.io, self.gpa, std.mem.readInt(u64, &seed_bytes, .little));
        conn.exec_shell = self.exec_shell;
        defer conn.deinit();

        const bridge = self.gpa.create(ox_rpc.Bridge) catch return;
        defer self.gpa.destroy(bridge);
        bridge.* = ox_rpc.Bridge.init(self.io, self.gpa);
        defer bridge.deinit();
        bridge.exec_shell = self.exec_shell;
        bridge.attach(conn);

        // watcher 三件套（kws.log 唤醒 / instruction.log 最终识别 / playing 边沿）
        const kws_mon = self.gpa.create(ox_watcher.KwsLogMonitor) catch return;
        defer self.gpa.destroy(kws_mon);
        kws_mon.* = ox_watcher.KwsLogMonitor.init(self.kws_log_path);

        const instr_mon = self.gpa.create(ox_watcher.InstructionMonitor) catch return;
        defer self.gpa.destroy(instr_mon);
        instr_mon.initInPlace(self.instr_log_path, self.gpa);

        const playing_mon = self.gpa.create(ox_media.PlayingMonitor) catch return;
        defer self.gpa.destroy(playing_mon);
        playing_mon.* = .{};

        self.loopInner(conn, bridge, kws_mon, instr_mon, playing_mon);
    }

    /// ox 线程主循环：命令应用 → 拨号/重连 → 泵 → Bridge → 媒体边沿 →
    /// record 上行 → watcher 三件套。
    fn loopInner(
        self: *OxRuntime,
        conn: *ox_conn.Conn,
        bridge: *ox_rpc.Bridge,
        kws_mon: *ox_watcher.KwsLogMonitor,
        instr_mon: *ox_watcher.InstructionMonitor,
        playing_mon: *ox_media.PlayingMonitor,
    ) void {
        const io = self.io;

        // driver/url 快照（栈上，与 driver 同帧存活；cfg_dirty 时重建）
        var urls_buf: [config_mod.MAX_SERVERS][MAX_URL]u8 = undefined;
        var url_slices: [config_mod.MAX_SERVERS][]const u8 = @splat("");
        var url_n: usize = 0;
        var sw_mode: bool = false;
        var driver_kw_buf: [MAX_SWITCH_KW]u8 = undefined;
        var driver_kw_len: usize = 0;
        self.snapshotConfig(io, &urls_buf, &url_slices, &url_n, &sw_mode, &driver_kw_buf, &driver_kw_len);
        var driver = ox_conn.ReconnectDriver.init(
            url_slices[0..url_n],
            sw_mode,
            driver_kw_buf[0..driver_kw_len],
        );

        // 连接意图：requestConnect 置位后保持自动退避重连；dispose 清除
        var auto_reconnect = false;
        var recording_prev = false;
        var playing_prev = false;
        // 已处理的 stop_tts / finish_dialog 单调计数（评审 P1-6：bool 只能触发一次）
        var stop_tts_handled: u64 = 0;
        var finish_dialog_handled: u64 = 0;
        var last_watcher_ms: u64 = 0;
        var last_mute_poll_ms: u64 = 0;
        var mute_poll_backoff_ms: u64 = self.watcher_poll_ms;
        var uplink = ox_media.RecordUplink{};

        // ---- 热重载前把 cancel_flag 绑定到 dispose_requested，使 connect / 退避睡眠都能被原生让位即时打断 ----
        conn.cancel_flag = &self.dispose_requested;

        while (!self.stop_flag.load(.acquire)) {
            const t_now = nowMs(io);

            // ---- A) 配置热重载应用（driver 重建；进行中连接不打断）----
            if (self.cfg_dirty.swap(false, .acq_rel)) {
                self.snapshotConfig(io, &urls_buf, &url_slices, &url_n, &sw_mode, &driver_kw_buf, &driver_kw_len);
                driver = ox_conn.ReconnectDriver.init(
                    url_slices[0..url_n],
                    sw_mode,
                    driver_kw_buf[0..driver_kw_len],
                );
            }

            // ---- B) dispose 命令：断开 + 停止重连意图（会话 dispose）----
            if (self.dispose_requested.swap(false, .acq_rel)) {
                if (conn.connected()) {
                    conn.close(1000);
                    log.print("[ox] dispose：会话结束断开\n", .{});
                }
                auto_reconnect = false;
                resetSessionState(self, bridge, &uplink);
                recording_prev = false;
                playing_prev = false;
                self.setViewConnected(io, false);
            }

            // ---- C) 连接命令：唤醒词 A 命中 → 拨号意图置位 ----
            if (self.connect_requested.swap(false, .acq_rel)) {
                auto_reconnect = true;
            }

            // ---- D) 未连接：拨号（退避重连）或空转等待 ----
            if (!conn.connected()) {
                // 断连期持续排空原生小爱历史日志与 record_ring，杜绝待命期旧静音塞满 64KiB 环造成新语音被丢弃
                if (t_now -| last_watcher_ms >= self.watcher_poll_ms) {
                    last_watcher_ms = t_now;
                    drainLogMonitors(io, kws_mon, instr_mon);
                }
                self.drainIdleRecordRing(t_now);
                if (!auto_reconnect or url_n == 0) {
                    sleepBreakable(self, 20);
                    continue;
                }
                const url = driver.activeUrl();
                conn.connect(url) catch {
                    const delay = @min(driver.markDisconnected(), self.backoff_cap_ms);
                    self.setBackoff(io, delay);
                    log.print("[ox] 连接失败 {s}：退避 {d}ms\n", .{ url, delay });
                    sleepBreakable(self, delay);
                    continue;
                };
                driver.markConnected();
                // 建连瞬间再次排空日志并执行唤醒前音频精确裁剪
                drainLogMonitors(io, kws_mon, instr_mon);
                self.applyPrewakeTrim();
                self.bump(io, .reconnect, 1);
                self.setViewConnected(io, true);
                self.setViewUrl(io, url);
                log.print("[ox] 已连接 {s}（101/Accept 校验通过）\n", .{url});
                // 断线重连后的旧会话残余意图对齐（防误判边沿）
                recording_prev = bridge.recording;
                playing_prev = bridge.playing;
                self.flushLocalKws(io, conn);
            }

            // ---- E) 连接活跃：录音态 10ms 快轮询消除 100ms 上行阶梯抖动；空闲 100ms ----
            const pump_ms: i64 = if (bridge.recording) 10 else 100;
            const ev = conn.pump(pump_ms) catch {
                // 协议错误：按断线处理（被顶替容忍，audit:63）；走退避睡眠
                // 防 0ms 紧循环（评审 P1-6），并清会话残余
                conn.close(1000);
                const delay = @min(driver.markDisconnected(), self.backoff_cap_ms);
                resetSessionState(self, bridge, &uplink);
                recording_prev = false;
                playing_prev = false;
                self.setViewConnected(io, false);
                self.setBackoff(io, delay);
                log.print("[ox] 泵协议错误：退避 {d}ms\n", .{delay});
                sleepBreakable(self, delay);
                continue;
            };
            if (ev) |e| {
                switch (e) {
                    .stream => |s| {
                        if (std.mem.eql(u8, s.tag, "play")) {
                            const n = self.play_ring.write(s.bytes);
                            if (n < s.bytes.len) self.bump(io, .play_drop, s.bytes.len - n);
                            self.bump(io, .play_frame, 1);
                        }
                        // 其余 tag（record 回显等）静默忽略
                    },
                    .closed => {
                        const delay = @min(driver.markDisconnected(), self.backoff_cap_ms);
                        resetSessionState(self, bridge, &uplink);
                        recording_prev = false;
                        playing_prev = false;
                        self.setViewConnected(io, false);
                        log.print("[ox] 连接关闭 code={d} clean={}：退避 {d}ms\n", .{
                            e.closed.code, e.closed.clean, delay,
                        });
                        self.setBackoff(io, delay);
                        sleepBreakable(self, delay);
                        continue;
                    },
                    .handled_request => |hr| self.setLastEvent(io, hr.command),
                    .response => |r| self.setLastEvent(
                        io,
                        if (r.matched) "response" else "response:unmatched",
                    ),
                    .event => |evn| self.setLastEvent(io, evn.name),
                }
            }

            // ---- F) Bridge 异步 shell 完成事件回发 + 本地 KWS 事件转发 ----
            bridge.pump(conn);
            self.flushLocalKws(io, conn);

            // ---- G) 媒体边沿检测（bridge 在本线程；播放执行权在主循环）----
            if (bridge.playing != playing_prev) {
                if (bridge.playing) {
                    var ac = ox.AudioConfig{ .sample_rate = 24000 };
                    if (bridge.last_action) |a| switch (a) {
                        .start_play => |c| ac = c,
                        else => {},
                    };
                    // 完整 AudioConfig 透传（评审 P1-7：主循环按全量参数起
                    // aplay，采样率变化据此重启）
                    self.play_rate.store(ac.sample_rate, .release);
                    self.play_channels.store(ac.channels, .release);
                    self.play_bits.store(ac.bits_per_sample, .release);
                    self.play_period.store(ac.period_size, .release);
                    self.play_buffer.store(ac.buffer_size, .release);
                    self.play_active.store(true, .release);
                    log.print("[ox] start_play：rate={d} ch={d} bits={d}\n", .{
                        ac.sample_rate, ac.channels, ac.bits_per_sample,
                    });
                } else {
                    self.media_stop_request.store(true, .release);
                    self.play_active.store(false, .release);
                    log.print("[ox] stop_play：停播打断\n", .{});
                }
                playing_prev = bridge.playing;
            }
            // stop_tts 单调计数比对（评审 P1-6：连发不吞）
            if (bridge.stop_tts_count > stop_tts_handled) {
                stop_tts_handled = bridge.stop_tts_count;
                self.media_stop_request.store(true, .release);
                log.print("[ox] stop_tts：打断本地播放\n", .{});
            }
            if (bridge.finish_dialog_count > finish_dialog_handled) {
                finish_dialog_handled = bridge.finish_dialog_count;
                self.dialog_finish_request.store(true, .release);
                log.print("[ox] finish_dialog：关闭灯环回待命\n", .{});
            }

            // ---- H) record 上行消费（recording 时；1280 样本分块）----
            self.applyPrewakeTrim();
            if (bridge.recording) {
                var chunk_buf: [4096]u8 = undefined;
                var emitted: usize = 0;
                while (true) {
                    const n = self.record_ring.read(&chunk_buf);
                    if (n == 0) break;
                    emitted += feedUplink(&uplink, conn, chunk_buf[0..n]);
                }
                if (emitted > 0) self.bump(io, .record_frame, emitted);
                if (!recording_prev) self.setViewRecording(io, true);
                recording_prev = true;
            } else {
                if (recording_prev) {
                    // stop_recording 边沿：尾帧冲刷（audit §3.2）
                    const flushed = flushUplink(&uplink, conn);
                    if (flushed > 0) self.bump(io, .record_frame, flushed);
                    self.setViewRecording(io, false);
                }
                self.drainIdleRecordRing(t_now);
                recording_prev = false;
            }

            // ---- I) watcher 三件套（watcher_poll_ms 节律）----
            if (t_now -| last_watcher_ms >= self.watcher_poll_ms) {
                last_watcher_ms = t_now;
                // kws.log 唤醒命中 → 转发 kws 事件（audit §4.1；
                // switch 匹配不在 kws 路径——Go 端 main.go:98 直发）
                while (kws_mon.poll(io)) |kw| {
                    log.print("[ox] kws.log 唤醒：{s}\n", .{kw});
                    if (conn.connected()) sendKwsEvent(conn, kw, "", "", false) catch break;
                }
                // instruction.log 最终识别 → switch 词命中即轮换端点重连
                // （不转发，audit §4.2 / Go 端 main.go:92-104）；否则转发 NewLine。
                // 切换词匹配在**解析后的识别文本**（payload.results[0].text）
                // 上进行（评审 P1-7：整行原始 JSON 里其他字段含切换词字样
                // 会误触发切换）
                while (instr_mon.poll(io)) |line| {
                    var text_buf: [1024]u8 = undefined;
                    const text = ox_watcher.extractInstructionText(
                        line,
                        self.gpa,
                        &text_buf,
                    ) orelse line;
                    if (self.localSwitchMatch(io, text) and driver.maybeSwitch(text)) {
                        log.print("[ox] 切换词命中：轮换服务端并重连\n", .{});
                        auto_reconnect = true;
                        if (conn.connected()) conn.close(1000);
                        resetSessionState(self, bridge, &uplink);
                        recording_prev = false;
                        playing_prev = false;
                        self.setViewConnected(io, false);
                        break;
                    }
                    if (conn.connected()) sendNewLineEvent(conn, line) catch break;
                }
                // playing 变化边沿（主循环上报的本地播放状态 → playing 事件，
                // audit §4.3「每 200ms 跑 mphelper mute_stat，只在变化时上报」）；
                // 持续走 Bridge 异步探测，不阻塞 ox 线程；宿主机无 mphelper
                // （exit_code=127）时退避 30s 避免空转 fork（Echo P2-2）
                // playing 变化边沿：playing_mon 仅跟踪系统 mediaplayer 的 mute_stat 与唤醒暂停，
                // 不再将 AI 本地 aplay（playing_local）伪装为系统 Playing/Idle，避免冲毁 MusicPlayer 暂停队列。
                var probe_buf: [64]u8 = undefined;
                var obs_in: ?[]const u8 = null;
                if (self.local_pause_pending.swap(false, .acq_rel)) {
                    bridge.system_pause_pending = false;
                    last_mute_poll_ms = t_now;
                    if (playing_mon.state() == .Playing) obs_in = "2";
                } else if (self.exec_shell and conn.connected()) {
                    if (bridge.takeMuteStatResult(&probe_buf)) |mr| {
                        mute_poll_backoff_ms = if (mr.exit_code == 127) 30_000 else self.watcher_poll_ms;
                        obs_in = mr.stdout;
                    }
                    const hw = lx06.probeAlsaPlaybackHw(io);
                    const cur_st = playing_mon.state() orelse .Idle;
                    const urgent = bridge.system_pause_pending;
                    if (!urgent and hw == .closed and cur_st == .Idle) {
                        // 硬件声卡明确 closed 且状态 Idle：完全跳过 fork mphelper
                        obs_in = "";
                    } else {
                        const interval: u64 = if (cur_st == .Idle and hw != .running) 1500 else mute_poll_backoff_ms;
                        if (urgent or t_now -| last_mute_poll_ms >= interval) {
                            if (bridge.requestMuteStatProbe(urgent)) {
                                last_mute_poll_ms = t_now;
                                if (urgent) bridge.system_pause_pending = false;
                            }
                        }
                    }
                } else {
                    obs_in = "";
                }
                if (obs_in) |in_str| if (playing_mon.observe(in_str)) |st| {
                    self.setViewPlaying(io, st != .Idle);
                    if (conn.connected()) {
                        var id_buf: [36]u8 = undefined;
                        var seed_bytes: [8]u8 = undefined;
                        io.random(&seed_bytes);
                        const id = ox.formatUuidV4(
                            std.mem.readInt(u64, &seed_bytes, .little),
                            &id_buf,
                        );
                        var ev_buf: [128]u8 = undefined;
                        if (ox.encodeEventPlaying(id, st, &ev_buf)) |playing_ev| {
                            conn.sendText(playing_ev) catch {};
                        } else |_| {}
                    }
                };
            }
        }
    }

    /// cfg_mu 内快照配置到调用方提供的缓冲（切片指向 urls_buf/driver_kw_buf，
    /// 与 driver 同一栈帧存活）。
    fn snapshotConfig(
        self: *OxRuntime,
        io: std.Io,
        urls_buf: *[config_mod.MAX_SERVERS][MAX_URL]u8,
        url_slices: *[config_mod.MAX_SERVERS][]const u8,
        out_n: *usize,
        out_sw_mode: *bool,
        out_kw_buf: *[MAX_SWITCH_KW]u8,
        out_kw_len: *usize,
    ) void {
        self.cfg_mu.lockUncancelable(io);
        defer self.cfg_mu.unlock(io);
        out_n.* = self.url_count;
        for (0..self.url_count) |i| {
            const len = self.url_lens[i];
            @memcpy(urls_buf[i][0..len], self.url_bufs[i][0..len]);
            url_slices[i] = urls_buf[i][0..len];
        }
        out_sw_mode.* = self.switch_mode;
        out_kw_len.* = self.switch_kw_len;
        @memcpy(out_kw_buf[0..self.switch_kw_len], self.switch_kw_buf[0..self.switch_kw_len]);
    }

    /// 本地切换词匹配（「小智模式/对话模式」；命中 = 上层应轮换端点且
    /// **不**转发该识别行——audit §4.2 与 Go 端 `main.go:92-104` 对齐）。
    fn localSwitchMatch(self: *OxRuntime, io: std.Io, text: []const u8) bool {
        self.cfg_mu.lockUncancelable(io);
        defer self.cfg_mu.unlock(io);
        if (!self.switch_mode or self.url_count <= 1) return false;
        const kws = self.switch_kw_buf[0..self.switch_kw_len];
        // 码点感知切分（tokenizeAny 会把 '，' EF BC 8C 当字节集合，
        // 切坏含 BC/8C/EF 字节的汉字关键词——e2e P2-4）
        var it = ox.splitKeywords(kws);
        while (it.next()) |kw| {
            const k = std.mem.trim(u8, kw, " \t");
            if (k.len > 0 and std.mem.indexOf(u8, text, k) != null) return true;
        }
        return false;
    }

    // -- 展示快照更新（mu 保护）--

    fn setViewConnected(self: *OxRuntime, io: std.Io, connected: bool) void {
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        self.view.connected = connected;
        if (!connected) {
            self.view.recording = false;
            self.view.playing = false;
        }
    }

    fn setViewRecording(self: *OxRuntime, io: std.Io, recording: bool) void {
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        self.view.recording = recording;
    }

    fn setViewPlaying(self: *OxRuntime, io: std.Io, playing: bool) void {
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        self.view.playing = playing;
    }

    fn setViewUrl(self: *OxRuntime, io: std.Io, url: []const u8) void {
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        const n = @min(url.len, self.view.url_buf.len);
        @memcpy(self.view.url_buf[0..n], url[0..n]);
        self.view.url_len = n;
    }

    fn setBackoff(self: *OxRuntime, io: std.Io, ms: u32) void {
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        self.view.backoff_ms = ms;
    }

    fn setLastEvent(self: *OxRuntime, io: std.Io, name: []const u8) void {
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        const n = @min(name.len, self.view.last_event_buf.len);
        @memcpy(self.view.last_event_buf[0..n], name[0..n]);
        self.view.last_event_len = n;
    }

    const Counter = enum { record_frame, play_frame, reconnect, play_drop };

    fn bump(self: *OxRuntime, io: std.Io, which: Counter, n: u64) void {
        self.mu.lockUncancelable(io);
        defer self.mu.unlock(io);
        switch (which) {
            .record_frame => self.view.record_frames += n,
            .play_frame => self.view.play_frames += n,
            .reconnect => self.view.reconnects += n,
            .play_drop => self.view.dropped_play_bytes += n,
        }
    }

    /// 消费者线程：若唤醒命中标记了 kws_prewake_tail，精确丢弃唤醒词及更早的 stale 字节，
    /// 100% 无损保留唤醒后紧跟写入的连说 PCM 字节。
    fn applyPrewakeTrim(self: *OxRuntime) void {
        if (!self.kws_trim_prewake.swap(false, .acq_rel)) return;
        const prewake_tail = self.kws_prewake_tail.load(.acquire);
        const head = self.record_ring.head.load(.monotonic);
        const tail = self.record_ring.tail.load(.acquire);
        const avail = tail -% head;
        const stale = prewake_tail -% head;
        if (stale == 0 or stale > self.record_ring.buf.len or stale > avail) return;
        var drop_buf: [2048]u8 = undefined;
        var rem: usize = stale;
        while (rem > 0) {
            const n = self.record_ring.read(drop_buf[0..@min(rem, drop_buf.len)]);
            if (n == 0) break;
            rem -= n;
        }
    }

    /// 消费者线程：在未连接或未录音期间持续排空 record_ring；唤醒预滚保留窗内最多保留 61,440B (~1.92s @16kHz)。
    fn drainIdleRecordRing(self: *OxRuntime, t_now: u64) void {
        self.applyPrewakeTrim();
        const hold_until = self.kws_preroll_hold_until_ms.load(.acquire);
        const hold_active = self.kws_preroll_hold_active.load(.acquire) and
            @as(i32, @bitCast(hold_until -% @as(u32, @truncate(t_now)))) > 0;
        if (!hold_active) self.kws_preroll_hold_active.store(false, .release);
        const keep_bytes: usize = if (hold_active) 61_440 else 0;
        var drop_buf: [2048]u8 = undefined;
        while (self.record_ring.readable() > keep_bytes) {
            const over = self.record_ring.readable() - keep_bytes;
            const n = self.record_ring.read(drop_buf[0..@min(over, drop_buf.len)]);
            if (n == 0) break;
        }
    }
};

// ------------------------------------------------------------------
// 纯辅助函数
// ------------------------------------------------------------------

fn nowMs(io: std.Io) u64 {
    const ts = std.Io.Clock.awake.now(io);
    const ms = ts.toMilliseconds();
    return if (ms < 0) 0 else @intCast(ms);
}

/// 可打断的退避睡眠（20ms 粒度检查 stop_flag 与 dispose_requested）。
fn sleepBreakable(rt: *OxRuntime, total_ms: u32) void {
    var remaining: u32 = total_ms;
    while (remaining > 0 and !rt.stop_flag.load(.acquire) and !rt.dispose_requested.load(.acquire)) {
        const chunk: u32 = @min(20, remaining);
        std.Io.sleep(rt.io, .fromMilliseconds(chunk), .awake) catch {};
        remaining -= chunk;
    }
}

/// 断开/-switch/dispose 时的会话残余清理（评审 P1-6）：
///   - Bridge 媒体意图（recording/playing/last_action）清零——不清则重连
///     后残留的 playing 会伪造 start_play 边沿
///   - 在途 run_shell 杀进程组（8 槽全部释放路径，槽位由后续 pump 收尾）
///   - 上行累积（acc_len）清零——旧会话尾帧不混入新连接
///   - play_active 清零；原在播则请求主循环本地打断（media_stop_request）
///
/// play 下行环**不在此排空**：它的消费者是主循环（SPSC 单消费者约定，
/// ox 线程读会与 readPlayPcm 竞争 head），且主循环每 tick 无条件排空该环
/// （play_active=false 后 writePcmS16 因代际失效自然丢弃），旧数据在一个
/// 主循环周期内自然消亡。
fn drainLogMonitors(io: std.Io, kws_mon: *ox_watcher.KwsLogMonitor, instr_mon: *ox_watcher.InstructionMonitor) void {
    while (kws_mon.poll(io)) |_| {}
    while (instr_mon.poll(io)) |_| {}
}

fn resetSessionState(
    rt: *OxRuntime,
    bridge: *ox_rpc.Bridge,
    uplink: *ox_media.RecordUplink,
) void {
    bridge.recording = false;
    bridge.playing = false;
    bridge.last_action = null;
    bridge.runner.killAll();
    uplink.acc_len = 0;
    if (rt.play_active.swap(false, .acq_rel)) {
        rt.media_stop_request.store(true, .release);
    }
}

/// RecordUplink 分块上行 emit（满 2560B 自动成帧发送）。
fn uplinkEmitFrame(conn: *ox_conn.Conn, io: std.Io, frame: *const [ox_media.RECORD_CHUNK_BYTES]u8) void {
    var id_buf: [36]u8 = undefined;
    var seed_bytes: [8]u8 = undefined;
    io.random(&seed_bytes);
    const sid = ox.formatUuidV4(std.mem.readInt(u64, &seed_bytes, .little), &id_buf);
    conn.sendStreamPcm(sid, "record", frame) catch {
        // 发送失败 = 连接断开；丢帧，断开由泵路径统一处理
    };
}

/// 把环里读出的一段 S16 字节流喂进 RecordUplink（1280 样本自动成帧上行）。
/// 返回本段成帧数。`chunk.len` 恒为偶数（主循环 pushRecordPcm 只写完整样本对，
/// ox 线程按 4096B 偶数段读出），样本流永不错位。字节按 little-endian
/// 显式解包（环是 u8 对齐，直接切片转 i16 会有对齐问题）。
fn feedUplink(uplink: *ox_media.RecordUplink, conn: *ox_conn.Conn, chunk: []const u8) usize {
    const Ctx = struct {
        conn: *ox_conn.Conn,
        io: std.Io,
        fn emit(c: @This(), frame: *const [ox_media.RECORD_CHUNK_BYTES]u8) void {
            uplinkEmitFrame(c.conn, c.io, frame);
        }
    };
    const ctx = Ctx{ .conn = conn, .io = conn.io };
    var tmp: [2048]i16 = undefined;
    var pos: usize = 0;
    var emitted: usize = 0;
    while (pos < chunk.len) {
        // 显式 usize：tmp.len 为 comptime_int(2048)，Zig 0.17 会将 @min 推导为 u12(0..4095)，
        // chunk.len==4096 时 take=2048，take*2=4096 直接溢出 u12（Debug panic / Release 回绕死循环）
        const take: usize = @min(tmp.len, (chunk.len - pos) / 2);
        if (take == 0) break; // 残余 < 2B（理论不可达：环内恒偶数）
        for (0..take) |i| {
            tmp[i] = std.mem.readInt(i16, chunk[pos + i * 2 ..][0..2], .little);
        }
        pos += take * 2;
        emitted += uplink.pushSamples(tmp[0..take], ctx, Ctx.emit);
    }
    return emitted;
}

/// stop_recording 尾帧冲刷（audit §3.2），返回冲出帧数（0/1）。
fn flushUplink(uplink: *ox_media.RecordUplink, conn: *ox_conn.Conn) usize {
    const Ctx = struct {
        conn: *ox_conn.Conn,
        io: std.Io,
        fn emit(c: @This(), frame: []const u8) void {
            var id_buf: [36]u8 = undefined;
            var seed_bytes: [8]u8 = undefined;
            c.io.random(&seed_bytes);
            const sid = ox.formatUuidV4(std.mem.readInt(u64, &seed_bytes, .little), &id_buf);
            c.conn.sendStreamPcm(sid, "record", frame) catch {};
        }
    };
    const ctx = Ctx{ .conn = conn, .io = conn.io };
    return uplink.flush(ctx, Ctx.emit);
}

/// 发送 kws 唤醒事件（兼容附加端侧声纹 speaker_id 与 speaker_group）。
fn sendKwsEvent(conn: *ox_conn.Conn, keyword: []const u8, speaker_id: []const u8, speaker_group: []const u8, was_playing: bool) !void {
    var id_buf: [36]u8 = undefined;
    var seed_bytes: [8]u8 = undefined;
    conn.io.random(&seed_bytes);
    const id = ox.formatUuidV4(std.mem.readInt(u64, &seed_bytes, .little), &id_buf);
    // keyword/speaker 走统一转义（P1-9）：1024B 兜住转义扩张
    var ev_buf: [1024]u8 = undefined;
    const ev = try ox.encodeEventKwsEx(id, keyword, speaker_id, speaker_group, was_playing, &ev_buf);
    try conn.sendText(ev);
}

/// 发送 instruction 最终识别事件（`{"Event":{...,"event":"instruction",
/// "data":{"NewLine":"<整行原文>"}}}`，audit §4.2；与 Go 端
/// `SendEvent("instruction", event)` 对齐——event 名 = "instruction"）。
fn sendNewLineEvent(conn: *ox_conn.Conn, line: []const u8) !void {
    var data_buf: [4096]u8 = undefined;
    const data = try ox_watcher.newLineDataJson(line, &data_buf);
    var id_buf: [36]u8 = undefined;
    var seed_bytes: [8]u8 = undefined;
    conn.io.random(&seed_bytes);
    const id = ox.formatUuidV4(std.mem.readInt(u64, &seed_bytes, .little), &id_buf);
    // newLineDataJson 输出最长 ~4096 + 信封开销；4352B（评审 P1-7 扩容，
    // 4200 在长行 + 转义扩张下会 NoSpaceLeft 丢事件）
    var ev_buf: [4352]u8 = undefined;
    const ev = try ox_conn.encodeEventJson(id, "instruction", data, &ev_buf);
    try conn.sendText(ev);
}

// ------------------------------------------------------------------
// 单元测试（host native；loopback MockServer 全链路）
// ------------------------------------------------------------------

const std_testing = std.testing;

/// 自旋等待（20ms 步进）至超时预算：`cond` 为带 `fn check(@This()) bool`
/// 的匿名结构体实例。成功返回 void，超时返回错误。
fn spinWait(io: std.Io, budget_ms: u64, cond: anytype) !void {
    const max_spins = @max(1, budget_ms / 20);
    var spins: usize = 0;
    while (spins < max_spins) : (spins += 1) {
        if (cond.check()) return;
        std.Io.sleep(io, .fromMilliseconds(20), .awake) catch {};
    }
    return error.SpinWaitTimeout;
}

test "OxRuntime loopback：连接→get_version 由 Bridge 自动回复→play 帧入环→record 分块上行→dispose 断开" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    // initial_delay_ms = 静默期：给测试线程在 connected 置位后喂 record PCM
    // 留出时间窗（mock 流程 ping→rpc→play→close 本身毫秒级走完）
    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        // id 用 req-1：MockServer 的 Response 校验（expectServerFrame 后硬编码
        // 要求含 "req-1"）——Bridge 的 encodeResponseOk 回显请求 id，对齐后
        // m.got_response 才会置位且不触发 failNow
        .rpc_json = "{\"Request\":{\"id\":\"req-1\",\"command\":\"start_recording\"}}",
        .response_marker = "\"code\":0",
        .initial_delay_ms = 800,
        // 全链路时序：play 帧发出后先等客户端首条 record 上行帧再 close——
        // 否则 mock 在同一个 tick 里走完 start_recording→play→close，
        // recording 刚置位连接就断，record 环永远没机会在活连接上成帧上行
        .wait_record_then_close = true,
    };
    const mth = try std.Thread.spawn(.{}, ox_conn.MockServer.run, .{&m});
    const port = try ox_conn.waitForMockPort(&m, io);

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();
    rt.exec_shell = false; // 无副作用测试
    rt.backoff_cap_ms = 50; // 重连退避加速
    rt.watcher_poll_ms = 50;

    var cfg = config_mod.Config{};
    var url_buf1: [64]u8 = undefined;
    const mock_url = try std.fmt.bufPrint(&url_buf1, "ws://127.0.0.1:{d}", .{port});
    cfg.open_xiaoai_servers_buf[0] = mock_url;
    cfg.open_xiaoai_server_count = 1;
    rt.applyConfig(io, &cfg);
    // 深拷贝语义验证：覆盖 cfg 的栈缓冲后快照不受影响
    @memset(&url_buf1, 'z');

    try rt.start();
    rt.requestConnect();

    // 等 connected（拨号 + 握手；静默期 800ms 之内）
    try spinWait(io, 5_000, struct {
        rt: *OxRuntime,
        io: std.Io,
        fn check(s: @This()) bool {
            var v: OxView = .{};
            s.rt.viewNow(s.io, &v);
            return v.connected;
        }
    }{ .rt = &rt, .io = io });

    // 模拟主循环推流（每 20ms 推 1280 样本 = 64k/s，4x 实时加速）持续喂上行环：
    // `!recording` 时环被 ox 线程排空（start 前语音不上行，Go 客户端同款
    // 语义）——必须持续推流，recording=true（mock 静默期后发
    // start_recording）后成帧上行；play 帧（mock 在 rpc Response 后发
    // 0x01 0x02 0x03 0x04）同时等待。
    // record 断言 ≥ 1：mock 收到第一个 record 帧即断开（readServerFrame
    // 单帧返回后线程退出），recording 窗口有限——一帧上行即已证明全链路
    // （start_recording 命令 → Bridge.recording → 环消费 → 1280 样本分块
    // → sendStreamPcm → mock 收到）。
    var pcm_chunk: [1280]i16 = undefined;
    @memset(&pcm_chunk, 0x11);
    var record_ok = false;
    var play_n: usize = 0;
    var play_out: [16]u8 = undefined;
    var spins: usize = 0;
    while (spins < 500) : (spins += 1) { // 10s 预算 @20ms
        rt.pushRecordPcm(&pcm_chunk);
        var v: OxView = .{};
        rt.viewNow(io, &v);
        record_ok = record_ok or v.record_frames >= 1;
        if (play_n == 0) play_n = rt.readPlayPcm(&play_out);
        if (record_ok and play_n > 0) break;
        std.Io.sleep(io, .fromMilliseconds(20), .awake) catch {};
    }
    try std_testing.expect(record_ok);
    try std_testing.expectEqual(@as(usize, 5), play_n);
    try std_testing.expectEqualSlices(u8, &[_]u8{ 0x00, 0x01, 0x02, 0x03 }, play_out[0..4]);

    // dispose：断开 + 重连意图清除
    rt.requestDispose();
    try spinWait(io, 5_000, struct {
        rt: *OxRuntime,
        io: std.Io,
        fn check(s: @This()) bool {
            var v: OxView = .{};
            s.rt.viewNow(s.io, &v);
            return !v.connected;
        }
    }{ .rt = &rt, .io = io });

    rt.shutdown();
    mth.join();
    try std_testing.expect(m.fail == null);
    try std_testing.expect(m.got_pong);
    try std_testing.expect(m.got_response);
}

test "OxRuntime idle：未请求连接时线程空转且 shutdown 干净退出" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();
    rt.watcher_poll_ms = 30;

    try rt.start();
    // 无命令空转若干毫秒（排空/轮询路径走一轮以上）
    std.Io.sleep(io, .fromMilliseconds(150), .awake) catch {};
    rt.shutdown();

    var v: OxView = .{};
    rt.viewNow(io, &v);
    try std_testing.expect(!v.connected);
}

test "OxRuntime init OOM：失败路径零泄漏（P0-2 回归）" {
    // init 内部两笔分配（record/play 环后备）任一 OOM 时：已分配的部分由
    // init 的 errdefer 释放，调用方仅需放弃对象——testing.allocator 的
    // 泄漏检测在测试进程退出时兜底校验。
    var fail_alloc = std_testing.FailingAllocator.init(std_testing.allocator, .{ .fail_index = 0 });
    var rt0: OxRuntime = undefined;
    try std_testing.expectError(error.OutOfMemory, rt0.init(std_testing.io, fail_alloc.allocator()));

    var fail_alloc1 = std_testing.FailingAllocator.init(std_testing.allocator, .{ .fail_index = 1 });
    var rt1: OxRuntime = undefined;
    try std_testing.expectError(error.OutOfMemory, rt1.init(std_testing.io, fail_alloc1.allocator()));
}

test "resetSessionState：清媒体意图/杀在途 run_shell/排空 play 环（P1-6 回归）" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();

    var bridge = ox_rpc.Bridge.init(io, gpa);
    defer bridge.deinit();
    bridge.exec_shell = true;
    _ = try bridge.runner.submit("inflight-1", "sleep 30", null);
    bridge.recording = true;
    bridge.playing = true;
    bridge.last_action = .stop_play;

    var uplink = ox_media.RecordUplink{};
    uplink.acc_len = 1234;
    _ = rt.play_ring.write(&[_]u8{ 0x01, 0x02, 0x03, 0x04 });
    rt.play_active.store(true, .release);

    resetSessionState(&rt, &bridge, &uplink);

    try std_testing.expect(!bridge.recording);
    try std_testing.expect(!bridge.playing);
    try std_testing.expect(bridge.last_action == null);
    try std_testing.expectEqual(@as(usize, 0), uplink.acc_len);
    // play 环不在此排空（SPSC 消费者是主循环，每 tick 自行排空）；
    // 断言意图侧已清：play_active=false + 本地打断请求已置位
    try std_testing.expect(!rt.play_active.load(.acquire));
    try std_testing.expect(rt.media_stop_request.load(.acquire));
    var killed_seen = false;
    for (&bridge.runner.tasks) |*t| {
        if (t.active and t.killed) killed_seen = true;
    }
    try std_testing.expect(killed_seen); // 在途 run_shell 已杀组
}

test "start_play 透传完整 AudioConfig 到播放原子量（P1-7 回归）" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        .rpc_json = "{\"Request\":{\"id\":\"req-1\",\"command\":\"start_play\",\"payload\":{\"sample_rate\":22050,\"channels\":2,\"bits_per_sample\":16,\"period_size\":441,\"buffer_size\":1764}}}",
        .response_marker = "\"code\":0",
        .initial_delay_ms = 300,
        // 等 record 帧（不会来）的 8s 窗口内保持连接，给测试观察留时间
        .wait_record_then_close = true,
    };
    const mth = try std.Thread.spawn(.{}, ox_conn.MockServer.run, .{&m});
    const port = try ox_conn.waitForMockPort(&m, io);

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();
    rt.exec_shell = false;
    rt.backoff_cap_ms = 50;
    rt.watcher_poll_ms = 50;

    var cfg = config_mod.Config{};
    var url_buf1: [64]u8 = undefined;
    const mock_url = try std.fmt.bufPrint(&url_buf1, "ws://127.0.0.1:{d}", .{port});
    cfg.open_xiaoai_servers_buf[0] = mock_url;
    cfg.open_xiaoai_server_count = 1;
    rt.applyConfig(io, &cfg);

    try rt.start();
    rt.requestConnect();

    try spinWait(io, 5_000, struct {
        rt: *OxRuntime,
        fn check(s: @This()) bool {
            return s.rt.play_rate.load(.acquire) == 22050 and
                s.rt.play_channels.load(.acquire) == 2;
        }
    }{ .rt = &rt });

    try std_testing.expectEqual(@as(u32, 22050), rt.play_rate.load(.acquire));
    try std_testing.expectEqual(@as(u16, 2), rt.play_channels.load(.acquire));
    try std_testing.expectEqual(@as(u16, 16), rt.play_bits.load(.acquire));
    try std_testing.expectEqual(@as(u32, 441), rt.play_period.load(.acquire));
    try std_testing.expectEqual(@as(u32, 1764), rt.play_buffer.load(.acquire));
    try std_testing.expect(rt.play_active.load(.acquire));

    rt.shutdown();
    mth.join();
    try std_testing.expect(m.fail == null);
    try std_testing.expect(m.got_response);
}

test "playHasData：play 环空→false，写入→true，读空→false" {
    // 二阶段只读检查 #3 回归：playHasData 曾缺 return（bool 表达式做语句，
    // 恒返回未定义值），此处锁死「环有无数据」的真值语义。
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();

    try std_testing.expect(!rt.playHasData());
    _ = rt.play_ring.write(&[_]u8{ 0x01, 0x02, 0x03, 0x04 });
    try std_testing.expect(rt.playHasData());
    var out: [8]u8 = undefined;
    try std_testing.expectEqual(@as(usize, 4), rt.readPlayPcm(&out));
    try std_testing.expect(!rt.playHasData());
}

test "OxRuntime dispose 后不再自动重连（连接意图清除）" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        .initial_delay_ms = 800, // 给测试线程留 connected 观察窗
    };
    const mth = try std.Thread.spawn(.{}, ox_conn.MockServer.run, .{&m});
    const port = try ox_conn.waitForMockPort(&m, io);

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();
    rt.exec_shell = false;
    rt.backoff_cap_ms = 50;
    rt.watcher_poll_ms = 50;

    var cfg = config_mod.Config{};
    var url_buf1: [64]u8 = undefined;
    const mock_url = try std.fmt.bufPrint(&url_buf1, "ws://127.0.0.1:{d}", .{port});
    cfg.open_xiaoai_servers_buf[0] = mock_url;
    cfg.open_xiaoai_server_count = 1;
    rt.applyConfig(io, &cfg);

    try rt.start();
    rt.requestConnect();
    try spinWait(io, 5_000, struct {
        rt: *OxRuntime,
        io: std.Io,
        fn check(s: @This()) bool {
            var v: OxView = .{};
            s.rt.viewNow(s.io, &v);
            return v.connected;
        }
    }{ .rt = &rt, .io = io });

    // 连接后立刻 dispose：断开 + auto_reconnect 清除
    rt.requestDispose();
    try spinWait(io, 5_000, struct {
        rt: *OxRuntime,
        io: std.Io,
        fn check(s: @This()) bool {
            var v: OxView = .{};
            s.rt.viewNow(s.io, &v);
            return !v.connected;
        }
    }{ .rt = &rt, .io = io });
    var v1: OxView = .{};
    rt.viewNow(io, &v1);
    const reconnects_after_dispose = v1.reconnects;

    // dispose 后静置：意图已清 → 不再自动重连（reconnects 不增长）
    std.Io.sleep(io, .fromMilliseconds(500), .awake) catch {};
    var v2: OxView = .{};
    rt.viewNow(io, &v2);
    try std_testing.expect(!v2.connected);
    try std_testing.expectEqual(reconnects_after_dispose, v2.reconnects);

    rt.shutdown();
    mth.join();
    // mock 静默期被客户端 close 断开：ping 写失败属预期（不算 fail）
    try std_testing.expect(m.fail == null);
}

test "feedUplink 满 4096B 分块不触发 u12 溢出（回归）" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var conn = ox_conn.Conn.init(io, gpa, 0xF00D);
    defer conn.deinit();
    var uplink = ox_media.RecordUplink{};

    var chunk: [4096]u8 = @splat(0);
    // 4096B -> 2048 样本；首轮成 1 帧(2560B) 余 1536B；次轮再 4096B 共 5632B -> 成 2 帧(5120B) 余 512B
    try std_testing.expectEqual(@as(usize, 1), feedUplink(&uplink, &conn, &chunk));
    try std_testing.expectEqual(@as(usize, 1536), uplink.acc_len);
    try std_testing.expectEqual(@as(usize, 2), feedUplink(&uplink, &conn, &chunk));
    try std_testing.expectEqual(@as(usize, 512), uplink.acc_len);
}

test "notifyLocalKws 建连后立即向服务端发送 kws 事件" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var m = ox_conn.MockServer{
        .io = io,
        .gpa = gpa,
        .wait_kws_only = true,
        .kws_expected = "小智小智",
        .close_after = true,
    };
    const mth = try std.Thread.spawn(.{}, ox_conn.MockServer.run, .{&m});
    const port = try ox_conn.waitForMockPort(&m, io);

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();
    rt.exec_shell = false;
    rt.backoff_cap_ms = 50;
    rt.watcher_poll_ms = 50;

    var cfg = config_mod.Config{};
    var url_buf: [64]u8 = undefined;
    const mock_url = try std.fmt.bufPrint(&url_buf, "ws://127.0.0.1:{d}", .{port});
    cfg.open_xiaoai_servers_buf[0] = mock_url;
    cfg.open_xiaoai_server_count = 1;
    rt.applyConfig(io, &cfg);

    rt.notifyLocalKws(io, "小智小智");
    try rt.start();
    rt.requestConnect();
    mth.join();
    rt.shutdown();

    try std_testing.expect(m.fail == null);
    try std_testing.expect(m.got_kws_event);
}

test "drainLogMonitors 断连期排空历史 instruction.log 不回放且保留后续新行" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;
    const instr_path = "/tmp/ox_rt_drain_instr_test.log";
    const kws_path = "/tmp/ox_rt_drain_kws_test.log";
    defer std.Io.Dir.cwd().deleteFile(io, instr_path) catch {};
    defer std.Io.Dir.cwd().deleteFile(io, kws_path) catch {};

    const stale_line = "{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"几点了\"}]}}\n";
    const fresh_line = "{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"讲个笑话\"}]}}\n";

    {
        var f = try std.Io.Dir.cwd().createFile(io, instr_path, .{ .truncate = true });
        defer f.close(io);
        try f.writeStreamingAll(io, stale_line);
    }
    var kws_mon = ox_watcher.KwsLogMonitor.init(kws_path);
    const instr_mon = try gpa.create(ox_watcher.InstructionMonitor);
    defer gpa.destroy(instr_mon);
    instr_mon.initInPlace(instr_path, gpa);

    // 模拟断连期与建连瞬间排空：历史「几点了」必须全部丢弃
    drainLogMonitors(io, &kws_mon, instr_mon);
    try std_testing.expect(instr_mon.poll(io) == null);

    // 建连后新写入的「讲个笑话」应正常投递
    {
        var f = try std.Io.Dir.cwd().openFile(io, instr_path, .{ .mode = .write_only });
        defer f.close(io);
        try f.writePositionalAll(io, fresh_line, stale_line.len);
    }
    const next_line = instr_mon.poll(io) orelse return error.ExpectedFreshInstruction;
    try std_testing.expect(std.mem.indexOf(u8, next_line, "讲个笑话") != null);
}

test "OxRuntime 未连接待命期持续排空 record_ring 不写满死锁" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();
    rt.exec_shell = false;
    rt.watcher_poll_ms = 50;

    // 塞满整个 64KiB 环模拟旧静音积压
    var stale_pcm: [1024]i16 = @splat(111);
    while (rt.record_ring.writable() >= 2048) {
        rt.pushRecordPcm(&stale_pcm);
    }
    try std_testing.expectEqual(@as(usize, 0), rt.record_ring.writable());

    // 启动未连接线程，验证环被自动排空至 0，且后续新写入 PCM 不会被丢弃
    try rt.start();
    try spinWait(io, 1_000, struct {
        rt: *OxRuntime,
        fn check(s: @This()) bool {
            return s.rt.record_ring.readable() == 0;
        }
    }{ .rt = &rt });
    rt.shutdown();

    var fresh_pcm: [128]i16 = @splat(777);
    rt.pushRecordPcm(&fresh_pcm);
    try std_testing.expectEqual(@as(usize, fresh_pcm.len * 2), rt.record_ring.readable());
    var out_bytes: [256]u8 = undefined;
    try std_testing.expectEqual(@as(usize, out_bytes.len), rt.record_ring.read(&out_bytes));
    try std_testing.expectEqual(@as(i16, 777), std.mem.readInt(i16, out_bytes[0..2], .little));
}

test "notifyLocalKwsWithSpeaker + applyPrewakeTrim 保留尾部 4480B 辅音并 100% 保留连说字节" {
    const io = std_testing.io;
    const gpa = std_testing.allocator;

    var rt: OxRuntime = undefined;
    try rt.init(io, gpa);
    defer rt.deinitBacking();

    // 1) 写入唤醒词前序旧音频（4000 样本 = 8000B，含唤醒词尾音）
    var prewake: [4000]i16 = undefined;
    for (&prewake, 0..) |*s, i| s.* = @intCast(@as(i32, @intCast(i % 1000)) - 2000);
    rt.pushRecordPcm(&prewake);

    // 2) 唤醒命中瞬间标记 kws_prewake_tail（自 tail 回退 4480B = 2240 样本）并开启 2.5s 预滚保留窗
    rt.notifyLocalKwsWithSpeaker(io, "小智小智", "dad", "adult_male");

    // 3) 紧跟写入唤醒后的连说指令音频（第 1 毫秒起）
    var postwake: [3200]i16 = undefined;
    for (&postwake, 0..) |*s, i| s.* = @intCast(1000 + (i % 500));
    rt.pushRecordPcm(&postwake);

    // 4) 消费者在保留窗内执行 drainIdleRecordRing（内部调用 applyPrewakeTrim）
    rt.drainIdleRecordRing(nowMs(io));
    const keep_pre_bytes: usize = 4480;
    const want_total: usize = keep_pre_bytes + postwake.len * 2;
    try std_testing.expectEqual(want_total, rt.record_ring.readable());

    // 逐字节验证：前 3520B 旧音频被裁掉，尾部 4480B 辅音保护区 + 完整连说 6400B 原样保留
    var out_buf: [10880]u8 = undefined;
    const read_n = rt.record_ring.read(&out_buf);
    try std_testing.expectEqual(want_total, read_n);
    const pre_bytes = std.mem.sliceAsBytes(&prewake);
    try std_testing.expectEqualSlices(u8, pre_bytes[pre_bytes.len - keep_pre_bytes ..], out_buf[0..keep_pre_bytes]);
    try std_testing.expectEqualSlices(u8, std.mem.sliceAsBytes(&postwake), out_buf[keep_pre_bytes..read_n]);
    try std_testing.expectEqual(@as(usize, 0), rt.record_ring.readable());

    // 5) 保留窗内超过 61,440B 时仅截最旧超出部分，最多保留 61,440B
    var fill_chunk: [4096]i16 = @splat(42);
    for (0..8) |_| rt.pushRecordPcm(&fill_chunk); // 65,536B 塞满
    rt.drainIdleRecordRing(nowMs(io));
    try std_testing.expectEqual(@as(usize, 61_440), rt.record_ring.readable());

    // 6) 外放打断唤醒（was_playing=true）：不回退 4480B，精确裁掉唤醒前全部伴奏，仅保留唤醒后新音频
    _ = rt.record_ring.read(&out_buf);
    while (rt.record_ring.readable() > 0) _ = rt.record_ring.read(&out_buf);
    rt.pushRecordPcm(&prewake);
    rt.notifyLocalKwsEx(io, "小智小智", "dad", "adult_male", true);
    rt.pushRecordPcm(&postwake);
    rt.drainIdleRecordRing(nowMs(io));
    try std_testing.expectEqual(postwake.len * 2, rt.record_ring.readable());
    const n2 = rt.record_ring.read(&out_buf);
    try std_testing.expectEqualSlices(u8, std.mem.sliceAsBytes(&postwake), out_buf[0..n2]);
}
