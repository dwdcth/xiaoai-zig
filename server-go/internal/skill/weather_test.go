package skill

import (
	"context"
	"strings"
	"testing"

	"yinxiang/server-go/internal/gateway"
)

type fakeWeatherFetcher struct {
	city      string
	dayOffset int
	report    WeatherReport
}

func (f *fakeWeatherFetcher) Fetch(_ context.Context, city string, dayOffset int) (WeatherReport, error) {
	f.city = city
	f.dayOffset = dayOffset
	r := f.report
	if r.City == "" {
		r.City = city
	}
	if r.DayLabel == "" {
		r.DayLabel = dayLabel(dayOffset)
	}
	return r, nil
}

func TestParseWeatherQueryAndSkill(t *testing.T) {
	cases := []struct {
		text    string
		city    string
		day     int
		matched bool
	}{
		{"北京天气", "北京", 0, true},
		{"请查一下明天上海的天气怎么样？", "上海", 1, true},
		{"后天天气", "杭州", 2, true},
		{"播放晴天", "", 0, false},
	}
	for _, tc := range cases {
		city, day, ok := ParseWeatherQuery(tc.text, "杭州")
		if ok != tc.matched || city != tc.city || day != tc.day {
			t.Fatalf("ParseWeatherQuery(%q) = (%q,%d,%v), want (%q,%d,%v)",
				tc.text, city, day, ok, tc.city, tc.day, tc.matched)
		}
	}

	cur := 21.3
	fetcher := &fakeWeatherFetcher{
		report: WeatherReport{Condition: "晴", TempMinC: 15, TempMaxC: 24, CurrentTemp: &cur},
	}
	ws := NewWeatherSkill(gateway.WeatherConfig{Enabled: true, DefaultCity: "北京", TimeoutSec: 5}, "", fetcher)
	sess, spoken, _, mu := newMockSession(t)

	handled, reply, err := ws.HandleQuery(context.Background(), sess, "今天深圳天气怎么样")
	if err != nil || !handled {
		t.Fatalf("HandleQuery: handled=%v err=%v", handled, err)
	}
	if fetcher.city != "深圳" || fetcher.dayOffset != 0 {
		t.Fatalf("unexpected fetcher args: city=%q day=%d", fetcher.city, fetcher.dayOffset)
	}
	if !strings.Contains(reply, "深圳今天晴") || !strings.Contains(reply, "21度") {
		t.Fatalf("unexpected reply: %q", reply)
	}
	mu.Lock()
	gotSpoken := append([]string(nil), *spoken...)
	mu.Unlock()
	if len(gotSpoken) != 1 || !strings.Contains(gotSpoken[0], "深圳今天晴") {
		t.Fatalf("expected spoken TTS weather reply, got %v", gotSpoken)
	}
}

func TestWeatherSkillReloadRebuildsFetcher(t *testing.T) {
	ws := NewWeatherSkill(gateway.WeatherConfig{Enabled: true, DefaultCity: "北京", TimeoutSec: 5}, "", nil)
	origFetcher := ws.fetcher

	// Unchanged Proxy/TimeoutSec keeps the existing fetcher instance.
	cfg := gateway.DefaultConfig()
	cfg.Weather = gateway.WeatherConfig{Enabled: true, DefaultCity: "上海", TimeoutSec: 5}
	cfg.Proxy = ""
	if err := ws.ReloadConfig(cfg); err != nil {
		t.Fatalf("ReloadConfig unchanged: %v", err)
	}
	if ws.fetcher != origFetcher {
		t.Fatal("expected fetcher reused when proxy and timeout unchanged")
	}

	// TimeoutSec change rebuilds fetcher.
	cfg2 := gateway.DefaultConfig()
	cfg2.Weather = gateway.WeatherConfig{Enabled: true, DefaultCity: "上海", TimeoutSec: 12}
	if err := ws.ReloadConfig(cfg2); err != nil {
		t.Fatalf("ReloadConfig timeout change: %v", err)
	}
	if ws.fetcher == origFetcher {
		t.Fatal("expected fetcher rebuilt when TimeoutSec changed")
	}
	afterTimeout := ws.fetcher

	// Proxy change rebuilds fetcher.
	cfg3 := gateway.DefaultConfig()
	cfg3.Weather = cfg2.Weather
	cfg3.Proxy = "http://127.0.0.1:7890"
	if err := ws.ReloadConfig(cfg3); err != nil {
		t.Fatalf("ReloadConfig proxy change: %v", err)
	}
	if ws.fetcher == afterTimeout {
		t.Fatal("expected fetcher rebuilt when Proxy changed")
	}
	afterProxy := ws.fetcher

	// Invalid proxy fails cleanly without clobbering active fetcher/config.
	badCfg := gateway.DefaultConfig()
	badCfg.Weather = gateway.WeatherConfig{Enabled: true, DefaultCity: "广州", TimeoutSec: 9}
	badCfg.Proxy = "not-a-valid-proxy"
	if err := ws.ReloadConfig(badCfg); err == nil {
		t.Fatal("expected error for invalid proxy")
	}
	if ws.fetcher != afterProxy || ws.config().DefaultCity != "上海" {
		t.Fatalf("failed reload clobbered weather state: city=%q", ws.config().DefaultCity)
	}
}
