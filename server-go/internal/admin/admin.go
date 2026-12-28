package admin

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/music"
)

const maxAdminRequestBytes = 2 << 20

// ProviderInfo reports the currently active LLM/agent provider metadata.
type ProviderInfo struct {
	Name     string `json:"name"`
	Model    string `json:"model"`
	Endpoint string `json:"endpoint,omitempty"`
}

// Dependencies supplies runtime collaborators to the Admin HTTP server.
type Dependencies struct {
	ConfigManager *gateway.ConfigManager
	Memory        *memory.Store
	Session       *device.Session
	ConnectedFunc func() bool
	ProviderFunc  func() ProviderInfo
	SkillsFunc    func() []string
	MusicFunc     func() music.Status
}

// Server serves the embedded Admin Web UI and REST API under /admin/.
type Server struct {
	deps   Dependencies
	saveMu sync.Mutex
	mux    *http.ServeMux
}

// NewServer constructs an admin Server with all routes registered.
func NewServer(deps Dependencies) *Server {
	s := &Server{
		deps: deps,
		mux:  http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// checkSameOrigin allows requests without an Origin header (curl/scripts),
// and otherwise requires Origin's hostname to match r.Host's hostname (case-insensitive).
func checkSameOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	reqHost := r.Host
	if h, _, splitErr := net.SplitHostPort(reqHost); splitErr == nil {
		reqHost = h
	}
	return strings.EqualFold(u.Hostname(), reqHost)
}

// ServeHTTP dispatches requests to the internal admin ServeMux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		if !checkSameOrigin(r) {
			writeError(w, http.StatusForbidden, "跨站请求被拒绝")
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/admin", s.handlePage)
	s.mux.HandleFunc("/admin/", s.handlePage)
	s.mux.HandleFunc("/admin/api/status", s.handleStatus)
	s.mux.HandleFunc("/admin/api/config", s.handleConfig)
	s.mux.HandleFunc("/admin/api/tts", s.handleTTS)
	s.mux.HandleFunc("/admin/api/speakers", s.handleSpeakers)
	s.mux.HandleFunc("/admin/api/memories", s.handleMemories)
	s.mux.HandleFunc("/admin/api/memories/", s.handleMemoryByID)
	s.mux.HandleFunc("/admin/api/sessions", s.handleSessions)
	s.mux.HandleFunc("/admin/api/sessions/", s.handleSessionByKey)
	s.mux.HandleFunc("/admin/api/messages", s.handleMessages)
	s.mux.HandleFunc("/admin/api/skills", s.handleSkills)
	s.mux.HandleFunc("/admin/api/music/status", s.handleMusicStatus)
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin" && r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(adminHTML))
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}

	connected := false
	if s.deps.ConnectedFunc != nil {
		connected = s.deps.ConnectedFunc()
	}
	deviceStatus := "idle"
	if s.deps.Session != nil {
		deviceStatus = s.deps.Session.Status()
	}
	var providerInfo ProviderInfo
	if s.deps.ProviderFunc != nil {
		providerInfo = s.deps.ProviderFunc()
	}
	var skills []string
	if s.deps.SkillsFunc != nil {
		skills = s.deps.SkillsFunc()
	}
	musicStatus := music.Status{Enabled: false}
	if s.deps.MusicFunc != nil {
		musicStatus = s.deps.MusicFunc()
	}

	memPayload := map[string]any{"enabled": s.deps.Memory != nil}
	if s.deps.Memory != nil {
		memPayload["path"] = s.deps.Memory.Path()
		if st, err := s.deps.Memory.Stats(r.Context()); err == nil {
			memPayload["speakers"] = st.Speakers
			memPayload["messages"] = st.Messages
			memPayload["facts"] = st.Facts
			memPayload["sessions"] = st.Sessions
		}
	}

	var weatherCfg gateway.WeatherConfig
	if s.deps.ConfigManager != nil && s.deps.ConfigManager.Config() != nil {
		weatherCfg = s.deps.ConfigManager.Config().Weather
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"version":       gateway.ProtocolVersion,
		"connected":     connected,
		"device_status": deviceStatus,
		"quiet_count":   gateway.QuietCount(),
		"provider":      providerInfo,
		"skills":        skills,
		"music":         musicStatus,
		"memory":        memPayload,
		"weather":       weatherCfg,
	})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetConfig(w, r)
	case http.MethodPut:
		s.handleSaveConfig(w, r)
	default:
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
	}
}

