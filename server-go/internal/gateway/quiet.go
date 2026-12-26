package gateway

import (
	"bytes"
	"sync/atomic"
)

// quietScripts lists high-frequency read-only shell probes whose logs are suppressed and counted.
var quietScripts = [][]byte{
	[]byte("player_get_play_status"),
	[]byte("mphelper mute_stat"),
}

var quietCount atomic.Int64

// IsQuietRequest reports whether req is a routine probe that should not flood logs.
func IsQuietRequest(req Request) bool {
	if req.Command != "run_shell" || req.Payload == nil {
		return false
	}
	for _, s := range quietScripts {
		if bytes.Contains(*req.Payload, s) {
			quietCount.Add(1)
			return true
		}
	}
	return false
}

// QuietCount returns the total number of suppressed routine requests.
func QuietCount() int64 { return quietCount.Load() }

// IsQuietScript reports whether script matches one of the quiet probe substrings without incrementing the counter.
func IsQuietScript(script string) bool {
	for _, s := range quietScripts {
		if bytes.Contains([]byte(script), s) {
			return true
		}
	}
	return false
}
