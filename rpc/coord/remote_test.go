//go:build unix

package coord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// remotePeers are the nodes a remoteRig's origin knows. n64 is a real
// coordinator running fake commands, script is a node the test plays, down
// can't be reached, bare has neither a sandbox nor git, nogit has only the
// sandbox, and old runs a Tau without remote commands.
var remotePeers = []Peer{
	{Name: "n64", Destination: "n64.local", Command: "tau"},
	{Name: "script", Destination: "script.local"},
	{Name: "down", Destination: "down.local"},
	{Name: "bare", Destination: "bare.local"},
	{Name: "nogit", Destination: "nogit.local"},
	{Name: "old", Destination: "old.local"},
}

// remoteRig is an origin coordinator with remotePeers configured.
type remoteRig struct {
	t        *testing.T
	node     *harness
	calls    chan *fakeCall
	origin   *harness
	syncs    chan *syncCall
	config   *peerConfig
	sessions chan *nodeSession
	// nodeDials counts dials to n64, which fail while failDials is set.
	nodeDials atomic.Int32
	failDials atomic.Bool
}

func newRemoteRig(t *testing.T) *remoteRig {
	t.Helper()
	r := &remoteRig{
		t:        t,
		calls:    make(chan *fakeCall, 16),
		syncs:    make(chan *syncCall, 16),
		config:   &peerConfig{peers: slices.Clone(remotePeers)},
		sessions: make(chan *nodeSession, 16),
	}
	r.node = startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node", Git: true, Sandbox: true}), WithNodeCommands(grantLease, fakeCommands(r.calls)))
	return r
}

func (r *remoteRig) dial(ctx context.Context, p Peer) (net.Conn, error) {
	target := func(n Node) (net.Conn, error) {
		return pipeDialer(nodeTarget(n, new(atomic.Bool)))(ctx, p)
	}
	switch p.Name {
	case "n64":
		r.nodeDials.Add(1)
		if r.failDials.Load() {
			return nil, &PeerDialError{State: NodeAuthFailed, Err: errors.New("permission denied"), Diagnostic: "ssh: n64.local: denied"}
		}
		return unixDialer(r.node.path)(ctx, p)
	case "script":
		return pipeDialer(scriptedNode(r.sessions))(ctx, p)
	case "down":
		return nil, &PeerDialError{State: NodeUnreachable, Err: errors.New("SSH couldn't reach the node")}
	case "bare":
		return target(Node{NodeID: "bare", Local: true})
	case "nogit":
		return target(Node{NodeID: "nogit", Sandbox: true, Local: true})
	case "old":
		return target(Node{NodeID: "old", Git: true, Sandbox: true, Local: true})
	}
	return nil, errors.New("unknown node")
}

func (r *remoteRig) options(extra []RecoverableOption) []RecoverableOption {
	return append([]RecoverableOption{withNode(Node{NodeID: "origin"}), WithPeers(r.config.list, r.dial), fastPeers()}, extra...)
}

// launch starts the origin without a sync function and returns a client once
// every node has settled.
func (r *remoteRig) launch(opts ...RecoverableOption) *Link {
	r.t.Helper()
	r.origin = startCoordinator(r.t, nil, launchTimeout, r.options(opts)...)
	c, _ := r.origin.client()
	awaitRemoteNodes(r.t, c)
	return c
}

// run is launch with the fake sync function.
func (r *remoteRig) run(opts ...RecoverableOption) *Link {
	r.t.Helper()
	return r.launch(append(opts, WithProjectSync(fakeSync(r.syncs)))...)
}

// runStoppable is run with an explicit stop.
func (r *remoteRig) runStoppable() (*Link, func()) {
	r.t.Helper()
	h, stop := runOrigin(r.t, r.options([]RecoverableOption{WithProjectSync(fakeSync(r.syncs))})...)
	r.origin = h
	c, _ := h.client()
	awaitRemoteNodes(r.t, c)
	return c, stop
}

func awaitRemoteNodes(t *testing.T, c *Link) {
	t.Helper()
	for _, name := range []string{"n64", "script", "bare", "nogit", "old"} {
		waitNode(t, c, name, inState(NodeConnected))
	}
	waitNode(t, c, "down", inState(NodeUnreachable))
}

// started sends a command that runs at once on n64 and returns the node's
// call, having acknowledged the running update.
func (r *remoteRig) started(rq *requester, f Frame) *fakeCall {
	r.t.Helper()
	rq.send(f)
	rq.stage(f.ID, CommandRunning, 0)
	return nextFakeCall(r.t, r.calls)
}

// nextSession returns the next command the scripted node received.
func (r *remoteRig) nextSession() *nodeSession {
	r.t.Helper()
	select {
	case s := <-r.sessions:
		return s
	case <-time.After(testTimeout):
		r.t.Fatal("scripted node received no command")
		return nil
	}
}

// nodeSession is one command the scripted node received on its own
// connection. The test answers through link.
type nodeSession struct {
	link *Link
	run  Frame
	// frames holds what the origin sent afterwards, and is closed with the
	// connection.
	frames chan Frame
}

func (s *nodeSession) next(t *testing.T) Frame {
	t.Helper()
	select {
	case f, ok := <-s.frames:
		if !ok {
			t.Fatal("command connection closed")
		}
		return f
	case <-time.After(testTimeout):
		t.Fatal("scripted node read timed out")
		return Frame{}
	}
}

func (s *nodeSession) send(t *testing.T, f Frame) {
	t.Helper()
	if f.ID == "" {
		f.ID = s.run.ID
	}
	mustSend(t, s.link, f)
}

func (s *nodeSession) waitClosed(t *testing.T) {
	t.Helper()
	deadline := time.After(testTimeout)
	for {
		select {
		case _, ok := <-s.frames:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("command connection stayed open")
		}
	}
}

// scriptedNode plays a node that answers list_nodes itself and hands each
// run_command to sessions.
func scriptedNode(sessions chan<- *nodeSession) func(Peer, *Link) {
	return func(_ Peer, link *Link) {
		hello, err := link.Read()
		if err != nil || hello.Role != RolePeer {
			return
		}
		if link.Send(Frame{Type: TypeWelcome, Version: Version, Role: RolePeer, Operations: []string{TypeListNodes, TypeRunCommand}}) != nil {
			return
		}
		var s *nodeSession
		defer func() {
			if s != nil {
				close(s.frames)
			}
		}()
		for {
			f, err := link.Read()
			if err != nil {
				return
			}
			switch {
			case f.Type == TypeListNodes:
				if link.Send(Frame{Type: TypeResponse, ID: f.ID, Nodes: []Node{{NodeID: "script", Git: true, Sandbox: true, Local: true}}}) != nil {
					return
				}
			case f.Type == TypeRunCommand && s == nil:
				s = &nodeSession{link: link, run: f, frames: make(chan Frame, 64)}
				sessions <- s
			case s != nil:
				s.frames <- f
			}
		}
	}
}

// requester reads and writes one client's or worker's frames.
type requester struct {
	t    *testing.T
	link *Link
	read func() Frame
}

func asClient(t *testing.T, l *Link) *requester {
	return &requester{t: t, link: l, read: func() Frame {
		t.Helper()
		return readFrame(t, l)
	}}
}

