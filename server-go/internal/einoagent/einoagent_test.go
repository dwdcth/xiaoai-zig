package einoagent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/provider"
)

type mockChatModel struct {
	mu      sync.Mutex
	steps   []func(ctx context.Context, input []*schema.Message, tools []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error)
	idx     int
	seenIn  [][]*schema.Message
	seenTls [][]*schema.ToolInfo
	tools   []*schema.ToolInfo
}

func (m *mockChatModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return nil, errors.New("unused")
}

func (m *mockChatModel) Stream(ctx context.Context, input []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	m.seenIn = append(m.seenIn, input)
	m.seenTls = append(m.seenTls, append([]*schema.ToolInfo(nil), m.tools...))
	if m.idx >= len(m.steps) {
		m.mu.Unlock()
		return schema.StreamReaderFromArray([]*schema.Message{}), nil
	}
	fn := m.steps[m.idx]
	m.idx++
	tls := append([]*schema.ToolInfo(nil), m.tools...)
	m.mu.Unlock()
	return fn(ctx, input, tls)
}

func (m *mockChatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	cp := &mockChatModel{steps: m.steps, tools: tools}
	cp.idx = m.idx
	return &boundMockModel{parent: m, tools: tools}, nil
}

type boundMockModel struct {
	parent *mockChatModel
	tools  []*schema.ToolInfo
}

func (b *boundMockModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return nil, errors.New("unused")
}
func (b *boundMockModel) Stream(ctx context.Context, input []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	b.parent.mu.Lock()
	b.parent.seenIn = append(b.parent.seenIn, input)
	b.parent.seenTls = append(b.parent.seenTls, append([]*schema.ToolInfo(nil), b.tools...))
	if b.parent.idx >= len(b.parent.steps) {
		b.parent.mu.Unlock()
		return schema.StreamReaderFromArray([]*schema.Message{}), nil
	}
	fn := b.parent.steps[b.parent.idx]
	b.parent.idx++
	tls := append([]*schema.ToolInfo(nil), b.tools...)
	b.parent.mu.Unlock()
	return fn(ctx, input, tls)
}
func (b *boundMockModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return &boundMockModel{parent: b.parent, tools: tools}, nil
}

type fakeMusicCtrl struct {
	mu           sync.Mutex
	liveState    string
	pausedWithin bool
	resumed      int
	playSongArgs [][2]string
	playArtist   []string
	playStarted  bool
	controlMsg   string
}

func (f *fakeMusicCtrl) PlaySong(q, a string) (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.playSongArgs = append(f.playSongArgs, [2]string{q, a})
	if f.playStarted {
		return true, ""
	}
	return false, "没有找到《" + q + "》"
}
func (f *fakeMusicCtrl) PlayArtist(a string) (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.playArtist = append(f.playArtist, a)
	if f.playStarted {
		return true, ""
	}
	return false, "没有找到歌手" + a
}
func (f *fakeMusicCtrl) PlayStory(string, int, bool) (bool, string) { return f.playStarted, "" }
func (f *fakeMusicCtrl) Control(string, *int) (bool, string)        { return false, f.controlMsg }
func (f *fakeMusicCtrl) PlaybackStatusSummary() string              { return "status=playing title=月亮之上" }
func (f *fakeMusicCtrl) LiveState(time.Duration) string             { return f.liveState }
func (f *fakeMusicCtrl) WasPausedWithin(time.Duration) bool         { return f.pausedWithin }
func (f *fakeMusicCtrl) ResumeIfPaused() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumed++
	return true
}

func drainStream(t *testing.T, st provider.LLMStream) string {
	t.Helper()
	defer st.Close()
	var b strings.Builder
	for {
		ch, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return b.String()
		}
		if err != nil {
			t.Fatalf("stream recv: %v", err)
		}
		b.WriteString(ch.Content)
	}
}

