package music

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type stubCandidateLX struct {
	mu            sync.Mutex
	cands         []LXCandidate
	urls          map[string]string
	failKeys      map[string]bool
	searchCalls   int
	lastKeyword   string
	resolvedOrder []string
}

func (s *stubCandidateLX) Resolve(context.Context, string) (*LXTrack, error) {
	return nil, errors.New("should use SearchCandidates")
}

func (s *stubCandidateLX) Download(context.Context, *LXTrack, string) error {
	return errors.New("download skipped in stub")
}

func (s *stubCandidateLX) SearchCandidates(_ context.Context, keyword string, _ int) ([]LXCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.searchCalls++
	s.lastKeyword = keyword
	return append([]LXCandidate(nil), s.cands...), nil
}

func (s *stubCandidateLX) ResolveCandidate(_ context.Context, c LXCandidate) (*LXTrack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := c.Source + ":" + c.Name + ":" + c.Singer
	s.resolvedOrder = append(s.resolvedOrder, key)
	if s.failKeys[key] {
		return nil, errors.New("dead url")
	}
	u := s.urls[key]
	if u == "" {
		return nil, errors.New("empty url")
	}
	return &LXTrack{
		Name:       c.Name,
		Singer:     c.Singer,
		Source:     c.Source,
		Quality:    "128k",
		URL:        u,
		DurationMs: c.DurationMs,
	}, nil
}

func newSwitchTestModule(t *testing.T, dir string, lx lxResolver) (*Module, *[]string) {
	t.Helper()
	cfg := MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 0, BaseURL: "http://127.0.0.1:18080"},
		LX:      LXConfig{Enabled: true, Download: false},
	}
	cfg.ApplyDefaults()
	m := New(&cfg)
	m.lx = lx
	m.ctx = context.Background()
	var played []string
	var mu sync.Mutex
	m.player = NewPlayer(m.fileSrv, m.indexer, WithWatchdog(false))
	m.player.playURL = func(u string) error {
		mu.Lock()
		played = append(played, u)
		mu.Unlock()
		return nil
	}
	m.player.runShell = func(string) (string, error) { return "", nil }
	m.player.speak = func(string) error { return nil }
	return m, &played
}

func TestSwitchAlternativeOnlineDedupSkipBrokenAndExhaust(t *testing.T) {
	dir := t.TempDir()
	lx := &stubCandidateLX{
		cands: []LXCandidate{
			{Name: "西游记", Singer: "张卫健", Source: "kw", DurationMs: 180000},
			{Name: "西游记", Singer: "张卫健", Source: "wy", DurationMs: 181000}, // duplicate across platform (within 5s)
			{Name: "西游记", Singer: "群星", Source: "tx", DurationMs: 195000},  // dead url -> skipped
			{Name: "西游记", Singer: "蒋大为", Source: "wy", DurationMs: 215000}, // distinct singer -> #2 played
			{Name: "西游记", Singer: "许镜清", Source: "kw", DurationMs: 240000}, // distinct -> #3 played
		},
		urls: map[string]string{
			"kw:西游记:张卫健": "http://ex/1.mp3",
			"wy:西游记:张卫健": "http://ex/1dup.mp3",
			"wy:西游记:蒋大为": "http://ex/2.mp3",
			"kw:西游记:许镜清": "http://ex/3.mp3",
		},
		failKeys: map[string]bool{
			"tx:西游记:群星": true,
		},
	}
	m, played := newSwitchTestModule(t, dir, lx)

	// Nothing playing -> polite message.
	if ok, msg := m.EinoSwitchAlternative(); ok || !strings.Contains(msg, "没有") {
		t.Fatalf("expected idle switch rejected, got ok=%v msg=%q", ok, msg)
	}

	started, msg := m.EinoPlaySong("西游记", "")
	if !started {
		t.Fatalf("EinoPlaySong failed: %s", msg)
	}
	if len(*played) != 1 || (*played)[0] != "http://ex/1.mp3" {
		t.Fatalf("unexpected initial play: %v", *played)
	}

	// First switch skips duplicate wy:张卫健 and dead tx:群星, plays wy:蒋大为.
	if ok, msg := m.EinoSwitchAlternative(); !ok {
		t.Fatalf("first switch failed: %s", msg)
	}
	if (*played)[1] != "http://ex/2.mp3" {
		t.Fatalf("expected http://ex/2.mp3, got %v", *played)
	}

	// Second switch plays kw:许镜清 without re-searching.
	if ok, msg := m.EinoSwitchAlternative(); !ok {
		t.Fatalf("second switch failed: %s", msg)
	}
	if (*played)[2] != "http://ex/3.mp3" {
		t.Fatalf("expected http://ex/3.mp3, got %v", *played)
	}
	if lx.searchCalls != 1 {
		t.Fatalf("expected cached candidates reused (searchCalls=1), got %d", lx.searchCalls)
	}

	// Third switch reports exhausted cleanly.
	if ok, msg := m.EinoSwitchAlternative(); ok || !strings.Contains(msg, "没有找到其他版本") {
		t.Fatalf("expected exhausted message, got ok=%v msg=%q", ok, msg)
	}
}

