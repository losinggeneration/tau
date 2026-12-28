//go:build unix

package coord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestListSessionsAnswersFromThisMachine(t *testing.T) {
	want := []SessionSummary{
		{ID: "b", Name: "Fix the picker", LastModified: "2026-12-02T00:00:00Z", Model: "gpt", MessageCount: 4, Tokens: SessionTokens{Input: 10, Output: 5, CachedInput: 2}},
		{ID: "a", LastModified: "2026-12-01T00:00:00Z", Pinned: true, PinnedAt: "2026-12-01T01:00:00Z", ParentID: "p"},
	}
	dirs := make(chan string, 2)
	h := startCoordinator(t, nil, launchTimeout, WithSessionList(func(_ context.Context, cwd string) ([]SessionSummary, error) {
		dirs <- cwd
		return want, nil
	}))
	alias := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(h.cwd, alias); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(h.cwd)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := h.client()
	p := dialPeer(t, h)
	for name, ask := range map[string]func(Frame) Frame{
		"client": func(f Frame) Frame { return request(t, c, f) },
		"peer":   p.request,
	} {
		got := ask(Frame{Type: TypeListSessions, ID: "list-" + name, CWD: alias})
		if got.Type != TypeResponse || got.ID != "list-"+name || got.Error != nil || !reflect.DeepEqual(got.Sessions, want) {
			t.Fatalf("%s list = %+v (error %v), want %+v", name, got.Sessions, got.Error, want)
		}
		select {
		case dir := <-dirs:
			if dir != resolved {
				t.Fatalf("%s: lister got %q, want %q", name, dir, resolved)
			}
		default:
			t.Fatalf("%s: lister wasn't called", name)
		}
	}
}

func TestListSessionsBoundsTheList(t *testing.T) {
	sessions := make([]SessionSummary, MaxListedSessions+44)
	for i := range sessions {
		sessions[i] = SessionSummary{
			ID:           fmt.Sprintf("s%03d", i),
			LastModified: fmt.Sprintf("2026-12-01T00:%02d:%02dZ", i/60, i%60),
			FirstPrompt:  strings.Repeat("p", 2*MaxInstancePromptBytes),
		}
	}
	h := startCoordinator(t, nil, launchTimeout, WithSessionList(func(context.Context, string) ([]SessionSummary, error) {
		return sessions, nil
	}))
	c, _ := h.client()
	got := request(t, c, Frame{Type: TypeListSessions, ID: "list", CWD: h.cwd})
	if got.Error != nil || len(got.Sessions) != MaxListedSessions {
		t.Fatalf("list = %d sessions (error %v), want %d", len(got.Sessions), got.Error, MaxListedSessions)
	}
	if first, last := got.Sessions[0].ID, got.Sessions[MaxListedSessions-1].ID; first != sessions[len(sessions)-1].ID || last != sessions[len(sessions)-MaxListedSessions].ID {
		t.Fatalf("kept %s..%s, want the newest first", first, last)
	}
	if n := len(got.Sessions[0].FirstPrompt); n != MaxInstancePromptBytes {
		t.Fatalf("first prompt is %d bytes, want %d", n, MaxInstancePromptBytes)
	}
}

func TestListSessionsRefusals(t *testing.T) {
	failing := func(context.Context, string) ([]SessionSummary, error) {
		return nil, errors.New("index unreadable: " + strings.Repeat("x", 2*maxTextBytes))
	}
	h := startCoordinator(t, nil, launchTimeout, WithSessionList(failing))
	c, _ := h.client()
	p := dialPeer(t, h)

	got := request(t, c, Frame{Type: TypeListSessions, ID: "fail", CWD: h.cwd})
	wantError(t, got, "fail", CodeUnavailable)
	if len(got.Error.Message) > maxTextBytes || !strings.HasPrefix(got.Error.Message, "index unreadable: ") {
		t.Fatalf("lister error = %d bytes starting %.40q", len(got.Error.Message), got.Error.Message)
	}
	const badRequest = "request id and absolute project directory required"
	wantMessage(t, request(t, c, Frame{Type: TypeListSessions, ID: "relative", CWD: "project"}), "relative", CodeInvalidFrame, badRequest)
	wantMessage(t, request(t, c, Frame{Type: TypeListSessions, ID: "correlated", RequestID: "x", CWD: h.cwd}), "correlated", CodeInvalidFrame, badRequest)
	wantMessage(t, request(t, c, Frame{Type: TypeListSessions, CWD: h.cwd}), "", CodeInvalidFrame, badRequest)
	wantMessage(t, request(t, c, Frame{Type: TypeListSessions, ID: "node", CWD: h.cwd, Node: "n64"}), "node", CodeNotFound,
		"node not found")
	wantMessage(t, p.request(Frame{Type: TypeListSessions, ID: "node", CWD: h.cwd, Node: "n64"}), "node", CodeInvalidFrame,
		"a node lists saved sessions only for itself")
	wantMessage(t, p.request(Frame{Type: TypeListSessions, ID: "relative", CWD: "project"}), "relative", CodeInvalidFrame, badRequest)

	plain := startCoordinator(t, nil, launchTimeout)
	pc, _ := plain.client()
	wantMessage(t, request(t, pc, Frame{Type: TypeListSessions, ID: "none", CWD: plain.cwd}), "none", CodeUnavailable,
		"saved session listing is unavailable")
}

