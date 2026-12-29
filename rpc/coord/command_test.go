//go:build unix

package coord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// quietPeriod is how long a test waits to show that nothing arrives.
const quietPeriod = 50 * time.Millisecond

// fakeCall is one call of the fake node command function. The test ends it
// with finish, or the call ends with its context.
type fakeCall struct {
	ctx    context.Context
	cmd    NodeCommand
	stdout io.Writer
	stderr io.Writer
	done   chan fakeResult
}

type fakeResult struct {
	code int
	err  error
}

func (c *fakeCall) finish(code int, err error) {
	c.done <- fakeResult{code, err}
}

// fakeCommands hands each call to calls and waits for the test to finish it.
// When its context ends first it returns as a command a signal ended.
func fakeCommands(calls chan<- *fakeCall) NodeCommandFunc {
	return func(ctx context.Context, cmd NodeCommand, stdout, stderr io.Writer) (int, error) {
		call := &fakeCall{ctx: ctx, cmd: cmd, stdout: stdout, stderr: stderr, done: make(chan fakeResult, 1)}
		select {
		case calls <- call:
		case <-ctx.Done():
			return -1, nil
		}
		select {
		case r := <-call.done:
			return r.code, r.err
		case <-ctx.Done():
			return -1, nil
		}
	}
}

// grantLease grants every lease at once.
func grantLease(context.Context, NodeCommand) (NodeLease, error) {
	return NodeLease{}, nil
}

// leaseUnder grants every lease at once with root as its Root, recording
// each lease and release in events.
func leaseUnder(root string, events *leaseLog) NodeLeaseFunc {
	return func(context.Context, NodeCommand) (NodeLease, error) {
		events.add("lease")
		return NodeLease{Root: root, Release: func() { events.add("release") }}, nil
	}
}

// startNode runs a coordinator that runs commands for peers.
func startNode(t *testing.T) (*harness, chan *fakeCall) {
	t.Helper()
	calls := make(chan *fakeCall, 16)
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(grantLease, fakeCommands(calls)))
	return h, calls
}

// leaseLog records, in order, a node's lease calls, command function calls
// and releases.
type leaseLog struct {
	mu     sync.Mutex
	events []string
}

func (l *leaseLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *leaseLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// lease returns a lease function that records each call, waits for gate
// when it is set, and then refuses with refuse or grants a release that
// records itself.
func (l *leaseLog) lease(gate <-chan struct{}, refuse error) NodeLeaseFunc {
	return func(ctx context.Context, _ NodeCommand) (NodeLease, error) {
		l.add("lease")
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return NodeLease{}, context.Cause(ctx)
			}
		}
		if refuse != nil {
			return NodeLease{}, refuse
		}
		return NodeLease{Release: func() { l.add("release") }}, nil
	}
}

// wait polls l until it holds exactly want.
func (l *leaseLog) wait(t *testing.T, want ...string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for !slices.Equal(l.all(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("events = %q, want %q", l.all(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// startLeasedNode is startNode with lease, recording each call of the
// command function in events.
func startLeasedNode(t *testing.T, events *leaseLog, lease NodeLeaseFunc) (*harness, chan *fakeCall) {
	t.Helper()
	calls := make(chan *fakeCall, 16)
	run := fakeCommands(calls)
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(lease,
		func(ctx context.Context, cmd NodeCommand, stdout, stderr io.Writer) (int, error) {
			events.add("run")
			return run(ctx, cmd, stdout, stderr)
		}))
	return h, calls
}

func nextFakeCall(t *testing.T, calls <-chan *fakeCall) *fakeCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(testTimeout):
		t.Fatal("command function was not called")
		return nil
	}
}

func noFakeCalls(t *testing.T, calls <-chan *fakeCall) {
	t.Helper()
	select {
	case call := <-calls:
		t.Fatalf("command function called with %+v", call.cmd)
	default:
	}
}

func commandFrame(id, dir, command string) Frame {
	return Frame{Type: TypeRunCommand, ID: id, CWD: dir, Run: &CommandRun{Command: command}}
}

// peerConn is a peer's connection to the node. It counts pings, answers
// them once pong is set, and hands every other frame to frames.
type peerConn struct {
	t      *testing.T
	link   *Link
	frames chan Frame
	pings  atomic.Int32
	pong   atomic.Bool
}

func dialPeer(t *testing.T, h *harness) *peerConn {
	t.Helper()
	link, _ := h.dial(RolePeer)
	p := &peerConn{t: t, link: link, frames: make(chan Frame, 1024)}
	go p.read()
	return p
}

func (p *peerConn) read() {
	defer close(p.frames)
	for {
		f, err := p.link.Read()
		if err != nil {
			return
		}
		if f.Type == TypePing {
			p.pings.Add(1)
			if p.pong.Load() && p.link.Send(Frame{Type: TypePong}) != nil {
				return
			}
			continue
		}
		p.frames <- f
	}
}

func (p *peerConn) next() Frame {
	p.t.Helper()
	select {
	case f, ok := <-p.frames:
		if !ok {
			p.t.Fatal("peer link closed")
		}
		return f
	case <-time.After(testTimeout):
		p.t.Fatal("peer read timed out")
		return Frame{}
	}
}

func (p *peerConn) send(f Frame) {
	p.t.Helper()
	mustSend(p.t, p.link, f)
}

func (p *peerConn) request(f Frame) Frame {
	p.t.Helper()
	p.send(f)
	return p.next()
}

func (p *peerConn) ack(id string, n int) {
	p.t.Helper()
	p.send(Frame{Type: TypeCommandAck, ID: id, Acked: n})
}

// quiet fails if a frame arrives within quietPeriod.
func (p *peerConn) quiet() {
	p.t.Helper()
	select {
	case f, ok := <-p.frames:
		if ok {
			p.t.Fatalf("unexpected frame %+v", f)
		}
	case <-time.After(quietPeriod):
	}
}

func (p *peerConn) nextUpdate(id string) CommandUpdate {
	p.t.Helper()
	f := p.next()
	if f.Type != TypeCommandUpdate || f.ID != id || f.Update == nil {
		p.t.Fatalf("frame = %+v (error %v), want an update for %q", f, f.Error, id)
	}
	return *f.Update
}

// start sends f, checks that the command reports running first, and returns
// the call it made. It leaves that first update unacknowledged.
func (p *peerConn) start(calls <-chan *fakeCall, f Frame) *fakeCall {
	p.t.Helper()
	p.send(f)
	if u := p.nextUpdate(f.ID); !reflect.DeepEqual(u, CommandUpdate{Stage: CommandRunning}) {
		p.t.Fatalf("first update = %+v, want stage %s", u, CommandRunning)
	}
	return nextFakeCall(p.t, calls)
}

// collect acknowledges each update for id as it arrives, until the response.
func (p *peerConn) collect(id string) ([]CommandUpdate, Frame) {
	p.t.Helper()
	var updates []CommandUpdate
	for {
		f := p.next()
		switch {
		case f.Type == TypeCommandUpdate && f.ID == id && f.Update != nil:
			updates = append(updates, *f.Update)
			p.ack(id, 1)
		case f.Type == TypeResponse && f.ID == id:
			return updates, f
		default:
			p.t.Fatalf("frame = %+v, want an update or the response for %q", f, id)
		}
	}
}

func wantOutcome(t *testing.T, f Frame, id string) *CommandOutcome {
	t.Helper()
	if f.Type != TypeResponse || f.ID != id || f.Error != nil || f.Outcome == nil {
		t.Fatalf("reply = %+v (error %v), want an outcome for %q", f, f.Error, id)
	}
	return f.Outcome
}

func joinOutput(updates []CommandUpdate, pick func(CommandUpdate) []byte) []byte {
	var out []byte
	for _, u := range updates {
		out = append(out, pick(u)...)
	}
	return out
}

func stdoutOf(u CommandUpdate) []byte { return u.Stdout }

func stderrOf(u CommandUpdate) []byte { return u.Stderr }

func mustWrite(t *testing.T, w io.Writer, data []byte) {
	t.Helper()
	if n, err := w.Write(data); err != nil || n != len(data) {
		t.Fatalf("write = %d, %v; want %d bytes", n, err, len(data))
	}
}

func waitContextDone(t *testing.T, ctx context.Context, what string) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(testTimeout):
		t.Fatalf("%s: context still live", what)
	}
}

