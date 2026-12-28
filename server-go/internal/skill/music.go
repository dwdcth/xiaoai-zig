package skill

import (
	"context"
	"encoding/json"
	"log"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/music"
)

// sessionDeviceAdapter bridges *device.Session to music.Device so internal/music stays decoupled from internal/device.
type sessionDeviceAdapter struct {
	sess *device.Session
}

func (a sessionDeviceAdapter) RunShell(script string, timeoutMs uint64) (stdout, stderr string, exitCode int, err error) {
	if a.sess == nil {
		return "", "", -1, context.Canceled
	}
	res, err := a.sess.RunShell(script, timeoutMs)
	if err != nil {
		return "", "", -1, err
	}
	if res == nil {
		return "", "", 0, nil
	}
	return res.Stdout, res.Stderr, res.ExitCode, nil
}

func (a sessionDeviceAdapter) StopTTS() error {
	if a.sess == nil {
		return nil
	}
	return a.sess.StopTTS()
}

func (a sessionDeviceAdapter) AbortXiaoAI() error {
	if a.sess == nil {
		return nil
	}
	return a.sess.AbortXiaoAI()
}

func (a sessionDeviceAdapter) PlayWaitCue(kind, fallbackText string) error {
	if a.sess == nil {
		return context.Canceled
	}
	return a.sess.PlayWaitCueContext(context.Background(), kind, fallbackText)
}

// MusicSkill adapts internal/music.Module to the Skill interface.
// Playback queues, TTS feedback, and device status polling all run over device.Session RPC.
type MusicSkill struct {
	mu       sync.RWMutex
	reloadMu sync.Mutex
	cfg      music.MusicConfig
	mod      *music.Module
	sess     *device.Session
	baseCtx  context.Context
	baseDir  string
	lastHost      string
	startFn       func(mod *music.Module, ctx context.Context) error
	onDialogClose func()
}

// NewMusicSkill creates a MusicSkill bound to initial config cfg and device session sess.
func NewMusicSkill(cfg music.MusicConfig, sess *device.Session) *MusicSkill {
	cfg.ApplyDefaults()
	s := &MusicSkill{
		cfg:  cfg,
		sess: sess,
	}
	if cfg.Enabled {
		mod := music.New(&cfg)
		if sess != nil {
			mod.SetDevice(sessionDeviceAdapter{sess: sess})
			mod.SetAISpeakingChecker(sess.AISpeaking)
		}
		mod.SetOnCommandDone(s.handleCommandDone)
		s.mod = mod
	}
	return s
}

// SetOnDialogClose registers a callback (typically ASRSkill.CloseWakeWindow) invoked when
// a single-shot music command is accepted and again after execution finishes.
func (s *MusicSkill) SetOnDialogClose(fn func()) {
	s.mu.Lock()
	s.onDialogClose = fn
	s.mu.Unlock()
}

func (s *MusicSkill) notifyDialogClose() {
	s.mu.RLock()
	fn := s.onDialogClose
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (s *MusicSkill) finishDialogAsync(sess *device.Session) {
	if sess == nil {
		return
	}
	go func(target *device.Session) {
		if err := target.FinishDialog(); err != nil {
			log.Printf("⚠️ [music] finish_dialog failed: %v", err)
		}
	}(sess)
}

func (s *MusicSkill) handleCommandDone() {
	s.mu.RLock()
	sess := s.sess
	fn := s.onDialogClose
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
	s.finishDialogAsync(sess)
}

// Name returns "music".
func (s *MusicSkill) Name() string { return "music" }

// Priority returns 10 so music control commands run before weather and chat.
func (s *MusicSkill) Priority() int { return 10 }

// SetConfigBaseDir configures the base directory used to resolve relative music index/history/db paths on ReloadConfig.
func (s *MusicSkill) SetConfigBaseDir(dir string) {
	s.mu.Lock()
	s.baseDir = dir
	s.mu.Unlock()
}

// SetQueueStore injects a custom QueueStore into the underlying music module (when enabled).
func (s *MusicSkill) SetQueueStore(qs music.QueueStore) {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod != nil {
		mod.SetQueueStore(qs)
	}
}

// Start starts the underlying music module (HTTP file server, indexer, poll loop) if enabled.
func (s *MusicSkill) Start(ctx context.Context) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	s.mu.Lock()
	s.baseCtx = ctx
	mod := s.mod
	host := s.lastHost
	startFn := s.startFn
	s.mu.Unlock()

	if mod == nil {
		return nil
	}
	if host != "" {
		mod.SetBaseURLForConnection(host)
	}
	if startFn != nil {
		return startFn(mod, ctx)
	}
	return mod.Start(ctx)
}

