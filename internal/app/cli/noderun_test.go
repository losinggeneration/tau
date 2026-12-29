package cli

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/sandbox"
	rpcclient "github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

// testNodeRunner returns a runner for a mirror made for the test, which runs
// commands with /bin/sh outside any sandbox, reports the sandbox as usable,
// and counts the commands it wraps.
func testNodeRunner(t *testing.T) (r *nodeCommandRunner, base, mirror string, wrapped *int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("process groups are POSIX")
	}
	requireGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	state := filepath.Join(base, "state")
	policy := filepath.Join(base, "policy")
	require.NoError(t, os.Mkdir(policy, 0o700))
	mirror = filepath.Join(base, "mirror")
	syncMirror(t, state, mirror)
	wrapped = new(int)
	r = &nodeCommandRunner{
		stateDir:  state,
		policyDir: policy,
		sandbox:   &sandboxCheck{probe: func(context.Context) bool { return true }, now: time.Now},
		wrap: func(_, _ string, argv []string) ([]string, []string, error) {
			*wrapped++
			return argv, nil, nil
		},
		shell:       "/bin/sh",
		grace:       time.Second,
		reap:        time.Second,
		signalGroup: signalProcessGroup,
		extraRoots:  grantedRoots,
	}
	return r, base, mirror, wrapped
}

// readPID waits for the first line of out to be a process ID and returns it.
func readPID(t *testing.T, out *lockedBuffer) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		line, complete := strings.CutSuffix(out.String(), "\n")
		if !complete {
			return false
		}
		n, err := strconv.Atoi(line)
		pid = n
		return err == nil
	}, time.Second, 5*time.Millisecond, "the command didn't print its descendant's process ID")
	return pid
}

// killLeftover kills pid at the end of the test, in case the runner left it.
func killLeftover(t *testing.T, pid int) {
	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill the leftover process %d: %v", pid, err)
		}
	})
}

// unsyncedDirectories makes directories a node refuses to run commands in,
// beside and inside the mirror of r, and returns each with the refusal.
func unsyncedDirectories(t *testing.T, base, mirror string) map[string]string {
	t.Helper()
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(mirror, link))
	sub := filepath.Join(mirror, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	linkedSub := filepath.Join(mirror, "linked")
	require.NoError(t, os.Symlink(sub, linkedSub))
	outside := func(dir string) string {
		return dir + " isn't in a directory Tau synced to this node; sync the project first"
	}
	missing, missingSub := filepath.Join(base, "missing"), filepath.Join(mirror, "missing")
	return map[string]string{
		plain:      outside(plain),
		link:       outside(link),
		linkedSub:  outside(linkedSub),
		missing:    missing + " doesn't exist on this node; sync the project first",
		missingSub: missingSub + " doesn't exist on this node; sync the project first",
	}
}

func TestNodeCommandRunnerRefusesUnsyncedDirectories(t *testing.T) {
	r, base, mirror, wrapped := testNodeRunner(t)

	for dir, want := range unsyncedDirectories(t, base, mirror) {
		code, err := r.run(t.Context(), coord.NodeCommand{Directory: dir, Command: "true"}, io.Discard, io.Discard)
		assert.Equal(t, -1, code)
		e, ok := errors.AsType[*coord.Error](err)
		require.True(t, ok, "%s: error %v isn't a coordinator error", dir, err)
		assert.Equal(t, coord.CodeNotFound, e.Code)
		assert.Equal(t, want, e.Message)
	}
	assert.Zero(t, *wrapped, "a refused directory started a command")

	code, err := r.run(t.Context(), coord.NodeCommand{Directory: mirror, Command: "exit 3"}, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.Equal(t, 1, *wrapped, "the command didn't go through the sandbox")
}

func TestNodeCommandRunnerRunsCommand(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	t.Setenv("TAU_NODE_SECRET", "x")
	t.Setenv("SSH_AUTH_SOCK", "/run/agent.sock")
	t.Setenv("ANTHROPIC_API_KEY", "secret")
	t.Setenv("LC_TIME", "C")

	var stdout, stderr bytes.Buffer
	code, err := r.run(t.Context(), coord.NodeCommand{Directory: mirror, Command: "echo out; echo err >&2; pwd; env; exit 7"}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 7, code)
	assert.Equal(t, "err\n", stderr.String())
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	assert.Equal(t, "out", lines[0])
	assert.Equal(t, mirror, lines[1], "the command didn't run in the project")
	assert.Contains(t, lines, "LC_TIME=C")
	assert.NotContains(t, lines, "ANTHROPIC_API_KEY=secret", "the command got the daemon's API key")
	// The test's sandbox wrapper runs the command as its own launcher, so
	// the command sees what the launcher is asked.
	quiet := sandbox.QuietEnv + "=1"
	assert.Contains(t, lines, quiet, "the launcher may warn in the command's error output")
	for _, line := range lines[2:] {
		if line == quiet {
			continue
		}
		assert.False(t, strings.HasPrefix(line, "TAU_") || strings.HasPrefix(line, "SSH_"), "the command inherited %q", line)
	}
}

func TestNodeCommandRunnerRunsCommandStartingWithDash(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	var wrapped []string
	r.wrap = func(_, _ string, argv []string) ([]string, []string, error) {
		wrapped = argv
		return argv, nil, nil
	}
	const command = "-x 2>/dev/null; echo marker"
	var stdout, stderr bytes.Buffer
	code, err := r.run(t.Context(), coord.NodeCommand{Directory: mirror, Command: command}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, []string{"/bin/sh", "-c", "--", command}, wrapped)
	assert.Equal(t, 0, code, "standard error: %s", stderr.String())
	assert.Equal(t, "marker\n", stdout.String(), "the shell took the command line for its options")
}

func TestNodeCommandRunnerMergesStreams(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	const command = "echo a; echo b >&2; echo c"
	var stdout, stderr bytes.Buffer
	code, err := r.run(t.Context(), coord.NodeCommand{Directory: mirror, Command: command, Merge: true}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "a\nb\nc\n", stdout.String(), "the streams weren't merged in order")
	assert.Empty(t, stderr.String())

	stdout.Reset()
	code, err = r.run(t.Context(), coord.NodeCommand{Directory: mirror, Command: command}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, "a\nc\n", stdout.String())
	assert.Equal(t, "b\n", stderr.String())
}

func TestNodeLauncherEnvironment(t *testing.T) {
	got := nodeLauncherEnvironment([]string{"PATH=/bin", "TAU_COORD_TOKEN=t"}, []string{"TAU_SANDBOXED=1"})
	assert.Equal(t, []string{"PATH=/bin", "TAU_SANDBOXED=1", sandbox.QuietEnv + "=1"}, got)
}

// lockedBuffer is a buffer a command writes to while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// processGone reports whether pid has exited. A zombie has exited too.
func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return true
	}
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	// The state follows the command name, which is in parentheses.
	end := bytes.LastIndexByte(data, ')')
	return end >= 0 && end+2 < len(data) && data[end+2] == 'Z'
}

func TestNodeCommandRunnerStopsProcessGroup(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	r.grace = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout lockedBuffer
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Ignoring SIGTERM, which the background child inherits, makes
		// the runner escalate to SIGKILL.
		code, err := r.run(ctx, coord.NodeCommand{Directory: mirror, Command: "trap '' TERM; sleep 30 & echo $!; wait"}, &stdout, io.Discard)
		done <- result{code, err}
	}()
	var child int
	require.Eventually(t, func() bool {
		line, complete := strings.CutSuffix(stdout.String(), "\n")
		if !complete {
			return false
		}
		pid, err := strconv.Atoi(line)
		child = pid
		return err == nil
	}, time.Second, 5*time.Millisecond, "the command didn't start its background child")

	cancel()
	start := time.Now()
	var got result
	select {
	case got = <-done:
	case <-time.After(r.grace + time.Second):
		t.Fatal("the runner didn't return after its context ended")
	}
	assert.Less(t, time.Since(start), r.grace+time.Second)
	assert.Equal(t, -1, got.code)
	require.NoError(t, got.err)
	assert.Eventually(t, func() bool { return processGone(child) }, time.Second, 5*time.Millisecond, "the background child outlived the command")
}

