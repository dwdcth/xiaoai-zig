package skill

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/music"
)

func makePCMFrame(samples int, amp int16) []byte {
	buf := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		v := amp
		if i%2 == 1 {
			v = -amp
		}
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func TestASRSkillVADTranscribeAndDispatch(t *testing.T) {
	var mu sync.Mutex
	var gotModel, gotLang, gotAuth string
	var gotWAVBytes []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		data, _ := io.ReadAll(f)

		mu.Lock()
		gotModel = r.FormValue("model")
		gotLang = r.FormValue("language")
		gotAuth = r.Header.Get("Authorization")
		gotWAVBytes = data
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "<|zh|><|NEUTRAL|><|Speech|>播放晴天。",
		})
	}))
	defer srv.Close()

	cfg := gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      240,
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      160,
		SampleRate:     16000,
		SpeakerID:      "kid",
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	if asr.Name() != "asr" || asr.Priority() != 5 {
		t.Fatalf("unexpected name/priority: %s/%d", asr.Name(), asr.Priority())
	}
	if strings.Join(asr.StreamTags(), ",") != "record" {
		t.Fatalf("unexpected stream tags: %v", asr.StreamTags())
	}

	var gotEvents []gateway.Event
	var evMu sync.Mutex
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		evMu.Lock()
		gotEvents = append(gotEvents, ev)
		evMu.Unlock()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	// 80ms frames (1280 samples @ 16kHz): 2 silent pre-roll + 3 active + 3 silent trailing
	silent := makePCMFrame(1280, 0)
	loud := makePCMFrame(1280, 4000) // RMS ~0.12 >> 0.02
	for _, f := range [][]byte{silent, silent, loud, loud, loud, silent, silent, silent} {
		if err := asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil)); err != nil {
			t.Fatalf("OnStream: %v", err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		evMu.Lock()
		n := len(gotEvents)
		evMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	evMu.Lock()
	defer evMu.Unlock()
	if len(gotEvents) != 1 {
		t.Fatalf("expected 1 dispatched event, got %d", len(gotEvents))
	}
	parsed := device.ParseInstructionEvent(*gotEvents[0].Data)
	if parsed.Text != "播放晴天。" || parsed.SpeakerID != "kid" {
		t.Fatalf("unexpected parsed instruction: %+v", parsed)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotModel != "sensevoice" || gotLang != "zh" || gotAuth != "Bearer test-key" {
		t.Fatalf("unexpected form/auth: model=%q lang=%q auth=%q", gotModel, gotLang, gotAuth)
	}
	if len(gotWAVBytes) <= 44 || string(gotWAVBytes[0:4]) != "RIFF" {
		t.Fatalf("expected valid WAV upload, got %d bytes", len(gotWAVBytes))
	}
	// Expect 2 pre-roll + 3 active + 3 trailing = 8 * 2560 = 20480 PCM bytes + 44 header
	wantLen := 44 + 8*2560
	if len(gotWAVBytes) != wantLen {
		t.Fatalf("unexpected WAV byte length: got %d, want %d", len(gotWAVBytes), wantLen)
	}
}

func TestCleanTranscriptFiltersTagsAndPunctuation(t *testing.T) {
	if got := cleanTranscript("<|zh|><|nospeech|><|BGM|> 。。。 "); got != "" {
		t.Fatalf("expected empty for tag+punct only, got %q", got)
	}
	if got := cleanTranscript("<|zh|><|HAPPY|>你好世界！"); got != "你好世界！" {
		t.Fatalf("unexpected cleaned text: %q", got)
	}
}

func TestASRSkillBargeInInterruptsAISpeakingAndTranscribes(t *testing.T) {
	var mu sync.Mutex
	var gotText string
	var bargeInCalls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "换个故事。",
		})
	}))
	defer srv.Close()

	cfg := gateway.ASRConfig{
		Enabled:             true,
		BaseURL:             srv.URL,
		Model:               "sensevoice",
		Language:            "zh",
		TimeoutSec:          5,
		RMSThreshold:        0.02,
		SilenceMs:           240,
		MinSpeechMs:         160,
		MaxUtteranceMs:      5000,
		PreRollMs:           160,
		SampleRate:          16000,
		SpeakerID:           "default",
		WakeWindowSec:       25,
		KwsSuppressMs:       0,
		BargeInEnabled:      true,
		BargeInRMSThreshold: 0.06,
		BargeInMinSpeechMs:  160,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	sess := device.NewSession(nil)
	sess.SetAISpeaking(true)

	asr.SetBargeInHandler(func(s *device.Session) {
		mu.Lock()
		bargeInCalls++
		mu.Unlock()
		s.SetAISpeaking(false)
	})
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		parsed := device.ParseInstructionEvent(*ev.Data)
		mu.Lock()
		gotText = parsed.Text
		mu.Unlock()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	// 80ms frames: soft echo (amp=1000, RMS ~0.03) must NOT barge in; loud user speech (amp=4000, RMS ~0.12) must.
	soft := makePCMFrame(1280, 1000)
	loud := makePCMFrame(1280, 4000)
	silent := makePCMFrame(1280, 0)

	for _, f := range [][]byte{soft, soft, loud} {
		if err := asr.OnStream(ctx, sess, gateway.NewStream("record", f, nil)); err != nil {
			t.Fatalf("OnStream: %v", err)
		}
	}
	mu.Lock()
	if bargeInCalls != 0 {
		mu.Unlock()
		t.Fatalf("expected no barge-in yet, got %d", bargeInCalls)
	}
	mu.Unlock()

	// Second loud frame reaches 160ms barge-in threshold -> triggers callback & clears AISpeaking.
	for _, f := range [][]byte{loud, loud, silent, silent, silent} {
		if err := asr.OnStream(ctx, sess, gateway.NewStream("record", f, nil)); err != nil {
			t.Fatalf("OnStream: %v", err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		txt := gotText
		mu.Unlock()
		if txt != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if bargeInCalls != 1 {
		t.Fatalf("expected 1 barge-in call, got %d", bargeInCalls)
	}
	if gotText != "换个故事。" {
		t.Fatalf("expected barge-in utterance transcribed, got %q", gotText)
	}
}

func TestASRSkillWakeWindowGatesIdleChatter(t *testing.T) {
	var mu sync.Mutex
	var calls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "你好。",
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex

	cfg := gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      240,
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      160,
		SampleRate:     16000,
		WakeWindowSec:  25,
		KwsSuppressMs:  0,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	asr.nowFunc = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	var gotEvents int
	var evMu sync.Mutex
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, _ gateway.Event) error {
		evMu.Lock()
		gotEvents++
		evMu.Unlock()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	loud := makePCMFrame(1280, 4000)
	silent := makePCMFrame(1280, 0)

	// Before kws, wake window is closed -> chatter must be ignored.
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if calls != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 ASR calls before wake window, got %d", calls)
	}
	mu.Unlock()

	// Open wake window via kws -> utterance is transcribed.
	if _, err := asr.OnEvent(ctx, nil, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		evMu.Lock()
		n := gotEvents
		evMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	evMu.Lock()
	if gotEvents != 1 {
		evMu.Unlock()
		t.Fatalf("expected 1 dispatched event inside wake window, got %d", gotEvents)
	}
	evMu.Unlock()

	// Advance clock past 25s -> wake window closes again.
	nowMu.Lock()
	now = now.Add(26 * time.Second)
	nowMu.Unlock()
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected chatter ignored after wake window expiry, got %d calls", calls)
	}
}

func TestASRSkillBargeInDoesNotDeadlockReadLoop(t *testing.T) {
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := device.NewSession(mgr)
	sess.Attach()

	stopSent := make(chan string, 1)
	rpc.Init(func(req gateway.Request) error {
		if req.Command == "stop_tts" {
			// Deliberately DO NOT reply inline: mimics the real WS read loop where
			// Response can only arrive after DispatchBinary returns.
			stopSent <- req.ID
		}
		return nil
	})

	chat := NewChatSkill(gateway.DefaultConfig(), &fakeLLM{chunks: []string{"你好"}}, "m")
	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:             true,
		BaseURL:             "http://127.0.0.1:1",
		RMSThreshold:        0.02,
		SilenceMs:           240,
		MinSpeechMs:         160,
		MaxUtteranceMs:      5000,
		PreRollMs:           160,
		SampleRate:          16000,
		KwsSuppressMs:       0,
		BargeInEnabled:      true,
		BargeInRMSThreshold: 0.06,
		BargeInMinSpeechMs:  160,
	}, "", http.DefaultClient)
	asr.SetBargeInHandler(chat.InterruptAsync)
	sess.SetAISpeaking(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	// Attach ASRSkill through handlers just like production MessageManager.ProcessMessages().
	handlers.SetStreamHandler(func(st gateway.Stream) error {
		return asr.OnStream(ctx, sess, st)
	})

	loud := makePCMFrame(1280, 4000) // 80ms frame; 2 frames = 160ms barge-in threshold
	raw := append([]byte{0x01}, loud...)
	start := time.Now()
	if err := handlers.DispatchBinary(raw); err != nil {
		t.Fatalf("DispatchBinary 1: %v", err)
	}
	if err := handlers.DispatchBinary(raw); err != nil {
		t.Fatalf("DispatchBinary 2: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("DispatchBinary blocked for %v (read-loop deadlock regression)", elapsed)
	}

	select {
	case reqID := <-stopSent:
		resp := gateway.SuccessResponse()
		resp.ID = reqID
		rpc.OnResponse(resp)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async stop_tts RPC")
	}
}

func TestASRSkillKwsSpeakerPropagationAndDynamicTail(t *testing.T) {
	var mu sync.Mutex
	var gotWAV []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseMultipartForm(8 << 20)
		f, _, _ := r.FormFile("file")
		defer f.Close()
		data, _ := io.ReadAll(f)
		mu.Lock()
		gotWAV = data
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "帮我关灯。"})
	}))
	defer srv.Close()

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      750, // Dynamic tail should cut to 480ms after >=600ms clean speech.
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      160,
		SampleRate:     16000,
		SpeakerID:      "default",
		KwsSuppressMs:  0,
	}, "", srv.Client())

	gotSpeaker := make(chan string, 1)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		parsed := device.ParseInstructionEvent(*ev.Data)
		gotSpeaker <- parsed.SpeakerID
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	kwsData := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智","speaker_id":"mom","speaker_group":"adult_female"}`)
	if _, err := asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kwsData)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}

	// 16 x 80ms loud (1280ms >= 1200ms, RMS ~0.12 >> 0.05) + 7 x 80ms quiet (560ms >= 500ms fast tail, < 750ms base).
	loud := makePCMFrame(1280, 4000)
	silent := makePCMFrame(1280, 0)
	frames := make([][]byte, 0, 23)
	for i := 0; i < 16; i++ {
		frames = append(frames, loud)
	}
	for i := 0; i < 7; i++ {
		frames = append(frames, silent)
	}
	for _, f := range frames {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}

	select {
	case spk := <-gotSpeaker:
		if spk != "mom" {
			t.Fatalf("expected speaker_id mom from kws event, got %q", spk)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected dynamic tail silence (480ms) to emit utterance before 750ms")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotWAV) <= 44 || string(gotWAV[:4]) != "RIFF" {
		t.Fatalf("expected valid WAV from pooled multipart writer, got %d bytes", len(gotWAV))
	}
}

