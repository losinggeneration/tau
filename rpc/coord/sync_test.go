//go:build unix

package coord

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// syncCall is one call of the fake sync function. The test ends it with
// finish, or the call ends with its context.
type syncCall struct {
	ctx  context.Context
	req  SyncRequest
	done chan syncResult
}

type syncResult struct {
	report SyncReport
	err    error
}

func (s *syncCall) finish(report SyncReport, err error) {
	s.done <- syncResult{report, err}
}

// fakeSync hands each call to calls and waits for the test to finish it.
func fakeSync(calls chan<- *syncCall) ProjectSyncFunc {
	return func(ctx context.Context, req SyncRequest) (SyncReport, error) {
		call := &syncCall{ctx: ctx, req: req, done: make(chan syncResult, 1)}
		calls <- call
		select {
		case r := <-call.done:
			return r.report, r.err
		case <-ctx.Done():
			return SyncReport{}, ctx.Err()
		}
	}
}

var syncPeers = []Peer{
	{Name: "n64", Destination: "n64.local"},
	{Name: "pi", Destination: "pi.local"},
	{Name: "down", Destination: "down.local"},
	{Name: "nogit", Destination: "nogit.local"},
}

// syncDialer links each node to an in-memory coordinator. The node "down"
// is unreachable and "nogit" has no git.
func syncDialer(ctx context.Context, p Peer) (net.Conn, error) {
	switch p.Name {
	case "down":
		return nil, &PeerDialError{State: NodeUnreachable, Err: errors.New("SSH couldn't reach the node")}
	case "nogit":
		return pipeDialer(nodeTarget(Node{NodeID: "nogit", Local: true}, new(atomic.Bool)))(ctx, p)
	}
	return pipeDialer(nodeTarget(Node{NodeID: "id-" + p.Name, Git: true, Local: true}, new(atomic.Bool)))(ctx, p)
}

func syncOptions(calls chan<- *syncCall) []RecoverableOption {
	return []RecoverableOption{
		withNode(Node{NodeID: "origin"}), WithPeers(staticPeers(syncPeers...), syncDialer), fastPeers(), WithProjectSync(fakeSync(calls)),
	}
}

// startSync runs a coordinator that syncs with syncPeers and returns a
// client once every node has settled.
func startSync(t *testing.T) (*harness, *Link, chan *syncCall) {
	t.Helper()
	calls := make(chan *syncCall, 16)
	h := startCoordinator(t, nil, launchTimeout, syncOptions(calls)...)
	c, _ := h.client()
	awaitSyncNodes(t, c)
	return h, c, calls
}

func awaitSyncNodes(t *testing.T, c *Link) {
	t.Helper()
	for _, name := range []string{"n64", "pi", "nogit"} {
		waitNode(t, c, name, inState(NodeConnected))
	}
	waitNode(t, c, "down", inState(NodeUnreachable))
}

func nextCall(t *testing.T, calls <-chan *syncCall) *syncCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(testTimeout):
		t.Fatal("sync function was not called")
		return nil
	}
}

func noCalls(t *testing.T, calls <-chan *syncCall) {
	t.Helper()
	select {
	case call := <-calls:
		t.Fatalf("sync function called with %+v", call.req)
	default:
	}
}

func syncFrame(id, node, action, dir string) Frame {
	return Frame{Type: TypeSyncProject, ID: id, Node: node, Action: action, CWD: dir}
}

func wantSync(t *testing.T, got Frame, id string) *SyncReport {
	t.Helper()
	if got.Type != TypeResponse || got.ID != id || got.Error != nil || got.Sync == nil {
		t.Fatalf("reply = %+v (error %v), want report %q", got, got.Error, id)
	}
	return got.Sync
}

