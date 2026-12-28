package music

import (
	"fmt"
	"log"
	"strings"
	"time"
)

// EinoPlaySong searches local library first (no cue for instant Fold6 playback) then online LX
// (playing the cached wait cue concurrently and waiting for it to finish before pushing the stream URL).
func (m *Module) EinoPlaySong(query, artist string) (started bool, msg string) {
	return m.einoPlaySongOpts(query, artist, false)
}

func (m *Module) einoPlaySongOpts(query, artist string, skipWaitCue bool) (started bool, msg string) {
	query = strings.TrimSpace(query)
	artist = strings.TrimSpace(artist)
	if query == "" && artist == "" {
		return false, "请告诉我想听哪首歌"
	}
	if query == "" {
		return m.EinoPlayArtist(artist)
	}
	kw := query
	if artist != "" && !strings.Contains(strings.ToLower(query), strings.ToLower(artist)) {
		kw = artist + " " + query
	}
	if m.indexer != nil && len(m.config.Dirs) > 0 {
		songs := m.indexer.Search(kw, m.config.Search.MaxResults)
		if len(songs) > 0 {
			items := m.player.BuildQueueFromSongs(songs, "")
			if len(items) > 0 {
				m.setLocalSongSearchState(kw, items[0])
				m.maybeAbortXiaoAI()
				m.player.SetExhaustedHandler(nil)
				if m.player.SetQueue(items) {
					return true, ""
				}
			}
		}
	}
	if m.lx == nil {
		return false, fmt.Sprintf("没有找到歌曲%s", query)
	}
	ctx := m.context()
	var cueDone <-chan struct{}
	if !skipWaitCue {
		cueDone = m.startWaitCueAsync()
	}
	abortDone := m.abortXiaoAIAsync()
	waitReady := func() {
		if cueDone != nil {
			<-cueDone
		}
		<-abortDone
	}
	track, cands, chosenIdx, err := m.resolveSongWithCandidates(ctx, kw)
	if err != nil || track == nil || track.URL == "" {
		waitReady()
		if err != nil {
			log.Printf("⚠️ [music/eino] PlaySong(%q) failed: %v", kw, err)
			return false, LXUserErrorHint(query, err)
		}
		return false, fmt.Sprintf("没有找到歌曲%s", query)
	}
	name := firstNonEmptyMusicStr(track.Name, query)
	if m.config.LX.Download {
		dlCh := m.startBackgroundDownload(ctx, track, name)
		waitReady()
		timer := time.NewTimer(lxStreamFirstDownloadWait)
		defer timer.Stop()
		select {
		case res := <-dlCh:
			if res.ok {
				item := res.item
				item.Title = name
				item.Singer = track.Singer
				if song, found := m.indexer.SongByPath(item.Path); found {
					item.Size, item.DurationMs = song.Size, song.DurationMs
				}
				if item.DurationMs == 0 {
					item.DurationMs = track.DurationMs
				}
				if chosenIdx >= 0 {
					m.setOnlineSongSearchState(kw, cands, chosenIdx, track, item.Path)
				} else {
					m.setLocalSongSearchState(kw, item)
				}
				m.player.SetExhaustedHandler(nil)
				if m.player.SetQueue([]SongItem{item}) {
					return true, ""
				}
			}
		case <-timer.C:
			log.Printf("⚡ [music/eino] 下载超过 %v，直链抢先开播: %s", lxStreamFirstDownloadWait, name)
		}
	} else {
		waitReady()
	}
	item := SongItem{
		Path:       fmt.Sprintf("lx:%s-%s", track.Singer, name),
		Title:      name,
		Singer:     track.Singer,
		URL:        track.URL,
		DurationMs: track.DurationMs,
	}
	if chosenIdx >= 0 {
		m.setOnlineSongSearchState(kw, cands, chosenIdx, track, item.Path)
	} else {
		m.setLocalSongSearchState(kw, item)
	}
	m.player.SetExhaustedHandler(nil)
	if m.player.SetQueue([]SongItem{item}) {
		return true, ""
	}
	return false, fmt.Sprintf("播放%s失败，请稍后重试", name)
}

// EinoPlayArtist plays songs by artist (local first with fuzzy match, then online multi-track).
func (m *Module) EinoPlayArtist(artist string) (started bool, msg string) {
	artist = strings.TrimSpace(artist)
	if artist == "" {
		return false, "请告诉我想听哪位歌手的歌"
	}
	if m.indexer != nil && len(m.config.Dirs) > 0 {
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
				m.setNonSongSearchKind("artist")
				m.maybeAbortXiaoAI()
				m.player.SetExhaustedHandler(nil)
				if m.player.SetQueue(items) {
					return true, ""
				}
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
			log.Printf("⚠️ [music/eino] PlayArtist(%q) failed: %v", artist, err)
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
			if m.player.SetQueue(items) {
				return true, ""
			}
		}
	}
	return m.einoPlaySongOpts(artist, "", waitedCue)
}

