package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/internal/sandbox"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestIsolatesInstances(t *testing.T) {
	for _, tc := range []struct {
		name, goos, env string
		args            []string
		want            bool
	}{
		{name: "linux with its sandbox", goos: "linux", args: []string{"tau"}, want: true},
		{name: "linux unsafe", goos: "linux", args: []string{"tau", "--unsafe"}},
		{name: "unsafe inside a sandbox", goos: "linux", env: "1", args: []string{"tau", "--unsafe"}, want: true},
		{name: "unsafe with the sandboxed flag", goos: "linux", args: []string{"tau", "--unsafe", "--sandboxed"}, want: true},
		{name: "darwin", goos: "darwin", args: []string{"tau"}},
		{name: "darwin inside a sandbox", goos: "darwin", env: "1", args: []string{"tau"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(sandbox.Env, tc.env)
			var got, ran bool
			cmd := &cli.Command{Name: "tau", Flags: cloneFlags(RootFlags), Action: func(_ context.Context, cmd *cli.Command) error {
				got, ran = isolatesInstances(tc.goos, cmd), true
				return nil
			}}
			require.NoError(t, cmd.Run(t.Context(), tc.args))
			require.True(t, ran)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestServeCoordinatorStopsBridgeWithCoordinator(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "c.sock")
	bridge, err := server.NewCoordinatedBridge("127.0.0.1:0", socket, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	busy := errors.New("coordinator already running")
	err = serveCoordinator(t.Context(), socket, bridge, nil, func(context.Context, string, coord.LaunchFunc) error { return busy })
	if !errors.Is(err, busy) {
		t.Fatalf("serve = %v, want coordinator failure", err)
	}
	if conn, err := net.DialTimeout("tcp", bridge.Addr(), time.Second); err == nil {
		t.Errorf("bridge still accepting after coordinator failure: %v", conn.Close())
	}
}

func TestServeCoordinatorStopsCoordinatorOnCancel(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "c.sock")
	bridge, err := server.NewCoordinatedBridge("127.0.0.1:0", socket, "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	running := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveCoordinator(ctx, socket, bridge, nil, func(ctx context.Context, _ string, _ coord.LaunchFunc) error {
			close(running)
			<-ctx.Done()
			return nil
		})
	}()
	<-running
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator and bridge did not stop")
	}
}

func TestCoordinatedBridgeRefusesNonLoopback(t *testing.T) {
	if _, err := server.NewCoordinatedBridge("0.0.0.0:0", filepath.Join(t.TempDir(), "c.sock"), "secret", nil); err == nil {
		t.Fatal("non-loopback coordinated bridge started")
	}
}

func TestCoordinatorNodeIdentityPersists(t *testing.T) {
	dir := t.TempDir()
	first, err := coordinatorNodeID(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := coordinatorNodeID(dir)
	if err != nil || first == "" || first != second {
		t.Fatalf("identity changed: %q -> %q (%v)", first, second, err)
	}
	info, err := os.Stat(filepath.Join(dir, "node-id"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("node identity permissions: %v, %v", info, err)
	}
}

func TestLocalNodeInfoDescribesThisMachine(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	host, err := os.Hostname()
	require.NoError(t, err)

	var probes int
	check := &sandboxCheck{probe: func(context.Context) bool { probes++; return true }, now: time.Now}
	node := localNodeInfo{id: "node-1", executable: executable, sandbox: check}.node()
	require.Equal(t, "node-1", node.NodeID)
	require.Equal(t, host, node.Host)
	require.Equal(t, runtime.GOOS, node.OS)
	require.Equal(t, runtime.GOARCH, node.Arch)
	require.Equal(t, tauVersion(), node.Version)
	require.NotEmpty(t, node.BuildID)
	require.Equal(t, coord.ExecutableBuildID(executable), node.BuildID)
	_, gitErr := exec.LookPath("git")
	require.Equal(t, gitErr == nil, node.Git)
	require.True(t, node.Sandbox, "the probe's answer wasn't reported")
	require.Equal(t, 1, probes)

	unsafe := localNodeInfo{id: "node-1", executable: executable, unsafe: true, sandbox: check}.node()
	require.False(t, unsafe.Sandbox, "a daemon started with --unsafe reported a usable sandbox")
	require.Equal(t, 1, probes, "a daemon started with --unsafe probed the sandbox")

	require.False(t, localNodeInfo{id: "node-1", executable: executable}.node().Sandbox, "no check reported a usable sandbox")
}

func TestSandboxCheckCachesProbe(t *testing.T) {
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var probes int
	answer := false
	check := &sandboxCheck{
		probe: func(ctx context.Context) bool {
			probes++
			deadline, hasDeadline := ctx.Deadline()
			require.True(t, hasDeadline, "the probe has no time limit")
			require.Less(t, time.Until(deadline), nodeStatusTimeout, "status callers give up before the probe does")
			return answer
		},
		now: func() time.Time { return clock },
	}
	require.False(t, check.usable())
	require.Equal(t, 1, probes)

	answer = true
	clock = clock.Add(59 * time.Second)
	require.False(t, check.usable(), "a probe younger than a minute was repeated")
	require.Equal(t, 1, probes)

	clock = clock.Add(time.Second)
	require.True(t, check.usable(), "a minute-old answer was reused")
	require.Equal(t, 2, probes)

	for range 5 {
		require.True(t, check.usable())
	}
	require.Equal(t, 2, probes)
}

func TestWorkerLaunchDoesNotInheritTrustOverride(t *testing.T) {
	inherited := []string{"TAU_COORD_TOKEN=old", "TAU_COORD_INSTANCE=old", "TAU_COORD_NODE=old", "TAU_COORD_LAUNCH_REQUEST=old", "TAU_COORD_SESSION=old", "TAU_COORD_SESSION_DIR=old", "TAU_COORD_INSTANCE_NAME=old", "TAU_COORD_AGENT_NODES=old", "PATH=/bin"}
	if env := workerEnvironment(inherited, "node", coord.LaunchRequest{Token: "token", InstanceID: "instance"}, "", nil); strings.Contains(strings.Join(env, "\n"), "TAU_COORD_LAUNCH_REQUEST") || strings.Contains(strings.Join(env, "\n"), "TAU_COORD_SESSION") || strings.Contains(strings.Join(env, "\n"), "TAU_COORD_AGENT_NODES") {
		t.Fatalf("launch without a request ID inherited one: %q", env)
	}
	env := workerEnvironment(inherited, "node", coord.LaunchRequest{Token: "token", InstanceID: "instance", LaunchRequestID: "request", SessionID: "saved", Name: "api work"}, "/saved/sessions", nil)
	joined := strings.Join(env, "\n")
	for _, expected := range []string{"TAU_COORD_TOKEN=token", "TAU_COORD_INSTANCE=instance", "TAU_COORD_NODE=node", "TAU_COORD_LAUNCH_REQUEST=request", "TAU_COORD_SESSION=saved", "TAU_COORD_SESSION_DIR=/saved/sessions", "TAU_COORD_INSTANCE_NAME=api work", "PATH=/bin"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("missing %q in environment", expected)
		}
	}
	if strings.Contains(joined, "=old") {
		t.Fatalf("stale launch credentials retained: %q", joined)
	}
}

func TestWorkerEnvironmentDropsCoordinatorPWD(t *testing.T) {
	env := workerEnvironment([]string{"PWD=/coordinator", "TAU_WEBSOCKET_TOKEN=bridge-only", "PWDX=keep", "PATH=/bin"}, "node", coord.LaunchRequest{Token: "token", InstanceID: "instance"}, "", nil)
	for _, entry := range env {
		if strings.HasPrefix(entry, "PWD=") || strings.HasPrefix(entry, "TAU_WEBSOCKET_TOKEN=") {
			t.Fatalf("coordinator-only environment inherited: %q", env)
		}
	}
	if !slices.Contains(env, "PWDX=keep") {
		t.Fatalf("unrelated variable dropped: %q", env)
	}
}

func TestWorkerEnvironmentAgentNodes(t *testing.T) {
	request := coord.LaunchRequest{Token: "token", InstanceID: "instance"}
	env := workerEnvironment([]string{"TAU_COORD_AGENT_NODES=stale", "PATH=/bin"}, "node", request, "", []string{"n64", "build"})
	require.Contains(t, env, "TAU_COORD_AGENT_NODES=n64,build")
	require.NotContains(t, env, "TAU_COORD_AGENT_NODES=stale")

	env = workerEnvironment([]string{"PATH=/bin"}, "node", request, "", nil)
	for _, entry := range env {
		require.False(t, strings.HasPrefix(entry, "TAU_COORD_AGENT_NODES="), "a worker without agent nodes got %q", entry)
	}
	require.Contains(t, workerLaunchVariables, "TAU_COORD_AGENT_NODES", "the worker doesn't clear the variable")
}

func TestAgentCommandNodes(t *testing.T) {
	dir := nodePolicyDir(t)
	store := newNodeStore(dir)
	require.Empty(t, agentCommandNodes(store), "a missing list allowed nodes")
	for _, name := range []string{"build", "n64", "web"} {
		require.NoError(t, store.Add(t.Context(), nodeConfig{Name: name, Destination: name}))
	}
	on := true
	for _, name := range []string{"web", "build"} {
		_, err := store.Set(t.Context(), name, nodeSettings{agentCommands: &on})
		require.NoError(t, err)
	}
	require.Equal(t, []string{"build", "web"}, agentCommandNodes(store))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "nodes.json"), []byte("{"), 0o600))
	require.Empty(t, agentCommandNodes(store), "an unreadable list allowed nodes")
}