func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func writeTree(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func shortenHeartbeat(t *testing.T) {
	t.Helper()
	interval, timeout := peerPingInterval, peerSilenceTimeout
	peerPingInterval, peerSilenceTimeout = 20*time.Millisecond, 60*time.Millisecond
	t.Cleanup(func() { peerPingInterval, peerSilenceTimeout = interval, timeout })
}

// fileUpdates groups result file data by path, in the order paths first
// appear, and counts each path's frames.
func fileUpdates(t *testing.T, updates []CommandUpdate) (order []string, data map[string][]byte, frames map[string]int) {
	t.Helper()
	data, frames = make(map[string][]byte), make(map[string]int)
	for _, u := range updates {
		if u.File == "" || len(u.Stdout) > 0 || len(u.Stderr) > 0 || u.Stage != "" {
			t.Fatalf("update = %+v, want only result file data", u)
		}
		if len(u.Data) > CommandChunkBytes {
			t.Fatalf("%s chunk is %d bytes, over %d", u.File, len(u.Data), CommandChunkBytes)
		}
		if _, seen := data[u.File]; !seen {
			order = append(order, u.File)
			data[u.File] = []byte{}
		}
		data[u.File] = append(data[u.File], u.Data...)
		frames[u.File]++
	}
	return order, data, frames
}

func TestNodeCommandsWelcome(t *testing.T) {
	plain := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}))
	_, plainClient := plain.client()
	if _, welcome := plain.dial(RolePeer); !slices.Equal(welcome.Operations, peerOperations(TypeListNodes)) {
		t.Fatalf("peer welcome without node commands = %q", welcome.Operations)
	}

	h, _ := startNode(t)
	if _, welcome := h.dial(RolePeer); !slices.Equal(welcome.Operations, peerOperations(TypeListNodes, TypeRunCommand)) {
		t.Fatalf("peer welcome with node commands = %q", welcome.Operations)
	}
	if _, welcome := h.client(); !slices.Equal(welcome.Operations, plainClient.Operations) {
		t.Fatalf("client welcome with node commands = %q, want %q", welcome.Operations, plainClient.Operations)
	}

	calls := make(chan *fakeCall, 1)
	unleased := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(nil, fakeCommands(calls)))
	if _, welcome := unleased.dial(RolePeer); !slices.Equal(welcome.Operations, peerOperations(TypeListNodes)) {
		t.Fatalf("peer welcome without a lease = %q", welcome.Operations)
	}
	wantMessage(t, dialPeer(t, unleased).request(commandFrame("r", unleased.cwd, "make")), "r", CodeUnavailable, "this node doesn't run remote commands")
	noFakeCalls(t, calls)
}

func TestPeerUnsafeCommands(t *testing.T) {
	leases := make(chan NodeCommand, 4)
	calls := make(chan *fakeCall, 4)
	lease := func(_ context.Context, cmd NodeCommand) (NodeLease, error) {
		leases <- cmd
		return NodeLease{}, nil
	}
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(lease, fakeCommands(calls)), WithIsolatedInstances(), allowPeerStarts())
	const refused = "this node doesn't run commands outside the sandbox for this machine"
	unsafe := commandFrame("unsafe", h.cwd, "make")
	unsafe.Run.Unsafe = true

	restricted := dialPeerHello(t, h, Frame{Role: RolePeer, Restricted: true})
	wantMessage(t, restricted.request(unsafe), "unsafe", CodeUnauthorized, refused)
	noneWithin(t, leases, "lease")
	noFakeCalls(t, calls)

	p := dialPeer(t, h)
	for _, tc := range []struct {
		f    Frame
		want NodeCommand
	}{
		{unsafe, NodeCommand{Directory: h.cwd, Command: "make", Unsafe: true}},
		{commandFrame("sandboxed", h.cwd, "make"), NodeCommand{Directory: h.cwd, Command: "make"}},
	} {
		call := p.start(calls, tc.f)
		select {
		case got := <-leases:
			if got != tc.want {
				t.Fatalf("%s: lease got %+v, want %+v", tc.f.ID, got, tc.want)
			}
		case <-time.After(testTimeout):
			t.Fatalf("%s: no lease", tc.f.ID)
		}
		if call.cmd != tc.want {
			t.Fatalf("%s: node ran %+v, want %+v", tc.f.ID, call.cmd, tc.want)
		}
		call.finish(0, nil)
		_, reply := p.collect(tc.f.ID)
		wantOutcome(t, reply, tc.f.ID)
	}

	plain, plainCalls := startNode(t)
	plainUnsafe := commandFrame("unsafe", plain.cwd, "make")
	plainUnsafe.Run.Unsafe = true
	wantMessage(t, dialPeer(t, plain).request(plainUnsafe), "unsafe", CodeUnauthorized, refused)
	noFakeCalls(t, plainCalls)
}

func TestNodeCommandsLeavePeersLimited(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	for _, typ := range []string{
		TypeSyncProject, TypeSessionDirectory, TypeLocateSession, TypeCommandUpdate, TypeResponse, TypePing, TypeRegister,
	} {
		id := "peer-" + typ
		wantError(t, p.request(Frame{Type: typ, ID: id}), id, CodeUnauthorized)
	}

	// None of these gets a reply, so the next frame answers list_nodes.
	p.send(Frame{Type: TypeCancelCommand, ID: "ghost"})
	p.send(Frame{Type: TypeCommandAck, ID: "ghost", Acked: 1})
	p.send(Frame{Type: TypePong})
	if got := p.request(Frame{Type: TypeListNodes, ID: "nodes"}); got.Type != TypeResponse || got.ID != "nodes" || got.Error != nil {
		t.Fatalf("peer got %+v (error %v), want the list_nodes reply", got, got.Error)
	}
	noFakeCalls(t, calls)
}

func TestNodeCommandRefusals(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	dir := h.cwd
	named := commandFrame("r", dir, "make")
	named.Node = "n64"
	const badDir = "clean absolute project directory required"
	for _, tc := range []struct {
		name string
		f    Frame
		code string
		msg  string
	}{
		{"missing id", commandFrame("", dir, "make"), CodeInvalidFrame, "id required"},
		{"missing run", Frame{Type: TypeRunCommand, ID: "r", CWD: dir}, CodeInvalidFrame, "command required"},
		{"empty command", commandFrame("r", dir, ""), CodeInvalidFrame, "command required"},
		{"blank command", commandFrame("r", dir, " \t\n"), CodeInvalidFrame, "command required"},
		{"node named", named, CodeInvalidFrame, "a node runs commands only for itself"},
		{"no directory", commandFrame("r", "", "make"), CodeInvalidFrame, badDir},
		{"relative directory", commandFrame("r", "work/a", "make"), CodeInvalidFrame, badDir},
		{"unclean directory", commandFrame("r", "/work/../work/a", "make"), CodeInvalidFrame, badDir},
		{"trailing slash", commandFrame("r", "/work/a/", "make"), CodeInvalidFrame, badDir},
	} {
		got := p.request(tc.f)
		if got.Type != TypeResponse || got.ID != tc.f.ID || got.Error == nil || got.Error.Code != tc.code || got.Error.Message != tc.msg {
			t.Fatalf("%s: reply = %+v (error %v), want %s %q", tc.name, got, got.Error, tc.code, tc.msg)
		}
	}
	noFakeCalls(t, calls)

	call := p.start(calls, commandFrame("a", dir, "sleep"))
	wantError(t, p.request(commandFrame("a", dir, "make")), "a", CodeDuplicateID)
	call.finish(0, nil)
	_, reply := p.collect("a")
	wantOutcome(t, reply, "a")
	noFakeCalls(t, calls)

	plain := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}))
	got := dialPeer(t, plain).request(commandFrame("r", dir, "make"))
	wantError(t, got, "r", CodeUnavailable)
	if got.Error.Message != "this node doesn't run remote commands" {
		t.Fatalf("message = %q", got.Error.Message)
	}
}