func asWorker(t *testing.T, w *fakeWorker) *requester {
	return &requester{t: t, link: w.link, read: func() Frame {
		t.Helper()
		return nextCommand(t, w)
	}}
}

func (r *requester) send(f Frame) {
	r.t.Helper()
	mustSend(r.t, r.link, f)
}

func (r *requester) request(f Frame) Frame {
	r.t.Helper()
	r.send(f)
	return r.read()
}

func (r *requester) ack(id string) {
	r.t.Helper()
	r.send(Frame{Type: TypeCommandAck, ID: id, Acked: 1})
}

func (r *requester) cancel(id string) {
	r.t.Helper()
	r.send(Frame{Type: TypeCancelCommand, ID: id})
}

// update reads the next frame and checks that it is an update for id.
func (r *requester) update(id string) CommandUpdate {
	r.t.Helper()
	f := r.read()
	if f.Type != TypeCommandUpdate || f.ID != id || f.Update == nil {
		r.t.Fatalf("frame = %+v (error %v), want an update for %q", f, f.Error, id)
	}
	return *f.Update
}

// stage reads an update for id that reports stage, and acknowledges it.
func (r *requester) stage(id, stage string, ahead int) {
	r.t.Helper()
	if u := r.update(id); !reflect.DeepEqual(u, CommandUpdate{Stage: stage, Ahead: ahead}) {
		r.t.Fatalf("update for %q = %+v, want stage %s with %d ahead", id, u, stage, ahead)
	}
	r.ack(id)
}

// collect acknowledges each update for id as it arrives, until the response.
func (r *requester) collect(id string) ([]CommandUpdate, Frame) {
	r.t.Helper()
	var updates []CommandUpdate
	for {
		f := r.read()
		switch {
		case f.Type == TypeCommandUpdate && f.ID == id && f.Update != nil:
			updates = append(updates, *f.Update)
			r.ack(id)
		case f.Type == TypeResponse && f.ID == id:
			return updates, f
		default:
			r.t.Fatalf("frame = %+v, want an update or the response for %q", f, id)
		}
	}
}

func remoteFrame(id, node, dir, command string) Frame {
	return Frame{Type: TypeRunCommand, ID: id, Node: node, CWD: dir, Run: &CommandRun{Command: command}}
}

func noSyncFrame(id, node, dir, command string) Frame {
	f := remoteFrame(id, node, dir, command)
	f.Run.NoSync = true
	return f
}

func wantMessage(t *testing.T, f Frame, id, code, msg string) {
	t.Helper()
	wantError(t, f, id, code)
	if f.Error.Message != msg {
		t.Fatalf("message = %q, want %q", f.Error.Message, msg)
	}
}

// capturingPush is a push report that saved the node's changes and dropped
// an older capture.
func capturingPush() SyncReport {
	return SyncReport{Roots: []SyncRoot{{
		Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc123", Files: 2, Bytes: 794,
		Captured: "20261228T064512Z-576ecf0c", Dropped: []string{"20261201T000000Z-0badc0de"},
	}}, DurationMS: 7}
}

// wantPushReport checks that f carries want as the report of the push before
// the command.
func wantPushReport(t *testing.T, f Frame, want SyncReport) {
	t.Helper()
	if f.Sync == nil || !reflect.DeepEqual(*f.Sync, want) {
		t.Fatalf("reply sync = %+v, want %+v", f.Sync, want)
	}
}

func wantInterrupted(t *testing.T, f Frame, id, reason string) *CommandOutcome {
	t.Helper()
	o := wantOutcome(t, f, id)
	if o.Interrupted != reason || o.ExitCode != -1 {
		t.Fatalf("outcome = %+v, want %s with exit code -1", o, reason)
	}
	return o
}

// noneWithin fails if anything arrives on ch within quietPeriod.
func noneWithin[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("unexpected %s: %+v", what, v)
	case <-time.After(quietPeriod):
	}
}

func shortenRemoteWaits(t *testing.T) {
	t.Helper()
	cancelWait, grace := remoteCancelWait, remoteTimeoutGrace
	remoteCancelWait, remoteTimeoutGrace = 50*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { remoteCancelWait, remoteTimeoutGrace = cancelWait, grace })
}

func TestRemoteCommandWelcome(t *testing.T) {
	r := newRemoteRig(t)
	c := r.run()
	if _, welcome := r.origin.client(); !slices.Contains(welcome.Operations, TypeRunCommand) {
		t.Fatalf("client welcome operations %q lack %s", welcome.Operations, TypeRunCommand)
	}
	if _, w := r.origin.start(c, "start"); !slices.Contains(w.welcome.Operations, TypeRunCommand) {
		t.Fatalf("worker welcome operations %q lack %s", w.welcome.Operations, TypeRunCommand)
	}

	plain := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "origin"}))
	pc, welcome := plain.client()
	if slices.Contains(welcome.Operations, TypeRunCommand) {
		t.Fatalf("client welcome operations %q offer %s without nodes", welcome.Operations, TypeRunCommand)
	}
	if _, w := plain.start(pc, "start"); slices.Contains(w.welcome.Operations, TypeRunCommand) {
		t.Fatalf("worker welcome operations %q offer %s without nodes", w.welcome.Operations, TypeRunCommand)
	}
}

func TestRemoteCommandRefusals(t *testing.T) {
	r := newRemoteRig(t)
	c := r.run()
	const badDir = "clean absolute project directory required"
	for _, tc := range []struct {
		name string
		f    Frame
		code string
		msg  string
	}{
		{"missing id", remoteFrame("", "n64", "/work/a", "make"), CodeInvalidFrame, "id required"},
		{"missing run", Frame{Type: TypeRunCommand, ID: "r", Node: "n64", CWD: "/work/a"}, CodeInvalidFrame, "command required"},
		{"blank command", remoteFrame("r", "n64", "/work/a", " \t"), CodeInvalidFrame, "command required"},
		{"missing node", remoteFrame("r", "", "/work/a", "make"), CodeInvalidFrame, "node required"},
		{"no directory", remoteFrame("r", "n64", "", "make"), CodeInvalidFrame, badDir},
		{"relative directory", remoteFrame("r", "n64", "work/a", "make"), CodeInvalidFrame, badDir},
		{"unclean directory", remoteFrame("r", "n64", "/work/../work/a", "make"), CodeInvalidFrame, badDir},
		{"node not configured", remoteFrame("r", "ghost", "/work/a", "make"), CodeNotFound, "node ghost isn't configured"},
		{"node not connected", remoteFrame("r", "down", "/work/a", "make"), CodeUnavailable, "node down is unreachable: SSH couldn't reach the node"},
		{"no sandbox", noSyncFrame("r", "bare", "/work/a", "make"), CodeUnavailable, "the sandbox isn't usable on node bare, and remote commands run only inside it"},
		{"no git", remoteFrame("r", "nogit", "/work/a", "make"), CodeUnavailable, "git isn't available on node nogit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantMessage(t, request(t, c, tc.f), tc.f.ID, tc.code, tc.msg)
		})
	}
	noCalls(t, r.syncs)
	noFakeCalls(t, r.calls)

	rq := asClient(t, c)
	call := r.started(rq, noSyncFrame("busy", "n64", "/work/a", "sleep"))
	wantMessage(t, rq.request(noSyncFrame("busy", "n64", "/work/b", "make")), "busy", CodeDuplicateID, "request id already in flight")
	call.finish(0, nil)
	_, reply := rq.collect("busy")
	wantOutcome(t, reply, "busy")

	unsynced := newRemoteRig(t)
	got := request(t, unsynced.launch(), remoteFrame("r", "n64", "/work/a", "make"))
	wantMessage(t, got, "r", CodeUnavailable, "project sync is unavailable; run with no sync to use what node n64 already has")

	plain := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "origin"}))
	pc, _ := plain.client()
	wantMessage(t, request(t, pc, noSyncFrame("r", "n64", "/work/a", "make")), "r", CodeUnavailable, "remote commands are unavailable")
}