func TestParseAgentNodes(t *testing.T) {
	require.Empty(t, parseAgentNodes(""))
	require.Equal(t, []string{"n64", "build"}, parseAgentNodes("n64,Bad,build,,n64,local,-x,build"))
}

func TestCoordinatorNodeIdentityRecoversEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node-id")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := coordinatorNodeID(dir)
	if err != nil {
		t.Fatalf("empty identity file: %v", err)
	}
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("identity %q: %v", id, err)
	}
	again, err := coordinatorNodeID(dir)
	if err != nil || again != id {
		t.Fatalf("identity changed: %q -> %q (%v)", id, again, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if name := entry.Name(); name != "node-id" && name != "node-id.lock" {
			t.Fatalf("leftover file %q", name)
		}
	}
}

func TestCoordinatorNodeIdentityRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "node-id"), []byte("not-a-uuid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinatorNodeID(dir); err == nil {
		t.Fatal("corrupt identity accepted")
	}
}

func TestCoordinatorNodeIdentityConcurrentInit(t *testing.T) {
	dir := t.TempDir()
	const callers = 8
	ids := make(chan string, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			id, err := coordinatorNodeID(dir)
			if err != nil {
				if !strings.Contains(err.Error(), "being initialized") {
					t.Errorf("concurrent init: %v", err)
				}
				return
			}
			ids <- id
		})
	}
	wg.Wait()
	close(ids)
	final, err := coordinatorNodeID(dir)
	if err != nil {
		t.Fatal(err)
	}
	for id := range ids {
		if id != final {
			t.Fatalf("concurrent init produced %q, saved %q", id, final)
		}
	}
}

type fakeStart struct {
	mu     sync.Mutex
	calls  []string
	exited bool
	reaped chan struct{}
}

func newFakeStart() *fakeStart {
	return &fakeStart{reaped: make(chan struct{})}
}

func (f *fakeStart) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeStart) history() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeStart) worker() startedWorker {
	return startedWorker{
		pid: 4242,
		exited: func() (bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.exited {
				f.calls = append(f.calls, "observed exit")
				return true, errors.New("exit status 3")
			}
			return false, nil
		},
		kill: func(pid int, sig syscall.Signal) error {
			f.record(fmt.Sprintf("kill %d %v", pid, sig))
			return nil
		},
		reap: func() {
			f.record("reap")
			close(f.reaped)
		},
	}
}

func (f *fakeStart) waitReaped(t *testing.T) {
	t.Helper()
	select {
	case <-f.reaped:
	case <-time.After(2 * time.Second):
		t.Fatal("worker was not reaped")
	}
}

func TestWorkerStartReadyLeavesWorkerRunning(t *testing.T) {
	f := newFakeStart()
	ready := make(chan struct{})
	close(ready)
	if err := superviseWorkerStart(t.Context(), f.worker(), ready, "w.log"); err != nil {
		t.Fatal(err)
	}
	f.waitReaped(t)
	if got := f.history(); !slices.Equal(got, []string{"reap"}) {
		t.Fatalf("calls = %q, want only background reap", got)
	}
}

