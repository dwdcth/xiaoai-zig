package music

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxSwitchCandidates        = 20
	lxSwitchMaxResolveAttempts = 5
)

type triedTrackMeta struct {
	nameNorm   string
	singerNorm string
	durationMs int64
}

type songSearchState struct {
	kind          string // "", "song", "artist", "story"
	keyword       string
	candidates    []LXCandidate
	nextIdx       int
	onlineFetched bool
	tried         []triedTrackMeta
	triedPaths    map[string]struct{}
}

func makeTriedMeta(name, singer string, durMs int64) triedTrackMeta {
	return triedTrackMeta{
		nameNorm:   lxNormalize(name),
		singerNorm: lxNormalize(singer),
		durationMs: durMs,
	}
}

func isDuplicateTriedMeta(a, b triedTrackMeta) bool {
	if a.nameNorm == "" || a.nameNorm != b.nameNorm || a.singerNorm != b.singerNorm {
		return false
	}
	if a.durationMs <= 0 || b.durationMs <= 0 {
		return true
	}
	diff := a.durationMs - b.durationMs
	if diff < 0 {
		diff = -diff
	}
	return diff <= 5000
}

func containsTriedMeta(list []triedTrackMeta, cand triedTrackMeta) bool {
	for _, t := range list {
		if isDuplicateTriedMeta(t, cand) {
			return true
		}
	}
	return false
}

func (m *Module) setNonSongSearchKind(kind string) {
	m.searchMu.Lock()
	m.searchState = songSearchState{kind: kind}
	m.searchMu.Unlock()
}

func (m *Module) setLocalSongSearchState(keyword string, item SongItem) {
	title, singer, _, _ := m.extractCleanTrackMeta(item)
	if title == "" {
		title = item.DisplayName()
	}
	st := songSearchState{
		kind:          "song",
		keyword:       strings.TrimSpace(keyword),
		onlineFetched: false,
		tried:         []triedTrackMeta{makeTriedMeta(title, singer, item.DurationMs)},
		triedPaths:    map[string]struct{}{},
	}
	if item.Path != "" {
		st.triedPaths[item.Path] = struct{}{}
	}
	m.searchMu.Lock()
	m.searchState = st
	m.searchMu.Unlock()
}

func (m *Module) setOnlineSongSearchState(keyword string, cands []LXCandidate, chosenIdx int, track *LXTrack, itemPath string) {
	st := songSearchState{
		kind:          "song",
		keyword:       strings.TrimSpace(keyword),
		candidates:    append([]LXCandidate(nil), cands...),
		nextIdx:       chosenIdx + 1,
		onlineFetched: true,
		triedPaths:    map[string]struct{}{},
	}
	if chosenIdx >= 0 && chosenIdx < len(cands) {
		c := cands[chosenIdx]
		st.tried = append(st.tried, makeTriedMeta(c.Name, c.Singer, c.DurationMs))
	}
	if track != nil {
		tm := makeTriedMeta(track.Name, track.Singer, track.DurationMs)
		if !containsTriedMeta(st.tried, tm) {
			st.tried = append(st.tried, tm)
		}
	}
	if itemPath != "" {
		st.triedPaths[itemPath] = struct{}{}
	}
	m.searchMu.Lock()
	m.searchState = st
	m.searchMu.Unlock()
}

func (m *Module) recordTriedSongLocked(item SongItem) {
	title, singer, _, _ := m.extractCleanTrackMeta(item)
	if title == "" {
		title = item.DisplayName()
	}
	tm := makeTriedMeta(title, singer, item.DurationMs)
	if !containsTriedMeta(m.searchState.tried, tm) {
		m.searchState.tried = append(m.searchState.tried, tm)
	}
	if item.Path != "" {
		if m.searchState.triedPaths == nil {
			m.searchState.triedPaths = map[string]struct{}{}
		}
		m.searchState.triedPaths[item.Path] = struct{}{}
	}
}

// resolveSongWithCandidates uses SearchCandidates when available so callers can cache
// alternate versions for "换一首", falling back seamlessly to Resolve on plain lxResolver stubs.
func (m *Module) resolveSongWithCandidates(ctx context.Context, keyword string) (*LXTrack, []LXCandidate, int, error) {
	if m.lx == nil {
		return nil, nil, -1, wrapLXError(LXErrConfig, fmt.Errorf("lx client is not configured"))
	}
	if searcher, ok := m.lx.(lxCandidateSearcher); ok {
		cands, err := searcher.SearchCandidates(ctx, keyword, maxSwitchCandidates)
		if err != nil {
			return nil, nil, -1, err
		}
		var lastErr error
		for i, cand := range cands {
			if i >= lxResolveMaxAttempts {
				break
			}
			log.Printf("🌐 [music/lx] 候选#%d/%d: [%s] name=%q singer=%q", i+1, len(cands), cand.Source, cand.Name, cand.Singer)
			track, rerr := searcher.ResolveCandidate(ctx, cand)
			if rerr == nil && track != nil && track.URL != "" {
				return track, cands, i, nil
			}
			if rerr == nil {
				rerr = wrapLXError(LXErrEmptyURL, fmt.Errorf("empty url"))
			}
			log.Printf("⚠️ [music/lx] 候选#%d 取直链失败，尝试下一个: %v", i+1, rerr)
			lastErr = rerr
		}
		if lastErr == nil {
			lastErr = wrapLXError(LXErrNotFound, fmt.Errorf("no candidate for %q", keyword))
		}
		return nil, cands, -1, lastErr
	}
	track, err := m.lx.Resolve(ctx, keyword)
	return track, nil, -1, err
}

