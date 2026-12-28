package music

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRankLXGroupsPrefersFuzzyFullMatchOverShortSubstring(t *testing.T) {
	tx := []lxSongInfo{
		{"name": "神奇校车 阅读版 解密岩石", "singer": "鱼儿0妈妈", "source": "tx"},
		{"name": "神奇校车 01 疯狂的树叶旅行（一）", "singer": "严选故事馆", "source": "tx"},
	}
	wy := []lxSongInfo{
		{"name": "神奇", "singer": "孙燕姿", "source": "wy"},
		{"name": "你的世界之外", "singer": "次仁桑珠", "source": "wy"},
	}
	kw := []lxSongInfo{
		{"name": "神奇校车（1）上集-气候大挑战", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车 阅读版 解密岩石 (上)", "singer": "鱼儿0妈妈", "source": "kw"},
	}

	// 1. Exact user intent (without extra middle tag "阅读版").
	rankedExact := rankLXGroups("神奇校车解密岩石", [][]lxSongInfo{tx, wy, kw})
	if got := stringField(rankedExact[0], "name"); got != "神奇校车 阅读版 解密岩石" {
		t.Fatalf("exact query ranked %q first, want 神奇校车 阅读版 解密岩石", got)
	}

	// 2. Real ASR 1-char typo ("解易" instead of "解密") even when tx returns empty.
	rankedTypo := rankLXGroups("神奇校车解易岩石", [][]lxSongInfo{nil, wy, kw})
	if got := stringField(rankedTypo[0], "name"); got != "神奇校车 阅读版 解密岩石 (上)" {
		t.Fatalf("typo query ranked %q first, want 神奇校车 阅读版 解密岩石 (上)", got)
	}

	// 3. Normal exact song + singer query still prioritizes exact match over variants.
	rankedSong := rankLXGroups("周杰伦晴天", [][]lxSongInfo{
		{
			{"name": "晴天 (Live)", "singer": "周杰伦", "source": "tx"},
			{"name": "晴天", "singer": "周杰伦", "source": "tx"},
		},
	})
	if got := stringField(rankedSong[0], "name"); got != "晴天" {
		t.Fatalf("exact song query ranked %q first, want 晴天", got)
	}

	// 4. Short 2-char song title should not trigger fuzzy false matches.
	if s1, s2 := scoreLXCandidate("晴天", "晴天", "周杰伦", 0), scoreLXCandidate("晴天", "雨天", "周杰伦", 0); s1 <= s2 || s2 != 0 {
		t.Fatalf("short 2-char scores unexpected: exact=%d nonmatch=%d", s1, s2)
	}
}

type fakeEpisodeLX struct {
	queries []string
	track   *LXTrack
	err     error
}

func (f *fakeEpisodeLX) Resolve(_ context.Context, keyword string) (*LXTrack, error) {
	f.queries = append(f.queries, keyword)
	if f.err != nil {
		return nil, f.err
	}
	return f.track, nil
}

func (f *fakeEpisodeLX) Download(_ context.Context, _ *LXTrack, targetPath string) error {
	return writeFakeValidMP3(targetPath)
}

func writeFakeValidMP3(path string) error {
	return errors.New("not used in url fallback test")
}

func TestRankLXGroupsEpisodeAwareRanking(t *testing.T) {
	cands := []lxSongInfo{
		{"name": "神奇校车（1）上集-气候大挑战", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车（3）上集-地球内部探秘", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车 第二辑", "singer": "儿童故事", "source": "kw"},
		{"name": "神奇校车1探寻蝙蝠2", "singer": "杂项合集", "source": "kw"},
		{"name": "神奇校车（2）下集-在人体中游览", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车（2）上集-在人体中游览", "singer": "米粒妈英文绘本频道", "source": "kw"},
	}
	ranked := rankLXGroups("神奇校车 2", [][]lxSongInfo{cands})
	if got := stringField(ranked[0], "name"); got != "神奇校车（2）上集-在人体中游览" {
		t.Fatalf("ranked[0]=%q, want 神奇校车（2）上集-在人体中游览", got)
	}
	if got := stringField(ranked[1], "name"); got != "神奇校车（2）下集-在人体中游览" {
		t.Fatalf("ranked[1]=%q, want 神奇校车（2）下集-在人体中游览", got)
	}
	sTop := scoreLXCandidate("神奇校车 2", "神奇校车（2）上集-在人体中游览", "米粒妈英文绘本频道", 0)
	sPart2 := scoreLXCandidate("神奇校车 2", "神奇校车（2）下集-在人体中游览", "米粒妈英文绘本频道", 0)
	sEp1 := scoreLXCandidate("神奇校车 2", "神奇校车（1）上集-气候大挑战", "米粒妈英文绘本频道", 0)
	sJi := scoreLXCandidate("神奇校车 2", "神奇校车 第二辑", "儿童故事", 0)
	if !(sTop > sPart2 && sPart2 > sEp1 && sTop > sJi) {
		t.Fatalf("unexpected episode scores: top=%d part2=%d ep1=%d ji=%d", sTop, sPart2, sEp1, sJi)
	}
}

func TestPlayIntentMissingEpisodeResolvesOnlineWithNumericQuery(t *testing.T) {
	dir := t.TempDir()
	ep1 := filepath.Join(dir, "神奇校车（1）上集-气候大挑战.wav")
	writeTinyWAV(t, ep1, 16000, 16000*2*10)

	dev := &fakeDevice{}
	noWatch := 0.0
	zero := 0
	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 0},
		Search:  SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: PlayerConfig{StatusPollSec: &zero},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	m.SetDevice(dev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = m.Stop() }()
	if err := m.indexer.AddSong(ep1); err != nil {
		t.Fatalf("AddSong ep1: %v", err)
	}

	// 1) Local ep2 missing -> must query lx with "神奇校车 2" (not "第二集") and play ep2.
	lx := &fakeEpisodeLX{
		track: &LXTrack{
			Name:   "神奇校车（2）上集-在人体中游览",
			Singer: "米粒妈英文绘本频道",
			URL:    "http://127.0.0.1/ep2.mp3",
		},
	}
	m.lx = lx
	if !m.playIntent(PlayIntent{SeriesName: "神奇校车", Episode: 2, IsStory: true}, false) {
		t.Fatal("expected playIntent to handle missing episode 2 via lx")
	}
	if len(lx.queries) != 1 || lx.queries[0] != "神奇校车 2" {
		t.Fatalf("expected lx query '神奇校车 2', got %v", lx.queries)
	}
	if st := m.Status(); !strings.Contains(st.CurrentSong, "在人体中游览") {
		t.Fatalf("expected episode 2 queued/playing, got status=%+v", st)
	}

	// 2) Online returns not found for ep99 -> must NOT fall back to local ep1.
	lxMiss := &fakeEpisodeLX{err: errors.New("not found")}
	m.lx = lxMiss
	dev.mu.Lock()
	beforeLen := len(dev.scripts)
	dev.mu.Unlock()
	if !m.playIntent(PlayIntent{SeriesName: "神奇校车", Episode: 99, IsStory: true}, false) {
		t.Fatal("expected playIntent to report missing episode 99")
	}
	if len(lxMiss.queries) != 1 || lxMiss.queries[0] != "神奇校车 99" {
		t.Fatalf("expected lx query '神奇校车 99', got %v", lxMiss.queries)
	}
	dev.mu.Lock()
	tail := strings.Join(dev.scripts[beforeLen:], "\n")
	dev.mu.Unlock()
	if !strings.Contains(tail, "没有找到神奇校车第99集") {
		t.Fatalf("expected missing episode 99 speech (no local ep1 fallback), got scripts:\n%s", tail)
	}
}

func TestRankLXGroupsPrefersMainEpisodeOverSubtitleDigitAndOther(t *testing.T) {
	cands := []lxSongInfo{
		{"name": "神奇校车-奋飞的蝴蝶2 (其他)", "singer": "细语微香讲故事", "source": "kw"},
		{"name": "神奇校车（1）上集-气候大挑战", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车（2）下集-在人体中游览", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车（2）上集-在人体中游览", "singer": "米粒妈英文绘本频道", "source": "kw"},
	}
	ranked := rankLXGroups("神奇校车 2", [][]lxSongInfo{cands})
	if got := stringField(ranked[0], "name"); got != "神奇校车（2）上集-在人体中游览" {
		t.Fatalf("ranked[0]=%q, want 神奇校车（2）上集-在人体中游览", got)
	}
	sMain := scoreLXCandidate("神奇校车 2", "神奇校车（2）上集-在人体中游览", "米粒妈英文绘本频道", 0)
	sSub := scoreLXCandidate("神奇校车 2", "神奇校车-奋飞的蝴蝶2 (其他)", "细语微香讲故事", 0)
	if sMain <= sSub+50 {
		t.Fatalf("expected strong main episode score >> weak subtitle digit+(其他): main=%d sub=%d", sMain, sSub)
	}
}

func TestClosedLoopEpisodeContextGapAndMetadata(t *testing.T) {
	if got := inferSeriesFromTitle("神奇校车（2）上集-在人体中游览"); got != "神奇校车" {
		t.Fatalf("inferSeriesFromTitle got %q, want 神奇校车", got)
	}
	if got := inferSeriesFromTitle("晴天"); got != "" {
		t.Fatalf("inferSeriesFromTitle('晴天') got %q, want empty", got)
	}

	dir := t.TempDir()
	ep1 := filepath.Join(dir, "神奇校车（1）上集-气候大挑战.wav")
	ep3 := filepath.Join(dir, "神奇校车（3）上集-地球内部探秘.wav")
	writeTinyWAV(t, ep1, 16000, 16000*2*10)
	writeTinyWAV(t, ep3, 16000, 16000*2*10)

	dev := &fakeDevice{}
	noWatch := 0.0
	zero := 0
	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 0},
		Search:  SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: PlayerConfig{StatusPollSec: &zero},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	m.SetDevice(dev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = m.Stop() }()
	if err := m.indexer.AddSong(ep1); err != nil {
		t.Fatalf("AddSong ep1: %v", err)
	}
	if err := m.indexer.AddSong(ep3); err != nil {
		t.Fatalf("AddSong ep3: %v", err)
	}

	// 1) Local gap [ep1, ep3]: requesting ep2 must NOT play ep3 — must fetch ep2 online and save SeriesName+Episode.
	lx := &fakeEpisodeLX{
		track: &LXTrack{
			Name:   "神奇校车（2）上集-在人体中游览",
			Singer: "米粒妈英文绘本频道",
			URL:    "http://127.0.0.1/ep2.mp3",
		},
	}
	m.lx = lx
	if !m.playIntent(PlayIntent{SeriesName: "神奇校车", Episode: 2, IsStory: true}, false) {
		t.Fatal("expected playIntent to handle local gap ep2 via lx")
	}
	if len(lx.queries) != 1 || lx.queries[0] != "神奇校车 2" {
		t.Fatalf("expected lx query '神奇校车 2', got %v", lx.queries)
	}
	cur, ok := m.player.CurrentSong()
	if !ok || cur.SeriesName != "神奇校车" || cur.Episode != 2 {
		t.Fatalf("expected CurrentSong SeriesName=神奇校车 Episode=2, got ok=%v song=%+v", ok, cur)
	}
	if hist := m.history.Get(); hist.SeriesName != "神奇校车" || hist.Episode != 2 {
		t.Fatalf("expected play history updated to 神奇校车 ep2, got %+v", hist)
	}

	// 2) While ep2 is playing, omitting series name ("播放第一集" / "切到第一集" / "第一集")
	//    must inherit "神奇校车" and switch back to ep1.
	for _, phrase := range []string{"播放第一集", "切到第一集", "换到第一集", "第一集"} {
		job := m.classifyInstruction(phrase, NormalizedForMatch(phrase))
		if job == nil {
			t.Fatalf("expected classifyInstruction to match %q while 神奇校车 ep2 is active", phrase)
		}
		job()
		got, ok := m.player.CurrentSong()
		if !ok || got.Episode != 1 || !strings.Contains(got.DisplayName(), "气候大挑战") {
			t.Fatalf("after %q expected 神奇校车 ep1, got ok=%v song=%+v", phrase, ok, got)
		}
		// Reset back to ep2 with empty SeriesName to prove inferSeriesFromTitle fallback also works.
		m.player.SetQueue([]SongItem{{
			Path:  "lx:test-ep2",
			URL:   "http://127.0.0.1/ep2.mp3",
			Title: "神奇校车（2）上集-在人体中游览",
		}})
	}

	// 3) Local gap [ep1, ep3] when online returns error must speak missing ep2 and NEVER play ep3.
	m.lx = &fakeEpisodeLX{err: errors.New("offline")}
	dev.mu.Lock()
	before := len(dev.scripts)
	dev.mu.Unlock()
	if !m.playIntent(PlayIntent{SeriesName: "神奇校车", Episode: 2, IsStory: true}, false) {
		t.Fatal("expected playIntent to handle offline gap ep2")
	}
	dev.mu.Lock()
	tail := strings.Join(dev.scripts[before:], "\n")
	dev.mu.Unlock()
	if !strings.Contains(tail, "没有找到神奇校车第2集") {
		t.Fatalf("expected missing ep2 speech without playing ep3, got:\n%s", tail)
	}
	if cur, ok := m.player.CurrentSong(); ok && cur.Episode == 3 {
		t.Fatalf("must NOT play ep3 when ep2 requested, got %+v", cur)
	}
}

