package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
)

const (
	defaultMaxSteps           = 4
	defaultFailoverCoolMs     = 30000
	defaultVoiceMaxTokens     = 350
	cotLeakFallback           = "抱歉，我刚才没组织好语言，你可以再说一遍吗？"
	ungroundedPromiseFallback = "没听清你想听什么，可以再说一遍吗？"
	voiceSystemTailAnchor     = "【语音播报规则】你的名字是小智，不要自称小爱；严禁输出任何思考过程、上下文回顾或第三人称分析（如“根据之前的对话历史”“用户之前提到了”“回顾上下文”等），只输出直接对用户说的最终简短答复；始终使用简体中文口语化回复，简短自然（通常2到4句话），严禁输出Markdown符号、表格、代码块、URL链接、XML/HTML标签或Emoji；若没听清用户意思，只用一句简短中文温和请对方再说一遍；用户要求讲笑话或故事时直接开讲，不要先加客套前缀或标题；调用music_control时直接发tool_call，不要先输出前置口头客套话；涉及播放、切歌、选集、暂停或继续音乐/故事时，必须实际调用music_control工具，未实际调用工具时严禁口头承诺“好的，我这就给你播放/切到/换到/正在播放…”，即使历史对话刚讨论过某个节目或收到疑似误识别的短词，也只能温和请对方再说一遍。"
)

var ungroundedPlaybackPromiseRe = regexp.MustCompile(`(我(?:这就|马上|现在|立刻)?(?:给|为)你(?:播放?|切(?:到|回|换|过去)|换(?:到|成)|放(?:一?首|个)?)|(?:正在|马上|这就)(?:为你|给你)?(?:播放?|切(?:到|回|换|过去)|换(?:到|成))|我给你切过去)`)

var promiseLeadFillers = []string{"好的", "好呀", "好啊", "好吧", "没问题", "明白了", "明白", "收到", "了解", "可以", "行", "好", "嗯"}
var promiseLeadStarters = []string{"我这就", "我马上", "我现在", "我立刻", "我给", "我为", "这就", "马上", "正在"}

// shouldHoldPromiseCheck holds back only the opening clause when it still could turn into
// an ungrounded playback promise (0ms extra delay for normal replies).
func shouldHoldPromiseCheck(s string) bool {
	if ungroundedPlaybackPromiseRe.MatchString(s) {
		return true
	}
	if utf8.RuneCountInString(s) >= 36 {
		return false
	}
	for _, r := range s {
		if r == '。' || r == '！' || r == '？' || r == '\n' {
			return false
		}
	}
	rest := strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	if rest == "" {
		return true
	}
	for _, f := range promiseLeadFillers {
		if strings.HasPrefix(rest, f) {
			rest = strings.TrimLeftFunc(rest[len(f):], func(r rune) bool {
				return unicode.IsSpace(r) || unicode.IsPunct(r)
			})
			if rest == "" {
				return true
			}
			break
		}
		if strings.HasPrefix(f, rest) {
			return true
		}
	}
	for _, st := range promiseLeadStarters {
		if strings.HasPrefix(st, rest) || strings.HasPrefix(rest, st) {
			return true
		}
	}
	return false
}

// Config configures the in-process AgentProvider.
type Config struct {
	Primary        provider.LLMProvider
	Fallback       provider.LLMProvider // Optional local Hexagon NPU LLM for offline/error failover
	Registry       *Registry
	Memory         *memory.Store
	EnableReminder bool
	MaxSteps       int
	ToolFillerText string
	ModelLabel     string
	NowFunc        func() time.Time
}

// AgentProvider wraps an OpenAI-compatible streaming LLM with a lightweight ReAct tool loop,
// streaming <think>/<tool_call> sanitization, 0ms spoken filler on slow tools, and automatic failover.
type AgentProvider struct {
	primary        provider.LLMProvider
	fallback       provider.LLMProvider
	registry       *Registry
	store          *memory.Store
	enableReminder bool
	maxSteps       int
	fillerText     string
	modelLabel     string
	nowFunc        func() time.Time

	coolMu           sync.Mutex
	primaryCool      time.Time
	failoverCool     time.Duration
	lastUsedFallback bool
}