func TestWorkerStartCancelKillsGroupBeforeReap(t *testing.T) {
	f := newFakeStart()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := superviseWorkerStart(ctx, f.worker(), make(chan struct{}), "w.log")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want canceled", err)
	}
	f.waitReaped(t)
	want := []string{fmt.Sprintf("kill -4242 %v", syscall.SIGKILL), "reap"}
	if got := f.history(); !slices.Equal(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

func TestWorkerStartCancelAfterReadyDoesNotKill(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ready := make(chan struct{})
	close(ready)
	for range 20 {
		f := newFakeStart()
		if err := superviseWorkerStart(ctx, f.worker(), ready, "w.log"); err != nil {
			t.Fatalf("registered worker reported failure: %v", err)
		}
		f.waitReaped(t)
		if got := f.history(); !slices.Equal(got, []string{"reap"}) {
			t.Fatalf("registered worker signaled: %q", got)
		}
	}
}

func TestWorkerStartEarlyExitKillsGroupBeforeReap(t *testing.T) {
	f := newFakeStart()
	f.exited = true
	err := superviseWorkerStart(t.Context(), f.worker(), make(chan struct{}), "w.log")
	if err == nil || !strings.Contains(err.Error(), "w.log") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("error = %v", err)
	}
	f.waitReaped(t)
	want := []string{"observed exit", fmt.Sprintf("kill -4242 %v", syscall.SIGKILL), "reap"}
	if got := f.history(); !slices.Equal(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

func TestWorkerLaunchPathFollowsManagedActivation(t *testing.T) {
	root := newManagedTestRoot(t, "1.0.0", "1.1.0")
	old := filepath.Join(root, "releases", "1.0.0", managedBinaryName())
	current := filepath.Join(root, "current")
	require.NoError(t, os.Symlink(filepath.Join("releases", "1.0.0"), current))
	launch, err := workerLaunchPath(root, old)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(current, managedBinaryName()), launch)
	require.Equal(t, coord.ExecutableBuildID(old), coord.ExecutableBuildID(launch))
	pending := current + ".next"
	require.NoError(t, os.Symlink(filepath.Join("releases", "1.1.0"), pending))
	require.NoError(t, os.Rename(pending, current))
	require.Equal(t, coord.ExecutableBuildID(filepath.Join(root, "releases", "1.1.0", managedBinaryName())), coord.ExecutableBuildID(launch))
	require.NotEqual(t, coord.ExecutableBuildID(old), coord.ExecutableBuildID(launch))
}

func TestCancelledWorkerLaunchDoesNotSpawn(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := launchWorkerProcess(ctx, "unused", "unused", "node", coord.LaunchRequest{InstanceID: "instance", Token: "token", CWD: t.TempDir()}, "", nil); err == nil {
		t.Fatal("cancelled launch succeeded")
	}
}

func TestWorkerLaunchRunsThroughSandbox(t *testing.T) {
	cwd := t.TempDir()
	failure := errors.New("no launcher")
	var gotCWD string
	var gotArgv []string
	wrap := func(cwd string, argv []string) ([]string, []string, error) {
		gotCWD, gotArgv = cwd, argv
		return nil, nil, failure
	}
	request := coord.LaunchRequest{InstanceID: uuid.NewString(), Token: "token", CWD: cwd}
	err := launchWorkerProcess(t.Context(), "/opt/tau", "/run/tau.sock", "node", request, "", wrap)
	if !errors.Is(err, failure) {
		t.Fatalf("launch error = %v, want sandbox failure", err)
	}
	if gotCWD != cwd || len(gotArgv) == 0 || gotArgv[0] != "/opt/tau" || !slices.Contains(gotArgv, "worker") {
		t.Fatalf("sandbox wrapped cwd=%q argv=%q", gotCWD, gotArgv)
	}
}

func TestWorkerUsesSavedHostTrustWithoutImplicitApproval(t *testing.T) {
	cfg := t.TempDir()
	home := t.TempDir()
	project := t.TempDir()
	protected := filepath.Join(project, ".tau")
	if err := os.Mkdir(protected, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protected, "settings.json"), []byte(`{"defaultProvider":"project","defaultModel":"protected-model"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "settings.json"), []byte(`{"defaultProvider":"global","defaultModel":"safe-model"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := ai.LoadTrustedSettings(t.Context(), cfg, project, home, ai.ProjectTrustOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if settings.ProjectResourcesTrusted() || settings.DefaultModel != "safe-model" {
		t.Fatalf("headless launch trusted project resources: %+v", settings)
	}
	store := ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}
	if err := store.Set(t.Context(), project, new(true)); err != nil {
		t.Fatal(err)
	}
	settings, err = ai.LoadTrustedSettings(t.Context(), cfg, project, home, ai.ProjectTrustOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !settings.ProjectResourcesTrusted() || settings.DefaultModel != "protected-model" {
		t.Fatalf("saved host trust was not respected: %+v", settings)
	}
}

func TestWorkerLogsRejectSymlinkDirectory(t *testing.T) {
	base := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(base, "workers")); err != nil {
		t.Fatal(err)
	}
	if _, err := workerLogDirectory(base); err == nil {
		t.Fatal("symlink worker log directory accepted")
	}
}

func TestCheckSavedSessionReportsWriterBeforeLaunch(t *testing.T) {
	dir, cwd := t.TempDir(), t.TempDir()
	storage, err := session.NewStorageAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	header := session.NewHeader(cwd, nil, nil)
	writer, err := storage.Create(header)
	if err != nil {
		t.Fatal(err)
	}
	busy := checkSavedSession(dir, cwd, header.ID)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if busy == nil || !strings.Contains(busy.Error(), "open in") {
		t.Fatalf("preflight did not report the live writer: %v", busy)
	}
	if err := checkSavedSession(dir, cwd, header.ID); err != nil {
		t.Fatalf("preflight after writer closed: %v", err)
	}
}

func TestListDaemonSessionsMapsProjectSessions(t *testing.T) {
	cfg, sessions := t.TempDir(), t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", sessions)
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	other, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	storage, err := session.NewStorageAt(sessions)
	require.NoError(t, err)
	create := func(h session.Header) session.Header {
		t.Helper()
		w, err := storage.Create(h)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return h
	}
	first := create(session.NewHeader(project, nil, nil, "first"))
	copied := session.NewHeader(project, &first.ID, nil, "second")
	copied.ParentNode = "n64"
	second := create(copied)
	create(session.NewHeader(other, nil, nil, "elsewhere"))
	sessionDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonSessionDirectory(ctx, cfg, cwd)
	}

	got, err := listDaemonSessions(t.Context(), sessionDirectory, sessionDirectory, project)
	require.NoError(t, err)
	require.Len(t, got, 2)
	byID := make(map[string]coord.SessionSummary, len(got))
	for _, s := range got {
		byID[s.ID] = s
	}
	for _, want := range []coord.SessionSummary{
		{ID: first.ID, Name: "first", CWD: project, Created: first.Timestamp, LastModified: first.Timestamp, Status: "waiting"},
		{ID: second.ID, Name: "second", CWD: project, Created: second.Timestamp, LastModified: second.Timestamp, Status: "waiting", ParentID: first.ID, ParentNode: "n64"},
	} {
		require.Equal(t, want, byID[want.ID])
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	fixed := func(context.Context, string) (string, error) { return sessions, nil }
	_, err = listDaemonSessions(canceled, fixed, fixed, project)
	require.ErrorIs(t, err, context.Canceled)

	absent := filepath.Join(t.TempDir(), "absent")
	none := func(context.Context, string) (string, error) { return absent, nil }
	got, err = listDaemonSessions(t.Context(), none, none, project)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoDirExists(t, absent, "listing created a session store")
}

func TestDaemonSessionDirectoryForMissingProject(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	missing := filepath.Join(t.TempDir(), "x", "app")

	dir, err := daemonSessionDirectory(t.Context(), cfg, missing)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(cfg, "sessions"), dir)

	configured := filepath.Join(t.TempDir(), "saved")
	require.NoError(t, os.WriteFile(filepath.Join(cfg, "settings.json"), fmt.Appendf(nil, `{"sessionDir": %q}`, configured), 0o600))
	dir, err = daemonSessionDirectory(t.Context(), cfg, missing)
	require.NoError(t, err)
	require.Equal(t, configured, dir)
	require.NoDirExists(t, filepath.Dir(missing), "resolving the store created the project")
}

func TestListDaemonSessionsForMissingProject(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	storage, err := session.NewStorageAt(filepath.Join(cfg, "sessions"))
	require.NoError(t, err)
	w, err := storage.Create(session.NewHeader(t.TempDir(), nil, nil, "elsewhere"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	sessionDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonSessionDirectory(ctx, cfg, cwd)
	}

	defaultDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonDefaultSessionDirectory(ctx, cfg, cwd)
	}

	missing := filepath.Join(t.TempDir(), "x", "app")
	got, err := listDaemonSessions(t.Context(), sessionDirectory, defaultDirectory, missing)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoDirExists(t, filepath.Dir(missing), "listing created the project")
}

func TestCheckSavedSessionUsesFiledProjectForRelativeHeader(t *testing.T) {
	dir := t.TempDir()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storage, err := session.NewStorageAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	header := session.NewHeader(".", nil, nil)
	writer, err := session.CreateSessionFile(storage.DirForCWD(cwd), header)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkSavedSession(dir, cwd, header.ID); err != nil {
		t.Fatalf("session filed under its project: %v", err)
	}
	if err := checkSavedSession(dir, other, header.ID); err == nil {
		t.Fatal("relative session accepted for another project")
	}
}

func TestResumeSessionDirectoryFallsBackToDefaultStore(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	other, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))
	projectStore, defaultStore := filepath.Join(project, "project-sessions"), filepath.Join(cfg, "sessions")
	dir, err := daemonSessionDirectory(t.Context(), cfg, project)
	require.NoError(t, err)
	require.Equal(t, projectStore, dir, "the project's settings didn't pick its store")

	create := func(dir string, h session.Header) session.Header {
		t.Helper()
		storage, err := session.NewStorageAt(dir)
		require.NoError(t, err)
		w, err := storage.Create(h)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return h
	}
	copied := create(defaultStore, session.NewHeader(project, nil, nil, "copied"))
	elsewhere := create(defaultStore, session.NewHeader(other, nil, nil, "elsewhere"))
	local := create(projectStore, session.NewHeader(project, nil, nil, "local"))

	got, err := resumeSessionDirectory(t.Context(), cfg, project, copied.ID)
	require.NoError(t, err)
	require.Equal(t, defaultStore, got, "the copy in the default store isn't resumed from there")

	got, err = resumeSessionDirectory(t.Context(), cfg, project, local.ID)
	require.NoError(t, err)
	require.Equal(t, projectStore, got)

	_, err = resumeSessionDirectory(t.Context(), cfg, project, elsewhere.ID)
	require.ErrorIs(t, err, errOtherProjectSession, "another project's session in the default store was accepted")

	_, err = resumeSessionDirectory(t.Context(), cfg, project, uuid.NewString())
	require.ErrorIs(t, err, session.ErrSessionNotFound)
}

