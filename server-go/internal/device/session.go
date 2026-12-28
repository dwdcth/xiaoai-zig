package device

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"

	"yinxiang/server-go/internal/gateway"
)

const (
	// DefaultStopTTSTimeoutMs matches .refs/open-xiaoai/apps/chat/speaker.go.
	DefaultStopTTSTimeoutMs uint64 = 1500
	// DefaultShellTimeoutMs is the default run_shell timeout.
	DefaultShellTimeoutMs uint64 = 10000
	// DefaultPlayTTSTimeoutMs is the blocking timeout for /usr/sbin/tts_play.sh.
	DefaultPlayTTSTimeoutMs uint64 = 10 * 60 * 1000
)

// AudioConfig matches .refs/open-xiaoai/apps/client/services/audio/config.go.
type AudioConfig struct {
	Backend       string `json:"backend,omitempty"`
	PCM           string `json:"pcm"`
	Channels      int    `json:"channels"`
	BitsPerSample int    `json:"bits_per_sample"`
	SampleRate    int    `json:"sample_rate"`
	PeriodSize    int    `json:"period_size"`
	BufferSize    int    `json:"buffer_size"`
}

// DefaultRecordingConfig returns the standard 16kHz mono S16_LE uplink config.
func DefaultRecordingConfig() AudioConfig {
	return AudioConfig{
		Backend:       "noop",
		PCM:           "noop",
		Channels:      1,
		BitsPerSample: 16,
		SampleRate:    16000,
		PeriodSize:    320,
		BufferSize:    1280,
	}
}

// DefaultPlayConfig returns the standard 24kHz mono S16_LE downlink config.
func DefaultPlayConfig() AudioConfig {
	return AudioConfig{
		PCM:           "noop",
		Channels:      1,
		BitsPerSample: 16,
		SampleRate:    24000,
		PeriodSize:    960,  // 40ms @ 24kHz (aligned with provider/tts.go 1920B chunks)
		BufferSize:    3840, // 160ms @ 24kHz to prevent ALSA XRUN across Wi-Fi jitter
	}
}

func fillAudioDefaults(cfg, def AudioConfig) AudioConfig {
	if cfg.PCM == "" {
		cfg.PCM = def.PCM
	}
	if cfg.Backend == "" && def.Backend != "" {
		cfg.Backend = def.Backend
	}
	if cfg.Channels <= 0 {
		cfg.Channels = def.Channels
	}
	if cfg.BitsPerSample <= 0 {
		cfg.BitsPerSample = def.BitsPerSample
	}
	if cfg.SampleRate <= 0 {
		cfg.SampleRate = def.SampleRate
	}
	if cfg.PeriodSize <= 0 {
		cfg.PeriodSize = def.PeriodSize
	}
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = def.BufferSize
	}
	return cfg
}

// CommandResult is the JSON data returned by the client's run_shell RPC.
type CommandResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// EventListener receives device events forwarded by the Session event bridge.
type EventListener func(event gateway.Event) error

// StreamListener receives binary Stream frames forwarded by the Session stream bridge.
type StreamListener func(stream gateway.Stream) error

// Session wraps gateway transport primitives into typed device RPC proxies and an event/stream bridge.
type Session struct {
	mgr      *gateway.MessageManager
	rpc      *gateway.RPC
	handlers *gateway.MessageHandlers

	mu              sync.RWMutex
	status          string // "idle", "playing", "paused"
	aiSpeakingDepth atomic.Int32
	eventListeners  []EventListener
	streamListeners []StreamListener
}

// NewSession constructs a device Session bound to the given gateway components.
func NewSession(mgr *gateway.MessageManager) *Session {
	if mgr == nil {
		rpc := gateway.NewRPC()
		handlers := gateway.NewMessageHandlers(rpc)
		mgr = gateway.NewMessageManager(rpc, handlers)
	}
	return &Session{
		mgr:      mgr,
		rpc:      mgr.RPC(),
		handlers: mgr.Handlers(),
		status:   "idle",
	}
}

// Attach wires the gateway's event and stream handlers through this session's bridge.
func (s *Session) Attach() {
	s.handlers.SetEventHandler(s.dispatchEvent)
	s.handlers.SetStreamHandler(s.dispatchStream)
}

// OnEvent registers a listener that observes every incoming device Event without intercepting others.
func (s *Session) OnEvent(fn EventListener) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eventListeners = append(s.eventListeners, fn)
}

// OnStream registers a listener that observes every incoming device Stream frame.
func (s *Session) OnStream(fn StreamListener) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streamListeners = append(s.streamListeners, fn)
}

