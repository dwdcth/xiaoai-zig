package music

import "testing"

func TestLXFileExtensionPrefersURLFormatOverQuality(t *testing.T) {
	cases := []struct {
		name  string
		track *LXTrack
		want  string
	}{
		{
			name:  "kuwo aac path with 128k quality",
			track: &LXTrack{Quality: "128k", URL: "http://car-bj.kuwo.cn/abc/3940930688.aac?bitrate$100&format$aac"},
			want:  ".aac",
		},
		{
			name:  "kuwo format dollar query without path ext",
			track: &LXTrack{Quality: "128k", URL: "http://car-bj.kuwo.cn/stream?bitrate$100&format$flac&user$0"},
			want:  ".flac",
		},
		{
			name:  "standard format query param",
			track: &LXTrack{Quality: "128k", URL: "http://example.com/audio?format=m4a"},
			want:  ".m4a",
		},
		{
			name:  "fallback to quality flac",
			track: &LXTrack{Quality: "flac", URL: "http://example.com/play/123"},
			want:  ".flac",
		},
		{
			name:  "fallback to quality 128k mp3",
			track: &LXTrack{Quality: "128k", URL: "http://example.com/play/123"},
			want:  ".mp3",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lxFileExtension(tc.track); got != tc.want {
				t.Fatalf("lxFileExtension()=%q, want %q", got, tc.want)
			}
		})
	}
}