// runResult is what nodeCommandRunner.run returned.
type runResult struct {
	code int
	err  error
}

// startRun runs command in the background and delivers what run returns.
func startRun(ctx context.Context, r *nodeCommandRunner, dir, command string, stdout, stderr io.Writer) <-chan runResult {
	done := make(chan runResult, 1)
	go func() {
		code, err := r.run(ctx, coord.NodeCommand{Directory: dir, Command: command}, stdout, stderr)
		done <- runResult{code, err}
	}()
	return done
}

// awaitRun returns what run returned, failing the test if it takes longer
// than limit.
func awaitRun(t *testing.T, done <-chan runResult, limit time.Duration) runResult {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(limit):
		t.Fatalf("the runner didn't return within %s", limit)
	}
	return runResult{}
}

// seqOutput is what `seq 1 n` prints.
func seqOutput(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteByte('\n')
	}
	return b.String()
}

// heldWriter accepts writes until one would take it past limit bytes, then
// blocks every write until release is called, like a reader that falls
// behind.
type heldWriter struct {
	limit    int
	released chan struct{}
	release  func()
	buf      lockedBuffer
}

func newHeldWriter(t *testing.T, limit int) *heldWriter {
	w := &heldWriter{limit: limit, released: make(chan struct{})}
	w.release = sync.OnceFunc(func() { close(w.released) })
	t.Cleanup(w.release)
	return w
}

func (w *heldWriter) Write(p []byte) (int, error) {
	w.buf.mu.Lock()
	over := w.buf.buf.Len()+len(p) > w.limit
	w.buf.mu.Unlock()
	if over {
		<-w.released
	}
	return w.buf.Write(p)
}

func TestNodeCommandRunnerWaitsForSlowReader(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	want := seqOutput(40_000)
	// What follows the blocked write fits in the smallest pipe the kernel
	// hands out (one page, when the user holds many pipes), so the command
	// can exit while the writer is still blocked.
	stdout := newHeldWriter(t, len(want)-2<<10)
	var stderr lockedBuffer
	done := startRun(t.Context(), r, mirror, "seq 1 40000; echo written >&2", stdout, &stderr)

	require.Eventually(t, func() bool { return stderr.String() == "written\n" }, time.Second, 5*time.Millisecond,
		"the command didn't finish writing while the reader was behind")
	select {
	case got := <-done:
		t.Fatalf("the runner returned (%d, %v) before the output was delivered", got.code, got.err)
	case <-time.After(300 * time.Millisecond):
	}
	stdout.release()

	got := awaitRun(t, done, time.Second)
	require.NoError(t, got.err)
	assert.Equal(t, 0, got.code)
	assert.Equal(t, want, stdout.buf.String(), "output was lost or reordered")
}

func TestNodeCommandRunnerDeliversBothStreams(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	want := seqOutput(40_000)
	var stdout, stderr bytes.Buffer
	got := awaitRun(t, startRun(t.Context(), r, mirror, "seq 1 40000 >&2 & seq 1 40000; wait", &stdout, &stderr), time.Second)
	require.NoError(t, got.err)
	assert.Equal(t, 0, got.code)
	assert.Equal(t, want, stdout.String(), "standard output is incomplete")
	assert.Equal(t, want, stderr.String(), "standard error is incomplete")
}

func TestNodeCommandRunnerStopsDespiteEscapedDescendant(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid isn't installed")
	}
	r.grace = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout lockedBuffer
	// The descendant runs in a session of its own, outside the command's
	// process group, and keeps standard output open.
	done := startRun(ctx, r, mirror, `setsid sh -c 'echo $$; exec sleep 30' & wait`, &stdout, io.Discard)
	var stray int
	require.Eventually(t, func() bool {
		line, complete := strings.CutSuffix(stdout.String(), "\n")
		if !complete {
			return false
		}
		pid, err := strconv.Atoi(line)
		stray = pid
		return err == nil
	}, time.Second, 5*time.Millisecond, "the command didn't start its descendant")
	t.Cleanup(func() {
		if err := syscall.Kill(stray, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill the stray descendant %d: %v", stray, err)
		}
	})

	cancel()
	got := awaitRun(t, done, r.grace+time.Second)
	assert.Equal(t, -1, got.code)
	require.NoError(t, got.err)
}

// failingWriter accepts its first write and fails every later one.
type failingWriter struct {
	writes int
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, errors.New("the reader is gone")
	}
	return len(p), nil
}

func TestNodeCommandRunnerSurvivesFailingWriter(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	var (
		stdout failingWriter
		stderr bytes.Buffer
	)
	got := awaitRun(t, startRun(t.Context(), r, mirror, "seq 1 40000; echo finished >&2; exit 5", &stdout, &stderr), time.Second)
	require.NoError(t, got.err)
	assert.Equal(t, 5, got.code)
	assert.Equal(t, "finished\n", stderr.String(), "the command didn't run to the end")
	assert.Greater(t, stdout.writes, 1, "the writer never failed")
}

func TestNodeCommandEnvironment(t *testing.T) {
	got := nodeCommandEnvironment([]string{
		"DISPLAY=:0",
		"WAYLAND_DISPLAY=wayland-0",
		"XAUTHORITY=/home/u/.Xauthority",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"ANTHROPIC_API_KEY=sk-secret",
		"GITHUB_TOKEN=ghp-secret",
		"TAU_X=1",
		"SSH_AUTH_SOCK=/run/agent.sock",
		"LC_ALL=C.UTF-8",
		"PATH=/usr/bin:/bin",
	})
	assert.Equal(t, []string{"LC_ALL=C.UTF-8", "PATH=/usr/bin:/bin"}, got)

	allowed := []string{"PATH=/bin", "HOME=/home/u", "USER=u", "LOGNAME=u", "SHELL=/bin/sh", "LANG=C", "LANGUAGE=en", "TERM=xterm", "TZ=UTC", "LC_TIME=C"}
	assert.Equal(t, allowed, nodeCommandEnvironment(append(slices.Clone(allowed), "PWD=/daemon", "MY_PATH=/x")))
}

func TestNodeCommandRunnerStopsGroupAfterLeaderExits(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	r.grace = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout lockedBuffer
	// The shell leading the group dies on SIGTERM; its child, in the same
	// group, ignores it.
	done := startRun(ctx, r, mirror, `sh -c 'trap "" TERM; echo $$; exec sleep 30' & wait`, &stdout, io.Discard)
	child := readPID(t, &stdout)
	killLeftover(t, child)

	cancel()
	got := awaitRun(t, done, r.grace+time.Second)
	assert.Equal(t, -1, got.code)
	require.NoError(t, got.err)
	assert.True(t, processGone(child), "the child outlived the command")
}

func TestNodeCommandRunnerGivesDescendantsTheGrace(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	r.grace = 1500 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout lockedBuffer
	// The shell leading the group dies on SIGTERM at once; its child takes
	// 100 ms to clean up.
	done := startRun(ctx, r, mirror,
		`sh -c 'trap "sleep 0.1; echo done >cleaned; exit 0" TERM; echo $$; while :; do sleep 0.01; done' & wait`, &stdout, io.Discard)
	child := readPID(t, &stdout)
	killLeftover(t, child)

	cancel()
	start := time.Now()
	got := awaitRun(t, done, r.grace+time.Second)
	elapsed := time.Since(start)
	assert.Equal(t, -1, got.code)
	require.NoError(t, got.err)
	data, err := os.ReadFile(filepath.Join(mirror, "cleaned"))
	require.NoError(t, err, "the child wasn't given the time to clean up")
	assert.Equal(t, "done\n", string(data))
	assert.Less(t, elapsed, r.grace, "the runner waited out the grace period after the group was gone")
	assert.True(t, processGone(child))
}

