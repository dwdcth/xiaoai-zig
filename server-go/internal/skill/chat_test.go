package skill

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
)

type fakeLLM struct {
	mu      sync.Mutex
	lastReq provider.ChatRequest
	chunks  []string
	delay   time.Duration
}

func (f *fakeLLM) Name() string { return "fake" }

func (f *fakeLLM) StreamChat(ctx context.Context, req provider.ChatRequest) (provider.LLMStream, error) {
	f.mu.Lock()
	f.lastReq = req
	f.mu.Unlock()
	return &fakeStream{ctx: ctx, chunks: f.chunks, delay: f.delay}, nil
}

type fakeStream struct {
	ctx    context.Context
	chunks []string
	idx    int
	delay  time.Duration
}

func (s *fakeStream) Recv() (provider.ChatChunk, error) {
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		defer timer.Stop()
		select {
		case <-s.ctx.Done():
			return provider.ChatChunk{}, s.ctx.Err()
		case <-timer.C:
		}
	}
	if err := s.ctx.Err(); err != nil {
		return provider.ChatChunk{}, err
	}
	if s.idx >= len(s.chunks) {
		return provider.ChatChunk{}, io.EOF
	}
	ch := s.chunks[s.idx]
	s.idx++
	return provider.ChatChunk{Content: ch}, nil
}

func (s *fakeStream) Close() error { return nil }

func newMockSession(t *testing.T) (*device.Session, *[]string, *[]string, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var spoken []string
	var cmds []string

	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	t.Cleanup(handlers.Close)
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := device.NewSession(mgr)
	sess.Attach()

	rpc.Init(func(req gateway.Request) error {
		mu.Lock()
		cmds = append(cmds, req.Command)
		if req.Command == "run_shell" && req.Payload != nil {
			var script string
			_ = json.Unmarshal(*req.Payload, &script)
			spoken = append(spoken, script)
		}
		mu.Unlock()

		if req.Command == "run_shell" {
			raw := json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
			rpc.OnResponse(gateway.Response{ID: req.ID, Data: &raw})
		} else {
			resp := gateway.SuccessResponse()
			resp.ID = req.ID
			rpc.OnResponse(resp)
		}
		return nil
	})
	return sess, &spoken, &cmds, &mu
}

