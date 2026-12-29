package coord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// maxPeers bounds the configured nodes one coordinator links to.
const maxPeers = 16

const (
	peerDialTimeout = 15 * time.Second
	// peerHandshakeTimeout covers whatever the dial function leaves to the
	// link. An ssh dialer returns once ssh starts, so this budget includes
	// connecting, authenticating, the remote shell, and Tau's startup.
	peerHandshakeTimeout = 30 * time.Second
	peerProbeInterval    = 15 * time.Second
	peerProbeTimeout     = 10 * time.Second
	peerBackoffMin       = time.Second
	peerBackoffMax       = time.Minute
	// Authentication failures and incompatible nodes need someone to act,
	// and each attempt may count against the target's failed-login limits.
	peerSlowBackoffMin = 30 * time.Second
	peerSlowBackoffMax = 5 * time.Minute
	// peerStableSession is how long a session must stay connected before
	// the next failure redials at the minimum backoff again.
	peerStableSession     = 30 * time.Second
	peerReconcileInterval = 2 * time.Second
)

// maxPeerDiagnosticBytes bounds a dialer's diagnostic in the log.
const maxPeerDiagnosticBytes = 512

// Peer is one configured node. Destination and Command are opaque to the
// coordinator; it hands them to the dial function and redials when either
// changes. The other fields don't affect the link.
type Peer struct {
	Name        string
	Destination string
	Command     string
	// AgentCommands allows agents on this machine to run commands on the node.
	AgentCommands bool
	// MaxCommands bounds the commands this machine runs on the node at once.
	// Zero or less means one; more than MaxNodeCommands means
	// MaxNodeCommands.
	MaxCommands int
}