func TestNodeCommandRunnerReportsFailedCleanup(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	r.grace = 50 * time.Millisecond
	r.reap = 50 * time.Millisecond
	// The group is reported as never emptying. Only SIGKILL reaches it, so
	// the command's leader is still reaped and run can return.
	r.signalGroup = func(group int, sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			return signalProcessGroup(group, sig)
		}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout lockedBuffer
	done := startRun(ctx, r, mirror, "echo $$; exec sleep 30", &stdout, io.Discard)
	leader := readPID(t, &stdout)
	killLeftover(t, leader)

	cancel()
	got := awaitRun(t, done, time.Second)
	assert.Equal(t, -1, got.code)
	require.ErrorIs(t, got.err, errProcessesRemain)
	assert.ErrorContains(t, got.err, "command stopped, but its cleanup failed")
	assert.True(t, processGone(leader), "the command outlived SIGKILL")
}

func TestStopProcessGroup(t *testing.T) {
	// signals records what stopProcessGroup sends and fails the test for
	// anything sent after the group was reported empty.
	type signals struct {
		sent  []syscall.Signal
		empty bool
	}
	record := func(t *testing.T, s *signals, sig syscall.Signal) {
		t.Helper()
		if s.empty {
			t.Errorf("signal %d sent after the group was reported empty", sig)
		}
		s.sent = append(s.sent, sig)
	}

	t.Run("group empties after SIGTERM", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		var s signals
		err := stopProcessGroup(done, time.Second, time.Second, func(sig syscall.Signal) error {
			record(t, &s, sig)
			if sig == 0 && len(s.sent) == 4 {
				s.empty = true
				return syscall.ESRCH
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, []syscall.Signal{syscall.SIGTERM, 0, 0, 0}, s.sent)
	})

	t.Run("group killed after the grace period", func(t *testing.T) {
		done := make(chan struct{})
		var (
			s      signals
			killed bool
		)
		err := stopProcessGroup(done, 50*time.Millisecond, time.Second, func(sig syscall.Signal) error {
			record(t, &s, sig)
			switch {
			case sig == syscall.SIGKILL:
				killed = true
				close(done)
			case sig == 0 && killed:
				s.empty = true
				return syscall.ESRCH
			}
			return nil
		})
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(s.sent), 4)
		assert.Equal(t, syscall.SIGTERM, s.sent[0])
		for _, sig := range s.sent[1 : len(s.sent)-2] {
			assert.Equal(t, syscall.Signal(0), sig, "only probes during the grace period")
		}
		assert.Equal(t, []syscall.Signal{syscall.SIGKILL, 0}, s.sent[len(s.sent)-2:])
	})

	t.Run("group gone by SIGKILL", func(t *testing.T) {
		done := make(chan struct{})
		var s signals
		err := stopProcessGroup(done, 30*time.Millisecond, time.Second, func(sig syscall.Signal) error {
			record(t, &s, sig)
			if sig == syscall.SIGKILL {
				s.empty = true
				close(done)
				return syscall.ESRCH
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, syscall.SIGKILL, s.sent[len(s.sent)-1])
	})

	t.Run("group never empties", func(t *testing.T) {
		done := make(chan struct{})
		var s signals
		err := stopProcessGroup(done, 30*time.Millisecond, 60*time.Millisecond, func(sig syscall.Signal) error {
			record(t, &s, sig)
			if sig == syscall.SIGKILL {
				close(done)
			}
			return nil
		})
		require.ErrorIs(t, err, errProcessesRemain)
		assert.ErrorContains(t, err, "processes of the command are still running")
		kill := slices.Index(s.sent, syscall.SIGKILL)
		require.Positive(t, kill, "no SIGKILL was sent")
		assert.Equal(t, syscall.SIGTERM, s.sent[0])
		for _, sig := range slices.Concat(s.sent[1:kill], s.sent[kill+1:]) {
			assert.Equal(t, syscall.Signal(0), sig, "only one SIGTERM and one SIGKILL")
		}
		assert.Greater(t, len(s.sent), kill+1, "the group wasn't checked after SIGKILL")
	})

	t.Run("group already gone", func(t *testing.T) {
		exited := make(chan struct{})
		var s signals
		err := stopProcessGroup(exited, time.Minute, time.Minute, func(sig syscall.Signal) error {
			record(t, &s, sig)
			s.empty = true
			close(exited)
			return syscall.ESRCH
		})
		require.NoError(t, err, "a group that is already gone isn't an error")
		assert.Equal(t, []syscall.Signal{syscall.SIGTERM}, s.sent)
	})
}

func TestNodeRunCommand(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		wantNode    string
		wantCommand string
		wantErr     string
	}{
		{name: "one argument is a command line", args: []string{"n64", "cd sub && make test"}, wantNode: "n64", wantCommand: "cd sub && make test"},
		{name: "words are quoted", args: []string{"n64", "go", "test", "-run", "A|B", "./..."}, wantNode: "n64", wantCommand: "go test -run 'A|B' ./..."},
		{name: "quotes and empty words", args: []string{"n64", "echo", "it's", ""}, wantNode: "n64", wantCommand: `echo 'it'\''s' ''`},
		{name: "no arguments", wantErr: "usage: tau node run"},
		{name: "no command", args: []string{"n64"}, wantErr: "usage: tau node run"},
		{name: "invalid node", args: []string{"N64", "make"}, wantErr: "node name"},
		{name: "blank command", args: []string{"n64", "  "}, wantErr: "the command is empty"},
		{name: "command too long", args: []string{"n64", strings.Repeat("x", coord.MaxCommandBytes+1)}, wantErr: "longer than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, command, err := nodeRunCommand(tc.args)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantNode, node)
			assert.Equal(t, tc.wantCommand, command)
		})
	}
}

// nodeRunSubcommand returns the `tau node run` command of root.
func nodeRunSubcommand(t *testing.T, root *cli.Command) *cli.Command {
	t.Helper()
	node := root.Command("node")
	require.NotNil(t, node)
	run := node.Command("run")
	require.NotNil(t, run)
	return run
}

func TestNodeRunArgs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		wantCommand string
		wantNoSync  bool
		wantResults []string
		wantTimeout string
	}{
		{name: "flag before the node", args: []string{"--no-sync", "n64", "--", "cat", "f"}, wantCommand: "cat f", wantNoSync: true},
		{name: "flag after the node", args: []string{"n64", "--no-sync", "--", "cat", "f"}, wantCommand: "cat f", wantNoSync: true},
		{name: "flag after the node without --", args: []string{"n64", "--no-sync", "cat", "f"}, wantCommand: "cat f", wantNoSync: true},
		{name: "the command's own flags", args: []string{"n64", "go", "test", "-v", "./..."}, wantCommand: "go test -v ./..."},
		{name: "command starting with a dash", args: []string{"n64", "--", "-x"}, wantCommand: "-x"},
		{name: "the command's own --", args: []string{"n64", "rm", "--", "-f"}, wantCommand: "rm -- -f"},
		{name: "Tau's flag after the command starts", args: []string{"n64", "ls", "--no-sync"}, wantCommand: "ls --no-sync"},
		{
			name:        "values in both places",
			args:        []string{"--result", "a.txt", "n64", "--result=b,c.txt", "--timeout", "5s", "make"},
			wantCommand: "make", wantResults: []string{"a.txt", "b,c.txt"}, wantTimeout: "5s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRootCommand()
			root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
			var (
				reached       bool
				node, command string
				noSync        bool
				results       []string
				timeout       string
			)
			nodeRunSubcommand(t, root).Action = func(_ context.Context, cmd *cli.Command) error {
				var err error
				node, command, err = nodeRunArgs(cmd)
				if err != nil {
					return err
				}
				reached = true
				noSync, results, timeout = cmd.Bool("no-sync"), cmd.StringSlice("result"), cmd.String("timeout")
				return nil
			}
			require.NoError(t, root.Run(t.Context(), append([]string{"tau", "node", "run"}, tc.args...)))
			require.True(t, reached)
			assert.Equal(t, "n64", node)
			assert.Equal(t, tc.wantCommand, command)
			assert.Equal(t, tc.wantNoSync, noSync)
			if tc.wantResults == nil {
				assert.Empty(t, results)
			} else {
				assert.Equal(t, tc.wantResults, results)
			}
			assert.Equal(t, tc.wantTimeout, timeout)
		})
	}
}

