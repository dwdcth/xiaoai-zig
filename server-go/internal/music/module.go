package music

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Status summarizes the runtime state of the music module for admin/observability endpoints.
type Status struct {
	Enabled      bool     `json:"enabled"`
	Playing      bool     `json:"playing"`
	Paused       bool     `json:"paused"`
	Restored     bool     `json:"restored,omitempty"`
	PositionMs   int64    `json:"position_ms,omitempty"`
	CurrentSong  string   `json:"current_song,omitempty"`
	QueueLen     int      `json:"queue_len"`
	IndexedCount int      `json:"indexed_count"`
	Mode         string   `json:"mode,omitempty"`
	BaseURL      string   `json:"base_url,omitempty"`
	Dirs         []string `json:"dirs,omitempty"`
}

// Module 音乐模块主入口
type Module struct {
	config       *MusicConfig
	indexer      *Indexer
	fileSrv      *FileServer
	lifeMu       sync.RWMutex
	player       *Player
	queueStore   QueueStore
	ownQueueDB   bool
	deviceMu     sync.RWMutex
	device       Device
	lx           lxResolver
	ctx          context.Context
	cancel       context.CancelFunc
	httpWg       sync.WaitGroup
	refreshWg    sync.WaitGroup
	refreshingMu sync.Mutex
	refreshing   bool

	// instruction worker：所有语音指令的副作用（Speak/PlayURL/AbortXiaoAI）都
	// 串行化到这条单 goroutine 队列，避免连续指令在 Speak 期间互相覆盖队列状态。
	// pendingJob 只保留最新一条；后到指令会丢弃尚未执行的旧指令，符合用户"最后一句话生效"
	// 的直觉。
	jobMu         sync.Mutex
	pendingJob    func()
	jobWake       chan struct{}
	jobWg         sync.WaitGroup
	onCmdDoneMu   sync.RWMutex
	onCommandDone func()

	defaultStoryMu     sync.RWMutex
	defaultStorySeries string
	lastStorySeries    string

	searchMu    sync.Mutex
	searchState songSearchState

	// history 播放历史持久化（只针对故事/有声书）：记录"最近播放到哪个系列第几集"，
	// 支撑"继续播放故事"跨会话/跨重启恢复。参见 history.go。
	history *PlayHistoryStore

	// musicHistory 普通音乐的播放断点（"继续播放"用），favorites 收藏列表。
	musicHistory *MusicHistoryStore
	favorites    *FavoritesStore
}

type lxResolver interface {
	Resolve(ctx context.Context, keyword string) (*LXTrack, error)
	Download(ctx context.Context, track *LXTrack, targetPath string) error
}

// New 创建音乐模块
func New(cfg *MusicConfig) *Module {
	if cfg == nil {
		return nil
	}
	cfg.ApplyDefaults()
	var lx lxResolver
	if cfg.LX.Enabled {
		if cfg.LX.Embedded {
			log.Printf("⚠️ [music] embedded lx-go 未随 server-go 打包，请改用 lx.base_url HTTP 模式")
		} else if cfg.LX.BaseURL != "" {
			lx = NewLXClient(&cfg.LX)
		}
	}
	return &Module{
		config:  cfg,
		indexer: NewIndexer(cfg),
		fileSrv: NewFileServer(&cfg.HTTP),
		player:  nil, // 在 Start 时初始化，依赖 fileSrv 和 indexer
		lx:      lx,
		jobWake: make(chan struct{}, 1),
		history: NewPlayHistoryStore(cfg.History.File),

		musicHistory: NewMusicHistoryStore(cfg.History.MusicFile),
		favorites:    NewFavoritesStore(cfg.History.FavoritesFile),
	}
}

// SetOnCommandDone registers a callback invoked after each queued voice command finishes executing.
func (m *Module) SetOnCommandDone(fn func()) {
	if m == nil {
		return
	}
	m.onCmdDoneMu.Lock()
	m.onCommandDone = fn
	m.onCmdDoneMu.Unlock()
}

