package skill

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/music"
)

func TestMusicSkillAdaptsModuleAndHotReloads(t *testing.T) {
	sess, _, cmds, mu := newMockSession(t)
	cfg := music.MusicConfig{
		Enabled: false,
		HTTP:    music.HTTPConfig{Port: 0},
	}
	ms := NewMusicSkill(cfg, sess)
	if ms.Name() != "music" {
		t.Fatalf("unexpected name: %q", ms.Name())
	}
	if ms.Status().Enabled {
		t.Fatal("expected disabled status initially")
	}

	// Verify disabled skill ignores events safely.
	raw := json.RawMessage(`"Playing"`)
	if handled, err := ms.OnEvent(context.Background(), sess, gateway.NewEvent("playing", &raw)); err != nil || handled {
		t.Fatalf("OnEvent disabled: handled=%v err=%v", handled, err)
	}

	// Enable via ReloadConfig using a temp dir and isolated temp state/index files.
	dir := t.TempDir()
	writeSkillWAV(t, filepath.Join(dir, "晴天.wav"), 16000, 16000*2)
	noWatch := 0.0
	enabledCfg := music.MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    music.HTTPConfig{Port: 18991},
		Search:  music.SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: music.HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: music.PlayerConfig{StatusPollSec: intPtr(0)},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := ms.ReloadMusicConfig(enabledCfg); err != nil {
		t.Fatalf("ReloadMusicConfig: %v", err)
	}
	defer func() { _ = ms.Shutdown() }()

	if !ms.Status().Enabled {
		t.Fatal("expected enabled status after reload")
	}
	ms.SetBaseURLForConnection("192.168.1.50")
	if !strings.Contains(ms.Status().BaseURL, "192.168.1.50:18991") {
		t.Fatalf("expected updated base url, got %q", ms.Status().BaseURL)
	}

	// Wave 20: natural-language "播放晴天" bypasses Layer-0 reflex and is dispatched via Eino MusicPlugin (PlaySong).
	line := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"播放晴天"}]}}`
	payload, _ := json.Marshal(map[string]string{"NewLine": line})
	rawInstr := json.RawMessage(payload)
	if handled, err := ms.OnEvent(ctx, sess, gateway.NewEvent("instruction", &rawInstr)); err != nil || handled {
		t.Fatalf("expected OnEvent reflex pass-through for 播放晴天, handled=%v err=%v", handled, err)
	}
	waitIdx := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitIdx) && ms.Status().IndexedCount < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	if started, summary := ms.PlaySong("晴天", ""); !started {
		t.Fatalf("PlaySong(晴天) failed: %s", summary)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*cmds)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	gotCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	if len(gotCmds) == 0 || gotCmds[0] != "run_shell" {
		t.Fatalf("expected music skill to invoke device run_shell RPC, got %v", gotCmds)
	}
}

func intPtr(v int) *int { return &v }

func TestMusicSkillFullVoiceControlSet(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "周杰伦")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSkillWAV(t, filepath.Join(sub, "晴天.wav"), 16000, 16000*2*3)
	writeSkillWAV(t, filepath.Join(sub, "稻香.wav"), 16000, 16000*2*3)

	sess, scripts, cmds, mu := newMockSession(t)
	noWatch := 0.0
	cfg := music.MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    music.HTTPConfig{Port: 18994, BaseURL: "http://127.0.0.1:18994"},
		Search:  music.SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: music.HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Commands: music.CommandsConfig{
			AbortXiaoAIOnPlay: boolPtr(false),
		},
		Player: music.PlayerConfig{StatusPollSec: intPtr(0)},
	}
	ms := NewMusicSkill(cfg, sess)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = ms.Shutdown() }()

	// Wait for background initial index refresh.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ms.Status().IndexedCount == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if ms.Status().IndexedCount != 2 {
		t.Fatalf("expected 2 indexed songs, got %d", ms.Status().IndexedCount)
	}

	sendInstr := func(text string) {
		t.Helper()
		line := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"` + text + `"}]}}`
		payload, _ := json.Marshal(map[string]string{"NewLine": line})
		raw := json.RawMessage(payload)
		if _, err := ms.OnEvent(ctx, sess, gateway.NewEvent("instruction", &raw)); err != nil {
			t.Fatalf("OnEvent(%q): %v", text, err)
		}
	}
	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		dl := time.Now().Add(3 * time.Second)
		for time.Now().Before(dl) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		mu.Lock()
		got := append([]string(nil), *scripts...)
		mu.Unlock()
		t.Fatalf("timed out waiting for %s; scripts=%v cmds=%v", desc, got, *cmds)
	}
	hasScript := func(substr string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range *scripts {
			if strings.Contains(s, substr) {
				return true
			}
		}
		return false
	}

	// 1. 播放 (pinyin initials "qt" hits "晴天") via Eino PlaySong
	if ok, msg := ms.PlaySong("qt", ""); !ok {
		t.Fatalf("PlaySong(qt) failed: %s", msg)
	}
	waitFor("play qt", func() bool { return ms.Status().Playing && hasScript("player_play_url") })

	// 2. 暂停 (Layer-0 exact reflex)
	sendInstr("暂停")
	waitFor("pause", func() bool { return ms.Status().Paused })

	// 3. 继续 (Layer-0 exact reflex)
	sendInstr("继续")
	waitFor("resume", func() bool { return ms.Status().Playing && hasScript("mphelper play") })

	// 4. 播放歌曲队列验证切歌 (play song + mode switches)
	if ok, msg := ms.PlaySong("晴天", ""); !ok {
		t.Fatalf("PlaySong(晴天) failed: %s", msg)
	}
	waitFor("play qingtian", func() bool { return ms.Status().Playing })

	// 5. 下一首 (Layer-0 exact reflex)
	sendInstr("下一首")
	time.Sleep(80 * time.Millisecond)

	// 6. 上一首 (Layer-0 exact reflex)
	sendInstr("上一首")
	time.Sleep(80 * time.Millisecond)

	// 7. 单曲循环
	ms.Control("mode_repeat_one", nil)
	waitFor("repeat_one", func() bool { return ms.Status().Mode == "repeat_one" })

	// 8. 列表循环
	ms.Control("mode_repeat_all", nil)
	waitFor("repeat_all", func() bool { return ms.Status().Mode == "repeat_all" })

	// 9. 随机
	ms.Control("mode_shuffle", nil)
	waitFor("shuffle", func() bool { return ms.Status().Mode == "shuffle" })

	// 10. 音量控制 (absolute + relative fallback volume_up/volume_down)
	vol := 50
	ms.Control("volume_set", &vol)
	waitFor("volume_set 50", func() bool { return hasScript("mphelper volume_set 50") })
	sendInstr("大点声")
	waitFor("volume_up", func() bool { return hasScript("mphelper volume_up") })
	sendInstr("小点声")
	waitFor("volume_down", func() bool { return hasScript("mphelper volume_down") })

	// 11. 停止 (Layer-0 exact reflex)
	sendInstr("停止播放")
	waitFor("stop", func() bool { return !ms.Status().Playing && ms.Status().CurrentSong == "" })
}

