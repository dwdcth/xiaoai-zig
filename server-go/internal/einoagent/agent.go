package einoagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/flow/agent/react"
	"github.com/cloudwego/eino/schema"

	"yinxiang/server-go/internal/agent"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
)

const (
	defaultMaxSteps       = 4
	followUpChatterAnchor = "[免唤醒追问轮] 若用户输入明显是与旁人闲聊、视频旁白串音或语义断裂的多句杂音（非对语音助手说话），请直接只输出 [SILENT_OK] 安静退下，严禁强行搭话，更严禁从杂乱旁白中截取词句调用 music_play_* 点歌！"
)

// Config configures the CloudWeGo Eino streaming agent kernel.
type Config struct {
	Bundle         *ModelBundle
	PrimaryModel   model.ToolCallingChatModel // Optional direct injection for tests
	FallbackModel  model.ToolCallingChatModel // Optional direct injection for tests
	PrimaryName    string
	ModelLabel     string
	Endpoint       string
	ConfigGetter   func() *gateway.Config
	Memory         *memory.Store
	Soul           *SoulStore
	BuiltinPlugins []SkillPlugin
	SkillsDir      string
	MaxSteps       int
	EnableReminder bool
	NowFunc        func() time.Time
}

// EinoAgent implements provider.LLMProvider on top of CloudWeGo Eino react.Agent
// with hot-pluggable SkillPlugins, external JSON-Lines skills, soul.md/users/*.md,
// conversation compaction, offline NPU failover, and streaming sanitization.
type EinoAgent struct {
	bundle         *ModelBundle
	cfgFn          func() *gateway.Config
	store          *memory.Store
	soul           *SoulStore
	builtinPlugins []SkillPlugin
	skillsDir      string
	maxSteps       int
	enableReminder bool
	nowFunc        func() time.Time

	extMu      sync.RWMutex
	extPlugins []SkillPlugin

	outcomeMu       sync.Mutex
	pendingOutcomes map[string]TurnOutcome
}

// NewEinoAgent constructs an EinoAgent and performs an initial scan of SkillsDir.
func NewEinoAgent(cfg Config) (*EinoAgent, error) {
	bundle := cfg.Bundle
	if bundle == nil {
		if cfg.PrimaryModel == nil {
			return nil, fmt.Errorf("eino primary model or bundle is required")
		}
		pName := strings.TrimSpace(cfg.PrimaryName)
		if pName == "" {
			pName = "openai"
		}
		nowFn := cfg.NowFunc
		if nowFn == nil {
			nowFn = time.Now
		}
		bundle = &ModelBundle{
			primary:      cfg.PrimaryModel,
			fallback:     cfg.FallbackModel,
			primaryName:  pName,
			primaryModel: strings.TrimSpace(cfg.ModelLabel),
			endpoint:     strings.TrimSpace(cfg.Endpoint),
			fallbackName: "local-npu",
			nowFunc:      nowFn,
			failoverCool: defaultFailoverCool,
		}
	}
	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultMaxSteps
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	a := &EinoAgent{
		bundle:          bundle,
		cfgFn:           cfg.ConfigGetter,
		store:           cfg.Memory,
		soul:            cfg.Soul,
		builtinPlugins:  cfg.BuiltinPlugins,
		skillsDir:       strings.TrimSpace(cfg.SkillsDir),
		maxSteps:        maxSteps,
		enableReminder:  cfg.EnableReminder,
		nowFunc:         nowFn,
		pendingOutcomes: make(map[string]TurnOutcome),
	}
	a.ReloadExternalSkills()
	return a, nil
}

// ReloadExternalSkills rescans <baseDir>/skills/*/skill.json immediately (zero compile).
func (a *EinoAgent) ReloadExternalSkills() {
	if a.skillsDir == "" {
		return
	}
	exts := LoadExternalSkills(a.skillsDir)
	a.extMu.Lock()
	a.extPlugins = exts
	a.extMu.Unlock()
	if len(exts) > 0 {
		names := make([]string, 0, len(exts))
		for _, p := range exts {
			names = append(names, p.Name())
		}
		log.Printf("🧩 [eino] loaded %d external skill(s): %v", len(exts), names)
	}
}