func TestRemoteCommandWorkerChecks(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.AgentCommands, p.MaxCommands = true, 1 })
	c := r.run()
	inst, fw := r.origin.start(c, "start")
	w := asWorker(t, fw)

	// A node that isn't connected or isn't configured gets the same refusal,
	// so it reveals nothing about the node.
	for _, node := range []string{"old", "down", "ghost"} {
		want := fmt.Sprintf("agents may not run commands on node %s; allow it with: tau node set %s --agent-commands on", node, node)
		wantMessage(t, w.request(noSyncFrame("a-"+node, node, "", "make")), "a-"+node, CodeUnauthorized, want)
	}
	wantMessage(t, w.request(noSyncFrame("elsewhere", "n64", "/elsewhere", "make")), "elsewhere", CodeInvalidFrame,
		"a worker's commands run in its own project directory")

	for _, tc := range []struct {
		timeoutMS int64
		want      time.Duration
	}{
		{0, 10 * time.Minute},
		{(2 * time.Hour).Milliseconds(), time.Hour},
		{5000, 5 * time.Second},
		{1, time.Second},
		{999, time.Second},
	} {
		id := fmt.Sprintf("timeout-%d", tc.timeoutMS)
		f := noSyncFrame(id, "n64", inst.CWD, "make")
		f.Run.TimeoutMS = tc.timeoutMS
		call := r.started(w, f)
		deadline, ok := call.ctx.Deadline()
		slack := min(testTimeout, tc.want/4)
		if left := time.Until(deadline); !ok || left > tc.want || left < tc.want-slack {
			t.Fatalf("timeout %d ms: node's deadline is %v away (set %v), want %v", tc.timeoutMS, left, ok, tc.want)
		}
		call.finish(0, nil)
		_, reply := w.collect(id)
		wantOutcome(t, reply, id)
	}

	for i := range maxAgentCommands {
		w.send(noSyncFrame(fmt.Sprintf("l%d", i), "n64", "", "sleep"))
	}
	got := make(map[string]CommandUpdate)
	for range maxAgentCommands {
		f := w.read()
		if f.Type != TypeCommandUpdate || f.Update == nil {
			t.Fatalf("frame = %+v (error %v), want an update", f, f.Error)
		}
		got[f.ID] = *f.Update
	}
	want := map[string]CommandUpdate{
		"l0": {Stage: CommandRunning}, "l1": {Stage: CommandQueued, Ahead: 1},
		"l2": {Stage: CommandQueued, Ahead: 2}, "l3": {Stage: CommandQueued, Ahead: 3},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %+v, want %+v", got, want)
	}
	wantMessage(t, w.request(noSyncFrame("l4", "n64", "", "make")), "l4", CodeLimitExceeded, "an agent may have at most 4 commands queued or running")
	nextFakeCall(t, r.calls)
}

func TestRemoteUnsafeCommands(t *testing.T) {
	r := newRemoteRig(t)
	// This n64 runs commands outside the sandbox for the origin.
	r.node = startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node", Git: true, Sandbox: true}), WithNodeCommands(grantLease, fakeCommands(r.calls)),
		WithIsolatedInstances(), allowPeerStarts())
	r.config.edit("n64", func(p *Peer) { p.AgentCommands = true })
	c := r.run()
	rq := asClient(t, c)

	unsafe := noSyncFrame("unsafe", "n64", "/work/a", "make")
	unsafe.Run.Unsafe = true
	call := r.started(rq, unsafe)
	if want := (NodeCommand{Directory: "/work/a", Command: "make", Unsafe: true}); call.cmd != want {
		t.Fatalf("node ran %+v, want %+v", call.cmd, want)
	}
	call.finish(0, nil)
	_, reply := rq.collect("unsafe")
	wantOutcome(t, reply, "unsafe")

	scripted := noSyncFrame("scripted", "script", "/work/a", "make")
	scripted.Run.Unsafe = true
	wantMessage(t, request(t, c, scripted), "scripted", CodeUnauthorized,
		"node script doesn't run commands outside the sandbox for this machine: its Tau is older, or it was reached with a key limited to node links")
	select {
	case s := <-r.sessions:
		t.Fatalf("scripted node received %+v", s.run)
	default:
	}

	inst, fw := r.origin.start(c, "start")
	w := asWorker(t, fw)
	agent := noSyncFrame("agent", "n64", inst.CWD, "make")
	agent.Run.Unsafe = true
	wantMessage(t, w.request(agent), "agent", CodeUnauthorized, "an agent's commands always run in the sandbox")
	noFakeCalls(t, r.calls)
}

func TestRemoteUnsafeCommandRefusedBeforeThePush(t *testing.T) {
	r := newRemoteRig(t)
	coordinators := make(chan *coordinator, 1)
	c := r.run(func(co *coordinator) { coordinators <- co })
	// n64's link carries its instances and doesn't offer unsafe_on_node.
	awaitNodeListed(t, <-coordinators, "n64")
	dials := r.nodeDials.Load()

	unsafe := remoteFrame("unsafe", "n64", "/work/a", "make")
	unsafe.Run.Unsafe = true
	// The refusal is the first frame: no syncing update came before it.
	got := request(t, c, unsafe)
	wantMessage(t, got, "unsafe", CodeUnauthorized, unsafeCommandRefusal("n64").Message)
	if got.Sync != nil {
		t.Fatalf("refusal carries sync %+v, want nothing pushed", got.Sync)
	}
	noCalls(t, r.syncs)
	noFakeCalls(t, r.calls)
	if n := r.nodeDials.Load(); n != dials {
		t.Fatalf("origin dialed n64 %d more times, want no command link", n-dials)
	}
}