func TestSyncProjectPushAndFetch(t *testing.T) {
	_, c, calls := startSync(t)

	push := syncFrame("push", "n64", SyncPush, "/work/a")
	push.RequestID = uuid.NewString()
	mustSend(t, c, push)
	call := nextCall(t, calls)
	if want := (SyncRequest{Peer: syncPeers[0], Action: SyncPush, Directory: "/work/a"}); call.req != want {
		t.Fatalf("push request = %+v, want %+v", call.req, want)
	}
	report := SyncReport{Roots: []SyncRoot{{
		Directory: "/work/a", Target: "/home/u/work/a", Snapshot: "abc123", Files: 2, Bytes: 512, Captured: "before-sync", Dropped: []string{"old"},
	}}, DurationMS: 1500}
	call.finish(report, nil)
	got := readFrame(t, c)
	if got.RequestID != push.RequestID {
		t.Fatalf("reply request_id = %q, want %q", got.RequestID, push.RequestID)
	}
	if sync := wantSync(t, got, "push"); !reflect.DeepEqual(*sync, report) {
		t.Fatalf("push report = %+v, want %+v", *sync, report)
	}

	mustSend(t, c, syncFrame("fetch", "pi", SyncFetch, "/work/a"))
	call = nextCall(t, calls)
	if want := (SyncRequest{Peer: syncPeers[1], Action: SyncFetch, Directory: "/work/a"}); call.req != want {
		t.Fatalf("fetch request = %+v, want %+v", call.req, want)
	}
	call.finish(SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Fetched: "refs/tau/pi"}}}, nil)
	sync := wantSync(t, readFrame(t, c), "fetch")
	if len(sync.Roots) != 1 || sync.Roots[0].Fetched != "refs/tau/pi" || sync.DurationMS < 0 {
		t.Fatalf("fetch report = %+v", sync)
	}

	named := syncFrame("named", "pi", SyncFetch, "/work/a")
	named.Capture = "before-sync-2"
	mustSend(t, c, named)
	call = nextCall(t, calls)
	if want := (SyncRequest{Peer: syncPeers[1], Action: SyncFetch, Directory: "/work/a", Capture: "before-sync-2"}); call.req != want {
		t.Fatalf("named fetch request = %+v, want %+v", call.req, want)
	}
	other := syncFrame("other", "pi", SyncFetch, "/work/a")
	other.Capture = "before-sync-1"
	wantError(t, request(t, c, other), "other", CodeBusy)
	noCalls(t, calls)
	kept := SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/home/u/work/a", Fetched: "refs/tau/pi", Kept: "refs/tau/kept/pi"}}, DurationMS: 5}
	call.finish(kept, nil)
	if relayed := wantSync(t, readFrame(t, c), "named"); !reflect.DeepEqual(*relayed, kept) {
		t.Fatalf("named fetch report = %+v, want %+v", *relayed, kept)
	}
}

func TestSyncProjectRefusals(t *testing.T) {
	_, c, calls := startSync(t)
	badRequestID := syncFrame("bad-request-id", "n64", SyncPush, "/work/a")
	badRequestID.RequestID = "nope"
	capturedPush := syncFrame("r", "n64", SyncPush, "/work/a")
	capturedPush.Capture = "before-sync"
	for name, tc := range map[string]struct {
		f    Frame
		code string
		msg  string
	}{
		"missing id":          {Frame{Type: TypeSyncProject, Node: "n64", Action: SyncPush, CWD: "/work/a"}, CodeInvalidFrame, "id required"},
		"bad request id":      {badRequestID, CodeInvalidFrame, "invalid request_id for operation"},
		"empty node":          {syncFrame("r", "", SyncPush, "/work/a"), CodeInvalidFrame, "node required"},
		"unknown action":      {syncFrame("r", "n64", "pull", "/work/a"), CodeInvalidFrame, "action must be push or fetch"},
		"capture on push":     {capturedPush, CodeInvalidFrame, "capture is only for fetch"},
		"relative directory":  {syncFrame("r", "n64", SyncPush, "work/a"), CodeInvalidFrame, "clean absolute project directory required"},
		"unclean directory":   {syncFrame("r", "n64", SyncPush, "/work/../work/a"), CodeInvalidFrame, "clean absolute project directory required"},
		"trailing slash":      {syncFrame("r", "n64", SyncPush, "/work/a/"), CodeInvalidFrame, "clean absolute project directory required"},
		"node not configured": {syncFrame("r", "ghost", SyncPush, "/work/a"), CodeNotFound, "node ghost isn't configured"},
		"node not connected":  {syncFrame("r", "down", SyncPush, "/work/a"), CodeUnavailable, "node down is unreachable: SSH couldn't reach the node"},
		"node without git":    {syncFrame("r", "nogit", SyncPush, "/work/a"), CodeUnavailable, "git isn't available on node nogit"},
	} {
		t.Run(name, func(t *testing.T) {
			got := request(t, c, tc.f)
			wantError(t, got, tc.f.ID, tc.code)
			if got.Error.Message != tc.msg || got.RequestID != "" {
				t.Fatalf("reply = %+v (error %v), want %q without a request_id", got, got.Error, tc.msg)
			}
		})
	}
	noCalls(t, calls)

	mustSend(t, c, syncFrame("ok", "n64", SyncPush, "/work/ok"))
	call := nextCall(t, calls)
	if call.req.Directory != "/work/ok" {
		t.Fatalf("first call = %+v, want the valid request", call.req)
	}
	call.finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, c), "ok")
}

