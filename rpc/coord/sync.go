package coord

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// maxSyncs bounds the syncs one coordinator runs at once.
const maxSyncs = 4

// syncTimeout bounds one sync. Tests shorten it.
var syncTimeout = 30 * time.Minute

var errSyncTimeout = errors.New("sync timed out")

// SyncRequest is one validated sync_project request.
type SyncRequest struct {
	Peer      Peer
	Action    string
	Directory string
	// Capture names the captured snapshot a fetch asks for. Empty means the
	// newest.
	Capture string
}

// ProjectSyncFunc syncs a project directory with a node. To refuse with a
// specific code it returns an *Error; any other error is reported as
// sync_failed with its message.
type ProjectSyncFunc func(ctx context.Context, req SyncRequest) (SyncReport, error)

// WithProjectSync lets clients sync projects with configured nodes. It
// requires WithPeers. fn runs off the registry lock, at most once at a time
// for each node and directory and never while a command runs there, and its
// context ends when the requesting client disconnects, the coordinator
// stops, or the sync runs too long.
func WithProjectSync(fn ProjectSyncFunc) RecoverableOption {
	return func(co *coordinator) { co.projectSync = fn }
}

// syncProject checks a sync_project request and the node it names, then runs
// the sync without blocking the client's read loop.
func (co *coordinator) syncProject(c *client, f Frame) {
	switch {
	case f.ID == "":
		replyError(c, f, CodeInvalidFrame, "id required")
		return
	case f.RequestID != "" && !ValidOperationRequestID(f.Type, f.RequestID):
		f.RequestID = ""
		replyError(c, f, CodeInvalidFrame, "invalid request_id for operation")
		return
	case f.Node == "":
		replyError(c, f, CodeInvalidFrame, "node required")
		return
	case f.Action != SyncPush && f.Action != SyncFetch:
		replyError(c, f, CodeInvalidFrame, "action must be push or fetch")
		return
	case f.Capture != "" && f.Action != SyncFetch:
		replyError(c, f, CodeInvalidFrame, "capture is only for fetch")
		return
	case !filepath.IsAbs(f.CWD) || filepath.Clean(f.CWD) != f.CWD:
		replyError(c, f, CodeInvalidFrame, "clean absolute project directory required")
		return
	}
	if co.projectSync == nil || co.peers == nil {
		replyError(c, f, CodeUnavailable, "project sync is unavailable")
		return
	}
	peer, node, ok := co.peers.lookup(f.Node)
	switch {
	case !ok:
		replyError(c, f, CodeNotFound, boundedText(fmt.Sprintf("node %s isn't configured", f.Node)))
		return
	case node.State != NodeConnected:
		msg := fmt.Sprintf("node %s is %s", f.Node, node.State)
		if node.Detail != "" {
			msg += ": " + node.Detail
		}
		replyError(c, f, CodeUnavailable, boundedText(msg))
		return
	case !node.Git:
		replyError(c, f, CodeUnavailable, boundedText(fmt.Sprintf("git isn't available on node %s", f.Node)))
		return
	}
	// The capture stays out of the key: two fetches of one directory from
	// one node never run at once, whichever snapshots they ask for.
	key := gateKey(f.Node, f.CWD)
	if e := co.reserveSync(c, f.ID, key); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
		return
	}
	req := SyncRequest{Peer: peer, Action: f.Action, Directory: f.CWD, Capture: f.Capture}
	co.wg.Go(func() { co.runSync(c, f, key, req) })
}

// reserveSync records the request as pending and its node and directory as
// syncing, or says why it can't run.
func (co *coordinator) reserveSync(c *client, id, key string) *Error {
	co.mu.Lock()
	defer co.mu.Unlock()
	if e := admit(c, id); e != nil {
		return e
	}
	if co.gate.state(key).syncing {
		return &Error{Code: CodeBusy, Message: "this directory is already syncing with the node"}
	}
	if co.gate.syncs >= maxSyncs {
		return syncLimitError()
	}
	co.gate.startSync(key)
	c.pending[id] = pendingRef{}
	return nil
}

