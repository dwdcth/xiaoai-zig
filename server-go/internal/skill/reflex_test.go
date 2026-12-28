package skill

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/music"
)

func TestMusicSkillExactReflexOnlyAndNaturalLanguagePassesThrough(t *testing.T) {
	dir := t.TempDir()
	writeSkillWAV(t, filepath.Join(dir, "晴天.wav"), 16000, 16000*2)
	noWatch := 0.0
	sess, _, _, _ := newMockSession(t)
	cfg := music.MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    music.HTTPConfig{Port: 18998},
		Search:  music.SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: music.HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Commands: music.CommandsConfig{AbortXiaoAIOnPlay: boolPtr(false)},
		Player:   music.PlayerConfig{StatusPollSec: intPtr(0)},
	}
	ms := NewMusicSkill(cfg, sess)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ms.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ms.Shutdown() }()

	makeEv := func(text string) gateway.Event {
		line := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"` + text + `"}]}}`
		payload, _ := json.Marshal(map[string]string{"NewLine": line})
		raw := json.RawMessage(payload)
		return gateway.NewEvent("instruction", &raw)
	}

	// Natural-language music/query utterances MUST return handled=false to reach Eino.
	for _, q := range []string{
		"播放的什么歌？",
		"放的啥歌",
		"播放凤凰传奇的歌",
		"不要播放周杰伦",
		"声音太大了调到30",
	} {
		handled, err := ms.OnEvent(ctx, sess, makeEv(q))
		if err != nil || handled {
			t.Fatalf("expected reflex layer to pass through %q, got handled=%v err=%v", q, handled, err)
		}
	}

	// Zero-ambiguity short physical commands MUST match IsExactReflexCommand,
	// and execute cleanly via OnEvent when a playback session is active.
	for _, cmd := range []string{"暂停", "暂停播放", "继续", "继续播放", "停止", "停止播放", "下一首", "上一首", "下一曲", "上一曲", "下一集", "上一集", "大点声", "小点声", "声音大一点", "声音小一点"} {
		if !IsExactReflexCommand(cmd) {
			t.Fatalf("expected IsExactReflexCommand(%q) = true", cmd)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && ms.Status().IndexedCount < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	_, _ = ms.ExecuteText("播放晴天")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !ms.Status().Playing {
		time.Sleep(15 * time.Millisecond)
	}
	handled, err := ms.OnEvent(ctx, sess, makeEv("下一首"))
	if err != nil || !handled {
		t.Fatalf("expected reflex layer to handle exact 下一首, got handled=%v err=%v", handled, err)
	}
	handled, err = ms.OnEvent(ctx, sess, makeEv("声音大一点"))
	if err != nil || !handled {
		t.Fatalf("expected reflex layer to handle exact 声音大一点, got handled=%v err=%v", handled, err)
	}
}

func TestChatSkillSilentOKClosesDialogWithoutTTS(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = nil
	cfg.ReplyPrefix = ""
	var mu sync.Mutex
	var ttsCalls int
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := device.NewSession(mgr)
	rpc.Init(func(req gateway.Request) error {
		var script string
		if req.Payload != nil {
			_ = json.Unmarshal(*req.Payload, &script)
		}
		if strings.Contains(script, "tts_play.sh") {
			mu.Lock()
			ttsCalls++
			mu.Unlock()
		}
		go func() {
			res := json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
			rpc.OnResponse(gateway.Response{ID: req.ID, Data: &res})
		}()
		return nil
	})

	llm := &fakeLLM{chunks: []string{"[SILENT_OK]"}}
	chat := NewChatSkill(cfg, llm, "m")
	exitCalled := false
	replyFinished := false
	chat.SetOnDialogExit(func() { exitCalled = true })
	chat.SetOnReplyFinished(func() { replyFinished = true })

	if err := chat.HandleText(context.Background(), sess, "播放凤凰传奇的歌"); err != nil {
		t.Fatalf("HandleText: %v", err)
	}
	mu.Lock()
	gotTTS := ttsCalls
	mu.Unlock()
	if gotTTS != 0 {
		t.Fatalf("expected 0 TTS calls for [SILENT_OK], got %d", gotTTS)
	}
	if !exitCalled || replyFinished {
		t.Fatalf("expected onDialogExit=true and onReplyFinished=false, got exit=%v reply=%v", exitCalled, replyFinished)
	}
}

type closeDialogFakeLLM struct {
	fakeLLM
	closeDialog bool
	notified    int
}

func (f *closeDialogFakeLLM) NotifyTurnFinished(_ context.Context, _, _ string, _ bool) bool {
	f.notified++
	return f.closeDialog
}

func TestChatSkillCloseDialogWhenOnTurnEndResumesPlayback(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = nil
	cfg.ReplyPrefix = ""
	var mu sync.Mutex
	var finishDialogCalls int
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := device.NewSession(mgr)
	rpc.Init(func(req gateway.Request) error {
		if req.Command == "finish_dialog" {
			mu.Lock()
			finishDialogCalls++
			mu.Unlock()
		}
		go func() {
			res := json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
			rpc.OnResponse(gateway.Response{ID: req.ID, Data: &res})
		}()
		return nil
	})

	llm := &closeDialogFakeLLM{
		fakeLLM:     fakeLLM{chunks: []string{"正在放凤凰传奇的《月亮之上》。"}},
		closeDialog: true,
	}
	chat := NewChatSkill(cfg, llm, "m")
	exitCalled := false
	replyFinished := false
	chat.SetOnDialogExit(func() { exitCalled = true })
	chat.SetOnReplyFinished(func() { replyFinished = true })

	if err := chat.HandleText(context.Background(), sess, "播放的什么歌？"); err != nil {
		t.Fatalf("HandleText: %v", err)
	}
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := finishDialogCalls
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotFinish := finishDialogCalls
	mu.Unlock()
	if llm.notified != 1 || !exitCalled || replyFinished || gotFinish != 1 {
		t.Fatalf("expected notified=1 exit=true replyFinished=false finish_dialog=1, got notified=%d exit=%v reply=%v finish=%d",
			llm.notified, exitCalled, replyFinished, gotFinish)
	}
}