// Shutdown cleanly stops the underlying music module (HTTP server and background loops).
func (s *MusicSkill) Shutdown() error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	s.mu.Lock()
	mod := s.mod
	s.mod = nil
	s.mu.Unlock()
	if mod == nil {
		return nil
	}
	return mod.Stop()
}

// SetBaseURLForConnection updates the file server's advertised base URL to match the speaker's connect host.
func (s *MusicSkill) SetBaseURLForConnection(host string) {
	s.mu.Lock()
	s.lastHost = host
	mod := s.mod
	s.mu.Unlock()
	if mod != nil {
		mod.SetBaseURLForConnection(host)
	}
}

// ReloadConfig implements ConfigReloadSkill using cfg.Music resolved against the configured base directory.
func (s *MusicSkill) ReloadConfig(cfg *gateway.Config) error {
	if cfg == nil {
		return nil
	}
	s.mu.RLock()
	baseDir := s.baseDir
	s.mu.RUnlock()

	musicCfg := cfg.Music
	resolveRelativeMusicPaths(&musicCfg, baseDir)
	return s.ReloadMusicConfig(musicCfg)
}

// ReloadMusicConfig hot-reloads the music module when cfg changes.
// Configuration is validated and the next module constructed before stopping the old module;
// if starting the replacement fails, the partial module is stopped and s.mod is cleared to nil
// so no dead/closed-DB reference remains active.
func (s *MusicSkill) ReloadMusicConfig(cfg music.MusicConfig) error {
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return err
	}

	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	s.mu.RLock()
	if reflect.DeepEqual(s.cfg, cfg) && (!cfg.Enabled || s.mod != nil) {
		s.mu.RUnlock()
		return nil
	}
	oldMod := s.mod
	baseCtx := s.baseCtx
	sess := s.sess
	host := s.lastHost
	startFn := s.startFn
	s.mu.RUnlock()

	var nextMod *music.Module
	if cfg.Enabled {
		nextMod = music.New(&cfg)
		if sess != nil {
			nextMod.SetDevice(sessionDeviceAdapter{sess: sess})
			nextMod.SetAISpeakingChecker(sess.AISpeaking)
		}
		nextMod.SetOnCommandDone(s.handleCommandDone)
		if host != "" {
			nextMod.SetBaseURLForConnection(host)
		}
	}

	if oldMod != nil {
		if err := oldMod.Stop(); err != nil {
			log.Printf("⚠️ [music] stop during reload: %v", err)
		}
	}

	if nextMod != nil && baseCtx != nil {
		var err error
		if startFn != nil {
			err = startFn(nextMod, baseCtx)
		} else {
			err = nextMod.Start(baseCtx)
		}
		if err != nil {
			_ = nextMod.Stop()
			s.mu.Lock()
			s.cfg = music.MusicConfig{}
			s.mod = nil
			s.mu.Unlock()
			log.Printf("⚠️ [music] reload start failed; cleared active module reference: %v", err)
			return err
		}
	}

	s.mu.Lock()
	s.cfg = cfg
	s.mod = nextMod
	s.mu.Unlock()
	return nil
}

