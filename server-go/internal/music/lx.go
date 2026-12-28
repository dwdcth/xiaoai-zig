package music

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LXErrorKind classifies online music lookup failures for user-friendly TTS hints and fallback decisions.
type LXErrorKind string

const (
	LXErrConfig   LXErrorKind = "config"
	LXErrAuth     LXErrorKind = "auth"
	LXErrTimeout  LXErrorKind = "timeout"
	LXErrNetwork  LXErrorKind = "network"
	LXErrServer   LXErrorKind = "server"
	LXErrNotFound LXErrorKind = "not_found"
	LXErrEmptyURL LXErrorKind = "empty_url"
)

// LXError wraps an LXClient failure with a structured category for degradation messaging.
type LXError struct {
	Kind LXErrorKind
	Err  error
}

func (e *LXError) Error() string {
	if e.Err == nil {
		return string(e.Kind)
	}
	return fmt.Sprintf("lx %s: %v", e.Kind, e.Err)
}

func (e *LXError) Unwrap() error { return e.Err }

func wrapLXError(kind LXErrorKind, err error) error {
	if err == nil {
		return nil
	}
	var existing *LXError
	if errors.As(err, &existing) {
		return err
	}
	return &LXError{Kind: kind, Err: err}
}

func classifyLXTransportError(err error) error {
	if err == nil {
		return nil
	}
	var existing *LXError
	if errors.As(err, &existing) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &LXError{Kind: LXErrTimeout, Err: err}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &LXError{Kind: LXErrTimeout, Err: err}
	}
	return &LXError{Kind: LXErrNetwork, Err: err}
}

func classifyLXHTTPStatus(status int, op string, body []byte) error {
	msg := fmt.Errorf("lx %s failed: status=%d body=%s", op, status, strings.TrimSpace(string(body)))
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &LXError{Kind: LXErrAuth, Err: msg}
	case status == http.StatusNotFound:
		return &LXError{Kind: LXErrNotFound, Err: msg}
	case status >= 500:
		return &LXError{Kind: LXErrServer, Err: msg}
	default:
		return &LXError{Kind: LXErrNetwork, Err: msg}
	}
}

// LXUserErrorHint converts an LX lookup error into a concise spoken Chinese message.
func LXUserErrorHint(keyword string, err error) string {
	var lxErr *LXError
	if errors.As(err, &lxErr) {
		switch lxErr.Kind {
		case LXErrConfig:
			return "在线音乐服务未配置"
		case LXErrAuth:
			return "在线音乐服务鉴权失败，请检查账号或令牌"
		case LXErrTimeout:
			return fmt.Sprintf("在线搜索%s超时了", keyword)
		case LXErrNetwork:
			return "在线音乐服务暂时连不上"
		case LXErrServer:
			return "在线音乐服务暂时出错了"
		case LXErrNotFound:
			return fmt.Sprintf("在线也没有找到%s", keyword)
		case LXErrEmptyURL:
			return fmt.Sprintf("找到了%s，但暂时没有可用播放地址", keyword)
		}
	}
	return fmt.Sprintf("在线搜索%s失败", keyword)
}

// LXTrack 是从 LX Sync Server 解析出的可播放歌曲。
type LXTrack struct {
	Name    string
	Singer  string
	Source  string
	Quality string
	URL     string
	// DurationMs 来自搜索结果的 interval，设备不报进度时用于估算播完时间；0 未知。
	DurationMs int64
}

type lxSongInfo map[string]any

type lxSearchResponse struct {
	List []lxSongInfo `json:"list"`
}

type lxURLResponse struct {
	URL  string `json:"url"`
	Type string `json:"type"`
}

type lxLoginResponse struct {
	Success bool   `json:"success"`
	Token   string `json:"token"`
}

// LXClient 调用独立的 LX Sync Server 完成在线搜索和直链解析。
type LXClient struct {
	cfg        *LXConfig
	httpClient *http.Client
	mu         sync.Mutex
	userToken  string
}

// NewLXClient 创建 LX Sync Server 客户端。
func NewLXClient(cfg *LXConfig) *LXClient {
	timeout := 10 * time.Second
	if cfg != nil && cfg.TimeoutSec > 0 {
		timeout = time.Duration(cfg.TimeoutSec) * time.Second
	}
	return &LXClient{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: timeout},
	}
}

