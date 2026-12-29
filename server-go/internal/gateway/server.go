package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const defaultShutdownTimeout = 5 * time.Second

// ServerCallbacks provides optional lifecycle hooks for device WebSocket connections.
type ServerCallbacks struct {
	OnConnect    func(ctx context.Context, r *http.Request, host string, replaced bool)
	OnDisconnect func(active bool)
}

// Server hosts the single-device open-xiaoai WebSocket endpoint and /healthz check.
type Server struct {
	cfgMgr   *ConfigManager
	rpc      *RPC
	handlers *MessageHandlers
	mgr      *MessageManager
	cb       ServerCallbacks

	mu             sync.RWMutex
	lastRemoteHost string
	listenAddr     string
	extraRoutes    []extraRoute
}

type extraRoute struct {
	pattern string
	handler http.Handler
	auth    bool
}

// Mount registers an additional HTTP route on the gateway mux.
// When requireAuth is true, the server's Basic Auth policy protects the route.
func (s *Server) Mount(pattern string, handler http.Handler, requireAuth bool) {
	if handler == nil || strings.TrimSpace(pattern) == "" {
		return
	}
	s.mu.Lock()
	s.extraRoutes = append(s.extraRoutes, extraRoute{pattern: pattern, handler: handler, auth: requireAuth})
	s.mu.Unlock()
}

// NewServer constructs a gateway Server using cfgMgr.
func NewServer(cfgMgr *ConfigManager, cb ServerCallbacks) *Server {
	if cfgMgr == nil {
		cfgMgr = NewConfigManager("", DefaultConfig())
	}
	rpc := NewRPC()
	handlers := NewMessageHandlers(rpc)
	mgr := NewMessageManager(rpc, handlers)

	rpc.AddCommand("get_version", func(_ Request) (Response, error) {
		data, _ := json.Marshal(ProtocolVersion)
		return DataResponse(data), nil
	})

	return &Server{
		cfgMgr:   cfgMgr,
		rpc:      rpc,
		handlers: handlers,
		mgr:      mgr,
		cb:       cb,
	}
}

// Manager returns the underlying MessageManager.
func (s *Server) Manager() *MessageManager { return s.mgr }

// RPC returns the underlying RPC dispatcher.
func (s *Server) RPC() *RPC { return s.rpc }

// Handlers returns the underlying MessageHandlers.
func (s *Server) Handlers() *MessageHandlers { return s.handlers }

// Config returns the active Config snapshot.
func (s *Server) Config() *Config { return s.cfgMgr.Config() }

// LastConnectionHost returns the host header from the most recent WebSocket client.
func (s *Server) LastConnectionHost() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastRemoteHost
}

// ListenAddr returns the bound address after ListenAndServe begins listening.
func (s *Server) ListenAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listenAddr
}

// Handler returns the HTTP mux serving /healthz, any mounted routes, and the WebSocket endpoint on /.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		ss := s.handlers.StreamStats()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         "ok",
			"connected":      s.mgr.HasConnection(),
			"quiet_count":    QuietCount(),
			"version":        ProtocolVersion,
			"stream_count":   ss.TotalStreams,
			"record_streams": ss.RecordStreams,
			"record_bytes":   ss.RecordBytes,
		})
	})

	s.mu.RLock()
	routes := append([]extraRoute(nil), s.extraRoutes...)
	s.mu.RUnlock()
	for _, rt := range routes {
		rt := rt
		mux.HandleFunc(rt.pattern, func(w http.ResponseWriter, r *http.Request) {
			if rt.auth && !s.authorize(w, r) {
				return
			}
			rt.handler.ServeHTTP(w, r)
		})
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorize(w, r) {
			return
		}
		// When auth is disabled, reject cross-origin browser WebSocket upgrades carrying an Origin header.
		if !s.cfgMgr.Config().Auth.RequiresAuth() && strings.TrimSpace(r.Header.Get("Origin")) != "" {
			if !sameOriginHostPort(r.Header.Get("Origin"), r.Host) {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
		})
		if err != nil {
			log.Printf("❌ WebSocket accept: %v", err)
			return
		}
		s.handleConnection(conn, r)
	})
	return mux
}

