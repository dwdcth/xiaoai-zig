package music

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeDevice struct {
	mu      sync.Mutex
	scripts []string
	stops   int
	aborts  int
}

func (f *fakeDevice) RunShell(script string, _ uint64) (string, string, int, error) {
	f.mu.Lock()
	f.scripts = append(f.scripts, script)
	f.mu.Unlock()
	if strings.Contains(script, "tts_play.sh") {
		return "/tmp/tts/tts_1.mp3", "", 0, nil
	}
	return `{"code":0}`, "", 0, nil
}

func (f *fakeDevice) StopTTS() error {
	f.mu.Lock()
	f.stops++
	f.mu.Unlock()
	return nil
}

func (f *fakeDevice) AbortXiaoAI() error {
	f.mu.Lock()
	f.aborts++
	f.mu.Unlock()
	return nil
}

func TestParsePlayIntentAndChineseNumerals(t *testing.T) {
	cases := []struct {
		in      string
		series  string
		episode int
		story   bool
	}{
		{"西游记11集", "西游记", 11, false},
		{"水浒传第六集", "水浒传", 6, false},
		{"故事三国第一季第二十三集", "三国第一季", 23, true},
		{"周杰伦88", "周杰伦88", 0, false},
		{"歌曲晴天", "晴天", 0, false},
	}
	for _, tc := range cases {
		got := ParsePlayIntent(tc.in)
		if got.SeriesName != tc.series || got.Episode != tc.episode || got.IsStory != tc.story {
			t.Fatalf("ParsePlayIntent(%q) = %+v, want series=%q ep=%d story=%v",
				tc.in, got, tc.series, tc.episode, tc.story)
		}
	}
	if got := Normalize("，停止！"); got != "停止" {
		t.Fatalf("Normalize = %q, want 停止", got)
	}
	if got := NormalizedForMatch("播放《凤凰传奇》的音乐。"); got != "播放凤凰传奇的音乐" {
		t.Fatalf("NormalizedForMatch = %q, want 播放凤凰传奇的音乐", got)
	}
	if artist, ok := ParseArtistIntent("周杰伦的歌"); !ok || artist != "周杰伦" {
		t.Fatalf("ParseArtistIntent = %q ok=%v", artist, ok)
	}
}

func TestIndexerSearchEpisodeAndWAVDuration(t *testing.T) {
	dir := t.TempDir()
	wavPath := filepath.Join(dir, "西游记第02集.wav")
	writeTinyWAV(t, wavPath, 16000, 16000*2) // 1 second mono 16kHz 16-bit

	ep1 := filepath.Join(dir, "西游记第01集.wav")
	writeTinyWAV(t, ep1, 16000, 16000*2)

	song := filepath.Join(dir, "晴天.wav")
	writeTinyWAV(t, song, 16000, 16000*4) // 2 seconds

	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		Search:  SearchConfig{MaxResults: 10},
	}
	cfg.ApplyDefaults()
	idx := NewIndexer(cfg)
	if err := idx.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(idx.Songs()) != 3 {
		t.Fatalf("expected 3 songs, got %d", len(idx.Songs()))
	}

	hits := idx.Search("晴天", 5)
	if len(hits) != 1 || hits[0].DurationMs != 2000 {
		t.Fatalf("unexpected search hits: %+v", hits)
	}

	eps := idx.SearchEpisode("西游记", 2, 10)
	if len(eps) != 1 || eps[0].Episode != 2 {
		t.Fatalf("unexpected episode hits: %+v", eps)
	}
}