func (m *Module) notifyCommandDone() {
	m.onCmdDoneMu.RLock()
	fn := m.onCommandDone
	m.onCmdDoneMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (m *Module) getPlayer() *Player {
	if m == nil {
		return nil
	}
	m.lifeMu.RLock()
	p := m.player
	m.lifeMu.RUnlock()
	return p
}

func (m *Module) getQueueStore() QueueStore {
	if m == nil {
		return nil
	}
	m.lifeMu.RLock()
	qs := m.queueStore
	m.lifeMu.RUnlock()
	return qs
}

func (m *Module) setLifecycle(ctx context.Context, cancel context.CancelFunc) {
	m.lifeMu.Lock()
	m.ctx = ctx
	m.cancel = cancel
	m.lifeMu.Unlock()
}

func (m *Module) takeCancel() context.CancelFunc {
	m.lifeMu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.ctx = nil
	m.lifeMu.Unlock()
	return cancel
}

// Start 启动：加载索引、启动 HTTP 服务、定时刷新
func (m *Module) Start(ctx context.Context) error {
	if err := m.config.Validate(); err != nil {
		return err
	}
	if !m.config.Enabled {
		log.Printf("🎵 [music] 模块未启用 (enabled=false)，跳过启动")
		return nil
	}
	if len(m.config.Dirs) == 0 {
		log.Printf("⚠️ [music] 已启用但 dirs 未配置")
		return nil
	}
	log.Printf("🎵 [music] 启动中: dirs=%v exts=%v max_results=%d refresh=%.1fs",
		m.config.Dirs, m.config.Extensions, m.config.Search.MaxResults, m.config.Search.RefreshIntervalSec)
	m.warnUnscannedStoryDirs()

	// base_url：配置覆盖或自动检测
	if m.config.HTTP.BaseURL != "" {
		log.Printf("📡 [music] 使用配置 base_url: %s", m.config.HTTP.BaseURL)
		m.fileSrv.SetBaseURL(strings.TrimSuffix(m.config.HTTP.BaseURL, "/"))
	}

	watchdogEnabled := m.config.Player.WatchdogEnabled == nil || *m.config.Player.WatchdogEnabled
	preemptMarginSec := 0
	if m.config.Player.PreemptMarginSec != nil {
		preemptMarginSec = *m.config.Player.PreemptMarginSec
	}
	announceEpisode := m.config.Player.AnnounceEpisodeBeforePlay == nil || *m.config.Player.AnnounceEpisodeBeforePlay
	qs := m.getQueueStore()
	if qs == nil && m.config.History.StateDB != "" {
		opened, err := OpenSQLiteQueueStore(m.config.History.StateDB)
		if err != nil {
			log.Printf("⚠️ [music] 打开队列持久化 SQLite 失败 (%s): %v", m.config.History.StateDB, err)
		} else {
			m.lifeMu.Lock()
			m.queueStore = opened
			m.ownQueueDB = true
			m.lifeMu.Unlock()
			qs = opened
		}
	}

	m.deviceMu.RLock()
	dev := m.device
	m.deviceMu.RUnlock()
	player := NewPlayer(
		m.fileSrv,
		m.indexer,
		WithDevice(dev),
		WithQueueStore(qs),
		WithWatchdog(watchdogEnabled),
		WithPreemptMargin(preemptMarginSec),
		WithEpisodeAnnouncement(announceEpisode),
		WithOnEpisodeChange(func(item SongItem) {
			m.history.Update(item.SeriesName, item.Episode, item.Path)
		}),
		WithOnSongChange(func(item SongItem) {
			if item.Episode > 0 {
				return
			}
			m.recordMusicProgress()
		}),
	)
	m.lifeMu.Lock()
	m.player = player
	m.lifeMu.Unlock()

	// 先尝试加载磁盘缓存，让 Start 立刻就能用到已有曲库。
	// 增量 Refresh 移到后台异步执行（10k+ FLAC 元数据可能需要几秒），
	// 这段时间 Start 已经返回，HTTP 服务和事件处理都能正常工作。
	if err := m.indexer.Load(); err != nil {
		log.Printf("⚠️ [music] 加载曲库索引失败: %v", err)
	}
	if err := m.history.Load(); err != nil {
		log.Printf("⚠️ [music] 加载播放历史失败: %v", err)
	}
	if err := m.musicHistory.Load(); err != nil {
		log.Printf("⚠️ [music] 加载音乐断点失败: %v", err)
	}
	if err := m.favorites.Load(); err != nil {
		log.Printf("⚠️ [music] 加载收藏失败: %v", err)
	}
	if qs != nil {
		if rec, ok, err := qs.LoadPlaybackState(ctx); err != nil {
			log.Printf("⚠️ [music] 加载持久化队列失败: %v", err)
		} else if ok {
			hydrated := m.hydratePlaybackState(rec)
			player.RestoreState(hydrated)
		}
	}

	// 启动 HTTP 文件服务
	modCtx, cancel := context.WithCancel(ctx)
	m.setLifecycle(modCtx, cancel)
	m.httpWg.Add(1)
	go func() {
		defer m.httpWg.Done()
		if err := m.fileSrv.Start(); err != nil && modCtx.Err() == nil {
			log.Printf("❌ [music] HTTP 服务异常: %v", err)
		}
	}()

	// 指令串行化 worker
	m.jobWg.Add(1)
	go m.jobLoop(modCtx)

	// 主动续播机制：抢在设备原生第三方内容源续播机制之前拿到控制权（见 PlayerConfig 注释）
	m.refreshWg.Add(1)
	go func() {
		defer m.refreshWg.Done()
		player.WatchdogLoop(modCtx)
	}()

	// 设备状态轮询：电平触发驱动切歌，见 device_poll.go
	if pollSec := *m.config.Player.StatusPollSec; pollSec > 0 {
		m.refreshWg.Add(1)
		go func() {
			defer m.refreshWg.Done()
			player.DeviceStatusLoop(modCtx, time.Duration(pollSec)*time.Second)
		}()
	}

	// 播放期间周期性 AbortXiaoAI：防止小爱云端在后台重新连接后把"之前暂停的故事/新闻"
	// resume 到 mediaplayer，抢占我们本地队列。只在 abort_xiaoai_on_play 开启且间隔>0 时启动。
	abortOnPlay := m.config.Commands.AbortXiaoAIOnPlay != nil && *m.config.Commands.AbortXiaoAIOnPlay
	heartbeatSec := 0
	if m.config.Commands.AbortHeartbeatIntervalSec != nil {
		heartbeatSec = *m.config.Commands.AbortHeartbeatIntervalSec
	}
	if abortOnPlay && heartbeatSec > 0 {
		m.refreshWg.Add(1)
		go func() {
			defer m.refreshWg.Done()
			player.AbortXiaoAIHeartbeatLoop(modCtx, time.Duration(heartbeatSec)*time.Second)
		}()
	}

	// 诊断快照：排查"自动切到别的内容"问题的根因用，见 PlayerConfig.DiagnosticIntervalSec 注释
	diagnosticSec := 0
	if m.config.Player.DiagnosticIntervalSec != nil {
		diagnosticSec = *m.config.Player.DiagnosticIntervalSec
	}
	if diagnosticSec > 0 {
		m.refreshWg.Add(1)
		go func() {
			defer m.refreshWg.Done()
			player.DiagnosticContextLoop(modCtx, time.Duration(diagnosticSec)*time.Second)
		}()
	}

	// 后台首轮 Refresh：不阻塞 Start
	m.refreshWg.Add(1)
	go m.initialRefresh()

	// 目录 mtime 增量监听（只 stat 目录不读文件头，万级曲库零负担）
	if m.config.Search.DirWatchIntervalSec != nil && *m.config.Search.DirWatchIntervalSec > 0 {
		watchDur := time.Duration(*m.config.Search.DirWatchIntervalSec * float64(time.Second))
		if watchDur <= 0 {
			watchDur = 5 * time.Second
		}
		m.refreshWg.Add(1)
		log.Printf("👁️ [music] 目录增量监听已启用: 间隔 %v", watchDur)
		go m.watchDirsLoop(modCtx, watchDur)
	}

	// 播放进度周期性落盘（仅播放中生效）
	if qs != nil {
		m.refreshWg.Add(1)
		go m.saveProgressLoop(modCtx, 5*time.Second)
	}

	// 定时刷新
	if m.config.Search.RefreshIntervalSec > 0 {
		m.refreshWg.Add(1)
		log.Printf("🔧 [music] 定时刷新已启用: 间隔 %.1fs", m.config.Search.RefreshIntervalSec)
		go m.refreshLoop(modCtx)
	}

	log.Printf("✅ [music] 模块已启动: HTTP %s, 曲库缓存 %d 首 (首轮 Refresh 后台进行中)",
		m.fileSrv.BaseURL(), len(m.indexer.Songs()))
	return nil
}

// warnUnscannedStoryDirs 检查每个 stories[].dir 是否落在 music.dirs 扫描范围内。
// 常见误配置：只把 stories[].dir 配成故事目录，却忘了把这个目录（或其上级目录）
// 加进 music.dirs——indexer 只扫描 dirs 里的路径，stories[].dir 只是拿来做"目录限定过滤"，
// 不会额外触发扫描。结果就是 SearchEpisode 用目录限定后总是 0 命中，日志上不容易看出原因，
// 这里在启动时提前打个明显的警告。
func (m *Module) warnUnscannedStoryDirs() {
	if len(m.config.Stories) == 0 {
		return
	}
	absDirs := make([]string, 0, len(m.config.Dirs))
	for _, d := range m.config.Dirs {
		abs, err := filepath.Abs(d)
		if err != nil {
			continue
		}
		absDirs = append(absDirs, strings.TrimSuffix(abs, string(filepath.Separator)))
	}
	for _, st := range m.config.Stories {
		if st.Dir == "" {
			continue
		}
		absStoryDir, err := filepath.Abs(st.Dir)
		if err != nil {
			continue
		}
		absStoryDir = strings.TrimSuffix(absStoryDir, string(filepath.Separator))
		covered := false
		for _, d := range absDirs {
			if absStoryDir == d || strings.HasPrefix(absStoryDir, d+string(filepath.Separator)) {
				covered = true
				break
			}
		}
		if !covered {
			log.Printf("⚠️ [music] stories[%q].dir=%s 不在 music.dirs=%v 扫描范围内！"+
				"曲库不会索引这个目录下的文件，SearchEpisode 会一直 0 命中。"+
				"请把这个目录（或它的上级目录）加进 music.dirs。",
				st.Name, st.Dir, m.config.Dirs)
		}
	}
}

// initialRefresh 启动后第一次同步磁盘的曲库 Refresh，跑在后台 goroutine。
func (m *Module) initialRefresh() {
	defer m.refreshWg.Done()
	start := time.Now()
	if err := m.indexer.Refresh(); err != nil {
		log.Printf("⚠️ [music] 首轮刷新曲库失败: %v", err)
		return
	}
	if err := m.indexer.Save(); err != nil {
		log.Printf("⚠️ [music] 保存曲库索引失败: %v", err)
	}
	log.Printf("✅ [music] 首轮 Refresh 完成: %d 首, 耗时 %v",
		len(m.indexer.Songs()), time.Since(start).Round(time.Millisecond))
}

// SetBaseURLForConnection 按当前连接设置 base_url，用于返回客户端可访问的音乐 URL
// host 为客户端连接时使用的 host（来自 r.Host），如 "192.168.1.100" 或 "my-server"
// 支持局域网与 Tailscale 等场景：客户端用哪个地址连上来，就用同一 host 拼音乐 URL
func (m *Module) SetBaseURLForConnection(host string) {
	if !m.config.Enabled || host == "" {
		return
	}
	port := m.config.HTTP.Port
	if port <= 0 {
		port = 18080
	}
	baseURL := fmt.Sprintf("http://%s:%d", host, port)
	old := m.fileSrv.BaseURL()
	m.fileSrv.SetBaseURL(baseURL)
	if old != baseURL {
		log.Printf("📡 [music] 连接感知 base_url 更新: %s → %s (client host=%s)", old, baseURL, host)
	}
}

// ResetPlayback saves playback state and clears the active in-memory queue without stopping the HTTP server or deleting SQLite persistence.
// Useful when a speaker disconnects and may reconnect later.
func (m *Module) ResetPlayback() {
	if m == nil || !m.config.Enabled {
		return
	}
	p := m.getPlayer()
	if p == nil {
		return
	}
	m.recordMusicProgressFor(p)
	p.SaveState()
	p.ClearQueueInMemory()
}

// Stop 停止服务
func (m *Module) Stop() error {
	if m == nil || !m.config.Enabled {
		return nil
	}
	log.Printf("🎵 [music] 停止中...")
	if cancel := m.takeCancel(); cancel != nil {
		cancel()
	}
	// Wait for jobLoop BEFORE refreshWg because handleRefresh (running on jobLoop) calls refreshWg.Add(1).
	m.jobWg.Wait()
	m.refreshWg.Wait()
	if m.fileSrv != nil {
		// 给 HTTP server 留一点时间排空在途请求，避免 mediaplayer 半截读断流。
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := m.fileSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("⚠️ [music] HTTP shutdown 失败: %v", err)
		}
		cancel()
	}
	m.httpWg.Wait()

	m.lifeMu.Lock()
	p := m.player
	m.player = nil
	qs := m.queueStore
	own := m.ownQueueDB
	m.queueStore = nil
	m.ownQueueDB = false
	m.lifeMu.Unlock()

	if p != nil {
		m.recordMusicProgressFor(p)
		p.SaveState()
		p.ClearQueueInMemory()
		// Drain background persistSnapshot / onSongChange / onEpisodeChange goroutines and block future DB writes before closing SQLite.
		p.ClosePersistence()
	}
	if own && qs != nil {
		if err := qs.Close(); err != nil {
			log.Printf("⚠️ [music] 关闭队列持久化 DB 失败: %v", err)
		}
	}
	if closer, ok := m.lx.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			log.Printf("⚠️ [music] 关闭内嵌 lx-go 失败: %v", err)
		}
	}
	log.Printf("🎵 [music] 已停止")
	return nil
}