func TestResumeSessionDirectoryDefaultStoreWriter(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))
	storage, err := session.NewStorageAt(filepath.Join(cfg, "sessions"))
	require.NoError(t, err)
	header := session.NewHeader(project, nil, nil)
	w, err := storage.Create(header)
	require.NoError(t, err)

	_, busy := resumeSessionDirectory(t.Context(), cfg, project, header.ID)
	require.NoError(t, w.Close())
	require.ErrorContains(t, busy, "open in", "the live writer in the default store wasn't reported")
}

func TestResumeSessionDirectoryKeepsMissingDefaultStore(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))

	_, err = resumeSessionDirectory(t.Context(), cfg, project, uuid.NewString())
	require.ErrorIs(t, err, session.ErrSessionNotFound)
	require.NoDirExists(t, filepath.Join(cfg, "sessions"), "looking created the default store")
}

func TestListDaemonSessionsIncludesDefaultStore(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	other, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))
	projectStore, defaultStore := filepath.Join(project, "project-sessions"), filepath.Join(cfg, "sessions")
	sessionDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonSessionDirectory(ctx, cfg, cwd)
	}
	defaultDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonDefaultSessionDirectory(ctx, cfg, cwd)
	}

	got, err := listDaemonSessions(t.Context(), sessionDirectory, defaultDirectory, project)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoDirExists(t, defaultStore, "listing created the default store")
	require.NoDirExists(t, projectStore, "listing created the project's store")

	create := func(dir string, h session.Header) session.Header {
		t.Helper()
		storage, err := session.NewStorageAt(dir)
		require.NoError(t, err)
		w, err := storage.Create(h)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return h
	}
	local := create(projectStore, session.NewHeader(project, nil, nil, "local"))
	copied := create(defaultStore, session.NewHeader(project, nil, nil, "copied"))
	create(defaultStore, session.NewHeader(other, nil, nil, "elsewhere"))
	both := session.NewHeader(project, nil, nil, "in project store")
	create(projectStore, both)
	duplicate := both
	duplicate.Name = "in default store"
	create(defaultStore, duplicate)

	got, err = listDaemonSessions(t.Context(), sessionDirectory, defaultDirectory, project)
	require.NoError(t, err)
	names := make(map[string]string, len(got))
	for _, s := range got {
		_, seen := names[s.ID]
		require.False(t, seen, "session %s listed twice", s.ID)
		names[s.ID] = s.Name
	}
	require.Equal(t, map[string]string{
		local.ID:  "local",
		copied.ID: "copied",
		both.ID:   "in project store",
	}, names, "the default store's copy is missing, another project's session is listed, or the project store's entry lost")
	for i := 1; i < len(got); i++ {
		require.GreaterOrEqual(t, got[i-1].LastModified, got[i].LastModified, "sessions aren't newest first")
	}
}

