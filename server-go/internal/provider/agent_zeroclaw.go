package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"yinxiang/server-go/internal/httpx"
)

const (
	// ZeroClawModeWebhook invokes ZeroClaw Gateway's POST /webhook endpoint.
	ZeroClawModeWebhook = "webhook"
	// ZeroClawModeOpenAI invokes ZeroClaw Gateway's OpenAI-compatible POST /v1/chat/completions endpoint.
	ZeroClawModeOpenAI = "openai"
	// ZeroClawModeWS invokes ZeroClaw Gateway's streaming WebSocket /ws/chat endpoint.
	ZeroClawModeWS = "ws"

	defaultZeroClawBaseURL     = "http://127.0.0.1:42617"
	defaultZeroClawWebhookPath = "/webhook"
	defaultZeroClawWSPath      = "/ws/chat?agent=default"
	defaultZeroClawTimeoutSec  = 60
	defaultMaxZeroClawMem      = 1024
	maxZeroClawResponseBytes   = 4 << 20 // 4 MiB
)

// ConversationStore persists mappings between speaker session keys and ZeroClaw conversation IDs.
type ConversationStore interface {
	GetConversationID(ctx context.Context, sessionKey string) (string, bool, error)
	SetConversationID(ctx context.Context, sessionKey, speakerID, conversationID string) error
}

// ZeroClawConfig configures an LLMProvider backed by a ZeroClaw Gateway instance.
type ZeroClawConfig struct {
	BaseURL     string
	APIKey      string
	Mode        string // webhook (default) | openai | ws
	WebhookPath string // defaults to /webhook (or /ws/chat?agent=default in ws mode)
	Model       string
	TimeoutSec  int
	Proxy         string
	HTTPClient    *http.Client
	Store         ConversationStore
	MaxMemEntries int // optional cap for in-memory fallback map when Store is nil (default 1024)
}

// ZeroClawProvider implements LLMProvider over ZeroClaw Gateway while maintaining
// speaker-session <-> agent-conversation mappings.
type ZeroClawProvider struct {
	baseURL    string
	endpoint   string
	apiKey     string
	mode       string
	model      string
	httpClient *http.Client
	ownClient  bool
	store      ConversationStore

	memMu    sync.RWMutex
	mem      map[string]string
	memOrder []string
	maxMem   int
}

// NewZeroClawProvider builds a ZeroClawProvider with defaults filled.
func NewZeroClawProvider(cfg ZeroClawConfig) (*ZeroClawProvider, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultZeroClawBaseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("invalid zeroclaw base_url %q", cfg.BaseURL)
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if mode == "" {
		mode = ZeroClawModeWebhook
	}
	if mode != ZeroClawModeWebhook && mode != ZeroClawModeOpenAI && mode != ZeroClawModeWS {
		return nil, fmt.Errorf("unsupported zeroclaw mode %q (expected %q, %q, or %q)", mode, ZeroClawModeWebhook, ZeroClawModeOpenAI, ZeroClawModeWS)
	}

	endpoint := ""
	switch mode {
	case ZeroClawModeOpenAI:
		endpoint = zeroClawOpenAIURL(baseURL)
	case ZeroClawModeWS:
		endpoint = zeroClawWSURL(baseURL, cfg.WebhookPath)
	default:
		wp := strings.TrimSpace(cfg.WebhookPath)
		if wp == "" {
			wp = defaultZeroClawWebhookPath
		}
		if !strings.HasPrefix(wp, "/") {
			wp = "/" + wp
		}
		endpoint = baseURL + wp
	}

	client := cfg.HTTPClient
	ownClient := false
	if client == nil {
		timeoutSec := cfg.TimeoutSec
		if timeoutSec <= 0 {
			timeoutSec = defaultZeroClawTimeoutSec
		}
		client, err = httpx.NewClient(httpx.ClientOptions{
			Proxy:                 cfg.Proxy,
			ResponseHeaderTimeout: time.Duration(timeoutSec) * time.Second,
		})
		if err != nil {
			return nil, err
		}
		ownClient = true
	}

	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = "zeroclaw-agent"
	}

	maxMem := cfg.MaxMemEntries
	if maxMem <= 0 {
		maxMem = defaultMaxZeroClawMem
	}

	return &ZeroClawProvider{
		baseURL:    baseURL,
		endpoint:   endpoint,
		apiKey:     strings.TrimSpace(cfg.APIKey),
		mode:       mode,
		model:      model,
		httpClient: client,
		ownClient:  ownClient,
		store:      cfg.Store,
		mem:        make(map[string]string),
		maxMem:     maxMem,
	}, nil
}

