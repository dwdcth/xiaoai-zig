package music

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPinyinInitialsAndAliasSearch(t *testing.T) {
	cfg := &MusicConfig{
		Enabled: true,
		Search: SearchConfig{
			MaxResults: 10,
			Aliases: map[string][]string{
				"zhou": {"周杰伦"},
			},
		},
	}
	cfg.ApplyDefaults()
	idx := NewIndexer(cfg)

	songs := []IndexedSong{
		{Path: "/music/周杰伦/晴天.mp3", TitleLower: "晴天", ArtistLower: "周杰伦", AlbumLower: "叶惠美"},
		{Path: "/music/林俊杰/江南.mp3", TitleLower: "江南", ArtistLower: "林俊杰", AlbumLower: "第二天堂"},
		{Path: "/music/陈奕迅/十年.mp3", TitleLower: "十年", ArtistLower: "陈奕迅", AlbumLower: "黑白灰"},
	}
	for i := range songs {
		populateSongSearchFields(&songs[i])
	}
	idx.songs = songs

	for _, q := range []string{"晴天", "qingtian", "qt", "jay", "jay qt", "zjl", "zhou"} {
		hits := idx.Search(q, 5)
		if len(hits) == 0 || !strings.Contains(hits[0].Path, "晴天") {
			if q == "jay" || q == "zjl" || q == "zhou" {
				if len(hits) == 0 || !strings.Contains(hits[0].ArtistLower, "周杰伦") {
					t.Fatalf("query %q expected 周杰伦 hit, got %+v", q, hits)
				}
				continue
			}
			t.Fatalf("query %q expected 晴天 as top hit, got %+v", q, hits)
		}
	}

	// Artist search accepts pinyin, initials, and built-in alias.
	for _, artistQ := range []string{"周杰伦", "zhoujielun", "zjl", "jay"} {
		hits := idx.SearchByArtist(artistQ, 5)
		if len(hits) != 1 || hits[0].TitleLower != "晴天" {
			t.Fatalf("SearchByArtist(%q) = %+v", artistQ, hits)
		}
	}

	// Folder search matches Chinese name, full pinyin, and initials without scanning disk.
	if got := idx.SearchByFolder("zhoujielun", 0); len(got) != 1 || got[0].TitleLower != "晴天" {
		t.Fatalf("SearchByFolder pinyin = %+v", got)
	}
	if got := idx.SearchByFolder("zjl", 0); len(got) != 1 || got[0].TitleLower != "晴天" {
		t.Fatalf("SearchByFolder initials = %+v", got)
	}

	// Backfill legacy JSON index cache lacking pinyin/folder fields.
	idxPath := filepath.Join(t.TempDir(), "legacy_index.json")
	legacy := []IndexedSong{{Path: "/music/周杰伦/七里香.mp3", NameLower: "七里香", TitleLower: "七里香", ArtistLower: "周杰伦"}}
	raw, _ := json.Marshal(legacy)
	if err := os.WriteFile(idxPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Search.IndexFile = idxPath
	idx2 := NewIndexer(cfg)
	if err := idx2.Load(); err != nil {
		t.Fatalf("Load legacy index: %v", err)
	}
	if got := idx2.Search("qlx", 5); len(got) != 1 || got[0].TitleLower != "七里香" {
		t.Fatalf("legacy pinyin backfill search qlx = %+v", got)
	}
}

func TestSQLiteQueuePersistenceAndRestartResume(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	song1 := filepath.Join(dir, "晴天.wav")
	song2 := filepath.Join(dir, "稻香.wav")
	writeTinyWAV(t, song1, 16000, 16000*2*60) // 60s
	writeTinyWAV(t, song2, 16000, 16000*2*60)

	dev := &fakeDevice{}
	zero := 0
	noWatch := 0.0
	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 18992, BaseURL: "http://127.0.0.1:18992"},
		Search:  SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       dbPath,
		},
		Player: PlayerConfig{StatusPollSec: &zero},
	}
	cfg.ApplyDefaults()

	qs, err := OpenSQLiteQueueStore(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteQueueStore: %v", err)
	}
	fs := NewFileServer(&cfg.HTTP)
	fs.AllowFile(song1)
	fs.AllowFile(song2)
	p := NewPlayer(fs, nil, WithDevice(dev), WithQueueStore(qs), WithWatchdog(false))
	var seekedMs int64
	p.seek = func(posMs int64) error {
		seekedMs = posMs
		return nil
	}

	ok := p.SetQueue([]SongItem{
		{Path: song1, URL: fs.CreateFileURL(song1), Title: "晴天", DurationMs: 60000},
		{Path: song2, URL: fs.CreateFileURL(song2), Title: "稻香", DurationMs: 60000},
	})
	if !ok {
		t.Fatal("SetQueue failed")
	}
	p.SetMode(PlaybackModeRepeatAll)
	// Simulate 25s playback elapsed before restart.
	p.mu.Lock()
	p.lastPlayURLAt = time.Now().Add(-25 * time.Second)
	p.mu.Unlock()
	p.SaveState()
	// Disconnect clear must NOT wipe persisted SQLite state.
	p.ClearQueueInMemory()
	if err := qs.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate restart: load from SQLite and resume.
	qs2, err := OpenSQLiteQueueStore(dbPath)
	if err != nil {
		t.Fatalf("reopen state db: %v", err)
	}
	defer qs2.Close()

	rec, found, err := qs2.LoadPlaybackState(context.Background())
	if err != nil || !found || !rec.HasCurrent {
		t.Fatalf("expected persisted state, found=%v rec=%+v err=%v", found, rec, err)
	}
	if rec.Current.Title != "晴天" || len(rec.Queue) != 1 || rec.Mode != PlaybackModeRepeatAll || rec.PositionMs < 20000 {
		t.Fatalf("unexpected persisted record: %+v", rec)
	}

	m := New(cfg)
	m.SetDevice(dev)
	m.fileSrv = NewFileServer(&cfg.HTTP)
	hydrated := m.hydratePlaybackState(rec)

	p2 := NewPlayer(m.fileSrv, nil, WithDevice(dev), WithQueueStore(qs2), WithWatchdog(false))
	p2.seek = func(posMs int64) error {
		seekedMs = posMs
		return nil
	}
	if !p2.RestoreState(hydrated) || !p2.IsRestoredPaused() {
		t.Fatal("expected RestoreState to enter restored paused state")
	}
	if !p2.Resume() {
		t.Fatal("expected Resume after restart to succeed")
	}
	if seekedMs < 15000 {
		t.Fatalf("expected seek near saved position (~22s with 3s rewind), got %dms", seekedMs)
	}

	// Explicit ClearQueue clears SQLite state.
	p2.ClearQueue()
	_, foundAfterClear, err := qs2.LoadPlaybackState(context.Background())
	if err != nil || foundAfterClear {
		t.Fatalf("expected empty state after ClearQueue, found=%v err=%v", foundAfterClear, err)
	}
}

