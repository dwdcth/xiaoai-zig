package music

import (
	"bytes"
	"encoding/json"
	"log"
	"regexp"
	"strconv"
	"strings"
)

// trimPunctuationCutset 首尾要去除的标点集合。
// 注意：strings.Trim 是按 rune 比对的，所以中英文（多字节）标点都能命中。
// 之前的实现用 `rune(s[0]) == p`，对中文标点（UTF-8 3 字节）永远不匹配，导致
// `Normalize("，停止")` 仍然返回 "，停止"，命令命中率受影响。
const trimPunctuationCutset = "：:，,。！？!? \t\r\n"

// Normalize 文本规范化：去除首尾空白与中英文标点。
func Normalize(s string) string {
	return strings.Trim(s, trimPunctuationCutset)
}

var matchNoiseReplacer = strings.NewReplacer(
	" ", "",
	"《", "", "》", "",
	"“", "", "”", "",
	"「", "", "」", "",
	"\"", "",
)

// NormalizedForMatch 用于匹配的规范化：去除空格及书名号/引号（如 Qwen3-ASR 输出的《》）
func NormalizedForMatch(s string) string {
	return matchNoiseReplacer.Replace(Normalize(s))
}

// instructionEventData 兼容 Go client {Type:"NewLine", Line:"..."} 与 Rust client {NewLine:"..."}
type instructionEventData struct {
	Type    string `json:"Type"`
	Line    string `json:"Line"`
	NewLine string `json:"NewLine"`
}

