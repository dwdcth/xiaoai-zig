package skill

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/httpx"
)

const (
	maxASRResponseBytes  = 1 << 20 // 1 MiB
	maxASRPoolBufBytes   = 2 << 20 // 2 MiB cap before returning pooled multipart buffers
	asrQueueDepth        = 4
)

var asrMultipartPool = sync.Pool{
	New: func() any { return bytes.NewBuffer(make([]byte, 0, 256<<10)) },
}

type pcmRing struct {
	buf  []byte
	pos  int
	full bool
}

func (r *pcmRing) ensureCap(n int) {
	if n <= 0 {
		r.buf = nil
		r.pos = 0
		r.full = false
		return
	}
	if len(r.buf) != n {
		r.buf = make([]byte, n)
		r.pos = 0
		r.full = false
	}
}

func (r *pcmRing) write(p []byte) {
	capN := len(r.buf)
	if capN == 0 || len(p) == 0 {
		return
	}
	if len(p) >= capN {
		copy(r.buf, p[len(p)-capN:])
		r.pos = 0
		r.full = true
		return
	}
	first := copy(r.buf[r.pos:], p)
	if first < len(p) {
		r.pos = copy(r.buf, p[first:])
		r.full = true
	} else {
		r.pos += first
		if r.pos == capN {
			r.pos = 0
			r.full = true
		}
	}
}

func (r *pcmRing) dumpTo(dst []byte) []byte {
	if len(r.buf) == 0 {
		return dst
	}
	if !r.full {
		return append(dst, r.buf[:r.pos]...)
	}
	dst = append(dst, r.buf[r.pos:]...)
	return append(dst, r.buf[:r.pos]...)
}

func (r *pcmRing) reset() {
	r.pos = 0
	r.full = false
}

// EventDispatcher forwards synthesized instruction events back into the skill Router.
type EventDispatcher func(ctx context.Context, sess *device.Session, event gateway.Event) error

// BargeInHandler interrupts an active AI reply when the user starts speaking over it.
type BargeInHandler func(sess *device.Session)

type asrJob struct {
	sess            *device.Session
	pcm             []byte
	cfg             gateway.ASRConfig
	speakerID       string
	peakRMS         float64
	inFollowUp      bool
	hitMaxUtterance bool
}

type finishResult struct {
	emit               []byte
	speakerID          string
	peakRMS            float64
	inFollowUp         bool
	hitMaxUtterance    bool
	carriedShortSpeech bool
	droppedSpeechMs    int
	droppedTotalMs     int
}

type wakeWordRules struct {
	echoSet            map[string]struct{}
	incompleteSet      map[string]struct{}
	wakePrefixTokens   []string
	nearWakeUnits      []string
	promptVerbPrefixes []string
}

type pendingIncompleteUtterance struct {
	seq        uint64
	text       string
	speakerID  string
	isFollowUp bool
	sess       *device.Session
	createdAt  time.Time
	deadline   time.Time
	timer      *time.Timer
}

func sortByRuneLenDesc(in []string) []string {
	out := append([]string(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		return utf8.RuneCountInString(out[i]) > utf8.RuneCountInString(out[j])
	})
	return out
}

func compileWakeWordRules(cfg gateway.ASRConfig) wakeWordRules {
	echoList := gateway.NormalizeWordList(cfg.WakePromptEchoes, gateway.DefaultWakePromptEchoes)
	echoSet := make(map[string]struct{}, len(echoList))
	for _, w := range echoList {
		if core := stripPunctAndSpace(w); core != "" {
			echoSet[core] = struct{}{}
		}
	}
	incList := gateway.NormalizeWordList(cfg.IncompletePhrases, gateway.DefaultIncompletePhrases)
	incSet := make(map[string]struct{}, len(incList))
	for _, w := range incList {
		if core := stripPunctAndSpace(w); core != "" {
			incSet[core] = struct{}{}
		}
	}
	return wakeWordRules{
		echoSet:            echoSet,
		incompleteSet:      incSet,
		wakePrefixTokens:   sortByRuneLenDesc(gateway.NormalizeWordList(cfg.WakePrefixTokens, gateway.DefaultWakePrefixTokens)),
		nearWakeUnits:      sortByRuneLenDesc(gateway.NormalizeWordList(cfg.NearWakePrefixes, gateway.DefaultNearWakePrefixes)),
		promptVerbPrefixes: sortByRuneLenDesc(gateway.NormalizeWordList(cfg.PromptVerbPrefixes, gateway.DefaultPromptVerbPrefixes)),
	}
}

var defaultWakeWordRules = compileWakeWordRules(gateway.ASRConfig{})

