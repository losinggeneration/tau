package coord

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// maxWaitingCommands bounds the commands waiting for one node's slots.
	maxWaitingCommands = 8
	// maxAgentCommands bounds the commands one worker link has queued or
	// running.
	maxAgentCommands       = 4
	minAgentCommandTimeout = time.Second
	agentCommandTimeout    = 10 * time.Minute
	maxAgentCommandTimeout = 60 * time.Minute
)

var (
	// remoteCancelWait bounds the wait for a node to answer a cancelled
	// command. Tests shorten it.
	remoteCancelWait = 5 * time.Second
	// remoteTimeoutGrace is how long past a command's timeout a node may go
	// without progress on it before it is given up on. Tests shorten it.
	remoteTimeoutGrace = 30 * time.Second
)

var errNodeOverran = errors.New("node sent more updates than the window allows")

// WithNodeDirectory maps a project directory on this machine to its
// directory on a node. Without it, the paths are the same. fn may run under
// the registry lock, so it must only compute the path.
func WithNodeDirectory(fn func(peer Peer, dir string) string) RecoverableOption {
	return func(co *coordinator) { co.nodeDir = fn }
}

// remoteCommand is a command this coordinator relays to a node for one of its
// clients or workers. It keeps no window of its own: updates and
// acknowledgments pass straight through.
type remoteCommand struct {
	id        string
	requestID string
	node      string
	// dir is the project directory on this machine.
	dir string
	run CommandRun
	// link is the requester's link. Exactly one of client and worker is set.
	link   *Link
	client *client
	worker *worker
	// ctx ends when the requester leaves or the coordinator stops. wait also
	// ends when the requester cancels, which stops a command that hasn't
	// reached the node.
	ctx      context.Context
	wait     context.Context
	stopWait context.CancelCauseFunc
	// cancelled is closed when the requester cancels.
	cancelled chan struct{}
	// slot is closed once the command holds one of its node's slots.
	slot chan struct{}
	// entered marks a command counted among its directory's running
	// commands. Only the command's goroutine uses it.
	entered bool

	// The fields below are guarded by co.mu.
	granted         bool
	cancelRequested bool
	// own counts the updates this coordinator sent itself that the requester
	// hasn't acknowledged. Their acknowledgments never reach the node.
	own int
	// unacked counts the node's updates the requester hasn't acknowledged.
	unacked  int
	nodeLink *Link
	nodeID   string
}

// nodeQueue holds the commands this coordinator runs on one node. It is
// guarded by co.mu.
type nodeQueue struct {
	limit   int
	running int
	waiting []*remoteCommand
}

// nodeEnd is how the node's side of a command ended: with its response, or
// with the connection's failure.
type nodeEnd struct {
	reply *Frame
	err   error
}

// runRemoteCommand starts a client's run_command.
func (co *coordinator) runRemoteCommand(c *client, f Frame) {
	co.mu.Lock()
	defer co.mu.Unlock()
	if e := co.startRemoteLocked(f, c, nil); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
	}
}

// controlRemote handles a client's cancel_command or command_ack.
func (co *coordinator) controlRemote(c *client, f Frame) {
	co.mu.Lock()
	defer co.mu.Unlock()
	controlRemoteLocked(c.remoteCommands[f.ID], f)
}

// controlRemoteLocked applies a cancel_command or command_ack to cmd, which
// may be nil. Neither gets a reply. co.mu must be held.
func controlRemoteLocked(cmd *remoteCommand, f Frame) {
	if cmd == nil {
		return
	}
	switch f.Type {
	case TypeCancelCommand:
		if cmd.cancelRequested {
			return
		}
		cmd.cancelRequested = true
		cmd.stopWait(errCommandCancelled)
		close(cmd.cancelled)
	case TypeCommandAck:
		n := f.Acked
		own := min(n, cmd.own)
		cmd.own -= own
		n = min(n-own, cmd.unacked)
		if n <= 0 || cmd.nodeLink == nil {
			return
		}
		cmd.unacked -= n
		send(cmd.nodeLink, Frame{Type: TypeCommandAck, ID: cmd.nodeID, Acked: n})
	}
}