// SetDevice binds or updates the speaker RPC device used by the module and its player.
func (m *Module) SetDevice(dev Device) {
	if m == nil {
		return
	}
	m.deviceMu.Lock()
	m.device = dev
	m.deviceMu.Unlock()
	if p := m.getPlayer(); p != nil {
		p.SetDevice(dev)
	}
}

// Config returns a copy of the module's music config pointer.
func (m *Module) Config() *MusicConfig {
	if m == nil {
		return nil
	}
	return m.config
}

// SetQueueStore injects a custom QueueStore before Start (e.g. :memory: SQLite in tests).
func (m *Module) SetQueueStore(qs QueueStore) {
	if m == nil {
		return
	}
	m.lifeMu.Lock()
	m.queueStore = qs
	m.ownQueueDB = false
	p := m.player
	m.lifeMu.Unlock()
	if p != nil {
		p.SetQueueStore(qs)
	}
}

// Status returns a snapshot of the module's runtime state.
func (m *Module) Status() Status {
	if m == nil || m.config == nil || !m.config.Enabled {
		return Status{Enabled: false}
	}
	st := Status{
		Enabled: true,
		Dirs:    append([]string(nil), m.config.Dirs...),
	}
	if m.fileSrv != nil {
		st.BaseURL = m.fileSrv.BaseURL()
	}
	if m.indexer != nil {
		st.IndexedCount = len(m.indexer.Songs())
	}
	if p := m.getPlayer(); p != nil {
		st.Playing = p.CurrentState() == StatePlaying
		st.Paused = p.IsPaused()
		st.Restored = p.IsRestoredPaused()
		st.PositionMs = p.PositionMs()
		st.QueueLen = len(p.Queue())
		if cur, ok := p.CurrentSong(); ok {
			st.CurrentSong = cur.DisplayName()
		}
		st.Mode = playbackModeName(p.Mode())
	}
	return st
}

func playbackModeName(mode PlaybackMode) string {
	switch mode {
	case PlaybackModeRepeatOne:
		return "repeat_one"
	case PlaybackModeRepeatAll:
		return "repeat_all"
	case PlaybackModeShuffle:
		return "shuffle"
	default:
		return "sequence"
	}
}

// SetAISpeakingChecker 注入 AI 对话播报状态检测函数（透传给 Player 抑制误切歌）。
func (m *Module) SetAISpeakingChecker(fn func() bool) {
	if p := m.getPlayer(); p != nil {
		p.SetAISpeakingChecker(fn)
	}
}

// OnEvent 处理事件，返回 true 表示已处理（父模块可跳过 AI）
func (m *Module) OnEvent(eventName string, data *json.RawMessage) bool {
	if m == nil || !m.config.Enabled || m.getPlayer() == nil {
		return false
	}

	switch eventName {
	case "instruction":
		return m.handleInstruction(data)
	case "playing":
		return m.handlePlaying(data)
	default:
		return false
	}
}

// IsPlaying 当前是否处于播放中状态。
// 用于上层（如 chat-go server）决定要不要播放欢迎语 / 提示语，避免打断正在播放的歌曲。
//
// 注意：此值依赖最近一次 "playing" 事件，server 刚启动还没收到 playing 事件时会返回 false。
// 如果调用方关心"启动期的真实状态"，请先用 WaitInitialState(ctx) 等到首个事件到达再读。
func (m *Module) IsPlaying() bool {
	p := m.getPlayer()
	if !m.config.Enabled || p == nil {
		return false
	}
	return p.CurrentState() == StatePlaying
}

// WaitInitialState 阻塞直到收到首个 playing 事件或 ctx 截止。
// 返回 true 表示后续 IsPlaying() 的值是可信的（device 已经汇报过状态）；
// 返回 false 表示在给定时间内还没有收到事件——可能是 client 没连上，或者
// 设备本身就是 Idle 没生成 playing 事件，调用方按需兜底。
// 取代过去注释里"先 Sleep 几百毫秒"那种不可靠的等待。
func (m *Module) WaitInitialState(ctx context.Context) bool {
	p := m.getPlayer()
	if !m.config.Enabled || p == nil {
		return false
	}
	return p.WaitInitialState(ctx)
}

// handleInstruction 处理语音指令：分类是否属于音乐模块的指令；如果是，
// 把副作用（Speak/PlayURL/AbortXiaoAI）派发到 jobLoop 串行执行后立即返回。
// 这样：
//  1. OnEvent 调用方不会被 Speak 阻塞 3-5s
//  2. 连续两条音乐指令不会互相打架（旧的 pending 会被新的替换）
func (m *Module) handleInstruction(data *json.RawMessage) bool {
	text := ParseInstructionUserText(data)
	if text == "" {
		return false
	}
	normalized := NormalizedForMatch(text)
	log.Printf("🎤 [music] instruction: raw=%q normalized=%q", text, normalized)

	job := m.classifyInstruction(text, normalized)
	if job == nil {
		// 非音乐指令保持当前播放，不主动 Stop / ClearQueue。
		// 让 chat-go 的 AI engine 自己决定是否打断当前播放，music-go 不越权。
		log.Printf("⏭️ [music] 非音乐指令，保持当前播放: %q", normalized)
		return false
	}
	m.postJob(job)
	return true
}

// classifyInstruction 把规范化文本映射到一个具体的执行闭包。
// 返回 nil 表示这条指令不归音乐模块管。优先级：stop > next/previous > modes > refresh > random > download > play。
func (m *Module) classifyInstruction(text, normalized string) func() {
	if cmd := ParseStoryContextCommand(text); cmd.Set || cmd.Query || cmd.Clear {
		return func() {
			log.Printf("🎯 [music] 命中默认故事口令: set=%v clear=%v query=%v series=%q",
				cmd.Set, cmd.Clear, cmd.Query, cmd.SeriesName)
			m.handleStoryContextCommand(cmd)
		}
	}

	if volCmd, ok := ParseVolumeCommand(text, m.config.Commands.VolumeStep, m.config.Commands.VolumeUpKeywords, m.config.Commands.VolumeDownKeywords); ok {
		return func() {
			log.Printf("🔊 [music] 命中音量控制: %+v", volCmd)
			m.handleVolume(volCmd)
		}
	}

	if job := m.classifyShortCommand(normalized); job != nil {
		return job
	}

	if folderCmd := ParseFolderPlayCommand(text, m.config.Commands.FolderPlayKeywords); folderCmd.Matched {
		return func() {
			log.Printf("📁 [music] 命中文件夹播放: folder=%q", folderCmd.Folder)
			m.handleFolderPlay(folderCmd.Folder)
		}
	}

	switch {
	case m.matchExact(normalized, m.config.Commands.ResumeKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 resume_keywords")
			m.handleResume()
		}
	case m.matchExact(normalized, m.config.Commands.PlayFavoritesKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 play_favorites_keywords")
			m.handlePlayFavorites()
		}
	case m.matchExact(normalized, m.config.Commands.StopKeywords):
		// 无活跃音乐会话时不越权消费「停止」/「闭嘴」（Echo P2-4），
		// 交回 chat 技能触发静默 stop_tts 打断播报。
		if p := m.getPlayer(); p == nil || !p.HasSession() {
			return nil
		}
		return func() {
			log.Printf("🎯 [music] 命中 stop_keywords")
			m.recordMusicProgress()
			m.player.ClearQueue()
			_ = m.player.Stop()
			m.player.Speak("好的，已停止")
		}
	case m.matchExact(normalized, m.config.Commands.RepeatOneKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 repeat_one_keywords")
			m.handlePlaybackMode(PlaybackModeRepeatOne, "已切换到单曲循环")
		}
	case m.matchExact(normalized, m.config.Commands.RepeatAllKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 repeat_all_keywords")
			m.handlePlaybackMode(PlaybackModeRepeatAll, "已切换到全部循环")
		}
	case m.matchExact(normalized, m.config.Commands.ShuffleModeKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 shuffle_mode_keywords")
			m.handlePlaybackMode(PlaybackModeShuffle, "已切换到随机播放")
		}
	case m.matchExact(normalized, m.config.Commands.RefreshKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 refresh_keywords")
			m.handleRefresh(text)
		}
	case m.matchExact(normalized, m.config.Commands.RandomPlayKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 random_play_keywords")
			m.handleRandomPlay(text)
		}
	case m.matchExact(normalized, m.config.Commands.ContinueStoryKeywords):
		return func() {
			log.Printf("🎯 [music] 命中 continue_story_keywords")
			m.handleContinueStory()
		}
	}
	if IsWhatPlayingQuery(normalized) {
		return func() {
			log.Printf("🎯 [music] 命中曲目查询: %q", text)
			m.handleWhatPlaying()
		}
	}
	if keyword := m.extractKeyword(text, m.config.Commands.DownloadKeywords); keyword != "" {
		return func() {
			log.Printf("🎯 [music] 命中 download_keywords: 提取关键词=%q", keyword)
			m.handleDownload(keyword)
		}
	}
	if keyword := m.extractPlayKeyword(text); keyword != "" {
		return func() {
			log.Printf("🎯 [music] 命中 play_keywords: 提取关键词=%q", keyword)
			m.handlePlay(keyword)
		}
	}
	if stripped, ok := stripLeadingShortCallPrefix(text); ok {
		if keyword := m.extractPlayKeyword(stripped); keyword != "" {
			return func() {
				log.Printf("🎯 [music] 句首呼唤容错(%q -> %q) 命中 play_keywords: 提取关键词=%q", text, stripped, keyword)
				m.handlePlay(keyword)
			}
		}
	}
	if keyword, ok := ExtractEpisodeSelectKeyword(text); ok {
		return func() {
			log.Printf("🎯 [music] 命中切集/选集动词指令: 关键词=%q", keyword)
			m.handlePlay(keyword)
		}
	}
	// 无动词前缀的选集指令（如「神奇校车，第一集」或上下文裸「第一集」/「第二集」）：
	// 本地有对应集，或在线可用且属当前活跃/历史/默认故事系列时直接接管。
	if rawIntent := ParsePlayIntent(text); rawIntent.Episode > 0 {
		resolved := m.applyDefaultStoryContext(rawIntent)
		if resolved.SeriesName != "" {
			localHit := m.indexer != nil && len(m.indexer.SearchEpisode(resolved.SeriesName, resolved.Episode, 1)) > 0
			knownSeries := m.isKnownStorySeries(resolved.SeriesName)
			if localHit || (m.lx != nil && knownSeries) {
				return func() {
					log.Printf("🎯 [music] 命中无前缀选集指令: series=%q episode=%d (local=%v)",
						resolved.SeriesName, resolved.Episode, localHit)
					m.playIntent(resolved, false)
				}
			}
		}
	}
	// 孤立「播放」/「继续」：若当前有暂停曲目或历史断点，直接恢复播放，不送闲聊 LLM。
	if normalized == "播放" || normalized == "继续" {
		hasPaused := false
		if p := m.getPlayer(); p != nil && p.IsPaused() {
			hasPaused = true
		}
		hasMusicHist := m.musicHistory != nil && m.musicHistory.Get().Path != ""
		hasStoryHist := m.history != nil && m.history.Get().SeriesName != ""
		if hasPaused || hasMusicHist || hasStoryHist {
			return func() {
				log.Printf("🎯 [music] 命中孤立 %q -> 恢复播放", normalized)
				m.handleResume()
			}
		}
	}
	return nil
}