// ASRSkill consumes binary "record" PCM streams from the speaker, segments utterances
// with a lightweight energy VAD (plus pre-roll buffer), calls an OpenAI-compatible
// POST /v1/audio/transcriptions endpoint (e.g. audio.cpp SenseVoice-Small on fold6-debian),
// and dispatches final SpeechRecognizer instruction events back into the Router.
type ASRSkill struct {
	mu           sync.RWMutex
	cfg          gateway.ASRConfig
	rules        wakeWordRules
	proxy        string
	httpClient *http.Client
	ownClient  bool
	dispatch     EventDispatcher
	onBargeIn    BargeInHandler
	isControlCmd func(string) bool
	nowFunc      func() time.Time

	vadMu           sync.Mutex
	inSpeech        bool
	inFollowUp      bool
	preRoll         pcmRing
	uttBuf          []byte
	speechMs        int
	silenceMs       int
	totalMs         int
	bargeInMs       int
	bargeInActive   bool
	lastBargeIn     time.Time
	lastKwsAt       time.Time
	peakRMS         float64
	noiseFloorRMS   float64
	ambientRMS      float64
	windowMaxRMS    float64
	activeSpeakerID   string
	wakeUntil         time.Time
	suppressExtend    bool
	clarifyExtendUsed int
	kwsUtteranceCount int
	lastSess          *device.Session
	suppressUntil   time.Time // wall-clock guard after wake prompt / KWS transition
	lastWarmupAt    time.Time
	carryBuf          []byte
	carrySpeechMs     int
	carryPeakRMS      float64
	carryAt           time.Time
	activeJobs        int
	nextPendingSeq    uint64
	pendingIncomplete *pendingIncompleteUtterance

	jobs   chan asrJob
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

const (
	warmupMinInterval     = 1500 * time.Millisecond
	warmupHTTPTimeout     = 2 * time.Second
	kwsPlayingGrace       = 3500 * time.Millisecond
	turn1CarryTTL         = 600 * time.Millisecond
	turn1CarryMinSpeechMs = 100
	turn1CarryMinPeakRMS  = 0.016
	turn1CarryMaxBytes        = 51200 // 1.6s @ 16kHz S16LE
	shortBlipSilenceMs        = 400
	danglingPrefixExtraHoldMs = 450
)

var asrMinJobTimeout = 10 * time.Second

// NewASRSkill creates an ASRSkill. Pass a nil client to construct one with proxy and ResponseHeaderTimeout.
func NewASRSkill(cfg gateway.ASRConfig, proxy string, client *http.Client) *ASRSkill {
	ncfg := normalizeASRConfig(cfg)
	s := &ASRSkill{
		cfg:           ncfg,
		rules:         compileWakeWordRules(ncfg),
		proxy:         proxy,
		httpClient:    client,
		ownClient:     client == nil,
		nowFunc:       time.Now,
		noiseFloorRMS: 0.006,
		ambientRMS:    0.006,
		jobs:          make(chan asrJob, asrQueueDepth),
	}
	if client == nil {
		if c, err := buildASRClient(s.cfg, proxy); err == nil {
			s.httpClient = c
		} else {
			log.Printf("⚠️ [asr] init http client failed: %v", err)
		}
	}
	return s
}

func normalizeASRConfig(cfg gateway.ASRConfig) gateway.ASRConfig {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.Model == "" {
		cfg.Model = "sensevoice"
	}
	if cfg.Language == "" {
		cfg.Language = "zh"
	}
	if cfg.TimeoutSec <= 0 {
		cfg.TimeoutSec = 15
	}
	if cfg.RMSThreshold <= 0 {
		cfg.RMSThreshold = 0.013
	}
	if cfg.SilenceMs <= 0 {
		cfg.SilenceMs = 750
	}
	if cfg.MinSpeechMs <= 0 {
		cfg.MinSpeechMs = 250
	}
	if cfg.MaxUtteranceMs <= 0 {
		cfg.MaxUtteranceMs = 8000
	}
	if cfg.PreRollMs < 0 {
		cfg.PreRollMs = 280
	}
	if cfg.SampleRate <= 0 {
		cfg.SampleRate = 16000
	}
	if cfg.SpeakerID == "" {
		cfg.SpeakerID = "default"
	}
	if cfg.KwsSuppressMs < 0 {
		cfg.KwsSuppressMs = 600
	}
	if cfg.BargeInRMSThreshold <= 0 {
		cfg.BargeInRMSThreshold = 0.06
	}
	if cfg.BargeInMinSpeechMs <= 0 {
		cfg.BargeInMinSpeechMs = 240
	}
	cfg.ApplyWakeWordDefaults()
	return cfg
}

func buildASRClient(cfg gateway.ASRConfig, proxy string) (*http.Client, error) {
	return httpx.NewClient(httpx.ClientOptions{
		Proxy:                 proxy,
		ResponseHeaderTimeout: time.Duration(cfg.TimeoutSec) * time.Second,
	})
}

// Name returns "asr".
func (s *ASRSkill) Name() string { return "asr" }

// Priority returns 5 so ASR observes playing/kws before domain skills without consuming them.
func (s *ASRSkill) Priority() int { return 5 }

// StreamTags restricts OnStream delivery strictly to "record" frames.
func (s *ASRSkill) StreamTags() []string { return []string{"record"} }

// SetDispatcher wires the callback used to inject transcribed instruction events into the Router.
func (s *ASRSkill) SetDispatcher(fn EventDispatcher) {
	s.mu.Lock()
	s.dispatch = fn
	s.mu.Unlock()
}

// SetBargeInHandler wires the callback fired when user speech exceeds barge-in thresholds during AI TTS playback.
func (s *ASRSkill) SetBargeInHandler(fn BargeInHandler) {
	s.mu.Lock()
	s.onBargeIn = fn
	s.mu.Unlock()
}

// SetControlChecker wires a predicate identifying interrupt/exit/music control commands
// that must never be suppressed by the follow-up low-energy hallucination filter.
func (s *ASRSkill) SetControlChecker(fn func(string) bool) {
	s.mu.Lock()
	s.isControlCmd = fn
	s.mu.Unlock()
}

const postTTSSuppressDuration = 900 * time.Millisecond

// ExtendWakeWindow resets buffered VAD state, suppresses post-TTS tail audio briefly,
// and extends the active conversation wake window after an AI reply finishes.
func (s *ASRSkill) ExtendWakeWindow() {
	s.mu.RLock()
	winSec := s.cfg.WakeWindowSec
	nowFn := s.nowFunc
	s.mu.RUnlock()
	now := time.Now()
	if nowFn != nil {
		now = nowFn()
	}
	s.vadMu.Lock()
	if s.suppressExtend {
		s.vadMu.Unlock()
		return
	}
	s.extendWakeWindowLocked(now, winSec)
	s.vadMu.Unlock()
}

// ExtendWakeWindowForClarify allows at most one clarifying/fallback wake-window extension
// per real kws wake on Turn 1. If already in a follow-up turn or already extended once for
// clarification/fallback, it closes the wake window immediately and returns false.
func (s *ASRSkill) ExtendWakeWindowForClarify(isFollowUp bool) bool {
	s.mu.RLock()
	winSec := s.cfg.WakeWindowSec
	maxClarify := s.cfg.EffectiveMaxClarifyExtends()
	nowFn := s.nowFunc
	s.mu.RUnlock()
	now := time.Now()
	if nowFn != nil {
		now = nowFn()
	}
	s.vadMu.Lock()
	if s.suppressExtend || s.inFollowUp || isFollowUp || s.clarifyExtendUsed >= maxClarify {
		s.closeWakeWindowLocked(now)
		s.vadMu.Unlock()
		log.Println("😴 [asr] wake window closed (clarify/fallback limit reached; waiting for wake word)")
		return false
	}
	s.clarifyExtendUsed++
	s.extendWakeWindowLocked(now, winSec)
	s.vadMu.Unlock()
	return true
}

func (s *ASRSkill) extendWakeWindowLocked(now time.Time, winSec int) {
	s.inSpeech = false
	s.inFollowUp = true
	s.preRoll.reset()
	s.uttBuf = s.uttBuf[:0]
	s.speechMs = 0
	s.silenceMs = 0
	s.totalMs = 0
	s.bargeInMs = 0
	s.bargeInActive = false
	s.peakRMS = 0
	s.windowMaxRMS = 0
	s.clearCarryLocked()
	s.clearPendingIncompleteLocked()
	until := now.Add(postTTSSuppressDuration)
	if until.After(s.suppressUntil) {
		s.suppressUntil = until
	}
	if winSec > 0 {
		s.wakeUntil = now.Add(time.Duration(winSec) * time.Second)
	}
}

func (s *ASRSkill) closeWakeWindowLocked(now time.Time) bool {
	wasOpen := !s.wakeUntil.IsZero() || !s.suppressExtend || s.inFollowUp || s.inSpeech
	s.wakeUntil = time.Time{}
	s.suppressExtend = true
	s.inSpeech = false
	s.inFollowUp = false
	s.preRoll.reset()
	s.uttBuf = s.uttBuf[:0]
	s.speechMs = 0
	s.silenceMs = 0
	s.totalMs = 0
	s.bargeInMs = 0
	s.bargeInActive = false
	s.peakRMS = 0
	s.windowMaxRMS = 0
	s.clearCarryLocked()
	s.clearPendingIncompleteLocked()
	until := now.Add(postTTSSuppressDuration)
	if until.After(s.suppressUntil) {
		s.suppressUntil = until
	}
	return wasOpen
}

// CloseWakeWindow immediately closes the active duplex wake window, clears buffered VAD state,
// and applies brief tail suppression so the speaker waits for the next wake word.
func (s *ASRSkill) CloseWakeWindow() {
	now := s.now()
	s.vadMu.Lock()
	wasOpen := s.closeWakeWindowLocked(now)
	s.vadMu.Unlock()
	if wasOpen {
		log.Println("😴 [asr] wake window closed (exited duplex mode; waiting for wake word)")
	}
}

func (s *ASRSkill) now() time.Time {
	s.mu.RLock()
	fn := s.nowFunc
	s.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// Start launches the single serialized transcription worker goroutine.
func (s *ASRSkill) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return nil
	}
	wctx, cancel := context.WithCancel(ctx)
	s.ctx = wctx
	s.cancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		for {
			select {
			case <-wctx.Done():
				return
			case job := <-s.jobs:
				s.processJob(wctx, job)
			}
		}
	}()
	return nil
}

// Shutdown stops the transcription worker and waits for any in-flight HTTP call to exit.
func (s *ASRSkill) Shutdown() error {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	client := s.httpClient
	own := s.ownClient
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	if own && client != nil {
		client.CloseIdleConnections()
	}
	s.clearSuppress()
	s.resetVAD()
	s.vadMu.Lock()
	s.clearPendingIncompleteLocked()
	s.vadMu.Unlock()
	return nil
}

// ReloadConfig hot-reloads ASR settings and rebuilds the HTTP client when timeout/proxy change.
func (s *ASRSkill) ReloadConfig(cfg *gateway.Config) error {
	if cfg == nil {
		return nil
	}
	next := normalizeASRConfig(cfg.ASR)
	s.mu.Lock()
	old := s.cfg
	oldProxy := s.proxy
	own := s.ownClient
	s.cfg = next
	s.rules = compileWakeWordRules(next)
	s.proxy = cfg.Proxy
	needClient := own && (s.httpClient == nil || old.TimeoutSec != next.TimeoutSec || oldProxy != cfg.Proxy)
	s.mu.Unlock()

	if needClient {
		client, err := buildASRClient(next, cfg.Proxy)
		if err != nil {
			return err
		}
		s.mu.Lock()
		prev := s.httpClient
		s.httpClient = client
		s.mu.Unlock()
		if prev != nil {
			prev.CloseIdleConnections()
		}
	}
	if !next.Enabled {
		s.clearSuppress()
		s.resetVAD()
	}
	return nil
}