// SkillsDir returns the directory scanned for external JSON-Lines skills.
func (a *EinoAgent) SkillsDir() string {
	return a.skillsDir
}

// Name reports the provider label displayed in logs and /admin/api/status.
func (a *EinoAgent) Name() string {
	return fmt.Sprintf("eino(%s)", a.bundle.primaryName)
}

// Model reports the active primary model name.
func (a *EinoAgent) Model() string { return a.bundle.primaryModel }

// Endpoint reports the primary LLM endpoint.
func (a *EinoAgent) Endpoint() string { return a.bundle.endpoint }

// Close satisfies provider.LLMCloser.
func (a *EinoAgent) Close() error { return nil }

// IsOfflineFallback reports whether the local Hexagon NPU fallback is currently active.
func (a *EinoAgent) IsOfflineFallback() bool { return a.bundle.IsOfflineFallback() }

// SkillNames returns formatted built-in and external skill identifiers for /admin/api/status.
func (a *EinoAgent) SkillNames() []string {
	cfg := a.activeConfig()
	var out []string
	for _, p := range a.builtinPlugins {
		if p != nil && p.Enabled(cfg) {
			out = append(out, "eino:"+p.Name())
		}
	}
	a.extMu.RLock()
	exts := append([]SkillPlugin(nil), a.extPlugins...)
	a.extMu.RUnlock()
	for _, p := range exts {
		if p != nil && p.Enabled(cfg) {
			out = append(out, "ext:"+p.Name())
		}
	}
	return out
}

// LastTurnFallback reports whether the pending turn outcome for speakerID triggered a safety fallback.
func (a *EinoAgent) LastTurnFallback(speakerID string) bool {
	key := memory.NormalizeSpeakerID(speakerID)
	a.outcomeMu.Lock()
	defer a.outcomeMu.Unlock()
	return a.pendingOutcomes[key].FallbackTriggered
}

// NotifyTurnFinished invokes OnTurnEnd on every enabled plugin after TTS playback completes
// (or is interrupted), returning closeDialog=true if any plugin requests closing the dialog
// (e.g. MusicPlugin auto-resumed wake-paused playback so follow-up VAD won't pick up speaker audio).
func (a *EinoAgent) NotifyTurnFinished(ctx context.Context, speakerID, _ string, interrupted bool) bool {
	key := memory.NormalizeSpeakerID(speakerID)
	a.outcomeMu.Lock()
	outcome, ok := a.pendingOutcomes[key]
	delete(a.pendingOutcomes, key)
	a.outcomeMu.Unlock()
	if !ok {
		return false
	}
	outcome.Interrupted = interrupted
	closeDialog := false
	for _, p := range a.allEnabledPlugins(a.activeConfig()) {
		if p.OnTurnEnd(ctx, outcome) {
			closeDialog = true
		}
	}
	return closeDialog
}

func (a *EinoAgent) activeConfig() *gateway.Config {
	if a.cfgFn != nil {
		if c := a.cfgFn(); c != nil {
			return c
		}
	}
	return &gateway.Config{Agent: gateway.AgentConfig{
		Enabled:            true,
		EnableMusicTool:    true,
		EnableMemoryTool:   true,
		EnableReminderTool: true,
		EnableWebTool:      true,
	}, Weather: gateway.WeatherConfig{Enabled: true}, Music: gateway.DefaultConfig().Music}
}

func (a *EinoAgent) allPlugins() []SkillPlugin {
	a.extMu.RLock()
	exts := append([]SkillPlugin(nil), a.extPlugins...)
	a.extMu.RUnlock()
	all := make([]SkillPlugin, 0, len(a.builtinPlugins)+len(exts))
	all = append(all, a.builtinPlugins...)
	all = append(all, exts...)
	return all
}

func (a *EinoAgent) allEnabledPlugins(cfg *gateway.Config) []SkillPlugin {
	all := a.allPlugins()
	out := make([]SkillPlugin, 0, len(all))
	for _, p := range all {
		if p != nil && p.Enabled(cfg) {
			out = append(out, p)
		}
	}
	return out
}

