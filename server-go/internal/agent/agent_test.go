package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
)

func TestStreamSanitizerStripsThinkAndToolFragments(t *testing.T) {
	var s StreamSanitizer
	chunks := []string{
		"前文<thi",
		"nk>内部推理</thi",
		"nk>正文",
		"<tool_call>{\"name\":\"x\"}</tool_call>",
		"结尾[当前时间：2026-12-27]",
		"！",
	}
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString(s.Feed(c))
	}
	b.WriteString(s.Flush())
	if got := b.String(); got != "前文正文结尾！" {
		t.Fatalf("unexpected sanitized output: %q", got)
	}
}

type mockTool struct {
	name string
	slow bool
	fn   func(context.Context, ToolContext, json.RawMessage) (string, error)
}

func (m *mockTool) Slow() bool { return m.slow }
func (m *mockTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:       m.name,
			Parameters: map[string]any{"type": "object"},
		},
	}
}
func (m *mockTool) Execute(ctx context.Context, tc ToolContext, raw json.RawMessage) (string, error) {
	return m.fn(ctx, tc, raw)
}

func TestRegistryExecutesConcurrentlyInOrder(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&mockTool{
		name: "t1",
		fn: func(_ context.Context, _ ToolContext, _ json.RawMessage) (string, error) {
			time.Sleep(40 * time.Millisecond)
			return "first", nil
		},
	})
	reg.Register(&mockTool{
		name: "t2",
		fn: func(_ context.Context, _ ToolContext, _ json.RawMessage) (string, error) {
			time.Sleep(10 * time.Millisecond)
			return "second", nil
		},
	})

	calls := []provider.ToolCall{
		{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "t1", Arguments: "{}"}},
		{ID: "c2", Type: "function", Function: provider.ToolCallFunction{Name: "t2", Arguments: "{}"}},
	}
	msgs := reg.ExecuteAll(context.Background(), ToolContext{SpeakerID: "mom"}, calls)
	if len(msgs) != 2 || msgs[0].ToolCallID != "c1" || msgs[0].Content != "first" || msgs[1].ToolCallID != "c2" || msgs[1].Content != "second" {
		t.Fatalf("expected order-preserved results, got %+v", msgs)
	}
}

type scriptedStream struct {
	chunks []provider.ChatChunk
	idx    int
	err    error
}

func (s *scriptedStream) Recv() (provider.ChatChunk, error) {
	if s.err != nil {
		return provider.ChatChunk{}, s.err
	}
	if s.idx >= len(s.chunks) {
		return provider.ChatChunk{}, io.EOF
	}
	ch := s.chunks[s.idx]
	s.idx++
	return ch, nil
}
func (s *scriptedStream) Close() error { return nil }

type scriptedLLM struct {
	mu    sync.Mutex
	name  string
	steps []func(provider.ChatRequest) (provider.LLMStream, error)
	reqs  []provider.ChatRequest
	idx   int
}

func (l *scriptedLLM) Name() string { return l.name }
func (l *scriptedLLM) StreamChat(_ context.Context, req provider.ChatRequest) (provider.LLMStream, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, req)
	if l.idx >= len(l.steps) {
		return &scriptedStream{}, nil
	}
	fn := l.steps[l.idx]
	l.idx++
	return fn(req)
}

func readAllStream(t *testing.T, st provider.LLMStream) string {
	t.Helper()
	defer st.Close()
	var b strings.Builder
	for {
		ch, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return b.String()
		}
		if err != nil {
			t.Fatalf("Recv error: %v", err)
		}
		b.WriteString(ch.Content)
	}
}

