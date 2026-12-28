package skill

import (
	"context"
	"encoding/json"
	"net/http"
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
	for _, cmd := range []string{"暂停", "暂停播放", "继续", "继续播放", "停止", "停止播放", "下一首", "上一首", "下一曲", "上一曲", "下一集", "上一集", "换一首", "换一个", "换个版本", "不是这首", "不是这个", "大点声", "小点声", "声音大一点", "声音小一点"} {
		if !IsExactReflexCommand(cmd) {
			t.Fatalf("expected IsExactReflexCommand(%q) = true", cmd)
		}
	}
	// When no music session is active, "换一首"/"换一个" must pass through to Eino.
	if handled, err := ms.OnEvent(ctx, sess, makeEv("换一个")); err != nil || handled {
		t.Fatalf("expected 换一个 passed through when no session active, got handled=%v err=%v", handled, err)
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
	handled, err = ms.OnEvent(ctx, sess, makeEv("换一首"))
	if err != nil || !handled {
		t.Fatalf("expected reflex layer to handle exact 换一首, got handled=%v err=%v", handled, err)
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

type clarifyFakeLLM struct {
	fakeLLM
	fallback bool
}

func (f *clarifyFakeLLM) LastTurnFallback(string) bool { return f.fallback }

func TestChatSkillClarifyLoopCapAndFollowUpPropagation(t *testing.T) {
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

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:       true,
		WakeWindowSec: 8,
		SampleRate:    16000,
	}, "", http.DefaultClient)
	kws := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智"}`)
	_, _ = asr.OnEvent(context.Background(), sess, gateway.NewEvent("kws", &kws))

	llm := &clarifyFakeLLM{fakeLLM: fakeLLM{chunks: []string{"能再说一遍吗？"}}}
	chat := NewChatSkill(cfg, llm, "m")
	chat.SetOnReplyFinished(asr.ExtendWakeWindow)
	chat.SetOnClarifyReply(asr.ExtendWakeWindowForClarify)
	chat.SetOnDialogExit(asr.CloseWakeWindow)

	// Turn 1 clarifying question -> extends once, keeps dialog open (no finish_dialog).
	if err := chat.HandleTextForSpeakerWithFollowUp(context.Background(), sess, "mom", "嗯啊", false); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if llm.lastReq.IsFollowUp {
		t.Fatal("expected turn 1 ChatRequest.IsFollowUp=false")
	}
	asr.vadMu.Lock()
	openAfterT1 := !asr.wakeUntil.IsZero() && asr.inFollowUp && asr.clarifyExtendUsed == 1
	asr.vadMu.Unlock()
	if !openAfterT1 {
		t.Fatal("expected wake window extended once and inFollowUp=true after Turn 1 clarify")
	}

	// Turn 2 (follow-up) clarifying question -> rejected, closes wake window & calls finish_dialog.
	if err := chat.HandleTextForSpeakerWithFollowUp(context.Background(), sess, "mom", "西湖挺好看的", true); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !llm.lastReq.IsFollowUp {
		t.Fatal("expected turn 2 ChatRequest.IsFollowUp=true")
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
	asr.vadMu.Lock()
	closedAfterT2 := asr.wakeUntil.IsZero() && asr.suppressExtend
	asr.vadMu.Unlock()
	mu.Lock()
	gotFinish := finishDialogCalls
	mu.Unlock()
	if !closedAfterT2 || gotFinish != 1 {
		t.Fatalf("expected closed=true finish_dialog=1 after Turn 2 clarify, got closed=%v finish=%d", closedAfterT2, gotFinish)
	}

	// Fresh wake with fallbackTriggered=true (even without trailing question mark) also counts against limit.
	_, _ = asr.OnEvent(context.Background(), sess, gateway.NewEvent("kws", &kws))
	llm.chunks = []string{"抱歉，没听清。"}
	llm.fallback = true
	if err := chat.HandleTextForSpeakerWithFollowUp(context.Background(), sess, "mom", "嗯", false); err != nil {
		t.Fatalf("turn 3 fallback: %v", err)
	}
	if err := chat.HandleTextForSpeakerWithFollowUp(context.Background(), sess, "mom", "呃", true); err != nil {
		t.Fatalf("turn 4 fallback: %v", err)
	}
	asr.vadMu.Lock()
	closedAfterT4 := asr.wakeUntil.IsZero() && asr.suppressExtend
	asr.vadMu.Unlock()
	if !closedAfterT4 {
		t.Fatal("expected wake window closed after second fallback reply")
	}
}