func TestEinoLiveStateAnswersDirectlyAndAutoResumesOnTurnEnd(t *testing.T) {
	mc := &fakeMusicCtrl{
		liveState:    "[实时音箱播放状态] 状态: 播放中(唤醒暂挂) | 曲目: 《月亮之上》 | 歌手: 凤凰传奇 | 进度: 00:36/03:32",
		pausedWithin: true,
	}
	mp, err := NewMusicPlugin(mc)
	if err != nil {
		t.Fatal(err)
	}
	cm := &mockChatModel{
		steps: []func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error){
			func(_ context.Context, input []*schema.Message, _ []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				if len(input) == 0 || !strings.Contains(input[0].Content, "月亮之上") || !strings.Contains(input[0].Content, "凤凰传奇") {
					t.Errorf("expected LiveState injected in system prompt, got %+v", input)
				}
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, Content: "正在放凤凰传奇的《月亮之上》。"},
				}), nil
			},
		},
	}
	cfg := gateway.DefaultConfig()
	cfg.Agent.Enabled = true
	cfg.Music.Enabled = true
	ea, err := NewEinoAgent(Config{
		PrimaryModel:   cm,
		ModelLabel:     "mock",
		ConfigGetter:   func() *gateway.Config { return cfg },
		BuiltinPlugins: []SkillPlugin{mp},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		SpeakerID: "mom",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "播放的什么歌？"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := drainStream(t, st)
	if got != "正在放凤凰传奇的《月亮之上》。" {
		t.Fatalf("unexpected reply: %q", got)
	}
	if len(cm.seenIn) != 1 {
		t.Fatalf("expected single zero-tool LLM step, got %d", len(cm.seenIn))
	}
	if closeDialog := ea.NotifyTurnFinished(context.Background(), "mom", "播放的什么歌？", false); !closeDialog {
		t.Fatal("expected NotifyTurnFinished to return closeDialog=true after auto-resume")
	}
	if mc.resumed != 1 {
		t.Fatalf("expected auto-resume after turn end, got resumed=%d", mc.resumed)
	}
}

func TestEinoDirectReturnSilentOKAndReasoningToolCallChecker(t *testing.T) {
	mc := &fakeMusicCtrl{playStarted: true}
	mp, err := NewMusicPlugin(mc)
	if err != nil {
		t.Fatal(err)
	}
	idx0 := 0
	cm := &mockChatModel{
		steps: []func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error){
			func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				// Emit ReasoningContent chunk BEFORE ToolCalls chunk (default Eino checker would miss this!).
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, ReasoningContent: "用户想听凤凰传奇的歌，我应该调用 music_play_artist。"},
					{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
						{
							ID:    "tc1",
							Index: &idx0,
							Type:  "function",
							Function: schema.FunctionCall{
								Name:      "music_play_artist",
								Arguments: `{"artist":"凤凰传奇"}`,
							},
						},
					}},
				}), nil
			},
		},
	}
	cfg := gateway.DefaultConfig()
	cfg.Agent.Enabled = true
	cfg.Music.Enabled = true
	ea, err := NewEinoAgent(Config{
		PrimaryModel:   cm,
		ConfigGetter:   func() *gateway.Config { return cfg },
		BuiltinPlugins: []SkillPlugin{mp},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		SpeakerID: "dad",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "播放凤凰传奇的歌"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := drainStream(t, st)
	if got != SilentOKToken {
		t.Fatalf("expected direct-return %q (no ReasoningContent leak), got %q", SilentOKToken, got)
	}
	if len(mc.playArtist) != 1 || mc.playArtist[0] != "凤凰传奇" {
		t.Fatalf("expected music_play_artist called with 凤凰传奇, got %v", mc.playArtist)
	}
	if closeDialog := ea.NotifyTurnFinished(context.Background(), "dad", "播放凤凰传奇的歌", false); closeDialog {
		t.Fatal("expected closeDialog=false when music mutation tool was called")
	}
	if mc.resumed != 0 {
		t.Fatalf("must NOT auto-resume when a music mutation tool was called, got %d", mc.resumed)
	}
}

func TestEinoFailoverAndSkillSelectorOfflinePruning(t *testing.T) {
	mc := &fakeMusicCtrl{playStarted: false}
	mp, _ := NewMusicPlugin(mc)
	wp, _ := NewWeatherPlugin(nil, "北京")
	_ = wp
	remP, _ := NewReminderPlugin(nil)
	_ = remP
	soul, err := NewSoulStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	memP, _ := NewMemoryIdentityPlugin(nil, soul)

	primary := &mockChatModel{
		steps: []func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error){
			func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				return nil, errors.New("cloud timeout")
			},
		},
	}
	fallback := &mockChatModel{
		steps: []func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error){
			func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, Content: "离线模式已响应。"},
				}), nil
			},
		},
	}
	cfg := gateway.DefaultConfig()
	cfg.Agent.Enabled = true
	cfg.Music.Enabled = true
	ea, err := NewEinoAgent(Config{
		PrimaryModel:   primary,
		FallbackModel:  fallback,
		ConfigGetter:   func() *gateway.Config { return cfg },
		Soul:           soul,
		BuiltinPlugins: []SkillPlugin{mp, memP},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: provider.RoleUser, Content: "你好"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := drainStream(t, st)
	if got != "离线模式已响应。" {
		t.Fatalf("expected fallback reply, got %q", got)
	}
	if !ea.IsOfflineFallback() {
		t.Fatal("expected IsOfflineFallback() == true after primary failure")
	}

	// Verify SkillSelector keeps core memory + top-3 relevant plugins when offline.
	plugins := []SkillPlugin{mp, memP}
	for i := 0; i < 4; i++ {
		plugins = append(plugins, &ExternalSkillPlugin{
			spec: ExternalSkillSpec{Name: "ext_" + string(rune('a'+i)), Tags: []string{"无关标签"}},
		})
	}
	sel := (SkillSelector{}).Select(context.Background(), plugins, cfg, "播放音乐", true)
	if len(sel.Plugins) > 4 {
		t.Fatalf("expected pruned plugins <= 4 (memory + top3), got %d", len(sel.Plugins))
	}
}

func TestExternalSkillsJSONLinesTimeoutEnvIsolationAndHotReload(t *testing.T) {
	// 1) Load real repo sample skill skills/device_health/.
	repoSkillsDir := filepath.Join("..", "..", "skills")
	loaded := LoadExternalSkills(repoSkillsDir)
	if len(loaded) == 0 || loaded[0].Name() != "device_health" {
		t.Fatalf("expected device_health loaded from %s, got %+v", repoSkillsDir, loaded)
	}
	tCtx := withSpeakerID(context.Background(), "mom")
	out, err := loaded[0].Tools()[0].(*externalInvokableTool).InvokableRun(tCtx, `{"detail":"summary"}`)
	if err != nil || !strings.Contains(out, "运行正常") {
		t.Fatalf("device_health run failed: out=%q err=%v", out, err)
	}

	// 2) Verify env isolation (no LLM_API_KEY leak), timeout enforcement, and hot reload.
	t.Setenv("LLM_API_KEY", "SUPER_SECRET_KEY_12345")
	tmpSkills := t.TempDir()
	envDir := filepath.Join(tmpSkills, "env_check")
	if err := os.MkdirAll(envDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(envDir, "skill.json"), []byte(`{
		"name":"env_check","description":"check env","enabled":true,"command":["python3","run.py"],"timeout_ms":300
	}`), 0o644)
	_ = os.WriteFile(filepath.Join(envDir, "run.py"), []byte(`
import json, os, sys, time
req = json.loads(sys.stdin.readline())
if req.get("args", {}).get("slow"):
    time.sleep(2.0)
print(json.dumps({"ok": True, "result": "leak=" + os.environ.get("LLM_API_KEY", "")}))
`), 0o644)

	cfg := gateway.DefaultConfig()
	cfg.Agent.Enabled = true
	ea, err := NewEinoAgent(Config{
		PrimaryModel: &mockChatModel{},
		ConfigGetter: func() *gateway.Config { return cfg },
		SkillsDir:    tmpSkills,
	})
	if err != nil {
		t.Fatal(err)
	}
	if names := ea.SkillNames(); len(names) != 1 || names[0] != "ext:env_check" {
		t.Fatalf("expected ext:env_check, got %v", names)
	}
	envTool := LoadExternalSkills(tmpSkills)[0].Tools()[0].(*externalInvokableTool)
	res, err := envTool.InvokableRun(context.Background(), `{}`)
	if err != nil || res != "leak=" {
		t.Fatalf("expected secret env stripped, got res=%q err=%v", res, err)
	}
	if _, err := envTool.InvokableRun(context.Background(), `{"slow":true}`); err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("expected timeout error, got %v", err)
	}

	// Add a second skill and verify ReloadExternalSkills discovers it without restart.
	dir2 := filepath.Join(tmpSkills, "ping")
	_ = os.MkdirAll(dir2, 0o755)
	_ = os.WriteFile(filepath.Join(dir2, "skill.json"), []byte(`{
		"name":"ping","description":"ping","enabled":true,"command":["sh","-c","echo pong"]
	}`), 0o644)
	ea.ReloadExternalSkills()
	if names := strings.Join(ea.SkillNames(), ","); !strings.Contains(names, "ext:ping") {
		t.Fatalf("expected ext:ping after hot reload, got %s", names)
	}
	_ = json.Valid
}

