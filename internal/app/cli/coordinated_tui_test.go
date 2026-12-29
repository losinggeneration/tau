package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
	"github.com/losinggeneration/tau/sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/losinggeneration/tau/agent/artifacts"
	"github.com/losinggeneration/tau/internal/app/tui"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"
)

func TestFindInteractiveCoordinator(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "socket")
	c, err := findInteractiveCoordinator(t.Context(), path)
	if c != nil || err != nil {
		t.Fatalf("missing socket: client=%v err=%v", c, err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	peerDone := make(chan error, 1)
	go func() {
		conn, err := l.Accept()
		if err == nil {
			// A running but incompatible daemon must not trigger fallback.
			err = conn.Close()
		}
		peerDone <- err
	}()
	c, err = findInteractiveCoordinator(t.Context(), path)
	if c != nil || err == nil {
		t.Errorf("incompatible listener: client=%v err=%v", c, err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-peerDone; err != nil {
		t.Fatal(err)
	}
	c, err = findInteractiveCoordinator(t.Context(), path)
	if c != nil || err != nil {
		t.Fatalf("stale socket: client=%v err=%v", c, err)
	}
}

func TestStandaloneAliases(t *testing.T) {
	for _, flag := range []string{"--standalone", "-so"} {
		t.Run(flag, func(t *testing.T) {
			var reached bool
			cmd := newRootCommand()
			cmd.Action = func(_ context.Context, cmd *cli.Command) error {
				reached = true
				if !cmd.Bool("standalone") || len(cmd.StringSlice("message")) != 1 || cmd.StringSlice("message")[0] != "test prompt" {
					t.Errorf("standalone=%t message=%q", cmd.Bool("standalone"), cmd.StringSlice("message"))
				}
				return nil
			}
			if err := cmd.Run(t.Context(), []string{"tau", flag, "--message", "test prompt"}); err != nil || !reached {
				t.Fatalf("parse: reached=%t err=%v", reached, err)
			}
		})
	}
}

func TestCoordinatedStartupAction(t *testing.T) {
	cmd := newRootCommand()
	if action, arg := coordinatedStartupAction(cmd, false); action != "" || arg != "" {
		t.Fatalf("bare client: %q %q", action, arg)
	}
	if action, arg := coordinatedStartupAction(cmd, true); action != "new" || arg != "" {
		t.Fatalf("startup prompt: %q %q", action, arg)
	}
	if err := cmd.Set("resume", "saved"); err != nil {
		t.Fatal(err)
	}
	if action, arg := coordinatedStartupAction(cmd, true); action != "resume" || arg != "saved" {
		t.Fatalf("explicit resume: %q %q", action, arg)
	}
}

func TestCoordinatedStartupFlagsOffline(t *testing.T) {
	t.Setenv("TAU_OFFLINE", "1")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "environment only"},
		{name: "explicit disable", args: []string{"--offline=false"}, want: "--offline"},
		{name: "explicit enable", args: []string{"--offline"}, want: "--offline"},
		{name: "model override", args: []string{"--model", "example"}, want: "--models"},
		{name: "unsafe starts unsafe instances", args: []string{"--unsafe"}},
		{name: "node chooses where instances start", args: []string{"--node", "n64", "--no-sync"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newRootCommand()
			cmd.Action = func(_ context.Context, c *cli.Command) error { return coordinatedStartupFlags(c) }
			err := cmd.Run(t.Context(), append([]string{"tau"}, tc.args...))
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("error=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestCoordinatedThemesRespectProjectTrust(t *testing.T) {
	cfg := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", cfg)
	t.Setenv("TAU_THEMES_DIR", filepath.Join(cfg, "themes"))
	t.Setenv("TAU_PACKAGE_DIR", filepath.Join(cfg, "packages"))
	for _, dir := range []string{filepath.Join(cfg, "themes"), filepath.Join(cwd, ".tau", "themes")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	raw := string(artifacts.BuiltinThemes()[0].Raw)
	for name, dir := range map[string]string{"user-fixture": filepath.Join(cfg, "themes"), "project-fixture": filepath.Join(cwd, ".tau", "themes")} {
		raw := strings.Replace(raw, `"name": "dark"`, `"name": "`+name+`"`, 1)
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, policy := range []string{"never", "always"} {
		t.Run(policy, func(t *testing.T) {
			projectTrustDecisions.Delete(cwd)
			t.Cleanup(func() { projectTrustDecisions.Delete(cwd) })
			if err := os.WriteFile(filepath.Join(cfg, "settings.json"), []byte(`{"defaultProjectTrust":"`+policy+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			settings, err := coordinatedViewSettings(t.Context(), cwd)
			if err != nil {
				t.Fatal(err)
			}
			loader, err := coordinatedThemes(cwd, settings)
			if err != nil {
				t.Fatal(err)
			}
			lookup := themeLookup(loader)
			if _, ok := lookup("user-fixture"); !ok {
				t.Fatal("user theme not loaded")
			}
			if _, ok := lookup("project-fixture"); ok != (policy == "always") {
				t.Fatalf("project theme loaded=%t under %s trust", ok, policy)
			}
		})
	}
}

func TestCoordinatedResumeListsDaemonStorageWithoutAWorker(t *testing.T) {
	cfg := t.TempDir()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cwd := filepath.Join(root, "test project's directory")
	daemonDir := filepath.Join(cwd, "daemon-sessions")
	t.Setenv("TAU_SESSION_DIR", t.TempDir())
	storage, err := sessionpkg.NewStorageAt(daemonDir)
	if err != nil {
		t.Fatal(err)
	}
	header := sessionpkg.NewHeader(cwd, nil, nil, "daemon session")
	w, err := storage.Create(header)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	socketDir := t.TempDir()
	require.NoError(t, os.Chmod(socketDir, 0o700))
	path := filepath.Join(socketDir, "c.sock")
	done := make(chan error, 1)
	var starts atomic.Int32
	go func() {
		done <- coord.RunRecoverable(ctx, path, filepath.Join(cfg, "receipts"), func(context.Context, coord.LaunchRequest) error {
			starts.Add(1)
			return errors.New("unexpected launch")
		}, coord.WithSessionDirectory(func(_ context.Context, project string) (string, error) {
			if project != cwd {
				return "", fmt.Errorf("unexpected project %q", project)
			}
			return daemonDir, nil
		}), coord.WithSessionLocator(func(_ context.Context, ref, hint string) (string, string, error) {
			located, err := sessionpkg.NewStorageAt(daemonDir)
			if err != nil {
				return "", "", err
			}
			found, project, err := located.LocateSession(ref, hint)
			return found.ID, project, err
		}))
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	var c *client.CoordinatedClient
	require.Eventually(t, func() bool {
		c, err = client.NewCoordinatedClient(ctx, path)
		return err == nil
	}, time.Second, 5*time.Millisecond)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	saved, err := listSavedTUISessions(ctx, c, cwd)
	require.NoError(t, err)
	require.Len(t, saved, 1)
	require.Equal(t, header.ID, saved[0].ID)
	resolved, project, err := resolveSavedTUISession(ctx, c, cwd, header.ID[:12])
	require.NoError(t, err)
	require.Equal(t, header.ID, resolved)
	require.Equal(t, cwd, project)
	dir, err := lookupSavedSessionDir(ctx, c, path, cwd)
	require.NoError(t, err)
	savedDir := savedSessionDir{project: cwd, path: dir}

	for _, tc := range []struct {
		name, launchCWD, sessionID, prefix string
	}{
		{name: "same project", launchCWD: cwd, sessionID: header.ID, prefix: "Resume this session with: tau --resume "},
		{name: "different project", launchCWD: cfg, sessionID: header.ID, prefix: "Resume this session with: cd -- '" + root + `/test project'"'"'s directory' && tau --resume `},
		{name: "not saved", launchCWD: cwd, sessionID: sessionpkg.NewHeader(cwd, nil, nil, "").ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			require.NoError(t, printCoordinatedResumeInstructions(&out, savedDir, tc.launchCWD, sdk.NewSessionState(tc.sessionID, "", cwd)))
			if tc.prefix == "" {
				require.Empty(t, out.String())
				return
			}
			require.Contains(t, out.String(), "Session ID: "+header.ID+"\n")
			require.Contains(t, out.String(), tc.prefix+header.ID+"\n")
		})
	}
	require.Zero(t, starts.Load())
}

func TestCoordinatedResumeByIDIgnoresClientDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	project, elsewhere, sessions := filepath.Join(root, "project"), filepath.Join(root, "elsewhere"), filepath.Join(root, "sessions")
	require.NoError(t, os.Mkdir(project, 0o700))
	require.NoError(t, os.Mkdir(elsewhere, 0o700))
	t.Setenv("HOME", root)
	storage, err := sessionpkg.NewStorageAt(sessions)
	require.NoError(t, err)
	header := sessionpkg.NewHeader(project, nil, nil, "saved")
	w, err := storage.Create(header)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	sessionDirectory := func(context.Context, string) (string, error) { return sessions, nil }

	ctx, cancel := context.WithCancel(t.Context())
	socketDir := t.TempDir()
	require.NoError(t, os.Chmod(socketDir, 0o700))
	path := filepath.Join(socketDir, "c.sock")
	done := make(chan error, 1)
	go func() {
		done <- coord.RunRecoverable(ctx, path, filepath.Join(root, "receipts"), func(context.Context, coord.LaunchRequest) error {
			return errors.New("unexpected launch")
		}, coord.WithSessionDirectory(sessionDirectory), coord.WithSessionLocator(func(ctx context.Context, ref, hint string) (string, string, error) {
			return locateDaemonSession(ctx, sessionDirectory, ref, hint)
		}))
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	var c *client.CoordinatedClient
	require.Eventually(t, func() bool {
		c, err = client.NewCoordinatedClient(ctx, path)
		return err == nil
	}, time.Second, 5*time.Millisecond)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	for name, hint := range map[string]string{
		"other directory":         elsewhere,
		"directory not on daemon": filepath.Join(root, "only-on-client"),
	} {
		t.Run(name, func(t *testing.T) {
			id, got, err := resolveSavedTUISession(ctx, c, hint, header.ID[:13])
			require.NoError(t, err)
			require.Equal(t, header.ID, id)
			require.Equal(t, project, got)
		})
	}
	_, _, err = resolveSavedTUISession(ctx, c, elsewhere, "ffffffff-missing")
	require.ErrorContains(t, err, "not found")
}

func TestCoordinatedResumeHintAfterDaemonLoss(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	daemonDir := filepath.Join(root, "sessions")
	storage, err := sessionpkg.NewStorageAt(daemonDir)
	require.NoError(t, err)
	header := sessionpkg.NewHeader(root, nil, nil, "daemon session")
	w, err := storage.Create(header)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	socketDir := t.TempDir()
	require.NoError(t, os.Chmod(socketDir, 0o700))
	path := filepath.Join(socketDir, "c.sock")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- coord.RunRecoverable(ctx, path, filepath.Join(socketDir, "receipts"), func(context.Context, coord.LaunchRequest) error {
			return errors.New("unexpected launch")
		}, coord.WithSessionDirectory(func(context.Context, string) (string, error) { return daemonDir, nil }))
	}()
	var c *client.CoordinatedClient
	require.Eventually(t, func() bool {
		c, err = client.NewCoordinatedClient(ctx, path)
		return err == nil
	}, time.Second, 5*time.Millisecond)
	require.NoError(t, c.Close())

	// The picker link is already gone, as after a coordinator reconnect.
	dir, err := lookupSavedSessionDir(ctx, c, path, root)
	require.NoError(t, err)
	require.Equal(t, daemonDir, dir)
	saved := savedSessionDir{project: root, path: dir}

	cancel()
	require.NoError(t, <-done)

	var out strings.Builder
	require.NoError(t, printCoordinatedResumeInstructions(&out, saved, root, sdk.NewSessionState(header.ID, "", root)))
	require.Contains(t, out.String(), "Resume this session with: tau --resume "+header.ID+"\n")

	out.Reset()
	other := filepath.Join(root, "other")
	require.NoError(t, printCoordinatedResumeInstructions(&out, saved, root, sdk.NewSessionState(header.ID, "", other)))
	require.Empty(t, out.String(), "a directory cached for one project must not vouch for another")
}

func TestSessionInfoFromSummary(t *testing.T) {
	summary := coord.SessionSummary{
		ID: "s-1", Name: "API work", CWD: "/srv/api", Created: "2026-01-02T03:04:05Z", LastModified: "2026-01-03T03:04:05Z",
		Model: "anthropic/claude", Status: "idle", MessageCount: 4, FirstPrompt: "Fix auth", Pinned: true, PinnedAt: "2026-01-04T00:00:00Z",
		Tokens: coord.SessionTokens{Input: 10, Output: 20, CachedInput: 30}, ParentID: "s-0", Node: "n64", ParentNode: "laptop",
	}
	info := sessionInfoFromSummary(summary)
	require.Equal(t, sdk.SessionInfo{
		ID: "s-1", Name: "API work", CWD: "/srv/api", Created: "2026-01-02T03:04:05Z", LastModified: "2026-01-03T03:04:05Z",
		Model: "anthropic/claude", Status: "idle", MessageCount: 4, FirstPrompt: "Fix auth", Pinned: true, PinnedAt: "2026-01-04T00:00:00Z",
		Tokens: sessionpkg.TokenCounts{Input: 10, Output: 20, CachedInput: 30}, ParentID: new("s-0"), Node: "n64", ParentNode: "laptop",
	}, info)
	require.Empty(t, info.Filename, "the session file is on another machine")

	summary.ParentID = ""
	require.Nil(t, sessionInfoFromSummary(summary).ParentID)
}

func TestViewSessionsLabelsOtherMachines(t *testing.T) {
	all := client.AllSessions{
		Sessions: []coord.SessionSummary{
			{ID: "a", Node: coord.LocalNodeName},
			{ID: "b", Node: "n64", ParentNode: "laptop"},
			{ID: "c", Node: "build"},
		},
		Sources: []coord.SessionSource{
			{Node: coord.LocalNodeName},
			{Node: "build"},
			{Node: "n64"},
			{Node: "web", Error: &coord.Error{Code: coord.CodeUnavailable, Message: "web isn't connected\x1b[2J"}},
			{Node: "old", Error: &coord.Error{Code: coord.CodeUnavailable}},
		},
	}
	nodes := func(sessions []sdk.SessionInfo) []string {
		var out []string
		for _, s := range sessions {
			out = append(out, s.ID+"@"+s.Node)
		}
		return out
	}

	sessions, notices := viewSessions(all, "")
	require.Equal(t, []string{"a@", "b@n64", "c@build"}, nodes(sessions), "a local view labels only the nodes' sessions")
	require.Equal(t, "laptop", sessions[1].ParentNode)
	require.Equal(t, []string{"web: web isn't connected?[2J", "old: " + coord.CodeUnavailable}, notices)

	sessions, _ = viewSessions(all, "n64")
	require.Equal(t, []string{"a@local", "b@", "c@build"}, nodes(sessions), "a node's view labels this machine's sessions")

	all.Sources = all.Sources[:3]
	_, notices = viewSessions(all, "")
	require.Empty(t, notices)
}

func TestResumeSource(t *testing.T) {
	const id = "0190a1b2-0000-7000-8000-00000000000a"
	local, onNode := startPlacement{dir: "/a"}, startPlacement{node: "n64", dir: "/a"}
	for _, tc := range []struct {
		name  string
		place startPlacement
		ref   string
		from  string
		err   string
	}{
		{name: "plain ID", place: local, ref: id},
		{name: "plain prefix on a node", place: onNode, ref: "0190a1"},
		{name: "another node", place: local, ref: "n64:" + id, from: "n64"},
		{name: "between nodes", place: onNode, ref: "build:" + id, from: "build"},
		{name: "this machine from a node", place: onNode, ref: "local:" + id, from: coord.LocalNodeName},
		{name: "this machine from this machine", place: local, ref: "local:" + id},
		{name: "the node from itself", place: onNode, ref: "n64:" + id},
		{name: "invalid node name", place: local, ref: "N 64:" + id, err: "node name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from, ref, err := resumeSource(tc.place, tc.ref)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.from, from)
			_, want := tui.SplitSessionKey(tc.ref)
			require.Equal(t, want, ref)
		})
	}
}

func TestResolveNodeSession(t *testing.T) {
	sessions := []coord.SessionSummary{
		{ID: "0190a1b2-aaaa"},
		{ID: "0190a1b2-aaaa-child"},
		{ID: "0190c3d4-bbbb"},
	}
	for _, tc := range []struct {
		name, ref, want, err string
	}{
		{name: "exact ID that prefixes another", ref: "0190a1b2-aaaa", want: "0190a1b2-aaaa"},
		{name: "unique prefix", ref: "0190c3", want: "0190c3d4-bbbb"},
		{name: "missing", ref: "ffff", err: "no saved session ffff on n64 for this directory"},
		{name: "ambiguous", ref: "0190a1", err: "session prefix 0190a1 is ambiguous on n64: 2 sessions match"},
		{name: "empty", ref: " ", err: "session ID required"},
		{name: "complete ID beyond the listing", ref: " 0190a1b2-0000-7000-8000-00000000000a ", want: "0190a1b2-0000-7000-8000-00000000000a"},
		{name: "undashed ID is not complete", ref: "0190a1b2000070008000ffffffffffff", err: "no saved session 0190a1b2000070008000ffffffffffff on n64 for this directory"},
		{name: "braced ID is not complete", ref: "{0190a1b2-0000-7000-8000-00000000000a}", err: "no saved session {0190a1b2-0000-7000-8000-00000000000a} on n64 for this directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := resolveNodeSession(sessions, "n64", tc.ref)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, id)
		})
	}
}

func TestOpenFailureNotice(t *testing.T) {
	const id = "0190a1b2-0000-7000-8000-00000000000a"
	unavailable := fmt.Errorf("attach: %w", &coord.Error{Code: coord.CodeUnavailable, Message: "node n64 is unreachable"})
	require.Equal(t, "n64 is unreachable, so instance 0190a1b2 can't be opened right now. It stays in the picker (F8).",
		openFailureNotice("n64", id, unavailable))

	gone := &coord.Error{Code: coord.CodeNotFound, Message: "instance not found"}
	require.Equal(t, "Could not open worker "+id+": "+gone.Error()+". If it is still running, join it with F8.",
		openFailureNotice("n64", id, gone))
	require.Equal(t, "Could not open worker "+id+": "+unavailable.Error()+". If it is still running, join it with F8.",
		openFailureNotice("", id, unavailable), "a local instance keeps the general notice")
}

func TestRemoteViewUsesLaunchDirectoryLocally(t *testing.T) {
	const launch, local, remote = "/home/me/launch", "/home/me/project", "/srv/build"
	require.Equal(t, local, newInstanceDir(local, ""))
	require.Equal(t, local+"/sub", newInstanceDir(local, "sub"))
	require.Equal(t, "/elsewhere", newInstanceDir(remote, "/elsewhere"))

	require.Equal(t, local, presentationDir(launch, local, ""))
	require.Equal(t, launch, presentationDir(launch, remote, "n64"), "themes and display settings are this machine's")
}

func TestIdleStartupLineNamesNode(t *testing.T) {
	require.Equal(t, "No instance attached · Send a message to start · F8 or /instances to join", idleStartupLine(""))
	require.Equal(t, "No instance attached · Send a message to start on n64 · F8 or /instances to join", idleStartupLine("n64"))
}

func TestCoordinatedStartupLineNamesNode(t *testing.T) {
	require.Equal(t, "Daemon instance abcd1234 · F8 or /instances to switch · /quit to detach", coordinatedStartupLine("abcd1234-5678", ""))
	require.Equal(t, "Daemon instance abcd1234 on n64 · F8 or /instances to switch · /quit to detach", coordinatedStartupLine("abcd1234-5678", "n64"))
}

func TestPrintRemoteSessionHint(t *testing.T) {
	var out strings.Builder
	require.NoError(t, printRemoteSessionHint(&out, "n64", "s-1", ""))
	require.Equal(t, "\nSession s-1 is saved on n64. Open it again from the instance picker (F8).\n", out.String())

	out.Reset()
	require.NoError(t, printRemoteSessionHint(&out, "n64", "s-1", "/srv/my app"))
	require.Equal(t, "\nSession s-1 is saved on n64. Open it again from the instance picker (F8).\n"+
		"Bring its file changes here with: tau node fetch n64 --project '/srv/my app'\n", out.String())

	out.Reset()
	require.NoError(t, printRemoteSessionHint(&out, "n64", "", "/srv/app"))
	require.Empty(t, out.String())

	out.Reset()
	require.NoError(t, printRemoteSessionHint(&out, "n64", "s-1\x1b]52;c;AAAA\x07\nmore", ""))
	require.Equal(t, "\nSession s-1?]52;c;AAAA??more is saved on n64. Open it again from the instance picker (F8).\n", out.String())
	require.NotContains(t, out.String(), "\x1b")
	require.NotContains(t, out.String(), "\x07")
	require.Equal(t, 2, strings.Count(out.String(), "\n"), "the session ID broke the hint's line")
}

func TestPlaceStart(t *testing.T) {
	const launch, local, remote = "/home/me/launch", "/home/me/project", "/srv/build"
	none := startView{launchCWD: launch, viewCWD: launch}
	localView := startView{launchCWD: launch, viewCWD: local, attached: true}
	nodeView := startView{launchCWD: launch, viewCWD: remote, viewNode: "n64", attached: true}
	withNode := func(v startView, noSync bool) startView {
		v.node, v.noSync = "build", noSync
		return v
	}
	for _, tc := range []struct {
		name   string
		source startSource
		view   startView
		arg    string
		want   startPlacement
	}{
		{"prompt without --node", startPrompt, none, "", startPlacement{dir: launch}},
		{"prompt with --node", startPrompt, withNode(none, false), "", startPlacement{node: "build", dir: launch, sync: true}},
		{"prompt with --no-sync", startPrompt, withNode(none, true), "", startPlacement{node: "build", dir: launch}},
		{"picker new in a node's view", startPicked, withNode(nodeView, false), "", startPlacement{node: "build", dir: launch, sync: true}},
		{"picker new in a local view", startPicked, withNode(localView, true), "", startPlacement{node: "build", dir: launch}},
		{"picker new without --node", startPicked, nodeView, "", startPlacement{dir: launch}},
		{"/new in a local view", startTyped, withNode(localView, false), "", startPlacement{dir: local}},
		{"/new dir in a local view", startTyped, withNode(localView, false), "sub", startPlacement{dir: local + "/sub"}},
		{"/new in a node's view", startTyped, withNode(nodeView, false), "", startPlacement{node: "n64", dir: remote}},
		{"/new dir in a node's view", startTyped, nodeView, "sub", startPlacement{node: "n64", dir: remote + "/sub"}},
		{"/new absolute dir in a node's view", startTyped, nodeView, "/opt/x", startPlacement{node: "n64", dir: "/opt/x"}},
		{"/new with nothing attached", startTyped, withNode(none, false), "", startPlacement{node: "build", dir: launch, sync: true}},
		{"/new dir with nothing attached", startTyped, withNode(none, true), "sub", startPlacement{node: "build", dir: launch + "/sub"}},
		{"/new with nothing attached, no --node", startTyped, none, "sub", startPlacement{dir: launch + "/sub"}},
		{"resume in a node's view", startResume, withNode(nodeView, false), "", startPlacement{node: "n64", dir: remote}},
		{"resume in a local view", startResume, withNode(localView, false), "", startPlacement{dir: local}},
		{"resume at startup with --node", startResume, withNode(none, false), "", startPlacement{node: "build", dir: launch}},
		{"resume at startup", startResume, none, "", startPlacement{dir: launch}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, placeStart(tc.source, tc.view, tc.arg))
		})
	}

	require.Equal(t, "build", sessionListNode(withNode(none, false)))
	require.Equal(t, "n64", sessionListNode(withNode(nodeView, false)))
	require.Empty(t, sessionListNode(withNode(localView, false)))
}

func TestNodeStartFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		mode string
		want string
	}{
		{name: "no node", mode: "interactive"},
		{name: "node", args: []string{"--node", "n64"}, mode: "interactive"},
		{name: "node without sync", args: []string{"--node", "n64", "--no-sync"}, mode: "interactive"},
		{name: "node and resume", args: []string{"--node", "n64", "--resume", "s-1"}, mode: "interactive"},
		{name: "no-sync without node", args: []string{"--no-sync"}, mode: "interactive", want: "--no-sync applies only with --node"},
		{name: "print mode", args: []string{"--node", "n64"}, mode: "text", want: "--node applies to the interactive terminal UI"},
		{name: "json mode", args: []string{"--node", "n64"}, mode: "json", want: "--node applies to the interactive terminal UI"},
		{name: "standalone", args: []string{"--node", "n64", "--standalone"}, mode: "interactive", want: "--node starts the instance through the daemon; start one with: tau daemon"},
		{name: "unsafe", args: []string{"--node", "n64", "--unsafe"}, mode: "interactive"},
		{name: "unsafe without sync", args: []string{"--node", "n64", "--unsafe", "--no-sync"}, mode: "interactive"},
		{name: "unsafe resume", args: []string{"--node", "n64", "--unsafe", "--resume", "s-1"}, mode: "interactive"},
		{name: "continue", args: []string{"--node", "n64", "--continue"}, mode: "interactive", want: "--continue reads this machine's sessions; use --resume with --node"},
		{name: "invalid node name", args: []string{"--node", "N 64"}, mode: "interactive", want: "node name"},
		{name: "from a node", args: []string{"--resume", "s-1", "--from-node", "n64"}, mode: "interactive"},
		{name: "from this machine", args: []string{"--resume", "s-1", "--from-node", "local"}, mode: "interactive"},
		{name: "from a node to a node", args: []string{"--node", "build", "--resume", "s-1", "--from-node", "n64"}, mode: "interactive"},
		{name: "from a node without resume", args: []string{"--from-node", "n64"}, mode: "interactive", want: "--from-node applies only with --resume <id>"},
		{name: "from a node with session", args: []string{"--session", "s-1", "--from-node", "n64"}, mode: "interactive", want: "--from-node applies only with --resume <id>"},
		{name: "from a node with continue", args: []string{"--continue", "--from-node", "n64"}, mode: "interactive", want: "--from-node applies to --resume <id>, not --continue"},
		{name: "from a node with continue and node", args: []string{"--node", "build", "--continue", "--resume", "s-1", "--from-node", "n64"}, mode: "interactive", want: "not --continue"},
		{name: "from a node in print mode", args: []string{"--resume", "s-1", "--from-node", "n64"}, mode: "text", want: "--from-node applies to the interactive terminal UI"},
		{name: "from a node standalone", args: []string{"--resume", "s-1", "--from-node", "n64", "--standalone"}, mode: "interactive", want: errFromNodeNeedsDaemon.Error()},
		{name: "from a node unsafe", args: []string{"--resume", "s-1", "--from-node", "n64", "--unsafe"}, mode: "interactive", want: "drop --unsafe or --from-node"},
		{name: "from an invalid node name", args: []string{"--resume", "s-1", "--from-node", "N 64"}, mode: "interactive", want: "node name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newRootCommand()
			cmd.Action = func(_ context.Context, c *cli.Command) error { return nodeStartFlags(c, tc.mode) }
			err := cmd.Run(t.Context(), append([]string{"tau"}, tc.args...))
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestNodeSyncLines(t *testing.T) {
	const launch = "/home/me/app"
	report := coord.SyncReport{Roots: []coord.SyncRoot{
		{Directory: launch, Files: 12, Bytes: 12300, Captured: "tau-1"},
		{Directory: "/home/me/lib", Unchanged: true, Captured: "tau 2"},
		{Directory: "/home/me/one", Files: 1, Bytes: 794},
	}}
	require.Equal(t, []string{
		"Synced /home/me/app to n64: 12 files, 12.3 kB",
		"n64 had changes in /home/me/app; saved as tau-1. Get them with: tau node fetch n64 --snapshot tau-1",
		"Synced /home/me/lib to n64: unchanged",
		"n64 had changes in /home/me/lib; saved as tau 2. Get them with: tau node fetch n64 --snapshot 'tau 2' --project /home/me/lib",
		"Synced /home/me/one to n64: 1 file, 794 B",
	}, nodeSyncLines("n64", launch, report))
	require.Equal(t, []string{
		"n64 had changes in /home/me/app; saved as tau-1. Get them with: tau node fetch n64 --snapshot tau-1",
		"n64 had changes in /home/me/lib; saved as tau 2. Get them with: tau node fetch n64 --snapshot 'tau 2' --project /home/me/lib",
	}, nodeCaptureLines("n64", launch, report))

	instance := &coord.Instance{ID: "i-1", Node: "n64"}
	got, lines, err := nodeStartOutcome("n64", launch, client.NodeStarted{Instance: instance, Joined: true}, nil, nil)
	require.NoError(t, err)
	require.Same(t, instance, got)
	require.Equal(t, []string{"Joined the working copy an instance on n64 already uses; nothing was synced."}, lines)

	_, lines, err = nodeStartOutcome("n64", launch, client.NodeStarted{Instance: instance}, nil, nil)
	require.NoError(t, err)
	require.Empty(t, lines, "a start that didn't ask for a sync reports none")

	failed := errors.New("launch failed")
	got, lines, err = nodeStartOutcome("n64", launch, client.NodeStarted{Sync: &report}, []string{"earlier"}, failed)
	require.ErrorIs(t, err, failed)
	require.Nil(t, got)
	require.Equal(t, append([]string{"earlier"}, nodeCaptureLines("n64", launch, report)...), lines, "a failure keeps the saved changes")
}

func TestStartFailureNotice(t *testing.T) {
	captured := "n64 had changes in /a; saved as tau-1. Get them with: tau node fetch n64 --snapshot tau-1"
	require.Equal(t, "Start instance: boom · "+captured, startFailureNotice(errors.New("boom"), []string{captured}))
	require.Equal(t, "Not started on n64: the project needs a trust decision there.",
		startFailureNotice(&trustDeclinedError{node: "n64"}, nil))
	unknown := fmt.Errorf("start: %w", client.ErrOutcomeUnknown)
	require.Equal(t, "Start instance: "+unknown.Error()+" Check /instances before retrying.", startFailureNotice(unknown, nil))
}

// restartStartReply answers a start frame the fake restart coordinator
// received.
type restartStartReply func(f coord.Frame) coord.Frame

// startReplacement starts the requested saved session as "replacement".
func startReplacement(f coord.Frame) coord.Frame {
	return coord.Frame{
		Type: coord.TypeResponse, ID: f.ID, InstanceID: f.InstanceID,
		Instance: &coord.Instance{ID: "replacement", Name: f.Name, CWD: f.CWD, SessionID: f.SessionID, Node: f.Node},
	}
}

// startRefusal refuses f with code.
func startRefusal(f coord.Frame, code string) coord.Frame {
	return coord.Frame{Type: coord.TypeResponse, ID: f.ID, Error: &coord.Error{Code: code, Message: "refused by fake coordinator"}}
}

// serveRestartCoordinator answers one client connection with operations and
// stop_in_session in its welcome. It acknowledges stops, lists no instances, answers starts
// with startReply, reports every command as exiting 0 at once, and reports
// every request on frames.
func serveRestartCoordinator(t *testing.T, operations []string, startReply restartStartReply) (path string, frames <-chan coord.Frame) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	path = filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	seen := make(chan coord.Frame, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		link := coord.NewLink(conn)
		defer func() {
			if err := link.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Errorf("close fake coordinator link: %v", err)
			}
		}()
		hello, err := link.Read()
		if err != nil {
			return
		}
		welcome := coord.Frame{Type: coord.TypeWelcome, Version: coord.Version, Role: coord.RoleClient, Generation: "gen", ClientID: hello.ClientID, Operations: append(slices.Clone(operations), coord.OperationStopInSession)}
		if link.Send(welcome) != nil {
			return
		}
		for {
			f, err := link.Read()
			if err != nil {
				return
			}
			seen <- f
			reply := coord.Frame{Type: coord.TypeResponse, ID: f.ID, InstanceID: f.InstanceID}
			switch f.Type {
			case coord.TypeStartInstance, coord.TypeStartUnsafeInstance:
				reply = startReply(f)
			case coord.TypeRunCommand:
				reply.Outcome = &coord.CommandOutcome{}
			}
			if link.Send(reply) != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close fake coordinator listener: %v", err)
		}
		<-done
	})
	return path, seen
}

func TestRestartTUIInstanceResumesOnTargetNode(t *testing.T) {
	path, frames := serveRestartCoordinator(t, []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes}, startReplacement)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := client.NewCoordinatedClient(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	target := coord.Instance{ID: "remote-a", Name: "Builds", CWD: "/srv/build", SessionID: "s-1", Node: "n64"}
	replacement, stopped, err := restartTUIInstance(ctx, c, target)
	require.NoError(t, err)
	require.True(t, stopped)
	require.Equal(t, "replacement", replacement.ID)
	require.Equal(t, "n64", replacement.Node)

	stop := <-frames
	require.Equal(t, coord.TypeStopInstance, stop.Type)
	require.Equal(t, "remote-a", stop.InstanceID)
	require.Equal(t, "s-1", stop.SessionID)
	require.True(t, stop.Restart)
	require.Equal(t, coord.TypeListInstances, (<-frames).Type)
	start := <-frames
	require.Equal(t, coord.TypeStartInstance, start.Type)
	require.Equal(t, "n64", start.Node)
	require.Equal(t, "/srv/build", start.CWD)
	require.Equal(t, "s-1", start.SessionID)
	require.Equal(t, "Builds", start.Name)
}

func TestManageTUIInstancesResumeOutlastsStopBudget(t *testing.T) {
	stopTimeout := restartStopTimeout
	restartStopTimeout = 200 * time.Millisecond
	t.Cleanup(func() { restartStopTimeout = stopTimeout })
	path, _ := serveRestartCoordinator(t, []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes}, func(f coord.Frame) coord.Frame {
		time.Sleep(300 * time.Millisecond)
		return startReplacement(f)
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := client.NewCoordinatedClient(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	target := coord.Instance{ID: "remote-a", Name: "Builds", CWD: "/srv/build", SessionID: "s-1", Node: "n64"}
	result := manageTUIInstances(ctx, c, tui.InstanceSelection{Action: tui.InstanceActionRestart, Targets: []coord.Instance{target}})
	require.Equal(t, "Restarted 1 of 1 instances", result.notice)
	require.Equal(t, map[string]string{"remote-a": "replacement"}, result.changes)
}

func TestRestartTUIInstanceResumesUntrustedOnNode(t *testing.T) {
	operations := []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes, coord.OperationNodeStart}
	target := coord.Instance{ID: "remote-a", Name: "Builds", CWD: "/srv/build", SessionID: "s-1", Node: "n64"}
	connect := func(t *testing.T, startReply restartStartReply) (context.Context, *client.CoordinatedClient, <-chan coord.Frame) {
		t.Helper()
		path, frames := serveRestartCoordinator(t, operations, startReply)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		t.Cleanup(cancel)
		c, err := client.NewCoordinatedClient(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, c.Close()) })
		return ctx, c, frames
	}
	next := func(t *testing.T, frames <-chan coord.Frame) coord.Frame {
		t.Helper()
		select {
		case f := <-frames:
			return f
		case <-time.After(time.Second):
			t.Fatal("fake coordinator received no further request")
			return coord.Frame{}
		}
	}
	// requireTwoStarts reads the stop and the listing, then the two start
	// attempts.
	requireTwoStarts := func(t *testing.T, frames <-chan coord.Frame) {
		t.Helper()
		require.Equal(t, coord.TypeStopInstance, next(t, frames).Type)
		require.Equal(t, coord.TypeListInstances, next(t, frames).Type)
		first, second := next(t, frames), next(t, frames)
		for _, start := range []coord.Frame{first, second} {
			require.Equal(t, coord.TypeStartInstance, start.Type)
			require.Equal(t, "n64", start.Node)
			require.Equal(t, "s-1", start.SessionID)
			require.Equal(t, "/srv/build", start.CWD)
		}
		require.Empty(t, first.Trust)
		require.Equal(t, coord.TrustNo, second.Trust)
		require.NotEmpty(t, first.RequestID)
		require.Equal(t, first.RequestID, second.RequestID)
	}

	t.Run("resumes without trust", func(t *testing.T) {
		ctx, c, frames := connect(t, func(f coord.Frame) coord.Frame {
			if f.Trust == "" {
				return startRefusal(f, coord.CodeTrustRequired)
			}
			return startReplacement(f)
		})
		replacement, stopped, err := restartTUIInstance(ctx, c, target)
		require.NoError(t, err)
		require.True(t, stopped)
		require.Equal(t, "replacement", replacement.ID)
		requireTwoStarts(t, frames)
	})

	t.Run("untrusted resume fails", func(t *testing.T) {
		ctx, c, frames := connect(t, func(f coord.Frame) coord.Frame {
			if f.Trust == "" {
				return startRefusal(f, coord.CodeTrustRequired)
			}
			return startRefusal(f, coord.CodeLaunchFailed)
		})
		_, stopped, err := restartTUIInstance(ctx, c, target)
		require.ErrorContains(t, err, "could not resume session s-1")
		require.True(t, stopped)
		requireTwoStarts(t, frames)

		// The listing's round trip orders it after anything the restart sent.
		_, err = c.ListInstances(ctx)
		require.NoError(t, err)
		require.Equal(t, coord.TypeListInstances, next(t, frames).Type, "no third start attempt")
	})
}

func TestRestartTUIInstanceResumesUnsafeOnNode(t *testing.T) {
	operations := []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.OperationNodeUnsafe}
	path, frames := serveRestartCoordinator(t, operations, startReplacement)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := client.NewCoordinatedClient(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	target := coord.Instance{ID: "remote-x", Name: "Builds", CWD: "/srv/build", SessionID: "s-1", Node: "n64", Unsafe: true}
	replacement, stopped, err := restartTUIInstance(ctx, c, target)
	require.NoError(t, err)
	require.True(t, stopped)
	require.Equal(t, "replacement", replacement.ID)

	stop := <-frames
	require.Equal(t, coord.TypeStopInstance, stop.Type)
	require.Equal(t, "remote-x", stop.InstanceID)
	require.Equal(t, coord.TypeListInstances, (<-frames).Type)
	start := <-frames
	require.Equal(t, coord.TypeStartUnsafeInstance, start.Type, "the restart didn't keep the instance outside the sandbox")
	require.Equal(t, "n64", start.Node)
	require.Equal(t, "/srv/build", start.CWD)
	require.Equal(t, "s-1", start.SessionID)
	require.Equal(t, "Builds", start.Name)
}

func TestRestartTUIInstanceRefusesRemoteUnsafeBeforeStopping(t *testing.T) {
	path, frames := serveRestartCoordinator(t, []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.TypeStartUnsafeInstance}, startReplacement)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := client.NewCoordinatedClient(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	target := coord.Instance{ID: "remote-x", CWD: "/srv/build", SessionID: "s-1", Node: "n64", Unsafe: true}
	_, stopped, err := restartTUIInstance(ctx, c, target)
	require.ErrorContains(t, err, "outside the sandbox on other nodes")
	require.False(t, stopped)

	// The listing's round trip orders it after anything the refused restart sent.
	_, err = c.ListInstances(ctx)
	require.NoError(t, err)
	require.Equal(t, coord.TypeListInstances, (<-frames).Type, "nothing was sent before the listing")
}

func TestStartTUIInstanceOnNodeUnsafe(t *testing.T) {
	const dir = "/home/me/app"
	operations := []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.OperationNodeUnsafe}
	for name, place := range map[string]startPlacement{
		"sandboxed": {node: "n64", dir: dir},
		"unsafe":    {node: "n64", dir: dir, unsafe: true},
	} {
		t.Run(name, func(t *testing.T) {
			path, frames := serveRestartCoordinator(t, operations, startReplacement)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			c, err := client.NewCoordinatedClient(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			ask := func(context.Context, string, string) (tui.ProjectTrustAnswer, error) {
				t.Error("the start asked for trust")
				return tui.TrustDontStart, nil
			}

			instance, _, err := startTUIInstanceOnNode(ctx, io.Discard, c, place, "", dir, ask)

			require.NoError(t, err)
			require.Equal(t, "replacement", instance.ID)
			start := <-frames
			want := coord.TypeStartInstance
			if place.unsafe {
				want = coord.TypeStartUnsafeInstance
			}
			require.Equal(t, want, start.Type)
			require.Equal(t, "n64", start.Node)
			require.Equal(t, dir, start.CWD)
		})
	}
}

func TestNodeStartSupport(t *testing.T) {
	nodes := []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes, coord.OperationNodeStart}
	unsafe := append(slices.Clone(nodes), coord.OperationNodeUnsafe)
	for _, tc := range []struct {
		name       string
		operations []string
		args       []string
		want       string
	}{
		{name: "no node", operations: []string{coord.OperationSavedSessionLaunch}},
		{name: "unsafe without a node", operations: []string{coord.OperationSavedSessionLaunch}, args: []string{"--unsafe"}},
		{name: "node", operations: nodes, args: []string{"--node", "n64"}},
		{name: "node on an old daemon", operations: []string{coord.OperationSavedSessionLaunch}, args: []string{"--node", "n64"}, want: "can't start instances on other nodes"},
		{name: "unsafe on a node", operations: unsafe, args: []string{"--node", "n64", "--unsafe"}},
		{
			name: "unsafe on a node through an old daemon", operations: nodes, args: []string{"--node", "n64", "--unsafe"},
			want: "this daemon can't start instances outside the sandbox on other nodes; restart it on the current build",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _ := serveRestartCoordinator(t, tc.operations, startReplacement)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			c, err := client.NewCoordinatedClient(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			cmd := newRootCommand()
			cmd.Action = func(_ context.Context, run *cli.Command) error { return nodeStartSupport(run, c) }

			err = cmd.Run(t.Context(), append([]string{"tau"}, tc.args...))

			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestPrintStartLines(t *testing.T) {
	var out strings.Builder
	printStartLines(&out, []string{"Synced /a to n64: 2 files, 794 B", "n64 had changes in /a; saved as tau-1."})
	require.Equal(t, "Synced /a to n64: 2 files, 794 B\nn64 had changes in /a; saved as tau-1.\n", out.String())

	out.Reset()
	printStartLines(&out, nil)
	require.Empty(t, out.String())

	// nodeSyncLines makes a directory from the node terminal-safe once.
	out.Reset()
	report := coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/a\x1b[2J", Unchanged: true, Captured: "tau-1"}}}
	printStartLines(&out, nodeSyncLines("n64", "/a\x1b[2J", report))
	require.Equal(t, "Synced /a?[2J to n64: unchanged\n"+
		"n64 had changes in /a?[2J; saved as tau-1. Get them with: tau node fetch n64 --snapshot tau-1\n", out.String())
}

func TestStartTUIInstanceOnNodeTrustAnswers(t *testing.T) {
	const dir = "/home/me/app"
	operations := []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes, coord.OperationNodeStart}
	place := startPlacement{node: "n64", dir: dir, sync: true}
	syncing := "Syncing " + dir + " to n64 and starting an instance there…\n"
	joined := "Joined the working copy an instance on n64 already uses; nothing was synced.\n"
	startSynced := func(f coord.Frame) coord.Frame {
		reply := startReplacement(f)
		reply.Sync = &coord.SyncReport{Roots: []coord.SyncRoot{{Directory: dir, Files: 2, Bytes: 794, Captured: "tau-1"}}}
		return reply
	}
	// trustFirst refuses a start without a trust answer, then answers with
	// then.
	trustFirst := func(then restartStartReply) restartStartReply {
		return func(f coord.Frame) coord.Frame {
			if f.Trust == "" {
				return startRefusal(f, coord.CodeTrustRequired)
			}
			return then(f)
		}
	}
	launchFailed := func(f coord.Frame) coord.Frame { return startRefusal(f, coord.CodeLaunchFailed) }
	promptFailed := errors.New("prompt failed")

	for _, tc := range []struct {
		name   string
		reply  restartStartReply
		answer tui.ProjectTrustAnswer
		askErr error
		asks   int
		// retry is the trust the second start frame sends; empty when only
		// one start frame may be sent.
		retry string
		// check inspects the error; nil requires an instance.
		check func(t *testing.T, err error)
		out   string
	}{
		{
			name: "started", reply: startSynced,
			out: syncing + "Synced " + dir + " to n64: 2 files, 794 B\n" +
				"n64 had changes in " + dir + "; saved as tau-1. Get them with: tau node fetch n64 --snapshot tau-1\n",
		},
		{
			name: "start without project resources", reply: trustFirst(startReplacement), answer: tui.TrustStartUntrusted,
			asks: 1, retry: coord.TrustNo, out: syncing + joined,
		},
		{
			name: "trust on node", reply: trustFirst(startReplacement), answer: tui.TrustOnNode,
			asks: 1, retry: coord.TrustYes, out: syncing + joined,
		},
		{
			name: "don't start", reply: trustFirst(startReplacement), answer: tui.TrustDontStart, asks: 1, out: syncing,
			check: func(t *testing.T, err error) {
				_, ok := errors.AsType[*trustDeclinedError](err)
				require.True(t, ok, "error %v isn't a declined trust decision", err)
			},
		},
		{
			name: "prompt fails", reply: trustFirst(startReplacement), askErr: promptFailed, asks: 1, out: syncing,
			check: func(t *testing.T, err error) {
				_, ok := errors.AsType[*trustPromptError](err)
				require.True(t, ok, "error %v isn't a prompt failure", err)
				require.ErrorIs(t, err, promptFailed)
			},
		},
		{
			name: "untrusted start fails", reply: trustFirst(launchFailed), answer: tui.TrustStartUntrusted,
			asks: 1, retry: coord.TrustNo, out: syncing,
			check: func(t *testing.T, err error) {
				e, ok := errors.AsType[*coord.Error](err)
				require.True(t, ok, "error %v isn't the coordinator's", err)
				require.Equal(t, coord.CodeLaunchFailed, e.Code)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, frames := serveRestartCoordinator(t, operations, tc.reply)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			c, err := client.NewCoordinatedClient(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			next := func() coord.Frame {
				t.Helper()
				select {
				case f := <-frames:
					return f
				case <-time.After(time.Second):
					t.Fatal("fake coordinator received no further request")
					return coord.Frame{}
				}
			}
			var asks int
			ask := func(_ context.Context, node, askedDir string) (tui.ProjectTrustAnswer, error) {
				asks++
				require.Equal(t, "n64", node)
				require.Equal(t, dir, askedDir)
				return tc.answer, tc.askErr
			}

			var out strings.Builder
			instance, kept, startErr := startTUIInstanceOnNode(ctx, &out, c, place, "", dir, ask)

			require.Equal(t, tc.asks, asks)
			require.Empty(t, kept)
			require.Equal(t, tc.out, out.String())
			if tc.check == nil {
				require.NoError(t, startErr)
				require.Equal(t, "replacement", instance.ID)
			} else {
				require.Nil(t, instance)
				tc.check(t, startErr)
			}

			// The listing's round trip orders it after anything the start sent.
			_, err = c.ListInstances(ctx)
			require.NoError(t, err)
			first := next()
			require.Equal(t, coord.TypeStartInstance, first.Type)
			require.Empty(t, first.Trust)
			require.NotEmpty(t, first.RequestID)
			require.Equal(t, "n64", first.Node)
			require.Equal(t, dir, first.CWD)
			require.False(t, first.NoSync)
			if tc.retry != "" {
				second := next()
				require.Equal(t, coord.TypeStartInstance, second.Type)
				require.Equal(t, tc.retry, second.Trust)
				require.Equal(t, first.RequestID, second.RequestID)
				require.Equal(t, "n64", second.Node)
				require.Equal(t, dir, second.CWD)
			}
			require.Equal(t, coord.TypeListInstances, next().Type, "no further start frame")
		})
	}
}

func TestStartTUIInstanceOnNodeContinuesCopy(t *testing.T) {
	const (
		dir       = "/home/me/app"
		sessionID = "0190a1b2-0000-7000-8000-00000000000a"
		copyID    = "0190c3d4-0000-7000-8000-00000000000b"
	)
	operations := []string{coord.OperationSavedSessionLaunch, coord.OperationInstanceNodes, coord.OperationNodeStart, coord.OperationNodeSessions, coord.TypeListSessions}
	pulled := func(f coord.Frame) *coord.SessionPull {
		return &coord.SessionPull{From: f.SessionNode, Session: f.SessionID, Copy: copyID, Bytes: 512}
	}
	// startCopy resumes the copy it reports, running reports the source's
	// instance as live.
	startCopy := func(running bool) restartStartReply {
		return func(f coord.Frame) coord.Frame {
			reply := startReplacement(f)
			reply.Instance.SessionID = copyID
			reply.Pull = pulled(f)
			reply.Pull.Running = running
			return reply
		}
	}
	// trustAfterCopy refuses the copy's resume until it has a trust answer.
	trustAfterCopy := func(f coord.Frame) coord.Frame {
		if f.Trust == "" {
			reply := startRefusal(f, coord.CodeTrustRequired)
			reply.Pull = pulled(f)
			return reply
		}
		return startReplacement(f)
	}
	failAfterCopy := func(f coord.Frame) coord.Frame {
		reply := startRefusal(f, coord.CodeLaunchFailed)
		reply.Pull = pulled(f)
		return reply
	}
	copied := "Copied session 0190a1b2 from build as 0190c3d4"
	joined := "Joined the working copy an instance on n64 already uses; nothing was synced.\n"

	for _, tc := range []struct {
		name  string
		place startPlacement
		reply restartStartReply
		// noSync is the first start frame's no_sync.
		noSync bool
		// retry is the trust the second start frame sends; empty when only
		// one start frame may be sent.
		retry string
		out   string
		// kept is the line a failure keeps; empty requires an instance.
		kept string
	}{
		{
			name: "to a node", place: startPlacement{node: "n64", dir: dir, sync: true, from: "build"}, reply: startCopy(false),
			out: "Copying session 0190a1b2 from build…\n" + copied + "\n" + joined,
		},
		{
			name: "to a node without sync", place: startPlacement{node: "n64", dir: dir, from: "build"}, reply: startCopy(false), noSync: true,
			out: "Copying session 0190a1b2 from build…\n" + copied + "\n",
		},
		{
			name: "to this machine while it ran", place: startPlacement{dir: dir, from: "build"}, reply: startCopy(true),
			out: "Copying session 0190a1b2 from build…\n" + copied + " (it was running there; copied up to its last complete entry)\n",
		},
		{
			name: "trust retry resumes the copy", place: startPlacement{node: "n64", dir: dir, sync: true, from: "build"}, reply: trustAfterCopy,
			retry: coord.TrustNo, out: "Copying session 0190a1b2 from build…\n" + copied + "\n",
		},
		{
			name: "failure keeps the copy", place: startPlacement{node: "n64", dir: dir, sync: true, from: "build"}, reply: failAfterCopy,
			out:  "Copying session 0190a1b2 from build…\n",
			kept: copied + ". Resume the copy with: tau --resume " + copyID + " --node n64",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, frames := serveRestartCoordinator(t, operations, tc.reply)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			c, err := client.NewCoordinatedClient(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			next := func() coord.Frame {
				t.Helper()
				select {
				case f := <-frames:
					return f
				case <-time.After(time.Second):
					t.Fatal("fake coordinator received no further request")
					return coord.Frame{}
				}
			}
			ask := func(context.Context, string, string) (tui.ProjectTrustAnswer, error) {
				return tui.TrustStartUntrusted, nil
			}

			var out strings.Builder
			instance, kept, startErr := startTUIInstanceOnNode(ctx, &out, c, tc.place, sessionID, dir, ask)

			require.Equal(t, tc.out, out.String())
			if tc.kept == "" {
				require.NoError(t, startErr)
				require.Equal(t, "replacement", instance.ID)
				require.Empty(t, kept)
			} else {
				require.Error(t, startErr)
				require.Equal(t, []string{tc.kept}, kept)
			}

			// The listing's round trip orders it after anything the start sent.
			_, err = c.ListInstances(ctx)
			require.NoError(t, err)
			first := next()
			require.Equal(t, coord.TypeStartInstance, first.Type)
			require.Equal(t, tc.place.node, first.Node)
			require.Equal(t, "build", first.SessionNode)
			require.Equal(t, sessionID, first.SessionID)
			require.Equal(t, dir, first.CWD)
			require.Equal(t, tc.noSync, first.NoSync)
			require.Empty(t, first.Trust)
			require.NotEmpty(t, first.RequestID)
			if tc.retry != "" {
				second := next()
				require.Equal(t, coord.TypeStartInstance, second.Type)
				require.Equal(t, copyID, second.SessionID, "the retry resumes the copy")
				require.Empty(t, second.SessionNode, "the retry copies nothing again")
				require.Equal(t, tc.retry, second.Trust)
				require.Equal(t, first.RequestID, second.RequestID)
				require.Equal(t, "n64", second.Node)
			}
			require.Equal(t, coord.TypeListInstances, next().Type, "no further start frame")
		})
	}
}

func TestResolveResumeOfAnotherMachine(t *testing.T) {
	const id = "0190a1b2-0000-7000-8000-00000000000a"
	path, frames := serveRestartCoordinator(t, []string{coord.OperationInstanceNodes, coord.OperationNodeSessions, coord.TypeListSessions}, startReplacement)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c, err := client.NewCoordinatedClient(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	view := startPlacement{node: "n64", dir: "/srv/app"}
	got, place, err := resolveResume(ctx, c, view, "build:"+id)
	require.NoError(t, err)
	require.Equal(t, id, got)
	require.Equal(t, startPlacement{node: "n64", dir: "/srv/app", from: "build"}, place)

	// A complete ID on another machine is left for the copy to find; a
	// prefix there is looked up in that machine's list.
	_, _, err = resolveResume(ctx, c, startPlacement{dir: "/srv/app"}, "n64:0190")
	require.ErrorContains(t, err, "no saved session 0190 on n64 for this directory")
	list := <-frames
	require.Equal(t, coord.TypeListSessions, list.Type)
	require.Equal(t, "n64", list.Node)
	require.Equal(t, "/srv/app", list.CWD)

	got, place, err = resolveResume(ctx, c, view, "n64:"+id)
	require.NoError(t, err)
	require.Equal(t, id, got)
	require.Equal(t, view, place, "the view's own machine resumes without a copy")
}

func TestRestartTUIInstancePreservesUntouchedSession(t *testing.T) {
	cwd, dir, sockDir := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.Chmod(sockDir, 0o700))
	path := filepath.Join(sockDir, "c.sock")
	receipts := filepath.Join(sockDir, "receipts")
	require.NoError(t, os.Mkdir(receipts, 0o700))
	// A freshly created store rejects launch IDs from its cutoff millisecond.
	require.NoError(t, os.WriteFile(filepath.Join(receipts, "cutoff"), []byte("0"), 0o600))
	storage, err := sessionpkg.NewStorageAt(dir)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	done := make(chan error, 1)
	replacementRequested, releaseReplacement := make(chan struct{}), make(chan struct{})
	go func() {
		done <- coord.RunRecoverable(ctx, path, receipts, func(launchCtx context.Context, req coord.LaunchRequest) error {
			if req.SessionID != "" {
				close(replacementRequested)
				select {
				case <-releaseReplacement:
				case <-launchCtx.Done():
					return launchCtx.Err()
				}
			}
			lifetime, err := unix.Dup(int(req.Lifetime.Fd()))
			if err != nil {
				return err
			}
			workers.Go(func() {
				defer func() { assert.NoError(t, unix.Close(lifetime)) }()
				rt, err := sdk.NewRuntime(sdk.RuntimeOptions{SessionsDir: dir})
				if !assert.NoError(t, err) {
					return
				}
				assert.NoError(t, server.NewWorker(rt, nil, nil).Run(ctx, coord.WorkerSocketPath(path), coord.Instance{
					ID: req.InstanceID, Name: req.Name, NodeID: "node", CWD: req.CWD, SessionID: req.SessionID, PID: os.Getpid(), LaunchRequestID: req.LaunchRequestID,
				}, req.Token))
			})
			return nil
		}, coord.WithSessionDirectory(func(context.Context, string) (string, error) { return dir, nil }))
	}()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
		workers.Wait()
	})
	op, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var c *client.CoordinatedClient
	require.Eventually(t, func() bool {
		c, err = client.NewCoordinatedClient(op, path)
		return err == nil
	}, time.Second, 5*time.Millisecond)
	t.Cleanup(func() { assert.NoError(t, c.Close()) })
	original, err := c.StartInstance(op, cwd)
	require.NoError(t, err)
	require.NoError(t, c.RenameInstance(op, original.ID, "API work"))
	original.Name = "API work"
	_, err = storage.ResolveHeader(original.SessionID)
	require.Error(t, err, "untouched session should not be on disk yet")
	require.ErrorContains(t, c.StopInstanceForRestart(op, original.ID, "wrong-session"), "switched sessions")
	drafts := map[string]string{original.ID: "unsent draft"}
	picker := tui.InstancePickerState{FocusID: original.ID, Filter: "my filter"}
	choice := tui.InstanceSelection{Action: tui.InstanceActionRestart, Targets: []coord.Instance{*original}}
	job := startTUIInstanceManagement(op, path, choice, func(result instanceManagementResult) (string, string, map[string]string) {
		return result.apply(choice.Action, original.ID, drafts, &picker), result.notice, result.changes
	})
	select {
	case <-replacementRequested:
	case <-op.Done():
		t.Fatal("replacement was not requested")
	}
	select {
	case <-job.Done:
		t.Fatal("restart completed before the replacement was released")
	default:
	}
	_, err = c.ListInstances(op)
	require.NoError(t, err, "the picker connection must remain usable during restart")
	require.Equal(t, "unsent draft", drafts[original.ID])
	close(releaseReplacement)
	select {
	case <-job.Done:
	case <-op.Done():
		t.Fatal("restart did not finish")
	}
	current, notice, changes := job.Finish()
	require.Equal(t, "Restarted 1 of 1 instances", notice)
	require.NotEmpty(t, current)
	require.NotEqual(t, original.ID, current)
	require.Equal(t, current, changes[original.ID])
	require.Equal(t, map[string]string{current: "unsent draft"}, drafts)
	require.Equal(t, tui.InstancePickerState{FocusID: current, Filter: "my filter"}, picker)
	replacement, err := c.StartSavedSession(op, cwd, original.SessionID)
	require.NoError(t, err)
	require.Equal(t, current, replacement.ID)
	require.Equal(t, original.SessionID, replacement.SessionID)
	require.Eventually(t, func() bool {
		instances, err := c.ListInstances(op)
		return err == nil && slices.ContainsFunc(instances, func(inst coord.Instance) bool {
			return inst.ID == current && inst.Name == "API work"
		})
	}, time.Second, 5*time.Millisecond, "restart should keep the instance name")
	header, err := storage.ResolveHeader(original.SessionID)
	require.NoError(t, err)
	require.Equal(t, original.SessionID, header.ID)
}