func TestRemoteCommandRunsWithSync(t *testing.T) {
	r := newRemoteRig(t)
	mapped := make(chan string, 4)
	c := r.run(WithNodeDirectory(func(p Peer, dir string) string {
		mapped <- p.Name + " " + dir
		return r.node.cwd
	}))
	writeTree(t, r.node.cwd, map[string][]byte{"out/report.txt": []byte("done")})
	rq := asClient(t, c)
	f := remoteFrame("build", "n64", "/work/a", "make test")
	f.RequestID = uuid.NewString()
	f.Run.Results = []string{"out/report.txt"}
	rq.send(f)

	rq.stage("build", CommandSyncing, 0)
	sync := nextCall(t, r.syncs)
	if want := (SyncRequest{Peer: remotePeers[0], Action: SyncPush, Directory: "/work/a"}); sync.req != want {
		t.Fatalf("sync request = %+v, want %+v", sync.req, want)
	}
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc123"}}, DurationMS: 7}
	sync.finish(report, nil)
	rq.stage("build", CommandRunning, 0)
	call := nextFakeCall(t, r.calls)
	if want := (NodeCommand{Directory: r.node.cwd, Command: "make test"}); call.cmd != want {
		t.Fatalf("node ran %+v, want %+v", call.cmd, want)
	}
	receive(t, mapped, "n64 /work/a")

	// More than a window's worth of output only gets through if the
	// requester's acknowledgments reach the node.
	data := patterned((CommandWindow + 4) * CommandChunkBytes)
	wrote := make(chan error, 1)
	go func() {
		_, err := call.stdout.Write(data)
		wrote <- err
		call.finish(3, nil)
	}()
	updates, reply := rq.collect("build")
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatalf("node's write: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("node's write never finished")
	}
	if got := joinOutput(updates, stdoutOf); !bytes.Equal(got, data) {
		t.Fatalf("stdout = %d bytes, want %d in order", len(got), len(data))
	}
	var file []byte
	for _, u := range updates {
		if u.File == "out/report.txt" {
			file = append(file, u.Data...)
		}
	}
	if string(file) != "done" {
		t.Fatalf("result file = %q", file)
	}
	o := wantOutcome(t, reply, "build")
	if o.ExitCode != 3 || o.Sync == nil || !reflect.DeepEqual(*o.Sync, report) || !reflect.DeepEqual(o.Files, []CommandFile{{Path: "out/report.txt", Size: 4}}) {
		t.Fatalf("outcome = %+v, want exit 3 with the sync report and the file", o)
	}
	if reply.RequestID != f.RequestID {
		t.Fatalf("reply request_id = %q, want %q", reply.RequestID, f.RequestID)
	}
}

func TestRemoteCommandWithoutSync(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	call := r.started(rq, noSyncFrame("quick", "n64", "/work/b", "ls"))
	if want := (NodeCommand{Directory: "/work/b", Command: "ls"}); call.cmd != want {
		t.Fatalf("node ran %+v, want %+v", call.cmd, want)
	}
	mustWrite(t, call.stdout, []byte("hi\n"))
	call.finish(0, nil)
	updates, reply := rq.collect("quick")
	if got := string(joinOutput(updates, stdoutOf)); got != "hi\n" {
		t.Fatalf("stdout = %q", got)
	}
	if o := wantOutcome(t, reply, "quick"); o.ExitCode != 0 || o.Sync != nil {
		t.Fatalf("outcome = %+v, want exit 0 without a sync", o)
	}
	noCalls(t, r.syncs)
}

func TestRemoteCommandForwardsMerge(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	f := noSyncFrame("merged", "n64", "/work/b", "make")
	f.Run.Merge = true
	call := r.started(rq, f)
	if want := (NodeCommand{Directory: "/work/b", Command: "make", Merge: true}); call.cmd != want {
		t.Fatalf("node ran %+v, want %+v", call.cmd, want)
	}
	call.finish(0, nil)
	_, reply := rq.collect("merged")
	wantOutcome(t, reply, "merged")
}

func TestRemoteCommandFromWorker(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.AgentCommands = true })
	c := r.run()
	inst, fw := r.origin.start(c, "start")
	w := asWorker(t, fw)

	w.send(remoteFrame("agent", "n64", "", "go test ./..."))
	w.stage("agent", CommandSyncing, 0)
	if sync := nextCall(t, r.syncs); sync.req.Directory != inst.CWD {
		t.Fatalf("synced %q, want the worker's directory %q", sync.req.Directory, inst.CWD)
	} else {
		sync.finish(SyncReport{}, nil)
	}
	w.stage("agent", CommandRunning, 0)
	call := nextFakeCall(t, r.calls)
	if want := (NodeCommand{Directory: inst.CWD, Command: "go test ./..."}); call.cmd != want {
		t.Fatalf("node ran %+v, want %+v", call.cmd, want)
	}
	call.finish(0, nil)
	_, reply := w.collect("agent")
	if o := wantOutcome(t, reply, "agent"); o.Sync == nil {
		t.Fatalf("outcome = %+v, want the sync report", o)
	}

	call = r.started(w, noSyncFrame("named", "n64", inst.CWD, "true"))
	call.finish(0, nil)
	_, reply = w.collect("named")
	wantOutcome(t, reply, "named")
}

func TestRemoteCommandQueue(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands = 1 })
	a := asClient(t, r.run())
	other, _ := r.origin.client()
	b := asClient(t, other)

	first := r.started(a, noSyncFrame("a", "n64", "/work/a", "make"))
	b.send(noSyncFrame("b", "n64", "/work/b", "make"))
	b.stage("b", CommandQueued, 1)
	noneWithin(t, r.calls, "node call")

	first.finish(0, nil)
	_, reply := a.collect("a")
	wantOutcome(t, reply, "a")
	b.stage("b", CommandRunning, 0)
	nextFakeCall(t, r.calls).finish(0, nil)
	_, reply = b.collect("b")
	wantOutcome(t, reply, "b")
}

func TestRemoteCommandSlots(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands = 2 })
	a := asClient(t, r.run())
	other, _ := r.origin.client()
	b := asClient(t, other)
	first := r.started(a, noSyncFrame("a", "n64", "/work/a", "make"))
	second := r.started(b, noSyncFrame("b", "n64", "/work/b", "make"))
	for _, tc := range []struct {
		call *fakeCall
		rq   *requester
		id   string
	}{{first, a, "a"}, {second, b, "b"}} {
		tc.call.finish(0, nil)
		_, reply := tc.rq.collect(tc.id)
		wantOutcome(t, reply, tc.id)
	}
}

func TestRemoteCommandWaitingLimit(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands = 1 })
	a := asClient(t, r.run())
	other, _ := r.origin.client()
	b := asClient(t, other)
	r.started(a, noSyncFrame("run", "n64", "/work/a", "sleep"))

	for i := range maxWaitingCommands {
		id := fmt.Sprintf("w%d", i)
		b.send(noSyncFrame(id, "n64", "/work/a", "make"))
		b.stage(id, CommandQueued, i+1)
	}
	wantMessage(t, b.request(noSyncFrame("late", "n64", "/work/a", "make")), "late", CodeLimitExceeded, "node n64 already has 8 commands waiting")

	b.cancel("w3")
	if o := wantInterrupted(t, b.read(), "w3", InterruptCancelled); o.DurationMS != 0 {
		t.Fatalf("outcome = %+v, want a zero duration", o)
	}
	// The cancelled command left the line, which has room for one more.
	b.send(noSyncFrame("w8", "n64", "/work/a", "make"))
	b.stage("w8", CommandQueued, maxWaitingCommands)
	noFakeCalls(t, r.calls)
}