func TestNodeCommandStreamsOutputAndExitCode(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	call := p.start(calls, commandFrame("build", h.cwd, "make test"))
	if want := (NodeCommand{Directory: h.cwd, Command: "make test"}); call.cmd != want {
		t.Fatalf("command = %+v, want %+v", call.cmd, want)
	}
	mustWrite(t, call.stdout, []byte("out 1\n"))
	mustWrite(t, call.stderr, []byte("err 1\n"))
	mustWrite(t, call.stdout, []byte("out 2\n"))
	mustWrite(t, call.stderr, []byte("err 2\n"))
	call.finish(3, nil)

	updates, reply := p.collect("build")
	if got := string(joinOutput(updates, stdoutOf)); got != "out 1\nout 2\n" {
		t.Fatalf("stdout = %q", got)
	}
	if got := string(joinOutput(updates, stderrOf)); got != "err 1\nerr 2\n" {
		t.Fatalf("stderr = %q", got)
	}
	for _, u := range updates {
		if u.Stage != "" || u.File != "" || u.Data != nil {
			t.Fatalf("update = %+v, want only output", u)
		}
	}
	o := wantOutcome(t, reply, "build")
	if o.ExitCode != 3 || o.Interrupted != "" || o.DurationMS < 0 || o.Files != nil {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestNodeCommandPassesMerge(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	f := commandFrame("merged", h.cwd, "make test")
	f.Run.Merge = true
	call := p.start(calls, f)
	if want := (NodeCommand{Directory: h.cwd, Command: "make test", Merge: true}); call.cmd != want {
		t.Fatalf("command = %+v, want %+v", call.cmd, want)
	}
	call.finish(0, nil)
	_, reply := p.collect("merged")
	wantOutcome(t, reply, "merged")
}

func TestNodeCommandWindow(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	call := p.start(calls, commandFrame("w", h.cwd, "yes"))

	var want, got []byte
	for i := range CommandWindow - 1 {
		b := []byte{byte('a' + i)}
		mustWrite(t, call.stdout, b)
		want = append(want, b...)
	}
	for range CommandWindow - 1 {
		got = append(got, p.nextUpdate("w").Stdout...)
	}
	full := bytes.Repeat([]byte("y"), CommandChunkBytes)
	mustWrite(t, call.stdout, full)
	want = append(want, full...)
	p.quiet()

	blocked := make(chan error, 1)
	go func() {
		_, err := call.stdout.Write([]byte("z"))
		blocked <- err
	}()
	select {
	case err := <-blocked:
		t.Fatalf("write past a full chunk returned %v while the window was full", err)
	case <-time.After(quietPeriod):
	}
	want = append(want, 'z')

	p.ack("w", 1)
	if u := p.nextUpdate("w"); !bytes.Equal(u.Stdout, full) {
		t.Fatalf("after one acknowledgment got %d bytes, want the full chunk", len(u.Stdout))
	} else {
		got = append(got, u.Stdout...)
	}
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatalf("blocked write: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("write stayed blocked after an acknowledgment")
	}

	p.ack("w", CommandWindow)
	call.finish(0, nil)
	updates, reply := p.collect("w")
	got = append(got, joinOutput(updates, stdoutOf)...)
	if !bytes.Equal(got, want) {
		t.Fatalf("stdout = %d bytes, want %d in order", len(got), len(want))
	}
	wantOutcome(t, reply, "w")
}

func TestNodeCommandCoalescesOutput(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	call := p.start(calls, commandFrame("c", h.cwd, "yes"))
	for range CommandWindow - 1 {
		mustWrite(t, call.stdout, []byte("a"))
	}
	for range CommandWindow - 1 {
		p.nextUpdate("c")
	}
	for range 1000 {
		mustWrite(t, call.stdout, []byte("b"))
	}
	p.quiet()

	p.ack("c", CommandWindow)
	call.finish(0, nil)
	updates, reply := p.collect("c")
	if len(updates) != 1 {
		t.Fatalf("1000 writes arrived in %d frames, want 1", len(updates))
	}
	if got := joinOutput(updates, stdoutOf); !bytes.Equal(got, bytes.Repeat([]byte("b"), 1000)) {
		t.Fatalf("coalesced output = %q", got)
	}
	wantOutcome(t, reply, "c")
}

func TestNodeCommandSplitsLargeWrite(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	call := p.start(calls, commandFrame("big", h.cwd, "cat"))
	data := patterned(3*CommandChunkBytes + 100)
	mustWrite(t, call.stderr, data)
	call.finish(0, nil)

	updates, reply := p.collect("big")
	if len(updates) != 4 {
		t.Fatalf("got %d frames, want 4", len(updates))
	}
	for _, u := range updates {
		if len(u.Stderr) > CommandChunkBytes {
			t.Fatalf("frame carries %d bytes, over %d", len(u.Stderr), CommandChunkBytes)
		}
	}
	if got := joinOutput(updates, stderrOf); !bytes.Equal(got, data) {
		t.Fatalf("stderr = %d bytes, want %d intact", len(got), len(data))
	}
	wantOutcome(t, reply, "big")
}

func TestNodeCommandTimeout(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	f := commandFrame("slow", h.cwd, "sleep 10")
	f.Run.TimeoutMS = 50
	call := p.start(calls, f)
	waitContextDone(t, call.ctx, "timed-out command")
	if cause := context.Cause(call.ctx); !errors.Is(cause, errCommandTimeout) {
		t.Fatalf("cause = %v, want the timeout", cause)
	}
	_, reply := p.collect("slow")
	if o := wantOutcome(t, reply, "slow"); o.Interrupted != InterruptTimeout || o.ExitCode != -1 {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestNodeCommandCancel(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	call := p.start(calls, commandFrame("c", h.cwd, "sleep 10"))

	p.send(Frame{Type: TypeCancelCommand, ID: "ghost"})
	if got := p.request(Frame{Type: TypeListNodes, ID: "nodes"}); got.ID != "nodes" || got.Error != nil {
		t.Fatalf("peer got %+v (error %v), want the list_nodes reply", got, got.Error)
	}
	if err := call.ctx.Err(); err != nil {
		t.Fatalf("cancelling an unknown ID ended the command: %v", err)
	}

	p.send(Frame{Type: TypeCancelCommand, ID: "c"})
	waitContextDone(t, call.ctx, "cancelled command")
	if cause := context.Cause(call.ctx); !errors.Is(cause, errCommandCancelled) {
		t.Fatalf("cause = %v, want cancellation", cause)
	}
	_, reply := p.collect("c")
	if o := wantOutcome(t, reply, "c"); o.Interrupted != InterruptCancelled || o.ExitCode != -1 {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestNodeCommandEndsWithPeerConnection(t *testing.T) {
	h, calls := startNode(t)
	a := dialPeer(t, h)
	var running []*fakeCall
	for i := range MaxNodeCommands {
		running = append(running, a.start(calls, commandFrame(fmt.Sprintf("c%d", i), h.cwd, "sleep")))
	}
	b := dialPeer(t, h)
	wantError(t, b.request(commandFrame("late", h.cwd, "make")), "late", CodeLimitExceeded)

	if err := a.link.Close(); err != nil {
		t.Fatal(err)
	}
	for i, call := range running {
		waitContextDone(t, call.ctx, fmt.Sprintf("command %d", i))
		if _, err := call.stdout.Write([]byte("x")); err == nil {
			t.Fatalf("command %d: write succeeded after its peer left", i)
		}
	}

	// The slots free up once each command's goroutine cleans up.
	deadline := time.Now().Add(testTimeout)
	var id string
	for i := 0; ; i++ {
		id = fmt.Sprintf("retry-%d", i)
		b.send(commandFrame(id, h.cwd, "make"))
		f := b.next()
		if f.Type == TypeCommandUpdate && f.ID == id {
			break
		}
		wantError(t, f, id, CodeLimitExceeded)
		if time.Now().After(deadline) {
			t.Fatal("slots stayed taken after their peer left")
		}
		time.Sleep(time.Millisecond)
	}
	nextFakeCall(t, calls).finish(0, nil)
	_, reply := b.collect(id)
	wantOutcome(t, reply, id)
}

func TestNodeCommandHeartbeatKeepsAnsweringPeer(t *testing.T) {
	shortenHeartbeat(t)
	h, calls := startNode(t)
	p := dialPeer(t, h)
	p.pong.Store(true)
	call := p.start(calls, commandFrame("hb", h.cwd, "sleep"))

	time.Sleep(4 * peerSilenceTimeout)
	if err := call.ctx.Err(); err != nil {
		t.Fatalf("command ended although its peer answered pings: %v", err)
	}
	if p.pings.Load() == 0 {
		t.Fatal("no ping on a connection running a command")
	}
	call.finish(0, nil)
	_, reply := p.collect("hb")
	wantOutcome(t, reply, "hb")
}

func TestPeerHeartbeatKeepsIdlePeerThatAnswers(t *testing.T) {
	shortenHeartbeat(t)
	h, _ := startNode(t)
	p := dialPeer(t, h)
	p.pong.Store(true)
	time.Sleep(4 * peerSilenceTimeout)
	if p.pings.Load() == 0 {
		t.Fatal("no ping on an idle peer connection")
	}
	if got := p.request(Frame{Type: TypeListNodes, ID: "nodes"}); got.ID != "nodes" || got.Error != nil {
		t.Fatalf("peer got %+v (error %v), want the list_nodes reply", got, got.Error)
	}
}

func TestPeerHeartbeatDropsSilentIdlePeer(t *testing.T) {
	shortenHeartbeat(t)
	limit := maxPeerClients
	maxPeerClients = 1
	t.Cleanup(func() { maxPeerClients = limit })
	h, _ := startNode(t)
	p := dialPeer(t, h)
	select {
	case <-p.link.Done():
	case <-time.After(testTimeout):
		t.Fatal("a peer that sent nothing stayed connected")
	}
	if p.pings.Load() == 0 {
		t.Fatal("the silent peer was never pinged")
	}
	// The only peer slot is free again once the node drops the connection.
	deadline := time.Now().Add(testTimeout)
	for {
		link, _, err := Dial(t.Context(), h.path, Frame{Role: RolePeer})
		if err == nil {
			if err := link.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("peer slot stayed taken: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPeerHeartbeatCountsAnyFrame(t *testing.T) {
	shortenHeartbeat(t)
	h, _ := startNode(t)
	p := dialPeer(t, h)
	for i := range 4 * int(peerSilenceTimeout/peerPingInterval) {
		id := fmt.Sprintf("nodes-%d", i)
		if got := p.request(Frame{Type: TypeListNodes, ID: id}); got.ID != id || got.Error != nil {
			t.Fatalf("peer got %+v (error %v), want the list_nodes reply", got, got.Error)
		}
		time.Sleep(peerPingInterval)
	}
	if p.pings.Load() == 0 {
		t.Fatal("no ping on a peer connection")
	}
}

func TestNodeCommandHeartbeatDropsSilentPeer(t *testing.T) {
	shortenHeartbeat(t)
	h, calls := startNode(t)
	p := dialPeer(t, h)
	call := p.start(calls, commandFrame("hb", h.cwd, "sleep"))
	waitContextDone(t, call.ctx, "command of a silent peer")
}

func TestNodeCommandCeiling(t *testing.T) {
	h, calls := startNode(t)
	peers := []*peerConn{dialPeer(t, h), dialPeer(t, h)}
	var running []*fakeCall
	for i := range MaxNodeCommands {
		running = append(running, peers[i%2].start(calls, commandFrame(fmt.Sprintf("c%d", i), h.cwd, "sleep")))
	}
	got := peers[1].request(commandFrame("fifth", h.cwd, "make"))
	wantError(t, got, "fifth", CodeLimitExceeded)
	if got.Error.Message != "this node already runs 4 commands" {
		t.Fatalf("message = %q", got.Error.Message)
	}
	noFakeCalls(t, calls)

	running[0].finish(0, nil)
	_, reply := peers[0].collect("c0")
	wantOutcome(t, reply, "c0")
	fifth := peers[1].start(calls, commandFrame("fifth", h.cwd, "make"))
	fifth.finish(0, nil)
	_, reply = peers[1].collect("fifth")
	wantOutcome(t, reply, "fifth")

	for i, call := range running[1:] {
		id := fmt.Sprintf("c%d", i+1)
		call.finish(0, nil)
		_, reply := peers[(i+1)%2].collect(id)
		wantOutcome(t, reply, id)
	}
}

func TestNodeCommandFailures(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	for i, tc := range []struct {
		err  error
		code string
		msg  string
	}{
		{errors.New("sandbox is unusable"), CodeCommandFailed, "sandbox is unusable"},
		{fmt.Errorf("start: %w", &Error{Code: CodeUnavailable, Message: "bwrap is missing"}), CodeUnavailable, "bwrap is missing"},
		{errors.New(strings.Repeat("x", 2*maxTextBytes)), CodeCommandFailed, strings.Repeat("x", maxTextBytes)},
	} {
		id := fmt.Sprintf("f%d", i)
		call := p.start(calls, commandFrame(id, h.cwd, "make"))
		call.finish(0, tc.err)
		_, reply := p.collect(id)
		wantError(t, reply, id, tc.code)
		if reply.Error.Message != tc.msg || reply.Outcome != nil {
			t.Fatalf("reply = %+v (error %.80v), want only %.80q", reply, reply.Error, tc.msg)
		}
	}
}

func TestNodeCommandLeaseRefusalSendsNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal error
		code    string
		msg     string
	}{
		{"coded", &Error{Code: CodeUnauthorized, Message: "not a project this node synced"}, CodeUnauthorized, "not a project this node synced"},
		{"plain", errors.New("lease store is unreadable"), CodeCommandFailed, "lease store is unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events leaseLog
			h, calls := startLeasedNode(t, &events, events.lease(nil, tc.refusal))
			writeTree(t, h.cwd, map[string][]byte{"secret.txt": []byte("secret")})
			p := dialPeer(t, h)
			// A timeout that fires at once used to race the refusal and let
			// the result files through.
			const attempts = 20
			for i := range attempts {
				id := fmt.Sprintf("r%d", i)
				f := commandFrame(id, h.cwd, "cat secret.txt")
				f.Run.TimeoutMS = 1
				f.Run.Results = []string{"secret.txt"}
				p.send(f)
				updates, reply := p.collect(id)
				if len(updates) != 0 {
					t.Fatalf("attempt %d: updates = %+v, want none", i, updates)
				}
				wantMessage(t, reply, id, tc.code, tc.msg)
				if reply.Outcome != nil {
					t.Fatalf("attempt %d: reply = %+v, want only the refusal", i, reply)
				}
			}
			noFakeCalls(t, calls)
			if got, want := events.all(), slices.Repeat([]string{"lease"}, attempts); !slices.Equal(got, want) {
				t.Fatalf("events = %q, want only %d leases", got, attempts)
			}
		})
	}
}

func TestNodeCommandReleasesLeaseBeforeReply(t *testing.T) {
	want := []string{"lease", "run", "release"}
	for _, tc := range []struct {
		name      string
		timeoutMS int64
		end       func(p *peerConn, call *fakeCall, id string)
		check     func(t *testing.T, reply Frame, id string)
	}{
		{
			name: "success",
			end:  func(_ *peerConn, call *fakeCall, _ string) { call.finish(2, nil) },
			check: func(t *testing.T, reply Frame, id string) {
				t.Helper()
				if o := wantOutcome(t, reply, id); o.ExitCode != 2 || o.Interrupted != "" {
					t.Fatalf("outcome = %+v", o)
				}
			},
		},
		{
			name: "command error",
			end:  func(_ *peerConn, call *fakeCall, _ string) { call.finish(0, errors.New("sandbox is unusable")) },
			check: func(t *testing.T, reply Frame, id string) {
				t.Helper()
				wantMessage(t, reply, id, CodeCommandFailed, "sandbox is unusable")
			},
		},
		{
			name:      "timeout",
			timeoutMS: 20,
			end:       func(*peerConn, *fakeCall, string) {},
			check: func(t *testing.T, reply Frame, id string) {
				t.Helper()
				wantInterrupted(t, reply, id, InterruptTimeout)
			},
		},
		{
			name: "cancel",
			end:  func(p *peerConn, _ *fakeCall, id string) { p.send(Frame{Type: TypeCancelCommand, ID: id}) },
			check: func(t *testing.T, reply Frame, id string) {
				t.Helper()
				wantInterrupted(t, reply, id, InterruptCancelled)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events leaseLog
			h, calls := startLeasedNode(t, &events, events.lease(nil, nil))
			p := dialPeer(t, h)
			f := commandFrame("c", h.cwd, "make")
			f.Run.TimeoutMS = tc.timeoutMS
			call := p.start(calls, f)
			tc.end(p, call, "c")
			_, reply := p.collect("c")
			tc.check(t, reply, "c")
			// The release is recorded before the reply is queued, so a peer
			// that has the reply may sync at once.
			if got := events.all(); !slices.Equal(got, want) {
				t.Fatalf("events when the reply arrived = %q, want %q", got, want)
			}
		})
	}

	t.Run("peer disconnects", func(t *testing.T) {
		var events leaseLog
		h, calls := startLeasedNode(t, &events, events.lease(nil, nil))
		p := dialPeer(t, h)
		call := p.start(calls, commandFrame("c", h.cwd, "make"))
		if err := p.link.Close(); err != nil {
			t.Fatal(err)
		}
		waitContextDone(t, call.ctx, "command of a peer that left")
		events.wait(t, want...)
	})
}

func TestNodeCommandWaitsForLease(t *testing.T) {
	t.Run("without a timeout", func(t *testing.T) {
		var events leaseLog
		gate := make(chan struct{})
		h, calls := startLeasedNode(t, &events, events.lease(gate, nil))
		p := dialPeer(t, h)
		p.send(commandFrame("w", h.cwd, "make"))
		events.wait(t, "lease")
		p.quiet()
		noFakeCalls(t, calls)

		close(gate)
		if u := p.nextUpdate("w"); !reflect.DeepEqual(u, CommandUpdate{Stage: CommandRunning}) {
			t.Fatalf("first update = %+v, want stage %s", u, CommandRunning)
		}
		call := nextFakeCall(t, calls)
		call.finish(0, nil)
		_, reply := p.collect("w")
		if o := wantOutcome(t, reply, "w"); o.ExitCode != 0 || o.Interrupted != "" {
			t.Fatalf("outcome = %+v", o)
		}
		events.wait(t, "lease", "run", "release")
	})

	t.Run("past the timeout", func(t *testing.T) {
		var events leaseLog
		h, calls := startLeasedNode(t, &events, events.lease(make(chan struct{}), nil))
		p := dialPeer(t, h)
		f := commandFrame("w", h.cwd, "make")
		f.Run.TimeoutMS = 50
		p.send(f)
		updates, reply := p.collect("w")
		if len(updates) != 0 {
			t.Fatalf("updates = %+v, want none", updates)
		}
		wantInterrupted(t, reply, "w", InterruptTimeout)
		noFakeCalls(t, calls)
		if got := events.all(); !slices.Equal(got, []string{"lease"}) {
			t.Fatalf("events = %q, want only the lease", got)
		}
	})
}

func TestNodeCommandLeaseGrantedAfterTimeout(t *testing.T) {
	var events leaseLog
	// The lease ignores its context's end and is granted only afterwards.
	lease := func(ctx context.Context, _ NodeCommand) (NodeLease, error) {
		events.add("lease")
		<-ctx.Done()
		return NodeLease{Release: func() { events.add("release") }}, nil
	}
	h, calls := startLeasedNode(t, &events, lease)
	writeTree(t, h.cwd, map[string][]byte{"report.txt": []byte("done")})
	p := dialPeer(t, h)
	f := commandFrame("t", h.cwd, "make")
	f.Run.TimeoutMS = 20
	f.Run.Results = []string{"report.txt"}
	p.send(f)
	updates, reply := p.collect("t")
	if len(updates) != 0 {
		t.Fatalf("updates = %+v, want none", updates)
	}
	if o := wantInterrupted(t, reply, "t", InterruptTimeout); o.Files != nil {
		t.Fatalf("outcome = %+v, want no files", o)
	}
	noFakeCalls(t, calls)
	if got := events.all(); !slices.Equal(got, []string{"lease", "release"}) {
		t.Fatalf("events when the reply arrived = %q, want the lease released once", got)
	}
	p.quiet()
	if got := events.all(); !slices.Equal(got, []string{"lease", "release"}) {
		t.Fatalf("events = %q, want the lease released once", got)
	}
}

func TestNodeCommandCancelWhileWaitingForLease(t *testing.T) {
	var events leaseLog
	h, calls := startLeasedNode(t, &events, events.lease(make(chan struct{}), nil))
	p := dialPeer(t, h)
	p.send(commandFrame("c", h.cwd, "make"))
	events.wait(t, "lease")
	p.send(Frame{Type: TypeCancelCommand, ID: "c"})
	updates, reply := p.collect("c")
	if len(updates) != 0 {
		t.Fatalf("updates = %+v, want none", updates)
	}
	wantInterrupted(t, reply, "c", InterruptCancelled)
	noFakeCalls(t, calls)
	if got := events.all(); !slices.Equal(got, []string{"lease"}) {
		t.Fatalf("events = %q, want only the lease", got)
	}
}

func TestNodeCommandLogsFailureAfterInterruption(t *testing.T) {
	var logged logRecorder
	saved := commandLogf
	commandLogf = logged.logf
	t.Cleanup(func() { commandLogf = saved })
	var events leaseLog
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(events.lease(nil, nil),
		func(ctx context.Context, _ NodeCommand, _, _ io.Writer) (int, error) {
			<-ctx.Done()
			return -1, errors.New("process group still has members")
		}))
	writeTree(t, h.cwd, map[string][]byte{"report.txt": []byte("done")})
	p := dialPeer(t, h)
	f := commandFrame("t", h.cwd, "sleep 10")
	f.Run.TimeoutMS = 20
	f.Run.Results = []string{"report.txt"}
	p.send(f)
	updates, reply := p.collect("t")
	wantError(t, reply, "t", CodeCommandFailed)
	if !strings.Contains(reply.Error.Message, "process group still has members") || reply.Outcome != nil {
		t.Fatalf("reply = %+v (error %v), want only the function's error", reply, reply.Error)
	}
	for _, u := range updates {
		if u.File != "" {
			t.Fatalf("update = %+v, want no result file", u)
		}
	}
	if got := events.all(); !slices.Equal(got, []string{"lease", "release"}) {
		t.Fatalf("events when the reply arrived = %q, want the lease released", got)
	}
	lines := logged.all()
	if len(lines) != 1 || !strings.Contains(lines[0], h.cwd) || !strings.Contains(lines[0], "process group still has members") {
		t.Fatalf("log = %q, want one line naming %s and the error", lines, h.cwd)
	}
}

func TestNodeCommandEndAfterTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		// err is what the command function returns, with -1, once its
		// context has ended.
		err   error
		check func(t *testing.T, files []CommandUpdate, reply Frame)
	}{
		{
			name: "refused",
			err:  &Error{Code: CodeNotFound, Message: "no such directory"},
			check: func(t *testing.T, files []CommandUpdate, reply Frame) {
				t.Helper()
				wantMessage(t, reply, "t", CodeNotFound, "no such directory")
				if reply.Outcome != nil || len(files) != 0 {
					t.Fatalf("reply = %+v, file updates = %+v; want only the error", reply, files)
				}
			},
		},
		{
			name: "stopped",
			check: func(t *testing.T, files []CommandUpdate, reply Frame) {
				t.Helper()
				o := wantInterrupted(t, reply, "t", InterruptTimeout)
				if !reflect.DeepEqual(o.Files, []CommandFile{{Path: "report.txt", Size: 4}}) {
					t.Fatalf("files = %+v", o.Files)
				}
				if _, data, _ := fileUpdates(t, files); string(data["report.txt"]) != "done" {
					t.Fatalf("file data = %q", data)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged logRecorder
			saved := commandLogf
			commandLogf = logged.logf
			t.Cleanup(func() { commandLogf = saved })
			h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(grantLease,
				func(ctx context.Context, _ NodeCommand, _, _ io.Writer) (int, error) {
					<-ctx.Done()
					return -1, tc.err
				}))
			writeTree(t, h.cwd, map[string][]byte{"report.txt": []byte("done")})
			p := dialPeer(t, h)
			f := commandFrame("t", h.cwd, "make")
			f.Run.TimeoutMS = 20
			f.Run.Results = []string{"report.txt"}
			p.send(f)
			updates, reply := p.collect("t")
			if len(updates) == 0 || !reflect.DeepEqual(updates[0], CommandUpdate{Stage: CommandRunning}) {
				t.Fatalf("updates = %+v, want running first", updates)
			}
			tc.check(t, updates[1:], reply)
		})
	}
}

func TestNodeCommandResultFiles(t *testing.T) {
	limit := resultFileLimit
	resultFileLimit = 4 * CommandChunkBytes
	t.Cleanup(func() { resultFileLimit = limit })
	h, calls := startNode(t)
	dir := h.cwd
	big := patterned(3*CommandChunkBytes + 5)
	writeTree(t, dir, map[string][]byte{
		"out/small.txt": []byte("hello"),
		"empty.txt":     {},
		"big.bin":       big,
		"huge.bin":      make([]byte, 5*CommandChunkBytes),
	})
	outside := filepath.Join(t.TempDir(), "secret")
	writeTree(t, filepath.Dir(outside), map[string][]byte{"secret": []byte("secret")})
	escape, err := filepath.Rel(dir, outside)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		os.Mkdir(filepath.Join(dir, "sub"), 0o755),
		os.Symlink(filepath.Join("out", "small.txt"), filepath.Join(dir, "inside")),
		os.Symlink(escape, filepath.Join(dir, "escape")),
		unix.Mkfifo(filepath.Join(dir, "pipe"), 0o644),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	p := dialPeer(t, h)
	f := commandFrame("r", dir, "make")
	f.Run.Results = []string{"out/small.txt", "empty.txt", "big.bin", "missing.txt", "sub", "inside", "escape", "pipe", "huge.bin"}
	p.start(calls, f).finish(0, nil)
	updates, reply := p.collect("r")

	want := []CommandFile{
		{Path: "out/small.txt", Size: 5},
		{Path: "empty.txt"},
		{Path: "big.bin", Size: int64(len(big))},
		{Path: "missing.txt", Error: "not found"},
		{Path: "sub", Error: "not a regular file"},
		{Path: "inside", Error: "goes through a symbolic link"},
		{Path: "escape", Error: "goes through a symbolic link"},
		{Path: "pipe", Error: "not a regular file"},
		{Path: "huge.bin", Error: "is 160 KiB; one result file may be at most 128 KiB"},
	}
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, want) {
		t.Fatalf("files = %+v, want %+v", o.Files, want)
	}
	order, data, frames := fileUpdates(t, updates)
	if want := []string{"out/small.txt", "empty.txt", "big.bin"}; !slices.Equal(order, want) {
		t.Fatalf("files sent = %q, want %q", order, want)
	}
	if string(data["out/small.txt"]) != "hello" || !bytes.Equal(data["big.bin"], big) {
		t.Fatalf("file data = %q", data)
	}
	if len(data["empty.txt"]) != 0 || frames["empty.txt"] != 1 || frames["big.bin"] != 4 {
		t.Fatalf("frames per file = %v", frames)
	}
}

func TestNodeCommandResultFileThroughALinkIsRefused(t *testing.T) {
	h, calls := startNode(t)
	dir := h.cwd
	writeTree(t, dir, map[string][]byte{".git/config": []byte("[core]"), "plain/report.txt": []byte("ok")})
	if err := os.Symlink(".git", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}

	p := dialPeer(t, h)
	f := commandFrame("r", dir, "make")
	f.Run.Results = []string{"alias/config", "plain/report.txt"}
	p.start(calls, f).finish(0, nil)
	updates, reply := p.collect("r")
	want := []CommandFile{{Path: "alias/config", Error: "goes through a symbolic link"}, {Path: "plain/report.txt", Size: 2}}
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, want) {
		t.Fatalf("files = %+v, want %+v", o.Files, want)
	}
	if order, data, _ := fileUpdates(t, updates); !slices.Equal(order, []string{"plain/report.txt"}) || string(data["plain/report.txt"]) != "ok" {
		t.Fatalf("files sent = %q with %q, want only plain/report.txt", order, data)
	}
}

func TestNodeCommandResultTotalLimit(t *testing.T) {
	limit := resultTotalLimit
	resultTotalLimit = 10
	t.Cleanup(func() { resultTotalLimit = limit })
	h, calls := startNode(t)
	writeTree(t, h.cwd, map[string][]byte{"a.txt": []byte("123456"), "b.txt": []byte("abcdef"), "c.txt": []byte("xy")})

	p := dialPeer(t, h)
	f := commandFrame("r", h.cwd, "make")
	f.Run.Results = []string{"a.txt", "b.txt", "c.txt"}
	p.start(calls, f).finish(0, nil)
	updates, reply := p.collect("r")
	want := []CommandFile{
		{Path: "a.txt", Size: 6},
		{Path: "b.txt", Error: "would take this command's result files past 10 B"},
		{Path: "c.txt", Size: 2},
	}
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, want) {
		t.Fatalf("files = %+v, want %+v", o.Files, want)
	}
	if order, _, _ := fileUpdates(t, updates); !slices.Equal(order, []string{"a.txt", "c.txt"}) {
		t.Fatalf("files sent = %q", order)
	}
}