func TestPCMRingAndNPUBucket(t *testing.T) {
	var r pcmRing
	r.ensureCap(6)
	r.write([]byte{1, 2, 3, 4})
	r.write([]byte{5, 6, 7, 8}) // wraps around -> [3,4,5,6,7,8]
	got := r.dumpTo(nil)
	want := []byte{3, 4, 5, 6, 7, 8}
	if len(got) != len(want) {
		t.Fatalf("ring len=%d want=%d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ring[%d]=%d want=%d (%v)", i, got[i], want[i], got)
		}
	}

	p5, b5 := padPCMForNPUBucket(make([]byte, 32000), 16000)
	if b5 != "5s" || len(p5) != 5*32000 {
		t.Fatalf("expected 5s bucket (160000B), got %s (%dB)", b5, len(p5))
	}
	p10, b10 := padPCMForNPUBucket(make([]byte, 6*32000), 16000)
	if b10 != "10s" || len(p10) != 10*32000 {
		t.Fatalf("expected 10s bucket (320000B), got %s (%dB)", b10, len(p10))
	}
	pCPU, bCPU := padPCMForNPUBucket(make([]byte, 12*32000), 16000)
	if bCPU != "cpu" || len(pCPU) != 12*32000 {
		t.Fatalf("expected cpu fallback untouched, got %s (%dB)", bCPU, len(pCPU))
	}
}

func TestASRSkillBargeInSurvivesLaggingPlayingAndEmitsWhileAISpeaking(t *testing.T) {
	var mu sync.Mutex
	var gotText string
	var bargeInCalls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "停。"})
	}))
	defer srv.Close()

	cfg := gateway.ASRConfig{
		Enabled:             true,
		BaseURL:             srv.URL,
		Model:               "sensevoice",
		Language:            "zh",
		TimeoutSec:          5,
		RMSThreshold:        0.02,
		SilenceMs:           240,
		MinSpeechMs:         250, // Deliberately > BargeInMinSpeechMs (240) to test short barge-in word emission.
		MaxUtteranceMs:      5000,
		PreRollMs:           160,
		SampleRate:          16000,
		SpeakerID:           "default",
		WakeWindowSec:       25,
		KwsSuppressMs:       0,
		BargeInEnabled:      true,
		BargeInRMSThreshold: 0.06,
		BargeInMinSpeechMs:  240,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	sess := device.NewSession(nil)
	sess.SetAISpeaking(true)
	// Simulate speaker still reporting "playing" after InterruptAsync clears AISpeaking.
	sess.UpdateStatus(`"Playing"`)

	asr.SetBargeInHandler(func(_ *device.Session) {
		mu.Lock()
		bargeInCalls++
		mu.Unlock()
		// Intentionally keep AISpeaking(true) to prove tail silence emission still works while stopping.
	})
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		parsed := device.ParseInstructionEvent(*ev.Data)
		mu.Lock()
		gotText = parsed.Text
		mu.Unlock()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	loud := makePCMFrame(1280, 4000) // 80ms frame
	silent := makePCMFrame(1280, 0)

	// 3 loud frames = 240ms -> triggers barge-in.
	for _, f := range [][]byte{loud, loud, loud} {
		if err := asr.OnStream(ctx, sess, gateway.NewStream("record", f, nil)); err != nil {
			t.Fatalf("OnStream loud: %v", err)
		}
	}

	// Lagging "Playing" status event must NOT wipe the in-flight barge-in utterance.
	playingData := json.RawMessage(`"Playing"`)
	if _, err := asr.OnEvent(ctx, sess, gateway.NewEvent("playing", &playingData)); err != nil {
		t.Fatalf("OnEvent playing: %v", err)
	}

	// Also verify switching AISpeaking(false) while sess.Status() is still "playing" preserves barge-in buffer.
	_ = asr.OnStream(ctx, sess, gateway.NewStream("record", silent, nil))
	sess.SetAISpeaking(false)
	_ = asr.OnStream(ctx, sess, gateway.NewStream("record", silent, nil))
	// Flip back or keep silence to hit 240ms silenceMs while AISpeaking=true -> test direct emission path first:
	sess.SetAISpeaking(true)
	_ = asr.OnStream(ctx, sess, gateway.NewStream("record", silent, nil))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		txt := gotText
		mu.Unlock()
		if txt != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if bargeInCalls != 1 {
		t.Fatalf("expected 1 barge-in call, got %d", bargeInCalls)
	}
	if gotText != "停。" {
		t.Fatalf("expected short barge-in utterance emitted, got %q", gotText)
	}
}

func TestASRSkillKwsSuppressUsesWallClock(t *testing.T) {
	var mu sync.Mutex
	var gotText string
	var gotBytes int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseMultipartForm(8 << 20)
		f, _, _ := r.FormFile("file")
		defer f.Close()
		data, _ := io.ReadAll(f)
		mu.Lock()
		gotBytes = len(data)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "给我讲个笑话。"})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	cfg := gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      240,
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  25,
		KwsSuppressMs:  600,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	asr.nowFunc = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		parsed := device.ParseInstructionEvent(*ev.Data)
		mu.Lock()
		gotText = parsed.Text
		mu.Unlock()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	if _, err := asr.OnEvent(ctx, nil, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}

	// Simulate LX06 suppressing uplink frames during local "我在" playback (~650ms with zero frames).
	advance(650 * time.Millisecond)

	// First spoken frame must NOT be swallowed by KwsSuppressMs.
	loud := makePCMFrame(1280, 4000) // 80ms = 2560B
	silent := makePCMFrame(1280, 0)
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent} {
		if err := asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil)); err != nil {
			t.Fatalf("OnStream: %v", err)
		}
		advance(80 * time.Millisecond)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		txt := gotText
		mu.Unlock()
		if txt != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotText != "给我讲个笑话。" {
		t.Fatalf("expected full utterance after wall-clock suppress elapsed, got %q", gotText)
	}
	wantLen := 44 + 6*2560
	if gotBytes != wantLen {
		t.Fatalf("expected all 6 frames (%dB WAV) preserved, got %dB", wantLen, gotBytes)
	}
}

func TestASRSkillHysteresisHoldsWeakMidSyllables(t *testing.T) {
	var mu sync.Mutex
	var gotBytes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseMultipartForm(8 << 20)
		f, _, _ := r.FormFile("file")
		defer f.Close()
		data, _ := io.ReadAll(f)
		mu.Lock()
		gotBytes = len(data)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "给我讲个笑话。"})
	}))
	defer srv.Close()

	cfg := gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.04, // onset >= 0.04, hold >= 0.022
		SilenceMs:      240,
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		KwsSuppressMs:  0,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	gotCh := make(chan string, 1)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	// RMS ~0.036 (amp=1180, 0.90x threshold): must NOT start speech (<0.04), held across mid-syllables (>=0.034).
	mid := makePCMFrame(1280, 1180)
	// RMS ~0.060 (amp=1966, 1.50x threshold): starts speech.
	loud := makePCMFrame(1280, 1966)
	silent := makePCMFrame(1280, 0)

	for _, f := range [][]byte{mid, mid, mid, mid} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	time.Sleep(50 * time.Millisecond)
	select {
	case txt := <-gotCh:
		t.Fatalf("mid-level frame below onset threshold must not trigger speech, got %q", txt)
	default:
	}

	// Onset (1 loud) + 3 mid-syllable frames (would have ended speech without hysteresis) + 1 loud + 3 silent = 8 frames.
	for _, f := range [][]byte{loud, mid, mid, mid, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	select {
	case txt := <-gotCh:
		if txt != "给我讲个笑话。" {
			t.Fatalf("unexpected transcript: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for single unbroken utterance")
	}

	mu.Lock()
	defer mu.Unlock()
	wantLen := 44 + 8*2560
	if gotBytes != wantLen {
		t.Fatalf("expected single 8-frame utterance (%dB WAV) held across weak mid-syllables, got %dB", wantLen, gotBytes)
	}
}

func TestASRSkillTrimsExcessTrailingSilence(t *testing.T) {
	var mu sync.Mutex
	var gotBytes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseMultipartForm(8 << 20)
		f, _, _ := r.FormFile("file")
		defer f.Close()
		data, _ := io.ReadAll(f)
		mu.Lock()
		gotBytes = len(data)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "测试裁剪。"})
	}))
	defer srv.Close()

	cfg := gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      480, // >=320 => excess trailing silence past 160ms is trimmed
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		KwsSuppressMs:  0,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	done := make(chan string, 1)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		done <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	loud := makePCMFrame(1280, 4000) // 80ms = 2560B
	silent := makePCMFrame(1280, 0)
	// 3 loud (240ms) + 6 silent (480ms) => trim 320ms => keep 240ms + 160ms = 400ms (5 frames = 12800B)
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trimmed ASR utterance")
	}

	mu.Lock()
	defer mu.Unlock()
	wantLen := 44 + 5*2560
	if gotBytes != wantLen {
		t.Fatalf("expected trimmed 5-frame WAV (%dB), got %dB", wantLen, gotBytes)
	}
}