type asrTuningJSON struct {
	RMSThreshold               float64 `json:"rms_threshold"`
	HoldRMSRatio               float64 `json:"hold_rms_ratio"`
	SilenceMs                  int     `json:"silence_ms"`
	FastCutSilenceMs           int     `json:"fast_cut_silence_ms"`
	MinSpeechMs                int     `json:"min_speech_ms"`
	MaxUtteranceMs             int     `json:"max_utterance_ms"`
	PreRollMs                  int     `json:"pre_roll_ms"`
	WakeWindowSec              int     `json:"wake_window_sec"`
	KwsSuppressMs              int     `json:"kws_suppress_ms"`
	BargeInEnabled             bool    `json:"barge_in_enabled"`
	BargeInRMSThreshold        float64 `json:"barge_in_rms_threshold"`
	BargeInMinSpeechMs         int     `json:"barge_in_min_speech_ms"`
	IncompleteHoldMs           int     `json:"incomplete_hold_ms"`
	FollowUpMaxUtteranceDropMs int     `json:"follow_up_max_utterance_drop_ms"`
	MaxClarifyExtends          int     `json:"max_clarify_extends"`
}

type asrTuningPatch struct {
	RMSThreshold               *float64 `json:"rms_threshold,omitempty"`
	HoldRMSRatio               *float64 `json:"hold_rms_ratio,omitempty"`
	SilenceMs                  *int     `json:"silence_ms,omitempty"`
	FastCutSilenceMs           *int     `json:"fast_cut_silence_ms,omitempty"`
	MinSpeechMs                *int     `json:"min_speech_ms,omitempty"`
	MaxUtteranceMs             *int     `json:"max_utterance_ms,omitempty"`
	PreRollMs                  *int     `json:"pre_roll_ms,omitempty"`
	WakeWindowSec              *int     `json:"wake_window_sec,omitempty"`
	KwsSuppressMs              *int     `json:"kws_suppress_ms,omitempty"`
	BargeInEnabled             *bool    `json:"barge_in_enabled,omitempty"`
	BargeInRMSThreshold        *float64 `json:"barge_in_rms_threshold,omitempty"`
	BargeInMinSpeechMs         *int     `json:"barge_in_min_speech_ms,omitempty"`
	IncompleteHoldMs           *int     `json:"incomplete_hold_ms,omitempty"`
	FollowUpMaxUtteranceDropMs *int     `json:"follow_up_max_utterance_drop_ms,omitempty"`
	MaxClarifyExtends          *int     `json:"max_clarify_extends,omitempty"`
}

func asrTuningFromConfig(cfg *gateway.Config) asrTuningJSON {
	var asr gateway.ASRConfig
	if cfg != nil {
		asr = cfg.ASR
	}
	return asrTuningJSON{
		RMSThreshold:               asr.RMSThreshold,
		HoldRMSRatio:               asr.EffectiveHoldRMSRatio(),
		SilenceMs:                  asr.SilenceMs,
		FastCutSilenceMs:           asr.EffectiveFastCutSilenceMs(),
		MinSpeechMs:                asr.MinSpeechMs,
		MaxUtteranceMs:             asr.MaxUtteranceMs,
		PreRollMs:                  asr.PreRollMs,
		WakeWindowSec:              asr.WakeWindowSec,
		KwsSuppressMs:              asr.KwsSuppressMs,
		BargeInEnabled:             asr.BargeInEnabled,
		BargeInRMSThreshold:        asr.BargeInRMSThreshold,
		BargeInMinSpeechMs:         asr.BargeInMinSpeechMs,
		IncompleteHoldMs:           asr.EffectiveIncompleteHoldMs(),
		FollowUpMaxUtteranceDropMs: asr.EffectiveFollowUpMaxUtteranceDropMs(),
		MaxClarifyExtends:          asr.EffectiveMaxClarifyExtends(),
	}
}