func boolPtr(v bool) *bool { return &v }

func writeSkillWAV(t *testing.T, path string, sampleRate, dataLen uint32) {
	t.Helper()
	var buf []byte
	byteRate := sampleRate * 2
	buf = append(buf, "RIFF"...)
	buf = binary.LittleEndian.AppendUint32(buf, 36+dataLen)
	buf = append(buf, "WAVE"...)
	buf = append(buf, "fmt "...)
	buf = binary.LittleEndian.AppendUint32(buf, 16)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint32(buf, sampleRate)
	buf = binary.LittleEndian.AppendUint32(buf, byteRate)
	buf = binary.LittleEndian.AppendUint16(buf, 2)
	buf = binary.LittleEndian.AppendUint16(buf, 16)
	buf = append(buf, "data"...)
	buf = binary.LittleEndian.AppendUint32(buf, dataLen)
	buf = append(buf, make([]byte, dataLen)...)
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMusicSkillReloadConfigFailureConsistency(t *testing.T) {
	dir := t.TempDir()
	noWatch := 0.0
	baseCfg := music.MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    music.HTTPConfig{Port: 0},
		Search:  music.SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: music.HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: music.PlayerConfig{StatusPollSec: intPtr(0)},
	}

	sess, _, _, _ := newMockSession(t)
	ms := NewMusicSkill(baseCfg, sess)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = ms.Shutdown() }()

	// 1. Pre-validation error leaves existing running module untouched.
	badPort := baseCfg
	badPort.HTTP.Port = 70000
	if err := ms.ReloadMusicConfig(badPort); err == nil {
		t.Fatal("expected validation error for invalid port")
	}
	if !ms.Status().Enabled || ms.mod == nil {
		t.Fatal("expected running module kept intact on validation failure")
	}

	// 2. Start failure after stopping oldMod clears s.mod so no dead/closed-DB reference remains.
	ms.mu.Lock()
	ms.startFn = func(_ *music.Module, _ context.Context) error {
		return errors.New("simulated start failure")
	}
	ms.mu.Unlock()

	nextCfg := baseCfg
	nextCfg.Search.MaxResults = 42
	if err := ms.ReloadConfig(&gateway.Config{Music: nextCfg}); err == nil {
		t.Fatal("expected reload error when Start fails")
	}
	ms.mu.RLock()
	modAfterFail := ms.mod
	ms.mu.RUnlock()
	if modAfterFail != nil || ms.Status().Enabled {
		t.Fatalf("expected cleared module reference after failed reload, mod=%v status=%+v", modAfterFail, ms.Status())
	}
	// Calling OnEvent/Shutdown after failed reload must be safe no-ops.
	if handled, err := ms.OnEvent(ctx, sess, gateway.NewEvent("playing", nil)); err != nil || handled {
		t.Fatalf("expected safe no-op OnEvent after failed reload, got handled=%v err=%v", handled, err)
	}
	if err := ms.Shutdown(); err != nil {
		t.Fatalf("Shutdown after failed reload: %v", err)
	}

	// 3. Retrying the same config once Start succeeds recovers cleanly.
	ms.mu.Lock()
	ms.startFn = nil
	ms.mu.Unlock()
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("restart context: %v", err)
	}
	if err := ms.ReloadMusicConfig(nextCfg); err != nil {
		t.Fatalf("recovery ReloadMusicConfig: %v", err)
	}
	if !ms.Status().Enabled || ms.mod == nil {
		t.Fatalf("expected recovered enabled module, status=%+v", ms.Status())
	}
}

