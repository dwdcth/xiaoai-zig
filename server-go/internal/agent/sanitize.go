package agent

import (
	"regexp"
	"strings"
)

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
