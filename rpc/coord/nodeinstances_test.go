//go:build unix

package coord

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// tapConn is the origin's end of its link to a node. It records each frame
// the origin sends, and while stalled it holds what it read and blocks
// writes, so the node's frames back up.
type tapConn struct {
	net.Conn
	sent func(Frame)

	mu      sync.Mutex
	cond    sync.Cond
	stalled bool
	closed  bool
}

func newTapConn(conn net.Conn, sent func(Frame)) *tapConn {
	c := &tapConn{Conn: conn, sent: sent}
	c.cond.L = &c.mu
	return c
}

// hold waits while c is stalled.
func (c *tapConn) hold() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.stalled && !c.closed {
		c.cond.Wait()
	}
	if c.closed {
		return net.ErrClosed
	}
	return nil
}

func (c *tapConn) stall() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stalled = true
}

func (c *tapConn) resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stalled = false
	c.cond.Broadcast()
}

func (c *tapConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if holdErr := c.hold(); holdErr != nil {
		return 0, holdErr
	}
	return n, err
}

func (c *tapConn) Write(p []byte) (int, error) {
	if err := c.hold(); err != nil {
		return 0, err
	}
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, err
	}
	// The link writes one whole frame per call.
	if f, decodeErr := decodeFrame(bytes.TrimSuffix(p, []byte("\n"))); decodeErr == nil {
		c.sent(f)
	}
	return n, nil
}

func (c *tapConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.cond.Broadcast()
	c.mu.Unlock()
	return c.Conn.Close()
}

// nodeRig is an origin coordinator configured with one node, n64, which it
// reaches through target over tapConns.
type nodeRig struct {
	t      *testing.T
	origin *harness
	config *peerConfig
	target PeerDialFunc
	// refuse fails dials, keeping the origin from relinking.
	refuse atomic.Bool

	mu    sync.Mutex
	conns []*tapConn
	sent  []Frame
}

func newNodeRig(t *testing.T, target PeerDialFunc, opts ...RecoverableOption) *nodeRig {
	t.Helper()
	r := &nodeRig{t: t, target: target, config: &peerConfig{peers: []Peer{{Name: "n64", Destination: "n64.local"}}}}
	base := []RecoverableOption{withNode(Node{NodeID: "origin"}), WithPeers(r.config.list, r.dial), fastPeers(), WithIsolatedInstances()}
	r.origin = startCoordinator(t, nil, launchTimeout, append(base, opts...)...)
	return r
}

func (r *nodeRig) dial(ctx context.Context, p Peer) (net.Conn, error) {
	if r.refuse.Load() {
		return nil, &PeerDialError{State: NodeUnreachable, Err: errors.New("held by the test")}
	}
	conn, err := r.target(ctx, p)
	if err != nil {
		return nil, err
	}
	tap := newTapConn(conn, r.record)
	r.mu.Lock()
	r.conns = append(r.conns, tap)
	r.mu.Unlock()
	return tap, nil
}

func (r *nodeRig) record(f Frame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, f)
}

// count returns how many frames of type kind the origin sent the node.
func (r *nodeRig) count(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int
	for _, f := range r.sent {
		if f.Type == kind {
			n++
		}
	}
	return n
}

// waitSent polls until the origin sent at least n frames of type kind.
func (r *nodeRig) waitSent(kind string, n int) {
	r.t.Helper()
	deadline := time.Now().Add(testTimeout)
	for r.count(kind) < n {
		if time.Now().After(deadline) {
			r.t.Fatalf("origin sent %d %s frames, want %d", r.count(kind), kind, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// conn returns the origin's current connection to the node.
func (r *nodeRig) conn() *tapConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conns[len(r.conns)-1]
}

// cut closes the current connection and keeps the origin from relinking
// until refuse is cleared.
func (r *nodeRig) cut() {
	r.t.Helper()
	r.refuse.Store(true)
	if err := r.conn().Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		r.t.Fatal(err)
	}
}

// client connects a client to the origin with ops in its hello.
func (r *nodeRig) client(ops ...string) *Link {
	r.t.Helper()
	return dialWith(r.t, r.origin, Frame{Role: RoleClient, Operations: ops})
}

func dialWith(t *testing.T, h *harness, hello Frame) *Link {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
		link, _, err := Dial(ctx, h.path, hello)
		cancel()
		if err == nil {
			t.Cleanup(func() { _ = link.Close() })
			return link
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startN64 runs the coordinator a nodeRig links to.
func startN64(t *testing.T, opts ...RecoverableOption) *harness {
	t.Helper()
	node := startCoordinator(t, nil, launchTimeout, append([]RecoverableOption{withNode(Node{NodeID: "n64", Sandbox: true}), WithIsolatedInstances(), allowPeerStarts()}, opts...)...)
	node.client()
	return node
}

// linkedNode runs a node with one instance and an origin linked to it, and
// returns once the origin lists the instance.
func linkedNode(t *testing.T, nodeOpts ...RecoverableOption) (*nodeRig, *harness, Instance, *fakeWorker) {
	t.Helper()
	node := startN64(t, nodeOpts...)
	nc, _ := node.client()
	inst, w := node.start(nc, "remote")
	r := newNodeRig(t, unixDialer(node.path))
	waitInstance(t, r.client(OperationInstanceNodes), inst.ID, isLinked)
	return r, node, inst, w
}

// waitInstance polls c's listing until the instance id, or nil when it is
// absent, satisfies ok. c must have nothing else to read.
func waitInstance(t *testing.T, c *Link, id string, ok func(*Instance) bool) *Instance {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		list := request(t, c, Frame{Type: TypeListInstances, ID: uuid.NewString()})
		var found *Instance
		if i := slices.IndexFunc(list.Instances, func(in Instance) bool { return in.ID == id }); i >= 0 {
			found = &list.Instances[i]
		}
		if ok(found) {
			return found
		}
		if time.Now().After(deadline) {
			t.Fatalf("instance %s never matched: %+v", id, list.Instances)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func isLinked(in *Instance) bool {
	return in != nil && in.LinkState == LinkConnected
}

func listedAs(state string) func(*Instance) bool {
	return func(in *Instance) bool { return in != nil && in.LinkState == state }
}

// nextUpdate reads c's frames until an instance_update for id that ok
// accepts.
func nextUpdate(t *testing.T, c *Link, id string, ok func(Frame) bool) Frame {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		f := readFrame(t, c)
		if f.Type == TypeInstanceUpdate && f.InstanceID == id && ok(f) {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatalf("no matching update for %s; last frame %+v", id, f)
		}
	}
}

// awaitUpdates reads c's frames until each instance in want got an
// instance_update its check accepts, in any order.
func awaitUpdates(t *testing.T, c *Link, want map[string]func(Frame) bool) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for len(want) > 0 {
		f := readFrame(t, c)
		if ok := want[f.InstanceID]; f.Type == TypeInstanceUpdate && ok != nil && ok(f) {
			delete(want, f.InstanceID)
		}
		if time.Now().After(deadline) {
			t.Fatalf("updates still missing for %d instances", len(want))
		}
	}
}

func anyUpdate(Frame) bool { return true }

func linkedAs(state string) func(Frame) bool {
	return func(f Frame) bool {
		return f.Instance != nil && f.Instance.LinkState == state && f.Instance.Node == "n64"
	}
}

func isRemoval(f Frame) bool {
	return f.Instance == nil && f.Error != nil && f.Error.Code == CodeNotFound
}

// remoteRequests are the requests a client may send for instance id.
func remoteRequests(id string) []Frame {
	return []Frame{
		{Type: TypeAttach, ID: "attach", InstanceID: id},
		{Type: TypeCommand, ID: "command", InstanceID: id, Command: json.RawMessage(`{"type":"get_state"}`)},
		{Type: TypeStopInstance, ID: "stop", InstanceID: id},
	}
}

func shortenRegisterGrace(t *testing.T, d time.Duration) {
	t.Helper()
	grace := remoteRegisterGrace
	remoteRegisterGrace = d
	t.Cleanup(func() { remoteRegisterGrace = grace })
}

// scriptNode plays a node coordinator. It welcomes each link with its
// current generation and ops, answers list_nodes, and hands every other
// frame but pongs to the test.
type scriptNode struct {
	links chan *scriptLink
	// clock, when set before the first link, is the node's own clock in the
	// status it reports.
	clock func() time.Time

	mu         sync.Mutex
	ops        []string
	generation string
}

// scriptLink is one link to a scriptNode. frames is closed with the link.
type scriptLink struct {
	link   *Link
	frames chan Frame
}

func newScriptNode(generation string, ops ...string) *scriptNode {
	return &scriptNode{ops: ops, links: make(chan *scriptLink, 16), generation: generation}
}

// restart gives later links a new generation, as a restarted coordinator has.
func (n *scriptNode) restart(generation string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.generation = generation
}

// offer gives later links ops, as the node reached with another key offers.
func (n *scriptNode) offer(ops ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ops = ops
}

func (n *scriptNode) serve(_ Peer, link *Link) {
	hello, err := link.Read()
	if err != nil || hello.Role != RolePeer {
		return
	}
	n.mu.Lock()
	generation, ops := n.generation, n.ops
	n.mu.Unlock()
	if link.Send(Frame{Type: TypeWelcome, Version: Version, Role: RolePeer, Generation: generation, Operations: ops}) != nil {
		return
	}
	s := &scriptLink{link: link, frames: make(chan Frame, 64)}
	n.links <- s
	defer close(s.frames)
	for {
		f, err := link.Read()
		if err != nil {
			return
		}
		switch f.Type {
		case TypeListNodes:
			self := Node{NodeID: "script", Git: true, Local: true}
			if n.clock != nil {
				self.LastContact = n.clock()
			}
			if link.Send(Frame{Type: TypeResponse, ID: f.ID, Nodes: []Node{self}}) != nil {
				return
			}
		case TypePong:
		default:
			s.frames <- f
		}
	}
}

func (n *scriptNode) next(t *testing.T) *scriptLink {
	t.Helper()
	select {
	case s := <-n.links:
		return s
	case <-time.After(testTimeout):
		t.Fatal("the origin didn't link to the node")
		return nil
	}
}

// expect reads the origin's frames until one of type kind.
func (s *scriptLink) expect(t *testing.T, kind string) Frame {
	t.Helper()
	timeout := time.After(testTimeout)
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				t.Fatalf("link closed before %s", kind)
			}
			if f.Type == kind {
				return f
			}
		case <-timeout:
			t.Fatalf("no %s from the origin", kind)
		}
	}
}

// list answers the origin's watch_instances with instances.
func (s *scriptLink) list(t *testing.T, instances ...Instance) {
	t.Helper()
	watch := s.expect(t, TypeWatchInstances)
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: watch.ID, Instances: instances})
}

// scriptedInstance links an origin to a script node that lists one
// instance, and returns once a client sees it.
func scriptedInstance(t *testing.T, opts ...RecoverableOption) (*nodeRig, *scriptNode, *scriptLink, Instance) {
	t.Helper()
	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	r := newNodeRig(t, pipeDialer(n.serve), opts...)
	inst := Instance{ID: "remote", SessionID: "remote-session", LinkState: LinkConnected}
	s := n.next(t)
	s.list(t, inst)
	waitInstance(t, r.client(OperationInstanceNodes), inst.ID, isLinked)
	return r, n, s, inst
}

// answerAttach answers the origin's attach as the node does.
func (s *scriptLink) answerAttach(t *testing.T, attach Frame, inst Instance) {
	t.Helper()
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: attach.ID, InstanceID: inst.ID, SessionID: inst.SessionID})
}

func TestNodeInstancesReachOnlyOptedInClients(t *testing.T) {
	r, node, remote, _ := linkedNode(t)
	plain := r.client()
	local, _ := r.origin.start(plain, "local")
	watcher := r.client(OperationInstanceNodes)

	got := request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	if got.Error != nil || len(got.Instances) != 2 {
		t.Fatalf("watch = %+v (error %v), want the local and the remote instance", got.Instances, got.Error)
	}
	for _, in := range got.Instances {
		switch {
		case in.ID == remote.ID && in.Node == "n64" && in.LinkState == LinkConnected && in.SessionID == remote.SessionID:
		case in.ID == local.ID && in.Node == "":
		default:
			t.Fatalf("watched instance %+v", in)
		}
	}
	nc, _ := node.client()
	second, _ := node.start(nc, "second")
	if f := nextUpdate(t, watcher, second.ID, anyUpdate); f.Instance == nil || f.Instance.Node != "n64" || f.Error != nil {
		t.Fatalf("update for the node's new instance = %+v", f)
	}

	if list := request(t, plain, Frame{Type: TypeListInstances, ID: "list"}); len(list.Instances) != 1 || list.Instances[0].ID != local.ID {
		t.Fatalf("client without the opt-in lists %+v, want only the local instance", list.Instances)
	}
	p := dialPeer(t, r.origin)
	if list := p.request(Frame{Type: TypeListInstances, ID: "list"}); len(list.Instances) != 1 || list.Instances[0].ID != local.ID {
		t.Fatalf("peer lists %+v, want only the local instance", list.Instances)
	}
	for _, f := range remoteRequests(remote.ID) {
		wantMessage(t, request(t, plain, f), f.ID, CodeNotFound, "instance not found")
		wantMessage(t, p.request(f), f.ID, CodeNotFound, "instance not found")
	}
	for _, kind := range []string{TypeAttach, TypeCommand, TypeStopInstance} {
		if n := r.count(kind); n != 0 {
			t.Fatalf("origin sent the node %d %s frames", n, kind)
		}
	}
}

func TestNodeInstanceSummaryFollowsClientOptIns(t *testing.T) {
	r, _, remote, w := linkedNode(t)
	prompts := r.client(OperationInstanceNodes, OperationInstancePrompts)
	plain := r.client(OperationInstanceNodes)
	named := remote
	named.FirstPrompt = "Fix the picker"
	mustSend(t, w.link, Frame{Type: TypeRegister, Instance: &named})

	got := waitInstance(t, prompts, remote.ID, func(in *Instance) bool { return in != nil && in.FirstPrompt == named.FirstPrompt })
	if got.Node != "n64" {
		t.Fatalf("instance = %+v, want node n64", got)
	}
	if got := waitInstance(t, plain, remote.ID, isLinked); got.FirstPrompt != "" || got.Node != "n64" {
		t.Fatalf("client without the prompt option got %+v", got)
	}
}

func TestNodeInstanceAttachSharesOneSubscription(t *testing.T) {
	r, _, remote, w := linkedNode(t)
	a := r.client(OperationInstanceNodes)
	b := r.client(OperationInstanceNodes)
	attach := Frame{Type: TypeAttach, ID: "attach", InstanceID: remote.ID}
	got := request(t, a, attach)
	if got.Error != nil || got.Instance == nil || got.Instance.ID != remote.ID || got.Instance.Node != "n64" || got.SessionID != remote.SessionID {
		t.Fatalf("attach = %+v (error %v)", got, got.Error)
	}

	event := func(offset uint64, links ...*Link) {
		t.Helper()
		position := Position{InstanceID: remote.ID, Epoch: "epoch", Offset: offset}
		payload := fmt.Sprintf(`{"type":"message","n":%d}`, offset)
		mustSend(t, w.link, Frame{Type: TypeEvent, Position: &position, Event: json.RawMessage(payload)})
		for _, l := range links {
			ev := readFrame(t, l)
			if ev.Type != TypeEvent || ev.InstanceID != remote.ID || ev.SessionID != remote.SessionID || ev.Position == nil || *ev.Position != position || string(ev.Event) != payload {
				t.Fatalf("event = %+v, want %s at %+v", ev, payload, position)
			}
		}
	}
	event(1, a)

	if got := request(t, b, attach); got.Error != nil || got.Instance == nil || got.Instance.Node != "n64" {
		t.Fatalf("second attach = %+v (error %v)", got, got.Error)
	}
	if n := r.count(TypeAttach); n != 1 {
		t.Fatalf("origin sent %d attach frames, want one shared subscription", n)
	}
	event(2, a, b)

	if got := request(t, a, Frame{Type: TypeDetach, ID: "detach", InstanceID: remote.ID}); got.Error != nil {
		t.Fatalf("detach = %+v", got.Error)
	}
	if n := r.count(TypeDetach); n != 0 {
		t.Fatalf("origin detached on the node with a client still attached")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	r.waitSent(TypeDetach, 1)
	time.Sleep(quietPeriod)
	if n := r.count(TypeDetach); n != 1 {
		t.Fatalf("origin sent %d detach frames, want one", n)
	}
}

func TestNodeInstanceCommandsCrossUnchanged(t *testing.T) {
	r, _, remote, w := linkedNode(t)
	c := r.client(OperationInstanceNodes)
	relay := func(id, command string, reply Frame) Frame {
		t.Helper()
		requestID := uuid.NewString()
		mustSend(t, c, Frame{Type: TypeCommand, ID: id, RequestID: requestID, InstanceID: remote.ID, Command: json.RawMessage(command)})
		routed := nextCommand(t, w)
		if routed.Type != TypeCommand || routed.InstanceID != remote.ID || routed.RequestID != requestID || string(routed.Command) != command {
			t.Fatalf("worker got %+v, want %s with request_id %s", routed, command, requestID)
		}
		reply.Type, reply.ID = TypeResponse, routed.ID
		mustSend(t, w.link, reply)
		got := readFrame(t, c)
		if got.Type != TypeResponse || got.ID != id || got.RequestID != requestID || got.InstanceID != remote.ID {
			t.Fatalf("reply = %+v, want the answer to %s", got, id)
		}
		return got
	}

	const replay = `{"events":[{"type":"message","text":"hi"}],"position":{"instance_id":"x","epoch":"e","offset":7}}`
	if got := relay("replay", `{"type":"replay_events","args":{"after":3}}`, Frame{Result: json.RawMessage(replay)}); got.Error != nil || string(got.Result) != replay {
		t.Fatalf("replay result = %s (error %v), want %s", got.Result, got.Error, replay)
	}
	refusal := Error{Code: CodeBusy, Message: "a run is active"}
	if got := relay("busy", `{"type":"prompt","args":{"text":"hi"}}`, Frame{Error: &refusal}); got.Error == nil || *got.Error != refusal {
		t.Fatalf("worker error = %v, want %v", got.Error, refusal)
	}

	// The node checks the session of a guarded stop, so it must cross.
	stale := request(t, c, Frame{Type: TypeStopInstance, ID: "stale", InstanceID: remote.ID, SessionID: uuid.NewString()})
	wantMessage(t, stale, "stale", CodeConflict, "instance switched sessions; select it again")
	wantNoCommand(t, w, remote)

	mustSend(t, c, Frame{Type: TypeStopInstance, ID: "stop", InstanceID: remote.ID})
	stop := nextCommand(t, w)
	if stop.Type != TypeCommand || string(stop.Command) != `{"type":"shutdown"}` {
		t.Fatalf("stop reached the worker as %+v", stop)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if got := readFrame(t, c); got.ID != "stop" || got.Error != nil || string(got.Result) != `{"ok":true}` {
		t.Fatalf("stop reply = %+v (error %v)", got, got.Error)
	}
}

func TestOlderNodeRefusesAStopInSession(t *testing.T) {
	r, _, s, inst := scriptedInstance(t)
	c := r.client(OperationInstanceNodes)
	for _, f := range []Frame{
		{Type: TypeStopInstance, ID: "guarded", InstanceID: inst.ID, SessionID: inst.SessionID},
		{Type: TypeStopInstance, ID: "restart", InstanceID: inst.ID, SessionID: inst.SessionID, Restart: true},
	} {
		wantMessage(t, request(t, c, f), f.ID, CodeUnavailable, "node n64 runs an older Tau that can't stop an instance in a session; update it")
	}
	if n := r.count(TypeStopInstance); n != 0 {
		t.Fatalf("origin sent the node %d stop frames", n)
	}

	mustSend(t, c, Frame{Type: TypeStopInstance, ID: "stop", InstanceID: inst.ID})
	if stop := s.expect(t, TypeStopInstance); stop.SessionID != "" || stop.Restart {
		t.Fatalf("plain stop relayed as %+v", stop)
	}
}

func TestNodeUnsafeInstanceIsRefusedAtTheOrigin(t *testing.T) {
	// Without a peer start check the node doesn't offer unsafe_on_node.
	node := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "n64", Sandbox: true}), WithIsolatedInstances())
	nc, _ := node.client()
	mustSend(t, nc, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe", RequestID: newLaunchID(), CWD: node.cwd})
	node.nextWorker()
	started := readFrame(t, nc)
	if started.Error != nil || started.Instance == nil || !started.Instance.Unsafe {
		t.Fatalf("unsafe start = %+v (error %v)", started, started.Error)
	}
	r := newNodeRig(t, unixDialer(node.path))
	c := r.client(OperationInstanceNodes)
	if got := waitInstance(t, c, started.Instance.ID, isLinked); !got.Unsafe || got.Node != "n64" {
		t.Fatalf("listed %+v, want it marked unsafe", got)
	}
	const refusal = "instance runs outside the sandbox on n64; control it from that machine"
	for _, f := range remoteRequests(started.Instance.ID) {
		wantMessage(t, request(t, c, f), f.ID, CodeUnauthorized, refusal)
	}
	for _, kind := range []string{TypeAttach, TypeCommand, TypeStopInstance} {
		if n := r.count(kind); n != 0 {
			t.Fatalf("origin sent the node %d %s frames", n, kind)
		}
	}
}

