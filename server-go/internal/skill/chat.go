package skill

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
)

// ChatSkill is the default conversational skill:
// instruction/kws event routing -> speaker-scoped memory -> streaming LLM -> sentence-by-sentence device TTS.
type ChatSkill struct {
	mu              sync.RWMutex
	cfg             *gateway.Config
	llm             provider.LLMProvider
	model           string
	memory          *memory.Store
	pcmTTS             provider.PCMStreamTTS
	nativeTTSCoolUntil time.Time
	nowFunc            func() time.Time
	waitCueDelay       time.Duration
	onReplyFinished    func()
	onClarifyReply     func(isFollowUp bool) bool
	onDialogExit       func()

	turnMu     sync.Mutex
	turnSeq    uint64
	cancelFunc context.CancelFunc
	lastSess   *device.Session

	historyMu sync.Mutex
	histories map[string][]provider.ChatMessage
}

// NewChatSkill constructs a ChatSkill using cfg and llm.
func NewChatSkill(cfg *gateway.Config, llm provider.LLMProvider, model string) *ChatSkill {
	if cfg == nil {
		cfg = gateway.DefaultConfig()
	}
	return &ChatSkill{
		cfg:       cfg,
		llm:       llm,
		model:     model,
		nowFunc:   time.Now,
		histories: make(map[string][]provider.ChatMessage),
	}
}

// SetMemory attaches (or clears) the SQLite speaker memory store.
func (c *ChatSkill) SetMemory(store *memory.Store) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.memory = store
}

// SetPCMTTS attaches (or clears) a streaming 24kHz mono S16_LE PCM TTS backend.
// When nil (or on runtime error), ChatSkill falls back to device run_shell /usr/sbin/tts_play.sh.
func (c *ChatSkill) SetPCMTTS(tts provider.PCMStreamTTS) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pcmTTS = tts
}

const nativeTTSCooldown = 45 * time.Second