func TestListDaemonSessionsKeepsCollidingProjectsApart(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	project, colliding := filepath.Join(base, "a-b"), filepath.Join(base, "a", "b")
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.MkdirAll(colliding, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))
	projectStore, defaultStore := filepath.Join(project, "project-sessions"), filepath.Join(cfg, "sessions")
	sessionDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonSessionDirectory(ctx, cfg, cwd)
	}
	defaultDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonDefaultSessionDirectory(ctx, cfg, cwd)
	}
	create := func(dir string, h session.Header) session.Header {
		t.Helper()
		storage, err := session.NewStorageAt(dir)
		require.NoError(t, err)
		w, err := storage.Create(h)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		return h
	}
	local := create(projectStore, session.NewHeader(project, nil, nil, "local"))
	copied := create(defaultStore, session.NewHeader(project, nil, nil, "copied"))
	other := create(defaultStore, session.NewHeader(colliding, nil, nil, "colliding"))
	storage, err := session.NewStorageAt(defaultStore)
	require.NoError(t, err)
	require.Equal(t, storage.DirForCWD(project), storage.DirForCWD(colliding), "the projects don't file under the same name")
	// An older session records a relative directory, so the directory it is
	// filed under names its project, which both projects share.
	relative := session.NewHeader(".", nil, nil, "relative")
	w, err := session.CreateSessionFile(storage.DirForCWD(project), relative)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	unclean := session.NewHeader(project+string(filepath.Separator), nil, nil, "unclean")
	w, err = session.CreateSessionFile(storage.DirForCWD(project), unclean)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	// A session recording a symlink to the project would be filed under the
	// link's own name, so one filed under the project's name belongs to
	// another project.
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(project, link))
	linked := session.NewHeader(link, nil, nil, "linked")
	w, err = session.CreateSessionFile(storage.DirForCWD(project), linked)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	names := func(cwd string) map[string]string {
		t.Helper()
		got, err := listDaemonSessions(t.Context(), sessionDirectory, defaultDirectory, cwd)
		require.NoError(t, err)
		names := make(map[string]string, len(got))
		for _, s := range got {
			names[s.ID] = s.Name
		}
		return names
	}
	require.Equal(t, map[string]string{
		local.ID:    "local",
		copied.ID:   "copied",
		relative.ID: "relative",
		unclean.ID:  "unclean",
	}, names(project), "the colliding project's or the symlinked directory's session in the default store is listed")
	require.Equal(t, map[string]string{
		other.ID:    "colliding",
		relative.ID: "relative",
	}, names(colliding), "the project's copy in the default store is listed for the colliding project")
}

func TestDaemonProjectTrust(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, parent := t.TempDir(), t.TempDir()
	project, sibling := filepath.Join(parent, "project"), filepath.Join(parent, "sibling")
	for _, dir := range []string{project, sibling} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".tau"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".tau", "settings.json"), nil, 0o600))
	}
	trust := daemonProjectTrust(cfg)

	undecided, err := trust.Undecided(t.Context(), project)
	require.NoError(t, err)
	require.True(t, undecided)

	require.NoError(t, trust.Grant(t.Context(), project))

	undecided, err = trust.Undecided(t.Context(), project)
	require.NoError(t, err)
	require.False(t, undecided, "the granted project still needs a decision")
	undecided, err = trust.Undecided(t.Context(), sibling)
	require.NoError(t, err)
	require.True(t, undecided, "the grant reached a sibling project")
}

// testLaunchHold returns a launcher hold whose mirrors are those of a node
// runner made for the test, with that runner's mirror and base directory.
func testLaunchHold(t *testing.T) (h *launchHold, base, mirror string) {
	t.Helper()
	r, base, mirror, _ := testNodeRunner(t)
	h = &launchHold{
		mirrorHold: mirrorHold{stateDir: r.stateDir, policyDir: r.policyDir, extraRoots: grantedRoots},
		home:       t.TempDir(),
	}
	return h, base, mirror
}