// NewAgentProvider constructs an in-process AgentProvider implementing provider.LLMProvider.
func NewAgentProvider(cfg Config) (*AgentProvider, error) {
	if cfg.Primary == nil {
		return nil, fmt.Errorf("agent primary LLM is required")
	}
	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultMaxSteps
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	reg := cfg.Registry
	if reg == nil {
		reg = NewRegistry()
	}
	model := strings.TrimSpace(cfg.ModelLabel)
	if model == "" {
		if meta, ok := cfg.Primary.(provider.LLMProviderMetadata); ok {
			model = meta.Model()
		}
	}
	return &AgentProvider{
		primary:        cfg.Primary,
		fallback:       cfg.Fallback,
		registry:       reg,
		store:          cfg.Memory,
		enableReminder: cfg.EnableReminder,
		maxSteps:       maxSteps,
		fillerText:     strings.TrimSpace(cfg.ToolFillerText),
		modelLabel:     model,
		nowFunc:        nowFn,
		failoverCool:   defaultFailoverCoolMs * time.Millisecond,
	}, nil
}

// Name returns "agent(<primary>)".
func (a *AgentProvider) Name() string {
	return "agent(" + a.primary.Name() + ")"
}

// Model returns the active model label.
func (a *AgentProvider) Model() string { return a.modelLabel }

// Endpoint returns the primary backend endpoint when available.
func (a *AgentProvider) Endpoint() string {
	if meta, ok := a.primary.(provider.LLMProviderMetadata); ok {
		return meta.Endpoint()
	}
	return "in-process"
}