// wantDirectoryRefusal fails unless reply refuses the command because its
// directory couldn't be opened for its result files.
func wantDirectoryRefusal(t *testing.T, updates []CommandUpdate, reply Frame, id string) {
	t.Helper()
	if len(updates) != 0 {
		t.Fatalf("updates = %+v, want none", updates)
	}
	wantError(t, reply, id, CodeCommandFailed)
	if !strings.HasPrefix(reply.Error.Message, "couldn't open the command's directory for its result files: ") || reply.Outcome != nil {
		t.Fatalf("reply = %+v (error %v), want only the refusal", reply, reply.Error)
	}
}

func TestNodeCommandResultsWithoutProjectDirectory(t *testing.T) {
	var events leaseLog
	h, calls := startLeasedNode(t, &events, events.lease(nil, nil))
	p := dialPeer(t, h)
	f := commandFrame("r", filepath.Join(h.cwd, "gone"), "make")
	f.Run.Results = []string{"a.txt", "b.txt"}
	p.send(f)
	updates, reply := p.collect("r")
	wantDirectoryRefusal(t, updates, reply, "r")
	noFakeCalls(t, calls)
	if got := events.all(); !slices.Equal(got, []string{"lease", "release"}) {
		t.Fatalf("events when the reply arrived = %q, want the lease released", got)
	}
}

