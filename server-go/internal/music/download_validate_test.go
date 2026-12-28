package music

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func makeValidRawMP3Bytes(frames int) []byte {
	// MPEG1 Layer III, 128kbps, 44.1kHz, padding=0 -> frame length = 417 bytes.
	const frameLen = 417
	var buf bytes.Buffer
	frame := make([]byte, frameLen)
	frame[0] = 0xFF
	frame[1] = 0xFB
	frame[2] = 0x90
	frame[3] = 0x64
	for i := 0; i < frames; i++ {
		buf.Write(frame)
	}
	return buf.Bytes()
}

func makeID3v2MP3Bytes(id3PayloadLen int, frames int) []byte {
	hdr := []byte{'I', 'D', '3', 3, 0, 0,
		byte((id3PayloadLen >> 21) & 0x7F),
		byte((id3PayloadLen >> 14) & 0x7F),
		byte((id3PayloadLen >> 7) & 0x7F),
		byte(id3PayloadLen & 0x7F),
	}
	var buf bytes.Buffer
	buf.Write(hdr)
	buf.Write(make([]byte, id3PayloadLen))
	buf.Write(makeValidRawMP3Bytes(frames))
	return buf.Bytes()
}

func makeWAVBytes(sampleRate uint32, dataLen uint32) []byte {
	var buf []byte
	byteRate := sampleRate * 2
	buf = append(buf, "RIFF"...)
	buf = binary.LittleEndian.AppendUint32(buf, 36+dataLen)
	buf = append(buf, "WAVE"...)
	buf = append(buf, "fmt "...)
	buf = binary.LittleEndian.AppendUint32(buf, 16)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint32(buf, sampleRate)
	buf = binary.LittleEndian.AppendUint32(buf, byteRate)
	buf = binary.LittleEndian.AppendUint16(buf, 2)
	buf = binary.LittleEndian.AppendUint16(buf, 16)
	buf = append(buf, "data"...)
	buf = binary.LittleEndian.AppendUint32(buf, dataLen)
	buf = append(buf, make([]byte, dataLen)...)
	return buf
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected dir %s empty, found %v", dir, names)
	}
}

