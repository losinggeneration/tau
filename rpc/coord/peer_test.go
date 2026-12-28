//go:build unix

package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

func staticPeers(peers ...Peer) PeerListFunc {
	return func() ([]Peer, error) { return peers, nil }
}

// peerConfig is a configured node list a test can change.
type peerConfig struct {
	mu    sync.Mutex
	peers []Peer
}

func (p *peerConfig) list() ([]Peer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.peers), nil
}

func (p *peerConfig) edit(name string, change func(*Peer)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.peers {
		if p.peers[i].Name == name {
			change(&p.peers[i])
		}
	}
}

// testPeerTiming shortens every peer interval so failures surface in
// milliseconds.
func testPeerTiming() peerTiming {
	return peerTiming{
		dial:           time.Second,
		handshake:      time.Second,
		probeInterval:  20 * time.Millisecond,
		probeTimeout:   250 * time.Millisecond,
		backoffMin:     100 * time.Millisecond,
		backoffMax:     200 * time.Millisecond,
		slowBackoffMin: 100 * time.Millisecond,
		slowBackoffMax: 200 * time.Millisecond,
		stable:         time.Second,
		reconcile:      10 * time.Millisecond,
	}
}

func fastPeers() RecoverableOption {
	return func(co *coordinator) { co.peerTiming = testPeerTiming() }
}

// logRecorder collects a peer manager's log lines.
type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *logRecorder) logf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

func (r *logRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

// waitLog polls r until ok accepts its lines.
func waitLog(t *testing.T, r *logRecorder, ok func([]string) bool) []string {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		lines := r.all()
		if ok(lines) {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("log never matched: %q", lines)
		}
		time.Sleep(time.Millisecond)
	}
}

// startPeers runs a peer manager without a coordinator server and records
// its log. The manager stops when the test ends.
func startPeers(t *testing.T, timing peerTiming, dial PeerDialFunc, peers ...Peer) (*peerManager, *logRecorder) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	co := &coordinator{ctx: ctx, peerList: staticPeers(peers...), peerDial: dial, peerTiming: timing}
	m := newPeerManager(co)
	rec := new(logRecorder)
	m.logf = rec.logf
	t.Cleanup(func() {
		cancel()
		co.wg.Wait()
	})
	m.reconcile(ctx)
	return m, rec
}

// waitPeer polls m until its only node satisfies ok.
func waitPeer(t *testing.T, m *peerManager, ok func(Node) bool) Node {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		nodes := m.snapshot()
		if len(nodes) == 1 && ok(nodes[0]) {
			return nodes[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("node never matched: %+v", nodes)
		}
		time.Sleep(time.Millisecond)
	}
}

// recordDials sends the time of each dial to at.
func recordDials(dial PeerDialFunc, at chan<- time.Time) PeerDialFunc {
	return func(ctx context.Context, p Peer) (net.Conn, error) {
		select {
		case at <- time.Now():
		default:
		}
		return dial(ctx, p)
	}
}

// collectTimes receives n times from ch.
func collectTimes(t *testing.T, ch <-chan time.Time, n int) []time.Time {
	t.Helper()
	times := make([]time.Time, 0, n)
	for len(times) < n {
		select {
		case at := <-ch:
			times = append(times, at)
		case <-time.After(testTimeout):
			t.Fatalf("got %d of %d events", len(times), n)
		}
	}
	return times
}

func unixDialer(path string) PeerDialFunc {
	return func(ctx context.Context, _ Peer) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}
}

// pipeDialer answers each dial with serve on the far end of an in-memory pipe.
func pipeDialer(serve func(Peer, *Link)) PeerDialFunc {
	return func(_ context.Context, p Peer) (net.Conn, error) {
		local, remote := net.Pipe()
		go func() {
			link := NewLink(remote)
			serve(p, link)
			_ = link.Close()
		}()
		return local, nil
	}
}

// welcomePeer reads a peer's hello and welcomes it with list_nodes.
func welcomePeer(link *Link) bool {
	hello, err := link.Read()
	if err != nil || hello.Role != RolePeer {
		return false
	}
	return link.Send(Frame{Type: TypeWelcome, Version: Version, Role: RolePeer, Operations: []string{TypeListNodes}}) == nil
}

// nodeTarget plays a coordinator that reports node, ignoring probes while
// stalled is set. It returns once the origin closes the link.
func nodeTarget(node Node, stalled *atomic.Bool) func(Peer, *Link) {
	return func(_ Peer, link *Link) {
		if !welcomePeer(link) {
			return
		}
		for {
			f, err := link.Read()
			if err != nil {
				return
			}
			if f.Type != TypeListNodes || stalled.Load() {
				continue
			}
			if err := link.Send(Frame{Type: TypeResponse, ID: f.ID, Nodes: []Node{node}}); err != nil {
				return
			}
		}
	}
}

// flakyTarget plays a coordinator that, on its nth link, answers probes
// until hold(n) has passed since its first answer and then drops the link at
// the next probe, sending the drop time to dropped.
func flakyTarget(hold func(n int) time.Duration, dropped chan<- time.Time) func(Peer, *Link) {
	var links atomic.Int32
	return func(_ Peer, link *Link) {
		n := int(links.Add(1))
		if !welcomePeer(link) {
			return
		}
		var first time.Time
		for {
			f, err := link.Read()
			if err != nil {
				return
			}
			if f.Type != TypeListNodes {
				continue
			}
			if !first.IsZero() && time.Since(first) >= hold(n) {
				select {
				case dropped <- time.Now():
				default:
				}
				return
			}
			if first.IsZero() {
				first = time.Now()
			}
			if err := link.Send(Frame{Type: TypeResponse, ID: f.ID, Nodes: []Node{{NodeID: "target", Local: true}}}); err != nil {
				return
			}
		}
	}
}