type stubLX struct {
	track *LXTrack
	err   error
}

func (s *stubLX) Resolve(_ context.Context, _ string) (*LXTrack, error) {
	return s.track, s.err
}

func (s *stubLX) Download(_ context.Context, _ *LXTrack, _ string) error {
	return nil
}

func TestLXClientStructuredErrorsAndLocalSimilarFallback(t *testing.T) {
	// 1. Auth 401 classification.
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer authSrv.Close()
	client := NewLXClient(&LXConfig{BaseURL: authSrv.URL, Source: StringList{"kw"}, Quality: StringList{"128k"}, TimeoutSec: 3})
	_, err := client.Resolve(context.Background(), "晴天")
	var lxErr *LXError
	if !errors.As(err, &lxErr) || lxErr.Kind != LXErrAuth {
		t.Fatalf("expected LXErrAuth, got %v", err)
	}
	if hint := LXUserErrorHint("晴天", err); !strings.Contains(hint, "鉴权") {
		t.Fatalf("unexpected auth hint: %q", hint)
	}

	// 2. Server 500 classification.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	client5 := NewLXClient(&LXConfig{BaseURL: errSrv.URL, Source: StringList{"kw"}, Quality: StringList{"128k"}, TimeoutSec: 3})
	_, err = client5.Resolve(context.Background(), "晴天")
	if !errors.As(err, &lxErr) || lxErr.Kind != LXErrServer {
		t.Fatalf("expected LXErrServer, got %v", err)
	}

	// 3. Empty URL classification.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "search") {
			_, _ = w.Write([]byte(`[{"name":"夜曲","singer":"周杰伦","source":"kw"}]`))
			return
		}
		_, _ = w.Write([]byte(`{"url":""}`))
	}))
	defer emptySrv.Close()
	clientEmpty := NewLXClient(&LXConfig{BaseURL: emptySrv.URL, Source: StringList{"kw"}, Quality: StringList{"128k"}, TimeoutSec: 3})
	_, err = clientEmpty.Resolve(context.Background(), "夜曲")
	if !errors.As(err, &lxErr) || lxErr.Kind != LXErrEmptyURL {
		t.Fatalf("expected LXErrEmptyURL, got %v", err)
	}

	// 4. Module fallback: online fails -> TTS explains failure + plays local similar song.
	dir := t.TempDir()
	similarPath := filepath.Join(dir, "晴天原声.wav")
	writeTinyWAV(t, similarPath, 16000, 16000*2)
	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 18993, BaseURL: "http://127.0.0.1:18993"},
		Search:  SearchConfig{MaxResults: 10},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	m.lx = &stubLX{err: wrapLXError(LXErrTimeout, context.DeadlineExceeded)}
	var spoken []string
	var playedURL string
	m.player = NewPlayer(m.fileSrv, m.indexer, WithWatchdog(false))
	m.player.speak = func(text string) error {
		spoken = append(spoken, text)
		return nil
	}
	m.player.playURL = func(u string) error {
		playedURL = u
		return nil
	}
	if err := m.indexer.Refresh(); err != nil {
		t.Fatal(err)
	}
	if !m.handleLXPlay("晴天现场版") {
		t.Fatal("expected handleLXPlay fallback to handle request")
	}
	if playedURL == "" || len(spoken) == 0 || !strings.Contains(spoken[0], "超时") || !strings.Contains(spoken[0], "晴天原声") {
		t.Fatalf("expected timeout hint + local similar playback, spoken=%v url=%q", spoken, playedURL)
	}
}