func TestNodeUnsafeInstanceIsControlledThroughTheOrigin(t *testing.T) {
	node := startN64(t)
	nc, _ := node.client()
	mustSend(t, nc, Frame{Type: TypeStartUnsafeInstance, ID: "unsafe", RequestID: newLaunchID(), CWD: node.cwd})
	w := node.nextWorker()
	started := readFrame(t, nc)
	if started.Error != nil || started.Instance == nil || !started.Instance.Unsafe {
		t.Fatalf("unsafe start = %+v (error %v)", started, started.Error)
	}
	id := started.Instance.ID
	r := newNodeRig(t, unixDialer(node.path))
	c := r.client(OperationInstanceNodes)
	waitInstance(t, c, id, isLinked)

	if got := request(t, c, Frame{Type: TypeAttach, ID: "attach", InstanceID: id}); got.Error != nil || got.Instance == nil || !got.Instance.Unsafe || got.Instance.Node != "n64" {
		t.Fatalf("attach = %+v (error %v)", got, got.Error)
	}
	requestID := uuid.NewString()
	mustSend(t, c, Frame{Type: TypeCommand, ID: "command", RequestID: requestID, InstanceID: id, Command: json.RawMessage(`{"type":"get_state"}`)})
	routed := nextCommand(t, w)
	if routed.RequestID != requestID || string(routed.Command) != `{"type":"get_state"}` {
		t.Fatalf("worker got %+v, want the command", routed)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: routed.ID, Result: json.RawMessage(`{}`)})
	if got := readFrame(t, c); got.ID != "command" || got.Error != nil || got.RequestID != requestID {
		t.Fatalf("command reply = %+v (error %v)", got, got.Error)
	}
	mustSend(t, c, Frame{Type: TypeStopInstance, ID: "stop", InstanceID: id})
	stop := nextCommand(t, w)
	if string(stop.Command) != `{"type":"shutdown"}` {
		t.Fatalf("stop reached the worker as %+v", stop)
	}
	mustSend(t, w.link, Frame{Type: TypeResponse, ID: stop.ID, Result: json.RawMessage(`{"ok":true}`)})
	if got := readFrame(t, c); got.ID != "stop" || got.Error != nil {
		t.Fatalf("stop reply = %+v (error %v)", got, got.Error)
	}
}

func TestNodeUnsafeResumeOnARealNode(t *testing.T) {
	node := startN64(t)
	r := newNodeRig(t, unixDialer(node.path))
	r.waitSent(TypeWatchInstances, 1)
	c := r.client(OperationInstanceNodes)
	session := uuid.NewString()
	resume := Frame{Type: TypeStartUnsafeInstance, ID: "resume", RequestID: newLaunchID(), CWD: node.cwd, SessionID: session, Node: "n64"}
	mustSend(t, c, resume)
	launched := node.nextWorker()
	if !launched.req.Unsafe || !launched.req.Linked || launched.req.SessionID != session || launched.req.LaunchRequestID != resume.RequestID {
		t.Fatalf("node launched %+v, want session %s outside the sandbox", launched.req, session)
	}
	started := readFrame(t, c)
	if started.Error != nil || started.Instance == nil || !started.Instance.Unsafe || started.Instance.Node != "n64" || started.RequestID != resume.RequestID {
		t.Fatalf("start = %+v (error %v)", started, started.Error)
	}
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d sandboxed starts", n)
	}
}

func TestNodeLinkLossLeavesInstancesUnreachable(t *testing.T) {
	r, node, remote, w := linkedNode(t)
	plain := r.client()
	local, lw := r.origin.start(plain, "local")
	watcher := r.client(OperationInstanceNodes)
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	attached := r.client(OperationInstanceNodes)
	if got := request(t, attached, Frame{Type: TypeAttach, ID: "first", InstanceID: remote.ID}); got.Error != nil {
		t.Fatalf("attach = %+v", got.Error)
	}
	requestID := uuid.NewString()
	mustSend(t, attached, Frame{Type: TypeCommand, ID: "prompt", RequestID: requestID, InstanceID: remote.ID, Command: json.RawMessage(`{"type":"prompt"}`)})
	if routed := nextCommand(t, w); routed.RequestID != requestID {
		t.Fatalf("worker got %+v, want the prompt", routed)
	}

	r.cut()
	resp := readFrame(t, attached)
	wantMessage(t, resp, "prompt", CodeOutcomeUnknown, "link to node n64 was lost after the request was sent; its outcome is unknown")
	if resp.RequestID != requestID || resp.InstanceID != remote.ID {
		t.Fatalf("outcome unknown reply = %+v", resp)
	}
	ev := readFrame(t, attached)
	if ev.Type != TypeEvent || ev.InstanceID != remote.ID || ev.Error == nil || ev.Error.Code != CodeNodeLinkLost ||
		ev.Error.Message != "link to node n64 was lost; the instance may still be running" {
		t.Fatalf("attached client got %+v (error %v), want the end of its subscription", ev, ev.Error)
	}
	nextUpdate(t, watcher, remote.ID, linkedAs(LinkUnreachable))
	for _, f := range remoteRequests(remote.ID) {
		wantMessage(t, request(t, attached, f), f.ID, CodeUnavailable, "node n64 is unreachable")
	}

	mustSend(t, plain, Frame{Type: TypeCommand, ID: "local", InstanceID: local.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	routed := nextCommand(t, lw)
	mustSend(t, lw.link, Frame{Type: TypeResponse, ID: routed.ID, Result: json.RawMessage(`{}`)})
	if got := readFrame(t, plain); got.ID != "local" || got.Error != nil {
		t.Fatalf("local command reply = %+v (error %v)", got, got.Error)
	}
	nc, _ := node.client()
	if list := request(t, nc, Frame{Type: TypeListInstances, ID: "list"}); len(list.Instances) != 1 || list.Instances[0].LinkState != LinkConnected {
		t.Fatalf("node lists %+v, want its worker still connected", list.Instances)
	}

	r.refuse.Store(false)
	nextUpdate(t, watcher, remote.ID, linkedAs(LinkConnected))
	if got := request(t, attached, Frame{Type: TypeAttach, ID: "again", InstanceID: remote.ID}); got.Error != nil || got.Instance == nil {
		t.Fatalf("attach after relinking = %+v (error %v)", got, got.Error)
	}
}

func TestRestartedNodeKeepsMissingInstancesForAWhile(t *testing.T) {
	shortenRegisterGrace(t, 300*time.Millisecond)
	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	r := newNodeRig(t, pipeDialer(n.serve))
	watcher := r.client(OperationInstanceNodes)
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	gone := Instance{ID: "gone", SessionID: "gone-session", LinkState: LinkConnected}
	back := Instance{ID: "back", SessionID: "back-session", LinkState: LinkConnected}
	n.next(t).list(t, gone, back)
	awaitUpdates(t, watcher, map[string]func(Frame) bool{gone.ID: linkedAs(LinkConnected), back.ID: linkedAs(LinkConnected)})

	n.restart("second")
	r.cut()
	awaitUpdates(t, watcher, map[string]func(Frame) bool{gone.ID: linkedAs(LinkUnreachable), back.ID: linkedAs(LinkUnreachable)})
	r.refuse.Store(false)
	s := n.next(t)
	s.list(t)
	// back's worker registers with the restarted node within the grace period.
	mustSend(t, s.link, Frame{Type: TypeInstanceUpdate, InstanceID: back.ID, SessionID: back.SessionID, Instance: &back})
	awaitUpdates(t, watcher, map[string]func(Frame) bool{gone.ID: linkedAs(LinkDisconnected), back.ID: linkedAs(LinkConnected)})

	deadline := time.Now().Add(testTimeout)
	for {
		f := readFrame(t, watcher)
		if f.Type == TypeInstanceUpdate && f.InstanceID == back.ID && f.Instance == nil {
			t.Fatalf("registered instance was removed: %+v", f)
		}
		if f.Type == TypeInstanceUpdate && f.InstanceID == gone.ID && isRemoval(f) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing instance was never removed")
		}
	}
	// One grace period covers both, so back's fate is settled.
	probe := r.client(OperationInstanceNodes)
	if got := waitInstance(t, probe, back.ID, func(in *Instance) bool { return in != nil }); got.LinkState != LinkConnected {
		t.Fatalf("registered instance = %+v, want it connected", got)
	}
	waitInstance(t, probe, gone.ID, func(in *Instance) bool { return in == nil })
}

func TestNodeInstanceGoneWhileAwayIsRemoved(t *testing.T) {
	n := newScriptNode("same", TypeListNodes, TypeWatchInstances)
	r := newNodeRig(t, pipeDialer(n.serve))
	watcher := r.client(OperationInstanceNodes)
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	gone := Instance{ID: "gone", SessionID: "gone-session", LinkState: LinkConnected}
	n.next(t).list(t, gone)
	nextUpdate(t, watcher, gone.ID, linkedAs(LinkConnected))

	r.cut()
	nextUpdate(t, watcher, gone.ID, linkedAs(LinkUnreachable))
	r.refuse.Store(false)
	n.next(t).list(t)
	if f := nextUpdate(t, watcher, gone.ID, anyUpdate); !isRemoval(f) {
		t.Fatalf("update = %+v (error %v), want the instance removed at once", f, f.Error)
	}
}

func TestRemovedNodeTakesItsInstances(t *testing.T) {
	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	r := newNodeRig(t, pipeDialer(n.serve))
	watcher := r.client(OperationInstanceNodes)
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	inst := Instance{ID: "remote", SessionID: "remote-session", LinkState: LinkConnected}
	n.next(t).list(t, inst)
	nextUpdate(t, watcher, inst.ID, linkedAs(LinkConnected))

	r.config.mu.Lock()
	r.config.peers = nil
	r.config.mu.Unlock()
	if f := nextUpdate(t, watcher, inst.ID, anyUpdate); !isRemoval(f) {
		t.Fatalf("update = %+v (error %v), want the instance removed, not unreachable", f, f.Error)
	}
}

func TestStalledNodeLinkIsClosedByTheNodesBound(t *testing.T) {
	node := startN64(t)
	nc, _ := node.client()
	remote, w := node.start(nc, "remote")
	// Only the node can end this link: the origin's probe waits longer than
	// the test runs.
	patient := func(co *coordinator) {
		co.peerTiming.probeInterval, co.peerTiming.probeTimeout = time.Minute, time.Minute
	}
	r := newNodeRig(t, unixDialer(node.path), patient)
	waitInstance(t, r.client(OperationInstanceNodes), remote.ID, isLinked)
	watcher := r.client(OperationInstanceNodes)
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	// This client stops reading too, so the origin may drop it later.
	if got := request(t, r.client(OperationInstanceNodes), Frame{Type: TypeAttach, ID: "attach", InstanceID: remote.ID}); got.Error != nil {
		t.Fatalf("attach = %+v", got.Error)
	}
	plain := r.client()
	local, lw := r.origin.start(plain, "local")
	observer := dialPeer(t, node)
	if got := observer.request(Frame{Type: TypeAttach, ID: "observe", InstanceID: remote.ID}); got.Error != nil {
		t.Fatalf("observer attach = %+v", got.Error)
	}

	r.conn().stall()
	event := eventFrame(32 << 10)
	for i := range 200 {
		mustSend(t, w.link, event)
		if f := observer.next(); f.Type != TypeEvent {
			t.Fatalf("observer got %+v after %d events", f, i)
		}
	}
	start := time.Now()
	mustSend(t, plain, Frame{Type: TypeCommand, ID: "local", InstanceID: local.ID, Command: json.RawMessage(`{"type":"get_state"}`)})
	routed := nextCommand(t, lw)
	mustSend(t, lw.link, Frame{Type: TypeResponse, ID: routed.ID, Result: json.RawMessage(`{}`)})
	if got := readFrame(t, plain); got.ID != "local" || got.Error != nil {
		t.Fatalf("local command reply = %+v (error %v)", got, got.Error)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("local command took %v with a stalled node link", elapsed)
	}

	r.conn().resume()
	nextUpdate(t, watcher, remote.ID, linkedAs(LinkUnreachable))
}

func TestSavedSessionsOnNode(t *testing.T) {
	sessions := []SessionSummary{{ID: uuid.NewString(), Name: "Fix the picker", LastModified: "2026-12-02T00:00:00Z", MessageCount: 4}}
	node := startN64(t, WithSessionList(func(context.Context, string) ([]SessionSummary, error) { return sessions, nil }))
	r := newNodeRig(t, unixDialer(node.path))
	r.waitSent(TypeWatchInstances, 1)
	c := r.client(OperationInstanceNodes)
	got := request(t, c, Frame{Type: TypeListSessions, ID: "list", CWD: node.cwd, Node: "n64"})
	if got.Error != nil || !reflect.DeepEqual(got.Sessions, sessions) {
		t.Fatalf("list_sessions = %+v (error %v), want %+v", got.Sessions, got.Error, sessions)
	}

	launchID := newLaunchID()
	sessionID := uuid.NewString()
	resume := Frame{Type: TypeStartInstance, ID: "resume", RequestID: launchID, CWD: node.cwd, SessionID: sessionID, Node: "n64"}
	mustSend(t, c, resume)
	launched := node.nextWorker()
	if launched.req.LaunchRequestID != launchID || launched.req.SessionID != sessionID || launched.req.Unsafe {
		t.Fatalf("node launched %+v, want session %s under launch %s in the sandbox", launched.req, sessionID, launchID)
	}
	started := readFrame(t, c)
	if started.Error != nil || started.RequestID != launchID || started.Instance == nil || started.Instance.ID != launched.req.InstanceID || started.Instance.Node != "n64" {
		t.Fatalf("start = %+v (error %v)", started, started.Error)
	}

	probe := r.client(OperationInstanceNodes)
	id := started.Instance.ID
	waitInstance(t, probe, id, isLinked)
	r.cut()
	waitInstance(t, probe, id, listedAs(LinkUnreachable))
	r.refuse.Store(false)
	waitInstance(t, probe, id, isLinked)
	resume.ID = "retry"
	again := request(t, c, resume)
	if again.Error != nil || again.Instance == nil || again.Instance.ID != id || again.Instance.Node != "n64" {
		t.Fatalf("retry = %+v (error %v), want instance %s", again, again.Error, id)
	}
	select {
	case w := <-node.workers:
		t.Fatalf("retry launched %+v", w.req)
	default:
	}
}

func TestSavedSessionRefusalsOnNode(t *testing.T) {
	node := startN64(t, WithSessionList(noSessions))
	r := newNodeRig(t, unixDialer(node.path))
	r.waitSent(TypeWatchInstances, 1)
	c := r.client(OperationInstanceNodes)
	plain := r.client()
	resume := func(id string, change func(*Frame)) Frame {
		f := Frame{Type: TypeStartInstance, ID: id, RequestID: newLaunchID(), CWD: node.cwd, SessionID: uuid.NewString(), Node: "n64"}
		change(&f)
		return f
	}
	same := func(*Frame) {}
	for _, tc := range []struct {
		link *Link
		f    Frame
		code string
		msg  string
	}{
		{c, resume("new", func(f *Frame) { f.SessionID = "" }), CodeUnavailable, "project sync is unavailable here; start with no_sync to use the node's own copy"},
		{c, resume("elsewhere", func(f *Frame) { f.Node = "elsewhere" }), CodeNotFound, "node not found"},
		{plain, resume("plain", same), CodeNotFound, "node not found"},
		{c, Frame{Type: TypeListSessions, ID: "list-elsewhere", CWD: node.cwd, Node: "elsewhere"}, CodeNotFound, "node not found"},
		{plain, Frame{Type: TypeListSessions, ID: "list-plain", CWD: node.cwd, Node: "n64"}, CodeNotFound, "node not found"},
	} {
		wantMessage(t, request(t, tc.link, tc.f), tc.f.ID, tc.code, tc.msg)
	}
	if n := r.count(TypeStartInstance) + r.count(TypeListSessions); n != 0 {
		t.Fatalf("origin relayed %d refused requests", n)
	}

	r.cut()
	waitNode(t, c, "n64", func(n Node) bool { return n.State != NodeConnected })
	wantMessage(t, request(t, c, resume("down", same)), "down", CodeUnavailable, "node n64 is unreachable")
	wantMessage(t, request(t, c, Frame{Type: TypeListSessions, ID: "list-down", CWD: node.cwd, Node: "n64"}), "list-down", CodeUnavailable,
		"node n64 is unreachable")
}

func TestNodeInstanceBoundsAndOwnership(t *testing.T) {
	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	r := newNodeRig(t, pipeDialer(n.serve))
	plain := r.client()
	local, _ := r.origin.start(plain, "local")
	listing := []Instance{{ID: local.ID, SessionID: "taken", LinkState: LinkConnected}}
	for i := range maxNodeInstances + 1 {
		listing = append(listing, Instance{ID: fmt.Sprintf("i%03d", i), LinkState: LinkConnected})
	}
	n.next(t).list(t, listing...)

	c := r.client(OperationInstanceNodes)
	waitInstance(t, c, "i000", isLinked)
	list := request(t, c, Frame{Type: TypeListInstances, ID: "list"})
	var remotes int
	for _, in := range list.Instances {
		switch {
		case in.ID == local.ID:
			if in.Node != "" || in.SessionID != local.SessionID {
				t.Fatalf("local instance = %+v, want it untouched by the node's", in)
			}
		case in.Node == "n64":
			remotes++
		}
	}
	if remotes != maxNodeInstances {
		t.Fatalf("origin lists %d of the node's instances, want %d", remotes, maxNodeInstances)
	}
	if extra := fmt.Sprintf("i%03d", maxNodeInstances); slices.ContainsFunc(list.Instances, func(in Instance) bool { return in.ID == extra }) {
		t.Fatalf("origin lists %s beyond the bound", extra)
	}
}

func TestNodeWithoutWatchGetsNoInstanceTraffic(t *testing.T) {
	n := newScriptNode("old", TypeListNodes)
	r := newNodeRig(t, pipeDialer(n.serve))
	s := n.next(t)
	c := r.client(OperationInstanceNodes)
	waitNode(t, c, "n64", inState(NodeConnected))
	resume := Frame{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: t.TempDir(), SessionID: uuid.NewString(), Node: "n64"}
	wantMessage(t, request(t, c, resume), "resume", CodeUnavailable, "node n64 is unreachable")
	select {
	case f := <-s.frames:
		t.Fatalf("origin sent the node %+v", f)
	case <-time.After(quietPeriod):
	}
	if list := request(t, c, Frame{Type: TypeListInstances, ID: "list"}); len(list.Instances) != 0 {
		t.Fatalf("origin lists %+v for a node it can't watch", list.Instances)
	}
}

func TestNodeDetachDuringAttachSticks(t *testing.T) {
	r, _, s, inst := scriptedInstance(t)
	c := r.client(OperationInstanceNodes)
	request(t, c, Frame{Type: TypeWatchInstances, ID: "watch"})
	mustSend(t, c, Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID})
	attach := s.expect(t, TypeAttach)

	mustSend(t, c, Frame{Type: TypeDetach, ID: "detach", InstanceID: inst.ID})
	wantMessage(t, readFrame(t, c), "attach", CodeUnavailable, "detached before the attach completed")
	if got := readFrame(t, c); got.ID != "detach" || got.Error != nil {
		t.Fatalf("detach = %+v (error %v)", got, got.Error)
	}
	s.answerAttach(t, attach, inst)
	s.expect(t, TypeDetach)

	// The update follows the event on the node's link, so the client has the
	// event by the time it has the update.
	working := inst
	working.State = StateWorking
	mustSend(t, s.link, Frame{Type: TypeEvent, InstanceID: inst.ID, SessionID: inst.SessionID, Event: json.RawMessage(`{"type":"message"}`)})
	mustSend(t, s.link, Frame{Type: TypeInstanceUpdate, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &working})
	for {
		f := readFrame(t, c)
		if f.Type == TypeEvent {
			t.Fatalf("detached client got %+v", f)
		}
		if f.Type == TypeInstanceUpdate && f.Instance != nil && f.Instance.State == StateWorking {
			break
		}
	}
	time.Sleep(quietPeriod)
	if n := r.count(TypeDetach); n != 1 {
		t.Fatalf("origin sent %d detach frames, want one", n)
	}
}

