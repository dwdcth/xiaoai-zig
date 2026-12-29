package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"yinxiang/server-go/internal/admin"
	"yinxiang/server-go/internal/agent"
	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/einoagent"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/httpx"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
	"yinxiang/server-go/internal/skill"
)

type weatherFetcherAdapter struct {
	mu      sync.RWMutex
	proxy   string
	timeout time.Duration
	fetcher *skill.OpenMeteoFetcher
}

func newWeatherFetcherAdapter(proxy string, timeoutSec int) *weatherFetcherAdapter {
	if timeoutSec <= 0 {
		timeoutSec = 8
	}
	timeout := time.Duration(timeoutSec) * time.Second
	return &weatherFetcherAdapter{
		proxy:   strings.TrimSpace(proxy),
		timeout: timeout,
		fetcher: skill.NewOpenMeteoFetcher(proxy, timeout),
	}
}

func (a *weatherFetcherAdapter) Update(proxy string, timeoutSec int) {
	if timeoutSec <= 0 {
		timeoutSec = 8
	}
	nextProxy := strings.TrimSpace(proxy)
	nextTimeout := time.Duration(timeoutSec) * time.Second
	a.mu.RLock()
	same := a.proxy == nextProxy && a.timeout == nextTimeout
	a.mu.RUnlock()
	if same {
		return
	}
	next := skill.NewOpenMeteoFetcher(nextProxy, nextTimeout)
	a.mu.Lock()
	a.proxy = nextProxy
	a.timeout = nextTimeout
	a.fetcher = next
	a.mu.Unlock()
}

func (a *weatherFetcherAdapter) Fetch(ctx context.Context, city string, dayOffset int) (einoagent.WeatherReport, error) {
	a.mu.RLock()
	f := a.fetcher
	a.mu.RUnlock()
	rep, err := f.Fetch(ctx, city, dayOffset)
	if err != nil {
		return einoagent.WeatherReport{}, err
	}
	return einoagent.WeatherReport{
		City:        rep.City,
		DayLabel:    rep.DayLabel,
		Condition:   rep.Condition,
		TempMinC:    rep.TempMinC,
		TempMaxC:    rep.TempMaxC,
		CurrentTemp: rep.CurrentTemp,
	}, nil
}

