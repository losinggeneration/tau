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

	"github.com/google/uuid"
)

func staticPeers(peers ...Peer) PeerListFunc {
	return func() ([]Peer, error) { return peers, nil }
}

// fastPeers shortens every peer interval so failures surface in milliseconds.
func fastPeers() RecoverableOption {
	return func(co *coordinator) {
		co.peerTiming = peerTiming{
			dial:          time.Second,
			handshake:     time.Second,
			probeInterval: 20 * time.Millisecond,
			probeTimeout:  250 * time.Millisecond,
			backoffMin:    100 * time.Millisecond,
			backoffMax:    200 * time.Millisecond,
			reconcile:     10 * time.Millisecond,
		}
	}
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

// nodeTarget plays a coordinator that reports node, ignoring probes while
// stalled is set. It returns once the origin closes the link.
func nodeTarget(node Node, stalled *atomic.Bool) func(Peer, *Link) {
	return func(_ Peer, link *Link) {
		hello, err := link.Read()
		if err != nil || hello.Role != RolePeer {
			return
		}
		if err := link.Send(Frame{Type: TypeWelcome, Version: Version, Role: RolePeer, Operations: []string{TypeListNodes}}); err != nil {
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

// failingConn models a transport that dies after connecting: once fail is
// set, every read reports err.
type failingConn struct {
	net.Conn
	fail *atomic.Bool
	err  error
}

func (c *failingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.fail.Load() {
		return 0, c.err
	}
	return n, err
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

func TestPeerDialErrorSetsState(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		state  string
		detail string
	}{
		"auth failed": {
			&PeerDialError{State: NodeAuthFailed, Err: errors.New("permission denied\n\t(publickey)")},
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
	pipe := pipeDialer(nodeTarget(Node{NodeID: "target", Local: true}, new(atomic.Bool)))
	dial := func(ctx context.Context, p Peer) (net.Conn, error) {
		conn, err := pipe(ctx, p)
		if err != nil {
			return nil, err
		}
		return &failingConn{Conn: conn, fail: &dead, err: cause}, nil
	}
	c := startOrigin(t, staticPeers(Peer{Name: "remote"}), dial)
	waitNode(t, c, "remote", inState(NodeConnected))

	dead.Store(true)
	n := waitNode(t, c, "remote", inState(NodeCoordinatorUnavailable))
	if n.Detail != "tau is not running" || n.NodeID != "target" || n.Instances != 0 {
		t.Fatalf("node after transport death = %+v, want the last identity and the dialer's detail", n)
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