func TestAgentProviderToolLoopFillerAndFailover(t *testing.T) {
	reg := NewRegistry()
	reg.Register(&mockTool{
		name: "lookup_encyclopedia",
		slow: true,
		fn: func(_ context.Context, _ ToolContext, _ json.RawMessage) (string, error) {
			return "量子纠缠是一种量子力学现象。", nil
		},
	})

	primary := &scriptedLLM{
		name: "cloud",
		steps: []func(provider.ChatRequest) (provider.LLMStream, error){
			func(provider.ChatRequest) (provider.LLMStream, error) {
				return &scriptedStream{chunks: []provider.ChatChunk{{
					FinishReason: "tool_calls",
					ToolCalls: []provider.ToolCall{{
						ID:   "call_w",
						Type: "function",
						Function: provider.ToolCallFunction{
							Name:      "lookup_encyclopedia",
							Arguments: `{"query":"量子纠缠"}`,
						},
					}},
				}}}, nil
			},
			func(req provider.ChatRequest) (provider.LLMStream, error) {
				// Verify tool result reached round 2.
				found := false
				for _, m := range req.Messages {
					if m.Role == provider.RoleTool && strings.Contains(m.Content, "量子力学") {
						found = true
					}
				}
				if !found {
					return nil, errors.New("missing tool output in round 2")
				}
				return &scriptedStream{chunks: []provider.ChatChunk{
					{Content: "<think>整理口语</think>"},
					{Content: "简单说，就是两个粒子互相感应。"},
				}}, nil
			},
			func(provider.ChatRequest) (provider.LLMStream, error) {
				return nil, errors.New("cloud timeout")
			},
		},
	}
	var gotFallbackModels []string
	fallback := &scriptedLLM{
		name: "npu",
		steps: []func(provider.ChatRequest) (provider.LLMStream, error){
			func(req provider.ChatRequest) (provider.LLMStream, error) {
				gotFallbackModels = append(gotFallbackModels, req.Model)
				return &scriptedStream{chunks: []provider.ChatChunk{{Content: "本地兜底回答。"}}}, nil
			},
			func(req provider.ChatRequest) (provider.LLMStream, error) {
				gotFallbackModels = append(gotFallbackModels, req.Model)
				return &scriptedStream{chunks: []provider.ChatChunk{{Content: "冷却期兜底回答。"}}}, nil
			},
		},
	}

	ap, err := NewAgentProvider(Config{
		Primary:        primary,
		Fallback:       fallback,
		Registry:       reg,
		ToolFillerText: "稍等，我查一下。",
		MaxSteps:       4,
	})
	if err != nil {
		t.Fatalf("NewAgentProvider: %v", err)
	}

	// 1. Slow tool triggers 0ms filler + strips <think> + returns final answer.
	st, err := ap.StreamChat(context.Background(), provider.ChatRequest{
		Model:     "agnes-3.0-flash",
		SpeakerID: "mom",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "量子纠缠是什么"}},
	})
	if err != nil {
		t.Fatalf("StreamChat 1: %v", err)
	}
	got1 := readAllStream(t, st)
	if got1 != "稍等，我查一下。简单说，就是两个粒子互相感应。" {
		t.Fatalf("unexpected agent reply: %q", got1)
	}

	// 2. Cloud failure fails over cleanly to FallbackLLM with empty model override.
	st2, err := ap.StreamChat(context.Background(), provider.ChatRequest{
		Model:     "agnes-3.0-flash",
		SpeakerID: "mom",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "今天怎么样"}},
	})
	if err != nil {
		t.Fatalf("StreamChat 2: %v", err)
	}
	got2 := readAllStream(t, st2)
	if got2 != "本地兜底回答。" {
		t.Fatalf("expected fallback reply, got %q", got2)
	}

	// 3. Subsequent turn during 30s cooldown routes directly to fallback WITHOUT leaking primary model name.
	st3, err := ap.StreamChat(context.Background(), provider.ChatRequest{
		Model:     "agnes-3.0-flash",
		SpeakerID: "mom",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "讲个短笑话"}},
	})
	if err != nil {
		t.Fatalf("StreamChat 3: %v", err)
	}
	got3 := readAllStream(t, st3)
	if got3 != "冷却期兜底回答。" {
		t.Fatalf("expected cooldown fallback reply, got %q", got3)
	}
	if len(gotFallbackModels) != 2 || gotFallbackModels[0] != "" || gotFallbackModels[1] != "" {
		t.Fatalf("expected empty model passed to fallback on both failover and cooldown turns, got %v", gotFallbackModels)
	}
}

