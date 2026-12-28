package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/httpx"
)

const maxWeatherBodyBytes = 1 << 20 // 1 MiB

// WeatherReport holds a concise forecast returned by a WeatherFetcher.
type WeatherReport struct {
	City        string
	DayLabel    string // "今天" | "明天" | "后天"
	Condition   string
	TempMinC    float64
	TempMaxC    float64
	CurrentTemp *float64
}

// FormatSpeech formats the report as a short spoken Chinese reply suitable for speaker TTS.
func (r WeatherReport) FormatSpeech() string {
	if r.CurrentTemp != nil && r.DayLabel == "今天" {
		return fmt.Sprintf("%s%s%s，当前%.0f度，气温%.0f到%.0f度。",
			r.City, r.DayLabel, r.Condition, *r.CurrentTemp, r.TempMinC, r.TempMaxC)
	}
	return fmt.Sprintf("%s%s%s，气温%.0f到%.0f度。",
		r.City, r.DayLabel, r.Condition, r.TempMinC, r.TempMaxC)
}

// WeatherFetcher resolves current/daily weather for a city and day offset (0=today, 1=tomorrow, 2=day after).
type WeatherFetcher interface {
	Fetch(ctx context.Context, city string, dayOffset int) (WeatherReport, error)
}

// WeatherSkill is a reference plugin demonstrating how to build and register a Skill:
//
//  1. Implement Name(), OnEvent(), and Stop() from skill.Skill (plus optional PrioritySkill/LifecycleSkill/ConfigReloadSkill).
//  2. Parse device events via device.ParseInstructionEvent(data) and reply via sess.PlayTTSContext(...).
//  3. Register the instance with router.Register(skill.NewWeatherSkill(cfg.Weather, proxy, nil)).
//
// Returning handled=true on matched weather instructions suppresses lower-priority skills such as chat.
// On kws events it cancels any in-flight lookup and returns handled=false so chat still sends stop_tts.
type WeatherSkill struct {
	mu            sync.RWMutex
	cfg           gateway.WeatherConfig
	proxy         string
	customFetcher bool
	fetcher       WeatherFetcher

	runMu         sync.Mutex
	cancel        context.CancelFunc
	onDialogClose func()
}

// SetOnDialogClose registers a callback (typically ASRSkill.CloseWakeWindow) invoked when
// a single-shot weather command is accepted and again after TTS finishes.
func (w *WeatherSkill) SetOnDialogClose(fn func()) {
	w.mu.Lock()
	w.onDialogClose = fn
	w.mu.Unlock()
}

func (w *WeatherSkill) notifyDialogClose() {
	w.mu.RLock()
	fn := w.onDialogClose
	w.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// NewWeatherSkill creates a WeatherSkill using Open-Meteo (no API key required) when fetcher is nil.
func NewWeatherSkill(cfg gateway.WeatherConfig, proxy string, fetcher WeatherFetcher) *WeatherSkill {
	cfg = normalizeWeatherConfig(cfg)
	proxy = strings.TrimSpace(proxy)
	custom := fetcher != nil
	if fetcher == nil {
		fetcher = NewOpenMeteoFetcher(proxy, time.Duration(cfg.TimeoutSec)*time.Second)
	}
	return &WeatherSkill{
		cfg:           cfg,
		proxy:         proxy,
		customFetcher: custom,
		fetcher:       fetcher,
	}
}

func normalizeWeatherConfig(cfg gateway.WeatherConfig) gateway.WeatherConfig {
	if strings.TrimSpace(cfg.DefaultCity) == "" {
		cfg.DefaultCity = "北京"
	}
	if cfg.TimeoutSec <= 0 {
		cfg.TimeoutSec = 8
	}
	return cfg
}

// Name returns "weather".
func (w *WeatherSkill) Name() string { return "weather" }

// Priority returns 20 so weather queries run before the default chat skill.
func (w *WeatherSkill) Priority() int { return 20 }

// Start implements LifecycleSkill.
func (w *WeatherSkill) Start(context.Context) error { return nil }

// Shutdown cancels any in-flight weather request.
func (w *WeatherSkill) Shutdown() error {
	w.Stop()
	return nil
}

// ReloadConfig implements ConfigReloadSkill, rebuilding the Open-Meteo fetcher when Proxy or TimeoutSec changes.
func (w *WeatherSkill) ReloadConfig(cfg *gateway.Config) error {
	if cfg == nil {
		return nil
	}
	return w.update(cfg.Weather, cfg.Proxy, true)
}

// UpdateConfig hot-swaps the weather skill configuration, rebuilding the default fetcher if TimeoutSec changes.
func (w *WeatherSkill) UpdateConfig(cfg gateway.WeatherConfig) {
	_ = w.update(cfg, "", false)
}

func (w *WeatherSkill) update(cfg gateway.WeatherConfig, proxy string, hasProxy bool) error {
	nextCfg := normalizeWeatherConfig(cfg)

	w.mu.RLock()
	prevCfg := w.cfg
	prevProxy := w.proxy
	custom := w.customFetcher
	w.mu.RUnlock()

	nextProxy := prevProxy
	if hasProxy {
		nextProxy = strings.TrimSpace(proxy)
	}

	var nextFetcher WeatherFetcher
	if !custom && (nextProxy != prevProxy || nextCfg.TimeoutSec != prevCfg.TimeoutSec) {
		f, err := newOpenMeteoFetcher(nextProxy, time.Duration(nextCfg.TimeoutSec)*time.Second)
		if err != nil {
			return err
		}
		nextFetcher = f
	}

	w.mu.Lock()
	w.cfg = nextCfg
	w.proxy = nextProxy
	if nextFetcher != nil {
		w.fetcher = nextFetcher
	}
	w.mu.Unlock()
	return nil
}

func (w *WeatherSkill) configAndFetcher() (gateway.WeatherConfig, WeatherFetcher) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cfg, w.fetcher
}

