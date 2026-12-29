package client

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// fakeCoordinator accepts one client on a real Unix socket, completes the
// handshake, and hands the server side of the link to the test.
func fakeCoordinator(t *testing.T, eventBuffer int, opts ...CoordinatedOption) (*CoordinatedClient, *coord.Link, coord.Frame) {
	t.Helper()
	assign := func(coord.Frame) string { return "assigned" }
	if len(opts) > 0 {
		assign = func(hello coord.Frame) string { return hello.ClientID }
	}
	c, srv, hello, err := dialFake(t, eventBuffer, assign, opts...)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return c, srv, hello
}

// dialFake is fakeCoordinator with the welcome's client ID chosen by assign
// and the dial error returned.
func dialFake(t *testing.T, eventBuffer int, assign func(hello coord.Frame) string, opts ...CoordinatedOption) (*CoordinatedClient, *coord.Link, coord.Frame, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close listener: %v", err)
		}
	})

	type accepted struct {
		link  *coord.Link
		hello coord.Frame
		err   error
	}
	ready := make(chan accepted, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			ready <- accepted{err: err}
			return
		}
		link := coord.NewLink(conn)
		hello, err := link.Read()
		if err == nil {
			err = link.Send(coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, Generation: "gen-1", ClientID: assign(hello), CoordinatorTimeUnixMS: time.Now().UnixMilli()})
		}
		ready <- accepted{link: link, hello: hello, err: err}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := dialCoordinated(ctx, path, eventBuffer, opts...)
	srv := <-ready
	if srv.err != nil {
		t.Fatalf("server handshake: %v", srv.err)
	}
	if err != nil {
		t.Cleanup(func() {
			if err := srv.link.Close(); err != nil {
				t.Errorf("close server link: %v", err)
			}
		})
		return nil, srv.link, srv.hello, err
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
		if err := srv.link.Close(); err != nil {
			t.Errorf("close server link: %v", err)
		}
	})
	return c, srv.link, srv.hello, nil
}

func readFrame(t *testing.T, link *coord.Link) coord.Frame {
	t.Helper()
	type result struct {
		f   coord.Frame
		err error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := link.Read()
		ch <- result{f, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("server read: %v", r.err)
		}
		return r.f
	case <-time.After(time.Second):
		t.Fatal("server read timed out")
	}
	return coord.Frame{}
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestCoordinatedWebSocketClient(t *testing.T) {
	const token = "device-token"
	const serverMS int64 = 1735689600000
	upgrader := websocket.Upgrader{Subprotocols: []string{"tau.coord.v1"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rpc" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() {
			if err := ws.Close(); err != nil {
				t.Error(err)
			}
		}()
		if err := ws.WriteJSON(coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: "bridge-assigned", Generation: "generation", CoordinatorTimeUnixMS: serverMS}); err != nil {
			t.Error(err)
			return
		}
		var frame coord.Frame
		if err := ws.ReadJSON(&frame); err != nil {
			t.Error(err)
			return
		}
		u, err := uuid.Parse(frame.RequestID)
		sec, ns := u.Time().UnixTime()
		issued := time.Unix(sec, ns).UnixMilli()
		if frame.Type != coord.TypeStartInstance || frame.CWD != "/project" || frame.ID == "" || err != nil || u.Version() != 7 || issued < serverMS || issued > serverMS+2_000 {
			t.Errorf("unexpected start frame: %+v (issued %d)", frame, issued)
		}
		inst := coord.Instance{ID: "worker", LaunchRequestID: frame.RequestID, CWD: frame.CWD}
		if err := ws.WriteJSON(coord.Frame{Type: coord.TypeResponse, ID: frame.ID, InstanceID: inst.ID, Instance: &inst}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	endpoint := "ws" + strings.TrimPrefix(srv.URL, "http") + "/rpc"
	ctx := testContext(t)
	if _, err := NewCoordinatedWebSocketClient(ctx, endpoint, "wrong-token"); err == nil || strings.Contains(err.Error(), "wrong-token") {
		t.Fatalf("unauthorized dial error: %v", err)
	}
	c, err := NewCoordinatedWebSocketClient(ctx, endpoint, token)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}()
	if c.ClientID() != "bridge-assigned" || c.Generation() != "generation" {
		t.Fatalf("welcome: %+v", c.Welcome())
	}
	inst, err := c.StartInstance(ctx, "/project")
	if err != nil || inst.ID != "worker" {
		t.Fatalf("start: %+v, %v", inst, err)
	}
}

func TestCoordinatedClientHandshakeSendsStableClientID(t *testing.T) {
	c, _, hello := fakeCoordinator(t, coordinatedEventBuffer)
	if hello.Type != coord.TypeHello || hello.Version != coord.Version || hello.Role != coord.RoleClient {
		t.Fatalf("hello = %+v", hello)
	}
	if hello.ClientID == "" || hello.ClientID != c.ClientID() {
		t.Fatalf("hello client id %q, client reports %q", hello.ClientID, c.ClientID())
	}
	if c.Welcome().Generation != "gen-1" {
		t.Fatalf("welcome = %+v", c.Welcome())
	}
}

func TestCoordinatedClientRequiresExplicitTarget(t *testing.T) {
	c, _, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	calls := map[string]func() error{
		"attach":  func() error { return c.Attach(ctx, "") },
		"detach":  func() error { return c.Detach(ctx, "") },
		"stop":    func() error { return c.StopInstance(ctx, "") },
		"command": func() error { _, err := c.Command(ctx, "", Command{Type: "get_state"}); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrTargetRequired) {
			t.Errorf("%s error = %v, want ErrTargetRequired", name, err)
		}
	}
	if n := pendingCount(c); n != 0 {
		t.Fatalf("pending = %d, want 0", n)
	}
}

func TestCoordinatedClientWatchInstances(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	send := func(f coord.Frame) {
		t.Helper()
		if err := srv.Send(f); err != nil {
			t.Fatalf("send %s: %v", f.Type, err)
		}
	}
	type result struct {
		instances []coord.Instance
		err       error
	}
	done := make(chan result, 1)
	go func() {
		instances, err := c.WatchInstances(ctx)
		done <- result{instances, err}
	}()
	f := readFrame(t, srv)
	if f.Type != coord.TypeWatchInstances || f.InstanceID != "" {
		t.Fatalf("watch frame = %+v", f)
	}
	inst := coord.Instance{ID: "instance", SessionID: "session"}
	send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Instances: []coord.Instance{inst}})
	inst.PendingInputs = 1
	send(coord.Frame{Type: coord.TypeInstanceUpdate, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst})
	if r := <-done; r.err != nil || len(r.instances) != 1 || r.instances[0].PendingInputs != 0 {
		t.Fatalf("watch snapshot = %+v", r)
	}
	select {
	case update := <-c.Events():
		if update.Type != coord.TypeInstanceUpdate || update.Instance == nil || *update.Instance != inst {
			t.Fatalf("summary event = %+v", update)
		}
	case <-ctx.Done():
		t.Fatal("missing summary event")
	}
	unwatched := make(chan error, 1)
	go func() { unwatched <- c.UnwatchInstances(ctx) }()
	f = readFrame(t, srv)
	if f.Type != coord.TypeUnwatchInstances {
		t.Fatalf("unwatch frame = %+v", f)
	}
	send(coord.Frame{Type: coord.TypeResponse, ID: f.ID})
	if err := <-unwatched; err != nil {
		t.Fatal(err)
	}
}

func TestCoordinatedClientCommandRoundTrip(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)

	type result struct {
		resp *Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := c.Command(ctx, "inst-a", Command{ID: "cmd-1", Type: "get_state", Args: map[string]any{}})
		done <- result{resp, err}
	}()

	f := readFrame(t, srv)
	if f.Type != coord.TypeCommand || f.InstanceID != "inst-a" || f.ID == "" {
		t.Fatalf("command frame = %+v", f)
	}
	var nested Command
	if err := json.Unmarshal(f.Command, &nested); err != nil {
		t.Fatalf("nested command: %v", err)
	}
	if nested.ID != "cmd-1" || nested.Type != "get_state" {
		t.Fatalf("nested command = %+v", nested)
	}
	result1 := json.RawMessage(`{"type":"response","id":"cmd-1","ok":false,"error":{"code":"busy","message":"try later"}}`)
	if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, InstanceID: "inst-a", Result: result1}); err != nil {
		t.Fatalf("send reply: %v", err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("Command: %v", r.err)
	}
	if r.resp.OK || r.resp.Error == nil || r.resp.Error.Code != "busy" || r.resp.ID != "cmd-1" {
		t.Fatalf("response = %+v", r.resp)
	}
}

func TestCommandResponseAcceptsBareResult(t *testing.T) {
	resp, err := commandResponse("cmd-2", json.RawMessage(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("commandResponse: %v", err)
	}
	if !resp.OK || resp.ID != "cmd-2" || resp.Result["model"] != "m" {
		t.Fatalf("response = %+v", resp)
	}
}

func TestCoordinatedClientReturnsProtocolErrors(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)

	done := make(chan error, 1)
	go func() { done <- c.Attach(ctx, "missing") }()
	f := readFrame(t, srv)
	if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Error: &coord.Error{Code: coord.CodeNotFound, Message: "instance not found"}}); err != nil {
		t.Fatalf("send reply: %v", err)
	}
	err := <-done
	var perr *coord.Error
	if !errors.As(err, &perr) || perr.Code != coord.CodeNotFound {
		t.Fatalf("Attach error = %v, want not_found", err)
	}
}

func TestCoordinatedClientContextCancelCleansPending(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- c.Attach(ctx, "inst-a") }()
	f := readFrame(t, srv)
	if f.Type != coord.TypeAttach {
		t.Fatalf("frame = %+v", f)
	}
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("error = %v, want canceled with unknown outcome", err)
	}
	if n := pendingCount(c); n != 0 {
		t.Fatalf("pending = %d, want 0", n)
	}

	// A late reply for the abandoned request must not disturb the client.
	if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID}); err != nil {
		t.Fatalf("send late reply: %v", err)
	}
	listCtx := testContext(t)
	listDone := make(chan error, 1)
	go func() {
		_, err := c.ListInstances(listCtx)
		listDone <- err
	}()
	g := readFrame(t, srv)
	if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: g.ID, Instances: []coord.Instance{{ID: "inst-a"}}}); err != nil {
		t.Fatalf("send list reply: %v", err)
	}
	if err := <-listDone; err != nil {
		t.Fatalf("ListInstances after late reply: %v", err)
	}
}

func TestCoordinatedClientBoundsPending(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errs := make(chan error, coord.MaxPending)
	for range coord.MaxPending {
		go func() { errs <- c.Attach(ctx, "inst-a") }()
		readFrame(t, srv)
	}
	if n := pendingCount(c); n != coord.MaxPending {
		t.Fatalf("pending = %d, want %d", n, coord.MaxPending)
	}
	if err := c.Attach(ctx, "inst-a"); !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("over-limit error = %v, want ErrTooManyPending", err)
	}
	cancel()
	for range coord.MaxPending {
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Fatalf("pending error = %v, want canceled", err)
		}
	}
}

func TestCoordinatedClientTransportCloseResolvesWaiters(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)

	done := make(chan error, 1)
	go func() {
		_, err := c.Command(ctx, "inst-a", Command{Type: "send_message", Args: map[string]any{"text": "hi"}})
		done <- err
	}()
	readFrame(t, srv)
	if err := srv.Close(); err != nil {
		t.Fatalf("close server: %v", err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("error = %v, want ErrOutcomeUnknown", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter hung after transport close")
	}
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("client did not observe disconnect")
	}
	if _, ok := <-c.Events(); ok {
		t.Fatal("events channel still open after disconnect")
	}
	if c.Err() == nil {
		t.Fatal("Err() = nil after disconnect")
	}
	if _, err := c.ListInstances(ctx); err == nil {
		t.Fatal("request after disconnect succeeded")
	}
}

func TestCoordinatedClientSlowConsumerDisconnects(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, 2)
	// Two events fill the buffer; the third must disconnect, not be dropped.
	for i := range 3 {
		ev := json.RawMessage(`{"type":"text_delta","delta":"x"}`)
		if err := srv.Send(coord.Frame{Type: coord.TypeEvent, InstanceID: "inst-a", SessionID: "s", Event: ev}); err != nil {
			t.Fatalf("send event %d: %v", i, err)
		}
	}
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("slow consumer was not disconnected")
	}
	if !errors.Is(c.Err(), ErrSlowEventConsumer) {
		t.Fatalf("Err() = %v, want ErrSlowEventConsumer", c.Err())
	}
	var got int
	for f := range c.Events() {
		if f.InstanceID != "inst-a" {
			t.Fatalf("event = %+v", f)
		}
		got++
	}
	if got != 2 {
		t.Fatalf("buffered events = %d, want 2", got)
	}
}

func pendingCount(c *CoordinatedClient) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

