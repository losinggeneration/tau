package coord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
)

// SessionListFunc lists the sessions saved for the project at cwd on this
// machine, newest first.
type SessionListFunc func(ctx context.Context, cwd string) ([]SessionSummary, error)

// WithSessionList enables list_sessions.
func WithSessionList(fn SessionListFunc) RecoverableOption {
	return func(co *coordinator) { co.sessionList = fn }
}

// SessionCopy is one saved session to copy from one machine to another. A
// nil From or To is this machine.
type SessionCopy struct {
	From, To  *Peer
	SessionID string
	// CWD is the session's project directory as the client names it. A
	// node end uses its own directory for the project, as a sync does.
	CWD string
	// LocalCWD is CWD resolved as this machine's sessions record it, which
	// this machine's end uses. It is empty when neither end is this
	// machine.
	LocalCWD string
}

// SessionCopied is the new session a copy made.
type SessionCopied struct {
	Session string
	Bytes   int64
}

// SessionCopyFunc copies a saved session as a new one that records the
// session and machine it came from.
type SessionCopyFunc func(ctx context.Context, req SessionCopy) (SessionCopied, error)

// WithSessionCopy lets a client that sees other nodes continue a saved
// session of another machine: fn copies it to the machine the instance
// starts on, and the copy is resumed. It is offered with WithPeers and
// WithSessionList. fn runs off the registry lock for at most maxCopies starts
// at once, and its context ends when the coordinator stops or the copy runs
// longer than copyTimeout. A requesting client that disconnects doesn't end
// it: the copy is recorded for the client's retry. An *Error
// it returns reaches the client as it is; any other error is reported as
// copy_failed with its text.
func WithSessionCopy(fn SessionCopyFunc) RecoverableOption {
	return func(co *coordinator) { co.sessionCopy = fn }
}

// maxCopies bounds the starts that hold a session copy slot, apart from
// maxSyncs.
const maxCopies = 2

// copyTimeout bounds a session copy. Tests shorten it.
var copyTimeout = 10 * time.Minute

var errCopyTimeout = errors.New("session copy timed out")

// sessionGatherTimeout bounds how long an all_nodes list_sessions waits for
// the nodes. Tests shorten it.
var sessionGatherTimeout = 10 * time.Second

// listSessions answers list_sessions from this machine's disk, or relays it
// to the node it names, or, for a client's all_nodes, gathers every
// machine's. Like a directory lookup, the read is bounded and off the
// registry lock. A local client's read is serialized on its link; a peer's
// runs beside its link, which carries every request from the peer's
// clients.
func (co *coordinator) listSessions(c *client, f Frame) {
	if f.ID == "" || f.RequestID != "" || !filepath.IsAbs(f.CWD) {
		replyError(c, f, CodeInvalidFrame, "request id and absolute project directory required")
		return
	}
	if f.Node != "" {
		if c.peer {
			replyError(c, f, CodeInvalidFrame, "a node lists saved sessions only for itself")
			return
		}
		co.listSessionsOnNode(c, f)
		return
	}
	if co.sessionList == nil {
		replyError(c, f, CodeUnavailable, "saved session listing is unavailable")
		return
	}
	if c.peer {
		co.listSessionsForPeer(c, f)
		return
	}
	if f.AllNodes {
		co.listAllSessions(c, f)
		return
	}
	co.mu.Lock()
	_, duplicate := c.pending[f.ID]
	co.mu.Unlock()
	if duplicate {
		replyError(c, f, CodeDuplicateID, "request id already in flight")
		return
	}
	select {
	case co.directoryReads <- struct{}{}:
	default:
		replyError(c, f, CodeLimitExceeded, "too many saved session lookups")
		return
	}
	send(c.link, co.readSessions(f))
}

// listSessionsForPeer records the peer's list_sessions as pending, so its
// ID and the peer's pending budget stay taken, and answers it once the read
// ends.
func (co *coordinator) listSessionsForPeer(c *client, f Frame) {
	co.mu.Lock()
	if e := admit(c, f.ID); e != nil {
		co.mu.Unlock()
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, Error: e})
		return
	}
	select {
	case co.directoryReads <- struct{}{}:
	default:
		co.mu.Unlock()
		replyError(c, f, CodeLimitExceeded, "too many saved session lookups")
		return
	}
	c.pending[f.ID] = pendingRef{}
	co.mu.Unlock()
	co.wg.Go(func() {
		reply := co.readSessions(f)
		co.mu.Lock()
		defer co.mu.Unlock()
		// dropClient clears pending, so a peer that left gets no reply.
		if _, waiting := c.pending[f.ID]; !waiting {
			return
		}
		delete(c.pending, f.ID)
		send(c.link, reply)
	})
}