// OnEvent never short-circuits other skills; it resets VAD state and manages the wake window on kws.
func (s *ASRSkill) OnEvent(_ context.Context, sess *device.Session, event gateway.Event) (bool, error) {
	switch event.Event {
	case "kws":
		s.mu.RLock()
		cfg := s.cfg
		s.mu.RUnlock()
		var kwsPayload struct {
			SpeakerID    string `json:"speaker_id"`
			SpeakerGroup string `json:"speaker_group"`
			WasPlaying   bool   `json:"was_playing"`
		}
		if event.Data != nil {
			_ = json.Unmarshal(*event.Data, &kwsPayload)
		}
		wasPlaying := kwsPayload.WasPlaying || (sess != nil && sess.Status() == "playing")
		effSuppressMs := cfg.KwsSuppressMs
		drainMs := cfg.EffectiveKwsPlaybackDrainMs()
		if wasPlaying && effSuppressMs < drainMs {
			effSuppressMs = drainMs
		}
		now := s.now()
		s.vadMu.Lock()
		if spk := strings.TrimSpace(kwsPayload.SpeakerID); spk != "" {
			s.activeSpeakerID = spk
		} else {
			s.activeSpeakerID = cfg.SpeakerID
		}
		s.inSpeech = false
		s.inFollowUp = false
		s.suppressExtend = false
		s.clarifyExtendUsed = 0
		s.kwsUtteranceCount = 0
		s.preRoll.reset()
		s.uttBuf = s.uttBuf[:0]
		s.speechMs = 0
		s.silenceMs = 0
		s.totalMs = 0
		s.bargeInMs = 0
		s.bargeInActive = false
		s.lastBargeIn = time.Time{}
		s.lastKwsAt = now
		s.peakRMS = 0
		s.windowMaxRMS = 0
		s.clearCarryLocked()
		s.clearPendingIncompleteLocked()
		if effSuppressMs > 0 {
			s.suppressUntil = now.Add(time.Duration(effSuppressMs) * time.Millisecond)
		} else {
			s.suppressUntil = time.Time{}
		}
		if cfg.WakeWindowSec > 0 {
			s.wakeUntil = now.Add(time.Duration(cfg.WakeWindowSec) * time.Second)
		}
		s.vadMu.Unlock()
		if cfg.WakeWindowSec > 0 {
			log.Printf("👂 [asr] wake window opened (%ds, suppress=%dms (playback_drain=%v), speaker=%s)", cfg.WakeWindowSec, effSuppressMs, wasPlaying, firstNonEmptyStr(kwsPayload.SpeakerID, cfg.SpeakerID))
		}
	case "playing":
		if event.Data != nil && strings.Contains(string(*event.Data), "Playing") {
			now := s.now()
			s.vadMu.Lock()
			recentlyBargedIn := s.bargeInActive || (!s.lastBargeIn.IsZero() && now.Sub(s.lastBargeIn) < 800*time.Millisecond)
			inKwsGrace := !s.lastKwsAt.IsZero() && now.Sub(s.lastKwsAt) < kwsPlayingGrace
			s.vadMu.Unlock()
			if !recentlyBargedIn && !inKwsGrace {
				s.resetVAD()
			}
		}
	}
	return false, nil
}

// Stop resets buffered audio when the speaker disconnects.
func (s *ASRSkill) Stop() {
	s.clearSuppress()
	s.resetVAD()
	s.vadMu.Lock()
	s.lastKwsAt = time.Time{}
	s.windowMaxRMS = 0
	s.clearPendingIncompleteLocked()
	s.vadMu.Unlock()
}

func (s *ASRSkill) clearSuppress() {
	s.vadMu.Lock()
	s.suppressUntil = time.Time{}
	s.vadMu.Unlock()
}

func (s *ASRSkill) resetVAD() {
	s.vadMu.Lock()
	s.inSpeech = false
	s.preRoll.reset()
	s.uttBuf = s.uttBuf[:0]
	s.speechMs = 0
	s.silenceMs = 0
	s.totalMs = 0
	s.bargeInMs = 0
	s.bargeInActive = false
	s.peakRMS = 0
	s.clearCarryLocked()
	s.vadMu.Unlock()
}

func (s *ASRSkill) clearCarryLocked() {
	s.carryBuf = s.carryBuf[:0]
	s.carrySpeechMs = 0
	s.carryPeakRMS = 0
	s.carryAt = time.Time{}
}

func (s *ASRSkill) clearPendingIncompleteLocked() {
	if s.pendingIncomplete != nil {
		if s.pendingIncomplete.timer != nil {
			s.pendingIncomplete.timer.Stop()
		}
		s.pendingIncomplete = nil
	}
}

func (s *ASRSkill) takePendingIncompleteLocked() *pendingIncompleteUtterance {
	p := s.pendingIncomplete
	if p != nil {
		if p.timer != nil {
			p.timer.Stop()
		}
		s.pendingIncomplete = nil
	}
	return p
}

func (s *ASRSkill) onIncompleteHoldTimeout(seq uint64) {
	now := s.now()
	s.vadMu.Lock()
	p := s.pendingIncomplete
	if p == nil || p.seq != seq {
		s.vadMu.Unlock()
		return
	}
	// If the user already started speaking the continuation or an ASR job is still transcribing,
	// defer flushing up to the safety deadline so we can coalesce instead of cutting them off.
	if (s.inSpeech || s.activeJobs > 0 || len(s.jobs) > 0) && now.Before(p.deadline) {
		p.timer = time.AfterFunc(200*time.Millisecond, func() {
			s.onIncompleteHoldTimeout(seq)
		})
		s.vadMu.Unlock()
		return
	}
	s.pendingIncomplete = nil
	s.kwsUtteranceCount++
	s.vadMu.Unlock()

	waitedMs := now.Sub(p.createdAt).Milliseconds()
	log.Printf("⏰ [asr] incomplete hold expired (%dms), dispatching %q (follow_up=%v)", waitedMs, p.text, p.isFollowUp)
	s.mu.RLock()
	dispatch := s.dispatch
	baseCtx := s.ctx
	s.mu.RUnlock()
	if dispatch == nil {
		return
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	} else if baseCtx.Err() != nil {
		return
	}
	ev := buildASRInstructionEvent(p.text, p.speakerID, p.isFollowUp)
	if err := dispatch(baseCtx, p.sess, ev); err != nil && baseCtx.Err() == nil {
		log.Printf("⚠️ [asr] dispatch held instruction failed: %v", err)
	}
}

func (s *ASRSkill) wakeRulesSnapshot() wakeWordRules {
	s.mu.RLock()
	r := s.rules
	s.mu.RUnlock()
	if len(r.echoSet) == 0 && len(r.wakePrefixTokens) == 0 {
		return defaultWakeWordRules
	}
	return r
}

func (s *ASRSkill) updateNoiseFloorLocked(rms float64) {
	if s.ambientRMS <= 0 {
		s.ambientRMS = 0.006
	}
	if rms < 0.055 {
		sample := math.Min(rms, 0.045)
		ambAlpha := 0.05
		if sample < s.ambientRMS {
			ambAlpha = 0.12
		}
		s.ambientRMS = s.ambientRMS*(1-ambAlpha) + sample*ambAlpha
		if s.ambientRMS < 0.0015 {
			s.ambientRMS = 0.0015
		} else if s.ambientRMS > 0.045 {
			s.ambientRMS = 0.045
		}
	}
	if rms >= 0.024 {
		return
	}
	if s.noiseFloorRMS <= 0 {
		s.noiseFloorRMS = 0.006
	}
	alpha := 0.04
	if rms < s.noiseFloorRMS {
		alpha = 0.15
	}
	s.noiseFloorRMS = s.noiseFloorRMS*(1-alpha) + rms*alpha
	if s.noiseFloorRMS < 0.0015 {
		s.noiseFloorRMS = 0.0015
	} else if s.noiseFloorRMS > 0.011 {
		s.noiseFloorRMS = 0.011
	}
}