func TestVolumeAndFolderParsers(t *testing.T) {
	upKws := DefaultCommands.VolumeUpKeywords
	downKws := DefaultCommands.VolumeDownKeywords
	cases := []struct {
		text string
		ok   bool
		set  bool
		val  int
		del  int
	}{
		{"大声点", true, false, 0, 10},
		{"音量调小", true, false, 0, -10},
		{"音量调到50", true, true, 50, 0},
		{"声音设为百分之八十", true, true, 80, 0},
		{"静音", true, true, 0, 0},
		{"最大音量", true, true, 100, 0},
		{"播放晴天", false, false, 0, 0},
	}
	for _, tc := range cases {
		cmd, ok := ParseVolumeCommand(tc.text, 10, upKws, downKws)
		if ok != tc.ok || cmd.Set != tc.set || cmd.Value != tc.val || cmd.Delta != tc.del {
			t.Fatalf("ParseVolumeCommand(%q) = (%+v,%v), want set=%v val=%d del=%d ok=%v",
				tc.text, cmd, ok, tc.set, tc.val, tc.del, tc.ok)
		}
	}

	folderCases := []struct {
		text    string
		matched bool
		folder  string
	}{
		{"播放文件夹里的音乐", true, ""},
		{"播放周杰伦文件夹里的音乐", true, "周杰伦"},
		{"播放文件夹儿歌", true, "儿歌"},
		{"播放晴天", false, ""},
	}
	for _, tc := range folderCases {
		got := ParseFolderPlayCommand(tc.text, DefaultCommands.FolderPlayKeywords)
		if got.Matched != tc.matched || got.Folder != tc.folder {
			t.Fatalf("ParseFolderPlayCommand(%q) = %+v, want matched=%v folder=%q",
				tc.text, got, tc.matched, tc.folder)
		}
	}
}