// startRemoteLocked checks a run_command from a client or a worker, whichever
// of c and w is set, and starts it. co.mu must be held.
func (co *coordinator) startRemoteLocked(f Frame, c *client, w *worker) *Error {
	invalid := func(msg string) *Error { return &Error{Code: CodeInvalidFrame, Message: msg} }
	switch {
	case f.ID == "":
		return invalid("id required")
	case f.Run == nil || strings.TrimSpace(f.Run.Command) == "":
		return invalid("command required")
	case f.Node == "":
		return invalid("node required")
	}
	dir := f.CWD
	if w != nil {
		if dir != "" && dir != w.instance.CWD {
			return invalid("a worker's commands run in its own project directory")
		}
		dir = w.instance.CWD
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return invalid("clean absolute project directory required")
	}
	if w != nil && f.Run.Unsafe {
		return &Error{Code: CodeUnauthorized, Message: "an agent's commands always run in the sandbox"}
	}
	if co.peers == nil {
		return &Error{Code: CodeUnavailable, Message: "remote commands are unavailable"}
	}
	peer, node, ok := co.peers.lookup(f.Node)
	// An agent learns nothing about nodes it may not use, not even whether
	// they exist.
	if w != nil && (!ok || !peer.AgentCommands) {
		return agentsRefused(f.Node)
	}
	if !ok {
		return notConfigured(f.Node)
	}
	if e := admitRemoteLocked(f.ID, c, w); e != nil {
		return e
	}
	if e := co.remoteNodeReady(f.Node, node, f.Run); e != nil {
		return e
	}
	// The command's own link decides; a known route only spares a push.
	if r := co.nodeRoutes[f.Node]; f.Run.Unsafe && r != nil && !r.nodeUnsafe {
		return unsafeCommandRefusal(f.Node)
	}

	run := *f.Run
	var ctx context.Context
	if c != nil {
		ctx = c.ctx
	} else {
		run.TimeoutMS = agentTimeout(run.TimeoutMS)
		if w.commandCtx == nil {
			w.commandCtx, w.endCommands = context.WithCancel(co.ctx)
		}
		ctx = w.commandCtx
	}
	wait, stopWait := context.WithCancelCause(ctx)
	cmd := &remoteCommand{
		id: f.ID, requestID: f.RequestID, node: f.Node, dir: dir, run: run, client: c, worker: w,
		ctx: ctx, wait: wait, stopWait: stopWait, cancelled: make(chan struct{}), slot: make(chan struct{}),
	}
	if c != nil {
		cmd.link = c.link
	} else {
		cmd.link = w.link
	}
	if e := co.enqueueLocked(cmd, peer); e != nil {
		stopWait(nil)
		return e
	}
	if c != nil {
		if c.remoteCommands == nil {
			c.remoteCommands = make(map[string]*remoteCommand)
		}
		c.remoteCommands[f.ID] = cmd
		c.pending[f.ID] = pendingRef{}
	} else {
		if w.remoteCommands == nil {
			w.remoteCommands = make(map[string]*remoteCommand)
		}
		w.remoteCommands[f.ID] = cmd
	}
	co.wg.Go(func() { co.runRemote(cmd) })
	return nil
}

// admitRemoteLocked says why the requester can't have another command in
// flight under id. co.mu must be held.
func admitRemoteLocked(id string, c *client, w *worker) *Error {
	if c != nil {
		return admit(c, id)
	}
	if _, dup := w.remoteCommands[id]; dup {
		return &Error{Code: CodeDuplicateID, Message: "request id already in flight"}
	}
	if len(w.remoteCommands) >= maxAgentCommands {
		return &Error{Code: CodeLimitExceeded, Message: fmt.Sprintf("an agent may have at most %d commands queued or running", maxAgentCommands)}
	}
	return nil
}

