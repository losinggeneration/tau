//go:build unix

package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"golang.org/x/sys/unix"
)

type fakeWorker struct {
	req     LaunchRequest
	link    *Link
	welcome Frame
	frames  chan Frame
}

type harness struct {
	t       *testing.T
	path    string
	workers chan *fakeWorker
	cwd     string
	// stopping is closed once the coordinator starts shutting down, when a
	// worker that dials late is turned away.
	stopping <-chan struct{}
}

func startCoordinator(t *testing.T, launch func(*harness) LaunchFunc, timeout time.Duration, opts ...RecoverableOption) *harness {
	t.Helper()
	h := &harness{t: t, path: filepath.Join(socketDir(t), "c.sock"), workers: make(chan *fakeWorker, 8), cwd: t.TempDir()}
	if launch == nil {
		launch = (*harness).spawnWorker
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.stopping = ctx.Done()
	done := make(chan error, 1)
	go func() { done <- runWithReceipts(ctx, h.path, launch(h), timeout, "", opts...) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(testTimeout):
			t.Errorf("coordinator did not stop")
		}
	})
	return h
}

// spawnWorker models a detached worker: it dials back with the launch token.
func (h *harness) spawnWorker() LaunchFunc {
	const pid = 42
	return func(_ context.Context, req LaunchRequest) error {
		go func() {
			hello := Frame{Role: RoleWorker, Token: req.Token, Instance: &Instance{
				ID: req.InstanceID, NodeID: "node", CWD: req.CWD, SessionID: cmp.Or(req.SessionID, "session-"+req.InstanceID), PID: pid,
				LaunchRequestID: req.LaunchRequestID,
			}}
			link, welcome, err := Dial(context.Background(), WorkerSocketPath(h.path), hello)
			if err != nil {
				select {
				case <-h.stopping:
				default:
					h.t.Errorf("worker dial: %v", err)
				}
				return
			}
			w := &fakeWorker{req: req, link: link, welcome: welcome, frames: make(chan Frame, 2*MaxPending)}
			h.workers <- w
			for {
				f, err := link.Read()
				if err != nil {
					close(w.frames)
					return
				}
				w.frames <- f
			}
		}()
		return nil
	}
}

func (h *harness) dial(role string) (*Link, Frame) {
	h.t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		link, welcome, err := Dial(ctx, h.path, Frame{Role: role})
		cancel()
		if err == nil {
			h.t.Cleanup(func() { _ = link.Close() })
			return link, welcome
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("dial: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) client() (*Link, Frame) {
	h.t.Helper()
	return h.dial(RoleClient)
}

func (h *harness) nextWorker() *fakeWorker {
	h.t.Helper()
	select {
	case w := <-h.workers:
		return w
	case <-time.After(testTimeout):
		h.t.Fatal("worker did not register")
		return nil
	}
}

func readFrame(t *testing.T, l *Link) Frame {
	t.Helper()
	type result struct {
		f   Frame
		err error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := l.Read()
		ch <- result{f, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("read: %v", r.err)
		}
		return r.f
	case <-time.After(testTimeout):
		t.Fatal("read timed out")
		return Frame{}
	}
}

func (w *fakeWorker) next(t *testing.T) Frame {
	t.Helper()
	select {
	case f, ok := <-w.frames:
		if !ok {
			t.Fatal("worker link closed")
		}
		return f
	case <-time.After(testTimeout):
		t.Fatal("worker read timed out")
		return Frame{}
	}
}

func mustSend(t *testing.T, l *Link, f Frame) {
	t.Helper()
	if err := l.Send(f); err != nil {
		t.Fatalf("send %s: %v", f.Type, err)
	}
}

func request(t *testing.T, l *Link, f Frame) Frame {
	t.Helper()
	mustSend(t, l, f)
	return readFrame(t, l)
}

func wantError(t *testing.T, f Frame, id, code string) {
	t.Helper()
	if f.Type != TypeResponse || f.ID != id || f.Error == nil || f.Error.Code != code {
		t.Fatalf("frame = %+v (error %v), want response %q with %s", f, f.Error, id, code)
	}
}

func newLaunchID() string {
	return uuid.Must(uuid.NewV7()).String()
}

func (h *harness) start(c *Link, id string) (Instance, *fakeWorker) {
	h.t.Helper()
	mustSend(h.t, c, Frame{Type: TypeStartInstance, ID: id, RequestID: newLaunchID(), CWD: h.cwd})
	w := h.nextWorker()
	resp := readFrame(h.t, c)
	if resp.Type != TypeResponse || resp.ID != id || resp.Error != nil || resp.Instance == nil {
		h.t.Fatalf("start response = %+v (error %v)", resp, resp.Error)
	}
	if resp.Instance.ID != w.req.InstanceID || resp.Instance.CWD != h.cwd || resp.Instance.State != StateAwaitingUser {
		h.t.Fatalf("started instance = %+v, launch %+v", resp.Instance, w.req)
	}
	if w.welcome.Generation == "" || w.welcome.InstanceID != w.req.InstanceID {
		h.t.Fatalf("worker welcome = %+v", w.welcome)
	}
	return *resp.Instance, w
}

func TestWorkerSocketRejectsClients(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	h.client()
	for name, tc := range map[string]struct {
		path  string
		hello Frame
		code  string
	}{
		"client on the worker socket": {WorkerSocketPath(h.path), Frame{Role: RoleClient}, CodeInvalidRole},
		// Workers launched before the split still dial the client socket.
		"worker on the client socket": {h.path, Frame{Role: RoleWorker, Token: "guess", Instance: &Instance{ID: "x"}}, CodeUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Dial(context.Background(), tc.path, tc.hello)
			var protoErr *Error
			if !errors.As(err, &protoErr) || protoErr.Code != tc.code {
				t.Fatalf("Dial error = %v, want %s", err, tc.code)
			}
		})
	}
}

func TestWorkerSocketFloodDoesNotBlockClients(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	h.client()
	for range maxConnections {
		conn, err := net.Dial("unix", WorkerSocketPath(h.path))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	link, _, err := Dial(ctx, h.path, Frame{Role: RoleClient})
	if err != nil {
		t.Fatalf("client dial with the worker socket full: %v", err)
	}
	_ = link.Close()
}

func TestHandshakeRejections(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	_, welcome := h.client()
	if welcome.ClientID == "" || welcome.Generation == "" || welcome.Role != RoleClient {
		t.Fatalf("client welcome = %+v", welcome)
	}

	tests := map[string]struct {
		hello Frame
		code  string
	}{
		"version":     {Frame{Version: Version + 1, Role: RoleClient}, CodeUnsupportedVersion},
		"role":        {Frame{Role: "admin"}, CodeInvalidRole},
		"no role":     {Frame{}, CodeInvalidRole},
		"no token":    {Frame{Role: RoleWorker, Instance: &Instance{ID: "x"}}, CodeUnauthorized},
		"bad token":   {Frame{Role: RoleWorker, Token: "guess", Instance: &Instance{ID: "x"}}, CodeUnauthorized},
		"no instance": {Frame{Role: RoleWorker, Token: "guess"}, CodeUnauthorized},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			path := h.path
			if tc.hello.Role == RoleWorker {
				path = WorkerSocketPath(h.path)
			}
			_, _, err := Dial(context.Background(), path, tc.hello)
			var protoErr *Error
			if !errors.As(err, &protoErr) || protoErr.Code != tc.code {
				t.Fatalf("Dial error = %v, want %s", err, tc.code)
			}
		})
	}

	t.Run("first frame not hello", func(t *testing.T) {
		conn, err := net.Dial("unix", h.path)
		if err != nil {
			t.Fatal(err)
		}
		raw := NewLink(conn)
		defer raw.Close()
		wantError(t, request(t, raw, Frame{Type: TypeListInstances, ID: "1"}), "", CodeInvalidFrame)
	})
}

func TestWorkerTokenIsSingleUseAndBoundToInstance(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []LaunchRequest
	)
	record := func(*harness) LaunchFunc {
		return func(_ context.Context, req LaunchRequest) error {
			mu.Lock()
			reqs = append(reqs, req)
			mu.Unlock()
			return nil
		}
	}
	h := startCoordinator(t, record, 200*time.Millisecond)
	c, _ := h.client()
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "s1", RequestID: newLaunchID(), CWD: h.cwd})
	var req LaunchRequest
	deadline := time.Now().Add(testTimeout)
	for {
		mu.Lock()
		if len(reqs) == 1 {
			req = reqs[0]
		}
		mu.Unlock()
		if req.Token != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if req.Token == "" || req.InstanceID == "" || req.CWD != h.cwd {
		t.Fatalf("launch request = %+v", req)
	}

	_, _, err := Dial(context.Background(), WorkerSocketPath(h.path), Frame{Role: RoleWorker, Token: req.Token, Instance: &Instance{ID: "other"}})
	var protoErr *Error
	if !errors.As(err, &protoErr) || protoErr.Code != CodeUnauthorized {
		t.Fatalf("mismatched instance error = %v", err)
	}

	resp := readFrame(t, c)
	wantError(t, resp, "s1", CodeLaunchFailed)
	if strings.Contains(resp.Error.Message, req.Token) {
		t.Fatalf("launch error leaks token: %q", resp.Error.Message)
	}

	_, _, err = Dial(context.Background(), WorkerSocketPath(h.path), Frame{Role: RoleWorker, Token: req.Token, Instance: &Instance{ID: req.InstanceID}})
	if !errors.As(err, &protoErr) || protoErr.Code != CodeUnauthorized {
		t.Fatalf("late registration error = %v, want unauthorized", err)
	}
}

func TestLaunchErrorClearsPendingAndRedactsToken(t *testing.T) {
	failing := func(*harness) LaunchFunc {
		return func(_ context.Context, req LaunchRequest) error {
			return fmt.Errorf("spawn failed with --token=%s", req.Token)
		}
	}
	h := startCoordinator(t, failing, launchTimeout)
	c, _ := h.client()
	for range 2 {
		resp := request(t, c, Frame{Type: TypeStartInstance, ID: "same", RequestID: newLaunchID(), CWD: h.cwd})
		wantError(t, resp, "same", CodeLaunchFailed)
		if !strings.Contains(resp.Error.Message, "[redacted]") || !strings.Contains(resp.Error.Message, "spawn failed") {
			t.Fatalf("launch error message = %q", resp.Error.Message)
		}
	}
	list := request(t, c, Frame{Type: TypeListInstances, ID: "l"})
	if len(list.Instances) != 0 {
		t.Fatalf("failed launch registered instances: %+v", list.Instances)
	}
}

func TestStartRejectsRelativeCWD(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "1", RequestID: newLaunchID(), CWD: "project"}), "1", CodeInvalidFrame)
	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "2", RequestID: newLaunchID()}), "2", CodeInvalidFrame)
}

func TestCommandTargetValidation(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, _ := h.start(c, "s")
	cmd := json.RawMessage(`{"type":"get_state"}`)

	wantError(t, request(t, c, Frame{Type: TypeCommand, ID: "1", Command: cmd}), "1", CodeInvalidFrame)
	wantError(t, request(t, c, Frame{Type: TypeCommand, ID: "2", InstanceID: "missing", Command: cmd}), "2", CodeNotFound)
	wantError(t, request(t, c, Frame{Type: TypeCommand, ID: "3", InstanceID: inst.ID}), "3", CodeInvalidFrame)
	wantError(t, request(t, c, Frame{Type: TypeCommand, InstanceID: inst.ID, Command: cmd}), "", CodeInvalidFrame)
	wantError(t, request(t, c, Frame{Type: TypeRegister, ID: "4"}), "4", CodeInvalidFrame)
	wantError(t, request(t, c, Frame{Type: TypeAttach, ID: "5", InstanceID: "missing"}), "5", CodeNotFound)
}

func TestRouteIDsAreIsolatedPerClient(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	a, aWelcome := h.client()
	b, bWelcome := h.client()
	inst, w := h.start(a, "start")
	cmd := json.RawMessage(`{"type":"get_state","id":"1"}`)

	mustSend(t, a, Frame{Type: TypeCommand, ID: "1", InstanceID: inst.ID, Command: cmd})
	mustSend(t, b, Frame{Type: TypeCommand, ID: "1", InstanceID: inst.ID, Command: cmd})
	routes := map[string]string{}
	for range 2 {
		f := w.next(t)
		if f.Type != TypeCommand || f.InstanceID != inst.ID || f.SessionID != inst.SessionID {
			t.Fatalf("worker frame = %+v", f)
		}
		if f.ID == "1" || f.ID == "" {
			t.Fatalf("client request ID forwarded unchanged: %q", f.ID)
		}
		if string(f.Command) != string(cmd) {
			t.Fatalf("command payload = %s, want %s", f.Command, cmd)
		}
		routes[f.ClientID] = f.ID
	}
	aRoute, bRoute := routes[aWelcome.ClientID], routes[bWelcome.ClientID]
	if aRoute == "" || bRoute == "" || aRoute == bRoute {
		t.Fatalf("routes = %v, clients %q %q", routes, aWelcome.ClientID, bWelcome.ClientID)
	}

	mustSend(t, w.link, Frame{Type: TypeResponse, ID: "1", Result: json.RawMessage(`{"spoof":true}`)})
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: bRoute, Result: json.RawMessage(`{"who":"b"}`)})
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: aRoute, Result: json.RawMessage(`{"who":"a"}`)})
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: aRoute, Result: json.RawMessage(`{"who":"replay"}`)})

	for name, tc := range map[string]struct {
		link *Link
		want string
	}{"a": {a, `{"who":"a"}`}, "b": {b, `{"who":"b"}`}} {
		resp := readFrame(t, tc.link)
		if resp.Type != TypeResponse || resp.ID != "1" || resp.InstanceID != inst.ID || string(resp.Result) != tc.want {
			t.Fatalf("client %s response = %+v result %s", name, resp, resp.Result)
		}
	}

	list := request(t, a, Frame{Type: TypeListInstances, ID: "after"})
	if list.ID != "after" || len(list.Instances) != 1 {
		t.Fatalf("replayed route reached client: %+v", list)
	}
}

func TestDuplicateAndPendingLimits(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	cmd := json.RawMessage(`{"type":"prompt"}`)

	mustSend(t, c, Frame{Type: TypeCommand, ID: "dup", InstanceID: inst.ID, Command: cmd})
	first := w.next(t)
	wantError(t, request(t, c, Frame{Type: TypeCommand, ID: "dup", InstanceID: inst.ID, Command: cmd}), "dup", CodeDuplicateID)

	for i := 1; i < MaxPending; i++ {
		mustSend(t, c, Frame{Type: TypeCommand, ID: fmt.Sprint(i), InstanceID: inst.ID, Command: cmd})
		w.next(t)
	}
	wantError(t, request(t, c, Frame{Type: TypeCommand, ID: "over", InstanceID: inst.ID, Command: cmd}), "over", CodeTooManyPending)

	mustSend(t, w.link, Frame{Type: TypeResponse, ID: first.ID, Result: json.RawMessage(`{}`)})
	if resp := readFrame(t, c); resp.ID != "dup" || resp.Error != nil {
		t.Fatalf("response = %+v", resp)
	}
	mustSend(t, c, Frame{Type: TypeCommand, ID: "dup", InstanceID: inst.ID, Command: cmd})
	if f := w.next(t); f.ID == first.ID {
		t.Fatalf("route ID reused: %q", f.ID)
	}
}

func TestEventsReachOnlySubscribersWithWorkerEnvelope(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	a, _ := h.client()
	b, _ := h.client()
	inst, w := h.start(a, "start")

	attach := request(t, a, Frame{Type: TypeAttach, ID: "att", InstanceID: inst.ID})
	if attach.Error != nil || attach.Instance == nil || attach.SessionID != inst.SessionID {
		t.Fatalf("attach = %+v", attach)
	}

	mustSend(t, w.link, Frame{Type: TypeEvent, InstanceID: "spoof", ClientID: "spoof", Event: json.RawMessage(`{"type":"message"}`)})
	ev := readFrame(t, a)
	if ev.Type != TypeEvent || ev.InstanceID != inst.ID || ev.SessionID != inst.SessionID || ev.ClientID != "" || string(ev.Event) != `{"type":"message"}` {
		t.Fatalf("event = %+v", ev)
	}
	if resp := request(t, b, Frame{Type: TypeListInstances, ID: "b"}); resp.Type != TypeResponse || resp.ID != "b" {
		t.Fatalf("unsubscribed client got %+v", resp)
	}

	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "r", Instance: &Instance{ID: inst.ID, SessionID: "session-2", State: "busy"}})
	if reg := w.next(t); reg.ID != "r" || reg.Error != nil || reg.Instance == nil || reg.Instance.SessionID != "session-2" {
		t.Fatalf("register ack = %+v", reg)
	}
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "bad", Instance: &Instance{ID: "other"}})
	if reg := w.next(t); reg.ID != "bad" || reg.Error == nil || reg.Error.Code != CodeConflict {
		t.Fatalf("conflicting register = %+v", reg)
	}
	update := readFrame(t, a)
	if update.Type != TypeEvent || update.SessionID != "session-2" || update.Instance == nil || update.Instance.State != "busy" {
		t.Fatalf("register update = %+v", update)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"type":"next"}`)})
	if ev := readFrame(t, a); ev.SessionID != "session-2" {
		t.Fatalf("event after register = %+v", ev)
	}

	if resp := request(t, a, Frame{Type: TypeDetach, ID: "det", InstanceID: inst.ID}); resp.Error != nil {
		t.Fatalf("detach = %+v", resp)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"type":"after-detach"}`)})
	if resp := request(t, a, Frame{Type: TypeListInstances, ID: "a"}); resp.Type != TypeResponse || resp.ID != "a" {
		t.Fatalf("detached client got %+v", resp)
	}
}