func applyASRTuningPatch(asr *gateway.ASRConfig, p *asrTuningPatch) error {
	if p == nil {
		return nil
	}
	if p.RMSThreshold != nil {
		if *p.RMSThreshold < 0.001 || *p.RMSThreshold > 0.5 {
			return fmt.Errorf("rms_threshold 须在 0.001 ~ 0.5 之间")
		}
		asr.RMSThreshold = *p.RMSThreshold
	}
	if p.HoldRMSRatio != nil {
		if *p.HoldRMSRatio < 0.25 || *p.HoldRMSRatio > 0.95 {
			return fmt.Errorf("hold_rms_ratio 须在 0.25 ~ 0.95 之间")
		}
		v := *p.HoldRMSRatio
		asr.HoldRMSRatio = &v
	}
	if p.SilenceMs != nil {
		if *p.SilenceMs < 200 || *p.SilenceMs > 4000 {
			return fmt.Errorf("silence_ms 须在 200 ~ 4000 ms 之间")
		}
		asr.SilenceMs = *p.SilenceMs
	}
	if p.FastCutSilenceMs != nil {
		if *p.FastCutSilenceMs < 0 || *p.FastCutSilenceMs > 4000 {
			return fmt.Errorf("fast_cut_silence_ms 须在 0 ~ 4000 ms 之间（0 表示禁用）")
		}
		v := *p.FastCutSilenceMs
		asr.FastCutSilenceMs = &v
	}
	if p.MinSpeechMs != nil {
		if *p.MinSpeechMs < 80 || *p.MinSpeechMs > 2000 {
			return fmt.Errorf("min_speech_ms 须在 80 ~ 2000 ms 之间")
		}
		asr.MinSpeechMs = *p.MinSpeechMs
	}
	if p.MaxUtteranceMs != nil {
		if *p.MaxUtteranceMs < 2000 || *p.MaxUtteranceMs > 30000 {
			return fmt.Errorf("max_utterance_ms 须在 2000 ~ 30000 ms 之间")
		}
		asr.MaxUtteranceMs = *p.MaxUtteranceMs
	}
	if p.PreRollMs != nil {
		if *p.PreRollMs < 0 || *p.PreRollMs > 1500 {
			return fmt.Errorf("pre_roll_ms 须在 0 ~ 1500 ms 之间")
		}
		asr.PreRollMs = *p.PreRollMs
	}
	if p.WakeWindowSec != nil {
		if *p.WakeWindowSec < 0 || *p.WakeWindowSec > 60 {
			return fmt.Errorf("wake_window_sec 须在 0 ~ 60 秒之间")
		}
		asr.WakeWindowSec = *p.WakeWindowSec
	}
	if p.KwsSuppressMs != nil {
		if *p.KwsSuppressMs < 0 || *p.KwsSuppressMs > 3000 {
			return fmt.Errorf("kws_suppress_ms 须在 0 ~ 3000 ms 之间")
		}
		asr.KwsSuppressMs = *p.KwsSuppressMs
	}
	if p.BargeInEnabled != nil {
		asr.BargeInEnabled = *p.BargeInEnabled
	}
	if p.BargeInRMSThreshold != nil {
		if *p.BargeInRMSThreshold < 0.005 || *p.BargeInRMSThreshold > 0.5 {
			return fmt.Errorf("barge_in_rms_threshold 须在 0.005 ~ 0.5 之间")
		}
		asr.BargeInRMSThreshold = *p.BargeInRMSThreshold
	}
	if p.BargeInMinSpeechMs != nil {
		if *p.BargeInMinSpeechMs < 80 || *p.BargeInMinSpeechMs > 2000 {
			return fmt.Errorf("barge_in_min_speech_ms 须在 80 ~ 2000 ms 之间")
		}
		asr.BargeInMinSpeechMs = *p.BargeInMinSpeechMs
	}
	if p.IncompleteHoldMs != nil {
		if *p.IncompleteHoldMs < 0 || *p.IncompleteHoldMs > 5000 {
			return fmt.Errorf("incomplete_hold_ms 须在 0 ~ 5000 ms 之间（0 表示禁用）")
		}
		v := *p.IncompleteHoldMs
		asr.IncompleteHoldMs = &v
	}
	if p.FollowUpMaxUtteranceDropMs != nil {
		if *p.FollowUpMaxUtteranceDropMs < 0 || *p.FollowUpMaxUtteranceDropMs > 30000 {
			return fmt.Errorf("follow_up_max_utterance_drop_ms 须在 0 ~ 30000 ms 之间（0 表示禁用）")
		}
		v := *p.FollowUpMaxUtteranceDropMs
		asr.FollowUpMaxUtteranceDropMs = &v
	}
	if p.MaxClarifyExtends != nil {
		if *p.MaxClarifyExtends < 0 || *p.MaxClarifyExtends > 5 {
			return fmt.Errorf("max_clarify_extends 须在 0 ~ 5 之间")
		}
		v := *p.MaxClarifyExtends
		asr.MaxClarifyExtends = &v
	}
	return nil
}