// remoteNodeReady says why the node named name, whose status is node, can't
// take run now.
func (co *coordinator) remoteNodeReady(name string, node Node, run *CommandRun) *Error {
	unavailable := func(format string, args ...any) *Error {
		return &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf(format, args...))}
	}
	switch {
	case node.State != NodeConnected:
		msg := fmt.Sprintf("node %s is %s", name, node.State)
		if node.Detail != "" {
			msg += ": " + node.Detail
		}
		return unavailable("%s", msg)
	case !node.Sandbox:
		return unavailable("the sandbox isn't usable on node %s, and remote commands run only inside it", name)
	case !run.NoSync && co.projectSync == nil:
		return unavailable("project sync is unavailable; run with no sync to use what node %s already has", name)
	case !run.NoSync && !node.Git:
		return unavailable("git isn't available on node %s", name)
	}
	return nil
}

func notConfigured(name string) *Error {
	return &Error{Code: CodeNotFound, Message: boundedText(fmt.Sprintf("node %s isn't configured", name))}
}

func agentsRefused(name string) *Error {
	return &Error{Code: CodeUnauthorized, Message: boundedText(fmt.Sprintf(
		"agents may not run commands on node %s; allow it with: tau node set %s --agent-commands on", name, name))}
}

// agentTimeout applies an agent's default, floor and ceiling to a timeout in
// milliseconds.
func agentTimeout(ms int64) int64 {
	switch {
	case ms == 0:
		return agentCommandTimeout.Milliseconds()
	case ms < minAgentCommandTimeout.Milliseconds():
		return minAgentCommandTimeout.Milliseconds()
	case ms > maxAgentCommandTimeout.Milliseconds():
		return maxAgentCommandTimeout.Milliseconds()
	}
	return ms
}

// nodeLimit is how many commands this coordinator runs on peer at once. A
// node runs at most MaxNodeCommands, so more would only be refused there.
func nodeLimit(peer Peer) int {
	return min(max(peer.MaxCommands, 1), MaxNodeCommands)
}

// enqueueLocked gives cmd one of its node's slots or puts it in line, or says
// why it can't wait. co.mu must be held.
func (co *coordinator) enqueueLocked(cmd *remoteCommand, peer Peer) *Error {
	if co.nodeQueues == nil {
		co.nodeQueues = make(map[string]*nodeQueue)
	}
	q := co.nodeQueues[cmd.node]
	if q == nil {
		q = &nodeQueue{}
		co.nodeQueues[cmd.node] = q
	}
	q.limit = nodeLimit(peer)
	promoteLocked(q)
	if q.running < q.limit && len(q.waiting) == 0 {
		q.running++
		cmd.granted = true
		close(cmd.slot)
		return nil
	}
	if len(q.waiting) >= maxWaitingCommands {
		return &Error{Code: CodeLimitExceeded, Message: boundedText(fmt.Sprintf("node %s already has %d commands waiting", cmd.node, maxWaitingCommands))}
	}
	ahead := q.running + len(q.waiting)
	q.waiting = append(q.waiting, cmd)
	sendOwnLocked(cmd, CommandUpdate{Stage: CommandQueued, Ahead: ahead})
	return nil
}

// promoteLocked hands free slots to waiting commands in arrival order.
func promoteLocked(q *nodeQueue) {
	for q.running < q.limit && len(q.waiting) > 0 {
		next := q.waiting[0]
		q.waiting = slices.Delete(q.waiting, 0, 1)
		q.running++
		next.granted = true
		close(next.slot)
	}
}