func TestNodeDetachDuringSharedAttachKeepsTheOthers(t *testing.T) {
	r, _, s, inst := scriptedInstance(t)
	a := r.client(OperationInstanceNodes)
	b := r.client(OperationInstanceNodes)
	attach := Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID}
	mustSend(t, a, attach)
	routed := s.expect(t, TypeAttach)
	mustSend(t, b, attach)
	// b's frames are served in order, so its attach waits on the node once
	// this is answered.
	request(t, b, Frame{Type: TypeListInstances, ID: "list"})

	mustSend(t, a, Frame{Type: TypeDetach, ID: "detach", InstanceID: inst.ID})
	wantMessage(t, readFrame(t, a), "attach", CodeUnavailable, "detached before the attach completed")
	if got := readFrame(t, a); got.ID != "detach" || got.Error != nil {
		t.Fatalf("detach = %+v (error %v)", got, got.Error)
	}
	s.answerAttach(t, routed, inst)
	if got := readFrame(t, b); got.ID != "attach" || got.Error != nil || got.Instance == nil || got.Instance.ID != inst.ID {
		t.Fatalf("other client's attach = %+v (error %v)", got, got.Error)
	}
	mustSend(t, s.link, Frame{Type: TypeEvent, InstanceID: inst.ID, SessionID: inst.SessionID, Event: json.RawMessage(`{"type":"message"}`)})
	if ev := readFrame(t, b); ev.Type != TypeEvent || ev.InstanceID != inst.ID || string(ev.Event) != `{"type":"message"}` {
		t.Fatalf("other client got %+v, want the event", ev)
	}
	time.Sleep(quietPeriod)
	if n := r.count(TypeDetach); n != 0 {
		t.Fatalf("origin sent %d detach frames with a client still attached", n)
	}
}

func TestNodeStartOfUntrackableInstanceIsRefused(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *nodeRig, *scriptLink) string{
		"local instance's ID": func(t *testing.T, r *nodeRig, s *scriptLink) string {
			s.list(t)
			local, _ := r.origin.start(r.client(), "local")
			return local.ID
		},
		"node's bound full": func(t *testing.T, r *nodeRig, s *scriptLink) string {
			listing := make([]Instance, maxNodeInstances)
			for i := range listing {
				listing[i] = Instance{ID: fmt.Sprintf("i%03d", i), LinkState: LinkConnected}
			}
			s.list(t, listing...)
			waitInstance(t, r.client(OperationInstanceNodes), "i000", isLinked)
			return "extra"
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
			r := newNodeRig(t, pipeDialer(n.serve))
			s := n.next(t)
			id := setup(t, r, s)
			c := r.client(OperationInstanceNodes)
			launchID := newLaunchID()
			session := uuid.NewString()
			mustSend(t, c, Frame{Type: TypeStartInstance, ID: "resume", RequestID: launchID, CWD: t.TempDir(), SessionID: session, Node: "n64"})
			start := s.expect(t, TypeStartInstance)
			started := Instance{ID: id, SessionID: session, LinkState: LinkConnected}
			mustSend(t, s.link, Frame{Type: TypeResponse, ID: start.ID, RequestID: start.RequestID, InstanceID: id, SessionID: session, Instance: &started})
			got := readFrame(t, c)
			wantMessage(t, got, "resume", CodeUnavailable, "node n64 started the instance, but this coordinator can't track it")
			if got.RequestID != launchID || got.Instance != nil {
				t.Fatalf("refusal = %+v, want request_id %s and no instance", got, launchID)
			}
		})
	}
}

func TestRelinkedNodeKeepsItsInstances(t *testing.T) {
	r, n, _, inst := scriptedInstance(t)
	watcher := r.client(OperationInstanceNodes)
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})

	r.config.edit("n64", func(p *Peer) { p.Destination = "n64.example" })
	await := func(state string) {
		t.Helper()
		for {
			f := readFrame(t, watcher)
			if f.Type != TypeInstanceUpdate || f.InstanceID != inst.ID {
				continue
			}
			if f.Instance == nil {
				t.Fatalf("relinking removed the instance: %+v (error %v)", f, f.Error)
			}
			if f.Instance.LinkState == state {
				return
			}
		}
	}
	await(LinkUnreachable)
	n.next(t).list(t, inst)
	await(LinkConnected)
}

func TestNodeThatStopsAnsweringIsRelinked(t *testing.T) {
	bound := maxRouteRequests
	maxRouteRequests = 2
	t.Cleanup(func() { maxRouteRequests = bound })
	r, _, s, inst := scriptedInstance(t)
	watcher := r.client(OperationInstanceNodes)
	request(t, watcher, Frame{Type: TypeWatchInstances, ID: "watch"})
	c := r.client(OperationInstanceNodes)
	command := func(id string) Frame {
		return Frame{Type: TypeCommand, ID: id, InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)}
	}
	for _, id := range []string{"first", "second"} {
		mustSend(t, c, command(id))
		s.expect(t, TypeCommand)
	}

	wantMessage(t, request(t, c, command("third")), "third", CodeUnavailable, "node n64 isn't answering requests")
	nextUpdate(t, watcher, inst.ID, linkedAs(LinkUnreachable))
	unknown := make(map[string]bool)
	for range 2 {
		f := readFrame(t, c)
		wantError(t, f, f.ID, CodeOutcomeUnknown)
		unknown[f.ID] = true
	}
	if !unknown["first"] || !unknown["second"] {
		t.Fatalf("outcome unknown for %v, want first and second", unknown)
	}
	if n := r.count(TypeCommand); n != 2 {
		t.Fatalf("origin sent %d commands, want 2", n)
	}
}

func TestRefusedNodeListingFailsTheLink(t *testing.T) {
	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	r := newNodeRig(t, pipeDialer(n.serve))
	c := r.client(OperationInstanceNodes)
	s := n.next(t)
	watch := s.expect(t, TypeWatchInstances)
	waitNode(t, c, "n64", inState(NodeConnected))

	r.refuse.Store(true)
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: watch.ID, Error: &Error{Code: CodeUnauthorized, Message: "not now"}})
	waitNode(t, c, "n64", func(node Node) bool { return node.State != NodeConnected })
}

func TestLocalWorkerEndsNodeInstanceSubscriptions(t *testing.T) {
	h := newRecoverableHarness(t)
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A worker that outlived the origin's last run holds its receipt, so it
	// may register again under an ID of its own.
	receipts, err := openReceiptStore(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	const token = "worker-token"
	launchID := launchIDAt(time.Now().Add(time.Second))
	lock, err := receipts.create(launchID, launchReceipt{InstanceID: "shared", CWD: h.cwd, TokenHash: sha256.Sum256([]byte(token))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	h.run(withNode(Node{NodeID: "origin"}), WithPeers(staticPeers(Peer{Name: "n64", Destination: "n64.local"}), pipeDialer(n.serve)), fastPeers())
	s := n.next(t)
	remote := Instance{ID: "shared", SessionID: "remote-session", LinkState: LinkConnected}
	s.list(t, remote)
	c := dialWith(t, &harness{t: t, path: h.path}, Frame{Role: RoleClient, Operations: []string{OperationInstanceNodes}})
	waitInstance(t, c, remote.ID, isLinked)
	mustSend(t, c, Frame{Type: TypeAttach, ID: "attach", InstanceID: remote.ID})
	s.answerAttach(t, s.expect(t, TypeAttach), remote)
	if got := readFrame(t, c); got.ID != "attach" || got.Error != nil {
		t.Fatalf("attach = %+v (error %v)", got, got.Error)
	}

	hello := Frame{
		Role: RoleWorker, Token: token, Position: &Position{InstanceID: remote.ID, Epoch: "epoch"},
		Instance: &Instance{ID: remote.ID, NodeID: "node", CWD: h.cwd, SessionID: "local-session", PID: 42, LaunchRequestID: launchID},
	}
	link, _, err := Dial(t.Context(), WorkerSocketPath(h.path), hello)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = link.Close() })
	ev := readFrame(t, c)
	if ev.Type != TypeEvent || ev.InstanceID != remote.ID || ev.Error == nil || ev.Error.Code != CodeNotFound ||
		ev.Error.Message != "instance is no longer on node n64" {
		t.Fatalf("attached client got %+v (error %v), want the end of its subscription", ev, ev.Error)
	}
}

func TestRelayedNodeEventAdvancesLastActivity(t *testing.T) {
	r, _, remote, w := linkedNode(t)
	c := r.client(OperationInstanceNodes)
	before := *waitInstance(t, c, remote.ID, isLinked)
	if got := request(t, c, Frame{Type: TypeAttach, ID: "attach", InstanceID: remote.ID}); got.Error != nil {
		t.Fatalf("attach = %+v", got.Error)
	}
	mustSend(t, w.link, Frame{Type: TypeEvent, Event: json.RawMessage(`{"type":"message"}`)})
	if ev := readFrame(t, c); ev.Type != TypeEvent || ev.InstanceID != remote.ID {
		t.Fatalf("client got %+v, want the event", ev)
	}
	after := waitInstance(t, c, remote.ID, isLinked)
	if !after.LastActivity.After(before.LastActivity) {
		t.Fatalf("last activity = %v after the event, want later than %v", after.LastActivity, before.LastActivity)
	}
}

func TestNodeLinkLossAnswersRequestsInFlight(t *testing.T) {
	r, _, s, inst := scriptedInstance(t)
	c := r.client(OperationInstanceNodes)
	dir := t.TempDir()
	for _, f := range []Frame{
		{Type: TypeAttach, ID: "attach", InstanceID: inst.ID},
		{Type: TypeListSessions, ID: "sessions", CWD: dir, Node: "n64"},
		{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: dir, SessionID: uuid.NewString(), Node: "n64"},
		{Type: TypeCommand, ID: "command", InstanceID: inst.ID, Command: json.RawMessage(`{"type":"get_state"}`)},
	} {
		mustSend(t, c, f)
		s.expect(t, f.Type)
	}

	r.cut()
	want := map[string]string{"attach": CodeUnavailable, "sessions": CodeUnavailable, "resume": CodeOutcomeUnknown, "command": CodeOutcomeUnknown}
	for range len(want) {
		f := readFrame(t, c)
		code, ok := want[f.ID]
		if !ok {
			t.Fatalf("client got %+v, want one answer per request", f)
		}
		wantError(t, f, f.ID, code)
		delete(want, f.ID)
	}
}

func TestNodeWorkerLinkLostEndsTheSubscription(t *testing.T) {
	r, _, s, inst := scriptedInstance(t)
	c := r.client(OperationInstanceNodes)
	attach := Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID}
	mustSend(t, c, attach)
	s.answerAttach(t, s.expect(t, TypeAttach), inst)
	if got := readFrame(t, c); got.ID != "attach" || got.Error != nil {
		t.Fatalf("attach = %+v (error %v)", got, got.Error)
	}

	lost := &Error{Code: CodeWorkerLinkLost, Message: "worker link closed; the worker may still be running"}
	mustSend(t, s.link, Frame{Type: TypeEvent, InstanceID: inst.ID, SessionID: inst.SessionID, Error: lost})
	if ev := readFrame(t, c); ev.Type != TypeEvent || ev.Error == nil || *ev.Error != *lost {
		t.Fatalf("client got %+v, want the lost link", ev)
	}
	attach.ID = "again"
	mustSend(t, c, attach)
	s.expect(t, TypeAttach)
}

func TestAttachReplyAfterWaitersLeftDetaches(t *testing.T) {
	coordinators := make(chan *coordinator, 1)
	r, _, s, inst := scriptedInstance(t, func(co *coordinator) { coordinators <- co })
	origin := <-coordinators
	c := r.client(OperationInstanceNodes)
	mustSend(t, c, Frame{Type: TypeAttach, ID: "attach", InstanceID: inst.ID})
	attach := s.expect(t, TypeAttach)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	waiting := func() bool {
		origin.mu.Lock()
		defer origin.mu.Unlock()
		for _, cl := range origin.clients {
			if _, ok := cl.pending["attach"]; ok {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(testTimeout)
	for waiting() {
		if time.Now().After(deadline) {
			t.Fatal("the origin kept the departed client's attach")
		}
		time.Sleep(time.Millisecond)
	}

	s.answerAttach(t, attach, inst)
	r.waitSent(TypeDetach, 1)
	time.Sleep(quietPeriod)
	if n := r.count(TypeDetach); n != 1 {
		t.Fatalf("origin sent %d detach frames, want one", n)
	}
}

// nodeStartOps are the operations of a node that starts new instances for
// other machines, and nodeUnsafeOps those of one that also starts them
// outside the sandbox.
var (
	nodeStartOps  = []string{TypeListNodes, TypeWatchInstances, OperationNodeStart}
	nodeUnsafeOps = []string{TypeListNodes, TypeWatchInstances, OperationNodeStart, OperationNodeUnsafe}
)

// unsafeNodeStart is nodeStart outside the sandbox.
func unsafeNodeStart(id, requestID, dir string) Frame {
	f := nodeStart(id, requestID, dir)
	f.Type = TypeStartUnsafeInstance
	return f
}

func TestNodeUnsafeStartNeedsTheNodesOffer(t *testing.T) {
	r, _, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	plain := r.client()
	const refusal = "node n64 doesn't start instances outside the sandbox for this machine: its Tau is older, or it was reached with a key limited to node links"
	resume := unsafeNodeStart("resume", newLaunchID(), "/work/a")
	resume.SessionID = uuid.NewString()
	copies := copyStart("copy", newLaunchID(), uuid.NewString(), LocalNodeName)
	copies.Type = TypeStartUnsafeInstance
	for _, tc := range []struct {
		link *Link
		f    Frame
		code string
		msg  string
	}{
		{c, unsafeNodeStart("new", newLaunchID(), "/work/a"), CodeUnauthorized, refusal},
		{c, resume, CodeUnauthorized, refusal},
		{c, copies, CodeUnauthorized, refusal},
		{plain, unsafeNodeStart("plain", newLaunchID(), "/work/a"), CodeNotFound, "node not found"},
	} {
		wantMessage(t, request(t, tc.link, tc.f), tc.f.ID, tc.code, tc.msg)
	}
	noCalls(t, syncs)
	if n := r.count(TypeStartInstance) + r.count(TypeStartUnsafeInstance); n != 0 {
		t.Fatalf("origin relayed %d refused starts", n)
	}
}

func TestNodeUnsafeStartSyncsThenRelays(t *testing.T) {
	mirror := func(_ Peer, dir string) string { return filepath.Join("/mirror", dir) }
	coordinators := make(chan *coordinator, 1)
	r, s, syncs, c := startableNode(t, newScriptNode("first", nodeUnsafeOps...), nil, WithNodeDirectory(mirror), func(co *coordinator) { coordinators <- co })
	origin := <-coordinators
	launchID := newLaunchID()
	mustSend(t, c, unsafeNodeStart("start", launchID, "/work/a"))
	call := nextCall(t, syncs)
	if call.req.Directory != "/work/a" || call.req.Peer.Name != "n64" {
		t.Fatalf("sync request = %+v, want /work/a on n64", call.req)
	}
	if n := r.count(TypeStartUnsafeInstance); n != 0 {
		t.Fatalf("origin relayed %d starts before the sync ended", n)
	}
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/mirror/work/a"}}, DurationMS: 4}
	call.finish(report, nil)
	start := s.expect(t, TypeStartUnsafeInstance)
	if start.CWD != "/mirror/work/a" || start.RequestID != launchID || start.SessionID != "" || start.Node != "" || start.Trust != "" || start.NoSync {
		t.Fatalf("relayed start = %+v", start)
	}
	inst := Instance{ID: "fresh", SessionID: "fresh-session", CWD: start.CWD, LinkState: LinkConnected, LaunchRequestID: launchID, Unsafe: true}
	s.answerStart(t, start, inst)
	got := readFrame(t, c)
	wantStarted(t, got, "start", inst)
	wantReport(t, got, report)
	if !got.Instance.Unsafe {
		t.Fatalf("started %+v, want it marked unsafe", got.Instance)
	}

	resume := unsafeNodeStart("resume", newLaunchID(), "/node/b")
	resume.SessionID, resume.NoSync = uuid.NewString(), true
	mustSend(t, c, resume)
	relayed := s.expect(t, TypeStartUnsafeInstance)
	if relayed.CWD != "/node/b" || relayed.SessionID != resume.SessionID || relayed.RequestID != resume.RequestID || relayed.NoSync {
		t.Fatalf("relayed resume = %+v", relayed)
	}
	noCalls(t, syncs)
	resumed := Instance{ID: "resumed", SessionID: resume.SessionID, CWD: "/node/b", LinkState: LinkConnected, Unsafe: true}
	s.answerStart(t, relayed, resumed)
	wantStarted(t, readFrame(t, c), "resume", resumed)
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d sandboxed starts", n)
	}
	wantNothingHeld(t, origin)
}

// startableNode links an origin that has the fake sync function to n, which
// lists listed, and returns a client that sees other nodes and answers
// trust_required once it sees every listed instance.
func startableNode(t *testing.T, n *scriptNode, listed []Instance, opts ...RecoverableOption) (*nodeRig, *scriptLink, chan *syncCall, *Link) {
	t.Helper()
	syncs := make(chan *syncCall, 16)
	coordinators := make(chan *coordinator, 1)
	origin := func(co *coordinator) {
		select {
		case coordinators <- co:
		default:
		}
	}
	r := newNodeRig(t, pipeDialer(n.serve), append([]RecoverableOption{WithProjectSync(fakeSync(syncs)), origin}, opts...)...)
	s := n.next(t)
	s.list(t, listed...)
	awaitListing(t, <-coordinators)
	c := r.client(OperationInstanceNodes, OperationNodeStart)
	for _, inst := range listed {
		waitInstance(t, c, inst.ID, func(in *Instance) bool { return in != nil })
	}
	return r, s, syncs, c
}

// awaitListing returns once co applied n64's first listing; a start sent
// before that is refused.
func awaitListing(t *testing.T, co *coordinator) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		r := co.nodeRoutes["n64"]
		listed := r != nil && r.listed
		co.mu.Unlock()
		if listed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("origin never applied n64's listing")
		}
		time.Sleep(time.Millisecond)
	}
}

