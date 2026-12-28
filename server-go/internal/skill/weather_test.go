package skill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenMeteoFetcherFormatAndFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "geo") {
			_, _ = w.Write([]byte(`{"results":[{"name":"深圳","latitude":22.54,"longitude":114.06}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"current":{"temperature_2m":21.3,"weather_code":0},"daily":{"weather_code":[0,2,61],"temperature_2m_max":[24,25,22],"temperature_2m_min":[15,16,14]}}`))
	}))
	defer srv.Close()

	f := NewOpenMeteoFetcher("", 5*time.Second)
	f.geocodeURL = srv.URL + "/geo"
	f.forecastURL = srv.URL + "/forecast"

	rep, err := f.Fetch(context.Background(), "深圳", 0)
	if err != nil {
		t.Fatalf("Fetch today: %v", err)
	}
	speech := rep.FormatSpeech()
	if !strings.Contains(speech, "深圳今天晴") || !strings.Contains(speech, "21度") {
		t.Fatalf("unexpected today speech: %q", speech)
	}

	rep2, err := f.Fetch(context.Background(), "深圳", 2)
	if err != nil {
		t.Fatalf("Fetch day+2: %v", err)
	}
	if rep2.DayLabel != "后天" || rep2.Condition != "有雨" || rep2.CurrentTemp != nil {
		t.Fatalf("unexpected day+2 report: %+v", rep2)
	}
	if got := rep2.FormatSpeech(); !strings.Contains(got, "深圳后天有雨") {
		t.Fatalf("unexpected day+2 speech: %q", got)
	}
}
