//go:build unix

package coord

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

func TestListSessionsForAMissingDirectory(t *testing.T) {
	dirs := make(chan string, 2)
	h := startCoordinator(t, nil, launchTimeout, WithSessionList(func(_ context.Context, cwd string) ([]SessionSummary, error) {
		dirs <- cwd
		return nil, nil
	}))
	missing := filepath.Join(t.TempDir(), "x", "app")
	c, _ := h.client()
	p := dialPeer(t, h)
	for name, ask := range map[string]func(Frame) Frame{
		"client": func(f Frame) Frame { return request(t, c, f) },
		"peer":   p.request,
	} {
		got := ask(Frame{Type: TypeListSessions, ID: "list-" + name, CWD: missing + "/"})
		if got.Type != TypeResponse || got.ID != "list-"+name || got.Error != nil || len(got.Sessions) != 0 {
			t.Fatalf("%s list = %+v (error %v), want no sessions and no error", name, got.Sessions, got.Error)
		}
		select {
		case dir := <-dirs:
			if dir != missing {
				t.Fatalf("%s: lister got %q, want %q", name, dir, missing)
			}
		default:
			t.Fatalf("%s: lister wasn't called", name)
		}
	}
}

func TestListSessionsRefusesAnUnusableDirectory(t *testing.T) {
	h := startCoordinator(t, nil, launchTimeout, WithSessionList(func(_ context.Context, cwd string) ([]SessionSummary, error) {
		t.Errorf("lister called for %s", cwd)
		return nil, nil
	}))
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := h.client()
	for id, dir := range map[string]string{"file": file, "under-a-file": filepath.Join(file, "app")} {
		wantError(t, request(t, c, Frame{Type: TypeListSessions, ID: id, CWD: dir}), id, CodeUnavailable)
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

func shortenGather(t *testing.T, d time.Duration) {
	t.Helper()
	timeout := sessionGatherTimeout
	sessionGatherTimeout = d
	t.Cleanup(func() { sessionGatherTimeout = timeout })
}

// gatherRig is an origin that lists its own saved sessions, linked to n64,
// whose welcome lists node_sessions, pi, which predates it, mute, which
// never answers a listing, and down, which is unreachable.
type gatherRig struct {
	r             *nodeRig
	n64, pi, mute *scriptLink
	c             *Link
	origin        *coordinator
}

func gatherNodes(t *testing.T, local []SessionSummary) *gatherRig {
	t.Helper()
	nodes := map[string]*scriptNode{
		"n64":  newScriptNode("n64", TypeListNodes, TypeWatchInstances, OperationNodeSessions),
		"pi":   newScriptNode("pi", TypeListNodes, TypeWatchInstances),
		"mute": newScriptNode("mute", TypeListNodes, TypeWatchInstances, OperationNodeSessions),
	}
	dial := func(ctx context.Context, p Peer) (net.Conn, error) {
		n := nodes[p.Name]
		if n == nil {
			return nil, &PeerDialError{State: NodeUnreachable, Err: errors.New("SSH couldn't reach the node")}
		}
		return pipeDialer(n.serve)(ctx, p)
	}
	coordinators := make(chan *coordinator, 1)
	r := newNodeRig(t, dial,
		WithSessionList(func(context.Context, string) ([]SessionSummary, error) { return slices.Clone(local), nil }),
		WithSessionCopy(fakeCopy(make(chan *copyCall, 1))),
		func(co *coordinator) { coordinators <- co })
	r.config.mu.Lock()
	r.config.peers = append(r.config.peers, Peer{Name: "pi", Destination: "pi.local"}, Peer{Name: "mute", Destination: "mute.local"}, Peer{Name: "down", Destination: "down.local"})
	r.config.mu.Unlock()
	g := &gatherRig{r: r, origin: <-coordinators}
	g.n64, g.pi, g.mute = nodes["n64"].next(t), nodes["pi"].next(t), nodes["mute"].next(t)
	for name, s := range map[string]*scriptLink{"n64": g.n64, "pi": g.pi, "mute": g.mute} {
		s.list(t)
		awaitNodeListed(t, g.origin, name)
	}
	g.c = r.client(OperationInstanceNodes)
	return g
}

func (g *gatherRig) listAll(id string) Frame {
	return Frame{Type: TypeListSessions, ID: id, CWD: g.r.origin.cwd, AllNodes: true}
}

// answer answers the next list_sessions s's node got with sessions.
func answer(t *testing.T, s *scriptLink, sessions ...SessionSummary) Frame {
	t.Helper()
	ask := s.expect(t, TypeListSessions)
	mustSend(t, s.link, Frame{Type: TypeResponse, ID: ask.ID, Sessions: sessions})
	return ask
}

// awaitGatherGone polls until no client of co has a request pending and no
// route has one in flight.
func awaitGatherGone(t *testing.T, co *coordinator) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		var held int
		for _, c := range co.clients {
			held += len(c.pending)
		}
		for _, r := range co.nodeRoutes {
			held += len(r.requests)
		}
		co.mu.Unlock()
		if held == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests still pending or in flight", held)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestListAllSessionsMergesEveryNode(t *testing.T) {
	shortenGather(t, 300*time.Millisecond)
	g := gatherNodes(t, []SessionSummary{
		{ID: "l-old", LastModified: "2026-12-01T00:00:00Z"},
		{ID: "l-new", LastModified: "2026-12-04T00:00:00Z", ParentID: "n-1", ParentNode: "n64", Node: "bogus"},
	})
	mustSend(t, g.c, g.listAll("all"))
	ask := answer(t, g.n64, SessionSummary{ID: "n-1", LastModified: "2026-12-03T00:00:00Z", ParentNode: LocalNodeName})
	if ask.CWD != g.r.origin.cwd || !ask.AllNodes || ask.Node != "" {
		t.Fatalf("n64 asked %+v, want all_nodes in %s", ask, g.r.origin.cwd)
	}
	if ask := answer(t, g.pi, SessionSummary{ID: "p-1", LastModified: "2026-12-02T00:00:00Z"}); ask.AllNodes {
		t.Fatalf("pi asked %+v, want no all_nodes for a node without node_sessions", ask)
	}
	g.mute.expect(t, TypeListSessions)

	got := readFrame(t, g.c)
	if got.ID != "all" || got.Error != nil {
		t.Fatalf("reply = %+v (error %v)", got, got.Error)
	}
	want := []SessionSummary{
		{ID: "l-new", LastModified: "2026-12-04T00:00:00Z", ParentID: "n-1", ParentNode: "n64", Node: LocalNodeName},
		{ID: "n-1", LastModified: "2026-12-03T00:00:00Z", ParentNode: LocalNodeName, Node: "n64"},
		{ID: "p-1", LastModified: "2026-12-02T00:00:00Z", Node: "pi"},
		{ID: "l-old", LastModified: "2026-12-01T00:00:00Z", Node: LocalNodeName},
	}
	if !reflect.DeepEqual(got.Sessions, want) {
		t.Fatalf("sessions = %+v, want %+v", got.Sessions, want)
	}
	sources := []SessionSource{
		{Node: LocalNodeName},
		{Node: "down", Error: &Error{Code: CodeUnavailable, Message: "node down is unreachable"}},
		{Node: "mute", Error: &Error{Code: CodeUnavailable, Message: "mute didn't answer in time"}},
		{Node: "n64"},
		{Node: "pi"},
	}
	if !reflect.DeepEqual(got.SessionSources, sources) {
		t.Fatalf("sources = %+v, want %+v", got.SessionSources, sources)
	}
	awaitGatherGone(t, g.origin)
}

func TestListAllSessionsWithoutTheProjectHere(t *testing.T) {
	shortenGather(t, 300*time.Millisecond)
	g := gatherNodes(t, nil)
	missing := filepath.Join(t.TempDir(), "x", "app")
	mustSend(t, g.c, Frame{Type: TypeListSessions, ID: "all", CWD: missing, AllNodes: true})
	if ask := answer(t, g.n64, SessionSummary{ID: "n-1"}); ask.CWD != missing {
		t.Fatalf("n64 asked %+v, want %s", ask, missing)
	}
	answer(t, g.pi)
	g.mute.expect(t, TypeListSessions)
	got := readFrame(t, g.c)
	if got.Error != nil || len(got.SessionSources) != 5 || !reflect.DeepEqual(got.SessionSources[0], SessionSource{Node: LocalNodeName}) {
		t.Fatalf("reply = %+v (sources %+v, error %v), want this machine's source without an error", got, got.SessionSources, got.Error)
	}
	if want := []SessionSummary{{ID: "n-1", Node: "n64"}}; !reflect.DeepEqual(got.Sessions, want) {
		t.Fatalf("sessions = %+v, want %+v", got.Sessions, want)
	}
}

func TestListAllSessionsReportsNodeRefusals(t *testing.T) {
	shortenGather(t, 300*time.Millisecond)
	g := gatherNodes(t, nil)
	mustSend(t, g.c, g.listAll("all"))
	ask := g.n64.expect(t, TypeListSessions)
	mustSend(t, g.n64.link, Frame{Type: TypeResponse, ID: ask.ID, Error: &Error{Code: CodeUnavailable, Message: "index unreadable"}})
	answer(t, g.pi)
	g.mute.expect(t, TypeListSessions)
	got := readFrame(t, g.c)
	if len(got.SessionSources) != 5 || !reflect.DeepEqual(got.SessionSources[3], SessionSource{Node: "n64", Error: &Error{Code: CodeUnavailable, Message: "index unreadable"}}) {
		t.Fatalf("sources = %+v, want n64's refusal", got.SessionSources)
	}
}

func TestListAllSessionsClientLeavingLeaksNothing(t *testing.T) {
	// The gather timer can't fire while the test waits, so only the client
	// leaving can end the gather.
	shortenGather(t, time.Minute)
	g := gatherNodes(t, nil)
	leaving := g.r.client(OperationInstanceNodes)
	mustSend(t, leaving, g.listAll("all"))
	ask := g.n64.expect(t, TypeListSessions)
	g.pi.expect(t, TypeListSessions)
	g.mute.expect(t, TypeListSessions)
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	awaitGatherGone(t, g.origin)
	mustSend(t, g.n64.link, Frame{Type: TypeResponse, ID: ask.ID, Sessions: []SessionSummary{{ID: "late"}}})

	mustSend(t, g.c, g.listAll("again"))
	answer(t, g.n64, SessionSummary{ID: "n-1"})
	answer(t, g.pi)
	answer(t, g.mute)
	got := readFrame(t, g.c)
	if got.ID != "again" || got.Error != nil || len(got.Sessions) != 1 || got.Sessions[0].ID != "n-1" {
		t.Fatalf("listing after a client left = %+v (error %v)", got, got.Error)
	}
	awaitGatherGone(t, g.origin)
}

func TestListAllSessionsFitsOneFrame(t *testing.T) {
	shortenGather(t, 300*time.Millisecond)
	local := make([]SessionSummary, MaxListedSessions)
	for i := range local {
		local[i] = SessionSummary{ID: fmt.Sprint(i), LastModified: fmt.Sprintf("2026-11-01T00:%02d:%02dZ", i/60, i%60), CWD: "/" + strings.Repeat("d", maxTextBytes-1)}
	}
	g := gatherNodes(t, local)
	mustSend(t, g.c, g.listAll("all"))
	answer(t, g.n64, SessionSummary{ID: "newest", LastModified: "2026-12-01T00:00:00Z"})
	answer(t, g.pi)
	g.mute.expect(t, TypeListSessions)
	got := readFrame(t, g.c)
	if got.Error != nil || len(got.Sessions) == 0 || len(got.Sessions) >= MaxListedSessions || got.Sessions[0].ID != "newest" || len(got.SessionSources) != 5 {
		t.Fatalf("reply = %d sessions starting %+v with %d sources (error %v), want the newest that fit", len(got.Sessions), got.Sessions, len(got.SessionSources), got.Error)
	}
}

func TestPlainSessionListsCarryNoNodes(t *testing.T) {
	local := []SessionSummary{{ID: "l-1", ParentNode: "n64", Node: "bogus"}}
	g := gatherNodes(t, local)
	if got := request(t, g.c, Frame{Type: TypeListSessions, ID: "plain", CWD: g.r.origin.cwd}); got.Error != nil || !reflect.DeepEqual(got.Sessions, []SessionSummary{{ID: "l-1"}}) {
		t.Fatalf("plain list = %+v (error %v), want l-1 without nodes", got.Sessions, got.Error)
	}

	mustSend(t, g.c, Frame{Type: TypeListSessions, ID: "on-node", CWD: g.r.origin.cwd, Node: "n64"})
	if ask := answer(t, g.n64, SessionSummary{ID: "n-1", ParentNode: LocalNodeName, Node: "n64"}); ask.AllNodes {
		t.Fatalf("n64 asked %+v, want no all_nodes", ask)
	}
	if got := readFrame(t, g.c); got.Error != nil || !reflect.DeepEqual(got.Sessions, []SessionSummary{{ID: "n-1"}}) {
		t.Fatalf("list on n64 = %+v (error %v), want n-1 without nodes", got.Sessions, got.Error)
	}

	p := dialPeer(t, g.r.origin)
	if got := p.request(Frame{Type: TypeListSessions, ID: "peer", CWD: g.r.origin.cwd}); got.Error != nil || !reflect.DeepEqual(got.Sessions, []SessionSummary{{ID: "l-1"}}) {
		t.Fatalf("peer list = %+v (error %v), want l-1 without nodes", got.Sessions, got.Error)
	}
	got := p.request(Frame{Type: TypeListSessions, ID: "peer-all", CWD: g.r.origin.cwd, AllNodes: true})
	if got.Error != nil || !reflect.DeepEqual(got.Sessions, []SessionSummary{{ID: "l-1", ParentNode: "n64"}}) || got.SessionSources != nil {
		t.Fatalf("peer all_nodes list = %+v (sources %+v, error %v), want only this machine's with parent_node", got.Sessions, got.SessionSources, got.Error)
	}

	plain := g.r.client()
	wantMessage(t, request(t, plain, g.listAll("all")), "all", CodeInvalidFrame, "all_nodes is only for a client that sees other nodes")
}

func TestNodeSessionsWelcome(t *testing.T) {
	copies := WithSessionCopy(fakeCopy(make(chan *copyCall, 1)))
	nodes := WithPeers(staticPeers(Peer{Name: "n64"}), func(ctx context.Context, _ Peer) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	for name, tc := range map[string]struct {
		opts []RecoverableOption
		ops  []string
		want bool
	}{
		"everything configured": {opts: []RecoverableOption{nodes, WithSessionList(noSessions), copies}, ops: []string{OperationInstanceNodes}, want: true},
		"without the opt-in":    {opts: []RecoverableOption{nodes, WithSessionList(noSessions), copies}},
		"without a copy":        {opts: []RecoverableOption{nodes, WithSessionList(noSessions)}, ops: []string{OperationInstanceNodes}},
		"without a list":        {opts: []RecoverableOption{nodes, copies}, ops: []string{OperationInstanceNodes}},
		"without nodes":         {opts: []RecoverableOption{WithSessionList(noSessions), copies}, ops: []string{OperationInstanceNodes}},
	} {
		t.Run(name, func(t *testing.T) {
			h := startCoordinator(t, nil, launchTimeout, tc.opts...)
			h.client()
			link, welcome, err := Dial(t.Context(), h.path, Frame{Role: RoleClient, Operations: tc.ops})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = link.Close() })
			if got := slices.Contains(welcome.Operations, OperationNodeSessions); got != tc.want {
				t.Fatalf("welcome operations = %q, want %s: %t", welcome.Operations, OperationNodeSessions, tc.want)
			}
		})
	}
}

