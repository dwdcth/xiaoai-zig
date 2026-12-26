package music

import (
	"strings"
	"unicode"

	"github.com/mozillazg/go-pinyin"
)

var pinyinArgs = func() pinyin.Args {
	a := pinyin.NewArgs()
	a.Style = pinyin.Normal
	a.Heteronym = false
	return a
}()

// builtinArtistAliases maps common English/nickname queries to canonical Chinese artist names.
// Users may extend or override entries via MusicConfig.Search.Aliases.
var builtinArtistAliases = map[string]string{
	"jay":     "周杰伦",
	"jaychou": "周杰伦",
	"jj":      "林俊杰",
	"jjlin":   "林俊杰",
	"eason":   "陈奕迅",
	"gem":     "邓紫棋",
	"faye":    "王菲",
	"vae":     "许嵩",
}

// toPinyinAndInitials converts Chinese text to concatenated lowercase full pinyin and initials,
// while preserving ASCII letters and digits in place and stripping punctuation/whitespace.
func toPinyinAndInitials(s string) (full, initials string) {
	if s == "" {
		return "", ""
	}
	var fullB strings.Builder
	var initB strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.Is(unicode.Han, r):
			syls := pinyin.SinglePinyin(r, pinyinArgs)
			if len(syls) > 0 && syls[0] != "" {
				sy := strings.ToLower(syls[0])
				fullB.WriteString(sy)
				initB.WriteByte(sy[0])
			}
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			fullB.WriteRune(r)
			initB.WriteRune(r)
		}
	}
	return fullB.String(), initB.String()
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// expandQueryAliases returns deduplicated lowercase query variants with built-in and custom aliases applied.
func expandQueryAliases(kw string, custom map[string][]string) []string {
	base := strings.ToLower(strings.TrimSpace(kw))
	if base == "" {
		return nil
	}
	seen := map[string]bool{base: true}
	out := []string{base}
	add := func(v string) {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}

	c := compact(base)
	if target, ok := builtinArtistAliases[c]; ok {
		add(target)
	}
	// Support mixed queries like "jay晴天" or "jay qt".
	for alias, target := range builtinArtistAliases {
		if strings.HasPrefix(c, alias) && len(c) > len(alias) {
			rest := strings.TrimSpace(strings.TrimPrefix(base, alias))
			if rest != "" {
				add(target + " " + rest)
			}
			add(target + strings.TrimPrefix(c, alias))
		} else if strings.HasSuffix(c, alias) && len(c) > len(alias) {
			rest := strings.TrimSpace(strings.TrimSuffix(base, alias))
			if rest != "" {
				add(rest + " " + target)
			}
			add(strings.TrimSuffix(c, alias) + target)
		}
	}
	for k, vals := range custom {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		if c == compact(lk) {
			for _, v := range vals {
				add(v)
			}
		} else {
			for _, v := range vals {
				if c == compact(v) {
					add(lk)
					break
				}
			}
		}
	}
	return out
}

// runeEditDistance computes the Levenshtein distance between two rune slices.
func runeEditDistance(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	cur := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		cur[0] = i
		for j := 1; j <= lb; j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			del := prev[j] + 1
			ins := cur[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[lb]
}
