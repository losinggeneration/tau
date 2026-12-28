package cli

import (
	"bytes"
	"context"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/sandbox"
	rpcclient "github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
)

// testNodeRunner returns a runner for a mirror made for the test, which runs
// commands with /bin/sh outside any sandbox, and counts the commands it
// wraps.
func testNodeRunner(t *testing.T) (r *nodeCommandRunner, base, mirror string, wrapped *int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("process groups are POSIX")
	}
	requireGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	state := filepath.Join(base, "state")
	mirror = filepath.Join(base, "mirror")
	syncMirror(t, state, mirror)
	wrapped = new(int)
	r = &nodeCommandRunner{
		stateDir: state,
		wrap: func(_ string, argv []string) ([]string, []string, error) {
			*wrapped++
			return argv, nil, nil
		},
		shell: "/bin/sh",
		grace: time.Second,
		reap:  time.Second,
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

func TestNodeCommandRunnerRefusesUnsyncedDirectories(t *testing.T) {
	r, base, mirror, wrapped := testNodeRunner(t)
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.Mkdir(plain, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(mirror, link))

	for _, dir := range []string{plain, link, filepath.Join(base, "missing")} {
		code, err := r.run(t.Context(), coord.NodeCommand{Directory: dir, Command: "true"}, io.Discard, io.Discard)
		assert.Equal(t, -1, code)
		e, ok := errors.AsType[*coord.Error](err)
		require.True(t, ok, "%s: error %v isn't a coordinator error", dir, err)
		assert.Equal(t, coord.CodeNotFound, e.Code)
		assert.Equal(t, dir+" isn't a directory Tau synced to this node; sync the project first", e.Message)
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
	t.Setenv("NODE_RUN_KEPT", "kept")

	var stdout, stderr bytes.Buffer
	code, err := r.run(t.Context(), coord.NodeCommand{Directory: mirror, Command: "echo out; echo err >&2; pwd; env; exit 7"}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 7, code)
	assert.Equal(t, "err\n", stderr.String())
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	assert.Equal(t, "out", lines[0])
	assert.Equal(t, mirror, lines[1], "the command didn't run in the project")
	assert.Contains(t, lines, "NODE_RUN_KEPT=kept")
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
	r.wrap = func(_ string, argv []string) ([]string, []string, error) {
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
	require.ErrorIs(t, got.err, context.Canceled)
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
	require.ErrorIs(t, got.err, context.Canceled)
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
	got := nodeCommandEnvironment([]string{"PATH=/bin", "TAU_COORD_TOKEN=t", "SSH_CONNECTION=1 2 3 4", "PWD=/daemon", "PWDX=kept", "MY_TAU_X=kept", "HOME=/home/u"})
	assert.Equal(t, []string{"PATH=/bin", "PWDX=kept", "MY_TAU_X=kept", "HOME=/home/u"}, got)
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
	require.ErrorIs(t, got.err, context.Canceled)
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
	require.ErrorIs(t, got.err, context.Canceled)
	data, err := os.ReadFile(filepath.Join(mirror, "cleaned"))
	require.NoError(t, err, "the child wasn't given the time to clean up")
	assert.Equal(t, "done\n", string(data))
	assert.Less(t, elapsed, r.grace, "the runner waited out the grace period after the group was gone")
	assert.True(t, processGone(child))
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
	_, err = nodeRunResults(make([]string, coord.MaxCommandResults+1))
	require.ErrorContains(t, err, "at most 16")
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
	assert.Equal(t, "n64: the link was lost; the command was stopped there and its exit status is unknown",
		nodeRunEndLine("n64", 0, coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptLinkLost}))

	outcome := coord.CommandOutcome{Files: []coord.CommandFile{
		{Path: "out/report.html", Size: 12_300},
		{Path: "missing.txt", Error: "no such file"},
		{Path: "big.bin", Size: 10},
		{Path: "lost.txt", Size: 5},
		{Path: "bad\x1b.txt", Error: "refused\x1b[2J"},
	}}
	failed := map[string]error{"big.bin": errors.New("result file big.bin is larger than 16 MiB")}
	assert.Equal(t, []string{
		"Saved out/report.html (12.3 kB)",
		"Result file missing.txt: no such file",
		"Result file big.bin: couldn't be saved here: result file big.bin is larger than 16 MiB",
		"Result file lost.txt: couldn't be saved here: it never arrived",
		"Result file bad?.txt: refused?[2J",
	}, nodeRunFileLines(outcome, []string{"out/report.html", "big.bin"}, failed))
	assert.Empty(t, nodeRunFileLines(coord.CommandOutcome{}, nil, nil))

	assert.False(t, syncSavedNodeChanges(nil))
	assert.False(t, syncSavedNodeChanges(&coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/p", Files: 3}}}))
	for _, root := range []coord.SyncRoot{{Captured: "snap"}, {Kept: "k"}, {Dropped: []string{"old"}}} {
		assert.True(t, syncSavedNodeChanges(&coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/q"}, root}}), "%+v", root)
	}
}

func TestResultSinkKeepsOtherFiles(t *testing.T) {
	dir := t.TempDir()
	files, err := coord.NewResultFiles(dir, []string{"a.txt", "b/c.txt"})
	require.NoError(t, err)
	sink := &resultSink{files: files, failed: make(map[string]error)}
	sink.write("a.txt", []byte("one"))
	sink.write("unexpected.txt", []byte("x"))
	sink.write("b/c.txt", []byte("two"))
	require.NoError(t, files.Close())

	assert.Equal(t, []string{"a.txt", "b/c.txt"}, files.Saved())
	require.Contains(t, sink.failed, "unexpected.txt")
	assert.NotContains(t, sink.failed, "a.txt")
	data, err := os.ReadFile(filepath.Join(dir, "b", "c.txt"))
	require.NoError(t, err)
	assert.Equal(t, "two", string(data))
}