// leaveQueueLocked frees cmd's slot, or its place in line, and wakes whoever
// may run now. co.mu must be held.
func (co *coordinator) leaveQueueLocked(cmd *remoteCommand) {
	q := co.nodeQueues[cmd.node]
	if q == nil {
		return
	}
	if cmd.granted {
		q.running--
		if peer, _, ok := co.peers.lookup(cmd.node); ok {
			q.limit = nodeLimit(peer)
		}
	} else if i := slices.Index(q.waiting, cmd); i >= 0 {
		q.waiting = slices.Delete(q.waiting, i, i+1)
	}
	promoteLocked(q)
	if q.running == 0 && len(q.waiting) == 0 {
		delete(co.nodeQueues, cmd.node)
	}
}

// sendOwnLocked sends the requester an update this coordinator made itself.
// co.mu must be held.
func sendOwnLocked(cmd *remoteCommand, u CommandUpdate) {
	cmd.own++
	send(cmd.link, Frame{Type: TypeCommandUpdate, ID: cmd.id, Update: &u})
}

// runRemote takes cmd through its node's queue, its directory's gate and the
// sync, relays it to the node, and replies.
func (co *coordinator) runRemote(cmd *remoteCommand) {
	defer cmd.stopWait(nil)
	reply, ok := co.driveRemote(cmd)

	co.mu.Lock()
	defer co.mu.Unlock()
	if cmd.entered {
		co.gate.leaveCommand(gateKey(cmd.node, cmd.dir))
	}
	co.leaveQueueLocked(cmd)
	if co.settleLocked(cmd) && ok {
		send(cmd.link, reply)
	}
}

// settleLocked forgets cmd and reports whether its requester still waits for
// the reply on the link the request arrived on. co.mu must be held.
func (co *coordinator) settleLocked(cmd *remoteCommand) bool {
	if c := cmd.client; c != nil {
		delete(c.remoteCommands, cmd.id)
		// dropClient clears pending, so a client that left gets no reply.
		_, waiting := c.pending[cmd.id]
		delete(c.pending, cmd.id)
		return waiting && c.ctx.Err() == nil
	}
	w := cmd.worker
	delete(w.remoteCommands, cmd.id)
	return w.link == cmd.link && cmd.ctx.Err() == nil
}