func asrWakeFields(cfg *gateway.Config) map[string][]string {
	var asr gateway.ASRConfig
	if cfg != nil {
		asr = cfg.ASR
	}
	asr.ApplyWakeWordDefaults()
	return map[string][]string{
		"wake_prompt_echoes":   asr.WakePromptEchoes,
		"wake_prefix_tokens":   asr.WakePrefixTokens,
		"near_wake_prefixes":   asr.NearWakePrefixes,
		"prompt_verb_prefixes": asr.PromptVerbPrefixes,
		"incomplete_phrases":   asr.IncompletePhrases,
	}
}

func patchASRYAML(raw []byte, asr gateway.ASRConfig, patchWakeWords, patchIncomplete bool, tuning *asrTuningPatch) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Kind == 0 {
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config root is not a YAML mapping")
	}
	root := doc.Content[0]
	findMapVal := func(m *yaml.Node, key string) *yaml.Node {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				return m.Content[i+1]
			}
		}
		return nil
	}
	setMapVal := func(m *yaml.Node, key string, val *yaml.Node) {
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				m.Content[i+1] = val
				return
			}
		}
		m.Content = append(m.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
			val,
		)
	}
	asrNode := findMapVal(root, "asr")
	if asrNode == nil || asrNode.Kind != yaml.MappingNode {
		asrNode = &yaml.Node{Kind: yaml.MappingNode}
		setMapVal(root, "asr", asrNode)
	}
	makeSeq := func(items []string) *yaml.Node {
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, it := range items {
			n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: it})
		}
		return n
	}
	makeInt := func(v int) *yaml.Node {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(v)}
	}
	makeFloat := func(v float64) *yaml.Node {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(v, 'f', -1, 64)}
	}
	makeBool := func(v bool) *yaml.Node {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(v)}
	}
	if patchWakeWords {
		setMapVal(asrNode, "wake_prompt_echoes", makeSeq(asr.WakePromptEchoes))
		setMapVal(asrNode, "wake_prefix_tokens", makeSeq(asr.WakePrefixTokens))
		setMapVal(asrNode, "near_wake_prefixes", makeSeq(asr.NearWakePrefixes))
		setMapVal(asrNode, "prompt_verb_prefixes", makeSeq(asr.PromptVerbPrefixes))
	}
	if patchIncomplete {
		setMapVal(asrNode, "incomplete_phrases", makeSeq(asr.IncompletePhrases))
	}
	if tuning != nil {
		if tuning.RMSThreshold != nil {
			setMapVal(asrNode, "rms_threshold", makeFloat(asr.RMSThreshold))
		}
		if tuning.HoldRMSRatio != nil {
			setMapVal(asrNode, "hold_rms_ratio", makeFloat(asr.EffectiveHoldRMSRatio()))
		}
		if tuning.SilenceMs != nil {
			setMapVal(asrNode, "silence_ms", makeInt(asr.SilenceMs))
		}
		if tuning.FastCutSilenceMs != nil {
			setMapVal(asrNode, "fast_cut_silence_ms", makeInt(asr.EffectiveFastCutSilenceMs()))
		}
		if tuning.MinSpeechMs != nil {
			setMapVal(asrNode, "min_speech_ms", makeInt(asr.MinSpeechMs))
		}
		if tuning.MaxUtteranceMs != nil {
			setMapVal(asrNode, "max_utterance_ms", makeInt(asr.MaxUtteranceMs))
		}
		if tuning.PreRollMs != nil {
			setMapVal(asrNode, "pre_roll_ms", makeInt(asr.PreRollMs))
		}
		if tuning.WakeWindowSec != nil {
			setMapVal(asrNode, "wake_window_sec", makeInt(asr.WakeWindowSec))
		}
		if tuning.KwsSuppressMs != nil {
			setMapVal(asrNode, "kws_suppress_ms", makeInt(asr.KwsSuppressMs))
		}
		if tuning.BargeInEnabled != nil {
			setMapVal(asrNode, "barge_in_enabled", makeBool(asr.BargeInEnabled))
		}
		if tuning.BargeInRMSThreshold != nil {
			setMapVal(asrNode, "barge_in_rms_threshold", makeFloat(asr.BargeInRMSThreshold))
		}
		if tuning.BargeInMinSpeechMs != nil {
			setMapVal(asrNode, "barge_in_min_speech_ms", makeInt(asr.BargeInMinSpeechMs))
		}
		if tuning.IncompleteHoldMs != nil {
			setMapVal(asrNode, "incomplete_hold_ms", makeInt(asr.EffectiveIncompleteHoldMs()))
		}
		if tuning.FollowUpMaxUtteranceDropMs != nil {
			setMapVal(asrNode, "follow_up_max_utterance_drop_ms", makeInt(asr.EffectiveFollowUpMaxUtteranceDropMs()))
		}
		if tuning.MaxClarifyExtends != nil {
			setMapVal(asrNode, "max_clarify_extends", makeInt(asr.EffectiveMaxClarifyExtends()))
		}
	}
	return yaml.Marshal(&doc)
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	if s.deps.ConfigManager == nil {
		writeError(w, http.StatusInternalServerError, "配置管理器未初始化")
		return
	}
	path := s.deps.ConfigManager.Path()
	var content string
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取配置文件失败：%v", err))
			return
		}
		content = string(data)
	} else {
		data, err := yaml.Marshal(s.deps.ConfigManager.Config())
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("序列化配置失败：%v", err))
			return
		}
		content = string(data)
	}
	curCfg := s.deps.ConfigManager.Config()
	wf := asrWakeFields(curCfg)
	writeJSON(w, http.StatusOK, map[string]any{
		"path":                 path,
		"content":              content,
		"message":              "配置已读取",
		"asr_tuning":           asrTuningFromConfig(curCfg),
		"wake_prompt_echoes":   wf["wake_prompt_echoes"],
		"wake_prefix_tokens":   wf["wake_prefix_tokens"],
		"near_wake_prefixes":   wf["near_wake_prefixes"],
		"prompt_verb_prefixes": wf["prompt_verb_prefixes"],
		"incomplete_phrases":   wf["incomplete_phrases"],
	})
}