func (c *ChatSkill) now() time.Time {
	c.mu.RLock()
	fn := c.nowFunc
	c.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func (c *ChatSkill) markNativeTTSFailed() {
	c.mu.Lock()
	fn := c.nowFunc
	now := time.Now()
	if fn != nil {
		now = fn()
	}
	c.nativeTTSCoolUntil = now.Add(nativeTTSCooldown)
	c.mu.Unlock()
}

func (c *ChatSkill) isNativeTTSCooling() bool {
	c.mu.RLock()
	until := c.nativeTTSCoolUntil
	fn := c.nowFunc
	c.mu.RUnlock()
	if until.IsZero() {
		return false
	}
	now := time.Now()
	if fn != nil {
		now = fn()
	}
	return now.Before(until)
}

func (c *ChatSkill) shouldUseLocalPCM(cfg *gateway.Config, llm provider.LLMProvider) bool {
	if c.pcmTTSSnapshot() == nil {
		return false
	}
	mode := ""
	if cfg != nil {
		mode = strings.ToLower(strings.TrimSpace(cfg.TTS.Mode))
	}
	if mode != "offline_only" {
		return true
	}
	if c.isNativeTTSCooling() {
		return true
	}
	if off, ok := llm.(interface{ IsOfflineFallback() bool }); ok && off.IsOfflineFallback() {
		return true
	}
	return false
}

func nativeTTSTimeoutMs(text string) uint64 {
	ms := uint64(utf8.RuneCountInString(text)*450 + 4000)
	if ms < 8000 {
		return 8000
	}
	return ms
}

func (c *ChatSkill) pcmTTSSnapshot() provider.PCMStreamTTS {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.pcmTTS
}

// SetOnReplyFinished registers a callback invoked after an AI reply finishes playing.
func (c *ChatSkill) SetOnReplyFinished(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onReplyFinished = fn
}

// SetOnClarifyReply registers a callback invoked when an AI reply ends with a question or
// triggers a fallback. Returning false closes the dialog instead of extending the wake window.
func (c *ChatSkill) SetOnClarifyReply(fn func(isFollowUp bool) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onClarifyReply = fn
}

// SetOnDialogExit registers a callback invoked when a duplex exit command closes the dialog.
func (c *ChatSkill) SetOnDialogExit(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onDialogExit = fn
}

// Name returns "chat".
func (c *ChatSkill) Name() string { return "chat" }

// Priority returns 100 so domain skills (music, weather) handle matching utterances first.
func (c *ChatSkill) Priority() int { return 100 }

// Start implements LifecycleSkill.
func (c *ChatSkill) Start(context.Context) error { return nil }

// Shutdown cancels any active chat turn without issuing stop_tts on a shutting-down server.
func (c *ChatSkill) Shutdown() error {
	c.turnMu.Lock()
	cancel := c.cancelFunc
	c.cancelFunc = nil
	c.turnMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// ReloadConfig implements ConfigReloadSkill.
func (c *ChatSkill) ReloadConfig(cfg *gateway.Config) error {
	c.UpdateConfig(cfg)
	return nil
}

// Config returns the active config snapshot.
func (c *ChatSkill) Config() *gateway.Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

// UpdateConfig hot-swaps the skill's Config snapshot.
func (c *ChatSkill) UpdateConfig(cfg *gateway.Config) {
	if cfg == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = cfg
}

// UpdateLLM hot-swaps the LLM provider and default model.
func (c *ChatSkill) UpdateLLM(llm provider.LLMProvider, model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.llm = llm
	c.model = model
}

func (c *ChatSkill) snapshot() (*gateway.Config, provider.LLMProvider, string, *memory.Store) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg, c.llm, c.model, c.memory
}

// OnEvent routes device events (instruction, kws, playing) into chat actions.
func (c *ChatSkill) OnEvent(_ context.Context, sess *device.Session, event gateway.Event) (bool, error) {
	var data []byte
	if event.Data != nil {
		data = *event.Data
	}

	switch event.Event {
	case "playing":
		// device.Session already updates playback status before fan-out.
		return false, nil
	case "kws":
		log.Printf("🔥 [chat] kws event: %s", string(data))
		if c.Config().Interrupt.KwsInterrupt {
			c.Interrupt(sess)
			return true, nil
		}
		return false, nil
	case "instruction":
		ev := device.ParseInstructionEvent(data)
		if ev.Text == "" {
			return false, nil
		}
		log.Printf("🗣️ [chat] user (speaker=%s): %s", ev.SpeakerID, ev.Text)
		cfg := c.Config()
		decision, kw := cfg.DecideInstruction(ev.Text)
		switch decision {
		case gateway.InstructionDecisionCallAI:
			log.Printf("✅ [chat] call_ai speaker=%s keyword=%q follow_up=%v", ev.SpeakerID, kw, ev.IsFollowUp)
			c.OnMessageForSpeakerWithFollowUp(sess, ev.SpeakerID, ev.Text, ev.IsFollowUp)
			return true, nil
		case gateway.InstructionDecisionExit:
			log.Printf("👋 [chat] exit keyword=%q (speaker=%s)", kw, ev.SpeakerID)
			c.ExitDialog(sess)
			return true, nil
		case gateway.InstructionDecisionInterruptOnly:
			log.Printf("⏹️ [chat] interrupt keyword=%q", kw)
			c.Interrupt(sess)
			return true, nil
		default:
			log.Printf("⏭️ [chat] ignored instruction: speaker=%s text=%q", ev.SpeakerID, ev.Text)
			return false, nil
		}
	default:
		return false, nil
	}
}

// Stop cancels any active LLM stream and requests stop_tts on the last seen session.
func (c *ChatSkill) Stop() {
	c.turnMu.Lock()
	cancel := c.cancelFunc
	c.cancelFunc = nil
	sess := c.lastSess
	c.turnMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if sess != nil {
		if err := sess.StopTTS(); err != nil {
			log.Printf("⚠️ [chat] stop_tts failed on stop: %v", err)
		}
	}
}

// Interrupt cancels the active AI reply and issues a soft stop_tts on sess.
func (c *ChatSkill) Interrupt(sess *device.Session) {
	c.turnMu.Lock()
	c.turnSeq++
	if c.cancelFunc != nil {
		c.cancelFunc()
		c.cancelFunc = nil
	}
	c.turnMu.Unlock()

	if sess != nil {
		if err := sess.StopTTS(); err != nil {
			log.Printf("⚠️ [chat] stop_tts failed: %v", err)
		}
	}
}

// InterruptAsync cancels the active AI reply synchronously and sends stop_tts asynchronously.
// Use from the WebSocket read loop (e.g. ASRSkill barge-in) so CallRemote never self-deadlocks.
func (c *ChatSkill) InterruptAsync(sess *device.Session) {
	c.turnMu.Lock()
	c.turnSeq++
	cancel := c.cancelFunc
	c.cancelFunc = nil
	c.turnMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if sess != nil {
		go func(target *device.Session) {
			if err := target.StopTTS(); err != nil {
				log.Printf("⚠️ [chat] async stop_tts failed: %v", err)
			}
		}(sess)
	}
}

// ExitDialog cancels any active turn, immediately closes the duplex wake window,
// speaks the configured exit reply (if non-empty), and re-closes the window with tail suppression
// unless interrupted by a fresh wake/turn.
func (c *ChatSkill) ExitDialog(sess *device.Session) {
	c.turnMu.Lock()
	hadPrev := c.cancelFunc != nil
	if c.cancelFunc != nil {
		c.cancelFunc()
	}
	exitCtx, cancel := context.WithCancel(context.Background())
	c.turnSeq++
	seq := c.turnSeq
	c.cancelFunc = cancel
	c.lastSess = sess
	c.turnMu.Unlock()

	c.mu.RLock()
	exitReply := strings.TrimSpace(c.cfg.Interrupt.ExitReply)
	onExit := c.onDialogExit
	c.mu.RUnlock()

	if onExit != nil {
		onExit()
	}

	wasSpeaking := sess != nil && sess.AISpeaking()
	go func() {
		defer func() {
			c.turnMu.Lock()
			if c.turnSeq == seq {
				c.cancelFunc = nil
			}
			c.turnMu.Unlock()
		}()
		if sess == nil {
			return
		}
		if hadPrev || wasSpeaking {
			if err := sess.StopTTS(); err != nil {
				log.Printf("⚠️ [chat] stop_tts failed on exit: %v", err)
			}
		}
		if exitReply == "" || exitCtx.Err() != nil {
			if exitCtx.Err() == nil {
				if err := sess.FinishDialog(); err != nil {
					log.Printf("⚠️ [chat] finish_dialog failed on exit: %v", err)
				}
			}
			return
		}
		log.Printf("👋 [chat] exit reply: %s", exitReply)
		if err := c.SpeakProactive(exitCtx, sess, exitReply); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("⚠️ [chat] exit reply failed: %v", err)
		}
		c.turnMu.Lock()
		stillCurrent := exitCtx.Err() == nil && c.turnSeq == seq
		c.turnMu.Unlock()
		if stillCurrent {
			if onExit != nil {
				onExit()
			}
			if err := sess.FinishDialog(); err != nil {
				log.Printf("⚠️ [chat] finish_dialog failed on exit: %v", err)
			}
		}
	}()
}

