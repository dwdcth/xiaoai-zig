package gateway

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"yinxiang/server-go/internal/music"
)

// ServerConfig configures the HTTP/WebSocket listen address.
type ServerConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
}

// Addr returns host:port.
func (s ServerConfig) Addr() string {
	host := s.Host
	if host == "" {
		host = "0.0.0.0"
	}
	port := s.Port
	if port == 0 {
		port = 4399
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// AuthUser stores one HTTP Basic Auth credential pair.
type AuthUser struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// AuthConfig configures optional HTTP Basic Auth. An empty Users slice disables authentication.
type AuthConfig struct {
	Users []AuthUser `yaml:"users"`
}

// RequiresAuth reports whether Basic Auth is enabled.
func (c *AuthConfig) RequiresAuth() bool {
	return len(c.Users) > 0
}

// ValidateAuth reports whether username/password matches any configured user using constant-time comparisons.
func (c *AuthConfig) ValidateAuth(username, password string) bool {
	matched := 0
	for _, u := range c.Users {
		userOK := subtle.ConstantTimeCompare([]byte(u.Username), []byte(username))
		passOK := subtle.ConstantTimeCompare([]byte(u.Password), []byte(password))
		matched |= userOK & passOK
	}
	return matched == 1
}

// InterruptConfig controls barge-in keyword, duplex exit command, and KWS interruption rules.
type InterruptConfig struct {
	Keywords     []string `yaml:"keywords"`
	ExitKeywords []string `yaml:"exit_keywords"`
	ExitReply    string   `yaml:"exit_reply"`
	MatchMode    string   `yaml:"match_mode"` // exact, prefix, contains
	KwsInterrupt bool     `yaml:"kws_interrupt"`
}

// LLMConfig configures the OpenAI-compatible chat completions provider (or "echo").
type LLMConfig struct {
	Provider string `yaml:"provider,omitempty"` // echo, openai, deepseek, dashscope, moonshot, ark, zhipu, qianfan, minimax
	BaseURL  string `yaml:"base_url,omitempty"`
	APIKey   string `yaml:"api_key,omitempty"`
	Model    string `yaml:"model,omitempty"`
}

// PromptConfig configures system prompt injection.
type PromptConfig struct {
	System     string `yaml:"system"`
	InjectTime bool   `yaml:"inject_time"`
	Timezone   string `yaml:"timezone"`
}

// ContextConfig configures conversation history length.
type ContextConfig struct {
	HistoryMaxLength int `yaml:"history_max_length"`
}

// CustomReply defines an exact-match shortcut reply bypassing the LLM.
type CustomReply struct {
	Match string `yaml:"match"`
	Text  string `yaml:"text,omitempty"`
	URL   string `yaml:"url,omitempty"`
}

// MemoryConfig configures pure-Go SQLite speaker memory storage.
type MemoryConfig struct {
	Enabled          bool   `yaml:"enabled"`
	DBPath           string `yaml:"db_path"`
	FactsMaxInPrompt int    `yaml:"facts_max_in_prompt"`
}

// AdminConfig configures the embedded Admin Web UI and REST API.
type AdminConfig struct {
	Enabled bool `yaml:"enabled"`
}

// ASRConfig configures the optional record-stream ASR plugin (OpenAI-compatible /v1/audio/transcriptions,
// e.g. self-hosted audio.cpp SenseVoice-Small on fold6-debian, SiliconFlow, or Groq).
type ASRConfig struct {
	Enabled         bool    `yaml:"enabled" json:"enabled"`
	BaseURL         string  `yaml:"base_url" json:"base_url"`
	APIKey          string  `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	Model           string  `yaml:"model" json:"model"`
	Language        string  `yaml:"language" json:"language"`
	TimeoutSec      int     `yaml:"timeout_sec" json:"timeout_sec"`
	AutoStartRecord bool    `yaml:"auto_start_record" json:"auto_start_record"`
	RMSThreshold               float64  `yaml:"rms_threshold" json:"rms_threshold"`
	HoldRMSRatio               *float64 `yaml:"hold_rms_ratio,omitempty" json:"hold_rms_ratio,omitempty"`
	SilenceMs                  int      `yaml:"silence_ms" json:"silence_ms"`
	FastCutSilenceMs           *int     `yaml:"fast_cut_silence_ms,omitempty" json:"fast_cut_silence_ms,omitempty"`
	MinSpeechMs                int      `yaml:"min_speech_ms" json:"min_speech_ms"`
	MaxUtteranceMs             int      `yaml:"max_utterance_ms" json:"max_utterance_ms"`
	PreRollMs                  int      `yaml:"pre_roll_ms" json:"pre_roll_ms"`
	SampleRate                 int      `yaml:"sample_rate" json:"sample_rate"`
	SpeakerID                  string   `yaml:"speaker_id,omitempty" json:"speaker_id,omitempty"`
	WakeWindowSec              int      `yaml:"wake_window_sec" json:"wake_window_sec"`
	KwsSuppressMs              int      `yaml:"kws_suppress_ms" json:"kws_suppress_ms"`
	KwsPlaybackDrainMs         *int     `yaml:"kws_playback_drain_ms,omitempty" json:"kws_playback_drain_ms,omitempty"`
	AdaptiveNoiseMult          *float64 `yaml:"adaptive_noise_mult,omitempty" json:"adaptive_noise_mult,omitempty"`
	AdaptiveNoiseCap           *float64 `yaml:"adaptive_noise_cap,omitempty" json:"adaptive_noise_cap,omitempty"`
	BargeInEnabled             bool     `yaml:"barge_in_enabled" json:"barge_in_enabled"`
	BargeInRMSThreshold        float64  `yaml:"barge_in_rms_threshold" json:"barge_in_rms_threshold"`
	BargeInMinSpeechMs         int      `yaml:"barge_in_min_speech_ms" json:"barge_in_min_speech_ms"`
	IncompleteHoldMs           *int     `yaml:"incomplete_hold_ms,omitempty" json:"incomplete_hold_ms,omitempty"`
	FollowUpMaxUtteranceDropMs *int     `yaml:"follow_up_max_utterance_drop_ms,omitempty" json:"follow_up_max_utterance_drop_ms,omitempty"`
	MaxClarifyExtends          *int     `yaml:"max_clarify_extends,omitempty" json:"max_clarify_extends,omitempty"`
	IgnoreFirmwareInstructions *bool    `yaml:"ignore_firmware_instructions,omitempty" json:"ignore_firmware_instructions,omitempty"`
	WakePromptEchoes           []string `yaml:"wake_prompt_echoes,omitempty" json:"wake_prompt_echoes"`
	WakePrefixTokens           []string `yaml:"wake_prefix_tokens,omitempty" json:"wake_prefix_tokens"`
	NearWakePrefixes           []string `yaml:"near_wake_prefixes,omitempty" json:"near_wake_prefixes"`
	PromptVerbPrefixes         []string `yaml:"prompt_verb_prefixes,omitempty" json:"prompt_verb_prefixes"`
	IncompletePhrases          []string `yaml:"incomplete_phrases,omitempty" json:"incomplete_phrases"`
}

const (
	DefaultHoldRMSRatio               = 0.50
	DefaultFastCutSilenceMs           = 480
	DefaultIncompleteHoldMs           = 1800
	DefaultFollowUpMaxUtteranceDropMs = 7500
	DefaultMaxClarifyExtends          = 1
	DefaultKwsPlaybackDrainMs         = 280
	DefaultAdaptiveNoiseMult          = 1.45
	DefaultAdaptiveNoiseCap           = 0.045
	DefaultVoiceMaxTokens             = 350
	DefaultFailoverCooldownSec        = 30
	DefaultMaxFullTools               = 16
	DefaultCompactMaxMessages         = 14
	DefaultCompactMaxChars            = 3500
	DefaultSlowWaitCueMs              = 1200
	DefaultMusicResumeWindowSec       = 45
)

// ReflexActionOrder defines the canonical Layer-0 exact reflex actions displayed and edited in /admin.
var ReflexActionOrder = []string{
	"pause",
	"resume",
	"stop",
	"next",
	"prev",
	"next_episode",
	"prev_episode",
	"volume_up",
	"volume_down",
	"switch_variant",
}

// DefaultReflexCommands holds the built-in zero-ambiguity Layer-0 exact short commands.
var DefaultReflexCommands = map[string][]string{
	"pause":          {"暂停", "暂停播放"},
	"resume":         {"继续", "继续播放"},
	"stop":           {"停止", "停止播放"},
	"next":           {"下一首", "下一曲"},
	"prev":           {"上一首", "上一曲"},
	"next_episode":   {"下一集"},
	"prev_episode":   {"上一集"},
	"volume_up":      {"大点声", "声音大一点"},
	"volume_down":    {"小点声", "声音小一点"},
	"switch_variant": {"换一首", "换一个", "换个版本", "不是这首", "不是这个"},
}

var (
	// DefaultWakePromptEchoes are standalone prompt/wake echoes discarded on turn 1.
	DefaultWakePromptEchoes = []string{"我在", "在呢", "小智", "小智小智", "小子小子", "智", "小志", "小志小志", "小治", "小治小治", "小知", "小知小知", "小车小车", "音乐", "纯音乐", "背景音乐", "伴奏"}
	// DefaultWakePrefixTokens are exact wake prefixes stripped from glued first-turn utterances.
	DefaultWakePrefixTokens = []string{"小智小智", "小子小子", "小智"}
	// DefaultNearWakePrefixes are common near-homophone wake units stripped safely when repeated or followed by sep+verb.
	DefaultNearWakePrefixes = []string{"小智", "小子", "小车", "小治", "小志", "小知", "小爱"}
	// DefaultPromptVerbPrefixes are command/query verb prefixes allowed after a near-homophone wake or prompt echo.
	DefaultPromptVerbPrefixes = []string{"播放", "放", "暂停", "继续", "停止", "打开", "关闭", "查", "讲", "听", "来一首", "来个", "我想听", "帮我播", "帮我放", "下一首", "上一首"}
	// DefaultIncompletePhrases are dangling command/demonstrative fragments held briefly to coalesce with the user's continuation.
	DefaultIncompletePhrases = []string{
		"播放", "放", "播", "听",
		"播放这个", "播放那个", "放这个", "放那个", "播这个", "播那个", "听这个", "听那个",
		"播放一个", "播放个", "放一个", "放个", "播一个", "播个", "放一首",
		"帮我放", "帮我播", "帮我播放", "帮我放这个", "帮我放那个", "帮我播这个", "帮我播那个", "帮我播放这个", "帮我播放那个",
		"给我放", "给我播", "给我播放", "给我放这个", "给我放那个",
		"我想听", "我要听", "我想听这个", "我想听那个", "我想听一首", "我想听一个",
		"来一首", "来首", "来个", "来一个",
		"切到", "切换到", "换成", "换到", "打开",
		"帮我查", "帮我查一下", "查一下", "搜一下", "找一下",
		"讲个", "讲一个", "讲一下", "给我讲个", "给我讲一个",
		"定个", "定一个", "提醒我", "把这个", "把那个",
	}
)

// NormalizeWordList trims entries, drops blanks, deduplicates preserving order, and falls back to def when empty.
func NormalizeWordList(in, def []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		w := strings.TrimSpace(raw)
		if w == "" {
			continue
		}
		if _, dup := seen[w]; dup {
			continue
		}
		seen[w] = struct{}{}
		out = append(out, w)
	}
	if len(out) == 0 && len(def) > 0 {
		out = append(out, def...)
	}
	return out
}

// ApplyWakeWordDefaults fills any empty wake/prefix/incomplete tolerance lists with package defaults.
func (c *ASRConfig) ApplyWakeWordDefaults() {
	c.WakePromptEchoes = NormalizeWordList(c.WakePromptEchoes, DefaultWakePromptEchoes)
	c.WakePrefixTokens = NormalizeWordList(c.WakePrefixTokens, DefaultWakePrefixTokens)
	c.NearWakePrefixes = NormalizeWordList(c.NearWakePrefixes, DefaultNearWakePrefixes)
	c.PromptVerbPrefixes = NormalizeWordList(c.PromptVerbPrefixes, DefaultPromptVerbPrefixes)
	c.IncompletePhrases = NormalizeWordList(c.IncompletePhrases, DefaultIncompletePhrases)
}

// EffectiveHoldRMSRatio returns the speech-hold hysteresis ratio relative to rms_threshold.
func (c ASRConfig) EffectiveHoldRMSRatio() float64 {
	if c.HoldRMSRatio != nil {
		if *c.HoldRMSRatio < 0.25 {
			return 0.25
		}
		if *c.HoldRMSRatio > 0.95 {
			return 0.95
		}
		return *c.HoldRMSRatio
	}
	return DefaultHoldRMSRatio
}

// EffectiveFastCutSilenceMs returns the active fast-cut silence threshold in ms (0 disables fast-cut).
func (c ASRConfig) EffectiveFastCutSilenceMs() int {
	if c.FastCutSilenceMs != nil {
		if *c.FastCutSilenceMs <= 0 {
			return 0
		}
		return *c.FastCutSilenceMs
	}
	return DefaultFastCutSilenceMs
}

// EffectiveIncompleteHoldMs returns how long obviously incomplete utterances wait for continuation (0 disables).
func (c ASRConfig) EffectiveIncompleteHoldMs() int {
	if c.IncompleteHoldMs != nil {
		if *c.IncompleteHoldMs <= 0 {
			return 0
		}
		return *c.IncompleteHoldMs
	}
	return DefaultIncompleteHoldMs
}

// EffectiveFollowUpMaxUtteranceDropMs returns the follow-up max-utterance chatter drop threshold in ms (0 disables).
func (c ASRConfig) EffectiveFollowUpMaxUtteranceDropMs() int {
	if c.FollowUpMaxUtteranceDropMs != nil {
		if *c.FollowUpMaxUtteranceDropMs <= 0 {
			return 0
		}
		return *c.FollowUpMaxUtteranceDropMs
	}
	return DefaultFollowUpMaxUtteranceDropMs
}

// EffectiveMaxClarifyExtends returns the max clarifying/fallback wake-window extensions allowed per kws wake.
func (c ASRConfig) EffectiveMaxClarifyExtends() int {
	if c.MaxClarifyExtends != nil {
		if *c.MaxClarifyExtends < 0 {
			return 0
		}
		return *c.MaxClarifyExtends
	}
	return DefaultMaxClarifyExtends
}

// EffectiveKwsPlaybackDrainMs returns the playback-drain suppression window after kws while playing.
func (c ASRConfig) EffectiveKwsPlaybackDrainMs() int {
	if c.KwsPlaybackDrainMs != nil {
		if *c.KwsPlaybackDrainMs < 0 {
			return 0
		}
		return *c.KwsPlaybackDrainMs
	}
	return DefaultKwsPlaybackDrainMs
}

// EffectiveAdaptiveNoiseMult returns the ambient RMS multiplier for adaptive silence/hold thresholding.
func (c ASRConfig) EffectiveAdaptiveNoiseMult() float64 {
	if c.AdaptiveNoiseMult != nil {
		if *c.AdaptiveNoiseMult < 1.0 {
			return 1.0
		}
		if *c.AdaptiveNoiseMult > 5.0 {
			return 5.0
		}
		return *c.AdaptiveNoiseMult
	}
	return DefaultAdaptiveNoiseMult
}

// EffectiveAdaptiveNoiseCap returns the ceiling for adaptive ambient noise floor thresholding.
func (c ASRConfig) EffectiveAdaptiveNoiseCap() float64 {
	if c.AdaptiveNoiseCap != nil {
		if *c.AdaptiveNoiseCap < 0.01 {
			return 0.01
		}
		if *c.AdaptiveNoiseCap > 0.2 {
			return 0.2
		}
		return *c.AdaptiveNoiseCap
	}
	return DefaultAdaptiveNoiseCap
}

// ShouldIgnoreFirmwareInstructions reports whether non-"asr" firmware instruction.log events
// should be dropped when ASR is enabled (defaults to true).
func (c ASRConfig) ShouldIgnoreFirmwareInstructions() bool {
	return c.IgnoreFirmwareInstructions == nil || *c.IgnoreFirmwareInstructions
}

// WeatherConfig configures the demo Weather plugin skill.
type WeatherConfig struct {
	Enabled     bool   `yaml:"enabled" json:"enabled"`
	DefaultCity string `yaml:"default_city" json:"default_city"`
	TimeoutSec  int    `yaml:"timeout_sec" json:"timeout_sec"`
}

// InstructionDecision classifies how a recognized user utterance should be handled.
type InstructionDecision int

const (
	InstructionDecisionIgnore InstructionDecision = iota
	InstructionDecisionInterruptOnly
	InstructionDecisionExit
	InstructionDecisionCallAI
)

// AgentConfig configures the in-process Go Agent / CloudWeGo Eino kernel.
type AgentConfig struct {
	Enabled                   bool                `yaml:"enabled" json:"enabled"`
	MaxSteps                  int                 `yaml:"max_steps" json:"max_steps"`
	ToolFillerText            string              `yaml:"tool_filler_text" json:"tool_filler_text"`
	SearchProvider            string              `yaml:"search_provider" json:"search_provider"`
	SearchAPIKey              string              `yaml:"search_api_key,omitempty" json:"search_api_key,omitempty"`
	SearxngURL                string              `yaml:"searxng_url,omitempty" json:"searxng_url,omitempty"`
	EnableMusicTool           bool                `yaml:"enable_music_tool" json:"enable_music_tool"`
	EnableWeatherTool         *bool               `yaml:"enable_weather_tool,omitempty" json:"enable_weather_tool,omitempty"`
	EnableMemoryTool          bool                `yaml:"enable_memory_tool" json:"enable_memory_tool"`
	EnableReminderTool        bool                `yaml:"enable_reminder_tool" json:"enable_reminder_tool"`
	EnableWebTool             bool                `yaml:"enable_web_tool" json:"enable_web_tool"`
	FallbackBaseURL           string              `yaml:"fallback_base_url,omitempty" json:"fallback_base_url,omitempty"`
	FallbackAPIKey            string              `yaml:"fallback_api_key,omitempty" json:"fallback_api_key,omitempty"`
	FallbackModel             string              `yaml:"fallback_model,omitempty" json:"fallback_model,omitempty"`
	FallbackTimeoutSec        int                 `yaml:"fallback_timeout_sec,omitempty" json:"fallback_timeout_sec,omitempty"`
	VoiceMaxTokens            *int                `yaml:"voice_max_tokens,omitempty" json:"voice_max_tokens,omitempty"`
	FailoverCooldownSec       *int                `yaml:"failover_cooldown_sec,omitempty" json:"failover_cooldown_sec,omitempty"`
	MaxFullTools              *int                `yaml:"max_full_tools,omitempty" json:"max_full_tools,omitempty"`
	CompactMaxMessages        *int                `yaml:"compact_max_messages,omitempty" json:"compact_max_messages,omitempty"`
	CompactMaxChars           *int                `yaml:"compact_max_chars,omitempty" json:"compact_max_chars,omitempty"`
	SlowWaitCueMs             *int                `yaml:"slow_wait_cue_ms,omitempty" json:"slow_wait_cue_ms,omitempty"`
	MusicResumeWindowSec      *int                `yaml:"music_resume_window_sec,omitempty" json:"music_resume_window_sec,omitempty"`
	CoTLeakFallback           string              `yaml:"cot_leak_fallback,omitempty" json:"cot_leak_fallback,omitempty"`
	UngroundedPromiseFallback string              `yaml:"ungrounded_promise_fallback,omitempty" json:"ungrounded_promise_fallback,omitempty"`
	ReflexCommands            map[string][]string `yaml:"reflex_commands,omitempty" json:"reflex_commands,omitempty"`
}

func (c AgentConfig) ShouldEnableWeatherTool() bool {
	return c.EnableWeatherTool == nil || *c.EnableWeatherTool
}

func (c AgentConfig) EffectiveVoiceMaxTokens() int {
	if c.VoiceMaxTokens != nil && *c.VoiceMaxTokens > 0 {
		return *c.VoiceMaxTokens
	}
	return DefaultVoiceMaxTokens
}

func (c AgentConfig) EffectiveFailoverCooldownSec() int {
	if c.FailoverCooldownSec != nil && *c.FailoverCooldownSec > 0 {
		return *c.FailoverCooldownSec
	}
	return DefaultFailoverCooldownSec
}

func (c AgentConfig) EffectiveMaxFullTools() int {
	if c.MaxFullTools != nil && *c.MaxFullTools > 0 {
		return *c.MaxFullTools
	}
	return DefaultMaxFullTools
}

func (c AgentConfig) EffectiveCompactMaxMessages() int {
	if c.CompactMaxMessages != nil && *c.CompactMaxMessages > 0 {
		return *c.CompactMaxMessages
	}
	return DefaultCompactMaxMessages
}

func (c AgentConfig) EffectiveCompactMaxChars() int {
	if c.CompactMaxChars != nil && *c.CompactMaxChars > 0 {
		return *c.CompactMaxChars
	}
	return DefaultCompactMaxChars
}

func (c AgentConfig) EffectiveSlowWaitCueMs() int {
	if c.SlowWaitCueMs != nil {
		if *c.SlowWaitCueMs <= 0 {
			return 0
		}
		return *c.SlowWaitCueMs
	}
	return DefaultSlowWaitCueMs
}

func (c AgentConfig) EffectiveMusicResumeWindowSec() int {
	if c.MusicResumeWindowSec != nil {
		if *c.MusicResumeWindowSec <= 0 {
			return 0
		}
		return *c.MusicResumeWindowSec
	}
	return DefaultMusicResumeWindowSec
}

func (c AgentConfig) EffectiveCoTLeakFallback(def string) string {
	if s := strings.TrimSpace(c.CoTLeakFallback); s != "" {
		return s
	}
	return def
}

func (c AgentConfig) EffectiveUngroundedPromiseFallback(def string) string {
	if s := strings.TrimSpace(c.UngroundedPromiseFallback); s != "" {
		return s
	}
	return def
}

// EffectiveReflexCommands returns normalized reflex phrase lists per canonical action,
// falling back to DefaultReflexCommands for any missing or empty action list.
func (c AgentConfig) EffectiveReflexCommands() map[string][]string {
	out := make(map[string][]string, len(ReflexActionOrder))
	for _, action := range ReflexActionOrder {
		var raw []string
		if c.ReflexCommands != nil {
			raw = c.ReflexCommands[action]
		}
		out[action] = NormalizeWordList(raw, DefaultReflexCommands[action])
	}
	return out
}

// LookupReflexAction returns the canonical action matching a normalized utterance string.
func (c AgentConfig) LookupReflexAction(norm string) (string, bool) {
	if norm == "" {
		return "", false
	}
	eff := c.EffectiveReflexCommands()
	for _, action := range ReflexActionOrder {
		for _, phrase := range eff[action] {
			if normalizeCommandText(phrase) == norm {
				return action, true
			}
		}
	}
	return "", false
}

// TTSConfig configures an OpenAI-compatible streaming 24kHz mono PCM TTS endpoint (e.g. Fold6 GPU Kokoro).
// Mode:
//   - "local" (or empty default): prefer local PCM TTS, falling back to native tts_play.sh on error;
//   - "offline_only": use native XiaoAI tts_play.sh normally, switching to local PCM TTS only when offline or native TTS fails.
type TTSConfig struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	Mode       string `yaml:"mode,omitempty" json:"mode,omitempty"`
	Endpoint   string `yaml:"endpoint" json:"endpoint"`
	Model      string `yaml:"model" json:"model"`
	Voice      string `yaml:"voice" json:"voice"`
	Language   string `yaml:"language" json:"language"`
	APIKey     string `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	TimeoutSec int    `yaml:"timeout_sec" json:"timeout_sec"`
}

// Config is the root server YAML configuration, adapted from .refs/open-xiaoai/apps/chat/config.go.
type Config struct {
	Server         ServerConfig      `yaml:"server"`
	Auth           AuthConfig        `yaml:"auth"`
	Proxy          string            `yaml:"proxy,omitempty"`
	LLM            LLMConfig         `yaml:"llm"`
	Agent          AgentConfig       `yaml:"agent"`
	Memory         MemoryConfig      `yaml:"memory"`
	Admin          AdminConfig       `yaml:"admin"`
	ASR            ASRConfig         `yaml:"asr"`
	TTS            TTSConfig         `yaml:"tts"`
	Weather        WeatherConfig     `yaml:"weather"`
	Music          music.MusicConfig `yaml:"music"`
	Prompt         PromptConfig      `yaml:"prompt"`
	Context        ContextConfig     `yaml:"context"`
	Interrupt      InterruptConfig   `yaml:"interrupt"`
	CallAIKeywords []string          `yaml:"call_ai_keywords"`
	CustomReplies  []CustomReply     `yaml:"custom_replies"`
	Greeting       string            `yaml:"greeting"`
	ErrorMessage   string            `yaml:"error_message"`
	ReplyPrefix    string            `yaml:"reply_prefix"`
}

var defaultInterruptKeywords = []string{"闭嘴", "停止", "暂停", "停一下", "不要说了", "别说了"}
var defaultExitKeywords = []string{"退出", "退出对话", "结束对话", "退下", "退下吧", "再见", "拜拜", "关机", "没事了", "不用了", "休息吧"}

// DefaultConfig returns a Config populated with sensible defaults.
func DefaultConfig() *Config {
	cfg := &Config{
		Server: ServerConfig{
			Host: "0.0.0.0",
			Port: 4399,
		},
		LLM: LLMConfig{
			Provider: "deepseek",
		},
		Agent: AgentConfig{
			Enabled:            false,
			MaxSteps:           4,
			ToolFillerText:     "稍等，我查一下。",
			SearchProvider:     "auto",
			EnableMusicTool:    true,
			EnableMemoryTool:   true,
			EnableReminderTool: true,
			EnableWebTool:      true,
		},
		Memory: MemoryConfig{
			Enabled:          true,
			DBPath:           "data/yinxiang.db",
			FactsMaxInPrompt: 20,
		},
		Admin: AdminConfig{
			Enabled: true,
		},
		ASR: ASRConfig{
			Enabled:             false,
			BaseURL:             "http://192.168.5.48:18090",
			Model:               "sensevoice",
			Language:            "zh",
			TimeoutSec:          15,
			AutoStartRecord:     true,
			RMSThreshold:        0.015,
			SilenceMs:           750,
			MinSpeechMs:         250,
			MaxUtteranceMs:      15000,
			PreRollMs:           280,
			SampleRate:          16000,
			SpeakerID:           "default",
			WakeWindowSec:       0,
			KwsSuppressMs:       600,
			BargeInEnabled:      false,
			BargeInRMSThreshold: 0.06,
			BargeInMinSpeechMs:  240,
			WakePromptEchoes:    append([]string(nil), DefaultWakePromptEchoes...),
			WakePrefixTokens:    append([]string(nil), DefaultWakePrefixTokens...),
			NearWakePrefixes:    append([]string(nil), DefaultNearWakePrefixes...),
			PromptVerbPrefixes:  append([]string(nil), DefaultPromptVerbPrefixes...),
			IncompletePhrases:   append([]string(nil), DefaultIncompletePhrases...),
		},
		TTS: TTSConfig{
			Enabled:    false,
			Mode:       "local",
			Endpoint:   "http://127.0.0.1:18091/v1/audio/speech",
			Model:      "kokoro",
			Voice:      "zf_xiaobei",
			Language:   "zh",
			TimeoutSec: 15,
		},
		Weather: WeatherConfig{
			Enabled:     true,
			DefaultCity: "北京",
			TimeoutSec:  8,
		},
		Prompt: PromptConfig{
			System:     "你是小智，一个聪明、亲切的家用智能音箱语音助手（不要自称小爱或小爱同学）。请用简洁自然的口语化中文回答用户问题。",
			InjectTime: true,
			Timezone:   "Asia/Shanghai",
		},
		Context: ContextConfig{
			HistoryMaxLength: 10,
		},
		Interrupt: InterruptConfig{
			Keywords:     append([]string(nil), defaultInterruptKeywords...),
			ExitKeywords: append([]string(nil), defaultExitKeywords...),
			ExitReply:    "好的，有需要再叫我",
			MatchMode:    "prefix",
			KwsInterrupt: true,
		},
		CallAIKeywords: []string{"请", "你"},
		Greeting:       "已连接",
		ErrorMessage:   "出错了，请稍后再试吧！",
		ReplyPrefix:    "AI回复",
	}
	cfg.Music.ApplyDefaults()
	return cfg
}

// LoadConfig reads and parses a YAML configuration file on top of DefaultConfig.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return LoadConfigFromBytes(data)
}

// LoadConfigFromBytes parses YAML bytes on top of DefaultConfig.
func LoadConfigFromBytes(data []byte) (*Config, error) {
	cfg := DefaultConfig()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Server.Host == "" {
		cfg.Server.Host = "0.0.0.0"
	}
	if cfg.Server.Port == 0 {
		cfg.Server.Port = 4399
	}
	if cfg.Memory.DBPath == "" {
		cfg.Memory.DBPath = "data/yinxiang.db"
	}
	if cfg.Memory.FactsMaxInPrompt <= 0 {
		cfg.Memory.FactsMaxInPrompt = 20
	}
	if cfg.ASR.Model == "" {
		cfg.ASR.Model = "sensevoice"
	}
	if cfg.ASR.Language == "" {
		cfg.ASR.Language = "zh"
	}
	if cfg.ASR.TimeoutSec <= 0 {
		cfg.ASR.TimeoutSec = 15
	}
	if cfg.ASR.RMSThreshold <= 0 {
		cfg.ASR.RMSThreshold = 0.015
	}
	if cfg.ASR.SilenceMs <= 0 {
		cfg.ASR.SilenceMs = 750
	}
	if cfg.ASR.MinSpeechMs <= 0 {
		cfg.ASR.MinSpeechMs = 250
	}
	if cfg.ASR.MaxUtteranceMs <= 0 {
		cfg.ASR.MaxUtteranceMs = 15000
	}
	if cfg.ASR.PreRollMs < 0 {
		cfg.ASR.PreRollMs = 280
	}
	if cfg.TTS.Model == "" {
		cfg.TTS.Model = "kokoro"
	}
	if cfg.TTS.Voice == "" {
		cfg.TTS.Voice = "zf_xiaobei"
	}
	if cfg.TTS.Language == "" {
		cfg.TTS.Language = "zh"
	}
	if cfg.TTS.TimeoutSec <= 0 {
		cfg.TTS.TimeoutSec = 15
	}
	if cfg.Agent.MaxSteps <= 0 {
		cfg.Agent.MaxSteps = 4
	}
	if cfg.Agent.SearchProvider == "" {
		cfg.Agent.SearchProvider = "auto"
	}
	if cfg.ASR.SampleRate <= 0 {
		cfg.ASR.SampleRate = 16000
	}
	if cfg.ASR.SpeakerID == "" {
		cfg.ASR.SpeakerID = "default"
	}
	if cfg.ASR.KwsSuppressMs < 0 {
		cfg.ASR.KwsSuppressMs = 600
	}
	if cfg.ASR.BargeInRMSThreshold <= 0 {
		cfg.ASR.BargeInRMSThreshold = 0.06
	}
	if cfg.ASR.BargeInMinSpeechMs <= 0 {
		cfg.ASR.BargeInMinSpeechMs = 240
	}
	cfg.ASR.ApplyWakeWordDefaults()
	if cfg.Weather.DefaultCity == "" {
		cfg.Weather.DefaultCity = "北京"
	}
	if cfg.Weather.TimeoutSec <= 0 {
		cfg.Weather.TimeoutSec = 8
	}
	cfg.Music.ApplyDefaults()
	return cfg, nil
}

// ShouldCallAI reports whether text matches call_ai_keywords.
func (c *Config) ShouldCallAI(text string) bool {
	return c.CallAIKeyword(text) != ""
}

// CallAIKeyword returns the matched call-AI prefix, "*" if CallAIKeywords is empty, or "".
func (c *Config) CallAIKeyword(text string) string {
	if len(c.CallAIKeywords) == 0 {
		return "*"
	}
	for _, kw := range c.CallAIKeywords {
		if kw != "" && strings.HasPrefix(text, kw) {
			return kw
		}
	}
	return ""
}

// DecideInstruction evaluates custom replies, exit keywords, call_ai_keywords, and interrupt keywords in order.
// Exit keywords take precedence over call_ai_keywords and interrupt keywords.
// When call_ai_keywords is empty, interrupt keywords take precedence over the wildcard AI match.
func (c *Config) DecideInstruction(text string) (InstructionDecision, string) {
	if c.HasCustomReply(text) {
		return InstructionDecisionCallAI, "custom_reply"
	}
	if kw := c.ExitKeyword(text); kw != "" {
		return InstructionDecisionExit, kw
	}
	if len(c.CallAIKeywords) > 0 {
		if kw := c.CallAIKeyword(text); kw != "" {
			return InstructionDecisionCallAI, kw
		}
		if kw := c.InterruptKeyword(text); kw != "" {
			return InstructionDecisionInterruptOnly, kw
		}
		return InstructionDecisionIgnore, ""
	}
	if kw := c.InterruptKeyword(text); kw != "" {
		return InstructionDecisionInterruptOnly, kw
	}
	return InstructionDecisionCallAI, "*"
}

func normalizeCommandText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ExitKeyword returns the matched duplex exit command keyword, or "".
// Exact matches always hit; short phrases (<= 8 runes) match prefix/suffix to allow natural endings
// such as "退下吧" / "关机吧" / "好的再见" without false-triggering on long questions.
func (c *Config) ExitKeyword(userText string) string {
	if len(c.Interrupt.ExitKeywords) == 0 {
		return ""
	}
	norm := normalizeCommandText(userText)
	if norm == "" {
		return ""
	}
	runeLen := utf8.RuneCountInString(norm)
	for _, kw := range c.Interrupt.ExitKeywords {
		nkw := normalizeCommandText(kw)
		if nkw == "" {
			continue
		}
		if norm == nkw {
			return kw
		}
		if runeLen <= 8 && (strings.HasPrefix(norm, nkw) || strings.HasSuffix(norm, nkw)) {
			return kw
		}
	}
	return ""
}

// HasCustomReply reports whether text exactly matches a configured CustomReply.
func (c *Config) HasCustomReply(text string) bool {
	for _, r := range c.CustomReplies {
		if r.Match == text {
			return true
		}
	}
	return false
}

// ShouldStopTTSBeforeHandling reports whether handling should wait synchronously for stop_tts.
func (c *Config) ShouldStopTTSBeforeHandling(text string) bool {
	return c.HasCustomReply(text)
}

// ShouldInterrupt reports whether text matches any interrupt or call-AI keyword.
func (c *Config) ShouldInterrupt(userText string) bool {
	return c.InterruptKeyword(userText) != ""
}

// InterruptKeyword returns the matched keyword from interrupt.keywords or call_ai_keywords.
func (c *Config) InterruptKeyword(userText string) string {
	keywords := make([]string, 0, len(c.Interrupt.Keywords)+len(c.CallAIKeywords))
	keywords = append(keywords, c.Interrupt.Keywords...)
	keywords = append(keywords, c.CallAIKeywords...)
	if len(keywords) == 0 {
		return ""
	}
	text := strings.TrimSpace(userText)
	if text == "" {
		return ""
	}
	mode := strings.ToLower(c.Interrupt.MatchMode)
	if mode == "" {
		mode = "prefix"
	}
	for _, kw := range keywords {
		kw = strings.TrimSpace(kw)
		if kw == "" {
			continue
		}
		switch mode {
		case "exact":
			if text == kw {
				return kw
			}
		case "contains":
			if strings.Contains(text, kw) {
				return kw
			}
		default:
			if strings.HasPrefix(text, kw) {
				return kw
			}
		}
	}
	return ""
}

// ReloadResult describes the outcome of applying a new Config.
type ReloadResult struct {
	RestartRequired bool
	HooksApplied    int
}

// ReloadHook is called during Apply with old and new configs.
// Returning an error aborts the reload and triggers rollback of previously applied hooks.
type ReloadHook func(oldCfg, newCfg *Config) error

// ConfigRequiresRestart reports whether changing from oldCfg to newCfg requires restarting the listener.
func ConfigRequiresRestart(oldCfg, newCfg *Config) bool {
	if oldCfg == nil || newCfg == nil {
		return false
	}
	return oldCfg.Server != newCfg.Server ||
		oldCfg.Proxy != newCfg.Proxy ||
		oldCfg.LLM != newCfg.LLM ||
		oldCfg.Memory != newCfg.Memory ||
		oldCfg.Admin != newCfg.Admin
}

// ConfigManager owns the live Config with atomic hot-reload, hook rollback, and file polling.
// Adapted from .refs/open-xiaoai/apps/chat/runtime.go.
type ConfigManager struct {
	mu       sync.RWMutex
	reloadMu sync.Mutex

	path   string
	config *Config
	hooks  []ReloadHook

	lastModTime time.Time
	lastSize    int64
}

// NewConfigManager initializes a ConfigManager with path and initial config.
func NewConfigManager(path string, cfg *Config) *ConfigManager {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	m := &ConfigManager{
		path:   path,
		config: cfg,
	}
	if path != "" {
		if info, err := os.Stat(path); err == nil {
			m.lastModTime = info.ModTime()
			m.lastSize = info.Size()
		}
	}
	return m
}

// Path returns the backing config file path (may be empty for in-memory configs).
func (m *ConfigManager) Path() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.path
}

