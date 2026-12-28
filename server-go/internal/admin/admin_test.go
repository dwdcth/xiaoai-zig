package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/music"
)

func TestAdminConfigHotReloadRollbackAndMemoryAPI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initialYAML := "server:\n  host: 127.0.0.1\n  port: 4399\ngreeting: initial\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := gateway.NewConfigManager(cfgPath, cfg)

	failHook := false
	reloadCalls := 0
	cfgMgr.OnReload(func(_, next *gateway.Config) error {
		reloadCalls++
		if failHook {
			return errors.New("reload rejected")
		}
		return nil
	})

	store, err := memory.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	_, _ = store.AppendMessage(context.Background(), memory.Message{SpeakerID: "mom", Role: "user", Content: "你好"})
	_ = store.SetConversationID(context.Background(), "speaker:mom", "mom", "zc-123")

	adm := NewServer(Dependencies{
		ConfigManager: cfgMgr,
		Memory:        store,
		ConnectedFunc: func() bool { return true },
		ProviderFunc:  func() ProviderInfo { return ProviderInfo{Name: "deepseek", Model: "deepseek-chat"} },
		SkillsFunc:    func() []string { return []string{"chat", "music", "weather"} },
		MusicFunc:     func() music.Status { return music.Status{Enabled: true, IndexedCount: 5} },
	})

	ts := httptest.NewServer(adm)
	defer ts.Close()

	// 1. HTML UI page
	pageResp, err := http.Get(ts.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	_ = pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/ status = %d", pageResp.StatusCode)
	}

	// 2. Status endpoint
	stResp, err := http.Get(ts.URL + "/admin/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&status)
	_ = stResp.Body.Close()
	if status["connected"] != true {
		t.Fatalf("unexpected status: %+v", status)
	}
	weatherMap, ok := status["weather"].(map[string]any)
	if !ok || weatherMap["enabled"] != true || weatherMap["default_city"] != "北京" {
		t.Fatalf("unexpected weather json keys: %+v", status["weather"])
	}

	// 3. Config rollback when hook fails
	failHook = true
	badBody, _ := json.Marshal(map[string]string{"content": "server:\n  port: 4399\ngreeting: bad\n"})
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", bytes.NewReader(badBody))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || cfgMgr.Config().Greeting != "initial" {
		t.Fatalf("expected rollback on failed hook: code=%d greeting=%q", resp.StatusCode, cfgMgr.Config().Greeting)
	}

	// 4. Config hot-reload success persists atomically to disk
	failHook = false
	okYAML := "server:\n  host: 127.0.0.1\n  port: 4399\ngreeting: updated\n"
	okBody, _ := json.Marshal(map[string]string{"content": okYAML})
	req2, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", bytes.NewReader(okBody))
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || cfgMgr.Config().Greeting != "updated" {
		t.Fatalf("expected hot-reload success: code=%d greeting=%q", resp2.StatusCode, cfgMgr.Config().Greeting)
	}
	disk, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(disk), "updated") {
		t.Fatalf("config not written to disk: %s", disk)
	}
	// Verify WatchFile does not fire a second redundant reload right after handleSaveConfig.
	callsAfterSave := reloadCalls
	watchCtx, watchCancel := context.WithCancel(context.Background())
	go cfgMgr.WatchFile(watchCtx, 20*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	watchCancel()
	if reloadCalls != callsAfterSave {
		t.Fatalf("expected no redundant reload after PUT /admin/api/config, before=%d after=%d", callsAfterSave, reloadCalls)
	}

	// 5. Memories CRUD
	memBody, _ := json.Marshal(map[string]string{
		"speaker_id": "mom",
		"fact_key":   "city",
		"fact_value": "上海",
	})
	mResp, err := http.Post(ts.URL+"/admin/api/memories", "application/json", bytes.NewReader(memBody))
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		Memory memory.Fact `json:"memory"`
	}
	_ = json.NewDecoder(mResp.Body).Decode(&created)
	_ = mResp.Body.Close()
	if created.Memory.ID == 0 || created.Memory.Value != "上海" {
		t.Fatalf("unexpected created memory: %+v", created)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/admin/api/memories/%d", ts.URL, created.Memory.ID), nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE memory status = %d", delResp.StatusCode)
	}

	// 6. Sessions list & delete (escaped colon in speaker:mom)
	sResp, err := http.Get(ts.URL + "/admin/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	var sessPayload struct {
		Sessions []memory.SessionRecord `json:"sessions"`
	}
	_ = json.NewDecoder(sResp.Body).Decode(&sessPayload)
	_ = sResp.Body.Close()
	if len(sessPayload.Sessions) != 1 || sessPayload.Sessions[0].ConversationID != "zc-123" {
		t.Fatalf("unexpected sessions: %+v", sessPayload.Sessions)
	}

	delSess, _ := http.NewRequest(http.MethodDelete, ts.URL+"/admin/api/sessions/speaker%3Amom", nil)
	dsResp, err := http.DefaultClient.Do(delSess)
	if err != nil {
		t.Fatal(err)
	}
	_ = dsResp.Body.Close()
	if dsResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE session status = %d", dsResp.StatusCode)
	}

	// 7. Messages filter & clear
	msgResp, err := http.Get(ts.URL + "/admin/api/messages?speaker_id=mom")
	if err != nil {
		t.Fatal(err)
	}
	var msgPayload struct {
		Total int `json:"total"`
	}
	_ = json.NewDecoder(msgResp.Body).Decode(&msgPayload)
	_ = msgResp.Body.Close()
	if msgPayload.Total != 1 {
		t.Fatalf("expected 1 message, got %d", msgPayload.Total)
	}

	clrReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/admin/api/messages?speaker_id=mom", nil)
	clrResp, err := http.DefaultClient.Do(clrReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = clrResp.Body.Close()
	if clrResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE messages status = %d", clrResp.StatusCode)
	}

	// 8. GET/PUT wake-word tolerance lists hot-reload atomically and preserve other config keys.
	getCfgResp, err := http.Get(ts.URL + "/admin/api/config")
	if err != nil {
		t.Fatal(err)
	}
	var getCfgPayload struct {
		WakePromptEchoes   []string `json:"wake_prompt_echoes"`
		WakePrefixTokens   []string `json:"wake_prefix_tokens"`
		NearWakePrefixes   []string `json:"near_wake_prefixes"`
		PromptVerbPrefixes []string `json:"prompt_verb_prefixes"`
	}
	_ = json.NewDecoder(getCfgResp.Body).Decode(&getCfgPayload)
	_ = getCfgResp.Body.Close()
	if len(getCfgPayload.WakePromptEchoes) == 0 || len(getCfgPayload.WakePrefixTokens) == 0 ||
		len(getCfgPayload.NearWakePrefixes) == 0 || len(getCfgPayload.PromptVerbPrefixes) == 0 {
		t.Fatalf("expected default wake-word lists in GET /admin/api/config, got %+v", getCfgPayload)
	}

	wakePatch, _ := json.Marshal(map[string]any{
		"near_wake_prefixes": []string{"小智", "小车", "小乔"},
		"wake_prompt_echoes": []string{"我在", "小乔"},
	})
	wkReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", bytes.NewReader(wakePatch))
	wkResp, err := http.DefaultClient.Do(wkReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = wkResp.Body.Close()
	if wkResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT wake words status = %d", wkResp.StatusCode)
	}
	if cfgMgr.Config().Greeting != "updated" {
		t.Fatalf("wake-word patch clobbered unrelated greeting: %q", cfgMgr.Config().Greeting)
	}
	if got := strings.Join(cfgMgr.Config().ASR.NearWakePrefixes, ","); got != "小智,小车,小乔" {
		t.Fatalf("expected updated near_wake_prefixes, got %q", got)
	}
	diskAfter, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(diskAfter), "小乔") || !strings.Contains(string(diskAfter), "updated") {
		t.Fatalf("wake-word patch did not persist cleanly to disk:\n%s", diskAfter)
	}
}