func (s *ASRSkill) effectiveThresholdsLocked(cfg gateway.ASRConfig) (effOnsetThresh, effSilenceThresh float64) {
	amb := s.ambientRMS
	if amb <= 0 {
		amb = 0.006
	}
	effOnsetBase := cfg.RMSThreshold
	if s.inFollowUp {
		effOnsetBase = math.Max(0.019, cfg.RMSThreshold*1.45)
	}
	effOnsetThresh = math.Max(effOnsetBase, math.Min(0.055, amb*1.65))
	mult := cfg.EffectiveAdaptiveNoiseMult()
	capVal := cfg.EffectiveAdaptiveNoiseCap()
	effSilenceThresh = math.Max(cfg.RMSThreshold, math.Min(capVal, amb*mult))
	return effOnsetThresh, effSilenceThresh
}

func (s *ASRSkill) isHoldActiveLocked(cfg gateway.ASRConfig, rms float64) bool {
	floor := s.noiseFloorRMS
	if floor <= 0 {
		floor = 0.006
	}
	holdFloor := math.Max(cfg.RMSThreshold*cfg.EffectiveHoldRMSRatio(), floor*1.85)
	if amb := s.ambientRMS; amb > 0 {
		if elev := math.Min(cfg.EffectiveAdaptiveNoiseCap(), amb*cfg.EffectiveAdaptiveNoiseMult()); elev > cfg.RMSThreshold {
			holdFloor = math.Max(holdFloor, elev)
		}
	}
	if rms < holdFloor {
		return false
	}
	if s.speechMs >= 320 && s.peakRMS >= 0.028 {
		dropThresh := math.Min(0.012, math.Max(holdFloor, s.peakRMS*0.14))
		if rms < dropThresh {
			return false
		}
	}
	return true
}

func (s *ASRSkill) maybeFinishUtteranceLocked(cfg gateway.ASRConfig, rms float64, now time.Time) finishResult {
	minSpeech := cfg.MinSpeechMs
	if s.inFollowUp && minSpeech < 280 {
		minSpeech = 280
	}
	if s.bargeInActive && cfg.BargeInMinSpeechMs > 0 && cfg.BargeInMinSpeechMs < minSpeech {
		minSpeech = cfg.BargeInMinSpeechMs
	}
	// Optional fast-cut for clear utterances (>=650ms) once energy drops back near floor,
	// configurable via fast_cut_silence_ms (0 disables fast-cut and strictly honors silence_ms).
	// Also expire sub-min_speech echo/noise blips (e.g. 160ms "我在" echo) after shortBlipSilenceMs
	// so large silence_ms (e.g. 1050ms) never bridges a stale echo onto the user's real utterance.
	effectiveSilenceMs := cfg.SilenceMs
	if s.speechMs < minSpeech && shortBlipSilenceMs < effectiveSilenceMs {
		effectiveSilenceMs = shortBlipSilenceMs
	} else if fastCutMs := cfg.EffectiveFastCutSilenceMs(); fastCutMs > 0 &&
		s.speechMs >= 650 && s.peakRMS >= cfg.RMSThreshold*2.2 && rms < math.Max(0.011, math.Min(0.015, s.peakRMS*0.18)) {
		if fastCutMs < effectiveSilenceMs {
			effectiveSilenceMs = fastCutMs
		}
	}
	if s.silenceMs < effectiveSilenceMs && s.totalMs < cfg.MaxUtteranceMs {
		return finishResult{}
	}
	var res finishResult
	res.peakRMS = s.peakRMS
	res.inFollowUp = s.inFollowUp
	res.hitMaxUtterance = s.totalMs >= cfg.MaxUtteranceMs && s.silenceMs < effectiveSilenceMs
	if s.speechMs >= minSpeech {
		payload := s.uttBuf
		// Trim excess trailing silence while keeping enough tail decay for soft final syllables.
		keepTailMs := 160
		if cfg.SilenceMs >= 700 {
			keepTailMs = 240
		}
		if cfg.SilenceMs >= 320 && s.silenceMs > keepTailMs {
			trimMs := s.silenceMs - keepTailMs
			trimBytes := ((cfg.SampleRate * 2 * trimMs) / 1000) &^ 1
			minKeepBytes := ((cfg.SampleRate * 2 * 200) / 1000) &^ 1
			if len(payload)-trimBytes >= minKeepBytes {
				payload = payload[:len(payload)-trimBytes]
			}
		}
		res.emit = make([]byte, len(payload))
		copy(res.emit, payload)
		res.speakerID = firstNonEmptyStr(s.activeSpeakerID, cfg.SpeakerID)
		if cfg.WakeWindowSec > 0 {
			s.wakeUntil = now.Add(time.Duration(cfg.WakeWindowSec) * time.Second)
		}
	} else if s.speechMs > 0 {
		if !s.inFollowUp && !s.bargeInActive && s.speechMs >= turn1CarryMinSpeechMs && s.peakRMS >= turn1CarryMinPeakRMS {
			carry := s.uttBuf
			if cfg.SilenceMs >= 320 && s.silenceMs > 240 {
				trimMs := s.silenceMs - 240
				trimBytes := ((cfg.SampleRate * 2 * trimMs) / 1000) &^ 1
				if len(carry)-trimBytes >= ((cfg.SampleRate * 2 * 120) / 1000) {
					carry = carry[:len(carry)-trimBytes]
				}
			}
			if len(carry) > turn1CarryMaxBytes {
				carry = carry[len(carry)-turn1CarryMaxBytes:]
			}
			s.carryBuf = append(s.carryBuf[:0], carry...)
			s.carrySpeechMs = s.speechMs
			s.carryPeakRMS = s.peakRMS
			s.carryAt = now
			res.carriedShortSpeech = true
		}
		res.droppedSpeechMs = s.speechMs
		res.droppedTotalMs = s.totalMs
	}
	s.inSpeech = false
	s.preRoll.reset()
	s.uttBuf = s.uttBuf[:0]
	s.speechMs = 0
	s.silenceMs = 0
	s.totalMs = 0
	s.bargeInActive = false
	s.peakRMS = 0
	return res
}

func (s *ASRSkill) enqueueJob(job asrJob) {
	select {
	case s.jobs <- job:
	default:
		log.Printf("⚠️ [asr] queue full, dropping %dB utterance", len(job.pcm))
	}
}

func (s *ASRSkill) triggerWarmupAsync(cfg gateway.ASRConfig) {
	if cfg.BaseURL == "" {
		return
	}
	s.mu.RLock()
	client := s.httpClient
	baseCtx := s.ctx
	s.mu.RUnlock()
	if client == nil {
		return
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(baseCtx, warmupHTTPTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+"/warmup", nil)
		if err != nil {
			return
		}
		if cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
	}()
}