func TestRemoteCommandGate(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands = 3 })
	a := asClient(t, r.run())
	clients := make([]*requester, 2)
	for i := range clients {
		l, _ := r.origin.client()
		clients[i] = asClient(t, l)
	}
	b, d := clients[0], clients[1]

	a.send(remoteFrame("a", "n64", "/work/a", "make"))
	a.stage("a", CommandSyncing, 0)
	nextCall(t, r.syncs).finish(SyncReport{}, nil)
	a.stage("a", CommandRunning, 0)
	first := nextFakeCall(t, r.calls)

	b.send(remoteFrame("b", "n64", "/work/a", "make"))
	noneWithin(t, r.syncs, "sync while a command runs in the directory")

	alongside := r.started(d, noSyncFrame("d", "n64", "/work/a", "ls"))
	alongside.finish(0, nil)
	_, reply := d.collect("d")
	wantOutcome(t, reply, "d")
	noneWithin(t, r.syncs, "sync while a command runs in the directory")

	first.finish(0, nil)
	_, reply = a.collect("a")
	wantOutcome(t, reply, "a")
	b.stage("b", CommandSyncing, 0)
	nextCall(t, r.syncs).finish(SyncReport{}, nil)
	b.stage("b", CommandRunning, 0)
	nextFakeCall(t, r.calls).finish(0, nil)
	_, reply = b.collect("b")
	wantOutcome(t, reply, "b")
}

func TestRemoteCommandAndExplicitSync(t *testing.T) {
	r := newRemoteRig(t)
	a := asClient(t, r.run())
	s, _ := r.origin.client()

	running := r.started(a, noSyncFrame("a", "n64", "/work/a", "make"))
	mustSend(t, s, syncFrame("sync", "n64", SyncPush, "/work/a"))
	noneWithin(t, r.syncs, "sync while a command runs in the directory")
	running.finish(0, nil)
	_, reply := a.collect("a")
	wantOutcome(t, reply, "a")
	sync := nextCall(t, r.syncs)
	if sync.req.Directory != "/work/a" {
		t.Fatalf("sync request = %+v", sync.req)
	}

	a.send(noSyncFrame("after", "n64", "/work/a", "make"))
	noneWithin(t, r.calls, "node call during a sync of the directory")
	sync.finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, s), "sync")
	a.stage("after", CommandRunning, 0)
	nextFakeCall(t, r.calls).finish(0, nil)
	_, reply = a.collect("after")
	wantOutcome(t, reply, "after")
}

func TestRemoteCommandOtherDirectoriesDontWait(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands = 2 })
	a := asClient(t, r.run())
	l, _ := r.origin.client()
	b := asClient(t, l)
	s, _ := r.origin.client()

	running := r.started(a, noSyncFrame("a", "n64", "/work/a", "make"))
	b.send(remoteFrame("b", "n64", "/work/b", "make"))
	b.stage("b", CommandSyncing, 0)
	if sync := nextCall(t, r.syncs); sync.req.Directory != "/work/b" {
		t.Fatalf("sync request = %+v", sync.req)
	} else {
		sync.finish(SyncReport{}, nil)
	}
	b.stage("b", CommandRunning, 0)
	nextFakeCall(t, r.calls).finish(0, nil)
	_, reply := b.collect("b")
	wantOutcome(t, reply, "b")

	mustSend(t, s, syncFrame("sync", "n64", SyncPush, "/work/c"))
	nextCall(t, r.syncs).finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, s), "sync")

	running.finish(0, nil)
	_, reply = a.collect("a")
	wantOutcome(t, reply, "a")
}

func TestRemoteCommandSyncFailure(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	dials := r.nodeDials.Load()
	rq.send(remoteFrame("s", "n64", "/work/a", "make"))
	rq.stage("s", CommandSyncing, 0)
	nextCall(t, r.syncs).finish(SyncReport{}, &Error{Code: CodeConflict, Message: "target has uncommitted changes"})
	got := rq.read()
	wantMessage(t, got, "s", CodeConflict, "target has uncommitted changes")
	if got.Sync != nil {
		t.Fatalf("reply sync = %+v, want none from a failed push", got.Sync)
	}
	if n := r.nodeDials.Load(); n != dials {
		t.Fatalf("node dialed %d times after a failed sync", n-dials)
	}
	noFakeCalls(t, r.calls)
}

func TestRemoteCommandRefusedWhenTheNodeIsReconfiguredDuringTheSync(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	rq.send(remoteFrame("s", "n64", "/work/a", "make"))
	rq.stage("s", CommandSyncing, 0)
	call := nextCall(t, r.syncs)
	if call.req.Peer != remotePeers[0] {
		t.Fatalf("sync request = %+v, want %+v", call.req, remotePeers[0])
	}
	dials := r.nodeDials.Load()
	r.config.edit("n64", func(p *Peer) { p.Destination = "n64.elsewhere" })
	// The origin redials the node only after it took the new configuration.
	deadline := time.Now().Add(testTimeout)
	for r.nodeDials.Load() == dials {
		if time.Now().After(deadline) {
			t.Fatal("the origin never relinked to the reconfigured node")
		}
		time.Sleep(time.Millisecond)
	}

	report := capturingPush()
	call.finish(report, nil)
	got := rq.read()
	wantMessage(t, got, "s", CodeUnavailable, "node n64 was reconfigured during the sync; nothing was run")
	wantPushReport(t, got, report)
	noFakeCalls(t, r.calls)
}

func TestFailingCommandLinkDoesNotWaitForItsTransport(t *testing.T) {
	r := newRemoteRig(t)
	closes := make(chan struct{}, 8)
	release := make(chan struct{})
	var (
		releaseOnce sync.Once
		stuck       atomic.Bool
	)
	dial := func(ctx context.Context, p Peer) (net.Conn, error) {
		conn, err := r.dial(ctx, p)
		if err != nil || p.Name != "script" || !stuck.Load() {
			return conn, err
		}
		return &stuckCloseConn{Conn: conn, closes: closes, release: release}, nil
	}
	coordinators := make(chan *coordinator, 1)
	r.origin = startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "origin"}), WithPeers(r.config.list, dial), fastPeers(),
		func(co *coordinator) { coordinators <- co })
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	co := <-coordinators
	c, _ := r.origin.client()
	awaitRemoteNodes(t, c)

	// Only the command's own connection blocks in Close.
	stuck.Store(true)
	rq := asClient(t, c)
	rq.send(noSyncFrame("c", "script", "/work/a", "make"))
	r.nextSession()
	var link *Link
	co.mu.Lock()
	for _, cl := range co.clients {
		if cmd := cl.remoteCommands["c"]; cmd != nil {
			link = cmd.nodeLink
		}
	}
	co.mu.Unlock()
	if link == nil {
		t.Fatal("the command has no link to the node")
	}

	failed := make(chan struct{})
	go func() {
		defer close(failed)
		co.mu.Lock()
		defer co.mu.Unlock()
		link.fail(ErrSlowConsumer)
	}()
	select {
	case <-failed:
	case <-time.After(testTimeout):
		t.Fatal("failing the command's link under the coordinator's lock waited for its transport to close")
	}
	select {
	case <-closes:
	case <-time.After(testTimeout):
		t.Fatal("the command's link never closed its transport")
	}
	other, _ := r.origin.client()
	if list := request(t, other, Frame{Type: TypeListInstances, ID: "list"}); list.ID != "list" || list.Error != nil {
		t.Fatalf("list while the transport closes = %+v (error %v)", list, list.Error)
	}

	releaseOnce.Do(func() { close(release) })
	wantInterrupted(t, rq.read(), "c", InterruptLinkLost)
}

