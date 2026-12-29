package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/losinggeneration/tau/rpc/coord"
)

const (
	// CoordSubprotocol is the WebSocket subprotocol a browser offers for the
	// coordinated bridge. The bridge selects it whenever it is offered.
	CoordSubprotocol = "tau.coord.v1"
	// CoordTokenSubprotocolPrefix carries a bearer token as a second offered
	// subprotocol, so browsers need not put credentials in the URL. The
	// bridge never echoes it back.
	CoordTokenSubprotocolPrefix = "tau.token."

	maxCoordBridgeClients = 16
	coordBridgeIOTimeout  = 10 * time.Second
	maxBrowserIDBytes     = 256
	maxBrowserTextBytes   = 4096
)

// CoordinatedBridge relays authenticated loopback WebSocket clients to the
// local coordinator. Each browser connection becomes one coordinator client
// connection whose hello the bridge writes itself, so the role is always
// client and no browser-supplied identity or credential is forwarded.
type CoordinatedBridge struct {
	socket   string
	token    string
	tokens   *TokenStore
	addr     string
	listener net.Listener
	server   *http.Server
	upgrader websocket.Upgrader
	dial     func(ctx context.Context, socket string, hello coord.Frame) (*coord.Link, coord.Frame, error)
	// slots bounds concurrent /rpc handlers, including live relays.
	slots chan struct{}
	// ctx is set by Run before serving starts and is canceled on shutdown.
	ctx context.Context
}