// nextRequest reads from link until a frame of type kind arrives.
func nextRequest(link *Link, kind string) (Frame, error) {
	for {
		f, err := link.Read()
		if err != nil || f.Type == kind {
			return f, err
		}
	}
}

// refusingTarget plays a coordinator that welcomes a peer, answers its first
// list_nodes request with code, and closes the link straight away.
func refusingTarget(code string) func(Peer, *Link) {
	return func(_ Peer, link *Link) {
		if !welcomePeer(link) {
			return
		}
		f, err := nextRequest(link, TypeListNodes)
		if err != nil {
			return
		}
		if err := link.Send(Frame{Type: TypeResponse, ID: f.ID, Error: &Error{Code: code, Message: "remote-only message"}}); err != nil {
			return
		}
	}
}

// halfReply plays a coordinator that welcomes a peer, calls cut, writes the
// first half of its list_nodes reply straight to the transport, and closes
// the link.
func halfReply(cut func()) func(Peer, *Link) {
	return func(_ Peer, link *Link) {
		if !welcomePeer(link) {
			return
		}
		f, err := nextRequest(link, TypeListNodes)
		if err != nil {
			return
		}
		data, err := encodeFrame(Frame{Type: TypeResponse, ID: f.ID, Nodes: []Node{{NodeID: "target", Local: true}}})
		if err != nil {
			return
		}
		cut()
		if _, err := link.conn.Write(data[:len(data)/2]); err != nil {
			return
		}
	}
}

// rejectingTarget plays a coordinator that refuses the hello with code.
func rejectingTarget(code string) func(Peer, *Link) {
	return func(_ Peer, link *Link) {
		if _, err := link.Read(); err != nil {
			return
		}
		if err := link.Send(Frame{Type: TypeResponse, Version: Version, Error: &Error{Code: code}}); err != nil {
			return
		}
	}
}

// failingDialer wraps each connection from dial in a failingConn.
func failingDialer(dial PeerDialFunc, fail *atomic.Bool, err error) PeerDialFunc {
	return func(ctx context.Context, p Peer) (net.Conn, error) {
		conn, dialErr := dial(ctx, p)
		if dialErr != nil {
			return nil, dialErr
		}
		return &failingConn{Conn: conn, fail: fail, err: err}, nil
	}
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

func startOrigin(t *testing.T, list PeerListFunc, dial PeerDialFunc) *Link {
	t.Helper()
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "origin"}), WithPeers(list, dial), fastPeers())
	c, _ := h.client()
	return c
}

// runOrigin is startCoordinator with an explicit stop, so a test can time
// shutdown.
func runOrigin(t *testing.T, opts ...RecoverableOption) (*harness, func()) {
	t.Helper()
	h := &harness{t: t, path: filepath.Join(socketDir(t), "c.sock"), workers: make(chan *fakeWorker, 8), cwd: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runWithReceipts(ctx, h.path, h.spawnWorker(), launchTimeout, "", opts...) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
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
	}
	t.Cleanup(stop)
	return h, stop
}

