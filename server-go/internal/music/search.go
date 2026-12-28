package music

import (
	"log"
	"math/rand/v2"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type preparedPart struct {
	raw string
	py  string
}

type preparedQuery struct {
	raw     string
	compact string
	py      string
	init    string
	hasHan  bool
	parts   []preparedPart
}

func prepareQuery(kw string) preparedQuery {
	low := strings.ToLower(strings.TrimSpace(kw))
	py, init := toPinyinAndInitials(low)
	rawParts := strings.Fields(low)
	parts := make([]preparedPart, 0, len(rawParts))
	for _, p := range rawParts {
		ppy, _ := toPinyinAndInitials(p)
		parts = append(parts, preparedPart{raw: p, py: ppy})
	}
	return preparedQuery{
		raw:     low,
		compact: compact(low),
		py:      py,
		init:    init,
		hasHan:  containsHan(low),
		parts:   parts,
	}
}

type scoredIdx struct {
	idx   int32
	score int32
}

// Search 在曲库中搜索关键词（纯内存索引，支持原文、全拼、首字母与别名，不扫盘）
func (i *Indexer) Search(keyword string, maxResults int) []IndexedSong {
	kw := strings.ToLower(strings.TrimSpace(keyword))
	if kw == "" {
		return nil
	}
	if maxResults <= 0 {
		maxResults = i.config.Search.MaxResults
	}
	var aliases map[string][]string
	if i.config != nil {
		aliases = i.config.Search.Aliases
	}
	variants := expandQueryAliases(kw, aliases)
	prepared := make([]preparedQuery, 0, len(variants))
	for _, v := range variants {
		prepared = append(prepared, prepareQuery(v))
	}

	i.mu.RLock()
	totalSongs := len(i.songs)
	matched := make([]scoredIdx, 0, min(totalSongs, maxResults*2))
	for idx := range i.songs {
		s := &i.songs[idx]
		best := 0
		for pi := range prepared {
			if sc := searchScorePrepared(*s, &prepared[pi]); sc > best {
				best = sc
			}
		}
		if best > 0 {
			matched = append(matched, scoredIdx{idx: int32(idx), score: int32(best)})
		}
	}
	if len(matched) == 0 {
		// 容错回退：>=3 个汉字时允许顺序字符重叠匹配（如「神奇校生」->「神奇校车」），避免白等外部 LX。
		for pi := range prepared {
			pq := &prepared[pi]
			if !hasAtLeastNHan(pq.compact, 3) {
				continue
			}
			for idx := range i.songs {
				s := &i.songs[idx]
				if sc := orderedHanOverlapScore(*s, pq.compact); sc > 0 {
					matched = append(matched, scoredIdx{idx: int32(idx), score: int32(sc)})
				}
			}
		}
	}
	sort.SliceStable(matched, func(a, b int) bool {
		if matched[a].score != matched[b].score {
			return matched[a].score > matched[b].score
		}
		return i.songs[matched[a].idx].Path < i.songs[matched[b].idx].Path
	})
	if len(matched) > maxResults {
		matched = matched[:maxResults]
	}
	out := make([]IndexedSong, len(matched))
	topScore := int32(0)
	for idx, item := range matched {
		out[idx] = i.songs[item.idx]
	}
	if len(matched) > 0 {
		topScore = matched[0].score
	}
	i.mu.RUnlock()

	if len(out) > 0 {
		log.Printf("🔍 [music/search] keyword=%q 命中 %d/%d (top1 score=%d path=%s)",
			kw, len(out), totalSongs, topScore, out[0].Path)
	} else {
		log.Printf("🔍 [music/search] keyword=%q 无命中 (曲库 %d 首)", kw, totalSongs)
	}
	return out
}

// SearchSimilar finds locally indexed songs similar to keyword when exact/pinyin search and LX fallback miss.
// Runs strictly against the in-memory index without disk I/O.
func (i *Indexer) SearchSimilar(keyword string, maxResults int) []IndexedSong {
	kw := strings.ToLower(strings.TrimSpace(keyword))
	if kw == "" {
		return nil
	}
	if maxResults <= 0 {
		maxResults = i.config.Search.MaxResults
	}
	var aliases map[string][]string
	if i.config != nil {
		aliases = i.config.Search.Aliases
	}
	variants := expandQueryAliases(kw, aliases)
	prepared := make([]preparedQuery, 0, len(variants))
	for _, v := range variants {
		prepared = append(prepared, prepareQuery(v))
	}

	i.mu.RLock()
	matched := make([]scoredIdx, 0, min(len(i.songs), maxResults*2))
	for idx := range i.songs {
		s := &i.songs[idx]
		best := 0
		for pi := range prepared {
			if sc := similarScorePrepared(*s, &prepared[pi]); sc > best {
				best = sc
			}
		}
		if best > 0 {
			matched = append(matched, scoredIdx{idx: int32(idx), score: int32(best)})
		}
	}
	if len(matched) == 0 {
		// 容错回退：>=3 个汉字时允许顺序字符重叠匹配（如「神奇校生」->「神奇校车」），避免白等外部 LX。
		for pi := range prepared {
			pq := &prepared[pi]
			if !hasAtLeastNHan(pq.compact, 3) {
				continue
			}
			for idx := range i.songs {
				s := &i.songs[idx]
				if sc := orderedHanOverlapScore(*s, pq.compact); sc > 0 {
					matched = append(matched, scoredIdx{idx: int32(idx), score: int32(sc)})
				}
			}
		}
	}
	sort.SliceStable(matched, func(a, b int) bool {
		if matched[a].score != matched[b].score {
			return matched[a].score > matched[b].score
		}
		return i.songs[matched[a].idx].Path < i.songs[matched[b].idx].Path
	})
	if len(matched) > maxResults {
		matched = matched[:maxResults]
	}
	out := make([]IndexedSong, len(matched))
	for idx, item := range matched {
		out[idx] = i.songs[item.idx]
	}
	i.mu.RUnlock()
	return out
}

// SearchByFolder returns all indexed songs matching folderKeyword (or all songs when empty),
// matching folder names by substring, full pinyin, or initials without scanning disk.
func (i *Indexer) SearchByFolder(folderKeyword string, maxResults int) []IndexedSong {
	fk := strings.ToLower(strings.TrimSpace(folderKeyword))
	fkPy, _ := toPinyinAndInitials(fk)
	fkCompact := compact(fk)

	i.mu.RLock()
	out := make([]IndexedSong, 0)
	for idx := range i.songs {
		s := &i.songs[idx]
		if fk == "" {
			out = append(out, *s)
			continue
		}
		dir := s.DirLower
		if dir == "" && s.Path != "" {
			dir = strings.ToLower(filepath.Dir(s.Path))
		}
		folder := s.FolderLower
		if folder == "" && dir != "" {
			folder = strings.ToLower(filepath.Base(dir))
		}
		if strings.Contains(folder, fk) || strings.Contains(dir, fk) ||
			(fkCompact != "" && (s.FolderPinyin == fkCompact || (len(fkCompact) >= 2 && s.FolderInitials == fkCompact) ||
				(len(fkCompact) >= 3 && strings.Contains(s.FolderPinyin, fkCompact)))) ||
			(fkPy != "" && (strings.Contains(s.FolderPinyin, fkPy) || s.FolderInitials == fkPy)) {
			out = append(out, *s)
		}
	}
	i.mu.RUnlock()

	sort.SliceStable(out, func(a, b int) bool { return out[a].Path < out[b].Path })
	if maxResults > 0 && len(out) > maxResults {
		rand.Shuffle(len(out), func(a, b int) { out[a], out[b] = out[b], out[a] })
		out = out[:maxResults]
	}
	return out
}

// sampleIndices draws n distinct indices in [0, total) via partial Fisher-Yates in O(n) space.
func sampleIndices(total, n int) []int {
	if n > total {
		n = total
	}
	swapped := make(map[int]int, n*2)
	get := func(k int) int {
		if v, ok := swapped[k]; ok {
			return v
		}
		return k
	}
	res := make([]int, n)
	for k := 0; k < n; k++ {
		j := k + rand.IntN(total-k)
		vk, vj := get(k), get(j)
		swapped[j] = vk
		res[k] = vj
	}
	return res
}

// Random 随机取 N 首（部分洗牌，仅拷贝抽中的 N 首）
func (i *Indexer) Random(n int) []IndexedSong {
	if n <= 0 {
		n = i.config.Search.MaxResults
	}

	i.mu.RLock()
	total := len(i.songs)
	if total == 0 {
		i.mu.RUnlock()
		log.Printf("🔍 [music/search] Random: 曲库为空")
		return nil
	}
	indices := sampleIndices(total, n)
	out := make([]IndexedSong, len(indices))
	for k, idx := range indices {
		out[k] = i.songs[idx]
	}
	i.mu.RUnlock()

	if total <= n {
		log.Printf("🔍 [music/search] Random: 返回全量 %d 首 (曲库不足 %d)", len(out), n)
	} else {
		log.Printf("🔍 [music/search] Random: 从 %d 首中抽取 %d 首", total, len(out))
	}
	return out
}

// SearchByArtist 按歌手精确筛选本地曲库（"XX的歌"），支持中文、全拼、首字母与别名。
func (i *Indexer) SearchByArtist(artist string, maxResults int) []IndexedSong {
	var aliases map[string][]string
	if i.config != nil {
		aliases = i.config.Search.Aliases
	}
	variants := expandQueryAliases(artist, aliases)
	if len(variants) == 0 {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make([]IndexedSong, 0)
	for _, s := range i.songs {
		if s.ArtistLower == "" {
			continue
		}
		hit := false
		singers := lxSplitSingers(s.ArtistLower)
		for _, v := range variants {
			a := lxNormalize(v)
			if a == "" {
				continue
			}
			vPy, _ := toPinyinAndInitials(v)
			for _, sg := range singers {
				if sg == a {
					hit = true
					break
				}
			}
			if !hit && ((s.ArtistPinyin != "" && s.ArtistPinyin == vPy) ||
				(len(a) >= 2 && s.ArtistInitials != "" && s.ArtistInitials == a)) {
				hit = true
			}
			if hit {
				break
			}
		}
		if hit {
			out = append(out, s)
		}
	}
	if len(out) == 0 && utf8.RuneCountInString(lxNormalize(artist)) >= 2 {
		freq := map[string]int{}
		order := make([]string, 0, 4)
		for _, s := range i.songs {
			if s.ArtistLower == "" {
				continue
			}
			for _, sg := range lxSplitSingers(s.ArtistLower) {
				matched := false
				for _, v := range variants {
					if fuzzyArtistMatch(v, sg) {
						matched = true
						break
					}
				}
				if matched {
					if freq[sg] == 0 {
						order = append(order, sg)
					}
					freq[sg]++
				}
			}
		}
		bestSinger := ""
		bestCount := 0
		for _, sg := range order {
			if freq[sg] > bestCount {
				bestCount = freq[sg]
				bestSinger = sg
			}
		}
		if bestSinger != "" {
			for _, s := range i.songs {
				if s.ArtistLower == "" {
					continue
				}
				for _, sg := range lxSplitSingers(s.ArtistLower) {
					if sg == bestSinger {
						out = append(out, s)
						break
					}
				}
			}
		}
	}
	sort.SliceStable(out, func(x, y int) bool { return out[x].Path < out[y].Path })
	log.Printf("🔍 [music/search] artist=%q 本地命中 %d 首", artist, len(out))
	if maxResults > 0 && len(out) > maxResults {
		rand.Shuffle(len(out), func(x, y int) { out[x], out[y] = out[y], out[x] })
		out = out[:maxResults]
	}
	return out
}

// SongByPath 按路径查找已索引歌曲（恢复断点/播放收藏时拿回时长等元数据）。
func (i *Indexer) SongByPath(path string) (IndexedSong, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	for _, s := range i.songs {
		if s.Path == path {
			return s, true
		}
	}
	return IndexedSong{}, false
}

func containsAny(s IndexedSong, kw string) bool {
	return searchScore(s, kw) > 0
}

func searchScore(s IndexedSong, kw string) int {
	q := prepareQuery(kw)
	return searchScorePrepared(s, &q)
}

func searchScorePrepared(s IndexedSong, q *preparedQuery) int {
	if q.raw == "" {
		return 0
	}
	kw := q.raw
	kwCompact := q.compact
	kwPy := q.py
	kwInit := q.init

	name := s.NameLower
	title := s.TitleLower
	artist := s.ArtistLower
	album := s.AlbumLower
	path := strings.ToLower(s.Path)

	titlePy, titleInit := s.TitlePinyin, s.TitleInitials
	namePy, nameInit := s.NamePinyin, s.NameInitials
	artistPy, artistInit := s.ArtistPinyin, s.ArtistInitials
	albumPy, albumInit := s.AlbumPinyin, s.AlbumInitials

	if namePy == "" && name != "" {
		namePy, nameInit = toPinyinAndInitials(name)
	}
	if titlePy == "" && title != "" {
		titlePy, titleInit = toPinyinAndInitials(title)
	}
	if artistPy == "" && artist != "" {
		artistPy, artistInit = toPinyinAndInitials(artist)
	}
	if albumPy == "" && album != "" {
		albumPy, albumInit = toPinyinAndInitials(album)
	}

	switch {
	case title == kw:
		return 1000
	case name == kw:
		return 950
	case artist != "" && title != "" && compact(artist+title) == kwCompact:
		return 900
	case artist != "" && title != "" && compact(title+artist) == kwCompact:
		return 880
	case kwPy != "" && titlePy != "" && titlePy == kwPy:
		return 860
	case kwPy != "" && namePy != "" && namePy == kwPy:
		return 840
	case kwPy != "" && artistPy != "" && titlePy != "" && (artistPy+titlePy == kwPy || titlePy+artistPy == kwPy):
		return 830
	case strings.Contains(title, kw):
		return 800
	case strings.Contains(name, kw):
		return 750
	case artist != "" && title != "" && strings.Contains(compact(artist+title), kwCompact):
		return 700
	case len(kwCompact) >= 2 && titleInit != "" && titleInit == kwCompact:
		return 680
	case len(kwCompact) >= 2 && nameInit != "" && nameInit == kwCompact:
		return 670
	case len(kwCompact) >= 2 && artistInit != "" && titleInit != "" && (artistInit+titleInit == kwCompact || titleInit+artistInit == kwCompact):
		return 660
	case len(q.parts) > 1 && allPreparedPartsMatch(q.parts, []string{artist, title, album, name, artistPy, titlePy, albumPy, namePy, artistInit, titleInit, nameInit}):
		return 650
	case len(kwPy) >= 3 && titlePy != "" && strings.Contains(titlePy, kwPy):
		return 620
	case len(kwPy) >= 3 && namePy != "" && strings.Contains(namePy, kwPy):
		return 600
	case len(kwPy) >= 3 && artistPy != "" && titlePy != "" && strings.Contains(artistPy+titlePy, kwPy):
		return 580
	case len(kwCompact) >= 2 && titleInit != "" && strings.Contains(titleInit, kwCompact):
		return 540
	case len(kwCompact) >= 2 && nameInit != "" && strings.Contains(nameInit, kwCompact):
		return 520
	case strings.Contains(artist, kw):
		return 500
	case len(kwPy) >= 3 && artistPy != "" && strings.Contains(artistPy, kwPy):
		return 480
	case len(kwCompact) >= 2 && artistInit != "" && artistInit == kwCompact:
		return 450
	case strings.Contains(album, kw):
		return 400
	case len(kwPy) >= 3 && albumPy != "" && strings.Contains(albumPy, kwPy):
		return 350
	case len(kwCompact) >= 2 && albumInit != "" && albumInit == kwCompact:
		return 320
	case strings.Contains(path, kw):
		return 100
	case kwInit != "" && len(kwInit) >= 2 && nameInit != "" && strings.Contains(nameInit, kwInit) && !q.hasHan:
		return 90
	default:
		return 0
	}
}

func similarScorePrepared(s IndexedSong, q *preparedQuery) int {
	if sc := searchScorePrepared(s, q); sc > 0 {
		return sc + 100
	}
	kwRunes := []rune(q.compact)
	if len(kwRunes) == 0 {
		return 0
	}
	kwPy := q.py

	candidates := []string{s.TitleLower, s.NameLower, s.ArtistLower}
	maxDist := 2
	if len(kwRunes) <= 2 {
		maxDist = 1
	} else if len(kwRunes) >= 6 {
		maxDist = len(kwRunes) / 3
	}
	best := 0
	for _, cand := range candidates {
		c := compact(cand)
		if c == "" {
			continue
		}
		if d := runeEditDistance(string(kwRunes), c); d <= maxDist {
			if score := 80 - d*15; score > best {
				best = score
			}
		}
		if len(kwRunes) >= 2 {
			overlap := 0
			for idx := 0; idx < len(kwRunes); idx++ {
				if strings.ContainsRune(c, kwRunes[idx]) {
					overlap++
				}
			}
			if overlap >= 2 || (len(kwRunes) == 2 && overlap == 1 && q.hasHan) {
				if score := overlap * 20; score > best {
					best = score
				}
			}
		}
	}
	if kwPy != "" && len(kwPy) >= 3 {
		for _, py := range []string{s.TitlePinyin, s.NamePinyin, s.ArtistPinyin} {
			if py == "" {
				continue
			}
			if strings.HasPrefix(py, kwPy[:min(3, len(kwPy))]) {
				if 35 > best {
					best = 35
				}
			}
		}
	}
	return best
}

func extractHanRunes(s string) []rune {
	var out []rune
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			out = append(out, r)
		}
	}
	return out
}

