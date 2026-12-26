package provider

import (
	"bufio"
	"fmt"
)

// maxSSELineBytes bounds a single SSE line to prevent unbounded memory growth on malformed streams.
const maxSSELineBytes = 1 << 20 // 1 MiB

// readSSELine reads one line (up to and including '\n', or EOF) enforcing maxBytes.
func readSSELine(r *bufio.Reader, maxBytes int) (string, error) {
	if maxBytes <= 0 {
		maxBytes = maxSSELineBytes
	}
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return "", fmt.Errorf("sse line exceeds %d bytes limit", maxBytes)
		}
		if err == bufio.ErrBufferFull {
			buf = append(buf, frag...)
			continue
		}
		if len(buf) == 0 {
			return string(frag), err
		}
		buf = append(buf, frag...)
		return string(buf), err
	}
}
