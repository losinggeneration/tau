//go:build unix

package coord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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
func fakeCommands(calls chan<- *fakeCall) NodeCommandFunc {
	return func(ctx context.Context, cmd NodeCommand, stdout, stderr io.Writer) (int, error) {
		call := &fakeCall{ctx: ctx, cmd: cmd, stdout: stdout, stderr: stderr, done: make(chan fakeResult, 1)}
		select {
		case calls <- call:
		case <-ctx.Done():
			return -1, ctx.Err()
		}
		select {
		case r := <-call.done:
			return r.code, r.err
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
}

// startNode runs a coordinator that runs commands for peers.
func startNode(t *testing.T) (*harness, chan *fakeCall) {
	t.Helper()
	calls := make(chan *fakeCall, 16)
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithNodeCommands(fakeCommands(calls)))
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
	interval, timeout := commandPingInterval, commandPongTimeout
	commandPingInterval, commandPongTimeout = 20*time.Millisecond, 60*time.Millisecond
	t.Cleanup(func() { commandPingInterval, commandPongTimeout = interval, timeout })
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
	if _, welcome := plain.dial(RolePeer); !slices.Equal(welcome.Operations, []string{TypeListNodes}) {
		t.Fatalf("peer welcome without node commands = %q", welcome.Operations)
	}

	h, _ := startNode(t)
	if _, welcome := h.dial(RolePeer); !slices.Equal(welcome.Operations, []string{TypeListNodes, TypeRunCommand}) {
		t.Fatalf("peer welcome with node commands = %q", welcome.Operations)
	}
	if _, welcome := h.client(); !slices.Equal(welcome.Operations, plainClient.Operations) {
		t.Fatalf("client welcome with node commands = %q, want %q", welcome.Operations, plainClient.Operations)
	}
}

func TestNodeCommandsLeavePeersLimited(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	for _, typ := range []string{
		TypeListInstances, TypeWatchInstances, TypeStartInstance, TypeStartUnsafeInstance, TypeAttach, TypeCommand,
		TypeStopInstance, TypeSyncProject, TypeSessionDirectory, TypeLocateSession, TypeCommandUpdate, TypeResponse, TypePing,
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
	for i := range maxNodeCommands {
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
	idle := dialPeer(t, h)
	p := dialPeer(t, h)
	p.pong.Store(true)
	call := p.start(calls, commandFrame("hb", h.cwd, "sleep"))

	time.Sleep(4 * commandPongTimeout)
	if err := call.ctx.Err(); err != nil {
		t.Fatalf("command ended although its peer answered pings: %v", err)
	}
	if p.pings.Load() == 0 {
		t.Fatal("no ping on a connection running a command")
	}
	call.finish(0, nil)
	_, reply := p.collect("hb")
	wantOutcome(t, reply, "hb")
	if n := idle.pings.Load(); n != 0 {
		t.Fatalf("%d pings on a connection without commands", n)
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
	for i := range maxNodeCommands {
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
		{Path: "inside", Size: 5},
		{Path: "escape", Error: "outside the project directory"},
		{Path: "pipe", Error: "not a regular file"},
		{Path: "huge.bin", Error: "is 160 KiB; one result file may be at most 128 KiB"},
	}
	if o := wantOutcome(t, reply, "r"); !reflect.DeepEqual(o.Files, want) {
		t.Fatalf("files = %+v, want %+v", o.Files, want)
	}
	order, data, frames := fileUpdates(t, updates)
	if want := []string{"out/small.txt", "empty.txt", "big.bin", "inside"}; !slices.Equal(order, want) {
		t.Fatalf("files sent = %q, want %q", order, want)
	}
	if string(data["out/small.txt"]) != "hello" || string(data["inside"]) != "hello" || !bytes.Equal(data["big.bin"], big) {
		t.Fatalf("file data = %q", data)
	}
	if len(data["empty.txt"]) != 0 || frames["empty.txt"] != 1 || frames["big.bin"] != 4 {
		t.Fatalf("frames per file = %v", frames)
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

func TestNodeCommandResultsWithoutProjectDirectory(t *testing.T) {
	h, calls := startNode(t)
	p := dialPeer(t, h)
	f := commandFrame("r", filepath.Join(h.cwd, "gone"), "make")
	f.Run.Results = []string{"a.txt", "b.txt"}
	p.start(calls, f).finish(0, nil)
	updates, reply := p.collect("r")
	o := wantOutcome(t, reply, "r")
	if len(updates) != 0 || len(o.Files) != 2 {
		t.Fatalf("updates = %+v, files = %+v", updates, o.Files)
	}
	for i, file := range o.Files {
		if file.Path != f.Run.Results[i] || file.Size != 0 || !strings.HasPrefix(file.Error, "unreadable: ") {
			t.Fatalf("file %d = %+v, want it unreadable", i, file)
		}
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

func TestResultFiles(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string][]byte{"old.txt": []byte("previous contents")})
	r, err := NewResultFiles(dir, []string{"a/b/c.txt", "old.txt", "empty.txt"})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct{ path, data string }{
		{"a/b/c.txt", "hel"}, {"a/b/c.txt", "lo"}, {"old.txt", "new"}, {"empty.txt", ""},
	} {
		if err := r.Write(w.path, []byte(w.data)); err != nil {
			t.Fatalf("write %s: %v", w.path, err)
		}
	}
	if got, want := r.Saved(), []string{"a/b/c.txt", "old.txt", "empty.txt"}; !slices.Equal(got, want) {
		t.Fatalf("saved = %q, want %q", got, want)
	}
	for _, path := range []string{"a/b/c.txt", "x.txt"} {
		if err := r.Write(path, []byte("again")); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("write %s: %v, want an error naming it", path, err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a/b/c.txt": "hello", "old.txt": "new", "empty.txt": ""}
	if got := readTree(t, dir, "a/b/c.txt", "old.txt", "empty.txt"); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected file written: %v", err)
	}
	if err := r.Write("old.txt", []byte("late")); err == nil {
		t.Fatal("write after Close succeeded")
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

func TestResultFilesStayInsideDirectory(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	r, err := NewResultFiles(dir, []string{"link/out.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Write("link/out.txt", []byte("x")); err == nil || !strings.Contains(err.Error(), "link/out.txt") {
		t.Fatalf("write through a symlink leaving the directory: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "out.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file written outside: %v", err)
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