func TestWatchInstancesOnlyDeliversSummaries(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	actor, _ := h.client()
	watcher, _ := h.client()
	first, _ := h.start(actor, "first")
	initial := request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	if initial.Error != nil || len(initial.Instances) != 1 || initial.Instances[0].ID != first.ID {
		t.Fatalf("initial watch snapshot = %+v", initial)
	}
	second, w := h.start(actor, "second")
	if update := readFrame(t, watcher); update.Type != TypeInstanceUpdate || update.InstanceID != second.ID || update.SessionID != second.SessionID {
		t.Fatalf("new instance summary = %+v", update)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"type":"private_chat_update"}`)})
	attention := second
	attention.State = StateWorking
	attention.PendingInputs = 2
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &attention})
	if update := readFrame(t, watcher); update.Type != TypeInstanceUpdate || update.Instance == nil || update.Instance.State != attention.State || update.Instance.PendingInputs != 2 || update.Instance.LastActivity.IsZero() || update.Generation != initial.Generation || len(update.Event) != 0 {
		t.Fatalf("attention summary = %+v", update)
	}
	if err := w.link.Close(); err != nil {
		t.Fatal(err)
	}
	if update := readFrame(t, watcher); update.Type != TypeInstanceUpdate || update.InstanceID != second.ID || update.SessionID != second.SessionID || update.Error == nil || update.Error.Code != CodeWorkerLinkLost {
		t.Fatalf("lost instance summary = %+v", update)
	}
	if reply := request(t, watcher, Frame{Type: TypeUnwatchInstances, ID: "unwatch"}); reply.Type != TypeResponse || reply.Error != nil {
		t.Fatalf("unwatch = %+v", reply)
	}
	third, _ := h.start(actor, "third")
	if reply := request(t, watcher, Frame{Type: TypeListInstances, ID: "list"}); reply.ID != "list" || !slices.ContainsFunc(reply.Instances, func(i Instance) bool { return i.ID == third.ID }) {
		t.Fatalf("after unwatch = %+v", reply)
	}
}

func TestInstanceWatchSendsSessionNames(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	plain, _ := h.client()
	watcher, _, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: []string{OperationInstanceNames}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := watcher.Close(); err != nil {
			t.Error(err)
		}
	})
	inst, w := h.start(plain, "start")
	request(t, plain, Frame{Type: TypeWatchInstances, ID: "plain"})
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	inst.SessionName = "Auth worktree"
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &inst})
	for _, tc := range []struct {
		link *Link
		want string
	}{{watcher, "Auth worktree"}, {plain, ""}} {
		f := readFrame(t, tc.link)
		if f.Type != TypeInstanceUpdate || f.Instance == nil || f.Instance.SessionName != tc.want {
			t.Fatalf("watch update = %+v, want name %q", f, tc.want)
		}
		f = request(t, tc.link, Frame{Type: TypeListInstances, ID: "list"})
		if len(f.Instances) != 1 || f.Instances[0].SessionName != tc.want {
			t.Fatalf("list = %+v, want name %q", f, tc.want)
		}
		f = request(t, tc.link, Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID})
		if f.Instance == nil || f.Instance.SessionName != tc.want {
			t.Fatalf("attach = %+v, want name %q", f.Instance, tc.want)
		}
	}
	inst.SessionID, inst.SessionName = "next-session", ""
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &inst})
	if f := readFrame(t, watcher); f.Instance == nil || f.Instance.SessionID != "next-session" || f.Instance.SessionName != "" {
		t.Fatalf("session switch retained old name: %+v", f.Instance)
	}
}

func TestInstanceNamesRequireOperation(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	plain, _ := h.client()
	named, _, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: []string{OperationInstanceRename}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := named.Close(); err != nil {
			t.Error(err)
		}
	})
	inst, w := h.start(plain, "start")
	request(t, plain, Frame{Type: TypeWatchInstances, ID: "plain"})
	request(t, named, Frame{Type: TypeWatchInstances, ID: "watch"})
	inst.Name = "API work"
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &inst})
	for _, tc := range []struct {
		link *Link
		want string
	}{{named, "API work"}, {plain, ""}} {
		if f := readFrame(t, tc.link); f.Type != TypeInstanceUpdate || f.Instance == nil || f.Instance.Name != tc.want {
			t.Fatalf("watch update = %+v, want name %q", f, tc.want)
		}
		f := request(t, tc.link, Frame{Type: TypeListInstances, ID: "list"})
		if len(f.Instances) != 1 || f.Instances[0].Name != tc.want {
			t.Fatalf("list = %+v, want name %q", f.Instances, tc.want)
		}
	}
}

func TestStartInstanceRejectsInvalidName(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	f := request(t, c, Frame{Type: TypeStartInstance, ID: "start", RequestID: newLaunchID(), CWD: t.TempDir(), Name: "bad\x00name"})
	if f.Error == nil || f.Error.Code != CodeInvalidFrame {
		t.Fatalf("start reply = %+v", f)
	}
}

func TestInstanceWatchCachesFirstPrompt(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	plain, _ := h.client()
	watcher, _, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: []string{OperationInstancePrompts}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := watcher.Close(); err != nil {
			t.Error(err)
		}
	})
	inst, w := h.start(plain, "start")
	request(t, plain, Frame{Type: TypeWatchInstances, ID: "plain"})
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	inst.FirstPrompt = "Fix the picker"
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &inst})
	for _, tc := range []struct {
		link *Link
		want string
	}{{watcher, "Fix the picker"}, {plain, ""}} {
		f := readFrame(t, tc.link)
		if f.Type != TypeInstanceUpdate || f.Instance == nil || f.Instance.FirstPrompt != tc.want {
			t.Fatalf("watch update = %+v, want prompt %q", f, tc.want)
		}
		f = request(t, tc.link, Frame{Type: TypeListInstances, ID: "list"})
		if len(f.Instances) != 1 || f.Instances[0].FirstPrompt != tc.want {
			t.Fatalf("cached list = %+v, want prompt %q", f, tc.want)
		}
	}
	inst.FirstPrompt = ""
	inst.State = StateWorking
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &inst})
	if f := readFrame(t, watcher); f.Instance == nil || f.Instance.FirstPrompt != "Fix the picker" || f.Instance.State != StateWorking {
		t.Fatalf("status update lost cached preview: %+v", f.Instance)
	}
	inst.SessionID = "next-session"
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &inst})
	if f := readFrame(t, watcher); f.Instance == nil || f.Instance.SessionID != "next-session" || f.Instance.FirstPrompt != "" {
		t.Fatalf("session switch retained old preview: %+v", f.Instance)
	}
	if err := w.link.Close(); err != nil {
		t.Fatal(err)
	}
	if f := readFrame(t, watcher); f.Instance != nil || f.InstanceID != inst.ID {
		t.Fatalf("removed worker = %+v", f)
	}
	if f := request(t, watcher, Frame{Type: TypeListInstances, ID: "removed"}); len(f.Instances) != 0 {
		t.Fatalf("removed worker still cached: %+v", f.Instances)
	}
}

func TestOutdatedIndicatorTracksLaunchBuild(t *testing.T) {
	var build atomic.Value
	build.Store("build-a")
	h := startCoordinator(t, nil, launchTimeout, WithWorkerBuild(func() string { return build.Load().(string) }))
	plain, _ := h.client()
	watcher, _, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: []string{OperationInstanceBuild}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := watcher.Close(); err != nil {
			t.Error(err)
		}
	})
	inst, w := h.start(plain, "start")
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	for _, buildID := range []string{"", "build-a"} {
		inst.BuildID = buildID
		mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &inst})
		if f := readFrame(t, watcher); f.Instance == nil || f.Instance.Outdated || f.Instance.BuildID != "" {
			t.Fatalf("unexpected update for %q: %+v", buildID, f.Instance)
		}
	}
	build.Store("build-b")
	mustSend(t, watcher, Frame{Type: TypeListInstances, ID: "list"}) // refresh without a timer
	update, list := readFrame(t, watcher), readFrame(t, watcher)
	if update.Type != TypeInstanceUpdate || update.Instance == nil || !update.Instance.Outdated || update.Instance.BuildID != "" {
		t.Fatalf("outdated update = %+v, instance = %+v", update, update.Instance)
	}
	if len(list.Instances) != 1 || !list.Instances[0].Outdated || list.Instances[0].BuildID != "" {
		t.Fatalf("outdated list = %+v", list.Instances)
	}
	if list := request(t, plain, Frame{Type: TypeListInstances, ID: "plain"}); len(list.Instances) != 1 || list.Instances[0].Outdated || list.Instances[0].BuildID != "" {
		t.Fatalf("plain list = %+v", list.Instances)
	}
}

func TestRestartAnnouncesReplacementToAttachedClients(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	restarter, _ := h.client()
	inst, w := h.start(restarter, "start")
	inst.SessionID = uuid.NewString()
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "bind", Instance: &inst})
	if f := w.next(t); f.ID != "bind" || f.Error != nil {
		t.Fatalf("bind session: %+v", f)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	viewer, _, err := Dial(ctx, h.path, Frame{Role: RoleClient, Operations: []string{OperationInstanceReplacement}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = viewer.Close() })
	plain, _ := h.client()
	for _, c := range []*Link{viewer, plain} {
		if f := request(t, c, Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID}); f.Error != nil {
			t.Fatalf("attach: %v", f.Error)
		}
	}

	mustSend(t, restarter, Frame{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true})
	shutdown := w.next(t)
	if want := `{"args":{"expected_session_id":"` + inst.SessionID + `","restart":true},"type":"shutdown"}`; string(shutdown.Command) != want {
		t.Fatalf("restart shutdown = %s, want %s", shutdown.Command, want)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: shutdown.ID, Result: json.RawMessage(`{"ok":true}`)})
	if f := readFrame(t, restarter); f.ID != "stop" || f.Error != nil {
		t.Fatalf("stop reply: %+v", f)
	}
	if err := w.link.Close(); err != nil {
		t.Fatal(err)
	}
	if f := readFrame(t, viewer); f.Type != TypeInstanceReplacement || f.InstanceID != inst.ID || f.Instance != nil {
		t.Fatalf("restart notice = %+v", f)
	}
	if f := readFrame(t, viewer); f.Type != TypeEvent || f.Error == nil || f.Error.Code != CodeWorkerLinkLost {
		t.Fatalf("link loss = %+v", f)
	}
	if f := readFrame(t, plain); f.Type != TypeEvent || f.Error == nil {
		t.Fatalf("plain client link loss = %+v", f)
	}

	mustSend(t, restarter, Frame{Type: TypeStartInstance, ID: "restart", RequestID: newLaunchID(), CWD: h.cwd, SessionID: inst.SessionID})
	next := h.nextWorker()
	if f := readFrame(t, restarter); f.Error != nil || f.Instance == nil {
		t.Fatalf("restart start: %+v", f)
	}
	f := readFrame(t, viewer)
	if f.Type != TypeInstanceReplacement || f.InstanceID != inst.ID || f.Instance == nil || f.Instance.ID != next.req.InstanceID {
		t.Fatalf("replacement = %+v", f)
	}
	if f := request(t, plain, Frame{Type: TypeListInstances, ID: "list"}); f.ID != "list" {
		t.Fatalf("plain client received %+v", f)
	}
}

func TestStopInstanceInSession(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	inst.SessionID = uuid.NewString()
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "bind", Instance: &inst})
	if f := w.next(t); f.ID != "bind" || f.Error != nil {
		t.Fatalf("bind session: %+v", f)
	}

	stale := request(t, c, Frame{Type: TypeStopInstance, ID: "stale", InstanceID: inst.ID, SessionID: uuid.NewString()})
	wantMessage(t, stale, "stale", CodeConflict, "instance switched sessions; select it again")
	wantNoCommand(t, w, inst)

	mustSend(t, c, Frame{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID, SessionID: inst.SessionID})
	shutdown := w.next(t)
	if want := `{"args":{"expected_session_id":"` + inst.SessionID + `"},"type":"shutdown"}`; string(shutdown.Command) != want {
		t.Fatalf("guarded shutdown = %s, want %s", shutdown.Command, want)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: shutdown.ID, Result: json.RawMessage(`{"ok":true}`)})
	if f := readFrame(t, c); f.ID != "stop" || f.Error != nil {
		t.Fatalf("stop reply: %+v", f)
	}
}

func TestStopInstanceRoutesShutdownAndReportsOutcomeUnknown(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	if resp := request(t, c, Frame{Type: TypeAttach, ID: "att", InstanceID: inst.ID}); resp.Error != nil {
		t.Fatalf("attach = %+v", resp)
	}

	mustSend(t, c, Frame{Type: TypeCommand, ID: "busy", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"prompt"}`)})
	w.next(t)
	mustSend(t, c, Frame{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID})
	stop := w.next(t)
	if stop.Type != TypeCommand || string(stop.Command) != `{"type":"shutdown"}` || stop.ID == "stop" {
		t.Fatalf("stop forwarded as %+v", stop)
	}

	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"stopped":true}`)})
	if err := w.link.Close(); err != nil {
		t.Fatalf("close worker: %v", err)
	}
	if resp := readFrame(t, c); resp.ID != "stop" || resp.Error != nil {
		t.Fatalf("stop response = %+v", resp)
	}
	wantError(t, readFrame(t, c), "busy", CodeOutcomeUnknown)
	gone := readFrame(t, c)
	if gone.Type != TypeEvent || gone.InstanceID != inst.ID || gone.Error == nil || gone.Error.Code != CodeWorkerLinkLost || !strings.Contains(gone.Error.Message, "may still be running") {
		t.Fatalf("unavailable event = %+v", gone)
	}
	if list := request(t, c, Frame{Type: TypeListInstances, ID: "l"}); len(list.Instances) != 0 {
		t.Fatalf("stopped instance still listed: %+v", list.Instances)
	}
}

func TestRoutedCommandOutcomeUnknownAfterWorkerLinkLoss(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	requestID := uuid.NewString()
	cmd := json.RawMessage(`{"type":"prompt"}`)
	mustSend(t, c, Frame{Type: TypeCommand, ID: "prompt", RequestID: requestID, InstanceID: inst.ID, Command: cmd})
	if routed := w.next(t); routed.Type != TypeCommand || routed.RequestID != requestID {
		t.Fatalf("routed command = %+v", routed)
	}
	if err := w.link.Close(); err != nil {
		t.Fatal(err)
	}
	resp := readFrame(t, c)
	wantError(t, resp, "prompt", CodeOutcomeUnknown)
	if resp.RequestID != requestID || resp.InstanceID != inst.ID {
		t.Fatalf("outcome unknown reply = %+v", resp)
	}
	for f := range w.frames {
		t.Fatalf("worker received a frame after the routed command: %+v", f)
	}
	wantError(t, request(t, c, Frame{Type: TypeCommand, ID: "after", RequestID: requestID, InstanceID: inst.ID, Command: cmd}), "after", CodeNotFound)
}

func TestCommandCorrelationCarriesIdentityWithoutAuthority(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	a, aWelcome := h.client()
	b, bWelcome := h.client()
	inst, w := h.start(a, "start")
	requestID := uuid.NewString()
	cmd := json.RawMessage(`{"type":"get_state"}`)

	mustSend(t, a, Frame{Type: TypeCommand, ID: "a", RequestID: requestID, InstanceID: inst.ID, Command: cmd})
	fromA := w.next(t)
	mustSend(t, b, Frame{Type: TypeCommand, ID: "b", RequestID: requestID, InstanceID: inst.ID, Command: cmd})
	fromB := w.next(t)
	if fromA.RequestID != requestID || fromA.ClientID != aWelcome.ClientID || fromA.InstanceID != inst.ID ||
		fromB.RequestID != requestID || fromB.ClientID != bWelcome.ClientID || fromB.InstanceID != inst.ID || fromA.ID == fromB.ID {
		t.Fatalf("routed frames = %+v, %+v", fromA, fromB)
	}

	mustSend(t, w.link, Frame{Type: TypeResponse, ID: requestID, Result: json.RawMessage(`{"spoof":true}`)})
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: fromB.ID, RequestID: uuid.NewString(), Result: json.RawMessage(`{"who":"b"}`)})
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: fromA.ID, Result: json.RawMessage(`{"who":"a"}`)})
	for name, tc := range map[string]struct {
		link *Link
		id   string
		want string
	}{"a": {a, "a", `{"who":"a"}`}, "b": {b, "b", `{"who":"b"}`}} {
		resp := readFrame(t, tc.link)
		if resp.Type != TypeResponse || resp.ID != tc.id || resp.RequestID != requestID || string(resp.Result) != tc.want {
			t.Fatalf("client %s response = %+v result %s", name, resp, resp.Result)
		}
	}

	for _, bad := range []string{"not-a-uuid", strings.ToUpper(uuid.NewString()), "6ba7b810-9dad-11d1-80b4-00c04fd430c8"} {
		resp := request(t, a, Frame{Type: TypeCommand, ID: "bad", RequestID: bad, InstanceID: inst.ID, Command: cmd})
		wantError(t, resp, "bad", CodeInvalidFrame)
		if resp.RequestID != "" {
			t.Fatalf("invalid request ID echoed: %+v", resp)
		}
	}
	mustSend(t, a, Frame{Type: TypeCommand, ID: "uncorrelated", InstanceID: inst.ID, Command: cmd})
	if f := w.next(t); f.ClientID != aWelcome.ClientID || f.RequestID != "" {
		t.Fatalf("uncorrelated command routed as %+v", f)
	}
}

func TestLaunchRequestIDIsRetainedByCoordinator(t *testing.T) {
	spoofed := make(chan error, 2)
	launch := func(h *harness) LaunchFunc {
		spawn := h.spawnWorker()
		return func(ctx context.Context, req LaunchRequest) error {
			_, _, err := Dial(ctx, WorkerSocketPath(h.path), Frame{Role: RoleWorker, Token: req.Token, Instance: &Instance{
				ID: req.InstanceID, NodeID: "node", CWD: req.CWD, SessionID: "spoof", LaunchRequestID: uuid.NewString(),
			}})
			spoofed <- err
			return spawn(ctx, req)
		}
	}
	h := startCoordinator(t, launch, launchTimeout)
	c, _ := h.client()
	requestID := newLaunchID()
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "start", RequestID: requestID, CWD: h.cwd})
	w := h.nextWorker()
	resp := readFrame(t, c)
	if resp.Error != nil || resp.ID != "start" || resp.RequestID != requestID || resp.Instance == nil ||
		resp.Instance.ID != w.req.InstanceID || resp.Instance.LaunchRequestID != requestID || resp.Instance.ID == requestID {
		t.Fatalf("start response = %+v (instance %+v)", resp, resp.Instance)
	}
	if w.req.LaunchRequestID != requestID || w.welcome.Instance == nil || w.welcome.Instance.LaunchRequestID != requestID {
		t.Fatalf("launch request = %+v, worker welcome = %+v", w.req, w.welcome)
	}
	var protoErr *Error
	if err := <-spoofed; !errors.As(err, &protoErr) || protoErr.Code != CodeConflict {
		t.Fatalf("mismatched launch request ID registration = %v, want conflict", err)
	}

	summary := *resp.Instance
	summary.LaunchRequestID = uuid.NewString()
	summary.State = StateWorking
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "reg", Instance: &summary})
	if ack := w.next(t); ack.Instance == nil || ack.Instance.LaunchRequestID != requestID || ack.Instance.State != StateWorking {
		t.Fatalf("register ack = %+v", ack)
	}
	list := request(t, c, Frame{Type: TypeListInstances, ID: "list"})
	if len(list.Instances) != 1 || list.Instances[0].LaunchRequestID != requestID {
		t.Fatalf("listed instances = %+v", list.Instances)
	}

	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "missing", CWD: h.cwd}), "missing", CodeInvalidFrame)
	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "v4", RequestID: uuid.NewString(), CWD: h.cwd}), "v4", CodeInvalidFrame)
	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "bad", RequestID: "bad", CWD: h.cwd}), "bad", CodeInvalidFrame)
}

func TestLostLaunchReplyLeavesRetainedRequestIDObservable(t *testing.T) {
	var launches atomic.Int32
	launch := func(h *harness) LaunchFunc {
		spawn := h.spawnWorker()
		return func(ctx context.Context, req LaunchRequest) error {
			launches.Add(1)
			return spawn(ctx, req)
		}
	}
	h := startCoordinator(t, launch, launchTimeout)
	c, _ := h.client()
	requestID := newLaunchID()
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "start", RequestID: requestID, CWD: h.cwd})
	w := h.nextWorker()
	// The accepted launch's reply is never read: the connection drops.
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	other, _ := h.client()
	list := request(t, other, Frame{Type: TypeListInstances, ID: "list"})
	if len(list.Instances) != 1 || list.Instances[0].ID != w.req.InstanceID || list.Instances[0].LaunchRequestID != requestID {
		t.Fatalf("instances after lost reply = %+v, launch %+v", list.Instances, w.req)
	}
	if n := launches.Load(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
}

func TestIndependentInstancesInSameDirectory(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	first, _ := h.start(c, "one")
	second, _ := h.start(c, "two")
	if first.ID == second.ID || first.SessionID == second.SessionID {
		t.Fatalf("instances not independent: %+v %+v", first, second)
	}
	list := request(t, c, Frame{Type: TypeListInstances, ID: "l"})
	if len(list.Instances) != 2 {
		t.Fatalf("instances = %+v", list.Instances)
	}
}

func TestDirectShutdownRequiresInstanceStop(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, _ := h.start(c, "start")
	response := request(t, c, Frame{Type: TypeCommand, ID: "stop", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"shutdown"}`)})
	wantError(t, response, "stop", CodeInvalidFrame)
}