func nodeStart(id, requestID, dir string) Frame {
	return Frame{Type: TypeStartInstance, ID: id, RequestID: requestID, CWD: dir, Node: "n64"}
}

// answerStart answers the origin's relayed start as a node that started
// inst does.
func (s *scriptLink) answerStart(t *testing.T, start Frame, inst Instance) {
	t.Helper()
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: start.ID, RequestID: start.RequestID, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst})
}

func wantStarted(t *testing.T, got Frame, id string, inst Instance) {
	t.Helper()
	if got.Type != TypeResponse || got.ID != id || got.Error != nil || got.Instance == nil || got.Instance.ID != inst.ID || got.Instance.Node != "n64" {
		t.Fatalf("start reply = %+v (error %v), want instance %s on n64", got, got.Error, inst.ID)
	}
}

func wantReport(t *testing.T, got Frame, report SyncReport) {
	t.Helper()
	if got.Sync == nil || !reflect.DeepEqual(*got.Sync, report) {
		t.Fatalf("reply sync = %+v, want %+v", got.Sync, report)
	}
}

// syncAccepted sends pushes of dir to n64 until one isn't refused as busy,
// and returns its ID and call. c must have nothing else to read.
func syncAccepted(t *testing.T, c *Link, syncs <-chan *syncCall, dir string) (string, *syncCall) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for i := 0; ; i++ {
		id := fmt.Sprintf("sync-%d", i)
		mustSend(t, c, syncFrame(id, "n64", SyncPush, dir))
		// A running sync doesn't reply, so the probe's reply comes first.
		got := request(t, c, Frame{Type: TypeListInstances, ID: "probe-" + id})
		if got.ID == "probe-"+id {
			return id, nextCall(t, syncs)
		}
		wantError(t, got, id, CodeBusy)
		readFrame(t, c)
		if time.Now().After(deadline) {
			t.Fatal("directory stayed busy")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNodeStartSyncsThenRelays(t *testing.T) {
	mirror := func(_ Peer, dir string) string { return filepath.Join("/mirror", dir) }
	r, s, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil, WithNodeDirectory(mirror))
	launchID := newLaunchID()
	f := nodeStart("start", launchID, "/work/a")
	f.Name = "fresh"
	mustSend(t, c, f)
	call := nextCall(t, syncs)
	if want := (SyncRequest{Peer: Peer{Name: "n64", Destination: "n64.local"}, Action: SyncPush, Directory: "/work/a"}); call.req != want {
		t.Fatalf("sync request = %+v, want %+v", call.req, want)
	}
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts before the sync ended", n)
	}
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/mirror/work/a", Snapshot: "abc123", Files: 3}}, DurationMS: 40}
	call.finish(report, nil)

	start := s.expect(t, TypeStartInstance)
	if start.CWD != "/mirror/work/a" || start.RequestID != launchID || start.Name != "fresh" || start.SessionID != "" || start.NoSync || start.Trust != "" || start.Node != "" {
		t.Fatalf("relayed start = %+v", start)
	}
	inst := Instance{ID: "fresh", SessionID: "fresh-session", CWD: start.CWD, LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, start, inst)
	got := readFrame(t, c)
	wantStarted(t, got, "start", inst)
	if got.RequestID != launchID {
		t.Fatalf("reply request_id = %q, want %q", got.RequestID, launchID)
	}
	wantReport(t, got, report)
}

func TestNodeStartJoinsAnInstanceInItsDirectory(t *testing.T) {
	retryID := newLaunchID()
	n64 := newScriptNode("first", nodeStartOps...)
	pi := newScriptNode("pi", TypeListNodes, TypeWatchInstances)
	dial := func(ctx context.Context, p Peer) (net.Conn, error) {
		if p.Name == "pi" {
			return pipeDialer(pi.serve)(ctx, p)
		}
		return pipeDialer(n64.serve)(ctx, p)
	}
	syncs := make(chan *syncCall, 16)
	r := newNodeRig(t, dial, WithProjectSync(fakeSync(syncs)))
	r.config.mu.Lock()
	r.config.peers = append(r.config.peers, Peer{Name: "pi", Destination: "pi.local"})
	r.config.mu.Unlock()
	s := n64.next(t)
	s.list(t,
		Instance{ID: "same", CWD: "/same", LinkState: LinkConnected},
		Instance{ID: "parent", CWD: "/parent", LinkState: LinkConnected},
		Instance{ID: "child", CWD: "/child/a/sub", LinkState: LinkConnected},
		Instance{ID: "sibling", CWD: "/sib/ab", LinkState: LinkConnected},
		Instance{ID: "exited", CWD: "/exited", LinkState: LinkExited},
		Instance{ID: "retry", CWD: "/elsewhere", LinkState: LinkConnected, LaunchRequestID: retryID},
	)
	pi.next(t).list(t, Instance{ID: "other", CWD: "/other", LinkState: LinkConnected})
	c := r.client(OperationInstanceNodes)
	for _, id := range []string{"same", "parent", "child", "sibling", "exited", "retry", "other"} {
		waitInstance(t, c, id, func(in *Instance) bool { return in != nil })
	}

	for i, tc := range []struct {
		name      string
		dir       string
		requestID string
		syncs     bool
	}{
		{name: "same directory", dir: "/same"},
		{name: "inside the instance's directory", dir: "/parent/a"},
		{name: "around the instance's directory", dir: "/child/a"},
		{name: "sibling with a common prefix", dir: "/sib/a", syncs: true},
		{name: "exited instance", dir: "/exited", syncs: true},
		{name: "another node's instance", dir: "/other", syncs: true},
		{name: "retry of a started launch", dir: "/retry", requestID: retryID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requestID := tc.requestID
			if requestID == "" {
				requestID = newLaunchID()
			}
			mustSend(t, c, nodeStart("start", requestID, tc.dir))
			var report *SyncReport
			if tc.syncs {
				call := nextCall(t, syncs)
				if call.req.Directory != tc.dir || call.req.Peer.Name != "n64" {
					t.Fatalf("sync request = %+v, want %s on n64", call.req, tc.dir)
				}
				report = &SyncReport{Roots: []SyncRoot{{Directory: tc.dir, Target: tc.dir}}, DurationMS: 1}
				call.finish(*report, nil)
			}
			start := s.expect(t, TypeStartInstance)
			if start.CWD != tc.dir || start.RequestID != requestID {
				t.Fatalf("relayed start = %+v, want %s under %s", start, tc.dir, requestID)
			}
			noCalls(t, syncs)
			inst := Instance{ID: fmt.Sprintf("started-%d", i), SessionID: fmt.Sprintf("session-%d", i), LinkState: LinkConnected}
			s.answerStart(t, start, inst)
			got := readFrame(t, c)
			wantStarted(t, got, "start", inst)
			if !reflect.DeepEqual(got.Sync, report) {
				t.Fatalf("reply sync = %+v, want %+v", got.Sync, report)
			}
		})
	}
}

func TestNodeStartWithoutSync(t *testing.T) {
	mirror := func(_ Peer, dir string) string { return filepath.Join("/mirror", dir) }
	_, s, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil, WithNodeDirectory(mirror))
	for _, f := range []Frame{
		{Type: TypeStartInstance, ID: "no-sync", RequestID: newLaunchID(), CWD: "/node/a", Node: "n64", NoSync: true},
		{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: "/node/b", Node: "n64", SessionID: uuid.NewString()},
		{Type: TypeStartInstance, ID: "resume-no-sync", RequestID: newLaunchID(), CWD: "/node/c", Node: "n64", SessionID: uuid.NewString(), NoSync: true},
	} {
		mustSend(t, c, f)
		start := s.expect(t, TypeStartInstance)
		if start.CWD != f.CWD || start.RequestID != f.RequestID || start.SessionID != f.SessionID || start.NoSync || start.Trust != "" {
			t.Fatalf("relayed %s = %+v", f.ID, start)
		}
		noCalls(t, syncs)
		inst := Instance{ID: f.ID, SessionID: "session-" + f.ID, LinkState: LinkConnected}
		s.answerStart(t, start, inst)
		got := readFrame(t, c)
		wantStarted(t, got, f.ID, inst)
		if got.Sync != nil {
			t.Fatalf("%s reply carries sync %+v", f.ID, got.Sync)
		}
	}
}

func TestNodeStartIDInProgressUntilTheNodeAnswers(t *testing.T) {
	const inProgress = "launch intent already in progress; check the registry"
	r, s, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	launchID := newLaunchID()
	mustSend(t, c, nodeStart("first", launchID, "/work/a"))
	call := nextCall(t, syncs)
	wantMessage(t, request(t, c, nodeStart("second", launchID, "/work/a")), "second", CodeOutcomeUnknown, inProgress)
	call.finish(SyncReport{}, nil)
	first := s.expect(t, TypeStartInstance)

	wantMessage(t, request(t, c, nodeStart("third", launchID, "/work/a")), "third", CodeOutcomeUnknown, inProgress)
	noCalls(t, syncs)
	if n := r.count(TypeStartInstance); n > 1 {
		t.Fatalf("origin relayed %d starts under one launch ID before the node answered", n)
	}
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: first.ID, RequestID: launchID, Error: &Error{Code: CodeLaunchFailed, Message: "no room"}})
	got := readFrame(t, c)
	wantMessage(t, got, "first", CodeLaunchFailed, "no room")
	if got.Sync == nil {
		t.Fatal("refusal after the sync lacks the sync report")
	}

	// Once the node answered, the ID may be sent again.
	mustSend(t, c, nodeStart("fourth", launchID, "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	fourth := s.expect(t, TypeStartInstance)
	if fourth.RequestID != launchID {
		t.Fatalf("relayed request ID %q, want %q", fourth.RequestID, launchID)
	}
	inst := Instance{ID: "fourth", SessionID: "fourth-session", LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, fourth, inst)
	wantStarted(t, readFrame(t, c), "fourth", inst)
}

func TestNodeStartSyncFailureStartsNothing(t *testing.T) {
	r, _, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	mustSend(t, c, nodeStart("start", newLaunchID(), "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, &Error{Code: CodeConflict, Message: "target has uncommitted changes"})
	got := readFrame(t, c)
	wantMessage(t, got, "start", CodeConflict, "target has uncommitted changes")
	if got.Sync != nil {
		t.Fatalf("failed sync reported %+v", got.Sync)
	}

	mustSend(t, c, syncFrame("sync", "n64", SyncPush, "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, c), "sync")
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts after a failed sync", n)
	}
}

func TestNodeStartClientLeavesDuringSync(t *testing.T) {
	r, _, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	leaving := r.client(OperationInstanceNodes)
	mustSend(t, leaving, nodeStart("start", newLaunchID(), "/work/a"))
	call := nextCall(t, syncs)
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	waitContextDone(t, call.ctx, "sync for a departed client")

	id, next := syncAccepted(t, c, syncs, "/work/a")
	next.finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, c), id)
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts for a departed client", n)
	}
}

func TestNodeStartLinkLostDuringSync(t *testing.T) {
	r, _, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	mustSend(t, c, nodeStart("start", newLaunchID(), "/work/a"))
	call := nextCall(t, syncs)
	r.cut()
	waitNode(t, r.client(), "n64", func(n Node) bool { return n.State != NodeConnected })

	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 3}
	call.finish(report, nil)
	got := readFrame(t, c)
	wantMessage(t, got, "start", CodeUnavailable, "node n64 became unreachable after the sync; nothing was started")
	wantReport(t, got, report)
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts", n)
	}
}

func TestNodeStartTrustRefusalCarriesTheSync(t *testing.T) {
	_, s, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	launchID := newLaunchID()
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a", Snapshot: "abc"}}, DurationMS: 2}
	mustSend(t, c, nodeStart("start", launchID, "/work/a"))
	nextCall(t, syncs).finish(report, nil)
	start := s.expect(t, TypeStartInstance)
	refusal := Error{Code: CodeTrustRequired, Message: "/work/a holds project settings or extensions that this machine hasn't been told to trust"}
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: start.ID, RequestID: launchID, Error: &refusal})
	got := readFrame(t, c)
	wantMessage(t, got, "start", refusal.Code, refusal.Message)
	if got.RequestID != launchID {
		t.Fatalf("refusal request_id = %q, want %q", got.RequestID, launchID)
	}
	wantReport(t, got, report)

	again := nodeStart("again", launchID, "/work/a")
	again.Trust = TrustYes
	mustSend(t, c, again)
	nextCall(t, syncs).finish(report, nil)
	trusted := s.expect(t, TypeStartInstance)
	if trusted.Trust != TrustYes || trusted.RequestID != launchID {
		t.Fatalf("relayed start = %+v, want trust %s under %s", trusted, TrustYes, launchID)
	}
	inst := Instance{ID: "trusted", SessionID: "trusted-session", LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, trusted, inst)
	got = readFrame(t, c)
	wantStarted(t, got, "again", inst)
	wantReport(t, got, report)
}

func TestNodeStartLinkLostAfterRelay(t *testing.T) {
	r, s, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 4}
	mustSend(t, c, nodeStart("start", newLaunchID(), "/work/a"))
	nextCall(t, syncs).finish(report, nil)
	s.expect(t, TypeStartInstance)
	r.cut()
	got := readFrame(t, c)
	wantMessage(t, got, "start", CodeOutcomeUnknown, "link to node n64 was lost after the request was sent; its outcome is unknown")
	wantReport(t, got, report)
}

func TestNodeStartOnAnOlderNode(t *testing.T) {
	r, s, syncs, c := startableNode(t, newScriptNode("first", TypeListNodes, TypeWatchInstances), nil)
	const old = "node n64 doesn't start new instances for other machines: its Tau is older than this one, or its daemon doesn't isolate instances"
	wantMessage(t, request(t, c, nodeStart("new", newLaunchID(), "/work/a")), "new", CodeUnavailable, old)
	trusted := Frame{Type: TypeStartInstance, ID: "trusted", RequestID: newLaunchID(), CWD: "/work/a", Node: "n64", SessionID: uuid.NewString(), Trust: TrustYes}
	wantMessage(t, request(t, c, trusted), "trusted", CodeUnavailable, old)
	noCalls(t, syncs)
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d refused starts", n)
	}

	resume := Frame{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: "/work/a", Node: "n64", SessionID: uuid.NewString()}
	mustSend(t, c, resume)
	start := s.expect(t, TypeStartInstance)
	if start.Trust != "" || start.SessionID != resume.SessionID || start.CWD != resume.CWD {
		t.Fatalf("relayed resume = %+v", start)
	}
	inst := Instance{ID: "resumed", SessionID: resume.SessionID, LinkState: LinkConnected}
	s.answerStart(t, start, inst)
	wantStarted(t, readFrame(t, c), "resume", inst)
}

func TestNodeStartChecksTheNodesClock(t *testing.T) {
	for name, tc := range map[string]struct {
		clock func() time.Time
		msg   string
	}{
		"ten minutes behind": {
			clock: func() time.Time { return time.Now().Add(-10 * time.Minute) },
			msg:   "node n64's clock is 10m0s behind this machine's, so it would refuse the start; set the clock on n64",
		},
		"a minute behind": {clock: func() time.Time { return time.Now().Add(-time.Minute) }},
		"a day and an hour ahead": {
			clock: func() time.Time { return time.Now().Add(25 * time.Hour) },
			msg:   "node n64's clock is 25h0m0s ahead of this machine's, so it would refuse the start; set the clock on n64",
		},
		"not measured": {},
	} {
		t.Run(name, func(t *testing.T) {
			n := newScriptNode("first", nodeStartOps...)
			n.clock = tc.clock
			_, s, syncs, c := startableNode(t, n, nil)
			f := nodeStart("start", newLaunchID(), "/work/a")
			if tc.msg != "" {
				wantMessage(t, request(t, c, f), "start", CodeClockSkew, tc.msg)
				noCalls(t, syncs)
				return
			}
			mustSend(t, c, f)
			nextCall(t, syncs).finish(SyncReport{}, nil)
			s.expect(t, TypeStartInstance)
		})
	}
}