// instructionLogLine instruction.log 单行结构
type instructionLogLine struct {
	Header struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"header"`
	Payload struct {
		IsFinal bool `json:"is_final"`
		Results []struct {
			Text string `json:"text"`
		} `json:"results"`
	} `json:"payload"`
}

// ParseInstructionUserText 从 instruction 事件中提取用户最终语音文本
// 兼容三种事件载荷：
//   - Go client 对象： {"Type":"NewLine","Line":"..."} / {"Type":"NewFile"}
//   - Rust client 对象： {"NewLine":"..."}
//   - Rust client 字符串字面量： "NewFile"（serde externally-tagged 的 unit 变体）
func ParseInstructionUserText(data *json.RawMessage) string {
	if data == nil {
		return ""
	}
	raw := bytes.TrimSpace(*data)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	// Rust client 的 unit 变体（如 "NewFile"）会序列化为 JSON 字符串，
	// 不是 NewLine，直接跳过，不报警。
	if raw[0] == '"' {
		return ""
	}
	var ev instructionEventData
	if err := json.Unmarshal(raw, &ev); err != nil {
		log.Printf("⚠️ [music/parse] instruction event 外层 JSON 解析失败: %v (data=%s)", err, string(raw))
		return ""
	}
	line := ev.Line
	if line == "" {
		line = ev.NewLine
	}
	if line == "" {
		// NewFile 事件等非 NewLine 类型，正常跳过，不打 log
		return ""
	}
	var msg instructionLogLine
	if err := json.NewDecoder(strings.NewReader(line)).Decode(&msg); err != nil {
		log.Printf("⚠️ [music/parse] instruction line JSON 解析失败: %v (line=%q)", err, line)
		return ""
	}
	if !strings.EqualFold(msg.Header.Namespace, "SpeechRecognizer") ||
		!strings.EqualFold(msg.Header.Name, "RecognizeResult") {
		// 非语音识别结果（如 NLP 等），跳过不报警
		return ""
	}
	if !msg.Payload.IsFinal || len(msg.Payload.Results) == 0 {
		// 中间结果，跳过不报警
		return ""
	}
	return strings.TrimSpace(msg.Payload.Results[0].Text)
}

// PlayIntent 播放意图：系列名 + 集数（0 表示未指定或从第 1 集开始）
type PlayIntent struct {
	SeriesName string // 系列名/关键词，如「西游记」「许嵩」
	Episode    int    // 集数，0 表示未指定
	IsStory    bool   // 用户是否显式说了"故事"/"有声书"类资源词（如"播放故事西游记"）
	// 为 true 时强制走 SearchEpisode（按集排序）分支，不再依赖 stories 配置里
	// 系列名/别名的精确匹配，从而支持"播放故事"、"播放有声书"这类独立触发词，
	// 避免和普通"播放音乐"混在一起。
}

// StoryContextCommand 默认故事上下文命令。
// 用于"默认故事是三国演义第一季"、"默认故事是什么"等口令。
type StoryContextCommand struct {
	Set        bool
	Clear      bool
	Query      bool
	SeriesName string
}

// setDefaultStoryRegex 解析"设置默认故事"类命令（基于去空格后的文本匹配）。
// 支持示例：
// - 默认故事是三国演义第一季
// - 默认故事设为三国演义第一季
// - 设置默认故事三国演义第一季
// - 把默认故事设为三国演义第一季
var setDefaultStoryRegex = regexp.MustCompile(`^(?:设置)?默认故事(?:是|为|设为)?(.+)$|^把默认故事设为(.+)$`)

var queryDefaultStoryKeywords = []string{"默认故事是什么", "当前默认故事是什么", "默认故事", "当前默认故事"}
var clearDefaultStoryKeywords = []string{"清除默认故事", "取消默认故事", "删除默认故事", "重置默认故事"}

// episodeRegex 仅匹配带显式集数标记（集/回）的表达：第11集、11集、第11回、水浒传第20集、
// 第六集、第二十三集 等。集数部分同时兼容阿拉伯数字与中文数字——小爱 ASR 对个位数经常
// 转写成中文数字（"第六集"）而不是"第6集"，之前只认 \d+ 会导致这类指令 episode 恒为 0。
//
// 这里有意去掉了"裸数字"的兼容。之前的正则把 `集|回` 设成可选，会把"播放周杰伦88"
// 解析为 series="周杰伦" episode=88，触发 SearchEpisode 走故事检索分支，普通歌手名带
// 数字的关键词全部失配。如果用户明确想播某集，加上"集"/"回"即可。
// episodeRegex 兼容显式集数标记：集/回/首/讲/章（如 第11集、第一集、神奇校车，第一讲）。
var episodeRegex = regexp.MustCompile(`(?:第)?([0-9零〇一二三四五六七八九十百千两]+)[集回首讲章]`)

// artistIntentRegex 识别"XX的歌"：周杰伦的歌、周杰伦的歌曲、歌手周杰伦的音乐、一些周杰伦的歌吧。
// 只认"歌/歌曲/音乐"，"XX的故事"之类不会误命中。
var artistIntentRegex = regexp.MustCompile(`^(?:一些|几首|一首|点|些)?(?:歌手)?(.+?)的(?:歌曲|歌|音乐|作品)(?:吧|呀|啊)?$`)

// ParseArtistIntent 从播放关键词里解析"XX的歌"，返回歌手名。
func ParseArtistIntent(keyword string) (string, bool) {
	cleaned, isStory := NormalizePlayKeyword(keyword)
	if isStory {
		return "", false
	}
	m := artistIntentRegex.FindStringSubmatch(NormalizedForMatch(cleaned))
	if len(m) < 2 {
		return "", false
	}
	artist := Normalize(m[1])
	if artist == "" || artist == "我" || artist == "我收藏" || artist == "收藏" {
		return "", false
	}
	return artist, true
}

// episodeVerbPrefixes 切集/选集动词前缀（按长度降序，避免短前缀抢先匹配）。
var episodeVerbPrefixes = []string{"切换到", "播放", "切到", "换到", "跳到", "播", "放", "听", "换", "选"}

// ExtractEpisodeSelectKeyword 识别带切集动词前缀的选集指令（如「切到第一集」「换到第一集」
// 「听第一集」「跳到第二集」「选第一集」）。仅在去掉前缀后明确含集数（Episode>0）时命中。
func ExtractEpisodeSelectKeyword(text string) (string, bool) {
	norm := NormalizedForMatch(text)
	if norm == "" {
		return "", false
	}
	for _, prefix := range episodeVerbPrefixes {
		if strings.HasPrefix(norm, prefix) {
			rest := Normalize(strings.TrimSpace(strings.TrimPrefix(norm, prefix)))
			if rest == "" {
				continue
			}
			intent := ParsePlayIntent(rest)
			if intent.Episode > 0 {
				return rest, true
			}
		}
	}
	return "", false
}

var (
	inferSeriesExplicitRe = regexp.MustCompile(`第\s*[0-9零〇一二两三四五六七八九十百千]+\s*[集话期讲章回]`)
	inferSeriesBracketRe  = regexp.MustCompile(`[\(（\[【]\s*(?:[0-9]+|[一二两三四五六七八九十百千]+)\s*[\)）\]】]`)
	inferSeriesSepNumRe   = regexp.MustCompile(`[\s\-_]+[0-9]{1,4}(?:\s|$|[-_（(\[【])`)
)

// inferSeriesFromTitle 从曲目标题（如「神奇校车（2）上集-在人体中游览」或「神奇校车 第1集」）
// 提取前导系列名；不含分集特征时返回空串。
func inferSeriesFromTitle(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	cut := -1
	for _, re := range []*regexp.Regexp{inferSeriesExplicitRe, inferSeriesBracketRe, inferSeriesSepNumRe} {
		if loc := re.FindStringIndex(title); loc != nil && (cut == -1 || loc[0] < cut) {
			cut = loc[0]
		}
	}
	if cut <= 0 {
		return ""
	}
	series := strings.Trim(strings.TrimSpace(title[:cut]), " -_·:：，,《》「」\"'")
	return series
}

// ParsePlayIntent 从播放关键词中解析系列名和集数
// 例如：「西游记11集」-> {SeriesName:"西游记", Episode:11}
//
//	「水浒传第5集」-> {SeriesName:"水浒传", Episode:5}
//	「许嵩」-> {SeriesName:"许嵩", Episode:0}
//	「故事三国第一季第48集」-> {SeriesName:"三国第一季", Episode:48, IsStory:true}
func ParsePlayIntent(keyword string) PlayIntent {
	cleaned, isStory := NormalizePlayKeyword(keyword)
	norm := NormalizedForMatch(cleaned)
	if norm == "" {
		return PlayIntent{IsStory: isStory}
	}
	locs := episodeRegex.FindAllStringSubmatchIndex(norm, -1)
	if len(locs) == 0 {
		return PlayIntent{SeriesName: cleaned, Episode: 0, IsStory: isStory}
	}
	last := locs[len(locs)-1]
	epNum := parseEpisodeNumber(norm[last[2]:last[3]])
	seriesPart := strings.TrimSpace(norm[:last[0]])
	return PlayIntent{SeriesName: seriesPart, Episode: epNum, IsStory: isStory}
}

// ParseStoryContextCommand 解析默认故事上下文相关口令。
func ParseStoryContextCommand(text string) StoryContextCommand {
	norm := NormalizedForMatch(text)
	if norm == "" {
		return StoryContextCommand{}
	}
	for _, kw := range clearDefaultStoryKeywords {
		if norm == NormalizedForMatch(kw) {
			return StoryContextCommand{Clear: true}
		}
	}
	for _, kw := range queryDefaultStoryKeywords {
		if norm == NormalizedForMatch(kw) {
			return StoryContextCommand{Query: true}
		}
	}
	m := setDefaultStoryRegex.FindStringSubmatch(norm)
	if len(m) == 0 {
		return StoryContextCommand{}
	}
	series := ""
	if len(m) > 1 {
		series = m[1]
	}
	if series == "" && len(m) > 2 {
		series = m[2]
	}
	series = Normalize(series)
	if series == "" {
		return StoryContextCommand{}
	}
	return StoryContextCommand{Set: true, SeriesName: series}
}

// storyResourcePrefixes 故事类资源词：命中后 IsStory=true，强制走"按集搜索"分支，
// 不再要求 stories 配置里系列名/别名精确匹配才能识别成故事。
// 这样"播放故事xxx"、"播放有声书xxx"就等效于独立的故事触发词，和"播放音乐/播放歌曲"区分开，
// 两者不会因为都以"播放"开头而混在一起。
var storyResourcePrefixes = []string{"故事", "有声书"}

// musicResourcePrefixes 普通音乐资源词：仅用于从关键词里剥离"音乐/歌曲"之类的前缀，不影响 IsStory。
var musicResourcePrefixes = []string{"本地歌曲", "本地音乐", "歌曲", "音乐"}

// NormalizePlayKeyword 剥离"播放"之后关键词里的资源类型前缀词（故事/有声书/音乐/歌曲等），
// 返回清理后的关键词，以及是否命中了故事类前缀。
func NormalizePlayKeyword(keyword string) (string, bool) {
	keyword = Normalize(keyword)
	norm := NormalizedForMatch(keyword)
	for _, prefix := range storyResourcePrefixes {
		prefixNorm := NormalizedForMatch(prefix)
		if prefixNorm != "" && strings.HasPrefix(norm, prefixNorm) {
			if strings.HasPrefix(keyword, prefix) {
				return Normalize(strings.TrimSpace(keyword[len(prefix):])), true
			}
			return Normalize(strings.TrimSpace(strings.TrimPrefix(norm, prefixNorm))), true
		}
	}
	for _, prefix := range musicResourcePrefixes {
		prefixNorm := NormalizedForMatch(prefix)
		if prefixNorm != "" && strings.HasPrefix(norm, prefixNorm) {
			if strings.HasPrefix(keyword, prefix) {
				return Normalize(strings.TrimSpace(keyword[len(prefix):])), false
			}
			return Normalize(strings.TrimSpace(strings.TrimPrefix(norm, prefixNorm))), false
		}
	}
	return keyword, false
}

func parseInt(s string) int {
	var n int
	for _, c := range s {
		if c >= '0' && c <= '9' {
			n = n*10 + int(c-'0')
		}
	}
	return n
}

// IsWhatPlayingQuery 判断是否为“正在播什么歌/谁唱的”查询问句。
// 必须在 classifyInstruction 中置于 extractPlayKeyword 之前，避免“播放的是什么的歌”被误截去“播放”搜歌；
// 同时要求包含疑问特征，避免误伤“播放凤凰传奇的歌”或“播放什么歌”等点歌句。
var whatPlayingQueryPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^(?:现在|当前|目前|刚刚|刚才)?(?:正在|在)?(?:播放|播|放|听|唱)的是(?:什么|啥|哪首|哪一首|谁的)(?:的)?(?:歌|歌曲|音乐|故事|名字)?$`),
	regexp.MustCompile(`^(?:这首歌|这首|这个故事)(?:叫什么(?:名字)?|是什么(?:歌)?|是谁唱的)$`),
	regexp.MustCompile(`^谁唱的(?:这首歌)?$`),
	regexp.MustCompile(`^(?:现在|当前)(?:在放|在播|放的|播的)(?:什么|啥)(?:歌|歌曲|故事)?$`),
}

func IsWhatPlayingQuery(normalized string) bool {
	norm := NormalizedForMatch(normalized)
	if norm == "" {
		return false
	}
	norm = strings.TrimRight(norm, "啊呢呀吗吧嘛")
	for _, re := range whatPlayingQueryPatterns {
		if re.MatchString(norm) {
			return true
		}
	}
	return false
}

// parseEpisodeNumber 解析 episodeRegex 捕获组里的集数：优先按阿拉伯数字解析，
// 失败（含中文数字字符）则按中文数字解析。
func parseEpisodeNumber(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	if n, ok := chineseNumeralToInt(s); ok {
		return n
	}
	return 0
}

// chineseDigits / chineseUnits 中文数字转阿拉伯数字用的映射表。
// 支持到"千"位（0~9999），足够覆盖有声书/评书常见的几百集规模（如"第七百二十九集"）。
var chineseDigits = map[rune]int{
	'零': 0, '〇': 0,
	'一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
	'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
}

var chineseUnits = map[rune]int{
	'十': 10, '百': 100, '千': 1000,
}

// chineseNumeralToInt 把中文数字（如"六"、"二十三"、"一百二十"）转换为阿拉伯数字。
// 只处理 0~9999 范围内的组合，够用于集数解析；不支持"万"及以上，也不做复杂的
// 传统读法校验（如"一百零五" vs "一百五"两种写法都能正确解析）。
func chineseNumeralToInt(s string) (int, bool) {
	total := 0
	section := 0
	num := 0
	seenDigit := false
	for _, r := range s {
		if d, ok := chineseDigits[r]; ok {
			num = d
			seenDigit = true
			continue
		}
		if u, ok := chineseUnits[r]; ok {
			if num == 0 {
				num = 1 // "十五" -> 十 单独出现表示 1*10
			}
			section += num * u
			num = 0
			seenDigit = true
			continue
		}
		// 出现无法识别的字符，说明这不是一个纯中文数字串
		return 0, false
	}
	total += section + num
	if !seenDigit {
		return 0, false
	}
	return total, true
}

// VolumeCommand represents a parsed speaker volume adjustment or absolute set directive.
type VolumeCommand struct {
	Set   bool
	Value int // 0..100 when Set is true
	Delta int // signed step when Set is false
}

var (
	volumeSetRegex  = regexp.MustCompile(`^(?:把|将)?(?:音量|声音)(?:调到|调至|设为|设置为|改成|改为|到|为)?(?:百分之)?([0-9零〇一二三四五六七八九十百]+)%?$`)
	volumeSetTailRe = regexp.MustCompile(`^(?:把|将)?(?:音量|声音)(?:调成|设成)(?:百分之)?([0-9零〇一二三四五六七八九十百]+)%?$`)
	volumeMaxKws    = []string{"最大音量", "音量最大", "声音最大", "音量开到最大", "声音开到最大"}
	volumeMinKws    = []string{"静音", "最小音量", "音量最小", "声音最小", "音量关掉", "关掉声音"}
)

// ParseVolumeCommand parses relative ("大声点"/"音量调小") and absolute ("音量调到50"/"音量设为八十"/"静音") volume commands.
func ParseVolumeCommand(text string, step int, upKws, downKws []string) (VolumeCommand, bool) {
	if step <= 0 {
		step = 10
	}
	norm := NormalizedForMatch(text)
	if norm == "" {
		return VolumeCommand{}, false
	}
	for _, kw := range upKws {
		if norm == NormalizedForMatch(kw) {
			return VolumeCommand{Delta: step}, true
		}
	}
	for _, kw := range downKws {
		if norm == NormalizedForMatch(kw) {
			return VolumeCommand{Delta: -step}, true
		}
	}
	for _, kw := range volumeMaxKws {
		if norm == NormalizedForMatch(kw) {
			return VolumeCommand{Set: true, Value: 100}, true
		}
	}
	for _, kw := range volumeMinKws {
		if norm == NormalizedForMatch(kw) {
			return VolumeCommand{Set: true, Value: 0}, true
		}
	}
	for _, re := range []*regexp.Regexp{volumeSetRegex, volumeSetTailRe} {
		if m := re.FindStringSubmatch(norm); len(m) >= 2 {
			val := parseEpisodeNumber(m[1])
			if val < 0 {
				val = 0
			}
			if val > 100 {
				val = 100
			}
			return VolumeCommand{Set: true, Value: val}, true
		}
	}
	return VolumeCommand{}, false
}

// FolderPlayCommand represents a parsed request to shuffle-play an entire music folder.
type FolderPlayCommand struct {
	Matched bool
	Folder  string // empty means play all local folders
}

var (
	folderPlayNamedRe1 = regexp.MustCompile(`^播放(?:文件夹|目录)(.+?)(?:(?:里的|中的|的)(?:音乐|歌曲|歌)?|(?:音乐|歌曲))$`)
	folderPlayNamedRe2 = regexp.MustCompile(`^播放(?:文件夹|目录)(.+)$`)
	folderPlayNamedRe3 = regexp.MustCompile(`^播放(.+?)(?:文件夹|目录)(?:(?:里的|中的|的)(?:音乐|歌曲|歌)?|(?:音乐|歌曲))?$`)
)

// ParseFolderPlayCommand parses utterances like "播放文件夹里的音乐" or "播放周杰伦文件夹里的音乐".
func ParseFolderPlayCommand(text string, exactKws []string) FolderPlayCommand {
	norm := NormalizedForMatch(text)
	if norm == "" {
		return FolderPlayCommand{}
	}
	for _, kw := range exactKws {
		if norm == NormalizedForMatch(kw) {
			return FolderPlayCommand{Matched: true}
		}
	}
	for _, re := range []*regexp.Regexp{folderPlayNamedRe1, folderPlayNamedRe2, folderPlayNamedRe3} {
		if m := re.FindStringSubmatch(norm); len(m) >= 2 {
			folder := Normalize(m[1])
			switch folder {
			case "", "里", "中", "的", "全部", "本地":
				folder = ""
			}
			return FolderPlayCommand{Matched: true, Folder: folder}
		}
	}
	return FolderPlayCommand{}
}
