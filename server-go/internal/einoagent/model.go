package einoagent

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"yinxiang/server-go/internal/httpx"
)

const (
	defaultVoiceMaxTokens = 350
	defaultFailoverCool   = 30 * time.Second
)

// ModelBundle wraps Eino OpenAI-compatible cloud primary model and optional local Hexagon NPU fallback
// with first-header timeout failover and 30s cooldown recovery.
type ModelBundle struct {
	primary      model.ToolCallingChatModel
	fallback     model.ToolCallingChatModel
	primaryName  string
	primaryModel string
	endpoint     string
	fallbackName string
	nowFunc      func() time.Time

	coolMu           sync.Mutex
	primaryCool      time.Time
	failoverCool     time.Duration
	lastUsedFallback bool
}

// ModelBundleConfig configures the primary and optional fallback Eino OpenAI ChatModels.
type ModelBundleConfig struct {
	Provider           string
	BaseURL            string
	APIKey             string
	Model              string
	Proxy              string
	MaxTokens          int
	FallbackBaseURL    string
	FallbackAPIKey     string
	FallbackModel      string
	FallbackTimeoutSec  int
	FailoverCooldownSec int
	NowFunc             func() time.Time
}

func normalizeOpenAIBaseURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	base = strings.TrimSuffix(base, "/chat/completions")
	return base
}

// NewModelBundle builds the Eino primary + optional NPU fallback ChatModels.
func NewModelBundle(ctx context.Context, cfg ModelBundleConfig) (*ModelBundle, error) {
	baseURL := normalizeOpenAIBaseURL(cfg.BaseURL)
	if baseURL == "" {
		return nil, fmt.Errorf("llm base_url is required")
	}
	modelName := strings.TrimSpace(cfg.Model)
	if modelName == "" {
		return nil, fmt.Errorf("llm model is required")
	}
	maxTok := cfg.MaxTokens
	if maxTok <= 0 {
		maxTok = defaultVoiceMaxTokens
	}
	fbTimeout := cfg.FallbackTimeoutSec
	failoverCool := defaultFailoverCool
	if cfg.FailoverCooldownSec > 0 {
		failoverCool = time.Duration(cfg.FailoverCooldownSec) * time.Second
	}
	var fallback model.ToolCallingChatModel
	fbName := "local-npu"
	if fbURL := normalizeOpenAIBaseURL(cfg.FallbackBaseURL); fbURL != "" {
		if fbTimeout <= 0 {
			fbTimeout = 4
		}
		fbModel := strings.TrimSpace(cfg.FallbackModel)
		if fbModel == "" {
			fbModel = "local-npu"
		}
		fbClient, err := httpx.NewClient(httpx.ClientOptions{
			ResponseHeaderTimeout: 30 * time.Second,
		})
		if err != nil {
			log.Printf("⚠️ [eino] build fallback http client failed: %v", err)
		} else {
			fbKey := strings.TrimSpace(cfg.FallbackAPIKey)
			if fbKey == "" {
				fbKey = "local-npu"
			}
			fbCM, ferr := openai.NewChatModel(ctx, &openai.ChatModelConfig{
				BaseURL:    fbURL,
				APIKey:     fbKey,
				Model:      fbModel,
				MaxTokens:  &maxTok,
				HTTPClient: fbClient,
			})
			if ferr != nil {
				log.Printf("⚠️ [eino] init fallback ChatModel failed (%s): %v", fbURL, ferr)
			} else {
				fallback = fbCM
			}
		}
	}

	var pClient *http.Client
	var err error
	if fbTimeout > 0 {
		pClient, err = httpx.NewClient(httpx.ClientOptions{
			Proxy:                 cfg.Proxy,
			ResponseHeaderTimeout: time.Duration(fbTimeout) * time.Second,
		})
	} else {
		pClient, err = httpx.NewClient(httpx.ClientOptions{
			Proxy:                 cfg.Proxy,
			ResponseHeaderTimeout: 30 * time.Second,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("build primary http client: %w", err)
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		apiKey = "sk-unused"
	}
	primary, err := openai.NewChatModel(ctx, &openai.ChatModelConfig{
		BaseURL:    baseURL,
		APIKey:     apiKey,
		Model:      modelName,
		MaxTokens:  &maxTok,
		HTTPClient: pClient,
	})
	if err != nil {
		return nil, fmt.Errorf("init primary Eino ChatModel: %w", err)
	}
	pName := strings.TrimSpace(cfg.Provider)
	if pName == "" {
		pName = "openai"
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ModelBundle{
		primary:      primary,
		fallback:     fallback,
		primaryName:  pName,
		primaryModel: modelName,
		endpoint:     baseURL + "/chat/completions",
		fallbackName: fbName,
		nowFunc:      nowFn,
		failoverCool: failoverCool,
	}, nil
}

// IsOfflineFallback reports whether the bundle is currently cooling down or used the local fallback last turn.
func (b *ModelBundle) IsOfflineFallback() bool {
	if b == nil {
		return false
	}
	b.coolMu.Lock()
	defer b.coolMu.Unlock()
	if !b.primaryCool.IsZero() && b.nowFunc().Before(b.primaryCool) {
		return true
	}
	return b.lastUsedFallback
}

func (b *ModelBundle) isPrimaryCooling() bool {
	b.coolMu.Lock()
	defer b.coolMu.Unlock()
	if b.primaryCool.IsZero() {
		return false
	}
	if b.nowFunc().Before(b.primaryCool) {
		return true
	}
	b.primaryCool = time.Time{}
	return false
}

func (b *ModelBundle) markPrimaryFailure() {
	b.coolMu.Lock()
	b.primaryCool = b.nowFunc().Add(b.failoverCool)
	b.lastUsedFallback = true
	b.coolMu.Unlock()
}

func (b *ModelBundle) markPrimaryOK() {
	b.coolMu.Lock()
	b.primaryCool = time.Time{}
	b.lastUsedFallback = false
	b.coolMu.Unlock()
}

// pickModel selects primary or fallback for the current turn.
func (b *ModelBundle) pickModel() (cm model.ToolCallingChatModel, offline bool) {
	if b.fallback != nil && b.isPrimaryCooling() {
		return b.fallback, true
	}
	return b.primary, false
}

// streamToolCallChecker robustly inspects ALL chunks in the stream (unlike Eino's default
// firstChunkStreamToolCallChecker, which aborts early on ReasoningContent or lead text chunks).
func streamToolCallChecker(_ context.Context, sr *schema.StreamReader[*schema.Message]) (bool, error) {
	defer sr.Close()
	for {
		msg, err := sr.Recv()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if msg != nil && len(msg.ToolCalls) > 0 {
			return true, nil
		}
	}
}
