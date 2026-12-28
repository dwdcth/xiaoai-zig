package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"yinxiang/server-go/internal/httpx"
	"yinxiang/server-go/internal/provider"
)

const (
	maxWebReadBytes = 256 << 10 // 256 KiB
	maxWebOutRunes  = 2400
)

// ToolContext carries per-turn speaker context into web/encyclopedia helpers.
type ToolContext struct {
	SpeakerID  string
	SessionKey string
}

// Tool is the lightweight interface retained for reusable web/encyclopedia helpers.
type Tool interface {
	Definition() provider.ToolDefinition
	Slow() bool
	Execute(ctx context.Context, tc ToolContext, rawArgs json.RawMessage) (string, error)
}

func softTrimRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// WebToolConfig configures optional search providers and proxy transport.
type WebToolConfig struct {
	SearchProvider string // auto | tavily | brave | searxng
	SearchAPIKey   string
	SearxngURL     string
	Proxy          string
	HTTPClient     *http.Client
}

func newWebClient(cfg WebToolConfig) *http.Client {
	if cfg.HTTPClient != nil {
		return cfg.HTTPClient
	}
	c, err := httpx.NewClient(httpx.ClientOptions{
		Proxy:                 cfg.Proxy,
		ResponseHeaderTimeout: 6 * time.Second,
	})
	if err != nil {
		return &http.Client{Timeout: 8 * time.Second}
	}
	return c
}

// --- lookup_encyclopedia ---

type encyclopediaTool struct {
	client *http.Client
	cfg    WebToolConfig
}

// NewEncyclopediaTool creates lookup_encyclopedia querying Chinese Wikipedia Summary REST then Baidu Baike.
func NewEncyclopediaTool(cfg WebToolConfig) Tool {
	return &encyclopediaTool{client: newWebClient(cfg), cfg: cfg}
}

func (t *encyclopediaTool) Slow() bool { return true }

func (t *encyclopediaTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:        "lookup_encyclopedia",
			Description: "查询中文维基百科或百度百科词条摘要，适合回答知识科普、人物、概念原理问题。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "要查询的词条名"},
				},
				"required": []string{"query"},
			},
		},
	}
}

func (t *encyclopediaTool) Execute(ctx context.Context, _ ToolContext, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", err
	}
	q := strings.TrimSpace(args.Query)
	if q == "" {
		return "", fmt.Errorf("query 不能为空")
	}

	if summary, err := fetchZhWikiSummary(ctx, t.client, q); err == nil && summary != "" {
		return softTrimRunes(summary, maxWebOutRunes), nil
	}
	if summary, err := fetchBaiduBaikeSummary(ctx, t.client, q); err == nil && summary != "" {
		return softTrimRunes(summary, maxWebOutRunes), nil
	}
	return searchDuckDuckGoLite(ctx, t.client, q)
}

func fetchZhWikiSummary(ctx context.Context, client *http.Client, query string) (string, error) {
	endpoint := "https://zh.wikipedia.org/api/rest_v1/page/summary/" + url.PathEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "yinxiang-voice-assistant/1.0")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("wiki status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebReadBytes))
	if err != nil {
		return "", err
	}
	var out struct {
		Title   string `json:"title"`
		Extract string `json:"extract"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if strings.TrimSpace(out.Extract) == "" {
		return "", fmt.Errorf("empty wiki extract")
	}
	return out.Title + "：" + strings.TrimSpace(out.Extract), nil
}

func fetchBaiduBaikeSummary(ctx context.Context, client *http.Client, query string) (string, error) {
	endpoint := "https://baike.baidu.com/api/openapi/BaikeLemmaCardApi?scope=103&format=json&appid=379020&bk_key=" + url.QueryEscape(query) + "&bk_length=600"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "yinxiang-voice-assistant/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("baike status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebReadBytes))
	if err != nil {
		return "", err
	}
	var out struct {
		Title    string `json:"title"`
		Abstract string `json:"abstract"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if strings.TrimSpace(out.Abstract) == "" {
		return "", fmt.Errorf("empty baike abstract")
	}
	return out.Title + "：" + strings.TrimSpace(out.Abstract), nil
}

// --- web_search ---

type webSearchTool struct {
	client *http.Client
	cfg    WebToolConfig
}

// NewWebSearchTool creates web_search supporting tavily, brave, searxng, and zero-key DuckDuckGo Lite fallback.
func NewWebSearchTool(cfg WebToolConfig) Tool {
	return &webSearchTool{client: newWebClient(cfg), cfg: cfg}
}

func (t *webSearchTool) Slow() bool { return true }

func (t *webSearchTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:        "web_search",
			Description: "联网搜索最新信息、新闻或百科知识摘要。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "搜索关键词"},
				},
				"required": []string{"query"},
			},
		},
	}
}

func (t *webSearchTool) Execute(ctx context.Context, _ ToolContext, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", err
	}
	q := strings.TrimSpace(args.Query)
	if q == "" {
		return "", fmt.Errorf("query 不能为空")
	}

	switch strings.ToLower(strings.TrimSpace(t.cfg.SearchProvider)) {
	case "tavily":
		if t.cfg.SearchAPIKey != "" {
			if out, err := searchTavily(ctx, t.client, t.cfg.SearchAPIKey, q); err == nil {
				return softTrimRunes(out, maxWebOutRunes), nil
			}
		}
	case "brave":
		if t.cfg.SearchAPIKey != "" {
			if out, err := searchBrave(ctx, t.client, t.cfg.SearchAPIKey, q); err == nil {
				return softTrimRunes(out, maxWebOutRunes), nil
			}
		}
	case "searxng":
		if t.cfg.SearxngURL != "" {
			if out, err := searchSearXNG(ctx, t.client, t.cfg.SearxngURL, q); err == nil {
				return softTrimRunes(out, maxWebOutRunes), nil
			}
		}
	}
	out, err := searchDuckDuckGoLite(ctx, t.client, q)
	if err != nil {
		return "", err
	}
	return softTrimRunes(out, maxWebOutRunes), nil
}