func TestDuplicateRequestCannotChangeSubscription(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	mustSend(t, c, Frame{Type: TypeCommand, ID: "pending", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	w.next(t)
	response := request(t, c, Frame{Type: TypeAttach, ID: "pending", InstanceID: inst.ID})
	wantError(t, response, "pending", CodeDuplicateID)
}

func TestClientIdentitySurvivesConnectionReplacement(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	bootstrap, _ := h.client()
	if err := bootstrap.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c, welcome, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, ClientID: "stable-client"})
		if err != nil {
			t.Fatal(err)
		}
		if welcome.ClientID != "stable-client" {
			t.Errorf("identity replaced: %s", welcome.ClientID)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWelcomeAdvertisesOperationsAndLimits(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	_, welcome := h.client()
	if welcome.Limits == nil || welcome.Limits.FrameBytes != MaxFrameBytes || welcome.Limits.OutboundBytes != maxQueuedBytes || !slices.Contains(welcome.Operations, TypeWatchInstances) || !slices.Contains(welcome.Operations, TypeUnwatchInstances) {
		t.Fatalf("missing negotiated capabilities: %+v", welcome)
	}
}

func TestRegistrationCannotReplaceExistingWorker(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	link := NewLink(a)
	defer link.Close()
	original := &worker{instance: Instance{ID: "instance", SessionID: "owned", NodeID: "node", CWD: "/project"}}
	co := &coordinator{workers: map[string]*worker{"instance": original}, launches: map[string]*pendingLaunch{"instance": {token: "secret", cwd: "/project", ready: make(chan Instance, 1)}}}
	_, rejected := co.register(link, Frame{Token: "secret", Instance: &Instance{ID: "instance", SessionID: "different", NodeID: "node", CWD: "/project"}})
	if rejected == nil || co.workers["instance"] != original {
		t.Fatal("conflicting claimant replaced a live worker")
	}
}

func TestLaunchCanceledAfterStartupTimeout(t *testing.T) {
	launch := func(*harness) LaunchFunc {
		return func(ctx context.Context, req LaunchRequest) error {
			if req.Ready == nil {
				return errors.New("missing readiness signal")
			}
			<-ctx.Done()
			return ctx.Err()
		}
	}
	h := startCoordinator(t, launch, 10*time.Millisecond)
	c, _ := h.client()
	response := request(t, c, Frame{Type: TypeStartInstance, ID: "failed", RequestID: newLaunchID(), CWD: h.cwd})
	wantError(t, response, "failed", CodeLaunchFailed)
}

// A worker loads the saved session it resumes before it registers, which a
// large one makes slow: that launch gets the longer deadline, while a plain
// launch under the same launcher still times out.
func TestSavedSessionLaunchOutlivesStartupTimeout(t *testing.T) {
	timeout := resumeLaunchTimeout
	resumeLaunchTimeout = time.Second
	t.Cleanup(func() { resumeLaunchTimeout = timeout })
	launch := func(h *harness) LaunchFunc {
		spawn := h.spawnWorker()
		return func(ctx context.Context, req LaunchRequest) error {
			if req.SessionID == "" {
				<-ctx.Done()
				return ctx.Err()
			}
			// Past the startup timeout, well within the resume one.
			delay := time.NewTimer(100 * time.Millisecond)
			defer delay.Stop()
			select {
			case <-delay.C:
			case <-ctx.Done():
				return ctx.Err()
			}
			return spawn(ctx, req)
		}
	}
	h := startCoordinator(t, launch, 20*time.Millisecond)
	c, _ := h.client()
	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "fresh", RequestID: newLaunchID(), CWD: h.cwd}), "fresh", CodeLaunchFailed)
	id := uuid.NewString()
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "saved", RequestID: newLaunchID(), CWD: h.cwd, SessionID: id})
	w := h.nextWorker()
	resp := readFrame(t, c)
	if resp.ID != "saved" || resp.Error != nil || resp.Instance == nil || resp.Instance.SessionID != id || resp.Instance.ID != w.req.InstanceID {
		t.Fatalf("saved session launch = %+v (error %v)", resp.Instance, resp.Error)
	}
}

func TestStartupTimeoutRevokesTokenBeforeCancelingLaunch(t *testing.T) {
	late := make(chan error, 1)
	launch := func(h *harness) LaunchFunc {
		return func(ctx context.Context, req LaunchRequest) error {
			<-ctx.Done()
			hello := Frame{Role: RoleWorker, Token: req.Token, Instance: &Instance{
				ID: req.InstanceID, NodeID: "node", CWD: req.CWD, SessionID: "late", LaunchRequestID: req.LaunchRequestID,
			}}
			link, _, err := Dial(context.Background(), WorkerSocketPath(h.path), hello)
			if err == nil {
				err = errors.Join(errors.New("registered after launch cancellation"), link.Close())
			}
			late <- err
			return ctx.Err()
		}
	}
	h := startCoordinator(t, launch, 50*time.Millisecond)
	c, _ := h.client()
	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "slow", RequestID: newLaunchID(), CWD: h.cwd}), "slow", CodeLaunchFailed)
	select {
	case err := <-late:
		var protoErr *Error
		if !errors.As(err, &protoErr) || protoErr.Code != CodeUnauthorized {
			t.Fatalf("registration after cancellation = %v, want unauthorized", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("launch was not canceled")
	}
	if list := request(t, c, Frame{Type: TypeListInstances, ID: "l"}); len(list.Instances) != 0 {
		t.Fatalf("canceled launch registered: %+v", list.Instances)
	}
}

func TestLaunchContextOutlivesRegistrationDecision(t *testing.T) {
	early := make(chan bool, 1)
	launch := func(h *harness) LaunchFunc {
		spawn := h.spawnWorker()
		return func(ctx context.Context, req LaunchRequest) error {
			if err := spawn(ctx, req); err != nil {
				return err
			}
			<-ctx.Done()
			select {
			case <-req.Ready:
				early <- false
			default:
				early <- true
			}
			return ctx.Err()
		}
	}
	h := startCoordinator(t, launch, launchTimeout)
	c, _ := h.client()
	h.start(c, "s")
	select {
	case canceledBeforeReady := <-early:
		if canceledBeforeReady {
			t.Fatal("launch canceled before registration was observable")
		}
	case <-time.After(testTimeout):
		t.Fatal("launch context not released after registration")
	}
}

func TestProjectValidationDoesNotBlockCoordinator(t *testing.T) {
	entered := make(chan struct{}, maxLaunches+1)
	release := make(chan struct{})
	original := resolveProjectDir
	resolveProjectDir = func(string) (string, error) {
		entered <- struct{}{}
		<-release
		return "", errors.New("unavailable")
	}
	// Registered first so it runs after the coordinator stops: shutdown must
	// not wait for blocked filesystem checks.
	t.Cleanup(func() {
		close(release)
		resolveProjectDir = original
	})
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	other, _ := h.client()
	for i := range maxLaunches {
		mustSend(t, c, Frame{Type: TypeStartInstance, ID: fmt.Sprint(i), RequestID: newLaunchID(), CWD: h.cwd})
		select {
		case <-entered:
		case <-time.After(testTimeout):
			t.Fatalf("validation %d did not start", i)
		}
	}
	if list := request(t, other, Frame{Type: TypeListInstances, ID: "l"}); list.ID != "l" || list.Error != nil {
		t.Fatalf("list during validation = %+v", list)
	}
	wantError(t, request(t, other, Frame{Type: TypeStartInstance, ID: "over", RequestID: newLaunchID(), CWD: h.cwd}), "over", CodeLimitExceeded)
}

func TestProjectValidationFailureReleasesSlot(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	missing := filepath.Join(h.cwd, "missing")
	for i := range maxLaunches + 1 {
		wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: fmt.Sprint(i), RequestID: newLaunchID(), CWD: missing}), fmt.Sprint(i), CodeInvalidFrame)
	}
	h.start(c, "ok")
}

// fill pads f through set so it encodes, with its newline, to slack bytes
// under MaxFrameBytes.
func fill(t *testing.T, f Frame, slack int, set func(*Frame, string)) Frame {
	t.Helper()
	set(&f, "")
	base, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	set(&f, strings.Repeat("x", MaxFrameBytes-1-slack-len(base)))
	return f
}

