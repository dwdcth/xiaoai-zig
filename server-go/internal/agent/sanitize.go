package agent

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// CoTLeakFallback is spoken when an untagged reasoning monologue is truncated before visible text.
	CoTLeakFallback = "抱歉，我刚才没组织好语言，你可以再说一遍吗？"
	// UngroundedPromiseFallback replaces a fabricated playback promise when no music tool was called.
	UngroundedPromiseFallback = "没听清你想听什么，可以再说一遍吗？"
	// VoiceSystemTailAnchor holds immutable XiaoZhi voice, identity, anti-CoT, and anti-hallucination rules.
	VoiceSystemTailAnchor = "【语音播报规则】你的名字是小智，不要自称小爱；严禁输出任何思考过程、上下文回顾或第三人称分析（如“根据之前的对话历史”“用户之前提到了”“回顾上下文”等），只输出直接对用户说的最终简短答复；始终使用简体中文口语化回复，简短自然（通常2到4句话），严禁输出Markdown符号、表格、代码块、URL链接、XML/HTML标签或Emoji；若没听清用户意思，只用一句简短中文温和请对方再说一遍；用户要求讲笑话或故事时直接开讲，不要先加客套前缀或标题；调用music_*工具时直接发tool_call，不要先输出前置口头客套话；涉及播放、切歌、选集、暂停或继续音乐/故事时，必须实际调用music_*工具，未实际调用工具时严禁口头承诺“好的，我这就给你播放/切到/换到/正在播放…”，即使历史对话刚讨论过某个节目或收到疑似误识别的短词，也只能温和请对方再说一遍。"
)

var (
	ungroundedPlaybackPromiseRe = regexp.MustCompile(`(我(?:这就|马上|现在|立刻)?(?:给|为)你(?:播放?|切(?:到|回|换|过去)|换(?:到|成)|放(?:一?首|个)?)|正在(?:为你|给你)(?:播放?|切(?:到|回|换|过去)|换(?:到|成))|(?:马上|这就)(?:为你|给你)?(?:播放?|切(?:到|回|换|过去)|换(?:到|成))|我给你切过去)`)
	explicitActionPromiseRe     = regexp.MustCompile(`(我(?:这就|马上|现在|立刻)(?:给|为)你(?:播放?|切(?:到|回|换|过去)|换(?:到|成)|放(?:一?首|个)?)|(?:马上|这就)(?:为你|给你)(?:播放?|切(?:到|回|换|过去)|换(?:到|成))|我给你切过去)`)
)

var promiseLeadFillers = []string{"好的", "好呀", "好啊", "好吧", "没问题", "明白了", "明白", "收到", "了解", "可以", "行", "好", "嗯"}
var promiseLeadStarters = []string{"我这就", "我马上", "我现在", "我立刻", "我给", "我为", "这就", "马上", "正在为", "正在给"}

// IsUngroundedPlaybackPromise reports whether s claims playback started/switched without a tool call.
// Pure status statements like "正在播放《月亮之上》" are NOT matched.
func IsUngroundedPlaybackPromise(s string) bool {
	return ungroundedPlaybackPromiseRe.MatchString(s)
}

// IsExplicitPlaybackActionPromise matches only explicit action promises (used when Music LiveState
// or music_now_playing is present so status descriptions are never falsely suppressed).
func IsExplicitPlaybackActionPromise(s string) bool {
	return explicitActionPromiseRe.MatchString(s)
}

// ShouldHoldPromiseCheck holds back only the opening clause when it still could turn into
// an ungrounded playback promise (0ms extra delay for normal replies).
func ShouldHoldPromiseCheck(s string) bool {
	if ungroundedPlaybackPromiseRe.MatchString(s) {
		return true
	}
	if utf8.RuneCountInString(s) >= 36 {
		return false
	}
	for _, r := range s {
		if r == '。' || r == '！' || r == '？' || r == '\n' {
			return false
		}
	}
	rest := strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	if rest == "" {
		return true
	}
	for _, f := range promiseLeadFillers {
		if strings.HasPrefix(rest, f) {
			rest = strings.TrimLeftFunc(rest[len(f):], func(r rune) bool {
				return unicode.IsSpace(r) || unicode.IsPunct(r)
			})
			if rest == "" {
				return true
			}
			break
		}
		if strings.HasPrefix(f, rest) {
			return true
		}
	}
	for _, st := range promiseLeadStarters {
		if strings.HasPrefix(st, rest) || strings.HasPrefix(rest, st) {
			return true
		}
	}
	return false
}