// NewCoordinatedBridge binds a loopback-only bridge to the coordinator socket
// without serving it. It requires a static token or a token store.
func NewCoordinatedBridge(addr, socket, token string, store *TokenStore) (*CoordinatedBridge, error) {
	if strings.TrimSpace(token) == "" {
		token = ""
	}
	if token == "" && store == nil {
		return nil, errors.New("websocket token is required")
	}
	if !filepath.IsAbs(socket) {
		return nil, errors.New("coordinator socket path must be absolute")
	}
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("websocket address: %w", err)
	}
	if !loopbackHost(host) {
		return nil, errors.New("coordinated WebSocket access is loopback-only; listen on 127.0.0.1, [::1], or localhost")
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen websocket bridge: %w", err)
	}
	if tcp, ok := listener.Addr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
		err := fmt.Errorf("websocket bridge bound non-loopback address %s", listener.Addr())
		if closeErr := listener.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}
	b := &CoordinatedBridge{
		socket:   socket,
		token:    token,
		tokens:   store,
		addr:     listener.Addr().String(),
		listener: listener,
		slots:    make(chan struct{}, maxCoordBridgeClients),
		dial:     coord.Dial,
	}
	b.upgrader = websocket.Upgrader{
		HandshakeTimeout: coordBridgeIOTimeout,
		Subprotocols:     []string{CoordSubprotocol},
		CheckOrigin:      sameOrigin,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/rpc", b.serveRPC)
	b.server = &http.Server{
		Handler:           localOnly(mux),
		ReadHeaderTimeout: coordBridgeIOTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	return b, nil
}

// Addr returns the bound bridge address.
func (b *CoordinatedBridge) Addr() string {
	if b == nil {
		return ""
	}
	return b.addr
}

// Run serves the bridge until ctx is canceled or serving fails, then closes
// every relay and waits for their handlers to return. It must be called once.
func (b *CoordinatedBridge) Run(ctx context.Context) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.ctx = ctx
	serveErr := make(chan error, 1)
	go func() {
		err := b.server.Serve(b.listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()
	select {
	case <-ctx.Done():
	case err = <-serveErr:
		serveErr = nil
		if err != nil {
			err = fmt.Errorf("serve websocket bridge: %w", err)
		}
	}
	// Cancel first so pending coordinator dials and relays unwind before
	// Shutdown waits on handlers that have not yet hijacked.
	cancel()
	shutdownCtx, stop := context.WithTimeout(context.Background(), coordBridgeIOTimeout)
	defer stop()
	if shutdownErr := b.server.Shutdown(shutdownCtx); shutdownErr != nil {
		err = errors.Join(err, fmt.Errorf("shutdown websocket bridge: %w", shutdownErr))
	}
	if serveErr != nil {
		if e := <-serveErr; e != nil {
			err = errors.Join(err, fmt.Errorf("serve websocket bridge: %w", e))
		}
	}
	// Hijacked relays are invisible to Shutdown; filling every slot waits
	// for them and refuses late handlers.
	for range cap(b.slots) {
		b.slots <- struct{}{}
	}
	return err
}

func (b *CoordinatedBridge) serveRPC(w http.ResponseWriter, r *http.Request) {
	select {
	case b.slots <- struct{}{}:
	default:
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	defer func() { <-b.slots }()
	if !sameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	token := coordBridgeToken(r)
	if !b.authorized(token) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !websocket.IsWebSocketUpgrade(r) {
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return
	}
	guard := b.guard(token)
	dialCtx, cancel := context.WithTimeout(b.ctx, coordBridgeIOTimeout)
	link, welcome, err := b.dial(dialCtx, b.socket, coord.Frame{Role: coord.RoleClient, Operations: []string{coord.OperationInstanceNodes, coord.OperationNodeStart}})
	cancel()
	if err != nil {
		http.Error(w, "coordinator unavailable", http.StatusServiceUnavailable)
		return
	}
	// A device revoked while the coordinator dial was pending must not be
	// upgraded or shown the welcome.
	if guard != nil && !guard() {
		closeCoordLink(link)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := b.upgrader.Upgrade(w, r, nil)
	if err != nil {
		closeCoordLink(link)
		return
	}
	b.relay(conn, link, welcome, guard)
}

func closeCoordLink(link *coord.Link) {
	if err := link.Close(); err != nil {
		coordBridgeLog("close coordinator link: %v", err)
	}
}

// relay pumps frames both ways until either side closes, the token is
// revoked, or the bridge stops. It returns after both directions finish.
func (b *CoordinatedBridge) relay(conn *websocket.Conn, link *coord.Link, welcome coord.Frame, guard func() bool) {
	sock := &relaySocket{conn: conn}
	var once sync.Once
	closeAll := func() {
		once.Do(func() {
			if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				coordBridgeLog("close websocket: %v", err)
			}
			if err := link.Close(); err != nil {
				coordBridgeLog("close coordinator link: %v", err)
			}
		})
	}
	stop := context.AfterFunc(b.ctx, func() {
		sock.closeWith(websocket.CloseGoingAway, "bridge stopping")
		closeAll()
	})
	defer stop()

	outbound := make(chan struct{})
	go func() {
		defer close(outbound)
		defer closeAll()
		if guard != nil && !guard() {
			sock.closeWith(websocket.ClosePolicyViolation, "token revoked")
			return
		}
		// Saved sessions don't cross the bridge, so neither does listing or
		// copying them across nodes. Nothing runs outside the sandbox through
		// it either, here or on a node.
		welcome.Operations = slices.DeleteFunc(welcome.Operations, func(op string) bool {
			return op == coord.TypeSessionDirectory || op == coord.TypeLocateSession || op == coord.OperationSavedSessionLaunch ||
				op == coord.TypeListSessions || op == coord.OperationNodeSessions || op == coord.TypeStartUnsafeInstance || op == coord.OperationNodeUnsafe
		})
		if err := sock.send(welcome); err != nil {
			return
		}
		for {
			f, err := link.Read()
			if err != nil {
				sock.closeWith(websocket.CloseGoingAway, "coordinator link closed")
				return
			}
			if guard != nil && !guard() {
				sock.closeWith(websocket.ClosePolicyViolation, "token revoked")
				return
			}
			if err := sock.send(f); err != nil {
				return
			}
		}
	}()

	conn.SetReadLimit(coord.MaxFrameBytes - 1)
	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if guard != nil && !guard() {
			sock.closeWith(websocket.ClosePolicyViolation, "token revoked")
			break
		}
		if messageType != websocket.TextMessage {
			sock.closeWith(websocket.CloseUnsupportedData, "one JSON text frame per message")
			break
		}
		f, rejection := parseBrowserFrame(data)
		if rejection == nil {
			err = link.Send(f)
			if errors.Is(err, coord.ErrFrameTooLarge) {
				rejection = &coord.Error{Code: coord.CodeLimitExceeded, Message: "frame exceeds limit"}
			} else if err != nil {
				break
			}
		}
		if rejection != nil {
			if err := sock.send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, InstanceID: f.InstanceID, Error: rejection}); err != nil {
				break
			}
		}
	}
	closeAll()
	<-outbound
}