func TestNodeCommandReceivesTheLeaseRoot(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "project")
	writeTree(t, dir, map[string][]byte{"report.txt": []byte("done")})
	var events leaseLog
	calls := make(chan *fakeCall, 1)
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(leaseUnder(root, &events), fakeCommands(calls)))
	p := dialPeer(t, h)
	f := commandFrame("r", dir, "make")
	f.Run.Results = []string{"report.txt"}
	call := p.start(calls, f)
	if want := (NodeCommand{Directory: dir, Command: "make", Root: root}); call.cmd != want {
		t.Fatalf("command = %+v, want %+v", call.cmd, want)
	}
	call.finish(0, nil)
	updates, reply := p.collect("r")
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, []CommandFile{{Path: "report.txt", Size: 4}}) {
		t.Fatalf("files = %+v", o.Files)
	}
	if _, data, _ := fileUpdates(t, updates); string(data["report.txt"]) != "done" {
		t.Fatalf("file data = %q", data)
	}
	if got := events.all(); !slices.Equal(got, []string{"lease", "release"}) {
		t.Fatalf("events when the reply arrived = %q, want the lease released", got)
	}
}

func TestNodeCommandResultsComeFromWhereItRan(t *testing.T) {
	base := t.TempDir()
	mirror, outside := filepath.Join(base, "mirror"), filepath.Join(base, "outside")
	sub, moved := filepath.Join(mirror, "sub"), filepath.Join(mirror, "sub.old")
	writeTree(t, base, map[string][]byte{
		"mirror/sub/secret.txt": []byte("before the command"),
		"outside/secret.txt":    []byte("outside the mirror"),
	})
	const written = "from the command"
	var events leaseLog
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(leaseUnder(mirror, &events),
		// The command moves its directory aside and leaves a link to outside
		// the mirror in its place.
		func(context.Context, NodeCommand, io.Writer, io.Writer) (int, error) {
			if err := os.Rename(sub, moved); err != nil {
				return 0, err
			}
			if err := os.Symlink(outside, sub); err != nil {
				return 0, err
			}
			return 0, os.WriteFile(filepath.Join(moved, "secret.txt"), []byte(written), 0o644)
		}))
	p := dialPeer(t, h)
	f := commandFrame("r", sub, "swap")
	f.Run.Results = []string{"secret.txt"}
	p.send(f)
	updates, reply := p.collect("r")
	if len(updates) == 0 || !reflect.DeepEqual(updates[0], CommandUpdate{Stage: CommandRunning}) {
		t.Fatalf("updates = %+v, want running first", updates)
	}
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, []CommandFile{{Path: "secret.txt", Size: int64(len(written))}}) {
		t.Fatalf("files = %+v", o.Files)
	}
	if _, data, _ := fileUpdates(t, updates[1:]); string(data["secret.txt"]) != written {
		t.Fatalf("secret.txt arrived as %q, want %q", data["secret.txt"], written)
	}
}

