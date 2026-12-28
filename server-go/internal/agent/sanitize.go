package agent

import (
	"regexp"
	"strings"
)

var (
	thinkOpenTags  = []string{"<think>", "<thinking>", "<tool_call>", "<minimax:tool_call>"}
	thinkCloseTags = []string{"</think>", "</thinking>", "</tool_call>", "</minimax:tool_call>"}
	inlineTagRe    = regexp.MustCompile(`(?s)\[Tool Call:.*?\]|\[当前时间：[^\]]*\]|\[说话人 [^\]]* 的长期记忆\]`)
)

// StreamSanitizer strips <think>...</think>, <thinking>...</thinking>, <tool_call>...</tool_call>,
// <minimax:tool_call>...</minimax:tool_call>, and echoed bracketed meta tags incrementally across SSE chunks.
type StreamSanitizer struct {
	buf            string
	inHidden       bool
	closeTag       string
	emittedVisible bool
}

// Feed processes an incremental token delta and returns the safe visible text ready to emit.
func (s *StreamSanitizer) Feed(delta string) string {
	if delta == "" {
		return ""
	}
	s.buf += delta
	var out strings.Builder
	writeVisible := func(seg string) {
		if seg == "" {
			return
		}
		clean := cleanBracketNoise(seg)
		if strings.TrimSpace(clean) != "" {
			s.emittedVisible = true
		}
		out.WriteString(clean)
	}

	for len(s.buf) > 0 {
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

		// Find earliest opening OR orphan closing tag.
		bestIdx := -1
		bestLen := 0
		bestIsClose := false
		bestOpenIdx := -1
		bestCloseTag := ""
		for i, tag := range thinkOpenTags {
			if idx := strings.Index(s.buf, tag); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
				bestIdx = idx
				bestLen = len(tag)
				bestIsClose = false
				bestOpenIdx = i
			}
		}
		for _, tag := range thinkCloseTags {
			if idx := strings.Index(s.buf, tag); idx >= 0 && (bestIdx < 0 || idx < bestIdx) {
				bestIdx = idx
				bestLen = len(tag)
				bestIsClose = true
				bestCloseTag = tag
			}
		}
		if bestIdx >= 0 {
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

		writeVisible(s.buf)
		s.buf = ""
	}

	return out.String()
}

// Flush emits any remaining non-hidden text at end of stream.
func (s *StreamSanitizer) Flush() string {
	if s.inHidden {
		s.buf = ""
		s.inHidden = false
		s.closeTag = ""
		return ""
	}
	rem := s.buf
	s.buf = ""
	clean := cleanBracketNoise(rem)
	if strings.TrimSpace(clean) != "" {
		s.emittedVisible = true
	}
	return clean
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