// postJob 把一个待执行的指令闭包交给 jobLoop。
// 语义：pendingJob 只保留最新一条；如果旧的还没被 worker 取走，会直接被覆盖。
// 这样"播放 A → 播放 B"在 worker 还在跑 A 的 Speak 时，A 完成后会跳过 B 之前那个被替换掉的旧指令，
// 只跑用户最新说的那个。
func (m *Module) postJob(job func()) {
	m.jobMu.Lock()
	displaced := m.pendingJob != nil
	m.pendingJob = job
	m.jobMu.Unlock()
	if displaced {
		log.Printf("🛎️ [music/worker] 旧 pending 指令被新指令覆盖")
	}
	select {
	case m.jobWake <- struct{}{}:
	default:
	}
}

// jobLoop 单 goroutine 串行执行 pending 指令，直到 ctx 取消。
func (m *Module) jobLoop(ctx context.Context) {
	defer m.jobWg.Done()
	for {
		select {
		case <-ctx.Done():
			log.Printf("🛎️ [music/worker] jobLoop 退出")
			return
		case <-m.jobWake:
		}
		for {
			m.jobMu.Lock()
			job := m.pendingJob
			m.pendingJob = nil
			m.jobMu.Unlock()
			if job == nil {
				break
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("❌ [music/worker] job panic: %v", r)
					}
				}()
				job()
			}()
			m.notifyCommandDone()
		}
	}
}

func (m *Module) matchExact(normalized string, keywords []string) bool {
	for _, kw := range keywords {
		if normalized == NormalizedForMatch(kw) {
			return true
		}
	}
	return false
}

var shortCallPlayLeadRe = regexp.MustCompile(`^(?:播放|放|听|来一首|来个|我想听|帮我播)`)

const (
	shortCallMaxPrefixRunes = 6
	shortCallNarrativeRunes = "说在了的就很也都还看去想给让把跟和听为因所以但如"
)

func isShortCallSepRune(r rune) bool {
	return r == '，' || r == ',' || r == '、' || unicode.IsSpace(r)
}

func isShortCallCommaRune(r rune) bool {
	return r == '，' || r == ',' || r == '、'
}

// stripLeadingShortCallPrefix handles far-field misrecognized vocative prefixes such as
// "小车，小车，播放《神奇校车》。" or "小智，播放神奇校车第二集".
// Strictly requires a comma/pause separator, prefix length <= 6 non-separator runes,
// no narrative clause words in the prefix, and a play verb immediately following the separator.
func stripLeadingShortCallPrefix(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", false
	}
	prefixRunes := 0
	sawComma := false
	inSep := false
	var lastRest string
	for i, r := range trimmed {
		if isShortCallSepRune(r) {
			if isShortCallCommaRune(r) {
				sawComma = true
			}
			inSep = true
			continue
		}
		if inSep {
			inSep = false
			if sawComma && prefixRunes >= 1 && prefixRunes <= shortCallMaxPrefixRunes {
				rest := trimmed[i:]
				if shortCallPlayLeadRe.MatchString(rest) {
					lastRest = rest
				}
			}
		}
		if strings.ContainsRune(shortCallNarrativeRunes, r) {
			break
		}
		prefixRunes++
		if prefixRunes > shortCallMaxPrefixRunes {
			break
		}
	}
	if lastRest == "" {
		return "", false
	}
	return lastRest, true
}

func (m *Module) extractPlayKeyword(text string) string {
	return m.extractKeyword(text, m.config.Commands.PlayKeywords)
}

func (m *Module) extractKeyword(text string, keywords []string) string {
	norm := NormalizedForMatch(text)
	for _, kw := range keywords {
		kwNorm := NormalizedForMatch(kw)
		if kwNorm == "" {
			continue
		}
		if strings.HasPrefix(norm, kwNorm) {
			suffix := strings.TrimPrefix(norm, kwNorm)
			return Normalize(strings.TrimSpace(suffix))
		}
	}
	return ""
}

func (m *Module) handleStoryContextCommand(cmd StoryContextCommand) bool {
	if cmd.Query {
		current := m.getDefaultStorySeries()
		if current == "" {
			m.player.Speak("当前还没有默认故事")
		} else {
			m.player.Speak(fmt.Sprintf("当前默认故事是%s", current))
		}
		return true
	}
	if cmd.Clear {
		m.setDefaultStorySeries("")
		m.player.Speak("好的，已清除默认故事")
		return true
	}
	if cmd.Set {
		m.setDefaultStorySeries(cmd.SeriesName)
		m.player.Speak(fmt.Sprintf("好的，当前默认故事是%s", cmd.SeriesName))
		return true
	}
	return false
}

func (m *Module) setDefaultStorySeries(series string) {
	m.defaultStoryMu.Lock()
	m.defaultStorySeries = strings.TrimSpace(series)
	m.defaultStoryMu.Unlock()
}

func (m *Module) getDefaultStorySeries() string {
	m.defaultStoryMu.RLock()
	defer m.defaultStoryMu.RUnlock()
	return m.defaultStorySeries
}

func (m *Module) setLastStorySeries(series string) {
	series = strings.TrimSpace(series)
	if series == "" {
		return
	}
	m.defaultStoryMu.Lock()
	m.lastStorySeries = series
	m.defaultStoryMu.Unlock()
}

func (m *Module) getLastStorySeries() string {
	m.defaultStoryMu.RLock()
	defer m.defaultStoryMu.RUnlock()
	return m.lastStorySeries
}

func (m *Module) currentStorySeries() string {
	if p := m.getPlayer(); p != nil {
		if song, ok := p.CurrentSong(); ok {
			if s := strings.TrimSpace(song.SeriesName); s != "" {
				return s
			}
			if s := inferSeriesFromTitle(song.DisplayName()); s != "" {
				return s
			}
		}
	}
	return ""
}