// copyHere is an origin with the fake session copy, linked to n64, whose
// instance busy works in session.
func copyHere(t *testing.T, session string) (*nodeRig, chan *copyCall, *Link, *coordinator) {
	t.Helper()
	copies := make(chan *copyCall, 4)
	coordinators := make(chan *coordinator, 1)
	n := newScriptNode("first", TypeListNodes, TypeWatchInstances)
	r := newNodeRig(t, pipeDialer(n.serve), WithSessionCopy(fakeCopy(copies)), WithSessionList(noSessions), func(co *coordinator) { coordinators <- co })
	n.next(t).list(t, Instance{ID: "busy", SessionID: session, CWD: "/elsewhere", LinkState: LinkConnected})
	origin := <-coordinators
	awaitNodeListed(t, origin, "n64")
	return r, copies, r.client(OperationInstanceNodes), origin
}

func TestStartHereCopiesFromANode(t *testing.T) {
	session := uuid.NewString()
	r, copies, c, origin := copyHere(t, session)
	launchID := newLaunchID()
	f := Frame{Type: TypeStartInstance, ID: "here", RequestID: launchID, CWD: r.origin.cwd, SessionID: session, SessionNode: "n64", Name: "picked"}
	mustSend(t, c, f)
	call := nextCopy(t, copies)
	if call.req.From == nil || *call.req.From != n64Peer || call.req.To != nil || call.req.SessionID != session || call.req.CWD != r.origin.cwd {
		t.Fatalf("copy request = %+v (from %+v), want %s from n64 to this machine in %s", call.req, call.req.From, session, r.origin.cwd)
	}
	noneWithin(t, r.origin.workers, "launch before the copy ended")
	copyID := uuid.NewString()
	call.finish(SessionCopied{Session: copyID, Bytes: 7}, nil)

	w := r.origin.nextWorker()
	if w.req.SessionID != copyID || w.req.LaunchRequestID != launchID || w.req.Name != "picked" || w.req.Linked {
		t.Fatalf("launch = %+v, want a resume of %s under %s", w.req, copyID, launchID)
	}
	got := readFrame(t, c)
	if got.ID != "here" || got.Error != nil || got.RequestID != launchID || got.Instance == nil || got.Instance.SessionID != copyID || got.Instance.Node != "" {
		t.Fatalf("start = %+v (error %v), want the copy resumed here", got, got.Error)
	}
	wantPull(t, got, SessionPull{From: "n64", Session: session, Copy: copyID, Running: true, Bytes: 7})
	// The launch releases its ID just after it replies.
	awaitNothingHeld(t, origin)

	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "fails", RequestID: newLaunchID(), CWD: r.origin.cwd, SessionID: session, SessionNode: "n64"})
	nextCopy(t, copies).finish(SessionCopied{}, errors.New("node disk full"))
	got = readFrame(t, c)
	wantMessage(t, got, "fails", CodeCopyFailed, "node disk full")
	if got.Pull != nil {
		t.Fatalf("failed copy reported %+v", got.Pull)
	}
	noneWithin(t, r.origin.workers, "launch after a failed copy")
	awaitNothingHeld(t, origin)
}

