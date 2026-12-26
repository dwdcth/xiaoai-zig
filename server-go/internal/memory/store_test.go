package memory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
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
		{"请记住我叫小明", 1, "name", "小明"},
		{"记住我最喜欢周杰伦！", 1, "favorite", "周杰伦"},
		{"帮我记一下我家在上海", 1, "city", "上海"},
		{"记住周二要给孩子交学费", 1, "note:周二要给孩子交学费", "周二要给孩子交学费"},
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
}