func TestPlayerDeviceRPCAndFileServer(t *testing.T) {
	dir := t.TempDir()
	audioPath := filepath.Join(dir, "test'song.wav")
	writeTinyWAV(t, audioPath, 16000, 16000*2)

	fs := NewFileServer(&HTTPConfig{Port: 18080, BaseURL: "http://127.0.0.1:18080"})
	fs.AllowFile(audioPath)
	rawURL := fs.CreateFileURL(audioPath)
	if rawURL == "" {
		t.Fatal("CreateFileURL returned empty string")
	}

	// Verify FileServer serves allowed file with Range support and rejects unknown paths.
	ts := httptest.NewServer(fs)
	defer ts.Close()
	u := strings.Replace(rawURL, "http://127.0.0.1:18080", ts.URL, 1)
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("Range", "bytes=0-15")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET file: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || len(body) != 16 {
		t.Fatalf("expected 206 with 16 bytes, got status=%d len=%d", resp.StatusCode, len(body))
	}
	badResp, err := http.Get(ts.URL + "/file/deadbeef/nope.wav")
	if err != nil {
		t.Fatalf("GET bad file: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unallowed file, got %d", badResp.StatusCode)
	}

	// Verify Player drives PlayURL, Pause, Resume, Stop, StopTTS via Device interface.
	dev := &fakeDevice{}
	p := NewPlayer(fs, nil, WithDevice(dev), WithWatchdog(false))
	if !p.SetQueue([]SongItem{
		{Path: audioPath, URL: rawURL, Title: "test1"},
		{Path: audioPath + "2", URL: rawURL, Title: "test2"},
	}) {
		t.Fatal("SetQueue returned false")
	}
	if !p.Pause() || !p.IsPaused() {
		t.Fatal("expected Pause to succeed")
	}
	if !p.Resume() || p.CurrentState() != StatePlaying {
		t.Fatal("expected Resume to succeed")
	}
	if !p.Next() {
		t.Fatal("expected Next to advance")
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := p.StopTTS(); err != nil {
		t.Fatalf("StopTTS: %v", err)
	}

	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.stops != 1 {
		t.Fatalf("expected 1 StopTTS call, got %d", dev.stops)
	}
	foundPlayURL := false
	for _, s := range dev.scripts {
		if strings.Contains(s, "player_play_url") && strings.Contains(s, "player_reset") {
			foundPlayURL = true
		}
	}
	if !foundPlayURL {
		t.Fatalf("expected player_reset + player_play_url script, got %v", dev.scripts)
	}

	// Verify MP3 ID3v2 size operator precedence fix.
	id3 := [10]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 1, 2} // synchsafe 128+2=130, +10 header = 140
	if got := mp3ID3v2Size(id3[:]); got != 140 {
		t.Fatalf("mp3ID3v2Size = %d, want 140", got)
	}

	// Verify Module OnEvent handles playing status JSON cleanly without crashing.
	cfg := &MusicConfig{Enabled: true, Dirs: []string{dir}}
	cfg.ApplyDefaults()
	m := New(cfg)
	m.SetDevice(dev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.ctx = ctx
	m.player = p
	rawPlaying := json.RawMessage(`"Playing"`)
	if m.OnEvent("playing", &rawPlaying) {
		t.Fatal("playing event should not short-circuit other listeners")
	}
	if !m.IsPlaying() {
		t.Fatal("expected IsPlaying() == true after Playing event")
	}
}

func TestFuzzyHanOverlapNoPrefixEpisodeAndAISpeakingSuppress(t *testing.T) {
	dir := t.TempDir()
	ep1 := filepath.Join(dir, "神奇校车_第01集.wav")
	writeTinyWAV(t, ep1, 16000, 3200)
	cfg := &MusicConfig{Enabled: true, Dirs: []string{dir}}
	cfg.ApplyDefaults()
	idx := NewIndexer(cfg)
	idx.Refresh()

	// 1) Fuzzy ordered Han overlap: "神奇校生" matches "神奇校车" locally (3/4 ordered Han runes).
	hits := idx.Search("神奇校生", 5)
	if len(hits) == 0 || !strings.Contains(hits[0].Path, "神奇校车") {
		t.Fatalf("expected fuzzy match for 神奇校生 -> 神奇校车, got %+v", hits)
	}

	// 2) Omitted "播放" prefix episode command: "神奇校车，第一集" routes straight to music.
	m := New(cfg)
	m.indexer = idx
	if m.classifyInstruction("神奇校车，第一集", NormalizedForMatch("神奇校车，第一集")) == nil {
		t.Fatal("expected '神奇校车，第一集' without 播放 prefix to classify as music intent")
	}
	if m.classifyInstruction("今天第一集很好看", NormalizedForMatch("今天第一集很好看")) != nil {
		t.Fatal("expected unrelated sentence containing 第一集 not to be claimed by music")
	}

	// 3) AI speaking suppresses playing transitions so paused story queue is not cleared.
	p := NewPlayer(nil, idx, WithDevice(&fakeDevice{}), WithWatchdog(false))
	p.SetQueue([]SongItem{{Path: ep1, URL: "http://127.0.0.1/1.wav", Episode: 1}})
	if !p.Pause() || !p.IsPaused() {
		t.Fatal("expected paused state")
	}
	speaking := true
	p.SetAISpeakingChecker(func() bool { return speaking })
	p.OnPlayingStatus("Playing")
	p.OnPlayingStatus("Idle")
	p.OnPlayingStatus("Idle")
	if !p.IsPaused() {
		t.Fatalf("expected paused state preserved during AI speaking, got %v", p.CurrentState())
	}

	// 4) device_poll <70% progress with status=0 (even for Episode>0 stories) pauses instead of skipping to ep2.
	p.SetAISpeakingChecker(nil)
	ep2 := filepath.Join(dir, "神奇校车_第02集.wav")
	writeTinyWAV(t, ep2, 16000, 3200)
	p2 := NewPlayer(nil, idx, WithDevice(&fakeDevice{}), WithWatchdog(false))
	p2.SetQueue([]SongItem{
		{Path: ep1, URL: "http://127.0.0.1/1.wav", Episode: 1, DurationMs: 24 * 60 * 1000},
		{Path: ep2, URL: "http://127.0.0.1/2.wav", Episode: 2, DurationMs: 24 * 60 * 1000},
	})
	p2.lastPlayURLAt = time.Now().Add(-15 * time.Second)
	p2.queryStatus = func() (deviceStatus, error) {
		return deviceStatus{Status: 0, PositionMs: 13000, DurationMs: 24 * 60 * 1000}, nil
	}
	p2.pollDeviceOnce()
	p2.pollDeviceOnce()
	curSong, ok := p2.CurrentSong()
	if !p2.IsPaused() || !ok || curSong.Episode != 1 {
		t.Fatalf("expected early idle on ep1 to pause and stay on ep1, state=%v ok=%v song=%+v", p2.CurrentState(), ok, curSong)
	}

	// 5) Bare "播放" resumes paused playback instead of falling through to chat.
	m2 := New(cfg)
	m2.indexer = idx
	m2.player = p2
	if m2.classifyInstruction("播放", NormalizedForMatch("播放")) == nil {
		t.Fatal("expected bare '播放' with paused song to classify as resume")
	}
}

func writeTinyWAV(t *testing.T, path string, sampleRate uint32, dataLen uint32) {
	t.Helper()
	var buf []byte
	byteRate := sampleRate * 2 // 16-bit mono
	buf = append(buf, "RIFF"...)
	buf = binary.LittleEndian.AppendUint32(buf, 36+dataLen)
	buf = append(buf, "WAVE"...)
	buf = append(buf, "fmt "...)
	buf = binary.LittleEndian.AppendUint32(buf, 16)
	buf = binary.LittleEndian.AppendUint16(buf, 1) // PCM
	buf = binary.LittleEndian.AppendUint16(buf, 1) // mono
	buf = binary.LittleEndian.AppendUint32(buf, sampleRate)
	buf = binary.LittleEndian.AppendUint32(buf, byteRate)
	buf = binary.LittleEndian.AppendUint16(buf, 2)  // block align
	buf = binary.LittleEndian.AppendUint16(buf, 16) // bits per sample
	buf = append(buf, "data"...)
	buf = binary.LittleEndian.AppendUint32(buf, dataLen)
	buf = append(buf, make([]byte, dataLen)...)
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatalf("writeTinyWAV: %v", err)
	}
}