func waitFlushed(t *testing.T, l *Link) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		l.mu.Lock()
		queued := l.frames
		l.mu.Unlock()
		if queued == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("link did not flush")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOversizedResponseAfterRewriteRepliesLimitExceeded(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	longID := strings.Repeat("r", maxIDBytes)
	correlation := "9d5dae32-70d6-4cb7-819e-cf108314ec14"
	mustSend(t, c, Frame{Type: TypeCommand, ID: longID, RequestID: correlation, InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	route := w.next(t)
	mustSend(t, w.link, fill(t, Frame{Type: TypeResponse, ID: route.ID}, 16, func(f *Frame, s string) {
		f.Result = json.RawMessage(`{"d":"` + s + `"}`)
	}))
	resp := readFrame(t, c)
	wantError(t, resp, longID, CodeLimitExceeded)
	if resp.InstanceID != inst.ID || resp.RequestID != correlation || resp.Result != nil {
		t.Fatalf("limit response = %+v", resp)
	}

	mustSend(t, c, Frame{Type: TypeCommand, ID: "worker-limit", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	route = w.next(t)
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: route.ID, Error: &Error{Code: CodeLimitExceeded, Message: "result exceeds frame limit"}})
	resp = readFrame(t, c)
	wantError(t, resp, "worker-limit", CodeLimitExceeded)
	if resp.Error.Message != "result exceeds frame limit" {
		t.Fatalf("worker error not forwarded as-is: %+v", resp.Error)
	}
}

func TestOversizedCommandKeepsWorkerConnected(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	big := fill(t, Frame{Type: TypeCommand, ID: "big", InstanceID: inst.ID}, 16, func(f *Frame, s string) {
		f.Command = json.RawMessage(`{"type":"prompt","d":"` + s + `"}`)
	})
	wantError(t, request(t, c, big), "big", CodeLimitExceeded)
	mustSend(t, c, Frame{Type: TypeCommand, ID: "small", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	if f := w.next(t); f.Type != TypeCommand || string(f.Command) != `{"type":"get_state"}` {
		t.Fatalf("worker frame after oversized command = %+v", f)
	}
}

func TestOversizedEventSendsLimitNotice(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	if resp := request(t, c, Frame{Type: TypeAttach, ID: "att", InstanceID: inst.ID}); resp.Error != nil {
		t.Fatalf("attach = %+v", resp)
	}
	position := Position{InstanceID: inst.ID, Epoch: "epoch", Offset: 1}
	mustSend(t, w.link, fill(t, Frame{Type: TypeEvent, Position: &position}, 16, func(f *Frame, s string) {
		f.Event = json.RawMessage(`{"d":"` + s + `"}`)
	}))
	notice := readFrame(t, c)
	if notice.Type != TypeEvent || notice.Event != nil || notice.Error == nil || notice.Error.Code != CodeLimitExceeded ||
		notice.InstanceID != inst.ID || notice.SessionID != inst.SessionID || notice.Position == nil || *notice.Position != position {
		t.Fatalf("oversized event notice = %+v (error %v)", notice, notice.Error)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"type":"next"}`)})
	if ev := readFrame(t, c); string(ev.Event) != `{"type":"next"}` || ev.Error != nil {
		t.Fatalf("event after notice = %+v", ev)
	}
}

func TestWorkerQueueOverflowReportsLostLink(t *testing.T) {
	workerSide, stalled := net.Pipe()
	defer stalled.Close()
	clientSide, reader := net.Pipe()
	defer reader.Close()
	clientLink, clientReader := NewLink(clientSide), NewLink(reader)
	defer clientLink.fail(io.EOF)
	defer clientReader.fail(io.EOF)
	workerLink := NewLink(workerSide)
	defer workerLink.fail(io.EOF)
	w := &worker{instance: Instance{ID: "worker", SessionID: "session"}, link: workerLink, routes: make(map[string]route)}
	c := &client{link: clientLink, pending: make(map[string]pendingRef), subs: map[string]struct{}{w.instance.ID: {}}}
	co := &coordinator{clients: map[string]*client{"client": c}, workers: map[string]*worker{w.instance.ID: w}}
	for i := range maxQueuedFrames - 1 {
		co.forward(c, Frame{ID: fmt.Sprintf("request-%d", i), InstanceID: w.instance.ID}, json.RawMessage(`{"type":"get_state"}`))
	}
	mustSend(t, workerLink, Frame{Type: TypeResponse})
	co.forward(c, Frame{ID: "overflow", InstanceID: w.instance.ID}, json.RawMessage(`{"type":"get_state"}`))
	wantError(t, readFrame(t, clientReader), "overflow", CodeUnavailable)
	if err := workerLink.Err(); !errors.Is(err, ErrSlowConsumer) {
		t.Fatalf("worker link error = %v, want overflow", err)
	}
	co.dropWorker(w)
	for range maxQueuedFrames - 1 {
		f := readFrame(t, clientReader)
		if f.Error == nil || f.Error.Code != CodeOutcomeUnknown || !strings.Contains(f.Error.Message, "outcome unknown") {
			t.Fatalf("pending reply = %+v (error %v)", f, f.Error)
		}
	}
	f := readFrame(t, clientReader)
	if f.Type != TypeEvent || f.InstanceID != w.instance.ID || f.SessionID != w.instance.SessionID ||
		f.Error == nil || f.Error.Code != CodeWorkerLinkLost || !strings.Contains(f.Error.Message, "outbound queue full") {
		t.Fatalf("lost link = %+v (error %v)", f, f.Error)
	}
}

func TestSlowSubscriberClosedWithoutAffectingWorker(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	if resp := request(t, c, Frame{Type: TypeAttach, ID: "att", InstanceID: inst.ID}); resp.Error != nil {
		t.Fatalf("attach = %+v", resp)
	}
	fast, _ := h.client()
	if resp := request(t, fast, Frame{Type: TypeAttach, ID: "attach-fast", InstanceID: inst.ID}); resp.Error != nil {
		t.Fatalf("attach fast reader = %+v", resp)
	}
	const events = 80
	ev := Frame{Type: TypeEvent, Event: json.RawMessage(`{"d":"` + strings.Repeat("x", 100_000) + `"}`)}
	for i := range events {
		mustSend(t, w.link, ev)
		if f := readFrame(t, fast); f.InstanceID != inst.ID || string(f.Event) != string(ev.Event) {
			t.Fatalf("fast subscriber event %d: wrong instance or payload", i)
		}
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	received := 0
	for {
		if _, err := c.Read(); err != nil {
			break
		}
		received++
	}
	if received >= events {
		t.Fatalf("slow subscriber received all %d events", received)
	}
	if err := w.link.Err(); err != nil {
		t.Fatalf("worker link closed: %v", err)
	}
	other, _ := h.client()
	if list := request(t, other, Frame{Type: TypeListInstances, ID: "l"}); len(list.Instances) != 1 {
		t.Fatalf("instances after slow subscriber = %+v", list.Instances)
	}
}

func TestEventSessionFollowsWorkerSwitch(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	if resp := request(t, c, Frame{Type: TypeAttach, ID: "att", InstanceID: inst.ID}); resp.Error != nil {
		t.Fatalf("attach = %+v", resp)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, SessionID: "session-next", Event: json.RawMessage(`{"type":"session_start"}`)})
	if ev := readFrame(t, c); ev.SessionID != "session-next" || ev.InstanceID != inst.ID {
		t.Fatalf("switched session event = %+v", ev)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"type":"message"}`)})
	if ev := readFrame(t, c); ev.SessionID != inst.SessionID {
		t.Fatalf("event without session = %+v, want registry session %q", ev, inst.SessionID)
	}
}

func TestInvalidFirstFrameClosesSilently(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	h.client()
	for name, line := range map[string]string{
		"rpc command": `{"id":"cmd-1","type":"get_state"}`,
		"no id":       `{"type":"get_state"}`,
		"not json":    `hello`,
		"coord frame": `{"id":"x","type":"command","admin":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := net.Dial("unix", h.path)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write([]byte(line + "\n")); err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("read reply: %v", err)
			}
			if len(data) != 0 {
				t.Fatalf("invalid first frame got reply %s", data)
			}
		})
	}
}

func TestRecoveredLaunchDoesNotSpawnAgain(t *testing.T) {
	path := filepath.Join(socketDir(t), "c.sock")
	cwd := t.TempDir()
	alias := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(cwd, alias); err != nil {
		t.Fatal(err)
	}
	receiptDir := filepath.Join(t.TempDir(), "receipts")
	var launches atomic.Int32
	held := make(chan *os.File, 1)
	identity := make(chan Frame, 1)
	dial := func(hello Frame) (*Link, Frame, error) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if hello.Role == RoleWorker {
			return Dial(ctx, WorkerSocketPath(path), hello)
		}
		return Dial(ctx, path, hello)
	}
	launch := func(ctx context.Context, r LaunchRequest) error {
		launches.Add(1)
		if r.Lifetime == nil {
			return errors.New("missing lifetime lock")
		}
		fd, err := unix.Dup(int(r.Lifetime.Fd()))
		if err != nil {
			return err
		}
		held <- os.NewFile(uintptr(fd), "fake worker lifetime")
		inst := Instance{ID: r.InstanceID, LaunchRequestID: r.LaunchRequestID, CWD: r.CWD, NodeID: "node", SessionID: "session", PID: 42}
		hello := Frame{Role: RoleWorker, Instance: &inst, Token: r.Token, Position: &Position{InstanceID: inst.ID, Epoch: "epoch"}}
		link, _, err := dial(hello)
		if err != nil {
			return err
		}
		identity <- hello
		<-ctx.Done()
		// The worker side stays connected independently of launch readiness.
		go func() {
			if _, err := link.Read(); err != nil && !errors.Is(err, io.EOF) {
				t.Error(err)
			}
		}()
		return nil
	}
	start := func() (func(), *Link, Frame) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := RunRecoverable(ctx, path, receiptDir, launch); err != nil {
				t.Error(err)
			}
		}()
		stop := func() { cancel(); <-done }
		t.Cleanup(stop)
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
			link, welcome, err := dial(Frame{Role: RoleClient})
			if err == nil {
				return stop, link, welcome
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("coordinator did not start")
		return nil, nil, Frame{}
	}
	stop, first, welcome := start()
	if skew := time.Since(time.UnixMilli(welcome.CoordinatorTimeUnixMS)); skew < 0 || skew > testTimeout {
		t.Fatalf("welcome coordinator time is %v from now", skew)
	}
	wantError(t, request(t, first, Frame{Type: TypeStartInstance, ID: "v4", RequestID: uuid.NewString(), CWD: alias}), "v4", CodeInvalidFrame)
	future := launchIDAt(time.Now().Add(launchClockSkew + time.Hour))
	wantError(t, request(t, first, Frame{Type: TypeStartInstance, ID: "future", RequestID: future, CWD: alias}), "future", CodeClockSkew)
	reqID := launchIDAt(time.Now().Add(time.Second))
	mustSend(t, first, Frame{Type: TypeStartInstance, ID: "start", RequestID: reqID, CWD: alias})
	var hello Frame
	select {
	case hello = <-identity:
	case <-time.After(testTimeout):
		t.Fatal("worker did not register")
	}
	lock := <-held
	t.Cleanup(func() {
		if lock != nil {
			if err := lock.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	// The client does not consume the start reply before this generation ends.
	stop()
	_, next, recovered := start()
	baseline := request(t, next, Frame{Type: TypeWatchInstances, ID: "watch"})
	if baseline.Generation == welcome.Generation || baseline.Generation != recovered.Generation || len(baseline.Instances) != 0 {
		t.Fatalf("wrong baseline for a new generation: %+v", baseline)
	}
	startAgain := Frame{Type: TypeStartInstance, ID: "retry", RequestID: reqID, CWD: alias}
	wantError(t, request(t, next, startAgain), "retry", CodeOutcomeUnknown)
	forged := hello
	forged.Token = "wrong secret"
	_, _, err := dial(forged)
	var rejection *Error
	if !errors.As(err, &rejection) || rejection.Code != CodeUnauthorized {
		t.Fatalf("forged recovery: %v", err)
	}
	hello.Instance.PendingInputs = 2
	workerLink, _, err := dial(hello)
	if err != nil {
		t.Fatal(err)
	}
	if update := readFrame(t, next); update.Generation != recovered.Generation || update.Instance == nil || update.Instance.PendingInputs != 2 || update.Instance.LinkState != LinkConnected {
		t.Fatalf("missing recovered status: %+v", update)
	}
	if reply := request(t, next, startAgain); reply.Instance == nil || reply.Instance.ID != hello.Instance.ID || reply.Instance.LaunchRequestID != reqID || launches.Load() != 1 {
		t.Fatalf("retry did not reconcile: %+v, %d launches", reply, launches.Load())
	}
	wrongEpoch := hello
	wrongEpoch.Position = &Position{InstanceID: hello.Instance.ID, Epoch: "conflict"}
	_, _, err = dial(wrongEpoch)
	if !errors.As(err, &rejection) || rejection.Code != CodeUnauthorized {
		t.Fatalf("conflicting epoch: %v", err)
	}
	if err := workerLink.Close(); err != nil {
		t.Fatal(err)
	}
	if update := readFrame(t, next); update.Instance == nil || update.Instance.LinkState != LinkDisconnected {
		t.Fatalf("socket close did not leave disconnected status: %+v", update)
	}
	workerLink, _, err = dial(hello)
	if err != nil {
		t.Fatalf("same-generation redial: %v", err)
	}
	if update := readFrame(t, next); update.Instance == nil || update.Instance.LinkState != LinkConnected || update.Instance.ID != hello.Instance.ID {
		t.Fatalf("redial changed identity: %+v", update)
	}
	if err := workerLink.Close(); err != nil {
		t.Fatal(err)
	}
	if update := readFrame(t, next); update.Instance == nil || update.Instance.LinkState != LinkDisconnected {
		t.Fatalf("socket close did not leave disconnected status: %+v", update)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	lock = nil
	wantError(t, request(t, next, startAgain), "retry", CodeOutcomeUnknown)
}

func TestLauncherExistErrorIsNotAReceiptCollision(t *testing.T) {
	h := startCoordinator(t, func(*harness) LaunchFunc {
		return func(context.Context, LaunchRequest) error { return fmt.Errorf("create worker log: %w", os.ErrExist) }
	}, launchTimeout)
	c, _ := h.client()
	got := request(t, c, Frame{Type: TypeStartInstance, ID: "start", CWD: h.cwd, RequestID: newLaunchID()})
	wantError(t, got, "start", CodeLaunchFailed)
}

func TestEmbeddedRunRemovesAnEpochWorkerOnDisconnect(t *testing.T) {
	h := startCoordinator(t, func(h *harness) LaunchFunc {
		return func(ctx context.Context, r LaunchRequest) error {
			inst := Instance{ID: r.InstanceID, LaunchRequestID: r.LaunchRequestID, CWD: r.CWD, NodeID: "node", SessionID: "session", PID: 42}
			dialCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), testTimeout)
			defer cancel()
			link, welcome, err := Dial(dialCtx, WorkerSocketPath(h.path), Frame{
				Role: RoleWorker, Instance: &inst, Token: r.Token,
				Position: &Position{InstanceID: inst.ID, Epoch: "epoch"},
			})
			if err == nil {
				h.workers <- &fakeWorker{req: r, link: link, welcome: welcome}
			}
			return err
		}
	}, launchTimeout)
	c, _ := h.client()
	request(t, c, Frame{Type: TypeWatchInstances, ID: "watch"})
	for range 2 {
		mustSend(t, c, Frame{Type: TypeStartInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd})
		w := h.nextWorker()
		readFrame(t, c) // instance update comes before readiness
		if f := readFrame(t, c); f.Error != nil || f.Instance == nil || f.Instance.ID != w.req.InstanceID {
			t.Fatalf("worker did not start: %+v", f)
		}
		if err := w.link.Close(); err != nil {
			t.Fatal(err)
		}
		if f := readFrame(t, c); f.Type != TypeInstanceUpdate || f.Instance != nil || f.Error == nil || f.Error.Code != CodeWorkerLinkLost {
			t.Fatalf("expected removal, got %+v", f)
		}
		if f := request(t, c, Frame{Type: TypeListInstances, ID: "list"}); len(f.Instances) != 0 {
			t.Fatalf("closed embedded workers remain in registry: %+v", f)
		}
	}
}

func TestStartSavedSessionBindsWorkerRegistration(t *testing.T) {
	wrong := make(chan error, 1)
	h := startCoordinator(t, func(h *harness) LaunchFunc {
		return func(ctx context.Context, req LaunchRequest) error {
			if req.SessionID == "" {
				return errors.New("launcher did not receive saved session ID")
			}
			instance := &Instance{ID: req.InstanceID, NodeID: "node", CWD: req.CWD, SessionID: uuid.NewString(), PID: 42}
			link, _, err := Dial(ctx, WorkerSocketPath(h.path), Frame{Role: RoleWorker, Token: req.Token, Instance: instance})
			if err == nil {
				wrong <- errors.Join(errors.New("registered with wrong session"), link.Close())
				return errors.New("wrong session accepted")
			}
			wrong <- err
			return h.spawnWorker()(ctx, req)
		}
	}, launchTimeout)
	c, _ := h.client()
	wantError(t, request(t, c, Frame{Type: TypeStartInstance, ID: "bad", RequestID: newLaunchID(), CWD: h.cwd, SessionID: "/tmp/file"}), "bad", CodeInvalidFrame)
	id := uuid.NewString()
	resp := request(t, c, Frame{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: id})
	if resp.Error != nil || resp.Instance == nil || resp.Instance.SessionID != id {
		t.Fatalf("start saved session: %+v", resp)
	}
	var conflict *Error
	if err := <-wrong; !errors.As(err, &conflict) || conflict.Code != CodeConflict {
		t.Fatalf("wrong session registration: %v", err)
	}
}

func TestSavedSessionLaunchReservesOwner(t *testing.T) {
	started := make(chan struct{}, 2)
	allow := make(chan struct{})
	h := startCoordinator(t, func(h *harness) LaunchFunc {
		return func(ctx context.Context, req LaunchRequest) error {
			started <- struct{}{}
			select {
			case <-allow:
				return h.spawnWorker()(ctx, req)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}, time.Second)
	a, _ := h.client()
	b, _ := h.client()
	id := uuid.NewString()
	launch := func() Frame {
		return Frame{Type: TypeStartInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd, SessionID: id}
	}
	mustSend(t, a, launch())
	select {
	case <-started:
	case <-time.After(testTimeout):
		t.Fatal("first launch did not reach the launcher")
	}
	wantError(t, request(t, b, launch()), "start", CodeBusy)
	close(allow)
	first := readFrame(t, a)
	if first.Instance == nil || first.Instance.SessionID != id {
		t.Fatalf("first launch lost its reservation: %+v", first)
	}
	if got := request(t, b, launch()); got.Error != nil || got.Instance == nil || got.Instance.ID != first.Instance.ID {
		t.Fatalf("second resume did not return the first worker: %+v", got)
	}
	if len(started) != 0 {
		t.Fatal("second resume launched another worker")
	}
}

func TestLocateSessionPrefersRunningWorker(t *testing.T) {
	saved, other := "aaaaaaaa-0000-7000-8000-000000000001", "bbbbbbbb-0000-7000-8000-000000000002"
	h := startCoordinator(t, nil, launchTimeout, WithSessionLocator(func(_ context.Context, ref, _ string) (string, string, error) {
		if strings.HasPrefix(saved, ref) {
			return saved, "/saved/project", nil
		}
		return "", "", fmt.Errorf("session %q %w", ref, sessionpkg.ErrSessionNotFound)
	}))
	c, welcome := h.client()
	if !slices.Contains(welcome.Operations, TypeLocateSession) {
		t.Fatalf("locate not advertised: %v", welcome.Operations)
	}
	if got := request(t, c, Frame{Type: TypeLocateSession, ID: "saved", SessionID: saved[:8], CWD: "/client/only"}); got.Error != nil || got.SessionID != saved || got.CWD != "/saved/project" {
		t.Fatalf("saved lookup: %+v", got)
	}
	resp := request(t, c, Frame{Type: TypeStartInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd, SessionID: uuid.NewString()})
	if resp.Error != nil {
		t.Fatalf("start: %+v", resp)
	}
	live := resp.Instance.SessionID
	for _, ref := range []string{live, live[:13]} {
		if got := request(t, c, Frame{Type: TypeLocateSession, ID: "live-" + ref, SessionID: ref, CWD: "/client/only"}); got.Error != nil || got.SessionID != live || got.CWD != resp.Instance.CWD {
			t.Fatalf("live lookup %q: %+v", ref, got)
		}
	}
	wantError(t, request(t, c, Frame{Type: TypeLocateSession, ID: "missing", SessionID: other}), "missing", CodeUnavailable)
	wantError(t, request(t, c, Frame{Type: TypeLocateSession, ID: "relative", SessionID: saved, CWD: "relative"}), "relative", CodeInvalidFrame)
}

func TestInstanceStatus(t *testing.T) {
	resets := time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		instance Instance
		text     string
		active   bool
	}{
		{Instance{}, "unknown", false},
		{Instance{State: StateAwaitingUser}, "awaiting user", false},
		{Instance{State: StateWorking}, "working", true},
		{Instance{State: StateWorking, StateDetail: StateDetail{Message: "CI run"}}, "working: CI run", true},
		{Instance{State: StateNeedsInput, PendingInputs: 2}, "needs input (2)", true},
		{Instance{State: StateUsageLimited, StateDetail: StateDetail{Provider: "codex", ResetsAt: resets}}, "usage limit: codex, resets " + resets.Local().Format("Mon Jan 2 15:04"), true},
		{Instance{State: StateRetrying, StateDetail: StateDetail{Attempt: 2, MaxAttempts: 5}}, "retrying (2/5)", true},
		{Instance{State: StatePaused, StateDetail: StateDetail{Target: "codex"}}, "paused: codex", true},
		{Instance{State: StateError, StateDetail: StateDetail{Message: "bad key"}}, "error: bad key", false},
	} {
		if got := test.instance.StatusText(); got != test.text {
			t.Errorf("StatusText() = %q, want %q", got, test.text)
		}
		if got := test.instance.Active(); got != test.active {
			t.Errorf("%s Active() = %v, want %v", test.instance.State, got, test.active)
		}
	}
}

func TestStartUnsafeInstance(t *testing.T) {
	launches := make(chan LaunchRequest, 4)
	h := startCoordinator(t, func(h *harness) LaunchFunc {
		return func(ctx context.Context, req LaunchRequest) error {
			launches <- req
			// The worker claims to be unsafe either way; only the launch decides.
			hello := Frame{Role: RoleWorker, Token: req.Token, Instance: &Instance{
				ID: req.InstanceID, NodeID: "node", CWD: req.CWD, SessionID: cmp.Or(req.SessionID, "session-"+req.InstanceID),
				PID: 42, LaunchRequestID: req.LaunchRequestID, Unsafe: true,
			}}
			dialCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), testTimeout)
			defer cancel()
			link, _, err := Dial(dialCtx, WorkerSocketPath(h.path), hello)
			if err == nil {
				h.t.Cleanup(func() { _ = link.Close() })
			}
			return err
		}
	}, launchTimeout)
	c, welcome := h.client()
	if !slices.Contains(welcome.Operations, TypeStartUnsafeInstance) {
		t.Fatalf("welcome operations %q lack %s", welcome.Operations, TypeStartUnsafeInstance)
	}

	for _, tc := range []struct {
		typ    string
		unsafe bool
	}{{TypeStartInstance, false}, {TypeStartUnsafeInstance, true}} {
		t.Run(tc.typ, func(t *testing.T) {
			got := request(t, c, Frame{Type: tc.typ, ID: tc.typ, CWD: h.cwd, RequestID: newLaunchID()})
			if got.Error != nil || got.Instance == nil {
				t.Fatalf("start = %+v", got)
			}
			if req := <-launches; req.Unsafe != tc.unsafe {
				t.Fatalf("launch unsafe = %t, want %t", req.Unsafe, tc.unsafe)
			}
			if got.Instance.Unsafe != tc.unsafe {
				t.Fatalf("instance unsafe = %t, want %t", got.Instance.Unsafe, tc.unsafe)
			}
		})
	}

	sandboxed := request(t, c, Frame{Type: TypeStartInstance, ID: "sandboxed", CWD: h.cwd, SessionID: uuid.NewString(), RequestID: newLaunchID()})
	if sandboxed.Error != nil {
		t.Fatalf("start sandboxed session = %+v", sandboxed)
	}
	<-launches
	got := request(t, c, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe", CWD: h.cwd, SessionID: sandboxed.SessionID, RequestID: newLaunchID()})
	wantError(t, got, "unsafe", CodeConflict)

	unsafe := request(t, c, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe-session", CWD: h.cwd, SessionID: uuid.NewString(), RequestID: newLaunchID()})
	if unsafe.Error != nil {
		t.Fatalf("start unsafe session = %+v", unsafe)
	}
	<-launches
	attached := request(t, c, Frame{Type: TypeStartInstance, ID: "attach", CWD: h.cwd, SessionID: unsafe.SessionID, RequestID: newLaunchID()})
	if attached.Error != nil || attached.InstanceID != unsafe.InstanceID || !attached.Instance.Unsafe {
		t.Fatalf("plain start of an unsafe session = %+v, want the running unsafe worker", attached)
	}
}

func TestUnsandboxedCoordinatorMarksEveryLaunchUnsafe(t *testing.T) {
	launches := make(chan LaunchRequest, 1)
	h := startCoordinator(t, func(h *harness) LaunchFunc {
		spawn := h.spawnWorker()
		return func(ctx context.Context, req LaunchRequest) error {
			launches <- req
			return spawn(ctx, req)
		}
	}, launchTimeout, WithoutSandbox())
	c, _ := h.client()
	got := request(t, c, Frame{Type: TypeStartInstance, ID: "plain", CWD: h.cwd, RequestID: newLaunchID()})
	if got.Error != nil || got.Instance == nil || !got.Instance.Unsafe {
		t.Fatalf("plain start = %+v, want an unsafe instance", got)
	}
	if req := <-launches; !req.Unsafe {
		t.Fatal("launch request is not marked unsafe")
	}
}

func TestUsageLimitClearedWakesInstancesOnTheSameLimit(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	limited := func(id, state, provider string) (Instance, *fakeWorker) {
		inst, w := h.start(c, id)
		inst.State, inst.StateDetail = state, StateDetail{Provider: provider}
		mustSend(t, w.link, Frame{Type: TypeRegister, ID: "register-" + id, Instance: &inst})
		if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "register-"+id {
			t.Fatalf("register reply = %+v", f)
		}
		return inst, w
	}
	_, source := limited("source", StateUsageLimited, "codex")
	asleep, sleeper := limited("asleep", StateUsageLimited, "codex")
	other, otherProvider := limited("other", StateUsageLimited, "zai")
	idle, awake := limited("idle", StateAwaitingUser, "")

	mustSend(t, source.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"provider":"codex","type":"usage_limit_cleared"}`)})
	f := nextCommand(t, sleeper)
	var cmd struct {
		Type string            `json:"type"`
		Args map[string]string `json:"args"`
	}
	if err := json.Unmarshal(f.Command, &cmd); err != nil {
		t.Fatal(err)
	}
	if f.Type != TypeCommand || f.InstanceID != asleep.ID || cmd.Type != "wake_usage_limit" || cmd.Args["provider"] != "codex" {
		t.Fatalf("wake = %+v (command %s)", f, f.Command)
	}
	// Anything queued for the others arrives before the reply to this probe.
	for _, w := range []struct {
		inst Instance
		w    *fakeWorker
	}{{other, otherProvider}, {idle, awake}} {
		mustSend(t, w.w.link, Frame{Type: TypeRegister, ID: "probe", Instance: &w.inst})
		if f := nextCommand(t, w.w); f.Type != TypeResponse || f.ID != "probe" {
			t.Fatalf("%s got %+v, want no wake", w.inst.ID, f)
		}
	}
	mustSend(t, source.link, Frame{Type: TypeRegister, ID: "probe", Instance: &Instance{ID: source.req.InstanceID, State: StateWorking}})
	if f := nextCommand(t, source); f.Type != TypeResponse || f.ID != "probe" {
		t.Fatalf("source got %+v, want no wake", f)
	}
}

