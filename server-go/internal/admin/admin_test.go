package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yinxiang/server-go/internal/einoagent"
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

func TestAdminASRTuningHotReloadPersistenceAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initialYAML := "server:\n  host: 127.0.0.1\n  port: 4399\ngreeting: keep-me\nasr:\n  enabled: true\n  silence_ms: 680\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := gateway.NewConfigManager(cfgPath, cfg)
	adm := NewServer(Dependencies{ConfigManager: cfgMgr})
	ts := httptest.NewServer(adm)
	defer ts.Close()

	// 1. UI HTML includes the new VAD / anti-cut controls.
	pageResp, err := http.Get(ts.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	var htmlBuf bytes.Buffer
	_, _ = htmlBuf.ReadFrom(pageResp.Body)
	_ = pageResp.Body.Close()
	for _, needle := range []string{"asrSilenceMs", "asrFastCutMs", "asrHoldRatio", "asrIncompleteHoldMs", "asrIncompletePhrases", "saveAsrTuningBtn"} {
		if !strings.Contains(htmlBuf.String(), needle) {
			t.Fatalf("expected admin HTML to contain %q", needle)
		}
	}

	// 2. GET /admin/api/config exposes resolved asr_tuning and incomplete_phrases defaults.
	getResp, err := http.Get(ts.URL + "/admin/api/config")
	if err != nil {
		t.Fatal(err)
	}
	var getData struct {
		ASRTuning         asrTuningJSON `json:"asr_tuning"`
		IncompletePhrases []string      `json:"incomplete_phrases"`
	}
	_ = json.NewDecoder(getResp.Body).Decode(&getData)
	_ = getResp.Body.Close()
	if getData.ASRTuning.SilenceMs != 680 || getData.ASRTuning.FastCutSilenceMs != gateway.DefaultFastCutSilenceMs ||
		getData.ASRTuning.IncompleteHoldMs != gateway.DefaultIncompleteHoldMs || len(getData.IncompletePhrases) == 0 {
		t.Fatalf("unexpected initial asr_tuning/incomplete_phrases: %+v / len=%d", getData.ASRTuning, len(getData.IncompletePhrases))
	}

	// 3. Invalid out-of-range tuning rejected with 400 and does not mutate config.
	badPatch, _ := json.Marshal(map[string]any{
		"asr_tuning": map[string]any{"silence_ms": 50},
	})
	badReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", bytes.NewReader(badPatch))
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest || cfgMgr.Config().ASR.SilenceMs != 680 {
		t.Fatalf("expected 400 and unchanged silence_ms=680, got code=%d silence=%d", badResp.StatusCode, cfgMgr.Config().ASR.SilenceMs)
	}

	// 4. Valid tuning patch (including explicit 0 to disable fast-cut) persists to YAML & survives reload.
	patchBody, _ := json.Marshal(map[string]any{
		"asr_tuning": map[string]any{
			"silence_ms":                     1050,
			"fast_cut_silence_ms":            0,
			"incomplete_hold_ms":             1800,
			"rms_threshold":                  0.014,
			"hold_rms_ratio":                 0.45,
			"min_speech_ms":                  220,
			"max_utterance_ms":               9000,
			"pre_roll_ms":                    300,
			"wake_window_sec":                10,
			"kws_suppress_ms":                100,
			"barge_in_enabled":               true,
			"barge_in_rms_threshold":         0.07,
			"barge_in_min_speech_ms":         300,
			"follow_up_max_utterance_drop_ms": 7500,
			"max_clarify_extends":            2,
		},
		"incomplete_phrases": []string{"播放这个", "帮我放", "再来点"},
	})
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", bytes.NewReader(patchBody))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid asr_tuning patch, got %d", putResp.StatusCode)
	}

	// Reload from disk to verify explicit 0 and unrelated keys survived intact.
	reloaded, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig after patch: %v", err)
	}
	if reloaded.Greeting != "keep-me" {
		t.Fatalf("patch clobbered unrelated greeting: %q", reloaded.Greeting)
	}
	if reloaded.ASR.SilenceMs != 1050 || reloaded.ASR.EffectiveFastCutSilenceMs() != 0 ||
		reloaded.ASR.EffectiveHoldRMSRatio() != 0.45 ||
		reloaded.ASR.EffectiveIncompleteHoldMs() != 1800 || reloaded.ASR.EffectiveMaxClarifyExtends() != 2 ||
		!reloaded.ASR.BargeInEnabled || strings.Join(reloaded.ASR.IncompletePhrases, ",") != "播放这个,帮我放,再来点" {
		t.Fatalf("unexpected reloaded ASR config: %+v", reloaded.ASR)
	}
}