func main() {
	configPath := flag.String("config", "config.yaml", "path to YAML config file")
	watchInterval := flag.Duration("watch-interval", time.Second, "config hot-reload poll interval (0 disables polling)")
	flag.Parse()

	resolvedPath, err := filepath.Abs(*configPath)
	if err != nil {
		log.Fatalf("❌ resolve config path: %v", err)
	}
	baseDir := filepath.Dir(resolvedPath)

	cfg, err := gateway.LoadConfig(resolvedPath)
	if err != nil {
		log.Fatalf("❌ load config: %v", err)
	}

	var memStore *memory.Store
	dataDir := filepath.Join(baseDir, "data")
	if cfg.Memory.Enabled {
		dbPath := cfg.Memory.DBPath
		if dbPath != ":memory:" && !filepath.IsAbs(dbPath) {
			dbPath = filepath.Join(baseDir, dbPath)
		}
		memStore, err = memory.Open(dbPath)
		if err != nil {
			log.Fatalf("❌ init memory store: %v", err)
		}
		defer func() { _ = memStore.Close() }()
		if dbPath != ":memory:" {
			dataDir = filepath.Dir(memStore.Path())
		}
		log.Printf("🧠 memory store opened: %s", memStore.Path())
	}

	soulStore, err := einoagent.NewSoulStore(dataDir)
	if err != nil {
		log.Fatalf("❌ init soul store: %v", err)
	}
	log.Printf("🪪 soul persona ready: %s", soulStore.SoulPath())

	var sess *device.Session
	musicSkill := skill.NewMusicSkill(cfg.Music, nil)
	musicSkill.SetConfigBaseDir(baseDir)
	if err := musicSkill.ReloadConfig(cfg); err != nil {
		log.Fatalf("❌ resolve music config: %v", err)
	}

	weatherAdapter := newWeatherFetcherAdapter(cfg.Proxy, cfg.Weather.TimeoutSec)
	skillsDir := filepath.Join(baseDir, "skills")

	cfgMgr := gateway.NewConfigManager(resolvedPath, cfg)
	musicSkill.SetConfigGetter(cfgMgr.Config)

	llmProvider, llmInfo, einoAg, err := buildLLMProvider(
		context.Background(), cfgMgr, cfg, memStore, soulStore, musicSkill, weatherAdapter, skillsDir,
	)
	if err != nil {
		log.Fatalf("❌ init llm provider: %v", err)
	}

	var providerMu sync.RWMutex
	activeLLM := llmProvider
	activeProvider := llmInfo
	activeEino := einoAg
	defer func() {
		providerMu.RLock()
		cur := activeLLM
		providerMu.RUnlock()
		if closer, ok := cur.(provider.LLMCloser); ok {
			_ = closer.Close()
		}
	}()

	chatSkill := skill.NewChatSkill(cfg, llmProvider, llmInfo.Model)
	chatSkill.SetMemory(memStore)
	if pcmTTS, err := buildPCMTTS(cfg); err != nil {
		log.Printf("⚠️ init pcm tts failed (falling back to native tts_play.sh): %v", err)
	} else {
		chatSkill.SetPCMTTS(pcmTTS)
	}

	asrSkill := skill.NewASRSkill(cfg.ASR, cfg.Proxy, nil)

	// Layer 0 exact reflex (ASR + Music exact short commands) -> Eino brain (ChatSkill).
	// Weather regex interceptor removed; weather is now handled by Eino WeatherPlugin.
	router := skill.NewRouter(asrSkill, musicSkill, chatSkill)
	router.SetConfigGetter(cfgMgr.Config)
	asrSkill.SetControlChecker(func(text string) bool {
		c := cfgMgr.Config()
		dec, _ := c.DecideInstruction(text)
		if dec == gateway.InstructionDecisionInterruptOnly || dec == gateway.InstructionDecisionExit {
			return true
		}
		return skill.IsExactReflexCommandWithConfig(text, c)
	})
	asrSkill.SetDispatcher(router.DispatchEvent)
	asrSkill.SetBargeInHandler(chatSkill.InterruptAsync)
	chatSkill.SetOnReplyFinished(asrSkill.ExtendWakeWindow)
	chatSkill.SetOnClarifyReply(asrSkill.ExtendWakeWindowForClarify)
	chatSkill.SetOnDialogExit(asrSkill.CloseWakeWindow)
	musicSkill.SetOnDialogClose(asrSkill.CloseWakeWindow)

	combinedSkills := func() []string {
		names := router.Names()
		providerMu.RLock()
		ea := activeEino
		providerMu.RUnlock()
		if ea != nil {
			names = append(names, ea.SkillNames()...)
		}
		return names
	}

	var greetingMu sync.Mutex
	var greetingCancel context.CancelFunc
	var deviceIPMu sync.RWMutex
	var lastDeviceIP string

	srv := gateway.NewServer(cfgMgr, gateway.ServerCallbacks{
		OnConnect: func(connCtx context.Context, r *http.Request, host string, _ bool) {
			if r != nil && r.RemoteAddr != "" {
				ip := r.RemoteAddr
				if h, _, splitErr := net.SplitHostPort(r.RemoteAddr); splitErr == nil {
					ip = h
				}
				deviceIPMu.Lock()
				lastDeviceIP = ip
				deviceIPMu.Unlock()
			}
			if host != "" {
				musicSkill.SetBaseURLForConnection(host)
			}

			if cfgMgr.Config().ASR.Enabled && cfgMgr.Config().ASR.AutoStartRecord {
				go func() {
					if err := sess.StartRecording(device.DefaultRecordingConfig()); err != nil && connCtx.Err() == nil {
						log.Printf("⚠️ start_recording failed: %v", err)
					} else {
						log.Printf("🎙️ auto start_recording enabled (asr=%s)", cfgMgr.Config().ASR.BaseURL)
					}
				}()
			}

			greetingMu.Lock()
			if greetingCancel != nil {
				greetingCancel()
			}
			greetCtx, cancel := context.WithCancel(connCtx)
			greetingCancel = cancel
			greetingMu.Unlock()

			go func() {
				if greetCtx.Err() != nil {
					return
				}
				curCfg := cfgMgr.Config()
				if curCfg.ASR.Enabled {
					log.Printf("🔕 skipping greeting (local wake prompt active with ASR enabled)")
					return
				}
				greeting := curCfg.Greeting
				if greeting == "" {
					log.Printf("🔕 skipping greeting (empty)")
					return
				}
				log.Printf("👋 playing greeting: %q", greeting)
				if err := sess.PlayTTSContext(greetCtx, greeting, 15000); err != nil && greetCtx.Err() == nil {
					log.Printf("⚠️ greeting failed: %v", err)
				}
			}()
		},
		OnDisconnect: func(active bool) {
			if active {
				greetingMu.Lock()
				if greetingCancel != nil {
					greetingCancel()
					greetingCancel = nil
				}
				greetingMu.Unlock()
				router.StopAll()
			}
		},
	})

	sess = device.NewSession(srv.Manager())
	sess.Attach()
	router.Attach(sess)
	reminderSvc := agent.NewReminderService(memStore, sess, chatSkill.SpeakProactive)

	if cfg.Admin.Enabled {
		adm := admin.NewServer(admin.Dependencies{
			ConfigManager: cfgMgr,
			Memory:        memStore,
			Session:       sess,
			Soul:          soulStore,
			SkillsDir:     skillsDir,
			ConnectedFunc: srv.Manager().HasConnection,
			DeviceIPFunc: func() string {
				deviceIPMu.RLock()
				defer deviceIPMu.RUnlock()
				return lastDeviceIP
			},
			ProviderFunc: func() admin.ProviderInfo {
				providerMu.RLock()
				defer providerMu.RUnlock()
				return activeProvider
			},
			SkillsFunc: combinedSkills,
			ReloadSkillsFunc: func() {
				providerMu.RLock()
				ea := activeEino
				providerMu.RUnlock()
				if ea != nil {
					ea.ReloadExternalSkills()
				}
			},
			MusicFunc: musicSkill.Status,
		})
		srv.Mount("/admin", adm, true)
		srv.Mount("/admin/", adm, true)
	}

	cfgMgr.OnReload(func(oldCfg, newCfg *gateway.Config) error {
		weatherAdapter.Update(newCfg.Proxy, newCfg.Weather.TimeoutSec)

		var nextLLM provider.LLMProvider
		var nextInfo admin.ProviderInfo
		var nextEino *einoagent.EinoAgent
		llmChanged := oldCfg.LLM != newCfg.LLM ||
			oldCfg.Proxy != newCfg.Proxy ||
			oldCfg.Weather.DefaultCity != newCfg.Weather.DefaultCity ||
			oldCfg.Agent.Enabled != newCfg.Agent.Enabled ||
			oldCfg.Agent.MaxSteps != newCfg.Agent.MaxSteps ||
			oldCfg.Agent.SearchProvider != newCfg.Agent.SearchProvider ||
			oldCfg.Agent.SearchAPIKey != newCfg.Agent.SearchAPIKey ||
			oldCfg.Agent.SearxngURL != newCfg.Agent.SearxngURL ||
			oldCfg.Agent.FallbackBaseURL != newCfg.Agent.FallbackBaseURL ||
			oldCfg.Agent.FallbackAPIKey != newCfg.Agent.FallbackAPIKey ||
			oldCfg.Agent.FallbackModel != newCfg.Agent.FallbackModel ||
			oldCfg.Agent.FallbackTimeoutSec != newCfg.Agent.FallbackTimeoutSec ||
			oldCfg.Agent.EffectiveVoiceMaxTokens() != newCfg.Agent.EffectiveVoiceMaxTokens() ||
			oldCfg.Agent.EffectiveFailoverCooldownSec() != newCfg.Agent.EffectiveFailoverCooldownSec()
		if llmChanged {
			var err error
			nextLLM, nextInfo, nextEino, err = buildLLMProvider(
				context.Background(), cfgMgr, newCfg, memStore, soulStore, musicSkill, weatherAdapter, skillsDir,
			)
			if err != nil {
				return err
			}
		} else {
			providerMu.RLock()
			ea := activeEino
			providerMu.RUnlock()
			if ea != nil {
				ea.ReloadExternalSkills()
			}
		}

		ttsChanged := oldCfg.TTS != newCfg.TTS || oldCfg.Proxy != newCfg.Proxy
		var nextTTS provider.PCMStreamTTS
		if ttsChanged {
			var err error
			nextTTS, err = buildPCMTTS(newCfg)
			if err != nil {
				if closer, ok := nextLLM.(provider.LLMCloser); ok {
					_ = closer.Close()
				}
				return err
			}
		}
		if err := router.ReloadConfig(newCfg); err != nil {
			if closer, ok := nextLLM.(provider.LLMCloser); ok {
				_ = closer.Close()
			}
			return err
		}
		if ttsChanged {
			chatSkill.SetPCMTTS(nextTTS)
		}
		if llmChanged {
			chatSkill.UpdateLLM(nextLLM, nextInfo.Model)
			providerMu.Lock()
			prevLLM := activeLLM
			activeLLM = nextLLM
			activeProvider = nextInfo
			activeEino = nextEino
			providerMu.Unlock()
			if closer, ok := prevLLM.(provider.LLMCloser); ok {
				_ = closer.Close()
			}
		}
		return nil
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := router.StartAll(ctx); err != nil {
		log.Printf("⚠️ skill start failed: %v", err)
	}
	defer func() {
		if err := router.ShutdownAll(); err != nil {
			log.Printf("⚠️ skill shutdown failed: %v", err)
		}
	}()
	if memStore != nil && cfg.Agent.Enabled && cfg.Agent.EnableReminderTool {
		reminderSvc.Start(ctx)
		defer reminderSvc.Stop()
	}

	if *watchInterval > 0 {
		go cfgMgr.WatchFile(ctx, *watchInterval)
	}

	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go func() {
		defer signal.Stop(sighup)
		for {
			select {
			case <-ctx.Done():
				return
			case <-sighup:
				res, err := cfgMgr.ReloadFromFile()
				if err != nil {
					log.Printf("⚠️ SIGHUP config reload failed: %v", err)
					continue
				}
				providerMu.RLock()
				ea := activeEino
				providerMu.RUnlock()
				if ea != nil {
					ea.ReloadExternalSkills()
				}
				log.Printf("♻️ config reloaded via SIGHUP (hooks=%d, restart_required=%v)", res.HooksApplied, res.RestartRequired)
			}
		}
	}()

	log.Printf("🚀 yinxiang server-go starting (CloudWeGo Eino kernel)")
	log.Printf("   listen: %s", cfg.Server.Addr())
	log.Printf("   llm: provider=%s model=%s endpoint=%s", llmInfo.Name, llmInfo.Model, llmInfo.Endpoint)
	log.Printf("   skills: %v (admin=%v asr=%v tts=%v agent=%v music=%v weather=%v memory=%v)",
		combinedSkills(), cfg.Admin.Enabled, cfg.ASR.Enabled, cfg.TTS.Enabled, cfg.Agent.Enabled, cfg.Music.Enabled, cfg.Weather.Enabled, cfg.Memory.Enabled)
	log.Printf("   keywords: call_ai=%v interrupt=%v match=%s kws=%v",
		cfg.CallAIKeywords, cfg.Interrupt.Keywords, cfg.Interrupt.MatchMode, cfg.Interrupt.KwsInterrupt)
	if cfg.Admin.Enabled && !cfg.Auth.RequiresAuth() {
		log.Printf("⚠️ [security] auth.users is empty; /admin and WebSocket endpoints are unauthenticated on LAN!")
	}

	if err := srv.ListenAndServe(ctx); err != nil {
		log.Fatalf("❌ server error: %v", err)
	}
	log.Printf("👋 server stopped")
}

func providerInfoFrom(name string, p provider.LLMProvider) admin.ProviderInfo {
	info := admin.ProviderInfo{Name: name}
	if meta, ok := p.(provider.LLMProviderMetadata); ok {
		info.Model = meta.Model()
		info.Endpoint = meta.Endpoint()
	}
	return info
}

func buildPCMTTS(cfg *gateway.Config) (provider.PCMStreamTTS, error) {
	if !cfg.TTS.Enabled || strings.TrimSpace(cfg.TTS.Endpoint) == "" {
		return nil, nil
	}
	timeout := cfg.TTS.TimeoutSec
	if timeout <= 0 {
		timeout = 15
	}
	client, err := httpx.NewClient(httpx.ClientOptions{
		Proxy:                 cfg.Proxy,
		ResponseHeaderTimeout: time.Duration(timeout) * time.Second,
	})
	if err != nil {
		return nil, err
	}
	return &provider.OpenAIPCMTTS{
		Endpoint:    strings.TrimSpace(cfg.TTS.Endpoint),
		Model:       cfg.TTS.Model,
		Voice:       cfg.TTS.Voice,
		Language:    cfg.TTS.Language,
		APIKey:      strings.TrimSpace(cfg.TTS.APIKey),
		TrimSilence: true,
		HTTPClient:  client,
	}, nil
}

func buildLLMProvider(
	ctx context.Context,
	cfgMgr *gateway.ConfigManager,
	cfg *gateway.Config,
	memStore *memory.Store,
	soulStore *einoagent.SoulStore,
	musicSkill *skill.MusicSkill,
	weatherFetcher einoagent.WeatherFetcher,
	skillsDir string,
) (provider.LLMProvider, admin.ProviderInfo, *einoagent.EinoAgent, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.LLM.Provider), "echo") {
		echo := provider.NewEchoProvider(provider.EchoConfig{
			Model: cfg.LLM.Model,
		})
		return echo, providerInfoFrom(echo.Name(), echo), nil, nil
	}

	bundle, err := einoagent.NewModelBundle(ctx, einoagent.ModelBundleConfig{
		Provider:            cfg.LLM.Provider,
		BaseURL:             cfg.LLM.BaseURL,
		APIKey:              cfg.LLM.APIKey,
		Model:               cfg.LLM.Model,
		Proxy:               cfg.Proxy,
		MaxTokens:           cfg.Agent.EffectiveVoiceMaxTokens(),
		FallbackBaseURL:     cfg.Agent.FallbackBaseURL,
		FallbackAPIKey:      cfg.Agent.FallbackAPIKey,
		FallbackModel:       cfg.Agent.FallbackModel,
		FallbackTimeoutSec:  cfg.Agent.FallbackTimeoutSec,
		FailoverCooldownSec: cfg.Agent.EffectiveFailoverCooldownSec(),
	})
	if err != nil {
		return nil, admin.ProviderInfo{}, nil, err
	}

	var plugins []einoagent.SkillPlugin
	if musicSkill != nil {
		mp, err := einoagent.NewMusicPlugin(musicSkill)
		if err != nil {
			return nil, admin.ProviderInfo{}, nil, err
		}
		mp.SetConfigGetter(cfgMgr.Config)
		plugins = append(plugins, mp)
	}
	if weatherFetcher != nil {
		wp, err := einoagent.NewWeatherPlugin(weatherFetcher, cfg.Weather.DefaultCity)
		if err != nil {
			return nil, admin.ProviderInfo{}, nil, err
		}
		plugins = append(plugins, wp)
	}
	if memStore != nil {
		rp, err := einoagent.NewReminderPlugin(memStore)
		if err != nil {
			return nil, admin.ProviderInfo{}, nil, err
		}
		plugins = append(plugins, rp)
	}
	if memStore != nil || soulStore != nil {
		mip, err := einoagent.NewMemoryIdentityPlugin(memStore, soulStore)
		if err != nil {
			return nil, admin.ProviderInfo{}, nil, err
		}
		plugins = append(plugins, mip)
	}
	webP, err := einoagent.NewWebPlugin(agent.WebToolConfig{
		SearchProvider: cfg.Agent.SearchProvider,
		SearchAPIKey:   cfg.Agent.SearchAPIKey,
		SearxngURL:     cfg.Agent.SearxngURL,
		Proxy:          cfg.Proxy,
	})
	if err != nil {
		return nil, admin.ProviderInfo{}, nil, err
	}
	plugins = append(plugins, webP)

	ea, err := einoagent.NewEinoAgent(einoagent.Config{
		Bundle:         bundle,
		ConfigGetter:   cfgMgr.Config,
		Memory:         memStore,
		Soul:           soulStore,
		BuiltinPlugins: plugins,
		SkillsDir:      skillsDir,
		MaxSteps:       cfg.Agent.MaxSteps,
		EnableReminder: cfg.Agent.Enabled && cfg.Agent.EnableReminderTool,
	})
	if err != nil {
		return nil, admin.ProviderInfo{}, nil, err
	}
	return ea, providerInfoFrom(ea.Name(), ea), ea, nil
}