func TestLaunchHoldHoldsMirror(t *testing.T) {
	h, _, mirror := testLaunchHold(t)
	sub := filepath.Join(mirror, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	for _, cwd := range []string{mirror, sub} {
		free := heldMirrorLocks(t, h.stateDir)
		require.Len(t, free, 1)
		for name, held := range free {
			require.False(t, held, "%s is held before the launch", name)
		}

		heldMirror, release, err := h.hold(t.Context(), cwd)
		require.NoError(t, err)
		require.Equal(t, mirror, heldMirror, "%s: the hold didn't name its mirror", cwd)

		for name, held := range heldMirrorLocks(t, h.stateDir) {
			require.True(t, held, "%s: %s could be synced during the launch", cwd, name)
		}
		release()
		require.Equal(t, free, heldMirrorLocks(t, h.stateDir), "%s: the release didn't free the lock", cwd)
	}
}

func TestLaunchHoldHoldsGrantedRoots(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	lib := filepath.Join(base, "lib")
	syncMirror(t, h.stateDir, lib)
	require.NoError(t, writeGrants(h.policyDir, mirror, []string{lib}))
	free := heldMirrorLocks(t, h.stateDir)
	require.Len(t, free, 2, "the project and its extra root each have a lock")

	_, release, err := h.hold(t.Context(), mirror)
	require.NoError(t, err)

	for name, held := range heldMirrorLocks(t, h.stateDir) {
		require.True(t, held, "%s could be synced during the launch", name)
	}
	release()
	require.Equal(t, free, heldMirrorLocks(t, h.stateDir), "the release didn't free every lock")
}

func TestLaunchHoldSkipsDirectoriesSyncDoesNotManage(t *testing.T) {
	h, base, _ := testLaunchHold(t)
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	before := heldMirrorLocks(t, h.stateDir)

	for _, cwd := range []string{plain, filepath.Join(base, "missing")} {
		heldMirror, release, err := h.hold(t.Context(), cwd)
		require.NoError(t, err)
		require.Empty(t, heldMirror, "%s named a mirror", cwd)
		require.Equal(t, before, heldMirrorLocks(t, h.stateDir), "%s took a lock", cwd)
		release()
	}

	var none *launchHold
	heldMirror, release, err := none.hold(t.Context(), plain)
	require.NoError(t, err)
	require.Empty(t, heldMirror)
	release()
}

func TestLaunchHoldWaitsForSync(t *testing.T) {
	h, _, mirror := testLaunchHold(t)
	paths := mirrorLockPaths(t, h.stateDir)
	require.Len(t, paths, 1)
	syncing := flock.New(paths[0])
	locked, err := syncing.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	defer func() { require.NoError(t, syncing.Close()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, release, err := h.hold(ctx, mirror)

	require.Nil(t, release)
	require.ErrorContains(t, err, mirror+" is being synced; try again when the sync finishes: ")
}

func TestLaunchHoldKeepsMirrorUntilLaunchReturns(t *testing.T) {
	h, _, mirror := testLaunchHold(t)
	paths := mirrorLockPaths(t, h.stateDir)
	require.Len(t, paths, 1)

	started, finish, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	release := func() { once.Do(func() { close(finish) }) }
	t.Cleanup(release)
	go func() {
		done <- h.launch(t.Context(), coord.LaunchRequest{CWD: mirror}, func(string) error {
			close(started)
			<-finish
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the launch didn't start")
	}

	syncing := flock.New(paths[0])
	t.Cleanup(func() { require.NoError(t, syncing.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	locked, err := syncing.TryLockContext(ctx, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded, "a sync took the mirror while the worker was starting")
	require.False(t, locked)

	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("the launch didn't return")
	}
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	locked, err = syncing.TryLockContext(ctx, 5*time.Millisecond)
	require.NoError(t, err, "the launch kept the mirror after it returned")
	require.True(t, locked)
}

func TestLaunchHoldRefusedSkipsLaunch(t *testing.T) {
	h, _, mirror := testLaunchHold(t)
	paths := mirrorLockPaths(t, h.stateDir)
	require.Len(t, paths, 1)
	syncing := flock.New(paths[0])
	locked, err := syncing.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	defer func() { require.NoError(t, syncing.Close()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var called bool
	err = h.launch(ctx, coord.LaunchRequest{CWD: mirror}, func(string) error {
		called = true
		return nil
	})
	require.ErrorContains(t, err, mirror+" is being synced; try again when the sync finishes: ")
	require.False(t, called, "the worker started without the mirror held")
}

func TestLaunchHoldReleasesAfterFailedLaunch(t *testing.T) {
	h, _, mirror := testLaunchHold(t)
	free := heldMirrorLocks(t, h.stateDir)
	failed := errors.New("worker failed to start")

	err := h.launch(t.Context(), coord.LaunchRequest{CWD: mirror}, func(string) error {
		for name, held := range heldMirrorLocks(t, h.stateDir) {
			require.True(t, held, "%s isn't held during the launch", name)
		}
		return failed
	})

	require.ErrorIs(t, err, failed)
	require.Equal(t, free, heldMirrorLocks(t, h.stateDir), "the failed launch kept the mirror")
}

// outsideMirrorsRefusal is the refusal of a start another machine asks for
// in dir, a directory outside every mirror.
func outsideMirrorsRefusal(dir string) string {
	return dir + " isn't in a directory Tau synced to this node; a node starts and resumes instances for another machine only in one, so sync the project first"
}

func TestLaunchHoldRefusesLinkedLaunchesOutsideMirrors(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub, plain, missing := filepath.Join(mirror, "sub"), filepath.Join(base, "plain"), filepath.Join(base, "missing")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.Mkdir(plain, 0o700))
	intoMirror := filepath.Join(base, "into-mirror")
	require.NoError(t, os.Symlink(sub, intoMirror))
	before := heldMirrorLocks(t, h.stateDir)

	for _, tc := range []struct {
		dir, code, want string
	}{
		{dir: intoMirror, code: coord.CodeUnauthorized, want: outsideMirrorsRefusal(intoMirror)},
		{dir: plain, code: coord.CodeUnauthorized, want: outsideMirrorsRefusal(plain)},
		{dir: missing, code: coord.CodeNotFound, want: missing + " doesn't exist on this node"},
	} {
		var called bool
		err := h.launch(t.Context(), coord.LaunchRequest{CWD: tc.dir, Linked: true}, func(string) error {
			called = true
			return nil
		})
		requireRefusal(t, err, tc.code, tc.want)
		require.False(t, called, "%s: the worker started", tc.dir)
		require.Equal(t, before, heldMirrorLocks(t, h.stateDir), "%s took a lock", tc.dir)
	}
}

func TestLaunchHoldWithoutMirrorsRefusesLinkedLaunch(t *testing.T) {
	var none *launchHold
	plain := t.TempDir()
	var called bool

	err := none.launch(t.Context(), coord.LaunchRequest{CWD: plain, Linked: true}, func(string) error {
		called = true
		return nil
	})

	requireRefusal(t, err, coord.CodeUnauthorized, "this node can't tell which directories Tau synced to it, so it doesn't start or resume instances for another machine")
	require.False(t, called, "the worker started")
}

func TestLaunchHoldHoldsMirrorForLinkedLaunchUnderGitFile(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub := filepath.Join(mirror, "sub")
	plantGitFile(t, sub, filepath.Join(base, "elsewhere"))
	free := heldMirrorLocks(t, h.stateDir)
	require.Len(t, free, 1)
	var called bool

	err := h.launch(t.Context(), coord.LaunchRequest{CWD: sub, Linked: true}, func(string) error {
		called = true
		for name, held := range heldMirrorLocks(t, h.stateDir) {
			require.True(t, held, "%s could be synced during the launch", name)
		}
		return nil
	})

	require.NoError(t, err)
	require.True(t, called, "the worker didn't start")
	require.Equal(t, free, heldMirrorLocks(t, h.stateDir), "the release didn't free the lock")
}

func TestLaunchHoldChecksLinkedLaunchAgainOnceHeld(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub, plain := filepath.Join(mirror, "sub"), filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.Mkdir(plain, 0o700))
	free := heldMirrorLocks(t, h.stateDir)
	var swapped bool
	// The launch reads the extra roots after its first check and before it
	// takes the locks.
	h.extraRoots = func(policyDir, stateDir, project string) ([]string, error) {
		if !swapped {
			swapped = true
			if err := os.Remove(sub); err != nil {
				return nil, err
			}
			if err := os.Symlink(plain, sub); err != nil {
				return nil, err
			}
		}
		return grantedRoots(policyDir, stateDir, project)
	}
	var called bool

	err := h.launch(t.Context(), coord.LaunchRequest{CWD: sub, Linked: true}, func(string) error {
		called = true
		return nil
	})

	require.True(t, swapped)
	requireRefusal(t, err, coord.CodeUnauthorized, outsideMirrorsRefusal(sub))
	require.False(t, called, "the worker started in a directory that left the mirror")
	require.Equal(t, free, heldMirrorLocks(t, h.stateDir), "the refused launch kept the mirror")
}

func TestLaunchHoldLocalLaunchOutsideMirrorsHoldsNothing(t *testing.T) {
	h, base, _ := testLaunchHold(t)
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	free := heldMirrorLocks(t, h.stateDir)
	var called bool

	err := h.launch(t.Context(), coord.LaunchRequest{CWD: plain}, func(string) error {
		called = true
		require.Equal(t, free, heldMirrorLocks(t, h.stateDir), "a launch outside mirrors took a lock")
		return nil
	})

	require.NoError(t, err)
	require.True(t, called, "the worker didn't start")
}

func TestLaunchHoldGivesStartHeldMirror(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub, plain := filepath.Join(mirror, "sub"), filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.Mkdir(plain, 0o700))

	for _, tc := range []struct {
		name    string
		hold    *launchHold
		request coord.LaunchRequest
		want    string
	}{
		{name: "a linked launch in a subdirectory of a mirror", hold: h, request: coord.LaunchRequest{CWD: sub, Linked: true}, want: mirror},
		{name: "a linked launch at a mirror", hold: h, request: coord.LaunchRequest{CWD: mirror, Linked: true}, want: mirror},
		{name: "a local launch at a mirror", hold: h, request: coord.LaunchRequest{CWD: mirror}, want: mirror},
		{name: "a local launch in a subdirectory of a mirror", hold: h, request: coord.LaunchRequest{CWD: sub}, want: mirror},
		{name: "a local launch outside every mirror", hold: h, request: coord.LaunchRequest{CWD: plain}},
		{name: "a local launch without a hold", request: coord.LaunchRequest{CWD: sub}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := "unset"
			err := tc.hold.launch(t.Context(), tc.request, func(mirror string) error {
				got = mirror
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, got, "the worker's sandbox didn't get the held mirror")
		})
	}
}

func TestLaunchHoldChecksPeerStartUnderGitFile(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub := filepath.Join(mirror, "sub")
	plantGitFile(t, sub, filepath.Join(base, "elsewhere"))

	require.NoError(t, h.checkPeerStart(t.Context(), coord.PeerStart{Directory: sub}))
}

// requireRefusal requires err to be the refusal msg with code.
func requireRefusal(t *testing.T, err error, code, msg string) {
	t.Helper()
	var refusal *coord.Error
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, code, refusal.Code)
	require.Equal(t, msg, refusal.Message)
}

func TestLaunchHoldChecksPeerStarts(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub, plain, missing := filepath.Join(mirror, "sub"), filepath.Join(base, "plain"), filepath.Join(base, "missing")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.Mkdir(plain, 0o700))
	intoMirror, outOfMirror := filepath.Join(base, "into-mirror"), filepath.Join(mirror, "out")
	require.NoError(t, os.Symlink(sub, intoMirror))
	require.NoError(t, os.Symlink(plain, outOfMirror))
	session := uuid.NewString()
	outside := func(dir string) string {
		return dir + " isn't in a directory Tau synced to this node; a node starts and resumes instances for another machine only in one, so sync the project first"
	}
	gone := missing + " doesn't exist on this node"

	for name, tc := range map[string]struct {
		start coord.PeerStart
		code  string
		want  string
	}{
		"new in the mirror":                     {start: coord.PeerStart{Directory: mirror}},
		"new and trusted in the mirror project": {start: coord.PeerStart{Directory: sub, Trust: coord.TrustYes}},
		"new in a plain directory":              {start: coord.PeerStart{Directory: plain}, want: outside(plain)},
		"new and untrusted in a plain directory": {
			start: coord.PeerStart{Directory: plain, Trust: coord.TrustNo}, want: outside(plain),
		},
		"new and trusted in a plain directory": {
			start: coord.PeerStart{Directory: plain, Trust: coord.TrustYes}, want: outside(plain),
		},
		"resumed in a plain directory": {start: coord.PeerStart{Directory: plain, SessionID: session}, want: outside(plain)},
		"resumed untrusted in a plain directory": {
			start: coord.PeerStart{Directory: plain, SessionID: session, Trust: coord.TrustNo}, want: outside(plain),
		},
		"resumed trusted in a plain directory": {
			start: coord.PeerStart{Directory: plain, SessionID: session, Trust: coord.TrustYes}, want: outside(plain),
		},
		"resumed in the mirror":           {start: coord.PeerStart{Directory: mirror, SessionID: session}},
		"resumed untrusted in the mirror": {start: coord.PeerStart{Directory: sub, SessionID: session, Trust: coord.TrustNo}},
		"resumed trusted in the mirror":   {start: coord.PeerStart{Directory: mirror, SessionID: session, Trust: coord.TrustYes}},
		"new in a missing directory":      {start: coord.PeerStart{Directory: missing}, code: coord.CodeNotFound, want: gone},
		"resumed in a missing directory": {
			start: coord.PeerStart{Directory: missing, SessionID: session}, code: coord.CodeNotFound, want: gone,
		},
		"new through a symlink into the mirror":   {start: coord.PeerStart{Directory: intoMirror}},
		"new through a symlink out of the mirror": {start: coord.PeerStart{Directory: outOfMirror}, want: outside(outOfMirror)},
		"resumed through a symlink out of the mirror": {
			start: coord.PeerStart{Directory: outOfMirror, SessionID: session}, want: outside(outOfMirror),
		},
		"trusted through a symlink out of the mirror": {
			start: coord.PeerStart{Directory: outOfMirror, SessionID: session, Trust: coord.TrustYes}, want: outside(outOfMirror),
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := h.checkPeerStart(t.Context(), tc.start)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			code := coord.CodeUnauthorized
			if tc.code != "" {
				code = tc.code
			}
			requireRefusal(t, err, code, tc.want)
		})
	}
}

func TestLaunchHoldWithoutMirrorsRefusesPeerStarts(t *testing.T) {
	var none *launchHold
	base := t.TempDir()
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	session := uuid.NewString()
	const refusal = "this node can't tell which directories Tau synced to it, so it doesn't start or resume instances for another machine"

	for _, dir := range []string{plain, filepath.Join(base, "missing")} {
		for _, start := range []coord.PeerStart{
			{Directory: dir},
			{Directory: dir, Trust: coord.TrustNo},
			{Directory: dir, Trust: coord.TrustYes},
			{Directory: dir, SessionID: session},
			{Directory: dir, SessionID: session, Trust: coord.TrustNo},
			{Directory: dir, SessionID: session, Trust: coord.TrustYes},
		} {
			requireRefusal(t, none.checkPeerStart(t.Context(), start), coord.CodeUnauthorized, refusal)
		}
	}
}

func TestLaunchHoldChecksUnsafePeerStarts(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub, plain, missing := filepath.Join(mirror, "sub"), filepath.Join(base, "plain"), filepath.Join(base, "missing")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.Mkdir(plain, 0o700))
	outOfMirror := filepath.Join(mirror, "out")
	require.NoError(t, os.Symlink(plain, outOfMirror))
	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	session := uuid.NewString()

	for name, tc := range map[string]struct {
		start coord.PeerStart
		want  string
	}{
		"new in the mirror":                       {start: coord.PeerStart{Directory: sub, Unsafe: true}},
		"new in a plain directory":                {start: coord.PeerStart{Directory: plain, Unsafe: true}},
		"new and trusted in a plain directory":    {start: coord.PeerStart{Directory: plain, Trust: coord.TrustYes, Unsafe: true}},
		"new and untrusted in a plain directory":  {start: coord.PeerStart{Directory: plain, Trust: coord.TrustNo, Unsafe: true}},
		"resumed in a plain directory":            {start: coord.PeerStart{Directory: plain, SessionID: session, Unsafe: true}},
		"resumed trusted in a plain directory":    {start: coord.PeerStart{Directory: plain, SessionID: session, Trust: coord.TrustYes, Unsafe: true}},
		"new through a symlink out of the mirror": {start: coord.PeerStart{Directory: outOfMirror, Unsafe: true}},
		"new in a missing directory":              {start: coord.PeerStart{Directory: missing, Unsafe: true}, want: missing + " doesn't exist on this node"},
		"resumed in a missing directory": {
			start: coord.PeerStart{Directory: missing, SessionID: session, Unsafe: true}, want: missing + " doesn't exist on this node",
		},
		"new in a file": {start: coord.PeerStart{Directory: file, Unsafe: true}, want: file + " isn't a directory on this node"},
		"new under a file": {
			start: coord.PeerStart{Directory: filepath.Join(file, "x"), Unsafe: true}, want: filepath.Join(file, "x") + " doesn't exist on this node",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := h.checkPeerStart(t.Context(), tc.start)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			requireRefusal(t, err, coord.CodeNotFound, tc.want)
		})
	}

	var none *launchHold
	require.NoError(t, none.checkPeerStart(t.Context(), coord.PeerStart{Directory: plain, Unsafe: true}),
		"an unsafe start needs no mirror, so a node that can't find them still starts it")
	requireRefusal(t, none.checkPeerStart(t.Context(), coord.PeerStart{Directory: missing, Unsafe: true}), coord.CodeNotFound, missing+" doesn't exist on this node")
}

func TestLaunchHoldUnsafeLinkedLaunch(t *testing.T) {
	h, base, mirror := testLaunchHold(t)
	sub, plain := filepath.Join(mirror, "sub"), filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.Mkdir(plain, 0o700))
	free := heldMirrorLocks(t, h.stateDir)
	require.Len(t, free, 1)

	var held map[string]bool
	got := "unset"
	err := h.launch(t.Context(), coord.LaunchRequest{CWD: sub, Linked: true, Unsafe: true}, func(m string) error {
		got, held = m, heldMirrorLocks(t, h.stateDir)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, mirror, got, "an unsafe start in a mirror didn't hold it")
	for name, locked := range held {
		require.True(t, locked, "%s could be synced while the unsafe instance started", name)
	}
	require.Equal(t, free, heldMirrorLocks(t, h.stateDir), "the release didn't free the lock")

	got = "unset"
	err = h.launch(t.Context(), coord.LaunchRequest{CWD: plain, Linked: true, Unsafe: true}, func(m string) error {
		got, held = m, heldMirrorLocks(t, h.stateDir)
		return nil
	})
	require.NoError(t, err, "an unsafe start outside every mirror was refused")
	require.Empty(t, got)
	require.Equal(t, free, held, "an unsafe start outside every mirror took a lock")

	err = h.launch(t.Context(), coord.LaunchRequest{CWD: plain, Linked: true}, func(string) error {
		t.Error("a sandboxed start ran outside every mirror")
		return nil
	})
	requireRefusal(t, err, coord.CodeUnauthorized, outsideMirrorsRefusal(plain))
}

func TestDaemonContextEndsOnSIGTERM(t *testing.T) {
	ctx, stop := daemonContext(t.Context())
	t.Cleanup(stop)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("SIGTERM didn't end the daemon's context")
	}
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}
