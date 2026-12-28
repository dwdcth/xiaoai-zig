package music

import "testing"

func TestRankLXGroupsPrefersFuzzyFullMatchOverShortSubstring(t *testing.T) {
	tx := []lxSongInfo{
		{"name": "神奇校车 阅读版 解密岩石", "singer": "鱼儿0妈妈", "source": "tx"},
		{"name": "神奇校车 01 疯狂的树叶旅行（一）", "singer": "严选故事馆", "source": "tx"},
	}
	wy := []lxSongInfo{
		{"name": "神奇", "singer": "孙燕姿", "source": "wy"},
		{"name": "你的世界之外", "singer": "次仁桑珠", "source": "wy"},
	}
	kw := []lxSongInfo{
		{"name": "神奇校车（1）上集-气候大挑战", "singer": "米粒妈英文绘本频道", "source": "kw"},
		{"name": "神奇校车 阅读版 解密岩石 (上)", "singer": "鱼儿0妈妈", "source": "kw"},
	}

	// 1. Exact user intent (without extra middle tag "阅读版").
	rankedExact := rankLXGroups("神奇校车解密岩石", [][]lxSongInfo{tx, wy, kw})
	if got := stringField(rankedExact[0], "name"); got != "神奇校车 阅读版 解密岩石" {
		t.Fatalf("exact query ranked %q first, want 神奇校车 阅读版 解密岩石", got)
	}

	// 2. Real ASR 1-char typo ("解易" instead of "解密") even when tx returns empty.
	rankedTypo := rankLXGroups("神奇校车解易岩石", [][]lxSongInfo{nil, wy, kw})
	if got := stringField(rankedTypo[0], "name"); got != "神奇校车 阅读版 解密岩石 (上)" {
		t.Fatalf("typo query ranked %q first, want 神奇校车 阅读版 解密岩石 (上)", got)
	}

	// 3. Normal exact song + singer query still prioritizes exact match over variants.
	rankedSong := rankLXGroups("周杰伦晴天", [][]lxSongInfo{
		{
			{"name": "晴天 (Live)", "singer": "周杰伦", "source": "tx"},
			{"name": "晴天", "singer": "周杰伦", "source": "tx"},
		},
	})
	if got := stringField(rankedSong[0], "name"); got != "晴天" {
		t.Fatalf("exact song query ranked %q first, want 晴天", got)
	}

	// 4. Short 2-char song title should not trigger fuzzy false matches.
	if s1, s2 := scoreLXCandidate("晴天", "晴天", "周杰伦", 0), scoreLXCandidate("晴天", "雨天", "周杰伦", 0); s1 <= s2 || s2 != 0 {
		t.Fatalf("short 2-char scores unexpected: exact=%d nonmatch=%d", s1, s2)
	}
}