// Config returns the currently active Config snapshot.
func (m *ConfigManager) Config() *Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.config
}

// OnReload registers a hook invoked whenever Apply runs.
func (m *ConfigManager) OnReload(hook ReloadHook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hooks = append(m.hooks, hook)
}

// Apply atomically replaces the active config and runs all registered reload hooks.
// If any hook returns an error, previously applied hooks are rolled back best-effort
// and the old config remains active.
func (m *ConfigManager) Apply(newCfg *Config) (ReloadResult, error) {
	if newCfg == nil {
		return ReloadResult{}, fmt.Errorf("config cannot be nil")
	}

	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	m.mu.RLock()
	oldCfg := m.config
	hooks := append([]ReloadHook(nil), m.hooks...)
	m.mu.RUnlock()

	applied := 0
	for _, hook := range hooks {
		if err := hook(oldCfg, newCfg); err != nil {
			for i := applied - 1; i >= 0; i-- {
				_ = hooks[i](newCfg, oldCfg)
			}
			return ReloadResult{
				RestartRequired: ConfigRequiresRestart(oldCfg, newCfg),
				HooksApplied:    0,
			}, err
		}
		applied++
	}

	m.mu.Lock()
	m.config = newCfg
	m.mu.Unlock()

	return ReloadResult{
		RestartRequired: ConfigRequiresRestart(oldCfg, newCfg),
		HooksApplied:    applied,
	}, nil
}