// OnMessage cancels any previous turn, sends stop_tts, and starts HandleText asynchronously for the default speaker.
func (c *ChatSkill) OnMessage(sess *device.Session, text string) {
	c.OnMessageForSpeaker(sess, memory.DefaultSpeakerID, text)
}

// OnMessageForSpeaker cancels any previous turn, serializes stop_tts before the new reply when interrupting,
// and starts HandleTextForSpeaker asynchronously.
func (c *ChatSkill) OnMessageForSpeaker(sess *device.Session, speakerID, text string) {
	c.OnMessageForSpeakerWithFollowUp(sess, speakerID, text, false)
}

// OnMessageForSpeakerWithFollowUp mirrors OnMessageForSpeaker while carrying whether the utterance
// originated inside a wake-free follow-up window.
func (c *ChatSkill) OnMessageForSpeakerWithFollowUp(sess *device.Session, speakerID, text string, isFollowUp bool) {
	c.turnMu.Lock()
	hadPrev := c.cancelFunc != nil
	if c.cancelFunc != nil {
		c.cancelFunc()
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.turnSeq++
	seq := c.turnSeq
	c.cancelFunc = cancel
	c.lastSess = sess
	c.turnMu.Unlock()

	wasSpeaking := sess != nil && sess.AISpeaking()
	stopTTS := func() {
		if sess == nil {
			return
		}
		if err := sess.StopTTS(); err != nil {
			log.Printf("⚠️ [chat] stop_tts failed: %v", err)
		}
	}

	syncStop := c.Config().ShouldStopTTSBeforeHandling(text)
	if syncStop {
		stopTTS()
	}

	go func() {
		defer func() {
			c.turnMu.Lock()
			if c.turnSeq == seq {
				c.cancelFunc = nil
			}
			c.turnMu.Unlock()
		}()
		if !syncStop && (hadPrev || wasSpeaking) {
			if ctx.Err() != nil {
				return
			}
			stopTTS()
		}
		if ctx.Err() != nil {
			return
		}
		if err := c.HandleTextForSpeakerWithFollowUp(ctx, sess, speakerID, text, isFollowUp); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("❌ [chat] handle error: %v", err)
		}
	}()
}

// HandleText processes a user utterance synchronously for the default speaker.
func (c *ChatSkill) HandleText(ctx context.Context, sess *device.Session, text string) error {
	return c.HandleTextForSpeakerWithFollowUp(ctx, sess, memory.DefaultSpeakerID, text, false)
}

// HandleTextForSpeaker processes a user utterance synchronously with speaker-scoped memory and session routing.
func (c *ChatSkill) HandleTextForSpeaker(ctx context.Context, sess *device.Session, speakerID, text string) error {
	return c.HandleTextForSpeakerWithFollowUp(ctx, sess, speakerID, text, false)
}

// HandleTextForSpeakerWithFollowUp processes a user utterance synchronously while propagating follow-up metadata.
func (c *ChatSkill) HandleTextForSpeakerWithFollowUp(ctx context.Context, sess *device.Session, speakerID, text string, isFollowUp bool) error {
	cfg, llm, model, mem := c.snapshot()
	speaker := memory.NormalizeSpeakerID(speakerID)
	sessionKey := memory.DefaultSessionKey(speaker)

	for _, r := range cfg.CustomReplies {
		if r.Match == text {
			if sess == nil {
				return fmt.Errorf("device session is nil")
			}
			if r.URL != "" {
				log.Printf("🔊 [chat] custom reply url=%s", r.URL)
				return sess.PlayURL(r.URL, false)
			}
			if r.Text != "" {
				log.Printf("🔊 [chat] custom reply text=%q", r.Text)
				return sess.PlayTTS(r.Text, false)
			}
			return nil
		}
	}

	if isBareWakeWord(text) {
		log.Printf("👋 [chat] bare wake word via ASR (%q) -> quick reply", text)
		if sess != nil {
			if err := c.SpeakProactive(ctx, sess, "我在"); err != nil {
				return err
			}
		}
		c.mu.RLock()
		onDone := c.onReplyFinished
		c.mu.RUnlock()
		if onDone != nil {
			onDone()
		}
		return nil
	}

	if cfg.CallAIKeyword(text) == "" {
		return nil
	}
	if llm == nil {
		return fmt.Errorf("llm provider is not configured")
	}

	if mem != nil && cfg.Memory.Enabled {
		for _, fact := range memory.ExtractFactsFromText(speaker, text) {
			if _, err := mem.UpsertFact(ctx, fact); err != nil {
				log.Printf("⚠️ [chat/memory] upsert fact failed (speaker=%s): %v", speaker, err)
			} else {
				log.Printf("🧠 [chat/memory] stored fact speaker=%s %s=%q", speaker, fact.Key, fact.Value)
			}
		}
	}

	reply, err := c.streamAndPlay(ctx, sess, cfg, llm, model, mem, speaker, sessionKey, text, isFollowUp)
	if err != nil {
		if ctx.Err() != nil {
			log.Println("⏹️ [chat] reply cancelled")
			return ctx.Err()
		}
		msg := cfg.ErrorMessage
		if msg == "" {
			msg = "出错了，请稍后再试吧！"
		}
		if sess != nil {
			_ = sess.PlayTTS(msg, true)
		}
		return err
	}

	if reply != "" {
		if mem != nil && cfg.Memory.Enabled {
			if err := mem.AppendTurn(ctx, speaker, sessionKey, llm.Name(), text, reply); err != nil {
				log.Printf("⚠️ [chat/memory] append turn failed: %v", err)
			}
		} else if cfg.Context.HistoryMaxLength > 0 {
			c.appendHistory(speaker, provider.RoleUser, text, cfg.Context.HistoryMaxLength)
			c.appendHistory(speaker, provider.RoleAssistant, reply, cfg.Context.HistoryMaxLength)
		}
	}
	return nil
}