func TestNodeRunAfterRootNodeFlag(t *testing.T) {
	root := newRootCommand()
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	var node, command string
	nodeRunSubcommand(t, root).Action = func(_ context.Context, cmd *cli.Command) error {
		var err error
		node, command, err = nodeRunArgs(cmd)
		return err
	}
	require.NoError(t, root.Run(t.Context(), []string{"tau", "--node", "n64", "node", "run", "build", "--", "make"}))
	assert.Equal(t, "build", node)
	assert.Equal(t, "make", command)
}

// runNodeRunAgainst runs tau with rootArgs, then `node run` against the
// coordinator at path in the project dir, then runArgs.
func runNodeRunAgainst(t *testing.T, path, dir string, rootArgs, runArgs []string) error {
	t.Helper()
	root := newRootCommand()
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	root.Writer, root.ErrWriter = io.Discard, io.Discard
	args := slices.Concat([]string{"tau"}, rootArgs, []string{"node", "run", "--socket", path, "--project", dir}, runArgs)
	return root.Run(t.Context(), args)
}

func TestNodeRunSendsUnsafe(t *testing.T) {
	operations := []string{coord.TypeRunCommand, coord.OperationNodeUnsafe}
	for _, tc := range []struct {
		name     string
		rootArgs []string
		runArgs  []string
		unsafe   bool
	}{
		{name: "sandboxed", runArgs: []string{"n64", "--", "make"}},
		{name: "--unsafe before the node", runArgs: []string{"--unsafe", "n64", "--", "make"}, unsafe: true},
		{name: "--unsafe after the node", runArgs: []string{"n64", "--unsafe", "make"}, unsafe: true},
		{name: "the root's --unsafe", rootArgs: []string{"--unsafe"}, runArgs: []string{"n64", "--", "make"}, unsafe: true},
		{name: "the command's own --unsafe", runArgs: []string{"n64", "make", "--unsafe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, frames := serveRestartCoordinator(t, operations, startReplacement)
			dir := t.TempDir()

			require.NoError(t, runNodeRunAgainst(t, path, dir, tc.rootArgs, tc.runArgs))

			var f coord.Frame
			select {
			case f = <-frames:
			case <-time.After(time.Second):
				t.Fatal("no command reached the coordinator")
			}
			require.Equal(t, coord.TypeRunCommand, f.Type)
			require.NotNil(t, f.Run)
			assert.Equal(t, "n64", f.Node)
			assert.Equal(t, tc.unsafe, f.Run.Unsafe)
		})
	}
}

func TestNodeRunRefusesUnsafeWithoutSupport(t *testing.T) {
	path, frames := serveRestartCoordinator(t, []string{coord.TypeRunCommand}, startReplacement)

	err := runNodeRunAgainst(t, path, t.TempDir(), nil, []string{"--unsafe", "n64", "--", "make"})

	coder, ok := errors.AsType[cli.ExitCoder](err)
	require.True(t, ok, "error %v has no exit status", err)
	assert.Equal(t, ExitSubsystemError, coder.ExitCode())
	assert.Equal(t, "The running daemon doesn't run commands outside the sandbox on nodes. Restart tau daemon on the current build.", err.Error())
	assert.Empty(t, frames, "the refused command reached the coordinator")
}

func TestNodeRunRefusesUnknownFlags(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "absent.sock")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"n64", "--bogus", "x"}, "unknown flag --bogus"},
		{[]string{"--bogus", "n64", "x"}, "unknown flag --bogus"},
		{[]string{"n64", "--timeout"}, "--timeout needs a value"},
	} {
		root := newRootCommand()
		root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
		err := root.Run(t.Context(), append([]string{"tau", "node", "run", "--socket", socket}, tc.args...))
		coder, ok := errors.AsType[cli.ExitCoder](err)
		require.True(t, ok, "%q: error %v has no exit status", tc.args, err)
		assert.Equal(t, ExitUserError, coder.ExitCode(), "%q: %v", tc.args, err)
		assert.Contains(t, err.Error(), tc.want, "%q", tc.args)
		assert.Contains(t, err.Error(), "usage: tau node run", "%q", tc.args)
	}
}

func TestNodeRunHelp(t *testing.T) {
	root := newRootCommand()
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	var stdout bytes.Buffer
	root.Writer = &stdout
	require.NoError(t, root.Run(t.Context(), []string{"tau", "node", "run", "--help"}))
	assert.Contains(t, stdout.String(), "--no-sync")
	assert.Contains(t, stdout.String(), "<node> [options] [--] <command>")
}

func TestNodeRunOutputEndsLines(t *testing.T) {
	for _, tc := range []struct {
		name       string
		write      func(h rpcclient.CommandHandler)
		wantStderr string
	}{
		{"no output", func(rpcclient.CommandHandler) {}, ""},
		{"unfinished output", func(h rpcclient.CommandHandler) { h.Stdout([]byte("a|b")) }, "\n"},
		{"finished output", func(h rpcclient.CommandHandler) { h.Stdout([]byte("a|b\n")) }, ""},
		{"unfinished error output last", func(h rpcclient.CommandHandler) {
			h.Stdout([]byte("out\n"))
			h.Stderr([]byte("err"))
		}, "err\n"},
		{"finished error output last", func(h rpcclient.CommandHandler) {
			h.Stdout([]byte("out"))
			h.Stderr([]byte("err\n"))
		}, "err\n"},
		{"empty chunk", func(h rpcclient.CommandHandler) {
			h.Stdout([]byte("out"))
			h.Stderr(nil)
		}, "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			out := &nodeRunOutput{stdout: &stdout, stderr: &stderr}
			tc.write(nodeRunHandler("n64", out))
			out.endLine()
			assert.Equal(t, tc.wantStderr, stderr.String())
			out.endLine()
			assert.Equal(t, tc.wantStderr, stderr.String(), "a second status line got another newline")
		})
	}
}

func TestNodeRunFlags(t *testing.T) {
	timeout, err := nodeRunTimeout("")
	require.NoError(t, err)
	assert.Zero(t, timeout)
	timeout, err = nodeRunTimeout("1m30s")
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, timeout)
	_, err = nodeRunTimeout("-5s")
	require.ErrorContains(t, err, "can't be negative")
	_, err = nodeRunTimeout("soon")
	require.ErrorContains(t, err, "isn't a duration")

	results, err := nodeRunResults([]string{"out/report.html", "shot.png"})
	require.NoError(t, err)
	assert.Equal(t, []string{"out/report.html", "shot.png"}, results)
	for _, bad := range []string{"/etc/passwd", "../up", "a/../b", ".git/config", ""} {
		_, err := nodeRunResults([]string{"ok.txt", bad})
		require.Error(t, err, "result %q was accepted", bad)
		assert.Contains(t, err.Error(), fmt.Sprintf("%q", bad), "the refusal doesn't name the path")
	}
	tooMany := make([]string, coord.MaxCommandResults+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("f%d.txt", i)
	}
	_, err = nodeRunResults(tooMany)
	require.ErrorContains(t, err, "at most 16")
	results, err = nodeRunResults(append(tooMany[1:], tooMany[1]))
	require.NoError(t, err, "a repeated path counted against the limit")
	assert.Equal(t, tooMany[1:], results)
}

func TestNodeRunDropsRepeatedResults(t *testing.T) {
	root := newRootCommand()
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	var results []string
	nodeRunSubcommand(t, root).Action = func(_ context.Context, cmd *cli.Command) error {
		if _, _, err := nodeRunArgs(cmd); err != nil {
			return err
		}
		var err error
		results, err = nodeRunResults(cmd.StringSlice("result"))
		return err
	}
	args := []string{"tau", "node", "run", "n64", "--result", "a", "--result", "a", "--result", "b", "--", "make"}
	require.NoError(t, root.Run(t.Context(), args))
	assert.Equal(t, []string{"a", "b"}, results)
}

