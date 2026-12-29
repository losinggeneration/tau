package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/nodesync"
	rpcclient "github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

func TestNodeProjectDir(t *testing.T) {
	assert.Equal(t, "/home/u/src/app", nodeProjectDir(coord.Peer{Name: "build", Destination: "user@build"}, "/home/u/src/app"))
}

func staticPolicyDir(dir string) func() (string, error) {
	return func() (string, error) { return dir, nil }
}

func refusingDialer(t *testing.T) nodeSessionFunc {
	return func(context.Context, coord.Peer) (io.ReadWriteCloser, error) {
		t.Error("the sync dialed the node")
		return nil, errors.New("unexpected dial")
	}
}

func TestProjectSyncerRoots(t *testing.T) {
	policy := syncPolicyDir(t)
	project, lib, other := "/work/app", "/work/lib", "/work/other"
	writeSyncConfig(t, policy, project, "include .env\nroot "+lib+"\n")
	writeSyncConfig(t, policy, lib, "include gen\nroot "+other+"\n")
	writeSyncConfig(t, policy, other, "include never\n")
	s := &projectSyncer{policyDir: staticPolicyDir(policy), targetDir: nodeProjectDir}

	push := coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: project}
	fetch := coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncFetch, Directory: project}
	appRoot := nodesync.Root{Dir: project, Target: project, Include: []string{".env"}}

	roots, err := s.roots(push)
	require.NoError(t, err)
	assert.Equal(t, []nodesync.Root{appRoot, {Dir: lib, Target: lib, Include: []string{"gen"}}}, roots,
		"an extra root's own roots must not be followed")
	roots, err = s.roots(fetch)
	require.NoError(t, err)
	assert.Equal(t, []nodesync.Root{appRoot}, roots, "a fetch included an extra root")

	plain, err := s.roots(coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: "/work/plain"})
	require.NoError(t, err)
	assert.Equal(t, []nodesync.Root{{Dir: "/work/plain", Target: "/work/plain"}}, plain)

	libConfig := writeSyncConfig(t, policy, lib, "include /etc\n")
	_, err = s.roots(push)
	_, isConfig := errors.AsType[*syncConfigError](err)
	assert.True(t, isConfig, "an extra root's bad configuration is a configuration error: %v", err)
	roots, err = s.roots(fetch)
	require.NoError(t, err, "an extra root's bad configuration blocked a fetch")
	assert.Equal(t, []nodesync.Root{appRoot}, roots)

	require.NoError(t, os.Chmod(libConfig, 0o620))
	_, err = s.roots(push)
	require.ErrorContains(t, err, "must not be able to write")
	roots, err = s.roots(fetch)
	require.NoError(t, err, "an extra root's unreadable configuration blocked a fetch")
	assert.Equal(t, []nodesync.Root{appRoot}, roots)

	s.policyDir = func() (string, error) { return "", errors.New("no configuration directory") }
	_, err = s.roots(push)
	_, isConfig = errors.AsType[*syncConfigError](err)
	assert.True(t, isConfig, "a missing policy directory is a configuration error: %v", err)
}

func TestProjectSyncerRootsFromSubdirectory(t *testing.T) {
	requireGit(t)
	repo := newTestRepo(t, map[string]string{"README.md": "app\n"})
	sub := filepath.Join(repo, "sub", "dir")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	lib := filepath.Join(t.TempDir(), "lib")
	policy := syncPolicyDir(t)
	writeSyncConfig(t, policy, repo, "include .env\nroot "+lib+"\n")
	writeSyncConfig(t, policy, sub, "include never\n")
	s := &projectSyncer{policyDir: staticPolicyDir(policy), targetDir: func(_ coord.Peer, dir string) string { return "/node" + dir }}
	repoRoot := nodesync.Root{Dir: repo, Target: "/node" + repo, Include: []string{".env"}}

	for _, dir := range []string{sub, repo} {
		roots, err := s.roots(coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: dir})
		require.NoError(t, err)
		assert.Equal(t, []nodesync.Root{repoRoot, {Dir: lib, Target: "/node" + lib}}, roots, "push from %s", dir)

		roots, err = s.roots(coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncFetch, Directory: dir})
		require.NoError(t, err)
		assert.Equal(t, []nodesync.Root{repoRoot}, roots, "fetch from %s", dir)
	}
}