// readSessions lists the sessions saved for f's project and returns the
// reply to f. Only an all_nodes request gets ParentNode. The caller took a
// directoryReads slot, which is released when the read ends.
func (co *coordinator) readSessions(f Frame) Frame {
	sessions, e := co.readLocalSessions(f.CWD)
	if e != nil {
		return errorReply(f, e.Code, e.Message)
	}
	if !f.AllNodes {
		sessions = plainSessions(sessions)
	}
	return sessionsReply(f.ID, sessions)
}

// readLocalSessions lists, bounded, the sessions saved for the project at
// dir on this machine within the time limit. The caller took a
// directoryReads slot, which is released when the read ends.
func (co *coordinator) readLocalSessions(dir string) ([]SessionSummary, *Error) {
	ctx, cancel := context.WithTimeout(co.ctx, 5*time.Second)
	defer cancel()
	type result struct {
		sessions []SessionSummary
		err      error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-co.directoryReads }()
		cwd, err := co.sessionProjectDir(dir)
		var sessions []SessionSummary
		if err == nil {
			sessions, err = co.sessionList(ctx, cwd)
		}
		done <- result{sessions, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, &Error{Code: CodeUnavailable, Message: boundedText(r.err.Error())}
		}
		sessions := BoundSessions(r.sessions)
		for i := range sessions {
			sessions[i].Node = ""
		}
		return sessions, nil
	case <-ctx.Done():
		return nil, &Error{Code: CodeUnavailable, Message: "saved session listing timed out"}
	}
}

// sessionProjectDir resolves dir as this machine's sessions record it. A
// directory that doesn't exist here, as on a node the project wasn't synced
// to yet, stays as given, cleaned.
func (co *coordinator) sessionProjectDir(dir string) (string, error) {
	cwd, err := co.resolveDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return filepath.Clean(dir), nil
	}
	return cwd, err
}

// awaitSessionProjectDir runs sessionProjectDir off the caller, which may
// block on the disk, and gives up when ctx ends.
func (co *coordinator) awaitSessionProjectDir(ctx context.Context, dir string) (string, error) {
	type result struct {
		cwd string
		err error
	}
	done := make(chan result, 1)
	go func() {
		cwd, err := co.sessionProjectDir(dir)
		done <- result{cwd, err}
	}()
	select {
	case r := <-done:
		return r.cwd, r.err
	case <-ctx.Done():
		return "", context.Cause(ctx)
	}
}

// plainSessions drops from sessions what only an all_nodes reply carries:
// a client or peer that didn't ask for it may refuse the fields.
func plainSessions(sessions []SessionSummary) []SessionSummary {
	for i := range sessions {
		sessions[i].Node, sessions[i].ParentNode = "", ""
	}
	return sessions
}

// sessionGather collects a client's all_nodes list_sessions from this
// machine and every configured node. It is guarded by co.mu.
type sessionGather struct {
	client *client
	id     string
	// names lists the machines asked, LocalNodeName first, then the nodes
	// by name.
	names []string
	// answers holds each machine that answered or failed, with its error.
	answers  map[string]*Error
	sessions []SessionSummary
	// routes holds the route ID of each node's request not yet answered.
	routes map[string]string
	timer  *time.Timer
	done   bool
}