// sameLink reports whether p and q describe the same link to a node.
func (p Peer) sameLink(q Peer) bool {
	return p.Name == q.Name && p.Destination == q.Destination && p.Command == q.Command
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
// commands, and secrets out of it. Diagnostic is only written to the
// coordinator's log, flattened to one line without control characters and
// clipped, and never reaches a client; it may hold host names and raw
// transport output.
type PeerDialError struct {
	State      string
	Err        error
	Diagnostic string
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
	dial           time.Duration
	handshake      time.Duration
	probeInterval  time.Duration
	probeTimeout   time.Duration
	backoffMin     time.Duration
	backoffMax     time.Duration
	slowBackoffMin time.Duration
	slowBackoffMax time.Duration
	stable         time.Duration
	reconcile      time.Duration
}

func defaultPeerTiming() peerTiming {
	return peerTiming{
		dial:           peerDialTimeout,
		handshake:      peerHandshakeTimeout,
		probeInterval:  peerProbeInterval,
		probeTimeout:   peerProbeTimeout,
		backoffMin:     peerBackoffMin,
		backoffMax:     peerBackoffMax,
		slowBackoffMin: peerSlowBackoffMin,
		slowBackoffMax: peerSlowBackoffMax,
		stable:         peerStableSession,
		reconcile:      peerReconcileInterval,
	}
}

// peerBackoff spaces one node's redials. Failures that need someone to act
// use the slow schedule; any other failure uses the fast one.
type peerBackoff struct {
	timing peerTiming
	delay  time.Duration
}

// next returns the delay before redialing after a session that ended in
// state, having stayed connected for connected. Only a session that stayed
// up for the stable period returns the delay to its minimum.
func (b *peerBackoff) next(state string, connected time.Duration) time.Duration {
	lo, hi := b.timing.backoffMin, b.timing.backoffMax
	if state == NodeAuthFailed || state == NodeIncompatible {
		lo, hi = b.timing.slowBackoffMin, b.timing.slowBackoffMax
	}
	if b.delay == 0 || connected >= b.timing.stable {
		b.delay = lo
	} else {
		b.delay = min(max(2*b.delay, lo), hi)
	}
	return b.delay
}

// The messages of these errors are shown to clients as node details.
var (
	errPeerDial      = errors.New("connection failed")
	errPeerHandshake = errors.New("handshake failed")
	errPeerLost      = errors.New("connection lost")
	errPeerStalled   = errors.New("node stopped responding")
	errPeerSelf      = errors.New("node is this machine")
	errPeerNoNodes   = errors.New("node does not report its status")
	errPeerRefused   = errors.New("node refused the status request")
)

var peerStates = []string{NodeUnreachable, NodeAuthFailed, NodeIncompatible, NodeCoordinatorUnavailable}

// refusalCodePattern matches the error codes a node detail may echo.
var refusalCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// peerManager keeps one link per configured node. Its mutex guards only the
// status snapshot: it never takes co.mu, and no I/O happens under it.
type peerManager struct {
	co     *coordinator
	list   PeerListFunc
	dial   PeerDialFunc
	timing peerTiming
	logf   func(format string, args ...any)

	// applied and listErr are owned by run.
	applied []Peer
	listErr string

	mu    sync.Mutex
	order []string
	links map[string]*peerLink
}

type peerLink struct {
	// peer is what the link was dialed with, and config the node's current
	// configuration, guarded by peerManager.mu.
	peer     Peer
	config   Peer
	cancel   context.CancelFunc
	node     Node        // guarded by peerManager.mu
	reported peerOutcome // owned by runPeer
	// ahead is how far the node's clock was ahead of this machine's at the
	// last probe, when measured is set. Both are guarded by peerManager.mu.
	ahead    time.Duration
	measured bool
}

// peerOutcome is what the log last said about a node.
type peerOutcome struct {
	state      string
	detail     string
	diagnostic string
}

func newPeerManager(co *coordinator) *peerManager {
	return &peerManager{co: co, list: co.peerList, dial: co.peerDial, timing: co.peerTiming, logf: logf, links: make(map[string]*peerLink)}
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
			m.logf("list nodes: %v", err)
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
			m.logf("ignoring node with invalid name %.64q", p.Name)
		case duplicate:
			m.logf("ignoring duplicate node %.64q", p.Name)
		case len(order) == maxPeers:
			m.logf("ignoring node %.64q: at most %d nodes are supported", p.Name, maxPeers)
		default:
			want[p.Name] = p
			order = append(order, p.Name)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// A node leaves links before its session's context ends, so the session
	// sees whether it is still configured.
	for name, l := range m.links {
		p, ok := want[name]
		if !ok || !p.sameLink(l.peer) {
			delete(m.links, name)
			l.cancel()
			continue
		}
		l.config = p
	}
	for _, name := range order {
		if _, ok := m.links[name]; ok {
			continue
		}
		peerCtx, cancel := context.WithCancel(ctx)
		l := &peerLink{peer: want[name], config: want[name], cancel: cancel, node: Node{Name: name, State: NodeConnecting}}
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

// lookup returns the configured node named name and its current status.
func (m *peerManager) lookup(name string) (Peer, Node, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.links[name]
	if l == nil {
		return Peer{}, Node{}, false
	}
	return l.config, l.node, true
}

// clockAhead returns how far the clock of the node named name was ahead of
// this machine's at its last probe. It reports false before a measurement.
func (m *peerManager) clockAhead(name string) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.links[name]
	if l == nil || !l.measured {
		return 0, false
	}
	return l.ahead, true
}

// runPeer links to one node until ctx ends, redialing with capped,
// jittered exponential backoff. The node starts as connecting and, while
// redialing, keeps its last failure until a session connects or fails
// differently.
func (m *peerManager) runPeer(ctx context.Context, l *peerLink) {
	// runPeer ends only with ctx: the node was removed or relinked with new
	// settings, or the coordinator is stopping. Only a removed node's
	// instances are forgotten.
	defer m.co.forgetNode(l.peer.Name)
	backoff := peerBackoff{timing: m.timing}
	for {
		connectedAt, err := m.session(ctx, l)
		if ctx.Err() != nil {
			return
		}
		state, detail := classifyPeerError(err)
		m.setState(l, state, detail)
		m.report(l, peerOutcome{state: state, detail: detail, diagnostic: peerDiagnostic(err)})
		var connected time.Duration
		if !connectedAt.IsZero() {
			connected = time.Since(connectedAt)
		}
		delay := backoff.next(state, connected)
		wait := delay/2 + rand.N(delay/2+1)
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

// record keeps the status the node reported about itself. The node's own
// LastContact is its clock when it answered.
func (m *peerManager) record(l *peerLink, remote Node) {
	now := time.Now()
	measured := !remote.LastContact.IsZero()
	var ahead time.Duration
	if measured {
		ahead = remote.LastContact.Sub(now)
	}
	remote.Name, remote.Local = l.peer.Name, false
	remote.State, remote.Detail = NodeConnected, ""
	remote.LastContact = now.UTC()
	m.mu.Lock()
	l.node = remote
	l.ahead, l.measured = ahead, measured
	m.mu.Unlock()
	m.report(l, peerOutcome{state: NodeConnected})
}

// report logs o once when it differs from what was last logged for l. It
// must be called from l's runPeer goroutine and without m.mu held.
func (m *peerManager) report(l *peerLink, o peerOutcome) {
	if o == l.reported {
		return
	}
	l.reported = o
	msg := o.state
	if o.detail != "" {
		msg += ": " + o.detail
	}
	if o.diagnostic != "" {
		msg += " (" + o.diagnostic + ")"
	}
	m.logf("node %.64q %s", l.peer.Name, msg)
}

// session dials l's node, handshakes, and probes it until the link fails or
// ctx ends. connectedAt is when the node first answered, or zero if it never
// did.
func (m *peerManager) session(ctx context.Context, l *peerLink) (connectedAt time.Time, err error) {
	dialCtx, cancel := context.WithTimeout(ctx, m.timing.dial)
	conn, err := m.dial(dialCtx, l.peer)
	cancel()
	if err != nil {
		if conn != nil {
			err = errors.Join(err, conn.Close())
		}
		return connectedAt, fmt.Errorf("%w: %w", errPeerDial, err)
	}
	if conn == nil {
		return connectedAt, errPeerDial
	}
	transport := newBackgroundClose(conn)
	link := NewLink(transport)
	stop := context.AfterFunc(ctx, func() { link.fail(ctx.Err()) })
	// The transport's close may take a while, so the session waits for it
	// and a redial never overlaps the old one.
	defer func() {
		stop()
		if closeErr := link.Close(); closeErr != nil {
			m.logf("node %.64q: %v", l.peer.Name, closeErr)
		}
		if closeErr := transport.wait(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			m.logf("node %.64q: close link: %v", l.peer.Name, closeErr)
		}
	}()

	handshakeCtx, cancel := context.WithTimeout(ctx, m.timing.handshake)
	welcome, err := link.handshake(handshakeCtx, Frame{Role: RolePeer, Operations: peerHelloOperations}, m.timing.handshake)
	cancel()
	if err != nil {
		return connectedAt, fmt.Errorf("%w: %w", errPeerHandshake, err)
	}
	if !slices.Contains(welcome.Operations, TypeListNodes) {
		return connectedAt, errPeerNoNodes
	}

	// A node that can be watched carries its instances' traffic on this
	// link. The coordinator learns that the session ended after the reader
	// stopped and before the node's state changes.
	var route *instanceRoute
	if slices.Contains(welcome.Operations, TypeWatchInstances) {
		route = newInstanceRoute(l.peer, link, welcome.Generation)
		route.nodeStart = slices.Contains(welcome.Operations, OperationNodeStart)
		route.nodeSessions = slices.Contains(welcome.Operations, OperationNodeSessions)
		route.nodeUnsafe = slices.Contains(welcome.Operations, OperationNodeUnsafe)
		route.stopInSession = slices.Contains(welcome.Operations, OperationStopInSession)
		defer m.co.closeNodeRoute(route)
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
			m.dispatch(link, route, replies, f)
		}
	}()
	defer func() {
		link.fail(net.ErrClosed)
		<-readDone
		err = errors.Join(err, readErr)
	}()

	self := m.co.localIdentity().NodeID
	var watching bool
	for {
		id := uuid.NewString()
		if err = link.Send(Frame{Type: TypeListNodes, ID: id}); err != nil {
			return connectedAt, fmt.Errorf("%w: %w", errPeerLost, err)
		}
		var (
			reply  Frame
			remote Node
		)
		if reply, err = m.await(ctx, id, replies, readDone); err != nil {
			return connectedAt, err
		}
		if remote, err = localEntry(reply, self); err != nil {
			return connectedAt, err
		}
		if connectedAt.IsZero() {
			connectedAt = time.Now()
		}
		m.record(l, remote)
		// Only a node that answered as itself, and not as this machine, is
		// watched.
		if route != nil && !watching {
			m.co.openNodeRoute(route)
			watching = true
		}
		timer := time.NewTimer(m.timing.probeInterval)
		select {
		case <-timer.C:
		case <-readDone:
			timer.Stop()
			return connectedAt, errPeerLost
		case <-ctx.Done():
			timer.Stop()
			return connectedAt, ctx.Err()
		}
	}
}

// backgroundClose is a node's transport whose Close returns at once and
// finishes in the background. A link fails under co.mu, and closing a
// transport such as ssh waits for its child to exit.
type backgroundClose struct {
	net.Conn
	once sync.Once
	done chan struct{}
	err  error
}

func newBackgroundClose(conn net.Conn) *backgroundClose {
	return &backgroundClose{Conn: conn, done: make(chan struct{})}
}

// Close starts closing the transport and returns nil; wait reports how the
// close went.
func (c *backgroundClose) Close() error {
	c.once.Do(func() {
		go func() {
			defer close(c.done)
			c.err = c.Conn.Close()
		}()
	})
	return nil
}

// wait closes the transport, if nothing did yet, and returns its close
// error once the close finished.
func (c *backgroundClose) wait() error {
	if err := c.Close(); err != nil {
		return err
	}
	<-c.done
	return c.err
}

// dispatch hands one frame from the node to whoever waits for it, without
// blocking: the coordinator only queues frames under co.mu.
func (m *peerManager) dispatch(link *Link, route *instanceRoute, replies chan Frame, f Frame) {
	switch f.Type {
	case TypePing:
		send(link, Frame{Type: TypePong})
	case TypeResponse:
		if route != nil && m.co.nodeResponse(route, f) {
			return
		}
		// The probe takes only the reply to its current request, so a reply
		// still queued is stale. The reader is the only sender, so the
		// channel has room once it is drained.
		select {
		case replies <- f:
		default:
			select {
			case <-replies:
			default:
			}
			replies <- f
		}
	case TypeInstanceUpdate, TypeEvent:
		if route != nil {
			m.co.nodeFrame(route, f)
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
			// The reader hands each reply to replies before it can finish, so
			// one that arrived just before the link closed is already queued.
			for {
				select {
				case f := <-replies:
					if f.ID == id {
						return f, nil
					}
				default:
					return Frame{}, errPeerLost
				}
			}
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
		return Node{}, fmt.Errorf("%w: %w", errPeerRefused, reply.Error)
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
	protoErr, _ := errors.AsType[*Error](err)
	// A refusal the node sent outranks the transport closing afterwards.
	if protoErr != nil && errors.Is(err, errPeerRefused) {
		return NodeIncompatible, peerDetail(errPeerRefused.Error() + ": " + refusalCode(protoErr.Code))
	}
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

// refusalCode returns code when it is safe to show as written.
func refusalCode(code string) string {
	switch {
	case code == "":
		return "no code"
	case refusalCodePattern.MatchString(code):
		return code
	}
	return "unrecognized code"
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
	return flatten(msg, maxNodeDetailBytes)
}

// peerDiagnostic returns the dialer's log-only text from err, flattened to
// one line and clipped.
func peerDiagnostic(err error) string {
	if e, ok := errors.AsType[*PeerDialError](err); ok {
		return flatten(e.Diagnostic, maxPeerDiagnosticBytes)
	}
	return ""
}

// flatten collapses whitespace in msg to single spaces, clips it to limit
// bytes of valid UTF-8, and replaces any remaining control character with
// '?', so the result is safe in a log line or a node detail.
func flatten(msg string, limit int) string {
	msg = clipText(strings.Join(strings.Fields(msg), " "), limit)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, msg)
}
