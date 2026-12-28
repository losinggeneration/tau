package coord

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

// SessionListFunc lists the sessions saved for the project at cwd on this
// machine, newest first.
type SessionListFunc func(ctx context.Context, cwd string) ([]SessionSummary, error)

// WithSessionList enables list_sessions.
func WithSessionList(fn SessionListFunc) RecoverableOption {
	return func(co *coordinator) { co.sessionList = fn }
}

// listSessions answers list_sessions from this machine's disk, or relays it
// to the node it names. Like a directory lookup, the read is bounded and off
// the registry lock. A local client's read is serialized on its link; a
// peer's runs beside its link, which carries every request from the peer's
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

// readSessions lists the sessions saved for f's project within the time
// limit and returns the reply to f. The caller took a directoryReads slot,
// which is released when the read ends.
func (co *coordinator) readSessions(f Frame) Frame {
	ctx, cancel := context.WithTimeout(co.ctx, 5*time.Second)
	defer cancel()
	type result struct {
		sessions []SessionSummary
		err      error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-co.directoryReads }()
		cwd, err := co.resolveDir(f.CWD)
		var sessions []SessionSummary
		if err == nil {
			sessions, err = co.sessionList(ctx, cwd)
		}
		done <- result{sessions, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return errorReply(f, CodeUnavailable, boundedText(r.err.Error()))
		}
		return sessionsReply(f.ID, BoundSessions(r.sessions))
	case <-ctx.Done():
		return errorReply(f, CodeUnavailable, "saved session listing timed out")
	}
}

// errorReply is the refusal replyError sends for f.
func errorReply(f Frame, code, msg string) Frame {
	return Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: f.InstanceID, Error: &Error{Code: code, Message: msg}}
}

// sessionsReply answers request id with as many of sessions, newest first,
// as fit in one frame.
func sessionsReply(id string, sessions []SessionSummary) Frame {
	reply := Frame{Type: TypeResponse, ID: id, Sessions: sessions}
	for len(reply.Sessions) > 0 {
		if _, err := encodeFrame(reply); !errors.Is(err, ErrFrameTooLarge) {
			break
		}
		reply.Sessions = reply.Sessions[:len(reply.Sessions)/2]
	}
	return reply
}