func TestNodeCommandRefusedThroughALinkOutOfTheLeaseRoot(t *testing.T) {
	base := t.TempDir()
	mirror, outside := filepath.Join(base, "mirror"), filepath.Join(base, "outside")
	writeTree(t, base, map[string][]byte{"outside/secret.txt": []byte("outside the mirror")})
	if err := os.Mkdir(mirror, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(mirror, "sub")); err != nil {
		t.Fatal(err)
	}
	var events leaseLog
	calls := make(chan *fakeCall, 1)
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(leaseUnder(mirror, &events), fakeCommands(calls)))
	p := dialPeer(t, h)
	f := commandFrame("r", filepath.Join(mirror, "sub"), "cat secret.txt")
	f.Run.Results = []string{"secret.txt"}
	p.send(f)
	updates, reply := p.collect("r")
	wantDirectoryRefusal(t, updates, reply, "r")
	noFakeCalls(t, calls)
	if got := events.all(); !slices.Equal(got, []string{"lease", "release"}) {
		t.Fatalf("events when the reply arrived = %q, want the lease released", got)
	}
}

func TestNodeCommandResultsAfterTimeout(t *testing.T) {
	h, calls := startNode(t)
	writeTree(t, h.cwd, map[string][]byte{"report.txt": []byte("done")})
	p := dialPeer(t, h)
	f := commandFrame("r", h.cwd, "sleep 10")
	f.Run.TimeoutMS = 50
	f.Run.Results = []string{"report.txt"}
	p.start(calls, f)
	updates, reply := p.collect("r")
	o := wantOutcome(t, reply, "r")
	if o.Interrupted != InterruptTimeout || !reflect.DeepEqual(o.Files, []CommandFile{{Path: "report.txt", Size: 4}}) {
		t.Fatalf("outcome = %+v", o)
	}
	if _, data, _ := fileUpdates(t, updates); string(data["report.txt"]) != "done" {
		t.Fatalf("file data = %q", data)
	}
}

func TestNodeCommandNoResultsAfterCancel(t *testing.T) {
	h, calls := startNode(t)
	writeTree(t, h.cwd, map[string][]byte{"report.txt": []byte("done")})
	p := dialPeer(t, h)
	f := commandFrame("r", h.cwd, "sleep 10")
	f.Run.Results = []string{"report.txt"}
	p.start(calls, f)
	p.send(Frame{Type: TypeCancelCommand, ID: "r"})
	updates, reply := p.collect("r")
	o := wantOutcome(t, reply, "r")
	if o.Interrupted != InterruptCancelled || o.Files != nil || len(updates) != 0 {
		t.Fatalf("outcome = %+v, updates = %+v", o, updates)
	}
}

// changeResult appends to grow.txt and truncates shrink.txt through root.
func changeResult(root *os.Root, path string) (err error) {
	var flag int
	switch path {
	case "grow.txt":
		flag = os.O_WRONLY | os.O_APPEND
	case "shrink.txt":
		flag = os.O_WRONLY
	default:
		return nil
	}
	f, err := root.OpenFile(path, flag, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}()
	if path == "grow.txt" {
		_, err = f.WriteString("def")
		return err
	}
	return f.Truncate(2)
}

func TestNodeCommandResultFileChangedWhileRead(t *testing.T) {
	saved := resultStatHook
	resultStatHook = func(root *os.Root, path string) {
		if err := changeResult(root, path); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { resultStatHook = saved })
	h, calls := startNode(t)
	writeTree(t, h.cwd, map[string][]byte{"grow.txt": []byte("abc"), "shrink.txt": []byte("abcdef"), "same.txt": []byte("xyz")})

	p := dialPeer(t, h)
	f := commandFrame("r", h.cwd, "make")
	f.Run.Results = []string{"grow.txt", "shrink.txt", "same.txt"}
	p.start(calls, f).finish(0, nil)
	updates, reply := p.collect("r")
	want := []CommandFile{
		{Path: "grow.txt", Error: "changed while it was read"},
		{Path: "shrink.txt", Error: "changed while it was read"},
		{Path: "same.txt", Size: 3},
	}
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, want) {
		t.Fatalf("files = %+v, want %+v", o.Files, want)
	}
	order, data, _ := fileUpdates(t, updates)
	if !slices.Equal(order, []string{"same.txt"}) || string(data["same.txt"]) != "xyz" {
		t.Fatalf("file data = %q", data)
	}
}