func TestChatSkillStreamToSentenceTTSAndHistory(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{"请"}
	cfg.ReplyPrefix = "AI回复"
	cfg.Context.HistoryMaxLength = 2
	cfg.Prompt.InjectTime = true
	cfg.Prompt.System = "系统提示 {{date}}"

	llm := &fakeLLM{chunks: []string{"你好", "世界。", "第二句", "内容！", "尾巴"}}
	chat := NewChatSkill(cfg, llm, "test-model")
	chat.nowFunc = func() time.Time {
		return time.Date(2026, 12, 26, 18, 30, 0, 0, time.FixedZone("CST", 8*3600))
	}

	sess, spoken, _, mu := newMockSession(t)
	if err := chat.HandleText(context.Background(), sess, "请问今天怎么样"); err != nil {
		t.Fatalf("HandleText: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), *spoken...)
	mu.Unlock()

	want := []string{
		"/usr/sbin/tts_play.sh 'AI回复'",
		"/usr/sbin/tts_play.sh '你好世界。'",
		"/usr/sbin/tts_play.sh '第二句内容！'",
		"/usr/sbin/tts_play.sh '尾巴'",
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d TTS calls, got %d: %v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("TTS[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Verify {{date}} and time injection without mutating stored history.
	if err := chat.HandleText(context.Background(), sess, "请再说一句"); err != nil {
		t.Fatalf("second HandleText: %v", err)
	}
	llm.mu.Lock()
	msgs := llm.lastReq.Messages
	llm.mu.Unlock()
	if len(msgs) != 4 { // system + prev user + prev assistant + current user
		t.Fatalf("expected 4 messages with history max=2, got %d: %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Content, "2026年12月26日") {
		t.Fatalf("expected injected date in system prompt, got %q", msgs[0].Content)
	}
	if msgs[1].Content != "请问今天怎么样" {
		t.Fatalf("history should not include time prefix, got %q", msgs[1].Content)
	}
}

func TestChatSkillCustomReplyAndInterrupt(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{"请"}
	cfg.CustomReplies = []gateway.CustomReply{
		{Match: "测试播放文字", Text: "你好呀"},
	}
	chat := NewChatSkill(cfg, &fakeLLM{chunks: []string{"慢速", "回复。"}, delay: 100 * time.Millisecond}, "m")
	sess, _, cmds, mu := newMockSession(t)

	// Custom reply waits synchronously for stop_tts then speaks text without LLM.
	if err := chat.HandleText(context.Background(), sess, "测试播放文字"); err != nil {
		t.Fatalf("custom reply: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	hasRunShell := false
	for _, c := range *cmds {
		if c == "run_shell" {
			hasRunShell = true
		}
	}
	mu.Unlock()
	if !hasRunShell {
		t.Fatalf("expected custom reply to call run_shell, cmds=%v", *cmds)
	}

	// KWS event triggers stop_tts interrupt.
	mu.Lock()
	*cmds = nil
	mu.Unlock()
	if handled, err := chat.OnEvent(context.Background(), sess, gateway.NewEvent("kws", nil)); err != nil || !handled {
		t.Fatalf("OnEvent kws: handled=%v err=%v", handled, err)
	}
	mu.Lock()
	gotCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	if len(gotCmds) != 1 || gotCmds[0] != "stop_tts" {
		t.Fatalf("expected single stop_tts command on kws, got %v", gotCmds)
	}
}

type stubSkill struct {
	name   string
	events []string
}

func (s *stubSkill) Name() string { return s.name }
func (s *stubSkill) OnEvent(_ context.Context, _ *device.Session, e gateway.Event) (bool, error) {
	s.events = append(s.events, e.Event)
	return false, nil
}
func (s *stubSkill) Stop() {}

type stubStreamSkill struct {
	stubSkill
	tags    []string
	streams []string
}

func (s *stubStreamSkill) StreamTags() []string { return s.tags }
func (s *stubStreamSkill) OnStream(_ context.Context, _ *device.Session, st gateway.Stream) error {
	s.streams = append(s.streams, st.Tag)
	return nil
}

func TestRouterFansOutToAllSkills(t *testing.T) {
	a := &stubSkill{name: "a"}
	b := &stubSkill{name: "b"}
	r := NewRouter(a, b)
	sess, _, _, _ := newMockSession(t)
	r.Attach(sess)

	ev := gateway.NewEvent("instruction", nil)
	if err := r.DispatchEvent(context.Background(), sess, ev); err != nil {
		t.Fatalf("DispatchEvent: %v", err)
	}
	if len(a.events) != 1 || len(b.events) != 1 {
		t.Fatalf("expected both skills to see event: a=%v b=%v", a.events, b.events)
	}
}

func TestRouterSuppressesChatOnWeatherAndStopAndFiltersStreams(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{"请", "你"}
	cfg.Interrupt.Keywords = []string{"闭嘴", "停止"}
	cfg.ReplyPrefix = ""

	var llmCalls int
	var llmMu sync.Mutex
	countingLLM := &countingFakeLLM{
		onCall: func() {
			llmMu.Lock()
			llmCalls++
			llmMu.Unlock()
		},
		chunks: []string{"不应触发。"},
	}

	chat := NewChatSkill(cfg, countingLLM, "test")
	cur := 20.0
	fetcher := &fakeWeatherFetcher{
		report: WeatherReport{Condition: "晴", TempMinC: 10, TempMaxC: 22, CurrentTemp: &cur},
	}
	weather := NewWeatherSkill(gateway.WeatherConfig{Enabled: true, DefaultCity: "北京", TimeoutSec: 5}, "", fetcher)

	musicDir := t.TempDir()
	writeSkillWAV(t, musicDir+"/晴天.wav", 16000, 16000*2)
	noWatch := 0.0
	mCfg := cfg.Music
	mCfg.Enabled = true
	mCfg.Dirs = []string{musicDir}
	mCfg.HTTP.Port = 0
	mCfg.Search.IndexFile = musicDir + "/idx.json"
	mCfg.Search.DirWatchIntervalSec = &noWatch
	mCfg.History.File = musicDir + "/story.json"
	mCfg.History.MusicFile = musicDir + "/music.json"
	mCfg.History.FavoritesFile = musicDir + "/fav.json"
	mCfg.History.StateDB = musicDir + "/state.db"
	mCfg.Player.StatusPollSec = intPtr(0)
	musicSk := NewMusicSkill(mCfg, nil)

	// Deliberately register chat first to verify priority ordering puts music & weather before chat.
	router := NewRouter(chat, weather, musicSk)
	if names := router.Names(); strings.Join(names, ",") != "music,weather,chat" {
		t.Fatalf("unexpected priority order: %v", names)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := router.StartAll(ctx); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	defer func() { _ = router.ShutdownAll() }()

	sess, spoken, cmds, mu := newMockSession(t)
	makeInstr := func(text string) gateway.Event {
		line := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"` + text + `"}]}}`
		payload, _ := json.Marshal(map[string]string{"NewLine": line})
		raw := json.RawMessage(payload)
		return gateway.NewEvent("instruction", &raw)
	}

	// 1. "请查一下北京天气" matches both weather AND call_ai_keywords("请"); chat must be suppressed.
	if err := router.DispatchEvent(ctx, sess, makeInstr("请查一下北京天气")); err != nil {
		t.Fatalf("DispatchEvent weather: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*spoken)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond)
	llmMu.Lock()
	gotCalls := llmCalls
	llmMu.Unlock()
	mu.Lock()
	gotSpoken := append([]string(nil), *spoken...)
	gotCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("expected chat LLM suppressed on weather query, got %d calls", gotCalls)
	}
	if len(gotSpoken) != 1 || !strings.Contains(gotSpoken[0], "北京今天晴") {
		t.Fatalf("expected single weather TTS reply, got %v", gotSpoken)
	}
	for _, c := range gotCmds {
		if c == "stop_tts" {
			t.Fatalf("unexpected stop_tts during weather query: cmds=%v", gotCmds)
		}
	}

	// 2a. With NO active music session, "停止" falls through to chat so TTS is interrupted silently.
	mu.Lock()
	*cmds = nil
	*spoken = nil
	mu.Unlock()
	if err := router.DispatchEvent(ctx, sess, makeInstr("停止")); err != nil {
		t.Fatalf("DispatchEvent stop (no music): %v", err)
	}
	mu.Lock()
	noMusicCmds := append([]string(nil), *cmds...)
	noMusicSpoken := append([]string(nil), *spoken...)
	mu.Unlock()
	if len(noMusicCmds) != 1 || noMusicCmds[0] != "stop_tts" {
		t.Fatalf("expected chat stop_tts when no music session is active, cmds=%v", noMusicCmds)
	}
	if len(noMusicSpoken) != 0 {
		t.Fatalf("expected no music TTS reply when no music session is active, spoken=%v", noMusicSpoken)
	}

	// 2b. With an active music session, "停止" is consumed by music and chat stop_tts must be suppressed.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && musicSk.Status().IndexedCount < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	if err := router.DispatchEvent(ctx, sess, makeInstr("播放晴天")); err != nil {
		t.Fatalf("DispatchEvent play: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !musicSk.Status().Playing {
		time.Sleep(15 * time.Millisecond)
	}
	if !musicSk.Status().Playing {
		t.Fatal("expected music session playing before stop suppression test")
	}
	mu.Lock()
	*cmds = nil
	*spoken = nil
	mu.Unlock()
	if err := router.DispatchEvent(ctx, sess, makeInstr("停止")); err != nil {
		t.Fatalf("DispatchEvent stop (active music): %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*spoken)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	stopCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	for _, c := range stopCmds {
		if c == "stop_tts" {
			t.Fatalf("expected chat stop_tts suppressed when music session handled 停止, cmds=%v", stopCmds)
		}
	}

	// 3. kws event must still reach chat to emit stop_tts even though weather also observes it.
	mu.Lock()
	*cmds = nil
	mu.Unlock()
	if err := router.DispatchEvent(ctx, sess, gateway.NewEvent("kws", nil)); err != nil {
		t.Fatalf("DispatchEvent kws: %v", err)
	}
	mu.Lock()
	kwsCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	if len(kwsCmds) != 1 || kwsCmds[0] != "stop_tts" {
		t.Fatalf("expected single stop_tts on kws, got %v", kwsCmds)
	}

	// 4. Stream dispatch invokes only subscribed StreamSkill instances matching tag.
	recSub := &stubStreamSkill{stubSkill: stubSkill{name: "rec"}, tags: []string{"record"}}
	allSub := &stubStreamSkill{stubSkill: stubSkill{name: "all"}}
	router.Register(recSub)
	router.Register(allSub)
	if err := router.DispatchStream(ctx, sess, gateway.NewStream("play", []byte{1, 2}, nil)); err != nil {
		t.Fatalf("DispatchStream play: %v", err)
	}
	if err := router.DispatchStream(ctx, sess, gateway.NewStream("record", []byte{3, 4}, nil)); err != nil {
		t.Fatalf("DispatchStream record: %v", err)
	}
	if strings.Join(recSub.streams, ",") != "record" {
		t.Fatalf("expected recSub to receive only record, got %v", recSub.streams)
	}
	if strings.Join(allSub.streams, ",") != "play,record" {
		t.Fatalf("expected allSub to receive play,record, got %v", allSub.streams)
	}
}

type countingFakeLLM struct {
	onCall func()
	chunks []string
}

func (f *countingFakeLLM) Name() string { return "counting-fake" }

func (f *countingFakeLLM) StreamChat(ctx context.Context, _ provider.ChatRequest) (provider.LLMStream, error) {
	if f.onCall != nil {
		f.onCall()
	}
	return &fakeStream{ctx: ctx, chunks: f.chunks}, nil
}

func TestChatSkillSpeakerMemoryIsolationAndFacts(t *testing.T) {
	store, err := memory.Open(":memory:")
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	defer store.Close()

	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{"请"}
	cfg.ReplyPrefix = ""
	cfg.Prompt.InjectTime = false
	cfg.Context.HistoryMaxLength = 6
	cfg.Memory.Enabled = true

	llm := &fakeLLM{chunks: []string{"记住了。"}}
	chat := NewChatSkill(cfg, llm, "m")
	chat.SetMemory(store)
	sess, _, _, _ := newMockSession(t)

	// Mom stores a fact.
	if err := chat.HandleTextForSpeaker(context.Background(), sess, "mom", "请记住我最喜欢爵士乐"); err != nil {
		t.Fatalf("mom turn 1: %v", err)
	}
	// Kid asks a question; mom's fact and history must NOT leak into kid's prompt.
	if err := chat.HandleTextForSpeaker(context.Background(), sess, "kid", "请给我讲个笑话"); err != nil {
		t.Fatalf("kid turn 1: %v", err)
	}
	llm.mu.Lock()
	kidReq := llm.lastReq
	llm.mu.Unlock()
	if kidReq.SpeakerID != "kid" || kidReq.SessionKey != "speaker:kid" {
		t.Fatalf("unexpected kid request routing: %+v", kidReq)
	}
	for _, m := range kidReq.Messages {
		if strings.Contains(m.Content, "爵士乐") {
			t.Fatalf("mom's fact/history leaked to kid: %+v", kidReq.Messages)
		}
	}

	// Mom asks a follow-up; her fact and history MUST be injected.
	if err := chat.HandleTextForSpeaker(context.Background(), sess, "mom", "请推荐一首歌"); err != nil {
		t.Fatalf("mom turn 2: %v", err)
	}
	llm.mu.Lock()
	momReq := llm.lastReq
	llm.mu.Unlock()
	if !strings.Contains(momReq.Messages[0].Content, "爵士乐") {
		t.Fatalf("expected mom's fact injected in system prompt, got %+v", momReq.Messages)
	}
}

type fakePCMTTS struct {
	mu        sync.Mutex
	sentences []string
	pcm       []byte
}

func (f *fakePCMTTS) Synthesize24k(_ context.Context, text string, onPCM func([]byte) error) error {
	f.mu.Lock()
	f.sentences = append(f.sentences, text)
	f.mu.Unlock()
	return onPCM(f.pcm)
}

func TestChatSkillPCMTTSStreaming(t *testing.T) {
	var mu sync.Mutex
	var starts, stops, shells, binFrames int

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("websocket.Accept: %v", err)
			return
		}
		defer conn.CloseNow()
		for {
			typ, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				mu.Lock()
				binFrames++
				mu.Unlock()
				continue
			}
			msg, err := gateway.ParseTextMessage(data)
			if err != nil || msg.Request == nil {
				continue
			}
			mu.Lock()
			switch msg.Request.Command {
			case "start_play":
				starts++
			case "stop_play":
				stops++
			case "run_shell":
				shells++
			}
			mu.Unlock()
			resp := gateway.SuccessResponse()
			resp.ID = msg.Request.ID
			raw, _ := gateway.MarshalResponse(resp)
			_ = conn.Write(r.Context(), websocket.MessageText, raw)
		}
	}))
	defer wsSrv.Close()

	clientConn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer clientConn.CloseNow()

	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	mgr.Init(clientConn)
	go func() { _ = mgr.ProcessMessages() }()
	sess := device.NewSession(mgr)
	sess.Attach()

	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{}
	cfg.ReplyPrefix = ""
	cfg.Prompt.InjectTime = false

	llm := &fakeLLM{chunks: []string{"今天天气很好，", "适合出门散步。"}}
	chat := NewChatSkill(cfg, llm, "m")
	tts := &fakePCMTTS{pcm: make([]byte, 1920)}
	chat.SetPCMTTS(tts)

	if err := chat.HandleText(context.Background(), sess, "天气怎样"); err != nil {
		t.Fatalf("HandleText pcm tts: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := binFrames >= 2 && stops >= 1
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	gotStarts, gotStops, gotShells, gotBins := starts, stops, shells, binFrames
	mu.Unlock()

	if gotStarts != 1 || gotStops != 1 || gotShells != 0 || gotBins != 2 {
		t.Fatalf("expected 1 start_play, 1 stop_play, 0 run_shell, 2 binary frames; got starts=%d stops=%d shells=%d bins=%d",
			gotStarts, gotStops, gotShells, gotBins)
	}
	tts.mu.Lock()
	defer tts.mu.Unlock()
	if len(tts.sentences) != 2 || tts.sentences[0] != "今天天气很好，" || tts.sentences[1] != "适合出门散步。" {
		t.Fatalf("unexpected PCM TTS sentences (expected 6-rune first clause split): %#v", tts.sentences)
	}
}

type errPCMTTS struct {
	err error
}

func (e *errPCMTTS) Synthesize24k(_ context.Context, _ string, _ func([]byte) error) error {
	return e.err
}

func TestChatSkillStreamAndPlayErrorDoesNotDeadlock(t *testing.T) {
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			typ, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			msg, err := gateway.ParseTextMessage(data)
			if err != nil || msg.Request == nil {
				continue
			}
			resp := gateway.SuccessResponse()
			resp.ID = msg.Request.ID
			raw, _ := gateway.MarshalResponse(resp)
			_ = conn.Write(r.Context(), websocket.MessageText, raw)
		}
	}))
	defer wsSrv.Close()

	clientConn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer clientConn.CloseNow()

	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	mgr.Init(clientConn)
	go func() { _ = mgr.ProcessMessages() }()
	sess := device.NewSession(mgr)
	sess.Attach()

	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{}
	cfg.ReplyPrefix = "好"
	cfg.Prompt.InjectTime = false

	// Prefix + multiple sentences ensures enqueue() consumes the single error from errCh
	// before close(sentenceCh) and the final read from errCh (Y-1 regression test).
	llm := &fakeLLM{chunks: []string{"第一句话。", "第二句话。", "第三句话。"}}
	chat := NewChatSkill(cfg, llm, "m")
	wantErr := errors.New("tts synth failed")
	chat.SetPCMTTS(&errPCMTTS{err: wantErr})

	done := make(chan error, 1)
	go func() {
		done <- chat.HandleText(context.Background(), sess, "你好")
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from failing PCM TTS, got nil")
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected error wrapping %v, got %v", wantErr, err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ChatSkill.HandleText deadlocked on errCh after PCM TTS error")
	}
}

func TestSanitizeForTTS(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"🦀 好嘞，来一个短的：", "好嘞，来一个短的："},
		{"**《三 MB 的灯》**", "《三 MB 的灯》"},
		{"听起来你有点无奈 😮\u200d💨 能说说吗？", "听起来你有点无奈 能说说吗？"},
		{"收到 ✅ 有事儿随时说。", "收到 有事儿随时说。"},
		{"请查看[这里](https://example.com/a)吧", "请查看这里吧"},
		{"- 第一条\n> 引用 `代码` ~~删除~~", "第一条 引用 代码 删除"},
		{"🙂", ""},
		{"--- ***", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := sanitizeForTTS(tc.in); got != tc.want {
			t.Errorf("sanitizeForTTS(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPCMPacerPacingDrainAndCancel(t *testing.T) {
	// 1. Pre-buffer chunks send immediately, then excess bytes are paced at bytesPerS.
	p := pcmPacer{bytesPerS: 48000, prebufB: 4800} // 100ms prebuffer
	t0 := time.Now()
	var sent int
	sendFn := func(b []byte) error { sent += len(b); return nil }
	if err := p.send(context.Background(), make([]byte, 4800), sendFn); err != nil {
		t.Fatalf("first send: %v", err)
	}
	if err := p.send(context.Background(), make([]byte, 4800), sendFn); err != nil {
		t.Fatalf("second send: %v", err)
	}
	if err := p.send(context.Background(), make([]byte, 2400), sendFn); err != nil {
		t.Fatalf("third send: %v", err)
	}
	if sent != 12000 {
		t.Fatalf("expected 12000 bytes sent, got %d", sent)
	}
	// Total 250ms audio with 100ms prebuffer => should have waited ~100ms on 3rd send.
	if dt := time.Since(t0); dt < 60*time.Millisecond {
		t.Fatalf("expected pacing delay >=60ms, got %v", dt)
	}

	// 2. Cancelled context skips drain immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t1 := time.Now()
	p.drain(ctx, 750*time.Millisecond)
	if dt := time.Since(t1); dt > 30*time.Millisecond {
		t.Fatalf("expected cancelled drain to return immediately, took %v", dt)
	}

	// 3. Active drain waits up to maxDrain.
	t2 := time.Now()
	p.drain(context.Background(), 60*time.Millisecond)
	if dt := time.Since(t2); dt < 45*time.Millisecond || dt > 250*time.Millisecond {
		t.Fatalf("unexpected bounded drain duration: %v", dt)
	}
}

func TestChatSkillInterruptTurnSerializesStopTTSBeforeNewReply(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = nil
	cfg.ReplyPrefix = ""
	chat := NewChatSkill(cfg, &fakeLLM{chunks: []string{"你好。", "再见。"}, delay: 120 * time.Millisecond}, "m")
	sess, _, cmds, mu := newMockSession(t)

	// 1. Idle turn must NOT emit spurious stop_tts.
	chat.OnMessageForSpeaker(sess, "default", "第一句")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*cmds)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	idleCmds := append([]string(nil), *cmds...)
	*cmds = nil
	mu.Unlock()
	if len(idleCmds) == 0 || idleCmds[0] != "run_shell" {
		t.Fatalf("expected idle turn to start with run_shell (no spurious stop_tts), got %v", idleCmds)
	}

	// 2. Interrupting while first turn is still running MUST send stop_tts BEFORE the second turn's run_shell.
	chat.OnMessageForSpeaker(sess, "default", "第二句")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		hasStop, hasShellAfterStop := false, false
		for _, c := range *cmds {
			if c == "stop_tts" {
				hasStop = true
			} else if hasStop && c == "run_shell" {
				hasShellAfterStop = true
				break
			}
		}
		mu.Unlock()
		if hasShellAfterStop {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	stopIdx, shellAfterIdx := -1, -1
	for i, c := range gotCmds {
		if c == "stop_tts" && stopIdx == -1 {
			stopIdx = i
		} else if stopIdx != -1 && c == "run_shell" && shellAfterIdx == -1 {
			shellAfterIdx = i
		}
	}
	if stopIdx == -1 || shellAfterIdx == -1 || stopIdx >= shellAfterIdx {
		t.Fatalf("expected stop_tts before second turn run_shell, got %v", gotCmds)
	}

	chat.Stop()
}

func TestChatSkillExitInstructionClosesWakeWindowAndSpeaksFarewell(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{}
	cfg.Interrupt.ExitReply = "好的，有需要再叫我"
	llm := &fakeLLM{chunks: []string{"不应调用"}}
	chat := NewChatSkill(cfg, llm, "m")
	sess, _, cmds, mu := newMockSession(t)

	var exitMu sync.Mutex
	exitCalls := 0
	chat.SetOnDialogExit(func() {
		exitMu.Lock()
		exitCalls++
		exitMu.Unlock()
	})

	raw := json.RawMessage(`{"NewLine":"{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"results\":[{\"text\":\"退出。\"}]}}"}`)
	handled, err := chat.OnEvent(context.Background(), sess, gateway.NewEvent("instruction", &raw))
	if err != nil || !handled {
		t.Fatalf("OnEvent exit: handled=%v err=%v", handled, err)
	}

	// Wait for farewell run_shell, finish_dialog, and second onDialogExit call.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		exitMu.Lock()
		ec := exitCalls
		exitMu.Unlock()
		mu.Lock()
		hasShell, hasFinish := false, false
		for _, c := range *cmds {
			if c == "run_shell" {
				hasShell = true
			} else if c == "finish_dialog" {
				hasFinish = true
			}
		}
		mu.Unlock()
		if ec >= 2 && hasShell && hasFinish {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	exitMu.Lock()
	ec := exitCalls
	exitMu.Unlock()
	if ec != 2 {
		t.Fatalf("expected onDialogExit called twice (immediate + post-farewell), got %d", ec)
	}
	mu.Lock()
	gotCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	shellIdx, finishIdx := -1, -1
	for i, c := range gotCmds {
		if c == "run_shell" && shellIdx == -1 {
			shellIdx = i
		} else if c == "finish_dialog" && finishIdx == -1 {
			finishIdx = i
		}
	}
	if shellIdx == -1 || finishIdx == -1 || finishIdx <= shellIdx {
		t.Fatalf("expected finish_dialog after farewell run_shell, got %v", gotCmds)
	}
	llm.mu.Lock()
	called := len(llm.lastReq.Messages) > 0
	llm.mu.Unlock()
	if called {
		t.Fatalf("expected 0 LLM calls on exit instruction, got req=%+v", llm.lastReq)
	}

	// Interrupting an in-flight exit farewell with kws must NOT re-close the wake window or send finish_dialog.
	exitMu.Lock()
	exitCalls = 0
	exitMu.Unlock()
	mu.Lock()
	*cmds = nil
	mu.Unlock()
	chat.ExitDialog(sess)
	chat.Interrupt(sess)
	time.Sleep(80 * time.Millisecond)
	exitMu.Lock()
	ecAfterInterrupt := exitCalls
	exitMu.Unlock()
	if ecAfterInterrupt != 1 {
		t.Fatalf("expected interrupted ExitDialog not to call post-farewell onDialogExit, got %d", ecAfterInterrupt)
	}
	mu.Lock()
	interruptCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	for _, c := range interruptCmds {
		if c == "finish_dialog" {
			t.Fatalf("expected interrupted ExitDialog not to send finish_dialog, got %v", interruptCmds)
		}
	}
}