func TestDirWatchMtimeAndTenThousandSongSearch(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "jay")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(sub, "晴天.wav")
	writeTinyWAV(t, f1, 16000, 16000)

	cfg := &MusicConfig{Enabled: true, Dirs: []string{dir}, Search: SearchConfig{MaxResults: 10}}
	cfg.ApplyDefaults()
	idx := NewIndexer(cfg)
	if err := idx.Refresh(); err != nil {
		t.Fatal(err)
	}
	// Unchanged dir mtime -> no rescan.
	changed, err := idx.RefreshIfChanged()
	if err != nil || changed {
		t.Fatalf("expected unchanged dirs, changed=%v err=%v", changed, err)
	}
	// Adding a new file updates dir mtime -> triggers incremental refresh.
	time.Sleep(15 * time.Millisecond)
	f2 := filepath.Join(sub, "稻香.wav")
	writeTinyWAV(t, f2, 16000, 16000)
	now := time.Now().Add(time.Second)
	_ = os.Chtimes(sub, now, now)
	changed, err = idx.RefreshIfChanged()
	if err != nil || !changed || len(idx.Songs()) != 2 {
		t.Fatalf("expected incremental refresh to pick up 2 songs, changed=%v count=%d err=%v", changed, len(idx.Songs()), err)
	}

	// 10,000-song pure in-memory search performance check (no disk scan).
	large := make([]IndexedSong, 10000)
	for i := 0; i < 10000; i++ {
		artist := "歌手甲"
		title := fmt.Sprintf("曲目%05d", i)
		folder := "综合曲库"
		if i == 7777 {
			artist = "周杰伦"
			title = "晴天"
			folder = "jay精选"
		}
		s := IndexedSong{
			Path:        fmt.Sprintf("/nonexistent/%s/%s-%s.mp3", folder, artist, title),
			TitleLower:  strings.ToLower(title),
			ArtistLower: strings.ToLower(artist),
		}
		populateSongSearchFields(&s)
		large[i] = s
	}
	idx.mu.Lock()
	idx.songs = large
	idx.mu.Unlock()

	start := time.Now()
	for _, q := range []string{"晴天", "qingtian", "qt", "jay"} {
		hits := idx.Search(q, 5)
		if len(hits) == 0 || !strings.Contains(hits[0].TitleLower, "晴天") {
			t.Fatalf("10k search %q failed: %+v", q, hits)
		}
	}
	folderHits := idx.SearchByFolder("jay精选", 0)
	if len(folderHits) != 1 || folderHits[0].TitleLower != "晴天" {
		t.Fatalf("10k folder search failed: %+v", folderHits)
	}
	elapsed := time.Since(start)
	t.Logf("10,000-song 4x Search + 1x FolderSearch completed in %v", elapsed)
	if elapsed > 2*time.Second {
		t.Fatalf("10k search too slow: %v", elapsed)
	}
}

