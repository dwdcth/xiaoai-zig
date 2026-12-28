package provider

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// PCMStreamTTS synthesizes text into raw 24kHz mono S16_LE PCM chunks (40ms = 1920B/chunk).
type PCMStreamTTS interface {
	Synthesize24k(ctx context.Context, text string, onPCM func(chunk []byte) error) error
}

// OpenAIPCMTTS streams raw 24kHz mono S16_LE PCM from an OpenAI-compatible /v1/audio/speech endpoint.
// Automatically strips RIFF/WAVE headers when servers (e.g. audio.cpp) wrap response_format="pcm" in WAV.
type OpenAIPCMTTS struct {
	Endpoint    string // e.g. http://127.0.0.1:18091/v1/audio/speech
	Model       string // e.g. "kokoro"
	Voice       string // e.g. "zf_xiaobei"
	Language    string // e.g. "zh"
	APIKey      string
	TrimSilence bool // trims leading/trailing silence (keeps 40ms lead, 120ms tail; preserves mid-sentence pauses)
	HTTPClient  *http.Client
}

const (
	pcmChunkBytes           = 1920 // 40ms @ 24kHz mono S16_LE
	pcmSilencePeakThreshold = 180  // ~-45 dBFS on S16_LE
	pcmSilenceTailChunks    = 3    // 3 * 40ms = 120ms trailing pad
)

func isSilentChunkS16(chunk []byte) bool {
	for i := 0; i+1 < len(chunk); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(chunk[i : i+2])))
		if v < 0 {
			v = -v
		}
		if v >= pcmSilencePeakThreshold {
			return false
		}
	}
	return true
}

// findWAVDataOffset returns the byte offset of the PCM payload inside a RIFF/WAVE header.
// Returns (offset, true) when found, (0, false) when more header bytes are needed, or (-1, true) if not a WAV.
func findWAVDataOffset(buf []byte) (int, bool) {
	if len(buf) < 4 {
		return 0, false
	}
	if string(buf[:4]) != "RIFF" {
		return -1, true
	}
	if len(buf) < 12 {
		return 0, false
	}
	if string(buf[8:12]) != "WAVE" {
		return -1, true
	}
	off := 12
	for off+8 <= len(buf) {
		id := string(buf[off : off+4])
		size := int(binary.LittleEndian.Uint32(buf[off+4 : off+8]))
		if id == "data" {
			return off + 8, true
		}
		if size < 0 {
			return -1, true
		}
		next := off + 8 + size + (size & 1)
		if next <= off {
			return -1, true
		}
		off = next
	}
	if len(buf) > 4096 {
		return -1, true
	}
	return 0, false
}

// Synthesize24k posts text with response_format="pcm" and emits 2-byte sample-aligned chunks up to 1920 bytes.
func (t *OpenAIPCMTTS) Synthesize24k(ctx context.Context, text string, onPCM func([]byte) error) error {
	if t == nil || t.Endpoint == "" {
		return fmt.Errorf("pcm tts endpoint is empty")
	}
	client := t.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	body, err := json.Marshal(struct {
		Model          string `json:"model"`
		Input          string `json:"input"`
		Voice          string `json:"voice,omitempty"`
		Language       string `json:"language,omitempty"`
		ResponseFormat string `json:"response_format"`
	}{
		Model:          t.Model,
		Input:          text,
		Voice:          t.Voice,
		Language:       t.Language,
		ResponseFormat: "pcm",
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("tts status=%d: %s", resp.StatusCode, string(msg))
	}

	var carry []byte
	seenSpeech := false
	var prevSilent []byte
	var pendingSilence [][]byte
	forwardChunk := func(chunk []byte) error {
		if !t.TrimSilence {
			return onPCM(chunk)
		}
		if isSilentChunkS16(chunk) {
			if !seenSpeech {
				// Keep the single chunk immediately preceding speech onset (40ms pad).
				prevSilent = chunk
				return nil
			}
			pendingSilence = append(pendingSilence, chunk)
			return nil
		}
		if !seenSpeech {
			seenSpeech = true
			if len(prevSilent) > 0 {
				if err := onPCM(prevSilent); err != nil {
					return err
				}
				prevSilent = nil
			}
		} else if len(pendingSilence) > 0 {
			for _, sc := range pendingSilence {
				if err := onPCM(sc); err != nil {
					return err
				}
			}
			pendingSilence = pendingSilence[:0]
		}
		return onPCM(chunk)
	}
	flushTail := func() error {
		if len(carry) >= 2 {
			even := (len(carry) / 2) * 2
			chunk := make([]byte, even)
			copy(chunk, carry[:even])
			carry = nil
			if err := forwardChunk(chunk); err != nil {
				return err
			}
		}
		if !t.TrimSilence || !seenSpeech || len(pendingSilence) == 0 {
			return nil
		}
		limit := pcmSilenceTailChunks
		if len(pendingSilence) < limit {
			limit = len(pendingSilence)
		}
		for i := 0; i < limit; i++ {
			if err := onPCM(pendingSilence[i]); err != nil {
				return err
			}
		}
		return nil
	}
	emitAligned := func(data []byte) error {
		if len(data) == 0 {
			return nil
		}
		carry = append(carry, data...)
		for len(carry) >= pcmChunkBytes {
			chunk := make([]byte, pcmChunkBytes)
			copy(chunk, carry[:pcmChunkBytes])
			carry = carry[pcmChunkBytes:]
			if err := forwardChunk(chunk); err != nil {
				return err
			}
		}
		return nil
	}

	headerDone := false
	var headBuf []byte
	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			data := buf[:n]
			if !headerDone {
				headBuf = append(headBuf, data...)
				off, decided := findWAVDataOffset(headBuf)
				if !decided {
					if rerr == io.EOF {
						if err := emitAligned(headBuf); err != nil {
							return err
						}
						return flushTail()
					}
					if rerr != nil {
						return rerr
					}
					continue
				}
				headerDone = true
				if off > 0 {
					data = headBuf[off:]
				} else {
					data = headBuf
				}
				headBuf = nil
			}
			if err := emitAligned(data); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			if !headerDone && len(headBuf) > 0 {
				if err := emitAligned(headBuf); err != nil {
					return err
				}
			}
			return flushTail()
		}
		if rerr != nil {
			return rerr
		}
	}
}