func resolveRelativeMusicPaths(cfg *music.MusicConfig, baseDir string) {
	if cfg == nil || baseDir == "" {
		return
	}
	resolve := func(p *string) {
		if *p == "" || *p == ":memory:" || filepath.IsAbs(*p) {
			return
		}
		*p = filepath.Join(baseDir, *p)
	}
	resolve(&cfg.Search.IndexFile)
	resolve(&cfg.History.File)
	resolve(&cfg.History.MusicFile)
	resolve(&cfg.History.FavoritesFile)
	resolve(&cfg.History.StateDB)
}

// Status returns a snapshot of the music module state for admin APIs.
func (s *MusicSkill) Status() music.Status {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return music.Status{Enabled: false}
	}
	return mod.Status()
}

// PlaybackStatusSummary returns a synchronous status summary of current or last playback
// without entering the deferred AISpeaking execution queue.
func (s *MusicSkill) PlaybackStatusSummary() string {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return "status=disabled 音乐模块未启用"
	}
	_, detail := mod.DescribePlayback()
	return detail
}

// PlaySong invokes typed single-track playback for Eino MusicPlugin.
func (s *MusicSkill) PlaySong(query, artist string) (bool, string) {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return false, "音乐模块未启用"
	}
	return mod.EinoPlaySong(query, artist)
}

// PlayArtist invokes typed artist playback for Eino MusicPlugin.
func (s *MusicSkill) PlayArtist(artist string) (bool, string) {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return false, "音乐模块未启用"
	}
	return mod.EinoPlayArtist(artist)
}

// PlayStory invokes typed story/episode playback for Eino MusicPlugin.
func (s *MusicSkill) PlayStory(series string, episode int, continueLast bool) (bool, string) {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return false, "音乐模块未启用"
	}
	return mod.EinoPlayStory(series, episode, continueLast)
}

// Control invokes typed player control actions for Eino MusicPlugin.
func (s *MusicSkill) Control(action string, volume *int) (bool, string) {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return false, "音乐模块未启用"
	}
	return mod.EinoControl(action, volume)
}

// LiveState returns a 0ms live playback status line for System Prompt injection.
func (s *MusicSkill) LiveState(recentPauseWindow time.Duration) string {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return ""
	}
	return mod.EinoLiveState(recentPauseWindow)
}

// WasPausedWithin reports whether playback entered pause within window.
func (s *MusicSkill) WasPausedWithin(window time.Duration) bool {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return false
	}
	return mod.WasPausedWithin(window)
}

// ResumeIfPaused resumes wake-paused playback cleanly after an informational turn finishes.
func (s *MusicSkill) ResumeIfPaused() bool {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod == nil {
		return false
	}
	return mod.ResumeIfPaused()
}

var exactReflexAlias = map[string]string{
	"暂停":    "暂停",
	"暂停播放":  "暂停",
	"继续":    "继续播放",
	"继续播放":  "继续播放",
	"停止":    "停止",
	"停止播放":  "停止",
	"下一首":   "下一首",
	"上一首":   "上一首",
	"下一曲":   "下一首",
	"上一曲":   "上一首",
	"下一集":   "下一集",
	"上一集":   "上一集",
	"换一首":   "换一首",
	"换一个":   "换一首",
	"换个版本":  "换一首",
	"不是这首":  "换一首",
	"不是这个":  "换一首",
	"大点声":   "声音大一点",
	"小点声":   "声音小一点",
	"声音大一点": "声音大一点",
	"声音小一点": "声音小一点",
}