func TestNodeStartRefusesUnmappedDirectory(t *testing.T) {
	relative := func(Peer, string) string { return "mirror/work" }
	r, _, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil, WithNodeDirectory(relative))
	wantMessage(t, request(t, c, nodeStart("mapped", newLaunchID(), "/work/a")), "mapped", CodeInvalidFrame, "node n64 has no clean absolute directory for this project")
	wantMessage(t, request(t, c, nodeStart("unclean", newLaunchID(), "/work/../work/a")), "unclean", CodeInvalidFrame, "clean absolute project directory required")
	noCalls(t, syncs)
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d refused starts", n)
	}
}

func TestNodeStartSyncSharesTheProjectGate(t *testing.T) {
	coordinators := make(chan *coordinator, 1)
	r, s, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil, func(co *coordinator) { coordinators <- co })
	origin := <-coordinators
	key := gateKey("n64", "/work/a")
	origin.mu.Lock()
	origin.gate.enterCommand(key)
	origin.mu.Unlock()
	mustSend(t, c, nodeStart("start", newLaunchID(), "/work/a"))
	noneWithin(t, syncs, "sync while a command runs in the directory")
	origin.mu.Lock()
	origin.gate.leaveCommand(key)
	origin.mu.Unlock()

	call := nextCall(t, syncs)
	other := r.client()
	wantMessage(t, request(t, other, syncFrame("sync", "n64", SyncPush, "/work/a")), "sync", CodeBusy, "this directory is already syncing with the node")
	call.finish(SyncReport{}, nil)
	s.expect(t, TypeStartInstance)
}

func TestNodeStartRespectsTheSyncLimit(t *testing.T) {
	r, _, syncs, c := startableNode(t, newScriptNode("first", nodeStartOps...), nil)
	other := r.client()
	var calls []*syncCall
	for i := range maxSyncs {
		mustSend(t, other, syncFrame(fmt.Sprintf("sync-%d", i), "n64", SyncPush, fmt.Sprintf("/work/%d", i)))
		calls = append(calls, nextCall(t, syncs))
	}
	wantMessage(t, request(t, c, nodeStart("start", newLaunchID(), "/work/a")), "start", CodeLimitExceeded, syncLimitError().Message)
	noCalls(t, syncs)
	for i, call := range calls {
		call.finish(SyncReport{}, nil)
		wantSync(t, readFrame(t, other), fmt.Sprintf("sync-%d", i))
	}
	if n := r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts past the sync limit", n)
	}
}

// startableOrigin is startableNode with nothing listed that also returns
// the origin's coordinator.
func startableOrigin(t *testing.T, n *scriptNode) (*nodeRig, *scriptLink, chan *syncCall, *Link, *coordinator) {
	t.Helper()
	coordinators := make(chan *coordinator, 1)
	r, s, syncs, c := startableNode(t, n, nil, func(co *coordinator) { coordinators <- co })
	return r, s, syncs, c, <-coordinators
}

// wantNothingHeld fails unless co's project gate is empty and no launch
// request ID is in progress.
func wantNothingHeld(t *testing.T, co *coordinator) {
	t.Helper()
	co.mu.Lock()
	defer co.mu.Unlock()
	if len(co.gate.dirs) != 0 || co.gate.syncs != 0 || len(co.startingIDs) != 0 {
		t.Fatalf("gate holds %v with %d syncs and launch IDs %v in progress, want nothing", co.gate.dirs, co.gate.syncs, co.startingIDs)
	}
}

// pendingClient returns the origin's client with a request id in flight.
func pendingClient(t *testing.T, co *coordinator, id string) *client {
	t.Helper()
	co.mu.Lock()
	defer co.mu.Unlock()
	for _, c := range co.clients {
		if _, ok := c.pending[id]; ok {
			return c
		}
	}
	t.Fatalf("no client has %s in flight", id)
	return nil
}

func TestNodeStartDeclinesTrustForAClientThatCantAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		ops   []string
		hello []string
		trust string
	}{
		"without the opt-in, to a node that reads trust": {ops: nodeStartOps, hello: []string{OperationInstanceNodes}, trust: TrustNo},
		"without the opt-in, to an older node":           {ops: []string{TypeListNodes, TypeWatchInstances}, hello: []string{OperationInstanceNodes}},
		"with the opt-in":                                {ops: nodeStartOps, hello: []string{OperationInstanceNodes, OperationNodeStart}},
	} {
		t.Run(name, func(t *testing.T) {
			r, s, syncs, _ := startableNode(t, newScriptNode("first", tc.ops...), nil)
			c := r.client(tc.hello...)
			resume := Frame{Type: TypeStartInstance, ID: "resume", RequestID: newLaunchID(), CWD: "/work/a", Node: "n64", SessionID: uuid.NewString()}
			mustSend(t, c, resume)
			start := s.expect(t, TypeStartInstance)
			if start.Trust != tc.trust || start.RequestID != resume.RequestID {
				t.Fatalf("relayed start = %+v, want trust %q under %s", start, tc.trust, resume.RequestID)
			}
			noCalls(t, syncs)
		})
	}
}

func TestNodeUnsafeStartDeclinesTrustForAClientThatCantAnswer(t *testing.T) {
	unsafeOnly := []string{TypeListNodes, TypeWatchInstances, OperationNodeUnsafe}
	r, s, syncs, _ := startableNode(t, newScriptNode("first", unsafeOnly...), nil)
	c := r.client(OperationInstanceNodes)
	resume := unsafeNodeStart("resume", newLaunchID(), "/work/a")
	resume.SessionID = uuid.NewString()
	mustSend(t, c, resume)
	start := s.expect(t, TypeStartUnsafeInstance)
	if start.Trust != TrustNo || start.RequestID != resume.RequestID || start.SessionID != resume.SessionID {
		t.Fatalf("relayed start = %+v, want trust %q for session %s under %s", start, TrustNo, resume.SessionID, resume.RequestID)
	}
	noCalls(t, syncs)
}

func TestNodeStartBehindAnotherJoinsItsInstance(t *testing.T) {
	_, s, syncs, c, origin := startableOrigin(t, newScriptNode("first", nodeStartOps...))
	firstID := newLaunchID()
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 5}
	mustSend(t, c, nodeStart("first", firstID, "/work/a"))
	nextCall(t, syncs).finish(report, nil)
	first := s.expect(t, TypeStartInstance)

	secondID := newLaunchID()
	mustSend(t, c, nodeStart("second", secondID, "/work/a"))
	noneWithin(t, syncs, "push while the start ahead launches")
	inst := Instance{ID: "first", SessionID: "first-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: firstID}
	s.answerStart(t, first, inst)
	got := readFrame(t, c)
	wantStarted(t, got, "first", inst)
	wantReport(t, got, report)

	second := s.expect(t, TypeStartInstance)
	if second.RequestID != secondID || second.CWD != "/work/a" {
		t.Fatalf("relayed start = %+v, want /work/a under %s", second, secondID)
	}
	noCalls(t, syncs)
	s.answerStart(t, second, inst)
	got = readFrame(t, c)
	wantStarted(t, got, "second", inst)
	if got.Sync != nil {
		t.Fatalf("joining start reports sync %+v", got.Sync)
	}
	wantNothingHeld(t, origin)
}

func TestNodeStartBehindARefusedStartPushes(t *testing.T) {
	_, s, syncs, c, origin := startableOrigin(t, newScriptNode("first", nodeStartOps...))
	firstID := newLaunchID()
	mustSend(t, c, nodeStart("first", firstID, "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	first := s.expect(t, TypeStartInstance)

	mustSend(t, c, nodeStart("second", newLaunchID(), "/work/a"))
	noneWithin(t, syncs, "push while the start ahead launches")
	refusal := Error{Code: CodeTrustRequired, Message: "/work/a holds project settings or extensions that this machine hasn't been told to trust"}
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: first.ID, RequestID: firstID, Error: &refusal})
	wantMessage(t, readFrame(t, c), "first", refusal.Code, refusal.Message)

	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 6}
	nextCall(t, syncs).finish(report, nil)
	second := s.expect(t, TypeStartInstance)
	inst := Instance{ID: "second", SessionID: "second-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: second.RequestID}
	s.answerStart(t, second, inst)
	got := readFrame(t, c)
	wantStarted(t, got, "second", inst)
	wantReport(t, got, report)
	wantNothingHeld(t, origin)
}

func TestNodeStartHoldsTheDirectoryUntilTheNodeAnswers(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, r *nodeRig, n *scriptNode, s *scriptLink, c *Link, start Frame){
		"answered": func(t *testing.T, _ *nodeRig, _ *scriptNode, s *scriptLink, c *Link, start Frame) {
			inst := Instance{ID: "started", SessionID: "started-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: start.RequestID}
			s.answerStart(t, start, inst)
			wantStarted(t, readFrame(t, c), "start", inst)
		},
		"link lost": func(t *testing.T, r *nodeRig, n *scriptNode, _ *scriptLink, c *Link, _ Frame) {
			r.cut()
			wantError(t, readFrame(t, c), "start", CodeOutcomeUnknown)
			r.refuse.Store(false)
			n.next(t).list(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newScriptNode("first", nodeStartOps...)
			r, s, syncs, c, origin := startableOrigin(t, n)
			mustSend(t, c, nodeStart("start", newLaunchID(), "/work/a"))
			nextCall(t, syncs).finish(SyncReport{}, nil)
			start := s.expect(t, TypeStartInstance)
			other := r.client()
			wantMessage(t, request(t, other, syncFrame("held", "n64", SyncPush, "/work/a")), "held", CodeBusy, "this directory is already syncing with the node")

			end(t, r, n, s, c, start)
			wantNothingHeld(t, origin)
			id, call := syncAccepted(t, other, syncs, "/work/a")
			call.finish(SyncReport{}, nil)
			wantSync(t, readFrame(t, other), id)
		})
	}
}

// departedStart relays a start in /work/a for a client that then leaves,
// and queues a second start in /work/a on c behind it. It returns the
// relayed start.
func departedStart(t *testing.T, r *nodeRig, s *scriptLink, syncs chan *syncCall, c *Link, origin *coordinator) Frame {
	t.Helper()
	leaving := r.client(OperationInstanceNodes, OperationNodeStart)
	mustSend(t, leaving, nodeStart("leaving", newLaunchID(), "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	start := s.expect(t, TypeStartInstance)
	departed := pendingClient(t, origin, "leaving")
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	waitContextDone(t, departed.ctx, "departed client")

	mustSend(t, c, nodeStart("behind", newLaunchID(), "/work/a"))
	noneWithin(t, syncs, "push while the departed client's start launches")
	return start
}

func TestNodeStartOfADepartedClientIsReleasedWhenAnswered(t *testing.T) {
	r, s, syncs, c, origin := startableOrigin(t, newScriptNode("first", nodeStartOps...))
	start := departedStart(t, r, s, syncs, c, origin)
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: start.ID, RequestID: start.RequestID, Error: &Error{Code: CodeLaunchFailed, Message: "no room"}})

	nextCall(t, syncs).finish(SyncReport{}, nil)
	behind := s.expect(t, TypeStartInstance)
	inst := Instance{ID: "behind", SessionID: "behind-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: behind.RequestID}
	s.answerStart(t, behind, inst)
	wantStarted(t, readFrame(t, c), "behind", inst)
	wantNothingHeld(t, origin)
}

func TestNodeStartOfADepartedClientIsReleasedWhenTheLinkIsLost(t *testing.T) {
	r, s, syncs, c, origin := startableOrigin(t, newScriptNode("first", nodeStartOps...))
	departedStart(t, r, s, syncs, c, origin)
	r.cut()

	// The start behind gets through the gate with no route to the node, so
	// it doesn't push to a node it couldn't start on.
	got := readFrame(t, c)
	wantMessage(t, got, "behind", CodeUnavailable, "node n64 is unreachable")
	if got.Sync != nil {
		t.Fatalf("refusal reports sync %+v", got.Sync)
	}
	noCalls(t, syncs)
	wantNothingHeld(t, origin)
}

func TestNodeStartRefusedWhenTheNodeIsReconfiguredDuringTheSync(t *testing.T) {
	n := newScriptNode("first", nodeStartOps...)
	r, _, syncs, c, origin := startableOrigin(t, n)
	mustSend(t, c, nodeStart("start", newLaunchID(), "/work/a"))
	call := nextCall(t, syncs)
	if call.req.Peer.Destination != "n64.local" {
		t.Fatalf("sync request = %+v, want n64.local", call.req)
	}
	r.config.edit("n64", func(p *Peer) { p.Destination = "n64.elsewhere" })
	// The origin links to the new endpoint only after it took the new
	// configuration.
	n.next(t)

	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 3}
	call.finish(report, nil)
	got := readFrame(t, c)
	wantMessage(t, got, "start", CodeUnavailable, "node n64 was reconfigured during the sync; nothing was started")
	wantReport(t, got, report)
	if relayed := r.count(TypeStartInstance); relayed != 0 {
		t.Fatalf("origin relayed %d starts", relayed)
	}
	wantNothingHeld(t, origin)
}

func TestNodeStartWaitingAtTheGateWhenTheNodeIsReconfigured(t *testing.T) {
	n := newScriptNode("first", nodeStartOps...)
	r, _, syncs, c, origin := startableOrigin(t, n)
	mustSend(t, c, nodeStart("first", newLaunchID(), "/work/a"))
	call := nextCall(t, syncs)
	mustSend(t, c, nodeStart("second", newLaunchID(), "/work/a"))
	// The reply shows the second start was taken, with the node as it is
	// configured now.
	request(t, c, Frame{Type: TypeListInstances, ID: "taken"})
	r.config.edit("n64", func(p *Peer) { p.Destination = "n64.elsewhere" })
	n.next(t)

	call.finish(SyncReport{}, nil)
	wantMessage(t, readFrame(t, c), "first", CodeUnavailable, "node n64 was reconfigured during the sync; nothing was started")
	wantMessage(t, readFrame(t, c), "second", CodeUnavailable, "node n64 was reconfigured during the sync; nothing was synced or started")
	noCalls(t, syncs)
	if relayed := r.count(TypeStartInstance); relayed != 0 {
		t.Fatalf("origin relayed %d starts", relayed)
	}
	wantNothingHeld(t, origin)
}

func TestEndpointChanged(t *testing.T) {
	_, _, _, _, origin := startableOrigin(t, newScriptNode("first", nodeStartOps...))
	origin.mu.Lock()
	defer origin.mu.Unlock()
	configured, _, ok := origin.peers.lookup("n64")
	if !ok {
		t.Fatal("n64 isn't configured")
	}
	moved := configured
	moved.Destination = "n64.elsewhere"
	gone := configured
	gone.Name = "gone"
	for name, tc := range map[string]struct {
		pushed Peer
		route  *instanceRoute
		want   bool
	}{
		"same endpoint, no route":           {pushed: configured},
		"same endpoint and route":           {pushed: configured, route: &instanceRoute{peer: configured}},
		"configuration moved":               {pushed: moved, want: true},
		"route dialed with another address": {pushed: configured, route: &instanceRoute{peer: moved}, want: true},
		"node no longer configured":         {pushed: gone, want: true},
	} {
		if got := origin.endpointChanged(tc.pushed.Name, tc.pushed, tc.route); got != tc.want {
			t.Errorf("%s: endpointChanged = %t, want %t", name, got, tc.want)
		}
	}
}

func TestNodeStartAfterARelinkToTheSameEndpoint(t *testing.T) {
	n := newScriptNode("first", nodeStartOps...)
	r, _, syncs, c, origin := startableOrigin(t, n)
	launchID := newLaunchID()
	mustSend(t, c, nodeStart("start", launchID, "/work/a"))
	call := nextCall(t, syncs)
	r.cut()
	waitNode(t, r.client(), "n64", func(node Node) bool { return node.State != NodeConnected })
	r.refuse.Store(false)
	// The watch is sent once the new route is open.
	s := n.next(t)
	s.list(t)

	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 2}
	call.finish(report, nil)
	start := s.expect(t, TypeStartInstance)
	inst := Instance{ID: "started", SessionID: "started-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, start, inst)
	got := readFrame(t, c)
	wantStarted(t, got, "start", inst)
	wantReport(t, got, report)
	wantNothingHeld(t, origin)
}

func TestNodeUnsafeStartRefusedWhenTheNodeIsRelinkedWithoutItDuringThePush(t *testing.T) {
	n := newScriptNode("first", nodeUnsafeOps...)
	r, _, syncs, c, origin := startableOrigin(t, n)
	mustSend(t, c, unsafeNodeStart("start", newLaunchID(), "/work/a"))
	call := nextCall(t, syncs)
	// The same endpoint answers the relink as a key limited to node links.
	n.offer(nodeStartOps...)
	r.cut()
	waitNode(t, r.client(), "n64", func(node Node) bool { return node.State != NodeConnected })
	r.refuse.Store(false)
	n.next(t).list(t)

	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 2}
	call.finish(report, nil)
	got := readFrame(t, c)
	wantMessage(t, got, "start", CodeUnauthorized, nodeUnsafeRefusal("n64").Message)
	wantReport(t, got, report)
	if relayed := r.count(TypeStartUnsafeInstance) + r.count(TypeStartInstance); relayed != 0 {
		t.Fatalf("origin relayed %d starts to a link that doesn't offer %s", relayed, OperationNodeUnsafe)
	}
	wantNothingHeld(t, origin)
}

func TestNodeStartRetryAfterALostLinkIsRelayedWithoutAPush(t *testing.T) {
	for name, relist := range map[string]func(t *testing.T, s *scriptLink, c *Link){
		"listing without the instance": func(t *testing.T, s *scriptLink, _ *Link) { s.list(t) },
		"listing not yet arrived": func(t *testing.T, s *scriptLink, c *Link) {
			s.expect(t, TypeWatchInstances)
			wantMessage(t, request(t, c, nodeStart("other", newLaunchID(), "/work/a")), "other", CodeUnavailable, "node n64's instances aren't listed yet; try again in a moment")
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newScriptNode("first", nodeStartOps...)
			r, s, syncs, c, origin := startableOrigin(t, n)
			launchID := newLaunchID()
			mustSend(t, c, nodeStart("start", launchID, "/work/a"))
			nextCall(t, syncs).finish(SyncReport{}, nil)
			s.expect(t, TypeStartInstance)
			r.cut()
			wantError(t, readFrame(t, c), "start", CodeOutcomeUnknown)
			r.refuse.Store(false)
			s = n.next(t)
			relist(t, s, c)

			mustSend(t, c, nodeStart("retry", launchID, "/work/a"))
			retry := s.expect(t, TypeStartInstance)
			if retry.RequestID != launchID || retry.CWD != "/work/a" {
				t.Fatalf("relayed retry = %+v, want /work/a under %s", retry, launchID)
			}
			noCalls(t, syncs)
			inst := Instance{ID: "started", SessionID: "started-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
			s.answerStart(t, retry, inst)
			got := readFrame(t, c)
			wantStarted(t, got, "retry", inst)
			if got.Sync != nil {
				t.Fatalf("retry reports sync %+v", got.Sync)
			}
			origin.mu.Lock()
			lost := slices.Clone(origin.lostStarts)
			origin.mu.Unlock()
			if len(lost) != 0 {
				t.Fatalf("lost starts after the node answered = %+v, want none", lost)
			}
			wantNothingHeld(t, origin)
		})
	}
}