func TestStartHereRetryOfALaunchedStartReportsTheCopy(t *testing.T) {
	session := uuid.NewString()
	r, copies, c, origin := copyHere(t, session)
	launchID := newLaunchID()
	f := Frame{Type: TypeStartInstance, ID: "here", RequestID: launchID, CWD: r.origin.cwd, SessionID: session, SessionNode: "n64"}
	mustSend(t, c, f)
	copyID := uuid.NewString()
	nextCopy(t, copies).finish(SessionCopied{Session: copyID, Bytes: 7}, nil)
	r.origin.nextWorker()
	if got := readFrame(t, c); got.Error != nil || got.Instance == nil || got.Instance.SessionID != copyID {
		t.Fatalf("start = %+v (error %v), want the copy resumed here", got, got.Error)
	}
	awaitNothingHeld(t, origin)

	f.ID = "retry"
	got := request(t, c, f)
	if got.ID != "retry" || got.Error != nil || got.RequestID != launchID || got.Instance == nil || got.Instance.SessionID != copyID {
		t.Fatalf("retry = %+v (error %v), want the worker resuming %s", got, got.Error, copyID)
	}
	wantPull(t, got, SessionPull{From: "n64", Session: session, Copy: copyID, Running: true, Bytes: 7})

	other := f
	other.ID, other.SessionNode = "other-source", "pi"
	wantMessage(t, request(t, c, other), "other-source", CodeInvalidFrame,
		"this launch request ID was already used for a start of another saved session; start again as a new request")
	elsewhere := f
	elsewhere.ID, elsewhere.CWD = "other-directory", t.TempDir()
	wantMessage(t, request(t, c, elsewhere), "other-directory", CodeInvalidFrame, launchIDReused().Message)
	noCopies(t, copies)
	noneWithin(t, r.origin.workers, "launch for a retry of a launched start")
}