func (w *WeatherSkill) config() gateway.WeatherConfig {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cfg
}

// OnEvent triggers weather lookups on utterances such as "北京天气", "今天天气怎么样", or "明天上海天气".
func (w *WeatherSkill) OnEvent(ctx context.Context, sess *device.Session, event gateway.Event) (bool, error) {
	if event.Event == "kws" {
		w.Stop()
		// Return handled=false so chat can still emit stop_tts for the wake interruption.
		return false, nil
	}
	if event.Event != "instruction" || event.Data == nil {
		return false, nil
	}
	cfg := w.config()
	if !cfg.Enabled {
		return false, nil
	}

	ev := device.ParseInstructionEvent(*event.Data)
	city, dayOffset, ok := ParseWeatherQuery(ev.Text, cfg.DefaultCity)
	if !ok {
		return false, nil
	}
	if sess == nil {
		return false, nil
	}

	w.runMu.Lock()
	if w.cancel != nil {
		w.cancel()
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSec)*time.Second)
	w.cancel = cancel
	w.runMu.Unlock()

	w.notifyDialogClose()
	go func() {
		defer cancel()
		var cueMu sync.Mutex
		var cueDone chan struct{}
		cueCanceled := false
		cueTimer := time.AfterFunc(1200*time.Millisecond, func() {
			cueMu.Lock()
			if cueCanceled || reqCtx.Err() != nil {
				cueMu.Unlock()
				return
			}
			done := make(chan struct{})
			cueDone = done
			cueMu.Unlock()
			defer close(done)
			log.Printf("⏳ [weather] slow lookup (>=1.2s), playing wait cue")
			if err := sess.PlayWaitCueContext(reqCtx, "query", "正在查询中，请稍候"); err != nil && reqCtx.Err() == nil {
				log.Printf("⚠️ [weather] wait cue failed: %v", err)
			}
		})
		waitCue := func() {
			cueMu.Lock()
			cueCanceled = true
			cueTimer.Stop()
			done := cueDone
			cueMu.Unlock()
			if done != nil {
				select {
				case <-done:
				case <-reqCtx.Done():
				}
			}
		}
		reply, err := w.lookupReply(reqCtx, city, dayOffset)
		waitCue()
		if err != nil {
			if reqCtx.Err() != nil {
				return
			}
			log.Printf("⚠️ [weather] lookup failed city=%q: %v", city, err)
			reply = fmt.Sprintf("抱歉，暂时查不到%s的天气。", city)
		}
		log.Printf("🌤️ [weather] city=%s day=%d reply=%q", city, dayOffset, reply)
		if err := sess.PlayTTSContext(reqCtx, reply, device.DefaultPlayTTSTimeoutMs); err != nil && reqCtx.Err() == nil {
			log.Printf("⚠️ [weather] tts failed: %v", err)
		}
		if reqCtx.Err() == nil {
			w.notifyDialogClose()
			go func(target *device.Session) {
				if err := target.FinishDialog(); err != nil {
					log.Printf("⚠️ [weather] finish_dialog failed: %v", err)
				}
			}(sess)
		}
	}()
	return true, nil
}

