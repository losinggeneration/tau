package coord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// maxPeers bounds the configured nodes one coordinator links to.
const maxPeers = 16

const (
	peerDialTimeout = 15 * time.Second
	// Link.handshake caps every handshake at handshakeTimeout.
	peerHandshakeTimeout  = handshakeTimeout
	peerProbeInterval     = 15 * time.Second
	peerProbeTimeout      = 10 * time.Second
	peerBackoffMin        = time.Second
	peerBackoffMax        = time.Minute
	peerReconcileInterval = 2 * time.Second
)

// Peer is one configured node. Destination and Command are opaque to the
// coordinator; it hands them to the dial function and redials when either
// changes.
type Peer struct {
	Name        string
	Destination string
	Command     string
}

// PeerListFunc returns the configured nodes. The coordinator calls it at
// startup and then every few seconds; an error keeps the current set.
type PeerListFunc func() ([]Peer, error)

// PeerDialFunc opens a byte stream to peer's coordinator client socket. It
// must return promptly once ctx is done. Return a *PeerDialError, from the
// call or later from the connection's Read, to classify a failure.
type PeerDialFunc func(ctx context.Context, peer Peer) (net.Conn, error)

// PeerDialError classifies a failed peer link. State is a node link state
// such as NodeAuthFailed or NodeCoordinatorUnavailable; any other value is
// reported as NodeUnreachable. Err's message becomes the node's detail and
// is shown to every client as written, so the dialer must keep hosts,
// commands, and secrets out of it.
type PeerDialError struct {
	State string
	Err   error
}

// Error implements error.
func (e *PeerDialError) Error() string {
	if e.Err == nil {
		return e.State
	}
	return e.State + ": " + e.Err.Error()
}

// Unwrap returns the underlying failure.
func (e *PeerDialError) Unwrap() error {
	return e.Err
}

// WithPeers links this coordinator to each node list returns, through a
// connection from dial. Clients see the nodes' status through list_nodes,
// which also requires WithLocalNode. A slow or offline node never delays
// startup, clients, or local instances.
func WithPeers(list PeerListFunc, dial PeerDialFunc) RecoverableOption {
	return func(co *coordinator) { co.peerList, co.peerDial = list, dial }
}

type peerTiming struct {
	dial          time.Duration
	handshake     time.Duration
	probeInterval time.Duration
	probeTimeout  time.Duration
	backoffMin    time.Duration
	backoffMax    time.Duration
	reconcile     time.Duration
}

func defaultPeerTiming() peerTiming {
	return peerTiming{
		dial:          peerDialTimeout,
		handshake:     peerHandshakeTimeout,
		probeInterval: peerProbeInterval,
		probeTimeout:  peerProbeTimeout,
		backoffMin:    peerBackoffMin,
		backoffMax:    peerBackoffMax,
		reconcile:     peerReconcileInterval,
	}
}

// The messages of these errors are shown to clients as node details.
var (
	errPeerDial      = errors.New("connection failed")
	errPeerHandshake = errors.New("handshake failed")
	errPeerLost      = errors.New("connection lost")
	errPeerStalled   = errors.New("node stopped responding")
	errPeerSelf      = errors.New("node is this machine")
	errPeerNoNodes   = errors.New("node does not report its status")
)

var peerStates = []string{NodeUnreachable, NodeAuthFailed, NodeIncompatible, NodeCoordinatorUnavailable}

// peerManager keeps one link per configured node. Its mutex guards only the
// status snapshot: it never takes co.mu, and no I/O happens under it.
type peerManager struct {
	co     *coordinator
	list   PeerListFunc
	dial   PeerDialFunc
	timing peerTiming

	// applied and listErr are owned by run.
	applied []Peer
	listErr string

	mu    sync.Mutex
	order []string
	links map[string]*peerLink
}

type peerLink struct {
	peer   Peer
	cancel context.CancelFunc
	node   Node // guarded by peerManager.mu
}

func newPeerManager(co *coordinator) *peerManager {
	return &peerManager{co: co, list: co.peerList, dial: co.peerDial, timing: co.peerTiming, links: make(map[string]*peerLink)}
}