func TestReminderServiceAndFastPath(t *testing.T) {
	store, err := memory.Open(":memory:")
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	reply, handled := TryHandleFastPathReminder(context.Background(), store, "dad", "十秒后提醒我喝水", now)
	if !handled || !strings.Contains(reply, "提醒你喝水") {
		t.Fatalf("unexpected fast-path set: handled=%v reply=%q", handled, reply)
	}
	listReply, handled := TryHandleFastPathReminder(context.Background(), store, "dad", "查看我的提醒", now)
	if !handled || !strings.Contains(listReply, "喝水") {
		t.Fatalf("unexpected fast-path list: handled=%v reply=%q", handled, listReply)
	}

	var mu sync.Mutex
	var spoken []string
	sess := device.NewSession(nil)
	svc := NewReminderService(store, sess, func(_ context.Context, _ *device.Session, text string) error {
		mu.Lock()
		spoken = append(spoken, text)
		mu.Unlock()
		return nil
	})
	svc.nowFunc = func() time.Time { return now.Add(11 * time.Second) }

	// Deferred while AI is speaking.
	sess.SetAISpeaking(true)
	svc.Tick(context.Background())
	mu.Lock()
	if len(spoken) != 0 {
		mu.Unlock()
		t.Fatalf("reminder must defer while AISpeaking, got %v", spoken)
	}
	mu.Unlock()

	// Fires once AI stops speaking.
	sess.SetAISpeaking(false)
	svc.Tick(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(spoken) != 1 || spoken[0] != "提醒时间到啦：喝水" {
		t.Fatalf("unexpected fired reminder speech: %v", spoken)
	}
}

func TestValidatePublicURLBlocksSSRF(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1:8080/secret",
		"http://192.168.5.13/api/status",
		"http://10.0.0.1/admin",
		"http://172.16.0.5/",
		"http://169.254.169.254/latest/meta-data",
		"http://[::1]:42617/",
		"file:///etc/passwd",
	}
	for _, raw := range blocked {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if err := validatePublicURL(context.Background(), u); err == nil {
			t.Errorf("expected SSRF guard to block %q", raw)
		}
	}
}

type fakeMusicCtrl struct {
	calls []string
}

func (f *fakeMusicCtrl) ExecuteText(text string) (bool, string) {
	f.calls = append(f.calls, text)
	return true, "已提交音乐指令：" + text
}