// runCoordinator runs the real coordinator in-process with workers that are
// goroutines speaking the worker protocol.
func runCoordinator(t *testing.T) (string, chan json.RawMessage) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "coord", "c.sock")
	ctx, cancel := context.WithCancel(context.Background())
	commands := make(chan json.RawMessage, 16)
	runErr := make(chan error, 1)
	go func() {
		runErr <- coord.Run(ctx, path, func(_ context.Context, req coord.LaunchRequest) error {
			go fakeWorker(ctx, coord.WorkerSocketPath(path), req, commands)
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-runErr; err != nil {
			t.Errorf("coordinator: %v", err)
		}
	})

	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return path, commands
		}
		if time.Now().After(deadline) {
			t.Fatal("coordinator socket did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fakeWorker(ctx context.Context, path string, req coord.LaunchRequest, commands chan<- json.RawMessage) {
	link, _, err := coord.Dial(ctx, path, coord.Frame{
		Role:     coord.RoleWorker,
		Token:    req.Token,
		Instance: &coord.Instance{ID: req.InstanceID, NodeID: "node", CWD: req.CWD, SessionID: cmp.Or(req.SessionID, "sess-"+req.InstanceID), LaunchRequestID: req.LaunchRequestID},
	})
	if err != nil {
		return
	}
	defer func() {
		if err := link.Close(); err != nil {
			return
		}
	}()
	stop := context.AfterFunc(ctx, func() {
		if err := link.Close(); err != nil {
			return
		}
	})
	defer stop()
	for {
		f, err := link.Read()
		if err != nil {
			return
		}
		if f.Type != coord.TypeCommand {
			continue
		}
		commands <- f.Command
		var cmd Command
		if err := json.Unmarshal(f.Command, &cmd); err != nil {
			return
		}
		if cmd.Type == "ui_probe" {
			ev := json.RawMessage(`{"type":"ui_confirm","id":"ui-1","title":"ok?"}`)
			if err := link.Send(coord.Frame{Type: coord.TypeEvent, Event: ev}); err != nil {
				return
			}
		}
		result, err := json.Marshal(Response{Type: "response", ID: cmd.ID, OK: true, Result: map[string]any{"cmd": cmd.Type}})
		if err != nil {
			return
		}
		if err := link.Send(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Result: result}); err != nil {
			return
		}
		if cmd.Type == "shutdown" {
			return
		}
	}
}