// waitNodes polls list_nodes until ok accepts the reply.
func waitNodes(t *testing.T, c *Link, ok func([]Node) bool) []Node {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		got := request(t, c, Frame{Type: TypeListNodes, ID: uuid.NewString()})
		if got.Error != nil {
			t.Fatalf("list_nodes: %v", got.Error)
		}
		if ok(got.Nodes) {
			return got.Nodes
		}
		if time.Now().After(deadline) {
			t.Fatalf("nodes never matched: %+v", got.Nodes)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitNode polls until the configured node name satisfies ok.
func waitNode(t *testing.T, c *Link, name string, ok func(Node) bool) Node {
	t.Helper()
	var found Node
	waitNodes(t, c, func(nodes []Node) bool {
		i := slices.IndexFunc(nodes, func(n Node) bool { return n.Name == name && !n.Local })
		if i < 0 {
			return false
		}
		found = nodes[i]
		return ok(found)
	})
	return found
}

func inState(state string) func(Node) bool {
	return func(n Node) bool { return n.State == state }
}

func receive(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %q", want)
	}
}

func TestPeerReportsConnectedTarget(t *testing.T) {
	target := startCoordinator(t, nil, launchTimeout, withNode(Node{
		NodeID: "target", Host: "target-host", OS: "linux", Arch: "arm64", Version: "v2", BuildID: "build-t", Git: true, Sandbox: true,
	}))
	tc, _ := target.client()
	target.start(tc, "start")

	c := startOrigin(t, staticPeers(Peer{Name: "remote", Destination: "secret-destination", Command: "secret-command"}), unixDialer(target.path))
	n := waitNode(t, c, "remote", inState(NodeConnected))
	if time.Since(n.LastContact) > testTimeout {
		t.Fatalf("last contact = %v, want recent", n.LastContact)
	}
	n.LastContact = time.Time{}
	want := Node{
		Name: "remote", NodeID: "target", Host: "target-host", OS: "linux", Arch: "arm64", Version: "v2", BuildID: "build-t",
		State: NodeConnected, Instances: 1, Git: true, Sandbox: true,
	}
	if n != want {
		t.Fatalf("remote node = %+v, want %+v", n, want)
	}

	nodes := waitNodes(t, c, func([]Node) bool { return true })
	if len(nodes) != 2 || !nodes[0].Local || nodes[0].NodeID != "origin" {
		t.Fatalf("nodes = %+v, want the origin first", nodes)
	}
	raw, err := json.Marshal(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-") {
		t.Fatalf("nodes leak the destination or command: %s", raw)
	}
}

func TestPeerLookup(t *testing.T) {
	want := Peer{Name: "remote", Destination: "remote.example", Command: "tau"}
	m, _ := startPeers(t, testPeerTiming(), pipeDialer(nodeTarget(Node{NodeID: "target", Git: true, Local: true}, new(atomic.Bool))), want)
	waitPeer(t, m, inState(NodeConnected))

	peer, node, ok := m.lookup("remote")
	if !ok || peer != want {
		t.Fatalf("lookup(remote) = %+v, %v; want %+v", peer, ok, want)
	}
	if node.Name != "remote" || node.NodeID != "target" || node.State != NodeConnected || !node.Git || node.Local {
		t.Fatalf("lookup(remote) status = %+v", node)
	}
	if peer, node, ok := m.lookup("missing"); ok || peer != (Peer{}) || node != (Node{}) {
		t.Fatalf("lookup(missing) = %+v, %+v, %v; want nothing", peer, node, ok)
	}
}

func TestPeerMeasuresTheNodesClock(t *testing.T) {
	m := &peerManager{logf: new(logRecorder).logf, links: make(map[string]*peerLink)}
	l := &peerLink{peer: Peer{Name: "n64"}, config: Peer{Name: "n64"}}
	m.links["n64"] = l
	if _, ok := m.clockAhead("n64"); ok {
		t.Fatal("clock measured before any probe")
	}
	for _, skew := range []time.Duration{-10 * time.Minute, 2 * time.Hour} {
		before := time.Now()
		m.record(l, Node{NodeID: "n64", LastContact: before.Add(skew)})
		ahead, ok := m.clockAhead("n64")
		if !ok || ahead > skew || ahead < skew-testTimeout {
			t.Fatalf("clock ahead = %v (measured %t), want about %v", ahead, ok, skew)
		}
		if _, node, _ := m.lookup("n64"); node.LastContact.Before(before) || time.Since(node.LastContact) > testTimeout {
			t.Fatalf("last contact = %v, want this machine's time of the probe", node.LastContact)
		}
	}
	m.record(l, Node{NodeID: "n64"})
	if ahead, ok := m.clockAhead("n64"); ok {
		t.Fatalf("clock ahead = %v after a status without a clock, want no measurement", ahead)
	}
	if _, ok := m.clockAhead("missing"); ok {
		t.Fatal("clock measured for a node that isn't configured")
	}
}

func TestPeerCommandSettingsKeepLink(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	config := &peerConfig{peers: []Peer{{Name: "remote", Destination: "remote.example", Command: "tau"}}}
	dials := make(chan time.Time, 16)
	dial := recordDials(pipeDialer(nodeTarget(Node{NodeID: "target", Local: true}, new(atomic.Bool))), dials)
	co := &coordinator{ctx: ctx, peerList: config.list, peerDial: dial, peerTiming: testPeerTiming()}
	m := newPeerManager(co)
	m.logf = new(logRecorder).logf
	t.Cleanup(func() {
		cancel()
		co.wg.Wait()
	})
	m.reconcile(ctx)
	waitPeer(t, m, inState(NodeConnected))
	collectTimes(t, dials, 1)

	config.edit("remote", func(p *Peer) { p.AgentCommands, p.MaxCommands = true, 3 })
	m.reconcile(ctx)
	want := Peer{Name: "remote", Destination: "remote.example", Command: "tau", AgentCommands: true, MaxCommands: 3}
	if peer, node, ok := m.lookup("remote"); !ok || peer != want || node.State != NodeConnected {
		t.Fatalf("lookup(remote) = %+v, %s, %v; want %+v still connected", peer, node.State, ok, want)
	}
	select {
	case <-dials:
		t.Fatal("changing command settings redialed the node")
	case <-time.After(quietPeriod):
	}

	config.edit("remote", func(p *Peer) { p.Destination = "other.example" })
	m.reconcile(ctx)
	collectTimes(t, dials, 1)
	if peer, _, _ := m.lookup("remote"); peer.Destination != "other.example" || !peer.AgentCommands {
		t.Fatalf("lookup(remote) after a new destination = %+v", peer)
	}
}

func TestPeerDialErrorSetsState(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		state  string
		detail string
	}{
		"auth failed": {
			&PeerDialError{State: NodeAuthFailed, Err: errors.New("permission denied\n\t(publickey)"), Diagnostic: "ssh: n64.example: raw output"},
			NodeAuthFailed, "permission denied (publickey)",
		},
		"coordinator unavailable": {&PeerDialError{State: NodeCoordinatorUnavailable}, NodeCoordinatorUnavailable, "coordinator is not running"},
		"unknown state":           {&PeerDialError{State: "bogus", Err: errors.New("odd")}, NodeUnreachable, "odd"},
		"unclassified":            {errors.New("dial n64: refused"), NodeUnreachable, errPeerDial.Error()},
		"words shared with the peer": {
			&PeerDialError{State: NodeCoordinatorUnavailable, Err: errors.New("tau is not running on n64")},
			NodeCoordinatorUnavailable, "tau is not running on n64",
		},
		"long detail": {
			&PeerDialError{State: NodeAuthFailed, Err: errors.New(strings.Repeat("x", maxNodeDetailBytes+10))},
			NodeAuthFailed, strings.Repeat("x", maxNodeDetailBytes),
		},
	} {
		t.Run(name, func(t *testing.T) {
			dial := func(context.Context, Peer) (net.Conn, error) { return nil, fmt.Errorf("ssh: %w", tc.err) }
			c := startOrigin(t, staticPeers(Peer{Name: "remote", Destination: "n64", Command: "tau"}), dial)
			if n := waitNode(t, c, "remote", inState(tc.state)); n.Detail != tc.detail {
				t.Fatalf("detail = %q, want %q", n.Detail, tc.detail)
			}
		})
	}
}

