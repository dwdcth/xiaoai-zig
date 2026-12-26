package skill

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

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

	// 2. "停止" matches both music StopKeywords AND chat interrupt keywords; chat must be suppressed.
	mu.Lock()
	*cmds = nil
	*spoken = nil
	mu.Unlock()
	if err := router.DispatchEvent(ctx, sess, makeInstr("停止")); err != nil {
		t.Fatalf("DispatchEvent stop: %v", err)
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
			t.Fatalf("expected chat stop_tts suppressed when music handled 停止, cmds=%v", stopCmds)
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