func TestAdminWave22AgentReflexSoulProfilesAndExtSkills(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  host: 127.0.0.1\n  port: 4399\nagent:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := gateway.NewConfigManager(cfgPath, cfg)
	soulStore, err := einoagent.NewSoulStore(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	skillsDir := filepath.Join(dir, "skills")
	reloadedCount := 0
	adm := NewServer(Dependencies{
		ConfigManager:    cfgMgr,
		Soul:             soulStore,
		SkillsDir:        skillsDir,
		DeviceIPFunc:     func() string { return "192.168.5.13" },
		ReloadSkillsFunc: func() { reloadedCount++ },
	})
	ts := httptest.NewServer(adm)
	defer ts.Close()

	// 1. /admin/api/status exposes speaker device_ip for :8080 shortcut link.
	stResp, err := http.Get(ts.URL + "/admin/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var stBody map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&stBody)
	_ = stResp.Body.Close()
	if stBody["device_ip"] != "192.168.5.13" {
		t.Fatalf("expected device_ip=192.168.5.13, got %v", stBody["device_ip"])
	}

	// 2. Agent tuning + reflex commands + new ASR tuning fields patch & persist cleanly.
	patchJSON, _ := json.Marshal(map[string]any{
		"asr_tuning": map[string]any{
			"kws_playback_drain_ms": 320,
			"adaptive_noise_mult":   1.6,
			"adaptive_noise_cap":    0.05,
		},
		"agent_tuning": map[string]any{
			"voice_max_tokens":            280,
			"failover_cooldown_sec":       15,
			"max_full_tools":              12,
			"compact_max_messages":        10,
			"compact_max_chars":           2400,
			"slow_wait_cue_ms":            0,
			"music_resume_window_sec":     60,
			"cot_leak_fallback":           "自定义思考兜底",
			"ungrounded_promise_fallback": "自定义点歌兜底",
			"enable_music_tool":           true,
			"enable_weather_tool":         false,
			"enable_reminder_tool":        true,
			"enable_memory_tool":          true,
			"enable_web_tool":             false,
		},
		"reflex_commands": map[string][]string{
			"pause": {"暂停", "停一下呀"},
		},
	})
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", bytes.NewReader(patchJSON))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on Wave 22 patch, got %d", resp.StatusCode)
	}
	reloaded, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ASR.EffectiveKwsPlaybackDrainMs() != 320 || reloaded.ASR.EffectiveAdaptiveNoiseMult() != 1.6 || reloaded.ASR.EffectiveAdaptiveNoiseCap() != 0.05 {
		t.Fatalf("unexpected reloaded ASR Wave 22 fields: %+v", reloaded.ASR)
	}
	if reloaded.Agent.EffectiveVoiceMaxTokens() != 280 || reloaded.Agent.EffectiveFailoverCooldownSec() != 15 ||
		reloaded.Agent.EffectiveSlowWaitCueMs() != 0 || reloaded.Agent.EffectiveMusicResumeWindowSec() != 60 ||
		reloaded.Agent.ShouldEnableWeatherTool() || reloaded.Weather.Enabled || reloaded.Agent.EnableWebTool {
		t.Fatalf("unexpected reloaded Agent Wave 22 fields: %+v weather=%v", reloaded.Agent, reloaded.Weather.Enabled)
	}
	if act, ok := reloaded.Agent.LookupReflexAction("停一下呀"); !ok || act != "pause" {
		t.Fatalf("expected custom reflex 停一下呀 -> pause, got %q %v", act, ok)
	}

	// 3. Soul GET/PUT + Profile CRUD + traversal rejection.
	soulPut, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/soul", bytes.NewBufferString(`{"content":"# 新小智\n\n温柔简洁。"}`))
	soulResp, err := http.DefaultClient.Do(soulPut)
	if err != nil {
		t.Fatal(err)
	}
	_ = soulResp.Body.Close()
	if soulResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT soul status=%d", soulResp.StatusCode)
	}
	sGet, _ := http.Get(ts.URL + "/admin/api/soul")
	var sData map[string]string
	_ = json.NewDecoder(sGet.Body).Decode(&sData)
	_ = sGet.Body.Close()
	if !strings.Contains(sData["content"], "新小智") || !strings.Contains(sData["tail_anchor"], "语音播报规则") {
		t.Fatalf("unexpected soul GET: %+v", sData)
	}

	profBad, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/profiles/..%2fevil", bytes.NewBufferString(`{"content":"x"}`))
	profBadResp, _ := http.DefaultClient.Do(profBad)
	_ = profBadResp.Body.Close()
	if profBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for profile path traversal, got %d", profBadResp.StatusCode)
	}

	profPut, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/profiles/mom", bytes.NewBufferString(`{"content":"# 妈妈\n\n- 喜欢周杰伦"}`))
	profPutResp, _ := http.DefaultClient.Do(profPut)
	_ = profPutResp.Body.Close()
	if profPutResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT profile mom status=%d", profPutResp.StatusCode)
	}
	profList, _ := http.Get(ts.URL + "/admin/api/profiles")
	var pData struct {
		Profiles []einoagent.UserProfileRecord `json:"profiles"`
	}
	_ = json.NewDecoder(profList.Body).Decode(&pData)
	_ = profList.Body.Close()
	if len(pData.Profiles) != 1 || pData.Profiles[0].SpeakerID != "mom" {
		t.Fatalf("unexpected profiles: %+v", pData.Profiles)
	}
	profDel, _ := http.NewRequest(http.MethodDelete, ts.URL+"/admin/api/profiles/mom", nil)
	profDelResp, _ := http.DefaultClient.Do(profDel)
	_ = profDelResp.Body.Close()
	if profDelResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE profile mom status=%d", profDelResp.StatusCode)
	}

	// 4. External skills path-traversal guards, save + hot-reload, list (incl. disabled), and test endpoint.
	for _, badURL := range []string{
		"/admin/api/ext-skills/..%2fpwn",
		"/admin/api/ext-skills/BadUpper",
		"/admin/api/ext-skills/a%2fb",
	} {
		r, _ := http.NewRequest(http.MethodPut, ts.URL+badURL, bytes.NewBufferString(`{"spec_json":"{}"}`))
		br, _ := http.DefaultClient.Do(r)
		_ = br.Body.Close()
		if br.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", badURL, br.StatusCode)
		}
	}
	badScriptBody, _ := json.Marshal(einoagent.ExternalSkillSaveRequest{
		SpecJSON:      `{"name":"echo_test","description":"echo","enabled":false,"command":["./run.sh"]}`,
		SkillMD:       "测试说明",
		ScriptName:    "../escape.sh",
		ScriptContent: "#!/bin/sh\necho bad\n",
	})
	bsReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/ext-skills/echo_test", bytes.NewReader(badScriptBody))
	bsResp, _ := http.DefaultClient.Do(bsReq)
	_ = bsResp.Body.Close()
	if bsResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for script filename traversal, got %d", bsResp.StatusCode)
	}

	goodBody, _ := json.Marshal(einoagent.ExternalSkillSaveRequest{
		SpecJSON:      `{"name":"echo_test","description":"echo","enabled":false,"command":["sh","run.sh"]}`,
		SkillMD:       "测试说明",
		ScriptName:    "run.sh",
		ScriptContent: "#!/bin/sh\nprintf '{\"ok\":true,\"result\":\"pong-test\"}\\n'\n",
	})
	gReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/ext-skills/echo_test", bytes.NewReader(goodBody))
	gResp, _ := http.DefaultClient.Do(gReq)
	_ = gResp.Body.Close()
	if gResp.StatusCode != http.StatusOK || reloadedCount != 1 {
		t.Fatalf("expected 200 and ReloadSkillsFunc=1, got status=%d reload=%d", gResp.StatusCode, reloadedCount)
	}

	listResp, _ := http.Get(ts.URL + "/admin/api/ext-skills")
	var listData struct {
		Skills []einoagent.ExternalSkillRecord `json:"skills"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listData)
	_ = listResp.Body.Close()
	if len(listData.Skills) != 1 || listData.Skills[0].Enabled || listData.Skills[0].ScriptName != "run.sh" {
		t.Fatalf("expected disabled skill listed with script_name=run.sh, got %+v", listData.Skills)
	}

	tReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/api/ext-skills/echo_test/test", bytes.NewBufferString(`{"args":{"ping":1}}`))
	tResp, err := http.DefaultClient.Do(tReq)
	if err != nil {
		t.Fatal(err)
	}
	var tData map[string]any
	_ = json.NewDecoder(tResp.Body).Decode(&tData)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK || tData["ok"] != true || tData["output"] != "pong-test" {
		t.Fatalf("expected ok=true output=pong-test, got status=%d body=%+v", tResp.StatusCode, tData)
	}
}

func TestAdminCheckSameOriginBlocksPortMismatchAndDNSRebinding(t *testing.T) {
	cases := []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{"empty origin allowed", "192.168.5.48:18094", "", true},
		{"exact IP and port", "192.168.5.48:18094", "http://192.168.5.48:18094", true},
		{"localhost and port", "localhost:18094", "http://localhost:18094", true},
		{"mdns local host", "fold6.local:18094", "http://fold6.local:18094", true},
		{"same IP wrong port", "192.168.5.48:18094", "http://192.168.5.48:9999", false},
		{"dns rebinding domain", "evil.example:18094", "http://evil.example:18094", false},
		{"cross origin domain", "192.168.5.48:18094", "http://evil.example", false},
		{"non-http scheme", "127.0.0.1:18094", "file://127.0.0.1:18094", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPut, "http://"+tc.host+"/admin/api/config", nil)
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if got := checkSameOrigin(req); got != tc.want {
			t.Fatalf("%s: checkSameOrigin(host=%q, origin=%q)=%v, want %v", tc.name, tc.host, tc.origin, got, tc.want)
		}
	}
}

func TestAdminWeatherConfigEditValidationAndHotReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initialYAML := "server:\n  host: 127.0.0.1\n  port: 4399\nadmin:\n  enabled: true\nweather:\n  enabled: true\n  default_city: 北京\n  timeout_sec: 8\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgMgr := gateway.NewConfigManager(cfgPath, cfg)
	adm := NewServer(Dependencies{ConfigManager: cfgMgr})
	ts := httptest.NewServer(adm)
	defer ts.Close()

	// UI HTML exposes editable city input and save button.
	htmlResp, err := http.Get(ts.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	htmlBytes, _ := io.ReadAll(htmlResp.Body)
	_ = htmlResp.Body.Close()
	if htmlResp.StatusCode != http.StatusOK || !strings.Contains(string(htmlBytes), `id="wDefaultCity"`) || !strings.Contains(string(htmlBytes), `id="saveWeatherBtn"`) {
		t.Fatalf("expected editable weather fields in /admin/ HTML, status=%d", htmlResp.StatusCode)
	}

	// GET /admin/api/config includes weather object.
	getResp, err := http.Get(ts.URL + "/admin/api/config")
	if err != nil {
		t.Fatal(err)
	}
	var getBody map[string]any
	_ = json.NewDecoder(getResp.Body).Decode(&getBody)
	_ = getResp.Body.Close()
	wGet, ok := getBody["weather"].(map[string]any)
	if getResp.StatusCode != http.StatusOK || !ok || wGet["default_city"] != "北京" || wGet["enabled"] != true || wGet["timeout_sec"] != float64(8) {
		t.Fatalf("unexpected GET weather config: status=%d body=%+v", getResp.StatusCode, getBody["weather"])
	}

	// Reject invalid patches with 400.
	badPayloads := []string{
		`{"weather":{"default_city":"   "}}`,
		`{"weather":{"timeout_sec":0}}`,
		`{"weather":{"timeout_sec":99}}`,
	}
	for _, payload := range badPayloads {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", strings.NewReader(payload))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", payload, resp.StatusCode)
		}
	}

	// Valid patch updates YAML, hot-reloads ConfigManager, and reflects in status.
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/admin/api/config", strings.NewReader(`{"weather":{"enabled":true,"default_city":"杭州","timeout_sec":12}}`))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	var putBody map[string]any
	_ = json.NewDecoder(putResp.Body).Decode(&putBody)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on weather PUT, got %d body=%+v", putResp.StatusCode, putBody)
	}
	reloaded, err := gateway.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Weather.Enabled || reloaded.Weather.DefaultCity != "杭州" || reloaded.Weather.TimeoutSec != 12 || !reloaded.Agent.ShouldEnableWeatherTool() {
		t.Fatalf("unexpected reloaded weather/agent config: weather=%+v agent.enable_weather=%v", reloaded.Weather, reloaded.Agent.ShouldEnableWeatherTool())
	}
	if cur := cfgMgr.Config(); cur.Weather.DefaultCity != "杭州" || cur.Weather.TimeoutSec != 12 {
		t.Fatalf("expected ConfigManager hot reload, got %+v", cur.Weather)
	}
	stResp, err := http.Get(ts.URL + "/admin/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var stBody map[string]any
	_ = json.NewDecoder(stResp.Body).Decode(&stBody)
	_ = stResp.Body.Close()
	wSt, ok := stBody["weather"].(map[string]any)
	if stResp.StatusCode != http.StatusOK || !ok || wSt["default_city"] != "杭州" || wSt["timeout_sec"] != float64(12) {
		t.Fatalf("unexpected status weather: status=%d weather=%+v", stResp.StatusCode, stBody["weather"])
	}
}