// driveRemote runs cmd and returns its reply, or reports that nobody waits
// for one.
func (co *coordinator) driveRemote(cmd *remoteCommand) (Frame, bool) {
	select {
	case <-cmd.slot:
	case <-cmd.wait.Done():
		return cmd.waitEnded(nil)
	}
	var (
		pushed Peer
		report *SyncReport
		e      *Error
	)
	if cmd.run.NoSync {
		key := gateKey(cmd.node, cmd.dir)
		if err := co.awaitGate(cmd.wait, func() bool {
			if co.gate.state(key).syncing {
				return false
			}
			co.gate.enterCommand(key)
			cmd.entered = true
			return true
		}); err != nil {
			return cmd.waitEnded(nil)
		}
	} else {
		pushed, report, e = co.syncRemote(cmd)
	}
	// From here on every reply carries the push's report, if any, since the
	// push may have saved or dropped the node's work.
	if cmd.wait.Err() != nil {
		return cmd.waitEnded(report)
	}
	if e != nil {
		return cmd.failedAfter(e, report), true
	}
	peer, e := co.remotePeer(cmd)
	// The command runs only where the push went. A node an agent may no
	// longer use is refused as such, so the agent learns nothing more.
	if !cmd.run.NoSync && (e == nil || cmd.worker == nil) && !peer.sameLink(pushed) {
		e = nodeReconfigured(cmd.node, "nothing was run")
	}
	if e != nil {
		return cmd.failedAfter(e, report), true
	}
	dir := cmd.dir
	if co.nodeDir != nil {
		dir = co.nodeDir(peer, cmd.dir)
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || len(dir) > maxTextBytes {
		return cmd.failedAfter(&Error{Code: CodeCommandFailed, Message: boundedText(fmt.Sprintf("node %s has no clean absolute directory for this project", cmd.node))}, report), true
	}
	link, transport, e := co.dialRemote(cmd, peer)
	if cmd.wait.Err() != nil {
		if link != nil {
			closeRemoteLink(cmd.node, link, transport)
		}
		return cmd.waitEnded(report)
	}
	if e != nil {
		return cmd.failedAfter(e, report), true
	}
	return co.relayRemote(cmd, link, transport, dir, report)
}

// syncRemote waits until nothing else runs in cmd's directory, then pushes
// it to the node, and returns the node's configuration the push used. A
// command that synced is counted among the directory's commands before
// anything else can sync it. A wait that ended returns neither a report
// nor an error.
func (co *coordinator) syncRemote(cmd *remoteCommand) (Peer, *SyncReport, *Error) {
	key := gateKey(cmd.node, cmd.dir)
	var refused *Error
	if err := co.awaitGate(cmd.wait, func() bool {
		if s := co.gate.state(key); s.syncing || s.commands > 0 {
			return false
		}
		if co.gate.syncs >= maxSyncs {
			refused = syncLimitError()
			return true
		}
		co.gate.startSync(key)
		sendOwnLocked(cmd, CommandUpdate{Stage: CommandSyncing})
		return true
	}); err != nil || refused != nil {
		return Peer{}, nil, refused
	}
	peer, e := co.remotePeer(cmd)
	var report *SyncReport
	if e == nil {
		ctx, cancel := context.WithTimeoutCause(cmd.wait, co.syncTimeout, errSyncTimeout)
		report, e = co.callSync(ctx, SyncRequest{Peer: peer, Action: SyncPush, Directory: cmd.dir})
		cancel()
	}
	co.mu.Lock()
	defer co.mu.Unlock()
	co.gate.endSync(key)
	if e == nil && cmd.wait.Err() == nil {
		co.gate.enterCommand(key)
		cmd.entered = true
	}
	return peer, report, e
}

// remotePeer returns cmd's node as configured now, which may have changed
// while the command waited.
func (co *coordinator) remotePeer(cmd *remoteCommand) (Peer, *Error) {
	peer, _, ok := co.peers.lookup(cmd.node)
	switch {
	case cmd.worker != nil && (!ok || !peer.AgentCommands):
		return Peer{}, agentsRefused(cmd.node)
	case !ok:
		return Peer{}, notConfigured(cmd.node)
	}
	return peer, nil
}

// dialRemote opens a connection of cmd's own to the node and handshakes as
// a peer that may run commands there. Frames for the link are sent under
// co.mu, and a send that fails the link closes its transport, so the
// transport's close finishes in the background; closeRemoteLink waits for
// it.
func (co *coordinator) dialRemote(cmd *remoteCommand, peer Peer) (*Link, *backgroundClose, *Error) {
	ctx, cancel := context.WithTimeout(cmd.wait, co.peerTiming.dial)
	conn, err := co.peerDial(ctx, peer)
	cancel()
	if err == nil && conn == nil {
		err = errors.New("dialer returned no connection")
	}
	if err != nil {
		if conn != nil {
			err = errors.Join(err, conn.Close())
		}
		return nil, nil, nodeLinkError(cmd.node, fmt.Errorf("%w: %w", errPeerDial, err))
	}
	transport := newBackgroundClose(conn)
	link := NewLink(transport)
	ctx, cancel = context.WithTimeout(cmd.wait, co.peerTiming.handshake)
	welcome, err := link.handshake(ctx, Frame{Role: RolePeer}, co.peerTiming.handshake)
	cancel()
	var e *Error
	switch {
	case err != nil:
		e = nodeLinkError(cmd.node, fmt.Errorf("%w: %w", errPeerHandshake, err))
	case !slices.Contains(welcome.Operations, TypeRunCommand):
		e = &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf(
			"Tau on node %s doesn't run remote commands; update it, and run its daemon with the sandbox", cmd.node))}
	case cmd.run.Unsafe && !slices.Contains(welcome.Operations, OperationNodeUnsafe):
		e = unsafeCommandRefusal(cmd.node)
	}
	if e != nil {
		closeRemoteLink(cmd.node, link, transport)
		return nil, nil, e
	}
	return link, transport, nil
}