var (
	thinkOpenTags  = []string{"<think>", "<thinking>", "<tool_call>", "<minimax:tool_call>"}
	thinkCloseTags = []string{"</think>", "</thinking>", "</tool_call>", "</minimax:tool_call>"}
	cotLeakMarkers = []string{
		"根据之前的对话历史",
		"回顾上下文：",
		"回顾上下文:",
		"而且用户之前还提到了",
		"由于 musiccontrol",
		"由于music_control",
		"工具调用没有直接返回",
		"工具没有直接返回",
	}
	inlineTagRe = regexp.MustCompile(`(?s)\[Tool Call:.*?\]|\[当前时间：[^\]]*\]|\[说话人 [^\]]* 的长期记忆\]`)
)

// StreamSanitizer strips <think>...</think>, <thinking>...</thinking>, <tool_call>...</tool_call>,
// <minimax:tool_call>...</minimax:tool_call>, echoed bracketed meta tags, and untagged CoT monologue leaks
// incrementally across SSE chunks.
type StreamSanitizer struct {
	buf            string
	inHidden       bool
	closeTag       string
	emittedVisible bool
	cotTripped     bool
}

// CoTTripped reports whether an untagged third-person reasoning monologue was detected and truncated.
func (s *StreamSanitizer) CoTTripped() bool { return s.cotTripped }

// Feed processes an incremental token delta and returns the safe visible text ready to emit.
func (s *StreamSanitizer) Feed(delta string) string {
	if delta == "" || s.cotTripped {
		return ""
	}
	s.buf += delta
	var out strings.Builder
	writeVisible := func(seg string) {
		if seg == "" || s.cotTripped {
			return
		}
		clean := cleanBracketNoise(seg)
		if idx := cotMarkerIdx(clean); idx >= 0 {
			prefix := clean[:idx]
			if strings.TrimSpace(prefix) != "" {
				s.emittedVisible = true
			}
			out.WriteString(prefix)
			s.cotTripped = true
			s.buf = ""
			return
		}
		if strings.TrimSpace(clean) != "" {
			s.emittedVisible = true
		}
		out.WriteString(clean)
	}

	for len(s.buf) > 0 && !s.cotTripped {
		if s.inHidden {
			idx := strings.Index(s.buf, s.closeTag)
			if idx < 0 {
				// Keep enough tail to match a split closing tag across chunks.
				keep := len(s.closeTag) - 1
				if len(s.buf) > keep {
					s.buf = s.buf[len(s.buf)-keep:]
				}
				break
			}
			s.buf = s.buf[idx+len(s.closeTag):]
			s.inHidden = false
			s.closeTag = ""
			continue
		}

		// Find earliest opening tag, orphan closing tag, or untagged CoT marker.
		bestIdx := -1
		bestLen := 0
		bestIsClose := false
		bestIsCoT := false
		bestOpenIdx := -1
		bestCloseTag := ""
		for i, tag := range thinkOpenTags {
			if idx := strings.Index(s.buf, tag); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
				bestIdx = idx
				bestLen = len(tag)
				bestIsClose = false
				bestIsCoT = false
				bestOpenIdx = i
			}
		}
		for _, tag := range thinkCloseTags {
			if idx := strings.Index(s.buf, tag); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
				bestIdx = idx
				bestLen = len(tag)
				bestIsClose = true
				bestIsCoT = false
				bestCloseTag = tag
			}
		}
		if idx := cotMarkerIdx(s.buf); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
			bestIdx = idx
			bestIsCoT = true
		}
		if bestIdx >= 0 {
			if bestIsCoT {
				writeVisible(s.buf[:bestIdx])
				s.cotTripped = true
				s.buf = ""
				break
			}
			if bestIsClose {
				isThinkClose := bestCloseTag == "</think>" || bestCloseTag == "</thinking>"
				if isThinkClose && !s.emittedVisible {
					// Headless reasoning emitted before an orphan </think>: discard everything before it.
					out.Reset()
				} else {
					writeVisible(s.buf[:bestIdx])
				}
				s.buf = s.buf[bestIdx+bestLen:]
				continue
			}
			writeVisible(s.buf[:bestIdx])
			s.buf = s.buf[bestIdx+bestLen:]
			s.inHidden = true
			s.closeTag = thinkCloseTags[bestOpenIdx]
			continue
		}

		// Hold back a potential partial opening or closing tag at the end of the buffer.
		if lt := strings.LastIndexByte(s.buf, '<'); lt >= 0 && couldBeTagPrefix(s.buf[lt:]) {
			writeVisible(s.buf[:lt])
			s.buf = s.buf[lt:]
			break
		}

		// Hold back an incomplete bracketed system/tool echo.
		if lb := strings.LastIndexByte(s.buf, '['); lb >= 0 && strings.IndexByte(s.buf[lb:], ']') < 0 && len(s.buf[lb:]) < 64 {
			if strings.HasPrefix("[Tool Call:", s.buf[lb:]) || strings.HasPrefix(s.buf[lb:], "[Tool Call:") ||
				strings.HasPrefix("[当前时间：", s.buf[lb:]) || strings.HasPrefix(s.buf[lb:], "[当前时间：") ||
				strings.HasPrefix("[说话人 ", s.buf[lb:]) || strings.HasPrefix(s.buf[lb:], "[说话人 ") {
				writeVisible(s.buf[:lb])
				s.buf = s.buf[lb:]
				break
			}
		}

		// Hold back a potential split untagged CoT marker at the tail of the buffer.
		if cut := cotPrefixHoldIdx(s.buf); cut >= 0 {
			writeVisible(s.buf[:cut])
			s.buf = s.buf[cut:]
			break
		}

		writeVisible(s.buf)
		s.buf = ""
	}

	return out.String()
}