// Close releases idle HTTP connections when the provider owns its client.
func (p *ZeroClawProvider) Close() error {
	if p.ownClient && p.httpClient != nil {
		p.httpClient.CloseIdleConnections()
	}
	return nil
}

// Name returns "zeroclaw".
func (p *ZeroClawProvider) Name() string { return "zeroclaw" }

// Model returns the configured model label.
func (p *ZeroClawProvider) Model() string { return p.model }

// Endpoint returns the resolved ZeroClaw gateway HTTP endpoint.
func (p *ZeroClawProvider) Endpoint() string { return p.endpoint }

// Mode returns "webhook", "openai", or "ws".
func (p *ZeroClawProvider) Mode() string { return p.mode }

// ConversationID returns the mapped agent conversation ID for sessionKey, using p.mem as an L1 cache.
func (p *ZeroClawProvider) ConversationID(ctx context.Context, sessionKey string) (string, bool, error) {
	sk := strings.TrimSpace(sessionKey)
	if sk == "" {
		sk = "speaker:default"
	}
	p.memMu.RLock()
	if id, ok := p.mem[sk]; ok && id != "" {
		p.memMu.RUnlock()
		return id, true, nil
	}
	p.memMu.RUnlock()

	if p.store == nil {
		return "", false, nil
	}
	id, ok, err := p.store.GetConversationID(ctx, sk)
	if err == nil && ok && id != "" {
		p.cachePut(sk, id)
	}
	return id, ok, err
}

func (p *ZeroClawProvider) cachePut(sessionKey, convID string) {
	p.memMu.Lock()
	if _, exists := p.mem[sessionKey]; !exists {
		if p.maxMem > 0 && len(p.mem) >= p.maxMem && len(p.memOrder) > 0 {
			oldest := p.memOrder[0]
			p.memOrder[0] = ""
			p.memOrder = p.memOrder[1:]
			delete(p.mem, oldest)
		}
		p.memOrder = append(p.memOrder, sessionKey)
	}
	p.mem[sessionKey] = convID
	p.memMu.Unlock()
}

func (p *ZeroClawProvider) saveConversationID(ctx context.Context, sessionKey, speakerID, convID string) error {
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return nil
	}
	var err error
	if p.store != nil {
		err = p.store.SetConversationID(ctx, sessionKey, speakerID, convID)
	}
	if err == nil {
		p.cachePut(sessionKey, convID)
	}
	return err
}

// StreamChat sends the request to ZeroClaw Gateway using the speaker's mapped conversation ID.
func (p *ZeroClawProvider) StreamChat(ctx context.Context, req ChatRequest) (LLMStream, error) {
	speakerID := strings.TrimSpace(req.SpeakerID)
	if speakerID == "" {
		speakerID = "default"
	}
	sessionKey := strings.TrimSpace(req.SessionKey)
	if sessionKey == "" {
		sessionKey = "speaker:" + speakerID
	}

	convID, _, _ := p.ConversationID(ctx, sessionKey)
	switch p.mode {
	case ZeroClawModeOpenAI:
		return p.streamOpenAI(ctx, req, sessionKey, speakerID, convID)
	case ZeroClawModeWS:
		return p.streamWS(ctx, req, sessionKey, speakerID, convID)
	default:
		return p.streamWebhook(ctx, req, sessionKey, speakerID, convID)
	}
}

type zeroClawWebhookRequest struct {
	Message        string        `json:"message"`
	SessionID      string        `json:"session_id"`
	SpeakerID      string        `json:"speaker_id"`
	ConversationID string        `json:"conversation_id,omitempty"`
	Model          string        `json:"model,omitempty"`
	Messages       []ChatMessage `json:"messages,omitempty"`
}

type zeroClawWebhookResponse struct {
	Response       string `json:"response"`
	Reply          string `json:"reply"`
	Content        string `json:"content"`
	ConversationID string `json:"conversation_id"`
	SessionID      string `json:"session_id"`
	Model          string `json:"model"`
	Error          string `json:"error"`
}