func (s *Session) dispatchEvent(event gateway.Event) error {
	if event.Event == "playing" && event.Data != nil {
		s.UpdateStatus(string(*event.Data))
	}

	s.mu.RLock()
	listeners := append([]EventListener(nil), s.eventListeners...)
	s.mu.RUnlock()

	var firstErr error
	for _, fn := range listeners {
		if err := fn(event); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Session) dispatchStream(stream gateway.Stream) error {
	s.mu.RLock()
	listeners := append([]StreamListener(nil), s.streamListeners...)
	s.mu.RUnlock()

	var firstErr error
	for _, fn := range listeners {
		if err := fn(stream); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Status returns the last observed playback state ("idle", "playing", or "paused").
func (s *Session) Status() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.status
}

// SetAISpeaking updates a ref-counted flag indicating AI TTS playback is active.
func (s *Session) SetAISpeaking(speaking bool) {
	if s == nil {
		return
	}
	if speaking {
		s.aiSpeakingDepth.Add(1)
		return
	}
	for {
		cur := s.aiSpeakingDepth.Load()
		if cur <= 0 {
			return
		}
		if s.aiSpeakingDepth.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// AISpeaking reports whether AI TTS playback is currently active.
func (s *Session) AISpeaking() bool {
	if s == nil {
		return false
	}
	return s.aiSpeakingDepth.Load() > 0
}

// UpdateStatus updates playback state from a raw playing event payload.
func (s *Session) UpdateStatus(data string) {
	var status string
	switch {
	case strings.Contains(data, "Playing"):
		status = "playing"
	case strings.Contains(data, "Paused"):
		status = "paused"
	default:
		status = "idle"
	}
	s.mu.Lock()
	s.status = status
	s.mu.Unlock()
}

// --- Typed RPC proxies ---

// GetVersion queries the remote device client version.
func (s *Session) GetVersion() (string, error) {
	timeout := DefaultShellTimeoutMs
	resp, err := s.rpc.CallRemote("get_version", nil, &timeout)
	if err != nil {
		return "", err
	}
	if err := checkResponseError(resp); err != nil {
		return "", err
	}
	if resp.Data == nil {
		return "", fmt.Errorf("empty get_version response data")
	}
	var version string
	if err := json.Unmarshal(*resp.Data, &version); err != nil {
		return "", fmt.Errorf("unmarshal version: %w", err)
	}
	return version, nil
}

// RunShell executes script via the device's run_shell RPC.
func (s *Session) RunShell(script string, timeoutMs uint64) (*CommandResult, error) {
	return s.RunShellContext(context.Background(), script, timeoutMs)
}

// RunShellContext executes script via run_shell with context cancellation support.
// Calls targeting tts_play.sh or miplayer automatically mark AISpeaking for their duration
// so every skill (music, weather, custom replies, etc.) prevents self-listening feedback.
func (s *Session) RunShellContext(ctx context.Context, script string, timeoutMs uint64) (*CommandResult, error) {
	if strings.Contains(script, "tts_play.sh") || strings.Contains(script, "miplayer") {
		s.SetAISpeaking(true)
		defer s.SetAISpeaking(false)
	}
	if timeoutMs == 0 {
		timeoutMs = DefaultShellTimeoutMs
	}
	resp, err := s.rpc.CallRemoteContext(ctx, "run_shell", script, &timeoutMs)
	if err != nil {
		return nil, err
	}
	if err := checkResponseError(resp); err != nil {
		return nil, err
	}
	if resp.Data == nil {
		return nil, fmt.Errorf("empty run_shell response data")
	}
	var result CommandResult
	if err := json.Unmarshal(*resp.Data, &result); err != nil {
		return nil, fmt.Errorf("unmarshal command result: %w", err)
	}
	return &result, nil
}

// StopTTS sends a soft interrupt (stop_tts RPC) to stop active TTS/miplayer playback.
func (s *Session) StopTTS() error {
	timeout := DefaultStopTTSTimeoutMs
	resp, err := s.rpc.CallRemote("stop_tts", nil, &timeout)
	if err != nil {
		return err
	}
	return checkResponseError(resp)
}

// StartPlay starts the device PCM playback pipeline with cfg (zero fields filled with defaults).
func (s *Session) StartPlay(cfg AudioConfig) error {
	payload := fillAudioDefaults(cfg, DefaultPlayConfig())
	timeout := DefaultShellTimeoutMs
	resp, err := s.rpc.CallRemote("start_play", payload, &timeout)
	if err != nil {
		return err
	}
	return checkResponseError(resp)
}

// StopPlay stops the device PCM playback pipeline.
func (s *Session) StopPlay() error {
	timeout := DefaultShellTimeoutMs
	resp, err := s.rpc.CallRemote("stop_play", nil, &timeout)
	if err != nil {
		return err
	}
	return checkResponseError(resp)
}

// StartRecording starts the device microphone recording pipeline with cfg (zero fields filled with defaults).
func (s *Session) StartRecording(cfg AudioConfig) error {
	payload := fillAudioDefaults(cfg, DefaultRecordingConfig())
	timeout := DefaultShellTimeoutMs
	resp, err := s.rpc.CallRemote("start_recording", payload, &timeout)
	if err != nil {
		return err
	}
	return checkResponseError(resp)
}

// StopRecording stops the device microphone recording pipeline.
func (s *Session) StopRecording() error {
	timeout := DefaultShellTimeoutMs
	resp, err := s.rpc.CallRemote("stop_recording", nil, &timeout)
	if err != nil {
		return err
	}
	return checkResponseError(resp)
}

// ContinueDialog requests follow-up capture in usock mode.
func (s *Session) ContinueDialog() error {
	timeout := DefaultShellTimeoutMs
	resp, err := s.rpc.CallRemote("continue_dialog", nil, &timeout)
	if err != nil {
		return err
	}
	return checkResponseError(resp)
}

// FinishDialog finishes the current dialog turn in usock mode.
func (s *Session) FinishDialog() error {
	if s == nil || s.mgr == nil {
		return fmt.Errorf("device session not attached")
	}
	timeout := DefaultShellTimeoutMs
	resp, err := s.rpc.CallRemote("finish_dialog", nil, &timeout)
	if err != nil {
		return err
	}
	return checkResponseError(resp)
}

// SendPlayStream writes raw PCM audio bytes to the speaker using tag "play".
func (s *Session) SendPlayStream(pcm []byte) error {
	return s.mgr.SendStream("play", pcm, nil)
}

// AbortXiaoAI restarts mico_aivs_lab on the device to interrupt cloud XiaoAI responses.
func (s *Session) AbortXiaoAI() error {
	_, err := s.RunShell("/etc/init.d/mico_aivs_lab restart >/dev/null 2>&1", DefaultShellTimeoutMs)
	return err
}

// PlayTTS speaks text using /usr/sbin/tts_play.sh on the device.
func (s *Session) PlayTTS(text string, blocking bool) error {
	if blocking {
		return s.PlayTTSWithTimeout(text, DefaultPlayTTSTimeoutMs)
	}
	go func() {
		if err := s.PlayTTSWithTimeout(text, 15000); err != nil {
			log.Printf("⚠️ TTS playback failed: %v", err)
		}
	}()
	return nil
}

// PlayTTSWithTimeout speaks text synchronously with the specified RPC timeout.
func (s *Session) PlayTTSWithTimeout(text string, timeoutMs uint64) error {
	return s.PlayTTSContext(context.Background(), text, timeoutMs)
}

// PlayTTSContext speaks text synchronously, cancelling the wait if ctx is cancelled.
// Validates /usr/sbin/tts_play.sh output because LX06 firmware ignores missing audio path
// (e.g. offline mibrain failure) and exits 0 after printing "miplayer: option requires an argument".
func (s *Session) PlayTTSContext(ctx context.Context, text string, timeoutMs uint64) error {
	script := fmt.Sprintf("/usr/sbin/tts_play.sh '%s'", shellEscapeSingle(text))
	res, err := s.RunShellContext(ctx, script, timeoutMs)
	if err != nil {
		return err
	}
	if res == nil || (res.Stdout == "" && res.Stderr == "" && res.ExitCode == 0) {
		return nil
	}
	if strings.Contains(res.Stderr, "Failed to parse message data") ||
		strings.Contains(res.Stderr, "option requires an argument") {
		return fmt.Errorf("native tts unavailable: %s", firstMeaningfulTTSErr(res.Stderr))
	}
	if !strings.Contains(res.Stdout, "/tmp/") && !strings.Contains(res.Stderr, "EndReached") {
		msg := firstMeaningfulTTSErr(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("exit=%d stdout=%q", res.ExitCode, strings.TrimSpace(res.Stdout))
		}
		return fmt.Errorf("native tts failed: %s", msg)
	}
	return nil
}

func firstMeaningfulTTSErr(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, "my_log: not found") || strings.HasPrefix(line, "libmiplayerlite") {
			continue
		}
		if len(line) > 120 {
			line = line[:120]
		}
		return line
	}
	return ""
}

// PlayWaitCueContext plays a pre-cached native XiaoAi wait cue on the speaker (<80ms, offline-safe)
// without auto-resuming paused background music; falls back to PlayTTSContext if the cache file is absent.
func (s *Session) PlayWaitCueContext(ctx context.Context, kind string, fallbackText string) error {
	file := "wait_query.mp3"
	if kind == "music" {
		file = "wait_music.mp3"
	}
	path := "/data/xiaoai-zig/tts_cache/" + file
	script := fmt.Sprintf("if [ -s '%s' ]; then /usr/bin/mphelper pause >/dev/null 2>&1; miplayer -f '%s'; else echo '__CUE_MISSING__'; fi", path, path)
	res, err := s.RunShellContext(ctx, script, 10000)
	if err != nil {
		return err
	}
	if res != nil && strings.Contains(res.Stdout, "__CUE_MISSING__") {
		return s.PlayTTSContext(ctx, fallbackText, 10000)
	}
	return nil
}

// PlayURL plays an audio URL via miplayer (blocking) or mediaplayer ubus (non-blocking).
func (s *Session) PlayURL(rawURL string, blocking bool) error {
	if blocking {
		script := fmt.Sprintf("miplayer -f '%s'", shellEscapeSingle(rawURL))
		_, err := s.RunShell(script, DefaultPlayTTSTimeoutMs)
		return err
	}
	payload, err := json.Marshal(map[string]any{"url": rawURL, "type": 1})
	if err != nil {
		return fmt.Errorf("marshal play_url payload: %w", err)
	}
	script := fmt.Sprintf("ubus -t 5 call mediaplayer player_play_url '%s'", shellEscapeSingle(string(payload)))
	_, err = s.RunShell(script, DefaultShellTimeoutMs)
	return err
}

func shellEscapeSingle(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

func checkResponseError(resp gateway.Response) error {
	if resp.Code != nil && *resp.Code != 0 {
		msg := ""
		if resp.Msg != nil {
			msg = *resp.Msg
		}
		return fmt.Errorf("rpc error code=%d msg=%s", *resp.Code, msg)
	}
	return nil
}

// InstructionEvent holds the parsed SpeechRecognizer utterance and optional speaker/source metadata.
type InstructionEvent struct {
	Text        string
	SpeakerID   string
	SpeakerName string
	Source      string // "asr" for server-side ASRSkill events; empty for firmware instruction.log events
	IsFollowUp  bool   // true for wake-free follow-up turns after the first reply in a kws session
}

// ParseInstructionText extracts the final SpeechRecognizer text from an instruction event payload.
// Accepts both {"NewLine":"..."} (open-xiaoai Rust/Zig format) and {"Type":"NewLine","Line":"..."} (Go legacy format).
func ParseInstructionText(data []byte) string {
	return ParseInstructionEvent(data).Text
}

// ParseInstructionEvent extracts the final SpeechRecognizer text and speaker_id from an instruction event payload.
// speaker_id may appear on the outer event object or inside the nested instruction JSON/payload;
// when absent or blank, SpeakerID defaults to "default".
func ParseInstructionEvent(data []byte) InstructionEvent {
	var wrapper struct {
		Type        string `json:"Type"`
		Line        string `json:"Line"`
		NewLine     string `json:"NewLine"`
		SpeakerID   string `json:"speaker_id"`
		SpeakerName string `json:"speaker_name"`
		Source      string `json:"source"`
		IsFollowUp  bool   `json:"is_follow_up"`
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return InstructionEvent{}
	}
	line := wrapper.NewLine
	if line == "" && wrapper.Type == "NewLine" {
		line = wrapper.Line
	}
	if line == "" {
		return InstructionEvent{}
	}

	var msg struct {
		SpeakerID   string `json:"speaker_id"`
		SpeakerName string `json:"speaker_name"`
		Source      string `json:"source"`
		IsFollowUp  bool   `json:"is_follow_up"`
		Header      struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"header"`
		Payload struct {
			IsFinal     bool   `json:"is_final"`
			SpeakerID   string `json:"speaker_id"`
			SpeakerName string `json:"speaker_name"`
			Source      string `json:"source"`
			IsFollowUp  bool   `json:"is_follow_up"`
			Results     []struct {
				Text string `json:"text"`
			} `json:"results"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return InstructionEvent{}
	}
	if !strings.EqualFold(msg.Header.Namespace, "SpeechRecognizer") || msg.Header.Name != "RecognizeResult" {
		return InstructionEvent{}
	}
	if !msg.Payload.IsFinal || len(msg.Payload.Results) == 0 {
		return InstructionEvent{}
	}
	text := strings.TrimSpace(msg.Payload.Results[0].Text)
	if text == "" {
		return InstructionEvent{}
	}

	speakerID := firstNonEmptyTrim(wrapper.SpeakerID, msg.Payload.SpeakerID, msg.SpeakerID)
	if speakerID == "" {
		speakerID = "default"
	}
	speakerName := firstNonEmptyTrim(wrapper.SpeakerName, msg.Payload.SpeakerName, msg.SpeakerName)
	source := firstNonEmptyTrim(msg.Payload.Source, msg.Source, wrapper.Source)
	isFollowUp := wrapper.IsFollowUp || msg.Payload.IsFollowUp || msg.IsFollowUp
	return InstructionEvent{
		Text:        text,
		SpeakerID:   speakerID,
		SpeakerName: speakerName,
		Source:      source,
		IsFollowUp:  isFollowUp,
	}
}

func firstNonEmptyTrim(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