func TestASRSkillExtendWakeWindowSuppressesPostTTSTail(t *testing.T) {
	var mu sync.Mutex
	var gotTexts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "正常语音。"})
	}))
	defer srv.Close()

	cfg := gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      240,
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		KwsSuppressMs:  0,
		WakeWindowSec:  15,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	now := time.Unix(1700000000, 0)
	asr.mu.Lock()
	asr.nowFunc = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	asr.mu.Unlock()

	done := make(chan string, 4)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		txt := device.ParseInstructionEvent(*ev.Data).Text
		mu.Lock()
		gotTexts = append(gotTexts, txt)
		mu.Unlock()
		done <- txt
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	loud := makePCMFrame(1280, 4000) // 80ms
	silent := makePCMFrame(1280, 0)

	// Immediately after AI reply finishes, post-TTS tail frames within 900ms must be dropped.
	asr.ExtendWakeWindow()
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	mu.Lock()
	if asr.inSpeech || len(asr.uttBuf) != 0 {
		mu.Unlock()
		t.Fatal("expected loud frames within 900ms of ExtendWakeWindow to be suppressed")
	}
	now = now.Add(950 * time.Millisecond)
	mu.Unlock()

	// After 950ms (> 900ms post-TTS tail window), normal speech (>=280ms follow-up min) must emit.
	for _, f := range [][]byte{loud, loud, loud, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for speech after post-TTS suppression window")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotTexts) != 1 || gotTexts[0] != "正常语音。" {
		t.Fatalf("expected exactly 1 utterance after suppress window, got %v", gotTexts)
	}
}

func TestASRSkillCloseWakeWindowStopsListeningUntilNextKws(t *testing.T) {
	var mu sync.Mutex
	var gotTexts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "唤醒后语音。"})
	}))
	defer srv.Close()

	cfg := gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "sensevoice",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      240,
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		KwsSuppressMs:  0,
		WakeWindowSec:  15,
	}

	asr := NewASRSkill(cfg, "", srv.Client())
	now := time.Unix(1700000000, 0)
	asr.mu.Lock()
	asr.nowFunc = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	asr.mu.Unlock()

	done := make(chan string, 2)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		txt := device.ParseInstructionEvent(*ev.Data).Text
		mu.Lock()
		gotTexts = append(gotTexts, txt)
		mu.Unlock()
		done <- txt
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	loud := makePCMFrame(1280, 4000)
	silent := makePCMFrame(1280, 0)

	// Open wake window, then explicitly close it.
	asr.ExtendWakeWindow()
	asr.CloseWakeWindow()

	// Advance past the 350ms post-TTS suppress tail; wake window MUST still be closed.
	mu.Lock()
	now = now.Add(1 * time.Second)
	mu.Unlock()
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	mu.Lock()
	if asr.inSpeech || len(asr.uttBuf) != 0 {
		mu.Unlock()
		t.Fatal("expected speech after CloseWakeWindow to be ignored even past suppress window")
	}
	mu.Unlock()

	// Fresh KWS event reopens the wake window and resumes recognition.
	kwsData := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智"}`)
	if _, err := asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kwsData)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}
	for _, f := range [][]byte{loud, loud, loud, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for speech after fresh kws reopened wake window")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotTexts) != 1 || gotTexts[0] != "唤醒后语音。" {
		t.Fatalf("expected exactly 1 utterance after fresh kws, got %v", gotTexts)
	}
}

func TestNormalizeASRPCMBoostsQuietWithoutClippingOrNoiseExplosion(t *testing.T) {
	// 1. Follow-up default (normalizeASRPCM) caps quiet speech (~0.0275 RMS) at 3.5x.
	quiet := makePCMFrame(1600, 900)
	norm, gain := normalizeASRPCM(quiet)
	if gain < 3.45 || gain > 3.51 {
		t.Fatalf("expected follow-up gain capped at ~3.5x for quiet speech, got %.2fx", gain)
	}
	if gotRMS := pcmRMS(norm); gotRMS < 0.090 || gotRMS > 0.105 {
		t.Fatalf("expected follow-up boosted rms ~0.096, got %.4f", gotRMS)
	}

	// 1b. First-turn cap (5.5x) boosts far-field quiet speech (~0.0245 RMS, peak ~0.049 >= 0.025) up to 5.5x (~0.135 RMS).
	farField := makePCMFrame(1600, 800)
	binary.LittleEndian.PutUint16(farField[0:], uint16(1600))
	normFirst, gainFirst := normalizeASRPCMWithCap(farField, asrMaxGainFirstTurn)
	if gainFirst < 5.45 || gainFirst > 5.51 {
		t.Fatalf("expected first-turn gain capped at ~5.5x for far-field speech, got %.2fx", gainFirst)
	}
	if gotRMS := pcmRMS(normFirst); gotRMS < 0.125 || gotRMS > 0.145 {
		t.Fatalf("expected first-turn boosted rms ~0.134, got %.4f", gotRMS)
	}

	// 2. High-crest quiet audio (RMS ~0.019, peak 0.25) is capped by peak headroom (0.85/0.25 = 3.4x).
	cresty := make([]byte, 3200)
	binary.LittleEndian.PutUint16(cresty[0:], uint16(8192)) // peak=0.25
	for i := 1; i < 1600; i++ {
		v := int16(600)
		if i%2 == 1 {
			v = -600
		}
		binary.LittleEndian.PutUint16(cresty[i*2:], uint16(v))
	}
	normCresty, gCresty := normalizeASRPCM(cresty)
	if gCresty > 3.45 || gCresty < 3.3 {
		t.Fatalf("expected peak-limited gain ~3.4x, got %.2fx", gCresty)
	}
	s0 := int16(binary.LittleEndian.Uint16(normCresty[0:]))
	if s0 > 28000 || s0 < 27000 {
		t.Fatalf("expected peak kept near 0.85 (~27852), got %d", s0)
	}

	// 3. Already-loud audio (amp=8000, RMS ~0.244) is untouched (gain=1.0).
	loud := makePCMFrame(1600, 8000)
	normLoud, gLoud := normalizeASRPCM(loud)
	if gLoud != 1.0 || string(normLoud) != string(loud) {
		t.Fatalf("expected loud audio untouched, got gain=%.2fx", gLoud)
	}

	// 4. Low-energy room noise (amp=400, rms~0.012 < 0.015) is untouched (gain=1.0).
	floor := makePCMFrame(1600, 400)
	_, gFloor := normalizeASRPCM(floor)
	if gFloor != 1.0 {
		t.Fatalf("expected low noise floor untouched, got gain=%.2fx", gFloor)
	}
}

func TestASRSkillPCM16FastPathAndWarmupThrottle(t *testing.T) {
	var mu sync.Mutex
	var pcmCalls, wavCalls, warmupCalls int
	var gotPCMBytes []byte
	var gotSR string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		switch r.URL.Path {
		case "/warmup":
			warmupCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		case "/v1/audio/pcm16":
			pcmCalls++
			gotSR = r.URL.Query().Get("sr")
			gotPCMBytes, _ = io.ReadAll(r.Body)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "打开空调。"})
			return
		case "/v1/audio/transcriptions":
			wavCalls++
			mu.Unlock()
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	adv := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      680, // high-SNR >=1200ms speech should fast-cut at 500ms (max(500, 3/5*680))
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "dad",
		KwsSuppressMs:  0,
	}, "", srv.Client())
	asr.nowFunc = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }

	gotText := make(chan string, 4)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotText <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	loud := makePCMFrame(1280, 4000) // 80ms
	silent := makePCMFrame(1280, 0)

	// 1) Throttle check: two onsets within 1.5s must only fire /warmup once.
	_ = asr.OnStream(ctx, nil, gateway.NewStream("record", loud, nil))
	adv(500 * time.Millisecond)
	asr.resetVAD()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	w1 := warmupCalls
	mu.Unlock()
	if w1 != 1 {
		t.Fatalf("expected 1 warmup on first onset, got %d", w1)
	}

	// 2) Second onset 500ms later (< 1.5s throttle) must NOT re-trigger /warmup;
	//    continue with 15 more loud (1280ms total >= 1200ms) + 7 silent (560ms >= 500ms, < 680ms base) to verify fast tail + pcm16.
	frames := make([][]byte, 0, 23)
	for i := 0; i < 16; i++ {
		frames = append(frames, loud)
	}
	for i := 0; i < 7; i++ {
		frames = append(frames, silent)
	}
	for _, f := range frames {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}

	select {
	case txt := <-gotText:
		if txt != "打开空调。" {
			t.Fatalf("unexpected transcript: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected fast tail cut (500ms) and pcm16 transcription")
	}

	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if pcmCalls != 1 || wavCalls != 0 {
		t.Fatalf("expected pcm16=1 wav=0, got pcm16=%d wav=%d", pcmCalls, wavCalls)
	}
	if gotSR != "16000" || len(gotPCMBytes) == 0 || len(gotPCMBytes)%2 != 0 {
		t.Fatalf("unexpected pcm16 payload: sr=%q len=%d", gotSR, len(gotPCMBytes))
	}
	if warmupCalls != 1 {
		t.Fatalf("expected exactly 1 throttled warmup call, got %d", warmupCalls)
	}
}

func TestASRSkillPCM16FallsBackToMultipartOn404(t *testing.T) {
	var mu sync.Mutex
	var pcmCalls, wavCalls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.URL.Path == "/v1/audio/pcm16" {
			pcmCalls++
			mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/v1/audio/transcriptions" {
			wavCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "回退成功。"})
			return
		}
		mu.Unlock()
		http.NotFound(w, r)
	}))
	defer srv.Close()

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:    true,
		BaseURL:    srv.URL,
		Model:      "qwen3-asr",
		Language:   "zh",
		TimeoutSec: 5,
		SampleRate: 16000,
	}, "", srv.Client())

	txt, err := asr.transcribe(context.Background(), asr.cfg, makePCMFrame(1600, 3000))
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if txt != "回退成功。" {
		t.Fatalf("unexpected transcript: %q", txt)
	}
	mu.Lock()
	defer mu.Unlock()
	if pcmCalls != 1 || wavCalls != 1 {
		t.Fatalf("expected pcm16=1 wav=1 fallback, got pcm16=%d wav=%d", pcmCalls, wavCalls)
	}
}

