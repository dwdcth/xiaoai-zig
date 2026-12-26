package provider

import (
	"fmt"
	"sort"
	"strings"
)

// LLMProviderSpec describes default connection metadata for an OpenAI-compatible LLM provider.
type LLMProviderSpec struct {
	Name         string
	BaseURL      string
	DefaultModel string
	EnvKey       string
	Note         string
}

var defaultLLMProviders = map[string]LLMProviderSpec{
	"deepseek": {
		Name:         "deepseek",
		BaseURL:      "https://api.deepseek.com/v1",
		DefaultModel: "deepseek-chat",
		EnvKey:       "DEEPSEEK_API_KEY",
		Note:         "DeepSeek OpenAI-compatible endpoint",
	},
	"dashscope": {
		Name:         "dashscope",
		BaseURL:      "https://dashscope.aliyuncs.com/compatible-mode/v1",
		DefaultModel: "qwen-plus",
		EnvKey:       "DASHSCOPE_API_KEY",
		Note:         "Alibaba Cloud DashScope (Qwen)",
	},
	"moonshot": {
		Name:         "moonshot",
		BaseURL:      "https://api.moonshot.cn/v1",
		DefaultModel: "moonshot-v1-8k",
		EnvKey:       "MOONSHOT_API_KEY",
		Note:         "Moonshot AI (Kimi)",
	},
	"ark": {
		Name:         "ark",
		BaseURL:      "https://ark.cn-beijing.volces.com/api/v3",
		DefaultModel: "doubao-1-5-pro-32k-250115",
		EnvKey:       "ARK_API_KEY",
		Note:         "Volcengine Ark (Doubao); model may also be an endpoint ID (ep-...)",
	},
	"zhipu": {
		Name:         "zhipu",
		BaseURL:      "https://open.bigmodel.cn/api/paas/v4",
		DefaultModel: "glm-4-flash",
		EnvKey:       "ZHIPU_API_KEY",
		Note:         "Zhipu BigModel (GLM)",
	},
	"qianfan": {
		Name:         "qianfan",
		BaseURL:      "https://qianfan.baidubce.com/v2",
		DefaultModel: "ernie-4.0-turbo-8k",
		EnvKey:       "QIANFAN_API_KEY",
		Note:         "Baidu Qianfan v2 (ERNIE)",
	},
	"minimax": {
		Name:         "minimax",
		BaseURL:      "https://api.minimaxi.com/v1",
		DefaultModel: "MiniMax-Text-01",
		EnvKey:       "MINIMAX_API_KEY",
		Note:         "MiniMax CN endpoint (override base_url for api.minimax.chat/v1 or api.minimax.io/v1)",
	},
}

// DefaultLLMProviders returns all built-in OpenAI-compatible provider specs sorted by Name.
func DefaultLLMProviders() []LLMProviderSpec {
	names := make([]string, 0, len(defaultLLMProviders))
	for name := range defaultLLMProviders {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]LLMProviderSpec, 0, len(names))
	for _, name := range names {
		out = append(out, defaultLLMProviders[name])
	}
	return out
}

// LookupLLMProvider looks up a built-in provider spec case-insensitively.
func LookupLLMProvider(name string) (LLMProviderSpec, bool) {
	spec, ok := defaultLLMProviders[strings.ToLower(strings.TrimSpace(name))]
	return spec, ok
}

// ResolveLLMConfig merges optional built-in provider defaults with explicit baseURL/apiKey/model overrides.
func ResolveLLMConfig(providerName, baseURL, apiKey, model string) (resolvedBaseURL, resolvedAPIKey, resolvedModel string, err error) {
	p := strings.ToLower(strings.TrimSpace(providerName))
	resolvedBaseURL = strings.TrimSpace(baseURL)
	resolvedAPIKey = strings.TrimSpace(apiKey)
	resolvedModel = strings.TrimSpace(model)

	if p != "" {
		spec, ok := LookupLLMProvider(p)
		if !ok {
			if resolvedBaseURL == "" {
				return "", "", "", fmt.Errorf("unknown llm provider %q (set base_url explicitly or use one of: deepseek, dashscope, moonshot, ark, zhipu, qianfan, minimax)", providerName)
			}
		} else {
			if resolvedBaseURL == "" {
				resolvedBaseURL = spec.BaseURL
			}
			if resolvedModel == "" {
				resolvedModel = spec.DefaultModel
			}
		}
	}

	if resolvedBaseURL == "" {
		return "", "", "", fmt.Errorf("llm base_url is required")
	}
	if resolvedModel == "" {
		return "", "", "", fmt.Errorf("llm model is required")
	}
	return resolvedBaseURL, resolvedAPIKey, resolvedModel, nil
}
