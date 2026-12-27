package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"yinxiang/server-go/internal/httpx"
)

const (
	maxLLMErrorBodyBytes     = 4096
	defaultOpenAIHeaderSec   = 60
)

// OpenAIConfig parameterizes an OpenAI-compatible streaming Chat Completions client.
type OpenAIConfig struct {
	Provider   string
	BaseURL    string
	APIKey     string
	Model      string
	Proxy      string
	TimeoutSec int // ResponseHeaderTimeout in seconds; defaults to 60 (does not cut off long SSE streams).
	HTTPClient *http.Client
}

// OpenAIProvider implements LLMProvider against any OpenAI-compatible /chat/completions endpoint.
type OpenAIProvider struct {
	name       string
	endpoint   string
	apiKey     string
	model      string
	httpClient *http.Client
	ownClient  bool
}

// NewOpenAIProvider builds an OpenAIProvider, resolving built-in defaults from llm_defaults.go when Provider is set.
func NewOpenAIProvider(cfg OpenAIConfig) (*OpenAIProvider, error) {
	baseURL, apiKey, model, err := ResolveLLMConfig(cfg.Provider, cfg.BaseURL, cfg.APIKey, cfg.Model)
	if err != nil {
		return nil, err
	}

	client := cfg.HTTPClient
	ownClient := false
	if client == nil {
		timeoutSec := cfg.TimeoutSec
		if timeoutSec <= 0 {
			timeoutSec = defaultOpenAIHeaderSec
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

	name := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if name == "" {
		name = "openai-compatible"
	}

	return &OpenAIProvider{
		name:       name,
		endpoint:   chatCompletionsURL(baseURL),
		apiKey:     apiKey,
		model:      model,
		httpClient: client,
		ownClient:  ownClient,
	}, nil
}

// Close releases idle HTTP connections when the provider owns its client.
func (p *OpenAIProvider) Close() error {
	if p.ownClient && p.httpClient != nil {
		p.httpClient.CloseIdleConnections()
	}
	return nil
}

// Name returns the provider identifier.
func (p *OpenAIProvider) Name() string { return p.name }

// Model returns the default model configured on this provider.
func (p *OpenAIProvider) Model() string { return p.model }

// Endpoint returns the resolved chat completions URL.
func (p *OpenAIProvider) Endpoint() string { return p.endpoint }

func chatCompletionsURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(trimmed, "/chat/completions") {
		return trimmed
	}
	return trimmed + "/chat/completions"
}

type openAIChatRequest struct {
	Model       string           `json:"model"`
	Messages    []ChatMessage    `json:"messages"`
	Tools       []ToolDefinition `json:"tools,omitempty"`
	Stream      bool             `json:"stream"`
	Temperature *float64         `json:"temperature,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
}

type openAIStreamResponse struct {
	Choices []struct {
		Delta struct {
			Content   string     `json:"content"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

// StreamChat opens an SSE streaming request to the configured /chat/completions endpoint.
func (p *OpenAIProvider) StreamChat(ctx context.Context, req ChatRequest) (LLMStream, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.model
	}

	bodyBytes, err := json.Marshal(openAIChatRequest{
		Model:       model,
		Messages:    req.Messages,
		Tools:       req.Tools,
		Stream:      true,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal chat request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("build chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("chat request failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxLLMErrorBodyBytes))
		msg := strings.TrimSpace(string(snippet))
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("chat api error (status=%d): %s", resp.StatusCode, msg)
	}

	return &openAIStream{
		ctx:    ctx,
		body:   resp.Body,
		reader: bufio.NewReader(resp.Body),
	}, nil
}

type openAIStream struct {
	ctx          context.Context
	body         io.ReadCloser
	reader       *bufio.Reader
	maxLineBytes int
	toolCalls    []ToolCall
	emittedCalls bool
}

func (s *openAIStream) appendToolDeltas(deltas []ToolCall) {
	for _, d := range deltas {
		idx := d.Index
		if idx < 0 {
			idx = 0
		}
		for len(s.toolCalls) <= idx {
			s.toolCalls = append(s.toolCalls, ToolCall{Index: len(s.toolCalls), Type: "function"})
		}
		tc := &s.toolCalls[idx]
		if d.ID != "" {
			tc.ID = d.ID
		}
		if d.Type != "" {
			tc.Type = d.Type
		}
		if d.Function.Name != "" {
			tc.Function.Name += d.Function.Name
		}
		if d.Function.Arguments != "" {
			tc.Function.Arguments += d.Function.Arguments
		}
	}
}

func (s *openAIStream) flushToolCalls() (ChatChunk, bool) {
	if s.emittedCalls || len(s.toolCalls) == 0 {
		return ChatChunk{}, false
	}
	s.emittedCalls = true
	calls := make([]ToolCall, 0, len(s.toolCalls))
	for _, tc := range s.toolCalls {
		if tc.Function.Name != "" {
			calls = append(calls, tc)
		}
	}
	if len(calls) == 0 {
		return ChatChunk{}, false
	}
	return ChatChunk{
		FinishReason: "tool_calls",
		ToolCalls:    calls,
	}, true
}

func (s *openAIStream) Recv() (ChatChunk, error) {
	for {
		if err := s.ctx.Err(); err != nil {
			return ChatChunk{}, err
		}

		line, err := readSSELine(s.reader, s.maxLineBytes)
		if err != nil && err != io.EOF {
			if ctxErr := s.ctx.Err(); ctxErr != nil {
				return ChatChunk{}, ctxErr
			}
			return ChatChunk{}, fmt.Errorf("read sse line: %w", err)
		}

		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, ":") && strings.HasPrefix(trimmed, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if payload == "[DONE]" {
				if ch, ok := s.flushToolCalls(); ok {
					return ch, nil
				}
				return ChatChunk{}, io.EOF
			}
			if payload != "" {
				var evt openAIStreamResponse
				if uerr := json.Unmarshal([]byte(payload), &evt); uerr != nil {
					return ChatChunk{}, fmt.Errorf("decode sse chunk: %w", uerr)
				}
				if evt.Error != nil && evt.Error.Message != "" {
					return ChatChunk{}, fmt.Errorf("llm stream error: %s", evt.Error.Message)
				}
				if len(evt.Choices) > 0 {
					c := evt.Choices[0]
					if len(c.Delta.ToolCalls) > 0 {
						s.appendToolDeltas(c.Delta.ToolCalls)
					}
					if c.FinishReason == "tool_calls" {
						if ch, ok := s.flushToolCalls(); ok {
							return ch, nil
						}
					}
					if c.Delta.Content != "" || (c.FinishReason != "" && len(s.toolCalls) == 0) {
						return ChatChunk{
							Content:      c.Delta.Content,
							FinishReason: c.FinishReason,
						}, nil
					}
				}
			}
		}

		if err == io.EOF {
			if ch, ok := s.flushToolCalls(); ok {
				return ch, nil
			}
			return ChatChunk{}, io.EOF
		}
	}
}

func (s *openAIStream) Close() error {
	return s.body.Close()
}
