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

	"yinxiang/server-go/internal/httpx"
)

const (
	// ZeroClawModeWebhook invokes ZeroClaw Gateway's POST /webhook endpoint.
	ZeroClawModeWebhook = "webhook"
	// ZeroClawModeOpenAI invokes ZeroClaw Gateway's OpenAI-compatible POST /v1/chat/completions endpoint.
	ZeroClawModeOpenAI = "openai"

	defaultZeroClawBaseURL     = "http://127.0.0.1:42617"
	defaultZeroClawWebhookPath = "/webhook"
	defaultZeroClawTimeoutSec  = 60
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
	Mode        string // webhook (default) | openai
	WebhookPath string // defaults to /webhook
	Model       string
	TimeoutSec  int
	Proxy       string
	HTTPClient  *http.Client
	Store       ConversationStore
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

	memMu sync.RWMutex
	mem   map[string]string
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
	if mode != ZeroClawModeWebhook && mode != ZeroClawModeOpenAI {
		return nil, fmt.Errorf("unsupported zeroclaw mode %q (expected %q or %q)", mode, ZeroClawModeWebhook, ZeroClawModeOpenAI)
	}

	endpoint := ""
	switch mode {
	case ZeroClawModeOpenAI:
		endpoint = zeroClawOpenAIURL(baseURL)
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

// Mode returns "webhook" or "openai".
func (p *ZeroClawProvider) Mode() string { return p.mode }

// ConversationID returns the mapped agent conversation ID for sessionKey, if any.
func (p *ZeroClawProvider) ConversationID(ctx context.Context, sessionKey string) (string, bool, error) {
	sk := strings.TrimSpace(sessionKey)
	if sk == "" {
		sk = "speaker:default"
	}
	if p.store != nil {
		return p.store.GetConversationID(ctx, sk)
	}
	p.memMu.RLock()
	id, ok := p.mem[sk]
	p.memMu.RUnlock()
	return id, ok && id != "", nil
}

func (p *ZeroClawProvider) saveConversationID(ctx context.Context, sessionKey, speakerID, convID string) error {
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return nil
	}
	if p.store != nil {
		return p.store.SetConversationID(ctx, sessionKey, speakerID, convID)
	}
	p.memMu.Lock()
	p.mem[sessionKey] = convID
	p.memMu.Unlock()
	return nil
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
	if p.mode == ZeroClawModeOpenAI {
		return p.streamOpenAI(ctx, req, sessionKey, speakerID, convID)
	}
	return p.streamWebhook(ctx, req, sessionKey, speakerID, convID)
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