func TestRemoteCommandDialFailures(t *testing.T) {
	r := newRemoteRig(t)
	c := r.run()
	r.failDials.Store(true)
	got := request(t, c, noSyncFrame("d", "n64", "/work/a", "make"))
	wantMessage(t, got, "d", CodeUnavailable, "node n64 is auth_failed: permission denied")
	if got.Sync != nil {
		t.Fatalf("reply sync = %+v, want none without a push", got.Sync)
	}
	got = request(t, c, noSyncFrame("o", "old", "/work/a", "make"))
	wantMessage(t, got, "o", CodeUnavailable, "Tau on node old doesn't run remote commands; update it, and run its daemon with the sandbox")

	rq := asClient(t, c)
	rq.send(remoteFrame("p", "n64", "/work/a", "make"))
	rq.stage("p", CommandSyncing, 0)
	report := capturingPush()
	nextCall(t, r.syncs).finish(report, nil)
	got = rq.read()
	wantMessage(t, got, "p", CodeUnavailable, "node n64 is auth_failed: permission denied")
	wantPushReport(t, got, report)
	noFakeCalls(t, r.calls)
}

func TestRemoteCommandCancel(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	call := r.started(rq, noSyncFrame("c", "n64", "/work/a", "sleep 10"))
	rq.cancel("c")
	waitContextDone(t, call.ctx, "cancelled command")
	if cause := context.Cause(call.ctx); !errors.Is(cause, errCommandCancelled) {
		t.Fatalf("cause = %v, want cancellation", cause)
	}
	_, reply := rq.collect("c")
	wantInterrupted(t, reply, "c", InterruptCancelled)
}

func TestRemoteCommandCancelUnanswered(t *testing.T) {
	shortenRemoteWaits(t)
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	rq.send(noSyncFrame("c", "script", "/work/a", "sleep 10"))
	s := r.nextSession()
	if s.run.CWD != "/work/a" || s.run.Node != "" || s.run.Run == nil || s.run.Run.Command != "sleep 10" || s.run.Run.NoSync {
		t.Fatalf("node received %+v", s.run)
	}
	rq.cancel("c")
	if f := s.next(t); f.Type != TypeCancelCommand || f.ID != s.run.ID {
		t.Fatalf("node received %+v, want the cancel for %q", f, s.run.ID)
	}
	// The node never confirmed the command stopped, so it isn't reported
	// as cancelled.
	wantInterrupted(t, rq.read(), "c", InterruptLinkLost)
	s.waitClosed(t)
}

func TestRemoteCommandLinkLost(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	rq.send(noSyncFrame("l", "script", "/work/a", "make"))
	s := r.nextSession()
	s.send(t, Frame{Type: TypeCommandUpdate, Update: &CommandUpdate{Stage: CommandRunning}})
	s.send(t, Frame{Type: TypeCommandUpdate, Update: &CommandUpdate{Stdout: []byte("partial")}})
	if err := s.link.Close(); err != nil {
		t.Fatal(err)
	}
	updates, reply := rq.collect("l")
	if len(updates) != 2 || updates[0].Stage != CommandRunning || string(updates[1].Stdout) != "partial" {
		t.Fatalf("updates = %+v, want running and the partial output", updates)
	}
	wantInterrupted(t, reply, "l", InterruptLinkLost)
}

func TestRemoteCommandNodeOverrunsWindow(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	rq.send(noSyncFrame("w", "script", "/work/a", "yes"))
	s := r.nextSession()
	for i := range CommandWindow + 1 {
		s.send(t, Frame{Type: TypeCommandUpdate, Update: &CommandUpdate{Stdout: []byte{byte('a' + i)}}})
	}
	for i := range CommandWindow {
		if u := rq.update("w"); !bytes.Equal(u.Stdout, []byte{byte('a' + i)}) {
			t.Fatalf("update %d = %+v", i, u)
		}
	}
	wantInterrupted(t, rq.read(), "w", InterruptLinkLost)
	s.waitClosed(t)
}

func TestRemoteCommandNodeMissesTimeout(t *testing.T) {
	shortenRemoteWaits(t)
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	f := noSyncFrame("t", "script", "/work/a", "sleep 10")
	f.Run.TimeoutMS = 20
	rq.send(f)
	if s := r.nextSession(); s.run.Run.TimeoutMS != 20 {
		t.Fatalf("node received %+v, want the timeout", s.run.Run)
	}
	wantInterrupted(t, rq.read(), "t", InterruptLinkLost)
}

// sendSpaced sends count stdout updates for s's command, spaced by gap, then
// end when it is set, and reports the first failure.
func sendSpaced(s *nodeSession, count int, gap time.Duration, end *Frame) <-chan error {
	done := make(chan error, 1)
	go func() {
		for i := range count {
			time.Sleep(gap)
			if err := s.link.Send(Frame{Type: TypeCommandUpdate, ID: s.run.ID, Update: &CommandUpdate{Stdout: []byte{byte('a' + i%26)}}}); err != nil {
				done <- err
				return
			}
		}
		if end != nil {
			end.ID = s.run.ID
			done <- s.link.Send(*end)
			return
		}
		done <- nil
	}()
	return done
}

func TestRemoteCommandSlowNodeOutlastsTimeout(t *testing.T) {
	shortenRemoteWaits(t)
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	f := noSyncFrame("t", "script", "/work/a", "make")
	f.Run.TimeoutMS = 20
	rq.send(f)
	s := r.nextSession()
	// The updates keep arriving well past the timeout plus the grace, but
	// never with a gap near the grace.
	const count = 20
	sent := sendSpaced(s, count, remoteTimeoutGrace/10, &Frame{Type: TypeResponse, Outcome: &CommandOutcome{ExitCode: -1, Interrupted: InterruptTimeout, DurationMS: 20}})
	updates, reply := rq.collect("t")
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if len(updates) != count {
		t.Fatalf("got %d updates, want %d", len(updates), count)
	}
	if o := wantInterrupted(t, reply, "t", InterruptTimeout); o.DurationMS != 20 {
		t.Fatalf("outcome = %+v, want the node's", o)
	}
}

func TestRemoteCommandNodeSilentAfterTimeout(t *testing.T) {
	shortenRemoteWaits(t)
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	f := noSyncFrame("t", "script", "/work/a", "make")
	f.Run.TimeoutMS = 20
	rq.send(f)
	s := r.nextSession()
	const count = 6
	sent := sendSpaced(s, count, remoteTimeoutGrace/3, nil)
	updates, reply := rq.collect("t")
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if len(updates) != count {
		t.Fatalf("got %d updates, want %d", len(updates), count)
	}
	wantInterrupted(t, reply, "t", InterruptLinkLost)
	s.waitClosed(t)
}