// OnStream feeds an incoming 16kHz mono S16LE "record" PCM chunk through the energy VAD.
func (s *ASRSkill) OnStream(_ context.Context, sess *device.Session, stream gateway.Stream) error {
	s.mu.RLock()
	cfg := s.cfg
	onBargeIn := s.onBargeIn
	s.mu.RUnlock()

	if !cfg.Enabled || cfg.BaseURL == "" || len(stream.Bytes) < 2 {
		return nil
	}

	pcm := stream.Bytes
	if len(pcm)%2 != 0 {
		pcm = pcm[:len(pcm)-1]
	}
	frameMs := int(int64(len(pcm)/2) * 1000 / int64(cfg.SampleRate))
	if frameMs <= 0 {
		frameMs = 1
	}
	rms := pcmRMS(pcm)
	onsetActive := rms >= cfg.RMSThreshold
	preRollBytes := (cfg.SampleRate * 2 * cfg.PreRollMs) / 1000
	now := s.now()

	aiSpeaking := sess != nil && sess.AISpeaking()
	if aiSpeaking {
		if !cfg.BargeInEnabled {
			s.resetVAD()
			return nil
		}
		var triggerBargeIn bool
		var triggerWarmup bool
		var res finishResult
		s.vadMu.Lock()
		s.lastSess = sess
		if !s.suppressUntil.IsZero() && now.Before(s.suppressUntil) {
			s.vadMu.Unlock()
			return nil
		}
		if s.inSpeech {
			s.uttBuf = append(s.uttBuf, pcm...)
			s.totalMs += frameMs
			if s.isHoldActiveLocked(cfg, rms) {
				s.speechMs += frameMs
				s.silenceMs = 0
				if rms > s.peakRMS {
					s.peakRMS = rms
				}
			} else {
				s.silenceMs += frameMs
			}
			res = s.maybeFinishUtteranceLocked(cfg, rms, now)
		} else {
			s.preRoll.ensureCap(preRollBytes)
			if rms >= cfg.BargeInRMSThreshold {
				s.bargeInMs += frameMs
				if s.bargeInMs >= cfg.BargeInMinSpeechMs {
					triggerBargeIn = true
					accSpeechMs := s.bargeInMs
					if frameMs > accSpeechMs {
						accSpeechMs = frameMs
					}
					s.bargeInMs = 0
					s.bargeInActive = true
					s.lastBargeIn = now
					s.inSpeech = true
					if s.lastWarmupAt.IsZero() || now.Sub(s.lastWarmupAt) >= warmupMinInterval {
						s.lastWarmupAt = now
						triggerWarmup = true
					}
					s.uttBuf = s.preRoll.dumpTo(s.uttBuf[:0])
					s.uttBuf = append(s.uttBuf, pcm...)
					s.preRoll.reset()
					s.speechMs = accSpeechMs
					s.silenceMs = 0
					s.peakRMS = rms
					s.totalMs = (len(s.uttBuf) / 2) * 1000 / cfg.SampleRate
					if cfg.WakeWindowSec > 0 {
						s.wakeUntil = now.Add(time.Duration(cfg.WakeWindowSec) * time.Second)
					}
				} else if preRollBytes > 0 {
					s.preRoll.write(pcm)
				}
			} else {
				s.bargeInMs = 0
				if preRollBytes > 0 {
					s.preRoll.write(pcm)
				}
			}
		}
		s.vadMu.Unlock()
		if triggerWarmup {
			s.triggerWarmupAsync(cfg)
		}
		if triggerBargeIn {
			log.Printf("⚡ [asr] barge-in triggered (rms=%.3f)", rms)
			if onBargeIn != nil {
				go onBargeIn(sess)
			}
		}
		if len(res.emit) > 0 {
			s.enqueueJob(asrJob{sess: sess, pcm: res.emit, cfg: cfg, speakerID: res.speakerID, peakRMS: res.peakRMS, inFollowUp: res.inFollowUp, hitMaxUtterance: res.hitMaxUtterance})
		} else if res.droppedSpeechMs > 0 {
			log.Printf("🔇 [asr] dropped short speech (speech=%dms < %dms, total=%dms, peak_rms=%.3f)", res.droppedSpeechMs, cfg.MinSpeechMs, res.droppedTotalMs, res.peakRMS)
		}
		return nil
	}

	// Suppress self-echo while music playback is active (non-AI TTS), except while completing a barge-in
	// utterance or within the 3.5s grace window right after local KWS wake (protects against stale Playing status).
	if sess != nil && sess.Status() == "playing" {
		s.vadMu.Lock()
		keepBargeIn := s.bargeInActive ||
			(!s.lastBargeIn.IsZero() && now.Sub(s.lastBargeIn) < 800*time.Millisecond) ||
			(!s.lastKwsAt.IsZero() && now.Sub(s.lastKwsAt) < kwsPlayingGrace)
		s.vadMu.Unlock()
		if !keepBargeIn {
			s.resetVAD()
			return nil
		}
	}

	var res finishResult
	var triggerWarmup bool

	s.vadMu.Lock()
	s.lastSess = sess
	s.bargeInMs = 0
	s.preRoll.ensureCap(preRollBytes)
	if !s.suppressUntil.IsZero() && now.Before(s.suppressUntil) {
		s.vadMu.Unlock()
		return nil
	}
	if !s.wakeUntil.IsZero() && rms > s.windowMaxRMS {
		s.windowMaxRMS = rms
	}
	if !s.inSpeech {
		s.updateNoiseFloorLocked(rms)
		effOnsetThresh, _ := s.effectiveThresholdsLocked(cfg)
		if cfg.WakeWindowSec > 0 && now.After(s.wakeUntil) {
			wakeExpired := !s.wakeUntil.IsZero()
			expiredMaxRMS := s.windowMaxRMS
			if wakeExpired {
				s.wakeUntil = time.Time{}
				s.windowMaxRMS = 0
			}
			if preRollBytes > 0 {
				s.preRoll.write(pcm)
			}
			s.vadMu.Unlock()
			if wakeExpired {
				log.Printf("😴 [asr] wake window expired (max_rms=%.4f, threshold=%.4f, eff_onset=%.4f; returning to standby)", expiredMaxRMS, cfg.RMSThreshold, effOnsetThresh)
				if sess != nil {
					go func(target *device.Session) {
						if err := target.FinishDialog(); err != nil {
							log.Printf("⚠️ [asr] finish_dialog failed on wake expiry: %v", err)
						}
					}(sess)
				}
			}
			return nil
		}
		if rms < effOnsetThresh {
			if preRollBytes > 0 {
				s.preRoll.write(pcm)
			}
		} else if onsetActive {
			s.inSpeech = true
			if s.lastWarmupAt.IsZero() || now.Sub(s.lastWarmupAt) >= warmupMinInterval {
				s.lastWarmupAt = now
				triggerWarmup = true
			}
			s.uttBuf = s.uttBuf[:0]
			carried := false
			if !s.inFollowUp && len(s.carryBuf) > 0 && !s.carryAt.IsZero() && now.Sub(s.carryAt) <= turn1CarryTTL {
				s.uttBuf = append(s.uttBuf, s.carryBuf...)
				if now.Sub(s.carryAt) > time.Duration(cfg.PreRollMs)*time.Millisecond {
					s.uttBuf = s.preRoll.dumpTo(s.uttBuf)
				}
				s.speechMs = s.carrySpeechMs + frameMs
				s.peakRMS = math.Max(s.carryPeakRMS, rms)
				carried = true
			}
			s.clearCarryLocked()
			if !carried {
				s.uttBuf = s.preRoll.dumpTo(s.uttBuf)
				s.speechMs = frameMs
				s.peakRMS = rms
			}
			s.uttBuf = append(s.uttBuf, pcm...)
			s.preRoll.reset()
			s.silenceMs = 0
			s.totalMs = (len(s.uttBuf) / 2) * 1000 / cfg.SampleRate
		} else if preRollBytes > 0 {
			s.preRoll.write(pcm)
		}
	} else {
		s.uttBuf = append(s.uttBuf, pcm...)
		s.totalMs += frameMs
		if s.isHoldActiveLocked(cfg, rms) {
			s.speechMs += frameMs
			s.silenceMs = 0
			if rms > s.peakRMS {
				s.peakRMS = rms
			}
		} else {
			s.silenceMs += frameMs
		}
		res = s.maybeFinishUtteranceLocked(cfg, rms, now)
	}
	s.vadMu.Unlock()

	if triggerWarmup {
		s.triggerWarmupAsync(cfg)
	}

	if len(res.emit) > 0 {
		s.enqueueJob(asrJob{sess: sess, pcm: res.emit, cfg: cfg, speakerID: res.speakerID, peakRMS: res.peakRMS, inFollowUp: res.inFollowUp, hitMaxUtterance: res.hitMaxUtterance})
	} else if res.carriedShortSpeech {
		log.Printf("↩️ [asr] buffered Turn-1 short head (speech=%dms < %dms, total=%dms, peak_rms=%.3f) for merge", res.droppedSpeechMs, cfg.MinSpeechMs, res.droppedTotalMs, res.peakRMS)
	} else if res.droppedSpeechMs > 0 {
		log.Printf("🔇 [asr] dropped short speech (speech=%dms < %dms, total=%dms, peak_rms=%.3f)", res.droppedSpeechMs, cfg.MinSpeechMs, res.droppedTotalMs, res.peakRMS)
	}
	return nil
}