// EinoPlayStory plays a story/audiobook series episode or resumes the last story.
func (m *Module) EinoPlayStory(series string, episode int, continueLast bool) (started bool, msg string) {
	if continueLast {
		if m.history == nil {
			return false, "还没有听过故事"
		}
		entry := m.history.Get()
		if entry.SeriesName == "" {
			return false, "还没有播放过的故事"
		}
		series = entry.SeriesName
		if episode <= 0 {
			episode = entry.Episode
		}
	}
	intent := PlayIntent{SeriesName: strings.TrimSpace(series), Episode: episode, IsStory: true}
	intent = m.applyDefaultStoryContext(intent)
	if intent.SeriesName == "" {
		return false, "请告诉我想听哪个故事"
	}
	if m.indexer != nil && len(m.config.Dirs) > 0 {
		songs := m.indexer.SearchEpisode(intent.SeriesName, intent.Episode, m.config.Search.MaxResults)
		exactMissing := intent.Episode > 0 && (len(songs) == 0 || songs[0].Episode != intent.Episode)
		if len(songs) > 0 && !exactMissing {
			items := m.player.BuildQueueFromSongs(songs, intent.SeriesName)
			if len(items) > 0 {
				m.setNonSongSearchKind("story")
				m.maybeAbortXiaoAI()
				m.setLastStorySeries(intent.SeriesName)
				m.player.SetExhaustedHandler(m.buildEpisodeContinuation(intent.SeriesName, songs))
				if m.player.SetQueue(items) {
					return true, ""
				}
			}
		}
	}
	if m.lx != nil && intent.Episode > 0 {
		epQuery := fmt.Sprintf("%s %d", intent.SeriesName, intent.Episode)
		if m.handleLXEpisodePlay(epQuery, intent.SeriesName, intent.Episode) {
			return true, ""
		}
		return false, fmt.Sprintf("没有找到%s第%d集", intent.SeriesName, intent.Episode)
	}
	return m.EinoPlaySong(intent.SeriesName, "")
}

// EinoControl executes pause/resume/stop/next/prev/volume/mode/favorite actions and returns
// silentOK=true when audio playback resumed/switched cleanly without needing TTS chatter.
func (m *Module) EinoControl(action string, volume *int) (silentOK bool, msg string) {
	act := strings.ToLower(strings.TrimSpace(action))
	p := m.getPlayer()
	if p == nil {
		return false, "播放器暂不可用"
	}
	switch act {
	case "pause":
		if p.Pause() {
			m.recordMusicProgress()
			return false, "已暂停"
		}
		if p.IsPaused() {
			return false, "已经暂停了"
		}
		return false, "当前没有在播放"
	case "resume":
		if p.Resume() {
			return true, ""
		}
		if m.musicHistory != nil {
			if mh := m.musicHistory.Get(); mh.Path != "" && m.resumeFromMusicHistory(mh) {
				return true, ""
			}
		}
		if m.history != nil {
			if sh := m.history.Get(); sh.SeriesName != "" {
				return m.EinoPlayStory(sh.SeriesName, sh.Episode, false)
			}
		}
		return false, "当前没有可继续播放的曲目"
	case "stop":
		m.recordMusicProgress()
		p.ClearQueue()
		_ = p.Stop()
		return false, "已停止"
	case "next":
		if isNextItemRemote(p) {
			cueDone := m.startWaitCueAsync()
			m.maybeAbortXiaoAI()
			<-cueDone
		}
		if p.Next() {
			return true, ""
		}
		return false, "没有下一首了"
	case "next_episode":
		return m.einoStepEpisode(1)
	case "prev_episode":
		return m.einoStepEpisode(-1)
	case "switch_variant", "switch", "alt", "change":
		return m.EinoSwitchAlternative()
	case "prev", "previous":
		if p.Previous() {
			return true, ""
		}
		return false, "没有上一首了"
	case "volume_set":
		if volume == nil {
			return false, "缺少目标音量数值"
		}
		v, err := p.SetVolume(*volume)
		if err != nil {
			return false, "音量调整失败"
		}
		if v == 0 {
			return false, "已静音"
		}
		return false, fmt.Sprintf("音量已调到百分之%d", v)
	case "volume_up":
		step := m.config.Commands.VolumeStep
		if step <= 0 {
			step = 10
		}
		v, err := p.AdjustVolume(step)
		if err != nil {
			return false, "音量调整失败"
		}
		if v >= 0 {
			return false, fmt.Sprintf("音量已调到百分之%d", v)
		}
		return false, "声音调大了一点"
	case "volume_down":
		step := m.config.Commands.VolumeStep
		if step <= 0 {
			step = 10
		}
		v, err := p.AdjustVolume(-step)
		if err != nil {
			return false, "音量调整失败"
		}
		if v >= 0 {
			return false, fmt.Sprintf("音量已调到百分之%d", v)
		}
		return false, "声音调小了一点"
	case "mode_repeat_one":
		p.SetMode(PlaybackModeRepeatOne)
		return false, "已切换到单曲循环"
	case "mode_repeat_all":
		p.SetMode(PlaybackModeRepeatAll)
		return false, "已切换到全部循环"
	case "mode_shuffle":
		p.SetMode(PlaybackModeShuffle)
		return false, "已切换到随机播放"
	case "favorite":
		cur, ok := p.CurrentSong()
		if !ok {
			return false, "当前没有在播放歌曲"
		}
		if m.favorites == nil {
			return false, "收藏功能不可用"
		}
		entry := favoriteFromSong(cur)
		changed, _ := m.favorites.Add(entry)
		if changed {
			return false, fmt.Sprintf("已收藏%s", entry.Title)
		}
		return false, fmt.Sprintf("%s已经在收藏里了", entry.Title)
	case "unfavorite":
		cur, ok := p.CurrentSong()
		if !ok {
			return false, "当前没有在播放歌曲"
		}
		if m.favorites == nil {
			return false, "收藏功能不可用"
		}
		entry := favoriteFromSong(cur)
		changed, _ := m.favorites.Remove(entry)
		if changed {
			return false, fmt.Sprintf("已取消收藏%s", entry.Title)
		}
		return false, fmt.Sprintf("%s不在收藏里", entry.Title)
	default:
		return false, fmt.Sprintf("不支持的音乐控制动作: %s", action)
	}
}