func TestRemoteCommandNodeOnlyPingsAfterTimeout(t *testing.T) {
	shortenRemoteWaits(t)
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	f := noSyncFrame("t", "script", "/work/a", "make")
	f.Run.TimeoutMS = 20
	start := time.Now()
	rq.send(f)
	s := r.nextSession()

	// The node pings like a node whose requester stopped reading, and
	// expects each ping answered.
	pongs := make(chan int, 1)
	go func() {
		var n int
		defer func() { pongs <- n }()
		for {
			time.Sleep(remoteTimeoutGrace / 3)
			if s.link.Send(Frame{Type: TypePing}) != nil {
				return
			}
			select {
			case frame, ok := <-s.frames:
				if !ok {
					return
				}
				if frame.Type == TypePong {
					n++
				}
			case <-time.After(testTimeout):
				return
			}
		}
	}()

	replies := make(chan Frame, 1)
	go func() {
		defer close(replies)
		if reply, err := rq.link.Read(); err == nil {
			replies <- reply
		}
	}()
	select {
	case reply, ok := <-replies:
		if !ok {
			t.Fatal("client link closed")
		}
		wantInterrupted(t, reply, "t", InterruptLinkLost)
	case <-time.After(10 * remoteTimeoutGrace):
		t.Fatal("the origin kept waiting on a node that only pings")
	}
	if elapsed := time.Since(start); elapsed < remoteTimeoutGrace {
		t.Fatalf("gave up after %v, before the grace of %v", elapsed, remoteTimeoutGrace)
	}
	select {
	case n := <-pongs:
		if n == 0 {
			t.Fatal("the origin answered no ping")
		}
	case <-time.After(testTimeout):
		t.Fatal("command connection stayed open")
	}
}

func TestRemoteCommandLimitStopsAtNodeCeiling(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands = MaxNodeCommands + 2 })
	rq := asClient(t, r.run())
	running := make([]*fakeCall, 0, MaxNodeCommands)
	for i := range MaxNodeCommands {
		running = append(running, r.started(rq, noSyncFrame(fmt.Sprintf("c%d", i), "n64", "/work/a", "sleep")))
	}
	rq.send(noSyncFrame("extra", "n64", "/work/a", "make"))
	rq.stage("extra", CommandQueued, MaxNodeCommands)
	noneWithin(t, r.calls, "node call past the node's ceiling")

	running[0].finish(0, nil)
	_, reply := rq.collect("c0")
	wantOutcome(t, reply, "c0")
	rq.stage("extra", CommandRunning, 0)
	nextFakeCall(t, r.calls).finish(0, nil)
	_, reply = rq.collect("extra")
	wantOutcome(t, reply, "extra")
	for i, call := range running[1:] {
		id := fmt.Sprintf("c%d", i+1)
		call.finish(0, nil)
		_, reply := rq.collect(id)
		wantOutcome(t, reply, id)
	}
}

func TestRemoteCommandWorkerNodeRemovedWhileQueued(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.AgentCommands, p.MaxCommands = true, 1 })
	c := r.run()
	_, fw := r.origin.start(c, "start")
	w := asWorker(t, fw)
	rq := asClient(t, c)
	running := r.started(rq, noSyncFrame("first", "n64", "/work/a", "sleep"))
	w.send(noSyncFrame("queued", "n64", "", "make"))
	w.stage("queued", CommandQueued, 1)

	r.config.mu.Lock()
	r.config.peers = slices.DeleteFunc(r.config.peers, func(p Peer) bool { return p.Name == "n64" })
	r.config.mu.Unlock()
	lister, _ := r.origin.client()
	waitNodes(t, lister, func(nodes []Node) bool {
		return !slices.ContainsFunc(nodes, func(n Node) bool { return n.Name == "n64" && !n.Local })
	})

	running.finish(0, nil)
	_, reply := rq.collect("first")
	wantOutcome(t, reply, "first")
	wantMessage(t, w.read(), "queued", CodeUnauthorized,
		"agents may not run commands on node n64; allow it with: tau node set n64 --agent-commands on")
	noFakeCalls(t, r.calls)
}

func TestRemoteCommandEndsWhenRequesterLeaves(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands, p.AgentCommands = 1, true })
	c := r.run()
	rq := asClient(t, c)
	l, _ := r.origin.client()
	gone := r.started(asClient(t, l), noSyncFrame("a", "n64", "/work/a", "sleep"))
	rq.send(noSyncFrame("b", "n64", "/work/a", "make"))
	rq.stage("b", CommandQueued, 1)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	waitContextDone(t, gone.ctx, "command of a client that left")
	rq.stage("b", CommandRunning, 0)
	nextFakeCall(t, r.calls).finish(0, nil)
	_, reply := rq.collect("b")
	wantOutcome(t, reply, "b")

	_, fw := r.origin.start(c, "start")
	gone = r.started(asWorker(t, fw), noSyncFrame("wa", "n64", "", "sleep"))
	rq.send(noSyncFrame("after", "n64", "/work/a", "make"))
	rq.stage("after", CommandQueued, 1)
	if err := fw.link.Close(); err != nil {
		t.Fatal(err)
	}
	waitContextDone(t, gone.ctx, "command of a worker whose link closed")
	rq.stage("after", CommandRunning, 0)
	nextFakeCall(t, r.calls).finish(0, nil)
	_, reply = rq.collect("after")
	wantOutcome(t, reply, "after")
}