func TestASRSkillKwsGraceIgnoresStalePlayingStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" && r.URL.Path != "/v1/audio/pcm16" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "播放晴天。"})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.02,
		SilenceMs:      240,
		MinSpeechMs:    160,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  15,
		KwsSuppressMs:  0,
	}, "", srv.Client())
	asr.nowFunc = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	gotCh := make(chan string, 1)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	sess := device.NewSession(nil)
	sess.UpdateStatus(`"Playing"`)
	if _, err := asr.OnEvent(ctx, sess, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}
	// Advance past the 280ms playback-drain suppression window (still well inside the 3.5s playing grace window).
	nowMu.Lock()
	now = now.Add(300 * time.Millisecond)
	nowMu.Unlock()

	loud := makePCMFrame(1280, 4000)
	silent := makePCMFrame(1280, 0)
	playingData := json.RawMessage(`"Playing"`)

	// Stale "Playing" event and sess.Status()=="playing" within 3.5s grace window must NOT drop or reset speech.
	if err := asr.OnStream(ctx, sess, gateway.NewStream("record", loud, nil)); err != nil {
		t.Fatalf("OnStream loud1: %v", err)
	}
	if _, err := asr.OnEvent(ctx, sess, gateway.NewEvent("playing", &playingData)); err != nil {
		t.Fatalf("OnEvent stale playing: %v", err)
	}
	for _, f := range [][]byte{loud, loud, silent, silent, silent} {
		nowMu.Lock()
		now = now.Add(80 * time.Millisecond)
		nowMu.Unlock()
		if err := asr.OnStream(ctx, sess, gateway.NewStream("record", f, nil)); err != nil {
			t.Fatalf("OnStream: %v", err)
		}
	}

	select {
	case txt := <-gotCh:
		if txt != "播放晴天。" {
			t.Fatalf("unexpected text: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for utterance inside KWS playing grace window")
	}

	// After grace window expires (>3.5s), playing status must suppress self-echo again.
	nowMu.Lock()
	now = now.Add(4 * time.Second)
	nowMu.Unlock()
	_ = asr.OnStream(ctx, sess, gateway.NewStream("record", loud, nil))
	asr.vadMu.Lock()
	suppressed := !asr.inSpeech && len(asr.uttBuf) == 0
	asr.vadMu.Unlock()
	if !suppressed {
		t.Fatal("expected playing status to suppress speech after KWS grace window expires")
	}
}

func TestASRSkillFollowUpHallucinationFilterAndFirmwareInstructionGate(t *testing.T) {
	if !isFollowUpNoiseHallucination("表示。", 0.05) {
		t.Fatal("expected short low-RMS '表示。' filtered in follow-up")
	}
	if !isFollowUpNoiseHallucination("听明白有。", 0.072) {
		t.Fatal("expected hallucination phrase '听明白有。' filtered below rms 0.08")
	}
	if !isFollowUpNoiseHallucination("嗯。", 0.04) {
		t.Fatal("expected '嗯。' filtered")
	}
	if isFollowUpNoiseHallucination("今天北京天气怎么样？", 0.045) {
		t.Fatal("expected real full question NOT filtered")
	}
	if isFollowUpNoiseHallucination("好的。", 0.09) {
		t.Fatal("expected loud short reply NOT filtered")
	}
	if !isExemptControlText("暂停。", nil) || !isExemptControlText("退出", nil) {
		t.Fatal("expected control commands exempt from follow-up filter")
	}

	cfg := gateway.DefaultConfig()
	cfg.ASR.Enabled = true
	var seen []string
	chat := NewChatSkill(cfg, &fakeLLM{chunks: []string{"回复。"}}, "m")
	router := NewRouter(chat)
	router.SetConfigGetter(func() *gateway.Config { return cfg })

	fwRaw := json.RawMessage(`{"NewLine":"{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"几点了\"}]}}"}`)
	asrRaw := json.RawMessage(`{"NewLine":"{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"source\":\"asr\",\"results\":[{\"text\":\"你好\"}]}}"}`)

	sess, _, _, _ := newMockSession(t)
	spy := &spySkill{fn: func(ev gateway.Event) {
		seen = append(seen, device.ParseInstructionEvent(*ev.Data).Text)
	}}
	router.Register(spy)

	if err := router.DispatchEvent(context.Background(), sess, gateway.NewEvent("instruction", &fwRaw)); err != nil {
		t.Fatalf("DispatchEvent fw: %v", err)
	}
	if len(seen) != 0 {
		t.Fatalf("expected firmware instruction ignored when ASR enabled, got %v", seen)
	}
	if err := router.DispatchEvent(context.Background(), sess, gateway.NewEvent("instruction", &asrRaw)); err != nil {
		t.Fatalf("DispatchEvent asr: %v", err)
	}
	if len(seen) != 1 || seen[0] != "你好" {
		t.Fatalf("expected ASR instruction delivered, got %v", seen)
	}

	cfg.ASR.Enabled = false
	if err := router.DispatchEvent(context.Background(), sess, gateway.NewEvent("instruction", &fwRaw)); err != nil {
		t.Fatalf("DispatchEvent fw (asr disabled): %v", err)
	}
	if len(seen) != 2 || seen[1] != "几点了" {
		t.Fatalf("expected firmware instruction allowed when ASR disabled, got %v", seen)
	}
}

type spySkill struct {
	fn func(ev gateway.Event)
}

func (s *spySkill) Name() string  { return "spy" }
func (s *spySkill) Priority() int { return 1 }
func (s *spySkill) OnEvent(_ context.Context, _ *device.Session, ev gateway.Event) (bool, error) {
	if ev.Event == "instruction" && s.fn != nil {
		s.fn(ev)
	}
	return true, nil
}
func (s *spySkill) Stop() {}

func TestASRSkillTieredVADAndWakePromptEchoHandling(t *testing.T) {
	var mu sync.Mutex
	replies := []string{"我在。", "小智，播放神奇校车第一集"}
	callIdx := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/pcm16" && r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		txt := ""
		if callIdx < len(replies) {
			txt = replies[callIdx]
			callIdx++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": txt})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 28, 5, 5, 0, 0, time.UTC)
	var nowMu sync.Mutex
	adv := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.022,
		SilenceMs:      240,
		MinSpeechMs:    200,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  8,
		KwsSuppressMs:  0,
	}, "", srv.Client())
	asr.nowFunc = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }

	// Pure helper checks for prompt verb stripping vs legitimate first-person speech.
	if got := stripLeadingWakeOrPrompt("我在播放晴天"); got != "播放晴天" {
		t.Fatalf("expected '我在播放晴天' stripped to '播放晴天', got %q", got)
	}
	if got := stripLeadingWakeOrPrompt("我在家看书"); got != "我在家看书" {
		t.Fatalf("expected '我在家看书' untouched, got %q", got)
	}
	if got := stripLeadingWakeOrPrompt("《神奇校车》第一集，《气候大挑战》。"); got != "《神奇校车》第一集，《气候大挑战》。" {
		t.Fatalf("expected leading '《' preserved when no prefix matches, got %q", got)
	}
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"小车，小车，播放《神奇校车》。", "播放《神奇校车》。"},
		{"小车, 小车, 播放《神奇校车》。", "播放《神奇校车》。"},
		{"小车小车播放神奇校车", "播放神奇校车"},
		{"小治小治，暂停", "暂停"},
		{"小志小志，下一首", "下一首"},
		{"小知，播放晴天", "播放晴天"},
		{"小爱小爱，继续播放", "继续播放"},
		{"小智，小智，播放神奇校车第二集", "播放神奇校车第二集"},
		{"小车，小车", "小车，小车"},
		{"小车开走了", "小车开走了"},
		{"小车，真好看", "小车，真好看"},
		{"小车，小车真好看", "小车，小车真好看"},
	} {
		if got := stripLeadingWakeOrPrompt(tc.in); got != tc.want {
			t.Fatalf("stripLeadingWakeOrPrompt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if !isWakeOrPromptEcho("我在。") || !isWakeOrPromptEcho("小智小智。") {
		t.Fatal("expected bare '我在。' and '小智小智。' detected as wake/prompt echo")
	}

	gotEvents := make(chan gateway.Event, 4)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotEvents <- ev
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	if _, err := asr.OnEvent(ctx, nil, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}

	// 1) First turn (!inFollowUp): far-field low RMS=0.026 (amp=852) MUST trigger.
	// First response is bare "我在。" -> must be ignored WITHOUT closing wake window or flipping inFollowUp.
	farField := makePCMFrame(1280, 852) // RMS=0.0260
	silent := makePCMFrame(1280, 0)
	for _, f := range [][]byte{farField, farField, farField, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := callIdx
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case ev := <-gotEvents:
		t.Fatalf("bare prompt echo '我在。' must not dispatch, got %q", device.ParseInstructionEvent(*ev.Data).Text)
	default:
	}
	asr.vadMu.Lock()
	if asr.inFollowUp || asr.wakeUntil.IsZero() {
		asr.vadMu.Unlock()
		t.Fatalf("expected !inFollowUp and wakeUntil kept open after prompt echo (inFollowUp=%v wakeUntil=%v)", asr.inFollowUp, asr.wakeUntil)
	}
	asr.vadMu.Unlock()

	// 2) Next first-turn low far-field utterance ("小智，播放神奇校车第一集") MUST trigger, strip prefix,
	//    and dispatch cleanly to MusicSkill.
	for _, f := range [][]byte{farField, farField, farField, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	var strippedEv gateway.Event
	select {
	case strippedEv = <-gotEvents:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stripped first-turn far-field utterance")
	}
	gotText := device.ParseInstructionEvent(*strippedEv.Data).Text
	if gotText != "播放神奇校车第一集" {
		t.Fatalf("expected stripped text '播放神奇校车第一集', got %q", gotText)
	}

	// Verify stripped instruction hits MusicSkill directly.
	sess, _, _, _ := newMockSession(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "神奇校车（1）.mp3"), []byte("fake"), 0644); err != nil {
		t.Fatalf("write fake mp3: %v", err)
	}
	noWatch := 0.0
	ms := NewMusicSkill(music.MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    music.HTTPConfig{Port: 18996},
		Search:  music.SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: music.HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: music.PlayerConfig{StatusPollSec: intPtr(0)},
	}, sess)
	if err := ms.Start(ctx); err != nil {
		t.Fatalf("music Start: %v", err)
	}
	defer func() { _ = ms.Shutdown() }()
	// Wave 20: natural-language play commands bypass Layer-0 exact reflex and flow into Eino MusicPlugin (PlaySong).
	if handled, err := ms.OnEvent(ctx, sess, strippedEv); err != nil || handled {
		t.Fatalf("expected MusicSkill reflex layer to pass through %q, got handled=%v err=%v", gotText, handled, err)
	}
	if !strings.Contains(gotText, "神奇校车") {
		t.Fatalf("expected stripped text containing 神奇校车, got %q", gotText)
	}
	waitIdx := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitIdx) && ms.Status().IndexedCount < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	if ok, msg := ms.PlayStory("神奇校车", 1, false); !ok {
		t.Fatalf("expected PlayStory(神奇校车, 1) to succeed: %s", msg)
	}

	// 3) Follow-up (inFollowUp == true): low noise RMS=0.015 (amp=490 < 0.019) MUST be rejected by VAD.
	asr.ExtendWakeWindow()
	adv(1 * time.Second) // past 900ms post-TTS suppress window
	followNoise := makePCMFrame(1280, 490)
	for _, f := range [][]byte{followNoise, followNoise, followNoise, followNoise, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	asr.vadMu.Lock()
	triggered := asr.inSpeech || len(asr.uttBuf) != 0
	asr.vadMu.Unlock()
	if triggered {
		t.Fatal("expected follow-up noise RMS=0.015 to be rejected by >=0.019 follow-up onset gate")
	}
	mu.Lock()
	defer mu.Unlock()
	if callIdx != 2 {
		t.Fatalf("expected no ASR call for follow-up RMS=0.015 noise, got %d calls", callIdx)
	}
}

