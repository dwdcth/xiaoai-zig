package music

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// resumeRewind 断点续播时往回倒一点，接上之前听到的内容。
const resumeRewind = 3 * time.Second

// resumeMinPosition 播放位置小于这个值时直接从头播，不值得 seek。
const resumeMinPosition = 10 * time.Second

// recordMusicProgress 把当前播放现场写入音乐断点。分集内容交给故事历史，这里跳过。
func (m *Module) recordMusicProgress() {
	m.recordMusicProgressFor(m.getPlayer())
}

func (m *Module) recordMusicProgressFor(p *Player) {
	if m.musicHistory == nil || p == nil {
		return
	}
	snap, ok := p.Snapshot()
	if !ok || snap.Current.Episode > 0 {
		return
	}
	m.musicHistory.Record(snap)
}

// handlePause 真正的暂停：保留队列和位置。
func (m *Module) handlePause() bool {
	if !m.player.Pause() {
		if m.player.IsPaused() {
			m.player.Speak("已经暂停了")
		} else {
			m.player.Speak("当前没有在播放")
		}
		return true
	}
	m.recordMusicProgress()
	// 暂停后再播报：tts_play.sh 只会在原来是 Playing 时才恢复播放（见 docs/shells/README.md），
	// 所以不会把刚暂停的歌又放出来。
	m.player.Speak("好的，已暂停")
	return true
}

// handleResume "继续播放"：
//  1. 正在暂停 → 原地恢复（mphelper play）；
//  2. 否则取音乐断点和故事历史里更新的那个接着播；
//  3. 都没有 → 提示。
func (m *Module) handleResume() bool {
	if m.player.Resume() {
		return true
	}
	var music MusicHistoryEntry
	if m.musicHistory != nil {
		music = m.musicHistory.Get()
	}
	var story PlayHistoryEntry
	if m.history != nil {
		story = m.history.Get()
	}
	if story.SeriesName != "" && (music.Path == "" || story.UpdatedAt.After(music.UpdatedAt)) {
		log.Printf("▶️ [music] 继续播放: 故事历史更新，按故事续播")
		return m.handleContinueStory()
	}
	if music.Path == "" {
		m.player.Speak("还没有播放记录，不知道该接着播放什么")
		return true
	}
	return m.resumeFromMusicHistory(music)
}