// StreamChat runs the Eino react.Agent streaming loop with live state injection, compaction,
// dynamic tool pruning, ReasoningContent stripping, CoT/promise guards, and NPU failover.
func (a *EinoAgent) StreamChat(ctx context.Context, req provider.ChatRequest) (provider.LLMStream, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	out := make(chan provider.ChatChunk, 32)
	errCh := make(chan error, 1)

	go func() {
		defer close(out)
		defer close(errCh)
		if err := a.runTurn(streamCtx, req, out); err != nil {
			errCh <- err
		}
	}()

	return &einoStream{ctx: streamCtx, cancel: cancel, ch: out, errCh: errCh}, nil
}

func (a *EinoAgent) runTurn(ctx context.Context, req provider.ChatRequest, out chan<- provider.ChatChunk) error {
	speaker := memory.NormalizeSpeakerID(req.SpeakerID)
	userText := lastReqUserText(req.Messages)

	emit := func(text string) error {
		if text == "" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case out <- provider.ChatChunk{Content: text}:
			return nil
		}
	}

	if a.enableReminder && a.store != nil && userText != "" {
		if reply, handled := agent.TryHandleFastPathReminder(ctx, a.store, speaker, userText, a.nowFunc()); handled {
			log.Printf("⏰ [eino] fast-path reminder handled for speaker=%s", speaker)
			a.recordOutcome(speaker, userText, reply, false, map[string]bool{"reminder_manage": true})
			return emit(reply)
		}
	}

	cm, offline := a.bundle.pickModel()
	toolsCalled := make(map[string]bool)
	emittedAny, reply, fallbackTriggered, err := a.runWithModel(ctx, cm, offline, speaker, userText, req.Messages, req.IsFollowUp, toolsCalled, emit)
	if err != nil && !offline && a.bundle.fallback != nil && !emittedAny && ctx.Err() == nil {
		log.Printf("⚠️ [eino] primary model failed (%v), failing over to local NPU", err)
		a.bundle.markPrimaryFailure()
		_, reply, fallbackTriggered, err = a.runWithModel(ctx, a.bundle.fallback, true, speaker, userText, req.Messages, req.IsFollowUp, toolsCalled, emit)
	}
	a.recordOutcome(speaker, userText, reply, fallbackTriggered, toolsCalled)
	return err
}

func (a *EinoAgent) recordOutcome(speaker, userText, assistantReply string, fallbackTriggered bool, called map[string]bool) {
	a.outcomeMu.Lock()
	a.pendingOutcomes[speaker] = TurnOutcome{
		SpeakerID:         speaker,
		UserText:          userText,
		AssistantReply:    assistantReply,
		FallbackTriggered: fallbackTriggered,
		ToolsCalled:       called,
	}
	a.outcomeMu.Unlock()
}