func TestSoulStoreAndCompaction(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSoulStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.ReadSoul(), "小智") {
		t.Fatalf("expected default soul.md mentioning 小智, got %q", s.ReadSoul())
	}
	// Modify soul.md and ensure mtime cache refreshes.
	time.Sleep(15 * time.Millisecond)
	if err := os.WriteFile(s.SoulPath(), []byte("# 小智自定义\n说话更幽默。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.ReadSoul(), "幽默") {
		t.Fatalf("expected hot-reloaded soul.md, got %q", s.ReadSoul())
	}
	if err := s.AppendUserProfileNote("../mom", "喜欢凤凰传奇"); err != nil {
		t.Fatal(err)
	}
	if prof := s.ReadUserProfile("../mom"); !strings.Contains(prof, "凤凰传奇") {
		t.Fatalf("expected user profile note saved safely, got %q", prof)
	}
	if filepath.Dir(s.UserProfilePath("../mom")) != filepath.Join(dir, "users") {
		t.Fatalf("path traversal not blocked: %s", s.UserProfilePath("../mom"))
	}

	hist := make([]*schema.Message, 0, 18)
	hist = append(hist, &schema.Message{Role: schema.User, Content: "帮我播《神奇校车》第一集"})
	hist = append(hist, &schema.Message{Role: schema.Assistant, Content: "好的，正在播放《神奇校车》。"})
	for i := 0; i < 16; i++ {
		hist = append(hist, &schema.Message{Role: schema.User, Content: "闲聊内容很长重复占位"})
	}
	compacted := CompactMessages(hist, DefaultCompactMaxMsgs, DefaultCompactMaxChars)
	if len(compacted) != defaultKeepRecentMsgs+1 {
		t.Fatalf("expected %d compacted msgs, got %d", defaultKeepRecentMsgs+1, len(compacted))
	}
	if !strings.Contains(compacted[0].Content, "[历史对话摘要]") || !strings.Contains(compacted[0].Content, "《神奇校车》") {
		t.Fatalf("expected entity preserved in summary, got %q", compacted[0].Content)
	}
}