func (m *Module) isKnownStorySeries(series string) bool {
	norm := NormalizedForMatch(series)
	if norm == "" {
		return false
	}
	candidates := []string{
		m.currentStorySeries(),
		m.getLastStorySeries(),
		m.getDefaultStorySeries(),
	}
	if m.history != nil {
		candidates = append(candidates, m.history.Get().SeriesName)
	}
	for _, c := range candidates {
		if c != "" && NormalizedForMatch(c) == norm {
			return true
		}
	}
	return m.matchStory(series)
}

func (m *Module) applyDefaultStoryContext(intent PlayIntent) PlayIntent {
	if intent.SeriesName != "" || intent.Episode <= 0 {
		return intent
	}
	// 优先级：1) 当前在播/暂停曲目（SeriesName 或标题推断）-> 2) 本进程最近按集播放 ->
	// 3) play_history.json 持久化历史 -> 4) 用户显式设置的默认故事。
	series := m.currentStorySeries()
	if series == "" {
		series = m.getLastStorySeries()
	}
	if series == "" && m.history != nil {
		series = strings.TrimSpace(m.history.Get().SeriesName)
	}
	if series == "" {
		series = m.getDefaultStorySeries()
	}
	if series == "" {
		return intent
	}
	intent.SeriesName = series
	intent.IsStory = true
	return intent
}

func (m *Module) handlePlay(keyword string) bool {
	if artist, ok := ParseArtistIntent(keyword); ok {
		return m.handleArtistPlay(artist)
	}
	intent := ParsePlayIntent(keyword)
	intent = m.applyDefaultStoryContext(intent)
	return m.playIntent(intent, false)
}

// handleDownload 只处理用户明确说出的“下载”指令，不受 lx.download 配置影响。
func (m *Module) handleDownload(keyword string) bool {
	intent := ParsePlayIntent(keyword)
	keyword = intent.SeriesName
	if m.lx == nil {
		m.player.Speak("在线音乐服务不可用，暂时无法下载")
		return true
	}
	ctx := m.context()
	cueDone := m.startWaitCueAsync()
	track, err := m.lx.Resolve(ctx, keyword)
	if err != nil || track == nil || track.URL == "" {
		<-cueDone
		log.Printf("⚠️ [music/lx] 下载前在线搜索失败: keyword=%q err=%v", keyword, err)
		m.player.Speak(fmt.Sprintf("没有找到在线歌曲%s，无法下载", keyword))
		return true
	}
	name := track.Name
	if name == "" {
		name = keyword
	}
	item, ok := m.downloadLXTrack(ctx, track, name)
	<-cueDone
	if !ok {
		m.player.Speak(fmt.Sprintf("下载%s失败，请稍后重试", name))
		return true
	}
	m.maybeAbortXiaoAI()
	_ = m.player.Speak(fmt.Sprintf("下载%s成功", name))
	m.player.SetExhaustedHandler(nil)
	m.player.SetQueue([]SongItem{item})
	return true
}

// handleContinueStory 处理"继续播放故事"类口令：读取 play_history.json 里记录的
// 最近一次系列名+集数，自动接着播放，不需要用户再报一遍系列名。
func (m *Module) handleContinueStory() bool {
	entry := m.history.Get()
	if entry.SeriesName == "" {
		log.Printf("🎯 [music] 继续播放故事: 没有历史记录")
		m.player.Speak("还没有听过故事，不知道该接着播放什么")
		return true
	}
	log.Printf("🎯 [music] 继续播放故事: series=%q episode=%d", entry.SeriesName, entry.Episode)
	intent := PlayIntent{SeriesName: entry.SeriesName, Episode: entry.Episode, IsStory: true}
	return m.playIntent(intent, true)
}

// playIntent handlePlay/handleContinueStory 共用的核心播放逻辑：给定一个已经解析好的
// PlayIntent，搜索并播放。isContinuation 为 true 时：
//   - 搜索无结果不会退化到在线搜索（LX），因为"继续播放故事"场景下用户没有要求搜别的；
//   - 反馈语用"接着播放"而不是"找到 X 集"，更符合"继续"的语义。
func (m *Module) playIntent(intent PlayIntent, isContinuation bool) bool {
	return m.playIntentInner(intent, isContinuation, false)
}

func (m *Module) playIntentInner(intent PlayIntent, isContinuation, skipWaitCue bool) bool {
	hasLocalDirs := len(m.config.Dirs) > 0
	if !hasLocalDirs && m.lx == nil {
		log.Printf("⚠️ [music] playIntent 中止: dirs 未配置")
		m.player.Speak("本地音乐目录还没有配置")
		return true
	}
	if intent.SeriesName == "" {
		m.player.Speak("请告诉我想播放哪个故事或歌曲")
		return true
	}
	useEpisode := intent.Episode > 0 || intent.IsStory || m.matchStory(intent.SeriesName)
	log.Printf("🎵 [music] playIntent: intent={series=%q episode=%d isStory=%v} useEpisode=%v continuation=%v",
		intent.SeriesName, intent.Episode, intent.IsStory, useEpisode, isContinuation)

	var songs []IndexedSong
	if !hasLocalDirs {
		songs = nil
	} else if useEpisode {
		songs = m.indexer.SearchEpisode(intent.SeriesName, intent.Episode, m.config.Search.MaxResults)
	} else {
		songs = m.indexer.Search(intent.SeriesName, m.config.Search.MaxResults)
	}
	exactEpisodeMissing := useEpisode && intent.Episode > 0 && (len(songs) == 0 || songs[0].Episode != intent.Episode)
	if len(songs) == 0 || exactEpisodeMissing {
		if len(songs) > 0 && exactEpisodeMissing {
			log.Printf("🔍 [music] 本地跳集缺口: series=%q want=%d nearest_local=%d", intent.SeriesName, intent.Episode, songs[0].Episode)
		} else {
			log.Printf("🔍 [music] 搜索无结果: series=%q episode=%d", intent.SeriesName, intent.Episode)
		}
		if isContinuation {
			m.player.Speak(fmt.Sprintf("没有找到%s第%d集，可能文件被移动或删除了", intent.SeriesName, intent.Episode))
			return true
		}
		if useEpisode && intent.Episode > 0 && m.lx != nil {
			epQuery := fmt.Sprintf("%s %d", intent.SeriesName, intent.Episode)
			if m.handleLXEpisodePlay(epQuery, intent.SeriesName, intent.Episode) {
				return true
			}
			m.player.Speak(fmt.Sprintf("没有找到%s第%d集，可能是集数超出范围了", intent.SeriesName, intent.Episode))
			return true
		}
		if !useEpisode && m.handleLXPlayOpts(intent.SeriesName, skipWaitCue) {
			return true
		}
		if useEpisode && intent.Episode > 0 {
			m.player.Speak(fmt.Sprintf("没有找到%s第%d集，可能是集数超出范围了", intent.SeriesName, intent.Episode))
		} else {
			m.player.Speak(fmt.Sprintf("没有找到包含%s的歌曲", intent.SeriesName))
		}
		return true
	}
	log.Printf("🔍 [music] 搜索命中 %d 首, 首条=%s", len(songs), songs[0].Path)
	items := m.player.BuildQueueFromSongs(songs, intent.SeriesName)
	log.Printf("🎵 [music] 构建队列: %d 首 (过滤后)", len(items))

	// 时序：
	//   - 故事/按集播放：AbortXiaoAI → Speak → SetQueue
	//   - 普通播放：Speak → AbortXiaoAI → SetQueue
	//
	// 故事场景下优先 AbortXiaoAI：
	// 用户说"播放故事..."时，小爱云端也会并发识别并下发它自己的语音反馈，
	// 如果先本地 Speak 再 Abort，常见现象就是两路语音重叠（双声道打架）。
	// 所以故事/按集播放分支先打断云端，再播本地反馈语，避免重叠。
	//
	// 普通音乐保留旧顺序（先 Speak 再 Abort）：
	// 避免某些设备上 "刚重启完服务还没就绪，tts_play.sh 偶发失败" 的窗口。
	//
	// 1) Speak（同步阻塞 3-5s）：tts_play.sh 反馈语
	//
	// 2) AbortXiaoAI（同步）：/etc/init.d/mico_aivs_lab restart
	//    - 把小爱云端 NLP/TTS 流水线整个杀掉，云端就不会再返回试听版抢占 mediaplayer
	//    - 普通播放放在 Speak 后（见上）
	//
	// 3) SetQueue → PlayURL：切到本地 URL
	//

	var feedback string
	switch {
	case isContinuation:
		feedback = fmt.Sprintf("好的，接着播放%s，从第%d集继续", intent.SeriesName, intent.Episode)
	case intent.Episode > 0:
		feedback = fmt.Sprintf("好的，找到%d集，从第%d集开始播放", len(items), intent.Episode)
	case useEpisode:
		feedback = fmt.Sprintf("好的，找到%d集", len(items))
	default:
		feedback = fmt.Sprintf("好的，找到%d首歌曲", len(items))
	}

	if m.announceOnPlay() {
		if useEpisode {
			m.maybeAbortXiaoAI()
			_ = m.player.Speak(feedback)
		} else {
			_ = m.player.Speak(feedback)
			m.maybeAbortXiaoAI()
		}
	} else {
		m.maybeAbortXiaoAI()
	}

	// 故事/按集播放：设置续播回调，这一批 20 集放完后自动拉取下一批（21~40 集……），
	// 不需要把 search.max_results 开得很大去一次性入队整季（那样会连带影响普通音乐
	// 搜索/随机播放的结果条数）。非按集播放（普通搜索）清空续播回调，避免残留上一次
	// 故事播放的续播逻辑错误地接到这次不相关的播放上。
	if useEpisode {
		m.setLastStorySeries(intent.SeriesName)
		m.player.SetExhaustedHandler(m.buildEpisodeContinuation(intent.SeriesName, songs))
	} else {
		m.player.SetExhaustedHandler(nil)
	}

	m.player.SetQueue(items)
	return true
}

