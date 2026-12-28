package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"yinxiang/server-go/internal/memory"
)

func TestStreamSanitizerStripsThinkAndCoT(t *testing.T) {
	var s StreamSanitizer
	chunks := []string{
		"前文<thi",
		"nk>内部推理</thi",
		"nk>正文",
		"<tool_call>{\"name\":\"x\"}</tool_call>",
		"结尾[当前时间：2026-12-27]",
		"！",
	}
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString(s.Feed(c))
	}
	b.WriteString(s.Flush())
	if got := b.String(); got != "前文正文结尾！" {
		t.Fatalf("unexpected sanitized output: %q", got)
	}

	var cot StreamSanitizer
	got := cot.Feed("这是凤凰传奇的《月亮之上》。回顾") + cot.Feed("上下文：用户问") + cot.Feed("多余推理") + cot.Flush()
	if got != "这是凤凰传奇的《月亮之上》。" || !cot.CoTTripped() {
		t.Fatalf("expected CoT truncated cleanly, got=%q tripped=%v", got, cot.CoTTripped())
	}
}

func TestTryHandleFastPathReminder(t *testing.T) {
	store, err := memory.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	reply, handled := TryHandleFastPathReminder(context.Background(), store, "mom", "五分钟后提醒我关火", now)
	if !handled || !strings.Contains(reply, "关火") {
		t.Fatalf("expected countdown handled, got handled=%v reply=%q", handled, reply)
	}
	listReply, handled := TryHandleFastPathReminder(context.Background(), store, "mom", "查看我的提醒", now)
	if !handled || !strings.Contains(listReply, "关火") {
		t.Fatalf("expected list handled, got handled=%v reply=%q", handled, listReply)
	}
	cancelReply, handled := TryHandleFastPathReminder(context.Background(), store, "mom", "取消关火提醒", now)
	if !handled || !strings.Contains(cancelReply, "已取消") {
		t.Fatalf("expected cancel handled, got handled=%v reply=%q", handled, cancelReply)
	}
}

func TestPlaybackPromiseGuardAllowsStatusStatements(t *testing.T) {
	for _, s := range []string{
		"正在播放凤凰传奇的《月亮之上》。",
		"当前正在播放《月亮之上》",
		"正在放《神奇校车》第一集。",
	} {
		if IsUngroundedPlaybackPromise(s) {
			t.Fatalf("status statement must NOT be flagged as promise: %q", s)
		}
		if IsExplicitPlaybackActionPromise(s) {
			t.Fatalf("status statement must NOT be flagged as explicit action: %q", s)
		}
	}
	if ShouldHoldPromiseCheck("正在播放") {
		t.Fatal("expected '正在播放' not held back by promise prefix check")
	}
	if !ShouldHoldPromiseCheck("正在为你") {
		t.Fatal("expected '正在为你' held back by promise prefix check")
	}
	for _, s := range []string{
		"正在为你播放《月亮之上》。",
		"好的，我这就给你播放《神奇校车》。",
		"马上给你切到下一首。",
	} {
		if !IsUngroundedPlaybackPromise(s) {
			t.Fatalf("expected promise flagged: %q", s)
		}
	}
	if !IsExplicitPlaybackActionPromise("好的，我这就给你播放《神奇校车》。") {
		t.Fatal("expected explicit action promise flagged even in status context")
	}
}