func (s *Server) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	if s.deps.ConfigManager == nil {
		writeError(w, http.StatusInternalServerError, "配置管理器未初始化")
		return
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	r.Body = http.MaxBytesReader(w, r.Body, maxAdminRequestBytes)
	var req struct {
		Content            string          `json:"content"`
		ASRTuning          *asrTuningPatch `json:"asr_tuning,omitempty"`
		WakePromptEchoes   *[]string       `json:"wake_prompt_echoes,omitempty"`
		WakePrefixTokens   *[]string       `json:"wake_prefix_tokens,omitempty"`
		NearWakePrefixes   *[]string       `json:"near_wake_prefixes,omitempty"`
		PromptVerbPrefixes *[]string       `json:"prompt_verb_prefixes,omitempty"`
		IncompletePhrases  *[]string       `json:"incomplete_phrases,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求 JSON 格式不正确")
		return
	}

	hasWakePatch := req.WakePromptEchoes != nil || req.WakePrefixTokens != nil ||
		req.NearWakePrefixes != nil || req.PromptVerbPrefixes != nil
	hasIncompletePatch := req.IncompletePhrases != nil
	hasTuningPatch := req.ASRTuning != nil
	hasStructuredPatch := hasWakePatch || hasIncompletePatch || hasTuningPatch

	path := s.deps.ConfigManager.Path()
	var nextCfg *gateway.Config
	var writeBytes []byte
	var err error

	if strings.TrimSpace(req.Content) != "" {
		writeBytes = []byte(req.Content)
		nextCfg, err = gateway.LoadConfigFromBytes(writeBytes)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("配置 YAML 解析失败：%v", err))
			return
		}
	} else if hasStructuredPatch {
		cur := s.deps.ConfigManager.Config()
		updatedASR := cur.ASR
		if err := applyASRTuningPatch(&updatedASR, req.ASRTuning); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.WakePromptEchoes != nil {
			updatedASR.WakePromptEchoes = gateway.NormalizeWordList(*req.WakePromptEchoes, gateway.DefaultWakePromptEchoes)
		}
		if req.WakePrefixTokens != nil {
			updatedASR.WakePrefixTokens = gateway.NormalizeWordList(*req.WakePrefixTokens, gateway.DefaultWakePrefixTokens)
		}
		if req.NearWakePrefixes != nil {
			updatedASR.NearWakePrefixes = gateway.NormalizeWordList(*req.NearWakePrefixes, gateway.DefaultNearWakePrefixes)
		}
		if req.PromptVerbPrefixes != nil {
			updatedASR.PromptVerbPrefixes = gateway.NormalizeWordList(*req.PromptVerbPrefixes, gateway.DefaultPromptVerbPrefixes)
		}
		if req.IncompletePhrases != nil {
			updatedASR.IncompletePhrases = gateway.NormalizeWordList(*req.IncompletePhrases, gateway.DefaultIncompletePhrases)
		}
		updatedASR.ApplyWakeWordDefaults()
		if path != "" {
			diskBytes, rerr := os.ReadFile(path)
			if rerr != nil {
				writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取配置文件失败：%v", rerr))
				return
			}
			writeBytes, err = patchASRYAML(diskBytes, updatedASR, hasWakePatch, hasIncompletePatch, req.ASRTuning)
			if err != nil {
				writeError(w, http.StatusInternalServerError, fmt.Sprintf("更新 YAML 参数失败：%v", err))
				return
			}
			nextCfg, err = gateway.LoadConfigFromBytes(writeBytes)
			if err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("配置 YAML 校验失败：%v", err))
				return
			}
		} else {
			cloned := *cur
			cloned.ASR = updatedASR
			nextCfg = &cloned
			writeBytes, _ = yaml.Marshal(nextCfg)
		}
	} else {
		writeError(w, http.StatusBadRequest, "配置内容不能为空")
		return
	}

	res, err := s.deps.ConfigManager.Apply(nextCfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("配置未保存，热更新失败并已回滚：%v", err))
		return
	}

	if path != "" {
		if err := writeFileAtomic(path, writeBytes); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("配置已生效但写回磁盘失败：%v", err))
			return
		}
		_ = s.deps.ConfigManager.SyncFileStat()
	}

	msg := fmt.Sprintf("配置已保存并热更新（hooks=%d）", res.HooksApplied)
	if strings.TrimSpace(req.Content) == "" {
		if hasTuningPatch || hasIncompletePatch {
			msg = fmt.Sprintf("VAD 与防抢切参数已保存并实时生效（hooks=%d）", res.HooksApplied)
		} else if hasWakePatch {
			msg = fmt.Sprintf("唤醒与前缀容错词已保存并实时生效（hooks=%d）", res.HooksApplied)
		}
	}
	if res.RestartRequired {
		msg += "；检测到 server/proxy/llm/memory/admin 变更，部分字段建议重启进程以确保完全生效"
	}
	wf := asrWakeFields(nextCfg)
	writeJSON(w, http.StatusOK, map[string]any{
		"path":                 path,
		"content":              string(writeBytes),
		"message":              msg,
		"hooks_applied":        res.HooksApplied,
		"restart_required":     res.RestartRequired,
		"asr_tuning":           asrTuningFromConfig(nextCfg),
		"wake_prompt_echoes":   wf["wake_prompt_echoes"],
		"wake_prefix_tokens":   wf["wake_prefix_tokens"],
		"near_wake_prefixes":   wf["near_wake_prefixes"],
		"prompt_verb_prefixes": wf["prompt_verb_prefixes"],
		"incomplete_phrases":   wf["incomplete_phrases"],
	})
}

func (s *Server) handleTTS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAdminRequestBytes)
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求 JSON 格式不正确")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "TTS 文本不能为空")
		return
	}
	if s.deps.Session == nil {
		writeError(w, http.StatusInternalServerError, "设备会话未初始化")
		return
	}
	if err := s.deps.Session.PlayTTSContext(r.Context(), text, 15000); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("发送到音箱失败：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "已发送到音箱播放"})
}

func (s *Server) handleSpeakers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	if s.deps.Memory == nil {
		writeJSON(w, http.StatusOK, map[string]any{"speakers": []memory.SpeakerSummary{}})
		return
	}
	speakers, err := s.deps.Memory.ListSpeakers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取说话人列表失败：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"speakers": speakers})
}

func (s *Server) handleMemories(w http.ResponseWriter, r *http.Request) {
	if s.deps.Memory == nil {
		writeError(w, http.StatusServiceUnavailable, "记忆存储未启用")
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		facts, err := s.deps.Memory.ListFacts(r.Context(), q.Get("speaker_id"), parseIntParam(q.Get("limit"), 100), parseIntParam(q.Get("offset"), 0))
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取记忆失败：%v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"memories": facts})
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxAdminRequestBytes)
		var req struct {
			SpeakerID string `json:"speaker_id"`
			Key       string `json:"fact_key"`
			Value     string `json:"fact_value"`
			Source    string `json:"source"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "请求 JSON 格式不正确")
			return
		}
		src := strings.TrimSpace(req.Source)
		if src == "" {
			src = "manual"
		}
		saved, err := s.deps.Memory.UpsertFact(r.Context(), memory.Fact{
			SpeakerID: req.SpeakerID,
			Key:       req.Key,
			Value:     req.Value,
			Source:    src,
		})
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("保存记忆失败：%v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"memory": saved, "message": "记忆已保存"})
	default:
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
	}
}