// run reconciles the configured nodes until the coordinator stops. Each
// node's goroutine derives from co.ctx, so shutdown closes every link.
func (m *peerManager) run() {
	ctx := m.co.ctx
	ticker := time.NewTicker(m.timing.reconcile)
	defer ticker.Stop()
	for {
		m.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *peerManager) reconcile(ctx context.Context) {
	list, err := m.list()
	if err != nil {
		if msg := err.Error(); msg != m.listErr {
			m.listErr = msg
			logf("list nodes: %v", err)
		}
		return
	}
	m.listErr = ""
	if slices.Equal(list, m.applied) {
		return
	}
	m.applied = slices.Clone(list)
	want := make(map[string]Peer, len(list))
	order := make([]string, 0, min(len(list), maxPeers))
	for _, p := range list {
		_, duplicate := want[p.Name]
		switch {
		case p.Name == "" || len(p.Name) > maxIDBytes || !utf8.ValidString(p.Name):
			logf("ignoring node with invalid name %.64q", p.Name)
		case duplicate:
			logf("ignoring duplicate node %.64q", p.Name)
		case len(order) == maxPeers:
			logf("ignoring node %.64q: at most %d nodes are supported", p.Name, maxPeers)
		default:
			want[p.Name] = p
			order = append(order, p.Name)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for name, l := range m.links {
		if p, ok := want[name]; !ok || p != l.peer {
			l.cancel()
			delete(m.links, name)
		}
	}
	for _, name := range order {
		if _, ok := m.links[name]; ok {
			continue
		}
		peerCtx, cancel := context.WithCancel(ctx)
		l := &peerLink{peer: want[name], cancel: cancel, node: Node{Name: name, State: NodeConnecting}}
		m.links[name] = l
		m.co.wg.Go(func() { m.runPeer(peerCtx, l) })
	}
	m.order = order
}

func (m *peerManager) snapshot() []Node {
	m.mu.Lock()
	defer m.mu.Unlock()
	nodes := make([]Node, 0, len(m.order))
	for _, name := range m.order {
		if l := m.links[name]; l != nil {
			nodes = append(nodes, l.node)
		}
	}
	return nodes
}

// runPeer links to one node until ctx ends, redialing with capped,
// jittered exponential backoff. The node starts as connecting and, while
// redialing, keeps its last failure until a session connects or fails
// differently.
func (m *peerManager) runPeer(ctx context.Context, l *peerLink) {
	backoff := m.timing.backoffMin
	for {
		connected, err := m.session(ctx, l)
		if ctx.Err() != nil {
			return
		}
		state, detail := classifyPeerError(err)
		m.setState(l, state, detail)
		if connected {
			backoff = m.timing.backoffMin
		}
		wait := backoff/2 + rand.N(backoff/2+1)
		backoff = min(2*backoff, m.timing.backoffMax)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// setState keeps the node's last known identity and contact time.
func (m *peerManager) setState(l *peerLink, state, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l.node.State, l.node.Detail, l.node.Instances = state, detail, 0
}

func (m *peerManager) record(l *peerLink, remote Node) {
	remote.Name, remote.Local = l.peer.Name, false
	remote.State, remote.Detail = NodeConnected, ""
	remote.LastContact = time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	l.node = remote
}

// session dials l's node, handshakes, and probes it until the link fails or
// ctx ends. connected reports whether the node answered at least once.
func (m *peerManager) session(ctx context.Context, l *peerLink) (connected bool, err error) {
	dialCtx, cancel := context.WithTimeout(ctx, m.timing.dial)
	conn, err := m.dial(dialCtx, l.peer)
	cancel()
	if err != nil {
		if conn != nil {
			err = errors.Join(err, conn.Close())
		}
		return false, fmt.Errorf("%w: %w", errPeerDial, err)
	}
	if conn == nil {
		return false, errPeerDial
	}
	link := NewLink(conn)
	stop := context.AfterFunc(ctx, func() { link.fail(ctx.Err()) })
	defer func() {
		stop()
		if closeErr := link.Close(); closeErr != nil {
			logf("node %.64q: %v", l.peer.Name, closeErr)
		}
	}()

	handshakeCtx, cancel := context.WithTimeout(ctx, m.timing.handshake)
	welcome, err := link.handshake(handshakeCtx, Frame{Role: RolePeer})
	cancel()
	if err != nil {
		return false, fmt.Errorf("%w: %w", errPeerHandshake, err)
	}
	if !slices.Contains(welcome.Operations, TypeListNodes) {
		return false, errPeerNoNodes
	}

	// The transport's read error may carry a *PeerDialError, so it joins
	// whatever ended the session.
	var readErr error
	replies := make(chan Frame, 1)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			f, failure := link.Read()
			if failure != nil {
				readErr = failure
				return
			}
			if f.Type != TypeResponse {
				continue
			}
			select {
			case replies <- f:
			case <-link.Done():
				return
			}
		}
	}()
	defer func() {
		link.fail(net.ErrClosed)
		<-readDone
		err = errors.Join(err, readErr)
	}()

	self := m.co.localIdentity().NodeID
	for {
		id := uuid.NewString()
		if err = link.Send(Frame{Type: TypeListNodes, ID: id}); err != nil {
			return connected, fmt.Errorf("%w: %w", errPeerLost, err)
		}
		var (
			reply  Frame
			remote Node
		)
		if reply, err = m.await(ctx, id, replies, readDone); err != nil {
			return connected, err
		}
		if remote, err = localEntry(reply, self); err != nil {
			return connected, err
		}
		connected = true
		m.record(l, remote)
		timer := time.NewTimer(m.timing.probeInterval)
		select {
		case <-timer.C:
		case <-readDone:
			timer.Stop()
			return connected, errPeerLost
		case <-ctx.Done():
			timer.Stop()
			return connected, ctx.Err()
		}
	}
}

// await returns the reply to request id. Replies to anything else are ignored.
func (m *peerManager) await(ctx context.Context, id string, replies <-chan Frame, readDone <-chan struct{}) (Frame, error) {
	timer := time.NewTimer(m.timing.probeTimeout)
	defer timer.Stop()
	for {
		select {
		case f := <-replies:
			if f.ID == id {
				return f, nil
			}
		case <-readDone:
			return Frame{}, errPeerLost
		case <-timer.C:
			return Frame{}, errPeerStalled
		case <-ctx.Done():
			return Frame{}, ctx.Err()
		}
	}
}

// localEntry picks the answering node out of a list_nodes reply.
func localEntry(reply Frame, self string) (Node, error) {
	if reply.Error != nil {
		return Node{}, fmt.Errorf("%w: %w", errPeerLost, reply.Error)
	}
	i := slices.IndexFunc(reply.Nodes, func(n Node) bool { return n.Local })
	if i < 0 {
		return Node{}, fmt.Errorf("%w: node list lacks the answering node", ErrInvalidFrame)
	}
	n := reply.Nodes[i]
	if self != "" && n.NodeID == self {
		return Node{}, errPeerSelf
	}
	return n, nil
}

// classifyPeerError maps why a link ended to a node state and a detail that
// is safe to show any client.
func classifyPeerError(err error) (state, detail string) {
	if e, ok := errors.AsType[*PeerDialError](err); ok {
		state = NodeUnreachable
		if slices.Contains(peerStates, e.State) {
			state = e.State
		}
		var msg string
		if e.Err != nil {
			msg = e.Err.Error()
		}
		return state, peerDetail(cmp.Or(msg, defaultPeerDetail(state)))
	}
	protoErr, _ := errors.AsType[*Error](err)
	switch {
	case protoErr != nil && protoErr.Code == CodeUnsupportedVersion:
		return NodeIncompatible, "node runs an incompatible protocol version"
	case protoErr != nil && protoErr.Code == CodeInvalidRole:
		return NodeIncompatible, "node does not accept links from other nodes"
	case errors.Is(err, errPeerNoNodes):
		return NodeIncompatible, errPeerNoNodes.Error()
	case errors.Is(err, ErrInvalidFrame):
		return NodeIncompatible, "node sent an invalid reply"
	case errors.Is(err, errPeerSelf):
		return NodeIncompatible, errPeerSelf.Error()
	}
	for _, known := range []error{errPeerStalled, errPeerLost, errPeerHandshake, errPeerDial} {
		if errors.Is(err, known) {
			return NodeUnreachable, known.Error()
		}
	}
	return NodeUnreachable, errPeerDial.Error()
}

func defaultPeerDetail(state string) string {
	switch state {
	case NodeAuthFailed:
		return "authentication failed"
	case NodeCoordinatorUnavailable:
		return "coordinator is not running"
	case NodeIncompatible:
		return "node is incompatible"
	}
	return errPeerDial.Error()
}

// peerDetail flattens msg to one line within the detail limit.
func peerDetail(msg string) string {
	return clipText(strings.Join(strings.Fields(msg), " "), maxNodeDetailBytes)
}