func TestRetryingPeerKeepsFailureState(t *testing.T) {
	const calls = 5
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	co := &coordinator{ctx: ctx, peerList: staticPeers(Peer{Name: "remote"}), peerTiming: peerTiming{
		dial: time.Second, backoffMin: time.Millisecond, backoffMax: 2 * time.Millisecond,
		slowBackoffMin: time.Millisecond, slowBackoffMax: 2 * time.Millisecond,
	}}
	var (
		m     *peerManager
		dials int
		seen  []Node
	)
	done := make(chan struct{})
	co.peerDial = func(context.Context, Peer) (net.Conn, error) {
		dials++
		if dials > 1 {
			seen = append(seen, m.snapshot()[0])
		}
		if dials == calls {
			close(done)
		}
		return nil, &PeerDialError{State: NodeAuthFailed, Err: errors.New("permission denied")}
	}
	m = newPeerManager(co)
	m.reconcile(ctx)
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("node was not redialed")
	}
	cancel()
	co.wg.Wait()

	if len(seen) < calls-1 {
		t.Fatalf("recorded %d states, want at least %d", len(seen), calls-1)
	}
	for i, n := range seen {
		if n.State != NodeAuthFailed || n.Detail != "permission denied" {
			t.Fatalf("redial %d saw %s (%q), want %s (%q)", i+2, n.State, n.Detail, NodeAuthFailed, "permission denied")
		}
	}
}

func TestPeerReadErrorClassifies(t *testing.T) {
	var dead atomic.Bool
	cause := &PeerDialError{State: NodeCoordinatorUnavailable, Err: errors.New("tau is not running")}
	dial := failingDialer(pipeDialer(nodeTarget(Node{NodeID: "target", Local: true}, new(atomic.Bool))), &dead, cause)
	c := startOrigin(t, staticPeers(Peer{Name: "remote"}), dial)
	waitNode(t, c, "remote", inState(NodeConnected))

	dead.Store(true)
	n := waitNode(t, c, "remote", inState(NodeCoordinatorUnavailable))
	if n.Detail != "tau is not running" || n.NodeID != "target" || n.Instances != 0 {
		t.Fatalf("node after transport death = %+v, want the last identity and the dialer's detail", n)
	}
}

func TestPeerPartialReplyIsTransportFailure(t *testing.T) {
	cause := &PeerDialError{State: NodeUnreachable, Err: errors.New("ssh exited mid-reply"), Diagnostic: "exit 255"}
	for name, tc := range map[string]struct {
		cause  error
		detail string
	}{
		"transport error": {cause, "ssh exited mid-reply"},
		"end of stream":   {nil, errPeerLost.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			var cut atomic.Bool
			dial := pipeDialer(halfReply(func() { cut.Store(true) }))
			if tc.cause != nil {
				dial = failingDialer(dial, &cut, tc.cause)
			}
			m, _ := startPeers(t, testPeerTiming(), dial, Peer{Name: "remote"})
			n := waitPeer(t, m, func(n Node) bool { return n.State != NodeConnecting })
			if n.State != NodeUnreachable || n.Detail != tc.detail {
				t.Fatalf("node = %s (%q), want %s (%q)", n.State, n.Detail, NodeUnreachable, tc.detail)
			}
		})
	}
}

func TestPeerRefusalBeforeCloseIsKept(t *testing.T) {
	const sessions = 50
	co := &coordinator{ctx: t.Context(), peerDial: pipeDialer(refusingTarget(CodeUnauthorized)), peerTiming: testPeerTiming()}
	m := newPeerManager(co)
	m.logf = new(logRecorder).logf
	l := &peerLink{peer: Peer{Name: "remote"}}
	want := errPeerRefused.Error() + ": " + CodeUnauthorized
	for i := range sessions {
		_, err := m.session(t.Context(), l)
		if state, detail := classifyPeerError(err); state != NodeIncompatible || detail != want {
			t.Fatalf("session %d: %s (%q) from %v, want %s (%q)", i, state, detail, err, NodeIncompatible, want)
		}
	}
}