// runSync waits for the commands running in the directory, then syncs it.
// The directory counts as syncing while it waits, so commands that arrive
// meanwhile wait for the sync.
func (co *coordinator) runSync(c *client, f Frame, key string, req SyncRequest) {
	reply := Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID}
	if err := co.awaitGate(c.ctx, func() bool { return co.gate.state(key).commands == 0 }); err != nil {
		reply.Error = &Error{Code: CodeUnavailable, Message: "coordinator is shutting down"}
	} else {
		ctx, cancel := context.WithTimeoutCause(c.ctx, co.syncTimeout, errSyncTimeout)
		reply.Sync, reply.Error = co.callSync(ctx, req)
		cancel()
	}

	co.mu.Lock()
	defer co.mu.Unlock()
	co.gate.endSync(key)
	// dropClient clears pending, so a client that left gets no reply.
	if _, waiting := c.pending[f.ID]; !waiting {
		return
	}
	delete(c.pending, f.ID)
	send(c.link, reply)
}

// callSync runs one sync and checks its report.
func (co *coordinator) callSync(ctx context.Context, req SyncRequest) (*SyncReport, *Error) {
	start := time.Now()
	report, err := co.projectSync(ctx, req)
	if err != nil {
		return nil, co.syncError(ctx, err)
	}
	if report.DurationMS == 0 {
		report.DurationMS = time.Since(start).Milliseconds()
	}
	if err := report.validate(); err != nil {
		return nil, &Error{Code: CodeSyncFailed, Message: boundedText("sync returned an invalid report: " + err.Error())}
	}
	return &report, nil
}

func syncLimitError() *Error {
	return &Error{Code: CodeLimitExceeded, Message: fmt.Sprintf("at most %d syncs may run at once", maxSyncs)}
}

// gateKey names one directory on one node.
func gateKey(node, dir string) string {
	return node + "\x00" + dir
}

// projectGate keeps a sync and commands from running at once in one
// directory on one node. It is guarded by co.mu, and its zero value is ready
// to use.
type projectGate struct {
	dirs map[string]gateState
	// syncs counts the directories syncing, or waiting to, everywhere.
	syncs int
	// changed is closed when a sync or a command leaves a directory.
	changed chan struct{}
}

// gateState is one directory's activity. A directory without any is absent.
type gateState struct {
	syncing  bool
	commands int
}

func (g *projectGate) state(key string) gateState {
	return g.dirs[key]
}

func (g *projectGate) set(key string, s gateState) {
	if s == (gateState{}) {
		delete(g.dirs, key)
		return
	}
	if g.dirs == nil {
		g.dirs = make(map[string]gateState)
	}
	g.dirs[key] = s
}

func (g *projectGate) startSync(key string) {
	s := g.state(key)
	s.syncing = true
	g.set(key, s)
	g.syncs++
}

func (g *projectGate) endSync(key string) {
	s := g.state(key)
	s.syncing = false
	g.set(key, s)
	g.syncs--
	g.wake()
}

func (g *projectGate) enterCommand(key string) {
	s := g.state(key)
	s.commands++
	g.set(key, s)
}

func (g *projectGate) leaveCommand(key string) {
	s := g.state(key)
	s.commands--
	g.set(key, s)
	g.wake()
}

// wait returns a channel closed at the next change.
func (g *projectGate) wait() <-chan struct{} {
	if g.changed == nil {
		g.changed = make(chan struct{})
	}
	return g.changed
}

func (g *projectGate) wake() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

// awaitGate calls enter under co.mu until it reports that the caller may
// proceed, waiting for the gate to change in between. It fails once ctx
// ends, without calling enter again.
func (co *coordinator) awaitGate(ctx context.Context, enter func() bool) error {
	co.mu.Lock()
	defer co.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if enter() {
			return nil
		}
		changed := co.gate.wait()
		co.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		co.mu.Lock()
	}
}

// syncError turns a failed sync into the error its client sees.
func (co *coordinator) syncError(ctx context.Context, err error) *Error {
	switch {
	case ctx.Err() != nil && errors.Is(context.Cause(ctx), errSyncTimeout):
		return &Error{Code: CodeUnavailable, Message: errSyncTimeout.Error()}
	case co.ctx.Err() != nil:
		return &Error{Code: CodeUnavailable, Message: "coordinator is shutting down"}
	}
	if e, ok := errors.AsType[*Error](err); ok && e.Code != "" && len(e.Code) <= maxIDBytes {
		return &Error{Code: e.Code, Message: boundedText(e.Message)}
	}
	return &Error{Code: CodeSyncFailed, Message: boundedText(err.Error())}
}