// Resolve 搜索关键词并返回第一首歌的播放直链。
func (c *LXClient) Resolve(ctx context.Context, keyword string) (*LXTrack, error) {
	if c == nil || c.cfg == nil {
		return nil, wrapLXError(LXErrConfig, errors.New("lx client is not configured"))
	}
	if strings.TrimSpace(c.cfg.BaseURL) == "" {
		return nil, wrapLXError(LXErrConfig, errors.New("lx base_url is empty"))
	}
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, wrapLXError(LXErrConfig, errors.New("lx keyword is empty"))
	}
	if err := c.ensureUserToken(ctx); err != nil {
		return nil, err
	}

	groups, err := searchLXPlatforms(ctx, c.cfg.Source, keyword, c.searchPlatform)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, wrapLXError(LXErrTimeout, err)
		}
		var lxErr *LXError
		if errors.As(err, &lxErr) {
			return nil, err
		}
		return nil, wrapLXError(LXErrNotFound, err)
	}
	track, err := resolveOrdered(rankLXGroups(keyword, groups), func(s lxSongInfo) (*LXTrack, error) {
		return c.fetchURLAnyQuality(ctx, s)
	})
	if err != nil {
		var lxErr *LXError
		if errors.As(err, &lxErr) {
			return nil, err
		}
		if strings.Contains(err.Error(), "empty url") {
			return nil, wrapLXError(LXErrEmptyURL, err)
		}
		return nil, wrapLXError(LXErrNotFound, err)
	}
	return track, nil
}

// LXCandidate 在线搜索结果（尚未取直链）。直链有时效，"XX的歌"一次入队多首或"换一首"切版本时
// 先只保存候选，播到那一首时再取直链。
type LXCandidate struct {
	Name       string
	Singer     string
	Source     string
	DurationMs int64
	info       lxSongInfo
}

// lxCandidateSearcher 可选能力：返回排序后的多条在线候选并支持按候选延迟取直链（用于"换一首"）。
type lxCandidateSearcher interface {
	SearchCandidates(ctx context.Context, keyword string, limit int) ([]LXCandidate, error)
	ResolveCandidate(ctx context.Context, c LXCandidate) (*LXTrack, error)
}

// lxArtistSearcher 可选能力："XX的歌"按歌手搜多首 + 延迟取直链。
// LXClient 和 EmbeddedLX 都实现了；单独定义成可选接口，避免强迫测试替身实现。
type lxArtistSearcher interface {
	SearchArtistSongs(ctx context.Context, artist string, limit int) ([]LXCandidate, error)
	ResolveCandidate(ctx context.Context, c LXCandidate) (*LXTrack, error)
}

// resolveRanked 单一平台结果：重新打分后依次尝试取直链。
func resolveRanked(keyword string, songs []lxSongInfo, fetch func(lxSongInfo) (*LXTrack, error)) (*LXTrack, error) {
	return resolveOrdered(rankLXSongs(keyword, songs), fetch)
}

// resolveOrdered 按给定顺序依次尝试取直链（最多 lxResolveMaxAttempts 个）。
func resolveOrdered(ranked []lxSongInfo, fetch func(lxSongInfo) (*LXTrack, error)) (*LXTrack, error) {
	var lastErr error
	for i, s := range ranked {
		if i >= lxResolveMaxAttempts {
			break
		}
		log.Printf("🌐 [music/lx] 候选#%d: [%s] name=%q singer=%q", i+1,
			stringField(s, "source"), stringField(s, "name"), stringField(s, "singer"))
		track, err := fetch(s)
		if err == nil && track != nil && track.URL != "" {
			return track, nil
		}
		if err == nil {
			err = errors.New("empty url")
		}
		log.Printf("⚠️ [music/lx] 候选#%d 取直链失败，尝试下一个: %v", i+1, err)
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no candidate")
	}
	return nil, lastErr
}

func candidatesFromSongs(songs []lxSongInfo) []LXCandidate {
	out := make([]LXCandidate, len(songs))
	for i, s := range songs {
		out[i] = LXCandidate{
			Name:       stringField(s, "name"),
			Singer:     stringField(s, "singer"),
			Source:     stringField(s, "source"),
			DurationMs: parseIntervalMs(stringField(s, "interval")),
			info:       s,
		}
	}
	return out
}