func hasAtLeastNHan(s string, n int) bool {
	c := 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			c++
			if c >= n {
				return true
			}
		}
	}
	return false
}

// orderedHanSubseqCount returns the maximum number of runes from query that appear in order in target.
func orderedHanSubseqCount(query, target []rune) int {
	if len(query) == 0 || len(target) == 0 {
		return 0
	}
	// Longest common subsequence length (small Han titles only; O(len(q)*len(t))).
	dp := make([]int, len(target)+1)
	for _, qr := range query {
		prev := 0
		for j, tr := range target {
			cur := dp[j+1]
			if qr == tr {
				dp[j+1] = prev + 1
			} else if dp[j] > dp[j+1] {
				dp[j+1] = dp[j]
			}
			prev = cur
		}
	}
	return dp[len(target)]
}

func orderedHanOverlapScore(s IndexedSong, queryCompact string) int {
	qh := extractHanRunes(queryCompact)
	if len(qh) < 3 {
		return 0
	}
	need := len(qh) - 1
	best := 0
	for _, cand := range []string{s.TitleLower, s.NameLower} {
		th := extractHanRunes(cand)
		if len(th) < need {
			continue
		}
		lcs := orderedHanSubseqCount(qh, th)
		if lcs >= need {
			if sc := 120 + lcs*10; sc > best {
				best = sc
			}
		}
	}
	return best
}

