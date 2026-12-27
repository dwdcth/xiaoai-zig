package memory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreSpeakerIsolationMessagesAndFacts(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "mem.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Append interleaved turns for mom and kid.
	if _, err := store.AppendMessage(ctx, Message{SpeakerID: "mom", Role: "user", Content: "早上好"}); err != nil {
		t.Fatalf("append mom 1: %v", err)
	}
	if _, err := store.AppendMessage(ctx, Message{SpeakerID: "kid", Role: "user", Content: "我想听故事"}); err != nil {
		t.Fatalf("append kid 1: %v", err)
	}
	if _, err := store.AppendMessage(ctx, Message{SpeakerID: "mom", Role: "assistant", Content: "早上好，需要咖啡吗？", Provider: "deepseek"}); err != nil {
		t.Fatalf("append mom 2: %v", err)
	}
	if _, err := store.AppendMessage(ctx, Message{SpeakerID: "", Role: "user", Content: "未识别说话人"}); err != nil {
		t.Fatalf("append default: %v", err)
	}

	momHist, err := store.RecentMessages(ctx, "mom", 10)
	if err != nil {
		t.Fatalf("RecentMessages mom: %v", err)
	}
	if len(momHist) != 2 || momHist[0].Content != "早上好" || momHist[1].Content != "早上好，需要咖啡吗？" {
		t.Fatalf("unexpected mom history: %+v", momHist)
	}

	kidHist, err := store.RecentMessages(ctx, "kid", 10)
	if err != nil {
		t.Fatalf("RecentMessages kid: %v", err)
	}
	if len(kidHist) != 1 || kidHist[0].Content != "我想听故事" {
		t.Fatalf("unexpected kid history: %+v", kidHist)
	}

	defaultHist, err := store.RecentMessages(ctx, DefaultSpeakerID, 10)
	if err != nil || len(defaultHist) != 1 || defaultHist[0].Content != "未识别说话人" {
		t.Fatalf("unexpected default history: %+v err=%v", defaultHist, err)
	}

	// Upsert fact + overwrite same key for mom, isolated from kid.
	if _, err := store.UpsertFact(ctx, Fact{SpeakerID: "mom", Key: "favorite", Value: "拿铁"}); err != nil {
		t.Fatalf("upsert fact 1: %v", err)
	}
	updated, err := store.UpsertFact(ctx, Fact{SpeakerID: "mom", Key: "favorite", Value: "美式"})
	if err != nil {
		t.Fatalf("upsert fact 2: %v", err)
	}
	if updated.Value != "美式" {
		t.Fatalf("expected updated value 美式, got %q", updated.Value)
	}
	if _, err := store.UpsertFact(ctx, Fact{SpeakerID: "kid", Key: "favorite", Value: "西游记"}); err != nil {
		t.Fatalf("upsert kid fact: %v", err)
	}

	momFacts, err := store.ListFacts(ctx, "mom", 10, 0)
	if err != nil || len(momFacts) != 1 || momFacts[0].Value != "美式" {
		t.Fatalf("unexpected mom facts: %+v err=%v", momFacts, err)
	}
	prompt := FormatFactsPrompt("mom", momFacts)
	if !strings.Contains(prompt, "mom") || !strings.Contains(prompt, "美式") {
		t.Fatalf("unexpected formatted prompt: %q", prompt)
	}

	// Session <-> conversation mapping persistence across reopen.
	if err := store.SetConversationID(ctx, "speaker:mom", "mom", "zc-conv-42"); err != nil {
		t.Fatalf("SetConversationID: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	convID, ok, err := reopened.GetConversationID(ctx, "speaker:mom")
	if err != nil || !ok || convID != "zc-conv-42" {
		t.Fatalf("expected persisted conv id zc-conv-42, got %q ok=%v err=%v", convID, ok, err)
	}

	speakers, err := reopened.ListSpeakers(ctx)
	if err != nil || len(speakers) != 3 {
		t.Fatalf("expected 3 speakers, got %+v err=%v", speakers, err)
	}
	stats, err := reopened.Stats(ctx)
	if err != nil || stats.Messages != 4 || stats.Facts != 2 || stats.Sessions != 3 {
		t.Fatalf("unexpected stats: %+v err=%v", stats, err)
	}

	// Delete fact & clear one speaker's messages.
	deleted, err := reopened.DeleteFact(ctx, updated.ID)
	if err != nil || !deleted {
		t.Fatalf("DeleteFact: deleted=%v err=%v", deleted, err)
	}
	cleared, err := reopened.ClearMessages(ctx, "kid")
	if err != nil || cleared != 1 {
		t.Fatalf("ClearMessages kid: cleared=%d err=%v", cleared, err)
	}
	momList, total, err := reopened.ListMessages(ctx, MessageQuery{SpeakerID: "mom", Limit: 10})
	if err != nil || total != 2 || len(momList) != 2 {
		t.Fatalf("mom messages should remain intact: total=%d len=%d err=%v", total, len(momList), err)
	}
}

func TestExtractFactsFromText(t *testing.T) {
	tests := []struct {
		text      string
		wantCount int
		wantKey   string
		wantVal   string
	}{
		{"今天天气真不错", 0, "", ""},
		{"我喜欢干啥", 0, "", ""},
		{"我喜欢吃什么？", 0, "", ""},
		{"你记得我喜欢什么吗", 0, "", ""},
		{"我叫什么名字", 0, "", ""},
		{"我在听歌", 0, "", ""},
		{"请记住我叫小明", 1, "name", "小明"},
		{"记住我最喜欢周杰伦！", 1, "favorite:周杰伦", "周杰伦"},
		{"帮我记一下我家在上海", 1, "city", "上海"},
		{"记住周二要给孩子交学费", 1, "note:周二要给孩子交学费", "周二要给孩子交学费"},
		{"第组贡我喜欢吃面条。", 1, "favorite:吃面条", "吃面条"},
		{"我喜欢吃面条", 1, "favorite:吃面条", "吃面条"},
		{"我爱吃辣火锅", 1, "favorite:吃辣火锅", "吃辣火锅"},
		{"我不喜欢香菜", 1, "dislike:香菜", "香菜"},
		{"我讨厌下雨", 1, "dislike:下雨", "下雨"},
		{"我住在重庆", 1, "city", "重庆"},
		{"我叫范山", 1, "name", "范山"},
	}
	for _, tc := range tests {
		got := ExtractFactsFromText("dad", tc.text)
		if len(got) != tc.wantCount {
			t.Fatalf("text=%q got %d facts (%+v), want %d", tc.text, len(got), got, tc.wantCount)
		}
		if tc.wantCount > 0 && (got[0].Key != tc.wantKey || got[0].Value != tc.wantVal || got[0].SpeakerID != "dad") {
			t.Fatalf("text=%q got %+v, want key=%q val=%q", tc.text, got[0], tc.wantKey, tc.wantVal)
		}
	}

	// Multiple favorite preferences coexist and format with Chinese labels.
	ctx := context.Background()
	store, err := Open(filepath.Join(t.TempDir(), "multi.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	for _, txt := range []string{"记住我最喜欢周杰伦", "我喜欢吃面条"} {
		for _, f := range ExtractFactsFromText("dad", txt) {
			if _, err := store.UpsertFact(ctx, f); err != nil {
				t.Fatalf("UpsertFact(%+v): %v", f, err)
			}
		}
	}
	facts, err := store.ListFacts(ctx, "dad", 10, 0)
	if err != nil || len(facts) != 2 {
		t.Fatalf("expected 2 coexisting favorite facts, got %d (%+v) err=%v", len(facts), facts, err)
	}
	prompt := FormatFactsPrompt("dad", facts)
	if !strings.Contains(prompt, "- 喜欢: 周杰伦") || !strings.Contains(prompt, "- 喜欢: 吃面条") {
		t.Fatalf("unexpected formatted multi-preference prompt: %q", prompt)
	}
}

func TestStoreAppendTurnSingleTx(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "turn.db")
	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	if err := store.AppendTurn(ctx, "mom", "speaker:mom", "openai", "你好", "你好呀"); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	hist, err := store.RecentMessages(ctx, "mom", 10)
	if err != nil {
		t.Fatalf("RecentMessages: %v", err)
	}
	if len(hist) != 2 || hist[0].Role != "user" || hist[0].Content != "你好" || hist[1].Role != "assistant" || hist[1].Content != "你好呀" {
		t.Fatalf("unexpected history from AppendTurn: %+v", hist)
	}
	if hist[1].CreatedAt.Before(hist[0].CreatedAt) {
		t.Fatalf("expected assistant timestamp >= user timestamp: %+v", hist)
	}
}

func TestStoreSearchAndReminders(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	_ = s.AppendTurn(ctx, "mom", "speaker:mom", "agent", "我平时喝美式不加糖", "记住了")
	_ = s.AppendTurn(ctx, "mom", "speaker:mom", "agent", "check coffee beans", "sure")
	_ = s.AppendTurn(ctx, "dad", "speaker:dad", "agent", "我喜欢拿铁咖啡", "好的")

	zhHits, err := s.SearchMessages(ctx, "mom", "美式", 5)
	if err != nil || len(zhHits) != 1 || !strings.Contains(zhHits[0].Content, "美式") {
		t.Fatalf("unexpected zh search hits: %+v err=%v", zhHits, err)
	}
	asciiHits, err := s.SearchMessages(ctx, "mom", "coffee", 5)
	if err != nil || len(asciiHits) != 1 {
		t.Fatalf("unexpected ascii search hits: %+v err=%v", asciiHits, err)
	}

	_, _ = s.UpsertFact(ctx, Fact{SpeakerID: "mom", Key: "drink", Value: "美式不加糖", Source: "agent"})
	fHits, err := s.SearchFacts(ctx, "mom", "美式", 5)
	if err != nil || len(fHits) != 1 || fHits[0].Value != "美式不加糖" {
		t.Fatalf("unexpected fact search hits: %+v err=%v", fHits, err)
	}

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	r1, err := s.CreateReminder(ctx, Reminder{SpeakerID: "mom", Content: "关火", FireAt: now.Add(10 * time.Second)})
	if err != nil {
		t.Fatalf("CreateReminder r1: %v", err)
	}
	r2, err := s.CreateReminder(ctx, Reminder{SpeakerID: "mom", Content: "喝水", FireAt: now.Add(20 * time.Second), RepeatRule: "daily"})
	if err != nil {
		t.Fatalf("CreateReminder r2: %v", err)
	}

	due, err := s.ListDueReminders(ctx, now.Add(15*time.Second), 10)
	if err != nil || len(due) != 1 || due[0].ID != r1.ID {
		t.Fatalf("expected only r1 due, got %+v err=%v", due, err)
	}
	if err := s.MarkReminderFired(ctx, r1, now.Add(15*time.Second)); err != nil {
		t.Fatalf("MarkReminderFired r1: %v", err)
	}
	if err := s.MarkReminderFired(ctx, r2, now.Add(25*time.Second)); err != nil {
		t.Fatalf("MarkReminderFired r2: %v", err)
	}
	pending, err := s.ListReminders(ctx, "mom", 10)
	if err != nil || len(pending) != 1 || pending[0].ID != r2.ID || !pending[0].FireAt.After(now.Add(20*time.Hour)) {
		t.Fatalf("expected r2 rescheduled to next day, got %+v err=%v", pending, err)
	}
	n, err := s.CancelReminder(ctx, "mom", r2.ID, "")
	if err != nil || n != 1 {
		t.Fatalf("CancelReminder: n=%d err=%v", n, err)
	}
	pending, _ = s.ListReminders(ctx, "mom", 10)
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending reminders after cancel, got %+v", pending)
	}
}