// buildEpisodeContinuation 构造"这一批集数播完后，自动拉取下一批"的续播回调。
// seriesName/maxResults 通过闭包捕获；lastEpisode 每次续播成功后更新，指向下一次应该
// 从哪一集继续拉取。返回 nil 表示这批里没有可推算的集数（比如全是 Episode=0 的未知项），
// 不启用续播，交给正常的"队列耗尽就停止"逻辑处理。
func (m *Module) buildEpisodeContinuation(seriesName string, firstBatch []IndexedSong) func() []SongItem {
	lastEpisode := maxEpisodeIn(firstBatch)
	if lastEpisode <= 0 {
		return nil
	}
	maxResults := m.config.Search.MaxResults
	return func() []SongItem {
		next := lastEpisode + 1
		more := m.indexer.SearchEpisode(seriesName, next, maxResults)
		if len(more) == 0 {
			return nil
		}
		newLast := maxEpisodeIn(more)
		if newLast <= lastEpisode {
			// 防御性检查：拉到的批次没有更靠后的集数（比如重复返回同一批），
			// 视为已经放完，避免死循环。
			log.Printf("➡️ [music] 续播防御: series=%q 拉到的批次没有更靠后的集数 (last=%d new=%d)，视为已放完",
				seriesName, lastEpisode, newLast)
			return nil
		}
		log.Printf("🔍 [music] 续播: series=%q 拉取下一批 从第%d集开始 → %d 项", seriesName, next, len(more))
		lastEpisode = newLast
		return m.player.BuildQueueFromSongs(more, seriesName)
	}
}

// maxEpisodeIn 返回一批歌曲里最大的 Episode（0 表示这批里没有可用的集数信息）。
func maxEpisodeIn(songs []IndexedSong) int {
	max := 0
	for _, s := range songs {
		if s.Episode > max {
			max = s.Episode
		}
	}
	return max
}

func (m *Module) announceOnPlay() bool {
	return m == nil || m.config.Commands.AnnounceOnPlay == nil || *m.config.Commands.AnnounceOnPlay
}

func (m *Module) handleLXPlayWithFallback(keyword string) bool {
	if m.handleLXPlay(keyword) {
		return true
	}
	return false
}

const lxStreamFirstDownloadWait = 1000 * time.Millisecond

func (m *Module) startWaitCueAsync() <-chan struct{} {
	done := make(chan struct{})
	if p := m.getPlayer(); p != nil && p.aiSpeakingNow() {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		if p := m.getPlayer(); p != nil {
			_ = p.SpeakWaitCue("music", "正在为您查找，请稍候")
		}
	}()
	return done
}

func isNextItemRemote(p *Player) bool {
	if p == nil {
		return false
	}
	snap, ok := p.Snapshot()
	return ok && len(snap.Remaining) > 0 && snap.Remaining[0].URL == "" && snap.Remaining[0].Resolve != nil
}

func (m *Module) abortXiaoAIAsync() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.maybeAbortXiaoAI()
	}()
	return done
}

type lxDownloadResult struct {
	item SongItem
	ok   bool
}

func (m *Module) startBackgroundDownload(ctx context.Context, track *LXTrack, name string) <-chan lxDownloadResult {
	ch := make(chan lxDownloadResult, 1)
	m.refreshWg.Add(1)
	go func() {
		defer m.refreshWg.Done()
		item, ok := m.downloadLXTrack(ctx, track, name)
		ch <- lxDownloadResult{item: item, ok: ok}
	}()
	return ch
}

// handleLXEpisodePlay searches online for a specific episode using "<series> <num>",
// plays the native wait cue concurrently while resolving, starts downloading in the background,
// and streams track.URL immediately if download exceeds 1.0s past the wait cue completion.
// Background download finishes silently and calls AddSong for instant future playback.
// Never falls back to local SearchSimilar so a missing episode won't silently replay episode 1.
func (m *Module) handleLXEpisodePlay(epQuery, seriesName string, episode int) bool {
	if m.lx == nil {
		return false
	}
	ctx := m.context()
	log.Printf("🌐 [music/lx] 本地缺集，在线按集搜索: query=%q series=%q ep=%d", epQuery, seriesName, episode)
	cueDone := m.startWaitCueAsync()
	abortDone := m.abortXiaoAIAsync()
	track, err := m.lx.Resolve(ctx, epQuery)
	if err != nil || track == nil || track.URL == "" {
		<-cueDone
		<-abortDone
		log.Printf("⚠️ [music/lx] 在线按集搜索无结果: query=%q err=%v", epQuery, err)
		return false
	}
	if candEp := extractLXCandidateEpisode(track.Name); candEp > 0 && candEp != episode {
		<-cueDone
		<-abortDone
		log.Printf("⚠️ [music/lx] 在线候选集数不匹配，拒绝误播: want=%d got=%d name=%q", episode, candEp, track.Name)
		return false
	}
	name := track.Name
	if name == "" {
		name = fmt.Sprintf("%s 第%d集", seriesName, episode)
	}
	dlCh := m.startBackgroundDownload(ctx, track, name)
	<-cueDone
	<-abortDone

	waitTimer := time.NewTimer(lxStreamFirstDownloadWait)
	defer waitTimer.Stop()
	select {
	case res := <-dlCh:
		if res.ok {
			item := res.item
			item.Title = name
			item.Singer = track.Singer
			item.SeriesName = seriesName
			item.Episode = episode
			if song, found := m.indexer.SongByPath(item.Path); found {
				item.Size, item.DurationMs = song.Size, song.DurationMs
			}
			if item.DurationMs == 0 {
				item.DurationMs = track.DurationMs
			}
			m.setLastStorySeries(seriesName)
			if m.history != nil {
				m.history.Update(seriesName, episode, item.Path)
			}
			m.player.SetExhaustedHandler(nil)
			m.player.SetQueue([]SongItem{item})
			return true
		}
		log.Printf("⚠️ [music/lx] 在线集数下载失败，改为直链播放: %s", name)
	case <-waitTimer.C:
		log.Printf("⚡ [music/lx] 下载超过 %v，直链抢先开播并后台静默落盘: %s", lxStreamFirstDownloadWait, name)
	}

	onlineItem := SongItem{
		Path:       fmt.Sprintf("lx:%s-%s", track.Singer, name),
		URL:        track.URL,
		Title:      name,
		Singer:     track.Singer,
		SeriesName: seriesName,
		Episode:    episode,
		DurationMs: track.DurationMs,
	}
	m.setLastStorySeries(seriesName)
	if m.history != nil {
		m.history.Update(seriesName, episode, onlineItem.Path)
	}
	m.setNonSongSearchKind("story")
	m.player.SetExhaustedHandler(nil)
	m.player.SetQueue([]SongItem{onlineItem})
	return true
}

func (m *Module) handleLXPlay(keyword string) bool {
	return m.handleLXPlayOpts(keyword, false)
}