func TestNodeStartRetryRefusedOnceTheNodeMoved(t *testing.T) {
	n := newScriptNode("first", nodeStartOps...)
	r, s, syncs, c, origin := startableOrigin(t, n)
	launchID := newLaunchID()
	mustSend(t, c, nodeStart("start", launchID, "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	s.expect(t, TypeStartInstance)
	// The origin drops the link to the old endpoint with the start pending.
	r.config.edit("n64", func(p *Peer) { p.Destination = "n64.elsewhere" })
	wantError(t, readFrame(t, c), "start", CodeOutcomeUnknown)
	s = n.next(t)
	s.list(t)
	awaitListing(t, origin)

	const moved = "node n64 was reconfigured after this start was sent to it; whether an instance started on the earlier machine is unknown, so start again as a new request"
	for _, id := range []string{"retry", "again"} {
		wantMessage(t, request(t, c, nodeStart(id, launchID, "/work/a")), id, CodeOutcomeUnknown, moved)
	}
	noCalls(t, syncs)
	if relayed := r.count(TypeStartInstance); relayed != 1 {
		t.Fatalf("origin relayed %d starts, want only the first", relayed)
	}
	origin.mu.Lock()
	lost := origin.startLost("n64", launchID)
	origin.mu.Unlock()
	if !lost {
		t.Fatal("the refused retry dropped the record of the lost start")
	}

	fresh := newLaunchID()
	mustSend(t, c, nodeStart("fresh", fresh, "/work/a"))
	call := nextCall(t, syncs)
	if call.req.Peer.Destination != "n64.elsewhere" {
		t.Fatalf("sync request = %+v, want n64.elsewhere", call.req)
	}
	call.finish(SyncReport{}, nil)
	start := s.expect(t, TypeStartInstance)
	if start.RequestID != fresh {
		t.Fatalf("relayed start = %+v, want %s", start, fresh)
	}
	inst := Instance{ID: "fresh", SessionID: "fresh-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: fresh}
	s.answerStart(t, start, inst)
	wantStarted(t, readFrame(t, c), "fresh", inst)
	wantNothingHeld(t, origin)
}

// removeN64 removes n64 from r's configuration and returns once origin
// forgot the node.
func removeN64(t *testing.T, r *nodeRig, origin *coordinator) {
	t.Helper()
	r.config.mu.Lock()
	r.config.peers = nil
	r.config.mu.Unlock()
	deadline := time.Now().Add(testTimeout)
	for {
		origin.mu.Lock()
		_, known := origin.nodeGenerations["n64"]
		origin.mu.Unlock()
		if !known {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("origin never forgot the removed node")
		}
		time.Sleep(time.Millisecond)
	}
}

// readdN64 configures n64 again as p and returns the node's link once
// origin applied its listing.
func readdN64(t *testing.T, r *nodeRig, n *scriptNode, origin *coordinator, p Peer) *scriptLink {
	t.Helper()
	r.config.mu.Lock()
	r.config.peers = []Peer{p}
	r.config.mu.Unlock()
	s := n.next(t)
	s.list(t)
	awaitListing(t, origin)
	return s
}

func TestNodeStartRetryRefusedOnceTheNodeIsAddedAgainElsewhere(t *testing.T) {
	n := newScriptNode("first", nodeStartOps...)
	r, s, syncs, c, origin := startableOrigin(t, n)
	launchID := newLaunchID()
	mustSend(t, c, nodeStart("start", launchID, "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	s.expect(t, TypeStartInstance)
	removeN64(t, r, origin)
	wantError(t, readFrame(t, c), "start", CodeOutcomeUnknown)
	readdN64(t, r, n, origin, Peer{Name: "n64", Destination: "n64.elsewhere"})

	moved := nodeMovedAfterStart("n64").Message
	wantMessage(t, request(t, c, nodeStart("retry", launchID, "/work/a")), "retry", CodeOutcomeUnknown, moved)
	noCalls(t, syncs)
	if relayed := r.count(TypeStartInstance); relayed != 1 {
		t.Fatalf("origin relayed %d starts, want only the first", relayed)
	}
	wantNothingHeld(t, origin)
}

func TestNodeStartRetryAfterTheNodeIsAddedAgainUnchanged(t *testing.T) {
	n := newScriptNode("first", nodeStartOps...)
	r, s, syncs, c, origin := startableOrigin(t, n)
	configured, err := r.config.list()
	if err != nil || len(configured) != 1 {
		t.Fatalf("configured nodes = %+v, %v; want n64 alone", configured, err)
	}
	launchID := newLaunchID()
	mustSend(t, c, nodeStart("start", launchID, "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	s.expect(t, TypeStartInstance)
	removeN64(t, r, origin)
	wantError(t, readFrame(t, c), "start", CodeOutcomeUnknown)
	s = readdN64(t, r, n, origin, configured[0])

	// A push would block on the fake sync, so a retry that pushed would
	// never be relayed.
	mustSend(t, c, nodeStart("retry", launchID, "/work/a"))
	retry := s.expect(t, TypeStartInstance)
	if retry.RequestID != launchID || retry.CWD != "/work/a" {
		t.Fatalf("relayed retry = %+v, want /work/a under %s", retry, launchID)
	}
	noCalls(t, syncs)
	inst := Instance{ID: "started", SessionID: "started-session", CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, retry, inst)
	got := readFrame(t, c)
	wantStarted(t, got, "retry", inst)
	if got.Sync != nil {
		t.Fatalf("retry reports sync %+v", got.Sync)
	}
	wantNothingHeld(t, origin)
}

func TestNodeStartRetryAnsweredInconclusivelyStaysLost(t *testing.T) {
	n := newScriptNode("first", nodeStartOps...)
	r, s, syncs, c, origin := startableOrigin(t, n)
	launchID := newLaunchID()
	mustSend(t, c, nodeStart("start", launchID, "/work/a"))
	nextCall(t, syncs).finish(SyncReport{}, nil)
	s.expect(t, TypeStartInstance)
	r.cut()
	wantError(t, readFrame(t, c), "start", CodeOutcomeUnknown)
	r.refuse.Store(false)
	s = n.next(t)
	s.list(t)

	// A push would block on the fake sync, so a retry that pushed would
	// never be relayed.
	for i, code := range []string{CodeOutcomeUnknown, CodeBusy} {
		id := fmt.Sprintf("retry-%d", i)
		mustSend(t, c, nodeStart(id, launchID, "/work/a"))
		retry := s.expect(t, TypeStartInstance)
		if retry.RequestID != launchID {
			t.Fatalf("relayed retry = %+v, want %s", retry, launchID)
		}
		mustSend(t, s.link, Frame{Type: TypeResponse, ID: retry.ID, RequestID: launchID, Error: &Error{Code: code, Message: "launch still in progress"}})
		wantError(t, readFrame(t, c), id, code)
		noCalls(t, syncs)
	}

	mustSend(t, c, nodeStart("final", launchID, "/work/a"))
	final := s.expect(t, TypeStartInstance)
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: final.ID, RequestID: launchID, Error: &Error{Code: CodeLaunchFailed, Message: "no room"}})
	wantMessage(t, readFrame(t, c), "final", CodeLaunchFailed, "no room")
	noCalls(t, syncs)
	origin.mu.Lock()
	lost := origin.startLost("n64", launchID)
	origin.mu.Unlock()
	if lost {
		t.Fatal("start still recorded as lost after a definitive answer")
	}
	wantNothingHeld(t, origin)
}

func TestLostStartsAreBounded(t *testing.T) {
	co := &coordinator{}
	for i := range maxLostStarts + 1 {
		co.rememberLostStart(lostStart{peer: Peer{Name: "n64"}, launchID: fmt.Sprintf("launch-%d", i)})
	}
	co.rememberLostStart(lostStart{peer: Peer{Name: "pi"}, launchID: "launch-pi"})
	if len(co.lostStarts) != maxLostStarts {
		t.Fatalf("%d lost starts remembered, want %d", len(co.lostStarts), maxLostStarts)
	}
	newest := fmt.Sprintf("launch-%d", maxLostStarts)
	if co.startLost("n64", "launch-0") || co.startLost("n64", "launch-1") || !co.startLost("n64", newest) || !co.startLost("pi", "launch-pi") || co.startLost("pi", newest) {
		t.Fatalf("lost starts = %+v, want the newest %d", co.lostStarts, maxLostStarts)
	}
	kept := slices.Clone(co.lostStarts)
	co.forgetNodeLocked("n64")
	if !slices.Equal(co.lostStarts, kept) {
		t.Fatalf("lost starts after forgetting n64 = %+v, want %+v kept", co.lostStarts, kept)
	}
	co.rememberLostStart(lostStart{peer: Peer{Name: "n64"}, launchID: "launch-later"})
	if len(co.lostStarts) != maxLostStarts || !co.startLost("n64", "launch-later") || co.startLost("n64", "launch-2") {
		t.Fatalf("lost starts = %+v, want the newest %d", co.lostStarts, maxLostStarts)
	}
}

func TestCopyRecordsAreBounded(t *testing.T) {
	co := &coordinator{}
	for i := range maxCopyRecords + 1 {
		co.rememberCopy(copyRecord{launchID: fmt.Sprintf("launch-%d", i), node: "n64"})
	}
	if len(co.copyRecords) != maxCopyRecords {
		t.Fatalf("%d copies remembered, want %d", len(co.copyRecords), maxCopyRecords)
	}
	newest := fmt.Sprintf("launch-%d", maxCopyRecords)
	if _, ok := co.copyRecordFor("launch-0"); ok {
		t.Fatal("the oldest copy is still remembered")
	}
	co.copyPushed("pi", newest)
	if rec, ok := co.copyRecordFor(newest); !ok || rec.pushed {
		t.Fatalf("newest copy = %+v, %t; want it remembered without a push on n64", rec, ok)
	}
	co.copyPushed("n64", newest)
	if rec, _ := co.copyRecordFor(newest); !rec.pushed {
		t.Fatalf("newest copy = %+v, want its push recorded", rec)
	}
	co.rememberCopy(copyRecord{launchID: newest})
	if rec, _ := co.copyRecordFor(newest); len(co.copyRecords) != maxCopyRecords || rec.node != "" || rec.pushed {
		t.Fatalf("copies = %+v, want the newest record of %s replacing the earlier one", co.copyRecords, newest)
	}
}

func TestCopyRecordsKeepThoseStillStarting(t *testing.T) {
	co := &coordinator{startingIDs: map[string]struct{}{"pinned": {}}}
	co.rememberCopy(copyRecord{launchID: "pinned", node: "n64"})
	for i := range maxCopyRecords {
		co.rememberCopy(copyRecord{launchID: fmt.Sprintf("launch-%d", i), node: "n64"})
	}
	if len(co.copyRecords) != maxCopyRecords {
		t.Fatalf("%d copies remembered, want %d", len(co.copyRecords), maxCopyRecords)
	}
	if _, ok := co.copyRecordFor("pinned"); !ok {
		t.Fatal("the copy of a start still in progress was dropped")
	}
	if _, ok := co.copyRecordFor("launch-0"); ok {
		t.Fatal("the oldest copy of a finished start is still remembered")
	}
	if co.copyRecordsFull() {
		t.Fatal("records full with copies of finished starts to drop")
	}

	for _, rec := range co.copyRecords {
		co.startingIDs[rec.launchID] = struct{}{}
	}
	if !co.copyRecordsFull() {
		t.Fatal("records not full with every start in progress")
	}
	delete(co.startingIDs, "launch-5")
	if co.copyRecordsFull() {
		t.Fatal("records full with a copy of a finished start to drop")
	}
	co.copies = 1
	if !co.copyRecordsFull() {
		t.Fatal("records not full once a running copy claims the only one to drop")
	}
}

func TestNodeStartCopyRefusedWhileEveryCopyIsStarting(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	cr.origin.mu.Lock()
	for i := range maxCopyRecords {
		id := fmt.Sprintf("pinned-%d", i)
		cr.origin.startingIDs[id] = struct{}{}
		cr.origin.rememberCopy(copyRecord{launchID: id, node: "n64", cwd: "/work/a"})
	}
	cr.origin.mu.Unlock()
	wantMessage(t, request(t, cr.c, copyStart("over", newLaunchID(), uuid.NewString(), LocalNodeName)), "over", CodeLimitExceeded,
		"too many session copies are still starting; try again when one finishes")
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts past the copy records", n)
	}

	cr.origin.mu.Lock()
	delete(cr.origin.startingIDs, "pinned-0")
	cr.origin.mu.Unlock()
	mustSend(t, cr.c, copyStart("after", newLaunchID(), uuid.NewString(), LocalNodeName))
	nextCopy(t, cr.copies).finish(SessionCopied{}, errors.New("stopped by the test"))
	wantError(t, readFrame(t, cr.c), "after", CodeCopyFailed)
}

// awaitDropped returns once no client of co has request id in flight, as
// after the client that sent it left.
func awaitDropped(t *testing.T, co *coordinator, id string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		var pending bool
		for _, c := range co.clients {
			if _, ok := c.pending[id]; ok {
				pending = true
			}
		}
		co.mu.Unlock()
		if !pending {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a client still has %s in flight", id)
		}
		time.Sleep(time.Millisecond)
	}
}

// awaitStarting returns once co holds launchID in progress.
func awaitStarting(t *testing.T, co *coordinator, launchID string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		_, starting := co.startingIDs[launchID]
		co.mu.Unlock()
		if starting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("origin never held %s in progress", launchID)
		}
		time.Sleep(time.Millisecond)
	}
}

// copyCall is one call of the fake session copy. The test ends it with
// finish, or the call ends with its context.
type copyCall struct {
	ctx  context.Context
	req  SessionCopy
	done chan copyResult
}

type copyResult struct {
	copied SessionCopied
	err    error
}

func (c *copyCall) finish(copied SessionCopied, err error) {
	c.done <- copyResult{copied, err}
}

// fakeCopy hands each call to calls and waits for the test to finish it.
func fakeCopy(calls chan<- *copyCall) SessionCopyFunc {
	return func(ctx context.Context, req SessionCopy) (SessionCopied, error) {
		call := &copyCall{ctx: ctx, req: req, done: make(chan copyResult, 1)}
		calls <- call
		select {
		case r := <-call.done:
			return r.copied, r.err
		case <-ctx.Done():
			return SessionCopied{}, ctx.Err()
		}
	}
}

func nextCopy(t *testing.T, calls <-chan *copyCall) *copyCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(testTimeout):
		t.Fatal("session copy was not called")
		return nil
	}
}

func noCopies(t *testing.T, calls <-chan *copyCall) {
	t.Helper()
	select {
	case call := <-calls:
		t.Fatalf("session copy called with %+v", call.req)
	default:
	}
}

func wantPull(t *testing.T, got Frame, want SessionPull) {
	t.Helper()
	if got.Pull == nil || *got.Pull != want {
		t.Fatalf("reply pull = %+v, want %+v", got.Pull, want)
	}
}

// awaitNodeListed returns once co applied the first listing of the node
// named name.
func awaitNodeListed(t *testing.T, co *coordinator, name string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		r := co.nodeRoutes[name]
		listed := r != nil && r.listed
		co.mu.Unlock()
		if listed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("origin never applied %s's listing", name)
		}
		time.Sleep(time.Millisecond)
	}
}

// copyRig is an origin with the fake sync and session copy, linked to n64,
// which starts instances for it, to pi, and to down, which is unreachable.
type copyRig struct {
	r      *nodeRig
	n64    *scriptNode
	s      *scriptLink
	syncs  chan *syncCall
	copies chan *copyCall
	c      *Link
	origin *coordinator
}

var (
	n64Peer = Peer{Name: "n64", Destination: "n64.local"}
	piPeer  = Peer{Name: "pi", Destination: "pi.local"}
)

func copyableNode(t *testing.T, n64Listed, piListed []Instance, opts ...RecoverableOption) *copyRig {
	t.Helper()
	return copyableNodeWith(t, nodeStartOps, n64Listed, piListed, opts...)
}

// copyableNodeWith is copyableNode with n64 welcoming the origin with ops.
func copyableNodeWith(t *testing.T, ops []string, n64Listed, piListed []Instance, opts ...RecoverableOption) *copyRig {
	t.Helper()
	n64 := newScriptNode("first", ops...)
	pi := newScriptNode("pi", TypeListNodes, TypeWatchInstances)
	dial := func(ctx context.Context, p Peer) (net.Conn, error) {
		switch p.Name {
		case "pi":
			return pipeDialer(pi.serve)(ctx, p)
		case "down":
			return nil, &PeerDialError{State: NodeUnreachable, Err: errors.New("SSH couldn't reach the node")}
		}
		return pipeDialer(n64.serve)(ctx, p)
	}
	cr := &copyRig{n64: n64, syncs: make(chan *syncCall, 16), copies: make(chan *copyCall, 16)}
	coordinators := make(chan *coordinator, 1)
	base := []RecoverableOption{
		WithProjectSync(fakeSync(cr.syncs)), WithSessionCopy(fakeCopy(cr.copies)), WithSessionList(noSessions),
		func(co *coordinator) { coordinators <- co },
	}
	cr.r = newNodeRig(t, dial, append(base, opts...)...)
	cr.r.config.mu.Lock()
	cr.r.config.peers = append(cr.r.config.peers, piPeer, Peer{Name: "down", Destination: "down.local"})
	cr.r.config.mu.Unlock()
	cr.origin = <-coordinators
	cr.s = n64.next(t)
	cr.s.list(t, n64Listed...)
	pi.next(t).list(t, piListed...)
	awaitNodeListed(t, cr.origin, "n64")
	awaitNodeListed(t, cr.origin, "pi")
	cr.c = cr.r.client(OperationInstanceNodes, OperationNodeStart)
	return cr
}

// copyStart is a start on n64 that continues session from the machine
// named from.
func copyStart(id, launchID, session, from string) Frame {
	return Frame{Type: TypeStartInstance, ID: id, RequestID: launchID, CWD: "/work/a", Node: "n64", SessionID: session, SessionNode: from}
}

// wantNoCopyHeld fails unless co holds nothing for a start: no gate entry,
// launch ID or copy slot.
func wantNoCopyHeld(t *testing.T, co *coordinator) {
	t.Helper()
	wantNothingHeld(t, co)
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.copies != 0 {
		t.Fatalf("%d copy slots held, want none", co.copies)
	}
}