func (m *Module) predictedLXDownloadPath(track *LXTrack, fallbackName string) string {
	dir := strings.TrimSpace(m.config.LX.DownloadDir)
	if dir == "" && len(m.config.Dirs) > 0 {
		dir = m.config.Dirs[0]
	}
	if dir == "" || track == nil {
		return ""
	}
	name := track.Name
	if name == "" {
		name = fallbackName
	}
	ext := lxFileExtension(track)
	filename := sanitizeMusicFilename(fmt.Sprintf("%s - %s%s", name, track.Singer, ext))
	if track.Singer == "" {
		filename = sanitizeMusicFilename(name + ext)
	}
	return filepath.Join(dir, filename)
}

func (m *Module) buildSwitchSongItem(ctx context.Context, track *LXTrack, fallbackName string, triedPaths map[string]struct{}, cueDone, abortDone <-chan struct{}) SongItem {
	waitReady := func() {
		if cueDone != nil {
			<-cueDone
		}
		if abortDone != nil {
			<-abortDone
		}
	}
	name := firstNonEmptyMusicStr(track.Name, fallbackName)
	item := SongItem{
		Path:       fmt.Sprintf("lx:%s-%s-%s", track.Source, track.Singer, name),
		Title:      name,
		Singer:     track.Singer,
		URL:        track.URL,
		DurationMs: track.DurationMs,
	}
	if !m.config.LX.Download {
		waitReady()
		return item
	}
	// If another version with the exact same "name - singer.ext" filename was already played,
	// stream directly so we don't collide with or replay the previous cached file.
	if pred := m.predictedLXDownloadPath(track, name); pred != "" {
		if _, dup := triedPaths[pred]; dup {
			log.Printf("⚡ [music/switch] 同名文件已试播过，直链切播避免复用旧文件: %s", pred)
			waitReady()
			return item
		}
	}
	dlCh := m.startBackgroundDownload(ctx, track, name)
	waitReady()
	waitTimer := time.NewTimer(lxStreamFirstDownloadWait)
	defer waitTimer.Stop()
	select {
	case res := <-dlCh:
		if res.ok {
			if _, dup := triedPaths[res.item.Path]; !dup {
				dlItem := res.item
				dlItem.Title = name
				dlItem.Singer = track.Singer
				if song, found := m.indexer.SongByPath(dlItem.Path); found {
					dlItem.Size, dlItem.DurationMs = song.Size, song.DurationMs
				}
				if dlItem.DurationMs == 0 {
					dlItem.DurationMs = track.DurationMs
				}
				return dlItem
			}
		}
	case <-waitTimer.C:
		log.Printf("⚡ [music/switch] 下载超过 %v，直链抢先开播: %s", lxStreamFirstDownloadWait, name)
	}
	return item
}