func unsafeCommandRefusal(name string) *Error {
	return &Error{Code: CodeUnauthorized, Message: boundedText(fmt.Sprintf(
		"node %s doesn't run commands outside the sandbox for this machine: its Tau is older, or it was reached with a key limited to node links", name))}
}

// nodeLinkError reports a failed connection to a node with the detail
// list_nodes would show, and logs the dialer's diagnostic.
func nodeLinkError(name string, err error) *Error {
	state, detail := classifyPeerError(err)
	if diagnostic := peerDiagnostic(err); diagnostic != "" {
		logf("node %.64q command link %s: %s (%s)", name, state, detail, diagnostic)
	}
	return &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf("node %s is %s: %s", name, state, detail))}
}

// closeRemoteLink closes a command's link and waits for its transport to
// finish closing. It must run off co.mu.
func closeRemoteLink(name string, link *Link, transport *backgroundClose) {
	link.fail(net.ErrClosed)
	if err := link.Close(); err != nil {
		logf("node %.64q command link: %v", name, err)
	}
	if err := transport.wait(); err != nil && !errors.Is(err, net.ErrClosed) {
		logf("node %.64q command link: close: %v", name, err)
	}
}

// relayRemote starts cmd on the node and relays it until the node answers,
// the connection fails, or the command must be given up. It closes link
// and waits for transport to close.
func (co *coordinator) relayRemote(cmd *remoteCommand, link *Link, transport *backgroundClose, dir string, report *SyncReport) (Frame, bool) {
	stop := context.AfterFunc(cmd.ctx, func() { link.fail(context.Cause(cmd.ctx)) })
	defer stop()
	nodeID := uuid.NewString()
	start := time.Now()
	co.mu.Lock()
	cmd.nodeLink, cmd.nodeID = link, nodeID
	send(link, Frame{Type: TypeRunCommand, ID: nodeID, CWD: dir, Run: &CommandRun{Command: cmd.run.Command, TimeoutMS: cmd.run.TimeoutMS, Results: cmd.run.Results, Merge: cmd.run.Merge, Unsafe: cmd.run.Unsafe}})
	co.mu.Unlock()
	ended := make(chan nodeEnd, 1)
	active := make(chan struct{}, 1)
	go co.readRemote(cmd, link, nodeID, ended, active)

	// Until the command's timeout has passed the node may take as long as it
	// needs. After that it is given up on only once the command makes no
	// progress for remoteTimeoutGrace, so pending output and result files
	// still arrive over a slow link, but a requester that stops reading
	// doesn't keep the node's lease on the directory.
	var (
		timer    *time.Timer
		deadline <-chan time.Time
	)
	if cmd.run.TimeoutMS > 0 {
		timer = time.NewTimer(millis(cmd.run.TimeoutMS))
		defer timer.Stop()
		deadline = timer.C
	}
	var (
		cancelled = cmd.cancelled
		activity  <-chan struct{}
		giveUp    *time.Timer
		expired   <-chan time.Time
		end       nodeEnd
		over      bool
		reason    string
	)
	for !over && reason == "" {
		select {
		case end = <-ended:
			over = true
		case <-cancelled:
			cancelled = nil
			send(link, Frame{Type: TypeCancelCommand, ID: nodeID})
			giveUp = time.NewTimer(remoteCancelWait)
			expired = giveUp.C
		case <-expired:
			// The node never confirmed that the command stopped.
			reason = InterruptLinkLost
		case <-deadline:
			if activity == nil {
				activity = active
				timer.Reset(remoteTimeoutGrace)
				break
			}
			// select picks at random among ready cases, so progress that
			// arrived with the deadline still counts.
			select {
			case <-activity:
				timer.Reset(remoteTimeoutGrace)
			default:
				reason = InterruptLinkLost
			}
		case <-activity:
			timer.Reset(remoteTimeoutGrace)
		case <-cmd.ctx.Done():
			reason = InterruptLinkLost
		}
	}
	if giveUp != nil {
		giveUp.Stop()
	}
	elapsed := time.Since(start).Milliseconds()
	closeRemoteLink(cmd.node, link, transport)
	if !over {
		// Nothing follows the reply: the reader has stopped forwarding.
		<-ended
	}
	if cmd.ctx.Err() != nil {
		return Frame{}, false
	}
	lost := CommandOutcome{ExitCode: -1, DurationMS: elapsed, Interrupted: reason, Sync: report}
	switch r := end.reply; {
	case reason != "":
		return cmd.outcome(lost), true
	case r == nil:
		lost.Interrupted = InterruptLinkLost
		return cmd.outcome(lost), true
	case r.Outcome != nil:
		o := *r.Outcome
		o.Sync = report
		return cmd.outcome(o), true
	case r.Error != nil:
		code := r.Error.Code
		if !refusalCodePattern.MatchString(code) {
			code = CodeCommandFailed
		}
		return cmd.failedAfter(&Error{Code: code, Message: boundedText(r.Error.Message)}, report), true
	}
	return cmd.failedAfter(&Error{Code: CodeCommandFailed, Message: boundedText(fmt.Sprintf("node %s answered without an outcome", cmd.node))}, report), true
}