func TestASRSkillLowTurn1ThresholdAndFollowUpNoiseGateWithMaxRMS(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/pcm16" && r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "播放第一集"})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 28, 5, 35, 0, 0, time.UTC)
	var nowMu sync.Mutex
	adv := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      240,
		MinSpeechMs:    200,
		MaxUtteranceMs: 5000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  8,
		KwsSuppressMs:  0,
	}, "", srv.Client())
	asr.nowFunc = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }

	gotCh := make(chan string, 2)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	// 1) Turn-1 (!inFollowUp): post-wake 10.5x far-field soft voice (RMS=0.0143, amp=468) MUST trigger.
	if _, err := asr.OnEvent(ctx, nil, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}
	softFirst := makePCMFrame(1280, 468) // RMS=0.0143 > 0.013
	silent := makePCMFrame(1280, 0)
	for _, f := range [][]byte{softFirst, softFirst, softFirst, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	select {
	case txt := <-gotCh:
		if txt != "播放第一集" {
			t.Fatalf("unexpected transcript: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected Turn-1 RMS=0.0143 (>0.013) to trigger transcription")
	}

	// 2) Follow-Up (inFollowUp == true): ambient noise 0.018 (< 0.019) MUST NOT trigger,
	//    while windowMaxRMS tracks 0.018 and resets cleanly when the wake window expires.
	asr.ExtendWakeWindow()
	adv(1 * time.Second) // past 900ms post-TTS suppress
	noise := makePCMFrame(1280, 590) // 0.0180
	_ = asr.OnStream(ctx, nil, gateway.NewStream("record", noise, nil))
	adv(80 * time.Millisecond)
	asr.vadMu.Lock()
	maxSeen := asr.windowMaxRMS
	triggered := asr.inSpeech || len(asr.uttBuf) != 0
	asr.vadMu.Unlock()
	if triggered {
		t.Fatal("expected follow-up noise < 0.019 rejected")
	}
	if maxSeen < 0.017 || maxSeen > 0.019 {
		t.Fatalf("expected windowMaxRMS ~0.018, got %.4f", maxSeen)
	}
	adv(9 * time.Second)
	_ = asr.OnStream(ctx, nil, gateway.NewStream("record", silent, nil))
	asr.vadMu.Lock()
	cleared := asr.wakeUntil.IsZero() && asr.windowMaxRMS == 0
	asr.vadMu.Unlock()
	if !cleared {
		t.Fatal("expected wakeUntil and windowMaxRMS cleared after expiry")
	}

	// 3) Follow-Up (inFollowUp == true): far-field voice RMS=0.028 (amp=918 >= 0.019) MUST trigger.
	asr.ExtendWakeWindow()
	adv(1 * time.Second) // past 900ms post-TTS suppress
	followVoice := makePCMFrame(1280, 918) // RMS=0.0280 >= 0.019
	for _, f := range [][]byte{followVoice, followVoice, followVoice, followVoice, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	select {
	case txt := <-gotCh:
		if txt != "播放第一集" {
			t.Fatalf("unexpected follow-up transcript: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected follow-up far-field RMS=0.028 (>=0.019) to trigger transcription")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("expected 2 ASR calls (Turn-1 + follow-up RMS=0.028), got %d", calls)
	}
}

func TestASRSkillTailNoiseDoesNotHangPastMaxUtterance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "播放神奇校车第二集。"})
	}))
	defer srv.Close()

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      680,
		MinSpeechMs:    200,
		MaxUtteranceMs: 8000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		KwsSuppressMs:  0,
	}, "", srv.Client())

	gotCh := make(chan string, 1)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	// Simulate real 05:49:07 utterance: speech peak RMS=0.061 (amp=2000) for 800ms (10 x 80ms),
	// followed by 10.5x room floor noise RMS=0.0095 (amp=311 > 0.013*0.60=0.0078!).
	// New holdFloor + peak drop release must cut at ~480ms (6 frames), never hanging to 8000ms.
	speech := makePCMFrame(1280, 2000)
	floorNoise := makePCMFrame(1280, 311)
	for i := 0; i < 10; i++ {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", speech, nil))
	}
	emittedAt := -1
	for i := 1; i <= 12; i++ {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", floorNoise, nil))
		asr.vadMu.Lock()
		stillIn := asr.inSpeech
		asr.vadMu.Unlock()
		if !stillIn {
			emittedAt = i * 80
			break
		}
	}
	if emittedAt <= 0 || emittedAt > 720 {
		t.Fatalf("expected utterance cut in ~480-680ms after speech ended, got emittedAt=%dms", emittedAt)
	}
	select {
	case txt := <-gotCh:
		if txt != "播放神奇校车第二集。" {
			t.Fatalf("unexpected transcript: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fast-cut utterance")
	}
}

func TestASRSkillFiltersMaxUtteranceNoiseHallucination(t *testing.T) {
	if !isMaxUtteranceNoiseHallucination("发动机。", 0.045, nil) {
		t.Fatal("expected short non-command max-utterance '发动机。' filtered")
	}
	if !isMaxUtteranceNoiseHallucination("今天天气好", 0.045, nil) {
		t.Fatal("expected low-RMS 5-rune non-command max-utterance filtered")
	}
	if isMaxUtteranceNoiseHallucination("播放晴天。", 0.045, nil) {
		t.Fatal("expected explicit playback command preserved even if max_utterance_ms hit")
	}
	if isMaxUtteranceNoiseHallucination("暂停", 0.045, nil) {
		t.Fatal("expected exempt control command preserved")
	}
	if isMaxUtteranceNoiseHallucination("帮我讲一个关于小熊维尼的睡前故事", 0.045, nil) {
		t.Fatal("expected normal long utterance preserved")
	}

	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/pcm16" && r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "发动机。"})
	}))
	defer srv.Close()

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      680,
		MinSpeechMs:    200,
		MaxUtteranceMs: 800,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		KwsSuppressMs:  0,
	}, "", srv.Client())
	gotCh := make(chan string, 1)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	// Continuous noise (amp=1474, RMS=0.045) hits MaxUtteranceMs=800 without silence tail.
	noise := makePCMFrame(1280, 1474)
	for i := 0; i < 10; i++ {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", noise, nil))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case txt := <-gotCh:
		t.Fatalf("expected max-utterance hallucination '发动机。' dropped, got %q", txt)
	case <-time.After(150 * time.Millisecond):
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected 1 ASR call, got %d", calls)
	}
}

