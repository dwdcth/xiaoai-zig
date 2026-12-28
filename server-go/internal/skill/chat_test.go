package skill

import (
	"context"
	"encoding/json"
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
	"yinxiang/server-go/internal/music"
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
			code := 1
			errMsg := "tts failed"
			resp := gateway.Response{ID: msg.Request.ID, Code: &code, Msg: &errMsg}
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

	done := make(chan error, 1)
	go func() {
		done <- chat.HandleText(context.Background(), sess, "你好")
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from failing run_shell TTS, got nil")
		}
		if !strings.Contains(err.Error(), "tts failed") {
			t.Fatalf("expected error containing %q, got %v", "tts failed", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ChatSkill.HandleText deadlocked on errCh after TTS error")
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

func TestChatSkillBareWakeWordSkipsLLMAndRepliesQuickly(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{}
	llm := &fakeLLM{chunks: []string{"不应调用"}}
	chat := NewChatSkill(cfg, llm, "m")
	sess, _, cmds, mu := newMockSession(t)

	var doneCalls int
	chat.SetOnReplyFinished(func() { doneCalls++ })

	if err := chat.HandleText(context.Background(), sess, "小智小智。"); err != nil {
		t.Fatalf("HandleText bare wake word: %v", err)
	}
	if doneCalls != 1 {
		t.Fatalf("expected onReplyFinished called once, got %d", doneCalls)
	}
	mu.Lock()
	gotCmds := append([]string(nil), *cmds...)
	mu.Unlock()
	if len(gotCmds) != 1 || gotCmds[0] != "run_shell" {
		t.Fatalf("expected single run_shell (tts_play.sh 我在), got %v", gotCmds)
	}
	llm.mu.Lock()
	called := len(llm.lastReq.Messages) > 0
	llm.mu.Unlock()
	if called {
		t.Fatalf("expected 0 LLM calls on bare wake word, got req=%+v", llm.lastReq)
	}
}

type fakePCMTTS struct {
	fn func(ctx context.Context, text string, onPCM func([]byte) error) error
}

func (f *fakePCMTTS) Synthesize24k(ctx context.Context, text string, onPCM func([]byte) error) error {
	return f.fn(ctx, text, onPCM)
}

func TestChatSkillPCMTTSStreamAndFallback(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{}
	cfg.ReplyPrefix = ""

	var wsMu sync.Mutex
	var wsCmds []string
	var wsBinBytes int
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
			if typ == websocket.MessageBinary {
				wsMu.Lock()
				wsBinBytes += len(data)
				wsMu.Unlock()
				continue
			}
			msg, err := gateway.ParseTextMessage(data)
			if err != nil || msg.Request == nil {
				continue
			}
			wsMu.Lock()
			wsCmds = append(wsCmds, msg.Request.Command)
			wsMu.Unlock()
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

	// 1) Local PCM TTS succeeds -> uses start_play + binary PCM + stop_play, no native tts_play.sh.
	var synthTexts []string
	chat := NewChatSkill(cfg, &fakeLLM{chunks: []string{"今天天气真不错，", "适合散步。"}}, "m")
	chat.SetPCMTTS(&fakePCMTTS{
		fn: func(ctx context.Context, text string, onPCM func([]byte) error) error {
			synthTexts = append(synthTexts, text)
			return onPCM(make([]byte, 1920))
		},
	})
	if err := chat.HandleText(context.Background(), sess, "打个招呼"); err != nil {
		t.Fatalf("HandleText pcm ok: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	wsMu.Lock()
	gotCmds := append([]string(nil), wsCmds...)
	gotBin := wsBinBytes
	wsMu.Unlock()
	hasStart, hasStop, hasShell := false, false, false
	for _, c := range gotCmds {
		switch c {
		case "start_play":
			hasStart = true
		case "stop_play":
			hasStop = true
		case "run_shell":
			hasShell = true
		}
	}
	if hasShell {
		t.Fatalf("expected no native tts_play.sh when local PCM succeeds, got cmds=%v", gotCmds)
	}
	if !hasStart || !hasStop || gotBin < 3840 {
		t.Fatalf("expected start_play, stop_play, and >=3840 binary bytes, got cmds=%v bin=%d", gotCmds, gotBin)
	}
	if len(synthTexts) != 2 || synthTexts[0] != "今天天气真不错，" || synthTexts[1] != "适合散步。" {
		t.Fatalf("unexpected synth texts: %v", synthTexts)
	}

	// 2) Local PCM TTS errors -> seamlessly falls back to native tts_play.sh in order.
	chatFallback := NewChatSkill(cfg, &fakeLLM{chunks: []string{"第一句。", "第二句。"}}, "m")
	var failCalls int
	chatFallback.SetPCMTTS(&fakePCMTTS{
		fn: func(ctx context.Context, text string, onPCM func([]byte) error) error {
			failCalls++
			return context.DeadlineExceeded
		},
	})
	sess2, spoken2, _, mu2 := newMockSession(t)
	if err := chatFallback.HandleText(context.Background(), sess2, "再说一遍"); err != nil {
		t.Fatalf("HandleText pcm fallback: %v", err)
	}
	mu2.Lock()
	gotSpoken2 := append([]string(nil), *spoken2...)
	mu2.Unlock()
	wantFallback := []string{
		"/usr/sbin/tts_play.sh '第一句。'",
		"/usr/sbin/tts_play.sh '第二句。'",
	}
	if len(gotSpoken2) != len(wantFallback) || gotSpoken2[0] != wantFallback[0] || gotSpoken2[1] != wantFallback[1] {
		t.Fatalf("fallback spoken=%v want=%v", gotSpoken2, wantFallback)
	}
	if failCalls != 1 {
		t.Fatalf("expected sticky fallback after first error (1 call), got %d", failCalls)
	}

	// 3) pcmPacer underrun re-anchors so it never bursts more than prebufB after a gap.
	p := pcmPacer{start: time.Now().Add(-5 * time.Second), sentBytes: 48000, bytesPerS: 48000, prebufB: 28800}
	if err := p.send(context.Background(), make([]byte, 1920), func([]byte) error { return nil }); err != nil {
		t.Fatalf("pacer send: %v", err)
	}
	if p.sentBytes != 1920 {
		t.Fatalf("expected sentBytes re-anchored to 1920 after underrun, got %d", p.sentBytes)
	}
}

type fakeOfflineLLM struct {
	fakeLLM
	offline bool
}

func (f *fakeOfflineLLM) IsOfflineFallback() bool { return f.offline }

func TestChatSkillOfflineOnlyModeFailoverAndRecovery(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.CallAIKeywords = []string{}
	cfg.ReplyPrefix = ""
	cfg.TTS.Enabled = true
	cfg.TTS.Mode = "offline_only"

	// Mock WS session so local PCM StartPlay/SendPlayStream/StopPlay AND run_shell responses are controllable.
	var mu sync.Mutex
	var wsCmds []string
	var wsSpoken []string
	var wsBinBytes int
	failNative := false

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
			if typ == websocket.MessageBinary {
				mu.Lock()
				wsBinBytes += len(data)
				mu.Unlock()
				continue
			}
			msg, err := gateway.ParseTextMessage(data)
			if err != nil || msg.Request == nil {
				continue
			}
			mu.Lock()
			wsCmds = append(wsCmds, msg.Request.Command)
			fn := failNative
			if msg.Request.Command == "run_shell" && msg.Request.Payload != nil {
				var script string
				_ = json.Unmarshal(*msg.Request.Payload, &script)
				wsSpoken = append(wsSpoken, script)
			}
			mu.Unlock()

			var resp gateway.Response
			if msg.Request.Command == "run_shell" {
				if fn {
					// Simulate real LX06 offline tts_play.sh exiting 0 without /tmp/ path!
					raw := json.RawMessage(`{"stdout":"","stderr":"Failed to parse message data\nmiplayer: option requires an argument -- 'f'","exit_code":0}`)
					resp = gateway.Response{ID: msg.Request.ID, Data: &raw}
				} else {
					raw := json.RawMessage(`{"stdout":"/tmp/tts/tts_1.mp3","stderr":"event(EndReached) is posted","exit_code":1}`)
					resp = gateway.Response{ID: msg.Request.ID, Data: &raw}
				}
			} else {
				resp = gateway.SuccessResponse()
				resp.ID = msg.Request.ID
			}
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

	now := time.Date(2026, 12, 28, 12, 30, 0, 0, time.UTC)
	var synthTexts []string
	llm := &fakeOfflineLLM{fakeLLM: fakeLLM{chunks: []string{"今天天气真不错，", "适合出门散步。"}}, offline: false}
	chat := NewChatSkill(cfg, llm, "m")
	chat.nowFunc = func() time.Time { return now }
	chat.SetPCMTTS(&fakePCMTTS{
		fn: func(ctx context.Context, text string, onPCM func([]byte) error) error {
			synthTexts = append(synthTexts, text)
			return onPCM(make([]byte, 1920))
		},
	})

	// 1) Online: uses native tts_play.sh as a FULL sentence (no comma split), 0 local PCM calls.
	if err := chat.HandleText(context.Background(), sess, "天气怎样"); err != nil {
		t.Fatalf("online turn: %v", err)
	}
	mu.Lock()
	if len(wsSpoken) != 1 || wsSpoken[0] != "/usr/sbin/tts_play.sh '今天天气真不错，适合出门散步。'" || len(synthTexts) != 0 {
		mu.Unlock()
		t.Fatalf("expected single native tts_play.sh in online mode, spoken=%v pcm=%v", wsSpoken, synthTexts)
	}
	wsSpoken = nil
	wsBinBytes = 0
	failNative = true
	mu.Unlock()

	// 2) Native fails offline (exit=0, no /tmp/) -> replays exact sentence via local PCM (0 dropped sentence) + cools 45s.
	if err := chat.HandleText(context.Background(), sess, "再说一遍"); err != nil {
		t.Fatalf("native-fail turn: %v", err)
	}
	mu.Lock()
	if len(synthTexts) != 1 || synthTexts[0] != "今天天气真不错，适合出门散步。" || wsBinBytes == 0 {
		mu.Unlock()
		t.Fatalf("expected zero-drop local PCM replay on native failure, pcm=%v bin=%d", synthTexts, wsBinBytes)
	}
	if !chat.isNativeTTSCooling() {
		mu.Unlock()
		t.Fatal("expected native TTS cooldown active after failure")
	}
	wsSpoken = nil
	synthTexts = nil
	mu.Unlock()

	// 3) During 45s cooldown -> skips native tts_play.sh completely and uses local PCM.
	if err := chat.HandleText(context.Background(), sess, "冷却期测试"); err != nil {
		t.Fatalf("cooldown turn: %v", err)
	}
	mu.Lock()
	if len(wsSpoken) != 0 || len(synthTexts) == 0 {
		mu.Unlock()
		t.Fatalf("expected local PCM only during cooldown, spoken=%v pcm=%v", wsSpoken, synthTexts)
	}
	failNative = false
	synthTexts = nil
	mu.Unlock()

	// 4) After cooldown expires -> automatically recovers back to native tts_play.sh!
	now = now.Add(46 * time.Second)
	if err := chat.HandleText(context.Background(), sess, "恢复测试"); err != nil {
		t.Fatalf("recovery turn: %v", err)
	}
	mu.Lock()
	if len(wsSpoken) != 1 || len(synthTexts) != 0 {
		mu.Unlock()
		t.Fatalf("expected automatic recovery to native tts_play.sh, spoken=%v pcm=%v", wsSpoken, synthTexts)
	}
	wsSpoken = nil
	mu.Unlock()

	// 5) When AgentProvider is in offline fallback -> 0-wait straight to local PCM (0 native calls).
	llm.offline = true
	if err := chat.HandleText(context.Background(), sess, "离线兜底"); err != nil {
		t.Fatalf("offline llm turn: %v", err)
	}
	mu.Lock()
	if len(wsSpoken) != 0 || len(synthTexts) == 0 {
		mu.Unlock()
		t.Fatalf("expected instant local PCM when LLM is in offline fallback, spoken=%v pcm=%v", wsSpoken, synthTexts)
	}
	mu.Unlock()
}

func TestSanitizeForTTSStripsXMLTagsAndDeferredMusicExecuteText(t *testing.T) {
	if got := sanitizeForTTS("</think>"); got != "" {
		t.Fatalf("expected </think> stripped to empty, got %q", got)
	}
	if got := sanitizeForTTS("好的</think>正在播放<tool_call>晴天</tool_call>"); got != "好的正在播放晴天" {
		t.Fatalf("unexpected sanitizeForTTS output: %q", got)
	}

	// MusicSkill.ExecuteText defers execution while AISpeaking is true without deadlocking.
	dir := t.TempDir()
	cfg := gateway.DefaultConfig()
	cfg.Music.Enabled = true
	cfg.Music.Dirs = []string{dir}
	cfg.Music.HTTP.Port = 0
	cfg.Music.Search.IndexFile = ""
	cfg.Music.History.StateDB = ":memory:"
	sess, _, _, _ := newMockSession(t)
	sess.SetAISpeaking(true)
	ms := NewMusicSkill(cfg.Music, sess)
	if handled, msg := ms.ExecuteText("播放测试"); !handled || !strings.Contains(msg, "播报完成") {
		t.Fatalf("expected deferred handled=true while AISpeaking, got handled=%v msg=%q", handled, msg)
	}
	sess.SetAISpeaking(false)
}

type delayedLLM struct {
	delay  time.Duration
	chunks []string
}

func (d *delayedLLM) Name() string { return "delayed" }

func (d *delayedLLM) StreamChat(ctx context.Context, _ provider.ChatRequest) (provider.LLMStream, error) {
	return &fakeStream{ctx: ctx, chunks: d.chunks, delay: d.delay}, nil
}

func TestChatSkillSlowQueryWaitCueSerialized(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.ReplyPrefix = ""
	var mu sync.Mutex
	var events []string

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
		go func() {
			switch {
			case strings.Contains(script, "wait_query.mp3"):
				mu.Lock()
				events = append(events, "cue_start")
				mu.Unlock()
				time.Sleep(120 * time.Millisecond)
				mu.Lock()
				events = append(events, "cue_end")
				mu.Unlock()
			case strings.Contains(script, "tts_play.sh"):
				mu.Lock()
				events = append(events, "reply_start")
				mu.Unlock()
			}
			res := json.RawMessage(`{"stdout":"/tmp/tts/ok.mp3","stderr":"","exit_code":0}`)
			rpc.OnResponse(gateway.Response{ID: req.ID, Data: &res})
		}()
		return nil
	})

	// 1) Fast response (< waitCueDelay) -> zero wait cues played.
	fastChat := NewChatSkill(cfg, &delayedLLM{delay: 10 * time.Millisecond, chunks: []string{"很快答复。"}}, "m")
	fastChat.waitCueDelay = 120 * time.Millisecond
	if err := fastChat.HandleText(context.Background(), sess, "你好"); err != nil {
		t.Fatalf("fast HandleText: %v", err)
	}
	mu.Lock()
	if strings.Join(events, ",") != "reply_start" {
		mu.Unlock()
		t.Fatalf("expected fast reply with no wait cue, got events=%v", events)
	}
	events = nil
	mu.Unlock()

	// 2) Slow response (> waitCueDelay) -> cue_start -> cue_end -> reply_start (strictly serialized, never cut off).
	slowChat := NewChatSkill(cfg, &delayedLLM{delay: 160 * time.Millisecond, chunks: []string{"慢一点但完整。"}}, "m")
	slowChat.waitCueDelay = 60 * time.Millisecond
	if err := slowChat.HandleText(context.Background(), sess, "你好，查个复杂问题"); err != nil {
		t.Fatalf("slow HandleText: %v", err)
	}
	mu.Lock()
	got := strings.Join(events, ",")
	mu.Unlock()
	if got != "cue_start,cue_end,reply_start" {
		t.Fatalf("expected strictly serialized cue_start,cue_end,reply_start, got %s", got)
	}
}

func TestChatSkillBareHomophoneWakeWordAndSyncMusicStatus(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.ReplyPrefix = ""
	if !strings.Contains(cfg.Prompt.System, "小智") || !strings.Contains(cfg.Prompt.System, "不要自称小爱") {
		t.Fatalf("unexpected default Prompt.System: %q", cfg.Prompt.System)
	}
	var mu sync.Mutex
	var ttsTexts []string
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
		mu.Lock()
		ttsTexts = append(ttsTexts, script)
		mu.Unlock()
		go func() {
			res := json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
			rpc.OnResponse(gateway.Response{ID: req.ID, Data: &res})
		}()
		return nil
	})

	var llmCalls int
	llm := &countingFakeLLM{onCall: func() {
		mu.Lock()
		llmCalls++
		mu.Unlock()
	}}
	chat := NewChatSkill(cfg, llm, "m")
	for _, w := range []string{"小志，小志。", "小治小治", "小知，小知", "小车小车"} {
		if err := chat.HandleText(context.Background(), sess, w); err != nil {
			t.Fatalf("HandleText(%q): %v", w, err)
		}
	}
	mu.Lock()
	gotCalls := llmCalls
	mu.Unlock()
	if gotCalls != 0 {
		t.Fatalf("bare homophone wake words must not invoke LLM, got %d calls", gotCalls)
	}
	mu.Lock()
	if len(ttsTexts) != 4 {
		mu.Unlock()
		t.Fatalf("expected 4 '我在' replies, got %v", ttsTexts)
	}
	for _, s := range ttsTexts {
		if !strings.Contains(s, "我在") {
			mu.Unlock()
			t.Fatalf("expected '我在' reply, got %q", s)
		}
	}
	mu.Unlock()

	ms := NewMusicSkill(music.MusicConfig{Enabled: true}, sess)
	sess.SetAISpeaking(true)
	defer sess.SetAISpeaking(false)
	summary := ms.PlaybackStatusSummary()
	if strings.Contains(summary, "已安排") || !strings.HasPrefix(summary, "status=") {
		t.Fatalf("expected synchronous status summary while AISpeaking, got %q", summary)
	}
}