func TestAwaitTakesReplyQueuedBeforeClose(t *testing.T) {
	m := &peerManager{timing: testPeerTiming()}
	ready := func(id string) (chan Frame, chan struct{}) {
		replies := make(chan Frame, 1)
		replies <- Frame{Type: TypeResponse, ID: id}
		readDone := make(chan struct{})
		close(readDone)
		return replies, readDone
	}
	// With both channels ready, a select alone picks either at random.
	for i := range 50 {
		replies, readDone := ready("probe")
		if f, err := m.await(t.Context(), "probe", replies, readDone); err != nil || f.ID != "probe" {
			t.Fatalf("attempt %d: await = %+v, %v; want the queued reply", i, f, err)
		}
	}
	replies, readDone := ready("other")
	if _, err := m.await(t.Context(), "probe", replies, readDone); !errors.Is(err, errPeerLost) {
		t.Fatalf("await with only another reply queued = %v, want errPeerLost", err)
	}
}

func TestClassifyPeerError(t *testing.T) {
	refusal := func(code string) error {
		_, err := localEntry(Frame{Type: TypeResponse, Error: &Error{Code: code}}, "")
		return err
	}
	transport := &PeerDialError{State: NodeUnreachable, Err: errors.New("ssh exited"), Diagnostic: "exit 255"}
	refused := errPeerRefused.Error() + ": "
	for name, tc := range map[string]struct {
		err    error
		state  string
		detail string
	}{
		"refusal, then the transport closes": {errors.Join(refusal(CodeUnauthorized), transport), NodeIncompatible, refused + CodeUnauthorized},
		"transport failure alone":            {fmt.Errorf("%w: %w", errPeerLost, transport), NodeUnreachable, "ssh exited"},
		"refusal without a code":             {refusal(""), NodeIncompatible, refused + "no code"},
		"refusal with control characters":    {refusal("x\x1b]0;x\x07\u009b"), NodeIncompatible, refused + "unrecognized code"},
		"refusal with an uppercase code":     {refusal("Unauthorized"), NodeIncompatible, refused + "unrecognized code"},
		"refusal with a trailing newline":    {refusal("unauthorized\n"), NodeIncompatible, refused + "unrecognized code"},
		"refusal with the longest code":      {refusal(strings.Repeat("a", 64)), NodeIncompatible, refused + strings.Repeat("a", 64)},
		"refusal with an overlong code":      {refusal(strings.Repeat("a", 65)), NodeIncompatible, refused + "unrecognized code"},
	} {
		t.Run(name, func(t *testing.T) {
			if state, detail := classifyPeerError(tc.err); state != tc.state || detail != tc.detail {
				t.Fatalf("classifyPeerError(%v) = %s (%q), want %s (%q)", tc.err, state, detail, tc.state, tc.detail)
			}
		})
	}
}

func TestPeerRefusalCodeIsSanitized(t *testing.T) {
	for name, tc := range map[string]struct{ code, shown string }{
		"control characters": {"x\x1b]0;x\x07\u009b", "unrecognized code"},
		"well-formed":        {CodeUnauthorized, CodeUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			m, rec := startPeers(t, testPeerTiming(), pipeDialer(refusingTarget(tc.code)), Peer{Name: "remote"})
			detail := errPeerRefused.Error() + ": " + tc.shown
			if n := waitPeer(t, m, inState(NodeIncompatible)); n.Detail != detail || hasControl(n.Detail) {
				t.Fatalf("detail = %q, want %q", n.Detail, detail)
			}
			lines := waitLog(t, rec, func(lines []string) bool { return len(lines) > 0 })
			if want := `node "remote" incompatible: ` + detail; lines[0] != want || hasControl(lines[0]) {
				t.Fatalf("log = %q, want %q", lines[0], want)
			}
		})
	}
}

func TestPeerIncompatibleTargets(t *testing.T) {
	withoutNodes := startCoordinator(t, nil, launchTimeout)
	withoutNodes.client()
	for name, tc := range map[string]struct {
		dial   PeerDialFunc
		detail string
	}{
		"rejects the peer role": {pipeDialer(rejectingTarget(CodeInvalidRole)), "node does not accept links from other nodes"},
		"rejects the version":   {pipeDialer(rejectingTarget(CodeUnsupportedVersion)), "node runs an incompatible protocol version"},
		"lacks list_nodes":      {unixDialer(withoutNodes.path), errPeerNoNodes.Error()},
		"refuses list_nodes":    {pipeDialer(refusingTarget(CodeUnauthorized)), "node refused the status request: unauthorized"},
		"list_nodes unavailable": {
			pipeDialer(refusingTarget(CodeUnavailable)), "node refused the status request: unavailable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := startOrigin(t, staticPeers(Peer{Name: "remote"}), tc.dial)
			if n := waitNode(t, c, "remote", inState(NodeIncompatible)); n.Detail != tc.detail {
				t.Fatalf("detail = %q, want %q", n.Detail, tc.detail)
			}
		})
	}
}

func TestPeerWithOwnNodeIDIsIncompatible(t *testing.T) {
	target := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "origin"}))
	target.client()
	c := startOrigin(t, staticPeers(Peer{Name: "loop"}), unixDialer(target.path))
	if n := waitNode(t, c, "loop", inState(NodeIncompatible)); n.Detail != errPeerSelf.Error() {
		t.Fatalf("detail = %q, want %q", n.Detail, errPeerSelf.Error())
	}
}