func (s *ASRSkill) processJob(ctx context.Context, job asrJob) {
	s.vadMu.Lock()
	s.activeJobs++
	s.vadMu.Unlock()
	defer func() {
		s.vadMu.Lock()
		if s.activeJobs > 0 {
			s.activeJobs--
		}
		s.vadMu.Unlock()
	}()

	maxGain := asrMaxGainFirstTurn
	if job.inFollowUp {
		maxGain = asrMaxGainFollowUp
	}
	pcm, gain := normalizeASRPCMWithCap(job.pcm, maxGain)
	if dumpPath := strings.TrimSpace(os.Getenv("ASR_DUMP_WAV")); dumpPath != "" {
		dumpWAVAtomic(dumpPath, job.pcm, job.cfg.SampleRate)
	}
	t0 := time.Now()
	totalTimeout := time.Duration(job.cfg.TimeoutSec*2) * time.Second
	if totalTimeout < asrMinJobTimeout {
		totalTimeout = asrMinJobTimeout
	}
	reqCtx, cancelReq := context.WithTimeout(ctx, totalTimeout)
	rawText, err := s.transcribe(reqCtx, job.cfg, pcm)
	cancelReq()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("⚠️ [asr] transcribe failed: %v", err)
		}
		return
	}
	durMs := (len(pcm) / 2) * 1000 / job.cfg.SampleRate
	elapsedMs := time.Since(t0).Milliseconds()
	text := cleanTranscript(rawText)
	if text == "" {
		log.Printf("🔇 [asr] empty transcript (%dms audio -> %dms, rms=%.3f, gain=%.1fx, raw=%q)", durMs, elapsedMs, job.peakRMS, gain, rawText)
		return
	}
	rules := s.wakeRulesSnapshot()
	hasWake := containsWakeWord(text, rules)
	s.vadMu.Lock()
	uttCount := s.kwsUtteranceCount
	s.vadMu.Unlock()
	effectiveFollowUp := job.inFollowUp || (uttCount >= 1 && !hasWake)

	dropMs := job.cfg.EffectiveFollowUpMaxUtteranceDropMs()
	if !effectiveFollowUp {
		if isWakeOrPromptEchoWithRules(text, rules) {
			log.Printf("🔇 [asr] ignored wake/prompt echo (%dms audio -> %dms, rms=%.3f, gain=%.1fx) %q", durMs, elapsedMs, job.peakRMS, gain, text)
			return
		}
		if stripped := stripLeadingWakeOrPromptWithRules(text, rules); stripped != text {
			log.Printf("✂️ [asr] stripped wake/prompt prefix %q -> %q", text, stripped)
			text = stripped
			if text == "" {
				return
			}
		}
	} else if dropMs > 0 && (job.hitMaxUtterance || durMs >= dropMs) && !hasWake {
		log.Printf("🔇 [asr] dropped follow-up max-utterance chatter (%dms audio -> %dms, rms=%.3f, gain=%.1fx, hit_max=%v, utt=%d) %q; closing wake window", durMs, elapsedMs, job.peakRMS, gain, job.hitMaxUtterance, uttCount, text)
		s.CloseWakeWindow()
		if job.sess != nil {
			go func(target *device.Session) {
				if err := target.FinishDialog(); err != nil {
					log.Printf("⚠️ [asr] finish_dialog failed on follow-up max-utterance drop: %v", err)
				}
			}(job.sess)
		}
		return
	}
	s.mu.RLock()
	ctrlFn := s.isControlCmd
	s.mu.RUnlock()
	if job.hitMaxUtterance && isMaxUtteranceNoiseHallucination(text, job.peakRMS, ctrlFn) {
		log.Printf("🔇 [asr] filtered max-utterance noise (%dms audio -> %dms, rms=%.3f, gain=%.1fx) %q", durMs, elapsedMs, job.peakRMS, gain, text)
		return
	}
	if effectiveFollowUp && !isExemptControlText(text, ctrlFn) && isFollowUpNoiseHallucination(text, job.peakRMS) {
		log.Printf("🔇 [asr] filtered follow-up noise (%dms audio -> %dms, rms=%.3f, gain=%.1fx) %q", durMs, elapsedMs, job.peakRMS, gain, text)
		return
	}

	speakerID := firstNonEmptyStr(job.speakerID, job.cfg.SpeakerID)

	// Coalesce with any pending incomplete utterance held earlier (e.g. "播放这个" + "《西游记》的故事。").
	s.vadMu.Lock()
	prev := s.takePendingIncompleteLocked()
	s.vadMu.Unlock()
	merged := false
	if prev != nil {
		merged = true
		effectiveFollowUp = prev.isFollowUp
		if speakerID == "" {
			speakerID = prev.speakerID
		}
		if isCancelOrResetContinuation(text, ctrlFn) || startsWithFreshCommand(text, rules) {
			log.Printf("🔄 [asr] replaced pending incomplete %q with %q", prev.text, text)
		} else {
			combined := joinIncompleteUtterance(prev.text, text)
			log.Printf("🔗 [asr] coalesced incomplete utterance %q + %q -> %q", prev.text, text, combined)
			text = combined
		}
	}

	// If this is a dangling/incomplete command fragment (e.g. "播放这个", "帮我放", "我想听"),
	// hold it briefly so a thinking pause doesn't split the user's command in half.
	holdMs := job.cfg.EffectiveIncompleteHoldMs()
	if !merged && holdMs > 0 && !job.hitMaxUtterance && !isExemptControlText(text, ctrlFn) && isIncompleteUtteranceWithRules(text, rules) {
		effHoldMs := holdMs
		if utf8.RuneCountInString(stripPunctAndSpace(text)) <= 4 {
			effHoldMs += danglingPrefixExtraHoldMs
		}
		now := s.now()
		holdDur := time.Duration(effHoldMs) * time.Millisecond
		maxWaitMs := effHoldMs + job.cfg.MaxUtteranceMs + 2000
		if maxWaitMs < effHoldMs+4000 {
			maxWaitMs = effHoldMs + 4000
		}
		s.vadMu.Lock()
		s.nextPendingSeq++
		seq := s.nextPendingSeq
		if job.cfg.WakeWindowSec > 0 {
			minWakeUntil := now.Add(holdDur + 3*time.Second)
			if minWakeUntil.After(s.wakeUntil) {
				s.wakeUntil = minWakeUntil
			}
		}
		p := &pendingIncompleteUtterance{
			seq:        seq,
			text:       text,
			speakerID:  speakerID,
			isFollowUp: effectiveFollowUp,
			sess:       job.sess,
			createdAt:  now,
			deadline:   now.Add(time.Duration(maxWaitMs) * time.Millisecond),
		}
		p.timer = time.AfterFunc(holdDur, func() {
			s.onIncompleteHoldTimeout(seq)
		})
		s.pendingIncomplete = p
		s.vadMu.Unlock()
		log.Printf("⏳ [asr] holding incomplete utterance %q for %dms waiting continuation (follow_up=%v)", text, effHoldMs, effectiveFollowUp)
		return
	}

	s.vadMu.Lock()
	s.kwsUtteranceCount++
	s.vadMu.Unlock()
	log.Printf("🎙️ [asr] (%dms audio -> %dms, rms=%.3f, gain=%.1fx, follow_up=%v) %q", durMs, elapsedMs, job.peakRMS, gain, effectiveFollowUp, text)

	s.mu.RLock()
	dispatch := s.dispatch
	s.mu.RUnlock()
	if dispatch == nil {
		return
	}
	ev := buildASRInstructionEvent(text, speakerID, effectiveFollowUp)
	if err := dispatch(ctx, job.sess, ev); err != nil && ctx.Err() == nil {
		log.Printf("⚠️ [asr] dispatch instruction failed: %v", err)
	}
}