func TestSyncError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		code, msg string
	}{
		{"unsupported project", &nodesync.Error{Code: nodesync.CodeUnsupportedProject, Message: "/a is a shallow clone"}, nodesync.CodeUnsupportedProject, "/a is a shallow clone"},
		{"in use", &nodesync.Error{Code: nodesync.CodeInUse, Message: "instance x is running"}, nodesync.CodeInUse, "instance x is running"},
		{"not a mirror", &nodesync.Error{Code: nodesync.CodeNotAMirror, Message: "/a isn't empty"}, nodesync.CodeNotAMirror, "/a isn't empty"},
		{"invalid request", &nodesync.Error{Code: nodesync.CodeInvalidRequest, Message: "bad path"}, nodesync.CodeInvalidRequest, "bad path"},
		{"incompatible", &nodesync.Error{Code: nodesync.CodeIncompatible, Message: "old Tau"}, nodesync.CodeIncompatible, "old Tau"},
		{"failed", &nodesync.Error{Code: nodesync.CodeFailed, Message: "git broke"}, coord.CodeSyncFailed, "git broke"},
		{"wrapped", fmt.Errorf("push /a: %w", &nodesync.Error{Code: nodesync.CodeInUse, Message: "busy"}), nodesync.CodeInUse, "busy"},
		{"node session", fmt.Errorf("read reply: %w", &coord.PeerDialError{State: coord.NodeAuthFailed, Err: errors.New(msgSSHAuth), Diagnostic: "ssh: user@secret-host: raw output"}), coord.CodeUnavailable, msgSSHAuth},
		{"configuration", &syncConfigError{err: errors.New("/p/sync/x:2: unknown directive")}, coord.CodeSyncFailed, "/p/sync/x:2: unknown directive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := errors.AsType[*coord.Error](syncError("build", tc.err))
			require.True(t, ok, "syncError(%v) isn't a *coord.Error", tc.err)
			assert.Equal(t, tc.code, got.Code)
			assert.Equal(t, tc.msg, got.Message)
			assert.NotContains(t, got.Message, "secret-host", "the diagnostic reached the client")
		})
	}
	other := errors.New("something else")
	assert.Same(t, other, syncError("build", other))
}

func TestProjectSyncerRefusesBeforeDialing(t *testing.T) {
	policy := syncPolicyDir(t)
	writeSyncConfig(t, policy, "/work/app", "include /etc/passwd\n")
	s := &projectSyncer{policyDir: staticPolicyDir(policy), storeDir: "/store", dial: refusingDialer(t), targetDir: nodeProjectDir}

	_, err := s.syncProject(t.Context(), coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: "/work/app"})
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, coord.CodeSyncFailed, e.Code)
	assert.Contains(t, e.Message, "relative to the project")

	_, err = s.syncProject(t.Context(), coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: "sideways", Directory: "/work/app"})
	e, ok = errors.AsType[*coord.Error](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, coord.CodeInvalidFrame, e.Code)
}

func TestProjectSyncerReportsSessionFailure(t *testing.T) {
	s := &projectSyncer{
		policyDir: staticPolicyDir(syncPolicyDir(t)),
		storeDir:  "/store",
		targetDir: nodeProjectDir,
		dial: func(context.Context, coord.Peer) (io.ReadWriteCloser, error) {
			return nil, nodeLinkError(coord.NodeUnreachable, msgSSHUnreachable, "ssh: connect to host secret-host port 22")
		},
	}
	_, err := s.syncProject(t.Context(), coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncFetch, Directory: "/work/app"})
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, coord.CodeUnavailable, e.Code)
	assert.Equal(t, msgSSHUnreachable, e.Message)
}

func TestSyncReport(t *testing.T) {
	got := syncReport([]nodesync.RootReport{
		{Dir: "/a", Target: "/t/a", Snapshot: "abc", Files: 3, Bytes: 794, Captured: "c1", Kept: "k1", Dropped: []string{"d1", "d2"}},
		{Dir: "/b", Target: "/t/b", Snapshot: "def", Unchanged: true},
		{Dir: "/c", Target: "/t/c", Snapshot: "fed", Bytes: 12, Captured: "c2", Fetched: "refs/tau/build/c2"},
	})
	assert.Equal(t, coord.SyncReport{Roots: []coord.SyncRoot{
		{Directory: "/a", Target: "/t/a", Snapshot: "abc", Files: 3, Bytes: 794, Captured: "c1", Kept: "k1", Dropped: []string{"d1", "d2"}},
		{Directory: "/b", Target: "/t/b", Snapshot: "def", Unchanged: true},
		{Directory: "/c", Target: "/t/c", Snapshot: "fed", Bytes: 12, Captured: "c2", Fetched: "refs/tau/build/c2"},
	}}, got)
	assert.NotNil(t, syncReport(nil).Roots)
}

