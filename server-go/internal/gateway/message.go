package gateway

import (
	"context"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const defaultWriteTimeout = 10 * time.Second

// MessageManager owns the single active device WebSocket connection and pumps frames into MessageHandlers.
type MessageManager struct {
	mu        sync.Mutex
	conn      *websocket.Conn
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	rpc       *RPC
	handlers  *MessageHandlers
	rawStream atomic.Bool
}

// NewMessageManager creates a MessageManager bound to rpc and handlers.
func NewMessageManager(rpc *RPC, handlers *MessageHandlers) *MessageManager {
	if rpc == nil {
		rpc = NewRPC()
	}
	if handlers == nil {
		handlers = NewMessageHandlers(rpc)
	}
	return &MessageManager{
		rpc:      rpc,
		handlers: handlers,
	}
}

// RPC returns the associated RPC dispatcher.
func (m *MessageManager) RPC() *RPC { return m.rpc }

// Handlers returns the associated MessageHandlers.
func (m *MessageManager) Handlers() *MessageHandlers { return m.handlers }

// Init binds a new active connection. If a different connection is already bound,
// it closes the old connection and fails its pending RPC calls, returning replaced=true.
func (m *MessageManager) Init(conn *websocket.Conn) (replaced bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != nil && m.conn != conn {
		replaced = true
		if m.cancel != nil {
			m.cancel()
			m.cancel = nil
		}
		_ = m.conn.CloseNow()
		m.rpc.Dispose()
	}
	connCtx, connCancel := context.WithCancel(context.Background())
	m.conn = conn
	m.ctx = connCtx
	m.cancel = connCancel
	m.done = make(chan struct{})
	m.rawStream.Store(false)

	m.rpc.Init(func(req Request) error {
		data, err := MarshalRequest(req)
		if err != nil {
			return err
		}
		return m.SendText(data)
	})
	return replaced
}

// DisposeConn cleans up conn only if it is still the active connection.
// Stale replaced connections return false without affecting the replacement.
func (m *MessageManager) DisposeConn(conn *websocket.Conn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != conn {
		_ = conn.CloseNow()
		return false
	}
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	_ = m.conn.CloseNow()
	m.conn = nil
	m.rpc.Dispose()
	return true
}

// IsCurrent reports whether conn is still the active connection.
func (m *MessageManager) IsCurrent(conn *websocket.Conn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conn == conn
}

// HasConnection reports whether a device connection is currently bound.
func (m *MessageManager) HasConnection() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conn != nil
}

// Dispose closes the active connection (if any) and fails pending RPC calls.
func (m *MessageManager) Dispose() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != nil {
		if m.cancel != nil {
			m.cancel()
			m.cancel = nil
		}
		_ = m.conn.CloseNow()
		m.conn = nil
	}
	m.rpc.Dispose()
}

// SendText writes a text WebSocket frame to the active connection with a write timeout.
func (m *MessageManager) SendText(data []byte) error {
	m.mu.Lock()
	conn := m.conn
	ctx := m.ctx
	m.mu.Unlock()

	if conn == nil {
		return fmt.Errorf("WebSocket connection is not initialized")
	}
	wctx, wcancel := context.WithTimeout(ctx, defaultWriteTimeout)
	defer wcancel()
	return conn.Write(wctx, websocket.MessageText, data)
}

// SendBinary writes a binary WebSocket frame to the active connection with a write timeout.
func (m *MessageManager) SendBinary(data []byte) error {
	m.mu.Lock()
	conn := m.conn
	ctx := m.ctx
	m.mu.Unlock()

	if conn == nil {
		return fmt.Errorf("WebSocket connection is not initialized")
	}
	wctx, wcancel := context.WithTimeout(ctx, defaultWriteTimeout)
	defer wcancel()
	return conn.Write(wctx, websocket.MessageBinary, data)
}

// SendEvent encodes and sends an Event as a JSON text frame.
func (m *MessageManager) SendEvent(event string, data any) error {
	msg, err := EncodeEvent(event, data)
	if err != nil {
		return err
	}
	return m.SendText(msg)
}

// SetRawStream toggles the binary raw PCM fast lane ([0x01]=record, [0x02]=play) for SendStream.
func (m *MessageManager) SetRawStream(enabled bool) {
	m.rawStream.Store(enabled)
}

// RawStream reports whether the raw PCM binary fast lane is enabled for the active connection.
func (m *MessageManager) RawStream() bool {
	return m.rawStream.Load()
}

// SendStream encodes and sends a Stream as either a raw binary fast-lane frame ([0x01/0x02][PCM])
// when raw_stream=1 was negotiated and data is nil, or a legacy JSON/base64 binary frame.
func (m *MessageManager) SendStream(tag string, payload []byte, data any) error {
	if m.rawStream.Load() && data == nil && (tag == "play" || tag == "record") {
		pkt := make([]byte, 1+len(payload))
		if tag == "play" {
			pkt[0] = 0x02
		} else {
			pkt[0] = 0x01
		}
		copy(pkt[1:], payload)
		return m.SendBinary(pkt)
	}
	streamData, err := EncodeStream(tag, payload, data)
	if err != nil {
		return err
	}
	return m.SendBinary(streamData)
}

// ProcessMessages reads frames from the currently bound active connection until close or error.
func (m *MessageManager) ProcessMessages() error {
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	return m.ProcessMessagesConn(conn)
}

// ProcessMessagesConn reads frames specifically from conn, preventing concurrent double-read
// when a rapid reconnect replaces m.conn between Init and ProcessMessages.
func (m *MessageManager) ProcessMessagesConn(conn *websocket.Conn) error {
	m.mu.Lock()
	if conn == nil || m.conn != conn {
		m.mu.Unlock()
		return nil
	}
	ctx := m.ctx
	done := m.done
	m.mu.Unlock()

	defer func() {
		if done != nil {
			select {
			case <-done:
			default:
				close(done)
			}
		}
	}()

	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			closeStatus := websocket.CloseStatus(err)
			if closeStatus == websocket.StatusNormalClosure || closeStatus == websocket.StatusGoingAway {
				return nil
			}
			return fmt.Errorf("read message: %w", err)
		}

		switch msgType {
		case websocket.MessageText:
			if err := m.handlers.DispatchText(data, func(d []byte) error {
				return m.SendText(d)
			}); err != nil {
				log.Printf("❌ dispatch text: %v", err)
			}
		case websocket.MessageBinary:
			if err := m.handlers.DispatchBinary(data); err != nil {
				log.Printf("❌ dispatch binary: %v", err)
			}
		}
	}
}
