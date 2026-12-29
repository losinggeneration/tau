package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/losinggeneration/tau/rpc/coord"
)

type relayWorker struct {
	link     *coord.Link
	commands chan coord.Frame
}

type relayHarness struct {
	socket  string
	cwd     string
	store   *TokenStore
	static  string
	bridge  *CoordinatedBridge
	workers chan *relayWorker
}

// relaySocketDir returns a private directory short enough for a Unix socket.
func relaySocketDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if len(dir) > 80 {
		var err error
		if dir, err = os.MkdirTemp("/tmp", "relay"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(dir); err != nil {
				t.Error(err)
			}
		})
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// startRelay runs a real coordinator whose launcher registers an in-process
// fake worker, plus a coordinated bridge in front of it.
func startRelay(t *testing.T) *relayHarness {
	t.Helper()
	return startRelayWith(t, nil)
}

// startRelayWith lets configure adjust the bridge before it serves.
func startRelayWith(t *testing.T, configure func(*relayHarness)) *relayHarness {
	t.Helper()
	h := &relayHarness{
		socket:  filepath.Join(relaySocketDir(t), "c.sock"),
		cwd:     t.TempDir(),
		store:   NewTokenStore(filepath.Join(t.TempDir(), "tokens.json")),
		static:  "static-secret",
		workers: make(chan *relayWorker, 4),
	}
	if resolved, err := filepath.EvalSymlinks(h.cwd); err == nil {
		h.cwd = resolved
	}
	launch := func(ctx context.Context, req coord.LaunchRequest) error {
		dialCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		link, _, err := coord.Dial(dialCtx, coord.WorkerSocketPath(h.socket), coord.Frame{
			Role:  coord.RoleWorker,
			Token: req.Token,
			Instance: &coord.Instance{
				ID: req.InstanceID, NodeID: "node", SessionID: "session-" + req.InstanceID, CWD: req.CWD, LaunchRequestID: req.LaunchRequestID,
			},
		})
		if err != nil {
			return err
		}
		w := &relayWorker{link: link, commands: make(chan coord.Frame, 16)}
		go w.serve()
		h.workers <- w
		return nil
	}
	coordCtx, stopCoord := context.WithCancel(context.Background())
	coordDone := make(chan error, 1)
	go func() { coordDone <- coord.Run(coordCtx, h.socket, launch) }()
	t.Cleanup(func() {
		stopCoord()
		select {
		case err := <-coordDone:
			if err != nil {
				t.Errorf("coordinator: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("coordinator did not stop")
		}
	})
	waitForSocket(t, h.socket)

	bridge, err := NewCoordinatedBridge("127.0.0.1:0", h.socket, h.static, h.store)
	if err != nil {
		t.Fatalf("new coordinated bridge: %v", err)
	}
	h.bridge = bridge
	if configure != nil {
		configure(h)
	}
	bridgeCtx, stopBridge := context.WithCancel(context.Background())
	bridgeDone := make(chan error, 1)
	go func() { bridgeDone <- bridge.Run(bridgeCtx) }()
	t.Cleanup(func() {
		stopBridge()
		select {
		case err := <-bridgeDone:
			if err != nil {
				t.Errorf("bridge: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("bridge did not stop")
		}
	})
	return h
}

func waitForSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if info, err := os.Stat(path); err == nil && info.Mode().Type() == os.ModeSocket {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("coordinator socket did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (w *relayWorker) serve() {
	defer func() {
		if err := w.link.Close(); err != nil {
			return
		}
	}()
	for {
		f, err := w.link.Read()
		if err != nil {
			return
		}
		if f.Type != coord.TypeCommand {
			continue
		}
		w.commands <- f
		result, err := json.Marshal(map[string]any{"type": "response", "id": f.ID, "ok": true})
		if err != nil {
			return
		}
		if err := w.link.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Result: result}); err != nil {
			return
		}
	}
}

func (w *relayWorker) emit(t *testing.T, event string) {
	t.Helper()
	if err := w.link.Send(coord.Frame{Type: coord.TypeEvent, Event: json.RawMessage(event)}); err != nil {
		t.Fatalf("emit event: %v", err)
	}
}

func (h *relayHarness) url() string { return "ws://" + h.bridge.Addr() + "/rpc" }

func (h *relayHarness) dial(t *testing.T, dialer *websocket.Dialer, header http.Header) *websocket.Conn {
	t.Helper()
	conn, resp, err := dialer.Dial(h.url(), header)
	if err != nil {
		t.Fatalf("dial bridge: %v (%v)", err, resp)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil && !strings.Contains(err.Error(), "closed") {
			t.Error(err)
		}
	})
	return conn
}

func (h *relayHarness) dialDevice(t *testing.T, token string) *websocket.Conn {
	t.Helper()
	conn := h.dial(t, &websocket.Dialer{Subprotocols: []string{CoordSubprotocol, CoordTokenSubprotocolPrefix + token}}, nil)
	if conn.Subprotocol() != CoordSubprotocol {
		t.Fatalf("subprotocol = %q, want %q", conn.Subprotocol(), CoordSubprotocol)
	}
	return conn
}

func (h *relayHarness) worker(t *testing.T) *relayWorker {
	t.Helper()
	select {
	case w := <-h.workers:
		return w
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not register")
		return nil
	}
}

func relayRead(t *testing.T, conn *websocket.Conn) (map[string]any, string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read relay: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatalf("relay message %q: %v", data, err)
	}
	return obj, string(data)
}

func relayResponse(t *testing.T, conn *websocket.Conn, id string) map[string]any {
	t.Helper()
	for {
		obj, _ := relayRead(t, conn)
		if obj["type"] == coord.TypeResponse && obj["id"] == id {
			return obj
		}
	}
}

func relaySend(t *testing.T, conn *websocket.Conn, frame string) {
	t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
		t.Fatalf("write relay: %v", err)
	}
}

func relayClosed(t *testing.T, conn *websocket.Conn, code int) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, data, err := conn.ReadMessage()
		if err == nil {
			if strings.Contains(string(data), `"type":"event"`) {
				t.Fatalf("event relayed after close condition: %s", data)
			}
			continue
		}
		if !websocket.IsCloseError(err, code) {
			t.Fatalf("close = %v, want code %d", err, code)
		}
		return
	}
}

