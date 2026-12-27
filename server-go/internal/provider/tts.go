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
	Endpoint   string // e.g. http://127.0.0.1:18091/v1/audio/speech
	Model      string // e.g. "kokoro"
	Voice      string // e.g. "zf_xiaobei"
	Language   string // e.g. "zh"
	APIKey     string
	HTTPClient *http.Client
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

	var carryByte byte
	hasCarry := false
	emitAligned := func(data []byte) error {
		if len(data) == 0 {
			return nil
		}
		if hasCarry {
			merged := make([]byte, 1+len(data))
			merged[0] = carryByte
			copy(merged[1:], data)
			data = merged
			hasCarry = false
		}
		even := (len(data) / 2) * 2
		for off := 0; off < even; off += 1920 {
			end := off + 1920
			if end > even {
				end = even
			}
			chunk := make([]byte, end-off)
			copy(chunk, data[off:end])
			if err := onPCM(chunk); err != nil {
				return err
			}
		}
		if len(data) > even {
			carryByte = data[even]
			hasCarry = true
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
						return emitAligned(headBuf)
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
				return emitAligned(headBuf)
			}
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}
