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
// for each node and directory, and its context ends when the requesting
// client disconnects, the coordinator stops, or the sync runs too long.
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
	key := f.Node + "\x00" + f.CWD
	if e := co.reserveSync(c, f.ID, key); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
		return
	}
	ctx, cancel := context.WithTimeoutCause(c.ctx, co.syncTimeout, errSyncTimeout)
	req := SyncRequest{Peer: peer, Action: f.Action, Directory: f.CWD, Capture: f.Capture}
	co.wg.Go(func() {
		defer cancel()
		co.runSync(ctx, c, f, key, req)
	})
}

// reserveSync records the request as pending and its node and directory as
// syncing, or says why it can't run.
func (co *coordinator) reserveSync(c *client, id, key string) *Error {
	co.mu.Lock()
	defer co.mu.Unlock()
	if e := admit(c, id); e != nil {
		return e
	}
	if _, busy := co.syncing[key]; busy {
		return &Error{Code: CodeBusy, Message: "this directory is already syncing with the node"}
	}
	if len(co.syncing) >= maxSyncs {
		return &Error{Code: CodeLimitExceeded, Message: fmt.Sprintf("at most %d syncs may run at once", maxSyncs)}
	}
	co.syncing[key] = struct{}{}
	c.pending[id] = pendingRef{}
	return nil
}

func (co *coordinator) runSync(ctx context.Context, c *client, f Frame, key string, req SyncRequest) {
	start := time.Now()
	report, err := co.projectSync(ctx, req)
	reply := Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID}
	switch {
	case err != nil:
		reply.Error = co.syncError(ctx, err)
	default:
		if report.DurationMS == 0 {
			report.DurationMS = time.Since(start).Milliseconds()
		}
		if err := report.validate(); err != nil {
			reply.Error = &Error{Code: CodeSyncFailed, Message: boundedText("sync returned an invalid report: " + err.Error())}
		} else {
			reply.Sync = &report
		}
	}

	co.mu.Lock()
	defer co.mu.Unlock()
	delete(co.syncing, key)
	// dropClient clears pending, so a client that left gets no reply.
	if _, waiting := c.pending[f.ID]; !waiting {
		return
	}
	delete(c.pending, f.ID)
	send(c.link, reply)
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