// Close closes underlying providers implementing provider.LLMCloser.
func (a *AgentProvider) Close() error {
	var firstErr error
	if c, ok := a.primary.(provider.LLMCloser); ok {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if c, ok := a.fallback.(provider.LLMCloser); ok {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (a *AgentProvider) isPrimaryCooling() bool {
	a.coolMu.Lock()
	defer a.coolMu.Unlock()
	return !a.primaryCool.IsZero() && a.nowFunc().Before(a.primaryCool)
}

func (a *AgentProvider) markPrimaryFailure() {
	a.coolMu.Lock()
	a.primaryCool = a.nowFunc().Add(a.failoverCool)
	a.lastUsedFallback = true
	a.coolMu.Unlock()
}

func (a *AgentProvider) clearPrimaryCooldown() {
	a.coolMu.Lock()
	a.primaryCool = time.Time{}
	a.lastUsedFallback = false
	a.coolMu.Unlock()
}

// IsOfflineFallback reports whether primary is cooling down or the most recent request
// routed through the local fallback LLM (e.g. Hexagon NPU :18093).
func (a *AgentProvider) IsOfflineFallback() bool {
	if a == nil || a.fallback == nil {
		return false
	}
	a.coolMu.Lock()
	defer a.coolMu.Unlock()
	if !a.primaryCool.IsZero() && a.nowFunc().Before(a.primaryCool) {
		return true
	}
	return a.lastUsedFallback
}

// StreamChat runs the fast-path reminder check, then drives the streaming ReAct loop in a background goroutine.
func (a *AgentProvider) StreamChat(ctx context.Context, req provider.ChatRequest) (provider.LLMStream, error) {
	if a.enableReminder && a.store != nil {
		if userText := lastUserText(req.Messages); userText != "" {
			if reply, ok := TryHandleFastPathReminder(ctx, a.store, req.SpeakerID, userText, a.nowFunc()); ok {
				return &staticAgentStream{ctx: ctx, content: reply}, nil
			}
		}
	}

	sctx, cancel := context.WithCancel(ctx)
	ch := make(chan provider.ChatChunk, 32)
	errCh := make(chan error, 1)

	go func() {
		defer close(ch)
		defer close(errCh)
		if err := a.runLoop(sctx, req, ch); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- err
		}
	}()

	return &agentStream{
		ctx:    sctx,
		cancel: cancel,
		ch:     ch,
		errCh:  errCh,
	}, nil
}

func (a *AgentProvider) runLoop(ctx context.Context, req provider.ChatRequest, out chan<- provider.ChatChunk) error {
	messages := appendVoiceAnchors(req.Messages)
	tools := a.registry.Definitions()
	tc := ToolContext{
		SpeakerID:  memory.NormalizeSpeakerID(req.SpeakerID),
		SessionKey: req.SessionKey,
	}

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

	emittedAnyText := false
	fillerSent := false

	for step := 0; step < a.maxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		usePrimary := !a.isPrimaryCooling() || a.fallback == nil
		var llm provider.LLMProvider
		var stepTools []provider.ToolDefinition
		stepModel := req.Model
		if usePrimary {
			llm = a.primary
			stepTools = tools
		} else {
			llm = a.fallback
			stepModel = "" // let fallback use its own configured model during cooldown
		}

		maxTokens := req.MaxTokens
		if maxTokens <= 0 {
			maxTokens = defaultVoiceMaxTokens
		}
		stream, err := llm.StreamChat(ctx, provider.ChatRequest{
			Model:       stepModel,
			Messages:    messages,
			Tools:       stepTools,
			Temperature: req.Temperature,
			MaxTokens:   maxTokens,
			SessionKey:  req.SessionKey,
			SpeakerID:   req.SpeakerID,
		})
		if err != nil {
			if usePrimary && a.fallback != nil && !emittedAnyText && ctx.Err() == nil {
				log.Printf("⚠️ [agent] primary LLM failed (%v), failing over to %s", err, a.fallback.Name())
				a.markPrimaryFailure()
				return a.streamFallbackOnly(ctx, req, messages, emit)
			}
			return err
		}
		if usePrimary {
			a.clearPrimaryCooldown()
		}

		var sanitizer StreamSanitizer
		var assistantText strings.Builder
		var toolCalls []provider.ToolCall
		var recvErr error
		var promiseBuf strings.Builder
		promiseChecked := emittedAnyText

		flushPromiseBuf := func() error {
			if promiseBuf.Len() == 0 {
				return nil
			}
			s := promiseBuf.String()
			promiseBuf.Reset()
			promiseChecked = true
			if ungroundedPlaybackPromiseRe.MatchString(s) {
				log.Printf("🚫 [agent] blocked ungrounded playback promise (no music_control call): %q", s)
				emittedAnyText = true
				assistantText.WriteString(ungroundedPromiseFallback)
				return emit(ungroundedPromiseFallback)
			}
			emittedAnyText = true
			assistantText.WriteString(s)
			return emit(s)
		}

		for {
			chunk, rerr := stream.Recv()
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				recvErr = rerr
				break
			}
			if len(chunk.ToolCalls) > 0 {
				toolCalls = append(toolCalls, chunk.ToolCalls...)
			}
			if chunk.Content != "" {
				clean := sanitizer.Feed(chunk.Content)
				if clean != "" {
					if !promiseChecked {
						promiseBuf.WriteString(clean)
						if !shouldHoldPromiseCheck(promiseBuf.String()) {
							if err := flushPromiseBuf(); err != nil {
								_ = stream.Close()
								return err
							}
						}
						continue
					}
					emittedAnyText = true
					assistantText.WriteString(clean)
					if err := emit(clean); err != nil {
						_ = stream.Close()
						return err
					}
				}
				if sanitizer.CoTTripped() {
					log.Printf("🚫 [agent] truncated untagged CoT monologue leak")
					break
				}
			}
		}
		_ = stream.Close()

		if recvErr != nil {
			if usePrimary && a.fallback != nil && !emittedAnyText && promiseBuf.Len() == 0 && ctx.Err() == nil {
				log.Printf("⚠️ [agent] primary stream failed (%v), failing over to %s", recvErr, a.fallback.Name())
				a.markPrimaryFailure()
				return a.streamFallbackOnly(ctx, req, messages, emit)
			}
			return recvErr
		}

		if tail := sanitizer.Flush(); tail != "" {
			if !promiseChecked {
				promiseBuf.WriteString(tail)
			} else {
				emittedAnyText = true
				assistantText.WriteString(tail)
				if err := emit(tail); err != nil {
					return err
				}
			}
		}

		if sanitizer.CoTTripped() {
			if !promiseChecked && promiseBuf.Len() > 0 {
				return flushPromiseBuf()
			}
			if !emittedAnyText {
				return emit(cotLeakFallback)
			}
			return nil
		}

		if len(toolCalls) == 0 {
			if !promiseChecked {
				return flushPromiseBuf()
			}
			return nil
		}

		// Model issued real tool calls; flush any buffered lead text without false-blocking it.
		if !promiseChecked && promiseBuf.Len() > 0 {
			hasMusic := false
			for _, tc := range toolCalls {
				if tc.Function.Name == "music_control" {
					hasMusic = true
					break
				}
			}
			if hasMusic {
				s := promiseBuf.String()
				promiseBuf.Reset()
				emittedAnyText = true
				assistantText.WriteString(s)
				if err := emit(s); err != nil {
					return err
				}
			} else if err := flushPromiseBuf(); err != nil {
				return err
			}
		}

		// 0ms spoken filler when slow web/encyclopedia tools trigger before any visible text.
		if !emittedAnyText && !fillerSent && a.fillerText != "" && a.registry.HasSlow(toolCalls) {
			fillerSent = true
			if err := emit(a.fillerText); err != nil {
				return err
			}
		}

		messages = append(messages, provider.ChatMessage{
			Role:      provider.RoleAssistant,
			Content:   assistantText.String(),
			ToolCalls: toolCalls,
		})
		toolMsgs, terminate := a.registry.ExecuteAllWithMeta(ctx, tc, toolCalls)
		if terminate {
			return nil
		}
		messages = append(messages, toolMsgs...)
	}

	return nil
}