func (c *ChatSkill) streamAndPlay(
	ctx context.Context,
	sess *device.Session,
	cfg *gateway.Config,
	llm provider.LLMProvider,
	model string,
	mem *memory.Store,
	speakerID string,
	sessionKey string,
	userText string,
	isFollowUp bool,
) (string, error) {
	tStart := time.Now()
	messages := c.buildMessages(ctx, cfg, mem, speakerID, userText)
	stream, err := llm.StreamChat(ctx, provider.ChatRequest{
		Model:      model,
		Messages:   messages,
		SessionKey: sessionKey,
		SpeakerID:  speakerID,
		IsFollowUp: isFollowUp,
	})
	if err != nil {
		return "", fmt.Errorf("create llm stream: %w", err)
	}
	defer stream.Close()

	// Defer SetAISpeaking(true) until the first audio chunk/sentence is actually sent to the speaker,
	// so the user's trailing phrase is not swallowed during the silent LLM TTFT wait.
	var aiSpeakOnce sync.Once
	var aiSpeakActive bool
	var aiSpeakMu sync.Mutex
	markAISpeaking := func() {
		if sess == nil {
			return
		}
		aiSpeakOnce.Do(func() {
			sess.SetAISpeaking(true)
			aiSpeakMu.Lock()
			aiSpeakActive = true
			aiSpeakMu.Unlock()
		})
	}
	defer func() {
		aiSpeakMu.Lock()
		active := aiSpeakActive
		aiSpeakMu.Unlock()
		if active && sess != nil {
			sess.SetAISpeaking(false)
		}
	}()

	playCtx, cancelPlay := context.WithCancel(ctx)
	defer cancelPlay()

	// Slow-query comfort cue: silent when first sentence arrives quickly;
	// otherwise plays cached "正在查询中，请稍候" (0 disables via agent.slow_wait_cue_ms).
	c.mu.RLock()
	cueDelay := c.waitCueDelay
	cueCfg := c.cfg
	c.mu.RUnlock()
	if cueDelay <= 0 && cueCfg != nil {
		cueDelay = time.Duration(cueCfg.Agent.EffectiveSlowWaitCueMs()) * time.Millisecond
	} else if cueDelay <= 0 {
		cueDelay = time.Duration(gateway.DefaultSlowWaitCueMs) * time.Millisecond
	}
	var cueMu sync.Mutex
	var cueCanceled bool
	var cueTriggered bool
	var cueDone chan struct{}
	var cueTimer *time.Timer
	if sess != nil && cueDelay > 0 {
		cueTimer = time.AfterFunc(cueDelay, func() {
			cueMu.Lock()
			if cueCanceled || playCtx.Err() != nil || sess.AISpeaking() {
				cueMu.Unlock()
				return
			}
			cueTriggered = true
			done := make(chan struct{})
			cueDone = done
			cueMu.Unlock()
			defer close(done)
			markAISpeaking()
			log.Printf("⏳ [chat] slow query (>=%v), playing wait cue", cueDelay)
			if err := sess.PlayWaitCueContext(playCtx, "query", "正在查询中，请稍候"); err != nil && playCtx.Err() == nil {
				log.Printf("⚠️ [chat] wait cue failed: %v", err)
			}
		})
	}
	cancelCueTimer := func() {
		cueMu.Lock()
		cueCanceled = true
		if cueTimer != nil {
			cueTimer.Stop()
		}
		cueMu.Unlock()
	}
	waitCueIfActive := func() {
		cueMu.Lock()
		cueCanceled = true
		if cueTimer != nil {
			cueTimer.Stop()
		}
		active := cueTriggered
		done := cueDone
		cueMu.Unlock()
		if active && done != nil {
			select {
			case <-done:
			case <-playCtx.Done():
			}
		}
	}
	defer waitCueIfActive()

	sentenceCh := make(chan string, 12)
	errCh := make(chan error, 1)

	pcmTTS := c.pcmTTSSnapshot()
	startLocalPCM := c.shouldUseLocalPCM(cfg, llm)
	useClauseSplit := startLocalPCM

	if pcmTTS != nil && startLocalPCM {
		go func() {
			defer close(errCh)
			type pcmItem struct {
				chunk        []byte
				fallbackText string
			}
			synthDone := make(chan struct{})
			itemCh := make(chan pcmItem, 96) // ~3.8s GPU prefetch cushion
			synthErrCh := make(chan error, 1)
			synthCtx, cancelSynth := context.WithCancel(playCtx)
			defer cancelSynth()

			go func() {
				defer close(synthDone)
				defer close(itemCh)
				firstLogged := false
				useFallback := false
				for sentence := range sentenceCh {
					if err := synthCtx.Err(); err != nil {
						synthErrCh <- err
						return
					}
					if !firstLogged {
						firstLogged = true
						log.Printf("🤖 [chat] ai(pcm, ttft=%dms): %s", time.Since(tStart).Milliseconds(), sentence)
					} else {
						log.Printf("🤖 [chat] ai(pcm): %s", sentence)
					}
					if useFallback {
						select {
						case <-synthCtx.Done():
							synthErrCh <- synthCtx.Err()
							return
						case itemCh <- pcmItem{fallbackText: sentence}:
						}
						continue
					}
					emittedAny := false
					if err := pcmTTS.Synthesize24k(synthCtx, sentence, func(chunk []byte) error {
						emittedAny = true
						select {
						case <-synthCtx.Done():
							return synthCtx.Err()
						case itemCh <- pcmItem{chunk: chunk}:
							return nil
						}
					}); err != nil {
						if synthCtx.Err() != nil {
							synthErrCh <- synthCtx.Err()
							return
						}
						log.Printf("⚠️ [chat] local pcm tts failed (%v), falling back to native tts_play.sh", err)
						useFallback = true
						if !emittedAny {
							select {
							case <-synthCtx.Done():
								synthErrCh <- synthCtx.Err()
								return
							case itemCh <- pcmItem{fallbackText: sentence}:
							}
						}
					}
				}
			}()

			startedPCM := false
			firstPCMLogged := false
			pacer := pcmPacer{bytesPerS: pcmBytesPerSec, prebufB: pcmPrebufferBytes}
			stopPCMIfStarted := func(drain bool) {
				if !startedPCM {
					return
				}
				if drain && playCtx.Err() == nil {
					pacer.drain(playCtx, 1500*time.Millisecond)
				}
				if sess != nil {
					_ = sess.StopPlay()
				}
				startedPCM = false
				pacer = pcmPacer{bytesPerS: pcmBytesPerSec, prebufB: pcmPrebufferBytes}
			}
			defer func() {
				cancelSynth()
				<-synthDone
				stopPCMIfStarted(false)
			}()

			var sendErr error
			for item := range itemCh {
				if playCtx.Err() != nil {
					sendErr = playCtx.Err()
					cancelSynth()
					break
				}
				if item.fallbackText != "" {
					waitCueIfActive()
					stopPCMIfStarted(true)
					markAISpeaking()
					if err := playSentence(playCtx, sess, item.fallbackText); err != nil {
						sendErr = err
						cancelSynth()
						break
					}
					continue
				}
				if !startedPCM {
					if sess == nil {
						sendErr = fmt.Errorf("device session is nil")
						cancelSynth()
						break
					}
					waitCueIfActive()
					markAISpeaking()
					if err := sess.StartPlay(device.DefaultPlayConfig()); err != nil {
						sendErr = err
						cancelSynth()
						break
					}
					startedPCM = true
				}
				if !firstPCMLogged {
					firstPCMLogged = true
					log.Printf("🔊 [chat] first pcm chunk sent (ttfa=%dms)", time.Since(tStart).Milliseconds())
				}
				if err := pacer.send(playCtx, item.chunk, sess.SendPlayStream); err != nil {
					sendErr = err
					cancelSynth()
					break
				}
			}

			if sendErr != nil {
				errCh <- sendErr
				return
			}
			select {
			case serr := <-synthErrCh:
				if serr != nil {
					errCh <- serr
					return
				}
			default:
			}
			stopPCMIfStarted(true)
			errCh <- nil
		}()
	} else {
		go func() {
			defer close(errCh)
			firstLogged := false
			switchedToPCM := false
			for sentence := range sentenceCh {
				if err := playCtx.Err(); err != nil {
					errCh <- err
					return
				}
				if switchedToPCM && pcmTTS != nil {
					log.Printf("🤖 [chat] ai(pcm-failover): %s", sentence)
					waitCueIfActive()
					markAISpeaking()
					if err := c.playViaLocalPCM(playCtx, sess, pcmTTS, sentence); err != nil {
						errCh <- err
						return
					}
					continue
				}
				if !firstLogged {
					firstLogged = true
					log.Printf("🤖 [chat] ai (ttft=%dms): %s", time.Since(tStart).Milliseconds(), sentence)
				} else {
					log.Printf("🤖 [chat] ai: %s", sentence)
				}
				if pcmTTS != nil {
					// offline_only online path: dynamic timeout + 0-dropped-sentence failover to local PCM.
					waitCueIfActive()
					markAISpeaking()
					err := sess.PlayTTSContext(playCtx, sentence, nativeTTSTimeoutMs(sentence))
					if err != nil {
						if playCtx.Err() != nil {
							errCh <- playCtx.Err()
							return
						}
						log.Printf("⚠️ [chat] native tts failed (%v), switching to local pcm tts for %v", err, nativeTTSCooldown)
						c.markNativeTTSFailed()
						switchedToPCM = true
						if perr := c.playViaLocalPCM(playCtx, sess, pcmTTS, sentence); perr != nil {
							errCh <- perr
							return
						}
					}
					continue
				}
				waitCueIfActive()
				markAISpeaking()
				if err := playSentence(playCtx, sess, sentence); err != nil {
					errCh <- err
					return
				}
			}
			errCh <- nil
		}()
	}

	var fullReply strings.Builder
	var sentenceBuf strings.Builder
	prefixPlayed := false
	firstClausePending := true

	enqueue := func(sentence string) error {
		sentence = sanitizeForTTS(sentence)
		if sentence == "" {
			return nil
		}
		firstClausePending = false
		cancelCueTimer()
		if !prefixPlayed {
			prefixPlayed = true
			if prefix := strings.TrimSpace(cfg.ReplyPrefix); prefix != "" {
				log.Printf("🤖 [chat] prefix: %s", prefix)
				select {
				case <-playCtx.Done():
					return playCtx.Err()
				case perr, ok := <-errCh:
					if !ok {
						return fmt.Errorf("playback worker exited")
					}
					return perr
				case sentenceCh <- prefix:
				}
			}
		}
		select {
		case <-playCtx.Done():
			return playCtx.Err()
		case perr, ok := <-errCh:
			if !ok {
				return fmt.Errorf("playback worker exited")
			}
			return perr
		case sentenceCh <- sentence:
			return nil
		}
	}

	var silentOK bool
	var recvErr error
	for {
		if err := ctx.Err(); err != nil {
			recvErr = err
			cancelPlay()
			break
		}

		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			recvErr = enqueue(sentenceBuf.String())
			if recvErr != nil {
				cancelPlay()
			}
			break
		}
		if err != nil {
			cancelPlay()
			if ctx.Err() != nil {
				recvErr = ctx.Err()
			} else {
				recvErr = fmt.Errorf("stream recv: %w", err)
			}
			break
		}
		if chunk.Content == "" {
			continue
		}
		if strings.TrimSpace(chunk.Content) == "[SILENT_OK]" {
			silentOK = true
			cancelCueTimer()
			continue
		}

		fullReply.WriteString(chunk.Content)
		sentenceBuf.WriteString(chunk.Content)

		for {
			var sentence, rest string
			var ok bool
			if useClauseSplit && firstClausePending {
				sentence, rest, ok = popFirstClause(sentenceBuf.String(), 3)
			}
			if !ok {
				sentence, rest, ok = popSentence(sentenceBuf.String())
			}
			if !ok {
				break
			}
			sentenceBuf.Reset()
			sentenceBuf.WriteString(rest)
			if recvErr = enqueue(sentence); recvErr != nil {
				break
			}
		}
		if recvErr != nil {
			cancelPlay()
			break
		}
	}
	close(sentenceCh)

	playErr := <-errCh
	notifyTurn := func(interrupted bool) (closeDialog bool, fallbackTriggered bool) {
		if tf, ok := llm.(interface {
			LastTurnFallback(speakerID string) bool
		}); ok {
			fallbackTriggered = tf.LastTurnFallback(speakerID)
		}
		if tn, ok := llm.(interface {
			NotifyTurnFinished(ctx context.Context, speakerID, userText string, interrupted bool) bool
		}); ok {
			closeDialog = tn.NotifyTurnFinished(context.Background(), speakerID, userText, interrupted)
		}
		return closeDialog, fallbackTriggered
	}
	closeDialogNow := func(reason string) {
		c.mu.RLock()
		onExit := c.onDialogExit
		c.mu.RUnlock()
		if onExit != nil {
			onExit()
		}
		if sess != nil {
			go func(target *device.Session) {
				if err := target.FinishDialog(); err != nil {
					log.Printf("⚠️ [chat] finish_dialog failed (%s): %v", reason, err)
				}
			}(sess)
		}
	}
	if recvErr != nil {
		_, _ = notifyTurn(true)
		return fullReply.String(), recvErr
	}
	if playErr != nil {
		_, _ = notifyTurn(true)
		return fullReply.String(), playErr
	}

	if silentOK && fullReply.Len() == 0 && strings.TrimSpace(sentenceBuf.String()) == "" {
		log.Printf("🤫 [chat] silent tool completion (ttft=%dms), closing dialog without TTS", time.Since(tStart).Milliseconds())
		closeDialogNow("SILENT_OK")
		_, _ = notifyTurn(false)
		return "", nil
	}

	closeDialog, fallbackTriggered := notifyTurn(false)
	if closeDialog {
		log.Printf("🔇 [chat] plugin requested dialog close after turn end (e.g. playback resumed)")
		closeDialogNow("OnTurnEnd")
		return fullReply.String(), nil
	}

	trimmedReply := strings.TrimSpace(fullReply.String())
	isClarify := fallbackTriggered || strings.HasSuffix(trimmedReply, "？") || strings.HasSuffix(trimmedReply, "?")
	if isClarify {
		c.mu.RLock()
		onClarify := c.onClarifyReply
		onDone := c.onReplyFinished
		c.mu.RUnlock()
		if onClarify != nil {
			if !onClarify(isFollowUp) {
				log.Printf("😴 [chat] clarify/fallback limit reached (follow_up=%v fallback=%v), closing dialog", isFollowUp, fallbackTriggered)
				closeDialogNow("clarify_limit")
			}
			return fullReply.String(), nil
		}
		if isFollowUp {
			log.Printf("😴 [chat] follow-up clarify/fallback reply (fallback=%v), closing dialog", fallbackTriggered)
			closeDialogNow("clarify_followup")
			return fullReply.String(), nil
		}
		if onDone != nil {
			onDone()
		}
		return fullReply.String(), nil
	}

	c.mu.RLock()
	onDone := c.onReplyFinished
	c.mu.RUnlock()
	if onDone != nil {
		onDone()
	}

	return fullReply.String(), nil
}