// EinoSwitchAlternative switches to the next distinct search result for the current song query
// ("换一首" / "换一个" / "换个版本" / "不是这首"). Local Fold6 hits switch immediately without a cue;
// network lookups start the cached wait cue immediately and finish it before pushing the stream URL.
func (m *Module) EinoSwitchAlternative() (silentOK bool, msg string) {
	p := m.getPlayer()
	if p == nil {
		return false, "播放器暂不可用"
	}
	cur, hasCur := p.CurrentSong()
	snap, hasSnap := p.Snapshot()

	m.searchMu.Lock()
	st := m.searchState
	if st.kind == "artist" || st.kind == "story" {
		m.searchMu.Unlock()
		if isNextItemRemote(p) {
			cueDone := m.startWaitCueAsync()
			m.maybeAbortXiaoAI()
			<-cueDone
		}
		if p.Next() {
			return true, ""
		}
		return false, "没有下一首了"
	}
	if !hasCur && st.keyword == "" {
		m.searchMu.Unlock()
		return false, "当前没有在播放歌曲"
	}
	if st.kind == "song" && !st.onlineFetched && hasSnap && len(snap.Remaining) > 0 {
		m.searchMu.Unlock()
		if isNextItemRemote(p) {
			cueDone := m.startWaitCueAsync()
			m.maybeAbortXiaoAI()
			<-cueDone
		}
		if p.Next() {
			if nextSong, ok := p.CurrentSong(); ok {
				m.searchMu.Lock()
				m.recordTriedSongLocked(nextSong)
				m.searchMu.Unlock()
			}
			return true, ""
		}
	} else {
		if st.kind != "song" || st.keyword == "" {
			title, singer, _, _ := m.extractCleanTrackMeta(cur)
			if title == "" {
				title = cur.DisplayName()
			}
			st = songSearchState{
				kind:       "song",
				keyword:    strings.TrimSpace(title),
				triedPaths: map[string]struct{}{},
			}
			if hasCur {
				st.tried = append(st.tried, makeTriedMeta(title, singer, cur.DurationMs))
				if cur.Path != "" {
					st.triedPaths[cur.Path] = struct{}{}
				}
			}
			m.searchState = st
		} else if hasCur {
			m.recordTriedSongLocked(cur)
			st = m.searchState
		}
		m.searchMu.Unlock()
	}

	keyword := st.keyword
	if keyword == "" {
		return false, "当前没有可切换的搜索结果"
	}
	searcher, ok := m.lx.(lxCandidateSearcher)
	if m.lx == nil || !ok {
		return false, fmt.Sprintf("没有找到其他版本的%s了", keyword)
	}
	ctx := m.context()

	// Network path: start cached wait cue + abortXiaoAI concurrently with search/resolve,
	// and always wait until the cue finishes before pushing PlayURL or speaking an error.
	cueDone := m.startWaitCueAsync()
	abortDone := m.abortXiaoAIAsync()
	waitReady := func() {
		<-cueDone
		<-abortDone
	}

	if !st.onlineFetched {
		cands, err := searcher.SearchCandidates(ctx, keyword, maxSwitchCandidates)
		if err != nil {
			waitReady()
			log.Printf("⚠️ [music/switch] 在线候选搜索失败: keyword=%q err=%v", keyword, err)
			return false, LXUserErrorHint(keyword, err)
		}
		m.searchMu.Lock()
		m.searchState.candidates = append([]LXCandidate(nil), cands...)
		m.searchState.nextIdx = 0
		m.searchState.onlineFetched = true
		st = m.searchState
		m.searchMu.Unlock()
	}

	attempts := 0
	for {
		m.searchMu.Lock()
		var cand LXCandidate
		foundIdx := -1
		for i := m.searchState.nextIdx; i < len(m.searchState.candidates); i++ {
			c := m.searchState.candidates[i]
			tm := makeTriedMeta(c.Name, c.Singer, c.DurationMs)
			if containsTriedMeta(m.searchState.tried, tm) {
				m.searchState.nextIdx = i + 1
				continue
			}
			m.searchState.tried = append(m.searchState.tried, tm)
			m.searchState.nextIdx = i + 1
			cand = c
			foundIdx = i
			break
		}
		total := len(m.searchState.candidates)
		triedPathsCopy := make(map[string]struct{}, len(m.searchState.triedPaths))
		for k := range m.searchState.triedPaths {
			triedPathsCopy[k] = struct{}{}
		}
		m.searchMu.Unlock()

		if foundIdx < 0 {
			waitReady()
			return false, fmt.Sprintf("没有找到其他版本的%s了", keyword)
		}
		if attempts >= lxSwitchMaxResolveAttempts {
			// Put back foundIdx so the user can retry from this candidate on next command.
			m.searchMu.Lock()
			if m.searchState.nextIdx == foundIdx+1 {
				m.searchState.nextIdx = foundIdx
			}
			if n := len(m.searchState.tried); n > 0 {
				m.searchState.tried = m.searchState.tried[:n-1]
			}
			m.searchMu.Unlock()
			waitReady()
			return false, "后面几首暂时无法播放，请再说一次换一首"
		}
		attempts++
		log.Printf("🔀 [music/switch] 尝试候选#%d/%d: [%s] name=%q singer=%q (kw=%q)",
			foundIdx+1, total, cand.Source, cand.Name, cand.Singer, keyword)
		track, err := searcher.ResolveCandidate(ctx, cand)
		if err != nil || track == nil || track.URL == "" {
			log.Printf("⚠️ [music/switch] 候选#%d 取直链失败，继续下一个: %v", foundIdx+1, err)
			continue
		}
		item := m.buildSwitchSongItem(ctx, track, cand.Name, triedPathsCopy, cueDone, abortDone)
		m.searchMu.Lock()
		m.recordTriedSongLocked(item)
		m.searchMu.Unlock()
		p.SetExhaustedHandler(nil)
		if p.SetQueue([]SongItem{item}) {
			log.Printf("✅ [music/switch] 已切换至 #%d/%d: [%s] %s - %s",
				foundIdx+1, total, track.Source, track.Name, track.Singer)
			return true, ""
		}
		return false, fmt.Sprintf("切换%s失败，请稍后重试", cand.Name)
	}
}

func (m *Module) handleSwitchAlternative() bool {
	silentOK, msg := m.EinoSwitchAlternative()
	if !silentOK && msg != "" {
		if p := m.getPlayer(); p != nil {
			_ = p.Speak(msg)
		}
	}
	return true
}

// PostSwitchAlternative enqueues an asynchronous variant switch on the module's serialized worker.
func (m *Module) PostSwitchAlternative() {
	m.postJob(func() {
		defer m.notifyCommandDone()
		m.handleSwitchAlternative()
	})
}