// awaitWorkerSession returns once co's worker id works in session.
func awaitWorkerSession(t *testing.T, co *coordinator, id, session string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		co.mu.Lock()
		w := co.workers[id]
		switched := w != nil && w.instance.SessionID == session
		co.mu.Unlock()
		if switched {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker %s never worked in session %s", id, session)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStartHereRetryAfterTheWorkerSwitchedSessions(t *testing.T) {
	session := uuid.NewString()
	r, copies, c, origin := copyHere(t, session)
	launchID, copyID := newLaunchID(), uuid.NewString()
	f := Frame{Type: TypeStartInstance, ID: "here", RequestID: launchID, CWD: r.origin.cwd, SessionID: session, SessionNode: "n64"}
	mustSend(t, c, f)
	nextCopy(t, copies).finish(SessionCopied{Session: copyID, Bytes: 7}, nil)
	w := r.origin.nextWorker()
	if got := readFrame(t, c); got.Error != nil || got.Instance == nil || got.Instance.SessionID != copyID {
		t.Fatalf("start = %+v (error %v), want the copy resumed here", got, got.Error)
	}
	awaitNothingHeld(t, origin)
	switched := uuid.NewString()
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "switch", Instance: &Instance{ID: w.req.InstanceID, SessionID: switched}})
	awaitWorkerSession(t, origin, w.req.InstanceID, switched)

	pull := SessionPull{From: "n64", Session: session, Copy: copyID, Running: true, Bytes: 7}
	f.ID = "retry"
	resume := Frame{Type: TypeStartInstance, ID: "resume", RequestID: launchID, CWD: r.origin.cwd, SessionID: copyID}
	for _, start := range []Frame{f, resume} {
		got := request(t, c, start)
		wantMessage(t, got, start.ID, CodeOutcomeUnknown, copyReplaced().Message)
		wantPull(t, got, pull)
	}
	noCopies(t, copies)
	noneWithin(t, r.origin.workers, "launch for a retry of a launched start")
}