func TestNodeRunExitCode(t *testing.T) {
	for _, tc := range []struct {
		outcome coord.CommandOutcome
		want    int
	}{
		{coord.CommandOutcome{ExitCode: 0}, 0},
		{coord.CommandOutcome{ExitCode: 3}, 3},
		{coord.CommandOutcome{ExitCode: 255}, 255},
		{coord.CommandOutcome{ExitCode: -1}, 255},
		{coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptTimeout}, 124},
		{coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptCancelled}, 130},
		{coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptLinkLost}, 255},
		{coord.CommandOutcome{ExitCode: 0, Interrupted: "something new"}, 255},
	} {
		assert.Equal(t, tc.want, nodeRunExitCode(tc.outcome), "%+v", tc.outcome)
	}
}

func TestNodeRunReportLines(t *testing.T) {
	assert.Equal(t, "Waiting for n64: 1 command ahead", nodeRunStageLine("n64", coord.CommandQueued, 1))
	assert.Equal(t, "Waiting for n64: 3 commands ahead", nodeRunStageLine("n64", coord.CommandQueued, 3))
	assert.Equal(t, "Waiting for n64: 0 commands ahead", nodeRunStageLine("n64", coord.CommandQueued, 0))
	assert.Equal(t, "Syncing to n64...", nodeRunStageLine("n64", coord.CommandSyncing, 0))
	assert.Empty(t, nodeRunStageLine("n64", coord.CommandRunning, 0))

	assert.Equal(t, "n64: exit 0 after 12.3s", nodeRunEndLine("n64", 0, coord.CommandOutcome{DurationMS: 12_345}))
	assert.Equal(t, "n64: exit 2 after 0.0s", nodeRunEndLine("n64", 0, coord.CommandOutcome{ExitCode: 2}))
	assert.Equal(t, "n64: ended by a signal after 1.0s", nodeRunEndLine("n64", 0, coord.CommandOutcome{ExitCode: -1, DurationMS: 1000}))
	assert.Equal(t, "n64: timed out after 5m0s and was stopped", nodeRunEndLine("n64", 5*time.Minute, coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptTimeout}))
	assert.Equal(t, "n64: cancelled and stopped", nodeRunEndLine("n64", 0, coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptCancelled}))
	assert.Equal(t, "n64: the link was lost; the node stops the command when it notices, and its exit status is unknown",
		nodeRunEndLine("n64", 0, coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptLinkLost}))

	assert.False(t, syncSavedNodeChanges(nil))
	assert.False(t, syncSavedNodeChanges(&coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/p", Files: 3}}}))
	for _, root := range []coord.SyncRoot{{Captured: "snap"}, {Kept: "k"}, {Dropped: []string{"old"}}} {
		assert.True(t, syncSavedNodeChanges(&coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/q"}, root}}), "%+v", root)
	}
}

func TestNodeRunFileLines(t *testing.T) {
	// What coord.ResultFiles.Commit returns: a file it moved into place, one
	// the node reported an error for, and one that arrived short.
	committed := []coord.CommandFile{
		{Path: "out/report.html", Size: 12_300},
		{Path: "missing.txt", Error: "no such file"},
		{Path: "part.bin", Error: "arrived incomplete: 10 of 4000 bytes"},
		{Path: "bad\x1b.txt", Error: "refused\x1b[2J"},
	}
	assert.Equal(t, []string{
		"Saved out/report.html (12.3 kB)",
		"Result file missing.txt: no such file",
		"Result file part.bin: arrived incomplete: 10 of 4000 bytes",
		"Result file bad?.txt: refused?[2J",
	}, nodeRunFileLines(committed))
	assert.Empty(t, nodeRunFileLines(nil))
}

func TestNodeRunReportsOutputItCouldNotWrite(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcome  coord.CommandOutcome
		wantCode int
	}{
		{"a command that succeeded fails", coord.CommandOutcome{ExitCode: 0}, ExitSubsystemError},
		{"a command that failed keeps its status", coord.CommandOutcome{ExitCode: 3}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				stdout failingWriter
				stderr bytes.Buffer
			)
			out := &nodeRunOutput{stdout: &stdout, stderr: &stderr}
			h := nodeRunHandler("n64", out)
			h.Stdout([]byte("first\n"))
			h.Stdout([]byte("second\n"))
			h.Stdout([]byte("third\n"))
			h.Stderr([]byte("err\n"))
			assert.Equal(t, 2, stdout.writes, "output was still written to a stream that failed")

			code := nodeRunReport(&stderr, "n64", 0, tc.outcome, nil, out)

			assert.Equal(t, tc.wantCode, code)
			lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
			require.Len(t, lines, 3)
			assert.Equal(t, "err", lines[0])
			assert.Equal(t, nodeRunEndLine("n64", 0, tc.outcome), lines[1])
			assert.Equal(t, "couldn't write the command's output here: the reader is gone", lines[2])
		})
	}

	var stdout, stderr bytes.Buffer
	out := &nodeRunOutput{stdout: &stdout, stderr: &stderr}
	nodeRunHandler("n64", out).Stdout([]byte("fine\n"))
	assert.Zero(t, nodeRunReport(&stderr, "n64", 0, coord.CommandOutcome{}, nil, out))
	assert.NotContains(t, stderr.String(), "couldn't write")
}

func TestNodeRunFailureShowsSyncBeforeRefusal(t *testing.T) {
	const project = "/home/user/project"
	refusal := &coord.Error{Code: coord.CodeUnavailable, Message: "the sandbox isn't usable on this node"}
	requireRefused := func(t *testing.T, err error) {
		t.Helper()
		coder, ok := errors.AsType[cli.ExitCoder](err)
		require.True(t, ok, "error %v has no exit status", err)
		assert.Equal(t, ExitSubsystemError, coder.ExitCode())
		assert.Equal(t, refusal.Message, err.Error())
	}

	var stderr bytes.Buffer
	err := nodeRunFailure(t.Context(), &stderr, "build", project, &rpcclient.CommandSyncedError{Err: refusal, Sync: coord.SyncReport{
		Roots: []coord.SyncRoot{{
			Directory: project, Target: project, Snapshot: "7fcdbe6d0123456789abcdef0123456789abcdef",
			Files: 1, Bytes: 10, Captured: "20261228T064512Z-576ecf0c",
		}},
		DurationMS: 600,
	}})
	requireRefused(t, err)
	assert.Contains(t, stderr.String(), "  build had changes there; saved as 20261228T064512Z-576ecf0c\n")
	assert.Contains(t, stderr.String(), "  Get them with: tau node fetch build --snapshot 20261228T064512Z-576ecf0c\n")

	stderr.Reset()
	err = nodeRunFailure(t.Context(), &stderr, "build", project, &rpcclient.CommandSyncedError{Err: refusal, Sync: coord.SyncReport{
		Roots:      []coord.SyncRoot{{Directory: project, Target: project, Snapshot: "7fcdbe6d0123456789abcdef0123456789abcdef", Unchanged: true}},
		DurationMS: 300,
	}})
	requireRefused(t, err)
	assert.Empty(t, stderr.String(), "a sync that saved nothing was reported")

	err = nodeRunFailure(t.Context(), &stderr, "build", project, refusal)
	requireRefused(t, err)
	assert.Empty(t, stderr.String(), "a refusal without a sync printed a report")
}

