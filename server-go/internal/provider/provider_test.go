package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDefaultLLMProvidersComplete(t *testing.T) {
	want := []string{"deepseek", "dashscope", "moonshot", "ark", "zhipu", "qianfan", "minimax"}
	for _, name := range want {
		spec, ok := LookupLLMProvider(strings.ToUpper(name))
		if !ok {
			t.Fatalf("missing default provider %q", name)
		}
		if !strings.HasPrefix(spec.BaseURL, "https://") {
			t.Fatalf("provider %q invalid base_url: %q", name, spec.BaseURL)
		}
		if spec.DefaultModel == "" {
			t.Fatalf("provider %q missing default model", name)
		}
	}
	if got := len(DefaultLLMProviders()); got != len(want) {
		t.Fatalf("expected %d providers, got %d", len(want), got)
	}

	// Explicit overrides win over defaults.
	baseURL, apiKey, model, err := ResolveLLMConfig("deepseek", "http://127.0.0.1:8080/v1", "sk-test", "custom-model")
	if err != nil {
		t.Fatalf("ResolveLLMConfig: %v", err)
	}
	if baseURL != "http://127.0.0.1:8080/v1" || apiKey != "sk-test" || model != "custom-model" {
		t.Fatalf("unexpected resolved config: %q %q %q", baseURL, apiKey, model)
	}

	// Unknown provider without base_url returns error.
	if _, _, _, err := ResolveLLMConfig("unknown-xyz", "", "", ""); err == nil {
		t.Fatal("expected error for unknown provider without base_url")
	}
}

func TestOpenAIProviderStreamChat(t *testing.T) {
	var gotAuth, gotPath, gotModel string
	var gotStream bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		var body openAIChatRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotModel = body.Model
		gotStream = body.Stream

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			": keep-alive\n\n",
			"data: {\"choices\":[]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\"你好\"}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\"世界。\"},\"finish_reason\":\"stop\"}]}\n\n",
			"data: [DONE]\n\n",
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	p, err := NewOpenAIProvider(OpenAIConfig{
		Provider: "deepseek",
		BaseURL:  srv.URL + "/v1/",
		APIKey:   "sk-unit-test",
		Model:    "deepseek-chat",
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}

	stream, err := p.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	defer stream.Close()

	var text strings.Builder
	for {
		ch, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		text.WriteString(ch.Content)
	}

	if gotAuth != "Bearer sk-unit-test" || gotPath != "/v1/chat/completions" || gotModel != "deepseek-chat" || !gotStream {
		t.Fatalf("unexpected HTTP request: auth=%q path=%q model=%q stream=%v", gotAuth, gotPath, gotModel, gotStream)
	}
	if text.String() != "你好世界。" {
		t.Fatalf("unexpected streamed text: %q", text.String())
	}
}

func TestOpenAIProviderErrorsAndCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid api key", http.StatusUnauthorized)
	}))
	defer srv.Close()

	p, err := NewOpenAIProvider(OpenAIConfig{
		BaseURL: srv.URL,
		APIKey:  "bad",
		Model:   "m1",
	})
	if err != nil {
		t.Fatalf("NewOpenAIProvider: %v", err)
	}
	if _, err := p.StreamChat(context.Background(), ChatRequest{}); err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("expected 401 error details, got %v", err)
	}

	// Cancel mid-stream.
	release := make(chan struct{})
	cancelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"第一句\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		cancelSrv.Close()
	}()

	p2, err := NewOpenAIProvider(OpenAIConfig{BaseURL: cancelSrv.URL, Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := p2.StreamChat(ctx, ChatRequest{})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	defer stream.Close()

	ch, err := stream.Recv()
	if err != nil || ch.Content != "第一句" {
		t.Fatalf("expected first chunk, got %+v err=%v", ch, err)
	}
	cancel()
	if _, err := stream.Recv(); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestProviderOptionalInterfacesAndSSELineLimit(t *testing.T) {
	echo := NewEchoProvider(EchoConfig{})
	if meta, ok := any(echo).(LLMProviderMetadata); !ok || meta.Model() == "" || meta.Endpoint() == "" {
		t.Fatalf("echo missing metadata interface: %+v", ok)
	}

	oa, err := NewOpenAIProvider(OpenAIConfig{BaseURL: "http://127.0.0.1:9999/v1", Model: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := any(oa).(LLMProviderMetadata); !ok {
		t.Fatal("OpenAIProvider should implement LLMProviderMetadata")
	}
	closer, ok := any(oa).(LLMCloser)
	if !ok {
		t.Fatal("OpenAIProvider should implement LLMCloser")
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("OpenAIProvider.Close: %v", err)
	}
	if oa.httpClient.Timeout != 0 {
		t.Fatalf("expected OpenAI streaming client Timeout=0, got %v", oa.httpClient.Timeout)
	}
	tr, ok := oa.httpClient.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout <= 0 {
		t.Fatalf("expected ResponseHeaderTimeout > 0, got %#v", oa.httpClient.Transport)
	}

	longLine := "data: " + strings.Repeat("a", 64) + "\n"
	if _, err := readSSELine(bufio.NewReader(strings.NewReader(longLine)), 32); err == nil {
		t.Fatal("expected readSSELine error when exceeding maxBytes")
	}
	okLine := "data: ok\n"
	got, err := readSSELine(bufio.NewReader(strings.NewReader(okLine)), 32)
	if err != nil || got != okLine {
		t.Fatalf("unexpected readSSELine result: %q err=%v", got, err)
	}
}

func TestOpenAIProviderStreamsToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["tools"]; !ok {
			http.Error(w, "missing tools", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		lines := []string{
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"manage_","arguments":"{\"action\":"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"reminder","arguments":"\"list\"}"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		}
		for _, l := range lines {
			_, _ = w.Write([]byte(l + "\n\n"))
		}
	}))
	defer srv.Close()

	oa, err := NewOpenAIProvider(OpenAIConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := oa.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: RoleUser, Content: "查看提醒"}},
		Tools: []ToolDefinition{{
			Type: "function",
			Function: ToolFunctionDef{
				Name:        "manage_reminder",
				Description: "管理提醒",
				Parameters:  map[string]any{"type": "object"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	defer st.Close()

	ch, err := st.Recv()
	if err != nil {
		t.Fatalf("Recv: %v", err)
	}
	if ch.FinishReason != "tool_calls" || len(ch.ToolCalls) != 1 {
		t.Fatalf("unexpected chunk: %+v", ch)
	}
	tc := ch.ToolCalls[0]
	if tc.ID != "call_1" || tc.Function.Name != "manage_reminder" || tc.Function.Arguments != `{"action":"list"}` {
		t.Fatalf("unexpected assembled tool call: %+v", tc)
	}
	if _, err := st.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after tool_calls, got %v", err)
	}
}