func (s *Server) handleMemoryByID(w http.ResponseWriter, r *http.Request) {
	if s.deps.Memory == nil {
		writeError(w, http.StatusServiceUnavailable, "记忆存储未启用")
		return
	}
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	idStr := strings.TrimPrefix(r.URL.Path, "/admin/api/memories/")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "无效的记忆 ID")
		return
	}
	deleted, err := s.deps.Memory.DeleteFact(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("删除记忆失败：%v", err))
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "记忆不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "已删除"})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	if s.deps.Memory == nil {
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []memory.SessionRecord{}})
		return
	}
	q := r.URL.Query()
	sessions, err := s.deps.Memory.ListSessions(r.Context(), q.Get("speaker_id"), parseIntParam(q.Get("limit"), 100), parseIntParam(q.Get("offset"), 0))
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取会话列表失败：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleSessionByKey(w http.ResponseWriter, r *http.Request) {
	if s.deps.Memory == nil {
		writeError(w, http.StatusServiceUnavailable, "记忆存储未启用")
		return
	}
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	rawKey := strings.TrimPrefix(r.URL.Path, "/admin/api/sessions/")
	sessionKey, err := url.PathUnescape(rawKey)
	if err != nil || strings.TrimSpace(sessionKey) == "" {
		writeError(w, http.StatusBadRequest, "无效的 session_key")
		return
	}
	deleted, err := s.deps.Memory.DeleteSession(r.Context(), sessionKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("删除会话映射失败：%v", err))
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "会话映射不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "会话映射已重置"})
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if s.deps.Memory == nil {
		writeError(w, http.StatusServiceUnavailable, "记忆存储未启用")
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		msgs, total, err := s.deps.Memory.ListMessages(r.Context(), memory.MessageQuery{
			SpeakerID:  q.Get("speaker_id"),
			SessionKey: q.Get("session_key"),
			Limit:      parseIntParam(q.Get("limit"), 50),
			Offset:     parseIntParam(q.Get("offset"), 0),
			Ascending:  strings.EqualFold(q.Get("order"), "asc"),
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取会话记录失败：%v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"messages": msgs,
			"total":    total,
		})
	case http.MethodDelete:
		q := r.URL.Query()
		speakerID := strings.TrimSpace(q.Get("speaker_id"))
		clearAll := strings.EqualFold(q.Get("all"), "true")
		if speakerID == "" && !clearAll {
			writeError(w, http.StatusBadRequest, "请指定 speaker_id 或 all=true")
			return
		}
		deleted, err := s.deps.Memory.ClearMessages(r.Context(), speakerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("清理会话记录失败：%v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted": deleted,
			"message": fmt.Sprintf("已清理 %d 条记录", deleted),
		})
	default:
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
	}
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	var skills []string
	if s.deps.SkillsFunc != nil {
		skills = s.deps.SkillsFunc()
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

func (s *Server) handleMusicStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "请求方法不支持")
		return
	}
	status := music.Status{Enabled: false}
	if s.deps.MusicFunc != nil {
		status = s.deps.MusicFunc()
	}
	writeJSON(w, http.StatusOK, status)
}

func parseIntParam(raw string, fallback int) int {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	return v
}

func writeFileAtomic(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
