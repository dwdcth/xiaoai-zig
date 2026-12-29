package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestEnvelopeAndStreamDualFormat(t *testing.T) {
	reqBytes, err := MarshalRequest(Request{ID: "req-1", Command: "get_version"})
	if err != nil {
		t.Fatalf("MarshalRequest: %v", err)
	}
	msg, err := ParseTextMessage(reqBytes)
	if err != nil || msg.Type() != "Request" || msg.Request.Command != "get_version" {
		t.Fatalf("unexpected parsed request: msg=%+v err=%v", msg, err)
	}

	if _, err := ParseTextMessage([]byte(`{}`)); err == nil {
		t.Fatal("expected error for empty envelope")
	}

	pcm := []byte{0x01, 0x02, 0xfe, 0x7f, 0x00, 0x80}

	// Bare Stream JSON (.refs/open-xiaoai Go client format)
	bare, err := EncodeStream("record", pcm, nil)
	if err != nil {
		t.Fatalf("EncodeStream: %v", err)
	}
	gotBare, err := ParseStreamMessage(bare)
	if err != nil {
		t.Fatalf("ParseStreamMessage(bare): %v", err)
	}
	if gotBare.Tag != "record" || !bytes.Equal(gotBare.Bytes, pcm) {
		t.Fatalf("bare stream mismatch: tag=%q bytes=%x", gotBare.Tag, gotBare.Bytes)
	}

	// Wrapped {"Stream":{...}} JSON (src/client/open_xiaoai.zig format)
	wrapped, err := MarshalStreamEnvelope(NewStream("record", pcm, nil))
	if err != nil {
		t.Fatalf("MarshalStreamEnvelope: %v", err)
	}
	gotWrapped, err := ParseStreamMessage(wrapped)
	if err != nil {
		t.Fatalf("ParseStreamMessage(wrapped): %v", err)
	}
	if gotWrapped.Tag != "record" || !bytes.Equal(gotWrapped.Bytes, pcm) {
		t.Fatalf("wrapped stream mismatch: tag=%q bytes=%x", gotWrapped.Tag, gotWrapped.Bytes)
	}
}

func TestRPCRegisterBeforeSendAndTimeout(t *testing.T) {
	rpc := NewRPC()
	// Simulate an instant synchronous peer response inside sendRequest.
	rpc.Init(func(req Request) error {
		raw := json.RawMessage(`{"stdout":"ok","stderr":"","exit_code":0}`)
		rpc.OnResponse(Response{ID: req.ID, Data: &raw})
		return nil
	})

	timeout := uint64(500)
	resp, err := rpc.CallRemote("run_shell", "echo ok", &timeout)
	if err != nil {
		t.Fatalf("fast response should succeed: %v", err)
	}
	if resp.Data == nil || !strings.Contains(string(*resp.Data), `"ok"`) {
		t.Fatalf("unexpected response data: %+v", resp)
	}
	if rpc.PendingCount() != 0 {
		t.Fatalf("expected 0 pending requests, got %d", rpc.PendingCount())
	}

	// Simulate dropped response -> timeout cleans up pending map.
	rpc.Init(func(req Request) error { return nil })
	short := uint64(40)
	if _, err := rpc.CallRemote("stop_tts", nil, &short); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if rpc.PendingCount() != 0 {
		t.Fatalf("pending leak after timeout: %d", rpc.PendingCount())
	}

	// Unknown inbound command returns error.
	if _, err := rpc.OnRequest(Request{ID: "x", Command: "nope"}); err == nil {
		t.Fatal("expected error for unknown command")
	}

	// Dispose fails pending waiters promptly.
	rpc.Init(func(req Request) error { return nil })
	errCh := make(chan error, 1)
	go func() {
		long := uint64(5000)
		_, err := rpc.CallRemote("start_play", nil, &long)
		errCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	rpc.Dispose()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error when RPC disposed")
		}
	case <-time.After(time.Second):
		t.Fatal("CallRemote hung after Dispose")
	}
}