func (m *Module) handleLXPlayOpts(keyword string, skipWaitCue bool) bool {
	fallbackLocal := func(reason string) bool {
		if m.indexer == nil || len(m.config.Dirs) == 0 {
			if reason != "" {
				_ = m.player.Speak(reason)
				return true
			}
			return false
		}
		similar := m.indexer.SearchSimilar(keyword, m.config.Search.MaxResults)
		if len(similar) == 0 {
			if reason != "" {
				_ = m.player.Speak(reason)
				return true
			}
			return false
		}
		items := m.player.BuildQueueFromSongs(similar, "")
		if len(items) == 0 {
			if reason != "" {
				_ = m.player.Speak(reason)
				return true
			}
			return false
		}
		topName := items[0].DisplayName()
		if reason != "" {
			_ = m.player.Speak(fmt.Sprintf("%s，为你播放本地相似歌曲%s", reason, topName))
		} else {
			_ = m.player.Speak(fmt.Sprintf("没有找到%s，为你播放本地相似歌曲%s", keyword, topName))
		}
		m.setLocalSongSearchState(keyword, items[0])
		m.maybeAbortXiaoAI()
		m.player.SetExhaustedHandler(nil)
		m.player.SetQueue(items)
		return true
	}

	if m.lx == nil {
		return fallbackLocal("")
	}
	ctx := m.context()
	var cueDone <-chan struct{}
	if !skipWaitCue {
		cueDone = m.startWaitCueAsync()
	}
	abortDone := m.abortXiaoAIAsync()
	waitCue := func() {
		if cueDone != nil {
			<-cueDone
		}
	}
	track, cands, chosenIdx, err := m.resolveSongWithCandidates(ctx, keyword)
	if err != nil {
		waitCue()
		<-abortDone
		log.Printf("⚠️ [music/lx] 在线搜索失败: keyword=%q err=%v", keyword, err)
		return fallbackLocal(LXUserErrorHint(keyword, err))
	}
	if track == nil || track.URL == "" {
		waitCue()
		<-abortDone
		log.Printf("⚠️ [music/lx] 在线搜索未返回可播放 URL: keyword=%q", keyword)
		return fallbackLocal(LXUserErrorHint(keyword, wrapLXError(LXErrEmptyURL, fmt.Errorf("empty url for %q", keyword))))
	}

	name := track.Name
	if name == "" {
		name = keyword
	}
	// lx.download=true：后台立即下载，提示音播完后最多再等 1.0s；超时则直链抢先开播，后台静默落盘。
	if m.config.LX.Download {
		dlCh := m.startBackgroundDownload(ctx, track, name)
		waitCue()
		<-abortDone
		waitTimer := time.NewTimer(lxStreamFirstDownloadWait)
		defer waitTimer.Stop()
		select {
		case res := <-dlCh:
			if res.ok {
				item := res.item
				item.Title = name
				item.Singer = track.Singer
				if song, found := m.indexer.SongByPath(item.Path); found {
					item.Size, item.DurationMs = song.Size, song.DurationMs
				}
				if item.DurationMs == 0 {
					item.DurationMs = track.DurationMs
				}
				if chosenIdx >= 0 {
					m.setOnlineSongSearchState(keyword, cands, chosenIdx, track, item.Path)
				} else {
					m.setLocalSongSearchState(keyword, item)
				}
				m.player.SetExhaustedHandler(nil)
				m.player.SetQueue([]SongItem{item})
				return true
			}
			log.Printf("⚠️ [music/lx] 下载失败，改为在线播放: %s", name)
		case <-waitTimer.C:
			log.Printf("⚡ [music/lx] 下载超过 %v，直链抢先开播并后台静默落盘: %s", lxStreamFirstDownloadWait, name)
		}
	} else {
		waitCue()
		<-abortDone
	}
	onlineItem := SongItem{
		Path:       fmt.Sprintf("lx:%s-%s", track.Singer, name),
		URL:        track.URL,
		Title:      name,
		Singer:     track.Singer,
		DurationMs: track.DurationMs,
	}
	if chosenIdx >= 0 {
		m.setOnlineSongSearchState(keyword, cands, chosenIdx, track, onlineItem.Path)
	} else {
		m.setLocalSongSearchState(keyword, onlineItem)
	}
	m.player.SetExhaustedHandler(nil)
	m.player.SetQueue([]SongItem{onlineItem})
	return true
}

func (m *Module) downloadLXTrack(ctx context.Context, track *LXTrack, fallbackName string) (SongItem, bool) {
	if m.lx == nil || m.fileSrv == nil {
		return SongItem{}, false
	}
	dir := strings.TrimSpace(m.config.LX.DownloadDir)
	if dir == "" && len(m.config.Dirs) > 0 {
		dir = m.config.Dirs[0]
	}
	if dir == "" {
		log.Printf("⚠️ [music/lx] download_dir 和 music.dirs 均为空，无法下载")
		return SongItem{}, false
	}
	name := track.Name
	if name == "" {
		name = fallbackName
	}
	ext := lxFileExtension(track)
	filename := sanitizeMusicFilename(fmt.Sprintf("%s - %s%s", name, track.Singer, ext))
	if track.Singer == "" {
		filename = sanitizeMusicFilename(name + ext)
	}
	targetPath := filepath.Join(dir, filename)
	needDownload := true
	if _, err := os.Stat(targetPath); err == nil {
		if verr := validateAudioFile(targetPath); verr == nil {
			log.Printf("🌐 [music/lx] downloaded file exists, reuse: %s", targetPath)
			needDownload = false
		} else {
			log.Printf("⚠️ [music/lx] 检测到损坏/空缓存文件，删除并重新下载: target=%s err=%v", targetPath, verr)
			_ = os.Remove(targetPath)
		}
	}
	if needDownload {
		if err := m.lx.Download(ctx, track, targetPath); err != nil {
			log.Printf("⚠️ [music/lx] 下载失败: target=%s err=%v", targetPath, err)
			return SongItem{}, false
		}
		if verr := validateAudioFile(targetPath); verr != nil {
			log.Printf("⚠️ [music/lx] 下载文件校验失败，已删除: target=%s err=%v", targetPath, verr)
			_ = os.Remove(targetPath)
			return SongItem{}, false
		}
	}
	// 单点增量入库，避免对大库做整库 Refresh
	if err := m.indexer.AddSong(targetPath); err != nil {
		log.Printf("⚠️ [music/lx] 下载后 AddSong 失败: %v", err)
	}
	m.fileSrv.AllowFile(targetPath)
	url := m.fileSrv.CreateFileURL(targetPath)
	if url == "" {
		log.Printf("⚠️ [music/lx] 下载文件 URL 生成失败: %s", targetPath)
		return SongItem{}, false
	}
	log.Printf("🌐 [music/lx] local downloaded url: %s", url)
	return SongItem{Path: targetPath, URL: url}, true
}

var unsafeFilenameChars = regexp.MustCompile(`[\\/:*?"<>|]+`)

// lxKnownExtensions LX 直链可能的音频扩展（小写）。
// 用 map 而不是 audioContentTypes：那个是 HTTP MIME 表，不一定全集。
var lxKnownExtensions = map[string]struct{}{
	".mp3": {}, ".flac": {}, ".wav": {}, ".m4a": {}, ".aac": {}, ".ogg": {}, ".ape": {},
}

// lxFileExtension 从 LX 返回的 URL 路径、query 参数或 quality 推断真实文件扩展名。
// 优先看真实 URL 扩展名（酷我等在 quality=128k 下也可能返回 .aac），避免扩展名错配。
func lxFileExtension(track *LXTrack) string {
	if track != nil {
		if track.URL != "" {
			if u, err := url.Parse(track.URL); err == nil {
				if e := strings.ToLower(filepath.Ext(u.Path)); e != "" {
					if _, ok := lxKnownExtensions[e]; ok {
						return e
					}
				}
				if f := strings.ToLower(strings.TrimSpace(u.Query().Get("format"))); f != "" {
					if _, ok := lxKnownExtensions["."+f]; ok {
						return "." + f
					}
				}
			}
			// 兼容酷我 query 中 `format$aac` 这类非标准分隔符
			low := strings.ToLower(track.URL)
			if idx := strings.Index(low, "format$"); idx >= 0 {
				rest := low[idx+len("format$"):]
				if end := strings.IndexAny(rest, "&/#?"); end >= 0 {
					rest = rest[:end]
				}
				if _, ok := lxKnownExtensions["."+rest]; ok {
					return "." + rest
				}
			}
		}
		q := strings.ToLower(strings.TrimSpace(track.Quality))
		switch q {
		case "flac", "flac24", "hires":
			return ".flac"
		case "ape":
			return ".ape"
		case "wav":
			return ".wav"
		case "m4a":
			return ".m4a"
		case "aac":
			return ".aac"
		case "ogg":
			return ".ogg"
		}
		// quality 形如 "128k" / "320k" 当作 mp3
		if strings.HasSuffix(q, "k") {
			return ".mp3"
		}
	}
	return ".mp3"
}

func sanitizeMusicFilename(name string) string {
	name = unsafeFilenameChars.ReplaceAllString(name, "_")
	name = strings.TrimSpace(name)
	if name == "" {
		return "lx-music.mp3"
	}
	return name
}

func (m *Module) handleNext() bool {
	// 云端也会识别"下一首"并对它自己的 PlayList 做 next，会和我们抢
	// mediaplayer。先 abort 再切歌。
	if isNextItemRemote(m.player) {
		cueDone := m.startWaitCueAsync()
		m.maybeAbortXiaoAI()
		<-cueDone
	} else {
		m.maybeAbortXiaoAI()
	}
	if m.player.Next() {
		return true
	}
	log.Printf("➡️ [music] 没有下一首可播")
	m.player.Speak("没有下一首")
	return true
}