func (m *Module) resumeFromMusicHistory(e MusicHistoryEntry) bool {
	offset := time.Duration(e.PositionMs) * time.Millisecond
	if offset < resumeMinPosition {
		offset = 0
	} else {
		offset -= resumeRewind
	}

	items := make([]SongItem, 0, len(e.Remaining)+1)
	var first SongItem
	haveFirst := false
	if e.Online {
		if m.lx != nil {
			title, singer := e.Title, e.Singer
			first = m.lazyOnlineItem(title, singer)
			first.StartOffsetMs = offset.Milliseconds()
			haveFirst = true
		}
	} else if item, ok := m.localItem(e.Path); ok {
		item.StartOffsetMs = offset.Milliseconds()
		first = item
		haveFirst = true
	}
	if haveFirst {
		items = append(items, first)
	}
	for _, p := range e.Remaining {
		if item, ok := m.localItem(p); ok {
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		m.player.Speak("上次播放的歌曲找不到了，可能文件被移动或删除了")
		return true
	}
	name := items[0].DisplayName()
	log.Printf("▶️ [music] 按音乐断点续播: %s @%v (队列 %d 首)", items[0].Path, offset.Round(time.Second), len(items))
	if haveFirst && offset > 0 {
		_ = m.player.Speak(fmt.Sprintf("好的，接着播放%s", name))
	} else {
		_ = m.player.Speak(fmt.Sprintf("好的，继续播放%s", name))
	}
	m.maybeAbortXiaoAI()
	m.player.SetExhaustedHandler(nil)
	m.player.SetQueue(items)
	return true
}

// localItem 把本地路径变成可播放的队列项（文件不存在时 ok=false）。
func (m *Module) localItem(path string) (SongItem, bool) {
	if path == "" || m.fileSrv == nil {
		return SongItem{}, false
	}
	if info, err := os.Stat(path); err != nil || info.IsDir() || info.Size() == 0 {
		return SongItem{}, false
	}
	song, ok := m.indexer.SongByPath(path)
	if !ok {
		song = IndexedSong{Path: path}
	}
	items := m.player.BuildQueueFromSongs([]IndexedSong{song}, "")
	if len(items) == 0 {
		return SongItem{}, false
	}
	return items[0], true
}

// lazyOnlineItem 在线歌曲队列项：播到时才按"歌手 歌名"重新搜索取直链（直链会过期）。
func (m *Module) lazyOnlineItem(title, singer string) SongItem {
	keyword := strings.TrimSpace(singer + " " + title)
	return SongItem{
		Path:   fmt.Sprintf("lx:%s-%s", singer, title),
		Title:  title,
		Singer: singer,
		Resolve: func() (string, error) {
			track, err := m.lx.Resolve(m.context(), keyword)
			if err != nil {
				return "", err
			}
			if track == nil {
				return "", fmt.Errorf("no track")
			}
			return track.URL, nil
		},
	}
}

func (m *Module) context() context.Context {
	m.lifeMu.RLock()
	ctx := m.ctx
	m.lifeMu.RUnlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

// handleFavorite 加入/取消收藏当前歌曲。
func (m *Module) handleFavorite(add bool) bool {
	cur, ok := m.player.CurrentSong()
	if !ok {
		m.player.Speak("当前没有在播放歌曲")
		return true
	}
	if m.favorites == nil {
		m.player.Speak("收藏功能不可用")
		return true
	}
	entry := favoriteFromSong(cur)
	name := entry.Title
	var changed bool
	var err error
	if add {
		changed, err = m.favorites.Add(entry)
	} else {
		changed, err = m.favorites.Remove(entry)
	}
	if err != nil {
		log.Printf("⚠️ [music/favorites] 保存失败: %v", err)
	}
	log.Printf("❤️ [music/favorites] add=%v changed=%v entry=%+v", add, changed, entry)
	switch {
	case add && changed:
		m.player.Speak(fmt.Sprintf("已收藏%s", name))
	case add:
		m.player.Speak(fmt.Sprintf("%s已经在收藏里了", name))
	case changed:
		m.player.Speak(fmt.Sprintf("已取消收藏%s", name))
	default:
		m.player.Speak(fmt.Sprintf("%s不在收藏里", name))
	}
	return true
}

// handlePlayFavorites 播放收藏列表：本地文件直接入队，在线歌曲延迟取直链。
func (m *Module) handlePlayFavorites() bool {
	if m.favorites == nil {
		m.player.Speak("收藏功能不可用")
		return true
	}
	list := m.favorites.List()
	items := make([]SongItem, 0, len(list))
	for _, e := range list {
		if e.Online || e.Path == "" {
			if m.lx != nil {
				items = append(items, m.lazyOnlineItem(e.Title, e.Singer))
			}
			continue
		}
		if item, ok := m.localItem(e.Path); ok {
			item.Title = e.Title
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		if len(list) == 0 {
			m.player.Speak("收藏还是空的，听到喜欢的歌可以说加入收藏")
		} else {
			m.player.Speak("收藏的歌曲暂时都播放不了")
		}
		return true
	}
	_ = m.player.Speak(fmt.Sprintf("好的，播放收藏的%d首歌", len(items)))
	m.maybeAbortXiaoAI()
	m.player.SetExhaustedHandler(nil)
	m.player.SetQueue(items)
	return true
}

func firstNonEmptyMusicStr(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// extractCleanTrackMeta 从 SongItem（结合本地索引及 "<歌名> - <歌手>" 文件名）提取干净的元数据，
// 避免把 "我们的歌谣 - 凤凰传奇" 当作歌名和歌手重复朗读。
func (m *Module) extractCleanTrackMeta(item SongItem) (title, singer, series string, episode int) {
	title = strings.TrimSpace(item.Title)
	singer = strings.TrimSpace(item.Singer)
	series = strings.TrimSpace(item.SeriesName)
	episode = item.Episode

	var idxSong IndexedSong
	var found bool
	if m.indexer != nil && item.Path != "" {
		idxSong, found = m.indexer.SongByPath(item.Path)
	}
	if found {
		if episode == 0 && idxSong.Episode > 0 {
			episode = idxSong.Episode
		}
	}
	if series == "" && episode > 0 {
		series = strings.TrimSpace(inferSeriesFromTitle(item.DisplayName()))
	}

	if title == "" && singer == "" && strings.HasPrefix(item.Path, "lx:") {
		raw := strings.TrimPrefix(item.Path, "lx:")
		if parts := strings.SplitN(raw, "-", 2); len(parts) == 2 {
			singer = strings.TrimSpace(parts[0])
			title = strings.TrimSpace(parts[1])
		} else {
			title = strings.TrimSpace(raw)
		}
	}

	stem := title
	if stem == "" && item.Path != "" && !strings.HasPrefix(item.Path, "lx:") {
		base := filepath.Base(item.Path)
		stem = strings.TrimSpace(strings.TrimSuffix(base, filepath.Ext(base)))
	}
	if (title == "" || singer == "") && strings.Contains(stem, " - ") {
		parts := strings.SplitN(stem, " - ", 2)
		left := strings.TrimSpace(parts[0])
		right := strings.TrimSpace(parts[1])
		if found && idxSong.ArtistLower != "" && lxNormalize(left) == lxNormalize(idxSong.ArtistLower) {
			if singer == "" {
				singer = left
			}
			if title == "" || title == stem {
				title = right
			}
		} else {
			if title == "" || title == stem {
				title = left
			}
			if singer == "" {
				singer = right
			}
		}
	}

	if found {
		if title == "" && idxSong.TitleLower != "" {
			title = strings.TrimSpace(idxSong.TitleLower)
		}
		if singer == "" && idxSong.ArtistLower != "" {
			singer = strings.TrimSpace(idxSong.ArtistLower)
		}
	}
	if title == "" {
		title = strings.TrimSpace(stem)
	}
	if singer != "" && strings.HasSuffix(strings.ToLower(title), " - "+strings.ToLower(singer)) {
		title = strings.TrimSpace(title[:len(title)-len(" - "+singer)])
	}
	return title, singer, series, episode
}

// DescribePlayback 同步返回当前或最近播放曲目的口语化播报文本及 LLM 工具结构化摘要。
func (m *Module) DescribePlayback() (spoken string, detail string) {
	if p := m.getPlayer(); p != nil {
		if snap, ok := p.Snapshot(); ok {
			title, singer, series, episode := m.extractCleanTrackMeta(snap.Current)
			pausedAt, isPausedAt := p.PausedAt()
			justPaused := snap.Paused && isPausedAt && time.Since(pausedAt) < 20*time.Second
			prefix := "当前播放的是"
			if snap.Paused && !justPaused {
				prefix = "刚才播放的是"
			}
			if episode > 0 {
				name := firstNonEmptyMusicStr(series, title, snap.Current.DisplayName())
				spoken = fmt.Sprintf("%s《%s》第%d集", prefix, name, episode)
			} else if singer != "" && title != "" {
				spoken = fmt.Sprintf("%s%s的《%s》", prefix, singer, title)
			} else {
				name := firstNonEmptyMusicStr(title, snap.Current.DisplayName())
				spoken = fmt.Sprintf("%s《%s》", prefix, name)
			}
			stateStr := "playing"
			if snap.Paused {
				stateStr = "paused"
			}
			posSec := snap.PositionMs / 1000
			if episode > 0 {
				detail = fmt.Sprintf("status=%s title=%q singer=%q series=%q episode=%d pos_sec=%d remaining=%d",
					stateStr, title, singer, series, episode, posSec, len(snap.Remaining))
			} else {
				detail = fmt.Sprintf("status=%s title=%q singer=%q pos_sec=%d remaining=%d",
					stateStr, title, singer, posSec, len(snap.Remaining))
			}
			return spoken, detail
		}
	}

	var musicHist MusicHistoryEntry
	if m.musicHistory != nil {
		musicHist = m.musicHistory.Get()
	}
	var storyHist PlayHistoryEntry
	if m.history != nil {
		storyHist = m.history.Get()
	}
	if storyHist.SeriesName != "" && (musicHist.Path == "" || storyHist.UpdatedAt.After(musicHist.UpdatedAt)) {
		spoken = fmt.Sprintf("当前没有在播放，上次播放的是《%s》第%d集", storyHist.SeriesName, storyHist.Episode)
		detail = fmt.Sprintf("status=idle last_type=story series=%q episode=%d", storyHist.SeriesName, storyHist.Episode)
		return spoken, detail
	}
	if musicHist.Path != "" {
		title, singer, _, _ := m.extractCleanTrackMeta(SongItem{
			Path:   musicHist.Path,
			Title:  musicHist.Title,
			Singer: musicHist.Singer,
		})
		if singer != "" && title != "" {
			spoken = fmt.Sprintf("当前没有在播放，上次播放的是%s的《%s》", singer, title)
		} else {
			name := firstNonEmptyMusicStr(title, filepath.Base(musicHist.Path))
			spoken = fmt.Sprintf("当前没有在播放，上次播放的是《%s》", name)
		}
		detail = fmt.Sprintf("status=idle last_type=music title=%q singer=%q", title, singer)
		return spoken, detail
	}
	return "当前没有正在播放的歌曲或故事", "status=idle"
}

func (m *Module) handleWhatPlaying() {
	p := m.getPlayer()
	shouldResume := false
	if p != nil {
		if pausedAt, ok := p.PausedAt(); ok && time.Since(pausedAt) < 20*time.Second {
			shouldResume = true
		}
	}
	spoken, _ := m.DescribePlayback()
	if p != nil {
		_ = p.Speak(spoken)
		if shouldResume {
			_ = p.Resume()
		}
	}
}

// handleArtistPlay "播放XX的歌"：先本地按歌手筛选，没有再在线搜这个歌手的多首歌。
func (m *Module) handleArtistPlay(artist string) bool {
	log.Printf("🎤 [music] 按歌手播放: %q", artist)
	if len(m.config.Dirs) > 0 {
		storyDirs := m.storyDirsAbs()
		songs := m.indexer.SearchByArtist(artist, m.config.Search.MaxResults)
		filtered := songs[:0]
		for _, s := range songs {
			if !m.isStorySongByDir(s.Path, storyDirs) {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) > 0 {
			items := m.player.BuildQueueFromSongs(filtered, "")
			if len(items) > 0 {
				if m.announceOnPlay() {
					displayArtist := canonicalMatchedArtist(artist, items[0].Singer)
					_ = m.player.Speak(fmt.Sprintf("好的，找到%d首%s的歌", len(items), displayArtist))
				}
				m.setNonSongSearchKind("artist")
				m.maybeAbortXiaoAI()
				m.player.SetExhaustedHandler(nil)
				m.player.SetQueue(items)
				return true
			}
		}
	}

	waitedCue := false
	if searcher, ok := m.lx.(lxArtistSearcher); ok && m.lx != nil {
		waitedCue = true
		cueDone := m.startWaitCueAsync()
		abortDone := m.abortXiaoAIAsync()
		cands, err := searcher.SearchArtistSongs(m.context(), artist, m.config.Search.MaxResults)
		<-cueDone
		<-abortDone
		if err != nil {
			log.Printf("⚠️ [music/lx] 按歌手在线搜索失败: artist=%q err=%v", artist, err)
		}
		if len(cands) > 0 {
			items := make([]SongItem, 0, len(cands))
			for _, c := range cands {
				c := c
				items = append(items, SongItem{
					Path:       fmt.Sprintf("lx:%s-%s", c.Singer, c.Name),
					Title:      c.Name,
					Singer:     c.Singer,
					DurationMs: c.DurationMs,
					Resolve: func() (string, error) {
						track, err := searcher.ResolveCandidate(m.context(), c)
						if err != nil {
							return "", err
						}
						if track == nil {
							return "", fmt.Errorf("no track")
						}
						if m.config.LX.Download {
							if item, ok := m.downloadLXTrack(m.context(), track, c.Name); ok && item.URL != "" {
								return item.URL, nil
							}
						}
						return track.URL, nil
					},
				})
			}
			m.setNonSongSearchKind("artist")
			m.player.SetExhaustedHandler(nil)
			m.player.SetQueue(items)
			return true
		}
	}

	// 兜底：当普通关键词处理（本地模糊搜索 → 在线单曲），若已播过等待提示音则不再重播
	return m.playIntentInner(PlayIntent{SeriesName: artist}, false, waitedCue)
}

// classifyShortCommand 处理短控制口令（暂停/继续/下一首/上一首/收藏/取消收藏）。
// session_only_short_commands 开启时，只在音乐会话活跃时接管；否则返回 nil，
// 让这句话继续走后面的分支，最终交还给上层 AI/小爱。
func (m *Module) classifyShortCommand(normalized string) func() {
	type shortCmd struct {
		name     string
		keywords []string
		run      func()
	}
	c := m.config.Commands
	switch normalized {
	case "换一首", "换一个", "换个版本", "不是这首", "不是这个":
		gated := c.SessionOnlyShortCommands == nil || *c.SessionOnlyShortCommands
		if gated && (m.getPlayer() == nil || !m.getPlayer().HasSession()) {
			log.Printf("⏭️ [music] 命中 switch_variant 但当前没有音乐会话，交还给上层: %q", normalized)
			return nil
		}
		return func() {
			log.Printf("🎯 [music] 命中 switch_variant")
			m.handleSwitchAlternative()
		}
	}
	cmds := []shortCmd{
		{"pause_keywords", c.PauseKeywords, func() { m.handlePause() }},
		{"resume_short_keywords", c.ResumeShortKeywords, func() { m.handleResume() }},
		{"favorite_remove_keywords", c.FavoriteRemoveKeywords, func() { m.handleFavorite(false) }},
		{"favorite_add_keywords", c.FavoriteAddKeywords, func() { m.handleFavorite(true) }},
		{"next_keywords", c.NextKeywords, func() { m.handleNext() }},
		{"previous_keywords", c.PreviousKeywords, func() { m.handlePrevious() }},
	}
	for _, cmd := range cmds {
		if !m.matchExact(normalized, cmd.keywords) {
			continue
		}
		gated := c.SessionOnlyShortCommands == nil || *c.SessionOnlyShortCommands
		if gated && (m.getPlayer() == nil || !m.getPlayer().HasSession()) {
			log.Printf("⏭️ [music] 命中 %s 但当前没有音乐会话，交还给上层: %q", cmd.name, normalized)
			return nil
		}
		name, run := cmd.name, cmd.run
		return func() {
			log.Printf("🎯 [music] 命中 %s", name)
			run()
		}
	}
	return nil
}

// handleVolume adjusts or sets speaker volume via device RPC and reports the result via TTS.
func (m *Module) handleVolume(cmd VolumeCommand) bool {
	if cmd.Set {
		v, err := m.player.SetVolume(cmd.Value)
		if err != nil {
			log.Printf("⚠️ [music] 设置音量失败: %v", err)
			_ = m.player.Speak("音量调整失败")
			return true
		}
		if v == 0 {
			_ = m.player.Speak("已静音")
		} else {
			_ = m.player.Speak(fmt.Sprintf("音量已调到%d", v))
		}
		return true
	}
	v, err := m.player.AdjustVolume(cmd.Delta)
	if err != nil {
		log.Printf("⚠️ [music] 调整音量失败: %v", err)
		_ = m.player.Speak("音量调整失败")
		return true
	}
	switch {
	case v >= 0:
		_ = m.player.Speak(fmt.Sprintf("音量已调到%d", v))
	case cmd.Delta > 0:
		_ = m.player.Speak("好的，声音调大了一点")
	default:
		_ = m.player.Speak("好的，声音调小了一点")
	}
	return true
}

// handleFolderPlay enqueues every indexed track matching folder (or all local tracks) in random order.
func (m *Module) handleFolderPlay(folder string) bool {
	if m.indexer == nil || len(m.config.Dirs) == 0 {
		_ = m.player.Speak("本地音乐目录还没有配置")
		return true
	}
	songs := m.indexer.SearchByFolder(folder, 0)
	if len(songs) == 0 {
		if folder == "" {
			_ = m.player.Speak("本地文件夹里还没有歌曲")
		} else {
			_ = m.player.Speak(fmt.Sprintf("没有找到%s文件夹里的歌曲", folder))
		}
		return true
	}
	rand.Shuffle(len(songs), func(a, b int) {
		songs[a], songs[b] = songs[b], songs[a]
	})
	items := m.player.BuildQueueFromSongs(songs, "")
	if len(items) == 0 {
		_ = m.player.Speak("文件夹里的歌曲暂时无法播放")
		return true
	}
	label := "文件夹"
	if folder != "" {
		label = folder + "文件夹"
	}
	_ = m.player.Speak(fmt.Sprintf("好的，随机播放%s里的%d首歌曲", label, len(items)))
	m.maybeAbortXiaoAI()
	m.player.SetExhaustedHandler(nil)
	m.player.SetMode(PlaybackModeShuffle)
	m.player.SetQueue(items)
	return true
}

// hydratePlaybackState refreshes URLs for local files and lazy resolvers for online tracks after restart.
func (m *Module) hydratePlaybackState(rec PlaybackStateRecord) PlaybackStateRecord {
	hydrateItem := func(it SongItem) (SongItem, bool) {
		if it.Path == "" {
			return SongItem{}, false
		}
		if it.IsOnline() {
			if m.lx == nil {
				return SongItem{}, false
			}
			lazy := m.lazyOnlineItem(it.Title, it.Singer)
			lazy.DurationMs = it.DurationMs
			return lazy, true
		}
		if info, err := os.Stat(it.Path); err != nil || info.IsDir() || info.Size() == 0 {
			return SongItem{}, false
		}
		if m.fileSrv == nil {
			return it, true
		}
		m.fileSrv.AllowFile(it.Path)
		u := m.fileSrv.CreateFileURL(it.Path)
		if u == "" {
			return SongItem{}, false
		}
		it.URL = u
		return it, true
	}

	if rec.HasCurrent {
		if cur, ok := hydrateItem(rec.Current); ok {
			rec.Current = cur
		} else {
			rec.HasCurrent = false
			rec.PositionMs = 0
		}
	}
	hydrateSlice := func(in []SongItem) []SongItem {
		out := make([]SongItem, 0, len(in))
		for _, it := range in {
			if h, ok := hydrateItem(it); ok {
				out = append(out, h)
			}
		}
		return out
	}
	rec.Queue = hydrateSlice(rec.Queue)
	rec.Playlist = hydrateSlice(rec.Playlist)
	rec.History = hydrateSlice(rec.History)
	return rec
}
