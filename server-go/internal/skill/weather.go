package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"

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
