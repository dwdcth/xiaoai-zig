package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// ProtocolVersion is the default version returned by get_version RPC.
const ProtocolVersion = "1.0.0"

// AppMessage is the top-level single-key tagged union envelope for WebSocket messages.
// Wire format: {"Request": {...}} | {"Response": {...}} | {"Event": {...}} | {"Stream": {...}}
type AppMessage struct {
	Request  *Request  `json:"Request,omitempty"`
	Response *Response `json:"Response,omitempty"`
	Event    *Event    `json:"Event,omitempty"`
	Stream   *Stream   `json:"Stream,omitempty"`
}

// Type returns the active envelope variant name.
func (m *AppMessage) Type() string {
	switch {
	case m.Request != nil:
		return "Request"
	case m.Response != nil:
		return "Response"
	case m.Event != nil:
		return "Event"
	case m.Stream != nil:
		return "Stream"
	default:
		return "Unknown"
	}
}

// Request represents an RPC call from either endpoint.
type Request struct {
	ID      string           `json:"id"`
	Command string           `json:"command"`
	Payload *json.RawMessage `json:"payload,omitempty"`
}

// Response represents the reply to a Request.
type Response struct {
	ID   string           `json:"id"`
	Code *int             `json:"code,omitempty"`
	Msg  *string          `json:"msg,omitempty"`
	Data *json.RawMessage `json:"data,omitempty"`
}

var (
	codeSuccess = 0
	msgSuccess  = "success"
	codeError   = -1
)

// SuccessResponse creates a standard {"code":0,"msg":"success"} response.
func SuccessResponse() Response {
	return Response{ID: "0", Code: &codeSuccess, Msg: &msgSuccess}
}

// DataResponse creates a response carrying raw JSON data.
func DataResponse(data json.RawMessage) Response {
	return Response{ID: "0", Data: &data}
}

// ErrorResponse creates a failure response with code -1 and the error message.
func ErrorResponse(id string, err error) Response {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	return Response{ID: id, Code: &codeError, Msg: &msg}
}

// Event represents a unidirectional notification (e.g. kws, instruction, playing, speech).
type Event struct {
	ID    string           `json:"id"`
	Event string           `json:"event"`
	Data  *json.RawMessage `json:"data,omitempty"`
}

// NewEvent creates a new Event with a generated UUID v4 identifier.
func NewEvent(event string, data *json.RawMessage) Event {
	return Event{
		ID:    newUUID(),
		Event: event,
		Data:  data,
	}
}

// Stream represents a binary audio/data chunk transmitted as JSON with base64 bytes.
type Stream struct {
	ID    string           `json:"id"`
	Tag   string           `json:"tag"`
	Bytes []byte           `json:"bytes"`
	Data  *json.RawMessage `json:"data,omitempty"`
}

// NewStream creates a new Stream with a generated UUID v4 identifier.
func NewStream(tag string, bytes []byte, data *json.RawMessage) Stream {
	return Stream{
		ID:    newUUID(),
		Tag:   tag,
		Bytes: bytes,
		Data:  data,
	}
}

// MarshalRequest wraps a Request into the tagged AppMessage envelope.
func MarshalRequest(r Request) ([]byte, error) {
	return json.Marshal(AppMessage{Request: &r})
}

// MarshalResponse wraps a Response into the tagged AppMessage envelope.
func MarshalResponse(r Response) ([]byte, error) {
	return json.Marshal(AppMessage{Response: &r})
}

// MarshalEvent wraps an Event into the tagged AppMessage envelope.
func MarshalEvent(e Event) ([]byte, error) {
	return json.Marshal(AppMessage{Event: &e})
}

// MarshalStreamEnvelope wraps a Stream into the tagged AppMessage envelope.
func MarshalStreamEnvelope(s Stream) ([]byte, error) {
	return json.Marshal(AppMessage{Stream: &s})
}

// ParseTextMessage parses a JSON text frame into an AppMessage.
func ParseTextMessage(data []byte) (*AppMessage, error) {
	var msg AppMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return nil, fmt.Errorf("parse text message: %w", err)
	}
	if msg.Type() == "Unknown" {
		return nil, fmt.Errorf("parse text message: missing envelope key (Request/Response/Event/Stream)")
	}
	return &msg, nil
}

// ParseStreamMessage parses a binary WebSocket Stream frame.
// It accepts both the bare Stream JSON used by .refs/open-xiaoai Go clients
// ({"id":...,"tag":...,"bytes":"<base64>"}) and the wrapped AppMessage form
// ({"Stream":{"id":...,"tag":...,"bytes":"<base64>"}}) used by src/client/open_xiaoai.zig.
func ParseStreamMessage(data []byte) (*Stream, error) {
	var env struct {
		Stream *Stream `json:"Stream"`
	}
	if err := json.Unmarshal(data, &env); err == nil && env.Stream != nil {
		return env.Stream, nil
	}

	var s Stream
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse stream message: %w", err)
	}
	if s.Tag == "" && s.ID == "" && len(s.Bytes) == 0 && s.Data == nil {
		return nil, fmt.Errorf("parse stream message: empty stream object")
	}
	return &s, nil
}

// newUUID returns an RFC 4122 version 4 UUID string without external dependencies.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80

	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:])
}
