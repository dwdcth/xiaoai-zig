package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type memConvStore struct {
	mu       sync.Mutex
	data     map[string]string
	setCalls int
}

func (m *memConvStore) GetConversationID(_ context.Context, sessionKey string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.data[sessionKey]
	return id, ok, nil
}

func (m *memConvStore) SetConversationID(_ context.Context, sessionKey, _ string, convID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = make(map[string]string)
	}
	m.setCalls++
	m.data[sessionKey] = convID
	return nil
}

func TestZeroClawWebhookMappingAndReply(t *testing.T) {
	var mu sync.Mutex
	var seen []map[string]any
	var authHeaders []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/webhook" || r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, body)
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		turn := len(seen)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		convID := "zc-conv-mom-1"
		if turn > 1 {
			convID = body["conversation_id"].(string)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"response":        "你好，这是第" + string(rune('0'+turn)) + "轮回复。",
			"conversation_id": convID,
		})
	}))
	defer srv.Close()

	store := &memConvStore{}
	p, err := NewZeroClawProvider(ZeroClawConfig{
		BaseURL: srv.URL,
		APIKey:  "pair-token-123",
		Store:   store,
	})
	if err != nil {
		t.Fatalf("NewZeroClawProvider: %v", err)
	}

	readAll := func(req ChatRequest) string {
		t.Helper()
		st, err := p.StreamChat(context.Background(), req)
		if err != nil {
			t.Fatalf("StreamChat: %v", err)
		}
		defer st.Close()
		var out strings.Builder
		for {
			ch, err := st.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			out.WriteString(ch.Content)
		}
		return out.String()
	}

	got1 := readAll(ChatRequest{
		SpeakerID:  "mom",
		SessionKey: "speaker:mom",
		Messages:   []ChatMessage{{Role: RoleUser, Content: "你好"}},
	})
	if !strings.Contains(got1, "第1轮") {
		t.Fatalf("unexpected first reply: %q", got1)
	}

	convID, ok, err := p.ConversationID(context.Background(), "speaker:mom")
	if err != nil || !ok || convID != "zc-conv-mom-1" {
		t.Fatalf("expected mapped conversation_id zc-conv-mom-1, got %q ok=%v err=%v", convID, ok, err)
	}

	// Second turn sends mapped conversation_id back to ZeroClaw.
	_ = readAll(ChatRequest{
		SpeakerID:  "mom",
		SessionKey: "speaker:mom",
		Messages:   []ChatMessage{{Role: RoleUser, Content: "继续"}},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(seen))
	}
	if authHeaders[0] != "Bearer pair-token-123" {
		t.Fatalf("expected bearer token, got %q", authHeaders[0])
	}
	if seen[1]["conversation_id"] != "zc-conv-mom-1" || seen[1]["speaker_id"] != "mom" {
		t.Fatalf("second turn did not propagate conversation_id/speaker_id: %+v", seen[1])
	}
}

func TestZeroClawOpenAISSEStream(t *testing.T) {
	var gotUser string
	var gotSessionHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotUser, _ = body["user"].(string)
		gotSessionHeader = r.Header.Get("X-Session-ID")

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Conversation-ID", "conv-sse-99")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"你好\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"世界。\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p, err := NewZeroClawProvider(ZeroClawConfig{
		BaseURL: srv.URL,
		Mode:    ZeroClawModeOpenAI,
		Model:   "agent-x",
	})
	if err != nil {
		t.Fatalf("NewZeroClawProvider: %v", err)
	}

	st, err := p.StreamChat(context.Background(), ChatRequest{
		SpeakerID: "kid",
		Messages:  []ChatMessage{{Role: RoleUser, Content: "讲个笑话"}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	defer st.Close()

	var text strings.Builder
	for {
		ch, err := st.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		text.WriteString(ch.Content)
	}
	if text.String() != "你好世界。" {
		t.Fatalf("got %q, want 你好世界。", text.String())
	}
	if gotSessionHeader != "speaker:kid" || gotUser != "speaker:kid" {
		t.Fatalf("unexpected headers/user: session=%q user=%q", gotSessionHeader, gotUser)
	}
	convID, ok, _ := p.ConversationID(context.Background(), "speaker:kid")
	if !ok || convID != "conv-sse-99" {
		t.Fatalf("expected X-Conversation-ID persisted, got %q ok=%v", convID, ok)
	}
}

func TestZeroClawRobustnessDedupAndLimits(t *testing.T) {
	store := &memConvStore{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"conversation_id\":\"conv-1\",\"delta\":\"a\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"conversation_id\":\"conv-1\",\"delta\":\"b\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"conversation_id\":\"conv-1\",\"delta\":\"c\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"conversation_id\":\"conv-2\",\"delta\":\"d\",\"finish_reason\":\"stop\"}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "/huge":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"response":"`+strings.Repeat("x", maxZeroClawResponseBytes+10)+`"}`)
		}
	}))
	defer srv.Close()

	p, err := NewZeroClawProvider(ZeroClawConfig{
		BaseURL:     srv.URL,
		WebhookPath: "/sse",
		TimeoutSec:  15,
		Store:       store,
	})
	if err != nil {
		t.Fatalf("NewZeroClawProvider: %v", err)
	}
	defer func() { _ = p.Close() }()

	if p.httpClient.Timeout != 0 {
		t.Fatalf("expected ZeroClaw Client.Timeout=0 for SSE safety, got %v", p.httpClient.Timeout)
	}
	tr, ok := p.httpClient.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout.Seconds() != 15 {
		t.Fatalf("expected ResponseHeaderTimeout=15s, got %#v", p.httpClient.Transport)
	}

	st, err := p.StreamChat(context.Background(), ChatRequest{
		SpeakerID: "dad",
		Messages:  []ChatMessage{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("StreamChat sse: %v", err)
	}
	defer st.Close()
	for {
		_, err := st.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
	}
	store.mu.Lock()
	calls := store.setCalls
	saved := store.data["speaker:dad"]
	store.mu.Unlock()
	if calls != 2 || saved != "conv-2" {
		t.Fatalf("expected conversation_id deduped to 2 writes ending at conv-2, got calls=%d saved=%q", calls, saved)
	}

	pHuge, err := NewZeroClawProvider(ZeroClawConfig{
		BaseURL:     srv.URL,
		WebhookPath: "/huge",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pHuge.StreamChat(context.Background(), ChatRequest{
		SpeakerID: "dad",
		Messages:  []ChatMessage{{Role: RoleUser, Content: "hi"}},
	}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized response error, got %v", err)
	}
}