// browserFrame lists the only fields a browser may set. Role, version,
// token, client and worker identities are dropped by decoding. RequestID is
// a correlation identifier the coordinator validates; it grants nothing.
type browserFrame struct {
	Type       string            `json:"type"`
	ID         string            `json:"id"`
	RequestID  string            `json:"request_id"`
	InstanceID string            `json:"instance_id"`
	CWD        string            `json:"cwd"`
	Command    json.RawMessage   `json:"command"`
	Node       string            `json:"node"`
	Action     string            `json:"action"`
	Capture    string            `json:"capture"`
	Run        *coord.CommandRun `json:"run"`
	Acked      int               `json:"acked"`
	NoSync     bool              `json:"no_sync"`
	Trust      string            `json:"trust"`
}

// parseBrowserFrame turns one browser message into a client operation. On
// rejection, the returned frame carries only identifiers safe to echo.
func parseBrowserFrame(data []byte) (coord.Frame, *coord.Error) {
	var in browserFrame
	if err := json.Unmarshal(data, &in); err != nil {
		return coord.Frame{}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "message must be one JSON object"}
	}
	if len(in.ID) > maxBrowserIDBytes || len(in.InstanceID) > maxBrowserIDBytes || len(in.Node) > maxBrowserIDBytes || len(in.Action) > maxBrowserIDBytes ||
		len(in.Trust) > maxBrowserIDBytes {
		return coord.Frame{}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "identifier exceeds limit"}
	}
	if in.RequestID != "" && !coord.ValidOperationRequestID(in.Type, in.RequestID) {
		return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "invalid request_id for operation"}
	}
	if in.Type == coord.TypeStartUnsafeInstance && in.Node != "" {
		return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeUnavailable, Message: "starting an instance on another node isn't available through this bridge"}
	}
	if in.Type != coord.TypeStartInstance && (in.NoSync || in.Trust != "") {
		return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "no_sync and trust apply only to start_instance"}
	}
	if in.Trust != "" && in.Trust != coord.TrustYes && in.Trust != coord.TrustNo {
		return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "trust must be yes or no"}
	}
	f := coord.Frame{Type: in.Type, ID: in.ID, RequestID: in.RequestID, InstanceID: in.InstanceID}
	switch in.Type {
	case coord.TypeListInstances, coord.TypeListNodes, coord.TypeSyncProject, coord.TypeWatchInstances, coord.TypeUnwatchInstances, coord.TypeStartInstance, coord.TypeAttach,
		coord.TypeDetach, coord.TypeCommand, coord.TypeStopInstance, coord.TypeRunCommand, coord.TypeCancelCommand, coord.TypeCommandAck:
	default:
		return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "unsupported client operation"}
	}
	if len(in.CWD) > maxBrowserTextBytes {
		return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "cwd exceeds limit"}
	}
	switch in.Type {
	case coord.TypeRunCommand, coord.TypeCancelCommand, coord.TypeCommandAck:
		return parseCommandFrame(in)
	}
	f.CWD, f.Command = in.CWD, in.Command
	if in.Type == coord.TypeSyncProject {
		// The coordinator drops the whole link over a malformed frame, which
		// would cut off this browser's other requests.
		if !coord.ValidCapture(in.Capture) {
			return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "capture must be at most 64 letters, digits or hyphens"}
		}
		f.Node, f.Action, f.Capture = in.Node, in.Action, in.Capture
	}
	if in.Type == coord.TypeStartInstance {
		f.Node, f.NoSync, f.Trust = in.Node, in.NoSync, in.Trust
	}
	return f, nil
}