func (p *ZeroClawProvider) streamWebhook(ctx context.Context, req ChatRequest, sessionKey, speakerID, convID string) (LLMStream, error) {
	message := lastUserMessage(req.Messages)
	if message == "" {
		return nil, fmt.Errorf("zeroclaw request has no user message")
	}

	model := strings.TrimSpace(req.Model)
	if model == "" && p.model != "zeroclaw-agent" {
		model = p.model
	}

	bodyBytes, err := json.Marshal(zeroClawWebhookRequest{
		Message:        message,
		SessionID:      sessionKey,
		SpeakerID:      speakerID,
		ConversationID: convID,
		Model:          model,
		Messages:       req.Messages,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal zeroclaw webhook request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build zeroclaw request: %w", err)
	}
	p.applyHeaders(httpReq, sessionKey, speakerID, convID)
	httpReq.Header.Set("Accept", "text/event-stream, application/json")

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("zeroclaw request failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxLLMErrorBodyBytes))
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("zeroclaw gateway error (status=%d): %s", resp.StatusCode, msg)
	}

	if headerConv := strings.TrimSpace(resp.Header.Get("X-Conversation-ID")); headerConv != "" && headerConv != convID {
		if err := p.saveConversationID(ctx, sessionKey, speakerID, headerConv); err == nil {
			convID = headerConv
		}
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return &zeroClawSSEStream{
			ctx:        ctx,
			body:       resp.Body,
			reader:     bufio.NewReader(resp.Body),
			provider:   p,
			sessionKey: sessionKey,
			speakerID:  speakerID,
			lastConvID: convID,
		}, nil
	}

	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxZeroClawResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read zeroclaw response: %w", err)
	}
	if len(raw) > maxZeroClawResponseBytes {
		return nil, fmt.Errorf("zeroclaw response exceeds %d bytes limit", maxZeroClawResponseBytes)
	}
	var out zeroClawWebhookResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode zeroclaw response: %w", err)
	}
	if strings.TrimSpace(out.Error) != "" {
		return nil, fmt.Errorf("zeroclaw error: %s", out.Error)
	}

	returnedConv := firstNonEmpty(out.ConversationID, out.SessionID)
	if returnedConv != "" {
		if returnedConv != convID {
			_ = p.saveConversationID(ctx, sessionKey, speakerID, returnedConv)
		}
	} else if convID == "" {
		// Fall back to keeping the speaker session key bound so subsequent turns stay correlated.
		_ = p.saveConversationID(ctx, sessionKey, speakerID, sessionKey)
	}

	reply := firstNonEmpty(out.Response, out.Reply, out.Content)
	return &singleChunkStream{ctx: ctx, content: reply}, nil
}

func (p *ZeroClawProvider) streamOpenAI(ctx context.Context, req ChatRequest, sessionKey, speakerID, convID string) (LLMStream, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.model
	}

	payload := struct {
		Model       string        `json:"model"`
		Messages    []ChatMessage `json:"messages"`
		Stream      bool          `json:"stream"`
		Temperature *float64      `json:"temperature,omitempty"`
		MaxTokens   int           `json:"max_tokens,omitempty"`
		User        string        `json:"user,omitempty"`
	}{
		Model:       model,
		Messages:    req.Messages,
		Stream:      true,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		User:        firstNonEmpty(convID, sessionKey),
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal zeroclaw openai request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build zeroclaw openai request: %w", err)
	}
	p.applyHeaders(httpReq, sessionKey, speakerID, convID)
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("zeroclaw openai request failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxLLMErrorBodyBytes))
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("zeroclaw openai error (status=%d): %s", resp.StatusCode, msg)
	}

	if headerConv := strings.TrimSpace(resp.Header.Get("X-Conversation-ID")); headerConv != "" {
		if headerConv != convID {
			if err := p.saveConversationID(ctx, sessionKey, speakerID, headerConv); err == nil {
				convID = headerConv
			}
		}
	} else if convID == "" {
		if err := p.saveConversationID(ctx, sessionKey, speakerID, sessionKey); err == nil {
			convID = sessionKey
		}
	}

	return &zeroClawSSEStream{
		ctx:        ctx,
		body:       resp.Body,
		reader:     bufio.NewReader(resp.Body),
		provider:   p,
		sessionKey: sessionKey,
		speakerID:  speakerID,
		lastConvID: convID,
	}, nil
}