func TestShortCallPrefixFallbackAndNegativeGuards(t *testing.T) {
	dir := t.TempDir()
	writeTinyWAV(t, filepath.Join(dir, "神奇校车（1）.wav"), 16000, 16000)
	writeTinyWAV(t, filepath.Join(dir, "神奇校车（2）.wav"), 16000, 16000)
	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 18992, BaseURL: "http://127.0.0.1:18992"},
		Search:  SearchConfig{MaxResults: 10},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	if err := m.indexer.Refresh(); err != nil {
		t.Fatal(err)
	}

	// 1) "小车，小车，播放《神奇校车》。" -> strips short call prefix, extracts keyword "神奇校车".
	raw1 := "小车，小车，播放《神奇校车》。"
	stripped1, ok1 := stripLeadingShortCallPrefix(raw1)
	if !ok1 || stripped1 != "播放《神奇校车》。" {
		t.Fatalf("stripLeadingShortCallPrefix(%q) = (%q, %v), want (\"播放《神奇校车》。\", true)", raw1, stripped1, ok1)
	}
	if kw := m.extractPlayKeyword(stripped1); kw != "神奇校车" {
		t.Fatalf("extractPlayKeyword(%q) = %q, want \"神奇校车\"", stripped1, kw)
	}
	if job := m.classifyInstruction(raw1, NormalizedForMatch(raw1)); job == nil {
		t.Fatalf("expected classifyInstruction to match %q", raw1)
	}

	// 2) "小智，播放神奇校车第二集" -> matches and parses series="神奇校车", episode=2.
	raw2 := "小智，播放神奇校车第二集"
	stripped2, ok2 := stripLeadingShortCallPrefix(raw2)
	if !ok2 || stripped2 != "播放神奇校车第二集" {
		t.Fatalf("stripLeadingShortCallPrefix(%q) = (%q, %v)", raw2, stripped2, ok2)
	}
	kw2 := m.extractPlayKeyword(stripped2)
	intent := ParsePlayIntent(kw2)
	if intent.SeriesName != "神奇校车" || intent.Episode != 2 {
		t.Fatalf("ParsePlayIntent(%q) = %+v, want series=\"神奇校车\" episode=2", kw2, intent)
	}
	if job := m.classifyInstruction(raw2, NormalizedForMatch(raw2)); job == nil {
		t.Fatalf("expected classifyInstruction to match %q", raw2)
	}

	// 3) Negative guardrails: narrative/chat sentences must NOT trigger music playback.
	for _, chatter := range []string{
		"我刚才在车上播放了音乐",
		"小朋友喜欢听神奇校车的故事",
		"刚才小爱说播放音乐很方便",
		"刚才小爱说，播放音乐很方便",
		"今天天气真不错，播放音乐吧",
	} {
		if got, matched := stripLeadingShortCallPrefix(chatter); matched {
			t.Fatalf("expected chatter %q rejected, got (%q, true)", chatter, got)
		}
		if job := m.classifyInstruction(chatter, NormalizedForMatch(chatter)); job != nil {
			t.Fatalf("expected chatter %q NOT to trigger music command", chatter)
		}
	}
}

type pollResetDevice struct {
	scripts []string
}

func (d *pollResetDevice) RunShell(script string, _ uint64) (string, string, int, error) {
	d.scripts = append(d.scripts, script)
	return "", "", 0, nil
}
func (d *pollResetDevice) StopTTS() error     { return nil }
func (d *pollResetDevice) AbortXiaoAI() error { return nil }

func TestTakeoverResetsMediaPlayerWhenQueueEmptyAndNormalEndDoesNot(t *testing.T) {
	dev := &pollResetDevice{}
	p := NewPlayer(nil, nil, WithWatchdog(false), WithDevice(dev))
	p.playURL = func(string) error { return nil }
	countResets := func() int {
		n := 0
		for _, s := range dev.scripts {
			if strings.Contains(s, "player_reset") {
				n++
			}
		}
		return n
	}

	// 1) Takeover via duration mismatch with empty queue -> MUST call ResetMediaPlayer().
	p.currentSong = &SongItem{Path: "/m/ep1.mp3", DurationMs: 600000}
	p.state = StatePlaying
	p.lastPlayURLAt = time.Now().Add(-20 * time.Second)
	p.deviceDurMs = 600000
	p.queryStatus = func() (deviceStatus, error) {
		return deviceStatus{Status: 1, PositionMs: 10000, DurationMs: 60000}, nil
	}
	p.pollDeviceOnce()
	if got := countResets(); got != 1 {
		t.Fatalf("expected 1 player_reset on empty-queue takeover, got %d (scripts=%v)", got, dev.scripts)
	}
	if p.state != StateIdle || p.currentSong != nil {
		t.Fatalf("expected idle/nil after takeover brake, got state=%d song=%v", p.state, p.currentSong)
	}

	// 2) Normal near-end ("即将播完") with empty queue -> must NOT call ResetMediaPlayer().
	p.currentSong = &SongItem{Path: "/m/ep2.mp3", DurationMs: 100000}
	p.state = StatePlaying
	p.lastPlayURLAt = time.Now().Add(-99 * time.Second)
	p.deviceDurMs = 100000
	p.queryStatus = func() (deviceStatus, error) {
		return deviceStatus{Status: 1, PositionMs: 99000, DurationMs: 100000}, nil
	}
	p.pollDeviceOnce()
	if got := countResets(); got != 1 {
		t.Fatalf("expected normal near-end NOT to call player_reset, got %d", got)
	}
	if p.state != StateIdle || p.currentSong != nil {
		t.Fatalf("expected idle/nil after near-end, got state=%d song=%v", p.state, p.currentSong)
	}

	// 3) Normal idle twice ("设备空闲") with empty queue -> must NOT call ResetMediaPlayer().
	p.currentSong = &SongItem{Path: "/m/ep3.mp3", DurationMs: 100000}
	p.state = StatePlaying
	p.lastPlayURLAt = time.Now().Add(-95 * time.Second)
	p.deviceDurMs = 100000
	p.pollIdle = 1
	p.queryStatus = func() (deviceStatus, error) {
		return deviceStatus{Status: 0, PositionMs: 95000, DurationMs: 100000}, nil
	}
	p.pollDeviceOnce()
	if got := countResets(); got != 1 {
		t.Fatalf("expected normal idle NOT to call player_reset, got %d", got)
	}
}