func withNode(n Node) RecoverableOption {
	return WithLocalNode(func() Node { return n })
}

func TestListNodesReportsLocalNode(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{
		NodeID: "node-a", Host: "host-a", OS: "linux", Arch: "amd64", Version: "v1.2.3", BuildID: "build-a", Git: true, Sandbox: true,
	}))
	c, welcome := h.client()
	if !slices.Contains(welcome.Operations, TypeListNodes) {
		t.Fatalf("welcome operations %q lack %s", welcome.Operations, TypeListNodes)
	}
	h.start(c, "start")
	got := request(t, c, Frame{Type: TypeListNodes, ID: "nodes"})
	if got.Error != nil || len(got.Nodes) != 1 {
		t.Fatalf("list_nodes = %+v (error %v)", got, got.Error)
	}
	n := got.Nodes[0]
	if time.Since(n.LastContact) > testTimeout {
		t.Fatalf("last contact = %v, want now", n.LastContact)
	}
	n.LastContact = time.Time{}
	want := Node{
		Name: "local", NodeID: "node-a", Host: "host-a", OS: "linux", Arch: "amd64", Version: "v1.2.3", BuildID: "build-a",
		State: NodeConnected, Instances: 1, Git: true, Sandbox: true, Local: true,
	}
	if n != want {
		t.Fatalf("local node = %+v, want %+v", n, want)
	}
}

func TestListNodesRequiresLocalNode(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, welcome := h.client()
	if slices.Contains(welcome.Operations, TypeListNodes) {
		t.Fatalf("welcome advertises %s without a local node", TypeListNodes)
	}
	wantError(t, request(t, c, Frame{Type: TypeListNodes, ID: "nodes"}), "nodes", CodeUnavailable)
}