func TestNodeRunFailureHintNamesProjectGivenWithFlag(t *testing.T) {
	const project = "/home/user/other checkout"
	refusal := &coord.Error{Code: coord.CodeUnavailable, Message: "the sandbox isn't usable on this node"}
	synced := &rpcclient.CommandSyncedError{Err: refusal, Sync: coord.SyncReport{
		Roots: []coord.SyncRoot{{
			Directory: project, Target: project, Snapshot: "7fcdbe6d0123456789abcdef0123456789abcdef",
			Files: 1, Bytes: 10, Captured: "20261228T064512Z-576ecf0c",
		}},
		DurationMS: 600,
	}}

	var stderr bytes.Buffer
	err := nodeRunFailure(t.Context(), &stderr, "build", fetchHintProject(project, project), synced)
	require.Error(t, err)
	assert.Contains(t, stderr.String(), "  Get them with: tau node fetch build --snapshot 20261228T064512Z-576ecf0c --project '/home/user/other checkout'\n")

	stderr.Reset()
	err = nodeRunFailure(t.Context(), &stderr, "build", fetchHintProject("", project), synced)
	require.Error(t, err)
	assert.Contains(t, stderr.String(), "  Get them with: tau node fetch build --snapshot 20261228T064512Z-576ecf0c\n")
}

func TestKeepExitStatus(t *testing.T) {
	closeErr := errors.New("close result files: disk gone")

	var stderr bytes.Buffer
	err := keepExitStatus(cli.Exit("", 3), closeErr, &stderr)
	coder, ok := errors.AsType[cli.ExitCoder](err)
	require.True(t, ok, "error %v has no exit status", err)
	assert.Equal(t, 3, coder.ExitCode(), "the command's exit status was lost")
	assert.Equal(t, "close result files: disk gone\n", stderr.String())

	stderr.Reset()
	err = keepExitStatus(nil, closeErr, &stderr)
	coder, ok = errors.AsType[cli.ExitCoder](err)
	require.True(t, ok, "error %v has no exit status", err)
	assert.Equal(t, ExitSubsystemError, coder.ExitCode())
	assert.Equal(t, "close result files: disk gone\n", stderr.String())

	stderr.Reset()
	want := cli.Exit("", 7)
	assert.Equal(t, want, keepExitStatus(want, nil, &stderr))
	assert.Nil(t, keepExitStatus(nil, nil, &stderr))
	assert.Empty(t, stderr.String())
}

func TestNodeRunArgsStart(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"tau"}, 1},
		{[]string{"tau", "node", "run"}, 3},
		{[]string{"tau", "node", "run", "n64", "x", "--config-dir", "/x"}, 3},
		{[]string{"tau", "--config-dir", "/c", "node", "run", "n64", "x"}, 5},
		{[]string{"tau", "--model=x", "node", "run", "n64", "x"}, 4},
		{[]string{"tau", "--message", "node", "run", "--config-dir", "/p"}, 6},
		{[]string{"tau", "--model", "node", "run"}, 4},
		{[]string{"tau", "review", "the", "node", "run", "output"}, 6},
		{[]string{"tau", "--", "node", "run"}, 4},
		{[]string{"tau", "node", "list"}, 3},
		{[]string{"tau", "-r", "node", "run", "n64", "x"}, 4},
		{[]string{"tau", "--resume", "node", "run", "n64", "x"}, 4},
		{[]string{"tau", "--verbose", "node", "run", "n64", "x"}, 4},
		{[]string{"tau", "--plugin-flag", "node", "run", "n64", "x"}, 4},
		{[]string{"tau", "-session", "s1", "node", "run", "n64", "x"}, 5},
		{[]string{"tau", "--node", "n64", "node", "run", "n64", "x"}, 5},
		{[]string{"tau", "--no-sync", "node", "run", "n64", "x"}, 4},
		{[]string{"tau", "node", "run", "n64", "--no-sync", "x"}, 3},
		{[]string{"tau", "node", "sync", "n64"}, 4},
		{[]string{"tau", "run", "node"}, 3},
	} {
		assert.Equal(t, tc.want, nodeRunArgsStart(tc.args), "%q", tc.args)
	}
}

// mirrorLockPaths returns the lock file of each mirror under stateDir. A
// mirror's lock is named by its key, which is hexadecimal; the lock that
// serializes the creation of mirrors isn't one of them.
func mirrorLockPaths(t *testing.T, stateDir string) []string {
	t.Helper()
	all, err := filepath.Glob(filepath.Join(stateDir, "*.lock"))
	require.NoError(t, err)
	var paths []string
	for _, path := range all {
		if _, err := hex.DecodeString(strings.TrimSuffix(filepath.Base(path), ".lock")); err == nil {
			paths = append(paths, path)
		}
	}
	return paths
}

// heldMirrorLocks returns, for each mirror's lock file under stateDir,
// whether something else holds it now: whether an exclusive lock on it
// fails.
func heldMirrorLocks(t *testing.T, stateDir string) map[string]bool {
	t.Helper()
	paths := mirrorLockPaths(t, stateDir)
	held := make(map[string]bool, len(paths))
	for _, path := range paths {
		lock := flock.New(path)
		locked, err := lock.TryLock()
		require.NoError(t, err)
		held[filepath.Base(path)] = !locked
		require.NoError(t, lock.Close())
	}
	return held
}

func TestNodeCommandRunnerLeaseRefusesUnsyncedDirectories(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	before := heldMirrorLocks(t, r.stateDir)
	require.NotEmpty(t, before)

	for dir, want := range unsyncedDirectories(t, base, mirror) {
		lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: dir})
		assert.Zero(t, lease)
		e, ok := errors.AsType[*coord.Error](err)
		require.True(t, ok, "%s: error %v isn't a coordinator error", dir, err)
		assert.Equal(t, coord.CodeNotFound, e.Code)
		assert.Equal(t, want, e.Message)
		assert.Equal(t, before, heldMirrorLocks(t, r.stateDir), "%s: a refused directory took a lock", dir)
	}
}

func TestNodeCommandRunnerRunsInMirrorSubdirectory(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	lib := filepath.Join(base, "lib")
	syncMirror(t, r.stateDir, lib)
	require.NoError(t, writeGrants(r.policyDir, mirror, []string{lib}))
	sub := filepath.Join(mirror, "sub")
	plantGitFile(t, sub, filepath.Join(base, "elsewhere"))
	var wrappedDir string
	r.wrap = func(_, dir string, argv []string) ([]string, []string, error) {
		wrappedDir = dir
		return argv, nil, nil
	}
	free := heldMirrorLocks(t, r.stateDir)
	require.Len(t, free, 2, "the mirror and its extra root each have a lock")

	lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: sub})
	require.NoError(t, err)
	assert.Equal(t, mirror, lease.Root)
	for name, held := range heldMirrorLocks(t, r.stateDir) {
		assert.True(t, held, "%s could be synced during the lease", name)
	}
	var stdout bytes.Buffer
	code, err := r.run(t.Context(), coord.NodeCommand{Directory: sub, Root: lease.Root, Command: "pwd"}, &stdout, io.Discard)
	lease.Release()

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Equal(t, sub+"\n", stdout.String(), "the command didn't run in the subdirectory")
	assert.Equal(t, sub, wrappedDir)
	assert.Equal(t, free, heldMirrorLocks(t, r.stateDir), "the release didn't free every lock")
}

func TestNodeCommandRunnerSandboxesLeasedMirror(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	sub := filepath.Join(mirror, "a", "b")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	var gotRoot, gotDir string
	r.wrap = func(root, dir string, argv []string) ([]string, []string, error) {
		gotRoot, gotDir = root, dir
		return argv, nil, nil
	}

	for _, dir := range []string{mirror, sub} {
		lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: dir})
		require.NoError(t, err, dir)
		gotRoot, gotDir = "", ""
		code, err := r.run(t.Context(), coord.NodeCommand{Directory: dir, Root: lease.Root, Command: "true"}, io.Discard, io.Discard)
		lease.Release()
		require.NoError(t, err, dir)
		assert.Equal(t, 0, code, dir)
		assert.Equal(t, mirror, gotRoot, "the sandbox of a command in %s didn't get the leased mirror", dir)
		assert.Equal(t, dir, gotDir)

		gotRoot, gotDir = "", ""
		code, err = r.run(t.Context(), coord.NodeCommand{Directory: dir, Command: "true"}, io.Discard, io.Discard)
		require.NoError(t, err, dir)
		assert.Equal(t, 0, code, dir)
		assert.Equal(t, mirror, gotRoot, "the sandbox of a command in %s without a lease didn't get its mirror", dir)
		assert.Equal(t, dir, gotDir)
	}
}