func TestConsecutiveResolveFailuresCappedAtFive(t *testing.T) {
	resolveCalls := 0
	playCalled := false
	p := NewPlayer(nil, nil, WithWatchdog(false))
	p.playURL = func(string) error {
		playCalled = true
		return nil
	}
	items := make([]SongItem, 7)
	for i := range items {
		items[i] = SongItem{
			Path: fmt.Sprintf("lx:bad-%d", i),
			Resolve: func() (string, error) {
				resolveCalls++
				return "", errors.New("expired")
			},
		}
	}
	if ok := p.SetQueue(items); ok {
		t.Fatal("expected SetQueue to return false when consecutive resolves fail")
	}
	if resolveCalls != maxConsecutiveResolveSkips {
		t.Fatalf("expected resolveCalls=%d (capped), got %d", maxConsecutiveResolveSkips, resolveCalls)
	}
	if playCalled {
		t.Fatal("expected PlayURL never called when all resolves fail")
	}
	if p.HasSession() {
		t.Fatal("expected no active session after capped resolve failures")
	}
}

type stubArtistEmptyLX struct {
	artistCalls int
	resolveCall int
	track       *LXTrack
}

func (s *stubArtistEmptyLX) Resolve(_ context.Context, _ string) (*LXTrack, error) {
	s.resolveCall++
	return s.track, nil
}

func (s *stubArtistEmptyLX) Download(_ context.Context, _ *LXTrack, _ string) error {
	return nil
}

func (s *stubArtistEmptyLX) SearchArtistSongs(_ context.Context, _ string, _ int) ([]LXCandidate, error) {
	s.artistCalls++
	return nil, nil
}

func (s *stubArtistEmptyLX) ResolveCandidate(_ context.Context, _ LXCandidate) (*LXTrack, error) {
	return nil, nil
}