func TestNodeCommandResultTotalCountsFailedFiles(t *testing.T) {
	limit, saved := resultTotalLimit, resultStatHook
	resultTotalLimit = CommandChunkBytes + 8
	resultStatHook = func(root *os.Root, path string) {
		if err := changeResult(root, path); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { resultTotalLimit, resultStatHook = limit, saved })
	h, calls := startNode(t)
	// grow.txt fails after its first chunk is sent; next.txt fits only if
	// that chunk isn't counted.
	writeTree(t, h.cwd, map[string][]byte{"grow.txt": patterned(CommandChunkBytes + 5), "next.txt": []byte("0123456789")})

	p := dialPeer(t, h)
	f := commandFrame("r", h.cwd, "make")
	f.Run.Results = []string{"grow.txt", "next.txt"}
	p.start(calls, f).finish(0, nil)
	updates, reply := p.collect("r")
	want := []CommandFile{
		{Path: "grow.txt", Error: "changed while it was read"},
		{Path: "next.txt", Error: "would take this command's result files past " + humanSize(resultTotalLimit)},
	}
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, want) {
		t.Fatalf("files = %+v, want %+v", o.Files, want)
	}
	if order, data, _ := fileUpdates(t, updates); !slices.Equal(order, []string{"grow.txt"}) || len(data["grow.txt"]) != CommandChunkBytes {
		t.Fatalf("files sent = %q with %d bytes of grow.txt", order, len(data["grow.txt"]))
	}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1 KiB", 1536: "1.5 KiB", MaxResultFileBytes: "16 MiB", MaxResultTotalBytes: "64 MiB", 3 << 30: "3 GiB",
	} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
}

func readTree(t *testing.T, dir string, names ...string) map[string]string {
	t.Helper()
	got := make(map[string]string, len(names))
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		got[name] = string(data)
	}
	return got
}

// stagedFiles lists the staged result files left under dir.
func stagedFiles(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(d.Name(), partSuffix) {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func newResultFiles(t *testing.T, dir string, expected ...string) *ResultFiles {
	t.Helper()
	r, err := NewResultFiles(dir, expected)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func writeResults(t *testing.T, r *ResultFiles, writes ...[2]string) {
	t.Helper()
	for _, w := range writes {
		if err := r.Write(w[0], []byte(w[1])); err != nil {
			t.Fatalf("write %s: %v", w[0], err)
		}
	}
}

func closeResults(t *testing.T, r *ResultFiles, dir string) {
	t.Helper()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if left := stagedFiles(t, dir); len(left) != 0 {
		t.Fatalf("staged files left behind: %q", left)
	}
}

func TestResultFiles(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string][]byte{"old.txt": []byte("previous contents")})
	r := newResultFiles(t, dir, "a/b/c.txt", "old.txt", "empty.txt", "missing.txt")
	writeResults(t, r, [2]string{"a/b/c.txt", "hel"}, [2]string{"a/b/c.txt", "lo"}, [2]string{"old.txt", "new"}, [2]string{"empty.txt", ""})
	if err := r.Write("x.txt", []byte("stray")); err == nil || !strings.Contains(err.Error(), "x.txt") {
		t.Fatalf("write x.txt: %v, want an error naming it", err)
	}

	// Nothing at a destination changes before the node confirms it.
	if got := readTree(t, dir, "old.txt"); got["old.txt"] != "previous contents" {
		t.Fatalf("old.txt before commit = %q", got["old.txt"])
	}
	if _, err := os.Stat(filepath.Join(dir, "a/b/c.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a/b/c.txt exists before commit: %v", err)
	}

	got := r.Commit([]CommandFile{
		{Path: "a/b/c.txt", Size: 5},
		{Path: "old.txt", Size: 3},
		{Path: "empty.txt"},
		{Path: "missing.txt", Error: "not found"},
		{Path: "x.txt", Size: 5},
	})
	want := []CommandFile{
		{Path: "a/b/c.txt", Size: 5}, {Path: "old.txt", Size: 3}, {Path: "empty.txt"}, {Path: "missing.txt", Error: "not found"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	if again := r.Commit(nil); !reflect.DeepEqual(again, want) {
		t.Fatalf("second commit = %+v, want the first result", again)
	}
	closeResults(t, r, dir)
	wantFiles := map[string]string{"a/b/c.txt": "hello", "old.txt": "new", "empty.txt": ""}
	if got := readTree(t, dir, "a/b/c.txt", "old.txt", "empty.txt"); !reflect.DeepEqual(got, wantFiles) {
		t.Fatalf("files = %q, want %q", got, wantFiles)
	}
	for _, name := range []string{"x.txt", "missing.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s written: %v", name, err)
		}
	}
	if err := r.Write("old.txt", []byte("late")); err == nil {
		t.Fatal("write after Close succeeded")
	}
}

func TestResultFilesKeepDestinationOnFailedTransfer(t *testing.T) {
	const previous = "previous contents"
	for _, tc := range []struct {
		name string
		// run feeds r and returns what Commit reported, or nil when the
		// transfer ends without an outcome.
		run       func(t *testing.T, r *ResultFiles) []CommandFile
		wantError string
	}{
		{
			name: "connection lost",
			run: func(t *testing.T, r *ResultFiles) []CommandFile {
				t.Helper()
				writeResults(t, r, [2]string{"out.txt", "half"})
				return nil
			},
		},
		{
			name: "size limit",
			run: func(t *testing.T, r *ResultFiles) []CommandFile {
				t.Helper()
				writeResults(t, r, [2]string{"out.txt", "1234"})
				if err := r.Write("out.txt", []byte("5")); err == nil {
					t.Fatal("write past the limit succeeded")
				}
				return r.Commit([]CommandFile{{Path: "out.txt", Size: 5}})
			},
			wantError: "result file out.txt is larger than 4 B",
		},
		{
			name: "size mismatch",
			run: func(t *testing.T, r *ResultFiles) []CommandFile {
				t.Helper()
				writeResults(t, r, [2]string{"out.txt", "abc"})
				return r.Commit([]CommandFile{{Path: "out.txt", Size: 10}})
			},
			wantError: "arrived incomplete: 3 of 10 bytes",
		},
		{
			name: "not confirmed",
			run: func(t *testing.T, r *ResultFiles) []CommandFile {
				t.Helper()
				writeResults(t, r, [2]string{"out.txt", "abc"})
				return r.Commit(nil)
			},
			wantError: "wasn't confirmed by the node",
		},
		{
			name: "nothing arrived",
			run: func(_ *testing.T, r *ResultFiles) []CommandFile {
				return r.Commit([]CommandFile{{Path: "out.txt", Size: 3}})
			},
			wantError: "no data arrived",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit := resultFileLimit
			resultFileLimit = 4
			t.Cleanup(func() { resultFileLimit = limit })
			dir := t.TempDir()
			writeTree(t, dir, map[string][]byte{"out.txt": []byte(previous)})
			r := newResultFiles(t, dir, "out.txt")
			got := tc.run(t, r)
			if tc.wantError != "" {
				if want := []CommandFile{{Path: "out.txt", Error: tc.wantError}}; !reflect.DeepEqual(got, want) {
					t.Fatalf("commit = %+v, want %+v", got, want)
				}
			}
			closeResults(t, r, dir)
			if got := readTree(t, dir, "out.txt"); got["out.txt"] != previous {
				t.Fatalf("out.txt = %q, want it untouched", got["out.txt"])
			}
		})
	}
}

