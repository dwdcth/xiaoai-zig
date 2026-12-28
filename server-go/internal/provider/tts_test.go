package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenAIPCMTTSRealignsOddReads(t *testing.T) {
	// 5001 raw bytes (2500 full S16 samples + 1 trailing stray byte), streamed in odd slices.
	raw := make([]byte, 5001)
	for i := range raw {
		raw[i] = byte(i % 251)
	}

	var gotReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "application/octet-stream")
		flusher, _ := w.(http.Flusher)
		for off := 0; off < len(raw); {
			step := 333
			if off+step > len(raw) {
				step = len(raw) - off
			}
			_, _ = w.Write(raw[off : off+step])
			if flusher != nil {
				flusher.Flush()
			}
			off += step
		}
	}))
	defer srv.Close()

	tts := &OpenAIPCMTTS{
		Endpoint:   srv.URL + "/v1/audio/speech",
		Model:      "kokoro-zh",
		Voice:      "zf_xiaoxiao",
		HTTPClient: srv.Client(),
	}

	var assembled bytes.Buffer
	var chunks int
	err := tts.Synthesize24k(context.Background(), "你好", func(chunk []byte) error {
		if len(chunk)%2 != 0 {
			t.Fatalf("emitted odd-length PCM chunk: %d", len(chunk))
		}
		if len(chunk) > 1920 {
			t.Fatalf("chunk exceeds 1920 bytes: %d", len(chunk))
		}
		chunks++
		assembled.Write(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("Synthesize24k: %v", err)
	}
	if chunks == 0 {
		t.Fatal("expected at least 1 PCM chunk")
	}
	if !bytes.Equal(assembled.Bytes(), raw[:5000]) {
		t.Fatalf("assembled PCM mismatch: got %d bytes, want 5000", assembled.Len())
	}
	if gotReq["response_format"] != "pcm" || gotReq["input"] != "你好" {
		t.Fatalf("unexpected request body: %+v", gotReq)
	}
}

func TestOpenAIPCMTTSStripsWAVHeader(t *testing.T) {
	pcm := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
	// Build 44B RIFF/WAVE header (mimicking audio.cpp response_format="pcm" output).
	wav := make([]byte, 44+len(pcm))
	copy(wav[0:4], "RIFF")
	copy(wav[8:16], "WAVEfmt ")
	wav[16] = 16
	wav[20] = 1
	wav[22] = 1
	copy(wav[36:40], "data")
	wav[40] = byte(len(pcm))
	copy(wav[44:], pcm)

	var gotLang any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotLang = req["language"]
		// Split right inside the header to exercise multi-read buffering.
		_, _ = w.Write(wav[:10])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		_, _ = w.Write(wav[10:])
	}))
	defer srv.Close()

	tts := &OpenAIPCMTTS{
		Endpoint:   srv.URL + "/v1/audio/speech",
		Model:      "kokoro",
		Voice:      "zf_xiaobei",
		Language:   "zh",
		HTTPClient: srv.Client(),
	}
	var out bytes.Buffer
	if err := tts.Synthesize24k(context.Background(), "测试", func(chunk []byte) error {
		out.Write(chunk)
		return nil
	}); err != nil {
		t.Fatalf("Synthesize24k: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcm) {
		t.Fatalf("expected WAV header stripped, got %x want %x", out.Bytes(), pcm)
	}
	if gotLang != "zh" {
		t.Fatalf("expected language=zh in request body, got %v", gotLang)
	}
}

func TestOpenAIPCMTTSTrimSilencePreservesMidPause(t *testing.T) {
	chunkBytes := 1920
	loud := make([]byte, chunkBytes)
	for i := 0; i < chunkBytes; i += 2 {
		loud[i] = 0xE8 // 1000 little-endian = 0x03E8
		loud[i+1] = 0x03
	}
	silent := make([]byte, chunkBytes)
	// 5 lead silent + 1 loud + 2 mid silent + 1 loud + 8 tail silent = 17 chunks.
	// Expected: 1 lead pad + 1 loud + 2 mid silent + 1 loud + 3 tail pad = 8 chunks.
	var payload []byte
	for i := 0; i < 5; i++ {
		payload = append(payload, silent...)
	}
	payload = append(payload, loud...)
	payload = append(payload, silent...)
	payload = append(payload, silent...)
	payload = append(payload, loud...)
	for i := 0; i < 8; i++ {
		payload = append(payload, silent...)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	tts := &OpenAIPCMTTS{
		Endpoint:    srv.URL + "/v1/audio/speech",
		Model:       "kokoro",
		TrimSilence: true,
		HTTPClient:  srv.Client(),
	}
	var chunks [][]byte
	if err := tts.Synthesize24k(context.Background(), "你好", func(c []byte) error {
		chunks = append(chunks, c)
		return nil
	}); err != nil {
		t.Fatalf("Synthesize24k: %v", err)
	}
	if len(chunks) != 8 {
		t.Fatalf("expected 8 trimmed chunks (1 lead + 1 speech + 2 mid + 1 speech + 3 tail), got %d", len(chunks))
	}
	if !isSilentChunkS16(chunks[0]) || isSilentChunkS16(chunks[1]) || !isSilentChunkS16(chunks[2]) || !isSilentChunkS16(chunks[3]) || isSilentChunkS16(chunks[4]) {
		t.Fatalf("unexpected silence/speech pattern in first 5 chunks")
	}
}