func TestInstanceUsing(t *testing.T) {
	// The node's engine passes the directory's real path.
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(base, "home")
	mirror := filepath.Join(base, "mirror")
	work := filepath.Join(base, "work")
	link := filepath.Join(base, "link")
	for _, dir := range []string{filepath.Join(mirror, ".git"), filepath.Join(mirror, "pkg"), filepath.Join(work, ".git"), filepath.Join(work, "app"), filepath.Join(base, "elsewhere")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	require.NoError(t, os.Symlink(mirror, link))
	loop := filepath.Join(base, "loop")
	require.NoError(t, os.Symlink("loop", loop))
	for _, tc := range []struct {
		name      string
		instances []coord.Instance
		dir       string
		want      string
	}{
		{name: "in the directory", dir: mirror, instances: []coord.Instance{{ID: "i1", Name: "fixer", CWD: mirror}}, want: "instance fixer is running in " + mirror},
		{name: "in a subdirectory", dir: mirror, instances: []coord.Instance{{ID: "i2", CWD: filepath.Join(mirror, "pkg")}}, want: "instance i2 is running in " + mirror},
		{name: "in a parent project", dir: filepath.Join(work, "app"), instances: []coord.Instance{{ID: "i3", CWD: work}}, want: "instance i3 is running in " + work},
		{name: "exited", dir: mirror, instances: []coord.Instance{{ID: "i4", CWD: mirror, LinkState: coord.LinkExited}}},
		{name: "disconnected still counts", dir: mirror, instances: []coord.Instance{{ID: "i5", CWD: mirror, LinkState: coord.LinkDisconnected}}, want: "instance i5"},
		{name: "unrelated", dir: mirror, instances: []coord.Instance{{ID: "i6", CWD: filepath.Join(base, "elsewhere")}}},
		{name: "no instances", dir: mirror},
		{name: "no directory", dir: mirror, instances: []coord.Instance{{ID: "i7"}}, want: errInstancesUnchecked.Error()},
		{name: "through a symlink", dir: mirror, instances: []coord.Instance{{ID: "i8", Name: "linked", CWD: filepath.Join(link, "pkg")}}, want: "instance linked is running in " + link},
		{name: "directory gone", dir: mirror, instances: []coord.Instance{{ID: "i9", CWD: filepath.Join(base, "gone")}}},
		{name: "directory gone at the target", dir: filepath.Join(base, "gone"), instances: []coord.Instance{{ID: "i10", CWD: filepath.Join(base, "gone")}}, want: "instance i10 is running in " + filepath.Join(base, "gone")},
		{name: "directory gone is compared cleaned", dir: filepath.Join(base, "gone"), instances: []coord.Instance{{ID: "i11", CWD: base + "/elsewhere/../gone/wt"}}, want: "instance i11 is running in"},
		{name: "directory unresolvable", dir: mirror, instances: []coord.Instance{{ID: "i12", CWD: loop}}, want: errInstancesUnchecked.Error()},
		{name: "on another node", dir: mirror, instances: []coord.Instance{{ID: "i13", CWD: mirror, Node: "n64"}}},
		{name: "same instance on this machine", dir: mirror, instances: []coord.Instance{{ID: "i13", CWD: mirror}}, want: "instance i13 is running in " + mirror},
		{name: "another node's instance doesn't hide this one", dir: mirror, instances: []coord.Instance{{ID: "i14", CWD: mirror, Node: "n64"}, {ID: "i15", CWD: mirror}}, want: "instance i15 is running in " + mirror},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := instanceUsing(tc.instances, tc.dir, home, filepath.Join(base, "policy"), filepath.Join(base, "state"))
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestInstanceUsingExtraRoots(t *testing.T) {
	r, base, lib, _ := testNodeRunner(t)
	home := filepath.Join(base, "home")
	app, other, broken := filepath.Join(base, "app"), filepath.Join(base, "other"), filepath.Join(base, "broken")
	for _, dir := range []string{app, other, broken} {
		require.NoError(t, os.Mkdir(dir, 0o700))
	}
	require.NoError(t, writeGrants(r.policyDir, app, []string{lib}))
	require.NoError(t, os.WriteFile(grantsPath(r.policyDir, broken), []byte("not a list of roots\n"), 0o600))

	for _, tc := range []struct {
		name      string
		instances []coord.Instance
		dir       string
		want      string
	}{
		{
			name: "push of the extra root", dir: lib, instances: []coord.Instance{{ID: "i1", Name: "fixer", CWD: app}},
			want: "instance fixer in " + app + " uses " + lib + " as an extra root; stop it before syncing",
		},
		{name: "push of an unrelated directory", dir: other, instances: []coord.Instance{{ID: "i2", CWD: app}}},
		{name: "exited", dir: lib, instances: []coord.Instance{{ID: "i3", CWD: app, LinkState: coord.LinkExited}}},
		{name: "on another node", dir: lib, instances: []coord.Instance{{ID: "i4", CWD: app, Node: "n64"}}},
		{name: "grants unreadable", dir: other, instances: []coord.Instance{{ID: "i5", CWD: broken}}, want: errInstancesUnchecked.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := instanceUsing(tc.instances, tc.dir, home, r.policyDir, r.stateDir)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestInstanceUsingMirrorUnderGitFile(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	lib := filepath.Join(base, "lib")
	syncMirror(t, r.stateDir, lib)
	require.NoError(t, writeGrants(r.policyDir, mirror, []string{lib}))
	sub := filepath.Join(mirror, "sub")
	plantGitFile(t, sub, filepath.Join(base, "elsewhere"))

	err := instanceUsing([]coord.Instance{{ID: "i1", Name: "fixer", CWD: sub}}, lib, filepath.Join(base, "home"), r.policyDir, r.stateDir)

	require.ErrorContains(t, err, "instance fixer in "+mirror+" uses "+lib+" as an extra root; stop it before syncing")
}

func TestInstanceUsingRecordedMirror(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, sub, other string)
	}{
		{"its directory became a link into another mirror", func(t *testing.T, sub, other string) {
			require.NoError(t, os.RemoveAll(sub))
			require.NoError(t, os.Symlink(other, sub))
		}},
		{"its directory became a link to a project outside every mirror", func(t *testing.T, sub, _ string) {
			outside := filepath.Join(filepath.Dir(filepath.Dir(sub)), "outside")
			require.NoError(t, os.MkdirAll(filepath.Join(outside, ".git"), 0o700))
			require.NoError(t, os.RemoveAll(sub))
			require.NoError(t, os.Symlink(outside, sub))
		}},
		{"its directory is gone", func(t *testing.T, sub, _ string) {
			require.NoError(t, os.RemoveAll(sub))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, base, mirror, _ := testNodeRunner(t)
			other := filepath.Join(base, "other")
			syncMirror(t, r.stateDir, other)
			sub := filepath.Join(mirror, "sub")
			require.NoError(t, os.Mkdir(sub, 0o700))
			home := filepath.Join(base, "home")
			instances := []coord.Instance{{ID: "i1", Name: "fixer", CWD: sub}}
			tc.change(t, sub, other)

			err := instanceUsing(instances, mirror, home, r.policyDir, r.stateDir)
			require.ErrorContains(t, err, "instance fixer is running in "+mirror+"; stop it before syncing")
			require.NoError(t, instanceUsing(instances, other, home, r.policyDir, r.stateDir),
				"the mirror the instance's directory now leads to was counted as in use")
		})
	}
}

func TestMirrorInUseFailsClosed(t *testing.T) {
	dir := t.TempDir()
	err := mirrorInUse(filepath.Join(dir, "missing.sock"), filepath.Join(dir, "policy"), filepath.Join(dir, "state"))(t.Context(), "/work/app")
	require.ErrorIs(t, err, errInstancesUnchecked)
}

func TestMirrorStateDir(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	for _, tc := range []struct{ state, want string }{
		{"/var/state", "/var/state/tau/mirrors"},
		{"", "/home/u/.local/state/tau/mirrors"},
		{"relative/state", "/home/u/.local/state/tau/mirrors"},
	} {
		t.Setenv("XDG_STATE_HOME", tc.state)
		got, err := mirrorStateDir()
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, "XDG_STATE_HOME=%q", tc.state)
	}
}

func TestNodeMirrorRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "without --stdio", args: []string{"mirror"}, want: "--stdio"},
		{name: "with a positional argument", args: []string{"mirror", "--stdio", "extra"}, want: "--stdio"},
		// The package's TestMain marks every test as sandboxed.
		{name: "inside a sandbox", args: []string{"mirror", "--stdio"}, want: "inside a sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withStdin(t, `{"tau_sync":1}`+"\n")
			out, err := runNodeCommand(t, tc.args...)
			require.Error(t, err)
			assert.Equal(t, ExitUserError, nodeExitCode(t, err))
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, out, "the mirror answered on standard output")
		})
	}
}