type slowDownloadLX struct {
	track      *LXTrack
	dlStarted  chan struct{}
	dlRelease  chan struct{}
	dlFinished chan struct{}
	startOnce  sync.Once
}

func (s *slowDownloadLX) Resolve(_ context.Context, _ string) (*LXTrack, error) {
	return s.track, nil
}

func (s *slowDownloadLX) Download(_ context.Context, _ *LXTrack, targetPath string) error {
	s.startOnce.Do(func() { close(s.dlStarted) })
	<-s.dlRelease
	defer close(s.dlFinished)
	// Write a valid tiny WAV (validateAudioFile accepts WAV headers).
	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	hdr[4] = 0x24
	hdr[5] = 0x04 // 36 + 1024 = 1060
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	hdr[16] = 16
	hdr[20] = 1
	hdr[22] = 1
	hdr[24] = 0x80
	hdr[25] = 0x3e
	hdr[28] = 0x00
	hdr[29] = 0x7d
	hdr[32] = 2
	hdr[34] = 16
	copy(hdr[36:40], "data")
	hdr[40] = 0x00
	hdr[41] = 0x04 // 1024
	buf := make([]byte, 44+1024)
	copy(buf[:44], hdr[:])
	return os.WriteFile(targetPath, buf, 0o644)
}