func popFirstClause(s string, minRunes int) (sentence, rest string, ok bool) {
	runes := 0
	for i, r := range s {
		runes++
		if runes >= minRunes && (r == '，' || r == '、' || r == '：' || r == ',') {
			end := i + len(string(r))
			return s[:end], s[end:], true
		}
		if isSentenceEnd(r) {
			end := i + len(string(r))
			return s[:end], s[end:], true
		}
	}
	return "", s, false
}

const (
	pcmBytesPerSec    = 48000 // 24kHz mono S16_LE
	pcmPrebufferBytes = 28800 // 600ms (< half of LX06 64 KiB play_ring)
)

type pcmPacer struct {
	start     time.Time
	sentBytes int
	bytesPerS int
	prebufB   int
}

func (p *pcmPacer) send(ctx context.Context, chunk []byte, sendFn func([]byte) error) error {
	if len(chunk) == 0 {
		return nil
	}
	if p.bytesPerS <= 0 {
		p.bytesPerS = pcmBytesPerSec
	}
	if p.start.IsZero() {
		p.start = time.Now()
	}
	elapsed := time.Since(p.start).Seconds()
	leadBytes := p.sentBytes - int(elapsed*float64(p.bytesPerS))
	if leadBytes < 0 {
		// Re-anchor after an underrun gap so the next sentence never bursts past prebufB.
		p.start = time.Now()
		p.sentBytes = 0
		leadBytes = 0
	}
	if leadBytes > p.prebufB {
		waitDur := time.Duration(float64(leadBytes-p.prebufB) / float64(p.bytesPerS) * float64(time.Second))
		if waitDur > 0 {
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	if err := sendFn(chunk); err != nil {
		return err
	}
	p.sentBytes += len(chunk)
	return nil
}

func (p *pcmPacer) drain(ctx context.Context, maxDrain time.Duration) {
	if p.start.IsZero() || p.sentBytes <= 0 || ctx.Err() != nil {
		return
	}
	bps := p.bytesPerS
	if bps <= 0 {
		bps = pcmBytesPerSec
	}
	remBytes := p.sentBytes - int(time.Since(p.start).Seconds()*float64(bps))
	if remBytes <= 0 {
		return
	}
	waitDur := time.Duration(float64(remBytes)/float64(bps)*float64(time.Second)) + 120*time.Millisecond
	if waitDur > maxDrain {
		waitDur = maxDrain
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// playViaLocalPCM synthesizes and paces a single utterance via local 24kHz PCM TTS.
func (c *ChatSkill) playViaLocalPCM(ctx context.Context, sess *device.Session, pcmTTS provider.PCMStreamTTS, text string) error {
	started := false
	pacer := pcmPacer{bytesPerS: pcmBytesPerSec, prebufB: pcmPrebufferBytes}
	err := pcmTTS.Synthesize24k(ctx, text, func(chunk []byte) error {
		if !started {
			if serr := sess.StartPlay(device.DefaultPlayConfig()); serr != nil {
				return serr
			}
			started = true
		}
		return pacer.send(ctx, chunk, sess.SendPlayStream)
	})
	if err != nil {
		if started {
			_ = sess.StopPlay()
		}
		return err
	}
	if started {
		pacer.drain(ctx, 1500*time.Millisecond)
		_ = sess.StopPlay()
	}
	return nil
}

// SpeakProactive speaks a proactive notification (e.g. scheduled reminder or exit farewell).
// Respects tts.mode="offline_only": uses native device TTS when online and falls back seamlessly
// to local PCM TTS on error or while cooling/offline.
func (c *ChatSkill) SpeakProactive(ctx context.Context, sess *device.Session, text string) error {
	text = sanitizeForTTS(text)
	if text == "" {
		return nil
	}
	if sess == nil {
		return fmt.Errorf("device session is nil")
	}
	sess.SetAISpeaking(true)
	defer sess.SetAISpeaking(false)

	cfg, llm, _, _ := c.snapshot()
	pcmTTS := c.pcmTTSSnapshot()
	if pcmTTS == nil {
		return playSentence(ctx, sess, text)
	}
	if !c.shouldUseLocalPCM(cfg, llm) {
		err := sess.PlayTTSContext(ctx, text, nativeTTSTimeoutMs(text))
		if err == nil || ctx.Err() != nil {
			return err
		}
		log.Printf("⚠️ [chat] proactive native tts failed (%v), switching to local pcm tts for %v", err, nativeTTSCooldown)
		c.markNativeTTSFailed()
		return c.playViaLocalPCM(ctx, sess, pcmTTS, text)
	}
	started := false
	emitted := false
	pacer := pcmPacer{bytesPerS: pcmBytesPerSec, prebufB: pcmPrebufferBytes}
	err := pcmTTS.Synthesize24k(ctx, text, func(chunk []byte) error {
		emitted = true
		if !started {
			if serr := sess.StartPlay(device.DefaultPlayConfig()); serr != nil {
				return serr
			}
			started = true
		}
		return pacer.send(ctx, chunk, sess.SendPlayStream)
	})
	if err != nil {
		if started {
			_ = sess.StopPlay()
		}
		if ctx.Err() == nil && !emitted {
			log.Printf("⚠️ [chat] proactive pcm tts failed (%v), falling back to native tts_play.sh", err)
			return playSentence(ctx, sess, text)
		}
		return err
	}
	if started {
		pacer.drain(ctx, 1500*time.Millisecond)
		_ = sess.StopPlay()
	}
	return nil
}

func playSentence(ctx context.Context, sess *device.Session, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sess == nil {
		return fmt.Errorf("device session is nil")
	}
	return sess.PlayTTSContext(ctx, text, device.DefaultPlayTTSTimeoutMs)
}

func popSentence(s string) (sentence, rest string, ok bool) {
	for i, r := range s {
		if isSentenceEnd(r) {
			end := i + len(string(r))
			return s[:end], s[end:], true
		}
	}
	return "", s, false
}

func isSentenceEnd(r rune) bool {
	switch r {
	case '。', '！', '？', '；', '\n', '.', '!', '?':
		return true
	default:
		return false
	}
}

var (
	xmlTagRe       = regexp.MustCompile(`</?[a-zA-Z_][a-zA-Z0-9_:-]*>`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	mdListPrefixRe = regexp.MustCompile(`(?m)^\s*(?:[-*+>|]|\d+[.)、])\s+`)
)

func isEmojiOrSymbol(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF:
		return true
	case r >= 0x2600 && r <= 0x27BF:
		return true
	case r >= 0x2300 && r <= 0x23FF:
		return true
	case r >= 0x2B00 && r <= 0x2BFF:
		return true
	case r >= 0xFE00 && r <= 0xFE0F:
		return true
	case r == 0x200D || r == 0x20E3:
		return true
	case r >= 0xE0020 && r <= 0xE007F:
		return true
	default:
		return false
	}
}

// sanitizeForTTS strips XML/control tags, Markdown formatting, emoji/pictographs, and returns "" for symbol-only chunks.
func sanitizeForTTS(s string) string {
	s = xmlTagRe.ReplaceAllString(s, "")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdListPrefixRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	hasContent := false
	lastSpace := false
	for _, r := range s {
		if isEmojiOrSymbol(r) || r == '*' || r == '_' || r == '`' || r == '#' || r == '~' {
			continue
		}
		if unicode.IsSpace(r) {
			if b.Len() > 0 && !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasContent = true
		}
		b.WriteRune(r)
		lastSpace = false
	}
	if !hasContent {
		return ""
	}
	return strings.TrimSpace(b.String())
}

func isBareWakeWord(text string) bool {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	switch b.String() {
	case "小智", "小智小智", "小子", "小子小子", "小志", "小志小志", "小治", "小治小治", "小知", "小知小知", "小做", "小做小做", "小车小车":
		return true
	default:
		return false
	}
}

func (c *ChatSkill) buildMessages(ctx context.Context, cfg *gateway.Config, mem *memory.Store, speakerID, userText string) []provider.ChatMessage {
	now := c.nowFunc().In(loadTZ(cfg.Prompt.Timezone))
	timeLine := ""
	if cfg.Prompt.InjectTime {
		timeLine = currentTimeLine(now)
	}

	sys := cfg.Prompt.System
	if timeLine != "" {
		if sys != "" {
			sys += "\n"
		}
		sys += timeLine
	}
	if strings.Contains(sys, "{{now}}") || strings.Contains(sys, "{{date}}") {
		sys = strings.ReplaceAll(sys, "{{now}}", now.Format("2006年1月2日 15:04"))
		sys = strings.ReplaceAll(sys, "{{date}}", now.Format("2006年1月2日"))
	}

	if mem != nil && cfg.Memory.Enabled {
		factsLimit := cfg.Memory.FactsMaxInPrompt
		if factsLimit <= 0 {
			factsLimit = 20
		}
		if facts, err := mem.ListFacts(ctx, speakerID, factsLimit, 0); err == nil && len(facts) > 0 {
			if block := memory.FormatFactsPrompt(speakerID, facts); block != "" {
				if sys != "" {
					sys += "\n\n"
				}
				sys += block
			}
		}
	}

	var hist []provider.ChatMessage
	if cfg.Context.HistoryMaxLength > 0 {
		if mem != nil && cfg.Memory.Enabled {
			if records, err := mem.RecentMessages(ctx, speakerID, cfg.Context.HistoryMaxLength); err == nil {
				hist = make([]provider.ChatMessage, 0, len(records))
				for _, r := range records {
					hist = append(hist, provider.ChatMessage{Role: r.Role, Content: r.Content})
				}
			}
		} else {
			c.historyMu.Lock()
			src := c.histories[speakerID]
			hist = append([]provider.ChatMessage(nil), src...)
			if len(hist) > cfg.Context.HistoryMaxLength {
				hist = hist[len(hist)-cfg.Context.HistoryMaxLength:]
			}
			c.historyMu.Unlock()
		}
	}

	msgs := make([]provider.ChatMessage, 0, len(hist)+2)
	if sys != "" {
		msgs = append(msgs, provider.ChatMessage{Role: provider.RoleSystem, Content: sys})
	}
	msgs = append(msgs, hist...)

	userContent := userText
	if timeLine != "" {
		userContent = timeLine + "\n" + userText
	}
	msgs = append(msgs, provider.ChatMessage{Role: provider.RoleUser, Content: userContent})
	return msgs
}

func (c *ChatSkill) appendHistory(speakerID, role, content string, maxLen int) {
	if maxLen <= 0 {
		return
	}
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	if c.histories == nil {
		c.histories = make(map[string][]provider.ChatMessage)
	}
	h := append(c.histories[speakerID], provider.ChatMessage{Role: role, Content: content})
	if len(h) > maxLen {
		h = h[len(h)-maxLen:]
	}
	c.histories[speakerID] = h
}

func loadTZ(name string) *time.Location {
	if name == "" {
		name = "Asia/Shanghai"
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

func currentTimeLine(now time.Time) string {
	wd := [...]string{"日", "一", "二", "三", "四", "五", "六"}[now.Weekday()]
	return fmt.Sprintf("[当前时间：%d年%d月%d日 星期%s %02d:%02d]",
		now.Year(), int(now.Month()), now.Day(), wd, now.Hour(), now.Minute())
}
