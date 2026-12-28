package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/losinggeneration/tau/internal/nodesync"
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

	for _, action := range []string{coord.SyncPush, coord.SyncFetch} {
		roots, err := s.roots(coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: action, Directory: project})
		require.NoError(t, err)
		assert.Equal(t, []nodesync.Root{
			{Dir: project, Target: project, Include: []string{".env"}},
			{Dir: lib, Target: lib, Include: []string{"gen"}},
		}, roots, "an extra root's own roots must not be followed")
	}

	plain, err := s.roots(coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Directory: "/work/plain"})
	require.NoError(t, err)
	assert.Equal(t, []nodesync.Root{{Dir: "/work/plain", Target: "/work/plain"}}, plain)

	writeSyncConfig(t, policy, lib, "include /etc\n")
	_, err = s.roots(coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Directory: project})
	_, isConfig := errors.AsType[*syncConfigError](err)
	assert.True(t, isConfig, "an extra root's bad configuration is a configuration error: %v", err)

	s.policyDir = func() (string, error) { return "", errors.New("no configuration directory") }
	_, err = s.roots(coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Directory: project})
	_, isConfig = errors.AsType[*syncConfigError](err)
	assert.True(t, isConfig, "a missing policy directory is a configuration error: %v", err)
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
		{Dir: "/a", Target: "/t/a", Snapshot: "abc", Files: 3, Bytes: 794, Captured: "c1", Dropped: []string{"d1", "d2"}},
		{Dir: "/b", Target: "/t/b", Snapshot: "def", Unchanged: true},
		{Dir: "/c", Target: "/t/c", Snapshot: "fed", Bytes: 12, Captured: "c2", Fetched: "refs/tau/build/c2"},
	})
	assert.Equal(t, coord.SyncReport{Roots: []coord.SyncRoot{
		{Directory: "/a", Target: "/t/a", Snapshot: "abc", Files: 3, Bytes: 794, Captured: "c1", Dropped: []string{"d1", "d2"}},
		{Directory: "/b", Target: "/t/b", Snapshot: "def", Unchanged: true},
		{Directory: "/c", Target: "/t/c", Snapshot: "fed", Bytes: 12, Captured: "c2", Fetched: "refs/tau/build/c2"},
	}}, got)
	assert.NotNil(t, syncReport(nil).Roots)
}