func TestCoordinatedClientLifecycleWithCoordinator(t *testing.T) {
	path, commands := runCoordinator(t)
	ctx := testContext(t)

	c, err := NewCoordinatedClient(ctx, path)
	if err != nil {
		t.Fatalf("NewCoordinatedClient: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	cwd := t.TempDir()
	a, err := c.StartInstance(ctx, cwd)
	if err != nil {
		t.Fatalf("StartInstance a: %v", err)
	}
	b, err := c.StartInstance(ctx, cwd)
	if err != nil {
		t.Fatalf("StartInstance b: %v", err)
	}
	if a.ID == b.ID {
		t.Fatalf("instances share id %q", a.ID)
	}

	list, err := c.ListInstances(ctx)
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("instances = %+v, want 2", list)
	}

	if err := c.Attach(ctx, a.ID); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	resp, err := c.Command(ctx, a.ID, Command{Type: "ui_probe"})
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	if !resp.OK || resp.Result["cmd"] != "ui_probe" {
		t.Fatalf("response = %+v", resp)
	}
	<-commands

	select {
	case f := <-c.Events():
		if f.InstanceID != a.ID || f.SessionID != a.SessionID {
			t.Fatalf("event target = %q/%q, want %q/%q", f.InstanceID, f.SessionID, a.ID, a.SessionID)
		}
		var evt Event
		if err := evt.FromJSON(f.Event); err != nil {
			t.Fatalf("decode event: %v", err)
		}
		if evt.Type != "ui_confirm" || evt.Payload["id"] != "ui-1" {
			t.Fatalf("event = %+v", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("no event from attached instance")
	}

	// Switching views detaches without stopping the instance.
	if err := c.Detach(ctx, a.ID); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if err := c.Attach(ctx, b.ID); err != nil {
		t.Fatalf("Attach b: %v", err)
	}
	select {
	case cmd := <-commands:
		t.Fatalf("view switch sent command %s", cmd)
	default:
	}
	list, err = c.ListInstances(ctx)
	if err != nil {
		t.Fatalf("ListInstances after detach: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("instances after detach = %+v, want 2", list)
	}

	if err := c.StopInstance(ctx, a.ID); err != nil {
		t.Fatalf("StopInstance: %v", err)
	}
	var stopped Command
	if err := json.Unmarshal(<-commands, &stopped); err != nil {
		t.Fatalf("decode stop command: %v", err)
	}
	if stopped.Type != "shutdown" {
		t.Fatalf("stop sent %+v, want shutdown", stopped)
	}
}

func TestCommandResponseRestoresCallerIdentity(t *testing.T) {
	resp, err := commandResponse("caller-id", json.RawMessage(`{"type":"response","id":"internal-route-id","ok":true,"result":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.ID != "caller-id" {
		t.Fatalf("internal route identity leaked: got %q", resp.ID)
	}
}

func TestStopInstanceReportsWorkerCleanupFailure(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	done := make(chan error, 1)
	go func() { done <- c.StopInstance(testContext(t), "inst-a") }()
	frame := readFrame(t, srv)
	if err := srv.Send(coord.Frame{Type: coord.TypeResponse, ID: frame.ID, Result: json.RawMessage(`{"type":"response","id":"route","ok":false,"error":{"code":"cleanup_failed","message":"storage close failed"}}`)}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("worker cleanup failure reported as successful stop")
	}
}

const testEpoch = "epoch-1"

func posEvent(instanceID string, offset uint64) coord.Frame {
	return coord.Frame{
		Type: coord.TypeEvent, InstanceID: instanceID, SessionID: "s",
		Position: &coord.Position{InstanceID: instanceID, Epoch: testEpoch, Offset: offset},
		Event:    json.RawMessage(fmt.Sprintf(`{"type":"text_delta","delta":"%d"}`, offset)),
	}
}

func sendFrames(t *testing.T, srv *coord.Link, frames ...coord.Frame) {
	t.Helper()
	for _, f := range frames {
		if err := srv.Send(f); err != nil {
			t.Fatalf("send %s: %v", f.Type, err)
		}
	}
}

type routedCommand struct {
	Type string          `json:"type"`
	Args json.RawMessage `json:"args"`
}

func readCommand(t *testing.T, srv *coord.Link) (coord.Frame, routedCommand) {
	t.Helper()
	f := readFrame(t, srv)
	if f.Type != coord.TypeCommand {
		t.Fatalf("frame = %+v, want command", f)
	}
	var cmd routedCommand
	if err := json.Unmarshal(f.Command, &cmd); err != nil {
		t.Fatalf("decode command: %v", err)
	}
	return f, cmd
}

// sendWorkerReply answers f the way a worker's response reaches a client:
// a full worker response inside the coordinated reply.
func sendWorkerReply(t *testing.T, srv *coord.Link, f coord.Frame, response map[string]any) {
	t.Helper()
	response["type"], response["id"] = "response", "route"
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("encode reply: %v", err)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, InstanceID: f.InstanceID, Result: data})
}

func sendWorkerResult(t *testing.T, srv *coord.Link, f coord.Frame, result any) {
	t.Helper()
	sendWorkerReply(t, srv, f, map[string]any{"ok": true, "result": result})
}

func offsets(frames []coord.Frame) []uint64 {
	out := make([]uint64, 0, len(frames))
	for _, f := range frames {
		if f.Position != nil {
			out = append(out, f.Position.Offset)
		}
	}
	return out
}

func stageCount(c *CoordinatedClient) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.stages)
}

func TestCoordinatedClientStableClientID(t *testing.T) {
	c, _, hello := fakeCoordinator(t, coordinatedEventBuffer, WithClientID("client-a"))
	if hello.ClientID != "client-a" || c.ClientID() != "client-a" || c.Welcome().ClientID != "client-a" {
		t.Fatalf("hello %q, client %q, welcome %q; want client-a", hello.ClientID, c.ClientID(), c.Welcome().ClientID)
	}
	for _, id := range []string{"", strings.Repeat("x", maxClientIDBytes+1)} {
		_, err := NewCoordinatedClient(testContext(t), filepath.Join(t.TempDir(), "none.sock"), WithClientID(id))
		if !errors.Is(err, ErrInvalidClientID) {
			t.Fatalf("client id of %d bytes: error = %v, want ErrInvalidClientID", len(id), err)
		}
	}
}

func TestCoordinatedClientRejectsReassignedClientID(t *testing.T) {
	_, _, hello, err := dialFake(t, coordinatedEventBuffer, func(coord.Frame) string { return "other" }, WithClientID("client-a"))
	if hello.ClientID != "client-a" {
		t.Fatalf("hello client id = %q", hello.ClientID)
	}
	if !errors.Is(err, ErrInvalidClientID) {
		t.Fatalf("dial error = %v, want ErrInvalidClientID", err)
	}
}

func TestCoordinatedClientRequestIDs(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)

	supplied := NewRequestID()
	done := make(chan error, 1)
	go func() {
		_, err := c.CommandWithRequestID(ctx, "inst-a", supplied, Command{Type: "prompt"})
		done <- err
	}()
	f := readFrame(t, srv)
	if f.RequestID != supplied {
		t.Fatalf("request id = %q, want caller's %q", f.RequestID, supplied)
	}
	sendWorkerResult(t, srv, f, map[string]any{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	go func() {
		_, err := c.Command(ctx, "inst-a", Command{Type: "prompt"})
		done <- err
	}()
	f = readFrame(t, srv)
	if !coord.ValidRequestID(f.RequestID) || f.RequestID == supplied {
		t.Fatalf("generated request id = %q", f.RequestID)
	}
	sendWorkerResult(t, srv, f, map[string]any{})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	go func() {
		_, err := c.StartInstance(ctx, "/project")
		done <- err
	}()
	f = readFrame(t, srv)
	if f.Type != coord.TypeStartInstance || !coord.ValidLaunchRequestID(f.RequestID) {
		t.Fatalf("start frame = %+v", f)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Instance: &coord.Instance{ID: "inst-b", LaunchRequestID: f.RequestID}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if _, err := c.StartInstanceWithRequestID(ctx, "/project", supplied); !errors.Is(err, ErrInvalidRequestID) {
		t.Errorf("start with UUIDv4 request id: error = %v", err)
	}
	invalid := []string{"not-a-uuid", strings.ToUpper(supplied), "00000000-0000-1000-8000-000000000000"}
	for _, id := range invalid {
		if _, err := c.CommandWithRequestID(ctx, "inst-a", id, Command{Type: "prompt"}); !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("command request id %q: error = %v", id, err)
		}
		if _, err := c.StartInstanceWithRequestID(ctx, "/project", id); !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("start request id %q: error = %v", id, err)
		}
		if err := c.StopInstanceWithRequestID(ctx, "inst-a", id); !errors.Is(err, ErrInvalidRequestID) {
			t.Errorf("stop request id %q: error = %v", id, err)
		}
	}
	// Rejected requests were never sent: the next frame is this one.
	go func() {
		_, err := c.ListInstances(ctx)
		done <- err
	}()
	f = readFrame(t, srv)
	if f.Type != coord.TypeListInstances {
		t.Fatalf("invalid request reached the coordinator: %+v", f)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCoordinatedClientOutcomeUnknownCarriesIdentity(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)

	requestID := NewRequestID()
	done := make(chan error, 1)
	go func() {
		_, err := c.CommandWithRequestID(ctx, "inst-a", requestID, Command{Type: "prompt"})
		done <- err
	}()
	f := readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: requestID, InstanceID: "inst-a", Error: &coord.Error{Code: coord.CodeOutcomeUnknown, Message: "worker link lost after routing"}})
	err := <-done
	unknown, ok := errors.AsType[*OutcomeUnknownError](err)
	if !ok || unknown.RequestID != requestID || unknown.InstanceID != "inst-a" || unknown.Op != coord.TypeCommand {
		t.Fatalf("error = %#v, want outcome unknown for %s", err, requestID)
	}
	if perr, ok := errors.AsType[*coord.Error](err); !ok || perr.Code != coord.CodeOutcomeUnknown || !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("error = %v, want coordinator outcome_unknown", err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	second := NewRequestID()
	go func() {
		done <- c.StopInstanceWithRequestID(cancelCtx, "inst-a", second)
	}()
	readFrame(t, srv)
	cancel()
	err = <-done
	if unknown, ok := errors.AsType[*OutcomeUnknownError](err); !ok || unknown.RequestID != second || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stop error = %v", err)
	}
}

func TestEventCursorAccept(t *testing.T) {
	cursor := NewEventCursor(coord.Position{InstanceID: "inst-a", Epoch: testEpoch, Offset: 4})
	if ok, err := cursor.Accept(posEvent("inst-a", 4)); ok || err != nil {
		t.Fatalf("duplicate: %v, %v", ok, err)
	}
	meta := coord.Frame{Type: coord.TypeEvent, InstanceID: "inst-a", Instance: &coord.Instance{ID: "inst-a"}}
	if ok, err := cursor.Accept(meta); !ok || err != nil || cursor.Position().Offset != 4 {
		t.Fatalf("positionless frame: %v, %v, at %d", ok, err, cursor.Position().Offset)
	}
	if ok, err := cursor.Accept(posEvent("inst-a", 5)); !ok || err != nil || cursor.Position().Offset != 5 {
		t.Fatalf("next: %v, %v, at %d", ok, err, cursor.Position().Offset)
	}

	otherEpoch := posEvent("inst-a", 6)
	otherEpoch.Position.Epoch = "epoch-2"
	misaddressed := posEvent("inst-a", 6)
	misaddressed.Position.InstanceID = "inst-b"
	omitted := posEvent("inst-a", 6)
	omitted.Event = json.RawMessage(`{"type":"event_omitted"}`)
	linkLost := coord.Frame{Type: coord.TypeEvent, InstanceID: "inst-a", Error: &coord.Error{Code: coord.CodeWorkerLinkLost}}
	rejected := map[string]struct {
		frame coord.Frame
		cause error
	}{
		"gap":        {posEvent("inst-a", 7), ErrEventGap},
		"epoch":      {otherEpoch, ErrStaleCursor},
		"target":     {posEvent("inst-b", 6), ErrEventTarget},
		"position":   {misaddressed, ErrEventTarget},
		"untargeted": {coord.Frame{Type: coord.TypeEvent}, ErrEventTarget},
		"omitted":    {omitted, ErrEventOmitted},
		"lost link":  {linkLost, linkLost.Error},
	}
	for name, tc := range rejected {
		ok, err := cursor.Accept(tc.frame)
		resync, isResync := errors.AsType[*ResyncError](err)
		if ok || !errors.Is(err, ErrResyncRequired) || !errors.Is(err, tc.cause) || !isResync || resync.Cursor.Offset != 5 {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
		if cursor.Position().Offset != 5 {
			t.Fatalf("%s moved cursor to %d", name, cursor.Position().Offset)
		}
	}
}

func TestLiveStageOverflowIsExplicit(t *testing.T) {
	cursor := NewEventCursor(coord.Position{InstanceID: "inst-a", Epoch: testEpoch})
	var byCount liveStage
	for i := range maxStagedFrames + 1 {
		byCount.add(posEvent("inst-a", uint64(i+1)))
	}
	byBytes := liveStage{bytes: maxStagedBytes}
	byBytes.add(posEvent("inst-a", 1))
	for name, s := range map[string]*liveStage{"count": &byCount, "bytes": &byBytes} {
		if !s.overflow || s.frames != nil {
			t.Errorf("%s: stage not marked overflowed: %d frames", name, len(s.frames))
		}
		if _, err := cursor.handoff(s); !errors.Is(err, ErrReconstructionOverflow) || !errors.Is(err, ErrResyncRequired) {
			t.Errorf("%s: handoff error = %v, want overflow", name, err)
		}
	}
}

const testSnapshot = `{
	"position": {"instance_id": "inst-a", "epoch": "epoch-1", "offset": 4},
	"instance": {"instance_id": "inst-a", "session_id": "s"},
	"history": {"entries": [{"entry_id": "e1", "message": {"role": "user"}}, {"entry_id": "e2", "omitted": true}], "before": "e1"},
	"state": {"session_id": "s", "model": "provider/model", "thinking_level": "high", "is_streaming": true, "queue": {"steering": 1, "follow_up": 0}},
	"live": {"messages": []},
	"ui_requests": [{"id": "ui-1"}]
}`

func TestAttachSnapshotStagesLiveEvents(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)

	type result struct {
		h   *Handoff
		err error
	}
	done := make(chan result, 1)
	go func() {
		h, err := c.AttachSnapshot(ctx, "inst-a")
		done <- result{h, err}
	}()
	attach := readFrame(t, srv)
	if attach.Type != coord.TypeAttach || attach.InstanceID != "inst-a" {
		t.Fatalf("first frame = %+v, want attach", attach)
	}
	sendFrames(t, srv, posEvent("inst-a", 3), posEvent("inst-b", 1), coord.Frame{Type: coord.TypeResponse, ID: attach.ID, InstanceID: "inst-a"})
	f, cmd := readCommand(t, srv)
	if cmd.Type != cmdGetSnapshot || f.InstanceID != "inst-a" || f.RequestID != "" {
		t.Fatalf("snapshot request = %+v %+v", f, cmd)
	}
	sendFrames(t, srv, posEvent("inst-a", 4), posEvent("inst-a", 5))
	sendWorkerResult(t, srv, f, json.RawMessage(testSnapshot))

	r := <-done
	if r.err != nil {
		t.Fatalf("AttachSnapshot: %v", r.err)
	}
	s := r.h.Snapshot
	if s.Position.Offset != 4 || s.State.SessionID != "s" || !s.State.IsStreaming || s.State.ThinkingLevel != "high" ||
		len(s.History.Entries) != 2 || s.History.Entries[0].EntryID != "e1" || !s.History.Entries[1].Omitted ||
		s.History.Before != "e1" || len(s.UIRequests) != 1 || len(s.Live) == 0 {
		t.Fatalf("snapshot = %+v", s)
	}
	if got := offsets(r.h.Events); len(got) != 1 || got[0] != 5 {
		t.Fatalf("handoff events = %v, want [5]", got)
	}
	if r.h.Cursor.Position().Offset != 5 || stageCount(c) != 0 {
		t.Fatalf("cursor at %d, stages %d", r.h.Cursor.Position().Offset, stageCount(c))
	}

	// Only the reconstructed instance was withheld from Events.
	select {
	case f := <-c.Events():
		if f.InstanceID != "inst-b" {
			t.Fatalf("event = %+v, want inst-b", f)
		}
	case <-ctx.Done():
		t.Fatal("other instance's event was withheld")
	}
	select {
	case f := <-c.Events():
		t.Fatalf("staged event leaked to Events: %+v", f)
	default:
	}

	sendFrames(t, srv, posEvent("inst-a", 6))
	select {
	case f := <-c.Events():
		if ok, err := r.h.Cursor.Accept(f); !ok || err != nil {
			t.Fatalf("live continuation: %v, %v", ok, err)
		}
	case <-ctx.Done():
		t.Fatal("live event after handoff missing")
	}
}

func TestAttachSnapshotRejectsStagedGap(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	done := make(chan error, 1)
	go func() {
		_, err := c.AttachSnapshot(ctx, "inst-a")
		done <- err
	}()
	attach := readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID, InstanceID: "inst-a"})
	f, _ := readCommand(t, srv)
	sendFrames(t, srv, posEvent("inst-a", 6))
	sendWorkerResult(t, srv, f, json.RawMessage(testSnapshot))
	err := <-done
	if resync, ok := errors.AsType[*ResyncError](err); !ok || !errors.Is(err, ErrEventGap) || resync.Got == nil || resync.Got.Offset != 6 {
		t.Fatalf("error = %v, want gap after 4", err)
	}
	if stageCount(c) != 0 {
		t.Fatal("stage left behind")
	}
}

func TestResumeReplaysAfterCursorAndMergesStagedLive(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	after := coord.Position{InstanceID: "inst-a", Epoch: testEpoch, Offset: 2}

	type result struct {
		h   *Handoff
		err error
	}
	done := make(chan result, 1)
	go func() {
		h, err := c.Resume(ctx, after)
		done <- result{h, err}
	}()
	attach := readFrame(t, srv)
	if attach.Type != coord.TypeAttach {
		t.Fatalf("first frame = %+v, want attach", attach)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID, InstanceID: "inst-a"}, posEvent("inst-a", 4), posEvent("inst-a", 5), posEvent("inst-a", 6))
	f, cmd := readCommand(t, srv)
	var args struct {
		After coord.Position `json:"after"`
	}
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Type != cmdReplayEvents || args.After != after {
		t.Fatalf("replay request = %s after %+v", cmd.Type, args.After)
	}
	// More remains, but staged live events already continue from 4, so no
	// second page is requested.
	sendWorkerResult(t, srv, f, ReplayPage{Events: []coord.Frame{posEvent("inst-a", 3), posEvent("inst-a", 4)}, More: true})

	r := <-done
	if r.err != nil {
		t.Fatalf("Resume: %v", r.err)
	}
	if got := offsets(r.h.Events); fmt.Sprint(got) != "[3 4 5 6]" {
		t.Fatalf("handoff events = %v, want [3 4 5 6]", got)
	}
	if r.h.Snapshot != nil || r.h.Cursor.Position().Offset != 6 || stageCount(c) != 0 {
		t.Fatalf("handoff = %+v, cursor %+v", r.h, r.h.Cursor.Position())
	}
}

func TestResumeExposesResync(t *testing.T) {
	after := coord.Position{InstanceID: "inst-a", Epoch: testEpoch, Offset: 2}
	otherEpoch := posEvent("inst-a", 3)
	otherEpoch.Position.Epoch = "epoch-2"
	tests := map[string]struct {
		respond func(t *testing.T, srv *coord.Link, f coord.Frame)
		cause   error
	}{
		"expired": {func(t *testing.T, srv *coord.Link, f coord.Frame) {
			sendWorkerReply(t, srv, f, map[string]any{"ok": false, "error": map[string]any{"code": coord.CodeResyncRequired, "message": "event position missing"}})
		}, nil},
		"epoch": {func(t *testing.T, srv *coord.Link, f coord.Frame) {
			sendWorkerResult(t, srv, f, ReplayPage{Events: []coord.Frame{otherEpoch}})
		}, ErrStaleCursor},
		"gap": {func(t *testing.T, srv *coord.Link, f coord.Frame) {
			sendWorkerResult(t, srv, f, ReplayPage{Events: []coord.Frame{posEvent("inst-a", 4)}})
		}, ErrEventGap},
		"target": {func(t *testing.T, srv *coord.Link, f coord.Frame) {
			sendWorkerResult(t, srv, f, ReplayPage{Events: []coord.Frame{posEvent("inst-b", 3)}})
		}, ErrEventTarget},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
			ctx := testContext(t)
			done := make(chan error, 1)
			go func() {
				_, err := c.Resume(ctx, after)
				done <- err
			}()
			attach := readFrame(t, srv)
			sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID, InstanceID: "inst-a"})
			f, _ := readCommand(t, srv)
			tc.respond(t, srv, f)
			err := <-done
			resync, ok := errors.AsType[*ResyncError](err)
			if !ok || !errors.Is(err, ErrResyncRequired) || resync.Cursor != after {
				t.Fatalf("error = %v, want resync at %+v", err, after)
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("error = %v, want %v", err, tc.cause)
			}
			if tc.cause == nil {
				if perr, ok := errors.AsType[*coord.Error](err); !ok || perr.Code != coord.CodeResyncRequired {
					t.Fatalf("error = %v, want worker resync_required", err)
				}
			}
			if stageCount(c) != 0 {
				t.Fatal("stage left behind")
			}
		})
	}
}

func TestReconstructionRejectsConcurrentStage(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	done := make(chan error, 1)
	go func() {
		_, err := c.AttachSnapshot(ctx, "inst-a")
		done <- err
	}()
	attach := readFrame(t, srv)
	if _, err := c.Resume(ctx, coord.Position{InstanceID: "inst-a", Epoch: testEpoch}); !errors.Is(err, ErrReconstructionBusy) {
		t.Fatalf("concurrent resume error = %v", err)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID, Error: &coord.Error{Code: coord.CodeNotFound}})
	if err := <-done; err == nil {
		t.Fatal("attach failure ignored")
	}
	if stageCount(c) != 0 {
		t.Fatal("stage left behind")
	}
}

func TestHistoryPage(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	type result struct {
		h   *History
		err error
	}
	done := make(chan result, 1)
	go func() {
		h, err := c.History(ctx, "inst-a", "s", "e5")
		done <- result{h, err}
	}()
	f, cmd := readCommand(t, srv)
	var args map[string]string
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Type != cmdGetHistory || args["session_id"] != "s" || args["before"] != "e5" {
		t.Fatalf("history request = %s %v", cmd.Type, args)
	}
	sendWorkerResult(t, srv, f, json.RawMessage(`{"entries":[{"entry_id":"e4","message":{"role":"assistant"}}],"before":""}`))
	r := <-done
	if r.err != nil || len(r.h.Entries) != 1 || r.h.Entries[0].EntryID != "e4" || r.h.Before != "" {
		t.Fatalf("history = %+v, %v", r.h, r.err)
	}
	if _, err := c.History(ctx, "inst-a", "", ""); err == nil {
		t.Fatal("history without session id was sent")
	}
}

func TestEntryContentRejectsMismatchedRevision(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	request := EntryContentRequest{SessionID: "s", EntryID: "e", Offset: 3, Revision: "first"}
	done := make(chan error, 1)
	go func() {
		_, err := c.EntryContent(ctx, "inst-a", request)
		done <- err
	}()
	f, cmd := readCommand(t, srv)
	var args EntryContentRequest
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Type != cmdEntryContent || f.InstanceID != "inst-a" || args != request {
		t.Fatalf("unexpected content request: %s %s %+v", f.InstanceID, cmd.Type, args)
	}
	sendWorkerResult(t, srv, f, EntryContentChunk{Revision: "second", Data: []byte("tail")})
	if err := <-done; !errors.Is(err, coord.ErrInvalidFrame) {
		t.Fatalf("EntryContent error = %v, want invalid frame", err)
	}
}

func TestAttachSnapshotRetriesTransientWorkerReads(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	done := make(chan error, 1)
	go func() {
		_, err := c.AttachSnapshot(ctx, "inst-a")
		done <- err
	}()
	attach := readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID})
	for _, code := range []string{coord.CodeBusy, coord.CodeResyncRequired} {
		f, cmd := readCommand(t, srv)
		if cmd.Type != cmdGetSnapshot || f.RequestID != "" {
			t.Fatalf("unexpected reconstruction command: %+v, %+v", f, cmd)
		}
		sendWorkerReply(t, srv, f, map[string]any{"ok": false, "error": map[string]string{"code": code, "message": "try again"}})
	}
	f, _ := readCommand(t, srv)
	sendWorkerResult(t, srv, f, json.RawMessage(testSnapshot))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStartSavedSessionReusesConnectedOwner(t *testing.T) {
	path, _ := runCoordinator(t)
	ctx := testContext(t)
	owner, err := NewCoordinatedClient(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	})
	joiner, err := NewCoordinatedClient(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := joiner.Close(); err != nil {
			t.Error(err)
		}
	})
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sessionID := uuid.NewString()
	started, err := owner.StartSavedSession(ctx, cwd, sessionID)
	if err != nil {
		t.Fatalf("start saved session: %v", err)
	}
	got, err := joiner.StartSavedSession(ctx, cwd, sessionID)
	if err != nil {
		t.Fatalf("resume with connected owner: %v", err)
	}
	if got.ID != started.ID || got.SessionID != sessionID {
		t.Fatalf("got %+v, want original worker %+v", got, started)
	}
	if err := joiner.Attach(ctx, got.ID); err != nil {
		t.Fatalf("attach to existing owner: %v", err)
	}
	list, err := joiner.ListInstances(ctx)
	if err != nil || len(list) != 1 || list[0].ID != started.ID {
		t.Fatalf("registry after resume: %+v, error %v", list, err)
	}
	_, err = joiner.StartSavedSession(ctx, t.TempDir(), sessionID)
	if conflict, ok := errors.AsType[*coord.Error](err); !ok || conflict.Code != coord.CodeConflict {
		t.Fatalf("resume from another project: got %v, want conflict", err)
	}
}

func TestStartSavedSessionWaitsForBusyOwner(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, 16)
	c.welcome.Operations = []string{coord.OperationSavedSessionLaunch}
	ctx := testContext(t)
	id := uuid.NewString()
	inst := coord.Instance{ID: "owner", SessionID: id, CWD: "/work", LinkState: coord.LinkConnected}
	type result struct {
		inst *coord.Instance
		err  error
	}
	done := make(chan result, 1)
	go func() {
		got, err := c.StartSavedSession(ctx, inst.CWD, id)
		done <- result{got, err}
	}()
	first := readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: first.ID, Error: &coord.Error{Code: coord.CodeBusy}})
	retry := readFrame(t, srv)
	if retry.Type != coord.TypeStartInstance || retry.SessionID != id || retry.CWD != inst.CWD {
		t.Fatalf("wrong retry: %+v", retry)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: retry.ID, Instance: &inst})
	if got := <-done; got.err != nil || got.inst == nil || got.inst.ID != inst.ID {
		t.Fatalf("resume after busy: instance=%+v error=%v", got.inst, got.err)
	}
}

func TestSavedSessionOperationsRequireAdvertisedSupport(t *testing.T) {
	c, _, _ := fakeCoordinator(t, 16)
	if _, err := c.StartSavedSession(t.Context(), "/work", uuid.NewString()); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("unadvertised launch: %v", err)
	}
	if _, err := c.SessionDirectory(t.Context(), "/work"); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("unadvertised lookup: %v", err)
	}
	if err := c.StopInstanceForRestart(t.Context(), "inst", uuid.NewString()); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("unadvertised restart: %v", err)
	}
}

func TestStopInstanceInSession(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, 16)
	ctx := testContext(t)
	c.welcome.Operations = []string{coord.OperationSavedSessionLaunch}
	if c.CanStopInSession() {
		t.Fatal("CanStopInSession without stop_in_session")
	}
	if err := c.StopInstanceInSession(ctx, "inst", "s"); err == nil || !strings.Contains(err.Error(), "can't stop an instance only in its session") {
		t.Fatalf("unadvertised stop in session: %v", err)
	}
	if err := c.StopInstanceForRestart(ctx, "inst", "s"); err == nil || !strings.Contains(err.Error(), "can't restart instances") {
		t.Fatalf("unadvertised restart: %v", err)
	}

	c.welcome.Operations = append(c.welcome.Operations, coord.OperationStopInSession)
	if err := c.StopInstanceInSession(ctx, "inst", ""); err == nil {
		t.Fatal("stop in session without a session ID was sent")
	}
	for _, tc := range []struct {
		name    string
		stop    func() error
		restart bool
	}{
		{"guarded stop", func() error { return c.StopInstanceInSession(ctx, "inst", "s") }, false},
		{"restart", func() error { return c.StopInstanceForRestart(ctx, "inst", "s") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- tc.stop() }()
			f := readFrame(t, srv)
			if f.Type != coord.TypeStopInstance || f.InstanceID != "inst" || f.SessionID != "s" || f.Restart != tc.restart {
				t.Fatalf("stop frame = %+v, want restart %v", f, tc.restart)
			}
			sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, Error: &coord.Error{Code: coord.CodeConflict, Message: "instance switched sessions; select it again"}})
			if err, ok := errors.AsType[*coord.Error](<-done); !ok || err.Code != coord.CodeConflict {
				t.Fatalf("stop in another session: got %v, want conflict", err)
			}
		})
	}
}

func TestListNodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coord", "c.sock")
	receipts := filepath.Join(t.TempDir(), "receipts")
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() {
		runErr <- coord.RunRecoverable(ctx, path, receipts, func(context.Context, coord.LaunchRequest) error { return nil },
			coord.WithLocalNode(func() coord.Node { return coord.Node{NodeID: "node-a", Host: "host-a"} }))
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-runErr; err != nil {
			t.Errorf("coordinator: %v", err)
		}
	})
	deadline := time.Now().Add(time.Second)
	var c *CoordinatedClient
	for {
		var err error
		if c, err = NewCoordinatedClient(testContext(t), path); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("NewCoordinatedClient: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
	})

	if !c.CanListNodes() {
		t.Fatalf("CanListNodes = false with operations %q", c.welcome.Operations)
	}
	nodes, err := c.ListNodes(testContext(t))
	if err != nil || len(nodes) != 1 {
		t.Fatalf("ListNodes = %+v, %v", nodes, err)
	}
	if n := nodes[0]; n.NodeID != "node-a" || n.Host != "host-a" || !n.Local || n.State != coord.NodeConnected {
		t.Fatalf("local node = %+v", n)
	}

	// A nil link panics if ListNodes tries to send.
	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.TypeListInstances}}}
	if old.CanListNodes() {
		t.Fatal("CanListNodes = true without list_nodes advertised")
	}
	if _, err := old.ListNodes(testContext(t)); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("ListNodes on an old coordinator = %v, want an unsupported error", err)
	}
}

// tapConn keeps the bytes read through it, so a test can inspect the JSON a
// client put on the wire.
type tapConn struct {
	net.Conn
	mu   sync.Mutex
	read []byte
}

func (c *tapConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	c.read = append(c.read, p[:n]...)
	c.mu.Unlock()
	return n, err
}

// take returns what was read since the last take.
func (c *tapConn) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := string(c.read)
	c.read = c.read[:0]
	return s
}

// pipeCoordinator connects a client to a fake coordinator whose welcome
// offers ops, and hands the server side of the link to the test along with
// a tap on what the server reads.
func pipeCoordinator(t *testing.T, ops ...string) (*CoordinatedClient, *coord.Link, *tapConn) {
	t.Helper()
	local, remote := net.Pipe()
	tap := &tapConn{Conn: remote}
	srv := coord.NewLink(tap)
	welcome := coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, ClientID: "piped", Operations: ops}
	c := newCoordinatedClient(coord.NewLink(local), welcome, "piped", coordinatedEventBuffer)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close client: %v", err)
		}
		if err := srv.Close(); err != nil {
			t.Errorf("close server link: %v", err)
		}
	})
	return c, srv, tap
}

func TestSyncProject(t *testing.T) {
	c, srv, tap := pipeCoordinator(t, coord.TypeListNodes, coord.TypeSyncProject)
	if !c.CanSyncProjects() {
		t.Fatalf("CanSyncProjects = false with operations %q", c.welcome.Operations)
	}
	want := coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc", Files: 1, Fetched: "refs/tau/n64", Kept: "20261228T101500Z-abc12345"}}, DurationMS: 20}
	type result struct {
		report coord.SyncReport
		err    error
	}
	fetch := func(capture string) func(context.Context, string, string) (coord.SyncReport, error) {
		return func(ctx context.Context, node, dir string) (coord.SyncReport, error) {
			return c.FetchProject(ctx, node, dir, capture)
		}
	}
	for name, tc := range map[string]struct {
		action  string
		capture string
		call    func(context.Context, string, string) (coord.SyncReport, error)
	}{
		"push":          {coord.SyncPush, "", c.SyncProject},
		"fetch newest":  {coord.SyncFetch, "", fetch("")},
		"fetch capture": {coord.SyncFetch, "before-sync-2", fetch("before-sync-2")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			call := func() <-chan result {
				done := make(chan result, 1)
				go func() {
					report, err := tc.call(ctx, "n64", "/work/a")
					done <- result{report, err}
				}()
				return done
			}
			reply := func(f coord.Frame) {
				t.Helper()
				if err := srv.Send(f); err != nil {
					t.Fatalf("send reply: %v", err)
				}
			}
			wait := func(done <-chan result) result {
				t.Helper()
				select {
				case r := <-done:
					return r
				case <-time.After(2 * time.Second):
					t.Fatal("sync did not return")
					return result{}
				}
			}

			receive := func() coord.Frame {
				t.Helper()
				f := readFrame(t, srv)
				raw := tap.take()
				if f.Capture != tc.capture {
					t.Fatalf("coordinator received capture %q, want %q", f.Capture, tc.capture)
				}
				if tc.capture == "" && strings.Contains(raw, `"capture"`) {
					t.Fatalf("request without a capture sent %s", raw)
				}
				if tc.capture != "" && !strings.Contains(raw, `"capture":"`+tc.capture+`"`) {
					t.Fatalf("request sent %s, want capture %q", raw, tc.capture)
				}
				return f
			}

			done := call()
			f := receive()
			if f.Type != coord.TypeSyncProject || f.ID == "" || f.Action != tc.action || f.Node != "n64" || f.CWD != "/work/a" {
				t.Fatalf("coordinator received %+v", f)
			}
			reply(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Sync: &want})
			if r := wait(done); r.err != nil || !reflect.DeepEqual(r.report, want) {
				t.Fatalf("%s = %+v, %v; want %+v", name, r.report, r.err, want)
			}

			done = call()
			f = receive()
			reply(coord.Frame{Type: coord.TypeResponse, ID: f.ID, Error: &coord.Error{Code: coord.CodeBusy, Message: "already syncing"}})
			r := wait(done)
			if perr, ok := errors.AsType[*coord.Error](r.err); !ok || perr.Code != coord.CodeBusy || perr.Message != "already syncing" {
				t.Fatalf("%s error = %v, want busy", name, r.err)
			}

			done = call()
			f = receive()
			reply(coord.Frame{Type: coord.TypeResponse, ID: f.ID})
			if r := wait(done); !errors.Is(r.err, coord.ErrInvalidFrame) {
				t.Fatalf("%s without a report = %v, want an invalid reply", name, r.err)
			}
		})
	}

	// The coordinator would drop the connection over these, so the client
	// refuses them without sending.
	for _, capture := range []string{"refs/tau", "..", strings.Repeat("x", 65)} {
		if _, err := c.FetchProject(testContext(t), "n64", "/work/a", capture); !errors.Is(err, coord.ErrInvalidFrame) {
			t.Fatalf("FetchProject with capture %q = %v, want ErrInvalidFrame", capture, err)
		}
	}
}

func TestSyncProjectRequiresAdvertisedSupport(t *testing.T) {
	// A nil link panics if a sync tries to send.
	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.TypeListInstances, coord.TypeListNodes}}}
	if old.CanSyncProjects() {
		t.Fatal("CanSyncProjects = true without sync_project advertised")
	}
	if _, err := old.SyncProject(testContext(t), "n64", "/work/a"); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("SyncProject on an old coordinator = %v, want an unsupported error", err)
	}
	if _, err := old.FetchProject(testContext(t), "n64", "/work/a", ""); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("FetchProject on an old coordinator = %v, want an unsupported error", err)
	}
}

func TestStartUnsafeInstance(t *testing.T) {
	path, _ := runCoordinator(t)
	ctx := testContext(t)
	c, err := NewCoordinatedClient(ctx, path)
	if err != nil {
		t.Fatalf("NewCoordinatedClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	unsafe, err := c.StartInstance(ctx, t.TempDir(), Unsafe())
	if err != nil || !unsafe.Unsafe {
		t.Fatalf("StartInstance(Unsafe) = %+v, %v; want an unsafe instance", unsafe, err)
	}
	sandboxed, err := c.StartInstance(ctx, t.TempDir())
	if err != nil || sandboxed.Unsafe {
		t.Fatalf("StartInstance = %+v, %v; want a sandboxed instance", sandboxed, err)
	}

	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.TypeStartInstance}}}
	if _, err := old.StartInstance(ctx, t.TempDir(), Unsafe()); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("StartInstance(Unsafe) on an old coordinator = %v, want an unsupported error", err)
	}
}

// commandCoordinator connects a client to a fake coordinator that offers
// run_command and passes every frame it receives to the returned channel.
func commandCoordinator(t *testing.T) (*CoordinatedClient, *coord.Link, <-chan coord.Frame) {
	t.Helper()
	c, srv, _ := pipeCoordinator(t, coord.TypeListInstances, coord.TypeRunCommand)
	received := make(chan coord.Frame, 64)
	stop := t.Context()
	go func() {
		defer close(received)
		for {
			f, err := srv.Read()
			if err != nil {
				return
			}
			select {
			case received <- f:
			case <-stop.Done():
				return
			}
		}
	}()
	return c, srv, received
}

func nextFrame(t *testing.T, received <-chan coord.Frame) coord.Frame {
	t.Helper()
	select {
	case f, ok := <-received:
		if !ok {
			t.Fatal("coordinator link closed")
		}
		return f
	case <-time.After(time.Second):
		t.Fatal("coordinator received nothing")
	}
	return coord.Frame{}
}

func expectFrame(t *testing.T, received <-chan coord.Frame, frameType, id string) coord.Frame {
	t.Helper()
	f := nextFrame(t, received)
	if f.Type != frameType || f.ID != id {
		t.Fatalf("coordinator received %+v, want %s for %s", f, frameType, id)
	}
	return f
}

func expectAck(t *testing.T, received <-chan coord.Frame, id string) {
	t.Helper()
	if f := expectFrame(t, received, coord.TypeCommandAck, id); f.Acked != 1 {
		t.Fatalf("acknowledgment = %+v, want acked 1", f)
	}
}

func noFrame(t *testing.T, received <-chan coord.Frame, wait time.Duration) {
	t.Helper()
	select {
	case f := <-received:
		t.Fatalf("coordinator received %+v, want nothing", f)
	case <-time.After(wait):
	}
}

type commandResult struct {
	outcome coord.CommandOutcome
	err     error
}

func startRun(ctx context.Context, c *CoordinatedClient, req CommandRequest, h CommandHandler) <-chan commandResult {
	done := make(chan commandResult, 1)
	go func() {
		outcome, err := c.RunCommand(ctx, req, h)
		done <- commandResult{outcome, err}
	}()
	return done
}

func waitRun(t *testing.T, done <-chan commandResult) commandResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("RunCommand did not return")
		return commandResult{}
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("handler was not called")
	}
}

func commandUpdate(id string, u coord.CommandUpdate) coord.Frame {
	return coord.Frame{Type: coord.TypeCommandUpdate, ID: id, Update: &u}
}

func outcomeReply(id string, outcome coord.CommandOutcome) coord.Frame {
	return coord.Frame{Type: coord.TypeResponse, ID: id, Outcome: &outcome}
}

// runFrame returns the ID of the run_command the coordinator receives next.
func runFrame(t *testing.T, received <-chan coord.Frame) string {
	t.Helper()
	f := nextFrame(t, received)
	if f.Type != coord.TypeRunCommand {
		t.Fatalf("coordinator received %+v, want run_command", f)
	}
	return f.ID
}

func testCommand() CommandRequest {
	return CommandRequest{Node: "n64", Directory: "/work/a", Command: "make test"}
}

func commandCount(c *CoordinatedClient) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.commands)
}

func TestRunCommandRequest(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	if !c.CanRunCommands() {
		t.Fatalf("CanRunCommands = false with operations %q", c.welcome.Operations)
	}
	seen := make(map[string]bool)
	for _, tc := range []struct {
		timeout time.Duration
		want    int64
	}{
		{0, 0},
		{time.Nanosecond, 1},
		{1500 * time.Microsecond, 2},
		{3 * time.Second, 3000},
	} {
		req := CommandRequest{Node: "n64", Directory: "/work/a", Command: "go test ./...", Timeout: tc.timeout, Results: []string{"out/report.txt", "cover.out"}, NoSync: true, Merge: true}
		done := startRun(testContext(t), c, req, CommandHandler{})
		f := nextFrame(t, received)
		want := &coord.CommandRun{Command: "go test ./...", TimeoutMS: tc.want, Results: []string{"out/report.txt", "cover.out"}, NoSync: true, Merge: true}
		if f.Type != coord.TypeRunCommand || f.Node != "n64" || f.CWD != "/work/a" || !reflect.DeepEqual(f.Run, want) {
			t.Fatalf("timeout %s: coordinator received %+v with run %+v, want %+v", tc.timeout, f, f.Run, want)
		}
		if !coord.ValidRequestID(f.ID) || seen[f.ID] {
			t.Fatalf("request id %q is not a fresh UUID", f.ID)
		}
		seen[f.ID] = true
		sendFrames(t, srv, outcomeReply(f.ID, coord.CommandOutcome{DurationMS: 5}))
		if r := waitRun(t, done); r.err != nil || r.outcome.DurationMS != 5 {
			t.Fatalf("RunCommand = %+v, %v", r.outcome, r.err)
		}
	}
}

func TestRunCommandRefusesBadRequests(t *testing.T) {
	c, _, received := commandCoordinator(t)
	for name, tc := range map[string]struct {
		edit func(*CommandRequest)
		want string
	}{
		"no node":            {func(r *CommandRequest) { r.Node = "" }, "node required"},
		"long node":          {func(r *CommandRequest) { r.Node = strings.Repeat("n", maxFrameIDBytes+1) }, "node name exceeds"},
		"no directory":       {func(r *CommandRequest) { r.Directory = "" }, "directory"},
		"relative directory": {func(r *CommandRequest) { r.Directory = "work/a" }, "directory"},
		"unclean directory":  {func(r *CommandRequest) { r.Directory = "/work/../a" }, "directory"},
		"trailing slash":     {func(r *CommandRequest) { r.Directory = "/work/a/" }, "directory"},
		"long directory":     {func(r *CommandRequest) { r.Directory = "/" + strings.Repeat("d", maxFrameTextBytes) }, "directory"},
		"empty command":      {func(r *CommandRequest) { r.Command = "" }, "command required"},
		"blank command":      {func(r *CommandRequest) { r.Command = " \t\n" }, "command required"},
		"long command":       {func(r *CommandRequest) { r.Command = strings.Repeat("x", coord.MaxCommandBytes+1) }, "command exceeds"},
		"too many results": {func(r *CommandRequest) {
			for range coord.MaxCommandResults + 1 {
				r.Results = append(r.Results, "out/a")
			}
		}, "result"},
		"parent result":    {func(r *CommandRequest) { r.Results = []string{"../secret"} }, "result"},
		"absolute result":  {func(r *CommandRequest) { r.Results = []string{"/etc/passwd"} }, "result"},
		"git result":       {func(r *CommandRequest) { r.Results = []string{".git/config"} }, "result"},
		"negative timeout": {func(r *CommandRequest) { r.Timeout = -time.Second }, "negative timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			req := testCommand()
			tc.edit(&req)
			_, err := c.RunCommand(testContext(t), req, CommandHandler{})
			if !errors.Is(err, coord.ErrInvalidFrame) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RunCommand = %v, want an invalid frame error naming the %s", err, tc.want)
			}
		})
	}
	noFrame(t, received, 50*time.Millisecond)

	// A nil link panics if RunCommand tries to send.
	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.TypeListInstances, coord.TypeSyncProject}}}
	if old.CanRunCommands() {
		t.Fatal("CanRunCommands = true without run_command advertised")
	}
	_, err := old.RunCommand(testContext(t), testCommand(), CommandHandler{})
	if err == nil || !strings.Contains(err.Error(), "does not support running commands") || errors.Is(err, coord.ErrInvalidFrame) {
		t.Fatalf("RunCommand on an old coordinator = %v, want an unsupported error", err)
	}
}

func TestRunCommandUnsafe(t *testing.T) {
	c, srv, _ := pipeCoordinator(t, coord.TypeListNodes, coord.TypeRunCommand, coord.OperationInstanceNodes, coord.OperationNodeUnsafe)
	req := testCommand()
	req.Unsafe = true
	done := startRun(testContext(t), c, req, CommandHandler{})
	f := readFrame(t, srv)
	want := &coord.CommandRun{Command: "make test", Unsafe: true}
	if f.Type != coord.TypeRunCommand || f.Node != "n64" || f.CWD != "/work/a" || !reflect.DeepEqual(f.Run, want) {
		t.Fatalf("coordinator received %+v with run %+v, want %+v", f, f.Run, want)
	}
	sendFrames(t, srv, outcomeReply(f.ID, coord.CommandOutcome{DurationMS: 2}))
	if r := waitRun(t, done); r.err != nil || r.outcome.DurationMS != 2 {
		t.Fatalf("RunCommand = %+v, %v", r.outcome, r.err)
	}

	// Without unsafe_on_node the request is refused before anything is sent.
	old, _, received := commandCoordinator(t)
	if _, err := old.RunCommand(testContext(t), req, CommandHandler{}); err == nil || !strings.Contains(err.Error(), "too old") || errors.Is(err, coord.ErrInvalidFrame) {
		t.Fatalf("unsafe RunCommand without unsafe_on_node = %v, want a refusal saying the coordinator is too old", err)
	}
	noFrame(t, received, 50*time.Millisecond)
}

func TestRunCommandDeliversUpdatesInOrder(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	var calls []string
	entered, release := make(chan struct{}), make(chan struct{})
	h := CommandHandler{
		Stage: func(stage string, ahead int) {
			calls = append(calls, fmt.Sprintf("stage %s %d", stage, ahead))
			if len(calls) == 1 {
				close(entered)
				<-release
			}
		},
		Stdout: func(data []byte) { calls = append(calls, "stdout "+string(data)) },
		Stderr: func(data []byte) { calls = append(calls, "stderr "+string(data)) },
		File: func(path string, data []byte) error {
			calls = append(calls, fmt.Sprintf("file %s %q", path, data))
			return nil
		},
	}
	req := testCommand()
	req.Results = []string{"out/a.txt", "out/empty.txt"}
	done := startRun(testContext(t), c, req, h)
	id := runFrame(t, received)

	sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{Stage: coord.CommandQueued, Ahead: 2}))
	waitSignal(t, entered)
	noFrame(t, received, 50*time.Millisecond)
	close(release)
	expectAck(t, received, id)

	updates := []coord.CommandUpdate{
		{Stage: coord.CommandSyncing},
		{Stage: coord.CommandRunning},
		{Stdout: []byte("hello\n")},
		{Stderr: []byte("warn\n")},
		{File: "out/a.txt", Data: []byte("part1")},
		{File: "out/a.txt", Data: []byte("part2")},
		{File: "out/empty.txt"},
	}
	for _, u := range updates {
		sendFrames(t, srv, commandUpdate(id, u))
	}
	for range updates {
		expectAck(t, received, id)
	}
	want := coord.CommandOutcome{DurationMS: 42, Files: []coord.CommandFile{{Path: "out/a.txt", Size: 10}, {Path: "out/empty.txt"}}}
	sendFrames(t, srv, outcomeReply(id, want))
	r := waitRun(t, done)
	if r.err != nil || !reflect.DeepEqual(r.outcome, want) {
		t.Fatalf("RunCommand = %+v, %v; want %+v", r.outcome, r.err, want)
	}
	wantCalls := []string{
		"stage queued 2", "stage syncing 0", "stage running 0", "stdout hello\n", "stderr warn\n",
		`file out/a.txt "part1"`, `file out/a.txt "part2"`, `file out/empty.txt ""`,
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("handler calls = %q, want %q", calls, wantCalls)
	}
	noFrame(t, received, 20*time.Millisecond)
}

func TestRunCommandDropsUnrequestedFiles(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	var (
		files  []string
		stdout []string
	)
	h := CommandHandler{
		Stdout: func(data []byte) { stdout = append(stdout, string(data)) },
		File: func(path string, data []byte) error {
			files = append(files, fmt.Sprintf("%s %q", path, data))
			return nil
		},
	}
	req := testCommand()
	req.Results = []string{"out/a.txt"}
	done := startRun(testContext(t), c, req, h)
	id := runFrame(t, received)
	updates := []coord.CommandUpdate{
		{File: "out/a.txt", Data: []byte("part1")},
		{File: ".bashrc", Data: []byte("evil")},
		{File: "out/b.txt", Data: []byte("other"), Stdout: []byte("kept\n")},
		{File: "out/a.txt", Data: []byte("part2")},
	}
	for _, u := range updates {
		sendFrames(t, srv, commandUpdate(id, u))
	}
	for range updates {
		expectAck(t, received, id)
	}
	want := coord.CommandOutcome{DurationMS: 7, Files: []coord.CommandFile{{Path: "out/a.txt", Size: 10}}}
	sendFrames(t, srv, outcomeReply(id, want))
	r := waitRun(t, done)
	if r.err != nil || !reflect.DeepEqual(r.outcome, want) {
		t.Fatalf("RunCommand = %+v, %v; want %+v", r.outcome, r.err, want)
	}
	if wantFiles := []string{`out/a.txt "part1"`, `out/a.txt "part2"`}; !reflect.DeepEqual(files, wantFiles) {
		t.Fatalf("File calls = %q, want only the requested path %q", files, wantFiles)
	}
	if !reflect.DeepEqual(stdout, []string{"kept\n"}) {
		t.Fatalf("stdout = %q, want the output that shared a frame with a dropped chunk", stdout)
	}
	noFrame(t, received, 20*time.Millisecond)
}

func TestRunCommandErrorResponse(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	done := startRun(testContext(t), c, testCommand(), CommandHandler{})
	id := runFrame(t, received)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: id, Error: &coord.Error{Code: coord.CodeUnauthorized, Message: "agent commands are off"}})
	r := waitRun(t, done)
	if perr, ok := errors.AsType[*coord.Error](r.err); !ok || perr.Code != coord.CodeUnauthorized {
		t.Fatalf("RunCommand error = %v, want %s", r.err, coord.CodeUnauthorized)
	}
	if synced, ok := errors.AsType[*CommandSyncedError](r.err); ok {
		t.Fatalf("RunCommand error = %#v, want no sync report without one in the reply", synced)
	}

	done = startRun(testContext(t), c, testCommand(), CommandHandler{})
	id = runFrame(t, received)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: id})
	if r := waitRun(t, done); !errors.Is(r.err, coord.ErrInvalidFrame) {
		t.Fatalf("response without an outcome = %v, want an invalid reply", r.err)
	}
}

func TestRunCommandErrorAfterSyncKeepsTheReport(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	report := coord.SyncReport{Roots: []coord.SyncRoot{{
		Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc123",
		Captured: "20261228T064512Z-576ecf0c", Dropped: []string{"20261201T000000Z-0badc0de"},
	}}, DurationMS: 7}
	done := startRun(testContext(t), c, testCommand(), CommandHandler{})
	id := runFrame(t, received)
	sendFrames(t, srv, coord.Frame{
		Type: coord.TypeResponse, ID: id, Sync: &report,
		Error: &coord.Error{Code: coord.CodeBusy, Message: "another origin holds the lease on /work/a"},
	})
	r := waitRun(t, done)
	synced, ok := errors.AsType[*CommandSyncedError](r.err)
	if !ok || !reflect.DeepEqual(synced.Sync, report) {
		t.Fatalf("RunCommand error = %#v, want a *CommandSyncedError with %+v", r.err, report)
	}
	perr, ok := errors.AsType[*coord.Error](r.err)
	if !ok || perr.Code != coord.CodeBusy || perr.Message != "another origin holds the lease on /work/a" {
		t.Fatalf("RunCommand error = %v, want the coordinator's %s", r.err, coord.CodeBusy)
	}
	if r.err.Error() != perr.Error() {
		t.Fatalf("RunCommand error text = %q, want the coordinator's %q", r.err.Error(), perr.Error())
	}
}

func TestRunCommandFileFailureAndErrorAfterSync(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	errDisk := errors.New("disk full")
	req := testCommand()
	req.Results = []string{"out/a.txt"}
	done := startRun(testContext(t), c, req, CommandHandler{File: func(string, []byte) error { return errDisk }})
	id := runFrame(t, received)
	sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{File: "out/a.txt", Data: []byte("part1")}))
	expectFrame(t, received, coord.TypeCancelCommand, id)
	expectAck(t, received, id)
	report := coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Captured: "20261228T064512Z-576ecf0c"}}}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: id, Sync: &report, Error: &coord.Error{Code: coord.CodeCommandFailed, Message: "the sandbox isn't usable"}})
	r := waitRun(t, done)
	if !errors.Is(r.err, errDisk) {
		t.Fatalf("RunCommand error = %v, want the handler's error", r.err)
	}
	if synced, ok := errors.AsType[*CommandSyncedError](r.err); !ok || !reflect.DeepEqual(synced.Sync, report) {
		t.Fatalf("RunCommand error = %v, want the sync report alongside the handler's error", r.err)
	}
	if perr, ok := errors.AsType[*coord.Error](r.err); !ok || perr.Code != coord.CodeCommandFailed {
		t.Fatalf("RunCommand error = %v, want the coordinator's %s", r.err, coord.CodeCommandFailed)
	}
}

func TestRunCommandCancelContext(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout []string
	done := startRun(ctx, c, testCommand(), CommandHandler{Stdout: func(data []byte) { stdout = append(stdout, string(data)) }})
	id := runFrame(t, received)
	sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{Stage: coord.CommandRunning}))
	expectAck(t, received, id)

	cancel()
	expectFrame(t, received, coord.TypeCancelCommand, id)
	sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{Stdout: []byte("late\n")}))
	expectAck(t, received, id)
	want := coord.CommandOutcome{ExitCode: -1, DurationMS: 9, Interrupted: coord.InterruptCancelled}
	sendFrames(t, srv, outcomeReply(id, want))
	r := waitRun(t, done)
	if r.err != nil || !reflect.DeepEqual(r.outcome, want) {
		t.Fatalf("RunCommand = %+v, %v; want %+v", r.outcome, r.err, want)
	}
	if !reflect.DeepEqual(stdout, []string{"late\n"}) {
		t.Fatalf("stdout = %q, want the update sent after cancelling", stdout)
	}
	noFrame(t, received, 50*time.Millisecond)
}

func TestRunCommandCancelWithoutAnswer(t *testing.T) {
	old := commandCancelWait
	commandCancelWait = 50 * time.Millisecond
	t.Cleanup(func() { commandCancelWait = old })
	c, _, received := commandCoordinator(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startRun(ctx, c, testCommand(), CommandHandler{})
	id := runFrame(t, received)
	cancel()
	expectFrame(t, received, coord.TypeCancelCommand, id)
	r := waitRun(t, done)
	if uerr, ok := errors.AsType[*OutcomeUnknownError](r.err); !ok || uerr.Op != coord.TypeRunCommand || !errors.Is(r.err, context.Canceled) {
		t.Fatalf("RunCommand = %v, want an unknown outcome caused by cancellation", r.err)
	}
}

func TestRunCommandFileHandlerFailure(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	errDisk := errors.New("disk full")
	var (
		files  int
		stdout []string
	)
	h := CommandHandler{
		Stdout: func(data []byte) { stdout = append(stdout, string(data)) },
		File: func(string, []byte) error {
			files++
			return errDisk
		},
	}
	req := testCommand()
	req.Results = []string{"out/a.txt"}
	done := startRun(testContext(t), c, req, h)
	id := runFrame(t, received)
	sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{File: "out/a.txt", Data: []byte("part1")}))
	expectFrame(t, received, coord.TypeCancelCommand, id)
	expectAck(t, received, id)

	sendFrames(t, srv,
		commandUpdate(id, coord.CommandUpdate{File: "out/a.txt", Data: []byte("part2")}),
		commandUpdate(id, coord.CommandUpdate{Stdout: []byte("more\n")}))
	expectAck(t, received, id)
	expectAck(t, received, id)
	want := coord.CommandOutcome{ExitCode: -1, DurationMS: 3, Interrupted: coord.InterruptCancelled}
	sendFrames(t, srv, outcomeReply(id, want))
	r := waitRun(t, done)
	if !errors.Is(r.err, errDisk) || !reflect.DeepEqual(r.outcome, want) {
		t.Fatalf("RunCommand = %+v, %v; want %+v with the handler's error", r.outcome, r.err, want)
	}
	if files != 1 || !reflect.DeepEqual(stdout, []string{"more\n"}) {
		t.Fatalf("File called %d times, stdout %q; want one call and the later output", files, stdout)
	}
	noFrame(t, received, 50*time.Millisecond)
}

func TestRunCommandConnectionLost(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	var stdout []string
	done := startRun(testContext(t), c, testCommand(), CommandHandler{Stdout: func(data []byte) { stdout = append(stdout, string(data)) }})
	id := runFrame(t, received)
	sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{Stdout: []byte("partial\n")}))
	if err := srv.Close(); err != nil {
		t.Fatalf("close server: %v", err)
	}
	r := waitRun(t, done)
	if _, ok := errors.AsType[*OutcomeUnknownError](r.err); !ok || !errors.Is(r.err, ErrOutcomeUnknown) {
		t.Fatalf("RunCommand = %v, want an unknown outcome", r.err)
	}
	if !reflect.DeepEqual(stdout, []string{"partial\n"}) {
		t.Fatalf("stdout = %q, want what arrived before the connection closed", stdout)
	}
}

func TestRunCommandOverrunFailsOnlyThatCommand(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls int
	h := CommandHandler{Stdout: func([]byte) {
		calls++
		if calls == 1 {
			close(entered)
			<-release
		}
	}}
	done := startRun(testContext(t), c, testCommand(), h)
	id := runFrame(t, received)
	sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{Stdout: []byte("first")}))
	waitSignal(t, entered)
	// The handler holds the first update, so these overfill the stream.
	for range 2*coord.CommandWindow + 1 {
		sendFrames(t, srv, commandUpdate(id, coord.CommandUpdate{Stdout: []byte("x")}))
	}
	deadline := time.Now().Add(time.Second)
	for commandCount(c) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("overrun command still registered")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	expectAck(t, received, id)
	expectFrame(t, received, coord.TypeCancelCommand, id)
	if r := waitRun(t, done); !errors.Is(r.err, coord.ErrInvalidFrame) {
		t.Fatalf("RunCommand = %v, want an invalid frame error", r.err)
	}
	if err := c.Err(); err != nil {
		t.Fatalf("client disconnected over one command: %v", err)
	}

	ctx := testContext(t)
	listDone := make(chan error, 1)
	go func() {
		_, err := c.ListInstances(ctx)
		listDone <- err
	}()
	f := nextFrame(t, received)
	if f.Type != coord.TypeListInstances {
		t.Fatalf("coordinator received %+v, want list_instances", f)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, Instances: []coord.Instance{{ID: "inst-a"}}})
	select {
	case err := <-listDone:
		if err != nil {
			t.Fatalf("ListInstances after an overrun: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ListInstances did not return")
	}
}

func TestRunCommandKeepsConcurrentCommandsApart(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	var outA, outB []string
	reqA, reqB := testCommand(), testCommand()
	reqA.Node, reqB.Node = "a", "b"
	doneA := startRun(testContext(t), c, reqA, CommandHandler{Stdout: func(data []byte) { outA = append(outA, string(data)) }})
	doneB := startRun(testContext(t), c, reqB, CommandHandler{Stdout: func(data []byte) { outB = append(outB, string(data)) }})
	ids := make(map[string]string)
	for range 2 {
		f := nextFrame(t, received)
		if f.Type != coord.TypeRunCommand {
			t.Fatalf("coordinator received %+v, want run_command", f)
		}
		ids[f.Node] = f.ID
	}
	if ids["a"] == "" || ids["b"] == "" || ids["a"] == ids["b"] {
		t.Fatalf("request ids = %v, want one per command", ids)
	}

	sendFrames(t, srv,
		commandUpdate(ids["b"], coord.CommandUpdate{Stdout: []byte("from b")}),
		commandUpdate(ids["a"], coord.CommandUpdate{Stdout: []byte("from a")}))
	acks := make(map[string]int)
	for range 2 {
		f := nextFrame(t, received)
		if f.Type != coord.TypeCommandAck || f.Acked != 1 {
			t.Fatalf("coordinator received %+v, want an acknowledgment", f)
		}
		acks[f.ID]++
	}
	if acks[ids["a"]] != 1 || acks[ids["b"]] != 1 {
		t.Fatalf("acknowledgments = %v, want one per command", acks)
	}
	sendFrames(t, srv, outcomeReply(ids["a"], coord.CommandOutcome{ExitCode: 1}), outcomeReply(ids["b"], coord.CommandOutcome{ExitCode: 2}))
	rA, rB := waitRun(t, doneA), waitRun(t, doneB)
	if rA.err != nil || rB.err != nil || rA.outcome.ExitCode != 1 || rB.outcome.ExitCode != 2 {
		t.Fatalf("outcomes = %+v, %v and %+v, %v", rA.outcome, rA.err, rB.outcome, rB.err)
	}
	if !reflect.DeepEqual(outA, []string{"from a"}) || !reflect.DeepEqual(outB, []string{"from b"}) {
		t.Fatalf("stdout a = %q, b = %q; want each command's own output", outA, outB)
	}
}

func TestRunCommandSkipsNilHandlers(t *testing.T) {
	c, srv, received := commandCoordinator(t)
	done := startRun(testContext(t), c, testCommand(), CommandHandler{})
	id := runFrame(t, received)
	updates := []coord.CommandUpdate{
		{Stage: coord.CommandRunning},
		{Stdout: []byte("out")},
		{Stderr: []byte("err")},
		{File: "out/a.txt", Data: []byte("data")},
	}
	for _, u := range updates {
		sendFrames(t, srv, commandUpdate(id, u))
	}
	for range updates {
		expectAck(t, received, id)
	}
	sendFrames(t, srv, outcomeReply(id, coord.CommandOutcome{DurationMS: 1}))
	if r := waitRun(t, done); r.err != nil || r.outcome.DurationMS != 1 {
		t.Fatalf("RunCommand = %+v, %v", r.outcome, r.err)
	}
}

func TestHelloAsksForNodeInstances(t *testing.T) {
	_, _, hello := fakeCoordinator(t, coordinatedEventBuffer)
	for _, op := range []string{coord.OperationInstanceNodes, coord.OperationNodeStart} {
		if !slices.Contains(hello.Operations, op) {
			t.Fatalf("hello operations = %q, want %q", hello.Operations, op)
		}
	}
	if slices.Contains(hello.Operations, coord.OperationNodeUnsafe) {
		t.Fatalf("hello operations = %q, want no %q: only a welcome offers it", hello.Operations, coord.OperationNodeUnsafe)
	}
}

func TestListSessions(t *testing.T) {
	c, srv, _ := pipeCoordinator(t, coord.TypeListSessions, coord.OperationInstanceNodes)
	if !c.CanListSessions() || !c.ShowsNodeInstances() {
		t.Fatalf("CanListSessions = %v, ShowsNodeInstances = %v with operations %q", c.CanListSessions(), c.ShowsNodeInstances(), c.welcome.Operations)
	}
	want := []coord.SessionSummary{
		{ID: "s-2", Name: "newer", CWD: "/work/a", LastModified: "2026-12-28T10:00:00Z", Model: "provider/model", MessageCount: 3, Tokens: coord.SessionTokens{Input: 10, Output: 5}, ParentID: "s-1"},
		{ID: "s-1", CWD: "/work/a"},
	}
	type result struct {
		sessions []coord.SessionSummary
		err      error
	}
	for _, node := range []string{"", "n64"} {
		ctx := testContext(t)
		done := make(chan result, 1)
		go func() {
			sessions, err := c.ListSessions(ctx, node, "/work/a")
			done <- result{sessions, err}
		}()
		f := readFrame(t, srv)
		if f.Type != coord.TypeListSessions || f.ID == "" || f.Node != node || f.CWD != "/work/a" {
			t.Fatalf("node %q: coordinator received %+v", node, f)
		}
		sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, Sessions: want})
		select {
		case r := <-done:
			if r.err != nil || !reflect.DeepEqual(r.sessions, want) {
				t.Fatalf("node %q: ListSessions = %+v, %v; want %+v", node, r.sessions, r.err, want)
			}
		case <-ctx.Done():
			t.Fatalf("node %q: ListSessions did not return", node)
		}
	}
}

func TestListSessionsRequiresAdvertisedSupport(t *testing.T) {
	ctx := testContext(t)
	// A nil link panics if ListSessions tries to send.
	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.TypeListInstances, coord.OperationInstanceNodes}}}
	if old.CanListSessions() {
		t.Fatal("CanListSessions = true without list_sessions advertised")
	}
	if _, err := old.ListSessions(ctx, "", "/work/a"); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatalf("ListSessions on an old coordinator = %v, want an unsupported error", err)
	}
	local := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.TypeListSessions}}}
	if local.ShowsNodeInstances() {
		t.Fatal("ShowsNodeInstances = true without instance_nodes advertised")
	}
	if _, err := local.ListSessions(ctx, "n64", "/work/a"); err == nil || !strings.Contains(err.Error(), "other nodes") {
		t.Fatalf("ListSessions on a node without instance_nodes = %v, want an unsupported error", err)
	}
	if _, err := local.ListSessions(ctx, "", "work/a"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("ListSessions with a relative directory = %v, want a refusal", err)
	}
}

type nodeStartResult struct {
	started NodeStarted
	err     error
}

func startOnNodeAsync(ctx context.Context, c *CoordinatedClient, start NodeStart) <-chan nodeStartResult {
	done := make(chan nodeStartResult, 1)
	go func() {
		started, err := c.StartOnNode(ctx, start)
		done <- nodeStartResult{started, err}
	}()
	return done
}

func waitNodeStart(t *testing.T, done <-chan nodeStartResult) nodeStartResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("StartOnNode did not return")
		return nodeStartResult{}
	}
}

func TestStartOnNode(t *testing.T) {
	c, srv, tap := pipeCoordinator(t, coord.OperationInstanceNodes, coord.OperationNodeStart)
	if !c.CanStartOnNodes() {
		t.Fatalf("CanStartOnNodes = false with operations %q", c.welcome.Operations)
	}
	report := coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc", Files: 1}}, DurationMS: 20}
	session := uuid.NewString()
	supplied := NewLaunchRequestID()
	for name, tc := range map[string]struct {
		start      NodeStart
		sync       *coord.SyncReport
		wantJoined bool
	}{
		"synced":            {start: NodeStart{Node: "n64", Directory: "/work/a", Name: "build", RequestID: supplied, Trust: coord.TrustYes}, sync: &report},
		"joined":            {start: NodeStart{Node: "n64", Directory: "/work/a"}, wantJoined: true},
		"no sync":           {start: NodeStart{Node: "n64", Directory: "/home/u/work/a", NoSync: true, Trust: coord.TrustNo}},
		"resume":            {start: NodeStart{Node: "n64", Directory: "/home/u/work/a", SessionID: session, RequestID: supplied}},
		"resume no sync":    {start: NodeStart{Node: "n64", Directory: "/home/u/work/a", SessionID: session, NoSync: true}},
		"generated request": {start: NodeStart{Node: "n64", Directory: "/work/a"}, sync: &report},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			s := tc.start
			done := startOnNodeAsync(ctx, c, s)
			f := readFrame(t, srv)
			raw := tap.take()
			if f.Type != coord.TypeStartInstance || f.ID == "" || f.Node != s.Node || f.CWD != s.Directory || f.SessionID != s.SessionID ||
				f.Name != s.Name || f.NoSync != s.NoSync || f.Trust != s.Trust {
				t.Fatalf("coordinator received %+v, want %+v", f, s)
			}
			if s.RequestID != "" && f.RequestID != s.RequestID {
				t.Fatalf("request id = %q, want caller's %q", f.RequestID, s.RequestID)
			}
			if s.RequestID == "" && !coord.ValidLaunchRequestID(f.RequestID) {
				t.Fatalf("generated request id %q is not a UUIDv7", f.RequestID)
			}
			if s.NoSync != strings.Contains(raw, `"no_sync":true`) {
				t.Fatalf("request sent %s, want no_sync %v", raw, s.NoSync)
			}
			inst := coord.Instance{ID: "remote", SessionID: cmp.Or(s.SessionID, "fresh"), CWD: s.Directory, Node: "n64", LaunchRequestID: f.RequestID}
			sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Instance: &inst, Sync: tc.sync})
			r := waitNodeStart(t, done)
			if r.err != nil || r.started.Instance == nil || r.started.Instance.ID != "remote" || r.started.Instance.Node != "n64" {
				t.Fatalf("StartOnNode = %+v, %v", r.started, r.err)
			}
			if !reflect.DeepEqual(r.started.Sync, tc.sync) || r.started.Joined != tc.wantJoined {
				t.Fatalf("StartOnNode sync = %+v, joined = %v; want %+v, %v", r.started.Sync, r.started.Joined, tc.sync, tc.wantJoined)
			}
		})
	}

	ctx := testContext(t)
	done := startOnNodeAsync(ctx, c, NodeStart{Node: "n64", Directory: "/home/u/work/a", SessionID: session})
	f := readFrame(t, srv)
	other := coord.Instance{ID: "remote", SessionID: uuid.NewString(), Node: "n64"}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Instance: &other})
	if r := waitNodeStart(t, done); !errors.Is(r.err, coord.ErrInvalidFrame) || r.started.Instance != nil {
		t.Fatalf("resume answered with another session = %+v, %v; want an invalid reply", r.started, r.err)
	}

	done = startOnNodeAsync(ctx, c, NodeStart{Node: "n64", Directory: "/work/a"})
	f = readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID})
	if r := waitNodeStart(t, done); !errors.Is(r.err, coord.ErrInvalidFrame) {
		t.Fatalf("reply without an instance = %+v, %v; want an invalid reply", r.started, r.err)
	}
}

func TestStartOnNodeResumesOnOlderCoordinator(t *testing.T) {
	c, srv, _ := pipeCoordinator(t, coord.OperationInstanceNodes)
	if c.CanStartOnNodes() {
		t.Fatal("CanStartOnNodes = true without start_on_node advertised")
	}
	session := uuid.NewString()
	done := startOnNodeAsync(testContext(t), c, NodeStart{Node: "n64", Directory: "/work/a", SessionID: session})
	f := readFrame(t, srv)
	if f.Type != coord.TypeStartInstance || f.Node != "n64" || f.SessionID != session || f.CWD != "/work/a" || f.NoSync || f.Trust != "" {
		t.Fatalf("coordinator received %+v", f)
	}
	remote := coord.Instance{ID: "remote", SessionID: session, CWD: "/work/a", Node: "n64", LinkState: coord.LinkConnected}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Instance: &remote})
	if r := waitNodeStart(t, done); r.err != nil || r.started.Instance == nil || r.started.Instance.ID != "remote" || r.started.Joined {
		t.Fatalf("StartOnNode resume = %+v, %v", r.started, r.err)
	}
}

func TestStartOnNodeErrorKeepsSyncReport(t *testing.T) {
	c, srv, _ := pipeCoordinator(t, coord.OperationInstanceNodes, coord.OperationNodeStart)
	report := coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc", Files: 3}}, DurationMS: 40}
	for _, code := range []string{coord.CodeTrustRequired, coord.CodeUnavailable, coord.CodeOutcomeUnknown} {
		done := startOnNodeAsync(testContext(t), c, NodeStart{Node: "n64", Directory: "/work/a"})
		f := readFrame(t, srv)
		sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: &coord.Error{Code: code, Message: "refused"}, Sync: &report})
		r := waitNodeStart(t, done)
		if perr, ok := errors.AsType[*coord.Error](r.err); !ok || perr.Code != code {
			t.Fatalf("%s: error = %v, want a *coord.Error with that code", code, r.err)
		}
		if errors.Is(r.err, ErrOutcomeUnknown) != (code == coord.CodeOutcomeUnknown) {
			t.Fatalf("%s: error = %v; ErrOutcomeUnknown only for %s", code, r.err, coord.CodeOutcomeUnknown)
		}
		if r.started.Instance != nil || r.started.Joined || !reflect.DeepEqual(r.started.Sync, &report) {
			t.Fatalf("%s: StartOnNode = %+v, want only the sync report %+v", code, r.started, report)
		}
	}
}

func TestStartOnNodeResumeRetriesBusy(t *testing.T) {
	c, srv, _ := pipeCoordinator(t, coord.OperationInstanceNodes, coord.OperationNodeStart)
	ctx := testContext(t)
	session := uuid.NewString()
	start := NodeStart{Node: "n64", Directory: "/home/u/work/a", SessionID: session}

	done := startOnNodeAsync(ctx, c, start)
	first := readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: first.ID, RequestID: first.RequestID, Error: &coord.Error{Code: coord.CodeBusy, Message: "worker starting"}})
	retry := readFrame(t, srv)
	if retry.Type != coord.TypeStartInstance || retry.ID == first.ID || retry.RequestID != first.RequestID || retry.SessionID != session || retry.Node != "n64" {
		t.Fatalf("retry = %+v, want the same start under request id %q", retry, first.RequestID)
	}
	inst := coord.Instance{ID: "remote", SessionID: session, Node: "n64"}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: retry.ID, RequestID: retry.RequestID, Instance: &inst})
	if r := waitNodeStart(t, done); r.err != nil || r.started.Instance == nil || r.started.Instance.ID != "remote" || r.started.Joined {
		t.Fatalf("resume after busy = %+v, %v", r.started, r.err)
	}

	done = startOnNodeAsync(ctx, c, start)
	f := readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: &coord.Error{Code: coord.CodeOutcomeUnknown, Message: "node link lost"}})
	if r := waitNodeStart(t, done); !errors.Is(r.err, ErrOutcomeUnknown) {
		t.Fatalf("resume with an unknown outcome = %+v, %v; want ErrOutcomeUnknown", r.started, r.err)
	}
	// An unknown outcome is never sent again, so this is the next frame.
	listed := make(chan error, 1)
	go func() {
		_, err := c.ListInstances(ctx)
		listed <- err
	}()
	if f = readFrame(t, srv); f.Type != coord.TypeListInstances {
		t.Fatalf("coordinator received %+v after an unknown outcome, want list_instances", f)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID})
	if err := <-listed; err != nil {
		t.Fatal(err)
	}
}

func TestStartOnNodeRefusesWithoutSending(t *testing.T) {
	ctx := testContext(t)
	session := uuid.NewString()
	// A nil link panics if a refused start tries to send.
	local := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationSavedSessionLaunch, coord.OperationNodeStart}}}
	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationInstanceNodes}}}
	nodes := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationInstanceNodes, coord.OperationNodeStart}}}
	for name, tc := range map[string]struct {
		c     *CoordinatedClient
		start NodeStart
		want  string
		is    error
	}{
		"without instance_nodes":    {c: local, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session}, want: "start the instance on this machine instead"},
		"new start without support": {c: old, start: NodeStart{Node: "n64", Directory: "/work/a"}, want: "update the daemon"},
		"no_sync without support":   {c: old, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, NoSync: true}, want: "update the daemon"},
		"trust without support":     {c: old, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, Trust: coord.TrustYes}, want: "update the daemon"},
		"empty node":                {c: nodes, start: NodeStart{Directory: "/work/a"}, want: "node name required"},
		"long node":                 {c: nodes, start: NodeStart{Node: strings.Repeat("n", maxFrameIDBytes+1), Directory: "/work/a"}, is: coord.ErrInvalidFrame},
		"invalid trust":             {c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", Trust: "maybe"}, want: "trust"},
		"malformed request id":      {c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", RequestID: "not-a-uuid"}, is: ErrInvalidRequestID},
		"UUIDv4 request id":         {c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", RequestID: NewRequestID()}, is: ErrInvalidRequestID},
		"unsafe without support":    {c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", Unsafe: true}, want: "too old"},
		"unsafe resume without support": {
			c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, Unsafe: true}, want: "too old",
		},
	} {
		started, err := tc.c.StartOnNode(ctx, tc.start)
		switch {
		case started.Instance != nil || started.Sync != nil || started.Joined:
			t.Errorf("%s: StartOnNode = %+v, want nothing started", name, started)
		case tc.is != nil && !errors.Is(err, tc.is):
			t.Errorf("%s: error = %v, want %v", name, err, tc.is)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error = %v, want one mentioning %q", name, err, tc.want)
		}
	}
}

func TestStartUnsafeOnNode(t *testing.T) {
	c, srv, _ := pipeCoordinator(t, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.TypeListSessions, coord.OperationNodeSessions, coord.OperationNodeUnsafe)
	if !c.CanStartUnsafeOnNodes() {
		t.Fatalf("CanStartUnsafeOnNodes = false with operations %q", c.welcome.Operations)
	}
	session := uuid.NewString()
	supplied := NewLaunchRequestID()
	for name, start := range map[string]NodeStart{
		"synced":             {Node: "n64", Directory: "/work/a", Name: "build", RequestID: supplied, Unsafe: true},
		"no sync with trust": {Node: "n64", Directory: "/home/u/work/a", NoSync: true, Trust: coord.TrustYes, Unsafe: true},
		"resume":             {Node: "n64", Directory: "/home/u/work/a", SessionID: session, Unsafe: true},
		"copy":               {Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: coord.LocalNodeName, Unsafe: true},
	} {
		t.Run(name, func(t *testing.T) {
			done := startOnNodeAsync(testContext(t), c, start)
			f := readFrame(t, srv)
			if f.Type != coord.TypeStartUnsafeInstance || f.Node != "n64" || f.CWD != start.Directory || f.SessionID != start.SessionID || f.SessionNode != start.SessionNode ||
				f.Name != start.Name || f.NoSync != start.NoSync || f.Trust != start.Trust || !coord.ValidLaunchRequestID(f.RequestID) {
				t.Fatalf("coordinator received %+v, want an unsafe start of %+v", f, start)
			}
			if start.RequestID != "" && f.RequestID != start.RequestID {
				t.Fatalf("request id = %q, want caller's %q", f.RequestID, start.RequestID)
			}
			inst := coord.Instance{ID: "remote", SessionID: cmp.Or(start.SessionID, "fresh"), CWD: start.Directory, Node: "n64", Unsafe: true, LaunchRequestID: f.RequestID}
			reply := coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Instance: &inst}
			if start.SessionNode != "" {
				reply.Pull = &coord.SessionPull{From: start.SessionNode, Session: session, Copy: uuid.NewString()}
				inst.SessionID = reply.Pull.Copy
			}
			sendFrames(t, srv, reply)
			if r := waitNodeStart(t, done); r.err != nil || r.started.Instance == nil || r.started.Instance.ID != "remote" || !r.started.Instance.Unsafe {
				t.Fatalf("StartOnNode = %+v, %v; want the unsafe instance", r.started, r.err)
			}
		})
	}
}

func TestListAllSessions(t *testing.T) {
	c, srv, tap := pipeCoordinator(t, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.TypeListSessions, coord.OperationNodeSessions)
	if !c.CanListAllSessions() {
		t.Fatalf("CanListAllSessions = false with operations %q", c.welcome.Operations)
	}
	want := AllSessions{
		Sessions: []coord.SessionSummary{{ID: "s-2", Node: "n64", ParentNode: coord.LocalNodeName}, {ID: "s-1", Node: coord.LocalNodeName}},
		Sources:  []coord.SessionSource{{Node: coord.LocalNodeName}, {Node: "n64"}, {Node: "pi", Error: &coord.Error{Code: coord.CodeUnavailable, Message: "node pi is unreachable"}}},
	}
	type result struct {
		all AllSessions
		err error
	}
	ctx := testContext(t)
	done := make(chan result, 1)
	go func() {
		all, err := c.ListAllSessions(ctx, "/work/a")
		done <- result{all, err}
	}()
	f := readFrame(t, srv)
	if raw := tap.take(); f.Type != coord.TypeListSessions || f.ID == "" || f.Node != "" || f.CWD != "/work/a" || !f.AllNodes || !strings.Contains(raw, `"all_nodes":true`) {
		t.Fatalf("coordinator received %+v (%s), want list_sessions with all_nodes", f, raw)
	}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, Sessions: want.Sessions, SessionSources: want.Sources})
	select {
	case r := <-done:
		if r.err != nil || !reflect.DeepEqual(r.all, want) {
			t.Fatalf("ListAllSessions = %+v, %v; want %+v", r.all, r.err, want)
		}
	case <-ctx.Done():
		t.Fatal("ListAllSessions did not return")
	}
}

func TestListAllSessionsRefusesWithoutSending(t *testing.T) {
	ctx := testContext(t)
	// A nil link panics if a refused request tries to send.
	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationInstanceNodes, coord.TypeListSessions}}}
	if old.CanListAllSessions() {
		t.Fatal("CanListAllSessions = true without node_sessions advertised")
	}
	if _, err := old.ListAllSessions(ctx, "/work/a"); err == nil || !strings.Contains(err.Error(), "update the daemon") {
		t.Fatalf("ListAllSessions on an older coordinator = %v, want an update the daemon refusal", err)
	}
	current := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationNodeSessions}}}
	if _, err := current.ListAllSessions(ctx, "work/a"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("ListAllSessions with a relative directory = %v, want a refusal", err)
	}
}

func TestStartFromAnotherNode(t *testing.T) {
	c, srv, tap := pipeCoordinator(t, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.OperationNodeSessions)
	session := uuid.NewString()
	report := coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 2}
	for name, tc := range map[string]struct {
		start      NodeStart
		sync       *coord.SyncReport
		wantJoined bool
	}{
		"to a node":         {start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: coord.LocalNodeName}, sync: &report},
		"joined":            {start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: "pi"}, wantJoined: true},
		"to a node no sync": {start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: "pi", NoSync: true}},
		"to this machine":   {start: NodeStart{Directory: "/work/a", SessionID: session, SessionNode: "n64"}},
	} {
		t.Run(name, func(t *testing.T) {
			done := startOnNodeAsync(testContext(t), c, tc.start)
			f := readFrame(t, srv)
			raw := tap.take()
			if f.Type != coord.TypeStartInstance || f.Node != tc.start.Node || f.SessionID != session || f.SessionNode != tc.start.SessionNode || f.CWD != "/work/a" ||
				!strings.Contains(raw, `"session_node":"`+tc.start.SessionNode+`"`) {
				t.Fatalf("coordinator received %+v (%s), want %+v", f, raw, tc.start)
			}
			pull := coord.SessionPull{From: tc.start.SessionNode, Session: session, Copy: uuid.NewString(), Running: true, Bytes: 10}
			inst := coord.Instance{ID: "resumed", SessionID: pull.Copy, Node: tc.start.Node, LaunchRequestID: f.RequestID}
			sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Instance: &inst, Sync: tc.sync, Pull: &pull})
			r := waitNodeStart(t, done)
			if r.err != nil || r.started.Instance == nil || r.started.Instance.SessionID != pull.Copy || r.started.Pull == nil || *r.started.Pull != pull {
				t.Fatalf("StartOnNode = %+v, %v; want the copy %+v resumed", r.started, r.err, pull)
			}
			if !reflect.DeepEqual(r.started.Sync, tc.sync) || r.started.Joined != tc.wantJoined {
				t.Fatalf("StartOnNode sync = %+v, joined = %v; want %+v, %v", r.started.Sync, r.started.Joined, tc.sync, tc.wantJoined)
			}
		})
	}

	ctx := testContext(t)
	start := NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: coord.LocalNodeName}
	done := startOnNodeAsync(ctx, c, start)
	f := readFrame(t, srv)
	pull := coord.SessionPull{From: coord.LocalNodeName, Session: session, Copy: uuid.NewString()}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: &coord.Error{Code: coord.CodeTrustRequired, Message: "trust it?"}, Pull: &pull})
	r := waitNodeStart(t, done)
	if e, ok := errors.AsType[*coord.Error](r.err); !ok || e.Code != coord.CodeTrustRequired || r.started.Instance != nil || r.started.Pull == nil || *r.started.Pull != pull {
		t.Fatalf("refused StartOnNode = %+v, %v; want trust_required with the copy %+v", r.started, r.err, pull)
	}

	done = startOnNodeAsync(ctx, c, start)
	f = readFrame(t, srv)
	inst := coord.Instance{ID: "resumed", SessionID: uuid.NewString(), Node: "n64"}
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Instance: &inst})
	if r := waitNodeStart(t, done); !errors.Is(r.err, coord.ErrInvalidFrame) {
		t.Fatalf("reply without the copy = %+v, %v; want an invalid reply", r.started, r.err)
	}

	// A busy start isn't sent again: it would copy the session again.
	done = startOnNodeAsync(ctx, c, start)
	f = readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: &coord.Error{Code: coord.CodeBusy, Message: "busy"}})
	if r := waitNodeStart(t, done); r.err == nil {
		t.Fatalf("busy start = %+v, want the refusal", r.started)
	}
}

func TestStartFromAnotherNodeRefusesWithoutSending(t *testing.T) {
	ctx := testContext(t)
	session := uuid.NewString()
	// A nil link panics if a refused start tries to send.
	old := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationInstanceNodes, coord.OperationNodeStart}}}
	nodes := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationInstanceNodes, coord.OperationNodeStart, coord.OperationNodeSessions}}}
	unsafe := &CoordinatedClient{welcome: coord.Frame{Operations: []string{coord.OperationInstanceNodes, coord.OperationNodeStart, coord.OperationNodeSessions, coord.OperationNodeUnsafe}}}
	for name, tc := range map[string]struct {
		c     *CoordinatedClient
		start NodeStart
		want  string
		is    error
	}{
		"without node_sessions":      {c: old, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: "pi"}, want: "update the daemon"},
		"here without node_sessions": {c: old, start: NodeStart{Directory: "/work/a", SessionID: session, SessionNode: "pi"}, want: "update the daemon"},
		"already on the target":      {c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: "n64"}, want: "already on n64"},
		"already here":               {c: nodes, start: NodeStart{Directory: "/work/a", SessionID: session, SessionNode: coord.LocalNodeName}, want: "already on local"},
		"without a session":          {c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", SessionNode: "pi"}, want: "session ID required"},
		"no_sync here":               {c: nodes, start: NodeStart{Directory: "/work/a", SessionID: session, SessionNode: "pi", NoSync: true}, want: "only for a start on another node"},
		"unsafe here":                {c: unsafe, start: NodeStart{Directory: "/work/a", SessionID: session, SessionNode: "pi", Unsafe: true}, want: "only for a start on another node"},
		"unsafe copy without support": {
			c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: "pi", Unsafe: true}, want: "too old",
		},
		"long source": {c: nodes, start: NodeStart{Node: "n64", Directory: "/work/a", SessionID: session, SessionNode: strings.Repeat("n", maxFrameIDBytes+1)}, is: coord.ErrInvalidFrame},
	} {
		started, err := tc.c.StartOnNode(ctx, tc.start)
		switch {
		case started.Instance != nil || started.Pull != nil:
			t.Errorf("%s: StartOnNode = %+v, want nothing started", name, started)
		case tc.is != nil && !errors.Is(err, tc.is):
			t.Errorf("%s: error = %v, want %v", name, err, tc.is)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error = %v, want one mentioning %q", name, err, tc.want)
		}
	}
}

func TestHandoffCarriesAttachedInstance(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	remote := coord.Instance{ID: "inst-a", SessionID: "s", Node: "n64", LinkState: coord.LinkConnected}
	type result struct {
		h   *Handoff
		err error
	}
	done := make(chan result, 1)

	go func() {
		h, err := c.AttachSnapshot(ctx, "inst-a")
		done <- result{h, err}
	}()
	attach := readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID, InstanceID: "inst-a", Instance: &remote})
	f, _ := readCommand(t, srv)
	sendWorkerResult(t, srv, f, json.RawMessage(testSnapshot))
	r := <-done
	if r.err != nil || r.h.Instance == nil || r.h.Instance.ID != remote.ID || r.h.Instance.Node != remote.Node {
		t.Fatalf("AttachSnapshot = %+v, %v; want instance %+v", r.h, r.err, remote)
	}
	after := r.h.Cursor.Position()

	go func() {
		h, err := c.Resume(ctx, after)
		done <- result{h, err}
	}()
	attach = readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID, InstanceID: "inst-a", Instance: &remote})
	f, _ = readCommand(t, srv)
	sendWorkerResult(t, srv, f, ReplayPage{})
	r = <-done
	if r.err != nil || r.h.Instance == nil || r.h.Instance.Node != "n64" {
		t.Fatalf("Resume = %+v, %v; want instance on n64", r.h, r.err)
	}

	go func() {
		h, err := c.Resume(ctx, after)
		done <- result{h, err}
	}()
	attach = readFrame(t, srv)
	sendFrames(t, srv, coord.Frame{Type: coord.TypeResponse, ID: attach.ID, InstanceID: "inst-a"})
	f, _ = readCommand(t, srv)
	sendWorkerResult(t, srv, f, ReplayPage{})
	if r = <-done; r.err != nil || r.h.Instance != nil {
		t.Fatalf("Resume without a summary = %+v, %v; want a nil instance", r.h, r.err)
	}
}

func TestEventCursorResyncsAfterNodeLinkLost(t *testing.T) {
	c, srv, _ := fakeCoordinator(t, coordinatedEventBuffer)
	ctx := testContext(t)
	cursor := NewEventCursor(coord.Position{InstanceID: "inst-a", Epoch: testEpoch, Offset: 4})
	sendFrames(t, srv, coord.Frame{Type: coord.TypeEvent, InstanceID: "inst-a", SessionID: "s", Error: &coord.Error{Code: coord.CodeNodeLinkLost, Message: "node n64 unreachable"}})
	select {
	case f := <-c.Events():
		ok, err := cursor.Accept(f)
		perr, isCoord := errors.AsType[*coord.Error](err)
		if ok || !errors.Is(err, ErrResyncRequired) || !isCoord || perr.Code != coord.CodeNodeLinkLost {
			t.Fatalf("Accept = %v, %v; want a resync for node_link_lost", ok, err)
		}
		if cursor.Position().Offset != 4 {
			t.Fatalf("cursor moved to %d", cursor.Position().Offset)
		}
	case <-ctx.Done():
		t.Fatal("node_link_lost event was not delivered")
	}
}

func TestCheckResume(t *testing.T) {
	local := coord.Instance{ID: "w", CWD: "/work/repo", SessionID: "s"}
	onNode := local
	onNode.Node = "pi"
	unsafeLocal := local
	unsafeLocal.Unsafe = true
	unsafeNode := onNode
	unsafeNode.Unsafe = true
	noSession := local
	noSession.SessionID = ""
	relative := local
	relative.CWD = "repo"
	launch := []string{coord.OperationSavedSessionLaunch, coord.TypeStartUnsafeInstance}
	nodes := append(slices.Clone(launch), coord.OperationInstanceNodes)
	for _, tc := range []struct {
		name   string
		ops    []string
		target coord.Instance
		want   string
	}{
		{"local", launch, local, ""},
		{"unsafe local", launch, unsafeLocal, ""},
		{"on a node", nodes, onNode, ""},
		{"unsafe on a node", append(slices.Clone(nodes), coord.OperationNodeUnsafe), unsafeNode, ""},
		{"no saved session", launch, noSession, "no saved session"},
		{"daemon can't launch saved sessions", []string{coord.TypeStartUnsafeInstance}, local, "can't resume saved sessions"},
		{"relative directory", launch, relative, "absolute project directory"},
		{"daemon can't start unsafe", []string{coord.OperationSavedSessionLaunch}, unsafeLocal, "without the sandbox"},
		{"daemon can't show nodes", launch, onNode, "instances on other nodes"},
		// Starting unsafe here doesn't mean the daemon relays it to a node.
		{"daemon can't start unsafe on nodes", nodes, unsafeNode, "outside the sandbox on other nodes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &CoordinatedClient{welcome: coord.Frame{Operations: tc.ops}}
			err := c.CheckResume(tc.target)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("CheckResume = %v, want %q", err, tc.want)
			}
		})
	}
}