func TestSyncProjectRequiresFunctionAndNodes(t *testing.T) {
	calls := make(chan *syncCall, 1)
	for name, opts := range map[string][]RecoverableOption{
		"without a sync function": {withNode(Node{NodeID: "origin"}), WithPeers(staticPeers(syncPeers...), syncDialer), fastPeers()},
		"without nodes":           {withNode(Node{NodeID: "origin"}), WithProjectSync(fakeSync(calls))},
	} {
		t.Run(name, func(t *testing.T) {
			h := startCoordinator(t, nil, launchTimeout, opts...)
			c, welcome := h.client()
			if slices.Contains(welcome.Operations, TypeSyncProject) {
				t.Fatalf("welcome operations %q offer %s", welcome.Operations, TypeSyncProject)
			}
			got := request(t, c, syncFrame("sync", "n64", SyncPush, "/work/a"))
			wantError(t, got, "sync", CodeUnavailable)
			if got.Error.Message != "project sync is unavailable" {
				t.Fatalf("message = %q", got.Error.Message)
			}
		})
	}
	noCalls(t, calls)
}

func TestSyncProjectRefusesPeers(t *testing.T) {
	calls := make(chan *syncCall, 16)
	h := startCoordinator(t, nil, launchTimeout, append(sessionOptions(), syncOptions(calls)...)...)
	c, welcome := h.client()
	if !slices.Contains(welcome.Operations, TypeSyncProject) {
		t.Fatalf("client welcome operations %q lack %s", welcome.Operations, TypeSyncProject)
	}
	awaitSyncNodes(t, c)

	p, peerWelcome := h.dial(RolePeer)
	if slices.Contains(peerWelcome.Operations, TypeSyncProject) {
		t.Fatalf("peer welcome operations %q offer %s", peerWelcome.Operations, TypeSyncProject)
	}
	wantError(t, request(t, p, syncFrame("sync", "n64", SyncPush, "/work/a")), "sync", CodeUnauthorized)
	noCalls(t, calls)
}

func TestSyncProjectRunsAlongsideOtherRequests(t *testing.T) {
	h, c, calls := startSync(t)
	other, _ := h.client()

	mustSend(t, c, syncFrame("a", "n64", SyncPush, "/work/a"))
	running := []*syncCall{nextCall(t, calls)}
	wantError(t, request(t, c, syncFrame("again", "n64", SyncPush, "/work/a")), "again", CodeBusy)
	wantError(t, request(t, c, syncFrame("a", "n64", SyncPush, "/work/z")), "a", CodeDuplicateID)
	for _, l := range []*Link{c, other} {
		if got := request(t, l, Frame{Type: TypeListInstances, ID: "instances"}); got.ID != "instances" || got.Error != nil {
			t.Fatalf("list_instances during a sync = %+v (error %v)", got, got.Error)
		}
		if got := request(t, l, Frame{Type: TypeListNodes, ID: "nodes"}); got.ID != "nodes" || got.Error != nil || len(got.Nodes) != len(syncPeers)+1 {
			t.Fatalf("list_nodes during a sync = %+v (error %v)", got, got.Error)
		}
	}

	ids := []string{"a", "b", "c", "d"}
	for _, f := range []Frame{
		syncFrame("b", "pi", SyncPush, "/work/a"),
		syncFrame("c", "n64", SyncFetch, "/work/c"),
		syncFrame("d", "n64", SyncPush, "/work/d"),
	} {
		mustSend(t, c, f)
		call := nextCall(t, calls)
		if call.req.Peer.Name != f.Node || call.req.Directory != f.CWD {
			t.Fatalf("call = %+v, want %s on %s", call.req, f.CWD, f.Node)
		}
		running = append(running, call)
	}
	wantError(t, request(t, c, syncFrame("e", "n64", SyncPush, "/work/e")), "e", CodeLimitExceeded)
	noCalls(t, calls)

	for i, call := range running {
		call.finish(SyncReport{}, nil)
		wantSync(t, readFrame(t, c), ids[i])
	}

	mustSend(t, c, syncFrame("a", "n64", SyncPush, "/work/a"))
	nextCall(t, calls).finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, c), "a")
}