func TestSwitchAlternativeFromLocalSingleHitSearchesOnlineLazily(t *testing.T) {
	dir := t.TempDir()
	localPath := filepath.Join(dir, "西游记 - 张卫健.wav")
	if err := os.WriteFile(localPath, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	lx := &stubCandidateLX{
		cands: []LXCandidate{
			{Name: "西游记", Singer: "张卫健", Source: "kw", DurationMs: 180000}, // same as local -> skipped
			{Name: "西游记", Singer: "蒋大为", Source: "wy", DurationMs: 215000}, // distinct online version
		},
		urls: map[string]string{
			"kw:西游记:张卫健": "http://ex/dup.mp3",
			"wy:西游记:蒋大为": "http://ex/jiang.mp3",
		},
	}
	m, played := newSwitchTestModule(t, dir, lx)
	m.indexer.songs = []IndexedSong{
		{Path: localPath, NameLower: "西游记 - 张卫健", TitleLower: "西游记", ArtistLower: "张卫健", DurationMs: 180000},
	}
	m.fileSrv.AllowFile(localPath)

	started, msg := m.EinoPlaySong("西游记", "")
	if !started {
		t.Fatalf("EinoPlaySong local failed: %s", msg)
	}
	if lx.searchCalls != 0 {
		t.Fatalf("expected local hit to skip initial online search, got %d", lx.searchCalls)
	}

	if ok, msg := m.EinoSwitchAlternative(); !ok {
		t.Fatalf("switch from local single hit failed: %s", msg)
	}
	if lx.searchCalls != 1 || lx.lastKeyword != "西游记" {
		t.Fatalf("expected lazy online search for '西游记', got calls=%d kw=%q", lx.searchCalls, lx.lastKeyword)
	}
	if (*played)[len(*played)-1] != "http://ex/jiang.mp3" {
		t.Fatalf("expected online alternate http://ex/jiang.mp3, got %v", *played)
	}
}

func TestSwitchAlternativeArtistQueueUsesNextWithoutSearching(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "青花瓷 - 周杰伦.wav")
	p2 := filepath.Join(dir, "稻香 - 周杰伦.wav")
	for _, p := range []string{p1, p2} {
		if err := os.WriteFile(p, make([]byte, 1024), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lx := &stubCandidateLX{}
	m, played := newSwitchTestModule(t, dir, lx)
	m.indexer.songs = []IndexedSong{
		{Path: p1, NameLower: "青花瓷 - 周杰伦", TitleLower: "青花瓷", ArtistLower: "周杰伦"},
		{Path: p2, NameLower: "稻香 - 周杰伦", TitleLower: "稻香", ArtistLower: "周杰伦"},
	}
	m.fileSrv.AllowFile(p1)
	m.fileSrv.AllowFile(p2)

	started, msg := m.EinoPlayArtist("周杰伦")
	if !started {
		t.Fatalf("EinoPlayArtist failed: %s", msg)
	}
	if ok, msg := m.EinoSwitchAlternative(); !ok {
		t.Fatalf("switch in artist queue failed: %s", msg)
	}
	if lx.searchCalls != 0 {
		t.Fatalf("expected artist queue switch to use p.Next() without searching, got searchCalls=%d", lx.searchCalls)
	}
	if len(*played) != 2 {
		t.Fatalf("expected 2 played tracks, got %d (%v)", len(*played), *played)
	}
}

func TestSwitchAlternativeDuplicateFilenameStreamsDirectly(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "西游记 - 蒋大为.mp3")
	if err := os.WriteFile(existing, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 0, BaseURL: "http://127.0.0.1:18080"},
		LX:      LXConfig{Enabled: true, Download: true, DownloadDir: dir},
	}
	cfg.ApplyDefaults()
	m := New(&cfg)
	m.ctx = context.Background()
	item := m.buildSwitchSongItem(context.Background(), &LXTrack{
		Name:   "西游记",
		Singer: "蒋大为",
		Source: "wy",
		URL:    "http://ex/live.mp3",
	}, "西游记", map[string]struct{}{existing: {}})
	if item.URL != "http://ex/live.mp3" {
		t.Fatalf("expected duplicate filename collision to stream direct URL, got %+v", item)
	}
}