// listAllSessions asks this machine and every node with a route for the
// sessions saved for c's project, all at once, and answers when all have
// answered or sessionGatherTimeout passed. A node without a route is
// reported unavailable without being asked. The request stays pending until
// it is answered or c leaves.
func (co *coordinator) listAllSessions(c *client, f Frame) {
	co.mu.Lock()
	defer co.mu.Unlock()
	if !c.instanceNodes || co.peers == nil {
		replyError(c, f, CodeInvalidFrame, "all_nodes is only for a client that sees other nodes")
		return
	}
	if e := admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, Error: e})
		return
	}
	var nodes []string
	for _, n := range co.peers.snapshot() {
		nodes = append(nodes, n.Name)
	}
	slices.Sort(nodes)
	g := &sessionGather{
		client: c, id: f.ID, names: append([]string{LocalNodeName}, nodes...),
		answers: make(map[string]*Error), routes: make(map[string]string),
	}
	c.pending[f.ID] = pendingRef{gather: g}
	select {
	case co.directoryReads <- struct{}{}:
		co.wg.Go(func() {
			sessions, e := co.readLocalSessions(f.CWD)
			co.mu.Lock()
			defer co.mu.Unlock()
			co.gathered(g, LocalNodeName, sessions, e)
		})
	default:
		g.answers[LocalNodeName] = &Error{Code: CodeLimitExceeded, Message: "too many saved session lookups"}
	}
	for _, name := range nodes {
		if e := co.askForSessions(g, name, f.CWD); e != nil {
			g.answers[name] = e
		}
	}
	if len(g.answers) == len(g.names) {
		co.finishGather(g)
		return
	}
	g.timer = time.AfterFunc(sessionGatherTimeout, func() {
		co.mu.Lock()
		defer co.mu.Unlock()
		co.finishGather(g)
	})
}

// askForSessions relays g's list_sessions to the node named name, in the
// node's directory for the project at dir, or says why it can't. A node
// whose welcome listed node_sessions is asked for parent_node too.
func (co *coordinator) askForSessions(g *sessionGather, name, dir string) *Error {
	r := co.nodeRoutes[name]
	if r == nil {
		return nodeUnreachable(name)
	}
	if co.nodeDir != nil {
		peer, _, ok := co.peers.lookup(name)
		if !ok {
			return nodeNotFound()
		}
		dir = co.nodeDir(peer, dir)
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || len(dir) > maxTextBytes {
		return &Error{Code: CodeInvalidFrame, Message: boundedText(fmt.Sprintf("node %s has no clean absolute directory for this project", name))}
	}
	if len(r.requests) >= maxRouteRequests {
		r.link.fail(errNodeUnanswered)
		return &Error{Code: CodeUnavailable, Message: fmt.Sprintf("node %s isn't answering requests", name)}
	}
	out := Frame{Type: TypeListSessions, ID: uuid.NewString(), CWD: dir, AllNodes: r.nodeSessions}
	if err := r.link.Send(out); err != nil {
		return nodeUnreachable(name)
	}
	collect := func(reply Frame) { co.gathered(g, name, reply.Sessions, reply.Error) }
	r.requests[out.ID] = &nodeRequest{kind: TypeListSessions, waiters: []nodeWaiter{{collect: collect}}}
	g.routes[name] = out.ID
	return nil
}

// gathered records the answer of the machine named name to g, and answers
// g once every machine has.
func (co *coordinator) gathered(g *sessionGather, name string, sessions []SessionSummary, e *Error) {
	if g.done {
		return
	}
	delete(g.routes, name)
	if _, answered := g.answers[name]; answered {
		return
	}
	g.answers[name] = e
	if e == nil {
		for _, s := range BoundSessions(sessions) {
			s.Node = name
			g.sessions = append(g.sessions, s)
		}
	}
	if len(g.answers) == len(g.names) {
		co.finishGather(g)
	}
}

// endGather stops g and forgets its requests to nodes, whose replies are
// then dropped.
func (co *coordinator) endGather(g *sessionGather) {
	if g.done {
		return
	}
	g.done = true
	if g.timer != nil {
		g.timer.Stop()
	}
	for name, routeID := range g.routes {
		if r := co.nodeRoutes[name]; r != nil {
			delete(r.requests, routeID)
		}
	}
	clear(g.routes)
}

// finishGather answers g's client, if it is still there, with what g
// gathered. A machine that hasn't answered is reported unavailable.
func (co *coordinator) finishGather(g *sessionGather) {
	if g.done {
		return
	}
	co.endGather(g)
	c := g.client
	if c.pending[g.id].gather != g {
		return
	}
	delete(c.pending, g.id)
	sources := make([]SessionSource, 0, len(g.names))
	for _, name := range g.names {
		e, answered := g.answers[name]
		if !answered {
			e = &Error{Code: CodeUnavailable, Message: boundedText(name + " didn't answer in time")}
		}
		sources = append(sources, SessionSource{Node: name, Error: e})
	}
	send(c.link, fitSessions(Frame{Type: TypeResponse, ID: g.id, Sessions: BoundSessions(g.sessions), SessionSources: sources}))
}

// sessionCopyPlan is the copy a start makes before it resumes.
type sessionCopyPlan struct {
	req SessionCopy
	// from is where the session is: LocalNodeName or a configured node.
	from    string
	running bool
}

// planCopy checks where c's start f finds its saved session, and returns the
// copy of it to to, nil for this machine. It requires co.mu.
func (co *coordinator) planCopy(c *client, f Frame, to *Peer) (*sessionCopyPlan, *Error) {
	where := cmp.Or(f.Node, LocalNodeName)
	switch {
	case co.sessionCopy == nil || co.peers == nil:
		return nil, &Error{Code: CodeUnavailable, Message: "copying saved sessions between machines is unavailable here"}
	case f.SessionNode == where:
		return nil, &Error{Code: CodeInvalidFrame, Message: boundedText(fmt.Sprintf("the saved session is already on %s; resume it without session_node", where))}
	case filepath.Clean(f.CWD) != f.CWD:
		return nil, &Error{Code: CodeInvalidFrame, Message: "clean absolute project directory required"}
	}
	plan := &sessionCopyPlan{from: f.SessionNode, req: SessionCopy{To: to, SessionID: f.SessionID, CWD: f.CWD}}
	if f.SessionNode != LocalNodeName {
		if _, e := co.nodeRouteFor(c, f.SessionNode); e != nil {
			return nil, e
		}
		peer, _, _ := co.peers.lookup(f.SessionNode)
		plan.req.From = &peer
	}
	if co.copies >= maxCopies {
		return nil, &Error{Code: CodeLimitExceeded, Message: fmt.Sprintf("at most %d saved sessions may be copied at once", maxCopies)}
	}
	if co.copyRecordsFull() {
		return nil, &Error{Code: CodeLimitExceeded, Message: "too many session copies are still starting; try again when one finishes"}
	}
	plan.running = co.sessionRunning(f.SessionNode, f.SessionID)
	return plan, nil
}

// sessionRunning reports whether a live instance on the machine named node
// works in the session id, as far as this coordinator knows. It requires
// co.mu.
func (co *coordinator) sessionRunning(node, id string) bool {
	if node == LocalNodeName {
		for _, w := range co.workers {
			if w.instance.SessionID == id && w.instance.LinkState != LinkExited {
				return true
			}
		}
		return false
	}
	for _, ri := range co.remotes {
		if ri.node == node && ri.instance.SessionID == id && ri.instance.LinkState != LinkExited {
			return true
		}
	}
	return false
}

// copyContext is the context of the copy c's start makes. It doesn't end
// when c leaves, so that a copy already placed on its target is recorded
// for c's retry, but it ends when the coordinator stops or the copy runs
// longer than copyTimeout.
func (co *coordinator) copyContext(c *client) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(c.ctx))
	stop := context.AfterFunc(co.ctx, func() { cancel(context.Cause(co.ctx)) })
	ctx, cancelTimeout := context.WithTimeoutCause(ctx, copyTimeout, errCopyTimeout)
	return ctx, func() {
		cancelTimeout()
		stop()
		cancel(context.Canceled)
	}
}