func searchTavily(ctx context.Context, client *http.Client, apiKey, query string) (string, error) {
	body, _ := json.Marshal(map[string]any{"api_key": apiKey, "query": query, "max_results": 4})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tavily status %d", resp.StatusCode)
	}
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxWebReadBytes)).Decode(&out); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, r := range out.Results {
		b.WriteString(r.Title)
		b.WriteString("：")
		b.WriteString(r.Content)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String()), nil
}

func searchBrave(ctx context.Context, client *http.Client, apiKey, query string) (string, error) {
	endpoint := "https://api.search.brave.com/res/v1/web/search?count=4&q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Subscription-Token", apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("brave status %d", resp.StatusCode)
	}
	var out struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxWebReadBytes)).Decode(&out); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, r := range out.Web.Results {
		b.WriteString(r.Title)
		b.WriteString("：")
		b.WriteString(r.Description)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String()), nil
}

func searchSearXNG(ctx context.Context, client *http.Client, baseURL, query string) (string, error) {
	endpoint := strings.TrimRight(baseURL, "/") + "/search?format=json&q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("searxng status %d", resp.StatusCode)
	}
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxWebReadBytes)).Decode(&out); err != nil {
		return "", err
	}
	var b strings.Builder
	for i, r := range out.Results {
		if i >= 4 {
			break
		}
		b.WriteString(r.Title)
		b.WriteString("：")
		b.WriteString(r.Content)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String()), nil
}

var (
	ddgSnippetRe = regexp.MustCompile(`(?s)<td[^>]*class=['"]result-snippet['"][^>]*>(.*?)</td>`)
	htmlScriptRe = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>`)
	htmlTagRe    = regexp.MustCompile(`(?s)<[^>]+>`)
	multiSpaceRe = regexp.MustCompile(`\s+`)
)

func searchDuckDuckGoLite(ctx context.Context, client *http.Client, query string) (string, error) {
	form := url.Values{"q": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://lite.duckduckgo.com/lite/", strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; yinxiang/1.0)")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ddg status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebReadBytes))
	if err != nil {
		return "", err
	}
	matches := ddgSnippetRe.FindAllStringSubmatch(string(raw), 4)
	if len(matches) == 0 {
		return "未检索到相关摘要。", nil
	}
	var b strings.Builder
	for i, m := range matches {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(stripHTML(m[1]))
	}
	return strings.TrimSpace(b.String()), nil
}

// --- web_fetch (with SSRF guard) ---

type webFetchTool struct {
	client *http.Client
}

// NewWebFetchTool creates web_fetch with strict DNS/IP SSRF filtering.
func NewWebFetchTool(cfg WebToolConfig) Tool {
	base := newWebClient(cfg)
	// Reject redirects to private/loopback hosts.
	safe := *base
	safe.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects")
		}
		return validatePublicURL(req.Context(), req.URL)
	}
	return &webFetchTool{client: &safe}
}

func (t *webFetchTool) Slow() bool { return true }

func (t *webFetchTool) Definition() provider.ToolDefinition {
	return provider.ToolDefinition{
		Type: "function",
		Function: provider.ToolFunctionDef{
			Name:        "web_fetch",
			Description: "抓取指定公网 HTTP/HTTPS 网页正文摘要（自动屏蔽内网地址）。",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{"type": "string", "description": "公网网页 URL"},
				},
				"required": []string{"url"},
			},
		},
	}
}

func (t *webFetchTool) Execute(ctx context.Context, _ ToolContext, rawArgs json.RawMessage) (string, error) {
	var args struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", err
	}
	u, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil {
		return "", fmt.Errorf("URL 无效: %w", err)
	}
	if err := validatePublicURL(ctx, u); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "yinxiang-voice-assistant/1.0")
	resp, err := t.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("网页请求失败 status=%d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWebReadBytes))
	if err != nil {
		return "", err
	}
	return softTrimRunes(stripHTML(string(raw)), maxWebOutRunes), nil
}

func validatePublicURL(ctx context.Context, u *url.URL) error {
	if u == nil {
		return fmt.Errorf("URL 为空")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("仅支持 http/https 协议")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("缺少主机名")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return fmt.Errorf("SSRF 防护：拒绝访问内网/本地地址 %s", ip.String())
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("DNS 解析失败: %w", err)
	}
	if len(ips) == 0 {
		return fmt.Errorf("域名未解析到 IP")
	}
	for _, ipa := range ips {
		if isBlockedIP(ipa.IP) {
			return fmt.Errorf("SSRF 防护：拒绝访问内网/本地地址 %s", ipa.IP.String())
		}
	}
	return nil
}

func isBlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		// Block 100.64.0.0/10 (CGNAT) and 0.0.0.0/8.
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		if v4[0] == 0 {
			return true
		}
	}
	return false
}

func stripHTML(s string) string {
	s = htmlScriptRe.ReplaceAllString(s, " ")
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.TrimSpace(multiSpaceRe.ReplaceAllString(s, " "))
}