func TestListNodesValidatesFrame(t *testing.T) {
	check := func(t *testing.T, got Frame, id, code, msg string) {
		t.Helper()
		wantError(t, got, id, code)
		if got.Error.Message != msg || got.RequestID != "" {
			t.Fatalf("reply = %+v (error %v), want %q without a request_id", got, got.Error, msg)
		}
	}
	for name, opts := range map[string][]RecoverableOption{
		"with a local node":    {withNode(Node{NodeID: "node"})},
		"without a local node": nil,
	} {
		t.Run(name, func(t *testing.T) {
			h := startCoordinator(t, nil, launchTimeout, opts...)
			c, _ := h.client()
			check(t, request(t, c, Frame{Type: TypeListNodes}), "", CodeInvalidFrame, "id required")
			check(t, request(t, c, Frame{Type: TypeListNodes, ID: "bad", RequestID: "nope"}), "bad", CodeInvalidFrame, "invalid request_id for operation")

			inst, w := h.start(c, "start")
			mustSend(t, c, Frame{Type: TypeCommand, ID: "busy", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"prompt"}`)})
			if f := nextCommand(t, w); f.Type != TypeCommand {
				t.Fatalf("worker got %+v, want the command", f)
			}
			check(t, request(t, c, Frame{Type: TypeListNodes, ID: "busy"}), "busy", CodeDuplicateID, "request id already in flight")
		})
	}

	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}))
	c, _ := h.client()
	requestID := uuid.NewString()
	if got := request(t, c, Frame{Type: TypeListNodes, ID: "nodes", RequestID: requestID}); got.Error != nil || len(got.Nodes) != 1 {
		t.Fatalf("list_nodes with request_id %s = %+v (error %v)", requestID, got, got.Error)
	}
}

func TestPeerHelloAdmittedOnClientSocketOnly(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	if _, welcome := h.dial(RolePeer); welcome.Role != RolePeer || welcome.Generation == "" {
		t.Fatalf("peer welcome = %+v", welcome)
	}
	_, _, err := Dial(context.Background(), WorkerSocketPath(h.path), Frame{Role: RolePeer})
	var protoErr *Error
	if !errors.As(err, &protoErr) || protoErr.Code != CodeInvalidRole {
		t.Fatalf("peer on the worker socket: %v, want %s", err, CodeInvalidRole)
	}
}

func sessionOptions() []RecoverableOption {
	return []RecoverableOption{
		WithSessionDirectory(func(context.Context, string) (string, error) { return "", errors.New("no sessions") }),
		WithSessionLocator(func(context.Context, string, string) (string, string, error) {
			return "", "", errors.New("no sessions")
		}),
	}
}

func TestClientWelcomeOperations(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, append(sessionOptions(), withNode(Node{NodeID: "node"}))...)
	_, welcome := h.client()
	want := []string{
		TypeListInstances, TypeWatchInstances, TypeUnwatchInstances, TypeStartInstance, TypeStartUnsafeInstance,
		TypeAttach, TypeDetach, TypeCommand, TypeStopInstance, OperationSavedSessionLaunch,
		TypeSessionDirectory, TypeLocateSession, TypeListNodes,
	}
	if !slices.Equal(welcome.Operations, want) {
		t.Fatalf("client welcome operations = %q, want %q", welcome.Operations, want)
	}
}

// peerOperations is a peer's welcome: head, then the instance operations.
func peerOperations(head ...string) []string {
	return append(head, TypeListInstances, TypeWatchInstances, TypeUnwatchInstances, TypeAttach, TypeDetach, TypeCommand,
		TypeStopInstance, OperationSavedSessionLaunch, OperationStopInSession)
}

func noSessions(context.Context, string) ([]SessionSummary, error) {
	return nil, nil
}

func TestPeerWelcomeOperations(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []RecoverableOption
		want []string
	}{
		"with a local node":    {append(sessionOptions(), withNode(Node{NodeID: "node"})), peerOperations(TypeListNodes)},
		"without a local node": {sessionOptions(), peerOperations()},
		"with saved sessions":  {append(sessionOptions(), WithSessionList(noSessions)), append(peerOperations(), TypeListSessions, OperationNodeSessions)},
	} {
		t.Run(name, func(t *testing.T) {
			h := startCoordinator(t, nil, launchTimeout, tc.opts...)
			if _, welcome := h.dial(RolePeer); !slices.Equal(welcome.Operations, tc.want) {
				t.Fatalf("peer welcome operations = %q, want %q", welcome.Operations, tc.want)
			}
		})
	}
}

func TestPeerLookupsAndSyncAreUnauthorized(t *testing.T) {
	var launches, lookups atomic.Int32
	h := startCoordinator(t, func(h *harness) LaunchFunc {
		spawn := h.spawnWorker()
		return func(ctx context.Context, req LaunchRequest) error {
			launches.Add(1)
			return spawn(ctx, req)
		}
	}, launchTimeout, withNode(Node{NodeID: "target"}),
		WithSessionDirectory(func(context.Context, string) (string, error) {
			lookups.Add(1)
			return "", errors.New("no sessions")
		}),
		WithSessionLocator(func(context.Context, string, string) (string, string, error) {
			lookups.Add(1)
			return "", "", errors.New("no sessions")
		}))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p, _ := h.dial(RolePeer)

	for name, f := range map[string]Frame{
		TypeSessionDirectory: {Type: TypeSessionDirectory, CWD: h.cwd},
		TypeLocateSession:    {Type: TypeLocateSession, SessionID: inst.SessionID},
		TypeSyncProject:      {Type: TypeSyncProject, Node: "n64", Action: SyncPush, CWD: h.cwd},
	} {
		t.Run(name, func(t *testing.T) {
			f.ID = "peer-" + name
			wantError(t, request(t, p, f), f.ID, CodeUnauthorized)
		})
	}

	// The worker's next frame is the probe's reply, so nothing reached it
	// first. The probe's broadcast is queued to watchers and subscribers
	// before list_nodes can answer, so the peer's next frame shows it has
	// neither.
	working := inst
	working.State = StateWorking
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "probe", Instance: &working})
	if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "probe" {
		t.Fatalf("worker got %+v, want only the probe reply", f)
	}
	if got := request(t, p, Frame{Type: TypeListNodes, ID: "nodes"}); got.Type != TypeResponse || got.ID != "nodes" || got.Error != nil {
		t.Fatalf("peer got %+v (error %v), want the list_nodes reply", got, got.Error)
	}
	if n := launches.Load(); n != 1 {
		t.Fatalf("launches = %d, want only the client's", n)
	}
	if n := lookups.Load(); n != 0 {
		t.Fatalf("session lookups = %d, want none", n)
	}
}

func TestPeerListNodesReportsOnlyItself(t *testing.T) {
	blocked := func(ctx context.Context, _ Peer) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "target"}), WithPeers(staticPeers(Peer{Name: "other"}), blocked))
	c, _ := h.client()
	waitNodes(t, c, func(nodes []Node) bool { return len(nodes) == 2 })

	p, _ := h.dial(RolePeer)
	got := request(t, p, Frame{Type: TypeListNodes, ID: "nodes"})
	if got.Error != nil || len(got.Nodes) != 1 || got.Nodes[0].NodeID != "target" || !got.Nodes[0].Local {
		t.Fatalf("peer list_nodes = %+v (error %v), want only the target", got.Nodes, got.Error)
	}
}

func TestClientWelcomeWithoutOptInKeepsOldOperations(t *testing.T) {
	syncs := make(chan *syncCall, 1)
	commands := make(chan *fakeCall, 1)
	opts := append(sessionOptions(), syncOptions(syncs)...)
	opts = append(opts, WithNodeCommands(grantLease, fakeCommands(commands)), WithSessionList(noSessions))
	h := startCoordinator(t, nil, launchTimeout, opts...)

	_, plain := h.client()
	// Binaries built before instance_nodes reject more than 16.
	if len(plain.Operations) > 16 {
		t.Fatalf("welcome without the opt-in has %d operations: %q", len(plain.Operations), plain.Operations)
	}
	for _, op := range []string{OperationInstanceNodes, TypeListSessions, OperationStopInSession} {
		if slices.Contains(plain.Operations, op) {
			t.Fatalf("welcome without the opt-in offers %s: %q", op, plain.Operations)
		}
	}

	link, optedIn, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: []string{OperationInstanceNodes}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = link.Close() })
	want := append(slices.Clone(plain.Operations), OperationStopInSession, OperationInstanceNodes, OperationNodeStart, TypeListSessions, OperationNodeUnsafe)
	if !slices.Equal(optedIn.Operations, want) {
		t.Fatalf("welcome with the opt-in = %q, want %q", optedIn.Operations, want)
	}
}

func TestInstanceNodesNeedsLinkedNodes(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, WithSessionList(noSessions))
	// The first client waits for the socket to exist.
	h.client()
	link, welcome, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: []string{OperationInstanceNodes}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = link.Close() })
	if slices.Contains(welcome.Operations, OperationInstanceNodes) || slices.Contains(welcome.Operations, OperationNodeStart) || !slices.Contains(welcome.Operations, TypeListSessions) {
		t.Fatalf("welcome without nodes = %q, want %s and neither %s nor %s", welcome.Operations, TypeListSessions, OperationInstanceNodes, OperationNodeStart)
	}
}

func wantDialRefused(t *testing.T, h *harness, role, msg string) {
	t.Helper()
	_, _, err := Dial(t.Context(), h.path, Frame{Role: role})
	var protoErr *Error
	if !errors.As(err, &protoErr) || protoErr.Code != CodeLimitExceeded || protoErr.Message != msg {
		t.Fatalf("%s dial error = %v, want %s %q", role, err, CodeLimitExceeded, msg)
	}
}

func TestPeersDoNotTakeClientSlots(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	for range maxPeerClients {
		h.dial(RolePeer)
	}
	wantDialRefused(t, h, RolePeer, "too many node links")
	h.client()
}

func TestClientsDoNotTakePeerSlots(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	for range maxClients {
		h.client()
	}
	wantDialRefused(t, h, RoleClient, "too many clients")
	h.dial(RolePeer)
}

func TestPeerWatchesInstances(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	first, _ := h.start(c, "first")
	p := dialPeer(t, h)
	if list := p.request(Frame{Type: TypeListInstances, ID: "list"}); list.Error != nil || len(list.Instances) != 1 || list.Instances[0].ID != first.ID {
		t.Fatalf("peer list = %+v (error %v)", list.Instances, list.Error)
	}
	if watch := p.request(Frame{Type: TypeWatchInstances, ID: "watch"}); watch.Error != nil || len(watch.Instances) != 1 {
		t.Fatalf("peer watch = %+v (error %v)", watch.Instances, watch.Error)
	}
	second, w := h.start(c, "second")
	if f := p.next(); f.Type != TypeInstanceUpdate || f.InstanceID != second.ID || f.Instance == nil {
		t.Fatalf("peer got %+v, want the new instance", f)
	}
	working := second
	working.State = StateWorking
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &working})
	if f := p.next(); f.Type != TypeInstanceUpdate || f.Instance == nil || f.Instance.State != StateWorking {
		t.Fatalf("peer got %+v, want the state change", f)
	}
	if f := p.request(Frame{Type: TypeUnwatchInstances, ID: "unwatch"}); f.ID != "unwatch" || f.Error != nil {
		t.Fatalf("peer unwatch = %+v (error %v)", f, f.Error)
	}
}

func TestPeerAttachesCommandsAndStops(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances())
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)

	if f := p.request(Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID}); f.Error != nil || f.Instance == nil || f.Instance.ID != inst.ID {
		t.Fatalf("peer attach = %+v (error %v)", f, f.Error)
	}
	position := Position{InstanceID: inst.ID, Epoch: "epoch", Offset: 7}
	mustSend(t, w.link, Frame{Type: TypeEvent, Position: &position, Event: json.RawMessage(`{"type":"message"}`)})
	if ev := p.next(); ev.Type != TypeEvent || ev.InstanceID != inst.ID || ev.Position == nil || *ev.Position != position || string(ev.Event) != `{"type":"message"}` {
		t.Fatalf("peer event = %+v", ev)
	}

	requestID := uuid.NewString()
	p.send(Frame{Type: TypeCommand, ID: "cmd", RequestID: requestID, InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	routed := nextCommand(t, w)
	if routed.Type != TypeCommand || routed.RequestID != requestID || string(routed.Command) != `{"type":"get_state"}` {
		t.Fatalf("routed command = %+v", routed)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: routed.ID, Result: json.RawMessage(`{"state":"idle"}`)})
	if f := p.next(); f.ID != "cmd" || f.RequestID != requestID || f.Error != nil || string(f.Result) != `{"state":"idle"}` {
		t.Fatalf("peer command reply = %+v (error %v)", f, f.Error)
	}

	if f := p.request(Frame{Type: TypeDetach, ID: "detach", InstanceID: inst.ID}); f.Error != nil {
		t.Fatalf("peer detach = %+v", f.Error)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"type":"after-detach"}`)})
	if f := p.request(Frame{Type: TypeListInstances, ID: "list"}); f.ID != "list" {
		t.Fatalf("detached peer got %+v", f)
	}

	p.send(Frame{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID})
	if stop := nextCommand(t, w); stop.Type != TypeCommand || string(stop.Command) != `{"type":"shutdown"}` {
		t.Fatalf("stop routed as %+v", stop)
	} else {
		mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	}
	if f := p.next(); f.ID != "stop" || f.Error != nil {
		t.Fatalf("peer stop reply = %+v (error %v)", f, f.Error)
	}
}

func TestPeerCannotControlUnsafeInstance(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances())
	c, _ := h.client()
	session := uuid.NewString()
	launchID := newLaunchID()
	mustSend(t, c, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe", RequestID: launchID, CWD: h.cwd, SessionID: session})
	w := h.nextWorker()
	started := readFrame(t, c)
	if started.Error != nil || started.Instance == nil || !started.Instance.Unsafe {
		t.Fatalf("unsafe start = %+v (error %v)", started, started.Error)
	}
	inst := *started.Instance

	p := dialPeer(t, h)
	if list := p.request(Frame{Type: TypeListInstances, ID: "list"}); len(list.Instances) != 1 || !list.Instances[0].Unsafe {
		t.Fatalf("peer list = %+v, want the instance marked unsafe", list.Instances)
	}
	const refusal = "instance runs outside the sandbox; control it from its own machine"
	for _, f := range []Frame{
		{Type: TypeAttach, ID: "attach", InstanceID: inst.ID},
		{Type: TypeCommand, ID: "command", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"prompt"}`)},
		{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID},
		{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: session, Restart: true},
		{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session},
		// A retry of the unsafe launch would be answered with its worker.
		{Type: TypeStartInstance, ID: "retry", RequestID: launchID, CWD: h.cwd, SessionID: uuid.NewString()},
	} {
		wantMessage(t, p.request(f), f.ID, CodeUnauthorized, refusal)
	}

	// The worker's next frame is the probe's reply, so nothing reached it
	// first. Its broadcast goes to subscribers before list_instances can
	// answer, so the peer's next frame shows it isn't attached.
	working := inst
	working.State = StateWorking
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "probe", Instance: &working})
	if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "probe" {
		t.Fatalf("worker got %+v, want only the probe reply", f)
	}
	if f := p.request(Frame{Type: TypeListInstances, ID: "after"}); f.ID != "after" {
		t.Fatalf("peer got %+v, want the list reply", f)
	}
}

func TestPeerOnlyWatchesWithoutIsolation(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)

	if list := p.request(Frame{Type: TypeListInstances, ID: "list"}); list.Error != nil || len(list.Instances) != 1 || list.Instances[0].ID != inst.ID {
		t.Fatalf("peer list = %+v (error %v)", list.Instances, list.Error)
	}
	if watch := p.request(Frame{Type: TypeWatchInstances, ID: "watch"}); watch.Error != nil || len(watch.Instances) != 1 {
		t.Fatalf("peer watch = %+v (error %v)", watch.Instances, watch.Error)
	}
	if f := p.request(Frame{Type: TypeUnwatchInstances, ID: "unwatch"}); f.ID != "unwatch" || f.Error != nil {
		t.Fatalf("peer unwatch = %+v (error %v)", f, f.Error)
	}
	if f := p.request(Frame{Type: TypeDetach, ID: "detach", InstanceID: inst.ID}); f.ID != "detach" || f.Error != nil {
		t.Fatalf("peer detach = %+v (error %v)", f, f.Error)
	}
	const refusal = "this node can't isolate its instances; control them on that machine"
	for _, f := range []Frame{
		{Type: TypeAttach, ID: "attach", InstanceID: inst.ID},
		{Type: TypeCommand, ID: "command", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)},
		{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID},
		{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: uuid.NewString()},
		{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd},
	} {
		wantMessage(t, p.request(f), f.ID, CodeUnauthorized, refusal)
	}

	// The worker's next frame is the probe's reply, so nothing reached it
	// first. Its broadcast goes to subscribers before list_instances can
	// answer, so the peer's next frame shows it isn't attached.
	working := inst
	working.State = StateWorking
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "probe", Instance: &working})
	if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "probe" {
		t.Fatalf("worker got %+v, want only the probe reply", f)
	}
	if f := p.request(Frame{Type: TypeListInstances, ID: "after"}); f.ID != "after" {
		t.Fatalf("peer got %+v, want the list reply", f)
	}
	select {
	case started := <-h.workers:
		t.Fatalf("peer's resume launched %+v", started.req)
	default:
	}
}

// recordLaunches is a launcher that sends each request to launches before
// starting its worker.
func recordLaunches(launches chan<- LaunchRequest) func(*harness) LaunchFunc {
	return func(h *harness) LaunchFunc {
		spawn := h.spawnWorker()
		return func(ctx context.Context, req LaunchRequest) error {
			launches <- req
			return spawn(ctx, req)
		}
	}
}

func TestPeerStartsInstancesInTheSandbox(t *testing.T) {
	launches := make(chan LaunchRequest, 4)
	record := recordLaunches(launches)
	h := startCoordinator(t, record, launchTimeout, WithIsolatedInstances(), allowPeerStarts())
	p := dialPeer(t, h)
	restricted := dialPeerHello(t, h, Frame{Role: RolePeer, Restricted: true})
	session := uuid.NewString()
	for _, tc := range []struct {
		p    *peerConn
		f    Frame
		code string
		msg  string
	}{
		{restricted, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session}, CodeUnauthorized, "a node link can't start an instance outside the sandbox"},
		{p, Frame{Type: TypeStartInstance, ID: "elsewhere", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session, Node: "n64"}, CodeInvalidFrame, "a node starts instances only for itself"},
		{p, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe-elsewhere", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session, Node: "n64"}, CodeInvalidFrame, "a node starts instances only for itself"},
		{p, Frame{Type: TypeStartInstance, ID: "no-sync", RequestID: newLaunchID(), CWD: h.cwd, NoSync: true}, CodeInvalidFrame, "a node link never sends no_sync"},
	} {
		wantMessage(t, tc.p.request(tc.f), tc.f.ID, tc.code, tc.msg)
	}
	noneWithin(t, launches, "launch")

	fresh := Frame{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd, Name: "remote"}
	started := p.request(fresh)
	if started.Error != nil || started.Instance == nil || started.Instance.Unsafe || started.RequestID != fresh.RequestID {
		t.Fatalf("peer start = %+v (error %v)", started, started.Error)
	}
	if req := <-launches; req.Unsafe || req.SessionID != "" || req.Name != "remote" || req.LaunchRequestID != fresh.RequestID {
		t.Fatalf("launch = %+v, want a new instance in the sandbox", req)
	}

	requestID := newLaunchID()
	resume := Frame{Type: TypeStartInstance, ID: "resume", RequestID: requestID, CWD: h.cwd, SessionID: session}
	got := p.request(resume)
	if got.Error != nil || got.Instance == nil || got.Instance.SessionID != session || got.Instance.Unsafe || got.RequestID != requestID {
		t.Fatalf("peer resume = %+v (error %v)", got, got.Error)
	}
	if req := <-launches; req.Unsafe || req.SessionID != session {
		t.Fatalf("launch = %+v, want the session in the sandbox", req)
	}
	resume.ID = "retry"
	if again := p.request(resume); again.Error != nil || again.Instance == nil || again.Instance.ID != got.Instance.ID {
		t.Fatalf("peer retry = %+v (error %v), want instance %s", again, again.Error, got.Instance.ID)
	}
	noneWithin(t, launches, "second launch")

	unsandboxed := startCoordinator(t, record, launchTimeout, WithoutSandbox(), WithIsolatedInstances())
	up := dialPeer(t, unsandboxed)
	for _, f := range []Frame{
		{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: unsandboxed.cwd, SessionID: uuid.NewString()},
		{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: unsandboxed.cwd},
	} {
		wantMessage(t, up.request(f), f.ID, CodeUnauthorized, "this node runs its instances outside the sandbox")
	}
	noneWithin(t, launches, "unsandboxed launch")
}

func TestNodeStartAdvertising(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []RecoverableOption
		want bool
	}{
		"isolated in the sandbox":                 {opts: []RecoverableOption{WithIsolatedInstances(), allowPeerStarts()}, want: true},
		"isolated in the sandbox without a check": {opts: []RecoverableOption{WithIsolatedInstances()}},
		"not isolated":                            {opts: []RecoverableOption{allowPeerStarts()}},
		"isolated outside the sandbox":            {opts: []RecoverableOption{WithIsolatedInstances(), WithoutSandbox(), allowPeerStarts()}},
	} {
		t.Run(name, func(t *testing.T) {
			h := startCoordinator(t, nil, launchTimeout, tc.opts...)
			if _, welcome := h.dial(RolePeer); slices.Contains(welcome.Operations, OperationNodeStart) != tc.want {
				t.Fatalf("peer welcome operations = %q, want %s: %t", welcome.Operations, OperationNodeStart, tc.want)
			}
		})
	}

	h := startCoordinator(t, nil, launchTimeout, WithPeers(staticPeers(), unixDialer(filepath.Join(t.TempDir(), "none"))))
	if _, plain := h.client(); slices.Contains(plain.Operations, OperationNodeStart) {
		t.Fatalf("welcome without the opt-in offers %s: %q", OperationNodeStart, plain.Operations)
	}
	link, optedIn, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: []string{OperationInstanceNodes}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := link.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			t.Error(closeErr)
		}
	})
	if !slices.Contains(optedIn.Operations, OperationNodeStart) {
		t.Fatalf("welcome with the opt-in and nodes lacks %s: %q", OperationNodeStart, optedIn.Operations)
	}
}

// fakeTrust records the project trust calls a coordinator makes.
type fakeTrust struct {
	undecided    bool
	undecidedErr error
	grantErr     error

	mu      sync.Mutex
	checked []string
	granted []string
}

func (f *fakeTrust) trust() ProjectTrust {
	return ProjectTrust{
		Undecided: func(_ context.Context, dir string) (bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.checked = append(f.checked, dir)
			return f.undecided, f.undecidedErr
		},
		Grant: func(_ context.Context, dir string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.granted = append(f.granted, dir)
			return f.grantErr
		},
	}
}

func (f *fakeTrust) calls() (checked, granted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.checked), slices.Clone(f.granted)
}

// dialTrustingPeer connects a peer whose hello says it can answer
// trust_required.
func dialTrustingPeer(t *testing.T, h *harness) *peerConn {
	t.Helper()
	return dialPeerHello(t, h, Frame{Role: RolePeer, Operations: []string{OperationNodeStart}})
}

// dialPeerHello connects a peer that sends hello.
func dialPeerHello(t *testing.T, h *harness, hello Frame) *peerConn {
	t.Helper()
	p := &peerConn{t: t, link: dialWith(t, h, hello), frames: make(chan Frame, 1024)}
	go p.read()
	return p
}

func TestNodeUnsafeAdvertising(t *testing.T) {
	for name, tc := range map[string]struct {
		opts       []RecoverableOption
		restricted bool
		want       bool
	}{
		"isolated with a check":            {opts: []RecoverableOption{WithIsolatedInstances(), allowPeerStarts()}, want: true},
		"not isolated with a check":        {opts: []RecoverableOption{allowPeerStarts()}, want: true},
		"outside the sandbox with a check": {opts: []RecoverableOption{WithoutSandbox(), WithIsolatedInstances(), allowPeerStarts()}, want: true},
		"without a check":                  {opts: []RecoverableOption{WithIsolatedInstances()}},
		"restricted link":                  {opts: []RecoverableOption{WithIsolatedInstances(), allowPeerStarts()}, restricted: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := startCoordinator(t, nil, launchTimeout, tc.opts...)
			h.client()
			link, welcome, err := Dial(t.Context(), h.path, Frame{Role: RolePeer, Restricted: tc.restricted})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = link.Close() })
			if slices.Contains(welcome.Operations, OperationNodeUnsafe) != tc.want {
				t.Fatalf("peer welcome operations = %q, want %s: %t", welcome.Operations, OperationNodeUnsafe, tc.want)
			}
			if len(welcome.Operations) > 16 {
				t.Fatalf("peer welcome has %d operations: %q", len(welcome.Operations), welcome.Operations)
			}
		})
	}

	nodes := WithPeers(staticPeers(), unixDialer(filepath.Join(t.TempDir(), "none")))
	for name, tc := range map[string]struct {
		opts []RecoverableOption
		ops  []string
		want bool
	}{
		"opted in with nodes":    {opts: []RecoverableOption{nodes}, ops: []string{OperationInstanceNodes}, want: true},
		"without the opt-in":     {opts: []RecoverableOption{nodes}},
		"asking for it directly": {opts: []RecoverableOption{nodes}, ops: []string{OperationNodeUnsafe}},
		"without nodes":          {ops: []string{OperationInstanceNodes}},
	} {
		t.Run("client "+name, func(t *testing.T) {
			h := startCoordinator(t, nil, launchTimeout, tc.opts...)
			h.client()
			link, welcome, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: tc.ops})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = link.Close() })
			if slices.Contains(welcome.Operations, OperationNodeUnsafe) != tc.want {
				t.Fatalf("client welcome operations = %q, want %s: %t", welcome.Operations, OperationNodeUnsafe, tc.want)
			}
		})
	}
}

// startUnsafeHere starts an unsafe instance in session through local client
// c and returns it with its worker.
func (h *harness) startUnsafeHere(c *Link, session string) (Instance, *fakeWorker) {
	h.t.Helper()
	mustSend(h.t, c, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe-here", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session})
	w := h.nextWorker()
	started := readFrame(h.t, c)
	if started.Error != nil || started.Instance == nil || !started.Instance.Unsafe {
		h.t.Fatalf("unsafe start = %+v (error %v)", started, started.Error)
	}
	return *started.Instance, w
}

// wantWorkerUntouched fails unless w's next frame is the reply to a probe,
// so nothing reached w before it.
func wantWorkerUntouched(t *testing.T, w *fakeWorker, inst Instance) {
	t.Helper()
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "probe", Instance: &inst})
	if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "probe" {
		t.Fatalf("worker got %+v, want only the probe reply", f)
	}
}

func TestRestrictedPeerKeepsUnsafeRefused(t *testing.T) {
	launches := make(chan LaunchRequest, 4)
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), allowPeerStarts())
	c, _ := h.client()
	session := uuid.NewString()
	inst, w := h.startUnsafeHere(c, session)
	<-launches

	// The flag is taken from the hello as the link delivered it.
	p := dialPeerHello(t, h, Frame{Role: RolePeer, Restricted: true})
	wantMessage(t, p.request(Frame{Type: TypeStartUnsafeInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd}), "start", CodeUnauthorized,
		"a node link can't start an instance outside the sandbox")
	for _, f := range []Frame{
		{Type: TypeAttach, ID: "attach", InstanceID: inst.ID},
		{Type: TypeCommand, ID: "command", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"prompt"}`)},
		{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID},
		{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: session, Restart: true},
		{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session},
	} {
		wantMessage(t, p.request(f), f.ID, CodeUnauthorized, unsafeInstanceRefusal().Message)
	}
	noneWithin(t, launches, "launch")
	wantWorkerUntouched(t, w, inst)
}

