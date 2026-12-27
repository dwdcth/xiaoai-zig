package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	maxTieredSessions     = 256
	maxPendingEdgeTurns   = 4
	defaultTieredSessKey  = "default"
)

type edgeTurn struct {
	user      string
	assistant string
}

// TieredProvider routes short colloquial utterances to EdgeLLM (e.g. Fold6 local Adreno/Hexagon)
// and escalates long, complex, or failing queries to CloudLLM (e.g. ZeroClaw/DeepSeek).
type TieredProvider struct {
	EdgeLLM             LLMProvider
	CloudLLM            LLMProvider
	BridgeStatefulCloud bool
	MaxEdgePromptRunes  int

	mu               sync.Mutex
	pendingEdgeTurns map[string][]edgeTurn
	sessionOrder     []string
}

var deepReasoningHints = []string{
	"为什么", "分析", "写一篇", "代码", "详细", "对比", "最新", "新闻", "查一下", "搜索", "规划", "提醒", "百科", "天气",
}

func shouldEscalateToCloud(userText string, maxRunes int) bool {
	if maxRunes <= 0 {
		maxRunes = 28
	}
	if utf8.RuneCountInString(userText) > maxRunes {
		return true
	}
	for _, kw := range deepReasoningHints {
		if strings.Contains(userText, kw) {
			return true
		}
	}
	return false
}

// Name returns "tiered(edge+cloud)".
func (t *TieredProvider) Name() string { return "tiered(edge+cloud)" }

func (t *TieredProvider) needsBridge() bool {
	if t.BridgeStatefulCloud {
		return true
	}
	if zc, ok := t.CloudLLM.(*ZeroClawProvider); ok && zc.Mode() != ZeroClawModeOpenAI {
		return true
	}
	return false
}

func tieredSessionKey(req ChatRequest) string {
	if sk := strings.TrimSpace(req.SessionKey); sk != "" {
		return sk
	}
	if spk := strings.TrimSpace(req.SpeakerID); spk != "" {
		return "speaker:" + spk
	}
	return defaultTieredSessKey
}

func (t *TieredProvider) recordEdgeTurn(sessionKey, userMsg, assistantReply string) {
	userMsg = strings.TrimSpace(userMsg)
	assistantReply = strings.TrimSpace(assistantReply)
	if userMsg == "" || assistantReply == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pendingEdgeTurns == nil {
		t.pendingEdgeTurns = make(map[string][]edgeTurn)
	}
	if _, exists := t.pendingEdgeTurns[sessionKey]; !exists {
		if len(t.pendingEdgeTurns) >= maxTieredSessions && len(t.sessionOrder) > 0 {
			oldest := t.sessionOrder[0]
			t.sessionOrder[0] = ""
			t.sessionOrder = t.sessionOrder[1:]
			delete(t.pendingEdgeTurns, oldest)
		}
		t.sessionOrder = append(t.sessionOrder, sessionKey)
	}
	turns := append(t.pendingEdgeTurns[sessionKey], edgeTurn{user: userMsg, assistant: assistantReply})
	if len(turns) > maxPendingEdgeTurns {
		turns = append([]edgeTurn(nil), turns[len(turns)-maxPendingEdgeTurns:]...)
	}
	t.pendingEdgeTurns[sessionKey] = turns
}

func (t *TieredProvider) peekEdgeTurns(sessionKey string) []edgeTurn {
	t.mu.Lock()
	defer t.mu.Unlock()
	turns := t.pendingEdgeTurns[sessionKey]
	if len(turns) == 0 {
		return nil
	}
	out := make([]edgeTurn, len(turns))
	copy(out, turns)
	return out
}

func (t *TieredProvider) clearEdgeTurns(sessionKey string) {
	t.mu.Lock()
	delete(t.pendingEdgeTurns, sessionKey)
	t.mu.Unlock()
}

func injectEdgeTurnsPrefix(messages []ChatMessage, turns []edgeTurn) []ChatMessage {
	if len(turns) == 0 || len(messages) == 0 {
		return messages
	}
	lastUserIdx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == RoleUser {
			lastUserIdx = i
			break
		}
	}
	if lastUserIdx < 0 {
		return messages
	}
	var b strings.Builder
	b.WriteString("【最近端侧对话上下文（供衔接）】\n")
	for _, turn := range turns {
		b.WriteString("用户：")
		b.WriteString(turn.user)
		b.WriteString("\n助手：")
		b.WriteString(turn.assistant)
		b.WriteString("\n")
	}
	b.WriteString("【当前用户问题】\n")
	b.WriteString(messages[lastUserIdx].Content)

	cloned := make([]ChatMessage, len(messages))
	copy(cloned, messages)
	cloned[lastUserIdx].Content = b.String()
	return cloned
}

type recordingEdgeStream struct {
	inner      LLMStream
	onComplete func(reply string)
	reply      strings.Builder
	mu         sync.Mutex
	recorded   bool
}

func (s *recordingEdgeStream) flush() {
	s.mu.Lock()
	if s.recorded {
		s.mu.Unlock()
		return
	}
	s.recorded = true
	text := s.reply.String()
	cb := s.onComplete
	s.mu.Unlock()
	if cb != nil {
		cb(text)
	}
}

func (s *recordingEdgeStream) Recv() (ChatChunk, error) {
	ch, err := s.inner.Recv()
	if ch.Content != "" {
		s.mu.Lock()
		s.reply.WriteString(ch.Content)
		s.mu.Unlock()
	}
	if errors.Is(err, io.EOF) {
		s.flush()
	}
	return ch, err
}

func (s *recordingEdgeStream) Close() error {
	s.flush()
	return s.inner.Close()
}

// StreamChat routes short requests to EdgeLLM and falls back/escalates to CloudLLM.
func (t *TieredProvider) StreamChat(ctx context.Context, req ChatRequest) (LLMStream, error) {
	msg := lastUserMessage(req.Messages)
	sk := tieredSessionKey(req)
	triedEdge := false

	callEdge := func() (LLMStream, error) {
		triedEdge = true
		st, err := t.EdgeLLM.StreamChat(ctx, req)
		if err != nil {
			return nil, err
		}
		return &recordingEdgeStream{
			inner: st,
			onComplete: func(reply string) {
				t.recordEdgeTurn(sk, msg, reply)
			},
		}, nil
	}

	if t.EdgeLLM != nil && !shouldEscalateToCloud(msg, t.MaxEdgePromptRunes) {
		st, err := callEdge()
		if err == nil {
			return st, nil
		}
		if t.CloudLLM == nil {
			return nil, err
		}
	}

	if t.CloudLLM == nil {
		if t.EdgeLLM != nil && !triedEdge {
			return callEdge()
		}
		return nil, fmt.Errorf("tiered provider: cloud LLM is nil")
	}

	cloudReq := req
	hasBridged := false
	if t.needsBridge() {
		if turns := t.peekEdgeTurns(sk); len(turns) > 0 {
			cloudReq.Messages = injectEdgeTurnsPrefix(req.Messages, turns)
			hasBridged = true
		}
	}

	st, err := t.CloudLLM.StreamChat(ctx, cloudReq)
	if err != nil {
		return nil, err
	}
	if hasBridged {
		t.clearEdgeTurns(sk)
	}
	return st, nil
}

// Close closes underlying providers that implement LLMCloser.
func (t *TieredProvider) Close() error {
	var firstErr error
	if c, ok := t.EdgeLLM.(LLMCloser); ok {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if c, ok := t.CloudLLM.(LLMCloser); ok {
		if err := c.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