func (s *ASRSkill) transcribe(ctx context.Context, cfg gateway.ASRConfig, pcm []byte) (string, error) {
	s.mu.RLock()
	client := s.httpClient
	s.mu.RUnlock()
	if client == nil {
		return "", fmt.Errorf("asr http client is nil")
	}

	// Fast path: raw S16LE mono PCM over HTTP Keep-Alive (zero WAV/multipart copy).
	if text, supported, err := s.transcribePCM16(ctx, client, cfg, pcm); supported {
		return text, err
	}
	// Seamless fallback for OpenAI-only servers (e.g. audio.cpp) that return 404/405 on /v1/audio/pcm16.
	return s.transcribeMultipartWAV(ctx, client, cfg, pcm)
}

func (s *ASRSkill) transcribePCM16(ctx context.Context, client *http.Client, cfg gateway.ASRConfig, pcm []byte) (string, bool, error) {
	endpoint := fmt.Sprintf("%s/v1/audio/pcm16?sr=%d", cfg.BaseURL, cfg.SampleRate)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(pcm))
	if err != nil {
		return "", true, fmt.Errorf("build asr pcm16 request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", true, fmt.Errorf("asr pcm16 request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", false, nil
	}
	text, err := decodeASRHTTPResponse(resp)
	return text, true, err
}

func (s *ASRSkill) transcribeMultipartWAV(ctx context.Context, client *http.Client, cfg gateway.ASRConfig, pcm []byte) (string, error) {
	body := asrMultipartPool.Get().(*bytes.Buffer)
	body.Reset()
	defer func() {
		if body.Cap() <= maxASRPoolBufBytes {
			asrMultipartPool.Put(body)
		}
	}()

	mw := multipart.NewWriter(body)
	if err := mw.WriteField("model", cfg.Model); err != nil {
		return "", err
	}
	if cfg.Language != "" {
		if err := mw.WriteField("language", cfg.Language); err != nil {
			return "", err
		}
	}
	fw, err := mw.CreateFormFile("file", "utterance.wav")
	if err != nil {
		return "", err
	}
	if err := writeWAVHeader(fw, len(pcm), cfg.SampleRate); err != nil {
		return "", err
	}
	if _, err := fw.Write(pcm); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	endpoint := cfg.BaseURL + "/v1/audio/transcriptions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return "", fmt.Errorf("build asr request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("asr request failed: %w", err)
	}
	defer resp.Body.Close()

	return decodeASRHTTPResponse(resp)
}

func decodeASRHTTPResponse(resp *http.Response) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxASRResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("read asr response: %w", err)
	}
	if len(raw) > maxASRResponseBytes {
		return "", fmt.Errorf("asr response exceeds %d bytes", maxASRResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("asr server error (status=%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode asr response: %w", err)
	}
	return out.Text, nil
}

func buildASRInstructionEvent(text, speakerID string, isFollowUp bool) gateway.Event {
	if strings.TrimSpace(speakerID) == "" {
		speakerID = "default"
	}
	payload := map[string]any{
		"is_final":   true,
		"speaker_id": speakerID,
		"source":     "asr",
		"results": []map[string]string{
			{"text": text},
		},
	}
	if isFollowUp {
		payload["is_follow_up"] = true
	}
	lineObj := map[string]any{
		"header": map[string]string{
			"namespace": "SpeechRecognizer",
			"name":      "RecognizeResult",
		},
		"payload": payload,
	}
	lineBytes, _ := json.Marshal(lineObj)
	wrapBytes, _ := json.Marshal(map[string]string{"NewLine": string(lineBytes)})
	raw := json.RawMessage(wrapBytes)
	return gateway.NewEvent("instruction", &raw)
}

func containsWakeWord(text string, rules wakeWordRules) bool {
	core := stripPunctAndSpace(text)
	if core == "" {
		return false
	}
	if strings.Contains(core, "小智") {
		return true
	}
	for _, tok := range rules.wakePrefixTokens {
		if t := stripPunctAndSpace(tok); t != "" && strings.Contains(core, t) {
			return true
		}
	}
	return false
}

var (
	incompleteCompleteExceptions = map[string]struct{}{
		"换一首": {}, "换一个": {}, "换首歌": {}, "再来一首": {}, "播下一首": {}, "下一首": {}, "上一首": {},
	}
	incompleteLeadVerbs = []string{
		"帮我播放", "给我播放", "帮我放", "帮我播", "给我放", "给我播", "我想听", "我要听",
		"帮我查", "给我讲", "播放", "来一首", "来个", "切到", "切换到", "换成", "换到",
		"打开", "放", "播", "听", "查", "讲",
	}
	incompleteDanglingTails = []string{
		"这个", "那个", "一下", "一个", "一首", "这", "那", "首", "个", "嗯", "呃", "啊",
	}
	freshCommandPrefixes = []string{
		"帮我播放", "给我播放", "帮我放", "帮我播", "给我放", "给我播",
		"我想听", "我要听", "帮我查", "给我讲", "播放", "来一首", "来个",
		"切到", "切换到", "换成", "换到", "打开",
	}
)

// isIncompleteUtteranceWithRules reports whether text looks like an unfinished command fragment
// (e.g. "播放这个", "帮我放", "我想听") that should wait briefly for the user's continuation.
func isIncompleteUtteranceWithRules(text string, rules wakeWordRules) bool {
	core := stripPunctAndSpace(text)
	if core == "" {
		return false
	}
	if _, complete := incompleteCompleteExceptions[core]; complete {
		return false
	}
	if _, hit := rules.incompleteSet[core]; hit {
		return true
	}
	if utf8.RuneCountInString(core) > 8 {
		return false
	}
	// Strip optional polite lead "请" / "你" / "给我" / "帮我"
	trimmed := core
	for _, lead := range []string{"请你", "请", "你"} {
		if strings.HasPrefix(trimmed, lead) && len(trimmed) > len(lead) {
			trimmed = trimmed[len(lead):]
			break
		}
	}
	if _, hit := rules.incompleteSet[trimmed]; hit {
		return true
	}
	hasVerb := false
	for _, v := range incompleteLeadVerbs {
		if strings.HasPrefix(trimmed, v) {
			hasVerb = true
			break
		}
	}
	if !hasVerb {
		return false
	}
	for _, tail := range incompleteDanglingTails {
		if strings.HasSuffix(trimmed, tail) {
			return true
		}
	}
	return false
}

func isCancelOrResetContinuation(text string, ctrlFn func(string) bool) bool {
	if isExemptControlText(text, ctrlFn) {
		return true
	}
	switch stripPunctAndSpace(text) {
	case "算了", "不用了", "取消", "没事", "没事了":
		return true
	}
	return false
}

func startsWithFreshCommand(text string, rules wakeWordRules) bool {
	core := stripPunctAndSpace(text)
	if core == "" {
		return false
	}
	for _, p := range freshCommandPrefixes {
		if strings.HasPrefix(core, p) && len(core) > len(p) {
			return true
		}
	}
	return false
}

func joinIncompleteUtterance(prefix, cont string) string {
	left := strings.TrimRightFunc(strings.TrimSpace(prefix), func(r rune) bool {
		return unicode.IsSpace(r) || r == '。' || r == '，' || r == ',' || r == '！' || r == '!' || r == '？' || r == '?' || r == '.' || r == '…' || r == '、'
	})
	right := strings.TrimSpace(cont)
	if left == "" {
		return right
	}
	return left + right
}

func pcmRMS(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sumSq float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768.0
		sumSq += s * s
	}
	return math.Sqrt(sumSq / float64(n))
}

const (
	asrTargetRMS         = 0.14
	asrMaxPeak           = 0.85
	asrMaxGainFirstTurn  = 5.5
	asrMaxGainFollowUp   = 3.5
)

func isWakeOrPromptEcho(text string) bool {
	return isWakeOrPromptEchoWithRules(text, defaultWakeWordRules)
}

func isWakeOrPromptEchoWithRules(text string, rules wakeWordRules) bool {
	_, hit := rules.echoSet[stripPunctAndSpace(text)]
	return hit
}

func isWakeTrimRune(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
}

func hasWakeFollowVerb(rest string, verbs []string) bool {
	for _, verb := range verbs {
		if strings.HasPrefix(rest, verb) {
			return true
		}
	}
	return false
}

func hasLeadingWakeSep(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s)
	return isWakeTrimRune(r)
}

