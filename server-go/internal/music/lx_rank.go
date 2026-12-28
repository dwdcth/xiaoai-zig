package music

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/mozillazg/go-pinyin"
)

// lxResolveMaxAttempts 按打分排序后，最多依次尝试多少个候选取直链。
// 第一名取直链失败（音源挂了/版权下架）时退到第二名，而不是直接报"找不到"。
const lxResolveMaxAttempts = 3

// lxVariantMarkers 常见"非原版"标记。用户没有明确说这些词时，带这些标记的结果降权，
// 避免"播放晴天"命中"晴天（伴奏）"、"晴天 DJ 版"、"翻唱晴天"。
var lxVariantMarkers = []string{
	"伴奏", "纯音乐", "铃声", "片段", "翻唱", "翻自", "cover", "dj", "remix",
	"live", "现场", "karaoke", "instrumental", "伴唱", "试听", "加速", "降调", "升调", "0.8x", "1.2x",
}

var lxSingerSplitRe = regexp.MustCompile(`[、/&,，;；]|\s+feat\.?\s+|\s+ft\.?\s+`)

// lxNormalize 打分用的规范化：小写、去空白和常见标点。
func lxNormalize(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch r {
		case ' ', '\t', '·', '-', '_', '.', '。', '，', ',', '、', '\'', '"', '“', '”', '《', '》', '(', ')', '（', '）', '[', ']', '【', '】':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// lxSplitSingers 把 "周杰伦、费玉清" 这类多歌手字段拆开。
func lxSplitSingers(singer string) []string {
	parts := lxSingerSplitRe.Split(singer, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if n := lxNormalize(p); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// lxBaseName 去掉歌名里括号部分（"晴天 (Live)" → "晴天"），用于和关键词做精确比对。
var (
	lxBracketRe       = regexp.MustCompile(`[\(（\[【].*?[\)）\]】]`)
	lxCollectionJiRe  = regexp.MustCompile(`第\s*[0-9一二两三四五六七八九十百千]+\s*辑`)
	lxExplicitEpRe    = regexp.MustCompile(`第\s*([0-9一二两三四五六七八九十百千]+)\s*[集话期讲章回]`)
	lxBracketNumRe    = regexp.MustCompile(`[\(（\[【]\s*([0-9]+|[一二两三四五六七八九十百千]+)\s*[\)）\]】]`)
	lxStandaloneNumRe = regexp.MustCompile(`[0-9]+`)
	lxTrailingNumRe   = regexp.MustCompile(`([0-9]{1,4})\s*$`)
	lxOtherMarkerRe   = regexp.MustCompile(`[\(（\[【]\s*其他\s*[\)）\]】]`)
)

func lxBaseName(name string) string {
	return lxNormalize(lxBracketRe.ReplaceAllString(name, ""))
}

// extractLXQueryEpisode extracts (normalized series core, episode number) from an online search query
// such as "神奇校车 2" or "神奇校车第二集". Returns ("", 0) when no unambiguous episode number is present.
func extractLXQueryEpisode(keyword string) (string, int) {
	if loc := lxExplicitEpRe.FindStringSubmatchIndex(keyword); loc != nil {
		if ep := parseEpisodeNumber(keyword[loc[2]:loc[3]]); ep > 0 {
			series := lxNormalize(keyword[:loc[0]] + keyword[loc[1]:])
			if series != "" {
				return series, ep
			}
		}
	}
	if loc := lxBracketNumRe.FindStringSubmatchIndex(keyword); loc != nil {
		if ep := parseEpisodeNumber(keyword[loc[2]:loc[3]]); ep > 0 {
			series := lxNormalize(keyword[:loc[0]] + keyword[loc[1]:])
			if series != "" {
				return series, ep
			}
		}
	}
	if loc := lxTrailingNumRe.FindStringSubmatchIndex(keyword); loc != nil {
		if ep := parseEpisodeNumber(keyword[loc[2]:loc[3]]); ep > 0 {
			series := lxNormalize(keyword[:loc[2]])
			if series != "" {
				return series, ep
			}
		}
	}
	return "", 0
}

// classifyLXCandidateEpisode extracts a single unambiguous episode number from a raw candidate title
// and reports whether it uses a strong episode marker ("第2集", "神奇校车（2）", or series-adjacent "神奇校车 2")
// versus a weak subtitle trailing number (e.g. "神奇校车-奋飞的蝴蝶2").
// Ignores "第X辑" album markers and returns (0, false) if multiple distinct numbers appear.
func classifyLXCandidateEpisode(kwSeries, name string) (int, bool) {
	cleaned := lxCollectionJiRe.ReplaceAllString(name, " ")
	explicitMatches := lxExplicitEpRe.FindAllStringSubmatch(cleaned, -1)
	if len(explicitMatches) > 0 {
		seen := make(map[int]struct{}, len(explicitMatches))
		ep := 0
		for _, m := range explicitMatches {
			n := parseEpisodeNumber(m[1])
			if n > 0 {
				seen[n] = struct{}{}
				ep = n
			}
		}
		if len(seen) == 1 {
			return ep, true
		}
		if len(seen) > 1 {
			return 0, false
		}
	}
	seen := make(map[int]struct{})
	last := 0
	hasBracket := false
	for _, m := range lxBracketNumRe.FindAllStringSubmatch(cleaned, -1) {
		if n := parseEpisodeNumber(m[1]); n > 0 {
			seen[n] = struct{}{}
			last = n
			hasBracket = true
		}
	}
	for _, s := range lxStandaloneNumRe.FindAllString(cleaned, -1) {
		if n := parseEpisodeNumber(s); n > 0 {
			seen[n] = struct{}{}
			last = n
		}
	}
	if len(seen) != 1 {
		return 0, false
	}
	if hasBracket {
		return last, true
	}
	if kwSeries != "" {
		// Series-adjacent number with no intervening subtitle Han chars (e.g. "神奇校车 2 ..." or "神奇校车-2 ...").
		if isSeriesAdjacentEpisode(kwSeries, cleaned) {
			return last, true
		}
	}
	return last, false
}

func isSeriesAdjacentEpisode(kwSeries, cleaned string) bool {
	if isSeriesAdjacentExact(kwSeries, cleaned) {
		return true
	}
	// Homophone pinyin fallback (e.g. ASR "神器校车" vs "神奇校车（2）上集-在人体中游览").
	if utf8.RuneCountInString(kwSeries) < 2 {
		return false
	}
	kwPy, _ := toPinyinAndInitials(kwSeries)
	if kwPy == "" {
		return false
	}
	return isSeriesAdjacentPinyin(kwPy, cleaned)
}

func isSeriesAdjacentExact(kwSeries, cleaned string) bool {
	normName := strings.ToLower(strings.TrimSpace(cleaned))
	runes := []rune(normName)
	kwRunes := []rune(kwSeries)
	if len(kwRunes) == 0 {
		return false
	}
	pos := 0
	matched := 0
	for pos < len(runes) && matched < len(kwRunes) {
		r := runes[pos]
		switch r {
		case ' ', '\t', '·', '-', '_', '.', '。', '，', ',', '、', '\'', '"', '“', '”', '《', '》', '(', ')', '（', '）', '[', ']', '【', '】':
			pos++
			continue
		}
		if r == kwRunes[matched] {
			matched++
			pos++
			continue
		}
		return false
	}
	if matched < len(kwRunes) {
		return false
	}
	return startsWithSeparatorThenDigit(runes, pos)
}

func isSeriesAdjacentPinyin(kwPy, cleaned string) bool {
	runes := []rune(strings.ToLower(strings.TrimSpace(cleaned)))
	var acc strings.Builder
	pos := 0
	for pos < len(runes) && acc.Len() < len(kwPy) {
		r := runes[pos]
		switch r {
		case ' ', '\t', '·', '-', '_', '.', '。', '，', ',', '、', '\'', '"', '“', '”', '《', '》', '(', ')', '（', '）', '[', ']', '【', '】':
			pos++
			continue
		}
		py, _ := toPinyinAndInitials(string(r))
		if py == "" {
			return false
		}
		acc.WriteString(py)
		if !strings.HasPrefix(kwPy, acc.String()) {
			return false
		}
		pos++
	}
	if acc.String() != kwPy {
		return false
	}
	return startsWithSeparatorThenDigit(runes, pos)
}

func startsWithSeparatorThenDigit(runes []rune, pos int) bool {
	for pos < len(runes) {
		r := runes[pos]
		if r == ' ' || r == '\t' || r == '-' || r == '_' || r == '·' || r == '（' || r == '(' || r == '[' || r == '【' {
			pos++
			continue
		}
		return r >= '0' && r <= '9'
	}
	return false
}

func extractLXCandidateEpisode(name string) int {
	ep, _ := classifyLXCandidateEpisode("", name)
	return ep
}

// scoreLXCandidate 给一个在线搜索结果打分，分数越高越符合用户说的话。
//
// 关键词没有结构（用户说"周杰伦晴天"/"晴天周杰伦"/"周杰伦的晴天"/"晴天"），所以不去猜哪部分
// 是歌手哪部分是歌名，而是看候选的歌名/歌手是否能"拼出"关键词：
//   - 关键词 == 歌名：高分
//   - 关键词 == 歌手+歌名 / 歌名+歌手（中间允许一个"的"）：最高分
//   - 关键词同时包含歌名和某个歌手：中高分
//   - 只包含歌名：中分（歌名越长越可信）
//   - 只包含歌手：低分（适用于"播放周杰伦"这种只说歌手的情况）
//
// 此外对用户没说的"伴奏/DJ/Live/翻唱"等版本降权，搜索结果原始排名作为很小的并列打破项。
func lcsLength(a, b []rune) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			if a[i-1] == b[j-1] {
				cur[j] = prev[j-1] + 1
			} else if prev[j] >= cur[j-1] {
				cur[j] = prev[j]
			} else {
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
		clear(cur)
	}
	return prev[len(b)]
}

func bigramRecall(kw, cand []rune) float64 {
	if len(kw) < 2 || len(cand) < 2 {
		return 0
	}
	candBigrams := make(map[string]struct{}, len(cand)-1)
	for i := 0; i+1 < len(cand); i++ {
		candBigrams[string(cand[i:i+2])] = struct{}{}
	}
	seen := make(map[string]struct{}, len(kw)-1)
	hits := 0
	for i := 0; i+1 < len(kw); i++ {
		bg := string(kw[i : i+2])
		if _, dup := seen[bg]; dup {
			continue
		}
		seen[bg] = struct{}{}
		if _, ok := candBigrams[bg]; ok {
			hits++
		}
	}
	if len(seen) == 0 {
		return 0
	}
	return float64(hits) / float64(len(seen))
}

func scoreLXCandidate(keyword, name, singer string, rank int) int {
	kw := lxNormalize(keyword)
	if kw == "" {
		return 0
	}
	kwNoDe := strings.ReplaceAll(kw, "的", "")
	fullName := lxNormalize(name)
	base := lxBaseName(name)
	singers := lxSplitSingers(singer)

	kwR := []rune(kw)
	baseR := []rune(base)

	score := 0
	switch {
	case base != "" && (kw == base || kw == fullName):
		score += 100
	case base != "" && strings.Contains(kw, base):
		// Coverage-weighted so a short 2-char song title like "神奇" cannot beat
		// a longer multi-word title like "神奇校车 阅读版 解密岩石" with an extra word or ASR typo.
		coverage := float64(len(baseR)) / float64(len(kwR))
		score += 20 + int(coverage*60)
	case base != "" && strings.Contains(base, kw):
		coverage := float64(len(kwR)) / float64(len(baseR))
		score += 30 + int(coverage*50)
	}

	// Fuzzy LCS + bigram bonus for longer queries (>=3 runes) so titles containing
	// middle tags ("阅读版") or 1-2 ASR homophone typos ("解易" vs "解密") still rank first.
	if len(kwR) >= 3 && len(baseR) >= 2 && score < 100 {
		lcs := lcsLength(kwR, baseR)
		lcsRatio := float64(lcs) / float64(len(kwR))
		bgRatio := bigramRecall(kwR, baseR)
		if lcsRatio >= 0.5 && (bgRatio > 0 || lcsRatio >= 0.75) {
			fuzzy := int(lcsRatio*60) + int(bgRatio*35)
			if len(baseR) > len(kwR) {
				extra := len(baseR) - len(kwR)
				penalty := extra / 2
				if penalty > 12 {
					penalty = 12
				}
				fuzzy -= penalty
			}
			if fuzzy > score {
				score = fuzzy
			}
		}
	}

	singerHit := false
	for _, s := range singers {
		if s == "" {
			continue
		}
		if strings.Contains(kw, s) {
			singerHit = true
			if base != "" {
				for _, combo := range []string{s + base, base + s, s + "的" + base} {
					if kw == combo || kwNoDe == strings.ReplaceAll(combo, "的", "") {
						score += 150
						break
					}
				}
			}
			break
		}
	}
	if singerHit {
		score += 30
		if base != "" && strings.Contains(kw, base) {
			score += 20
		}
	}

	for _, marker := range lxVariantMarkers {
		if strings.Contains(fullName, marker) && !strings.Contains(kw, marker) {
			score -= 40
			break
		}
	}

	if lxOtherMarkerRe.MatchString(name) && !strings.Contains(keyword, "其他") {
		score -= 35
	}

	// Tiered episode-aware ranking on raw names (before brackets like "（2）" are stripped):
	// strong markers ("第2集", "神奇校车（2）", series-adjacent "神奇校车 2") get +180 (+15 favoring 上集/non-下集);
	// weak subtitle trailing digits (e.g. "神奇校车-奋飞的蝴蝶2") only get +55 so they never beat main episodes;
	// wrong episode or "第X辑" collection entries are penalized -120.
	if kwSeries, wantEp := extractLXQueryEpisode(keyword); wantEp > 0 {
		candEp, strong := classifyLXCandidateEpisode(kwSeries, name)
		isCollection := lxCollectionJiRe.MatchString(name) && !lxCollectionJiRe.MatchString(keyword)
		kwSeriesPy, _ := toPinyinAndInitials(kwSeries)
		fullNamePy, _ := toPinyinAndInitials(fullName)
		seriesHit := kwSeries != "" && (strings.Contains(fullName, kwSeries) ||
			(utf8.RuneCountInString(kwSeries) >= 2 && kwSeriesPy != "" && strings.Contains(fullNamePy, kwSeriesPy)))
		switch {
		case candEp == wantEp && seriesHit && !isCollection && strong:
			score += 180
			if strings.Contains(name, "上集") || !strings.Contains(name, "下集") {
				score += 15
			}
		case candEp == wantEp && seriesHit && !isCollection:
			score += 55
		case (candEp > 0 && candEp != wantEp) || isCollection:
			score -= 120
		}
	}

	score -= rank
	return score
}

// rankLXSongs 单一音源的结果重新排序。
func rankLXSongs(keyword string, songs []lxSongInfo) []lxSongInfo {
	return rankLXGroups(keyword, [][]lxSongInfo{songs})
}

// lxConsensusBonus 同一首歌（歌名+歌手）在几个平台都搜得到时，每多一个平台加的分。
// 多平台都有的版本通常是原唱/正式版，能压过单一平台里的同名冷门版本。
const lxConsensusBonus = 10

// rankLXGroups 多平台结果合并排序。groups 按配置的平台优先级排列（groups[0] 最优先）。
// 排序依据：匹配分（含多平台共识加分）→ 平台优先级 → 平台内原始排名。
// 所以同样匹配的歌会优先取排在前面的平台，但明显更匹配的歌不会因为平台靠后被压下去。
func rankLXGroups(keyword string, groups [][]lxSongInfo) []lxSongInfo {
	type scored struct {
		song     lxSongInfo
		score    int
		priority int
		rank     int
	}
	songKey := func(s lxSongInfo) string {
		return lxBaseName(stringField(s, "name")) + "|" + strings.Join(lxSplitSingers(stringField(s, "singer")), "/")
	}
	platforms := map[string]map[int]bool{}
	for gi, g := range groups {
		for _, s := range g {
			k := songKey(s)
			if platforms[k] == nil {
				platforms[k] = map[int]bool{}
			}
			platforms[k][gi] = true
		}
	}
	list := make([]scored, 0)
	for gi, g := range groups {
		for i, s := range g {
			score := scoreLXCandidate(keyword, stringField(s, "name"), stringField(s, "singer"), 0)
			if n := len(platforms[songKey(s)]); n > 1 && score > 0 {
				score += (n - 1) * lxConsensusBonus
			}
			list = append(list, scored{song: s, score: score, priority: gi, rank: i})
		}
	}
	sort.SliceStable(list, func(a, b int) bool {
		if list[a].score != list[b].score {
			return list[a].score > list[b].score
		}
		if list[a].priority != list[b].priority {
			return list[a].priority < list[b].priority
		}
		return list[a].rank < list[b].rank
	})
	out := make([]lxSongInfo, len(list))
	for i, s := range list {
		out[i] = s.song
	}
	return out
}

// searchLXPlatforms 并发在多个平台搜索，结果按平台优先级顺序返回（失败/无结果的平台为空）。
func searchLXPlatforms(ctx context.Context, platforms []string, keyword string,
	search func(ctx context.Context, platform, keyword string) ([]lxSongInfo, error)) ([][]lxSongInfo, error) {
	groups := make([][]lxSongInfo, len(platforms))
	errs := make([]error, len(platforms))
	var wg sync.WaitGroup
	for i, p := range platforms {
		wg.Add(1)
		go func(i int, p string) {
			defer wg.Done()
			songs, err := search(ctx, p, keyword)
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", p, err)
				log.Printf("⚠️ [music/lx] 平台 %s 搜索失败: %v", p, err)
				return
			}
			// 有些音源不填 source 字段，补上，取直链时要按它选平台。
			for _, s := range songs {
				if stringField(s, "source") == "" {
					s["source"] = p
				}
			}
			groups[i] = songs
			log.Printf("🌐 [music/lx] 平台 %s 搜索到 %d 首", p, len(songs))
		}(i, p)
	}
	wg.Wait()
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	if total == 0 {
		return nil, fmt.Errorf("lx no result for %q: %w", keyword, errors.Join(errs...))
	}
	return groups, nil
}

// resolveWithQualities 按音质顺序对一首歌取直链，第一个成功的为准。
func resolveWithQualities(qualities []string, fetch func(quality string) (*LXTrack, error)) (*LXTrack, error) {
	if len(qualities) == 0 {
		qualities = []string{"128k"}
	}
	var lastErr error
	for _, q := range qualities {
		track, err := fetch(q)
		if err == nil && track != nil && track.URL != "" {
			return track, nil
		}
		if err == nil {
			err = errors.New("empty url")
		}
		log.Printf("⚠️ [music/lx] 音质 %s 取直链失败: %v", q, err)
		lastErr = err
	}
	return nil, lastErr
}

var pinyinInitialsSorted = []string{
	"zh", "ch", "sh",
	"b", "p", "m", "f", "d", "t", "n", "l",
	"g", "k", "h", "j", "q", "x", "r", "z", "c", "s", "y", "w",
}

var pinyinRhymesSorted = []string{
	"ang", "eng", "ing", "ong",
	"uan", "ian", "iao",
	"ou", "ai", "ei", "ao", "an", "en", "in", "un",
	"i", "u", "e", "a", "o",
}

func pinyinRhyme(sy string) string {
	sy = strings.ToLower(strings.TrimSpace(sy))
	if sy == "" {
		return ""
	}
	rest := sy
	for _, ini := range pinyinInitialsSorted {
		if strings.HasPrefix(rest, ini) && len(rest) > len(ini) {
			rest = rest[len(ini):]
			break
		}
	}
	for _, rh := range pinyinRhymesSorted {
		if strings.HasSuffix(rest, rh) {
			return rh
		}
	}
	return rest
}

func allHanRunes(rs []rune) bool {
	if len(rs) == 0 {
		return false
	}
	for _, r := range rs {
		if !unicode.Is(unicode.Han, r) {
			return false
		}
	}
	return true
}

func hanLCS(a, b []rune) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for _, ra := range a {
		for j, rb := range b {
			if ra == rb {
				cur[j+1] = prev[j] + 1
			} else if prev[j+1] >= cur[j] {
				cur[j+1] = prev[j+1]
			} else {
				cur[j+1] = cur[j]
			}
		}
		prev, cur = cur, prev
		clear(cur)
	}
	return prev[len(b)]
}

// fuzzyArtistMatch 在精确/子串未命中时做中文歌手同音/近音纠错匹配：
// 1) 全拼精确相等（如 "周杰沦" == "周杰伦"）；
// 2) >=3 个汉字且等长：汉字 LCS >= runeLen-2，且至少 runeLen-1 个位置同音或同尾韵
//    （如 "布防传奇" vs "凤凰传奇"：LCS="传奇"=2，fang/huang 同 ang 韵 + chuan + qi = 3/4）。
func fuzzyArtistMatch(queryArtist, candidateSinger string) bool {
	q := lxNormalize(queryArtist)
	c := lxNormalize(candidateSinger)
	if q == "" || c == "" {
		return false
	}
	qPy, _ := toPinyinAndInitials(q)
	cPy, _ := toPinyinAndInitials(c)
	if qPy != "" && qPy == cPy {
		return true
	}
	qr := []rune(q)
	cr := []rune(c)
	if len(qr) < 3 || len(qr) != len(cr) || !allHanRunes(qr) || !allHanRunes(cr) {
		return false
	}
	if hanLCS(qr, cr) < len(qr)-2 {
		return false
	}
	matched := 0
	for i := range qr {
		qs := pinyin.SinglePinyin(qr[i], pinyinArgs)
		cs := pinyin.SinglePinyin(cr[i], pinyinArgs)
		if len(qs) == 0 || len(cs) == 0 {
			continue
		}
		if qs[0] == cs[0] || pinyinRhyme(qs[0]) == pinyinRhyme(cs[0]) {
			matched++
		}
	}
	return matched >= len(qr)-1
}

// canonicalMatchedArtist 返回歌手字段中与 query 最匹配的规范歌手名（精确/子串优先，其次 fuzzyArtistMatch）。
func canonicalMatchedArtist(query, singerField string) string {
	a := lxNormalize(query)
	if a == "" {
		return query
	}
	parts := lxSingerSplitRe.Split(singerField, -1)
	for _, raw := range parts {
		trimmed := strings.TrimSpace(raw)
		sg := lxNormalize(trimmed)
		if sg == "" {
			continue
		}
		if sg == a || strings.Contains(sg, a) || strings.Contains(a, sg) {
			return trimmed
		}
	}
	for _, raw := range parts {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" && fuzzyArtistMatch(a, trimmed) {
			return trimmed
		}
	}
	return query
}