// copySession runs plan's copy for the start f off the registry lock. When
// one end is this machine, it first resolves the project directory as
// listing does, so a client whose path goes through a symlink names the
// directory the session recorded.
func (co *coordinator) copySession(ctx context.Context, f Frame, plan *sessionCopyPlan) (*SessionPull, *Error) {
	req := plan.req
	if req.From == nil || req.To == nil {
		dir, err := co.awaitSessionProjectDir(ctx, req.CWD)
		if err != nil {
			return nil, co.copyError(ctx, err)
		}
		req.LocalCWD = dir
	}
	copied, err := co.sessionCopy(ctx, req)
	if err != nil {
		return nil, co.copyError(ctx, err)
	}
	if id, parseErr := uuid.Parse(copied.Session); parseErr != nil || id.String() != copied.Session || copied.Session == f.SessionID {
		return nil, &Error{Code: CodeCopyFailed, Message: "the copy returned no new canonical session ID"}
	}
	return &SessionPull{From: plan.from, Session: f.SessionID, Copy: copied.Session, Running: plan.running, Bytes: max(copied.Bytes, 0)}, nil
}

// copyError turns a failed copy into the error its client sees.
func (co *coordinator) copyError(ctx context.Context, err error) *Error {
	switch {
	case ctx.Err() != nil && errors.Is(context.Cause(ctx), errCopyTimeout):
		return &Error{Code: CodeUnavailable, Message: errCopyTimeout.Error()}
	case co.ctx.Err() != nil:
		return &Error{Code: CodeUnavailable, Message: "coordinator is shutting down"}
	}
	if e, ok := errors.AsType[*Error](err); ok && e.Code != "" && len(e.Code) <= maxIDBytes {
		return &Error{Code: e.Code, Message: boundedText(e.Message)}
	}
	return &Error{Code: CodeCopyFailed, Message: boundedText(err.Error())}
}