// PostControl enqueues an asynchronous Layer-0 control action on the module's serialized worker.
func (m *Module) PostControl(action string) {
	m.postJob(func() {
		defer m.notifyCommandDone()
		silentOK, msg := m.EinoControl(action, nil)
		if !silentOK && msg != "" {
			if p := m.getPlayer(); p != nil {
				p.Speak(msg)
			}
		}
	})
}

func (m *Module) einoStepEpisode(delta int) (bool, string) {
	p := m.getPlayer()
	var series string
	var ep int
	if p != nil {
		if cur, ok := p.CurrentSong(); ok && cur.Episode > 0 {
			_, _, series, ep = m.extractCleanTrackMeta(cur)
		}
	}
	if (series == "" || ep <= 0) && m.history != nil {
		h := m.history.Get()
		if h.SeriesName != "" && h.Episode > 0 {
			series, ep = h.SeriesName, h.Episode
		}
	}
	if series == "" || ep <= 0 {
		if p != nil {
			if delta > 0 && p.Next() {
				return true, ""
			}
			if delta < 0 && p.Previous() {
				return true, ""
			}
		}
		if delta > 0 {
			return false, "没有下一集了"
		}
		return false, "没有上一集了"
	}
	target := ep + delta
	if target < 1 {
		return false, "已经是第一集了"
	}
	return m.EinoPlayStory(series, target, false)
}

// EinoLiveState formats a concise 0ms live playback status line for System Prompt injection.
func (m *Module) EinoLiveState(recentPauseWindow time.Duration) string {
	p := m.getPlayer()
	if p == nil {
		return ""
	}
	snap, ok := p.Snapshot()
	if !ok {
		return ""
	}
	stateLabel := "播放中"
	if snap.Paused {
		pausedAt, has := p.PausedAt()
		if has && recentPauseWindow > 0 && time.Since(pausedAt) <= recentPauseWindow {
			stateLabel = "播放中(唤醒暂挂)"
		} else {
			stateLabel = "已暂停"
		}
	}
	title, singer, series, episode := m.extractCleanTrackMeta(snap.Current)
	posFmt := formatMMSS(snap.PositionMs)
	durFmt := formatMMSS(snap.Current.DurationMs)
	progress := posFmt
	if snap.Current.DurationMs > 0 {
		progress = posFmt + "/" + durFmt
	}
	if episode > 0 {
		name := firstNonEmptyMusicStr(series, title, snap.Current.DisplayName())
		return fmt.Sprintf("[实时音箱播放状态] 状态: %s | 故事: 《%s》第%d集 | 进度: %s", stateLabel, name, episode, progress)
	}
	if singer != "" {
		return fmt.Sprintf("[实时音箱播放状态] 状态: %s | 曲目: 《%s》 | 歌手: %s | 进度: %s", stateLabel, firstNonEmptyMusicStr(title, snap.Current.DisplayName()), singer, progress)
	}
	return fmt.Sprintf("[实时音箱播放状态] 状态: %s | 曲目: 《%s》 | 进度: %s", stateLabel, firstNonEmptyMusicStr(title, snap.Current.DisplayName()), progress)
}

// WasPausedWithin reports whether the player is currently paused and entered pause within window.
func (m *Module) WasPausedWithin(window time.Duration) bool {
	p := m.getPlayer()
	if p == nil {
		return false
	}
	pausedAt, ok := p.PausedAt()
	if !ok {
		return false
	}
	return time.Since(pausedAt) <= window
}

// ResumeIfPaused resumes the player only if currently paused.
func (m *Module) ResumeIfPaused() bool {
	p := m.getPlayer()
	if p == nil || !p.IsPaused() {
		return false
	}
	return p.Resume()
}

// HasSession reports whether the player currently has an active or paused song/story.
func (m *Module) HasSession() bool {
	p := m.getPlayer()
	return p != nil && p.HasSession()
}

func formatMMSS(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	sec := ms / 1000
	return fmt.Sprintf("%02d:%02d", sec/60, sec%60)
}