func TestPeerStartsAndControlsUnsafeInstances(t *testing.T) {
	launches := make(chan LaunchRequest, 4)
	sc := &startCheck{}
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), WithPeerStarts(sc.check))
	p := dialPeer(t, h)
	session := uuid.NewString()
	start := Frame{Type: TypeStartUnsafeInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session, Name: "remote"}
	p.send(start)
	if req := <-launches; !req.Unsafe || !req.Linked || req.SessionID != session || req.Name != "remote" {
		t.Fatalf("launch = %+v, want the session outside the sandbox for a node link", req)
	}
	w := h.nextWorker()
	started := p.next()
	if started.Error != nil || started.Instance == nil || !started.Instance.Unsafe || started.RequestID != start.RequestID {
		t.Fatalf("peer unsafe start = %+v (error %v)", started, started.Error)
	}
	inst := *started.Instance
	dir := resolvedDir(t, h.cwd)
	if seen := sc.seen(); !slices.Equal(seen, []PeerStart{{Directory: dir, SessionID: session, Trust: TrustNo, Unsafe: true}}) {
		t.Fatalf("check saw %+v, want the unsafe start", seen)
	}

	if got := p.request(Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID}); got.Error != nil || got.Instance == nil || got.Instance.ID != inst.ID {
		t.Fatalf("peer attach = %+v (error %v)", got, got.Error)
	}
	requestID := uuid.NewString()
	p.send(Frame{Type: TypeCommand, ID: "command", RequestID: requestID, InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	routedCommand := nextCommand(t, w)
	if routedCommand.RequestID != requestID || string(routedCommand.Command) != `{"type":"get_state"}` {
		t.Fatalf("routed command = %+v", routedCommand)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: routedCommand.ID, Result: json.RawMessage(`{}`)})
	if got := p.next(); got.ID != "command" || got.Error != nil {
		t.Fatalf("peer command reply = %+v (error %v)", got, got.Error)
	}

	p.send(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: session, Restart: true})
	stop := nextCommand(t, w)
	if target := shutdownTarget(t, stop); target != session {
		t.Fatalf("restart stopped session %q, want %q", target, session)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if got := p.next(); got.ID != "restart" || got.Error != nil {
		t.Fatalf("peer restart reply = %+v (error %v)", got, got.Error)
	}
	if seen := sc.seen(); len(seen) != 2 || seen[1] != (PeerStart{Directory: inst.CWD, SessionID: session, Unsafe: true}) {
		t.Fatalf("check saw %+v, want the restart asked as an unsafe resume", seen)
	}
}

func TestPeerUnsafeOnANodeThatCantIsolate(t *testing.T) {
	launches := make(chan LaunchRequest, 4)
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, allowPeerStarts())
	c, _ := h.client()
	inst, w := h.start(c, "local")
	<-launches
	const isolation = "this node can't isolate its instances; control them on that machine"

	restricted := dialPeerHello(t, h, Frame{Role: RolePeer, Restricted: true})
	for _, f := range []Frame{
		{Type: TypeAttach, ID: "attach", InstanceID: inst.ID},
		{Type: TypeCommand, ID: "command", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)},
		{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID},
		{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd},
	} {
		wantMessage(t, restricted.request(f), f.ID, CodeUnauthorized, isolation)
	}
	wantMessage(t, restricted.request(Frame{Type: TypeStartUnsafeInstance, ID: "unsafe", RequestID: newLaunchID(), CWD: h.cwd}), "unsafe", CodeUnauthorized,
		"a node link can't start an instance outside the sandbox")
	noneWithin(t, launches, "launch")
	wantWorkerUntouched(t, w, inst)

	// Nothing here is isolated, so a start is only allowed as unsafe and
	// every instance may be controlled.
	p := dialPeer(t, h)
	wantMessage(t, p.request(Frame{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd}), "new", CodeUnauthorized, isolation)
	noneWithin(t, launches, "launch")
	if got := p.request(Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID}); got.Error != nil || got.Instance == nil {
		t.Fatalf("peer attach = %+v (error %v)", got, got.Error)
	}
	got := p.request(Frame{Type: TypeStartUnsafeInstance, ID: "unsafe", RequestID: newLaunchID(), CWD: h.cwd})
	if got.Error != nil || got.Instance == nil || !got.Instance.Unsafe {
		t.Fatalf("peer unsafe start = %+v (error %v)", got, got.Error)
	}
	if req := <-launches; !req.Unsafe {
		t.Fatalf("launch = %+v, want it outside the sandbox", req)
	}
}

func TestPeerSeesInstancesAsUnsafeOnANodeThatCantIsolate(t *testing.T) {
	launches := make(chan LaunchRequest, 4)
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, allowPeerStarts())
	c, _ := h.client()
	session := uuid.NewString()
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "local", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session})
	w := h.nextWorker()
	started := readFrame(t, c)
	if started.Error != nil || started.Instance == nil || started.Instance.Unsafe {
		t.Fatalf("local start = %+v (error %v), want it reported as launched", started, started.Error)
	}
	inst := *started.Instance
	<-launches

	link, welcome, err := Dial(t.Context(), h.path, Frame{Role: RolePeer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = link.Close() })
	if !slices.Contains(welcome.Operations, OperationNodeUnsafe) {
		t.Fatalf("peer welcome operations = %q, want %s", welcome.Operations, OperationNodeUnsafe)
	}
	p := &peerConn{t: t, link: link, frames: make(chan Frame, 1024)}
	go p.read()

	unsafeFor := func(list []Instance) (bool, bool) {
		i := slices.IndexFunc(list, func(in Instance) bool { return in.ID == inst.ID })
		return i >= 0, i >= 0 && list[i].Unsafe
	}
	watch := p.request(Frame{Type: TypeWatchInstances, ID: "watch"})
	if found, unsafe := unsafeFor(watch.Instances); !found || !unsafe {
		t.Fatalf("peer listing = %+v, want %s marked unsafe", watch.Instances, inst.ID)
	}
	list := request(t, c, Frame{Type: TypeListInstances, ID: "list"})
	if found, unsafe := unsafeFor(list.Instances); !found || unsafe {
		t.Fatalf("local listing = %+v, want %s as it was launched", list.Instances, inst.ID)
	}
	if got := p.request(Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID}); got.Error != nil || got.Instance == nil || !got.Instance.Unsafe {
		t.Fatalf("peer attach = %+v (error %v), want the instance marked unsafe", got, got.Error)
	}
	join := Frame{Type: TypeStartUnsafeInstance, ID: "join", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session}
	if got := p.request(join); got.Error != nil || got.InstanceID != inst.ID {
		t.Fatalf("peer unsafe start of the running session = %+v (error %v), want it joined to %s", got, got.Error, inst.ID)
	}

	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "probe", Instance: &inst})
	if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "probe" {
		t.Fatalf("worker got %+v, want the probe reply", f)
	}
	for _, want := range []string{TypeInstanceUpdate, TypeEvent} {
		if f := p.next(); f.Type != want || f.Instance == nil || !f.Instance.Unsafe {
			t.Fatalf("peer got %+v, want a %s with the instance marked unsafe", f, want)
		}
	}

	p.send(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: session, Restart: true})
	stop := nextCommand(t, w)
	if target := shutdownTarget(t, stop); target != session {
		t.Fatalf("restart stopped session %q, want %q", target, session)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if got := p.next(); got.ID != "restart" || got.Error != nil {
		t.Fatalf("peer restart reply = %+v (error %v)", got, got.Error)
	}
	if err := w.link.Close(); err != nil {
		t.Fatal(err)
	}
	for {
		if f := p.next(); f.Type == TypeInstanceUpdate && f.Error != nil && f.Error.Code == CodeWorkerLinkLost {
			break
		}
	}

	resume := Frame{Type: TypeStartUnsafeInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session}
	p.send(resume)
	if req := <-launches; !req.Unsafe || req.SessionID != session {
		t.Fatalf("launch = %+v, want session %s resumed outside the sandbox", req, session)
	}
	h.nextWorker()
	var got Frame
	for got.ID != resume.ID {
		got = p.next()
	}
	if got.Error != nil || got.Instance == nil || !got.Instance.Unsafe || got.Instance.SessionID != session {
		t.Fatalf("peer resume = %+v (error %v), want the session resumed outside the sandbox", got, got.Error)
	}
}

func TestPeerStartOnANodeOutsideTheSandbox(t *testing.T) {
	launches := make(chan LaunchRequest, 4)
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithoutSandbox(), WithIsolatedInstances(), allowPeerStarts())
	restricted := dialPeerHello(t, h, Frame{Role: RolePeer, Restricted: true})
	wantMessage(t, restricted.request(Frame{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd}), "new", CodeUnauthorized,
		"this node runs its instances outside the sandbox")
	noneWithin(t, launches, "launch")

	got := dialPeer(t, h).request(Frame{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd})
	if got.Error != nil || got.Instance == nil || !got.Instance.Unsafe {
		t.Fatalf("peer start = %+v (error %v), want an instance marked unsafe", got, got.Error)
	}
	if req := <-launches; !req.Unsafe || !req.Linked {
		t.Fatalf("launch = %+v, want it outside the sandbox for a node link", req)
	}
}

func resolvedDir(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestPeerStartSettlesProjectTrust(t *testing.T) {
	failure := errors.New("disk on fire")
	for name, tc := range map[string]struct {
		undecided    bool
		undecidedErr error
		grantErr     error
		answer       string
		code         string
		msg          string
		grants       int
	}{
		"undecided without an answer": {undecided: true, code: CodeTrustRequired, msg: " holds project settings or extensions that this machine hasn't been told to trust"},
		"undecided, trusted":          {undecided: true, answer: TrustYes, grants: 1},
		"undecided, not trusted":      {undecided: true, answer: TrustNo},
		"decided, trusted":            {answer: TrustYes},
		"decided, not trusted":        {answer: TrustNo},
		"decided without an answer":   {},
		"check fails":                 {undecidedErr: failure, answer: TrustYes, code: CodeLaunchFailed, msg: "check project trust: disk on fire"},
		"grant fails":                 {undecided: true, grantErr: failure, answer: TrustYes, code: CodeLaunchFailed, msg: "save project trust: disk on fire", grants: 1},
	} {
		t.Run(name, func(t *testing.T) {
			launches := make(chan LaunchRequest, 1)
			ft := &fakeTrust{undecided: tc.undecided, undecidedErr: tc.undecidedErr, grantErr: tc.grantErr}
			h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), WithProjectTrust(ft.trust()), allowPeerStarts())
			dir := resolvedDir(t, h.cwd)
			got := dialTrustingPeer(t, h).request(Frame{Type: TypeStartInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd, Trust: tc.answer})
			if tc.code == "" {
				if got.Error != nil || got.Instance == nil {
					t.Fatalf("start = %+v (error %v), want a launch", got, got.Error)
				}
				<-launches
			} else {
				msg := tc.msg
				if tc.code == CodeTrustRequired {
					msg = dir + tc.msg
				}
				wantMessage(t, got, "start", tc.code, msg)
				noneWithin(t, launches, "launch")
			}
			checked, granted := ft.calls()
			if !slices.Equal(checked, []string{dir}) {
				t.Fatalf("trust checked for %q, want %q", checked, dir)
			}
			if len(granted) != tc.grants || (tc.grants > 0 && granted[0] != dir) {
				t.Fatalf("trust granted for %q, want %d grants for %q", granted, tc.grants, dir)
			}
		})
	}
}

func TestPeerTrustRefusalLeavesNoReceipt(t *testing.T) {
	h := newRecoverableHarness(t)
	ft := &fakeTrust{undecided: true}
	h.run(WithIsolatedInstances(), WithProjectTrust(ft.trust()), allowPeerStarts())
	p := dialTrustingPeer(t, &harness{t: t, path: h.path})
	start := Frame{Type: TypeStartInstance, ID: "start", RequestID: launchIDAt(time.Now().Add(time.Second)), CWD: h.cwd}
	wantError(t, p.request(start), "start", CodeTrustRequired)
	noneWithin(t, h.launches, "launch")

	start.Trust = TrustYes
	got := p.request(start)
	if got.Error != nil || got.Instance == nil || got.RequestID != start.RequestID {
		t.Fatalf("start with trust = %+v (error %v)", got, got.Error)
	}
	if req := <-h.launches; req.LaunchRequestID != start.RequestID || req.Unsafe {
		t.Fatalf("launch = %+v, want %s in the sandbox", req, start.RequestID)
	}
	if _, granted := ft.calls(); !slices.Equal(granted, []string{resolvedDir(t, h.cwd)}) {
		t.Fatalf("trust granted for %q, want once for the project", granted)
	}
}

func TestPeerThatCantAnswerTrustIsNeverAsked(t *testing.T) {
	launches := make(chan LaunchRequest, 2)
	ft := &fakeTrust{undecided: true}
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), WithProjectTrust(ft.trust()), allowPeerStarts())
	older := dialPeer(t, h)
	for _, f := range []Frame{
		{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd},
		{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: uuid.NewString()},
	} {
		if got := older.request(f); got.Error != nil || got.Instance == nil {
			t.Fatalf("%s from a peer that can't answer trust = %+v (error %v), want a launch", f.ID, got, got.Error)
		}
		<-launches
	}
	if _, granted := ft.calls(); len(granted) != 0 {
		t.Fatalf("trust granted for %q, want none", granted)
	}

	current := dialTrustingPeer(t, h)
	wantError(t, current.request(Frame{Type: TypeStartInstance, ID: "asked", RequestID: newLaunchID(), CWD: h.cwd}), "asked", CodeTrustRequired)
	noneWithin(t, launches, "launch")
}

func TestLocalStartSkipsProjectTrust(t *testing.T) {
	ft := &fakeTrust{undecided: true}
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithProjectTrust(ft.trust()))
	c, _ := h.client()
	h.start(c, "start")
	if checked, granted := ft.calls(); len(checked)+len(granted) != 0 {
		t.Fatalf("local start checked trust for %q and granted it for %q", checked, granted)
	}
	const local = "no_sync and trust are only for a start on another node"
	for _, f := range []Frame{
		{Type: TypeStartInstance, ID: "no-sync", RequestID: newLaunchID(), CWD: h.cwd, NoSync: true},
		{Type: TypeStartInstance, ID: "trust", RequestID: newLaunchID(), CWD: h.cwd, Trust: TrustYes},
	} {
		wantMessage(t, request(t, c, f), f.ID, CodeInvalidFrame, local)
	}
}

func allowPeerStarts() RecoverableOption {
	return WithPeerStarts(func(context.Context, PeerStart) error { return nil })
}

// startCheck records the peer starts a coordinator asks about and answers
// each with err.
type startCheck struct {
	mu     sync.Mutex
	err    error
	starts []PeerStart
}

func (s *startCheck) check(_ context.Context, start PeerStart) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts = append(s.starts, start)
	return s.err
}

func (s *startCheck) answer(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *startCheck) seen() []PeerStart {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.starts)
}

func TestPeerStartAsksTheCheck(t *testing.T) {
	launches := make(chan LaunchRequest, 2)
	ft := &fakeTrust{undecided: true}
	sc := &startCheck{}
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), WithProjectTrust(ft.trust()), WithPeerStarts(sc.check))
	dir := resolvedDir(t, h.cwd)

	got := dialTrustingPeer(t, h).request(Frame{Type: TypeStartInstance, ID: "trusted", RequestID: newLaunchID(), CWD: h.cwd, Trust: TrustYes})
	if got.Error != nil || got.Instance == nil {
		t.Fatalf("start = %+v (error %v), want a launch", got, got.Error)
	}
	<-launches
	if _, granted := ft.calls(); !slices.Equal(granted, []string{dir}) {
		t.Fatalf("trust granted for %q, want once for %q", granted, dir)
	}

	// A peer that can't answer trust_required is settled as declining it.
	got = dialPeer(t, h).request(Frame{Type: TypeStartInstance, ID: "older", RequestID: newLaunchID(), CWD: h.cwd})
	if got.Error != nil || got.Instance == nil {
		t.Fatalf("start = %+v (error %v), want a launch", got, got.Error)
	}
	<-launches

	want := []PeerStart{{Directory: dir, Trust: TrustYes}, {Directory: dir, Trust: TrustNo}}
	if seen := sc.seen(); !slices.Equal(seen, want) {
		t.Fatalf("check saw %+v, want %+v", seen, want)
	}
}