// parseCommandFrame builds a run_command, cancel_command or command_ack
// frame. Like a malformed sync_project, a frame the coordinator would reject
// costs the browser its whole connection, so it is refused here. Only
// run_command keeps request_id: the other two get no reply to echo it on.
func parseCommandFrame(in browserFrame) (coord.Frame, *coord.Error) {
	refuse := func(msg string) (coord.Frame, *coord.Error) {
		return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeInvalidFrame, Message: msg}
	}
	f := coord.Frame{Type: in.Type, ID: in.ID}
	switch in.Type {
	case coord.TypeRunCommand:
		if msg := commandRunProblem(in.Run); msg != "" {
			return refuse(msg)
		}
		if in.Run.Unsafe {
			return coord.Frame{ID: in.ID, InstanceID: in.InstanceID}, &coord.Error{Code: coord.CodeUnavailable, Message: "running a command outside the sandbox isn't available through this bridge"}
		}
		f.RequestID, f.Node, f.CWD, f.Run = in.RequestID, in.Node, in.CWD, in.Run
	case coord.TypeCommandAck:
		if in.Acked < 0 || in.Acked > coord.CommandWindow {
			return refuse(fmt.Sprintf("acked must be between 0 and %d", coord.CommandWindow))
		}
		f.Acked = in.Acked
	}
	return f, nil
}

// commandRunProblem describes why the coordinator would reject run, or
// returns the empty string.
func commandRunProblem(run *coord.CommandRun) string {
	switch {
	case run == nil:
		return "run_command requires run"
	case strings.TrimSpace(run.Command) == "":
		return "command is empty"
	case len(run.Command) > coord.MaxCommandBytes:
		return fmt.Sprintf("command exceeds %d bytes", coord.MaxCommandBytes)
	case len(run.Results) > coord.MaxCommandResults:
		return fmt.Sprintf("more than %d result files", coord.MaxCommandResults)
	case run.TimeoutMS < 0:
		return "timeout_ms must not be negative"
	}
	for _, path := range run.Results {
		if !coord.ValidResultPath(path) {
			return fmt.Sprintf("result path %.80q must be a clean relative path outside .git", path)
		}
	}
	return ""
}

// relaySocket serializes data writes; gorilla allows control frames and
// Close concurrently with them.
type relaySocket struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (s *relaySocket) send(f coord.Frame) error {
	f.Token = ""
	data, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("encode frame: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.conn.SetWriteDeadline(time.Now().Add(coordBridgeIOTimeout)); err != nil {
		return err
	}
	return s.conn.WriteMessage(websocket.TextMessage, data)
}

func (s *relaySocket) closeWith(code int, reason string) {
	err := s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	if err != nil && !errors.Is(err, websocket.ErrCloseSent) && !errors.Is(err, net.ErrClosed) {
		coordBridgeLog("send websocket close: %v", err)
	}
}

// coordBridgeToken returns the one credential carried by a bearer header or
// a token subprotocol. Query tokens are refused so secrets stay out of URLs
// and logs, and ambiguous or non-bearer credentials yield no token.
func coordBridgeToken(r *http.Request) string {
	if r.URL.Query().Has("token") {
		return ""
	}
	var tokens []string
	for _, header := range r.Header.Values("Authorization") {
		token, ok := strings.CutPrefix(header, "Bearer ")
		if !ok {
			return ""
		}
		tokens = append(tokens, token)
	}
	for _, protocol := range websocket.Subprotocols(r) {
		if token, ok := strings.CutPrefix(protocol, CoordTokenSubprotocolPrefix); ok {
			tokens = append(tokens, token)
		}
	}
	if len(tokens) != 1 {
		return ""
	}
	return tokens[0]
}

func (b *CoordinatedBridge) authorized(token string) bool {
	if token == "" {
		return false
	}
	if b.token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(b.token)) == 1 {
		return true
	}
	return b.tokens != nil && b.tokens.Contains(token)
}

// guard returns a revocation check for store device tokens. The static token
// cannot be revoked without a restart, so it gets none.
func (b *CoordinatedBridge) guard(token string) func() bool {
	if b.tokens == nil || (b.token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(b.token)) == 1) {
		return nil
	}
	return func() bool { return b.tokens.Contains(token) }
}

// localOnly refuses requests whose Host is not a loopback name, which
// defeats DNS rebinding against the loopback listener.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if !loopbackHost(host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func loopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sameOrigin admits native clients that send no Origin header, and browsers
// only when exactly one Origin names the bridge's own canonical loopback
// origin: same scheme, host and port, with no path or other decoration. Opaque ("null"), empty and repeated origins fail.
func sameOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if !loopbackHost(host) {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return origins[0] == scheme+"://"+r.Host
}

func coordBridgeLog(format string, args ...any) {
	if _, err := fmt.Fprintf(os.Stderr, "tau websocket bridge: "+format+"\n", args...); err != nil {
		return
	}
}
