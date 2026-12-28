package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/agent"
	"github.com/losinggeneration/tau/internal/nodesync"
	"github.com/losinggeneration/tau/internal/sandbox"
	rpcclient "github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
)

const (
	// nodeCommandGrace is how long a command another machine runs here has
	// to exit after SIGTERM before its process group is killed.
	nodeCommandGrace = 2 * time.Second
	// nodeCommandReap bounds the wait for a killed command's processes to
	// be gone.
	nodeCommandReap = 2 * time.Second
	// processGroupPoll is how often a stopping command's process group is
	// checked for processes left.
	processGroupPoll = 20 * time.Millisecond
)

var errProcessesRemain = errors.New("processes of the command are still running")

// Exit statuses of `tau node run` that aren't the command's own.
const (
	exitNodeTimeout = 124
	// exitNodeUnknown reports a command ended by a signal, or one whose exit
	// status is unknown, as ssh does.
	exitNodeUnknown = 255
)

// nodeCommandRunner runs the commands other machines' coordinators send this
// node, always inside the sandbox.
type nodeCommandRunner struct {
	// stateDir holds the state of the mirrors sync made on this machine.
	// Only those directories run commands.
	stateDir string
	// wrap returns the argv and extra environment that run argv in the
	// sandbox for the project at the directory it is given.
	wrap  workerSandbox
	shell string
	// grace is how long a command has to exit after SIGTERM.
	grace time.Duration
	// reap bounds the wait for a command's processes to be gone after
	// SIGKILL.
	reap time.Duration
}

// newNodeCommandRunner returns the runner of a daemon whose client socket is
// daemonSocket.
func newNodeCommandRunner(daemonSocket string) (*nodeCommandRunner, error) {
	stateDir, err := mirrorStateDir()
	if err != nil {
		return nil, err
	}
	return &nodeCommandRunner{
		stateDir: stateDir,
		wrap: func(dir string, argv []string) ([]string, []string, error) {
			return sandboxedNodeCommand(dir, daemonSocket, argv)
		},
		shell: agent.DefaultShell(),
		grace: nodeCommandGrace,
		reap:  nodeCommandReap,
	}, nil
}

// run satisfies coord.NodeCommandFunc.
func (r *nodeCommandRunner) run(ctx context.Context, cmd coord.NodeCommand, stdout, stderr io.Writer) (int, error) {
	dir := cmd.Directory
	if resolved, err := filepath.EvalSymlinks(dir); err != nil || resolved != dir || !nodesync.IsMirror(r.stateDir, dir) {
		return -1, &coord.Error{Code: coord.CodeNotFound, Message: dir + " isn't a directory Tau synced to this node; sync the project first"}
	}
	// "--" keeps a command line that starts with "-" from being read as the
	// shell's own options.
	argv, extra, err := r.wrap(dir, []string{r.shell, "-c", "--", cmd.Command})
	if err != nil {
		return -1, fmt.Errorf("sandbox the command: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return -1, fmt.Errorf("command not started: %w", context.Cause(ctx))
	}
	// The runner copies the pipes itself, so output still in them after
	// the command exits reaches the writers however long they block.
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		return -1, fmt.Errorf("create the output pipe: %w", err)
	}
	reads, writes := []*os.File{outRead}, []*os.File{outWrite}
	errWrite := outWrite
	if !cmd.Merge {
		errRead, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			return -1, errors.Join(fmt.Errorf("create the error output pipe: %w", pipeErr), closeFiles(outRead, outWrite))
		}
		errWrite = w
		reads, writes = append(reads, errRead), append(writes, w)
	}
	child := exec.Command(argv[0], argv[1:]...)
	child.Dir = dir
	child.Env = nodeLauncherEnvironment(os.Environ(), extra)
	child.Stdout, child.Stderr = outWrite, errWrite
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startErr := child.Start()
	// The child holds its own copies of the write ends; with the parent's
	// closed, a read end ends once the child and its descendants close theirs.
	closeErr := closeFiles(writes...)
	if startErr != nil {
		return -1, errors.Join(fmt.Errorf("start the command: %w", startErr), closeErr, closeFiles(reads...))
	}
	if closeErr != nil {
		slog.Debug("node command: close the parent's pipe write ends", "directory", dir, "error", closeErr)
	}

	var copies sync.WaitGroup
	copies.Go(func() { copyNodeOutput(ctx, dir, "stdout", stdout, outRead) })
	if len(reads) > 1 {
		copies.Go(func() { copyNodeOutput(ctx, dir, "stderr", stderr, reads[1]) })
	}
	copied := make(chan struct{})
	go func() {
		copies.Wait()
		close(copied)
	}()
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = child.Wait()
		close(exited)
	}()

	if waitForBoth(ctx, exited, copied) {
		if err := closeFiles(reads...); err != nil {
			slog.Debug("node command: close the pipe read ends", "directory", dir, "error", err)
		}
		if child.ProcessState == nil {
			return -1, fmt.Errorf("wait for the command: %w", waitErr)
		}
		return child.ProcessState.ExitCode(), nil
	}
	group := child.Process.Pid
	stopErr := stopProcessGroup(exited, r.grace, r.reap, func(sig syscall.Signal) error { return syscall.Kill(-group, sig) })
	// A descendant outside the group may still hold a write end, so closing
	// the read ends is what unblocks a copy waiting in a read. A copy
	// waiting in a write returns because the writers fail once ctx is done.
	closeErr = closeFiles(reads...)
	<-copied
	return -1, errors.Join(fmt.Errorf("command stopped: %w", context.Cause(ctx)), stopErr, closeErr)
}