// SearchCandidates 实现 lxCandidateSearcher：多平台并发搜歌并按相关性排序返回候选列表。
func (c *LXClient) SearchCandidates(ctx context.Context, keyword string, limit int) ([]LXCandidate, error) {
	if c == nil || c.cfg == nil {
		return nil, wrapLXError(LXErrConfig, errors.New("lx client is not configured"))
	}
	if strings.TrimSpace(c.cfg.BaseURL) == "" {
		return nil, wrapLXError(LXErrConfig, errors.New("lx base_url is empty"))
	}
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, wrapLXError(LXErrConfig, errors.New("lx keyword is empty"))
	}
	if err := c.ensureUserToken(ctx); err != nil {
		return nil, err
	}
	groups, err := searchLXPlatforms(ctx, c.cfg.Source, keyword, c.searchPlatform)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, wrapLXError(LXErrTimeout, err)
		}
		var lxErr *LXError
		if errors.As(err, &lxErr) {
			return nil, err
		}
		return nil, wrapLXError(LXErrNotFound, err)
	}
	ranked := rankLXGroups(keyword, groups)
	if limit > 0 && len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return candidatesFromSongs(ranked), nil
}

// SearchArtistSongs 实现 lxArtistSearcher。
func (c *LXClient) SearchArtistSongs(ctx context.Context, artist string, limit int) ([]LXCandidate, error) {
	if err := c.ensureUserToken(ctx); err != nil {
		return nil, err
	}
	groups, err := searchLXPlatforms(ctx, c.cfg.Source, artist, c.searchPlatform)
	if err != nil {
		return nil, err
	}
	return candidatesFromSongs(filterLXSongsBySinger(artist, flattenLXGroups(groups), limit)), nil
}

// ResolveCandidate 实现 lxArtistSearcher。
func (c *LXClient) ResolveCandidate(ctx context.Context, cand LXCandidate) (*LXTrack, error) {
	if err := c.ensureUserToken(ctx); err != nil {
		return nil, err
	}
	return c.fetchURLAnyQuality(ctx, cand.info)
}

func (c *LXClient) fetchURLAnyQuality(ctx context.Context, song lxSongInfo) (*LXTrack, error) {
	return resolveWithQualities(c.cfg.Quality, func(q string) (*LXTrack, error) {
		return c.fetchURL(ctx, song, q)
	})
}

func (c *LXClient) searchPlatform(ctx context.Context, platform, keyword string) ([]lxSongInfo, error) {
	base := strings.TrimRight(c.cfg.BaseURL, "/")
	endpoint, err := url.Parse(base + "/api/music/search")
	if err != nil {
		return nil, err
	}
	q := endpoint.Query()
	q.Set("name", keyword)
	q.Set("source", platform)
	q.Set("type", "song")
	q.Set("page", "1")
	q.Set("pages", "1")
	endpoint.RawQuery = q.Encode()
	log.Printf("🌐 [music/lx] search request: name=%q source=%s url=%s", keyword, platform, endpoint.String())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	c.addAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, classifyLXTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, classifyLXHTTPStatus(resp.StatusCode, "search", body)
	}

	var songs []lxSongInfo
	if err := json.NewDecoder(resp.Body).Decode(&songs); err == nil {
		log.Printf("🌐 [music/lx] search response: count=%d first=%s", len(songs), briefJSON(firstSong(songs)))
		return songs, nil
	}

	return nil, wrapLXError(LXErrServer, errors.New("lx search response is not a song list"))
}

func (c *LXClient) fetchURL(ctx context.Context, song lxSongInfo, quality string) (*LXTrack, error) {
	base := strings.TrimRight(c.cfg.BaseURL, "/")
	body, err := json.Marshal(map[string]any{
		"songInfo": song,
		"quality":  quality,
	})
	if err != nil {
		return nil, err
	}
	log.Printf("🌐 [music/lx] url request: song=%s quality=%s endpoint=%s", briefJSON(song), quality, base+"/api/music/url")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/music/url", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.addAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, classifyLXTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, classifyLXHTTPStatus(resp.StatusCode, "url", body)
	}

	var out lxURLResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, wrapLXError(LXErrServer, err)
	}
	if out.URL == "" {
		return nil, wrapLXError(LXErrEmptyURL, errors.New("lx url response is empty"))
	}
	log.Printf("🌐 [music/lx] url response: %s", briefJSON(out))
	log.Printf("🌐 [music/lx] remote url: %s", out.URL)

	return &LXTrack{
		Name:       stringField(song, "name"),
		Singer:     stringField(song, "singer"),
		Source:     stringField(song, "source"),
		Quality:    firstNonEmptyStr(out.Type, quality),
		DurationMs: parseIntervalMs(stringField(song, "interval")),
		URL:        out.URL,
	}, nil
}

