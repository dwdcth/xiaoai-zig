package provider

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type stubLLM struct {
	name  string
	reply string
	err   error
	calls int
}

func (s *stubLLM) Name() string { return s.name }

func (s *stubLLM) StreamChat(ctx context.Context, _ ChatRequest) (LLMStream, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return &singleChunkStream{ctx: ctx, content: s.reply}, nil
}

func TestTieredProviderRoutingAndFallback(t *testing.T) {
	edge := &stubLLM{name: "edge", reply: "本地回复"}
	cloud := &stubLLM{name: "cloud", reply: "云端回复"}
	tp := &TieredProvider{EdgeLLM: edge, CloudLLM: cloud}

	if tp.Name() != "tiered(edge+cloud)" {
		t.Fatalf("unexpected name: %q", tp.Name())
	}

	readReply := func(msg string) string {
		t.Helper()
		st, err := tp.StreamChat(context.Background(), ChatRequest{
			Messages: []ChatMessage{{Role: RoleUser, Content: msg}},
		})
		if err != nil {
			t.Fatalf("StreamChat(%q): %v", msg, err)
		}
		defer st.Close()
		ch, err := st.Recv()
		if err != nil && err != io.EOF {
			t.Fatalf("Recv: %v", err)
		}
		return ch.Content
	}

	// Short colloquial utterance -> EdgeLLM.
	if got := readReply("客厅开灯"); got != "本地回复" {
		t.Fatalf("expected edge reply, got %q", got)
	}
	if edge.calls != 1 || cloud.calls != 0 {
		t.Fatalf("unexpected call counts: edge=%d cloud=%d", edge.calls, cloud.calls)
	}

	// Deep reasoning hint -> CloudLLM.
	if got := readReply("为什么天空是蓝色的"); got != "云端回复" {
		t.Fatalf("expected cloud escalation for hint, got %q", got)
	}
	// Long query (>28 runes) -> CloudLLM.
	if got := readReply(strings.Repeat("啊", 30)); got != "云端回复" {
		t.Fatalf("expected cloud escalation for long query, got %q", got)
	}
	if edge.calls != 1 || cloud.calls != 2 {
		t.Fatalf("unexpected call counts after escalation: edge=%d cloud=%d", edge.calls, cloud.calls)
	}

	// EdgeLLM error -> fallback to CloudLLM.
	edge.err = errors.New("edge offline")
	if got := readReply("打开音乐"); got != "云端回复" {
		t.Fatalf("expected cloud fallback on edge error, got %q", got)
	}
	if edge.calls != 2 || cloud.calls != 3 {
		t.Fatalf("unexpected call counts after fallback: edge=%d cloud=%d", edge.calls, cloud.calls)
	}
}

type capturingLLM struct {
	reply    string
	lastMsgs []ChatMessage
	calls    int
	err      error
}

func (c *capturingLLM) Name() string { return "capturing" }

func (c *capturingLLM) StreamChat(ctx context.Context, req ChatRequest) (LLMStream, error) {
	c.calls++
	c.lastMsgs = append([]ChatMessage(nil), req.Messages...)
	if c.err != nil {
		return nil, c.err
	}
	return &singleChunkStream{ctx: ctx, content: c.reply}, nil
}

func TestTieredProviderNilCloudSafety(t *testing.T) {
	edge := &stubLLM{name: "edge", reply: "仅端侧回复"}
	tp := &TieredProvider{EdgeLLM: edge, CloudLLM: nil}

	// Escalated query falls back to edge instead of panicking when CloudLLM is nil.
	st, err := tp.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: RoleUser, Content: "为什么天空是蓝色的"}},
	})
	if err != nil {
		t.Fatalf("expected fallback to edge, got error: %v", err)
	}
	ch, _ := st.Recv()
	_ = st.Close()
	if ch.Content != "仅端侧回复" {
		t.Fatalf("unexpected reply: %q", ch.Content)
	}

	// Both nil -> explicit error, no panic.
	emptyTP := &TieredProvider{}
	if _, err := emptyTP.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: RoleUser, Content: "你好"}},
	}); err == nil {
		t.Fatal("expected error when both EdgeLLM and CloudLLM are nil")
	}

	// Edge error with nil CloudLLM returns edge error cleanly.
	edgeErr := errors.New("edge broken")
	edge.err = edgeErr
	if _, err := tp.StreamChat(context.Background(), ChatRequest{
		Messages: []ChatMessage{{Role: RoleUser, Content: "开灯"}},
	}); !errors.Is(err, edgeErr) {
		t.Fatalf("expected %v, got %v", edgeErr, err)
	}
}

func TestTieredProviderBridgesEdgeContextToStatefulCloud(t *testing.T) {
	edge := &stubLLM{name: "edge", reply: "已打开客厅灯"}
	cloud := &capturingLLM{reply: "云端已衔接"}
	tp := &TieredProvider{
		EdgeLLM:             edge,
		CloudLLM:            cloud,
		BridgeStatefulCloud: true,
	}

	// Turn 1: short utterance handled by EdgeLLM.
	st1, err := tp.StreamChat(context.Background(), ChatRequest{
		SessionKey: "speaker:dad",
		Messages:   []ChatMessage{{Role: RoleUser, Content: "打开客厅灯"}},
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	_, _ = st1.Recv()
	_, _ = st1.Recv() // EOF triggers record
	_ = st1.Close()

	// Turn 2: escalated query to stateful cloud receives turn 1 context prefix.
	origMsgs := []ChatMessage{{Role: RoleUser, Content: "为什么刚才那个灯比较暗"}}
	st2, err := tp.StreamChat(context.Background(), ChatRequest{
		SessionKey: "speaker:dad",
		Messages:   origMsgs,
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	_ = st2.Close()

	if origMsgs[0].Content != "为什么刚才那个灯比较暗" {
		t.Fatalf("original request slice must not be mutated: %q", origMsgs[0].Content)
	}
	got2 := cloud.lastMsgs[0].Content
	if !strings.Contains(got2, "打开客厅灯") || !strings.Contains(got2, "已打开客厅灯") || !strings.Contains(got2, "为什么刚才那个灯比较暗") {
		t.Fatalf("expected bridged edge turn context, got: %q", got2)
	}

	// Turn 3: buffer cleared after successful cloud turn, no duplicate bridge prefix.
	st3, err := tp.StreamChat(context.Background(), ChatRequest{
		SessionKey: "speaker:dad",
		Messages:   []ChatMessage{{Role: RoleUser, Content: "详细说说原因"}},
	})
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	_ = st3.Close()
	if strings.Contains(cloud.lastMsgs[0].Content, "已打开客厅灯") {
		t.Fatalf("expected edge context cleared after turn 2, got: %q", cloud.lastMsgs[0].Content)
	}
}
