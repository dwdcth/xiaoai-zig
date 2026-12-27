package gateway

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
)

// EventHandler processes an inbound Event message.
type EventHandler func(event Event) error

// StreamHandler processes an inbound Stream message.
type StreamHandler func(stream Stream) error

// EventQueueSize bounds the buffered event queue feeding the async single worker.
// Events are decoupled from the WebSocket read loop so handlers may invoke CallRemote
// without deadlocking the read loop that receives the RPC response.
const EventQueueSize = 256

// MessageHandlers dispatches parsed WebSocket frames to RPC, Event, and Stream callbacks.
type MessageHandlers struct {
	rpc *RPC

	mu            sync.RWMutex
	eventHandler  EventHandler
	streamHandler StreamHandler

	eventQueue     chan Event
	eventQueueOnce sync.Once
	workerStop     chan struct{}
	workerStopOnce sync.Once

	streamCount   atomic.Int64
	recordStreams atomic.Int64
	recordBytes   atomic.Int64
}

// StreamStats summarizes inbound binary/text Stream frames parsed by MessageHandlers.
type StreamStats struct {
	TotalStreams  int64
	RecordStreams int64
	RecordBytes   int64
}

// StreamStats returns a snapshot of received stream counters.
func (h *MessageHandlers) StreamStats() StreamStats {
	return StreamStats{
		TotalStreams:  h.streamCount.Load(),
		RecordStreams: h.recordStreams.Load(),
		RecordBytes:   h.recordBytes.Load(),
	}
}

// NewMessageHandlers constructs a MessageHandlers bound to rpc.
func NewMessageHandlers(rpc *RPC) *MessageHandlers {
	if rpc == nil {
		rpc = NewRPC()
	}
	return &MessageHandlers{
		rpc:        rpc,
		workerStop: make(chan struct{}),
	}
}

func (h *MessageHandlers) ensureEventWorker() {
	h.eventQueueOnce.Do(func() {
		h.eventQueue = make(chan Event, EventQueueSize)
		go h.eventWorker()
	})
}

func (h *MessageHandlers) eventWorker() {
	for {
		select {
		case <-h.workerStop:
			return
		case event := <-h.eventQueue:
			if err := h.OnEvent(event); err != nil {
				log.Printf("⚠️ event handler error (%s): %v", event.Event, err)
			}
		}
	}
}

// Close stops the background event worker if it was started.
func (h *MessageHandlers) Close() {
	h.workerStopOnce.Do(func() {
		close(h.workerStop)
	})
}

// SetEventHandler sets the callback invoked by the async event worker.
func (h *MessageHandlers) SetEventHandler(handler EventHandler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.eventHandler = handler
}

// SetStreamHandler sets the callback invoked for inbound Stream messages.
func (h *MessageHandlers) SetStreamHandler(handler StreamHandler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.streamHandler = handler
}

// OnEvent invokes the configured EventHandler synchronously.
func (h *MessageHandlers) OnEvent(event Event) error {
	h.mu.RLock()
	handler := h.eventHandler
	h.mu.RUnlock()

	if handler == nil {
		return fmt.Errorf("event handler is not set")
	}
	return handler(event)
}

// OnStream invokes the configured StreamHandler synchronously.
func (h *MessageHandlers) OnStream(stream Stream) error {
	h.streamCount.Add(1)
	if stream.Tag == "record" {
		h.recordStreams.Add(1)
		h.recordBytes.Add(int64(len(stream.Bytes)))
	}

	h.mu.RLock()
	handler := h.streamHandler
	h.mu.RUnlock()

	if handler == nil {
		return fmt.Errorf("stream handler is not set")
	}
	return handler(stream)
}

// OnRequest executes an inbound RPC Request and sends its Response envelope.
func (h *MessageHandlers) OnRequest(req Request, sendFn func(data []byte) error) {
	if !IsQuietRequest(req) {
		log.Printf("📨 rpc request: id=%s command=%s", req.ID, req.Command)
	}
	resp, err := h.rpc.OnRequest(req)
	if err != nil {
		resp = ErrorResponse(req.ID, err)
	} else {
		resp.ID = req.ID
	}

	data, err := MarshalResponse(resp)
	if err != nil {
		log.Printf("❌ marshal response: %v", err)
		return
	}
	if err := sendFn(data); err != nil {
		log.Printf("❌ send response: %v", err)
	}
}

// OnResponse routes an inbound RPC Response to pending outbound calls.
func (h *MessageHandlers) OnResponse(resp Response) {
	h.rpc.OnResponse(resp)
}

// DispatchText parses and dispatches a JSON text WebSocket message.
func (h *MessageHandlers) DispatchText(data []byte, sendFn func(data []byte) error) error {
	msg, err := ParseTextMessage(data)
	if err != nil {
		return err
	}

	switch {
	case msg.Request != nil:
		go h.OnRequest(*msg.Request, sendFn)
	case msg.Response != nil:
		h.OnResponse(*msg.Response)
	case msg.Event != nil:
		h.ensureEventWorker()
		select {
		case h.eventQueue <- *msg.Event:
		default:
			log.Printf("⚠️ event queue full (cap=%d), dropping event: %s", EventQueueSize, msg.Event.Event)
		}
	case msg.Stream != nil:
		return h.OnStream(*msg.Stream)
	}
	return nil
}

// DispatchBinary parses and dispatches a binary WebSocket Stream message.
// Supports the raw PCM fast lane (first byte 0x01="record", 0x02="play") alongside legacy JSON frames.
func (h *MessageHandlers) DispatchBinary(data []byte) error {
	if len(data) >= 1 && (data[0] == 0x01 || data[0] == 0x02) {
		if len(data) == 1 {
			return nil
		}
		tag := "record"
		if data[0] == 0x02 {
			tag = "play"
		}
		return h.OnStream(Stream{Tag: tag, Bytes: data[1:]})
	}
	s, err := ParseStreamMessage(data)
	if err != nil {
		return err
	}
	return h.OnStream(*s)
}

// EncodeEvent creates a JSON text envelope for an Event.
func EncodeEvent(event string, data any) ([]byte, error) {
	var rawData *json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		raw := json.RawMessage(b)
		rawData = &raw
	}
	return MarshalEvent(NewEvent(event, rawData))
}

// EncodeEventFromRaw wraps pre-encoded JSON bytes into an Event envelope.
func EncodeEventFromRaw(event string, rawJSON []byte) ([]byte, error) {
	raw := json.RawMessage(rawJSON)
	return MarshalEvent(NewEvent(event, &raw))
}

// EncodeStream encodes a bare Stream JSON payload for binary WebSocket frames,
// matching .refs/open-xiaoai/apps/client/services/connect.
func EncodeStream(tag string, payload []byte, data any) ([]byte, error) {
	var rawData *json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		raw := json.RawMessage(b)
		rawData = &raw
	}
	return json.Marshal(NewStream(tag, payload, rawData))
}