func TestNodeStartCopiesThenSyncsThenResumes(t *testing.T) {
	cr := copyableNode(t, nil, nil, WithNodeDirectory(func(_ Peer, dir string) string { return filepath.Join("/mirror", dir) }))
	session, launchID := uuid.NewString(), newLaunchID()
	f := copyStart("start", launchID, session, LocalNodeName)
	f.Name = "picked"
	mustSend(t, cr.c, f)
	call := nextCopy(t, cr.copies)
	if call.req.From != nil || call.req.To == nil || *call.req.To != n64Peer || call.req.SessionID != session || call.req.CWD != "/work/a" {
		t.Fatalf("copy request = %+v (to %+v), want %s from this machine to n64 in /work/a", call.req, call.req.To, session)
	}
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts before the copy ended", n)
	}
	copyID := uuid.NewString()
	call.finish(SessionCopied{Session: copyID, Bytes: 42}, nil)

	push := nextCall(t, cr.syncs)
	if want := (SyncRequest{Peer: n64Peer, Action: SyncPush, Directory: "/work/a"}); push.req != want {
		t.Fatalf("sync request = %+v, want %+v", push.req, want)
	}
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts before the push ended", n)
	}
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/mirror/work/a"}}, DurationMS: 3}
	push.finish(report, nil)

	start := cr.s.expect(t, TypeStartInstance)
	if start.SessionID != copyID || start.SessionNode != "" || start.CWD != "/mirror/work/a" || start.RequestID != launchID || start.Name != "picked" {
		t.Fatalf("relayed start = %+v, want a resume of %s in /mirror/work/a", start, copyID)
	}
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: start.CWD, LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.s.answerStart(t, start, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "start", inst)
	wantReport(t, got, report)
	wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 42})
	noCopies(t, cr.copies)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeUnsafeStartCopiesThenResumes(t *testing.T) {
	cr := copyableNodeWith(t, nodeUnsafeOps, nil, nil)
	session, launchID := uuid.NewString(), newLaunchID()
	f := copyStart("start", launchID, session, LocalNodeName)
	f.Type = TypeStartUnsafeInstance
	mustSend(t, cr.c, f)
	call := nextCopy(t, cr.copies)
	if call.req.To == nil || *call.req.To != n64Peer || call.req.SessionID != session {
		t.Fatalf("copy request = %+v (to %+v), want %s to n64", call.req, call.req.To, session)
	}
	copyID := uuid.NewString()
	call.finish(SessionCopied{Session: copyID, Bytes: 7}, nil)
	push := nextCall(t, cr.syncs)
	if want := (SyncRequest{Peer: n64Peer, Action: SyncPush, Directory: "/work/a"}); push.req != want {
		t.Fatalf("sync request = %+v, want %+v", push.req, want)
	}
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 2}
	push.finish(report, nil)

	start := cr.s.expect(t, TypeStartUnsafeInstance)
	if start.SessionID != copyID || start.SessionNode != "" || start.CWD != "/work/a" || start.RequestID != launchID {
		t.Fatalf("relayed start = %+v, want an unsafe resume of %s", start, copyID)
	}
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: start.CWD, LinkState: LinkConnected, LaunchRequestID: launchID, Unsafe: true}
	cr.s.answerStart(t, start, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "start", inst)
	wantReport(t, got, report)
	wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 7})
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d sandboxed starts", n)
	}
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyWithoutAPush(t *testing.T) {
	session := uuid.NewString()
	for name, tc := range map[string]struct {
		n64Listed []Instance
		noSync    bool
	}{
		"no_sync": {noSync: true},
		"an instance of the node in the directory": {n64Listed: []Instance{{ID: "there", SessionID: "other", CWD: "/work/a", LinkState: LinkConnected}}},
	} {
		t.Run(name, func(t *testing.T) {
			cr := copyableNode(t, tc.n64Listed, []Instance{{ID: "busy", SessionID: session, CWD: "/work/a", LinkState: LinkConnected}})
			f := copyStart("start", newLaunchID(), session, "pi")
			f.NoSync = tc.noSync
			mustSend(t, cr.c, f)
			call := nextCopy(t, cr.copies)
			if call.req.From == nil || *call.req.From != piPeer || call.req.To == nil || *call.req.To != n64Peer {
				t.Fatalf("copy request from %+v to %+v, want pi to n64", call.req.From, call.req.To)
			}
			copyID := uuid.NewString()
			call.finish(SessionCopied{Session: copyID}, nil)
			start := cr.s.expect(t, TypeStartInstance)
			if start.SessionID != copyID || start.NoSync {
				t.Fatalf("relayed start = %+v, want a resume of %s", start, copyID)
			}
			noCalls(t, cr.syncs)
			inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: f.RequestID}
			cr.s.answerStart(t, start, inst)
			got := readFrame(t, cr.c)
			wantStarted(t, got, "start", inst)
			if got.Sync != nil {
				t.Fatalf("reply carries sync %+v without a push", got.Sync)
			}
			wantPull(t, got, SessionPull{From: "pi", Session: session, Copy: copyID, Running: true})
			wantNoCopyHeld(t, cr.origin)
		})
	}
}

func TestNodeStartCopyFailureStartsNothing(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	for name, tc := range map[string]struct {
		err  error
		code string
		msg  string
	}{
		"plain error":       {err: errors.New("disk full"), code: CodeCopyFailed, msg: "disk full"},
		"coordinator error": {err: &Error{Code: CodeNotFound, Message: "no such session"}, code: CodeNotFound, msg: "no such session"},
		"no new ID":         {code: CodeCopyFailed, msg: "the copy returned no new canonical session ID"},
	} {
		t.Run(name, func(t *testing.T) {
			mustSend(t, cr.c, copyStart("start", newLaunchID(), uuid.NewString(), LocalNodeName))
			nextCopy(t, cr.copies).finish(SessionCopied{}, tc.err)
			got := readFrame(t, cr.c)
			wantMessage(t, got, "start", tc.code, tc.msg)
			if got.Pull != nil || got.Sync != nil {
				t.Fatalf("failed copy reported pull %+v and sync %+v", got.Pull, got.Sync)
			}
			noCalls(t, cr.syncs)
			if n := cr.r.count(TypeStartInstance); n != 0 {
				t.Fatalf("origin relayed %d starts after a failed copy", n)
			}
			wantNoCopyHeld(t, cr.origin)
		})
	}
}

func TestNodeStartTrustRefusalAfterACopyCarriesIt(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID := uuid.NewString(), newLaunchID()
	f := copyStart("start", launchID, session, LocalNodeName)
	f.NoSync = true
	mustSend(t, cr.c, f)
	copyID := uuid.NewString()
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 5}, nil)
	start := cr.s.expect(t, TypeStartInstance)
	refusal := Error{Code: CodeTrustRequired, Message: "/work/a holds project settings or extensions that this machine hasn't been told to trust"}
	mustSend(t, cr.s.link, Frame{Type: TypeResponse, ID: start.ID, RequestID: launchID, Error: &refusal})
	got := readFrame(t, cr.c)
	wantMessage(t, got, "start", refusal.Code, refusal.Message)
	pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 5}
	wantPull(t, got, pull)
	wantNoCopyHeld(t, cr.origin)

	again := Frame{Type: TypeStartInstance, ID: "again", RequestID: launchID, CWD: "/work/a", Node: "n64", SessionID: copyID, Trust: TrustYes}
	mustSend(t, cr.c, again)
	trusted := cr.s.expect(t, TypeStartInstance)
	if trusted.SessionID != copyID || trusted.Trust != TrustYes || trusted.RequestID != launchID {
		t.Fatalf("relayed retry = %+v, want a trusted resume of %s", trusted, copyID)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	inst := Instance{ID: "resumed", SessionID: copyID, LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.s.answerStart(t, trusted, inst)
	got = readFrame(t, cr.c)
	wantStarted(t, got, "again", inst)
	wantPull(t, got, pull)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartUnderACopysLaunchID(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	leaving := cr.r.client(OperationInstanceNodes, OperationNodeStart)
	mustSend(t, leaving, copyStart("start", launchID, session, LocalNodeName))
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 5}, nil)
	push := nextCall(t, cr.syncs)
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	waitContextDone(t, push.ctx, "push for a departed client")
	awaitNothingHeld(t, cr.origin)

	resumeOther := nodeStart("other-session", launchID, "/work/a")
	resumeOther.SessionID = uuid.NewString()
	copyElsewhere := nodeStart("copy-elsewhere", launchID, "/work/b")
	copyElsewhere.SessionID = copyID
	localResume := copyElsewhere
	localResume.ID, localResume.Node, localResume.CWD = "copy-here", "", "/work/a"
	for _, f := range []Frame{nodeStart("fresh", launchID, "/work/a"), resumeOther, copyElsewhere, localResume} {
		wantMessage(t, request(t, cr.c, f), f.ID, CodeInvalidFrame, launchIDReused().Message)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts under a copy's launch ID", n)
	}
	wantNoCopyHeld(t, cr.origin)

	// The client continuing after trust_required resumes the copy under the
	// launch ID.
	resume := nodeStart("resume", launchID, "/work/a")
	resume.SessionID, resume.Trust = copyID, TrustYes
	mustSend(t, cr.c, resume)
	relayed := cr.s.expect(t, TypeStartInstance)
	if relayed.SessionID != copyID || relayed.RequestID != launchID || relayed.Trust != TrustYes || relayed.CWD != "/work/a" {
		t.Fatalf("relayed start = %+v, want a trusted resume of %s under %s", relayed, copyID, launchID)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.s.answerStart(t, relayed, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "resume", inst)
	wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 5})
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRefusals(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session := uuid.NewString()
	for _, tc := range []struct {
		from, code, msg string
	}{
		{from: "elsewhere", code: CodeNotFound, msg: "node not found"},
		{from: "down", code: CodeUnavailable, msg: "node down is unreachable"},
		{from: "n64", code: CodeInvalidFrame, msg: "the saved session is already on n64; resume it without session_node"},
	} {
		wantMessage(t, request(t, cr.c, copyStart(tc.from, newLaunchID(), session, tc.from)), tc.from, tc.code, tc.msg)
	}
	noCopies(t, cr.copies)

	held := make([]*copyCall, 0, maxCopies)
	for i := range maxCopies {
		f := copyStart(fmt.Sprintf("held-%d", i), newLaunchID(), session, LocalNodeName)
		f.CWD = fmt.Sprintf("/work/%d", i)
		mustSend(t, cr.c, f)
		held = append(held, nextCopy(t, cr.copies))
	}
	over := copyStart("over", newLaunchID(), session, LocalNodeName)
	over.CWD = "/work/over"
	wantMessage(t, request(t, cr.c, over), "over", CodeLimitExceeded, fmt.Sprintf("at most %d saved sessions may be copied at once", maxCopies))
	for i, call := range held {
		call.finish(SessionCopied{}, errors.New("stopped by the test"))
		wantError(t, readFrame(t, cr.c), fmt.Sprintf("held-%d", i), CodeCopyFailed)
	}
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d refused starts", n)
	}
	wantNoCopyHeld(t, cr.origin)

	plain := copyableNode(t, nil, nil, WithSessionCopy(nil))
	wantMessage(t, request(t, plain.c, copyStart("off", newLaunchID(), session, LocalNodeName)), "off", CodeUnavailable,
		"copying saved sessions between machines is unavailable here")
}

func TestNodeStartCopyRetryAfterALostLinkResumesTheCopy(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID := uuid.NewString(), newLaunchID()
	mustSend(t, cr.c, copyStart("start", launchID, session, LocalNodeName))
	copyID := uuid.NewString()
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 9}, nil)
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 1}
	nextCall(t, cr.syncs).finish(report, nil)
	cr.s.expect(t, TypeStartInstance)
	if err := cr.s.link.Close(); err != nil {
		t.Fatal(err)
	}
	pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 9}
	lost := readFrame(t, cr.c)
	wantError(t, lost, "start", CodeOutcomeUnknown)
	wantPull(t, lost, pull)
	s := cr.n64.next(t)
	s.list(t)
	awaitNodeListed(t, cr.origin, "n64")

	mustSend(t, cr.c, copyStart("retry", launchID, session, LocalNodeName))
	retry := s.expect(t, TypeStartInstance)
	if retry.SessionID != copyID || retry.RequestID != launchID || retry.SessionNode != "" {
		t.Fatalf("relayed retry = %+v, want a resume of %s under %s", retry, copyID, launchID)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, retry, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "retry", inst)
	wantPull(t, got, pull)
	cr.origin.mu.Lock()
	stillLost := cr.origin.startLost("n64", launchID)
	cr.origin.mu.Unlock()
	if stillLost {
		t.Fatal("start still recorded as lost after the node answered")
	}
	wantNoCopyHeld(t, cr.origin)
}

// awaitNoRoute returns once co has no route to the node named name.
func awaitNoRoute(t *testing.T, co *coordinator, name string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		r := co.nodeRoutes[name]
		co.mu.Unlock()
		if r == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("origin still routes to %s", name)
		}
		time.Sleep(time.Millisecond)
	}
}

// cutN64 ends the link to n64 from the node's side and returns once the
// origin dropped its route, which it can't open again until relinkN64.
func (cr *copyRig) cutN64(t *testing.T) {
	t.Helper()
	cr.r.refuse.Store(true)
	if err := cr.s.link.Close(); err != nil {
		t.Fatal(err)
	}
	awaitNoRoute(t, cr.origin, "n64")
}

// relinkN64 lets the origin link to n64 again and returns the node's link
// once the origin applied its listing of instances.
func (cr *copyRig) relinkN64(t *testing.T, instances ...Instance) *scriptLink {
	t.Helper()
	cr.r.refuse.Store(false)
	cr.s = cr.n64.next(t)
	cr.s.list(t, instances...)
	awaitNodeListed(t, cr.origin, "n64")
	return cr.s
}

func TestNodeStartCopyRetryAfterTheRouteWasLostBeforeTheRelay(t *testing.T) {
	for name, pushed := range map[string]bool{"during the copy": false, "during the push": true} {
		t.Run(name, func(t *testing.T) {
			cr := copyableNode(t, nil, nil)
			session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
			mustSend(t, cr.c, copyStart("start", launchID, session, LocalNodeName))
			call := nextCopy(t, cr.copies)
			report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 2}
			pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 9}
			var got Frame
			if pushed {
				call.finish(SessionCopied{Session: copyID, Bytes: 9}, nil)
				push := nextCall(t, cr.syncs)
				cr.cutN64(t)
				push.finish(report, nil)
				got = readFrame(t, cr.c)
				wantMessage(t, got, "start", CodeUnavailable, "node n64 became unreachable after the sync; nothing was started")
				wantReport(t, got, report)
			} else {
				cr.cutN64(t)
				call.finish(SessionCopied{Session: copyID, Bytes: 9}, nil)
				got = readFrame(t, cr.c)
				wantMessage(t, got, "start", CodeUnavailable, "node n64 became unreachable after the copy; nothing was started")
			}
			wantPull(t, got, pull)
			noCalls(t, cr.syncs)
			if n := cr.r.count(TypeStartInstance); n != 0 {
				t.Fatalf("origin relayed %d starts without a route", n)
			}
			s := cr.relinkN64(t)

			mustSend(t, cr.c, copyStart("retry", launchID, session, LocalNodeName))
			var retryReport *SyncReport
			if !pushed {
				push := nextCall(t, cr.syncs)
				if want := (SyncRequest{Peer: n64Peer, Action: SyncPush, Directory: "/work/a"}); push.req != want {
					t.Fatalf("sync request = %+v, want %+v", push.req, want)
				}
				push.finish(report, nil)
				retryReport = &report
			}
			retry := s.expect(t, TypeStartInstance)
			if retry.SessionID != copyID || retry.RequestID != launchID || retry.SessionNode != "" {
				t.Fatalf("relayed retry = %+v, want a resume of %s under %s", retry, copyID, launchID)
			}
			noCopies(t, cr.copies)
			noCalls(t, cr.syncs)
			inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
			s.answerStart(t, retry, inst)
			got = readFrame(t, cr.c)
			wantStarted(t, got, "retry", inst)
			wantPull(t, got, pull)
			if !reflect.DeepEqual(got.Sync, retryReport) {
				t.Fatalf("retry reply sync = %+v, want %+v", got.Sync, retryReport)
			}
			cr.origin.mu.Lock()
			stillLost := cr.origin.startLost("n64", launchID)
			cr.origin.mu.Unlock()
			if stillLost {
				t.Fatal("start still recorded as lost after the node answered")
			}
			wantNoCopyHeld(t, cr.origin)
		})
	}
}

func TestNodeStartCopyRetryAfterALostRelayDoesNotPush(t *testing.T) {
	there := Instance{ID: "there", SessionID: "other", CWD: "/work/a", LinkState: LinkConnected}
	cr := copyableNode(t, []Instance{there}, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	f := copyStart("start", launchID, session, LocalNodeName)
	mustSend(t, cr.c, f)
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 7}, nil)
	cr.s.expect(t, TypeStartInstance)
	noCalls(t, cr.syncs)
	cr.cutN64(t)
	pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 7}
	lost := readFrame(t, cr.c)
	wantError(t, lost, "start", CodeOutcomeUnknown)
	wantPull(t, lost, pull)
	// The first start may still be launching on the node, which its listing
	// doesn't show.
	s := cr.relinkN64(t)

	f.ID = "retry"
	mustSend(t, cr.c, f)
	retry := s.expect(t, TypeStartInstance)
	if retry.SessionID != copyID || retry.RequestID != launchID || retry.SessionNode != "" || retry.CWD != "/work/a" {
		t.Fatalf("relayed retry = %+v, want a resume of %s under %s in /work/a", retry, copyID, launchID)
	}
	noCalls(t, cr.syncs)
	noCopies(t, cr.copies)
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, retry, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "retry", inst)
	wantPull(t, got, pull)
	if got.Sync != nil {
		t.Fatalf("retry reply carries sync %+v without a push", got.Sync)
	}
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyResumesInTheDirectoryOfTheCopy(t *testing.T) {
	var moved atomic.Bool
	dirs := func(_ Peer, dir string) string {
		if moved.Load() {
			return filepath.Join("/moved", dir)
		}
		return filepath.Join("/mirror", dir)
	}
	cr := copyableNode(t, nil, nil, WithNodeDirectory(dirs))
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	f := copyStart("start", launchID, session, LocalNodeName)
	f.NoSync = true
	mustSend(t, cr.c, f)
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 5}, nil)
	start := cr.s.expect(t, TypeStartInstance)
	if start.CWD != "/mirror/work/a" {
		t.Fatalf("relayed start = %+v, want /mirror/work/a", start)
	}
	refusal := Error{Code: CodeTrustRequired, Message: "/mirror/work/a holds project settings or extensions that this machine hasn't been told to trust"}
	mustSend(t, cr.s.link, Frame{Type: TypeResponse, ID: start.ID, RequestID: launchID, Error: &refusal})
	pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 5}
	got := readFrame(t, cr.c)
	wantMessage(t, got, "start", refusal.Code, refusal.Message)
	wantPull(t, got, pull)
	// The node's directory for the project changes; the copy was saved for
	// the old one.
	moved.Store(true)

	resume := nodeStart("resume", launchID, "/work/a")
	resume.SessionID, resume.Trust = copyID, TrustYes
	mustSend(t, cr.c, resume)
	trusted := cr.s.expect(t, TypeStartInstance)
	if trusted.CWD != "/mirror/work/a" || trusted.SessionID != copyID {
		t.Fatalf("relayed resume = %+v, want a resume of %s in /mirror/work/a", trusted, copyID)
	}
	failed := Error{Code: CodeUnavailable, Message: "the instance failed to start"}
	mustSend(t, cr.s.link, Frame{Type: TypeResponse, ID: trusted.ID, RequestID: launchID, Error: &failed})
	got = readFrame(t, cr.c)
	wantMessage(t, got, "resume", failed.Code, failed.Message)
	wantPull(t, got, pull)

	f.ID = "retry"
	mustSend(t, cr.c, f)
	retry := cr.s.expect(t, TypeStartInstance)
	if retry.CWD != "/mirror/work/a" || retry.SessionID != copyID {
		t.Fatalf("relayed retry = %+v, want a resume of %s in /mirror/work/a", retry, copyID)
	}
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: retry.CWD, LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.s.answerStart(t, retry, inst)
	got = readFrame(t, cr.c)
	wantStarted(t, got, "retry", inst)
	wantPull(t, got, pull)
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRetryOfALaunchedStartWithoutItsCopy(t *testing.T) {
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	cr := copyableNode(t, []Instance{inst}, nil)
	got := request(t, cr.c, copyStart("retry", launchID, session, LocalNodeName))
	wantMessage(t, got, "retry", CodeOutcomeUnknown, copyForgotten().Message)
	if got.Pull != nil {
		t.Fatalf("retry without a recorded copy reported %+v", got.Pull)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts for a copy it doesn't know", n)
	}
	wantNoCopyHeld(t, cr.origin)

	// Until the node lists its instances again, a launched start can't be
	// told apart.
	cr.cutN64(t)
	cr.r.refuse.Store(false)
	cr.n64.next(t).expect(t, TypeWatchInstances)
	wantMessage(t, request(t, cr.c, copyStart("unlisted", launchID, session, LocalNodeName)), "unlisted", CodeOutcomeUnknown,
		"node n64's instances aren't listed yet, so whether this start already ran there is unknown; try again in a moment")
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts, want none", n)
	}
	wantNoCopyHeld(t, cr.origin)
}