func TestStalledPeerIsClosedAndRedialed(t *testing.T) {
	var (
		stalled atomic.Bool
		dials   atomic.Int32
	)
	closed := make(chan string, 64)
	serve := nodeTarget(Node{NodeID: "target", Local: true}, &stalled)
	dial := pipeDialer(func(p Peer, link *Link) {
		dials.Add(1)
		serve(p, link)
		select {
		case closed <- p.Name:
		default:
		}
	})
	c := startOrigin(t, staticPeers(Peer{Name: "remote"}), dial)
	waitNode(t, c, "remote", inState(NodeConnected))
	before := dials.Load()

	stalled.Store(true)
	receive(t, closed, "remote")
	if n := waitNode(t, c, "remote", inState(NodeUnreachable)); n.Detail != errPeerStalled.Error() || n.NodeID != "target" {
		t.Fatalf("stalled node = %+v", n)
	}

	stalled.Store(false)
	waitNode(t, c, "remote", inState(NodeConnected))
	if dials.Load() <= before {
		t.Fatal("stalled node was not redialed")
	}
}

func TestBlockedPeerDoesNotDelayCoordinator(t *testing.T) {
	blocked := func(ctx context.Context, _ Peer) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	h, stop := runOrigin(t, withNode(Node{NodeID: "origin"}), WithPeers(staticPeers(Peer{Name: "slow"}), blocked))
	start := time.Now()
	c, _ := h.client()
	if list := request(t, c, Frame{Type: TypeListInstances, ID: "list"}); list.Error != nil {
		t.Fatalf("list_instances = %+v", list)
	}
	waitNode(t, c, "slow", inState(NodeConnecting))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("client served after %v with a blocked node", elapsed)
	}

	start = time.Now()
	stop()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdown took %v with a blocked node", elapsed)
	}
}

// stuckCloseConn blocks in Close until release is closed, as an ssh
// transport does while its child exits. Each Close is reported on closes.
type stuckCloseConn struct {
	net.Conn
	closes  chan<- struct{}
	release <-chan struct{}
}

func (c *stuckCloseConn) Close() error {
	select {
	case c.closes <- struct{}{}:
	default:
	}
	<-c.release
	return c.Conn.Close()
}

func TestFailingNodeLinkDoesNotWaitForItsTransport(t *testing.T) {
	closes := make(chan struct{}, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	serve := pipeDialer(n.serve)
	dial := func(ctx context.Context, p Peer) (net.Conn, error) {
		conn, err := serve(ctx, p)
		if err != nil {
			return nil, err
		}
		return &stuckCloseConn{Conn: conn, closes: closes, release: release}, nil
	}
	m, _ := startPeers(t, testPeerTiming(), dial, Peer{Name: "n64", Destination: "n64.local"})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	s := n.next(t)
	s.expect(t, TypeWatchInstances)

	co := m.co
	failed := make(chan struct{})
	go func() {
		defer close(failed)
		co.mu.Lock()
		defer co.mu.Unlock()
		co.nodeRoutes["n64"].link.fail(errNodeUnanswered)
	}()
	select {
	case <-failed:
	case <-time.After(testTimeout):
		t.Fatal("failing the link under the coordinator's lock waited for its transport to close")
	}
	select {
	case <-closes:
	case <-time.After(testTimeout):
		t.Fatal("the link never closed its transport")
	}

	// With the node's end closed too, only the transport's close holds the
	// session.
	if err := s.link.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
	time.Sleep(quietPeriod)
	if nodes := m.snapshot(); len(nodes) != 1 || nodes[0].State != NodeConnected {
		t.Fatalf("session ended while its transport was still closing: %+v", nodes)
	}
	releaseOnce.Do(func() { close(release) })
	waitPeer(t, m, func(n Node) bool { return n.State != NodeConnected })
}

func TestPeerListChanges(t *testing.T) {
	var (
		mu    sync.Mutex
		peers []Peer
	)
	list := func() ([]Peer, error) {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(peers), nil
	}
	set := func(p ...Peer) {
		mu.Lock()
		defer mu.Unlock()
		peers = p
	}
	dialed := make(chan string, 64)
	closed := make(chan string, 64)
	serve := nodeTarget(Node{NodeID: "target", Local: true}, new(atomic.Bool))
	dial := pipeDialer(func(p Peer, link *Link) {
		dialed <- p.Destination
		serve(p, link)
		closed <- p.Destination
	})
	c := startOrigin(t, list, dial)
	waitNodes(t, c, func(nodes []Node) bool { return len(nodes) == 1 })

	set(Peer{Name: "a", Destination: "one"})
	receive(t, dialed, "one")
	waitNode(t, c, "a", inState(NodeConnected))

	set(Peer{Name: "a", Destination: "two"})
	receive(t, closed, "one")
	receive(t, dialed, "two")
	waitNode(t, c, "a", inState(NodeConnected))

	set()
	receive(t, closed, "two")
	waitNodes(t, c, func(nodes []Node) bool { return len(nodes) == 1 })
}

func TestCancelClosesPeerLinks(t *testing.T) {
	closed := make(chan string, 1)
	serve := nodeTarget(Node{NodeID: "target", Local: true}, new(atomic.Bool))
	dial := pipeDialer(func(p Peer, link *Link) {
		serve(p, link)
		closed <- p.Name
	})
	h, stop := runOrigin(t, withNode(Node{NodeID: "origin"}), WithPeers(staticPeers(Peer{Name: "remote"}), dial), fastPeers())
	c, _ := h.client()
	waitNode(t, c, "remote", inState(NodeConnected))
	stop()
	receive(t, closed, "remote")
}

func TestPeerListErrorKeepsCurrentSet(t *testing.T) {
	var (
		failing atomic.Bool
		calls   atomic.Int32
	)
	list := func() ([]Peer, error) {
		calls.Add(1)
		if failing.Load() {
			return nil, errors.New("config unreadable")
		}
		return []Peer{{Name: "a"}, {Name: "a", Destination: "duplicate"}}, nil
	}
	dial := pipeDialer(nodeTarget(Node{NodeID: "target", Local: true}, new(atomic.Bool)))
	c := startOrigin(t, list, dial)
	waitNode(t, c, "a", inState(NodeConnected))
	failing.Store(true)
	failed := calls.Load()
	nodes := waitNodes(t, c, func([]Node) bool { return calls.Load() >= failed+2 })
	if len(nodes) != 2 || nodes[1].Name != "a" {
		t.Fatalf("nodes after a list error = %+v, want the current set", nodes)
	}
}

func TestPeerHandshakeUsesPeerLimit(t *testing.T) {
	general := handshakeTimeout
	handshakeTimeout = 20 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = general })

	const delay = 100 * time.Millisecond
	serve := nodeTarget(Node{NodeID: "target", Local: true}, new(atomic.Bool))
	slow := pipeDialer(func(p Peer, link *Link) {
		time.Sleep(delay)
		serve(p, link)
	})
	for name, tc := range map[string]struct {
		limit  time.Duration
		state  string
		detail string
	}{
		"within the peer limit": {time.Second, NodeConnected, ""},
		"beyond the peer limit": {delay / 4, NodeUnreachable, errPeerHandshake.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			timing := testPeerTiming()
			timing.handshake = tc.limit
			m, _ := startPeers(t, timing, slow, Peer{Name: "remote"})
			if n := waitPeer(t, m, inState(tc.state)); n.Detail != tc.detail {
				t.Fatalf("detail = %q, want %q", n.Detail, tc.detail)
			}
		})
	}
}