func TestASRSkillTurn1ShortHeadMergeAndWakeWordHotReload(t *testing.T) {
	// 1) Wake-word list hot reload takes effect immediately on the next utterance.
	var mu sync.Mutex
	var replyText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/pcm16" && r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		txt := replyText
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": txt})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 28, 7, 40, 0, 0, time.UTC)
	var nowMu sync.Mutex
	adv := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      320,
		MinSpeechMs:    200,
		MaxUtteranceMs: 8000,
		PreRollMs:      160,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  8,
		KwsSuppressMs:  0,
	}, "", srv.Client())
	asr.nowFunc = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }

	gotCh := make(chan string, 2)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data).Text
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()

	if _, err := asr.OnEvent(ctx, nil, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}

	// 2) Turn-1 short head (160ms < 200ms, peak_rms=0.018 >= 0.016) is buffered and merged into next speech.
	mu.Lock()
	replyText = "播放神奇校车"
	mu.Unlock()
	headBurst := makePCMFrame(1280, 600) // 80ms, RMS=0.0183
	mainVoice := makePCMFrame(1280, 1114) // 80ms, RMS=0.034
	silent := makePCMFrame(1280, 0)

	// 2 x 80ms = 160ms (< 200ms), then 4 x 80ms = 320ms silence -> carried (not emitted yet).
	for _, f := range [][]byte{headBurst, headBurst, silent, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	asr.vadMu.Lock()
	carried := len(asr.carryBuf) > 0 && asr.carrySpeechMs == 160
	asr.vadMu.Unlock()
	if !carried {
		t.Fatal("expected Turn-1 160ms (peak_rms=0.018) head buffered in carryBuf")
	}

	// Hot-reload custom wake word "小乔" into near_wake_prefixes before the merged utterance finishes.
	nextCfg := gateway.DefaultConfig()
	nextCfg.ASR = asr.cfg
	nextCfg.ASR.NearWakePrefixes = []string{"小智", "小乔"}
	nextCfg.ASR.WakePromptEchoes = []string{"我在", "哎呀呀"}
	if err := asr.ReloadConfig(nextCfg); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	mu.Lock()
	replyText = "小乔，小乔，播放神奇校车"
	mu.Unlock()

	// Next utterance within 2s merges with carryBuf and strips hot-reloaded "小乔，小乔，".
	adv(400 * time.Millisecond)
	for _, f := range [][]byte{mainVoice, mainVoice, silent, silent, silent, silent} {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	select {
	case txt := <-gotCh:
		if txt != "播放神奇校车" {
			t.Fatalf("expected merged+hot-reloaded stripped text '播放神奇校车', got %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected merged Turn-1 short head + continuation to emit and transcribe")
	}

	// Confirm reloaded echo filter drops "哎呀呀。" immediately.
	rules := asr.wakeRulesSnapshot()
	if !isWakeOrPromptEchoWithRules("哎呀呀。", rules) {
		t.Fatal("expected hot-reloaded wake_prompt_echoes '哎呀呀' active")
	}
}

func TestASRSkillPlaybackDrainSuppressAndBGMEchoFilter(t *testing.T) {
	now := time.Date(2026, 12, 28, 8, 55, 0, 0, time.UTC)
	var nowMu sync.Mutex
	adv := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        "http://127.0.0.1:1",
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      320,
		MinSpeechMs:    200,
		MaxUtteranceMs: 8000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  8,
		KwsSuppressMs:  0,
	}, "", http.DefaultClient)
	asr.nowFunc = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }

	// (a1) was_playing=true in kws payload enforces >=280ms drain suppression.
	kwsPB := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智","was_playing":true}`)
	if _, err := asr.OnEvent(context.Background(), nil, gateway.NewEvent("kws", &kwsPB)); err != nil {
		t.Fatalf("OnEvent kws was_playing: %v", err)
	}
	loud := makePCMFrame(1280, 2000)
	adv(100 * time.Millisecond)
	_ = asr.OnStream(context.Background(), nil, gateway.NewStream("record", loud, nil))
	asr.vadMu.Lock()
	if asr.inSpeech {
		asr.vadMu.Unlock()
		t.Fatal("expected frame at +100ms suppressed during playback drain (280ms)")
	}
	asr.vadMu.Unlock()

	adv(200 * time.Millisecond) // total +300ms > 280ms
	_ = asr.OnStream(context.Background(), nil, gateway.NewStream("record", loud, nil))
	asr.vadMu.Lock()
	if !asr.inSpeech {
		asr.vadMu.Unlock()
		t.Fatal("expected frame at +300ms accepted after playback drain elapsed")
	}
	asr.vadMu.Unlock()

	// (a2) sess.Status() == "playing" also enforces >=280ms drain suppression even without payload flag.
	sess := device.NewSession(nil)
	sess.UpdateStatus(`"Playing"`)
	kwsPlain := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智"}`)
	if _, err := asr.OnEvent(context.Background(), sess, gateway.NewEvent("kws", &kwsPlain)); err != nil {
		t.Fatalf("OnEvent kws playing sess: %v", err)
	}
	adv(100 * time.Millisecond)
	_ = asr.OnStream(context.Background(), sess, gateway.NewStream("record", loud, nil))
	asr.vadMu.Lock()
	if asr.inSpeech {
		asr.vadMu.Unlock()
		t.Fatal("expected frame at +100ms suppressed when session status is playing")
	}
	asr.vadMu.Unlock()

	// (a3) Quiet wake (was_playing=false, idle session) preserves 0ms suppression.
	sess.UpdateStatus(`"Idle"`)
	if _, err := asr.OnEvent(context.Background(), sess, gateway.NewEvent("kws", &kwsPlain)); err != nil {
		t.Fatalf("OnEvent kws quiet: %v", err)
	}
	_ = asr.OnStream(context.Background(), sess, gateway.NewStream("record", loud, nil))
	asr.vadMu.Lock()
	if !asr.inSpeech {
		asr.vadMu.Unlock()
		t.Fatal("expected quiet wake frame at +0ms accepted immediately (0ms suppress)")
	}
	asr.vadMu.Unlock()

	// (b) Standalone BGM/music hallucination echoes ignored; real play commands preserved.
	rules := asr.wakeRulesSnapshot()
	for _, echo := range []string{"音乐。", "纯音乐。", "背景音乐", "伴奏。"} {
		if !isWakeOrPromptEchoWithRules(echo, rules) {
			t.Fatalf("expected BGM hallucination echo %q ignored", echo)
		}
	}
	for _, cmd := range []string{"放音乐", "播放凤凰传奇的歌"} {
		if isWakeOrPromptEchoWithRules(cmd, rules) {
			t.Fatalf("expected real command %q NOT ignored", cmd)
		}
	}
}

func TestASRSkillFollowUpMaxUtteranceDropsChatterAndClosesWindow(t *testing.T) {
	var mu sync.Mutex
	transcript := "好，放个脸，然后我要把你这个拆了，我想来听泰坦"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tx := transcript
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"text": tx})
	}))
	defer srv.Close()

	var finishCalls int
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := device.NewSession(mgr)
	rpc.Init(func(req gateway.Request) error {
		if req.Command == "finish_dialog" {
			mu.Lock()
			finishCalls++
			mu.Unlock()
		}
		go func() {
			res := json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
			rpc.OnResponse(gateway.Response{ID: req.ID, Data: &res})
		}()
		return nil
	})

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      680,
		MinSpeechMs:    200,
		MaxUtteranceMs: 8000,
		PreRollMs:      0,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  8,
	}, "", srv.Client())

	gotCh := make(chan device.InstructionEvent, 4)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data)
		return nil
	})
	ctx := context.Background()

	// 1) Follow-up 8s chatter WITHOUT wake word -> dropped, wake window closed, FinishDialog called.
	asr.ExtendWakeWindow()
	chatterPCM := makePCMFrame(16000*8, 1200)
	asr.processJob(ctx, asrJob{
		sess:            sess,
		pcm:             chatterPCM,
		cfg:             asr.cfg,
		speakerID:       "mom",
		peakRMS:         0.06,
		inFollowUp:      true,
		hitMaxUtterance: true,
	})
	select {
	case ev := <-gotCh:
		t.Fatalf("expected follow-up max-utterance chatter dropped, got %+v", ev)
	default:
	}
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := finishCalls
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	asr.vadMu.Lock()
	closed := asr.wakeUntil.IsZero() && asr.suppressExtend && !asr.inFollowUp
	asr.vadMu.Unlock()
	mu.Lock()
	gotFinish := finishCalls
	mu.Unlock()
	if !closed || gotFinish != 1 {
		t.Fatalf("expected wake window closed and finish_dialog=1, got closed=%v finish=%d", closed, gotFinish)
	}

	// 2) Follow-up 8s utterance WITH wake word "小智" -> passes through with IsFollowUp=true.
	mu.Lock()
	transcript = "小智，我想听一首关于星星的长故事"
	mu.Unlock()
	asr.vadMu.Lock()
	asr.suppressExtend = false
	asr.inFollowUp = true
	asr.vadMu.Unlock()
	asr.processJob(ctx, asrJob{
		sess:            sess,
		pcm:             chatterPCM,
		cfg:             asr.cfg,
		speakerID:       "mom",
		peakRMS:         0.06,
		inFollowUp:      true,
		hitMaxUtterance: true,
	})
	select {
	case ev := <-gotCh:
		if !ev.IsFollowUp || !strings.Contains(ev.Text, "小智") {
			t.Fatalf("expected follow-up event with wake word preserved, got %+v", ev)
		}
	default:
		t.Fatal("expected follow-up utterance containing wake word to pass through")
	}
}

func TestASRSkillClarifyExtendLimitPerWake(t *testing.T) {
	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:       true,
		WakeWindowSec: 8,
		SampleRate:    16000,
	}, "", http.DefaultClient)

	kws := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智"}`)
	if _, err := asr.OnEvent(context.Background(), nil, gateway.NewEvent("kws", &kws)); err != nil {
		t.Fatalf("OnEvent kws: %v", err)
	}
	// First clarify on Turn 1 extends once and flips inFollowUp=true.
	if !asr.ExtendWakeWindowForClarify(false) {
		t.Fatal("expected Turn-1 clarify extension allowed once")
	}
	// Second clarify (even if caller passes false) or follow-up clarify must close wake window.
	if asr.ExtendWakeWindowForClarify(false) {
		t.Fatal("expected second clarify extension rejected")
	}
	asr.vadMu.Lock()
	closed := asr.wakeUntil.IsZero() && asr.suppressExtend
	asr.vadMu.Unlock()
	if !closed {
		t.Fatal("expected wake window closed after second clarify rejection")
	}

	// New real kws wake resets clarifyExtendUsed, but a follow-up clarify (isFollowUp=true) is still rejected.
	if _, err := asr.OnEvent(context.Background(), nil, gateway.NewEvent("kws", &kws)); err != nil {
		t.Fatalf("OnEvent kws reset: %v", err)
	}
	if asr.ExtendWakeWindowForClarify(true) {
		t.Fatal("expected follow-up clarify extension rejected even when counter is 0")
	}
	// Fresh kws wake allows Turn-1 clarify again.
	if _, err := asr.OnEvent(context.Background(), nil, gateway.NewEvent("kws", &kws)); err != nil {
		t.Fatalf("OnEvent kws reset 2: %v", err)
	}
	if !asr.ExtendWakeWindowForClarify(false) {
		t.Fatal("expected fresh kws wake to allow Turn-1 clarify once")
	}
}

func TestASRSkillBargeInUtteranceAfterFirstMarkedFollowUp(t *testing.T) {
	var mu sync.Mutex
	transcript := "你好呀"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tx := transcript
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"text": tx})
	}))
	defer srv.Close()

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        srv.URL,
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      680,
		MinSpeechMs:    200,
		MaxUtteranceMs: 8000,
		SampleRate:     16000,
		SpeakerID:      "default",
		WakeWindowSec:  8,
	}, "", srv.Client())

	gotCh := make(chan device.InstructionEvent, 8)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data)
		return nil
	})
	ctx := context.Background()
	kws := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智"}`)
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))

	pcm := makePCMFrame(16000, 1200)
	// Prompt echo on Turn 1 must NOT increment kwsUtteranceCount.
	mu.Lock()
	transcript = "我在。"
	mu.Unlock()
	asr.processJob(ctx, asrJob{sess: nil, pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false})

	// Real Turn 1 utterance -> IsFollowUp=false, increments kwsUtteranceCount to 1.
	mu.Lock()
	transcript = "今天天气怎么样"
	mu.Unlock()
	asr.processJob(ctx, asrJob{sess: nil, pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false})
	ev1 := <-gotCh
	if ev1.IsFollowUp {
		t.Fatalf("expected Turn 1 IsFollowUp=false, got %+v", ev1)
	}

	// Barge-in Turn 2 arrives with job.inFollowUp=false (before ExtendWakeWindow), no wake word -> MUST force IsFollowUp=true!
	mu.Lock()
	transcript = "小熊连奔带跑冲出了森林"
	mu.Unlock()
	asr.processJob(ctx, asrJob{sess: nil, pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false})
	ev2 := <-gotCh
	if !ev2.IsFollowUp {
		t.Fatalf("expected barge-in Turn 2 forced IsFollowUp=true, got %+v", ev2)
	}

	// Barge-in Turn 3 explicitly containing "小智" stays IsFollowUp=false.
	mu.Lock()
	transcript = "小智帮我查明天天气"
	mu.Unlock()
	asr.processJob(ctx, asrJob{sess: nil, pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false})
	ev3 := <-gotCh
	if ev3.IsFollowUp {
		t.Fatalf("expected Turn 3 with explicit wake word 小智 to have IsFollowUp=false, got %+v", ev3)
	}

	// Fresh kws wake resets kwsUtteranceCount back to 0 -> Turn 1 is IsFollowUp=false again.
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
	mu.Lock()
	transcript = "讲个笑话"
	mu.Unlock()
	asr.processJob(ctx, asrJob{sess: nil, pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false})
	ev4 := <-gotCh
	if ev4.IsFollowUp {
		t.Fatalf("expected Turn 1 after fresh kws wake to have IsFollowUp=false, got %+v", ev4)
	}

	// Barge-in 8s max-utterance chatter after Turn 1 (even with job.inFollowUp=false!) MUST be dropped and close wake window.
	mu.Lock()
	transcript = "小熊连奔带跑冲出了森林然后又遇到了小兔子"
	mu.Unlock()
	longPCM := makePCMFrame(16000*8, 1200)
	asr.processJob(ctx, asrJob{sess: nil, pcm: longPCM, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false, hitMaxUtterance: true})
	select {
	case ev := <-gotCh:
		t.Fatalf("expected barge-in max-utterance chatter dropped, got %+v", ev)
	default:
	}
	asr.vadMu.Lock()
	closed := asr.wakeUntil.IsZero() && asr.suppressExtend
	asr.vadMu.Unlock()
	if !closed {
		t.Fatal("expected wake window closed on barge-in max-utterance chatter")
	}
}

