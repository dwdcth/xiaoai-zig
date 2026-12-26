package provider

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestEchoProviderStreamsAndCancels(t *testing.T) {
	p := NewEchoProvider(EchoConfig{ChunkSize: 3, ChunkDelay: 2 * time.Millisecond})
	if p.Name() != "echo" || p.Model() != "echo-mock" {
		t.Fatalf("unexpected metadata: name=%q model=%q", p.Name(), p.Model())
	}

	st, err := p.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: RoleUser, Content: "[当前时间：2026年12月26日 19:10]\n请测试回声"}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	defer st.Close()

	var chunks int
	var full strings.Builder
	for {
		ch, err := st.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		chunks++
		full.WriteString(ch.Content)
	}
	if chunks < 3 || !strings.Contains(full.String(), "请测试回声") || !strings.Contains(full.String(), "回声模式") {
		t.Fatalf("unexpected echo stream: chunks=%d full=%q", chunks, full.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.StreamChat(ctx, ChatRequest{}); err == nil {
		t.Fatal("expected cancellation error")
	}
}