// HandleQuery runs a synchronous weather lookup and speaks the reply on sess (handy for tests and direct calls).
func (w *WeatherSkill) HandleQuery(ctx context.Context, sess *device.Session, text string) (bool, string, error) {
	cfg := w.config()
	if !cfg.Enabled {
		return false, "", nil
	}
	city, dayOffset, ok := ParseWeatherQuery(text, cfg.DefaultCity)
	if !ok {
		return false, "", nil
	}
	reply, err := w.lookupReply(ctx, city, dayOffset)
	if err != nil {
		return true, "", err
	}
	if sess != nil {
		if err := sess.PlayTTSContext(ctx, reply, device.DefaultPlayTTSTimeoutMs); err != nil {
			return true, reply, err
		}
	}
	return true, reply, nil
}

func (w *WeatherSkill) lookupReply(ctx context.Context, city string, dayOffset int) (string, error) {
	_, fetcher := w.configAndFetcher()
	report, err := fetcher.Fetch(ctx, city, dayOffset)
	if err != nil {
		return "", err
	}
	if report.City == "" {
		report.City = city
	}
	if report.DayLabel == "" {
		report.DayLabel = dayLabel(dayOffset)
	}
	return report.FormatSpeech(), nil
}

// Stop cancels any in-flight weather request or TTS call.
func (w *WeatherSkill) Stop() {
	w.runMu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

var (
	weatherTriggerRe = regexp.MustCompile(`天气`)
	weatherStripRe   = regexp.MustCompile(`^(?:请|你|帮我|给我)?(?:查一下|查询|看看|问一下|告诉我)?`)
	weatherSuffixRe  = regexp.MustCompile(`(?:的)?天气(?:怎么样|如何|好不好|预报|情况)?[？?。！!]*$`)
)

// ParseWeatherQuery detects whether text asks for weather and extracts (city, dayOffset).
// dayOffset: 0 = 今天, 1 = 明天, 2 = 后天.
func ParseWeatherQuery(text, defaultCity string) (city string, dayOffset int, ok bool) {
	cleaned := strings.TrimSpace(text)
	if cleaned == "" || !weatherTriggerRe.MatchString(cleaned) {
		return "", 0, false
	}

	s := weatherStripRe.ReplaceAllString(cleaned, "")
	s = strings.TrimSpace(s)

	switch {
	case strings.Contains(s, "后天"):
		dayOffset = 2
		s = strings.ReplaceAll(s, "后天", "")
	case strings.Contains(s, "明天"):
		dayOffset = 1
		s = strings.ReplaceAll(s, "明天", "")
	case strings.Contains(s, "今天"):
		dayOffset = 0
		s = strings.ReplaceAll(s, "今天", "")
	}

	s = weatherSuffixRe.ReplaceAllString(strings.TrimSpace(s), "")
	s = strings.Trim(strings.TrimSpace(s), "的市省，,。！？!? ")
	if s == "" {
		s = strings.TrimSpace(defaultCity)
		if s == "" {
			s = "北京"
		}
	}
	return s, dayOffset, true
}

func dayLabel(offset int) string {
	switch offset {
	case 1:
		return "明天"
	case 2:
		return "后天"
	default:
		return "今天"
	}
}

// OpenMeteoFetcher queries Open-Meteo's keyless geocoding and forecast HTTP APIs.
type OpenMeteoFetcher struct {
	geocodeURL  string
	forecastURL string
	httpClient  *http.Client
}

// NewOpenMeteoFetcher constructs an OpenMeteoFetcher with optional proxy and timeout.
func NewOpenMeteoFetcher(proxy string, timeout time.Duration) *OpenMeteoFetcher {
	f, err := newOpenMeteoFetcher(proxy, timeout)
	if err != nil {
		log.Printf("⚠️ [weather] ignoring invalid proxy %q: %v", proxy, err)
		f, _ = newOpenMeteoFetcher("", timeout)
	}
	return f
}

func newOpenMeteoFetcher(proxy string, timeout time.Duration) (*OpenMeteoFetcher, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	client, err := httpx.NewClient(httpx.ClientOptions{
		Proxy:   proxy,
		Timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	return &OpenMeteoFetcher{
		geocodeURL:  "https://geocoding-api.open-meteo.com/v1/search",
		forecastURL: "https://api.open-meteo.com/v1/forecast",
		httpClient:  client,
	}, nil
}

// Fetch resolves city coordinates and retrieves weather for dayOffset (0..2).
func (f *OpenMeteoFetcher) Fetch(ctx context.Context, city string, dayOffset int) (WeatherReport, error) {
	if dayOffset < 0 {
		dayOffset = 0
	}
	if dayOffset > 2 {
		dayOffset = 2
	}

	geoEndpoint, err := url.Parse(f.geocodeURL)
	if err != nil {
		return WeatherReport{}, err
	}
	gq := geoEndpoint.Query()
	gq.Set("name", city)
	gq.Set("count", "1")
	gq.Set("language", "zh")
	gq.Set("format", "json")
	geoEndpoint.RawQuery = gq.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, geoEndpoint.String(), nil)
	if err != nil {
		return WeatherReport{}, err
	}
	resp, err := f.httpClient.Do(req)
	if err != nil {
		return WeatherReport{}, fmt.Errorf("geocode request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return WeatherReport{}, fmt.Errorf("geocode status=%d", resp.StatusCode)
	}

	var geo struct {
		Results []struct {
			Name      string  `json:"name"`
			Latitude  float64 `json:"latitude"`
			Longitude float64 `json:"longitude"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxWeatherBodyBytes)).Decode(&geo); err != nil {
		return WeatherReport{}, fmt.Errorf("decode geocode: %w", err)
	}
	if len(geo.Results) == 0 {
		return WeatherReport{}, fmt.Errorf("city %q not found", city)
	}
	place := geo.Results[0]

	fcEndpoint, err := url.Parse(f.forecastURL)
	if err != nil {
		return WeatherReport{}, err
	}
	fq := fcEndpoint.Query()
	fq.Set("latitude", fmt.Sprintf("%.4f", place.Latitude))
	fq.Set("longitude", fmt.Sprintf("%.4f", place.Longitude))
	fq.Set("current", "temperature_2m,weather_code")
	fq.Set("daily", "weather_code,temperature_2m_max,temperature_2m_min")
	fq.Set("timezone", "Asia/Shanghai")
	fq.Set("forecast_days", "3")
	fcEndpoint.RawQuery = fq.Encode()

	fcReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fcEndpoint.String(), nil)
	if err != nil {
		return WeatherReport{}, err
	}
	fcResp, err := f.httpClient.Do(fcReq)
	if err != nil {
		return WeatherReport{}, fmt.Errorf("forecast request: %w", err)
	}
	defer fcResp.Body.Close()
	if fcResp.StatusCode != http.StatusOK {
		return WeatherReport{}, fmt.Errorf("forecast status=%d", fcResp.StatusCode)
	}

	var fc struct {
		Current struct {
			Temp float64 `json:"temperature_2m"`
			Code int     `json:"weather_code"`
		} `json:"current"`
		Daily struct {
			Codes []int     `json:"weather_code"`
			Max   []float64 `json:"temperature_2m_max"`
			Min   []float64 `json:"temperature_2m_min"`
		} `json:"daily"`
	}
	if err := json.NewDecoder(io.LimitReader(fcResp.Body, maxWeatherBodyBytes)).Decode(&fc); err != nil {
		return WeatherReport{}, fmt.Errorf("decode forecast: %w", err)
	}
	if len(fc.Daily.Codes) <= dayOffset || len(fc.Daily.Max) <= dayOffset || len(fc.Daily.Min) <= dayOffset {
		return WeatherReport{}, fmt.Errorf("incomplete forecast data for day=%d", dayOffset)
	}

	code := fc.Daily.Codes[dayOffset]
	var curTemp *float64
	if dayOffset == 0 {
		t := fc.Current.Temp
		curTemp = &t
		code = fc.Current.Code
	}
	name := place.Name
	if name == "" {
		name = city
	}
	return WeatherReport{
		City:        name,
		DayLabel:    dayLabel(dayOffset),
		Condition:   wmoCodeZH(code),
		TempMinC:    fc.Daily.Min[dayOffset],
		TempMaxC:    fc.Daily.Max[dayOffset],
		CurrentTemp: curTemp,
	}, nil
}

func wmoCodeZH(code int) string {
	switch code {
	case 0:
		return "晴"
	case 1:
		return "晴间多云"
	case 2:
		return "多云"
	case 3:
		return "阴"
	case 45, 48:
		return "有雾"
	case 51, 53, 55, 56, 57:
		return "毛毛雨"
	case 61, 63, 65, 66, 67:
		return "有雨"
	case 71, 73, 75, 77:
		return "有雪"
	case 80, 81, 82:
		return "阵雨"
	case 85, 86:
		return "阵雪"
	case 95, 96, 99:
		return "雷阵雨"
	default:
		return "多云"
	}
}