func TestStartHereRetryOfALaunchedStartWithoutItsCopy(t *testing.T) {
	session := uuid.NewString()
	r, copies, c, _ := copyHere(t, session)
	launchID := newLaunchID()
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "plain", RequestID: launchID, CWD: r.origin.cwd})
	r.origin.nextWorker()
	if got := readFrame(t, c); got.Error != nil || got.Instance == nil {
		t.Fatalf("start = %+v (error %v), want an instance", got, got.Error)
	}

	got := request(t, c, Frame{Type: TypeStartInstance, ID: "retry", RequestID: launchID, CWD: r.origin.cwd, SessionID: session, SessionNode: "n64"})
	wantMessage(t, got, "retry", CodeOutcomeUnknown, copyForgotten().Message)
	if got.Pull != nil {
		t.Fatalf("retry without a recorded copy reported %+v", got.Pull)
	}
	noCopies(t, copies)
	noneWithin(t, r.origin.workers, "launch for a copy this machine doesn't know")
}

func TestStartHereRetryAfterTheClientLeftResumesTheCopy(t *testing.T) {
	session, copyID := uuid.NewString(), uuid.NewString()
	r, copies, c, origin := copyHere(t, session)
	leaving := r.client(OperationInstanceNodes)
	launchID := newLaunchID()
	f := Frame{Type: TypeStartInstance, ID: "here", RequestID: launchID, CWD: r.origin.cwd, SessionID: session, SessionNode: "n64"}
	mustSend(t, leaving, f)
	call := nextCopy(t, copies)
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	awaitDropped(t, origin, "here")
	if err := call.ctx.Err(); err != nil {
		t.Fatalf("copy ended when its client left: %v", err)
	}
	call.finish(SessionCopied{Session: copyID, Bytes: 4}, nil)
	awaitNothingHeld(t, origin)
	noneWithin(t, r.origin.workers, "launch for a departed client")

	f.ID = "retry"
	mustSend(t, c, f)
	w := r.origin.nextWorker()
	if w.req.SessionID != copyID || w.req.LaunchRequestID != launchID {
		t.Fatalf("launch = %+v, want a resume of %s under %s", w.req, copyID, launchID)
	}
	got := readFrame(t, c)
	if got.ID != "retry" || got.Error != nil || got.Instance == nil || got.Instance.SessionID != copyID {
		t.Fatalf("retry = %+v (error %v), want the copy resumed here", got, got.Error)
	}
	wantPull(t, got, SessionPull{From: "n64", Session: session, Copy: copyID, Running: true, Bytes: 4})
	noCopies(t, copies)
}