func (p *ZeroClawProvider) applyHeaders(req *http.Request, sessionKey, speakerID, convID string) {
	req.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	if sessionKey != "" {
		req.Header.Set("X-Session-ID", sessionKey)
	}
	if speakerID != "" {
		req.Header.Set("X-Speaker-ID", speakerID)
	}
	if convID != "" {
		req.Header.Set("X-Conversation-ID", convID)
	}
}

type singleChunkStream struct {
	ctx     context.Context
	content string
	sent    bool
}

func (s *singleChunkStream) Recv() (ChatChunk, error) {
	if err := s.ctx.Err(); err != nil {
		return ChatChunk{}, err
	}
	if s.sent || s.content == "" {
		return ChatChunk{}, io.EOF
	}
	s.sent = true
	return ChatChunk{Content: s.content, FinishReason: "stop"}, nil
}

func (s *singleChunkStream) Close() error { return nil }

type zeroClawSSEStream struct {
	ctx          context.Context
	body         io.ReadCloser
	reader       *bufio.Reader
	provider     *ZeroClawProvider
	sessionKey   string
	speakerID    string
	lastConvID   string
	maxLineBytes int
}

func (s *zeroClawSSEStream) Recv() (ChatChunk, error) {
	for {
		if err := s.ctx.Err(); err != nil {
			return ChatChunk{}, err
		}
		line, err := readSSELine(s.reader, s.maxLineBytes)
		if err != nil && err != io.EOF {
			if ctxErr := s.ctx.Err(); ctxErr != nil {
				return ChatChunk{}, ctxErr
			}
			return ChatChunk{}, fmt.Errorf("read zeroclaw sse line: %w", err)
		}

		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, ":") && strings.HasPrefix(trimmed, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if payload == "[DONE]" {
				return ChatChunk{}, io.EOF
			}
			if payload != "" {
				var evt struct {
					ConversationID string `json:"conversation_id"`
					SessionID      string `json:"session_id"`
					Delta          string `json:"delta"`
					Content        string `json:"content"`
					Response       string `json:"response"`
					FinishReason   string `json:"finish_reason"`
					Choices        []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
						FinishReason string `json:"finish_reason"`
					} `json:"choices"`
					Error any `json:"error,omitempty"`
				}
				if uerr := json.Unmarshal([]byte(payload), &evt); uerr != nil {
					return ChatChunk{}, fmt.Errorf("decode zeroclaw sse chunk: %w", uerr)
				}
				if cid := firstNonEmpty(evt.ConversationID, evt.SessionID); cid != "" && cid != s.lastConvID {
					if err := s.provider.saveConversationID(s.ctx, s.sessionKey, s.speakerID, cid); err == nil {
						s.lastConvID = cid
					}
				}
				if evt.Error != nil {
					switch v := evt.Error.(type) {
					case string:
						if strings.TrimSpace(v) != "" {
							return ChatChunk{}, fmt.Errorf("zeroclaw stream error: %s", v)
						}
					case map[string]any:
						if msg, ok := v["message"].(string); ok && msg != "" {
							return ChatChunk{}, fmt.Errorf("zeroclaw stream error: %s", msg)
						}
					}
				}
				if len(evt.Choices) > 0 {
					c := evt.Choices[0]
					if c.Delta.Content != "" || c.FinishReason != "" {
						return ChatChunk{Content: c.Delta.Content, FinishReason: c.FinishReason}, nil
					}
				}
				if text := firstNonEmpty(evt.Delta, evt.Content, evt.Response); text != "" || evt.FinishReason != "" {
					return ChatChunk{Content: text, FinishReason: evt.FinishReason}, nil
				}
			}
		}

		if err == io.EOF {
			return ChatChunk{}, io.EOF
		}
	}
}

func (s *zeroClawSSEStream) Close() error { return s.body.Close() }