func TestAdminProtectedByGatewayAuth(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfg.Auth.Users = []gateway.AuthUser{{Username: "admin", Password: "secret"}}
	cfgMgr := gateway.NewConfigManager("", cfg)
	srv := gateway.NewServer(cfgMgr, gateway.ServerCallbacks{})
	adm := NewServer(Dependencies{ConfigManager: cfgMgr})
	srv.Mount("/admin", adm, true)
	srv.Mount("/admin/", adm, true)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	unauth, err := http.Get(ts.URL + "/admin/api/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", unauth.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/api/status", nil)
	req.SetBasicAuth("admin", "secret")
	authResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid auth, got %d", authResp.StatusCode)
	}
}

func TestAdminSameOriginCSRFGuard(t *testing.T) {
	cfg := gateway.DefaultConfig()
	cfgMgr := gateway.NewConfigManager("", cfg)
	store, err := memory.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	adm := NewServer(Dependencies{ConfigManager: cfgMgr, Memory: store})
	ts := httptest.NewServer(adm)
	defer ts.Close()

	body := bytes.NewBufferString(`{"content":"server:\n  port: 4399\ngreeting: csrf-test\n"}`)
	badReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", body)
	badReq.Header.Set("Origin", "http://evil.example")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin PUT, got %d", badResp.StatusCode)
	}

	// Same-origin Origin header succeeds.
	sameBody := bytes.NewBufferString(`{"content":"server:\n  port: 4399\ngreeting: same-origin\n"}`)
	sameReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", sameBody)
	sameReq.Header.Set("Origin", ts.URL)
	sameResp, err := http.DefaultClient.Do(sameReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = sameResp.Body.Close()
	if sameResp.StatusCode != http.StatusOK || cfgMgr.Config().Greeting != "same-origin" {
		t.Fatalf("expected 200 for same-origin PUT, got %d greeting=%q", sameResp.StatusCode, cfgMgr.Config().Greeting)
	}

	// Missing Origin header (curl/CLI) succeeds.
	cliBody := bytes.NewBufferString(`{"content":"server:\n  port: 4399\ngreeting: cli-ok\n"}`)
	cliReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", cliBody)
	cliResp, err := http.DefaultClient.Do(cliReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = cliResp.Body.Close()
	if cliResp.StatusCode != http.StatusOK || cfgMgr.Config().Greeting != "cli-ok" {
		t.Fatalf("expected 200 for Origin-less PUT, got %d greeting=%q", cliResp.StatusCode, cfgMgr.Config().Greeting)
	}
}