// ListenAndServe binds cfg.Server.Addr() and serves until ctx is cancelled or a fatal error occurs.
func (s *Server) ListenAndServe(ctx context.Context) error {
	addr := s.cfgMgr.Config().Server.Addr()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("bind %s: %w", addr, err)
	}
	s.mu.Lock()
	s.listenAddr = listener.Addr().String()
	s.mu.Unlock()

	log.Printf("✅ gateway listening on %s", listener.Addr().String())
	return s.Serve(ctx, listener)
}

// Serve serves HTTP/WebSocket traffic on listener until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	httpServer := &http.Server{Handler: s.Handler()}
	go func() {
		<-ctx.Done()
		s.mgr.Dispose()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("⚠️ gateway HTTP shutdown: %v", err)
			_ = httpServer.Close()
		}
		s.handlers.Close()
	}()

	err := httpServer.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) bool {
	cfg := s.cfgMgr.Config()
	if !cfg.Auth.RequiresAuth() {
		return true
	}
	user, pass, ok := parseBasicAuth(r)
	if !ok || !cfg.Auth.ValidateAuth(user, pass) {
		w.Header().Set("WWW-Authenticate", `Basic realm="open-xiaoai"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func (s *Server) handleConnection(conn *websocket.Conn, r *http.Request) {
	log.Printf("✅ device connected: %s", r.RemoteAddr)
	replaced := s.mgr.Init(conn)
	if r.URL.Query().Get("raw_stream") == "1" {
		s.mgr.SetRawStream(true)
		log.Printf("⚡ raw_stream=1 fast lane enabled for %s", r.RemoteAddr)
	}
	if replaced {
		log.Printf("🔁 new connection %s replaced previous device connection", r.RemoteAddr)
	}

	host := extractHost(r.Host)
	if host != "" {
		s.mu.Lock()
		s.lastRemoteHost = host
		s.mu.Unlock()
	}

	connCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	if s.cb.OnConnect != nil {
		s.cb.OnConnect(connCtx, r, host, replaced)
	}

	err := s.mgr.ProcessMessagesConn(conn)
	if err != nil && s.mgr.IsCurrent(conn) {
		log.Printf("❌ message loop error: %v", err)
	}

	cancel()
	active := s.mgr.DisposeConn(conn)
	if active {
		log.Printf("🔌 device disconnected: %s", r.RemoteAddr)
	} else {
		log.Printf("🔌 stale connection closed: %s", r.RemoteAddr)
	}
	if s.cb.OnDisconnect != nil {
		s.cb.OnDisconnect(active)
	}
}

func parseBasicAuth(r *http.Request) (username, password string, ok bool) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Basic ") {
		return "", "", false
	}
	payload, err := base64.StdEncoding.DecodeString(auth[6:])
	if err != nil {
		return "", "", false
	}
	pair := strings.SplitN(string(payload), ":", 2)
	if len(pair) != 2 {
		return "", "", false
	}
	return pair[0], pair[1], true
}

func extractHost(hostPort string) string {
	if hostPort == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		return hostPort
	}
	return host
}

func sameOriginHostPort(origin, reqHost string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Host == "" {
		return false
	}
	origPort := u.Port()
	if origPort == "" {
		if strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "wss") {
			origPort = "443"
		} else {
			origPort = "80"
		}
	}
	rHost, rPort, splitErr := net.SplitHostPort(strings.TrimSpace(reqHost))
	if splitErr != nil {
		rHost = strings.TrimSpace(reqHost)
		rPort = "80"
	} else if rPort == "" {
		rPort = "80"
	}
	if !strings.EqualFold(u.Hostname(), rHost) || origPort != rPort {
		return false
	}
	if net.ParseIP(rHost) != nil || strings.EqualFold(rHost, "localhost") || !strings.Contains(rHost, ".") {
		return true
	}
	lower := strings.ToLower(rHost)
	return strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".lan")
}