func (p *ZeroClawProvider) streamWS(ctx context.Context, req ChatRequest, sessionKey, speakerID, convID string) (LLMStream, error) {
	message := lastUserMessage(req.Messages)
	if message == "" {
		return nil, fmt.Errorf("zeroclaw ws request has no user message")
	}

	headers := http.Header{}
	if p.apiKey != "" {
		headers.Set("Authorization", "Bearer "+p.apiKey)
	}
	if sessionKey != "" {
		headers.Set("X-Session-ID", sessionKey)
	}
	if speakerID != "" {
		headers.Set("X-Speaker-ID", speakerID)
	}
	if convID != "" {
		headers.Set("X-Conversation-ID", convID)
	}

	dialOpts := &websocket.DialOptions{
		HTTPClient: p.httpClient,
		HTTPHeader: headers,
	}
	conn, _, err := websocket.Dial(ctx, p.endpoint, dialOpts)
	if err != nil {
		return nil, fmt.Errorf("zeroclaw ws dial %s: %w", p.endpoint, err)
	}
	conn.SetReadLimit(maxZeroClawResponseBytes)

	// ZeroClaw v0.9.1 immediately emits {"type":"session_start","session_id":"..."} on connect.
	_, initData, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("zeroclaw ws read session_start: %w", err)
	}
	var initEvt zeroClawWSEvent
	if err := json.Unmarshal(initData, &initEvt); err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("zeroclaw ws decode session_start: %w", err)
	}
	if initEvt.Type == "error" {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("zeroclaw ws error: %s", initEvt.errText())
	}
	if initEvt.SessionID != "" && initEvt.SessionID != convID {
		_ = p.saveConversationID(ctx, sessionKey, speakerID, initEvt.SessionID)
	}

	payload, err := json.Marshal(struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	}{
		Type:    "message",
		Content: message,
	})
	if err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("marshal zeroclaw ws message: %w", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("zeroclaw ws send message: %w", err)
	}

	return &zeroClawWSStream{
		ctx:  ctx,
		conn: conn,
	}, nil
}

type zeroClawWSEvent struct {
	Type         string `json:"type"`
	Content      string `json:"content"`
	FullResponse string `json:"full_response"`
	SessionID    string `json:"session_id"`
	Message      string `json:"message"`
	Error        string `json:"error"`
}

func (e zeroClawWSEvent) errText() string {
	if s := firstNonEmpty(e.Message, e.Error, e.Content); s != "" {
		return s
	}
	return "unknown error"
}

type zeroClawWSStream struct {
	ctx       context.Context
	conn      *websocket.Conn
	closeOnce sync.Once
	sawChunk  bool
	done      bool
}

func (s *zeroClawWSStream) Recv() (ChatChunk, error) {
	if s.done {
		return ChatChunk{}, io.EOF
	}
	for {
		if err := s.ctx.Err(); err != nil {
			s.done = true
			return ChatChunk{}, err
		}
		_, data, err := s.conn.Read(s.ctx)
		if err != nil {
			s.done = true
			if ctxErr := s.ctx.Err(); ctxErr != nil {
				return ChatChunk{}, ctxErr
			}
			if websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				return ChatChunk{}, io.EOF
			}
			return ChatChunk{}, fmt.Errorf("read zeroclaw ws frame: %w", err)
		}

		var evt zeroClawWSEvent
		if err := json.Unmarshal(data, &evt); err != nil {
			s.done = true
			return ChatChunk{}, fmt.Errorf("decode zeroclaw ws frame: %w", err)
		}
		switch evt.Type {
		case "chunk":
			if evt.Content != "" {
				s.sawChunk = true
				return ChatChunk{Content: evt.Content}, nil
			}
		case "done":
			s.done = true
			if !s.sawChunk && evt.FullResponse != "" {
				return ChatChunk{Content: evt.FullResponse, FinishReason: "stop"}, nil
			}
			return ChatChunk{}, io.EOF
		case "error":
			s.done = true
			return ChatChunk{}, fmt.Errorf("zeroclaw ws error: %s", evt.errText())
		}
	}
}

func (s *zeroClawWSStream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		if s.ctx.Err() != nil {
			err = s.conn.CloseNow()
			return
		}
		err = s.conn.Close(websocket.StatusNormalClosure, "")
	})
	return err
}

func zeroClawWSURL(baseURL, path string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return baseURL + defaultZeroClawWSPath
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	wp := strings.TrimSpace(path)
	if wp == "" || wp == defaultZeroClawWebhookPath {
		wp = defaultZeroClawWSPath
	} else if !strings.HasPrefix(wp, "/") {
		wp = "/" + wp
	}
	return strings.TrimRight(u.String(), "/") + wp
}

func zeroClawOpenAIURL(baseURL string) string {
	trimmed := strings.TrimRight(baseURL, "/")
	switch {
	case strings.HasSuffix(trimmed, "/v1/chat/completions"):
		return trimmed
	case strings.HasSuffix(trimmed, "/v1"):
		return trimmed + "/chat/completions"
	default:
		return trimmed + "/v1/chat/completions"
	}
}

func lastUserMessage(msgs []ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser && strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