// Flush emits any remaining non-hidden text at end of stream.
func (s *StreamSanitizer) Flush() string {
	if s.cotTripped {
		s.buf = ""
		return ""
	}
	if s.inHidden {
		s.buf = ""
		s.inHidden = false
		s.closeTag = ""
		return ""
	}
	rem := s.buf
	s.buf = ""
	clean := cleanBracketNoise(rem)
	if idx := cotMarkerIdx(clean); idx >= 0 {
		s.cotTripped = true
		clean = clean[:idx]
	}
	if strings.TrimSpace(clean) != "" {
		s.emittedVisible = true
	}
	return clean
}

func cotMarkerIdx(s string) int {
	best := -1
	for _, m := range cotLeakMarkers {
		if idx := strings.Index(s, m); idx >= 0 && (best < 0 || idx < best) {
			best = idx
		}
	}
	return best
}

func cotPrefixHoldIdx(s string) int {
	best := -1
	for _, m := range cotLeakMarkers {
		maxLen := len(m) - 1
		if maxLen > len(s) {
			maxLen = len(s)
		}
		for l := maxLen; l >= 1; l-- {
			tail := s[len(s)-l:]
			if strings.HasPrefix(m, tail) {
				start := len(s) - l
				if best < 0 || start < best {
					best = start
				}
				break
			}
		}
	}
	return best
}

func couldBeTagPrefix(tail string) bool {
	for _, tag := range thinkOpenTags {
		if strings.HasPrefix(tag, tail) {
			return true
		}
	}
	for _, tag := range thinkCloseTags {
		if strings.HasPrefix(tag, tail) {
			return true
		}
	}
	return false
}

func cleanBracketNoise(s string) string {
	if !strings.ContainsRune(s, '[') {
		return s
	}
	return inlineTagRe.ReplaceAllString(s, "")
}