func (a *AgentProvider) streamFallbackOnly(ctx context.Context, req provider.ChatRequest, messages []provider.ChatMessage, emit func(string) error) error {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultVoiceMaxTokens
	}
	st, err := a.fallback.StreamChat(ctx, provider.ChatRequest{
		Messages:    messages,
		Temperature: req.Temperature,
		MaxTokens:   maxTokens,
		SessionKey:  req.SessionKey,
		SpeakerID:   req.SpeakerID,
	})
	if err != nil {
		return err
	}
	defer st.Close()
	var sanitizer StreamSanitizer
	emittedAny := false
	for {
		ch, rerr := st.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
		if ch.Content != "" {
			if clean := sanitizer.Feed(ch.Content); clean != "" {
				emittedAny = true
				if err := emit(clean); err != nil {
					return err
				}
			}
			if sanitizer.CoTTripped() {
				log.Printf("🚫 [agent] truncated untagged CoT monologue leak on fallback")
				break
			}
		}
	}
	if tail := sanitizer.Flush(); tail != "" {
		emittedAny = true
		if err := emit(tail); err != nil {
			return err
		}
	}
	if sanitizer.CoTTripped() && !emittedAny {
		return emit(cotLeakFallback)
	}
	return nil
}

func appendVoiceAnchors(in []provider.ChatMessage) []provider.ChatMessage {
	if len(in) == 0 {
		return []provider.ChatMessage{{Role: provider.RoleSystem, Content: voiceSystemTailAnchor}}
	}
	out := make([]provider.ChatMessage, len(in))
	copy(out, in)
	if out[0].Role == provider.RoleSystem {
		if !strings.Contains(out[0].Content, "【语音播报规则】") {
			out[0].Content = strings.TrimSpace(out[0].Content) + "\n\n" + voiceSystemTailAnchor
		}
		return out
	}
	return append([]provider.ChatMessage{{Role: provider.RoleSystem, Content: voiceSystemTailAnchor}}, out...)
}

func lastUserText(msgs []provider.ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == provider.RoleUser && strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

type agentStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	ch     <-chan provider.ChatChunk
	errCh  <-chan error
}

func (s *agentStream) Recv() (provider.ChatChunk, error) {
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

func (s *agentStream) Close() error {
	s.cancel()
	return nil
}

type staticAgentStream struct {
	ctx     context.Context
	content string
	sent    bool
}

func (s *staticAgentStream) Recv() (provider.ChatChunk, error) {
	if err := s.ctx.Err(); err != nil {
		return provider.ChatChunk{}, err
	}
	if s.sent || s.content == "" {
		return provider.ChatChunk{}, io.EOF
	}
	s.sent = true
	return provider.ChatChunk{Content: s.content, FinishReason: "stop"}, nil
}

func (s *staticAgentStream) Close() error { return nil }