func isLXVariantSong(s lxSongInfo) bool {
	name := lxNormalize(stringField(s, "name"))
	for _, marker := range lxVariantMarkers {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

// filterLXSongsBySinger 用于"XX的歌"：
// 1) 优先精确/子串匹配歌手字段；
// 2) 若无果且 >=2 字，启用 fuzzyArtistMatch（全拼相等或 >=3 字近音尾韵），
//    按频次锁定最高频规范歌手（如纠错后的 "凤凰传奇"）。
// 同名歌曲去重（不同音源/版本常会重复出现），并跳过伴奏/DJ 等非原版。
func filterLXSongsBySinger(artist string, songs []lxSongInfo, limit int) []lxSongInfo {
	a := lxNormalize(artist)
	if a == "" {
		return nil
	}
	collect := func(matchFn func(sg string) bool) []lxSongInfo {
		seen := map[string]bool{}
		out := make([]lxSongInfo, 0, limit)
		for _, s := range songs {
			hit := false
			for _, sg := range lxSplitSingers(stringField(s, "singer")) {
				if matchFn(sg) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
			base := lxBaseName(stringField(s, "name"))
			if isLXVariantSong(s) || base == "" || seen[base] {
				continue
			}
			seen[base] = true
			out = append(out, s)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
		return out
	}

	if out := collect(func(sg string) bool {
		return sg == a || strings.Contains(sg, a) || strings.Contains(a, sg)
	}); len(out) > 0 {
		return out
	}

	if utf8.RuneCountInString(a) < 2 {
		return nil
	}
	freq := map[string]int{}
	order := make([]string, 0, 4)
	for _, s := range songs {
		if isLXVariantSong(s) {
			continue
		}
		for _, sg := range lxSplitSingers(stringField(s, "singer")) {
			if fuzzyArtistMatch(a, sg) {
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
	if bestSinger == "" {
		return nil
	}
	return collect(func(sg string) bool { return sg == bestSinger })
}
