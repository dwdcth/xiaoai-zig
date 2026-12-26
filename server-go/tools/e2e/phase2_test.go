package main

import (
	"context"
	"testing"
	"time"
)

func TestPhase2HarnessSelftest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	results := runPhase2(ctx, phase2Config{
		SwitchKeywords: "小智模式,对话模式",
		SelfTest:       true,
		ConnectWait:    5 * time.Second,
	})
	if len(results) != 4 {
		t.Fatalf("expected 4 phase2 results, got %d: %+v", len(results), results)
	}
	for _, r := range results {
		t.Logf("[%s] %s — %s", r.Status, r.Name, r.Detail)
		if r.Status != "PASS" {
			t.Fatalf("phase2 selftest step failed: %+v", r)
		}
	}
}