func TestNodeSyncArguments(t *testing.T) {
	for _, verb := range []string{"sync", "fetch"} {
		for _, args := range [][]string{{verb}, {verb, "build", "web"}, {verb, "Bad"}, {verb, "local"}} {
			_, err := runNodeCommand(t, args...)
			require.Error(t, err, "tau node %v", args)
			assert.Equal(t, ExitUserError, nodeExitCode(t, err), "tau node %v", args)
		}
	}
}

func TestNodeSyncWithoutCoordinator(t *testing.T) {
	project := t.TempDir()
	path := filepath.Join(t.TempDir(), "missing.sock")
	for _, verb := range []string{"sync", "fetch"} {
		_, err := runNodeCommand(t, verb, "build", "--project", project, "--socket", path)
		require.Error(t, err)
		assert.Equal(t, ExitSubsystemError, nodeExitCode(t, err))
		assert.Contains(t, err.Error(), "isn't running")
	}
}

func TestNodeSyncOnDaemonWithoutSync(t *testing.T) {
	path := startNodeCoordinator(t)
	for _, verb := range []string{"sync", "fetch"} {
		_, err := runNodeCommand(t, verb, "build", "--project", t.TempDir(), "--socket", path)
		require.Error(t, err)
		assert.Equal(t, ExitSubsystemError, nodeExitCode(t, err))
		assert.Equal(t, "The running daemon doesn't offer sync. Restart tau daemon; if that doesn't help, see its log.", err.Error())
	}
}

func TestNodeFetchRefusesBadSnapshotBeforeDialing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sock")
	for _, name := range []string{"has space", "../../etc", "refs/tau/x", strings.Repeat("a", 65), "name\x1b[2J"} {
		_, err := runNodeCommand(t, "fetch", "build", "--snapshot", name, "--project", t.TempDir(), "--socket", path)
		require.Error(t, err, "--snapshot %q", name)
		assert.Equal(t, ExitUserError, nodeExitCode(t, err), "--snapshot %q reached the daemon: %v", name, err)
		assert.Contains(t, err.Error(), "snapshot name")
		assert.NotContains(t, err.Error(), "\x1b")
	}
}

// startSyncCoordinator runs a coordinator that syncs with fn, and whose node
// build is another coordinator on this machine. It returns the coordinator's
// socket once build is connected.
func startSyncCoordinator(t *testing.T, fn coord.ProjectSyncFunc) string {
	t.Helper()
	node := startNodeCoordinator(t, coord.WithLocalNode(func() coord.Node {
		return coord.Node{NodeID: "id-build", Git: true}
	}))
	path := startNodeCoordinator(t,
		coord.WithLocalNode(func() coord.Node { return coord.Node{NodeID: "id-origin"} }),
		coord.WithPeers(
			func() ([]coord.Peer, error) { return []coord.Peer{{Name: "build", Destination: "build"}}, nil },
			func(ctx context.Context, _ coord.Peer) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", node)
			},
		),
		coord.WithProjectSync(fn),
	)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		client, err := rpcclient.NewCoordinatedClient(t.Context(), path)
		if !assert.NoError(c, err) {
			return
		}
		defer func() { assert.NoError(c, client.Close()) }()
		nodes, err := client.ListNodes(t.Context())
		assert.NoError(c, err)
		assert.True(c, slices.ContainsFunc(nodes, func(n coord.Node) bool {
			return n.Name == "build" && n.State == coord.NodeConnected && n.Git
		}), "build isn't connected: %+v", nodes)
	}, time.Second, 10*time.Millisecond)
	return path
}

