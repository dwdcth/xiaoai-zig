package einoagent

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"
)

const (
	DefaultCompactMaxMsgs  = 14
	DefaultCompactMaxChars = 3500
	defaultKeepRecentMsgs  = 6
)

var entityQuoteRe = regexp.MustCompile(`《[^》]{1,24}》`)

// CompactMessages compresses older conversation turns into a concise "[历史对话摘要]" message
// whenever history exceeds maxMsgs or maxChars, preserving recent turns verbatim and keeping key entities.
func CompactMessages(hist []*schema.Message, maxMsgs, maxChars int) []*schema.Message {
	if len(hist) == 0 {
		return hist
	}
	if maxMsgs <= 0 {
		maxMsgs = DefaultCompactMaxMsgs
	}
	if maxChars <= 0 {
		maxChars = DefaultCompactMaxChars
	}
	totalChars := 0
	for _, m := range hist {
		if m != nil {
			totalChars += utf8.RuneCountInString(m.Content)
		}
	}
	if len(hist) <= maxMsgs && totalChars <= maxChars {
		return hist
	}

	keep := defaultKeepRecentMsgs
	if keep >= len(hist) {
		keep = len(hist) / 2
	}
	if keep < 2 {
		keep = 2
	}
	if keep > len(hist) {
		keep = len(hist)
	}
	split := len(hist) - keep
	older := hist[:split]
	recent := hist[split:]

	summary := buildHistorySummary(older, 600)
	if summary == "" {
		return recent
	}
	out := make([]*schema.Message, 0, len(recent)+1)
	out = append(out, schema.SystemMessage(summary))
	out = append(out, recent...)
	return out
}

func buildHistorySummary(older []*schema.Message, maxRunes int) string {
	var b strings.Builder
	b.WriteString("[历史对话摘要] ")
	entitySeen := map[string]bool{}
	var entities []string
	var bullets []string

	for _, m := range older {
		if m == nil {
			continue
		}
		txt := strings.TrimSpace(strings.ReplaceAll(m.Content, "\n", " "))
		if txt == "" {
			continue
		}
		for _, q := range entityQuoteRe.FindAllString(txt, -1) {
			if !entitySeen[q] {
				entitySeen[q] = true
				entities = append(entities, q)
			}
		}
		roleLabel := "用户"
		if m.Role == schema.Assistant {
			roleLabel = "小智"
		} else if m.Role == schema.System {
			continue
		}
		snippet := trimRunes(txt, 36)
		bullets = append(bullets, roleLabel+":"+snippet)
	}
	if len(bullets) == 0 && len(entities) == 0 {
		return ""
	}
	if len(entities) > 0 {
		b.WriteString("提及实体: ")
		b.WriteString(strings.Join(entities, "、"))
		b.WriteString("；")
	}
	b.WriteString("要点: ")
	if len(bullets) > 8 {
		bullets = bullets[len(bullets)-8:]
	}
	b.WriteString(strings.Join(bullets, " | "))
	return trimRunes(b.String(), maxRunes)
}

func trimRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "…"
}
