package admin

import (
	"encoding/json"
	"fmt"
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

// ServeHTTP dispatches requests to the internal admin ServeMux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	writeJSON(w, http.StatusOK, map[string]any{
		"path":    path,
		"content": content,
		"message": "配置已读取",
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
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求 JSON 格式不正确")
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		writeError(w, http.StatusBadRequest, "配置内容不能为空")
		return
	}

	nextCfg, err := gateway.LoadConfigFromBytes([]byte(req.Content))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("配置 YAML 解析失败：%v", err))
		return
	}

	res, err := s.deps.ConfigManager.Apply(nextCfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("配置未保存，热更新失败并已回滚：%v", err))
		return
	}

	path := s.deps.ConfigManager.Path()
	if path != "" {
		if err := writeFileAtomic(path, []byte(req.Content)); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("配置已生效但写回磁盘失败：%v", err))
			return
		}
		_ = s.deps.ConfigManager.SyncFileStat()
	}

	msg := fmt.Sprintf("配置已保存并热更新（hooks=%d）", res.HooksApplied)
	if res.RestartRequired {
		msg += "；检测到 server/proxy/llm/zeroclaw/memory/admin 变更，部分字段建议重启进程以确保完全生效"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":             path,
		"message":          msg,
		"hooks_applied":    res.HooksApplied,
		"restart_required": res.RestartRequired,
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