func TestNodeFetchSendsSnapshot(t *testing.T) {
	requests := make(chan coord.SyncRequest, 1)
	path := startSyncCoordinator(t, func(_ context.Context, req coord.SyncRequest) (coord.SyncReport, error) {
		requests <- req
		return coord.SyncReport{Roots: []coord.SyncRoot{{
			Directory: req.Directory, Target: req.Directory, Bytes: 12300, Captured: req.Capture,
			Fetched: "refs/tau/build/" + req.Capture, Dropped: []string{"20261220T101500Z-0a1b2c3d"},
		}}, DurationMS: 2400}, nil
	})
	project := t.TempDir()
	const name = "20261228T081500Z-1a2b3c4d"

	out, err := runNodeCommand(t, "fetch", "build", "--snapshot", name, "--project", project, "--socket", path)

	require.NoError(t, err)
	req := <-requests
	assert.Equal(t, coord.SyncFetch, req.Action)
	assert.Equal(t, name, req.Capture, "the snapshot didn't reach the daemon")
	assert.Equal(t, project, req.Directory)
	assert.Contains(t, out, "Fetched "+name+" from build (12.3 kB) as\n")
	assert.Contains(t, out, "Dropped old snapshot 20261220T101500Z-0a1b2c3d\n")
	assert.Contains(t, out, "Fetched in 2.4 s.\n")
	assert.Contains(t, out, "  git -C "+shellQuote(project)+" diff refs/tau/build/"+name+"^ ", "the hint from outside the project doesn't name it")
}

func TestFetchWorkDir(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	project := filepath.Join(base, "app")
	sub := filepath.Join(project, "pkg")
	link := filepath.Join(base, "link")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	require.NoError(t, os.Symlink(project, link))

	t.Chdir(project)
	assert.Equal(t, project, fetchWorkDir(project))
	assert.Equal(t, link, fetchWorkDir(link), "a project opened through a symlink isn't the working directory")
	t.Chdir(sub)
	assert.Equal(t, sub, fetchWorkDir(project))
	t.Chdir(link)
	assert.Equal(t, project, fetchWorkDir(project), "a working directory reached through a symlink isn't the project")
}

func TestNodeSyncInterrupted(t *testing.T) {
	started := make(chan struct{}, 1)
	path := startSyncCoordinator(t, func(ctx context.Context, _ coord.SyncRequest) (coord.SyncReport, error) {
		started <- struct{}{}
		<-ctx.Done()
		return coord.SyncReport{}, ctx.Err()
	})
	for verb, want := range map[string]string{
		"sync":  "Sync interrupted. The node may hold part of it; run the sync again.",
		"fetch": "Fetch interrupted. Run the fetch again.",
	} {
		t.Run(verb, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				select {
				case <-started:
					cancel()
				case <-ctx.Done():
				}
			}()
			cmd := newRootCommand()
			cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
			// Each run gets its own project, so the coordinator can't still be
			// ending the previous sync of the same directory.
			err := cmd.Run(ctx, []string{"tau", "node", verb, "build", "--project", t.TempDir(), "--socket", path})
			require.Error(t, err)
			assert.Equal(t, ExitSIGINT, nodeExitCode(t, err))
			assert.Contains(t, err.Error(), want)
			assert.NotContains(t, err.Error(), "context canceled")
		})
	}
}

func TestWriteSyncReport(t *testing.T) {
	report := coord.SyncReport{Roots: []coord.SyncRoot{
		{
			Directory: "/home/user/project", Target: "/home/user/project", Snapshot: "7fcdbe6d0123456789abcdef0123456789abcdef",
			Files: 3, Bytes: 794, Captured: "20261228T064512Z-576ecf0c", Kept: "20261228T064512Z-9a8b7c6d",
			Dropped: []string{"20261220T101500Z-0a1b2c3d"},
		},
		{Directory: "/home/user/other", Target: "/home/user/other", Snapshot: "0123456789abcdef0123456789abcdef01234567", Unchanged: true},
	}, DurationMS: 600}
	var out strings.Builder
	writeSyncReport(&out, "build", "/home/user/project", report)
	assert.Equal(t, `/home/user/project -> build:/home/user/project
  3 files, 794 B sent (snapshot 7fcdbe6d)
  build had changes there; saved as 20261228T064512Z-576ecf0c
  Get them with: tau node fetch build --snapshot 20261228T064512Z-576ecf0c
  build's own commits are kept there under refs/tau/kept/20261228T064512Z-9a8b7c6d
  dropped old snapshot 20261220T101500Z-0a1b2c3d
/home/user/other -> build:/home/user/other
  unchanged
Synced in 0.6 s.
`, out.String())

	out.Reset()
	writeSyncReport(&out, "build", "/home/user/project", coord.SyncReport{Roots: []coord.SyncRoot{
		{Directory: "/home/user/other lib", Target: "/home/user/other lib", Snapshot: "abcdef0123", Files: 1, Bytes: 12300, Captured: "20261228T064512Z-576ecf0c"},
	}, DurationMS: 1340})
	assert.Contains(t, out.String(), "  1 file, 12.3 kB sent (snapshot abcdef01)\n")
	assert.Contains(t, out.String(), "  Get them with: tau node fetch build --snapshot 20261228T064512Z-576ecf0c --project '/home/user/other lib'\n")
	assert.NotContains(t, out.String(), "refs/tau/kept/", "a root without kept commits mentioned them")
	assert.Contains(t, out.String(), "Synced in 1.3 s.\n")

	out.Reset()
	writeSyncReport(&out, "build", "", coord.SyncReport{Roots: []coord.SyncRoot{
		{Directory: "/home/user/project", Target: "/home/user/project", Snapshot: "abcdef0123", Files: 1, Bytes: 10, Captured: "20261228T064512Z-576ecf0c"},
	}, DurationMS: 100})
	assert.Contains(t, out.String(), "  Get them with: tau node fetch build --snapshot 20261228T064512Z-576ecf0c --project /home/user/project\n",
		"without a current project the hint left out --project")
}