func TestASRSkillFastCutConfigurableAndDisableable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "播放青花瓷。"})
	}))
	defer srv.Close()

	intPtr := func(v int) *int { return &v }
	speech := makePCMFrame(1280, 3000) // 80ms
	silent := makePCMFrame(1280, 0)    // 80ms

	// 1) fast_cut_silence_ms=0 disables fast-cut: must wait full silence_ms=1040 (13 frames), NOT 480ms.
	asrOff := NewASRSkill(gateway.ASRConfig{
		Enabled:          true,
		BaseURL:          srv.URL,
		Model:            "qwen3-asr",
		Language:         "zh",
		TimeoutSec:       5,
		RMSThreshold:     0.013,
		SilenceMs:        1040,
		FastCutSilenceMs: intPtr(0),
		MinSpeechMs:      200,
		MaxUtteranceMs:   8000,
		SampleRate:       16000,
	}, "", srv.Client())
	for i := 0; i < 10; i++ { // 800ms speech >= 650ms
		_ = asrOff.OnStream(context.Background(), nil, gateway.NewStream("record", speech, nil))
	}
	for i := 0; i < 10; i++ { // 800ms silence (< 1040ms) must stay inSpeech
		_ = asrOff.OnStream(context.Background(), nil, gateway.NewStream("record", silent, nil))
	}
	asrOff.vadMu.Lock()
	stillIn := asrOff.inSpeech
	asrOff.vadMu.Unlock()
	if !stillIn {
		t.Fatal("expected fast_cut_silence_ms=0 to NOT cut at 800ms when silence_ms=1040")
	}
	for i := 0; i < 3; i++ { // +240ms = 1040ms -> cuts now
		_ = asrOff.OnStream(context.Background(), nil, gateway.NewStream("record", silent, nil))
	}
	asrOff.vadMu.Lock()
	stillIn = asrOff.inSpeech
	asrOff.vadMu.Unlock()
	if stillIn {
		t.Fatal("expected utterance to cut at silence_ms=1040")
	}

	// 2) fast_cut_silence_ms=720 with silence_ms=1040: must NOT cut at 480ms (6 frames), MUST cut at 720ms (9 frames).
	asrCustom := NewASRSkill(gateway.ASRConfig{
		Enabled:          true,
		BaseURL:          srv.URL,
		Model:            "qwen3-asr",
		Language:         "zh",
		TimeoutSec:       5,
		RMSThreshold:     0.013,
		SilenceMs:        1040,
		FastCutSilenceMs: intPtr(720),
		MinSpeechMs:      200,
		MaxUtteranceMs:   8000,
		SampleRate:       16000,
	}, "", srv.Client())
	for i := 0; i < 10; i++ {
		_ = asrCustom.OnStream(context.Background(), nil, gateway.NewStream("record", speech, nil))
	}
	for i := 0; i < 6; i++ { // 480ms < 720ms
		_ = asrCustom.OnStream(context.Background(), nil, gateway.NewStream("record", silent, nil))
	}
	asrCustom.vadMu.Lock()
	stillIn = asrCustom.inSpeech
	asrCustom.vadMu.Unlock()
	if !stillIn {
		t.Fatal("expected fast_cut_silence_ms=720 to NOT cut at 480ms")
	}
	for i := 0; i < 3; i++ { // 720ms -> cuts now
		_ = asrCustom.OnStream(context.Background(), nil, gateway.NewStream("record", silent, nil))
	}
	asrCustom.vadMu.Lock()
	stillIn = asrCustom.inSpeech
	asrCustom.vadMu.Unlock()
	if stillIn {
		t.Fatal("expected fast_cut_silence_ms=720 to cut at 720ms")
	}
}

func TestASRSkillIncompleteUtteranceHoldCoalesceAndTimeout(t *testing.T) {
	var mu sync.Mutex
	transcript := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tx := transcript
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"text": tx})
	}))
	defer srv.Close()

	intPtr := func(v int) *int { return &v }
	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:          true,
		BaseURL:          srv.URL,
		Model:            "qwen3-asr",
		Language:         "zh",
		TimeoutSec:       5,
		RMSThreshold:     0.013,
		SilenceMs:        1050,
		MinSpeechMs:      200,
		MaxUtteranceMs:   8000,
		SampleRate:       16000,
		SpeakerID:        "default",
		WakeWindowSec:    8,
		IncompleteHoldMs: intPtr(220),
	}, "", srv.Client())

	gotCh := make(chan device.InstructionEvent, 8)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data)
		return nil
	})
	ctx := context.Background()
	kws := json.RawMessage(`{"Type":"Keyword","Keyword":"小智小智"}`)
	pcm := makePCMFrame(16000, 1200)

	// 1) Exact incident reproduction: "播放这个" + pause + "《西游记》的故事。" -> coalesced Turn-1 event.
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
	mu.Lock()
	transcript = "播放这个。"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false})
	select {
	case ev := <-gotCh:
		t.Fatalf("expected '播放这个。' to be held, got immediate dispatch %+v", ev)
	case <-time.After(60 * time.Millisecond):
	}
	// Simulate user already speaking continuation when hold timer fires -> must defer, NOT flush early!
	asr.vadMu.Lock()
	asr.inSpeech = true
	asr.vadMu.Unlock()
	time.Sleep(240 * time.Millisecond)
	select {
	case ev := <-gotCh:
		t.Fatalf("expected hold timer deferred while inSpeech=true, got %+v", ev)
	default:
	}
	asr.vadMu.Lock()
	asr.inSpeech = false
	asr.vadMu.Unlock()
	mu.Lock()
	transcript = "《西游记》的故事。"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06, inFollowUp: false})
	select {
	case ev := <-gotCh:
		if ev.Text != "播放这个《西游记》的故事。" || ev.IsFollowUp {
			t.Fatalf("expected coalesced Turn-1 '播放这个《西游记》的故事。' (IsFollowUp=false), got %+v", ev)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for coalesced utterance")
	}

	// 2) Fresh full command continuation replaces dangling fragment without duplicating verb.
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
	mu.Lock()
	transcript = "播放这个"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	mu.Lock()
	transcript = "播放《西游记》。"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	ev2 := <-gotCh
	if ev2.Text != "播放《西游记》。" {
		t.Fatalf("expected fresh command replacement '播放《西游记》。', got %q", ev2.Text)
	}

	// 3) Song title starting with single-char verb ("听海。") must merge instead of replacing.
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
	mu.Lock()
	transcript = "播放这个"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	mu.Lock()
	transcript = "听海。"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	ev3 := <-gotCh
	if ev3.Text != "播放这个听海。" {
		t.Fatalf("expected single-char verb song title merged to '播放这个听海。', got %q", ev3.Text)
	}

	// 4) Complete commands pass through immediately with 0ms hold.
	for _, complete := range []string{"播放《青花瓷》。", "换一首", "暂停"} {
		_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
		mu.Lock()
		transcript = complete
		mu.Unlock()
		asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
		select {
		case ev := <-gotCh:
			if ev.Text != complete {
				t.Fatalf("expected immediate %q, got %q", complete, ev.Text)
			}
		default:
			t.Fatalf("expected %q dispatched immediately without hold", complete)
		}
	}

	// 5) Hold timeout flushes the dangling utterance if user stays silent.
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
	mu.Lock()
	transcript = "帮我放"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	select {
	case ev := <-gotCh:
		if ev.Text != "帮我放" || ev.IsFollowUp {
			t.Fatalf("expected flushed '帮我放' (IsFollowUp=false), got %+v", ev)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for held incomplete utterance to flush")
	}

	// 6) ReloadConfig hot-reloads custom incomplete_phrases and incomplete_hold_ms=0 disables holding.
	reloadCfg := gateway.DefaultConfig()
	reloadCfg.ASR = asr.cfg
	reloadCfg.ASR.IncompletePhrases = []string{"再来点"}
	if err := asr.ReloadConfig(reloadCfg); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
	mu.Lock()
	transcript = "再来点"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	select {
	case ev := <-gotCh:
		t.Fatalf("expected custom incomplete phrase '再来点' held, got %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
	mu.Lock()
	transcript = "周杰伦"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	if ev := <-gotCh; ev.Text != "再来点周杰伦" {
		t.Fatalf("expected custom incomplete phrase coalesced to '再来点周杰伦', got %q", ev.Text)
	}

	reloadCfg.ASR.IncompleteHoldMs = intPtr(0)
	if err := asr.ReloadConfig(reloadCfg); err != nil {
		t.Fatalf("ReloadConfig disable: %v", err)
	}
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", &kws))
	mu.Lock()
	transcript = "播放这个"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: pcm, cfg: asr.cfg, speakerID: "mom", peakRMS: 0.06})
	select {
	case ev := <-gotCh:
		if ev.Text != "播放这个" {
			t.Fatalf("expected immediate '播放这个' when hold disabled, got %q", ev.Text)
		}
	default:
		t.Fatal("expected incomplete_hold_ms=0 to dispatch immediately")
	}
}

func TestASRSkillShortEchoBlipExpiresAndSoftFarFieldHeldInQuietRoom(t *testing.T) {
	now := time.Date(2026, 12, 28, 11, 40, 9, 0, time.UTC)
	var nowMu sync.Mutex
	adv := func(d time.Duration) { nowMu.Lock(); now = now.Add(d); nowMu.Unlock() }

	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:        true,
		BaseURL:        "http://127.0.0.1:1",
		Model:          "qwen3-asr",
		Language:       "zh",
		TimeoutSec:     5,
		RMSThreshold:   0.013,
		SilenceMs:      1050,
		MinSpeechMs:    200,
		MaxUtteranceMs: 8000,
		PreRollMs:      160,
		SampleRate:     16000,
		WakeWindowSec:  8,
	}, "", http.DefaultClient)
	asr.nowFunc = func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return now }
	_, _ = asr.OnEvent(context.Background(), nil, gateway.NewEvent("kws", nil))

	// Feed quiet room frames (rms ~0.002, amp=66) so noiseFloorRMS adapts down below 0.003.
	quiet := makePCMFrame(1280, 66)
	for i := 0; i < 40; i++ {
		_ = asr.OnStream(context.Background(), nil, gateway.NewStream("record", quiet, nil))
		adv(80 * time.Millisecond)
	}

	// 1) 160ms "我在" echo blip (rms=0.0176, amp=577) followed by 720ms quiet silence:
	//    must expire at <= 400ms (NOT stay open until 1050ms!) and NOT contaminate speech 720ms later.
	echoBlip := makePCMFrame(1280, 577)
	for i := 0; i < 2; i++ {
		_ = asr.OnStream(context.Background(), nil, gateway.NewStream("record", echoBlip, nil))
		adv(80 * time.Millisecond)
	}
	for i := 0; i < 5; i++ { // 400ms silence -> blip must expire now!
		_ = asr.OnStream(context.Background(), nil, gateway.NewStream("record", quiet, nil))
		adv(80 * time.Millisecond)
	}
	asr.vadMu.Lock()
	blipStillIn := asr.inSpeech
	asr.vadMu.Unlock()
	if blipStillIn {
		t.Fatal("expected <min_speech_ms echo blip to expire after 400ms silence even when silence_ms=1050")
	}

	// Wait 640ms more quiet (> 600ms turn1CarryTTL) so echo carry also expires before real speech.
	for i := 0; i < 8; i++ {
		_ = asr.OnStream(context.Background(), nil, gateway.NewStream("record", quiet, nil))
		adv(80 * time.Millisecond)
	}

	// 2) User speaks loud plosive "播" (rms=0.0447, amp=1465) followed by soft far-field "放这个" (rms=0.0094 & 0.0077):
	//    soft syllables MUST remain held as speech (silenceMs == 0), never treated as silence!
	loudSyllable := makePCMFrame(1280, 1465)
	softSyllable1 := makePCMFrame(1280, 308) // rms=0.0094
	softSyllable2 := makePCMFrame(1280, 252) // rms=0.0077
	for _, f := range [][]byte{loudSyllable, loudSyllable, loudSyllable, loudSyllable, softSyllable1, softSyllable2} {
		_ = asr.OnStream(context.Background(), nil, gateway.NewStream("record", f, nil))
		adv(80 * time.Millisecond)
	}
	asr.vadMu.Lock()
	heldInSpeech := asr.inSpeech
	heldSilMs := asr.silenceMs
	heldSpeechMs := asr.speechMs
	asr.vadMu.Unlock()
	if !heldInSpeech || heldSilMs != 0 || heldSpeechMs < 480 {
		t.Fatalf("expected soft far-field syllables held as speech (inSpeech=true, silenceMs=0, speechMs>=480), got inSpeech=%v silenceMs=%d speechMs=%d", heldInSpeech, heldSilMs, heldSpeechMs)
	}

	// 3) Cresty far-field speech with overall_rms=0.0135 (<0.015) and peak=0.15 (>0.025) MUST be boosted (>1.0x).
	buf := make([]byte, 16000*2) // 1s
	for i := 0; i < 800; i++ {   // 50ms speech burst with amp=4915 (peak=0.15) -> overall rms ≈ 0.033; use 15ms burst -> overall rms ≈ 0.013
		if i < 130 {
			binary.LittleEndian.PutUint16(buf[i*2:], uint16(int16(4915)))
		}
	}
	_, g := normalizeASRPCMWithCap(buf, asrMaxGainFirstTurn)
	if g <= 1.5 {
		t.Fatalf("expected cresty far-field speech (peak=0.15, rms~0.0135) boosted >1.5x, got %.2fx", g)
	}
}