func TestInstanceUsing(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	mirror := filepath.Join(base, "mirror")
	work := filepath.Join(base, "work")
	for _, dir := range []string{filepath.Join(mirror, ".git"), filepath.Join(mirror, "pkg"), filepath.Join(work, ".git"), filepath.Join(work, "app"), filepath.Join(base, "elsewhere")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := instanceUsing(tc.instances, tc.dir, home)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestMirrorInUseFailsClosed(t *testing.T) {
	err := mirrorInUse(filepath.Join(t.TempDir(), "missing.sock"))(t.Context(), "/work/app")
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

func TestNodeSyncOnDaemonThatPredatesSync(t *testing.T) {
	path := startNodeCoordinator(t)
	_, err := runNodeCommand(t, "sync", "build", "--project", t.TempDir(), "--socket", path)
	require.Error(t, err)
	assert.Equal(t, ExitSubsystemError, nodeExitCode(t, err))
	assert.Contains(t, err.Error(), "predates sync")
}

func TestWriteSyncReport(t *testing.T) {
	report := coord.SyncReport{Roots: []coord.SyncRoot{
		{
			Directory: "/home/user/project", Target: "/home/user/project", Snapshot: "7fcdbe6d0123456789abcdef0123456789abcdef",
			Files: 3, Bytes: 794, Captured: "20261228T064512Z-576ecf0c", Dropped: []string{"20261220T101500Z-0a1b2c3d"},
		},
		{Directory: "/home/user/other", Target: "/home/user/other", Snapshot: "0123456789abcdef0123456789abcdef01234567", Unchanged: true},
	}, DurationMS: 600}
	var out strings.Builder
	writeSyncReport(&out, "build", "/home/user/project", report)
	assert.Equal(t, `/home/user/project -> build:/home/user/project
  3 files, 794 B sent (snapshot 7fcdbe6d)
  build had changes there; saved as 20261228T064512Z-576ecf0c
  Get them with: tau node fetch build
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
	assert.Contains(t, out.String(), "  Get them with: tau node fetch build --project '/home/user/other lib'\n")
	assert.Contains(t, out.String(), "Synced in 1.3 s.\n")
}

func TestWriteFetchReport(t *testing.T) {
	var out strings.Builder
	writeFetchReport(&out, "build", "/home/user/project", coord.SyncReport{Roots: []coord.SyncRoot{{
		Directory: "/home/user/project", Target: "/home/user/project", Snapshot: "576ecf0c0123456789abcdef0123456789abcdef",
		Bytes: 12300, Captured: "20261228T064512Z-576ecf0c", Fetched: "refs/tau/build/20261228T064512Z-576ecf0c",
	}}})
	assert.Equal(t, `Fetched 20261228T064512Z-576ecf0c from build (12.3 kB) as
  refs/tau/build/20261228T064512Z-576ecf0c
See what changed on build since the last sync:
  git diff refs/tau/build/20261228T064512Z-576ecf0c^ refs/tau/build/20261228T064512Z-576ecf0c
Apply it to this working tree:
  git restore --source=refs/tau/build/20261228T064512Z-576ecf0c --worktree -- .
`, out.String())

	for _, report := range []coord.SyncReport{
		{Roots: []coord.SyncRoot{{Directory: "/home/user/project", Target: "/home/user/project"}}},
		{},
	} {
		out.Reset()
		writeFetchReport(&out, "build", "/home/user/project", report)
		assert.Equal(t, "build has no changes to fetch for /home/user/project.\n", out.String())
	}
}

func TestSyncOutputNeutralizesControlCharacters(t *testing.T) {
	hostile := coord.SyncRoot{
		Directory: "/a\x1b[2J", Target: "/b\x1b]0;owned\x07", Snapshot: "\x1b[31mabcdef", Files: 2, Bytes: 5,
		Captured: "c\x1b[1A", Dropped: []string{"\x1b[2Kd"}, Fetched: "refs/tau/build/\x1b[0m",
	}
	var out strings.Builder
	writeSyncReport(&out, "build", "/a", coord.SyncReport{Roots: []coord.SyncRoot{hostile}})
	writeFetchReport(&out, "build", "/a", coord.SyncReport{Roots: []coord.SyncRoot{hostile}})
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

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=Test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgSign=false", "-c", "init.defaultBranch=main",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
}

func TestProjectSyncerPushesThroughServer(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't on PATH")
	}
	project := t.TempDir()
	for name, content := range map[string]string{".gitignore": ".env\n", "README.md": "hello\n", ".env": "TOKEN=1\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(project, name), []byte(content), 0o600))
	}
	runTestGit(t, project, "init", "-q")
	runTestGit(t, project, "add", "-A")
	runTestGit(t, project, "commit", "-q", "-m", "initial")

	policy := syncPolicyDir(t)
	writeSyncConfig(t, policy, project, "include .env\n")
	target := filepath.Join(t.TempDir(), "mirror")

	var (
		wg       sync.WaitGroup
		serveErr error
		granted  []string
	)
	srv := &nodesync.Server{
		StateDir: filepath.Join(t.TempDir(), "state"),
		InUse:    func(context.Context, string) error { return nil },
		Grant: func(_ context.Context, dir string, roots []string) error {
			granted = append(append(granted, dir), roots...)
			return nil
		},
	}
	s := &projectSyncer{
		policyDir: staticPolicyDir(policy),
		storeDir:  filepath.Join(t.TempDir(), "store"),
		// Both ends share this machine, so the target can't be the project's
		// own path.
		targetDir: func(coord.Peer, string) string { return target },
		dial: func(context.Context, coord.Peer) (io.ReadWriteCloser, error) {
			serverIn, originOut := io.Pipe()
			originIn, serverOut := io.Pipe()
			wg.Go(func() {
				serveErr = srv.Serve(t.Context(), serverIn, serverOut)
				assert.NoError(t, serverOut.Close())
				assert.NoError(t, serverIn.Close())
			})
			return &pipeSession{Reader: originIn, Writer: originOut, closers: []io.Closer{originOut, originIn}}, nil
		},
	}

	report, err := s.syncProject(t.Context(), coord.SyncRequest{Peer: coord.Peer{Name: "build"}, Action: coord.SyncPush, Directory: project})
	require.NoError(t, err)
	wg.Wait()
	require.NoError(t, serveErr, "the session must end cleanly once the sync closes it")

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