// launchCopy runs a no_sync start on n64 under launchID that copies
// session from this machine as copyID and launches inst, and returns the
// copy its reply reports.
func (cr *copyRig) launchCopy(t *testing.T, launchID, session, copyID string, inst Instance) SessionPull {
	t.Helper()
	f := copyStart("start", launchID, session, LocalNodeName)
	f.NoSync = true
	mustSend(t, cr.c, f)
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 6}, nil)
	start := cr.s.expect(t, TypeStartInstance)
	if start.SessionID != copyID {
		t.Fatalf("relayed start = %+v, want a resume of %s", start, copyID)
	}
	cr.s.answerStart(t, start, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "start", inst)
	pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 6}
	wantPull(t, got, pull)
	return pull
}

// awaitRemoteSession returns once co knows the node instance id to work in
// session.
func awaitRemoteSession(t *testing.T, co *coordinator, id, session string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		ri := co.remotes[id]
		known := ri != nil && ri.instance.SessionID == session
		co.mu.Unlock()
		if known {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("origin never saw instance %s in session %s", id, session)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNodeStartCopyRetryOfALaunchedStartReportsItsCopy(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	pull := cr.launchCopy(t, launchID, session, copyID, inst)
	switched := inst
	switched.SessionID = uuid.NewString()
	mustSend(t, cr.s.link, Frame{Type: TypeInstanceUpdate, InstanceID: inst.ID, SessionID: switched.SessionID, Instance: &switched})
	awaitRemoteSession(t, cr.origin, inst.ID, switched.SessionID)

	resume := nodeStart("resume", launchID, "/work/a")
	resume.SessionID = copyID
	for _, f := range []Frame{copyStart("retry", launchID, session, LocalNodeName), resume} {
		got := request(t, cr.c, f)
		wantMessage(t, got, f.ID, CodeOutcomeUnknown, copyReplaced().Message)
		wantPull(t, got, pull)
	}
	if n := cr.r.count(TypeStartInstance); n != 1 {
		t.Fatalf("origin relayed %d starts, want only the first", n)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyResumeAnsweredInAnotherSession(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	pull := cr.launchCopy(t, launchID, session, copyID, inst)
	// The instance switched sessions on the node, but this machine hasn't
	// heard of it, so the resume is relayed and the node answers with the
	// instance as it is now.
	switched := inst
	switched.SessionID = uuid.NewString()

	resume := nodeStart("resume", launchID, "/work/a")
	resume.SessionID, resume.Trust = copyID, TrustYes
	for _, f := range []Frame{resume, copyStart("retry", launchID, session, LocalNodeName)} {
		mustSend(t, cr.c, f)
		relayed := cr.s.expect(t, TypeStartInstance)
		if relayed.SessionID != copyID || relayed.RequestID != launchID {
			t.Fatalf("relayed start = %+v, want a resume of %s under %s", relayed, copyID, launchID)
		}
		cr.s.answerStart(t, relayed, switched)
		got := readFrame(t, cr.c)
		wantMessage(t, got, f.ID, CodeOutcomeUnknown, copyReplaced().Message)
		wantPull(t, got, pull)
		if got.Instance != nil {
			t.Fatalf("reply carries instance %+v of another session", got.Instance)
		}
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRetryNamingAnotherSourceAfterALaunch(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.launchCopy(t, launchID, session, copyID, inst)

	const reused = "this launch request ID was already used for a start of another saved session; start again as a new request"
	otherDir := copyStart("other-directory", launchID, session, LocalNodeName)
	otherDir.CWD = "/work/b"
	for _, f := range []Frame{
		copyStart("other-source", launchID, session, "pi"),
		copyStart("other-session", launchID, uuid.NewString(), LocalNodeName),
		{Type: TypeStartInstance, ID: "other-target", RequestID: launchID, CWD: "/work/a", SessionID: session, SessionNode: "n64"},
		otherDir,
	} {
		wantMessage(t, request(t, cr.c, f), f.ID, CodeInvalidFrame, reused)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 1 {
		t.Fatalf("origin relayed %d starts, want only the first", n)
	}
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRetryAfterTheClientLeftDuringThePush(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	leaving := cr.r.client(OperationInstanceNodes, OperationNodeStart)
	mustSend(t, leaving, copyStart("start", launchID, session, LocalNodeName))
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 5}, nil)
	push := nextCall(t, cr.syncs)
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	waitContextDone(t, push.ctx, "push for a departed client")
	awaitNothingHeld(t, cr.origin)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts for a departed client", n)
	}

	elsewhere := copyStart("elsewhere", launchID, session, LocalNodeName)
	elsewhere.CWD = "/work/b"
	wantMessage(t, request(t, cr.c, elsewhere), "elsewhere", CodeInvalidFrame, launchIDReused().Message)
	noCalls(t, cr.syncs)
	noCopies(t, cr.copies)

	mustSend(t, cr.c, copyStart("retry", launchID, session, LocalNodeName))
	again := nextCall(t, cr.syncs)
	if want := (SyncRequest{Peer: n64Peer, Action: SyncPush, Directory: "/work/a"}); again.req != want {
		t.Fatalf("sync request = %+v, want %+v", again.req, want)
	}
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 4}
	again.finish(report, nil)
	retry := cr.s.expect(t, TypeStartInstance)
	if retry.SessionID != copyID || retry.RequestID != launchID || retry.SessionNode != "" {
		t.Fatalf("relayed retry = %+v, want a resume of %s under %s", retry, copyID, launchID)
	}
	noCopies(t, cr.copies)
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.s.answerStart(t, retry, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "retry", inst)
	wantReport(t, got, report)
	wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 5})
	noCalls(t, cr.syncs)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRetryAfterTheStartCouldNotBeQueued(t *testing.T) {
	bound := maxRouteRequests
	// No request fits on a route, so the start after the copy can't be
	// queued. The coordinator reads the bound under its lock.
	maxRouteRequests = 0
	t.Cleanup(func() { maxRouteRequests = bound })
	cr := copyableNode(t, nil, nil)
	cr.origin.mu.Lock()
	first := cr.origin.nodeRoutes["n64"]
	cr.origin.mu.Unlock()
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	f := copyStart("start", launchID, session, LocalNodeName)
	f.NoSync = true
	mustSend(t, cr.c, f)
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 8}, nil)
	got := readFrame(t, cr.c)
	wantMessage(t, got, "start", CodeUnavailable, "node n64 isn't answering requests")
	pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 8}
	wantPull(t, got, pull)
	wantNoCopyHeld(t, cr.origin)

	cr.origin.mu.Lock()
	maxRouteRequests = bound
	cr.origin.mu.Unlock()
	s := cr.n64.next(t)
	s.list(t)
	deadline := time.Now().Add(testTimeout)
	for {
		cr.origin.mu.Lock()
		r := cr.origin.nodeRoutes["n64"]
		relisted := r != nil && r != first && r.listed
		cr.origin.mu.Unlock()
		if relisted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("origin never relinked to n64")
		}
		time.Sleep(time.Millisecond)
	}

	f.ID = "retry"
	mustSend(t, cr.c, f)
	retry := s.expect(t, TypeStartInstance)
	if retry.SessionID != copyID || retry.RequestID != launchID || retry.SessionNode != "" {
		t.Fatalf("relayed retry = %+v, want a resume of %s under %s", retry, copyID, launchID)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	s.answerStart(t, retry, inst)
	got = readFrame(t, cr.c)
	wantStarted(t, got, "retry", inst)
	wantPull(t, got, pull)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRetryRefusedOnceTheNodeMoved(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	mustSend(t, cr.c, copyStart("start", launchID, session, LocalNodeName))
	call := nextCopy(t, cr.copies)
	cr.cutN64(t)
	call.finish(SessionCopied{Session: copyID}, nil)
	wantMessage(t, readFrame(t, cr.c), "start", CodeUnavailable, copyUnsent("n64").Message)
	cr.r.config.edit("n64", func(p *Peer) { p.Destination = "n64.elsewhere" })
	cr.relinkN64(t)

	wantMessage(t, request(t, cr.c, copyStart("retry", launchID, session, LocalNodeName)), "retry", CodeOutcomeUnknown, nodeMovedAfterStart("n64").Message)
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts after the node moved", n)
	}
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRetryOfAnotherSessionIsRefused(t *testing.T) {
	there := Instance{ID: "there", SessionID: "other", CWD: "/work/a", LinkState: LinkConnected}
	for name, listed := range map[string][]Instance{"pushes first": nil, "joins an instance in the directory": {there}} {
		t.Run(name, func(t *testing.T) {
			cr := copyableNode(t, nil, nil)
			session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
			mustSend(t, cr.c, copyStart("start", launchID, session, LocalNodeName))
			call := nextCopy(t, cr.copies)
			cr.cutN64(t)
			call.finish(SessionCopied{Session: copyID}, nil)
			wantMessage(t, readFrame(t, cr.c), "start", CodeUnavailable, copyUnsent("n64").Message)
			s := cr.relinkN64(t, listed...)

			const reused = "this launch request ID was already used for a start of another saved session; start again as a new request"
			wantMessage(t, request(t, cr.c, copyStart("other-session", launchID, uuid.NewString(), LocalNodeName)), "other-session", CodeInvalidFrame, reused)
			wantMessage(t, request(t, cr.c, copyStart("other-node", launchID, session, "pi")), "other-node", CodeInvalidFrame, reused)
			noCopies(t, cr.copies)
			noCalls(t, cr.syncs)
			if n := cr.r.count(TypeStartInstance); n != 0 {
				t.Fatalf("origin relayed %d starts, want none", n)
			}

			// No push followed the copy and its start never reached the node,
			// so a retry pushes unless it joins an instance working in the
			// directory.
			mustSend(t, cr.c, copyStart("retry", launchID, session, LocalNodeName))
			var want *SyncReport
			if listed == nil {
				push := nextCall(t, cr.syncs)
				if wantReq := (SyncRequest{Peer: n64Peer, Action: SyncPush, Directory: "/work/a"}); push.req != wantReq {
					t.Fatalf("sync request = %+v, want %+v", push.req, wantReq)
				}
				report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 1}
				push.finish(report, nil)
				want = &report
			}
			retry := s.expect(t, TypeStartInstance)
			if retry.SessionID != copyID || retry.RequestID != launchID {
				t.Fatalf("relayed retry = %+v, want a resume of %s under %s", retry, copyID, launchID)
			}
			noCopies(t, cr.copies)
			noCalls(t, cr.syncs)
			inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
			s.answerStart(t, retry, inst)
			got := readFrame(t, cr.c)
			wantStarted(t, got, "retry", inst)
			wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID})
			if !reflect.DeepEqual(got.Sync, want) {
				t.Fatalf("retry reply sync = %+v, want %+v", got.Sync, want)
			}
			wantNoCopyHeld(t, cr.origin)
		})
	}
}

func TestNodeStartCopyRetryJoiningAReconfiguredNodeIsRefused(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	mustSend(t, cr.c, copyStart("start", launchID, session, LocalNodeName))
	call := nextCopy(t, cr.copies)
	cr.cutN64(t)
	call.finish(SessionCopied{Session: copyID, Bytes: 4}, nil)
	wantMessage(t, readFrame(t, cr.c), "start", CodeUnavailable, copyUnsent("n64").Message)
	there := Instance{ID: "there", SessionID: "other", CWD: "/work/a", LinkState: LinkConnected}
	cr.relinkN64(t, there)

	// The copy's start never reached the node, so the retry goes through the
	// gate. A sync of the directory holds it, so the retry, which joins the
	// instance there, waits while the node is reconfigured.
	other := cr.r.client()
	mustSend(t, other, syncFrame("sync", "n64", SyncPush, "/work/a"))
	held := nextCall(t, cr.syncs)
	mustSend(t, cr.c, copyStart("retry", launchID, session, LocalNodeName))
	awaitStarting(t, cr.origin, launchID)
	cr.cutN64(t)
	cr.r.config.edit("n64", func(p *Peer) { p.Destination = "n64.elsewhere" })
	cr.relinkN64(t, there)
	held.finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, other), "sync")

	got := readFrame(t, cr.c)
	wantMessage(t, got, "retry", CodeUnavailable, nodeReconfigured("n64", "nothing was synced or started").Message)
	wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 4})
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts, want none", n)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyRetryDuringThePushCarriesTheCopy(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	mustSend(t, cr.c, copyStart("start", launchID, session, LocalNodeName))
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 3}, nil)
	push := nextCall(t, cr.syncs)
	pull := SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 3}

	again := cr.r.client(OperationInstanceNodes, OperationNodeStart)
	const inProgress = "launch intent already in progress; check the registry"
	got := request(t, again, copyStart("retry", launchID, session, LocalNodeName))
	wantMessage(t, got, "retry", CodeOutcomeUnknown, inProgress)
	wantPull(t, got, pull)
	got = request(t, again, copyStart("other-session", launchID, uuid.NewString(), LocalNodeName))
	wantMessage(t, got, "other-session", CodeOutcomeUnknown, inProgress)
	if got.Pull != nil {
		t.Fatalf("retry of another session reported %+v", got.Pull)
	}
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts during the push", n)
	}

	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 2}
	push.finish(report, nil)
	start := cr.s.expect(t, TypeStartInstance)
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.s.answerStart(t, start, inst)
	got = readFrame(t, cr.c)
	wantStarted(t, got, "start", inst)
	wantPull(t, got, pull)
	if n := cr.r.count(TypeStartInstance); n != 1 {
		t.Fatalf("origin relayed %d starts, want one", n)
	}
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyPushTakesASyncSlot(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	other := cr.r.client()
	calls := make([]*syncCall, 0, maxSyncs)
	for i := range maxSyncs {
		mustSend(t, other, syncFrame(fmt.Sprintf("sync-%d", i), "n64", SyncPush, fmt.Sprintf("/work/%d", i)))
		calls = append(calls, nextCall(t, cr.syncs))
	}
	session, copyID := uuid.NewString(), uuid.NewString()
	mustSend(t, cr.c, copyStart("start", newLaunchID(), session, LocalNodeName))
	nextCopy(t, cr.copies).finish(SessionCopied{Session: copyID, Bytes: 3}, nil)
	got := readFrame(t, cr.c)
	wantMessage(t, got, "start", CodeLimitExceeded, syncLimitError().Message)
	wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 3})
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts past the sync limit", n)
	}
	for i, call := range calls {
		call.finish(SyncReport{}, nil)
		wantSync(t, readFrame(t, other), fmt.Sprintf("sync-%d", i))
	}
	wantNoCopyHeld(t, cr.origin)
}

func TestNodeStartCopyOfADepartedClientIsKeptForARetry(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	session, launchID, copyID := uuid.NewString(), newLaunchID(), uuid.NewString()
	leaving := cr.r.client(OperationInstanceNodes, OperationNodeStart)
	mustSend(t, leaving, copyStart("start", launchID, session, LocalNodeName))
	call := nextCopy(t, cr.copies)
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	awaitDropped(t, cr.origin, "start")
	if err := call.ctx.Err(); err != nil {
		t.Fatalf("copy ended when its client left: %v", err)
	}
	call.finish(SessionCopied{Session: copyID, Bytes: 2}, nil)
	awaitNothingHeld(t, cr.origin)
	noCalls(t, cr.syncs)
	if n := cr.r.count(TypeStartInstance); n != 0 {
		t.Fatalf("origin relayed %d starts for a departed client", n)
	}

	mustSend(t, cr.c, copyStart("retry", launchID, session, LocalNodeName))
	push := nextCall(t, cr.syncs)
	report := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/work/a"}}, DurationMS: 2}
	push.finish(report, nil)
	retry := cr.s.expect(t, TypeStartInstance)
	if retry.SessionID != copyID || retry.RequestID != launchID || retry.SessionNode != "" {
		t.Fatalf("relayed retry = %+v, want a resume of %s under %s", retry, copyID, launchID)
	}
	noCopies(t, cr.copies)
	inst := Instance{ID: "resumed", SessionID: copyID, CWD: "/work/a", LinkState: LinkConnected, LaunchRequestID: launchID}
	cr.s.answerStart(t, retry, inst)
	got := readFrame(t, cr.c)
	wantStarted(t, got, "retry", inst)
	wantReport(t, got, report)
	wantPull(t, got, SessionPull{From: LocalNodeName, Session: session, Copy: copyID, Bytes: 2})
	wantNoCopyHeld(t, cr.origin)
}

// awaitNothingHeld polls until co holds nothing for a start, as
// wantNoCopyHeld checks.
func awaitNothingHeld(t *testing.T, co *coordinator) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		held := co.copies != 0 || len(co.gate.dirs) != 0 || co.gate.syncs != 0 || len(co.startingIDs) != 0
		co.mu.Unlock()
		if !held {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("origin still holds a copy slot, gate entry or launch ID")
		}
		time.Sleep(time.Millisecond)
	}
}