func TestRankLXGroupsHomophonePinyinShenQi(t *testing.T) {
	cands := []lxSongInfo{
		{"name": "神奇校车-恐龙侦探2", "singer": "细语微香讲故事", "source": "kw"},
		{"name": "神奇校车（2）下集-在人体中游览", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车（2）上集-在人体中游览", "singer": "米粒妈英文绘本频道", "source": "kw"},
	}
	ranked := rankLXGroups("神器校车 2", [][]lxSongInfo{cands})
	if got := stringField(ranked[0], "name"); got != "神奇校车（2）上集-在人体中游览" {
		t.Fatalf("homophone '神器校车 2' ranked %q first, want 神奇校车（2）上集-在人体中游览", got)
	}
	sMain := scoreLXCandidate("神器校车 2", "神奇校车（2）上集-在人体中游览", "米粒妈英文绘本频道", 0)
	sDino := scoreLXCandidate("神器校车 2", "神奇校车-恐龙侦探2", "细语微香讲故事", 0)
	if sMain <= sDino+80 {
		t.Fatalf("expected homophone main ep score >> dino subtitle digit: main=%d dino=%d", sMain, sDino)
	}
}

func TestOnlineEpisodeWaitCueAndStreamFirstBackgroundDownload(t *testing.T) {
	dir := t.TempDir()
	ep1 := filepath.Join(dir, "神奇校车（1）上集-气候大挑战.wav")
	writeTinyWAV(t, ep1, 16000, 16000*2*10)

	dev := &fakeDevice{}
	noWatch := 0.0
	zero := 0
	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 0},
		Search:  SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: PlayerConfig{StatusPollSec: &zero},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	m.SetDevice(dev)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = m.Stop() }()
	if err := m.indexer.AddSong(ep1); err != nil {
		t.Fatalf("AddSong ep1: %v", err)
	}

	var cueCalls int
	var cueMu sync.Mutex
	m.player.waitCueFn = func(kind, _ string) error {
		cueMu.Lock()
		if kind == "music" {
			cueCalls++
		}
		cueMu.Unlock()
		return nil
	}

	// 1) Local hit (ep1) MUST trigger zero wait cues.
	if !m.playIntent(PlayIntent{SeriesName: "神奇校车", Episode: 1, IsStory: true}, false) {
		t.Fatal("expected local ep1 play")
	}
	cueMu.Lock()
	if cueCalls != 0 {
		cueMu.Unlock()
		t.Fatalf("expected 0 wait cues on local hit, got %d", cueCalls)
	}
	cueMu.Unlock()

	// 2) Online missing ep2 with slow download (>1s) MUST play wait cue, stream direct URL promptly,
	//    and silently index the downloaded file when background download completes.
	slow := &slowDownloadLX{
		track: &LXTrack{
			Name:   "神奇校车（2）上集-在人体中游览",
			Singer: "米粒妈英文绘本频道",
			URL:    "http://127.0.0.1/ep2.wav",
		},
		dlStarted:  make(chan struct{}),
		dlRelease:  make(chan struct{}),
		dlFinished: make(chan struct{}),
	}
	m.lx = slow
	t0 := time.Now()
	if !m.playIntent(PlayIntent{SeriesName: "神器校车", Episode: 2, IsStory: true}, false) {
		t.Fatal("expected online ep2 stream-first play")
	}
	elapsed := time.Since(t0)
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("expected stream-first play shortly after 1s wait, took %v", elapsed)
	}
	cueMu.Lock()
	if cueCalls != 1 {
		cueMu.Unlock()
		t.Fatalf("expected 1 wait cue for online episode search, got %d", cueCalls)
	}
	cueMu.Unlock()
	cur, ok := m.player.CurrentSong()
	if !ok || !cur.IsOnline() || cur.URL != "http://127.0.0.1/ep2.wav" || cur.Episode != 2 {
		t.Fatalf("expected online direct URL playing first with ep=2, got ok=%v song=%+v", ok, cur)
	}

	// Release background download and confirm it silently adds ep2 to local index without interrupting playback.
	<-slow.dlStarted
	close(slow.dlRelease)
	<-slow.dlFinished
	deadline := time.Now().Add(2 * time.Second)
	found := false
	for time.Now().Before(deadline) {
		hits := m.indexer.SearchEpisode("神奇校车", 2, 1)
		if len(hits) > 0 && hits[0].Episode == 2 {
			found = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatal("expected background download to silently add episode 2 into local index")
	}
}