// startCopyHere serves c's start_instance that continues on this machine a
// saved session of the node f.SessionNode names. It copies the session here
// off the registry lock, with the frame ID pending and the launch request
// ID in progress, records the copy, then starts it as the ordinary resume
// of f, whose every reply reports the copy. The copy runs on when the
// client leaves, but a client that left by then gets nothing.
//
// A retry of a start that made a copy resumes the copy without copying
// again, answered by the worker that already carries the launch ID if there
// is one; a retry for another saved session, source, target or project
// directory is refused. One of a start whose copy isn't recorded, but whose
// worker runs here, is refused, since its copy is unknown. It requires
// co.mu.
func (co *coordinator) startCopyHere(c *client, f Frame) {
	if rec, ok := co.copyRecordFor(f.RequestID); ok {
		if e := rec.refusal(f, ""); e != nil {
			replyError(c, f, e.Code, e.Message)
			return
		}
		pull := rec.pull
		resume := f
		resume.SessionID, resume.SessionNode, resume.Pull = pull.Copy, "", &pull
		co.startLocal(c, resume)
		return
	}
	for _, w := range co.workers {
		if w.instance.LaunchRequestID == f.RequestID {
			e := copyForgotten()
			replyError(c, f, e.Code, e.Message)
			return
		}
	}
	if _, ok := co.startingIDs[f.RequestID]; ok {
		replyError(c, f, CodeOutcomeUnknown, "launch intent already in progress; check the registry")
		return
	}
	plan, e := co.planCopy(c, f, nil)
	if e != nil {
		replyError(c, f, e.Code, e.Message)
		return
	}
	if e = admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
		return
	}
	c.pending[f.ID] = pendingRef{}
	co.startingIDs[f.RequestID] = struct{}{}
	co.copies++
	co.wg.Go(func() {
		ctx, cancel := co.copyContext(c)
		pull, refusal := co.copySession(ctx, f, plan)
		cancel()

		co.mu.Lock()
		defer co.mu.Unlock()
		co.copies--
		delete(co.startingIDs, f.RequestID)
		if pull != nil {
			co.rememberCopy(copyRecord{launchID: f.RequestID, cwd: f.CWD, pull: *pull})
		}
		// dropClient clears pending, so a client that left gets no reply.
		if _, waiting := c.pending[f.ID]; !waiting {
			return
		}
		delete(c.pending, f.ID)
		if refusal == nil && co.ctx.Err() != nil {
			refusal = &Error{Code: CodeUnavailable, Message: "coordinator is shutting down"}
		}
		if refusal != nil {
			send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: refusal, Pull: pull})
			return
		}
		resume := f
		resume.SessionID, resume.SessionNode, resume.Pull = pull.Copy, "", pull
		co.startLocal(c, resume)
	})
}

// errorReply is the refusal replyError sends for f.
func errorReply(f Frame, code, msg string) Frame {
	return Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: f.InstanceID, Error: &Error{Code: code, Message: msg}, Pull: f.Pull}
}

// sessionsReply answers request id with as many of sessions, newest first,
// as fit in one frame.
func sessionsReply(id string, sessions []SessionSummary) Frame {
	return fitSessions(Frame{Type: TypeResponse, ID: id, Sessions: sessions})
}

// fitSessions drops the oldest of reply's sessions until it fits in one
// frame.
func fitSessions(reply Frame) Frame {
	for len(reply.Sessions) > 0 {
		if _, err := encodeFrame(reply); !errors.Is(err, ErrFrameTooLarge) {
			break
		}
		reply.Sessions = reply.Sessions[:len(reply.Sessions)/2]
	}
	return reply
}