func TestPeerBackoff(t *testing.T) {
	b := peerBackoff{timing: peerTiming{
		backoffMin: time.Second, backoffMax: 4 * time.Second,
		slowBackoffMin: 30 * time.Second, slowBackoffMax: 2 * time.Minute,
		stable: 30 * time.Second,
	}}
	const (
		brief  = time.Second
		stable = 30 * time.Second
	)
	for i, step := range []struct {
		state     string
		connected time.Duration
		want      time.Duration
	}{
		{NodeUnreachable, 0, time.Second},
		{NodeUnreachable, brief, 2 * time.Second},
		{NodeUnreachable, brief, 4 * time.Second},
		{NodeCoordinatorUnavailable, 0, 4 * time.Second},
		{NodeUnreachable, stable, time.Second},
		{NodeAuthFailed, 0, 30 * time.Second},
		{NodeAuthFailed, 0, time.Minute},
		{NodeIncompatible, brief, 2 * time.Minute},
		{NodeIncompatible, 0, 2 * time.Minute},
		{NodeUnreachable, 0, 4 * time.Second},
		{NodeAuthFailed, stable, 30 * time.Second},
	} {
		if got := b.next(step.state, step.connected); got != step.want {
			t.Fatalf("step %d: next(%s, %v) = %v, want %v", i, step.state, step.connected, got, step.want)
		}
	}
}

func TestPersistentFailuresRetrySlowly(t *testing.T) {
	for _, state := range []string{NodeAuthFailed, NodeIncompatible} {
		t.Run(state, func(t *testing.T) {
			timing := testPeerTiming()
			timing.backoffMin, timing.backoffMax = time.Millisecond, time.Millisecond
			timing.slowBackoffMin, timing.slowBackoffMax = 60*time.Millisecond, 60*time.Millisecond
			dials := make(chan time.Time, 16)
			fail := func(context.Context, Peer) (net.Conn, error) {
				return nil, &PeerDialError{State: state, Err: errors.New("refused")}
			}
			startPeers(t, timing, recordDials(fail, dials), Peer{Name: "remote"})
			times := collectTimes(t, dials, 3)
			for i := 1; i < len(times); i++ {
				if gap, want := times[i].Sub(times[i-1]), timing.slowBackoffMin/2; gap < want {
					t.Fatalf("dial %d came %v after the previous one, want at least %v", i+1, gap, want)
				}
			}
		})
	}
}

func TestShortSessionsKeepGrowingBackoff(t *testing.T) {
	timing := testPeerTiming()
	timing.probeInterval = 2 * time.Millisecond
	timing.backoffMin, timing.backoffMax = 10*time.Millisecond, time.Second
	timing.stable = time.Second
	dials := make(chan time.Time, 16)
	dropped := make(chan time.Time, 16)
	target := flakyTarget(func(int) time.Duration { return 0 }, dropped)
	_, rec := startPeers(t, timing, recordDials(pipeDialer(target), dials), Peer{Name: "remote"})

	dialed := collectTimes(t, dials, 5)
	drops := collectTimes(t, dropped, 4)
	// The fourth short session leaves a delay of 8×backoffMin, and the
	// jittered wait is at least half of the delay.
	if wait, want := dialed[4].Sub(drops[3]), 4*timing.backoffMin; wait < want {
		t.Fatalf("redialed %v after the fourth short session, want at least %v", wait, want)
	}
	var connected int
	for _, line := range rec.all() {
		if line == `node "remote" connected` {
			connected++
		}
	}
	if connected < 4 {
		t.Fatalf("logged %d connections, want every short session to connect: %q", connected, rec.all())
	}
}