func TestPeerStartRefusedByTheCheckRecordsNothing(t *testing.T) {
	h := newRecoverableHarness(t)
	ft := &fakeTrust{undecided: true}
	sc := &startCheck{err: errors.New("not a project synced here")}
	c := h.run(WithIsolatedInstances(), WithProjectTrust(ft.trust()), WithPeerStarts(sc.check))
	p := dialTrustingPeer(t, &harness{t: t, path: h.path})
	dir := resolvedDir(t, h.cwd)

	start := Frame{Type: TypeStartInstance, ID: "start", RequestID: launchIDAt(time.Now().Add(time.Second)), CWD: h.cwd, Trust: TrustYes}
	wantMessage(t, p.request(start), "start", CodeUnauthorized, "not a project synced here")
	noneWithin(t, h.launches, "launch")
	if checked, granted := ft.calls(); len(checked)+len(granted) != 0 {
		t.Fatalf("refused start checked trust for %q and granted it for %q", checked, granted)
	}

	local := request(t, c, Frame{Type: TypeStartInstance, ID: "local", RequestID: launchIDAt(time.Now().Add(time.Second)), CWD: h.cwd})
	if local.Error != nil || local.Instance == nil {
		t.Fatalf("local start = %+v (error %v), want a launch", local, local.Error)
	}
	<-h.launches
	if seen := sc.seen(); len(seen) != 1 {
		t.Fatalf("check saw %+v, want only the peer's start", seen)
	}

	sc.answer(nil)
	start.ID = "again"
	got := p.request(start)
	if got.Error != nil || got.Instance == nil || got.RequestID != start.RequestID {
		t.Fatalf("start after the check allows it = %+v (error %v)", got, got.Error)
	}
	if req := <-h.launches; req.LaunchRequestID != start.RequestID || req.Unsafe {
		t.Fatalf("launch = %+v, want %s in the sandbox", req, start.RequestID)
	}
	if _, granted := ft.calls(); !slices.Equal(granted, []string{dir}) {
		t.Fatalf("trust granted for %q, want once for %q", granted, dir)
	}
	want := PeerStart{Directory: dir, Trust: TrustYes}
	if seen := sc.seen(); !slices.Equal(seen, []PeerStart{want, want}) {
		t.Fatalf("check saw %+v, want the peer's start twice", seen)
	}
}

func TestPeerStartCheckErrorReachesThePeer(t *testing.T) {
	launches := make(chan LaunchRequest, 1)
	sc := &startCheck{err: fmt.Errorf("check: %w", &Error{Code: CodeConflict, Message: "another project owns this directory"})}
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), WithPeerStarts(sc.check))
	session := uuid.NewString()
	got := dialPeer(t, h).request(Frame{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session})
	wantMessage(t, got, "resume", CodeConflict, "another project owns this directory")
	noneWithin(t, launches, "launch")
	want := []PeerStart{{Directory: resolvedDir(t, h.cwd), SessionID: session, Trust: TrustNo}}
	if seen := sc.seen(); !slices.Equal(seen, want) {
		t.Fatalf("check saw %+v, want %+v", seen, want)
	}
}

func TestPeerStartWithoutACheck(t *testing.T) {
	launches := make(chan LaunchRequest, 1)
	ft := &fakeTrust{}
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), WithProjectTrust(ft.trust()))
	const refusal = "this node doesn't start instances for other machines"
	for _, p := range []*peerConn{dialTrustingPeer(t, h), dialPeer(t, h)} {
		for _, f := range []Frame{
			{Type: TypeStartInstance, ID: "new", RequestID: newLaunchID(), CWD: h.cwd},
			{Type: TypeStartInstance, ID: "new-trusted", RequestID: newLaunchID(), CWD: h.cwd, Trust: TrustYes},
			{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: uuid.NewString()},
			{Type: TypeStartInstance, ID: "resume-trusted", RequestID: newLaunchID(), CWD: h.cwd, SessionID: uuid.NewString(), Trust: TrustYes},
		} {
			wantMessage(t, p.request(f), f.ID, CodeUnauthorized, refusal)
		}
	}
	noneWithin(t, launches, "launch")
	if checked, granted := ft.calls(); len(checked)+len(granted) != 0 {
		t.Fatalf("refused starts checked trust for %q and granted it for %q", checked, granted)
	}

	c, _ := h.client()
	h.start(c, "local")
	<-launches
	session := uuid.NewString()
	got := request(t, c, Frame{Type: TypeStartInstance, ID: "local-resume", RequestID: newLaunchID(), CWD: h.cwd, SessionID: session})
	if got.Error != nil || got.Instance == nil || got.Instance.SessionID != session {
		t.Fatalf("local resume = %+v (error %v), want a launch", got, got.Error)
	}
	if req := <-launches; req.SessionID != session {
		t.Fatalf("launch = %+v, want session %s", req, session)
	}
}

// shutdownTarget returns the session a routed shutdown command expects, or
// "" for a plain shutdown. It fails on any other frame.
func shutdownTarget(t *testing.T, f Frame) string {
	t.Helper()
	var cmd struct {
		Type string `json:"type"`
		Args struct {
			ExpectedSessionID string `json:"expected_session_id"`
		} `json:"args"`
	}
	if f.Type != TypeCommand || json.Unmarshal(f.Command, &cmd) != nil || cmd.Type != "shutdown" {
		t.Fatalf("worker got %+v, want a shutdown", f)
	}
	return cmd.Args.ExpectedSessionID
}

// wantNoCommand fails unless the worker's next frame is the reply to a
// probe, so nothing was routed to it before.
func wantNoCommand(t *testing.T, w *fakeWorker, inst Instance) {
	t.Helper()
	probe := inst
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "probe", Instance: &probe})
	if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "probe" {
		t.Fatalf("worker got %+v, want only the probe reply", f)
	}
}

func TestPeerStopForRestartAsksTheCheck(t *testing.T) {
	sc := &startCheck{err: errors.New("not a project synced here")}
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithPeerStarts(sc.check))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)

	restart := Frame{Type: TypeStopInstance, ID: "refused", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true}
	wantMessage(t, p.request(restart), "refused", CodeUnauthorized, "not a project synced here")
	wantNoCommand(t, w, inst)
	list := request(t, c, Frame{Type: TypeListInstances, ID: "list"})
	if !slices.ContainsFunc(list.Instances, func(in Instance) bool { return in.ID == inst.ID && in.LinkState == LinkConnected }) {
		t.Fatalf("instances after a refused restart = %+v, want %s still connected", list.Instances, inst.ID)
	}
	want := PeerStart{Directory: inst.CWD, SessionID: inst.SessionID}
	if seen := sc.seen(); !slices.Equal(seen, []PeerStart{want}) {
		t.Fatalf("check saw %+v, want %+v", seen, want)
	}

	sc.answer(nil)
	restart.ID = "allowed"
	p.send(restart)
	stop := nextCommand(t, w)
	if session := shutdownTarget(t, stop); session != inst.SessionID {
		t.Fatalf("shutdown expects session %q, want %q", session, inst.SessionID)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if f := p.next(); f.ID != "allowed" || f.Error != nil {
		t.Fatalf("allowed restart = %+v (error %v)", f, f.Error)
	}
	if seen := sc.seen(); !slices.Equal(seen, []PeerStart{want, want}) {
		t.Fatalf("check saw %+v, want the restart twice", seen)
	}
}

func TestPeerStopForRestartWithoutACheck(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances())
	c, _ := h.client()
	inst, w := h.start(c, "start")
	restart := Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true}
	wantMessage(t, dialPeer(t, h).request(restart), "restart", CodeUnauthorized, "this node doesn't start instances for other machines")
	wantNoCommand(t, w, inst)
}

func TestStopsThatNeverAskThePeerStartCheck(t *testing.T) {
	sc := &startCheck{err: errors.New("refused")}
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithPeerStarts(sc.check))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	mustSend(t, c, Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true})
	stop := nextCommand(t, w)
	if session := shutdownTarget(t, stop); session != inst.SessionID {
		t.Fatalf("local restart expects session %q, want %q", session, inst.SessionID)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if f := readFrame(t, c); f.ID != "restart" || f.Error != nil {
		t.Fatalf("local restart = %+v (error %v)", f, f.Error)
	}

	other, ow := h.start(c, "other")
	p := dialPeer(t, h)
	p.send(Frame{Type: TypeStopInstance, ID: "stop", InstanceID: other.ID})
	stop = nextCommand(t, ow)
	if session := shutdownTarget(t, stop); session != "" {
		t.Fatalf("plain stop expects session %q, want none", session)
	}
	mustSend(t, ow.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if f := p.next(); f.ID != "stop" || f.Error != nil {
		t.Fatalf("peer stop = %+v (error %v)", f, f.Error)
	}
	if seen := sc.seen(); len(seen) != 0 {
		t.Fatalf("check saw %+v, want nothing", seen)
	}
}

func TestPeerStopForRestartCheckRunsOffTheLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithPeerStarts(func(ctx context.Context, _ PeerStart) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)
	p.send(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true})
	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("check was never asked")
	}

	if list := request(t, c, Frame{Type: TypeListInstances, ID: "list"}); list.ID != "list" || list.Error != nil {
		t.Fatalf("list while the check blocks = %+v (error %v)", list, list.Error)
	}
	if list := p.request(Frame{Type: TypeListInstances, ID: "peer-list"}); list.ID != "peer-list" || list.Error != nil {
		t.Fatalf("peer list while the check blocks = %+v (error %v)", list, list.Error)
	}
	close(release)
	stop := nextCommand(t, w)
	if session := shutdownTarget(t, stop); session != inst.SessionID {
		t.Fatalf("shutdown expects session %q, want %q", session, inst.SessionID)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if f := p.next(); f.ID != "restart" || f.Error != nil {
		t.Fatalf("restart = %+v (error %v)", f, f.Error)
	}
}

func TestPeerStartCheckRunsOffTheLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithPeerStarts(func(ctx context.Context, _ PeerStart) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	p := dialPeer(t, h)
	p.send(Frame{Type: TypeStartInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd})
	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("check was never asked")
	}

	c, _ := h.client()
	if list := request(t, c, Frame{Type: TypeListInstances, ID: "list"}); list.ID != "list" || list.Error != nil {
		t.Fatalf("list while the check blocks = %+v (error %v)", list, list.Error)
	}
	close(release)
	if got := p.next(); got.ID != "start" || got.Error != nil || got.Instance == nil {
		t.Fatalf("start = %+v (error %v), want a launch", got, got.Error)
	}
}

func TestLaunchRequestSaysWhetherAPeerAskedForIt(t *testing.T) {
	launches := make(chan LaunchRequest, 2)
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), allowPeerStarts())
	if got := dialPeer(t, h).request(Frame{Type: TypeStartInstance, ID: "peer", RequestID: newLaunchID(), CWD: h.cwd}); got.Error != nil || got.Instance == nil {
		t.Fatalf("peer start = %+v (error %v), want a launch", got, got.Error)
	}
	if req := <-launches; !req.Linked {
		t.Fatalf("peer's launch = %+v, want it marked linked", req)
	}
	c, _ := h.client()
	if got := request(t, c, Frame{Type: TypeStartInstance, ID: "local", RequestID: newLaunchID(), CWD: h.cwd}); got.Error != nil || got.Instance == nil {
		t.Fatalf("local start = %+v (error %v), want a launch", got, got.Error)
	}
	if req := <-launches; req.Linked {
		t.Fatalf("local launch = %+v, want it not marked linked", req)
	}
}

// awaitSignal fails unless ch delivers within testTimeout.
func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testTimeout):
		t.Fatal(what)
	}
}

func TestPeerStopForRestartEndsWhenThePeerLeaves(t *testing.T) {
	entered := make(chan struct{}, 1)
	ended := make(chan struct{}, 1)
	release := make(chan struct{})
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithPeerStarts(func(ctx context.Context, _ PeerStart) error {
		entered <- struct{}{}
		<-ctx.Done()
		ended <- struct{}{}
		<-release
		return nil
	}))
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)
	p.send(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true})
	awaitSignal(t, entered, "check was never asked")

	if err := p.link.Close(); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, ended, "the check's context outlived the peer")
	unblock()
	wantNoCommand(t, w, inst)
	for f := range p.frames {
		t.Fatalf("departed peer got %+v", f)
	}
}

func TestPeerStopForRestartAfterTheWorkerSwitchedSessions(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithPeerStarts(func(ctx context.Context, _ PeerStart) error {
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)
	p.send(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true})
	awaitSignal(t, entered, "check was never asked")

	switched := inst
	switched.SessionID = uuid.NewString()
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "switch", Instance: &switched})
	if f := nextCommand(t, w); f.Type != TypeResponse || f.ID != "switch" || f.Error != nil {
		t.Fatalf("worker got %+v, want the reply to its session switch", f)
	}
	close(release)
	wantMessage(t, p.next(), "restart", CodeConflict, "instance switched sessions; select it again")
	wantNoCommand(t, w, switched)
}

func TestPeerStopForRestartIsAuthorizedAgainAfterTheCheck(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var co *coordinator
	capture := func(c *coordinator) { co = c }
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), capture, WithPeerStarts(func(ctx context.Context, _ PeerStart) error {
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)
	p.send(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true})
	awaitSignal(t, entered, "check was never asked")

	// What the request was authorized against stops holding while the check
	// runs off the lock.
	co.mu.Lock()
	co.workers[inst.ID].instance.Unsafe = true
	co.mu.Unlock()
	close(release)

	wantMessage(t, p.next(), "restart", CodeUnavailable, "the instance changed while its restart was checked; try again")
	wantNoCommand(t, w, inst)
}

func TestShutdownDoesNotWaitForAStuckPeerStopCheck(t *testing.T) {
	entered := make(chan struct{}, 1)
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	h := &harness{t: t, path: filepath.Join(socketDir(t), "c.sock"), workers: make(chan *fakeWorker, 8), cwd: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	check := func(context.Context, PeerStart) error {
		entered <- struct{}{}
		<-stuck
		return nil
	}
	go func() {
		done <- runWithReceipts(ctx, h.path, h.spawnWorker(), launchTimeout, "", WithIsolatedInstances(), WithPeerStarts(check))
	}()
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)
	p.send(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true})
	awaitSignal(t, entered, "check was never asked")

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("shutdown waited for the check")
	}
	for f := range w.frames {
		if f.Type == TypeCommand {
			t.Fatalf("worker got %+v during shutdown", f)
		}
	}
}

func TestPeerChecksRefusedWhileEveryDirectoryReadIsTaken(t *testing.T) {
	entered := make(chan struct{}, maxDirectoryReads)
	release := make(chan struct{})
	launches := make(chan LaunchRequest, 2)
	h := startCoordinator(t, recordLaunches(launches), launchTimeout, WithIsolatedInstances(), allowPeerStarts(), WithSessionList(func(ctx context.Context, _ string) ([]SessionSummary, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, nil
	}))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	<-launches
	readers := make([]*Link, maxDirectoryReads)
	for i := range readers {
		readers[i], _ = h.client()
		mustSend(t, readers[i], Frame{Type: TypeListSessions, ID: "slow", CWD: h.cwd})
		awaitSignal(t, entered, fmt.Sprintf("lookup %d didn't start", i))
	}

	p := dialPeer(t, h)
	const full = "too many directory checks"
	wantMessage(t, p.request(Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true}), "restart", CodeLimitExceeded, full)
	wantMessage(t, p.request(Frame{Type: TypeStartInstance, ID: "start", RequestID: newLaunchID(), CWD: h.cwd}), "start", CodeLimitExceeded, full)
	noneWithin(t, launches, "launch")
	wantNoCommand(t, w, inst)
	list := request(t, c, Frame{Type: TypeListInstances, ID: "list"})
	if !slices.ContainsFunc(list.Instances, func(in Instance) bool { return in.ID == inst.ID && in.LinkState == LinkConnected }) {
		t.Fatalf("instances after the refusals = %+v, want %s still connected", list.Instances, inst.ID)
	}

	close(release)
	for i, l := range readers {
		if got := readFrame(t, l); got.ID != "slow" || got.Error != nil {
			t.Fatalf("lookup %d = %+v (error %v)", i, got, got.Error)
		}
	}
}

func TestPeerStopForRestartRefusesADuplicateWhilePending(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances(), WithPeerStarts(func(ctx context.Context, _ PeerStart) error {
		entered <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)
	restart := Frame{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true}
	p.send(restart)
	awaitSignal(t, entered, "check was never asked")

	wantMessage(t, p.request(restart), "restart", CodeDuplicateID, "request id already in flight")
	close(release)
	stop := nextCommand(t, w)
	if session := shutdownTarget(t, stop); session != inst.SessionID {
		t.Fatalf("shutdown expects session %q, want %q", session, inst.SessionID)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if f := p.next(); f.ID != "restart" || f.Error != nil {
		t.Fatalf("restart = %+v (error %v)", f, f.Error)
	}
	if n := len(entered); n != 0 {
		t.Fatalf("the duplicate asked the check %d times", n)
	}
}

func TestPeerCommandOutcomeUnknownAfterWorkerLinkLoss(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, WithIsolatedInstances())
	c, _ := h.client()
	inst, w := h.start(c, "start")
	p := dialPeer(t, h)
	requestID := uuid.NewString()
	p.send(Frame{Type: TypeCommand, ID: "prompt", RequestID: requestID, InstanceID: inst.ID, Command: json.RawMessage(`{"type":"prompt"}`)})
	if routed := nextCommand(t, w); routed.Type != TypeCommand || routed.RequestID != requestID {
		t.Fatalf("routed command = %+v", routed)
	}
	if err := w.link.Close(); err != nil {
		t.Fatal(err)
	}
	resp := p.next()
	wantError(t, resp, "prompt", CodeOutcomeUnknown)
	if resp.RequestID != requestID || resp.InstanceID != inst.ID {
		t.Fatalf("outcome unknown reply = %+v", resp)
	}
}

// nextCommand skips heartbeats.
func nextCommand(t *testing.T, w *fakeWorker) Frame {
	t.Helper()
	for {
		if f := w.next(t); f.Type != TypePing {
			return f
		}
	}
}