func TestFuzzyArtistFilterMatchesPhoenixLegendNotFayeWong(t *testing.T) {
	songs := []lxSongInfo{
		{"name": "传奇", "singer": "王菲", "source": "wy"},
		{"name": "不赴", "singer": "凤凰传奇", "source": "wy"},
		{"name": "荷塘月色", "singer": "凤凰传奇", "source": "wy"},
		{"name": "荷塘月色 (伴奏)", "singer": "凤凰传奇", "source": "wy"},
		{"name": "富士山下", "singer": "陈奕迅", "source": "wy"},
	}
	got := filterLXSongsBySinger("布防传奇", songs, 10)
	if len(got) != 2 {
		t.Fatalf("expected 2 凤凰传奇 songs, got %d: %+v", len(got), got)
	}
	for _, s := range got {
		if stringField(s, "singer") != "凤凰传奇" {
			t.Fatalf("expected singer=凤凰传奇, got %+v", s)
		}
	}
	if !fuzzyArtistMatch("周杰沦", "周杰伦") {
		t.Fatal("expected exact homophone 周杰沦 -> 周杰伦")
	}
	if fuzzyArtistMatch("布防传奇", "王菲") || fuzzyArtistMatch("布拉传说", "凤凰传奇") {
		t.Fatal("expected unrelated artists NOT to fuzzy-match")
	}
	if gotArtist := canonicalMatchedArtist("布防传奇", "凤凰传奇"); gotArtist != "凤凰传奇" {
		t.Fatalf("canonicalMatchedArtist = %q, want 凤凰传奇", gotArtist)
	}

	cfg := &MusicConfig{Search: SearchConfig{MaxResults: 10}}
	cfg.ApplyDefaults()
	idx := NewIndexer(cfg)
	idx.songs = []IndexedSong{
		{Path: "/music/凤凰传奇 - 不赴.wav", TitleLower: "不赴", ArtistLower: "凤凰传奇"},
		{Path: "/music/王菲 - 传奇.wav", TitleLower: "传奇", ArtistLower: "王菲"},
	}
	for i := range idx.songs {
		populateSongSearchFields(&idx.songs[i])
	}
	hits := idx.SearchByArtist("布防传奇", 5)
	if len(hits) != 1 || !strings.Contains(hits[0].Path, "凤凰传奇") {
		t.Fatalf("SearchByArtist(布防传奇) = %+v, want 凤凰传奇", hits)
	}
}

