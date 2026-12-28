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

// listSessions answers list_sessions from this machine's disk. Like a
// directory lookup, the read is serialized on c's link, bounded, and off the
// registry lock.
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
		replyError(c, f, CodeUnavailable, "saved sessions on other nodes aren't available yet")
		return
	}
	if co.sessionList == nil {
		replyError(c, f, CodeUnavailable, "saved session listing is unavailable")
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
			replyError(c, f, CodeUnavailable, boundedText(r.err.Error()))
			return
		}
		send(c.link, sessionsReply(f.ID, BoundSessions(r.sessions)))
	case <-ctx.Done():
		replyError(c, f, CodeUnavailable, "saved session listing timed out")
	}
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