func TestEinoAllowsStatusStatementAndKeepsDialogOpenOnQuestionOrFallback(t *testing.T) {
	mc := &fakeMusicCtrl{
		liveState:    "[实时音箱播放状态] 状态: 播放中(唤醒暂挂) | 曲目: 《月亮之上》 | 歌手: 凤凰传奇 | 进度: 00:08/03:32",
		pausedWithin: true,
	}
	mp, err := NewMusicPlugin(mc)
	if err != nil {
		t.Fatal(err)
	}
	cm := &mockChatModel{
		steps: []func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error){
			// Turn 1: status statement starting with "正在播放" MUST pass straight through.
			func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, Content: "正在播放凤凰传奇的《月亮之上》。"},
				}), nil
			},
			// Turn 2: question reply MUST NOT resume music or close dialog window.
			func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, Content: "没听清，可以再说一遍吗？"},
				}), nil
			},
			// Turn 3: ungrounded explicit promise triggers fallback -> MUST NOT resume music or close dialog.
			func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, Content: "我这就给你播放《神奇校车》。"},
				}), nil
			},
		},
	}
	cfg := gateway.DefaultConfig()
	cfg.Agent.Enabled = true
	cfg.Music.Enabled = true
	ea, err := NewEinoAgent(Config{
		PrimaryModel:   cm,
		ConfigGetter:   func() *gateway.Config { return cfg },
		BuiltinPlugins: []SkillPlugin{mp},
	})
	if err != nil {
		t.Fatal(err)
	}

	st1, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		SpeakerID: "mom",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "你播的是什么歌？"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := drainStream(t, st1); got != "正在播放凤凰传奇的《月亮之上》。" {
		t.Fatalf("status statement falsely blocked: %q", got)
	}
	if !ea.NotifyTurnFinished(context.Background(), "mom", "你播的是什么歌？", false) || mc.resumed != 1 {
		t.Fatalf("expected status statement turn to auto-resume & closeDialog, resumed=%d", mc.resumed)
	}

	st2, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		SpeakerID: "mom",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "嗯？"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := drainStream(t, st2); got != "没听清，可以再说一遍吗？" {
		t.Fatalf("unexpected reply: %q", got)
	}
	if ea.NotifyTurnFinished(context.Background(), "mom", "嗯？", false) || mc.resumed != 1 {
		t.Fatalf("question reply must keep dialog open and NOT resume music, resumed=%d", mc.resumed)
	}

	st3, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		SpeakerID: "mom",
		Messages:  []provider.ChatMessage{{Role: provider.RoleUser, Content: "随便"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := drainStream(t, st3); !strings.Contains(got, "再说一遍") {
		t.Fatalf("expected explicit promise blocked by fallback, got %q", got)
	}
	if ea.NotifyTurnFinished(context.Background(), "mom", "随便", false) || mc.resumed != 1 {
		t.Fatalf("fallback reply must keep dialog open and NOT resume music, resumed=%d", mc.resumed)
	}
}

func TestEinoFollowUpPromptAndSilentOKChunkingAndLastTurnFallback(t *testing.T) {
	var seenSys []string
	cm := &mockChatModel{
		steps: []func(context.Context, []*schema.Message, []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error){
			func(_ context.Context, msgs []*schema.Message, _ []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				seenSys = append(seenSys, msgs[0].Content)
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, Content: "["},
					{Role: schema.Assistant, Content: "SILENT"},
					{Role: schema.Assistant, Content: "_OK]"},
				}), nil
			},
			func(_ context.Context, msgs []*schema.Message, _ []*schema.ToolInfo) (*schema.StreamReader[*schema.Message], error) {
				seenSys = append(seenSys, msgs[0].Content)
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, Content: "我这就给你播放《泰坦》。"},
				}), nil
			},
		},
	}
	cfg := gateway.DefaultConfig()
	cfg.Agent.Enabled = true
	ea, err := NewEinoAgent(Config{
		PrimaryModel: cm,
		ConfigGetter: func() *gateway.Config { return cfg },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Follow-up turn injects [免唤醒追问轮] prompt and emits chunked [SILENT_OK] intact as one chunk.
	st1, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		SpeakerID:  "mom",
		IsFollowUp: true,
		Messages:   []provider.ChatMessage{{Role: provider.RoleUser, Content: "西湖真好看，然后把你拆了"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var chunks []string
	for {
		ch, rerr := st1.Recv()
		if rerr != nil {
			break
		}
		chunks = append(chunks, ch.Content)
	}
	if len(chunks) != 1 || chunks[0] != "[SILENT_OK]" {
		t.Fatalf("expected single [SILENT_OK] chunk, got %q", chunks)
	}
	if len(seenSys) != 1 || !strings.Contains(seenSys[0], "[免唤醒追问轮]") || !strings.Contains(seenSys[0], "music_play_*") {
		t.Fatalf("expected follow-up chatter guard in system prompt, got %v", seenSys)
	}
	if ea.LastTurnFallback("mom") {
		t.Fatal("expected LastTurnFallback=false for [SILENT_OK]")
	}
	_ = ea.NotifyTurnFinished(context.Background(), "mom", "西湖真好看", false)

	// Non-follow-up turn must NOT inject [免唤醒追问轮]; ungrounded promise sets LastTurnFallback=true.
	st2, err := ea.StreamChat(context.Background(), provider.ChatRequest{
		SpeakerID:  "mom",
		IsFollowUp: false,
		Messages:   []provider.ChatMessage{{Role: provider.RoleUser, Content: "播放泰坦"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = drainStream(t, st2)
	if len(seenSys) != 2 || strings.Contains(seenSys[1], "[免唤醒追问轮]") {
		t.Fatalf("did not expect [免唤醒追问轮] on Turn 1, got %q", seenSys[1])
	}
	if !ea.LastTurnFallback("mom") {
		t.Fatal("expected LastTurnFallback=true after ungrounded playback promise")
	}
}

func TestExternalSkillAndSoulValidationHelpers(t *testing.T) {
	if err := ValidateExternalSkillName("device_health-2"); err != nil {
		t.Fatalf("valid name rejected: %v", err)
	}
	for _, bad := range []string{"", "../x", "a/b", "Upper", "-dash", "a\\b"} {
		if err := ValidateExternalSkillName(bad); err == nil {
			t.Fatalf("expected invalid skill name %q rejected", bad)
		}
	}
	for _, bad := range []string{"../run.py", "sub/run.py", "a\\b.sh", "a..b.py"} {
		if err := ValidateExternalScriptFilename(bad); err == nil {
			t.Fatalf("expected invalid script filename %q rejected", bad)
		}
	}
	if err := ValidateProfileSpeakerID("爷爷-1"); err != nil {
		t.Fatalf("valid Han speaker id rejected: %v", err)
	}
	if err := ValidateProfileSpeakerID("../root"); err == nil {
		t.Fatal("expected traversal speaker id rejected")
	}
}

func TestExternalSkillOutputCapAndProcessGroupTimeout(t *testing.T) {
	skillsDir := t.TempDir()

	// 1. Runaway stdout (>200KB) must be capped cleanly without error or OOM.
	if err := SaveExternalSkill(skillsDir, "big_out", ExternalSkillSaveRequest{
		SpecJSON:      `{"name":"big_out","description":"big","enabled":true,"command":["sh","run.sh"],"timeout_ms":3000}`,
		ScriptName:    "run.sh",
		ScriptContent: "#!/bin/sh\nawk 'BEGIN{for(i=0;i<25000;i++) print \"0123456789\"}'\n",
	}); err != nil {
		t.Fatal(err)
	}
	out, _, err := TestExternalSkill(context.Background(), skillsDir, "big_out", nil)
	if err != nil {
		t.Fatalf("big_out failed: %v", err)
	}
	if len([]rune(out)) > maxExternalOutputRunes {
		t.Fatalf("expected output capped at %d runes, got %d", maxExternalOutputRunes, len([]rune(out)))
	}

	// 2. Child spawning a long-lived grandchild holding stdout open must be killed as a process group on timeout.
	if err := SaveExternalSkill(skillsDir, "hang_pg", ExternalSkillSaveRequest{
		SpecJSON:      `{"name":"hang_pg","description":"hang","enabled":true,"command":["sh","run.sh"],"timeout_ms":250}`,
		ScriptName:    "run.sh",
		ScriptContent: "#!/bin/sh\n(sleep 30) &\nwait\n",
	}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	_, _, runErr := TestExternalSkill(context.Background(), skillsDir, "hang_pg", nil)
	elapsed := time.Since(t0)
	if runErr == nil || !strings.Contains(runErr.Error(), "超时") {
		t.Fatalf("expected timeout error, got %v", runErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("process group kill took too long (grandchild held pipe?): %v", elapsed)
	}
}