func TestASRSkillElevatedAmbientFloorCutsCleanlyAndDanglingExtraGrace(t *testing.T) {
	var mu sync.Mutex
	transcript := "声音小一点。"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tx := transcript
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"text": tx})
	}))
	defer srv.Close()

	intPtr := func(v int) *int { return &v }
	asr := NewASRSkill(gateway.ASRConfig{
		Enabled:          true,
		BaseURL:          srv.URL,
		Model:            "qwen3-asr",
		Language:         "zh",
		TimeoutSec:       5,
		RMSThreshold:     0.013,
		SilenceMs:        800,
		MinSpeechMs:      200,
		MaxUtteranceMs:   8000,
		PreRollMs:        0,
		SampleRate:       16000,
		WakeWindowSec:    8,
		IncompleteHoldMs: intPtr(220),
	}, "", srv.Client())

	gotCh := make(chan device.InstructionEvent, 4)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		gotCh <- device.ParseInstructionEvent(*ev.Data)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = asr.Shutdown() }()
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", nil))

	// 1) Simulate morning elevated ambient floor ~0.030 (amp=983) already adapted.
	asr.vadMu.Lock()
	asr.ambientRMS = 0.030
	asr.vadMu.Unlock()
	ambNoise := makePCMFrame(1280, 983) // rms=0.030
	for i := 0; i < 6; i++ {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", ambNoise, nil))
	}
	asr.vadMu.Lock()
	falseOnset := asr.inSpeech
	asr.vadMu.Unlock()
	if falseOnset {
		t.Fatal("expected elevated ambient noise 0.030 NOT to trigger onset when ambientRMS=0.030")
	}

	// Real speech (rms=0.080, amp=2621) for 480ms followed by steady 0.030 ambient noise cuts at 800ms (10 frames), NOT 8000ms.
	voice := makePCMFrame(1280, 2621)
	for i := 0; i < 6; i++ {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", voice, nil))
	}
	cutAt := -1
	for i := 1; i <= 15; i++ {
		_ = asr.OnStream(ctx, nil, gateway.NewStream("record", ambNoise, nil))
		asr.vadMu.Lock()
		inSp := asr.inSpeech
		asr.vadMu.Unlock()
		if !inSp {
			cutAt = i * 80
			break
		}
	}
	if cutAt < 480 || cutAt > 1040 {
		t.Fatalf("expected clean cut under elevated 0.030 ambient floor in 480..1040ms, got %dms", cutAt)
	}
	select {
	case ev := <-gotCh:
		if ev.Text != "声音小一点。" {
			t.Fatalf("unexpected transcript: %q", ev.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for elevated-floor utterance")
	}

	// 2) Dangling short prefix ("播放") receives +450ms extra hold grace (220 + 450 = 670ms).
	_, _ = asr.OnEvent(ctx, nil, gateway.NewEvent("kws", nil))
	mu.Lock()
	transcript = "播放"
	mu.Unlock()
	asr.processJob(ctx, asrJob{pcm: makePCMFrame(16000, 1200), cfg: asr.cfg, speakerID: "我", peakRMS: 0.06})
	select {
	case ev := <-gotCh:
		t.Fatalf("expected dangling '播放' still held past base 220ms (+450ms grace), got %+v", ev)
	case <-time.After(380 * time.Millisecond):
	}
	select {
	case ev := <-gotCh:
		if ev.Text != "播放" {
			t.Fatalf("expected flushed '播放', got %q", ev.Text)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for dangling '播放' flush after 670ms")
	}
}

func TestASRSkillProcessJobBodyTimeoutDoesNotHangWorker(t *testing.T) {
	prevMin := asrMinJobTimeout
	asrMinJobTimeout = 300 * time.Millisecond
	defer func() { asrMinJobTimeout = prevMin }()

	var hitCount int
	var mu sync.Mutex
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hitCount++
		n := hitCount
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-release
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"恢复正常"}`))
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	cfg := gateway.DefaultConfig().ASR
	cfg.Enabled = true
	cfg.BaseURL = srv.URL
	cfg.TimeoutSec = 0 // forces minimum asrMinJobTimeout (300ms)
	cfg.SampleRate = 16000
	cfg.SilenceMs = 400
	asr := NewASRSkill(cfg, "", nil)
	asr.cfg.TimeoutSec = 0 // bypass 15s default so totalTimeout uses asrMinJobTimeout (300ms)
	gotCh := make(chan string, 1)
	asr.SetDispatcher(func(_ context.Context, _ *device.Session, ev gateway.Event) error {
		if ev.Event == "instruction" && ev.Data != nil {
			gotCh <- device.ParseInstructionEvent(*ev.Data).Text
		}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := asr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = asr.Shutdown() }()

	// First request hangs in body after 200 OK header; must abort cleanly within <1.5s.
	t0 := time.Now()
	asr.processJob(ctx, asrJob{pcm: makePCMFrame(16000, 1200), cfg: asr.cfg, speakerID: "default", peakRMS: 0.08})
	if elapsed := time.Since(t0); elapsed > 1500*time.Millisecond {
		t.Fatalf("expected stalled ASR body to abort quickly, took %v", elapsed)
	}

	// Second request on the same worker must succeed immediately.
	asr.enqueueJob(asrJob{pcm: makePCMFrame(16000, 1200), cfg: asr.cfg, speakerID: "default", peakRMS: 0.08})
	select {
	case txt := <-gotCh:
		if txt != "恢复正常" {
			t.Fatalf("unexpected recovery transcript: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not recover after stalled ASR body")
	}
}