func (a *EinoAgent) runWithModel(
	ctx context.Context,
	cm model.ToolCallingChatModel,
	offline bool,
	speaker string,
	userText string,
	rawMsgs []provider.ChatMessage,
	isFollowUp bool,
	toolsCalled map[string]bool,
	emit func(string) error,
) (bool, string, bool, error) {
	cfg := a.activeConfig()
	sel := (SkillSelector{}).Select(ctx, a.allPlugins(), cfg, userText, offline)

	wrappedTools := make([]tool.BaseTool, 0, len(sel.Tools))
	for _, t := range sel.Tools {
		wrappedTools = append(wrappedTools, wrapTrackedTool(ctx, t, toolsCalled))
	}

	agentCfg := &react.AgentConfig{
		ToolCallingModel: cm,
		ToolsConfig: compose.ToolsNodeConfig{
			Tools: wrappedTools,
			UnknownToolsHandler: func(_ context.Context, name, _ string) (string, error) {
				return fmt.Sprintf("抱歉，没有名为 %s 的可用技能。", name), nil
			},
		},
		ToolReturnDirectly:    sel.DirectReturn,
		StreamToolCallChecker: streamToolCallChecker,
		MaxStep:               a.maxSteps*2 + 2,
	}
	ra, err := react.NewAgent(ctx, agentCfg)
	if err != nil {
		return false, "", false, fmt.Errorf("build eino react agent: %w", err)
	}

	einoMsgs, hasMusicLiveState := a.buildEinoMessages(ctx, speaker, rawMsgs, sel.Plugins, isFollowUp)
	runCtx := withSpeakerID(ctx, speaker)
	sr, err := ra.Stream(runCtx, einoMsgs)
	if err != nil {
		return false, "", false, err
	}
	defer sr.Close()

	var sanitizer agent.StreamSanitizer
	var promiseBuf strings.Builder
	var assistantBuf strings.Builder
	emittedAny := false
	promiseChecked := false
	fallbackTriggered := false

	emitText := func(s string) error {
		emittedAny = true
		assistantBuf.WriteString(s)
		return emit(s)
	}

	flushPromise := func() error {
		if promiseBuf.Len() == 0 {
			return nil
		}
		s := promiseBuf.String()
		promiseBuf.Reset()
		promiseChecked = true
		blocked := false
		if !anyMusicToolCalled(toolsCalled) {
			if hasMusicLiveState || toolsCalled["music_now_playing"] {
				blocked = agent.IsExplicitPlaybackActionPromise(s)
			} else {
				blocked = agent.IsUngroundedPlaybackPromise(s)
			}
		}
		if blocked {
			log.Printf("🚫 [eino] blocked ungrounded playback promise: %q", s)
			fallbackTriggered = true
			return emitText(cfg.Agent.EffectiveUngroundedPromiseFallback(agent.UngroundedPromiseFallback))
		}
		return emitText(s)
	}

	for {
		msg, rerr := sr.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return emittedAny, assistantBuf.String(), fallbackTriggered, rerr
		}
		if msg == nil {
			continue
		}
		// Never leak ReasoningContent to TTS.
		if msg.Role == schema.Tool {
			content := strings.TrimSpace(msg.Content)
			if content == "" {
				continue
			}
			// Direct-return tool output (e.g. "[SILENT_OK]" or "音量已调到百分之四十").
			promiseChecked = true
			if err := emitText(content); err != nil {
				return emittedAny, assistantBuf.String(), fallbackTriggered, err
			}
			continue
		}
		if len(msg.ToolCalls) > 0 && msg.Content == "" {
			continue
		}
		if msg.Content == "" {
			continue
		}
		clean := sanitizer.Feed(msg.Content)
		if clean != "" {
			if !promiseChecked {
				promiseBuf.WriteString(clean)
				held := promiseBuf.String()
				trimmedHeld := strings.TrimSpace(held)
				isSilentPrefix := trimmedHeld != "" && len(trimmedHeld) < len("[SILENT_OK]") && strings.HasPrefix("[SILENT_OK]", trimmedHeld)
				if !isSilentPrefix && !agent.ShouldHoldPromiseCheck(held) {
					if err := flushPromise(); err != nil {
						return emittedAny, assistantBuf.String(), fallbackTriggered, err
					}
				}
			} else {
				if err := emitText(clean); err != nil {
					return emittedAny, assistantBuf.String(), fallbackTriggered, err
				}
			}
		}
		if sanitizer.CoTTripped() {
			log.Printf("🚫 [eino] truncated untagged CoT monologue leak")
			break
		}
	}

	if !offline {
		a.bundle.markPrimaryOK()
	}

	if tail := sanitizer.Flush(); tail != "" {
		if !promiseChecked {
			promiseBuf.WriteString(tail)
		} else {
			if err := emitText(tail); err != nil {
				return emittedAny, assistantBuf.String(), fallbackTriggered, err
			}
		}
	}
	if !promiseChecked && promiseBuf.Len() > 0 {
		if err := flushPromise(); err != nil {
			return emittedAny, assistantBuf.String(), fallbackTriggered, err
		}
	}
	if sanitizer.CoTTripped() && !emittedAny {
		fallbackTriggered = true
		err := emitText(cfg.Agent.EffectiveCoTLeakFallback(agent.CoTLeakFallback))
		return emittedAny, assistantBuf.String(), fallbackTriggered, err
	}
	return emittedAny, assistantBuf.String(), fallbackTriggered, nil
}