func TestRemoteCommandSwallowsOwnAcknowledgments(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("script", func(p *Peer) { p.MaxCommands = 1 })
	a := asClient(t, r.run())
	l, _ := r.origin.client()
	b := asClient(t, l)

	a.send(noSyncFrame("first", "script", "/work/a", "make"))
	first := r.nextSession()
	b.send(remoteFrame("second", "script", "/work/a", "make"))
	b.stage("second", CommandQueued, 1)
	first.send(t, Frame{Type: TypeResponse, Outcome: &CommandOutcome{}})
	wantOutcome(t, a.read(), "first")

	b.stage("second", CommandSyncing, 0)
	nextCall(t, r.syncs).finish(SyncReport{}, nil)
	s := r.nextSession()
	const sent = 3
	for range sent {
		s.send(t, Frame{Type: TypeCommandUpdate, Update: &CommandUpdate{Stdout: []byte("x")}})
	}
	for range sent {
		b.update("second")
		b.ack("second")
	}
	var acked int
	for acked < sent {
		f := s.next(t)
		if f.Type != TypeCommandAck || f.ID != s.run.ID {
			t.Fatalf("node received %+v, want an acknowledgment for %q", f, s.run.ID)
		}
		acked += f.Acked
	}
	select {
	case f, ok := <-s.frames:
		if ok {
			t.Fatalf("node received %+v after %d acknowledgments for %d updates", f, acked, sent)
		}
	case <-time.After(quietPeriod):
	}
	if acked != sent {
		t.Fatalf("node received %d acknowledgments for %d updates", acked, sent)
	}
	s.send(t, Frame{Type: TypeResponse, Outcome: &CommandOutcome{ExitCode: 1}})
	if o := wantOutcome(t, b.read(), "second"); o.ExitCode != 1 || o.Sync == nil {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestRemoteCommandNodeErrors(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	for i, tc := range []struct {
		code, want string
	}{
		{CodeUnavailable, CodeUnavailable},
		{"Bad Code!", CodeCommandFailed},
		{strings.Repeat("a", 65), CodeCommandFailed},
	} {
		id := fmt.Sprintf("e%d", i)
		rq.send(noSyncFrame(id, "script", "/work/a", "make"))
		s := r.nextSession()
		s.send(t, Frame{Type: TypeResponse, Error: &Error{Code: tc.code, Message: "bwrap is missing"}})
		got := rq.read()
		wantMessage(t, got, id, tc.want, "bwrap is missing")
		if got.Outcome != nil || got.Sync != nil {
			t.Fatalf("reply = %+v, want only the error", got)
		}
	}
}

func TestRemoteCommandNodeErrorAfterSyncCarriesTheReport(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run())
	rq.send(remoteFrame("s", "script", "/work/a", "make"))
	rq.stage("s", CommandSyncing, 0)
	report := capturingPush()
	nextCall(t, r.syncs).finish(report, nil)
	s := r.nextSession()
	s.send(t, Frame{Type: TypeResponse, Error: &Error{Code: CodeBusy, Message: "another origin holds the lease on /work/a"}})
	got := rq.read()
	wantMessage(t, got, "s", CodeBusy, "another origin holds the lease on /work/a")
	if got.Outcome != nil {
		t.Fatalf("reply = %+v, want the error without an outcome", got)
	}
	wantPushReport(t, got, report)

	// A reply without an outcome is an error too, and the push still happened.
	rq.send(remoteFrame("e", "script", "/work/a", "make"))
	rq.stage("e", CommandSyncing, 0)
	nextCall(t, r.syncs).finish(report, nil)
	r.nextSession().send(t, Frame{Type: TypeResponse})
	got = rq.read()
	wantMessage(t, got, "e", CodeCommandFailed, "node script answered without an outcome")
	wantPushReport(t, got, report)
}

func TestRemoteCommandCancelWhileDialingKeepsThePushReport(t *testing.T) {
	r := newRemoteRig(t)
	dialing := make(chan struct{}, 1)
	var stuck atomic.Bool
	// Once stuck is set, the next dial to script blocks until its context
	// ends.
	dial := func(ctx context.Context, p Peer) (net.Conn, error) {
		if p.Name != "script" || !stuck.CompareAndSwap(true, false) {
			return r.dial(ctx, p)
		}
		dialing <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r.origin = startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "origin"}), WithPeers(r.config.list, dial), fastPeers(),
		WithProjectSync(fakeSync(r.syncs)))
	c, _ := r.origin.client()
	awaitRemoteNodes(t, c)

	rq := asClient(t, c)
	rq.send(remoteFrame("s", "script", "/work/a", "make"))
	rq.stage("s", CommandSyncing, 0)
	push := nextCall(t, r.syncs)
	stuck.Store(true)
	report := capturingPush()
	push.finish(report, nil)
	select {
	case <-dialing:
	case <-time.After(testTimeout):
		t.Fatal("the command never dialed its node")
	}
	rq.cancel("s")
	if o := wantInterrupted(t, rq.read(), "s", InterruptCancelled); o.Sync == nil || !reflect.DeepEqual(*o.Sync, report) {
		t.Fatalf("outcome sync = %+v, want %+v", o.Sync, report)
	}
}

func TestRemoteCommandCancelAsThePushEndsKeepsItsReport(t *testing.T) {
	r := newRemoteRig(t)
	report := capturingPush()
	pushing := make(chan struct{}, 1)
	// The push completes only once the command is cancelled, as one that
	// finishes the moment the cancel arrives does.
	push := func(ctx context.Context, _ SyncRequest) (SyncReport, error) {
		pushing <- struct{}{}
		<-ctx.Done()
		return report, nil
	}
	r.origin = startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "origin"}), WithPeers(r.config.list, r.dial), fastPeers(),
		WithProjectSync(push))
	c, _ := r.origin.client()
	awaitRemoteNodes(t, c)

	rq := asClient(t, c)
	rq.send(remoteFrame("s", "script", "/work/a", "make"))
	rq.stage("s", CommandSyncing, 0)
	select {
	case <-pushing:
	case <-time.After(testTimeout):
		t.Fatal("the command never pushed")
	}
	rq.cancel("s")
	if o := wantInterrupted(t, rq.read(), "s", InterruptCancelled); o.Sync == nil || !reflect.DeepEqual(*o.Sync, report) {
		t.Fatalf("outcome sync = %+v, want %+v", o.Sync, report)
	}
}

func TestRemoteCommandUncleanNodeDirectoryAfterSyncCarriesTheReport(t *testing.T) {
	r := newRemoteRig(t)
	rq := asClient(t, r.run(WithNodeDirectory(func(Peer, string) string { return "/home/u/../work/a" })))
	rq.send(remoteFrame("s", "script", "/work/a", "make"))
	rq.stage("s", CommandSyncing, 0)
	report := capturingPush()
	nextCall(t, r.syncs).finish(report, nil)
	got := rq.read()
	wantMessage(t, got, "s", CodeCommandFailed, "node script has no clean absolute directory for this project")
	if got.Outcome != nil {
		t.Fatalf("reply = %+v, want the error without an outcome", got)
	}
	wantPushReport(t, got, report)
}

func TestRemoteCommandCancelBeforeThePushHasNoReport(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("script", func(p *Peer) { p.MaxCommands = 2 })
	a := asClient(t, r.run())
	l, _ := r.origin.client()
	b := asClient(t, l)

	// A command without a sync waits at the gate while its directory syncs.
	a.send(remoteFrame("push", "script", "/work/a", "make"))
	a.stage("push", CommandSyncing, 0)
	push := nextCall(t, r.syncs)
	b.send(noSyncFrame("gate", "script", "/work/a", "ls"))
	b.cancel("gate")
	if o := wantInterrupted(t, b.read(), "gate", InterruptCancelled); o.Sync != nil {
		t.Fatalf("outcome sync = %+v, want none without a push", o.Sync)
	}

	push.finish(capturingPush(), nil)
	first := r.nextSession()
	b.send(noSyncFrame("other", "script", "/work/b", "ls"))
	second := r.nextSession()

	// A command that would sync waits for one of the node's slots.
	b.send(remoteFrame("queued", "script", "/work/c", "make"))
	b.stage("queued", CommandQueued, 2)
	b.cancel("queued")
	if o := wantInterrupted(t, b.read(), "queued", InterruptCancelled); o.Sync != nil {
		t.Fatalf("outcome sync = %+v, want none without a push", o.Sync)
	}
	noCalls(t, r.syncs)

	first.send(t, Frame{Type: TypeResponse, Outcome: &CommandOutcome{}})
	wantOutcome(t, a.read(), "push")
	second.send(t, Frame{Type: TypeResponse, Outcome: &CommandOutcome{}})
	wantOutcome(t, b.read(), "other")
}

func TestRemoteCommandsEndWithCoordinator(t *testing.T) {
	r := newRemoteRig(t)
	r.config.edit("n64", func(p *Peer) { p.MaxCommands = 1 })
	c, stop := r.runStoppable()
	a := asClient(t, c)
	l, _ := r.origin.client()
	b := asClient(t, l)
	running := r.started(a, noSyncFrame("a", "n64", "/work/a", "sleep"))
	b.send(noSyncFrame("b", "n64", "/work/a", "make"))
	b.stage("b", CommandQueued, 1)

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	waitContextDone(t, running.ctx, "command running while the coordinator stopped")
	select {
	case <-stopped:
	case <-time.After(testTimeout):
		t.Fatal("shutdown hung")
	}
	noFakeCalls(t, r.calls)
}