// waitForBoth waits until a and b are both closed, and reports false if ctx
// ends first.
func waitForBoth(ctx context.Context, a, b <-chan struct{}) bool {
	for a != nil || b != nil {
		select {
		case <-a:
			a = nil
		case <-b:
			b = nil
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// copyNodeOutput copies a command's output from src to dst until src ends.
// If dst fails while ctx is live, the rest of src is discarded so the command
// doesn't block on a full pipe.
func copyNodeOutput(ctx context.Context, dir, stream string, dst io.Writer, src io.Reader) {
	_, err := io.Copy(dst, src)
	if err == nil || ctx.Err() != nil {
		return
	}
	slog.Debug("node command: output not delivered", "directory", dir, "stream", stream, "error", err)
	if _, err := io.Copy(io.Discard, src); err != nil && ctx.Err() == nil {
		slog.Debug("node command: output not drained", "directory", dir, "stream", stream, "error", err)
	}
}

// closeFiles closes every file and returns what went wrong.
func closeFiles(files ...*os.File) error {
	var errs []error
	for _, f := range files {
		if err := f.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// stopProcessGroup stops a command's whole process group, not only its
// leader, through kill, which signals the group: SIGTERM, then SIGKILL to
// whatever is left after grace. Signal 0 checks whether any process is left,
// and once none is the group is never signalled again, since its ID may be
// reused. done closes once the leader has been reaped. After SIGKILL it
// waits for done, then for the group to empty for at most reap.
func stopProcessGroup(done <-chan struct{}, grace, reap time.Duration, kill func(syscall.Signal) error) error {
	var errs []error
	err := kill(syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		<-done
		return nil
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("terminate the command's process group: %w", err))
	}
	remaining := awaitEmptyGroup(grace, kill)
	if remaining != nil {
		switch err := kill(syscall.SIGKILL); {
		case errors.Is(err, syscall.ESRCH):
			remaining = nil
		case err != nil:
			errs = append(errs, fmt.Errorf("kill the command's process group: %w", err))
		}
	}
	<-done
	if remaining != nil {
		remaining = awaitEmptyGroup(reap, kill)
	}
	if remaining != nil {
		errs = append(errs, remaining)
	}
	return errors.Join(errs...)
}

// awaitEmptyGroup checks with signal 0 through kill, every processGroupPoll
// for at most limit, whether a process group has any process left. It returns
// nil as soon as it has none, and errProcessesRemain otherwise.
func awaitEmptyGroup(limit time.Duration, kill func(syscall.Signal) error) error {
	deadline := time.Now().Add(limit)
	for {
		err := kill(0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			if err != nil {
				return fmt.Errorf("%w: %w", errProcessesRemain, err)
			}
			return errProcessesRemain
		}
		time.Sleep(min(processGroupPoll, wait))
	}
}

// nodeLauncherEnvironment is the environment of the sandbox launcher that
// runs a command: env without this daemon's own variables, then extra. It
// also asks the launcher not to warn about bind-list entries it skips, which
// would otherwise start the command's error output.
func nodeLauncherEnvironment(env, extra []string) []string {
	out := append(nodeCommandEnvironment(env), extra...)
	return append(out, sandbox.QuietEnv+"=1")
}

// nodeCommandEnvironment returns env without what belongs to this daemon:
// Tau's own variables, the SSH session's, and its working directory.
func nodeCommandEnvironment(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "PWD" || strings.HasPrefix(name, "TAU_") || strings.HasPrefix(name, "SSH_") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

const nodeRunUsage = "usage: tau node run [flags] <node> [flags] [--] <command> [args...]; flags: [--project DIR] [--no-sync] [--timeout DURATION] [--result PATH]... [--socket PATH]"

// errNodeRunHelp reports that `tau node run` was asked for its help.
var errNodeRunHelp = errors.New("help requested")

// nodeRunArgs reads the arguments of `tau node run`, whose flags urfave/cli
// leaves alone: it sets Tau's flags on cmd and returns the node and the
// command line. Tau's flags may come before the node and between the node and
// the command. The command starts at the first other word after the node, or
// after "--", so the command's own flags are never taken as Tau's.
func nodeRunArgs(cmd *cli.Command) (string, string, error) {
	args := cmd.Args().Slice()
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return nodeRunCommand(append(positional, args[i+1:]...))
		case len(arg) < 2 || arg[0] != '-':
			positional = append(positional, arg)
			if len(positional) == 2 {
				return nodeRunCommand(append(positional, args[i+1:]...))
			}
		default:
			used, err := setNodeRunFlag(cmd, arg, args[i+1:])
			if err != nil {
				return "", "", err
			}
			i += used
		}
	}
	return nodeRunCommand(positional)
}

// setNodeRunFlag sets the flag arg names on cmd, taking its value from rest
// unless arg holds it after "=", and returns how many words of rest it used.
func setNodeRunFlag(cmd *cli.Command, arg string, rest []string) (int, error) {
	name, value, hasValue := strings.Cut(strings.TrimPrefix(arg[1:], "-"), "=")
	if name == "help" || name == "h" {
		return 0, errNodeRunHelp
	}
	i := slices.IndexFunc(cmd.Flags, func(f cli.Flag) bool { return slices.Contains(f.Names(), name) })
	if name == "" || i < 0 {
		return 0, fmt.Errorf("unknown flag --%s. %s", terminalSafe(name), nodeRunUsage)
	}
	var used int
	switch _, isBool := cmd.Flags[i].(*cli.BoolFlag); {
	case hasValue:
	case isBool:
		value = "true"
	case len(rest) == 0:
		return 0, fmt.Errorf("--%s needs a value. %s", name, nodeRunUsage)
	default:
		value, used = rest[0], 1
	}
	if err := cmd.Set(name, value); err != nil {
		return 0, fmt.Errorf("--%s %.40q: %w", name, value, err)
	}
	return used, nil
}

// nodeRunCommand splits the arguments of `tau node run` into the node and
// the command line. One argument after the node is a command line used as
// written; several are words, quoted so the node runs the same argv.
func nodeRunCommand(args []string) (node, command string, err error) {
	if len(args) < 2 {
		return "", "", errors.New(nodeRunUsage)
	}
	node = args[0]
	if err := validateNodeName(node); err != nil {
		return "", "", err
	}
	words := args[1:]
	if len(words) == 1 {
		command = words[0]
	} else {
		quoted := make([]string, 0, len(words))
		for _, word := range words {
			quoted = append(quoted, shellWord(word))
		}
		command = strings.Join(quoted, " ")
	}
	switch {
	case strings.TrimSpace(command) == "":
		return "", "", errors.New("the command is empty. " + nodeRunUsage)
	case len(command) > coord.MaxCommandBytes:
		return "", "", fmt.Errorf("the command is longer than %d bytes", coord.MaxCommandBytes)
	}
	return node, command, nil
}

// nodeRunTimeout parses --timeout. Empty means no timeout.
func nodeRunTimeout(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("--timeout %.40q isn't a duration such as 90s or 10m", s)
	}
	if d < 0 {
		return 0, fmt.Errorf("--timeout %s can't be negative", s)
	}
	return d, nil
}

// nodeRunResults checks the --result paths.
func nodeRunResults(paths []string) ([]string, error) {
	if len(paths) > coord.MaxCommandResults {
		return nil, fmt.Errorf("at most %d result files are supported", coord.MaxCommandResults)
	}
	for _, p := range paths {
		if !coord.ValidResultPath(p) {
			return nil, fmt.Errorf("--result %.80q must be a clean path relative to the project, outside .git", p)
		}
	}
	return paths, nil
}

// nodeRunStageLine describes a stage of a command on node, or returns ""
// for one that needs no line.
func nodeRunStageLine(node, stage string, ahead int) string {
	switch stage {
	case coord.CommandQueued:
		if ahead == 1 {
			return fmt.Sprintf("Waiting for %s: 1 command ahead", node)
		}
		return fmt.Sprintf("Waiting for %s: %d commands ahead", node, ahead)
	case coord.CommandSyncing:
		return fmt.Sprintf("Syncing to %s...", node)
	}
	return ""
}

// nodeRunFileLines describes what became of each result file. saved lists
// the files written here; failed holds why a file couldn't be.
func nodeRunFileLines(o coord.CommandOutcome, saved []string, failed map[string]error) []string {
	lines := make([]string, 0, len(o.Files))
	for _, f := range o.Files {
		path := terminalSafe(f.Path)
		switch {
		case failed[f.Path] != nil:
			lines = append(lines, fmt.Sprintf("Result file %s: couldn't be saved here: %s", path, terminalSafe(failed[f.Path].Error())))
		case f.Error != "":
			lines = append(lines, fmt.Sprintf("Result file %s: %s", path, terminalSafe(f.Error)))
		case !slices.Contains(saved, f.Path):
			lines = append(lines, fmt.Sprintf("Result file %s: couldn't be saved here: it never arrived", path))
		default:
			lines = append(lines, fmt.Sprintf("Saved %s (%s)", path, formatBytes(f.Size)))
		}
	}
	return lines
}

// nodeRunEndLine says how a command on node ended.
func nodeRunEndLine(node string, timeout time.Duration, o coord.CommandOutcome) string {
	elapsed := fmt.Sprintf("%.1fs", float64(o.DurationMS)/1000)
	switch o.Interrupted {
	case "":
		if o.ExitCode < 0 {
			return fmt.Sprintf("%s: ended by a signal after %s", node, elapsed)
		}
		return fmt.Sprintf("%s: exit %d after %s", node, o.ExitCode, elapsed)
	case coord.InterruptTimeout:
		return fmt.Sprintf("%s: timed out after %s and was stopped", node, timeout)
	case coord.InterruptCancelled:
		return fmt.Sprintf("%s: cancelled and stopped", node)
	case coord.InterruptLinkLost:
		return fmt.Sprintf("%s: the link was lost; the command was stopped there and its exit status is unknown", node)
	}
	return fmt.Sprintf("%s: stopped (%s) after %s", node, terminalSafe(o.Interrupted), elapsed)
}

// nodeRunExitCode is the exit status of `tau node run` for a command that
// started.
func nodeRunExitCode(o coord.CommandOutcome) int {
	switch o.Interrupted {
	case "":
		if o.ExitCode < 0 || o.ExitCode > 255 {
			return exitNodeUnknown
		}
		return o.ExitCode
	case coord.InterruptTimeout:
		return exitNodeTimeout
	case coord.InterruptCancelled:
		return ExitSIGINT
	}
	return exitNodeUnknown
}

// syncSavedNodeChanges reports whether a sync saved or dropped anything on
// the node, which the user must not miss.
func syncSavedNodeChanges(report *coord.SyncReport) bool {
	if report == nil {
		return false
	}
	return slices.ContainsFunc(report.Roots, func(r coord.SyncRoot) bool {
		return r.Captured != "" || r.Kept != "" || len(r.Dropped) > 0
	})
}

// resultSink writes a command's result files under the project and
// remembers the ones that couldn't be written, so the rest still arrive.
type resultSink struct {
	files  *coord.ResultFiles
	failed map[string]error
}

func (s *resultSink) write(path string, data []byte) {
	if s.failed[path] != nil {
		return
	}
	if err := s.files.Write(path, data); err != nil {
		s.failed[path] = err
	}
}

// nodeRunOutput writes a command's output to the terminal and remembers how
// it ended, so the status lines after it start on a line of their own.
type nodeRunOutput struct {
	stdout, stderr io.Writer
	last           byte
}

func (o *nodeRunOutput) write(w io.Writer, data []byte) {
	if len(data) == 0 {
		return
	}
	writeLine(w, "%s", data)
	o.last = data[len(data)-1]
}

// endLine ends the command's last line on standard error when its output
// didn't end it.
func (o *nodeRunOutput) endLine() {
	if o.last != 0 && o.last != '\n' {
		writeLine(o.stderr, "\n")
		o.last = '\n'
	}
}

// nodeRunHandler shows a command's progress on node through out.
func nodeRunHandler(node string, out *nodeRunOutput) rpcclient.CommandHandler {
	return rpcclient.CommandHandler{
		Stage: func(stage string, ahead int) {
			if line := nodeRunStageLine(node, stage, ahead); line != "" {
				out.endLine()
				writeLine(out.stderr, "%s\n", line)
			}
		},
		Stdout: func(data []byte) { out.write(out.stdout, data) },
		Stderr: func(data []byte) { out.write(out.stderr, data) },
	}
}

func runNodeRun(ctx context.Context, cmd *cli.Command) (err error) {
	node, command, err := nodeRunArgs(cmd)
	if errors.Is(err, errNodeRunHelp) {
		cli.HelpPrinter(cmd.Root().Writer, cli.CommandHelpTemplate, cmd)
		return nil
	}
	if err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	timeout, err := nodeRunTimeout(cmd.String("timeout"))
	if err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	results, err := nodeRunResults(cmd.StringSlice("result"))
	if err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	tree, err := sandboxProject(cmd.String("project"))
	if err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	c, err := dialCoordinator(ctx, cmp.Or(cmd.String("socket"), server.SocketPath()))
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := c.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close coordinator connection: %w", closeErr))
		}
	}()
	if !c.CanRunCommands() {
		return cli.Exit("The running daemon doesn't offer remote commands. Restart tau daemon; if that doesn't help, see its log.", ExitSubsystemError)
	}
	stderr := cmd.Root().ErrWriter
	out := &nodeRunOutput{stdout: cmd.Root().Writer, stderr: stderr}
	h := nodeRunHandler(node, out)
	var sink *resultSink
	if len(results) > 0 {
		files, filesErr := coord.NewResultFiles(tree.root, results)
		if filesErr != nil {
			return cli.Exit(fmt.Sprintf("result files: %v", filesErr), ExitSubsystemError)
		}
		defer func() {
			if closeErr := files.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close result files: %w", closeErr))
			}
		}()
		sink = &resultSink{files: files, failed: make(map[string]error)}
		h.File = func(path string, data []byte) error {
			sink.write(path, data)
			return nil
		}
	}
	outcome, err := c.RunCommand(ctx, rpcclient.CommandRequest{
		Node:      node,
		Directory: tree.root,
		Command:   command,
		Timeout:   timeout,
		Results:   results,
		NoSync:    cmd.Bool("no-sync"),
	}, h)
	out.endLine()
	if err != nil {
		return nodeRunError(ctx, node, err)
	}
	if syncSavedNodeChanges(outcome.Sync) {
		writeSyncReport(stderr, node, tree.root, *outcome.Sync)
	}
	var (
		saved  []string
		failed map[string]error
	)
	if sink != nil {
		saved, failed = sink.files.Saved(), sink.failed
	}
	for _, line := range nodeRunFileLines(outcome, saved, failed) {
		writeLine(stderr, "%s\n", line)
	}
	writeLine(stderr, "%s\n", nodeRunEndLine(node, timeout, outcome))
	if code := nodeRunExitCode(outcome); code != 0 {
		return cli.Exit("", code)
	}
	return nil
}

// nodeRunError turns the failure of a command that has no outcome into the
// message and exit status of `tau node run`.
func nodeRunError(ctx context.Context, node string, err error) error {
	if _, ok := errors.AsType[*rpcclient.OutcomeUnknownError](err); ok {
		return cli.Exit(fmt.Sprintf("The connection to the daemon was lost; the command's fate on %s is unknown.", node), exitNodeUnknown)
	}
	if e, ok := errors.AsType[*coord.Error](err); ok {
		return cli.Exit(terminalSafe(cmp.Or(e.Message, e.Code)), ExitSubsystemError)
	}
	if ctx.Err() != nil {
		return cli.Exit(fmt.Sprintf("Interrupted before the command started on %s.", node), ExitSIGINT)
	}
	return cli.Exit(fmt.Sprintf("run on %s: %v", node, err), ExitSubsystemError)
}