func TestCoordinatedBridgeClientsShareCoordinator(t *testing.T) {
	h := startRelay(t)
	device, err := h.store.Add("phone")
	if err != nil {
		t.Fatal(err)
	}
	a := h.dialDevice(t, device.Token)
	b := h.dial(t, websocket.DefaultDialer, http.Header{"Authorization": {"Bearer " + h.static}})

	welcomeA, rawA := relayRead(t, a)
	welcomeB, _ := relayRead(t, b)
	if welcomeA["type"] != coord.TypeWelcome || welcomeA["role"] != coord.RoleClient || welcomeB["role"] != coord.RoleClient {
		t.Fatalf("welcomes = %v / %v, want client role", welcomeA, welcomeB)
	}
	if welcomeA["client_id"] == "" || welcomeA["client_id"] == welcomeB["client_id"] {
		t.Fatalf("clients share identity: %v / %v", welcomeA["client_id"], welcomeB["client_id"])
	}
	if strings.Contains(rawA, device.Token) {
		t.Fatalf("welcome leaked credential: %s", rawA)
	}

	// Credentials and worker identity a browser smuggles in are dropped.
	start, err := json.Marshal(map[string]any{
		"type": "start_instance", "id": "start", "request_id": uuid.Must(uuid.NewV7()).String(), "cwd": h.cwd,
		"role": "worker", "token": device.Token, "client_id": "spoof",
		"instance": map[string]any{"instance_id": "forged", "node_id": "evil"},
	})
	if err != nil {
		t.Fatal(err)
	}
	relaySend(t, a, string(start))
	started := relayResponse(t, a, "start")
	instance, _ := started["instance_id"].(string)
	if started["error"] != nil || instance == "" || instance == "forged" {
		t.Fatalf("start = %v", started)
	}
	w := h.worker(t)

	relaySend(t, b, `{"type":"list_instances","id":"list"}`)
	listed := relayResponse(t, b, "list")
	if instances, _ := listed["instances"].([]any); len(instances) != 1 {
		t.Fatalf("list from second client = %v, want shared instance", listed)
	}
	relaySend(t, b, `{"type":"attach","id":"attach","instance_id":"`+instance+`"}`)
	if attached := relayResponse(t, b, "attach"); attached["error"] != nil {
		t.Fatalf("attach = %v", attached)
	}

	relaySend(t, a, `{"type":"command","id":"cmd","instance_id":"`+instance+`","client_id":"spoof","token":"x","command":{"type":"get_state"}}`)
	if resp := relayResponse(t, a, "cmd"); resp["error"] != nil || resp["instance_id"] != instance {
		t.Fatalf("command response = %v", resp)
	}
	select {
	case cmd := <-w.commands:
		if cmd.ClientID != welcomeA["client_id"] || cmd.Token != "" {
			t.Fatalf("worker saw client %q token %q, want bridge-assigned identity %q", cmd.ClientID, cmd.Token, welcomeA["client_id"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not receive command")
	}

	w.emit(t, `{"type":"text_delta","delta":"hi"}`)
	event, raw := relayRead(t, b)
	if event["type"] != coord.TypeEvent || event["instance_id"] != instance || !strings.Contains(raw, `"delta":"hi"`) {
		t.Fatalf("subscriber event = %s", raw)
	}
}

func TestCoordinatedBridgeRelaysRequestCorrelationWithoutTrust(t *testing.T) {
	h := startRelay(t)
	auth := http.Header{"Authorization": {"Bearer " + h.static}}
	a := h.dial(t, websocket.DefaultDialer, auth)
	b := h.dial(t, websocket.DefaultDialer, auth)
	welcomeA, _ := relayRead(t, a)
	relayRead(t, b)

	launchID := uuid.Must(uuid.NewV7()).String()
	relaySend(t, a, `{"type":"start_instance","id":"start","request_id":"`+launchID+`","client_id":"spoof","cwd":"`+h.cwd+`"}`)
	started := relayResponse(t, a, "start")
	instance, _ := started["instance_id"].(string)
	summary, _ := started["instance"].(map[string]any)
	if started["error"] != nil || started["request_id"] != launchID || summary["launch_request_id"] != launchID || instance == launchID {
		t.Fatalf("start = %v", started)
	}
	w := h.worker(t)

	// Another client of the same user reconciles the launch by its retained ID.
	relaySend(t, b, `{"type":"list_instances","id":"list"}`)
	listed, _ := relayResponse(t, b, "list")["instances"].([]any)
	if len(listed) != 1 {
		t.Fatalf("listed = %v", listed)
	}
	if entry, _ := listed[0].(map[string]any); entry["launch_request_id"] != launchID {
		t.Fatalf("listed = %v", listed)
	}

	commandID := uuid.NewString()
	relaySend(t, a, `{"type":"command","id":"cmd","request_id":"`+commandID+`","client_id":"spoof","instance_id":"`+instance+`","command":{"type":"get_state"}}`)
	if resp := relayResponse(t, a, "cmd"); resp["error"] != nil || resp["request_id"] != commandID {
		t.Fatalf("command response = %v", resp)
	}
	select {
	case cmd := <-w.commands:
		if cmd.RequestID != commandID || cmd.ClientID != welcomeA["client_id"] || cmd.InstanceID != instance {
			t.Fatalf("worker command = %+v, want request %q from %q", cmd, commandID, welcomeA["client_id"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not receive command")
	}

	relaySend(t, a, `{"type":"command","id":"long","request_id":"`+strings.Repeat("x", 300)+`","instance_id":"`+instance+`","command":{"type":"get_state"}}`)
	if resp := relayResponse(t, a, "long"); resp["error"] == nil || resp["request_id"] != nil {
		t.Fatalf("oversized request id = %v, want rejection", resp)
	}
	relaySend(t, a, `{"type":"command","id":"bad","request_id":"not-a-uuid","instance_id":"`+instance+`","command":{"type":"get_state"}}`)
	if resp := relayResponse(t, a, "bad"); resp["error"] == nil || resp["request_id"] != nil {
		t.Fatalf("non-UUID request id = %v, want rejection", resp)
	}
}

func TestCoordinatedBridgeRejectsUnauthorizedRequests(t *testing.T) {
	h := startRelay(t)
	cases := []struct {
		name   string
		url    string
		header http.Header
		want   int
	}{
		{"no token", h.url(), nil, http.StatusUnauthorized},
		{"wrong token", h.url(), http.Header{"Authorization": {"Bearer nope"}}, http.StatusUnauthorized},
		{"valid query token", h.url() + "?token=" + h.static, nil, http.StatusUnauthorized},
		{"query token beside header", h.url() + "?token=" + h.static, http.Header{"Authorization": {"Bearer " + h.static}}, http.StatusUnauthorized},
		{"foreign origin", h.url(), http.Header{"Authorization": {"Bearer " + h.static}, "Origin": {"http://evil.example"}}, http.StatusForbidden},
		{"cross-scheme origin", h.url(), http.Header{"Authorization": {"Bearer " + h.static}, "Origin": {"https://" + h.bridge.Addr()}}, http.StatusForbidden},
		{"null origin", h.url(), http.Header{"Authorization": {"Bearer " + h.static}, "Origin": {"null"}}, http.StatusForbidden},
		{"repeated origin", h.url(), http.Header{"Authorization": {"Bearer " + h.static}, "Origin": {"http://" + h.bridge.Addr(), "http://" + h.bridge.Addr()}}, http.StatusForbidden},
		{"rebound host", h.url(), http.Header{"Authorization": {"Bearer " + h.static}, "Host": {"evil.example"}}, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, resp, err := websocket.DefaultDialer.Dial(tc.url, tc.header)
			if err == nil {
				if closeErr := conn.Close(); closeErr != nil {
					t.Error(closeErr)
				}
				t.Fatal("dial succeeded")
			}
			if resp == nil || resp.StatusCode != tc.want {
				t.Fatalf("response = %v, want %d", resp, tc.want)
			}
		})
	}
	// A same-origin page offering its credential as a subprotocol connects.
	dialer := &websocket.Dialer{Subprotocols: []string{CoordSubprotocol, CoordTokenSubprotocolPrefix + h.static}}
	conn, resp, err := dialer.Dial(h.url(), http.Header{"Origin": {"http://" + h.bridge.Addr()}})
	if err != nil {
		t.Fatalf("same-origin dial: %v (%v)", err, resp)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}()
	if welcome, _ := relayRead(t, conn); welcome["type"] != coord.TypeWelcome {
		t.Fatalf("same-origin connection received %v", welcome)
	}
}

func TestCoordinatedBridgeOriginPolicy(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		origins []string
		want    bool
	}{
		{"native client without origin", "127.0.0.1:8080", nil, true},
		{"same origin", "127.0.0.1:8080", []string{"http://127.0.0.1:8080"}, true},
		{"same localhost origin", "localhost:8080", []string{"http://localhost:8080"}, true},
		{"same ipv6 origin", "[::1]:8080", []string{"http://[::1]:8080"}, true},
		{"https scheme", "127.0.0.1:8080", []string{"https://127.0.0.1:8080"}, false},
		{"websocket scheme", "127.0.0.1:8080", []string{"ws://127.0.0.1:8080"}, false},
		{"uppercase scheme", "127.0.0.1:8080", []string{"HTTP://127.0.0.1:8080"}, false},
		{"other port", "127.0.0.1:8080", []string{"http://127.0.0.1:8081"}, false},
		{"missing port", "127.0.0.1:8080", []string{"http://127.0.0.1"}, false},
		{"other loopback name", "127.0.0.1:8080", []string{"http://localhost:8080"}, false},
		{"foreign host", "127.0.0.1:8080", []string{"http://evil.example:8080"}, false},
		{"trailing slash", "127.0.0.1:8080", []string{"http://127.0.0.1:8080/"}, false},
		{"path", "127.0.0.1:8080", []string{"http://127.0.0.1:8080/rpc"}, false},
		{"query", "127.0.0.1:8080", []string{"http://127.0.0.1:8080?x=1"}, false},
		{"userinfo", "127.0.0.1:8080", []string{"http://user@127.0.0.1:8080"}, false},
		{"padded", "127.0.0.1:8080", []string{" http://127.0.0.1:8080"}, false},
		{"null", "127.0.0.1:8080", []string{"null"}, false},
		{"empty", "127.0.0.1:8080", []string{""}, false},
		{"comma list", "127.0.0.1:8080", []string{"http://127.0.0.1:8080, http://127.0.0.1:8080"}, false},
		{"repeated", "127.0.0.1:8080", []string{"http://127.0.0.1:8080", "http://127.0.0.1:8080"}, false},
		{"non-loopback host", "example.com:8080", []string{"http://example.com:8080"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/rpc", nil)
			if tc.origins != nil {
				r.Header["Origin"] = tc.origins
			}
			if got := sameOrigin(r); got != tc.want {
				t.Fatalf("sameOrigin(%q on %s) = %t, want %t", tc.origins, tc.host, got, tc.want)
			}
		})
	}
}

func TestCoordinatedBridgeTokenSources(t *testing.T) {
	protocol := "Sec-WebSocket-Protocol"
	cases := []struct {
		name   string
		target string
		header http.Header
		want   string
	}{
		{"bearer header", "/rpc", http.Header{"Authorization": {"Bearer secret"}}, "secret"},
		{"token subprotocol", "/rpc", http.Header{protocol: {CoordSubprotocol + ", " + CoordTokenSubprotocolPrefix + "secret"}}, "secret"},
		{"none", "/rpc", nil, ""},
		{"query token", "/rpc?token=secret", nil, ""},
		{"query token beside header", "/rpc?token=secret", http.Header{"Authorization": {"Bearer secret"}}, ""},
		{"non-bearer header", "/rpc", http.Header{"Authorization": {"Basic secret"}}, ""},
		{"repeated header", "/rpc", http.Header{"Authorization": {"Bearer secret", "Bearer secret"}}, ""},
		{"header and subprotocol", "/rpc", http.Header{"Authorization": {"Bearer secret"}, protocol: {CoordTokenSubprotocolPrefix + "secret"}}, ""},
		{"two subprotocol tokens", "/rpc", http.Header{protocol: {CoordTokenSubprotocolPrefix + "a, " + CoordTokenSubprotocolPrefix + "b"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+tc.target, nil)
			for k, v := range tc.header {
				r.Header[http.CanonicalHeaderKey(k)] = v
			}
			if got := coordBridgeToken(r); got != tc.want {
				t.Fatalf("token = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCoordinatedBridgeRechecksDeviceAfterDial(t *testing.T) {
	h := startRelayWith(t, func(h *relayHarness) {
		h.bridge.dial = func(ctx context.Context, socket string, hello coord.Frame) (*coord.Link, coord.Frame, error) {
			link, welcome, err := coord.Dial(ctx, socket, hello)
			if _, revokeErr := h.store.Revoke("phone"); revokeErr != nil {
				t.Errorf("revoke during dial: %v", revokeErr)
			}
			return link, welcome, err
		}
	})
	phone, err := h.store.Add("phone")
	if err != nil {
		t.Fatal(err)
	}
	dialer := &websocket.Dialer{Subprotocols: []string{CoordSubprotocol, CoordTokenSubprotocolPrefix + phone.Token}}
	conn, resp, err := dialer.Dial(h.url(), nil)
	if err == nil {
		if closeErr := conn.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatal("device revoked during dial was upgraded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("response = %v, want %d", resp, http.StatusUnauthorized)
	}
	if h.store.Contains(phone.Token) {
		t.Fatal("dial hook did not revoke the device")
	}

	// The static token cannot be revoked, so it still connects.
	static := h.dial(t, websocket.DefaultDialer, http.Header{"Authorization": {"Bearer " + h.static}})
	if welcome, _ := relayRead(t, static); welcome["type"] != coord.TypeWelcome {
		t.Fatalf("static connection received %v", welcome)
	}
}

func TestCoordinatedBridgeServesOnlyRPC(t *testing.T) {
	h := startRelay(t)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for _, path := range []string{"/", "/app.js", "/manifest.webmanifest", "/sw.js"} {
		resp, err := client.Get("http://" + h.bridge.Addr() + path)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestCoordinatedBridgeRevocationCutsBothDirections(t *testing.T) {
	h := startRelay(t)
	phone, err := h.store.Add("phone")
	if err != nil {
		t.Fatal(err)
	}
	laptop, err := h.store.Add("laptop")
	if err != nil {
		t.Fatal(err)
	}
	subscriber := h.dialDevice(t, phone.Token)
	sender := h.dialDevice(t, laptop.Token)
	relayRead(t, subscriber)
	relayRead(t, sender)

	relaySend(t, subscriber, `{"type":"start_instance","id":"start","request_id":"`+uuid.Must(uuid.NewV7()).String()+`","cwd":"`+h.cwd+`"}`)
	instance, _ := relayResponse(t, subscriber, "start")["instance_id"].(string)
	w := h.worker(t)
	relaySend(t, subscriber, `{"type":"attach","id":"attach","instance_id":"`+instance+`"}`)
	relayResponse(t, subscriber, "attach")

	for _, name := range []string{"phone", "laptop"} {
		if found, err := h.store.Revoke(name); err != nil || !found {
			t.Fatalf("revoke %s = %t, %v", name, found, err)
		}
	}
	w.emit(t, `{"type":"text_delta","delta":"secret"}`)
	relayClosed(t, subscriber, websocket.ClosePolicyViolation)

	relaySend(t, sender, `{"type":"list_instances","id":"list"}`)
	relayClosed(t, sender, websocket.ClosePolicyViolation)
}

func TestCoordinatedBridgeEnforcesMessageShape(t *testing.T) {
	h := startRelay(t)
	conn := h.dial(t, websocket.DefaultDialer, http.Header{"Authorization": {"Bearer " + h.static}})
	relayRead(t, conn)

	relaySend(t, conn, `{"type":"session_directory","id":"dir","cwd":"/tmp"}`)
	if resp := relayResponse(t, conn, "dir"); resp["error"] == nil {
		t.Fatalf("browser session directory lookup allowed: %v", resp)
	}
	relaySend(t, conn, `{"type":"hello","id":"h","role":"worker","token":"x"}`)
	if resp := relayResponse(t, conn, "h"); resp["error"] == nil {
		t.Fatalf("browser hello = %v, want rejection", resp)
	}
	relaySend(t, conn, `{"type":"list_instances","id":"a"} {"type":"list_instances","id":"b"}`)
	if obj, _ := relayRead(t, conn); obj["error"] == nil {
		t.Fatalf("two records in one message = %v, want rejection", obj)
	}
	relaySend(t, conn, `{"type":"list_instances","id":"`+strings.Repeat("x", 300)+`"}`)
	if obj, _ := relayRead(t, conn); obj["error"] == nil {
		t.Fatalf("oversized id = %v, want rejection", obj)
	}
	relaySend(t, conn, `{"type":"list_instances","id":"still-open"}`)
	if resp := relayResponse(t, conn, "still-open"); resp["error"] != nil {
		t.Fatalf("list after rejections = %v", resp)
	}

	if err := conn.WriteMessage(websocket.BinaryMessage, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	relayClosed(t, conn, websocket.CloseUnsupportedData)
}

func TestCoordinatedBridgeRelaysListNodes(t *testing.T) {
	requests := make(chan coord.Frame, 4)
	h := startRelayWith(t, func(h *relayHarness) {
		h.bridge.dial = func(context.Context, string, coord.Frame) (*coord.Link, coord.Frame, error) {
			local, remote := net.Pipe()
			go func() {
				srv := coord.NewLink(remote)
				defer func() { _ = srv.Close() }()
				for {
					f, err := srv.Read()
					if err != nil {
						return
					}
					select {
					case requests <- f:
					default:
					}
					nodes := []coord.Node{
						{Name: "local", NodeID: "node-a", State: coord.NodeConnected, Instances: 2, Local: true},
						{Name: "remote", State: coord.NodeUnreachable, Detail: "connection failed"},
					}
					if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Nodes: nodes}); err != nil {
						return
					}
				}
			}()
			welcome := coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: "bridged", Operations: []string{coord.TypeListInstances, coord.TypeListNodes}}
			return coord.NewLink(local), welcome, nil
		}
	})
	conn := h.dial(t, websocket.DefaultDialer, http.Header{"Authorization": {"Bearer " + h.static}})
	welcome, _ := relayRead(t, conn)
	if ops, _ := welcome["operations"].([]any); !slices.Contains(ops, any(coord.TypeListNodes)) {
		t.Fatalf("bridged welcome = %v, want %s advertised", welcome, coord.TypeListNodes)
	}

	relaySend(t, conn, `{"type":"list_nodes","id":"nodes"}`)
	resp := relayResponse(t, conn, "nodes")
	nodes, _ := resp["nodes"].([]any)
	if resp["error"] != nil || len(nodes) != 2 {
		t.Fatalf("list_nodes = %v", resp)
	}
	local, _ := nodes[0].(map[string]any)
	remote, _ := nodes[1].(map[string]any)
	if local["node_id"] != "node-a" || local["local"] != true || local["instances"] != float64(2) || remote["state"] != coord.NodeUnreachable || remote["detail"] != "connection failed" {
		t.Fatalf("relayed nodes = %v", nodes)
	}
	select {
	case f := <-requests:
		if f.Type != coord.TypeListNodes || f.ID != "nodes" {
			t.Fatalf("coordinator received %+v", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator did not receive list_nodes")
	}
}

func TestCoordinatedBridgeRelaysSyncProject(t *testing.T) {
	// Registered first so it runs after the bridge stops, which ends every
	// fake coordinator before the test does.
	var fakes sync.WaitGroup
	t.Cleanup(fakes.Wait)
	requests := make(chan coord.Frame, 4)
	report := coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc", Files: 2, Bytes: 64, Dropped: []string{"old"}}}, DurationMS: 30}
	h := startRelayWith(t, func(h *relayHarness) {
		h.bridge.dial = func(context.Context, string, coord.Frame) (*coord.Link, coord.Frame, error) {
			local, remote := net.Pipe()
			fakes.Go(func() {
				srv := coord.NewLink(remote)
				defer func() {
					if err := srv.Close(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
						t.Errorf("close fake coordinator link: %v", err)
					}
				}()
				for {
					f, err := srv.Read()
					if err != nil {
						return
					}
					select {
					case requests <- f:
					default:
					}
					if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Sync: &report}); err != nil {
						return
					}
				}
			})
			welcome := coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: "bridged", Operations: []string{coord.TypeListNodes, coord.TypeSyncProject}}
			return coord.NewLink(local), welcome, nil
		}
	})
	conn := h.dial(t, websocket.DefaultDialer, http.Header{"Authorization": {"Bearer " + h.static}})
	welcome, _ := relayRead(t, conn)
	if ops, _ := welcome["operations"].([]any); !slices.Contains(ops, any(coord.TypeSyncProject)) {
		t.Fatalf("bridged welcome = %v, want %s advertised", welcome, coord.TypeSyncProject)
	}

	relaySend(t, conn, `{"type":"sync_project","id":"sync","node":"n64","action":"push","cwd":"/work/a","session_id":"s","token":"t","name":"n"}`)
	resp := relayResponse(t, conn, "sync")
	got, _ := resp["sync"].(map[string]any)
	roots, _ := got["roots"].([]any)
	if resp["error"] != nil || len(roots) != 1 || got["duration_ms"] != float64(30) {
		t.Fatalf("sync_project = %v", resp)
	}
	if root, _ := roots[0].(map[string]any); root["target"] != "/home/u/work/a" || root["files"] != float64(2) || root["snapshot"] != "abc" {
		t.Fatalf("relayed root = %v", roots[0])
	}
	select {
	case f := <-requests:
		want := coord.Frame{Type: coord.TypeSyncProject, ID: "sync", Node: "n64", Action: coord.SyncPush, CWD: "/work/a"}
		if f.Type != want.Type || f.ID != want.ID || f.Node != want.Node || f.Action != want.Action || f.CWD != want.CWD ||
			f.SessionID != "" || f.Token != "" || f.Name != "" || f.Capture != "" {
			t.Fatalf("coordinator received %+v, want %+v", f, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator did not receive sync_project")
	}

	relaySend(t, conn, `{"type":"sync_project","id":"named","node":"n64","action":"fetch","cwd":"/work/a","capture":"before-sync-2"}`)
	if named := relayResponse(t, conn, "named"); named["error"] != nil {
		t.Fatalf("named fetch = %v", named)
	}
	select {
	case f := <-requests:
		if f.ID != "named" || f.Action != coord.SyncFetch || f.Capture != "before-sync-2" {
			t.Fatalf("coordinator received %+v, want capture before-sync-2", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator did not receive the named fetch")
	}

	for id, capture := range map[string]string{"slash": "refs/tau", "long": strings.Repeat("x", 65)} {
		relaySend(t, conn, `{"type":"sync_project","id":"`+id+`","node":"n64","action":"fetch","cwd":"/work/a","capture":"`+capture+`"}`)
		refused := relayResponse(t, conn, id)
		if e, _ := refused["error"].(map[string]any); e["code"] != coord.CodeInvalidFrame {
			t.Fatalf("capture %q = %v, want %s", capture, refused, coord.CodeInvalidFrame)
		}
	}

	// The refused fetches never reached the coordinator, so this is next.
	relaySend(t, conn, `{"type":"list_instances","id":"plain","node":"n64","action":"push","capture":"before-sync-2"}`)
	relayResponse(t, conn, "plain")
	select {
	case f := <-requests:
		if f.Type != coord.TypeListInstances || f.Node != "" || f.Action != "" || f.Capture != "" {
			t.Fatalf("list_instances carried sync fields: %+v", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator did not receive list_instances")
	}
}

func TestCoordinatedBridgeShowsNodeInstances(t *testing.T) {
	// Registered first so it runs after the bridge stops, which ends every
	// fake coordinator before the test does.
	var fakes sync.WaitGroup
	t.Cleanup(fakes.Wait)
	hellos := make(chan coord.Frame, 1)
	requests := make(chan coord.Frame, 4)
	h := startRelayWith(t, func(h *relayHarness) {
		h.bridge.dial = func(_ context.Context, _ string, hello coord.Frame) (*coord.Link, coord.Frame, error) {
			hellos <- hello
			local, remote := net.Pipe()
			fakes.Go(func() {
				srv := coord.NewLink(remote)
				defer func() {
					if err := srv.Close(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
						t.Errorf("close fake coordinator link: %v", err)
					}
				}()
				for {
					f, err := srv.Read()
					if err != nil {
						return
					}
					select {
					case requests <- f:
					default:
					}
					if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID}); err != nil {
						return
					}
				}
			})
			welcome := coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: "bridged", Operations: []string{
				coord.TypeListInstances, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.TypeListSessions, coord.OperationSavedSessionLaunch,
				coord.OperationNodeSessions, coord.OperationNodeUnsafe,
			}}
			return coord.NewLink(local), welcome, nil
		}
	})
	conn := h.dial(t, websocket.DefaultDialer, http.Header{"Authorization": {"Bearer " + h.static}})
	select {
	case hello := <-hellos:
		if hello.Role != coord.RoleClient || !slices.Contains(hello.Operations, coord.OperationInstanceNodes) || !slices.Contains(hello.Operations, coord.OperationNodeStart) {
			t.Fatalf("bridge hello = %+v, want a client asking for %s and %s", hello, coord.OperationInstanceNodes, coord.OperationNodeStart)
		}
		if slices.Contains(hello.Operations, coord.OperationNodeUnsafe) {
			t.Fatalf("bridge hello = %+v, want no %s", hello, coord.OperationNodeUnsafe)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bridge did not dial the coordinator")
	}
	welcome, _ := relayRead(t, conn)
	ops, _ := welcome["operations"].([]any)
	for _, op := range []string{coord.OperationInstanceNodes, coord.OperationNodeStart} {
		if !slices.Contains(ops, any(op)) {
			t.Fatalf("bridged welcome = %v, want %s kept", welcome, op)
		}
	}
	for _, op := range []string{coord.TypeListSessions, coord.OperationSavedSessionLaunch, coord.OperationNodeSessions} {
		if slices.Contains(ops, any(op)) {
			t.Fatalf("bridged welcome = %v, want saved-session operations removed", welcome)
		}
	}
	if slices.Contains(ops, any(coord.OperationNodeUnsafe)) {
		t.Fatalf("bridged welcome = %v, want %s removed", welcome, coord.OperationNodeUnsafe)
	}

	relaySend(t, conn, `{"type":"list_sessions","id":"sessions","cwd":"/work/a","node":"n64"}`)
	refused := relayResponse(t, conn, "sessions")
	if e, _ := refused["error"].(map[string]any); e["code"] != coord.CodeInvalidFrame {
		t.Fatalf("list_sessions = %v, want %s", refused, coord.CodeInvalidFrame)
	}
	relaySend(t, conn, `{"type":"list_sessions","id":"all-sessions","cwd":"/work/a","all_nodes":true}`)
	refused = relayResponse(t, conn, "all-sessions")
	if e, _ := refused["error"].(map[string]any); e["code"] != coord.CodeInvalidFrame {
		t.Fatalf("list_sessions with all_nodes = %v, want %s", refused, coord.CodeInvalidFrame)
	}

	relaySend(t, conn, `{"type":"start_unsafe_instance","id":"unsafe","cwd":"/work/a","node":"n64"}`)
	refused = relayResponse(t, conn, "unsafe")
	if e, _ := refused["error"].(map[string]any); e["code"] != coord.CodeUnavailable || e["message"] != "starting an instance on another node isn't available through this bridge" {
		t.Fatalf("start_unsafe_instance on a node = %v, want %s refusal", refused, coord.CodeUnavailable)
	}

	for id, frame := range map[string]string{
		"list-no-sync": `{"type":"list_instances","id":"list-no-sync","no_sync":true}`,
		"sync-trust":   `{"type":"sync_project","id":"sync-trust","node":"n64","action":"push","cwd":"/work/a","trust":"yes"}`,
	} {
		relaySend(t, conn, frame)
		refused = relayResponse(t, conn, id)
		if e, _ := refused["error"].(map[string]any); e["code"] != coord.CodeInvalidFrame || e["message"] != "no_sync and trust apply only to start_instance" {
			t.Fatalf("%s = %v, want %s refusal", id, refused, coord.CodeInvalidFrame)
		}
	}

	relaySend(t, conn, `{"type":"start_instance","id":"long-trust","cwd":"/work/a","node":"n64","trust":"`+strings.Repeat("y", maxBrowserIDBytes+1)+`"}`)
	if obj, _ := relayRead(t, conn); obj["error"] == nil {
		t.Fatalf("oversized trust = %v, want rejection", obj)
	}

	relaySend(t, conn, `{"type":"start_instance","id":"bad-trust","node":"n64","cwd":"/work/a","trust":"maybe"}`)
	refused = relayResponse(t, conn, "bad-trust")
	if e, _ := refused["error"].(map[string]any); e["code"] != coord.CodeInvalidFrame || e["message"] != "trust must be yes or no" {
		t.Fatalf("start_instance with trust maybe = %v, want %s refusal", refused, coord.CodeInvalidFrame)
	}

	// None of the refused frames reached the coordinator, so this is next.
	relaySend(t, conn, `{"type":"start_instance","id":"on-node","cwd":"/work/a","node":"n64","no_sync":true,"trust":"yes","session_id":"s","token":"t"}`)
	if resp := relayResponse(t, conn, "on-node"); resp["error"] != nil {
		t.Fatalf("start_instance on a node = %v", resp)
	}
	select {
	case f := <-requests:
		if f.Type != coord.TypeStartInstance || f.ID != "on-node" || f.CWD != "/work/a" || f.Node != "n64" || !f.NoSync || f.Trust != coord.TrustYes ||
			f.SessionID != "" || f.Token != "" {
			t.Fatalf("coordinator received %+v, want a start on n64 with no_sync and trust", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator did not receive the start on a node")
	}

	relaySend(t, conn, `{"type":"start_instance","id":"start","cwd":"/work/a","session_id":"s","session_node":"n64"}`)
	relayResponse(t, conn, "start")
	select {
	case f := <-requests:
		if f.Type != coord.TypeStartInstance || f.ID != "start" || f.CWD != "/work/a" || f.Node != "" || f.SessionID != "" || f.SessionNode != "" || f.NoSync || f.Trust != "" {
			t.Fatalf("coordinator received %+v, want a start without node or session", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator did not receive start_instance")
	}
}

func TestParseBrowserFrameCommands(t *testing.T) {
	encode := func(in map[string]any) []byte {
		t.Helper()
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	// Fields outside each operation's allowlist, which must never travel.
	outside := map[string]any{
		"role": "worker", "token": "t", "session_id": "s", "name": "n", "instance_id": "inst",
		"action": "push", "capture": "c", "client_id": "other", "command": map[string]any{"type": "x"},
	}
	requestID := uuid.NewString()
	for name, tc := range map[string]struct {
		in   map[string]any
		want coord.Frame
	}{
		"run": {
			in: map[string]any{"type": coord.TypeRunCommand, "id": "r1", "request_id": requestID, "node": "n64", "cwd": "/work/a", "acked": 3, "run": map[string]any{
				"command": "make test", "timeout_ms": 1500, "results": []string{"out/report.txt"}, "no_sync": true, "merge": true, "extra": "dropped",
			}},
			want: coord.Frame{Type: coord.TypeRunCommand, ID: "r1", RequestID: requestID, Node: "n64", CWD: "/work/a", Run: &coord.CommandRun{
				Command: "make test", TimeoutMS: 1500, Results: []string{"out/report.txt"}, NoSync: true, Merge: true,
			}},
		},
		"cancel": {
			in:   map[string]any{"type": coord.TypeCancelCommand, "id": "r1", "request_id": requestID, "node": "n64", "cwd": "/work/a", "acked": 2, "run": map[string]any{"command": "x"}},
			want: coord.Frame{Type: coord.TypeCancelCommand, ID: "r1"},
		},
		"ack": {
			in:   map[string]any{"type": coord.TypeCommandAck, "id": "r1", "request_id": requestID, "acked": coord.CommandWindow, "node": "n64", "cwd": "/work/a", "run": map[string]any{"command": "x"}},
			want: coord.Frame{Type: coord.TypeCommandAck, ID: "r1", Acked: coord.CommandWindow},
		},
		"zero ack": {
			in:   map[string]any{"type": coord.TypeCommandAck, "id": "r1"},
			want: coord.Frame{Type: coord.TypeCommandAck, ID: "r1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range outside {
				tc.in[k] = v
			}
			f, rejection := parseBrowserFrame(encode(tc.in))
			if rejection != nil {
				t.Fatalf("rejected: %v", rejection)
			}
			if !reflect.DeepEqual(f, tc.want) {
				t.Fatalf("frame = %+v, want %+v", f, tc.want)
			}
		})
	}

	run := func(fields map[string]any) map[string]any {
		return map[string]any{"type": coord.TypeRunCommand, "id": "r", "node": "n64", "cwd": "/work/a", "run": fields}
	}
	f, rejection := parseBrowserFrame(encode(run(map[string]any{"command": "make test", "unsafe": true})))
	if rejection == nil || rejection.Code != coord.CodeUnavailable || rejection.Message != "running a command outside the sandbox isn't available through this bridge" || f.ID != "r" || f.Run != nil {
		t.Fatalf("unsafe run_command = %+v, %v; want a %s refusal echoing only the id", f, rejection, coord.CodeUnavailable)
	}
	for name, tc := range map[string]struct {
		in   map[string]any
		want string
	}{
		"missing run":      {map[string]any{"type": coord.TypeRunCommand, "id": "r", "node": "n64", "cwd": "/work/a"}, "requires run"},
		"empty command":    {run(map[string]any{"command": ""}), "command is empty"},
		"blank command":    {run(map[string]any{"command": " \n\t"}), "command is empty"},
		"long command":     {run(map[string]any{"command": strings.Repeat("x", coord.MaxCommandBytes+1)}), "command exceeds"},
		"too many results": {run(map[string]any{"command": "true", "results": slices.Repeat([]string{"out/a"}, coord.MaxCommandResults+1)}), "result files"},
		"parent result":    {run(map[string]any{"command": "true", "results": []string{"../secret"}}), "result path"},
		"absolute result":  {run(map[string]any{"command": "true", "results": []string{"/etc/passwd"}}), "result path"},
		"git result":       {run(map[string]any{"command": "true", "results": []string{".git/config"}}), "result path"},
		"negative timeout": {run(map[string]any{"command": "true", "timeout_ms": -1}), "timeout_ms"},
		"negative ack":     {map[string]any{"type": coord.TypeCommandAck, "id": "r", "acked": -1}, "acked"},
		"large ack":        {map[string]any{"type": coord.TypeCommandAck, "id": "r", "acked": coord.CommandWindow + 1}, "acked"},
		"long cwd":         {map[string]any{"type": coord.TypeRunCommand, "id": "r", "cwd": "/" + strings.Repeat("x", maxBrowserTextBytes), "run": map[string]any{"command": "true"}}, "cwd exceeds"},
		"long node":        {map[string]any{"type": coord.TypeRunCommand, "id": "r", "node": strings.Repeat("n", maxBrowserIDBytes+1), "run": map[string]any{"command": "true"}}, "identifier exceeds"},
	} {
		t.Run(name, func(t *testing.T) {
			f, rejection := parseBrowserFrame(encode(tc.in))
			if rejection == nil || rejection.Code != coord.CodeInvalidFrame || !strings.Contains(rejection.Message, tc.want) {
				t.Fatalf("rejection = %v, want %s mentioning %q", rejection, coord.CodeInvalidFrame, tc.want)
			}
			if name != "long node" && f.ID != "r" {
				t.Fatalf("rejection echoes id %q, want r", f.ID)
			}
		})
	}
}

func TestCoordinatedBridgeRelaysRunCommand(t *testing.T) {
	// Registered first so it runs after the bridge stops, which ends every
	// fake coordinator before the test does.
	var fakes sync.WaitGroup
	t.Cleanup(fakes.Wait)
	requests := make(chan coord.Frame, 4)
	h := startRelayWith(t, func(h *relayHarness) {
		h.bridge.dial = func(context.Context, string, coord.Frame) (*coord.Link, coord.Frame, error) {
			local, remote := net.Pipe()
			fakes.Go(func() {
				srv := coord.NewLink(remote)
				defer func() {
					if err := srv.Close(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
						t.Errorf("close fake coordinator link: %v", err)
					}
				}()
				for {
					f, err := srv.Read()
					if err != nil {
						return
					}
					select {
					case requests <- f:
					default:
					}
					var reply coord.Frame
					switch f.Type {
					case coord.TypeRunCommand:
						reply = coord.Frame{Type: coord.TypeCommandUpdate, ID: f.ID, Update: &coord.CommandUpdate{Stage: coord.CommandRunning, Stdout: []byte("hi\n")}}
					case coord.TypeCommandAck:
						reply = coord.Frame{Type: coord.TypeResponse, ID: f.ID, Outcome: &coord.CommandOutcome{ExitCode: 3, DurationMS: 7}}
					default:
						continue
					}
					if err := srv.Send(reply); err != nil {
						return
					}
				}
			})
			welcome := coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: "bridged", Operations: []string{coord.TypeListNodes, coord.TypeRunCommand}}
			return coord.NewLink(local), welcome, nil
		}
	})
	conn := h.dial(t, websocket.DefaultDialer, http.Header{"Authorization": {"Bearer " + h.static}})
	welcome, _ := relayRead(t, conn)
	if ops, _ := welcome["operations"].([]any); !slices.Contains(ops, any(coord.TypeRunCommand)) {
		t.Fatalf("bridged welcome = %v, want %s advertised", welcome, coord.TypeRunCommand)
	}
	received := func() coord.Frame {
		t.Helper()
		select {
		case f := <-requests:
			return f
		case <-time.After(2 * time.Second):
			t.Fatal("coordinator received nothing")
			return coord.Frame{}
		}
	}

	relaySend(t, conn, `{"type":"run_command","id":"run","node":"n64","cwd":"/work/a","role":"worker","token":"t","run":{"command":"make test","timeout_ms":5000,"results":["out/report.txt"],"merge":true}}`)
	update, raw := relayRead(t, conn)
	if update["type"] != coord.TypeCommandUpdate || update["id"] != "run" || !strings.Contains(raw, `"stdout":"aGkK"`) || !strings.Contains(raw, `"stage":"running"`) {
		t.Fatalf("browser received %s, want the command update", raw)
	}
	f := received()
	wantRun := &coord.CommandRun{Command: "make test", TimeoutMS: 5000, Results: []string{"out/report.txt"}, Merge: true}
	if f.Type != coord.TypeRunCommand || f.ID != "run" || f.Node != "n64" || f.CWD != "/work/a" || !reflect.DeepEqual(f.Run, wantRun) || f.Role != "" || f.Token != "" {
		t.Fatalf("coordinator received %+v", f)
	}

	relaySend(t, conn, `{"type":"command_ack","id":"run","acked":1}`)
	resp := relayResponse(t, conn, "run")
	if outcome, _ := resp["outcome"].(map[string]any); resp["error"] != nil || outcome["exit_code"] != float64(3) || outcome["duration_ms"] != float64(7) {
		t.Fatalf("run_command response = %v", resp)
	}
	if f := received(); f.Type != coord.TypeCommandAck || f.ID != "run" || f.Acked != 1 {
		t.Fatalf("coordinator received %+v, want one acknowledgment", f)
	}

	relaySend(t, conn, `{"type":"run_command","id":"unsafe","node":"n64","cwd":"/work/a","run":{"command":"make test","unsafe":true}}`)
	if refused, _ := relayResponse(t, conn, "unsafe")["error"].(map[string]any); refused["code"] != coord.CodeUnavailable {
		t.Fatalf("unsafe run_command = %v, want %s", refused, coord.CodeUnavailable)
	}

	relaySend(t, conn, `{"type":"command_ack","id":"bad","acked":99}`)
	if refused, _ := relayResponse(t, conn, "bad")["error"].(map[string]any); refused["code"] != coord.CodeInvalidFrame {
		t.Fatalf("oversized acknowledgment = %v, want %s", refused, coord.CodeInvalidFrame)
	}
	relaySend(t, conn, `{"type":"list_nodes","id":"after"}`)
	if f := received(); f.Type != coord.TypeListNodes || f.ID != "after" {
		t.Fatalf("coordinator received %+v after the refused acknowledgment", f)
	}
}

func TestCoordinatedBridgeWithoutCoordinatorRefusesUpgrade(t *testing.T) {
	bridge, err := NewCoordinatedBridge("127.0.0.1:0", filepath.Join(t.TempDir(), "missing.sock"), "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bridge.Run(ctx) }()
	_, resp, err := websocket.DefaultDialer.Dial("ws://"+bridge.Addr()+"/rpc", http.Header{"Authorization": {"Bearer secret"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("dial = %v, %v; want 503", resp, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCoordinatedBridgeIsLoopbackOnly(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "c.sock")
	for _, addr := range []string{"0.0.0.0:0", ":0", "[::]:0", "example.com:0"} {
		bridge, err := NewCoordinatedBridge(addr, socket, "secret", nil)
		if err == nil {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			t.Errorf("listen %s succeeded at %s; want refusal", addr, bridge.Addr())
			if err := bridge.Run(ctx); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := NewCoordinatedBridge("127.0.0.1:0", socket, "", nil); err == nil {
		t.Fatal("bridge without credentials succeeded")
	}
}