func TestFetchHintProject(t *testing.T) {
	const synced = "/home/user/project"
	assert.Equal(t, synced, fetchHintProject("", synced), "the project of the working directory")
	assert.Empty(t, fetchHintProject(synced, synced), "a project named with --project")
	assert.Empty(t, fetchHintProject("../other", synced), "a project named with --project")
}

func TestWriteFetchReport(t *testing.T) {
	const project = "/home/user/project"
	fetched := func(dir string) coord.SyncReport {
		return coord.SyncReport{Roots: []coord.SyncRoot{{
			Directory: dir, Target: dir, Snapshot: "576ecf0c0123456789abcdef0123456789abcdef",
			Bytes: 12300, Captured: "20261228T064512Z-576ecf0c", Fetched: "refs/tau/build/20261228T064512Z-576ecf0c",
			Dropped: []string{"20261220T101500Z-0a1b2c3d"},
		}}, DurationMS: 2400}
	}
	var out strings.Builder
	writeFetchReport(&out, "build", project, project, fetched(project))
	assert.Equal(t, `Fetched 20261228T064512Z-576ecf0c from build (12.3 kB) as
  refs/tau/build/20261228T064512Z-576ecf0c
See what build changed after the sync it was captured from:
  git diff refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c
Apply those changes to your working tree:
  git diff --binary refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c | git apply
If git says the patch does not apply, your edits overlap build's. Commit yours, then merge:
  git diff --binary refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c | git apply --3way
Dropped old snapshot 20261220T101500Z-0a1b2c3d
Fetched in 2.4 s.
`, out.String())
	assert.NotContains(t, out.String(), "git restore", "the hint overwrites local edits")

	for _, wd := range []string{project + "/pkg", "/elsewhere", ""} {
		out.Reset()
		writeFetchReport(&out, "build", project, wd, fetched(project))
		assert.Contains(t, out.String(), `
  git -C '/home/user/project' diff refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c
`, "working directory %q", wd)
		assert.Contains(t, out.String(), `
  git -C '/home/user/project' diff --binary refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c | git -C '/home/user/project' apply
`, "working directory %q", wd)
		assert.Contains(t, out.String(), `
  git -C '/home/user/project' diff --binary refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c | git -C '/home/user/project' apply --3way
`, "working directory %q", wd)
		assert.NotRegexp(t, `(?m)(^  | \| )git (diff|apply)`, out.String(), "a git command without -C, from working directory %q", wd)
	}

	const odd = "/home/user/it's a project"
	out.Reset()
	writeFetchReport(&out, "build", odd, "/home/user", fetched(odd))
	assert.Contains(t, out.String(), `
  git -C '/home/user/it'\''s a project' diff --binary refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c | git -C '/home/user/it'\''s a project' apply
`)

	for _, report := range []coord.SyncReport{
		{Roots: []coord.SyncRoot{{Directory: project, Target: project}}, DurationMS: 300},
		{DurationMS: 300},
	} {
		out.Reset()
		writeFetchReport(&out, "build", project, "/elsewhere", report)
		assert.Equal(t, "build has no changes to fetch for /home/user/project.\nFetched in 0.3 s.\n", out.String())
	}

	out.Reset()
	writeFetchReport(&out, "build", project, project, coord.SyncReport{Roots: []coord.SyncRoot{{
		Directory: project, Target: project, Dropped: []string{"20261220T101500Z-0a1b2c3d"},
	}}, DurationMS: 1340})
	assert.Equal(t, "build has no changes to fetch for /home/user/project.\nDropped old snapshot 20261220T101500Z-0a1b2c3d\nFetched in 1.3 s.\n", out.String(),
		"a fetch with nothing to bring back hid the snapshots the node dropped")
}

func TestSyncOutputNeutralizesControlCharacters(t *testing.T) {
	hostile := coord.SyncRoot{
		Directory: "/a\x1b[2J", Target: "/b\x1b]0;owned\x07", Snapshot: "\x1b[31mabcdef", Files: 2, Bytes: 5,
		Captured: "c\x1b[1A", Kept: "k\x1b[1A", Dropped: []string{"\x1b[2Kd"}, Fetched: "refs/tau/build/\x1b[0m",
	}
	var out strings.Builder
	writeSyncReport(&out, "build", "/a", coord.SyncReport{Roots: []coord.SyncRoot{hostile}})
	writeFetchReport(&out, "build", "/a", "/a", coord.SyncReport{Roots: []coord.SyncRoot{hostile}})
	writeFetchReport(&out, "build", "/a\x1b[2J", "/b", coord.SyncReport{Roots: []coord.SyncRoot{hostile}})
	assert.NotContains(t, out.String(), "\x1b", "an escape sequence reached the terminal")
	assert.NotContains(t, out.String(), "\x07")
}