func TestNodeCommandRunnerRefusesDirectoryOutsideLeasedMirror(t *testing.T) {
	r, base, mirror, wrapped := testNodeRunner(t)
	lib := filepath.Join(base, "lib")
	syncMirror(t, r.stateDir, lib)
	sub := filepath.Join(mirror, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))

	for _, root := range []string{lib, base, sub} {
		for _, dir := range []string{mirror, sub} {
			code, err := r.run(t.Context(), coord.NodeCommand{Directory: dir, Root: root, Command: "true"}, io.Discard, io.Discard)
			assert.Equal(t, -1, code)
			e, ok := errors.AsType[*coord.Error](err)
			require.True(t, ok, "%s leased as %s: error %v isn't a coordinator error", dir, root, err)
			assert.Equal(t, coord.CodeNotFound, e.Code)
			assert.Equal(t, dir+" isn't in a directory Tau synced to this node; sync the project first", e.Message)
		}
	}
	assert.Zero(t, *wrapped, "a command ran in a mirror its lease didn't hold")

	code, err := r.run(t.Context(), coord.NodeCommand{Directory: sub, Root: mirror, Command: "exit 4"}, io.Discard, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 4, code)
	assert.Equal(t, 1, *wrapped)
}

func TestNodeCommandRunnerLeaseReturnsMirror(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	sub := filepath.Join(mirror, "a", "b")
	require.NoError(t, os.MkdirAll(sub, 0o700))

	for _, dir := range []string{mirror, sub} {
		lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: dir})
		require.NoError(t, err, dir)
		assert.Equal(t, mirror, lease.Root, "the lease of %s", dir)
		require.NotNil(t, lease.Release)
		lease.Release()
	}
}

func TestNodeCommandRunnerLeaseChecksAgainOnceHeld(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	sub, plain := filepath.Join(mirror, "sub"), filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.Mkdir(plain, 0o700))
	free := heldMirrorLocks(t, r.stateDir)
	var swapped bool
	// The lease reads the extra roots after its first check and before it
	// takes the locks.
	r.extraRoots = func(policyDir, stateDir, project string) ([]string, error) {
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

	lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: sub})

	require.True(t, swapped)
	assert.Zero(t, lease)
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "error %v isn't a coordinator error", err)
	assert.Equal(t, coord.CodeNotFound, e.Code)
	assert.Equal(t, sub+" isn't in a directory Tau synced to this node; sync the project first", e.Message)
	assert.Equal(t, free, heldMirrorLocks(t, r.stateDir), "the refused command kept the mirror")
}

func TestNodeCommandRunnerLeaseRefusesWithoutSandbox(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	r.sandbox = &sandboxCheck{probe: func(context.Context) bool { return false }, now: time.Now}
	before := heldMirrorLocks(t, r.stateDir)

	lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: mirror})

	assert.Zero(t, lease)
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "error %v isn't a coordinator error", err)
	assert.Equal(t, coord.CodeUnavailable, e.Code)
	assert.Equal(t, "the sandbox isn't usable on this node, and commands from other machines run only inside it", e.Message)
	assert.Equal(t, before, heldMirrorLocks(t, r.stateDir), "a refused command took a lock")

	r.sandbox = nil
	_, err = r.lease(t.Context(), coord.NodeCommand{Directory: mirror})
	e, ok = errors.AsType[*coord.Error](err)
	require.True(t, ok, "error %v isn't a coordinator error", err)
	assert.Equal(t, coord.CodeUnavailable, e.Code, "a runner without a sandbox check accepted a command")
}

func TestNodeCommandRunnerLeaseHoldsProjectAndGrantedRoots(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	lib := filepath.Join(base, "lib")
	syncMirror(t, r.stateDir, lib)
	require.NoError(t, writeGrants(r.policyDir, mirror, []string{lib}))
	free := heldMirrorLocks(t, r.stateDir)
	require.Len(t, free, 2, "the project and its extra root each have a lock")
	for name, held := range free {
		require.False(t, held, "%s is held before the lease", name)
	}

	lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: mirror})
	require.NoError(t, err)

	for name, held := range heldMirrorLocks(t, r.stateDir) {
		assert.True(t, held, "%s could be synced during the lease", name)
	}
	lease.Release()
	assert.Equal(t, free, heldMirrorLocks(t, r.stateDir), "the release didn't free every lock")
}

// leaseRootsMirrors makes two mirrors, a and b, beside the project of r,
// grants the project a, and returns the lock files, none of them held.
func leaseRootsMirrors(t *testing.T, r *nodeCommandRunner, base, mirror string) (a, b string, free map[string]bool) {
	t.Helper()
	a, b = filepath.Join(base, "a"), filepath.Join(base, "b")
	syncMirror(t, r.stateDir, a)
	syncMirror(t, r.stateDir, b)
	require.NoError(t, writeGrants(r.policyDir, mirror, []string{a}))
	free = heldMirrorLocks(t, r.stateDir)
	require.Len(t, free, 3, "the project and both roots each have a lock")
	for name, held := range free {
		require.False(t, held, "%s is held before the lease", name)
	}
	return a, b, free
}

func TestNodeCommandRunnerLeaseHoldsRootsGrantedWhileLocking(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	a, b, free := leaseRootsMirrors(t, r, base, mirror)
	var reads int
	// The grant gains b after the lease first reads the grants, before it
	// takes the locks.
	r.extraRoots = func(policyDir, stateDir, project string) ([]string, error) {
		reads++
		roots, err := grantedRoots(policyDir, stateDir, project)
		if err == nil && reads == 1 {
			err = writeGrants(policyDir, project, []string{a, b})
		}
		return roots, err
	}

	lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: mirror})
	require.NoError(t, err)

	for name, held := range heldMirrorLocks(t, r.stateDir) {
		assert.True(t, held, "%s could be synced during the lease", name)
	}
	lease.Release()
	assert.Equal(t, free, heldMirrorLocks(t, r.stateDir), "the release didn't free every lock")
}

func TestNodeCommandRunnerLeaseGivesUpWhileRootsKeepChanging(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	a, b, free := leaseRootsMirrors(t, r, base, mirror)
	var reads int
	// Every read finds the grant changed since the one before.
	r.extraRoots = func(policyDir, stateDir, project string) ([]string, error) {
		reads++
		roots, err := grantedRoots(policyDir, stateDir, project)
		if err != nil {
			return nil, err
		}
		next := []string{a, b}
		if reads%2 == 0 {
			next = []string{a}
		}
		return roots, writeGrants(policyDir, project, next)
	}

	lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: mirror})

	assert.Zero(t, lease)
	require.ErrorContains(t, err, "the extra roots synced with "+mirror+" kept changing")
	assert.Equal(t, 2*nodeLeaseAttempts, reads)
	assert.Equal(t, free, heldMirrorLocks(t, r.stateDir), "a lease that gave up still holds a lock")
}

func TestNodeCommandRunnerLeasesUnsafeCommandAnywhere(t *testing.T) {
	r, base, _, _ := testNodeRunner(t)
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(plain, link))
	// An unsafe command doesn't use the sandbox, so it runs where the
	// sandbox doesn't work.
	r.sandbox = &sandboxCheck{probe: func(context.Context) bool { return false }, now: time.Now}
	free := heldMirrorLocks(t, r.stateDir)

	for _, dir := range []string{plain, link} {
		lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: dir, Unsafe: true})
		require.NoError(t, err, dir)
		assert.Empty(t, lease.Root, "%s lies in no mirror", dir)
		assert.Equal(t, plain, lease.Resolved, "the lease of %s", dir)
		assert.Equal(t, free, heldMirrorLocks(t, r.stateDir), "%s took a lock", dir)
		if lease.Release != nil {
			lease.Release()
		}
	}

	missing := filepath.Join(base, "missing")
	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for dir, want := range map[string]string{
		missing: missing + " doesn't exist on this node",
		file:    file + " isn't a directory on this node",
	} {
		lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: dir, Unsafe: true})
		assert.Zero(t, lease)
		e, ok := errors.AsType[*coord.Error](err)
		require.True(t, ok, "%s: error %v isn't a coordinator error", dir, err)
		assert.Equal(t, coord.CodeNotFound, e.Code)
		assert.Equal(t, want, e.Message)
	}

	_, err := r.lease(t.Context(), coord.NodeCommand{Directory: plain})
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "error %v isn't a coordinator error", err)
	assert.Equal(t, coord.CodeNotFound, e.Code, "a sandboxed command ran outside every mirror")
}