func TestLXDownloadRejectsEmptyHTMLJSONAndTruncated(t *testing.T) {
	validMP3 := makeValidRawMP3Bytes(4)

	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "empty 200 body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mpeg")
				w.WriteHeader(http.StatusOK)
			},
		},
		{
			name: "text html content type",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte("<html>error page</html>"))
			},
		},
		{
			name: "application json content type",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"error":"forbidden"}`))
			},
		},
		{
			name: "html disguised as octet-stream",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte(strings.Repeat("<html><body>blocked</body></html>\n", 10)))
			},
		},
		{
			name: "json disguised as octet-stream",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte(`{"code":403,"msg":"` + strings.Repeat("denied", 40) + `"}`))
			},
		},
		{
			name: "truncated content length",
			handler: func(w http.ResponseWriter, r *http.Request) {
				hj, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "no hijack", http.StatusInternalServerError)
					return
				}
				conn, rw, err := hj.Hijack()
				if err != nil {
					return
				}
				_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Type: audio/mpeg\r\nContent-Length: 4096\r\nConnection: close\r\n\r\n")
				_, _ = rw.Write(validMP3[:256])
				_ = rw.Flush()
				_ = conn.Close()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			dir := t.TempDir()
			target := filepath.Join(dir, "bad.mp3")
			client := NewLXClient(&LXConfig{BaseURL: srv.URL, TimeoutSec: 5})
			err := client.Download(context.Background(), &LXTrack{
				Name:   "bad",
				Singer: "tester",
				URL:    "http://example.com/audio.mp3",
			}, target)
			if err == nil {
				t.Fatalf("expected Download error for %s, got nil", tc.name)
			}
			assertDirEmpty(t, dir)
		})
	}
}

func TestLXDownloadAcceptsValidMP3LargeID3AndWAV(t *testing.T) {
	largeID3MP3 := makeID3v2MP3Bytes(70*1024, 16)
	cases := []struct {
		name     string
		filename string
		payload  []byte
		checkDur bool
	}{
		{
			name:     "raw mp3",
			filename: "raw.mp3",
			payload:  makeValidRawMP3Bytes(16),
			checkDur: true,
		},
		{
			name:     "id3v2 larger than 64KB + mp3",
			filename: "large-id3.mp3",
			payload:  largeID3MP3,
			checkDur: true,
		},
		{
			name:     "wav",
			filename: "tone.wav",
			payload:  makeWAVBytes(16000, 16000*2),
			checkDur: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mpeg")
				_, _ = w.Write(tc.payload)
			}))
			defer srv.Close()

			dir := t.TempDir()
			target := filepath.Join(dir, tc.filename)
			client := NewLXClient(&LXConfig{BaseURL: srv.URL, TimeoutSec: 5})
			err := client.Download(context.Background(), &LXTrack{
				Name:   tc.name,
				Singer: "tester",
				URL:    "http://example.com/" + tc.filename,
			}, target)
			if err != nil {
				t.Fatalf("Download(%s) failed: %v", tc.name, err)
			}
			if err := validateAudioFile(target); err != nil {
				t.Fatalf("validateAudioFile(%s) failed: %v", tc.filename, err)
			}
			if tc.checkDur {
				info, err := os.Stat(target)
				if err != nil {
					t.Fatal(err)
				}
				dur, err := probeAudioDuration(target, info.Size())
				if err != nil || dur <= 0 {
					t.Fatalf("probeAudioDuration(%s) = (%v, %v), want > 0", tc.filename, dur, err)
				}
			}
		})
	}
}

func TestDownloadLXTrackReplacesZeroByteAndReusesValid(t *testing.T) {
	validMP3 := makeValidRawMP3Bytes(16)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(validMP3)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 18994, BaseURL: "http://127.0.0.1:18994"},
		LX: LXConfig{
			Enabled:     true,
			BaseURL:     srv.URL,
			Download:    true,
			DownloadDir: dir,
			TimeoutSec:  5,
		},
	}
	cfg.ApplyDefaults()
	m := New(cfg)
	track := &LXTrack{
		Name:    "测试歌曲",
		Singer:  "歌手",
		Quality: "128k",
		URL:     "http://example.com/song.mp3",
	}
	target := filepath.Join(dir, "测试歌曲 - 歌手.mp3")

	// Seed a 0-byte broken cache file -> must be deleted and re-downloaded.
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	item, ok := m.downloadLXTrack(context.Background(), track, track.Name)
	if !ok || item.Path != target || item.URL == "" {
		t.Fatalf("expected re-download to succeed, got item=%+v ok=%v", item, ok)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 download request after replacing 0-byte file, got %d", hits.Load())
	}
	info, err := os.Stat(target)
	if err != nil || info.Size() != int64(len(validMP3)) {
		t.Fatalf("unexpected file size after re-download: info=%v err=%v", info, err)
	}
	if _, found := m.indexer.SongByPath(target); !found {
		t.Fatalf("expected re-downloaded song %s to be indexed", target)
	}

	// Second call with valid file -> must reuse without hitting download endpoint.
	item2, ok := m.downloadLXTrack(context.Background(), track, track.Name)
	if !ok || item2.Path != target || item2.URL == "" {
		t.Fatalf("expected reuse to succeed, got item=%+v ok=%v", item2, ok)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected valid cache file reused (hits=1), got %d", hits.Load())
	}
}

func TestIndexerSkipsZeroByteAudioFiles(t *testing.T) {
	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty.mp3")
	validPath := filepath.Join(dir, "valid.mp3")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(validPath, makeValidRawMP3Bytes(10), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		Search:  SearchConfig{MaxResults: 10},
	}
	cfg.ApplyDefaults()
	idx := NewIndexer(cfg)
	if err := idx.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	songs := idx.Songs()
	if len(songs) != 1 || songs[0].Path != validPath {
		t.Fatalf("expected only valid.mp3 indexed, got %+v", songs)
	}
	if err := idx.AddSong(emptyPath); err == nil {
		t.Fatal("expected AddSong to fail for 0-byte file")
	}
	if err := idx.AddSong(validPath); err != nil {
		t.Fatalf("expected AddSong to succeed for valid file: %v", err)
	}
}