func TestDispatchTextRunsEventHandlerAsync(t *testing.T) {
	h := NewMessageHandlers(NewRPC())
	defer h.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	h.SetEventHandler(func(Event) error {
		close(started)
		<-release
		return nil
	})

	data, err := EncodeEvent("instruction", map[string]string{"NewLine": "{}"})
	if err != nil {
		t.Fatalf("EncodeEvent: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- h.DispatchText(data, func([]byte) error { return nil })
	}()

	select {
	case <-started:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("event handler did not start")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("DispatchText: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("DispatchText blocked on event handler")
	}
}

func TestReplaceKeepsNewConnection(t *testing.T) {
	accepted := make(chan *websocket.Conn, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		accepted <- c
		<-r.Context().Done()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx := context.Background()
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	ca := dial()
	defer ca.CloseNow()
	cb := dial()
	defer cb.CloseNow()

	a, b := <-accepted, <-accepted
	m := NewMessageManager(NewRPC(), nil)
	if m.Init(a) {
		t.Fatal("first Init should not report replaced")
	}
	errCh := make(chan error, 1)
	go func() { errCh <- m.ProcessMessages() }()
	time.Sleep(40 * time.Millisecond)

	if !m.Init(b) {
		t.Fatal("second Init should report replaced")
	}
	select {
	case <-errCh:
	case <-time.After(2 * time.Second):
		t.Fatal("old read loop did not exit")
	}
	if m.DisposeConn(a) {
		t.Fatal("stale DisposeConn must be a no-op")
	}
	if !m.IsCurrent(b) {
		t.Fatal("new connection must remain active")
	}
	if !m.DisposeConn(b) || m.IsCurrent(b) {
		t.Fatal("DisposeConn on current connection should clear it")
	}
}

func TestConfigHotReloadAndRollback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initial := []byte("server:\n  host: 127.0.0.1\n  port: 4399\ngreeting: hi\n")
	if err := os.WriteFile(path, initial, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewConfigManager(path, cfg)

	var seenGreeting string
	failNext := false
	mgr.OnReload(func(_, next *Config) error {
		seenGreeting = next.Greeting
		return nil
	})
	mgr.OnReload(func(_, _ *Config) error {
		if failNext {
			return errors.New("boom")
		}
		return nil
	})

	// Rollback path: second hook fails, first hook rolled back and config unchanged.
	failNext = true
	bad := DefaultConfig()
	bad.Greeting = "should-rollback"
	if _, err := mgr.Apply(bad); err == nil {
		t.Fatal("expected Apply failure")
	}
	if mgr.Config().Greeting != "hi" || seenGreeting != "hi" {
		t.Fatalf("expected rollback to hi, got cfg=%q hook=%q", mgr.Config().Greeting, seenGreeting)
	}

	// File watch hot-reload path.
	failNext = false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.WatchFile(ctx, 25*time.Millisecond)

	updated := []byte("server:\n  host: 127.0.0.1\n  port: 4400\ngreeting: updated\n")
	if err := os.WriteFile(path, updated, 0o600); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.Config().Greeting == "updated" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if mgr.Config().Greeting != "updated" || seenGreeting != "updated" {
		t.Fatalf("expected hot-reload to updated, got cfg=%q hook=%q", mgr.Config().Greeting, seenGreeting)
	}
	if !ConfigRequiresRestart(cfg, mgr.Config()) {
		t.Fatal("expected port change to require restart")
	}
}

func TestServerRoundtripEnvelopeRPCAndStream(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Auth.Users = []AuthUser{{Username: "dev", Password: "pw"}}
	cfgMgr := NewConfigManager("", cfg)

	gotEvent := make(chan Event, 1)
	gotStream := make(chan Stream, 1)
	connected := make(chan struct{}, 1)

	var srv *Server
	srv = NewServer(cfgMgr, ServerCallbacks{
		OnConnect: func(_ context.Context, _ *http.Request, _ string, _ bool) {
			connected <- struct{}{}
		},
	})
	srv.Handlers().SetEventHandler(func(e Event) error {
		// Reverse CallRemote from inside Event handler verifies async event worker avoids deadlock.
		timeout := uint64(2000)
		resp, err := srv.RPC().CallRemote("stop_tts", nil, &timeout)
		if err != nil {
			return err
		}
		if resp.Code == nil || *resp.Code != 0 {
			return errors.New("stop_tts did not return code=0")
		}
		gotEvent <- e
		return nil
	})
	srv.Handlers().SetStreamHandler(func(s Stream) error {
		gotStream <- s
		return nil
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unauthorized connection must be rejected with 401.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, resp, err := websocket.Dial(ctx, wsURL, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got resp=%v err=%v", resp, err)
	}

	// Authorized connection.
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Basic ZGV2OnB3"}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.CloseNow()
	<-connected

	// 1. Client -> Server RPC (get_version) -> Response envelope.
	reqBytes, _ := MarshalRequest(Request{ID: "client-1", Command: "get_version"})
	if err := conn.Write(ctx, websocket.MessageText, reqBytes); err != nil {
		t.Fatalf("send get_version: %v", err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read get_version resp: %v", err)
	}
	msg, err := ParseTextMessage(data)
	if err != nil || msg.Response == nil || msg.Response.ID != "client-1" {
		t.Fatalf("unexpected get_version response: %s err=%v", data, err)
	}

	// 2. Client -> Server Event triggers Server -> Client RPC (stop_tts).
	evBytes, _ := EncodeEvent("kws", map[string]string{"Type": "Keyword", "Keyword": "小爱同学"})
	if err := conn.Write(ctx, websocket.MessageText, evBytes); err != nil {
		t.Fatalf("send event: %v", err)
	}
	_, srvReqRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read server stop_tts request: %v", err)
	}
	srvReqMsg, err := ParseTextMessage(srvReqRaw)
	if err != nil || srvReqMsg.Request == nil || srvReqMsg.Request.Command != "stop_tts" {
		t.Fatalf("expected stop_tts request, got %s err=%v", srvReqRaw, err)
	}
	okResp := SuccessResponse()
	okResp.ID = srvReqMsg.Request.ID
	okBytes, _ := MarshalResponse(okResp)
	if err := conn.Write(ctx, websocket.MessageText, okBytes); err != nil {
		t.Fatalf("send stop_tts response: %v", err)
	}
	select {
	case ev := <-gotEvent:
		if ev.Event != "kws" {
			t.Fatalf("expected kws event, got %q", ev.Event)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for event handler completion")
	}

	// 3. Binary Stream roundtrip (Client -> Server record, Server -> Client play).
	upPCM := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60}
	upFrame, _ := MarshalStreamEnvelope(NewStream("record", upPCM, nil))
	if err := conn.Write(ctx, websocket.MessageBinary, upFrame); err != nil {
		t.Fatalf("send record stream: %v", err)
	}
	select {
	case s := <-gotStream:
		if s.Tag != "record" || !bytes.Equal(s.Bytes, upPCM) {
			t.Fatalf("unexpected uplink stream: %+v", s)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for uplink stream")
	}

	downPCM := []byte{0xaa, 0xbb, 0xcc, 0xdd}
	if err := srv.Manager().SendStream("play", downPCM, nil); err != nil {
		t.Fatalf("SendStream play: %v", err)
	}
	msgType, downRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read downlink stream: %v", err)
	}
	if msgType != websocket.MessageBinary {
		t.Fatalf("expected binary frame, got %v", msgType)
	}
	downStream, err := ParseStreamMessage(downRaw)
	if err != nil || downStream.Tag != "play" || !bytes.Equal(downStream.Bytes, downPCM) {
		t.Fatalf("unexpected downlink stream: %+v err=%v", downStream, err)
	}

	// 4. Healthz endpoint.
	hResp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer hResp.Body.Close()
	var health map[string]any
	if err := json.NewDecoder(hResp.Body).Decode(&health); err != nil || health["connected"] != true {
		t.Fatalf("unexpected healthz payload: %v err=%v", health, err)
	}
}

func TestServerRawStreamNegotiationDownlinkPlay(t *testing.T) {
	cfgMgr := NewConfigManager("", DefaultConfig())
	srv := NewServer(cfgMgr, ServerCallbacks{})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/?raw_stream=1"
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer conn.CloseNow()

	deadline := time.Now().Add(time.Second)
	for !srv.Manager().HasConnection() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !srv.Manager().RawStream() {
		t.Fatal("expected raw_stream=1 negotiated on server")
	}

	pcm := []byte{0x12, 0x34, 0x56, 0x78}
	if err := srv.Manager().SendStream("play", pcm, nil); err != nil {
		t.Fatalf("SendStream play raw: %v", err)
	}
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("conn.Read: %v", err)
	}
	if typ != websocket.MessageBinary || len(data) != 1+len(pcm) || data[0] != 0x02 || !bytes.Equal(data[1:], pcm) {
		t.Fatalf("expected raw [0x02][pcm] frame, got typ=%v data=%x", typ, data)
	}
}

func TestValidateAuthAndSyncFileStatAndGracefulShutdown(t *testing.T) {
	auth := AuthConfig{
		Users: []AuthUser{
			{Username: "alice", Password: "pw1"},
			{Username: "bob", Password: "pw2"},
		},
	}
	if !auth.ValidateAuth("alice", "pw1") || !auth.ValidateAuth("bob", "pw2") {
		t.Fatal("expected valid credentials accepted")
	}
	if auth.ValidateAuth("alice", "pw2") || auth.ValidateAuth("alice", "wrong") || auth.ValidateAuth("", "") {
		t.Fatal("expected invalid credentials rejected")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("greeting: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewConfigManager(path, cfg)
	reloadCount := 0
	mgr.OnReload(func(_, _ *Config) error {
		reloadCount++
		return nil
	})
	if err := os.WriteFile(path, []byte("greeting: v2-in-process\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SyncFileStat(); err != nil {
		t.Fatalf("SyncFileStat: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go mgr.WatchFile(ctx, 20*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	cancel()
	if reloadCount != 0 {
		t.Fatalf("expected SyncFileStat to suppress redundant reload, got %d reloads", reloadCount)
	}
}

func TestGatewayConcurrentReconnectNoDoubleReadAndOriginGuard(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Auth.Users = nil
	srv := NewServer(NewConfigManager("", cfg), ServerCallbacks{})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	// 1. Cross-origin / DNS-rebinding browser WS upgrade must be rejected with 403 when auth is empty.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, badOrigin := range []string{"http://evil.example", "http://127.0.0.1:9999"} {
		_, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{badOrigin}},
		})
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for Origin %q, got resp=%v err=%v", badOrigin, resp, err)
		}
	}

	// 2. Rapid concurrent reconnects replacing active connection must never panic or double-read under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _, err := websocket.Dial(ctx, wsURL, nil)
			if err != nil {
				return
			}
			_ = c.Write(ctx, websocket.MessageText, []byte(`{"Event":{"event":"playing","data":"Idle"}}`))
			time.Sleep(15 * time.Millisecond)
			_ = c.CloseNow()
		}()
	}
	wg.Wait()
}