func TestCopyContextOutlivesItsClient(t *testing.T) {
	coCtx, stop := context.WithCancel(t.Context())
	defer stop()
	clientCtx, leave := context.WithCancel(coCtx)
	co := &coordinator{ctx: coCtx}
	ctx, cancel := co.copyContext(&client{ctx: clientCtx})
	defer cancel()
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("copy context has no deadline")
	}
	leave()
	if err := ctx.Err(); err != nil {
		t.Fatalf("copy context ended with its client: %v", err)
	}
	stop()
	waitContextDone(t, ctx, "copy context after the coordinator stopped")
}

func TestStartHereRefusals(t *testing.T) {
	session := uuid.NewString()
	r, copies, c, _ := copyHere(t, session)
	start := func(id, from string) Frame {
		return Frame{Type: TypeStartInstance, ID: id, RequestID: newLaunchID(), CWD: r.origin.cwd, SessionID: session, SessionNode: from}
	}
	wantMessage(t, request(t, c, start("local", LocalNodeName)), "local", CodeInvalidFrame, "the saved session is already on local; resume it without session_node")
	wantMessage(t, request(t, c, start("elsewhere", "elsewhere")), "elsewhere", CodeNotFound, "node not found")
	wantMessage(t, request(t, r.client(), start("plain", "n64")), "plain", CodeNotFound, "node not found")
	unclean := start("unclean", "n64")
	unclean.CWD += "/../" + filepath.Base(r.origin.cwd)
	wantMessage(t, request(t, c, unclean), "unclean", CodeInvalidFrame, "clean absolute project directory required")
	noCopies(t, copies)
}