func TestHandleArtistPlayFallbackSpeaksWaitCueOnce(t *testing.T) {
	cfg := &MusicConfig{
		Enabled: true,
		HTTP:    HTTPConfig{Port: 18994, BaseURL: "http://127.0.0.1:18994"},
		Search:  SearchConfig{MaxResults: 10},
		LX:      LXConfig{Enabled: true, Download: false},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	stub := &stubArtistEmptyLX{track: &LXTrack{Name: "测试曲", Singer: "某歌手", URL: "http://example.com/a.mp3"}}
	m.lx = stub
	var mu sync.Mutex
	waitCueCalls := 0
	playedURL := ""
	m.player = NewPlayer(m.fileSrv, m.indexer, WithWatchdog(false))
	m.player.waitCueFn = func(_, _ string) error {
		mu.Lock()
		waitCueCalls++
		mu.Unlock()
		return nil
	}
	m.player.playURL = func(u string) error {
		mu.Lock()
		playedURL = u
		mu.Unlock()
		return nil
	}
	if !m.handleArtistPlay("完全不存在歌手名") {
		t.Fatal("expected handleArtistPlay fallback to succeed")
	}
	mu.Lock()
	defer mu.Unlock()
	if waitCueCalls != 1 {
		t.Fatalf("expected SpeakWaitCue called exactly 1 time, got %d", waitCueCalls)
	}
	if stub.artistCalls != 1 || stub.resolveCall != 1 {
		t.Fatalf("expected artistCalls=1 resolveCall=1, got %d/%d", stub.artistCalls, stub.resolveCall)
	}
	if playedURL != "http://example.com/a.mp3" {
		t.Fatalf("unexpected playedURL=%q", playedURL)
	}
}

func TestWhatPlayingQueryAndResumeOnRecentPause(t *testing.T) {
	positives := []string{
		"播放的是什么的歌",
		"播放的是什么歌",
		"这首歌叫什么名字？",
		"刚刚播的是什么歌？",
		"现在在放什么歌",
		"这首歌是谁唱的",
		"谁唱的",
	}
	for _, q := range positives {
		if !IsWhatPlayingQuery(q) {
			t.Fatalf("expected IsWhatPlayingQuery(%q) = true", q)
		}
	}
	negatives := []string{
		"播放凤凰传奇的歌",
		"播放什么歌",
		"播放什么歌好听",
		"来一首凤凰传奇",
	}
	for _, q := range negatives {
		if IsWhatPlayingQuery(q) {
			t.Fatalf("expected IsWhatPlayingQuery(%q) = false", q)
		}
	}

	cfg := &MusicConfig{
		Enabled: true,
		HTTP:    HTTPConfig{Port: 18995, BaseURL: "http://127.0.0.1:18995"},
		Search:  SearchConfig{MaxResults: 10},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	var spoken []string
	resumed := 0
	m.player = NewPlayer(m.fileSrv, m.indexer, WithWatchdog(false))
	m.player.speak = func(text string) error {
		spoken = append(spoken, text)
		return nil
	}
	m.player.playURL = func(string) error { return nil }
	m.player.runShell = func(script string) (string, error) {
		if strings.Contains(script, "resume") || strings.Contains(script, "unpause") {
			resumed++
		}
		return "", nil
	}
	m.player.mu.Lock()
	m.player.currentSong = &SongItem{Path: "/opt/server-go/music/我们的歌谣 - 凤凰传奇.mp3"}
	m.player.state = StatePaused
	m.player.pausedAt = time.Now().Add(-3 * time.Second)
	m.player.mu.Unlock()

	job := m.classifyInstruction("播放的是什么的歌", NormalizedForMatch("播放的是什么的歌"))
	if job == nil {
		t.Fatal("expected classifyInstruction to handle '播放的是什么的歌'")
	}
	job()
	if len(spoken) != 1 || !strings.Contains(spoken[0], "凤凰传奇") || !strings.Contains(spoken[0], "我们的歌谣") {
		t.Fatalf("unexpected spoken=%v", spoken)
	}
	_, detail := m.DescribePlayback()
	if !strings.Contains(detail, "凤凰传奇") || !strings.Contains(detail, "我们的歌谣") {
		t.Fatalf("unexpected detail=%q", detail)
	}
	if resumed == 0 && m.player.IsPaused() {
		t.Fatal("expected recent pause (<20s) to auto-resume after speaking track title")
	}
}

func TestEarlyIdleSetsRestoredPausedAndResumeReplaysOnStatusZero(t *testing.T) {
	// Part A: pollDeviceOnce early-idle (status=0 twice at 8s/212s) sets restoredPaused=true,
	// so Resume() re-pushes PlayURL instead of silently running mphelper play.
	playURLCalls := 0
	mpPlayCalls := 0
	p := NewPlayer(nil, nil, WithWatchdog(false))
	p.playURL = func(string) error {
		playURLCalls++
		return nil
	}
	p.runShell = func(script string) (string, error) {
		if strings.Contains(script, "mphelper play") {
			mpPlayCalls++
		}
		return "", nil
	}
	p.queryStatus = func() (deviceStatus, error) {
		return deviceStatus{Status: 0, PositionMs: 8000, DurationMs: 212000}, nil
	}
	p.mu.Lock()
	p.currentSong = &SongItem{Path: "/m/moon.mp3", URL: "http://127.0.0.1:18080/m/moon.mp3", DurationMs: 212000}
	p.state = StatePlaying
	p.lastPlayURLAt = time.Now().Add(-10 * time.Second)
	p.mu.Unlock()

	p.pollDeviceOnce()
	p.pollDeviceOnce()
	p.mu.Lock()
	st, restored := p.state, p.restoredPaused
	p.mu.Unlock()
	if st != StatePaused || !restored {
		t.Fatalf("expected StatePaused + restoredPaused=true after early idle, got state=%v restored=%v", st, restored)
	}
	if !p.Resume() {
		t.Fatal("expected Resume() to succeed via PlayURL replay")
	}
	if playURLCalls != 1 || mpPlayCalls != 0 {
		t.Fatalf("expected playURL=1 mphelper_play=0, got playURL=%d mpPlay=%d", playURLCalls, mpPlayCalls)
	}

	// Part B: even when restoredPaused=false, Resume() queries live status and replays URL when Status==0.
	p.mu.Lock()
	p.state = StatePaused
	p.restoredPaused = false
	p.currentOffset = 15 * time.Second
	p.mu.Unlock()
	if !p.Resume() {
		t.Fatal("expected Resume() to replay URL when live status==0")
	}
	if playURLCalls != 2 || mpPlayCalls != 0 {
		t.Fatalf("expected playURL=2 mphelper_play=0 on live status==0, got playURL=%d mpPlay=%d", playURLCalls, mpPlayCalls)
	}
}