// ReloadFromFile re-reads the configured file and applies it via Apply.
func (m *ConfigManager) ReloadFromFile() (ReloadResult, error) {
	path := m.Path()
	if path == "" {
		return ReloadResult{}, fmt.Errorf("config path is empty")
	}
	info, err := os.Stat(path)
	if err != nil {
		return ReloadResult{}, fmt.Errorf("stat config: %w", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		return ReloadResult{}, err
	}
	res, err := m.Apply(cfg)
	if err != nil {
		return res, err
	}
	m.mu.Lock()
	m.lastModTime = info.ModTime()
	m.lastSize = info.Size()
	m.mu.Unlock()
	return res, nil
}

// SyncFileStat records the backing config file's current mtime and size so WatchFile does not
// trigger a redundant reload immediately after an in-process write (e.g. from /admin/api/config).
func (m *ConfigManager) SyncFileStat() error {
	path := m.Path()
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.lastModTime = info.ModTime()
	m.lastSize = info.Size()
	m.mu.Unlock()
	return nil
}

// WatchFile polls the backing config file at interval and hot-reloads on mtime/size changes.
// Returns when ctx is cancelled.
func (m *ConfigManager) WatchFile(ctx context.Context, interval time.Duration) {
	if m.Path() == "" {
		return
	}
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			info, err := os.Stat(m.Path())
			if err != nil {
				continue
			}
			m.mu.RLock()
			unchanged := info.ModTime().Equal(m.lastModTime) && info.Size() == m.lastSize
			m.mu.RUnlock()
			if unchanged {
				continue
			}
			res, err := m.ReloadFromFile()
			if err != nil {
				// Record the failed stat so a broken file isn't spammed every tick; retry on next edit.
				m.mu.Lock()
				m.lastModTime = info.ModTime()
				m.lastSize = info.Size()
				m.mu.Unlock()
				log.Printf("⚠️ config hot-reload failed (kept previous config): %v", err)
				continue
			}
			if res.RestartRequired {
				log.Printf("♻️ config hot-reloaded (hooks=%d); server/proxy/llm changes may require restart", res.HooksApplied)
			} else {
				log.Printf("♻️ config hot-reloaded (hooks=%d)", res.HooksApplied)
			}
		}
	}
}