// Download 通过 LX Server 的代理下载接口保存音频文件到本地。
func (c *LXClient) Download(ctx context.Context, track *LXTrack, targetPath string) error {
	if c == nil || c.cfg == nil {
		return errors.New("lx client is not configured")
	}
	if track == nil || track.URL == "" {
		return errors.New("lx download track url is empty")
	}
	if strings.TrimSpace(targetPath) == "" {
		return errors.New("lx download target path is empty")
	}
	if err := c.ensureUserToken(ctx); err != nil {
		return err
	}

	base := strings.TrimRight(c.cfg.BaseURL, "/")
	endpoint, err := url.Parse(base + "/api/music/download")
	if err != nil {
		return err
	}
	q := endpoint.Query()
	q.Set("url", track.URL)
	q.Set("filename", filepath.Base(targetPath))
	q.Set("tag", "0")
	q.Set("name", track.Name)
	q.Set("singer", track.Singer)
	endpoint.RawQuery = q.Encode()
	log.Printf("🌐 [music/lx] download request: url=%s target=%s endpoint=%s", track.URL, targetPath, endpoint.String())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return err
	}
	c.addAuthHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("lx download failed: status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if strings.HasPrefix(ct, "text/") || ct == "application/json" || ct == "application/xml" || ct == "application/xhtml+xml" {
		snippetBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("lx download unexpected content-type %q: %s", ct, strings.TrimSpace(string(snippetBytes)))
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(targetPath), ".lx-download-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := out.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	written, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written == 0 {
		return errors.New("lx download returned empty body (0 bytes)")
	}
	if resp.ContentLength > 0 && written < resp.ContentLength {
		return fmt.Errorf("lx download incomplete: got %d/%d bytes", written, resp.ContentLength)
	}
	if err := validateAudioFile(tmpPath); err != nil {
		return fmt.Errorf("lx download invalid audio (%d bytes): %w", written, err)
	}
	_ = os.Chmod(tmpPath, 0644)
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	renamed = true
	log.Printf("🌐 [music/lx] download response: saved=%s bytes=%d", targetPath, written)
	return nil
}

func (c *LXClient) addAuthHeaders(req *http.Request) {
	if c.cfg.FrontendAuth != "" {
		req.Header.Set("x-frontend-auth", c.cfg.FrontendAuth)
	}
	if c.cfg.UserToken != "" {
		req.Header.Set("x-user-token", c.cfg.UserToken)
		return
	}
	c.mu.Lock()
	token := c.userToken
	c.mu.Unlock()
	if token != "" {
		req.Header.Set("x-user-token", token)
	}
}

func (c *LXClient) ensureUserToken(ctx context.Context) error {
	if c.cfg.UserToken != "" || c.cfg.Username == "" || c.cfg.Password == "" {
		return nil
	}
	c.mu.Lock()
	if c.userToken != "" {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	base := strings.TrimRight(c.cfg.BaseURL, "/")
	body, err := json.Marshal(map[string]string{
		"username": c.cfg.Username,
		"password": c.cfg.Password,
	})
	if err != nil {
		return err
	}
	log.Printf("🌐 [music/lx] login request: username=%q endpoint=%s", c.cfg.Username, base+"/api/user/login")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/user/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return classifyLXTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return classifyLXHTTPStatus(resp.StatusCode, "login", body)
	}
	var out lxLoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return wrapLXError(LXErrServer, err)
	}
	if !out.Success || out.Token == "" {
		return wrapLXError(LXErrAuth, errors.New("lx login failed: empty token"))
	}
	c.mu.Lock()
	c.userToken = out.Token
	c.mu.Unlock()
	log.Printf("🌐 [music/lx] login response: success=true token=<redacted>")
	return nil
}

func stringField(data map[string]any, key string) string {
	if v, ok := data[key].(string); ok {
		return v
	}
	return ""
}

func firstSong(songs []lxSongInfo) lxSongInfo {
	if len(songs) == 0 {
		return nil
	}
	return songs[0]
}

func briefJSON(v any) string {
	if v == nil {
		return "null"
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	const max = 1000
	if len(data) > max {
		return string(data[:max]) + "...<truncated>"
	}
	return string(data)
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// flattenLXGroups 按平台优先级拼接多平台结果（"XX的歌"去重时保留优先平台的版本）。
func flattenLXGroups(groups [][]lxSongInfo) []lxSongInfo {
	out := make([]lxSongInfo, 0)
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}