// readRemote reads the node's side of cmd: it answers pings, forwards
// updates, and hands over the response or the failure, after which it
// forwards nothing more. It signals active, without blocking, for each
// update for cmd and for its response; a ping shows only that the node is
// there, not that the command progresses.
func (co *coordinator) readRemote(cmd *remoteCommand, link *Link, nodeID string, ended chan<- nodeEnd, active chan<- struct{}) {
	progressed := func() {
		select {
		case active <- struct{}{}:
		default:
		}
	}
	for {
		f, err := link.Read()
		if err != nil {
			ended <- nodeEnd{err: err}
			return
		}
		switch {
		case f.Type == TypePing:
			send(link, Frame{Type: TypePong})
		case f.Type == TypeCommandUpdate && f.ID == nodeID && f.Update != nil:
			if !co.forwardRemote(cmd, f.Update) {
				link.fail(errNodeOverran)
				ended <- nodeEnd{err: errNodeOverran}
				return
			}
			progressed()
		case f.Type == TypeResponse && f.ID == nodeID:
			progressed()
			ended <- nodeEnd{reply: &f}
			return
		}
	}
}

// forwardRemote passes one of the node's updates to the requester, or
// reports that the node overran the window.
func (co *coordinator) forwardRemote(cmd *remoteCommand, u *CommandUpdate) bool {
	co.mu.Lock()
	defer co.mu.Unlock()
	if cmd.unacked >= CommandWindow {
		return false
	}
	cmd.unacked++
	send(cmd.link, Frame{Type: TypeCommandUpdate, ID: cmd.id, Update: u})
	return true
}

// waitEnded answers a command whose wait ended before it reached the node:
// it was cancelled, unless its requester is gone. report is the push before
// it, which is nil when nothing was pushed.
func (cmd *remoteCommand) waitEnded(report *SyncReport) (Frame, bool) {
	if cmd.ctx.Err() != nil {
		return Frame{}, false
	}
	return cmd.outcome(CommandOutcome{ExitCode: -1, Interrupted: InterruptCancelled, Sync: report}), true
}

func (cmd *remoteCommand) outcome(o CommandOutcome) Frame {
	return Frame{Type: TypeResponse, ID: cmd.id, RequestID: cmd.requestID, Outcome: &o}
}

// failedAfter answers cmd with e and the report of the push before it, which
// is nil when nothing was pushed.
func (cmd *remoteCommand) failedAfter(e *Error, report *SyncReport) Frame {
	return Frame{Type: TypeResponse, ID: cmd.id, RequestID: cmd.requestID, Error: e, Sync: report}
}