func normalizeExactReflex(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// IsExactReflexCommand reports whether text (after trimming whitespace and punctuation)
// is 100% equal to one of the zero-ambiguity Layer-0 physical playback commands.
func IsExactReflexCommand(text string) bool {
	_, ok := exactReflexAlias[normalizeExactReflex(text)]
	return ok
}

// OnEvent handles "playing" telemetry and Layer-0 exact short physical reflex commands ONLY.
// Natural-language music queries ("播放凤凰传奇的歌", "播放的什么歌？", "不要播放周杰伦", etc.)
// always return handled=false so they flow into the Eino agent layer.
func (s *MusicSkill) OnEvent(_ context.Context, sess *device.Session, event gateway.Event) (bool, error) {
	s.mu.Lock()
	if sess != nil && sess != s.sess {
		s.sess = sess
		if s.mod != nil {
			s.mod.SetDevice(sessionDeviceAdapter{sess: sess})
			s.mod.SetAISpeakingChecker(sess.AISpeaking)
		}
	}
	mod := s.mod
	s.mu.Unlock()

	if mod == nil {
		return false, nil
	}
	if event.Event == "instruction" && event.Data != nil {
		ev := device.ParseInstructionEvent(*event.Data)
		norm := normalizeExactReflex(ev.Text)
		canonical, ok := exactReflexAlias[norm]
		if !ok {
			return false, nil
		}
		if (norm == "停止" || norm == "停止播放" || canonical == "换一首") && !mod.HasSession() {
			return false, nil
		}
		if canonical == "换一首" {
			mod.PostSwitchAlternative()
			s.notifyDialogClose()
			return true, nil
		}
		lineObj := map[string]any{
			"header": map[string]string{
				"namespace": "SpeechRecognizer",
				"name":      "RecognizeResult",
			},
			"payload": map[string]any{
				"is_final": true,
				"results":  []map[string]string{{"text": canonical}},
			},
		}
		lineBytes, _ := json.Marshal(lineObj)
		wrapBytes, _ := json.Marshal(map[string]string{"NewLine": string(lineBytes)})
		raw := json.RawMessage(wrapBytes)
		handled := mod.OnEvent("instruction", &raw)
		if handled {
			s.notifyDialogClose()
		}
		return handled, nil
	}
	handled := mod.OnEvent(event.Event, event.Data)
	return handled, nil
}

// Stop pauses/clears the active playback queue when the speaker disconnects, keeping the HTTP server alive.
func (s *MusicSkill) Stop() {
	s.mu.RLock()
	mod := s.mod
	s.mu.RUnlock()
	if mod != nil {
		mod.ResetPlayback()
	}
}

// ExecuteText dispatches a natural-language music command directly into the in-process MusicSkill module.
// When AI TTS is currently speaking (e.g. model emitted a filler phrase alongside music_control),
// execution is deferred asynchronously until AISpeaking drops + 150ms buffer so PlayURL never overlaps TTS
// and never deadlocks AgentProvider.runLoop waiting for streamAndPlay to exit.
func (s *MusicSkill) ExecuteText(text string) (bool, string) {
	s.mu.RLock()
	mod := s.mod
	sess := s.sess
	s.mu.RUnlock()
	if mod == nil {
		return false, "音乐模块未启用"
	}
	lineObj := map[string]any{
		"header": map[string]string{
			"namespace": "SpeechRecognizer",
			"name":      "RecognizeResult",
		},
		"payload": map[string]any{
			"is_final": true,
			"results": []map[string]string{
				{"text": text},
			},
		},
	}
	lineBytes, _ := json.Marshal(lineObj)
	wrapBytes, _ := json.Marshal(map[string]string{"NewLine": string(lineBytes)})
	raw := json.RawMessage(wrapBytes)

	if sess != nil && sess.AISpeaking() {
		s.notifyDialogClose()
		go func(target *device.Session, m *music.Module, payload json.RawMessage, cmd string) {
			deadline := time.Now().Add(10 * time.Second)
			for target.AISpeaking() && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
			}
			time.Sleep(150 * time.Millisecond)
			s.notifyDialogClose()
			if !m.OnEvent("instruction", &payload) {
				log.Printf("⚠️ [music] deferred ExecuteText unmatched: %q", cmd)
			}
		}(sess, mod, raw, text)
		return true, "已安排在语音播报完成后执行音乐指令：" + text
	}

	handled := mod.OnEvent("instruction", &raw)
	if !handled {
		return false, "未匹配到音乐操作：" + text
	}
	s.notifyDialogClose()
	return true, "已提交音乐指令：" + text
}