func TestStartHereUnderACopysLaunchID(t *testing.T) {
	session := uuid.NewString()
	r, copies, c, origin := copyHere(t, session)
	leaving := r.client(OperationInstanceNodes)
	launchID, copyID := newLaunchID(), uuid.NewString()
	mustSend(t, leaving, Frame{Type: TypeStartInstance, ID: "here", RequestID: launchID, CWD: r.origin.cwd, SessionID: session, SessionNode: "n64"})
	call := nextCopy(t, copies)
	if err := leaving.Close(); err != nil {
		t.Fatal(err)
	}
	awaitDropped(t, origin, "here")
	call.finish(SessionCopied{Session: copyID, Bytes: 3}, nil)
	awaitNothingHeld(t, origin)
	noneWithin(t, r.origin.workers, "launch for a departed client")

	for _, f := range []Frame{
		{Type: TypeStartInstance, ID: "fresh", RequestID: launchID, CWD: r.origin.cwd},
		{Type: TypeStartInstance, ID: "other-session", RequestID: launchID, CWD: r.origin.cwd, SessionID: uuid.NewString()},
		{Type: TypeStartInstance, ID: "copy-elsewhere", RequestID: launchID, CWD: t.TempDir(), SessionID: copyID},
	} {
		wantMessage(t, request(t, c, f), f.ID, CodeInvalidFrame, launchIDReused().Message)
	}
	noneWithin(t, r.origin.workers, "launch under a copy's launch ID")

	// The client continuing after the copy resumes it under the launch ID.
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "resume", RequestID: launchID, CWD: r.origin.cwd, SessionID: copyID})
	w := r.origin.nextWorker()
	if w.req.SessionID != copyID || w.req.LaunchRequestID != launchID {
		t.Fatalf("launch = %+v, want a resume of %s under %s", w.req, copyID, launchID)
	}
	got := readFrame(t, c)
	if got.ID != "resume" || got.Error != nil || got.Instance == nil || got.Instance.SessionID != copyID {
		t.Fatalf("resume = %+v (error %v), want the copy resumed here", got, got.Error)
	}
	wantPull(t, got, SessionPull{From: "n64", Session: session, Copy: copyID, Running: true, Bytes: 3})
	noCopies(t, copies)
}