func TestStreamSanitizerOrphanCloseTagsAndTerminalMusicTool(t *testing.T) {
	// 1) Orphan </think> after headless reasoning wipes reasoning prefix.
	var s1 StreamSanitizer
	got1 := s1.Feed("用户要听故事我先调用工具</think>\n好的，正在为你播放。") + s1.Flush()
	if got1 != "\n好的，正在为你播放。" {
		t.Fatalf("headless reasoning before </think> not stripped: %q", got1)
	}

	// 2) Split </th + ink> after visible text strips only the orphan close tag.
	var s2 StreamSanitizer
	got2 := s2.Feed("你好</th") + s2.Feed("ink>世界</tool_call>！") + s2.Flush()
	if got2 != "你好世界！" {
		t.Fatalf("split orphan close tags not stripped: %q", got2)
	}

	// 3) Bare leading </think> in chunk 1 stripped completely.
	var s3 StreamSanitizer
	got3 := s3.Feed("</think>\n") + s3.Feed("正在播放。") + s3.Flush()
	if got3 != "\n正在播放。" {
		t.Fatalf("bare leading </think> leaked: %q", got3)
	}

	// 4) Successful music_control play_query terminates runLoop immediately (no step-2 LLM call).
	llmCalls := 0
	primary := &scriptedLLM{
		name: "cloud",
		steps: []func(provider.ChatRequest) (provider.LLMStream, error){
			func(req provider.ChatRequest) (provider.LLMStream, error) {
				llmCalls++
				return &scriptedStream{chunks: []provider.ChatChunk{{
					ToolCalls: []provider.ToolCall{{
						ID:   "m1",
						Type: "function",
						Function: provider.ToolCallFunction{
							Name:      "music_control",
							Arguments: `{"action":"play_query","query":"神奇校车 第一集"}`,
						},
					}},
				}}}, nil
			},
			func(req provider.ChatRequest) (provider.LLMStream, error) {
				llmCalls++
				return &scriptedStream{chunks: []provider.ChatChunk{{Content: "</think>不应调用第二轮"}}}, nil
			},
		},
	}
	ctrl := &fakeMusicCtrl{}
	reg := NewRegistry()
	reg.Register(NewMusicTool(ctrl))
	ap, err := NewAgentProvider(Config{Primary: primary, Registry: reg, MaxSteps: 4})
	if err != nil {
		t.Fatalf("NewAgentProvider: %v", err)
	}
	st, err := ap.StreamChat(context.Background(), provider.ChatRequest{
		Model:    "agnes-3.0-flash",
		Messages: []provider.ChatMessage{{Role: provider.RoleUser, Content: "播放神奇校车第一集"}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	reply := readAllStream(t, st)
	if reply != "" {
		t.Fatalf("expected empty reply after terminal music_control, got %q", reply)
	}
	if llmCalls != 1 {
		t.Fatalf("expected exactly 1 LLM call (terminal tool stops step 2), got %d", llmCalls)
	}
	if len(ctrl.calls) != 1 || ctrl.calls[0] != "播放神奇校车 第一集" {
		t.Fatalf("unexpected music_control calls: %v", ctrl.calls)
	}
}

func TestAgentProviderBlocksUngroundedPlaybackPromise(t *testing.T) {
	primary := &scriptedLLM{
		name: "cloud",
		steps: []func(provider.ChatRequest) (provider.LLMStream, error){
			func(req provider.ChatRequest) (provider.LLMStream, error) {
				if len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Content, "未实际调用工具时严禁口头承诺") {
					t.Errorf("expected strengthened playback rule in system prompt, got %+v", req.Messages)
				}
				return &scriptedStream{chunks: []provider.ChatChunk{
					{Content: "好的，"},
					{Content: "我这就给你切到《神奇校车》"},
					{Content: "第二集，稍等一下。"},
				}}, nil
			},
			func(provider.ChatRequest) (provider.LLMStream, error) {
				return &scriptedStream{chunks: []provider.ChatChunk{
					{Content: "我喜欢"},
					{Content: "吃面条，也喜欢散步。"},
				}}, nil
			},
		},
	}
	ap, err := NewAgentProvider(Config{Primary: primary, Registry: NewRegistry(), MaxSteps: 4})
	if err != nil {
		t.Fatalf("NewAgentProvider: %v", err)
	}
	st, err := ap.StreamChat(context.Background(), provider.ChatRequest{
		Model:    "agnes-3.0-flash",
		Messages: []provider.ChatMessage{{Role: provider.RoleUser, Content: "发动机。"}},
	})
	if err != nil {
		t.Fatalf("StreamChat 1: %v", err)
	}
	if got := readAllStream(t, st); got != ungroundedPromiseFallback {
		t.Fatalf("expected ungrounded playback promise blocked -> %q, got %q", ungroundedPromiseFallback, got)
	}

	st2, err := ap.StreamChat(context.Background(), provider.ChatRequest{
		Model:    "agnes-3.0-flash",
		Messages: []provider.ChatMessage{{Role: provider.RoleUser, Content: "你喜欢什么"}},
	})
	if err != nil {
		t.Fatalf("StreamChat 2: %v", err)
	}
	if got := readAllStream(t, st2); got != "我喜欢吃面条，也喜欢散步。" {
		t.Fatalf("expected normal '我喜欢...' reply untouched, got %q", got)
	}
	if shouldHoldPromiseCheck("我喜欢") {
		t.Fatal("expected '我喜欢' not held by promise prefix check")
	}
}

type syncStatusMusicCtrl struct {
	execSummary   string
	statusSummary string
}

func (s *syncStatusMusicCtrl) ExecuteText(string) (bool, string) { return true, s.execSummary }
func (s *syncStatusMusicCtrl) PlaybackStatusSummary() string     { return s.statusSummary }

func TestMusicToolStatusUsesSyncSummaryAndNoXiaoAiMention(t *testing.T) {
	tool := NewMusicTool(&syncStatusMusicCtrl{
		execSummary:   "已安排在语音播报完成后执行音乐指令：现在在放什么歌",
		statusSummary: `status=playing title="我们的歌谣" singer="凤凰传奇" pos_sec=42 remaining=3`,
	})
	def := tool.Definition()
	if strings.Contains(def.Function.Description, "小爱") {
		t.Fatalf("tool description must not mention 小爱: %q", def.Function.Description)
	}
	out, err := tool.Execute(context.Background(), ToolContext{}, json.RawMessage(`{"action":"status"}`))
	if err != nil {
		t.Fatalf("Execute status: %v", err)
	}
	if !strings.Contains(out, "我们的歌谣") || !strings.Contains(out, "凤凰传奇") || strings.Contains(out, "已安排") {
		t.Fatalf("expected sync playback summary, got %q", out)
	}
	if tm, ok := tool.(TerminalTool); ok && tm.IsTerminal(json.RawMessage(`{"action":"status"}`), nil) {
		t.Fatal("status action must NOT be terminal")
	}
}

func TestAgentTruncatesUntaggedCoTAndSetsDefaultMaxTokens(t *testing.T) {
	llm := &scriptedLLM{
		name: "primary",
		steps: []func(provider.ChatRequest) (provider.LLMStream, error){
			func(provider.ChatRequest) (provider.LLMStream, error) {
				return &scriptedStream{chunks: []provider.ChatChunk{
					{Content: "根据之前"},
					{Content: "的对话历史，而且用户之前还提到了《神奇校车》。回顾上下文：1. 用户问…"},
				}}, nil
			},
		},
	}
	ap, err := NewAgentProvider(Config{Primary: llm, Registry: NewRegistry(), MaxSteps: 2})
	if err != nil {
		t.Fatalf("NewAgentProvider: %v", err)
	}
	st, err := ap.StreamChat(context.Background(), provider.ChatRequest{
		Model:    "agnes-3.0-flash",
		Messages: []provider.ChatMessage{{Role: provider.RoleUser, Content: "这首歌叫什么"}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if got := readAllStream(t, st); got != cotLeakFallback {
		t.Fatalf("expected CoT leak blocked -> %q, got %q", cotLeakFallback, got)
	}
	if len(llm.reqs) != 1 || llm.reqs[0].MaxTokens != defaultVoiceMaxTokens {
		t.Fatalf("expected default MaxTokens=%d, got %+v", defaultVoiceMaxTokens, llm.reqs)
	}
	if !strings.Contains(voiceSystemTailAnchor, "小智") || !strings.Contains(voiceSystemTailAnchor, "回顾上下文") {
		t.Fatalf("expected voiceSystemTailAnchor identity & CoT rules, got %q", voiceSystemTailAnchor)
	}

	var san StreamSanitizer
	got := san.Feed("这是凤凰传奇的《我们的歌谣》。回顾") + san.Feed("上下文：用户问") + san.Feed("后续垃圾") + san.Flush()
	if got != "这是凤凰传奇的《我们的歌谣》。" || !san.CoTTripped() {
		t.Fatalf("expected clean prefix kept and tail truncated, got=%q tripped=%v", got, san.CoTTripped())
	}
}
