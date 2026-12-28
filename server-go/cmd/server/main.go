package main

import (
	"context"
	"flag"
	"log"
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
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/httpx"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
	"yinxiang/server-go/internal/skill"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to YAML config file")
	watchInterval := flag.Duration("watch-interval", time.Second, "config hot-reload poll interval (0 disables polling)")
	flag.Parse()

	resolvedPath, err := filepath.Abs(*configPath)
	if err != nil {
		log.Fatalf("❌ resolve config path: %v", err)
	}

	cfg, err := gateway.LoadConfig(resolvedPath)
	if err != nil {
		log.Fatalf("❌ load config: %v", err)
	}

	var memStore *memory.Store
	if cfg.Memory.Enabled {
		dbPath := cfg.Memory.DBPath
		if dbPath != ":memory:" && !filepath.IsAbs(dbPath) {
			dbPath = filepath.Join(filepath.Dir(resolvedPath), dbPath)
		}
		memStore, err = memory.Open(dbPath)
		if err != nil {
			log.Fatalf("❌ init memory store: %v", err)
		}
		defer func() { _ = memStore.Close() }()
		log.Printf("🧠 memory store opened: %s", memStore.Path())
	}

	var sess *device.Session
	musicSkill := skill.NewMusicSkill(cfg.Music, nil)
	musicSkill.SetConfigBaseDir(filepath.Dir(resolvedPath))
	if err := musicSkill.ReloadConfig(cfg); err != nil {
		log.Fatalf("❌ resolve music config: %v", err)
	}

	llmProvider, llmInfo, err := buildLLMProvider(cfg, memStore, musicSkill)
	if err != nil {
		log.Fatalf("❌ init llm provider: %v", err)
	}

	var providerMu sync.RWMutex
	activeLLM := llmProvider
	activeProvider := llmInfo
	defer func() {
		providerMu.RLock()
		cur := activeLLM
		providerMu.RUnlock()
		if closer, ok := cur.(provider.LLMCloser); ok {
			_ = closer.Close()
		}
	}()

	cfgMgr := gateway.NewConfigManager(resolvedPath, cfg)
	chatSkill := skill.NewChatSkill(cfg, llmProvider, llmInfo.Model)
	chatSkill.SetMemory(memStore)
	if pcmTTS, err := buildPCMTTS(cfg); err != nil {
		log.Printf("⚠️ init pcm tts failed (falling back to native tts_play.sh): %v", err)
	} else {
		chatSkill.SetPCMTTS(pcmTTS)
	}

	weatherSkill := skill.NewWeatherSkill(cfg.Weather, cfg.Proxy, nil)
	asrSkill := skill.NewASRSkill(cfg.ASR, cfg.Proxy, nil)

	router := skill.NewRouter(asrSkill, musicSkill, weatherSkill, chatSkill)
	router.SetConfigGetter(cfgMgr.Config)
	asrSkill.SetControlChecker(func(text string) bool {
		c := cfgMgr.Config()
		dec, _ := c.DecideInstruction(text)
		if dec == gateway.InstructionDecisionInterruptOnly || dec == gateway.InstructionDecisionExit {
			return true
		}
		if strings.Contains(text, "播放") || strings.Contains(text, "声音") || strings.Contains(text, "音量") ||
			strings.Contains(text, "暂停") || strings.Contains(text, "继续") || strings.Contains(text, "下一首") ||
			strings.Contains(text, "上一首") || strings.Contains(text, "停止") {
			return true
		}
		return false
	})
	asrSkill.SetDispatcher(router.DispatchEvent)
	asrSkill.SetBargeInHandler(chatSkill.InterruptAsync)
	chatSkill.SetOnReplyFinished(asrSkill.ExtendWakeWindow)
	chatSkill.SetOnDialogExit(asrSkill.CloseWakeWindow)
	musicSkill.SetOnDialogClose(asrSkill.CloseWakeWindow)
	weatherSkill.SetOnDialogClose(asrSkill.CloseWakeWindow)

	var greetingMu sync.Mutex
	var greetingCancel context.CancelFunc

	srv := gateway.NewServer(cfgMgr, gateway.ServerCallbacks{
		OnConnect: func(connCtx context.Context, _ *http.Request, host string, _ bool) {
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
			ConnectedFunc: srv.Manager().HasConnection,
			ProviderFunc: func() admin.ProviderInfo {
				providerMu.RLock()
				defer providerMu.RUnlock()
				return activeProvider
			},
			SkillsFunc: router.Names,
			MusicFunc:  musicSkill.Status,
		})
		srv.Mount("/admin", adm, true)
		srv.Mount("/admin/", adm, true)
	}

	cfgMgr.OnReload(func(oldCfg, newCfg *gateway.Config) error {
		var nextLLM provider.LLMProvider
		var nextInfo admin.ProviderInfo
		llmChanged := oldCfg.LLM != newCfg.LLM ||
			oldCfg.Agent != newCfg.Agent ||
			oldCfg.Proxy != newCfg.Proxy
		if llmChanged {
			var err error
			nextLLM, nextInfo, err = buildLLMProvider(newCfg, memStore, musicSkill)
			if err != nil {
				return err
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
				log.Printf("♻️ config reloaded via SIGHUP (hooks=%d, restart_required=%v)", res.HooksApplied, res.RestartRequired)
			}
		}
	}()

	log.Printf("🚀 yinxiang server-go starting")
	log.Printf("   listen: %s", cfg.Server.Addr())
	log.Printf("   llm: provider=%s model=%s endpoint=%s", llmInfo.Name, llmInfo.Model, llmInfo.Endpoint)
	log.Printf("   skills: %v (admin=%v asr=%v tts=%v agent=%v music=%v weather=%v memory=%v)",
		router.Names(), cfg.Admin.Enabled, cfg.ASR.Enabled, cfg.TTS.Enabled, cfg.Agent.Enabled, cfg.Music.Enabled, cfg.Weather.Enabled, cfg.Memory.Enabled)
	log.Printf("   keywords: call_ai=%v interrupt=%v match=%s kws=%v",
		cfg.CallAIKeywords, cfg.Interrupt.Keywords, cfg.Interrupt.MatchMode, cfg.Interrupt.KwsInterrupt)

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

func buildLLMProvider(cfg *gateway.Config, memStore *memory.Store, musicSkill *skill.MusicSkill) (provider.LLMProvider, admin.ProviderInfo, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.LLM.Provider), "echo") {
		echo := provider.NewEchoProvider(provider.EchoConfig{
			Model: cfg.LLM.Model,
		})
		return echo, providerInfoFrom(echo.Name(), echo), nil
	}

	primaryTimeout := 0
	var fallbackLLM provider.LLMProvider
	if fbURL := strings.TrimSpace(cfg.Agent.FallbackBaseURL); fbURL != "" {
		primaryTimeout = cfg.Agent.FallbackTimeoutSec
		if primaryTimeout <= 0 {
			primaryTimeout = 4
		}
		fbModel := strings.TrimSpace(cfg.Agent.FallbackModel)
		if fbModel == "" {
			fbModel = "local-npu"
		}
		fb, ferr := provider.NewOpenAIProvider(provider.OpenAIConfig{
			Provider:   "local-npu",
			BaseURL:    fbURL,
			APIKey:     cfg.Agent.FallbackAPIKey,
			Model:      fbModel,
			TimeoutSec: 30,
		})
		if ferr != nil {
			log.Printf("⚠️ init fallback LLM failed (%s): %v", fbURL, ferr)
		} else {
			fallbackLLM = fb
		}
	}

	oa, err := provider.NewOpenAIProvider(provider.OpenAIConfig{
		Provider:   cfg.LLM.Provider,
		BaseURL:    cfg.LLM.BaseURL,
		APIKey:     cfg.LLM.APIKey,
		Model:      cfg.LLM.Model,
		Proxy:      cfg.Proxy,
		TimeoutSec: primaryTimeout,
	})
	if err != nil {
		if c, ok := fallbackLLM.(provider.LLMCloser); ok {
			_ = c.Close()
		}
		return nil, admin.ProviderInfo{}, err
	}

	var coreLLM provider.LLMProvider = oa
	if cfg.Agent.Enabled || fallbackLLM != nil {
		reg := agent.NewRegistry()
		if cfg.Agent.Enabled {
			if cfg.Agent.EnableMusicTool && musicSkill != nil {
				reg.Register(agent.NewMusicTool(musicSkill))
			}
			if cfg.Agent.EnableMemoryTool && memStore != nil {
				reg.Register(agent.NewRememberFactTool(memStore))
				reg.Register(agent.NewSearchMemoryTool(memStore))
			}
			if cfg.Agent.EnableReminderTool && memStore != nil {
				reg.Register(agent.NewReminderTool(memStore))
			}
			if cfg.Agent.EnableWebTool {
				wcfg := agent.WebToolConfig{
					SearchProvider: cfg.Agent.SearchProvider,
					SearchAPIKey:   cfg.Agent.SearchAPIKey,
					SearxngURL:     cfg.Agent.SearxngURL,
					Proxy:          cfg.Proxy,
				}
				reg.Register(agent.NewEncyclopediaTool(wcfg))
				reg.Register(agent.NewWebSearchTool(wcfg))
				reg.Register(agent.NewWebFetchTool(wcfg))
			}
		}
		ap, aerr := agent.NewAgentProvider(agent.Config{
			Primary:        oa,
			Fallback:       fallbackLLM,
			Registry:       reg,
			Memory:         memStore,
			EnableReminder: cfg.Agent.Enabled && cfg.Agent.EnableReminderTool,
			MaxSteps:       cfg.Agent.MaxSteps,
			ToolFillerText: cfg.Agent.ToolFillerText,
			ModelLabel:     oa.Model(),
		})
		if aerr != nil {
			_ = oa.Close()
			if c, ok := fallbackLLM.(provider.LLMCloser); ok {
				_ = c.Close()
			}
			return nil, admin.ProviderInfo{}, aerr
		}
		coreLLM = ap
	}

	return coreLLM, providerInfoFrom(coreLLM.Name(), coreLLM), nil
}