// stripLeadingWakeOrPrompt trims glued wake words, repeated near-homophone wake prefixes,
// and prompt echoes using default wake-word rules.
func stripLeadingWakeOrPrompt(text string) string {
	return stripLeadingWakeOrPromptWithRules(text, defaultWakeWordRules)
}

// stripLeadingWakeOrPromptWithRules trims glued wake words ("小智，播放..."), repeated near-homophone
// wake prefixes ("小车，小车，播放..." / "小治小治，暂停"), and prompt echoes ("我在"/"在呢")
// only when followed by a separator or a known control/query verb so ordinary dialogue is untouched.
// When no wake/prompt prefix matches, text is returned verbatim (preserving e.g. leading "《").
func stripLeadingWakeOrPromptWithRules(text string, rules wakeWordRules) string {
	trimmed := strings.TrimLeftFunc(text, isWakeTrimRune)
	for _, u := range rules.nearWakeUnits {
		if !strings.HasPrefix(trimmed, u) {
			continue
		}
		after1 := trimmed[len(u):]
		hadSep1 := hasLeadingWakeSep(after1)
		sep1 := strings.TrimLeftFunc(after1, isWakeTrimRune)
		// Repeated wake unit: e.g. "小车，小车，播放《神奇校车》。" or "小治小治暂停"
		if strings.HasPrefix(sep1, u) {
			after2 := sep1[len(u):]
			hadSep2 := hasLeadingWakeSep(after2)
			rest := strings.TrimLeftFunc(after2, isWakeTrimRune)
			if rest != "" && (hadSep2 || hasWakeFollowVerb(rest, rules.promptVerbPrefixes)) {
				return rest
			}
		}
		// Single near-homophone wake unit: require separator AND explicit control/query verb.
		if hadSep1 && sep1 != "" && hasWakeFollowVerb(sep1, rules.promptVerbPrefixes) {
			return sep1
		}
	}
	for _, p := range rules.wakePrefixTokens {
		if strings.HasPrefix(trimmed, p) {
			rest := strings.TrimLeftFunc(trimmed[len(p):], isWakeTrimRune)
			if rest != "" {
				return rest
			}
			break
		}
	}
	for _, p := range []string{"我在", "在呢"} {
		if strings.HasPrefix(trimmed, p) {
			rest := strings.TrimLeftFunc(trimmed[len(p):], isWakeTrimRune)
			if hasWakeFollowVerb(rest, rules.promptVerbPrefixes) {
				return rest
			}
		}
	}
	return text
}

var followUpHallucinationWords = map[string]struct{}{
	"嗯": {}, "啊": {}, "哦": {}, "呃": {}, "咳": {},
	"表示": {}, "有的": {}, "有没有": {}, "听明白有": {},
}

func stripPunctAndSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsPunct(r) || unicode.IsSpace(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isExemptControlText(text string, ctrlFn func(string) bool) bool {
	if ctrlFn != nil && ctrlFn(text) {
		return true
	}
	core := stripPunctAndSpace(text)
	switch core {
	case "停", "停止", "暂停", "继续", "闭嘴", "退出", "关机", "再见", "拜拜", "退下", "下一首", "上一首":
		return true
	}
	return false
}

var actionVerbPrefixes = []string{"播放", "放", "暂停", "继续", "停止", "打开", "关闭", "切换", "切到", "换", "查", "讲", "提醒", "定", "调", "声音", "音量"}

func hasActionVerbPrefix(text string) bool {
	trimmed := strings.TrimLeftFunc(text, isWakeTrimRune)
	for _, p := range actionVerbPrefixes {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

// isMaxUtteranceNoiseHallucination drops short non-command nouns emitted only because
// the 8s max_utterance_ms cap forced a flush (e.g. "发动机。" after 8s of amplified noise).
func isMaxUtteranceNoiseHallucination(text string, peakRMS float64, ctrlFn func(string) bool) bool {
	if isExemptControlText(text, ctrlFn) || hasActionVerbPrefix(text) {
		return false
	}
	core := stripPunctAndSpace(text)
	if core == "" {
		return true
	}
	n := utf8.RuneCountInString(core)
	if n <= 4 {
		return true
	}
	if peakRMS < 0.06 && n <= 5 {
		return true
	}
	return false
}

func isFollowUpNoiseHallucination(text string, peakRMS float64) bool {
	core := stripPunctAndSpace(text)
	if core == "" {
		return true
	}
	if _, hit := followUpHallucinationWords[core]; hit && peakRMS < 0.08 {
		return true
	}
	hanCount := 0
	for _, r := range core {
		if unicode.Is(unicode.Han, r) {
			hanCount++
		}
	}
	if hanCount <= 2 && utf8.RuneCountInString(core) <= 2 && peakRMS < 0.065 {
		return true
	}
	return false
}

// normalizeASRPCM applies bounded linear gain using the follow-up cap (3.5x) by default.
func normalizeASRPCM(pcm []byte) ([]byte, float64) {
	return normalizeASRPCMWithCap(pcm, asrMaxGainFollowUp)
}

// normalizeASRPCMWithCap applies bounded linear gain up to maxGain (5.5x first turn, 3.5x follow-up),
// keeping peak below 0.85 to avoid clipping. Quiet noise buffers (rms<0.015 or peak<0.025) are untouched.
func normalizeASRPCMWithCap(pcm []byte, maxGain float64) ([]byte, float64) {
	n := len(pcm) / 2
	if n == 0 {
		return pcm, 1.0
	}
	var sumSq float64
	var peak float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768.0
		sumSq += s * s
		if a := math.Abs(s); a > peak {
			peak = a
		}
	}
	rms := math.Sqrt(sumSq / float64(n))
	if peak < 0.025 || rms < 0.008 {
		return pcm, 1.0
	}
	gain := asrTargetRMS / rms
	if maxPeakGain := asrMaxPeak / peak; maxPeakGain < gain {
		gain = maxPeakGain
	}
	if gain > maxGain {
		gain = maxGain
	}
	if gain <= 1.08 {
		return pcm, 1.0
	}
	out := make([]byte, len(pcm))
	for i := 0; i < n; i++ {
		s := math.Round(float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) * gain)
		if s > 32767 {
			s = 32767
		} else if s < -32768 {
			s = -32768
		}
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(s)))
	}
	return out, gain
}

func writeWAVHeader(w io.Writer, pcmLen, sampleRate int) error {
	var hdr [44]byte
	dataLen := uint32(pcmLen)
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 36+dataLen)
	copy(hdr[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:24], 1) // mono
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(hdr[32:34], 2)
	binary.LittleEndian.PutUint16(hdr[34:36], 16)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataLen)
	_, err := w.Write(hdr[:])
	return err
}

// padPCMForNPUBucket aligns PCM to static 5s/10s Hexagon HTP NPU graph buckets (trailing silence).
// Utterances longer than 10s are returned unmodified with bucket="cpu" for CPU fallback.
func padPCMForNPUBucket(pcm []byte, sampleRate int) (padded []byte, bucket string) {
	bytesPerSec := sampleRate * 2
	b5s := 5 * bytesPerSec
	b10s := 10 * bytesPerSec
	switch {
	case len(pcm) <= b5s:
		out := make([]byte, b5s)
		copy(out, pcm)
		return out, "5s"
	case len(pcm) <= b10s:
		out := make([]byte, b10s)
		copy(out, pcm)
		return out, "10s"
	default:
		return pcm, "cpu"
	}
}

func dumpWAVAtomic(path string, pcm []byte, sampleRate int) {
	var buf bytes.Buffer
	buf.Grow(44 + len(pcm))
	if err := writeWAVHeader(&buf, len(pcm), sampleRate); err != nil {
		return
	}
	_, _ = buf.Write(pcm)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// cleanTranscript strips inline SenseVoice meta tags (<|zh|>, <|NEUTRAL|>, etc.)
// and discards punctuation-only results so noise bursts do not trigger skills.
func cleanTranscript(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "<|") {
			if end := strings.Index(s[i:], "|>"); end != -1 {
				i += end + 2
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	cleaned := strings.TrimSpace(b.String())
	hasContent := false
	for _, r := range cleaned {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return ""
	}
	return cleaned
}