func TestSyncProjectCanceledWhenClientLeaves(t *testing.T) {
	h, c, calls := startSync(t)
	mustSend(t, c, syncFrame("a", "n64", SyncPush, "/work/a"))
	call := nextCall(t, calls)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-call.ctx.Done():
	case <-time.After(testTimeout):
		t.Fatal("sync context outlived its client")
	}
	if err := call.ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("sync context error = %v, want canceled", err)
	}

	// A probe after each attempt shows whether the sync was accepted: a
	// running sync doesn't reply, so the probe's reply comes first.
	other, _ := h.client()
	deadline := time.Now().Add(testTimeout)
	var id string
	for i := 0; ; i++ {
		id = fmt.Sprintf("retry-%d", i)
		mustSend(t, other, syncFrame(id, "n64", SyncPush, "/work/a"))
		got := request(t, other, Frame{Type: TypeListInstances, ID: "probe-" + id})
		if got.ID == "probe-"+id {
			break
		}
		wantError(t, got, id, CodeBusy)
		readFrame(t, other)
		if time.Now().After(deadline) {
			t.Fatal("directory stayed busy after its client left")
		}
		time.Sleep(time.Millisecond)
	}
	nextCall(t, calls).finish(SyncReport{}, nil)
	wantSync(t, readFrame(t, other), id)
}

func TestSyncProjectCanceledOnShutdown(t *testing.T) {
	calls := make(chan *syncCall, 16)
	h, stop := runOrigin(t, syncOptions(calls)...)
	c, _ := h.client()
	awaitSyncNodes(t, c)
	mustSend(t, c, syncFrame("a", "n64", SyncPush, "/work/a"))
	call := nextCall(t, calls)

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-call.ctx.Done():
	case <-time.After(testTimeout):
		t.Fatal("shutdown did not cancel the sync")
	}
	select {
	case <-stopped:
	case <-time.After(testTimeout):
		t.Fatal("shutdown hung")
	}
}

func TestSyncProjectTimesOut(t *testing.T) {
	general := syncTimeout
	syncTimeout = 50 * time.Millisecond
	t.Cleanup(func() { syncTimeout = general })
	_, c, calls := startSync(t)

	mustSend(t, c, syncFrame("slow", "n64", SyncPush, "/work/a"))
	call := nextCall(t, calls)
	got := readFrame(t, c)
	wantError(t, got, "slow", CodeUnavailable)
	if got.Error.Message != "sync timed out" {
		t.Fatalf("message = %q, want sync timed out", got.Error.Message)
	}
	if !errors.Is(context.Cause(call.ctx), errSyncTimeout) {
		t.Fatalf("sync context cause = %v", context.Cause(call.ctx))
	}
}

func TestSyncProjectFailures(t *testing.T) {
	_, c, calls := startSync(t)
	const invalid = "sync returned an invalid report"
	for name, tc := range map[string]struct {
		report SyncReport
		err    error
		code   string
		msg    string
	}{
		"coordinator error": {
			err: fmt.Errorf("push: %w", &Error{Code: CodeConflict, Message: "target has uncommitted changes"}), code: CodeConflict, msg: "target has uncommitted changes",
		},
		"long coordinator message": {err: &Error{Code: CodeConflict, Message: strings.Repeat("y", 2*maxTextBytes)}, code: CodeConflict, msg: strings.Repeat("y", maxTextBytes)},
		"overlong error code":      {err: &Error{Code: strings.Repeat("c", maxIDBytes+1), Message: "odd"}, code: CodeSyncFailed},
		"plain error":              {err: errors.New("git push failed"), code: CodeSyncFailed, msg: "git push failed"},
		"long message":             {err: errors.New(strings.Repeat("x", 2*maxTextBytes)), code: CodeSyncFailed, msg: strings.Repeat("x", maxTextBytes)},
		"too many roots":           {report: SyncReport{Roots: make([]SyncRoot, maxSyncRoots+1)}, code: CodeSyncFailed, msg: invalid},
		"negative count":           {report: SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/t", Files: -1}}}, code: CodeSyncFailed, msg: invalid},
		"long kept":                {report: SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/t", Kept: strings.Repeat("k", maxIDBytes+1)}}}, code: CodeSyncFailed, msg: invalid},
	} {
		t.Run(name, func(t *testing.T) {
			mustSend(t, c, syncFrame(name, "n64", SyncPush, "/work/a"))
			nextCall(t, calls).finish(tc.report, tc.err)
			got := readFrame(t, c)
			wantError(t, got, name, tc.code)
			if tc.msg == invalid {
				if !strings.HasPrefix(got.Error.Message, invalid) {
					t.Fatalf("message = %q, want %q", got.Error.Message, invalid)
				}
				return
			}
			if tc.msg != "" && got.Error.Message != tc.msg {
				t.Fatalf("message = %.80q (%d bytes), want %.80q (%d bytes)", got.Error.Message, len(got.Error.Message), tc.msg, len(tc.msg))
			}
		})
	}
}