func TestFormatBytes(t *testing.T) {
	for _, tc := range []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{794, "794 B"},
		{999, "999 B"},
		{1000, "1.0 kB"},
		{12300, "12.3 kB"},
		{2_500_000, "2.5 MB"},
		{3_000_000_000, "3.0 GB"},
		{5_000_000_000_000_000, "5000.0 TB"},
	} {
		assert.Equal(t, tc.want, formatBytes(tc.n), "formatBytes(%d)", tc.n)
	}
}

// pipeSession is the origin's end of an in-process sync session.
type pipeSession struct {
	io.Reader
	io.Writer
	closers []io.Closer
}

func (p *pipeSession) Close() error {
	var errs []error
	for _, c := range p.closers {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=Test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgSign=false", "-c", "init.defaultBranch=main",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return string(out)
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't on PATH")
	}
}

// newTestRepo returns a git work tree whose one commit holds files.
func newTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	runTestGit(t, dir, "init", "-q")
	runTestGit(t, dir, "add", "-A")
	runTestGit(t, dir, "commit", "-q", "-m", "initial")
	return dir
}

func newTestServer(stateDir string) *nodesync.Server {
	return &nodesync.Server{
		StateDir: stateDir,
		InUse:    func(context.Context, string) error { return nil },
		Grant:    func(context.Context, string, []string) error { return nil },
	}
}

// serverSyncer returns a syncer whose node end is srv, served in this
// process. Both ends share this machine, so a directory can't be its own
// target; targets maps each synced directory to its mirror. wait waits for
// every session to end and returns their errors.
func serverSyncer(t *testing.T, srv *nodesync.Server, policy string, targets map[string]string) (s *projectSyncer, wait func() error) {
	t.Helper()
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		serveErrs []error
	)
	s = &projectSyncer{
		policyDir: staticPolicyDir(policy),
		storeDir:  filepath.Join(t.TempDir(), "store"),
		targetDir: func(_ coord.Peer, dir string) string { return targets[dir] },
		dial: func(context.Context, coord.Peer) (io.ReadWriteCloser, error) {
			serverIn, originOut := io.Pipe()
			originIn, serverOut := io.Pipe()
			wg.Go(func() {
				err := srv.Serve(t.Context(), serverIn, serverOut)
				assert.NoError(t, serverOut.Close())
				assert.NoError(t, serverIn.Close())
				mu.Lock()
				defer mu.Unlock()
				serveErrs = append(serveErrs, err)
			})
			return &pipeSession{Reader: originIn, Writer: originOut, closers: []io.Closer{originOut, originIn}}, nil
		},
	}
	return s, func() error {
		wg.Wait()
		mu.Lock()
		defer mu.Unlock()
		return errors.Join(serveErrs...)
	}
}

// syncMirror makes target a mirror that sync on this machine manages, with
// its state in stateDir.
func syncMirror(t *testing.T, stateDir, target string) {
	t.Helper()
	project := newTestRepo(t, map[string]string{"README.md": "lib\n"})
	s, wait := serverSyncer(t, newTestServer(stateDir), syncPolicyDir(t), map[string]string{project: target})
	_, err := s.syncProject(t.Context(), coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: project})
	require.NoError(t, err)
	require.NoError(t, wait())
}

func TestProjectSyncerPushesThroughServer(t *testing.T) {
	requireGit(t)
	project := newTestRepo(t, map[string]string{".gitignore": ".env\n", "README.md": "hello\n", ".env": "TOKEN=1\n"})
	policy := syncPolicyDir(t)
	writeSyncConfig(t, policy, project, "include .env\n")
	target := filepath.Join(t.TempDir(), "mirror")

	var granted []string
	srv := newTestServer(filepath.Join(t.TempDir(), "state"))
	srv.Grant = func(_ context.Context, dir string, roots []string) error {
		granted = append(append(granted, dir), roots...)
		return nil
	}
	s, wait := serverSyncer(t, srv, policy, map[string]string{project: target})

	report, err := s.syncProject(t.Context(), coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: project})
	require.NoError(t, err)
	require.NoError(t, wait(), "the session must end cleanly once the sync closes it")

	require.Len(t, report.Roots, 1)
	assert.Equal(t, project, report.Roots[0].Directory)
	assert.Equal(t, target, report.Roots[0].Target)
	assert.NotEmpty(t, report.Roots[0].Snapshot)
	assert.Positive(t, report.Roots[0].Files)
	for name, want := range map[string]string{"README.md": "hello\n", ".env": "TOKEN=1\n"} {
		data, err := os.ReadFile(filepath.Join(target, name))
		require.NoError(t, err, "%s didn't arrive", name)
		assert.Equal(t, want, string(data))
	}
	assert.Equal(t, []string{target}, granted, "the project was granted extra roots it doesn't have")
}

