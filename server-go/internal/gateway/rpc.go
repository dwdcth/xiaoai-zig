package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"
)

// DefaultRPCTimeoutMs is the default timeout for CallRemote when timeoutMs is nil or zero.
const DefaultRPCTimeoutMs uint64 = 10000

// RequestHandler processes an incoming RPC Request and produces a Response.
type RequestHandler func(req Request) (Response, error)

// RPC tracks inbound command handlers and outbound pending requests.
type RPC struct {
	mu              sync.RWMutex
	sendRequest     func(req Request) error
	requestObserver func(req Request)
	respObserver    func(resp Response)
	requestHandlers map[string]RequestHandler
	pendingRequests map[string]chan Response
}

// SetRequestObserver installs an optional read-only hook invoked whenever CallRemoteContext sends a request.
func (r *RPC) SetRequestObserver(fn func(req Request)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requestObserver = fn
}

// SetResponseObserver installs an optional read-only hook invoked whenever OnResponse receives a response.
func (r *RPC) SetResponseObserver(fn func(resp Response)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.respObserver = fn
}

// NewRPC constructs an empty RPC dispatcher.
func NewRPC() *RPC {
	return &RPC{
		requestHandlers: make(map[string]RequestHandler),
		pendingRequests: make(map[string]chan Response),
	}
}

// Init binds the transport callback used by CallRemote.
func (r *RPC) Init(sendRequest func(req Request) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sendRequest = sendRequest
}

// Dispose clears the sender callback and fails all pending outbound RPC calls immediately.
// Command handlers are preserved across connection replacements unless cleared by the caller.
func (r *RPC) Dispose() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sendRequest = nil
	for id, ch := range r.pendingRequests {
		close(ch)
		delete(r.pendingRequests, id)
	}
}

// ResetHandlers clears all registered inbound RPC command handlers.
func (r *RPC) ResetHandlers() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requestHandlers = make(map[string]RequestHandler)
}

// AddCommand registers a handler for an incoming RPC command name.
func (r *RPC) AddCommand(command string, handler RequestHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requestHandlers[command] = handler
}

// OnRequest dispatches an incoming request to the registered command handler.
func (r *RPC) OnRequest(req Request) (Response, error) {
	r.mu.RLock()
	handler, ok := r.requestHandlers[req.Command]
	r.mu.RUnlock()

	if !ok {
		return Response{}, fmt.Errorf("command not found: %s", req.Command)
	}
	return handler(req)
}

// OnResponse routes an incoming response to its matching pending CallRemote waiter.
func (r *RPC) OnResponse(resp Response) {
	r.mu.Lock()
	ch, ok := r.pendingRequests[resp.ID]
	if ok {
		delete(r.pendingRequests, resp.ID)
	}
	obs := r.respObserver
	r.mu.Unlock()

	if obs != nil {
		obs(resp)
	}

	if ok {
		ch <- resp
		close(ch)
		return
	}
	log.Printf("⚠️ [rpc] unmatched response dropped (id=%s)", resp.ID)
}

// CallRemote sends an RPC request to the peer and waits for its response up to timeoutMs.
func (r *RPC) CallRemote(command string, payload any, timeoutMs *uint64) (Response, error) {
	return r.CallRemoteContext(context.Background(), command, payload, timeoutMs)
}

// CallRemoteContext sends an RPC request and waits until a matching response arrives,
// ctx is cancelled, the connection is disposed, or timeoutMs elapses.
func (r *RPC) CallRemoteContext(ctx context.Context, command string, payload any, timeoutMs *uint64) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	r.mu.RLock()
	sendFn := r.sendRequest
	r.mu.RUnlock()

	if sendFn == nil {
		return Response{}, fmt.Errorf("sendRequest is not initialized")
	}

	var payloadRaw *json.RawMessage
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return Response{}, fmt.Errorf("marshal payload: %w", err)
		}
		raw := json.RawMessage(data)
		payloadRaw = &raw
	}

	uid := newUUID()
	ch := make(chan Response, 1)
	req := Request{
		ID:      uid,
		Command: command,
		Payload: payloadRaw,
	}

	// Register pending BEFORE sending so fast peer responses can never race ahead of registration.
	r.mu.Lock()
	r.pendingRequests[uid] = ch
	reqObs := r.requestObserver
	r.mu.Unlock()

	if reqObs != nil {
		reqObs(req)
	}

	if err := sendFn(req); err != nil {
		r.mu.Lock()
		delete(r.pendingRequests, uid)
		r.mu.Unlock()
		return Response{}, err
	}

	ms := DefaultRPCTimeoutMs
	if timeoutMs != nil && *timeoutMs > 0 {
		ms = *timeoutMs
	}
	timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer timer.Stop()

	select {
	case resp, ok := <-ch:
		if !ok {
			return Response{}, fmt.Errorf("response channel closed")
		}
		return resp, nil
	case <-ctx.Done():
		r.mu.Lock()
		delete(r.pendingRequests, uid)
		r.mu.Unlock()
		return Response{}, ctx.Err()
	case <-timer.C:
		r.mu.Lock()
		delete(r.pendingRequests, uid)
		r.mu.Unlock()
		return Response{}, fmt.Errorf("request timeout (%s, %dms)", command, ms)
	}
}

// PendingCount returns the number of currently in-flight outbound RPC requests.
func (r *RPC) PendingCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.pendingRequests)
}