func TestSessionCopyResolvesThisMachinesDirectory(t *testing.T) {
	cr := copyableNode(t, nil, nil, func(co *coordinator) {
		co.resolveDir = func(dir string) (string, error) {
			if dir == "/work/a" {
				return "/real/work/a", nil
			}
			return "", errors.New("project directory must be a directory")
		}
	})
	session := uuid.NewString()
	mustSend(t, cr.c, copyStart("to-n64", newLaunchID(), session, LocalNodeName))
	call := nextCopy(t, cr.copies)
	if call.req.CWD != "/work/a" || call.req.LocalCWD != "/real/work/a" {
		t.Fatalf("copy request = %+v, want /work/a for n64 and /real/work/a here", call.req)
	}
	call.finish(SessionCopied{}, errors.New("disk full"))
	wantMessage(t, readFrame(t, cr.c), "to-n64", CodeCopyFailed, "disk full")
	wantNoCopyHeld(t, cr.origin)

	mustSend(t, cr.c, copyStart("between-nodes", newLaunchID(), session, "pi"))
	call = nextCopy(t, cr.copies)
	if call.req.CWD != "/work/a" || call.req.LocalCWD != "" {
		t.Fatalf("copy request = %+v, want /work/a and no directory here", call.req)
	}
	call.finish(SessionCopied{}, errors.New("disk full"))
	wantMessage(t, readFrame(t, cr.c), "between-nodes", CodeCopyFailed, "disk full")
	wantNoCopyHeld(t, cr.origin)

	unusable := copyStart("unusable", newLaunchID(), session, LocalNodeName)
	unusable.CWD = "/work/file"
	mustSend(t, cr.c, unusable)
	wantMessage(t, readFrame(t, cr.c), "unusable", CodeCopyFailed, "project directory must be a directory")
	noCopies(t, cr.copies)
	noCalls(t, cr.syncs)
	wantNoCopyHeld(t, cr.origin)
}

func TestSessionCopyKeepsAMissingDirectory(t *testing.T) {
	cr := copyableNode(t, nil, nil)
	missing := filepath.Join(t.TempDir(), "x", "app")
	f := copyStart("start", newLaunchID(), uuid.NewString(), LocalNodeName)
	f.CWD = missing
	mustSend(t, cr.c, f)
	call := nextCopy(t, cr.copies)
	if call.req.CWD != missing || call.req.LocalCWD != missing {
		t.Fatalf("copy request = %+v, want %s at both ends", call.req, missing)
	}
	call.finish(SessionCopied{}, errors.New("disk full"))
	wantMessage(t, readFrame(t, cr.c), "start", CodeCopyFailed, "disk full")
	wantNoCopyHeld(t, cr.origin)
}