func TestProjectSyncerFetchesNamedCapture(t *testing.T) {
	requireGit(t)
	project := newTestRepo(t, map[string]string{"README.md": "hello\n"})
	target := filepath.Join(t.TempDir(), "mirror")
	s, wait := serverSyncer(t, newTestServer(filepath.Join(t.TempDir(), "state")), syncPolicyDir(t), map[string]string{project: target})
	push := coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: project}
	_, err := s.syncProject(t.Context(), push)
	require.NoError(t, err)
	var captures []string
	for _, edit := range []string{"first edit\n", "second edit\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(target, "README.md"), []byte(edit), 0o600))
		report, err := s.syncProject(t.Context(), push)
		require.NoError(t, err)
		require.Len(t, report.Roots, 1)
		require.NotEmpty(t, report.Roots[0].Captured, "the push didn't capture %q", edit)
		captures = append(captures, report.Roots[0].Captured)
	}

	// The older capture: the newest would be the second.
	report, err := s.syncProject(t.Context(), coord.SyncRequest{
		Peer: coord.Peer{Name: "build"}, Action: coord.SyncFetch, Directory: project, Capture: captures[0],
	})

	require.NoError(t, err)
	require.NoError(t, wait())
	require.Len(t, report.Roots, 1)
	ref := "refs/tau/build/" + captures[0]
	assert.Equal(t, captures[0], report.Roots[0].Captured)
	assert.Equal(t, ref, report.Roots[0].Fetched)
	assert.Equal(t, "first edit\n", runTestGit(t, project, "show", ref+":README.md"))
}

func TestProjectSyncerNamesCaptureBeforeFailure(t *testing.T) {
	requireGit(t)
	project := newTestRepo(t, map[string]string{"README.md": "app\n"})
	lib := newTestRepo(t, map[string]string{"README.md": "lib\n"})
	policy := syncPolicyDir(t)
	writeSyncConfig(t, policy, project, "root "+lib+"\n")
	mirrors := t.TempDir()
	target := filepath.Join(mirrors, "app")
	var busy atomic.Bool
	srv := newTestServer(filepath.Join(t.TempDir(), "state"))
	srv.InUse = func(_ context.Context, dir string) error {
		if busy.Load() && filepath.Base(dir) == "lib" {
			return errors.New("instance fixer is running in lib")
		}
		return nil
	}
	s, wait := serverSyncer(t, srv, policy, map[string]string{project: target, lib: filepath.Join(mirrors, "lib")})
	push := coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: project}
	_, err := s.syncProject(t.Context(), push)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(target, "README.md"), []byte("node edit\n"), 0o600))
	busy.Store(true)
	_, err = s.syncProject(t.Context(), push)

	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, nodesync.CodeInUse, e.Code)
	assert.Regexp(t, `^[^\n]*instance fixer is running in lib[^\n]*\. Before that, build's changes in `+
		regexp.QuoteMeta(project)+` were saved as [0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}\. Synced before the failure: `+
		regexp.QuoteMeta(project)+`\.$`, e.Message)
	require.ErrorContains(t, wait(), "fixer", "the node didn't refuse the extra root")
}

func TestFinishedRootsError(t *testing.T) {
	reports := []nodesync.RootReport{
		{Dir: "/home/u/app", Captured: "20261228T081500Z-1a2b3c4d"},
		{Dir: "/home/u/lib", Kept: "20261228T081500Z-5e6f7a8b"},
		{Dir: "/home/u/plain"},
	}
	err := finishedRootsError(&coord.Error{Code: nodesync.CodeInUse, Message: "instance x is running\nin /home/u/other"}, "n64", reports)
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, nodesync.CodeInUse, e.Code)
	assert.Equal(t, "instance x is running | in /home/u/other."+
		" Before that, n64's changes in /home/u/app were saved as 20261228T081500Z-1a2b3c4d."+
		" Before that, n64's own commits in /home/u/lib were kept under refs/tau/kept/20261228T081500Z-5e6f7a8b."+
		" Synced before the failure: /home/u/app, /home/u/lib, /home/u/plain.", e.Message)

	plain := errors.New("connection lost")
	e, ok = errors.AsType[*coord.Error](finishedRootsError(plain, "n64", reports[:1]))
	require.True(t, ok)
	assert.Equal(t, coord.CodeSyncFailed, e.Code)
	assert.Equal(t, "connection lost. Before that, n64's changes in /home/u/app were saved as 20261228T081500Z-1a2b3c4d."+
		" Synced before the failure: /home/u/app.", e.Message)

	e, ok = errors.AsType[*coord.Error](finishedRootsError(plain, "n64", reports[2:]))
	require.True(t, ok)
	assert.Equal(t, "connection lost. Synced before the failure: /home/u/plain.", e.Message,
		"a root that saved nothing went unmentioned")
	assert.Same(t, plain, finishedRootsError(plain, "n64", nil))
}

func TestFinishedRootsErrorNamesEverySyncedRoot(t *testing.T) {
	reports := []nodesync.RootReport{
		{Dir: "/home/u/app", Files: 3},
		{Dir: "/home/u/lib", Unchanged: true},
	}
	err := finishedRootsError(&coord.Error{Code: nodesync.CodeInUse, Message: "instance fixer is running in /home/u/tools"}, "n64", reports)
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, nodesync.CodeInUse, e.Code)
	assert.Equal(t, "instance fixer is running in /home/u/tools. Synced before the failure: /home/u/app, /home/u/lib.", e.Message)
}