func (m *Module) handlePrevious() bool {
	m.maybeAbortXiaoAI()
	if m.player.Previous() {
		return true
	}
	log.Printf("⬅️ [music] 已经是第一首")
	m.player.Speak("已经是第一首")
	return true
}

func (m *Module) handlePlaybackMode(mode PlaybackMode, message string) bool {
	log.Printf("🎚️ [music] 切换播放模式: %d (%s)", mode, message)
	m.player.SetMode(mode)
	m.player.Speak(message)
	return true
}

// maybeAbortXiaoAI 在用户触发的播放变更前同步重启 mico_aivs_lab，
// 杀掉小爱云端 NLP / TTS 流水线。
//
// 必要性：小爱云端 ASR 会同步识别同一句用户语音，~1-2s 后云端 NLP 返回
// 自己那套"试听版 URL / 云端随机播放清单"，下发给 mediaplayer。
// 我们如果只是 player_play_url 一首本地歌，云端的 PlayList 还活着，
// 等我们这首播完，mediaplayer 切到云端 PlayList 的下一项，用户看到的就是
// "随机播放后被系统的随机插入"。
//
// 通过 abort 把云端流水线整个 kill 掉，可断掉这条 race。
// 由 commands.abort_xiaoai_on_play 配置开关，默认 true。
func (m *Module) maybeAbortXiaoAI() {
	if m.config.Commands.AbortXiaoAIOnPlay != nil && *m.config.Commands.AbortXiaoAIOnPlay {
		_ = m.player.AbortXiaoAI()
	}
}

// matchStory 检查系列名是否匹配任一故事配置
func (m *Module) matchStory(seriesName string) bool {
	lower := strings.ToLower(seriesName)
	for _, s := range m.config.Stories {
		if strings.ToLower(s.Name) == lower {
			return true
		}
		for _, a := range s.Aliases {
			if strings.ToLower(a) == lower {
				return true
			}
		}
	}
	return false
}

func (m *Module) handleRandomPlay(text string) bool {
	if len(m.config.Dirs) == 0 {
		log.Printf("⚠️ [music] handleRandomPlay 中止: dirs 未配置")
		m.player.Speak("本地音乐目录还没有配置")
		return true
	}
	songs, allCount := m.randomSongsForMusic(m.config.Search.MaxResults)
	if len(songs) == 0 {
		if allCount > 0 {
			log.Printf("⚠️ [music] 曲库里没有可随机播放的歌曲（可能全是故事目录）")
			m.player.Speak("没有找到可随机播放的歌曲")
		} else {
			log.Printf("⚠️ [music] 曲库为空，无法随机播放")
			m.player.Speak("曲库为空，无法随机播放")
		}
		return true
	}
	items := m.player.BuildQueueFromSongs(songs, "")
	log.Printf("🎵 [music] 随机播放: %d 首", len(items))

	// 在 Speak 之前打断云端：云端识别"随便听听"后会推自己那套随机清单
	// 给 mediaplayer，导致本地播完一首后被云端 PlayList 的下一项抢占。
	m.player.StopTTS()
	m.player.Speak(fmt.Sprintf("好的，随机播放%d首歌曲", len(items)))
	m.maybeAbortXiaoAI()
	m.player.SetExhaustedHandler(nil)
	m.player.SetQueue(items)
	return true
}

// randomSongsForMusic 返回随机歌曲（优先排除 stories[].dir 下的故事文件）。
// 返回值 allCount 为曲库总数，用于区分"曲库为空"和"有内容但全是故事"。
func (m *Module) randomSongsForMusic(n int) ([]IndexedSong, int) {
	if n <= 0 {
		n = m.config.Search.MaxResults
	}
	all := m.indexer.Songs()
	if len(all) == 0 {
		return nil, 0
	}
	storyDirs := m.storyDirsAbs()
	pool := make([]IndexedSong, 0, len(all))
	for _, s := range all {
		if m.isStorySongByDir(s.Path, storyDirs) {
			continue
		}
		pool = append(pool, s)
	}
	if len(pool) == 0 {
		return nil, len(all)
	}
	rand.Shuffle(len(pool), func(a, b int) {
		pool[a], pool[b] = pool[b], pool[a]
	})
	selectedPool := len(pool)
	if len(pool) > n {
		pool = pool[:n]
	}
	log.Printf("🎲 [music] 随机歌曲池: 总%d 首，排除故事后 %d 首，返回 %d 首", len(all), selectedPool, len(pool))
	return pool, len(all)
}

func (m *Module) storyDirsAbs() []string {
	dirs := make([]string, 0, len(m.config.Stories))
	for _, s := range m.config.Stories {
		d := strings.TrimSpace(s.Dir)
		if d == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		d = strings.TrimSuffix(d, string(filepath.Separator))
		dirs = append(dirs, d)
	}
	return dirs
}

func (m *Module) isStorySongByDir(path string, storyDirs []string) bool {
	if len(storyDirs) == 0 {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err == nil {
		path = absPath
	}
	path = strings.TrimSuffix(path, string(filepath.Separator))
	for _, d := range storyDirs {
		if path == d || strings.HasPrefix(path, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (m *Module) handleRefresh(text string) bool {
	m.refreshingMu.Lock()
	if m.refreshing {
		m.refreshingMu.Unlock()
		log.Printf("🔧 [music] 刷新请求被丢弃: 已有刷新任务进行中")
		m.player.Speak("曲库正在刷新，请稍候")
		return true
	}
	m.refreshing = true
	m.refreshingMu.Unlock()

	log.Printf("🔧 [music] 开始刷新曲库 (用户触发)")
	m.player.Speak("正在刷新曲库，请稍候")
	m.refreshWg.Add(1)
	go func() {
		defer m.refreshWg.Done()
		defer func() {
			m.refreshingMu.Lock()
			m.refreshing = false
			m.refreshingMu.Unlock()
		}()
		start := time.Now()
		if err := m.indexer.Refresh(); err != nil {
			log.Printf("❌ [music] 曲库刷新失败: %v", err)
			if m.context().Err() == nil {
				m.player.Speak("曲库刷新失败，请稍后重试")
			}
			return
		}
		_ = m.indexer.Save()
		elapsed := int(time.Since(start).Seconds())
		log.Printf("✅ [music] 曲库刷新完成: %d 首, 耗时 %ds", len(m.indexer.Songs()), elapsed)
		if m.context().Err() == nil {
			m.player.Speak(fmt.Sprintf("曲库刷新完成，共%d首，耗时%d秒", len(m.indexer.Songs()), elapsed))
		}
	}()
	return true
}

// handlePlaying 处理 playing 事件
// event.Data 为 JSON 字符串 "Playing" / "Paused" / "Idle"
func (m *Module) handlePlaying(data *json.RawMessage) bool {
	if data == nil {
		return false
	}
	var status string
	if err := json.Unmarshal(*data, &status); err != nil {
		return false
	}
	if p := m.getPlayer(); p != nil {
		p.OnPlayingStatus(status)
	}
	return false // 不拦截，让父模块也能收到
}

func (m *Module) refreshLoop(ctx context.Context) {
	defer m.refreshWg.Done()
	ticker := time.NewTicker(time.Duration(m.config.Search.RefreshIntervalSec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("🔧 [music] refreshLoop 退出")
			return
		case <-ticker.C:
			log.Printf("🔧 [music] 定时刷新曲库...")
			start := time.Now()
			if err := m.indexer.Refresh(); err != nil {
				log.Printf("⚠️ [music] 定时刷新失败: %v", err)
			} else {
				if err := m.indexer.Save(); err != nil {
					log.Printf("⚠️ [music] 保存索引失败: %v", err)
				}
				log.Printf("✅ [music] 定时刷新完成: %d 首, 耗时 %v", len(m.indexer.Songs()), time.Since(start).Round(time.Millisecond))
			}
		}
	}
}

func (m *Module) watchDirsLoop(ctx context.Context, interval time.Duration) {
	defer m.refreshWg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("👁️ [music] watchDirsLoop 退出")
			return
		case <-ticker.C:
			changed, err := m.indexer.RefreshIfChanged()
			if err != nil {
				log.Printf("⚠️ [music] 增量刷新失败: %v", err)
				continue
			}
			if changed {
				_ = m.indexer.Save()
				log.Printf("✅ [music] 检测到目录变更并增量更新索引: %d 首", len(m.indexer.Songs()))
			}
		}
	}
}

func (m *Module) saveProgressLoop(ctx context.Context, interval time.Duration) {
	defer m.refreshWg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if p := m.getPlayer(); p != nil && p.CurrentState() == StatePlaying {
				p.SaveState()
			}
		}
	}
}
