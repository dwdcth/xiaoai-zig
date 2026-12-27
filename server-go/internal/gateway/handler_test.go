package gateway

import (
	"bytes"
	"testing"
)

func TestDispatchBinaryRawFastLaneAndJSONCompat(t *testing.T) {
	h := NewMessageHandlers(NewRPC())
	defer h.Close()

	var got []Stream
	h.SetStreamHandler(func(s Stream) error {
		got = append(got, s)
		return nil
	})

	pcm := []byte{0x10, 0x20, 0x30, 0x40}
	if err := h.DispatchBinary(append([]byte{0x01}, pcm...)); err != nil {
		t.Fatalf("DispatchBinary raw record: %v", err)
	}
	if err := h.DispatchBinary(append([]byte{0x02}, pcm...)); err != nil {
		t.Fatalf("DispatchBinary raw play: %v", err)
	}
	// 1-byte empty flush frames must be silently ignored instead of falling through to JSON parsing.
	if err := h.DispatchBinary([]byte{0x01}); err != nil {
		t.Fatalf("DispatchBinary 1-byte record flush: %v", err)
	}
	if err := h.DispatchBinary([]byte{0x02}); err != nil {
		t.Fatalf("DispatchBinary 1-byte play flush: %v", err)
	}

	legacy, err := EncodeStream("record", pcm, nil)
	if err != nil {
		t.Fatalf("EncodeStream: %v", err)
	}
	if err := h.DispatchBinary(legacy); err != nil {
		t.Fatalf("DispatchBinary legacy json: %v", err)
	}

	if len(got) != 3 {
		t.Fatalf("expected 3 streams, got %d", len(got))
	}
	if got[0].Tag != "record" || !bytes.Equal(got[0].Bytes, pcm) {
		t.Fatalf("unexpected raw record stream: %+v", got[0])
	}
	if got[1].Tag != "play" || !bytes.Equal(got[1].Bytes, pcm) {
		t.Fatalf("unexpected raw play stream: %+v", got[1])
	}
	if got[2].Tag != "record" || !bytes.Equal(got[2].Bytes, pcm) {
		t.Fatalf("unexpected legacy stream: %+v", got[2])
	}
}