func TestListSessionsLimitsConcurrentLookups(t *testing.T) {
	entered := make(chan struct{}, maxDirectoryReads)
	release := make(chan struct{})
	h := startCoordinator(t, nil, launchTimeout, WithSessionList(func(ctx context.Context, _ string) ([]SessionSummary, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, nil
	}))
	waiting := make([]*Link, maxDirectoryReads)
	for i := range waiting {
		waiting[i], _ = h.client()
		mustSend(t, waiting[i], Frame{Type: TypeListSessions, ID: "slow", CWD: h.cwd})
		select {
		case <-entered:
		case <-time.After(testTimeout):
			t.Fatalf("lookup %d didn't start", i)
		}
	}
	other, _ := h.client()
	wantMessage(t, request(t, other, Frame{Type: TypeListSessions, ID: "over", CWD: h.cwd}), "over", CodeLimitExceeded,
		"too many saved session lookups")

	close(release)
	for i, l := range waiting {
		if got := readFrame(t, l); got.ID != "slow" || got.Error != nil {
			t.Fatalf("lookup %d = %+v (error %v)", i, got, got.Error)
		}
	}
}

func TestPeerSessionListingKeepsItsLinkServed(t *testing.T) {
	sessions := []SessionSummary{{ID: "b", Name: "Fix the picker", LastModified: "2026-12-02T00:00:00Z", MessageCount: 4}}
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	h := startCoordinator(t, nil, launchTimeout, withNode(Node{NodeID: "node"}), WithSessionList(func(ctx context.Context, _ string) ([]SessionSummary, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return sessions, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}))
	p := dialPeer(t, h)
	list := Frame{Type: TypeListSessions, ID: "list", CWD: h.cwd}
	p.send(list)
	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("listing didn't start")
	}

	if got := p.request(Frame{Type: TypeListNodes, ID: "nodes"}); got.ID != "nodes" || got.Error != nil || len(got.Nodes) != 1 {
		t.Fatalf("list_nodes during a listing = %+v (error %v)", got, got.Error)
	}
	wantMessage(t, p.request(list), "list", CodeDuplicateID, "request id already in flight")

	close(release)
	if got := p.next(); got.ID != "list" || got.Error != nil || !reflect.DeepEqual(got.Sessions, sessions) {
		t.Fatalf("list = %+v (error %v), want %+v", got.Sessions, got.Error, sessions)
	}
	if got := p.request(list); got.ID != "list" || got.Error != nil || !reflect.DeepEqual(got.Sessions, sessions) {
		t.Fatalf("list again = %+v (error %v), want %+v", got.Sessions, got.Error, sessions)
	}
}

func TestSessionsReplyFitsOneFrame(t *testing.T) {
	sessions := make([]SessionSummary, MaxListedSessions)
	for i := range sessions {
		sessions[i] = SessionSummary{ID: fmt.Sprint(i), CWD: "/" + strings.Repeat("d", maxTextBytes-1)}
	}
	reply := sessionsReply("list", sessions)
	if _, err := encodeFrame(reply); err != nil {
		t.Fatalf("encode reply of %d sessions: %v", len(reply.Sessions), err)
	}
	if len(reply.Sessions) == 0 || reply.Sessions[0].ID != "0" {
		t.Fatalf("reply kept %d sessions, want the newest that fit", len(reply.Sessions))
	}
}