func TestStableSessionResetsBackoff(t *testing.T) {
	const short = 4
	timing := testPeerTiming()
	timing.probeInterval = 2 * time.Millisecond
	timing.backoffMin, timing.backoffMax = 10*time.Millisecond, time.Second
	timing.stable = 50 * time.Millisecond
	hold := func(n int) time.Duration {
		if n == short+1 {
			return 80 * time.Millisecond
		}
		return 0
	}
	dials := make(chan time.Time, 16)
	dropped := make(chan time.Time, 16)
	startPeers(t, timing, recordDials(pipeDialer(flakyTarget(hold, dropped)), dials), Peer{Name: "remote"})

	dialed := collectTimes(t, dials, short+2)
	drops := collectTimes(t, dropped, short+1)
	if wait, want := dialed[short].Sub(drops[short-1]), 4*timing.backoffMin; wait < want {
		t.Fatalf("redialed %v after the short sessions, want at least %v", wait, want)
	}
	// Without the reset the delay would have grown to 16×backoffMin, and the
	// jittered wait is at least half the delay. With it the wait is at most
	// backoffMin, eight times sooner.
	if wait, noReset := dialed[short+1].Sub(drops[short]), 16*timing.backoffMin/2; wait >= noReset {
		t.Fatalf("redialed %v after a stable session, want sooner than the %v the grown backoff allows", wait, noReset)
	}
}

func TestPeerLogsRepeatedFailureOnce(t *testing.T) {
	timing := testPeerTiming()
	timing.slowBackoffMin, timing.slowBackoffMax = time.Millisecond, time.Millisecond
	dials := make(chan time.Time, 16)
	fail := func(context.Context, Peer) (net.Conn, error) {
		return nil, &PeerDialError{
			State:      NodeAuthFailed,
			Err:        errors.New("permission denied"),
			Diagnostic: "ssh: n64.example:\n\tPermission denied (publickey)",
		}
	}
	m, rec := startPeers(t, timing, recordDials(fail, dials), Peer{Name: "remote"})
	collectTimes(t, dials, 5)

	want := []string{`node "remote" auth_failed: permission denied (ssh: n64.example: Permission denied (publickey))`}
	if got := rec.all(); !slices.Equal(got, want) {
		t.Fatalf("log = %q, want %q", got, want)
	}
	if n := m.snapshot()[0]; n.Detail != "permission denied" {
		t.Fatalf("detail = %q, want only the client-safe message", n.Detail)
	}
}

func TestPeerDialErrorLogsOneSafeLine(t *testing.T) {
	fail := func(context.Context, Peer) (net.Conn, error) {
		return nil, &PeerDialError{
			State:      NodeAuthFailed,
			Err:        errors.New("denied\x1b[31m\nretry"),
			Diagnostic: "ssh:\x1b]0;pwn\x07\r\nhost\u009b",
		}
	}
	m, rec := startPeers(t, testPeerTiming(), fail, Peer{Name: "remote"})
	if n := waitPeer(t, m, inState(NodeAuthFailed)); n.Detail != "denied?[31m retry" {
		t.Fatalf("detail = %q, want control characters replaced", n.Detail)
	}
	lines := waitLog(t, rec, func(lines []string) bool { return len(lines) > 0 })
	want := `node "remote" auth_failed: denied?[31m retry (ssh:?]0;pwn? host?)`
	if lines[0] != want || hasControl(lines[0]) {
		t.Fatalf("log = %q, want %q", lines[0], want)
	}
}

func TestPeerLogsStallAndRecovery(t *testing.T) {
	var stalled atomic.Bool
	timing := testPeerTiming()
	timing.probeInterval = 5 * time.Millisecond
	timing.probeTimeout = 50 * time.Millisecond
	timing.backoffMin, timing.backoffMax = 10*time.Millisecond, 20*time.Millisecond
	dial := pipeDialer(nodeTarget(Node{NodeID: "target", Local: true}, &stalled))
	_, rec := startPeers(t, timing, dial, Peer{Name: "remote"})

	logged := func(n int) func([]string) bool {
		return func(lines []string) bool { return len(lines) >= n }
	}
	waitLog(t, rec, logged(1))
	stalled.Store(true)
	waitLog(t, rec, logged(2))
	stalled.Store(false)
	got := waitLog(t, rec, logged(3))

	connected := `node "remote" connected`
	want := []string{connected, `node "remote" unreachable: node stopped responding`, connected}
	if !slices.Equal(got, want) {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestPeerDiagnosticIsOneBoundedLine(t *testing.T) {
	err := fmt.Errorf("dial: %w", &PeerDialError{
		State:      NodeUnreachable,
		Diagnostic: "ssh: connect\r\n\thost n64\n" + strings.Repeat("é", maxPeerDiagnosticBytes),
	})
	got := peerDiagnostic(err)
	if strings.ContainsAny(got, "\r\n\t") || len(got) > maxPeerDiagnosticBytes || !utf8.ValidString(got) || !strings.HasPrefix(got, "ssh: connect host n64 é") {
		t.Fatalf("diagnostic = %q (%d bytes), want one valid line within %d bytes", got, len(got), maxPeerDiagnosticBytes)
	}
	if got := peerDiagnostic(errors.New("plain")); got != "" {
		t.Fatalf("diagnostic of a plain error = %q, want none", got)
	}
}