func allPreparedPartsMatch(parts []preparedPart, fields []string) bool {
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		matched := false
		for _, field := range fields {
			if field == "" {
				continue
			}
			if strings.Contains(field, part.raw) || (len(part.py) >= 3 && strings.Contains(field, part.py)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func compact(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), " ", "")
}

func allQueryPartsMatch(query string, fields []string) bool {
	parts := strings.Fields(query)
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		partPy, _ := toPinyinAndInitials(part)
		matched := false
		for _, field := range fields {
			if field == "" {
				continue
			}
			if strings.Contains(field, part) || (len(partPy) >= 3 && strings.Contains(field, partPy)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// SearchEpisode 按系列名和集数搜索，用于故事/有声书
// seriesName: 系列名或别名解析后的名称
// episode: 指定集数，0 表示从第 1 集开始
// 返回按集数排序的列表；若指定了 episode，则从该集开始（含该集）入队
func (i *Indexer) SearchEpisode(seriesName string, episode int, maxResults int) []IndexedSong {
	seriesLower := strings.ToLower(strings.TrimSpace(seriesName))
	if seriesLower == "" {
		return nil
	}

	// 解析别名，同时尽量定位到具体的 story 配置（用于目录限定）。
	// 先精确匹配（避免"三国"这种短关键词在有多季配置时被贪心地模糊命中第一季），
	// 精确匹配失败再退化为双向包含的模糊匹配。
	resolvedName := seriesLower
	var matchedStory *StoryConfig
	for idx := range i.config.Stories {
		st := &i.config.Stories[idx]
		if strings.ToLower(st.Name) == seriesLower {
			matchedStory = st
			break
		}
		for _, a := range st.Aliases {
			if strings.ToLower(a) == seriesLower {
				matchedStory = st
				break
			}
		}
		if matchedStory != nil {
			break
		}
	}
	if matchedStory == nil {
		for idx := range i.config.Stories {
			st := &i.config.Stories[idx]
			nameLower := strings.ToLower(st.Name)
			if strings.Contains(seriesLower, nameLower) || strings.Contains(nameLower, seriesLower) {
				matchedStory = st
				break
			}
			matchedAlias := false
			for _, a := range st.Aliases {
				aLower := strings.ToLower(a)
				if strings.Contains(seriesLower, aLower) || strings.Contains(aLower, seriesLower) {
					matchedStory = st
					matchedAlias = true
					break
				}
			}
			if matchedAlias {
				break
			}
		}
	}
	if matchedStory != nil {
		resolvedName = strings.ToLower(matchedStory.Name)
	}

	i.mu.RLock()
	songs := make([]IndexedSong, len(i.songs))
	copy(songs, i.songs)
	i.mu.RUnlock()

	var matched []IndexedSong
	if matchedStory != nil && matchedStory.Dir != "" {
		// 目录已经精确限定了这一季/这个系列：不再要求文件名/标签里包含关键词，
		// 避免"第01集.mp3"这类文件名本身不含系列名而被漏检；也天然解决了多季共用
		// 集数编号（每季都从 001 开始）时的系列歧义问题。
		absDir, _ := filepath.Abs(matchedStory.Dir)
		absDir = strings.TrimSuffix(absDir, string(filepath.Separator))
		for _, s := range songs {
			absPath, _ := filepath.Abs(s.Path)
			if absPath == absDir || strings.HasPrefix(absPath, absDir+string(filepath.Separator)) {
				matched = append(matched, s)
			}
		}
		log.Printf("🔍 [music/search] SearchEpisode: 使用目录限定 dir=%s，命中 %d 项", absDir, len(matched))
	} else {
		for _, s := range songs {
			if containsAny(s, resolvedName) {
				matched = append(matched, s)
			}
		}
		if len(matched) == 0 && hasAtLeastNHan(resolvedName, 3) {
			for _, s := range songs {
				if orderedHanOverlapScore(s, resolvedName) > 0 {
					matched = append(matched, s)
				}
			}
		}
	}

	if len(matched) == 0 {
		log.Printf("🔍 [music/search] SearchEpisode: series=%q (resolved=%q) episode=%d 无命中",
			seriesName, resolvedName, episode)
		return nil
	}

	// 按集数排序：有集数的排在前面且按数字升序，无集数的排在后面
	sort.Slice(matched, func(a, b int) bool {
		ea, eb := matched[a].Episode, matched[b].Episode
		if ea == 0 && eb == 0 {
			return a < b
		}
		if ea == 0 {
			return false
		}
		if eb == 0 {
			return true
		}
		return ea < eb
	})

	// 注意：必须先按 episode 定位起始位置，再截断 maxResults。
	// 之前的实现反过来（先截断到 maxResults 条，再在截断后的子集里找 episode），
	// 当系列总集数 > maxResults 时（比如 729 集，max_results=20），排序后的前 20 条
	// 全是第 1~20 集，"从第 199 集开始播放"这类请求在这个子集里永远找不到 >= 199 的项，
	// for 循环找不到就默认 from=0，于是又从第 1 集悄悄重播——用户会觉得"怎么老是播开头"。
	if episode > 0 {
		// 找到指定集数或第一个 >= 该集数的，从该位置开始返回；
		// 找不到（请求的集数超出系列最大集数）则返回空，不能默默回退到从头播放。
		from := -1
		for idx, s := range matched {
			if s.Episode >= episode {
				from = idx
				break
			}
		}
		if from == -1 {
			log.Printf("🔍 [music/search] SearchEpisode: series=%q (resolved=%q) 请求第%d集超出范围 (共%d集)",
				seriesName, resolvedName, episode, len(matched))
			return nil
		}
		matched = matched[from:]
	}

	if len(matched) > maxResults {
		matched = matched[:maxResults]
	}

	log.Printf("🔍 [music/search] SearchEpisode: series=%q (resolved=%q) episode=%d → %d 项 (首条 ep=%d)",
		seriesName, resolvedName, episode, len(matched), matched[0].Episode)
	return matched
}