func TestResultFilesLimits(t *testing.T) {
	file, total := resultFileLimit, resultTotalLimit
	resultFileLimit, resultTotalLimit = 8, 12
	t.Cleanup(func() { resultFileLimit, resultTotalLimit = file, total })
	r, err := NewResultFiles(t.TempDir(), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct {
		path, data string
		fails      bool
	}{
		{"a", "12345678", false}, {"a", "9", true}, {"b", "1234", false}, {"b", "5", true},
	} {
		err := r.Write(w.path, []byte(w.data))
		if w.fails != (err != nil) || (err != nil && !strings.Contains(err.Error(), w.path)) {
			t.Fatalf("write %q to %s: %v", w.data, w.path, err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestResultFilesRepeatedPath(t *testing.T) {
	dir := t.TempDir()
	r := newResultFiles(t, dir, "a", "b")
	writeResults(t, r, [2]string{"a", "x"}, [2]string{"b", "y"})
	if err := r.Write("a", []byte("z")); err == nil || !strings.Contains(err.Error(), "a was already received") {
		t.Fatalf("write a again: %v", err)
	}
	got := r.Commit([]CommandFile{{Path: "a", Size: 1}, {Path: "b", Size: 1}})
	want := []CommandFile{{Path: "a", Error: "result file a was already received"}, {Path: "b", Size: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
	if _, err := os.Stat(filepath.Join(dir, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a saved: %v", err)
	}
}

func TestResultFilesNodeErrorWins(t *testing.T) {
	limit := resultFileLimit
	resultFileLimit = 2
	t.Cleanup(func() { resultFileLimit = limit })
	dir := t.TempDir()
	r := newResultFiles(t, dir, "out.txt")
	if err := r.Write("out.txt", []byte("abc")); err == nil {
		t.Fatal("write past the limit succeeded")
	}
	got := r.Commit([]CommandFile{{Path: "out.txt", Error: "changed while it was read"}})
	if want := []CommandFile{{Path: "out.txt", Error: "changed while it was read"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
}

func TestResultFilesDestinationIsDirectory(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string][]byte{"out.txt/keep": []byte("kept")})
	r := newResultFiles(t, dir, "out.txt")
	if err := r.Write("out.txt", []byte("x")); err == nil || err.Error() != "isn't a regular file here" {
		t.Fatalf("write out.txt: %v", err)
	}
	got := r.Commit([]CommandFile{{Path: "out.txt", Size: 1}})
	if want := []CommandFile{{Path: "out.txt", Error: "isn't a regular file here"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
	if info, err := os.Stat(filepath.Join(dir, "out.txt")); err != nil || !info.IsDir() {
		t.Fatalf("out.txt = %v, %v; want the directory", info, err)
	}
	if got := readTree(t, dir, "out.txt/keep"); got["out.txt/keep"] != "kept" {
		t.Fatalf("directory contents = %q", got)
	}
}

func TestResultFilesUnexpectedPathsKeepNoState(t *testing.T) {
	dir := t.TempDir()
	r := newResultFiles(t, dir, "a")
	for i := range 1000 {
		path := fmt.Sprintf("stray/%d.txt", i)
		if err := r.Write(path, []byte("data")); err == nil {
			t.Fatalf("write %s succeeded", path)
		}
	}
	if len(r.staged) != 0 || len(r.want) != 1 || len(r.expected) != 1 {
		t.Fatalf("state grew: %d staged, %d wanted, %d expected", len(r.staged), len(r.want), len(r.expected))
	}
	if got, want := r.Commit(nil), []CommandFile{{Path: "a", Error: "no data arrived"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
	if _, err := os.Stat(filepath.Join(dir, "stray")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory for unexpected paths created: %v", err)
	}
}

func TestResultFilesStayInsideDirectory(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	writeTree(t, outside, map[string][]byte{"target.txt": []byte("outside")})
	for _, err := range []error{
		os.Symlink(outside, filepath.Join(dir, "link")),
		os.Symlink(filepath.Join(outside, "target.txt"), filepath.Join(dir, "out.txt")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	r := newResultFiles(t, dir, "link/out.txt", "out.txt")
	if err := r.Write("link/out.txt", []byte("x")); !errors.Is(err, errResultLink) {
		t.Fatalf("write through a symlink leaving the directory: %v", err)
	}
	if err := r.Write("out.txt", []byte("new")); !errors.Is(err, errResultLink) {
		t.Fatalf("write through a symlink: %v", err)
	}
	got := r.Commit([]CommandFile{{Path: "link/out.txt", Size: 1}, {Path: "out.txt", Size: 3}})
	want := []CommandFile{{Path: "link/out.txt", Error: "goes through a symbolic link here"}, {Path: "out.txt", Error: "goes through a symbolic link here"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
	if _, err := os.Stat(filepath.Join(outside, "out.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file written outside: %v", err)
	}
	if got := readTree(t, outside, "target.txt"); got["target.txt"] != "outside" {
		t.Fatalf("target outside = %q", got["target.txt"])
	}
	if info, err := os.Lstat(filepath.Join(dir, "out.txt")); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("out.txt = %v, %v; want the symlink", info, err)
	}
	if left := stagedFiles(t, outside); len(left) != 0 {
		t.Fatalf("staged files outside: %q", left)
	}
}

func TestResultFilesKeepDestinationMode(t *testing.T) {
	for _, mode := range []fs.FileMode{0o600, 0o640} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, map[string][]byte{"report.txt": []byte("old")})
			if err := os.Chmod(filepath.Join(dir, "report.txt"), mode); err != nil {
				t.Fatal(err)
			}
			r := newResultFiles(t, dir, "report.txt")
			writeResults(t, r, [2]string{"report.txt", "new"})
			if got, want := r.Commit([]CommandFile{{Path: "report.txt", Size: 3}}), []CommandFile{{Path: "report.txt", Size: 3}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("commit = %+v, want %+v", got, want)
			}
			closeResults(t, r, dir)
			if got := readTree(t, dir, "report.txt"); got["report.txt"] != "new" {
				t.Fatalf("report.txt = %q", got["report.txt"])
			}
			if info, err := os.Stat(filepath.Join(dir, "report.txt")); err != nil || info.Mode().Perm() != mode {
				t.Fatalf("report.txt = %v, %v; want mode %v", info, err, mode)
			}
		})
	}
}

func TestResultFilesKeepReadOnlyDestination(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string][]byte{"report.txt": []byte("old")})
	path := filepath.Join(dir, "report.txt")
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	r := newResultFiles(t, dir, "report.txt")
	if err := r.Write("report.txt", []byte("new")); err == nil || err.Error() != "is read-only here" {
		t.Fatalf("write report.txt: %v", err)
	}
	if got, want := r.Commit([]CommandFile{{Path: "report.txt", Size: 3}}), []CommandFile{{Path: "report.txt", Error: "is read-only here"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
	if got := readTree(t, dir, "report.txt"); got["report.txt"] != "old" {
		t.Fatalf("report.txt = %q, want it untouched", got["report.txt"])
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("report.txt = %v, %v; want mode 0444", info, err)
	}
}

func TestResultFilesKeepSymlinkDestination(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string][]byte{"target.txt": []byte("target")})
	if err := os.Symlink("target.txt", filepath.Join(dir, "report.txt")); err != nil {
		t.Fatal(err)
	}
	r := newResultFiles(t, dir, "report.txt")
	if err := r.Write("report.txt", []byte("new")); !errors.Is(err, errResultLink) {
		t.Fatalf("write report.txt: %v", err)
	}
	if got, want := r.Commit([]CommandFile{{Path: "report.txt", Size: 3}}), []CommandFile{{Path: "report.txt", Error: "goes through a symbolic link here"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
	if link, err := os.Readlink(filepath.Join(dir, "report.txt")); err != nil || link != "target.txt" {
		t.Fatalf("report.txt links to %q, %v; want the symlink kept", link, err)
	}
	if got := readTree(t, dir, "target.txt"); got["target.txt"] != "target" {
		t.Fatalf("target.txt = %q, want it untouched", got["target.txt"])
	}
}

// hookNames lists what dir's .git/hooks holds.
func hookNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, ".git", "hooks"))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestResultFilesRefuseALinkedDirectory(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string][]byte{".git/hooks/README": []byte("hooks")})
	if err := os.Symlink(filepath.Join(".git", "hooks"), filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	r := newResultFiles(t, dir, "out/pre-commit", "plain/ok.txt")
	if err := r.Write("out/pre-commit", []byte("#!/bin/sh\n")); !errors.Is(err, errResultLink) {
		t.Fatalf("write out/pre-commit: %v", err)
	}
	writeResults(t, r, [2]string{"plain/ok.txt", "ok"})
	got := r.Commit([]CommandFile{{Path: "out/pre-commit", Size: 10}, {Path: "plain/ok.txt", Size: 2}})
	want := []CommandFile{{Path: "out/pre-commit", Error: "goes through a symbolic link here"}, {Path: "plain/ok.txt", Size: 2}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	closeResults(t, r, dir)
	if names := hookNames(t, dir); !slices.Equal(names, []string{"README"}) {
		t.Fatalf(".git/hooks holds %q, want only README", names)
	}
	if got := readTree(t, dir, "plain/ok.txt"); got["plain/ok.txt"] != "ok" {
		t.Fatalf("plain/ok.txt = %q", got["plain/ok.txt"])
	}
}

func TestResultFilesRefuseADirectorySwappedForALink(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string][]byte{".git/hooks/README": []byte("hooks")})
	r := newResultFiles(t, dir, "out/pre-commit")
	writeResults(t, r, [2]string{"out/pre-commit", "#!/bin/sh\n"})
	if err := os.Rename(filepath.Join(dir, "out"), filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(".git", "hooks"), filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	got := r.Commit([]CommandFile{{Path: "out/pre-commit", Size: 10}})
	if want := []CommandFile{{Path: "out/pre-commit", Error: "goes through a symbolic link here"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commit = %+v, want %+v", got, want)
	}
	// The staged copy moved away with its directory, so only Close's own
	// errors count here.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if names := hookNames(t, dir); !slices.Equal(names, []string{"README"}) {
		t.Fatalf(".git/hooks holds %q, want only README", names)
	}
}

func TestNewResultFilesRefusesInvalidPaths(t *testing.T) {
	for _, path := range []string{"", "../x", "/etc/passwd", ".git/config", "a/../b"} {
		if r, err := NewResultFiles(t.TempDir(), []string{"ok.txt", path}); err == nil {
			t.Errorf("NewResultFiles accepted %q", path)
			if err := r.Close(); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := NewResultFiles(filepath.Join(t.TempDir(), "gone"), []string{"a"}); err == nil {
		t.Error("NewResultFiles accepted a missing directory")
	}
}