func TestMusicSkillClosesWakeWindowAndSuppressesExtend(t *testing.T) {
	sess, _, _, _ := newMockSession(t)
	dir := t.TempDir()
	noWatch := 0.0
	cfg := music.MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    music.HTTPConfig{Port: 18997},
		Search:  music.SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: music.HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: music.PlayerConfig{StatusPollSec: intPtr(0)},
	}
	ms := NewMusicSkill(cfg, sess)
	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:       true,
		BaseURL:       "http://127.0.0.1:1",
		WakeWindowSec: 8,
		SampleRate:    16000,
	}, "", nil)
	ms.SetOnDialogClose(asr.CloseWakeWindow)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = ms.Shutdown() }()

	// Open wake window as if user said "小智小智", then send a missing-episode play command.
	if _, err := asr.OnEvent(ctx, sess, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("kws OnEvent: %v", err)
	}
	asr.vadMu.Lock()
	if asr.wakeUntil.IsZero() {
		asr.vadMu.Unlock()
		t.Fatal("expected wake window opened after kws")
	}
	asr.vadMu.Unlock()

	started, summary := ms.PlayStory("神奇校车", 2, false)
	if started {
		t.Fatalf("expected missing episode PlayStory to return started=false, summary=%q", summary)
	}
	asr.CloseWakeWindow()

	// Wake window must be closed immediately AND stay closed even if ExtendWakeWindow runs afterwards.
	asr.ExtendWakeWindow()
	asr.vadMu.Lock()
	closed := asr.wakeUntil.IsZero()
	asr.vadMu.Unlock()
	if !closed {
		t.Fatal("expected wake window closed immediately and ExtendWakeWindow suppressed after MusicSkill handled instruction")
	}
}