func (a *EinoAgent) buildEinoMessages(ctx context.Context, speaker string, raw []provider.ChatMessage, plugins []SkillPlugin, isFollowUp bool) ([]*schema.Message, bool) {
	var sysParts []string
	if a.soul != nil {
		if s := a.soul.ReadSoul(); s != "" {
			sysParts = append(sysParts, s)
		}
	}
	sysParts = append(sysParts, agent.VoiceSystemTailAnchor)
	if isFollowUp {
		sysParts = append(sysParts, followUpChatterAnchor)
	}

	if a.soul != nil {
		if prof := a.soul.ReadUserProfile(speaker); prof != "" {
			sysParts = append(sysParts, "[当前说话人画像]\n"+prof)
		}
	}

	for _, p := range plugins {
		if g := strings.TrimSpace(p.PromptGuide()); g != "" {
			sysParts = append(sysParts, "["+p.Name()+" 技能准则] "+g)
		}
	}
	hasMusicLiveState := false
	for _, p := range plugins {
		if ls := strings.TrimSpace(p.LiveState(ctx, speaker)); ls != "" {
			if p.Name() == "music" {
				hasMusicLiveState = true
			}
			sysParts = append(sysParts, ls)
		}
	}

	// Preserve time/memory lines attached by ChatSkill while replacing old static prompt.system with soul.md.
	var hist []*schema.Message
	for _, m := range raw {
		if m.Role == provider.RoleSystem {
			if meta := extractMetaLinesFromSystem(m.Content); meta != "" {
				sysParts = append(sysParts, meta)
			}
			continue
		}
		role := schema.User
		switch m.Role {
		case provider.RoleAssistant:
			role = schema.Assistant
		case provider.RoleTool:
			role = schema.Tool
		}
		hist = append(hist, &schema.Message{Role: role, Content: m.Content})
	}

	cfg := a.activeConfig()
	compacted := CompactMessages(hist, cfg.Agent.EffectiveCompactMaxMessages(), cfg.Agent.EffectiveCompactMaxChars())
	out := make([]*schema.Message, 0, len(compacted)+1)
	out = append(out, schema.SystemMessage(strings.Join(sysParts, "\n\n")))
	out = append(out, compacted...)
	return out, hasMusicLiveState
}

func extractMetaLinesFromSystem(sys string) string {
	var kept []string
	for _, block := range strings.Split(sys, "\n\n") {
		t := strings.TrimSpace(block)
		if t == "" {
			continue
		}
		if strings.Contains(t, "[当前时间：") || strings.Contains(t, "[说话人 ") {
			kept = append(kept, t)
		}
	}
	return strings.Join(kept, "\n\n")
}

func anyMusicToolCalled(called map[string]bool) bool {
	for _, name := range musicMutationToolNames {
		if called[name] {
			return true
		}
	}
	return false
}

func lastReqUserText(msgs []provider.ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == provider.RoleUser && strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

type trackedInvokableTool struct {
	inner  tool.InvokableTool
	name   string
	called map[string]bool
	mu     *sync.Mutex
}

var trackedToolMu sync.Mutex

func wrapTrackedTool(ctx context.Context, base tool.BaseTool, called map[string]bool) tool.BaseTool {
	inv, ok := base.(tool.InvokableTool)
	if !ok {
		return base
	}
	name := ""
	if info, err := base.Info(ctx); err == nil && info != nil {
		name = info.Name
	}
	return &trackedInvokableTool{
		inner:  inv,
		name:   name,
		called: called,
		mu:     &trackedToolMu,
	}
}

func (t *trackedInvokableTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return t.inner.Info(ctx)
}

func (t *trackedInvokableTool) InvokableRun(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
	if t.name != "" {
		t.mu.Lock()
		t.called[t.name] = true
		t.mu.Unlock()
	}
	return t.inner.InvokableRun(ctx, argumentsInJSON, opts...)
}

type einoStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	ch     <-chan provider.ChatChunk
	errCh  <-chan error
}

func (s *einoStream) Recv() (provider.ChatChunk, error) {
	select {
	case <-s.ctx.Done():
		return provider.ChatChunk{}, s.ctx.Err()
	case ch, ok := <-s.ch:
		if !ok {
			if err, has := <-s.errCh; has && err != nil {
				return provider.ChatChunk{}, err
			}
			return provider.ChatChunk{}, io.EOF
		}
		return ch, nil
	}
}

func (s *einoStream) Close() error {
	s.cancel()
	return nil
}