func TestNodeCommandRunnerLeaseHoldsMirrorOfUnsafeCommand(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	lib := filepath.Join(base, "lib")
	syncMirror(t, r.stateDir, lib)
	require.NoError(t, writeGrants(r.policyDir, mirror, []string{lib}))
	sub := filepath.Join(mirror, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(sub, link))
	free := heldMirrorLocks(t, r.stateDir)
	require.Len(t, free, 2)

	for dir, root := range map[string]string{mirror: mirror, sub: mirror, link: ""} {
		lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: dir, Unsafe: true})
		require.NoError(t, err, dir)
		assert.Equal(t, root, lease.Root, "the lease of %s", dir)
		assert.Equal(t, mirror, lease.Resolved, "the lease of %s", dir)
		for name, held := range heldMirrorLocks(t, r.stateDir) {
			assert.True(t, held, "%s could be synced during the unsafe command in %s", name, dir)
		}
		require.NotNil(t, lease.Release, dir)
		lease.Release()
		assert.Equal(t, free, heldMirrorLocks(t, r.stateDir), "%s: the release didn't free every lock", dir)
	}
}

func TestNodeCommandRunnerRunsUnsafeCommandWithoutSandbox(t *testing.T) {
	r, base, _, wrapped := testNodeRunner(t)
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	t.Setenv("ANTHROPIC_API_KEY", "secret")
	t.Setenv("SSH_AUTH_SOCK", "/run/agent.sock")
	t.Setenv("LC_TIME", "C")

	var stdout, stderr bytes.Buffer
	code, err := r.run(t.Context(), coord.NodeCommand{Directory: plain, Command: "echo err >&2; pwd; env; exit 5", Resolved: plain, Unsafe: true}, &stdout, &stderr)

	require.NoError(t, err)
	assert.Equal(t, 5, code)
	assert.Zero(t, *wrapped, "an unsafe command went through the sandbox")
	assert.Equal(t, "err\n", stderr.String())
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	require.NotEmpty(t, lines)
	assert.Equal(t, plain, lines[0], "the command didn't run in its directory")
	assert.Contains(t, lines, "LC_TIME=C")
	assert.NotContains(t, lines, "ANTHROPIC_API_KEY=secret", "the command got the daemon's API key")
	assert.NotContains(t, lines, "SSH_AUTH_SOCK=/run/agent.sock", "the command got the daemon's SSH agent")
	assert.NotContains(t, lines, sandbox.QuietEnv+"=1", "an unsafe command was set up for the sandbox launcher")

	missing := filepath.Join(base, "missing")
	code, err = r.run(t.Context(), coord.NodeCommand{Directory: missing, Command: "true", Unsafe: true}, io.Discard, io.Discard)
	assert.Equal(t, -1, code)
	e, ok := errors.AsType[*coord.Error](err)
	require.True(t, ok, "error %v isn't a coordinator error", err)
	assert.Equal(t, coord.CodeNotFound, e.Code)
	assert.Equal(t, missing+" doesn't exist on this node", e.Message)

	code, err = r.run(t.Context(), coord.NodeCommand{Directory: plain, Command: "true"}, io.Discard, io.Discard)
	assert.Equal(t, -1, code)
	require.Error(t, err, "a sandboxed command ran outside every mirror")
	assert.Zero(t, *wrapped)
}

func TestNodeCommandRunnerRefusesUnsafeCommandWhoseDirectoryMovedAfterTheLease(t *testing.T) {
	r, base, mirror, _ := testNodeRunner(t)
	plain := filepath.Join(base, "plain")
	other := filepath.Join(base, "other")
	for _, dir := range []string{plain, other} {
		require.NoError(t, os.Mkdir(dir, 0o700))
	}
	for name, tc := range map[string]struct{ leased, run string }{
		"out of the mirror":          {leased: mirror, run: plain},
		"into the mirror":            {leased: plain, run: mirror},
		"to another plain directory": {leased: plain, run: other},
	} {
		t.Run(name, func(t *testing.T) {
			link := filepath.Join(t.TempDir(), "link")
			require.NoError(t, os.Symlink(tc.leased, link))
			lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: link, Unsafe: true})
			require.NoError(t, err)
			if lease.Release != nil {
				t.Cleanup(lease.Release)
			}
			cmd := coord.NodeCommand{Directory: link, Command: "touch ran", Root: lease.Root, Resolved: lease.Resolved, Unsafe: true}

			require.NoError(t, os.Remove(link))
			require.NoError(t, os.Symlink(tc.run, link))
			code, err := r.run(t.Context(), cmd, io.Discard, io.Discard)

			assert.Equal(t, -1, code)
			e, ok := errors.AsType[*coord.Error](err)
			require.True(t, ok, "error %v isn't a coordinator error", err)
			assert.Equal(t, coord.CodeNotFound, e.Code)
			assert.Equal(t, link+" leads elsewhere than when the command was leased; run it again", e.Message)
			assert.NoFileExists(t, filepath.Join(tc.run, "ran"), "the command ran where its lease didn't look")

			require.NoError(t, os.Remove(link))
			require.NoError(t, os.Symlink(tc.leased, link))
			code, err = r.run(t.Context(), cmd, io.Discard, io.Discard)
			require.NoError(t, err)
			assert.Equal(t, 0, code)
			assert.FileExists(t, filepath.Join(tc.leased, "ran"))
			require.NoError(t, os.Remove(filepath.Join(tc.leased, "ran")))
		})
	}
}

func TestNodeCommandRunnerRunsUnsafeCommandMovedWithinItsHeldMirror(t *testing.T) {
	r, _, mirror, _ := testNodeRunner(t)
	leased := filepath.Join(mirror, "leased")
	moved := filepath.Join(mirror, "moved")
	for _, dir := range []string{leased, moved} {
		require.NoError(t, os.Mkdir(dir, 0o700))
	}
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(leased, link))
	lease, err := r.lease(t.Context(), coord.NodeCommand{Directory: link, Unsafe: true})
	require.NoError(t, err)
	require.NotNil(t, lease.Release)
	t.Cleanup(lease.Release)
	cmd := coord.NodeCommand{Directory: link, Command: "touch ran", Root: lease.Root, Resolved: lease.Resolved, Unsafe: true}

	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink(moved, link))
	code, err := r.run(t.Context(), cmd, io.Discard, io.Discard)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.FileExists(t, filepath.Join(moved, "ran"), "the mirror the lease holds still covers the directory")
}

func TestNodeCommandRunnerStopsUnsafeProcessGroup(t *testing.T) {
	r, base, _, _ := testNodeRunner(t)
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	r.grace = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout lockedBuffer
	done := make(chan runResult, 1)
	go func() {
		code, err := r.run(ctx, coord.NodeCommand{Directory: plain, Command: "trap '' TERM; sleep 30 & echo $!; wait", Resolved: plain, Unsafe: true}, &stdout, io.Discard)
		done <- runResult{code, err}
	}()
	child := readPID(t, &stdout)
	killLeftover(t, child)

	cancel()
	got := awaitRun(t, done, r.grace+time.Second)
	assert.Equal(t, -1, got.code)
	require.NoError(t, got.err)
	assert.Eventually(t, func() bool { return processGone(child) }, time.Second, 5*time.Millisecond, "the background child outlived the unsafe command")
}
