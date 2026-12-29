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
	// nodeLeaseAttempts bounds how often a lease starts over because a sync
	// granted the directory other extra roots while it was being locked.
	nodeLeaseAttempts = 3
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
// node: inside the sandbox, or without it for a command marked unsafe.
type nodeCommandRunner struct {
	// stateDir holds the state of the mirrors sync made on this machine.
	// Only those directories run commands.
	stateDir string
	// policyDir is the sandbox policy directory, which records the extra
	// roots sync granted each mirror.
	policyDir string
	// sandbox says whether the sandbox works here. It is the check the
	// daemon reports in node status.
	sandbox *sandboxCheck
	// wrap returns the argv and extra environment that run argv in the
	// sandbox at the directory it is given, in the mirror it is given.
	wrap  nodeSandbox
	shell string
	// grace is how long a command has to exit after SIGTERM.
	grace time.Duration
	// reap bounds the wait for a command's processes to be gone after
	// SIGKILL.
	reap time.Duration
	// signalGroup sends sig to the process group whose ID is group.
	signalGroup func(group int, sig syscall.Signal) error
	// extraRoots returns the extra roots sync granted project that are still
	// mirrors, as grantedRoots does.
	extraRoots func(policyDir, stateDir, project string) ([]string, error)
}

// nodeSandbox wraps a command's argv, and returns extra environment, to run
// it inside the sandbox at dir. root is the mirror the runner holds for dir;
// planning uses it rather than looking the mirror up again from dir's path.
type nodeSandbox func(root, dir string, argv []string) (wrapped, env []string, err error)

// signalProcessGroup sends sig to the process group whose ID is group.
func signalProcessGroup(group int, sig syscall.Signal) error {
	return syscall.Kill(-group, sig)
}

// newNodeCommandRunner returns the runner of a daemon whose client socket is
// daemonSocket and whose sandbox check is check.
func newNodeCommandRunner(daemonSocket string, check *sandboxCheck) (*nodeCommandRunner, error) {
	stateDir, err := mirrorStateDir()
	if err != nil {
		return nil, err
	}
	policyDir, err := sandbox.Dir()
	if err != nil {
		return nil, err
	}
	return &nodeCommandRunner{
		stateDir:  stateDir,
		policyDir: policyDir,
		sandbox:   check,
		wrap: func(root, dir string, argv []string) ([]string, []string, error) {
			return sandboxedNodeCommand(root, dir, daemonSocket, argv)
		},
		shell:       agent.DefaultShell(),
		grace:       nodeCommandGrace,
		reap:        nodeCommandReap,
		signalGroup: signalProcessGroup,
		extraRoots:  grantedRoots,
	}, nil
}

// lease satisfies coord.NodeLeaseFunc. For a sandboxed command it refuses a
// directory outside the mirrors sync made, and any command while the sandbox
// doesn't work here, then keeps the directory's mirror and the extra roots
// sync granted it from being synced until the lease's Release is called. The
// lease's Root is that mirror. An unsafe command is leased by leaseUnsafe.
func (r *nodeCommandRunner) lease(ctx context.Context, cmd coord.NodeCommand) (coord.NodeLease, error) {
	dir := cmd.Directory
	if cmd.Unsafe {
		return r.leaseUnsafe(ctx, dir)
	}
	mirror, err := r.checkDirectory(dir)
	if err != nil {
		return coord.NodeLease{}, err
	}
	if r.sandbox == nil || !r.sandbox.usable() {
		return coord.NodeLease{}, &coord.Error{
			Code:    coord.CodeUnavailable,
			Message: "the sandbox isn't usable on this node, and commands from other machines run only inside it",
		}
	}
	check := func(string) error {
		again, err := r.checkDirectory(dir)
		if err == nil && again != mirror {
			err = notSynced(dir)
		}
		return err
	}
	release, err := holdMirror(ctx, mirrorHold{stateDir: r.stateDir, policyDir: r.policyDir, extraRoots: r.extraRoots, check: check}, mirror)
	if err != nil {
		return coord.NodeLease{}, err
	}
	return coord.NodeLease{Root: mirror, Release: leaseRelease(mirror, release)}, nil
}

// leaseUnsafe leases an unsafe command in dir, which only has to be an
// existing directory: the command isn't confined, so it may run anywhere.
// When dir's real path lies in a mirror, the mirror and the extra roots sync
// granted it are held as for a sandboxed command, so a sync can't rewrite
// files under the command. The lease's Root is that mirror when dir's own
// path lies in it, and empty otherwise, so result files are read from dir.
// Its Resolved is the mirror held, or dir's real path when it lies in none.
func (r *nodeCommandRunner) leaseUnsafe(ctx context.Context, dir string) (coord.NodeLease, error) {
	resolved, err := existingDirectory(dir)
	if err != nil {
		return coord.NodeLease{}, err
	}
	mirror, ok := syncedRoot(r.stateDir, resolved)
	if !ok {
		return coord.NodeLease{Resolved: resolved}, nil
	}
	release, err := holdMirror(ctx, mirrorHold{stateDir: r.stateDir, policyDir: r.policyDir, extraRoots: r.extraRoots}, mirror)
	if err != nil {
		return coord.NodeLease{}, err
	}
	lease := coord.NodeLease{Resolved: mirror, Release: leaseRelease(mirror, release)}
	if resolved == dir {
		lease.Root = mirror
	}
	return lease, nil
}

// leaseRelease returns a lease's Release, which logs a failure of release,
// the release of the hold on mirror.
func leaseRelease(mirror string, release func() error) func() {
	return func() {
		if err := release(); err != nil {
			slog.Warn("node command: release the synced directories", "directory", mirror, "error", err)
		}
	}
}

// mirrorHold says where holdMirror finds a mirror's lock and the extra roots
// sync granted it.
type mirrorHold struct {
	stateDir, policyDir string
	// extraRoots returns the extra roots sync granted project that are still
	// mirrors, as grantedRoots does.
	extraRoots func(policyDir, stateDir, project string) ([]string, error)
	// check, when set, runs again once the directory is held.
	check func(dir string) error
}

// mirrorBusyError reports that the locks of a mirror couldn't be taken,
// usually because the context ended while a sync held them.
type mirrorBusyError struct {
	dir string
	err error
}

func (e *mirrorBusyError) Error() string {
	return fmt.Sprintf("keep %s from being synced: %v", e.dir, e.err)
}

func (e *mirrorBusyError) Unwrap() error { return e.err }

// holdMirror keeps the mirror at dir and the extra roots sync granted it from
// being synced, shared with other holders, until the release it returns is
// called. A failure to take the locks is a *mirrorBusyError.
func holdMirror(ctx context.Context, h mirrorHold, dir string) (func() error, error) {
	for range nodeLeaseAttempts {
		roots, err := h.extraRoots(h.policyDir, h.stateDir, dir)
		if err != nil {
			return nil, err
		}
		release, err := nodesync.HoldMirrors(ctx, h.stateDir, append([]string{dir}, roots...)...)
		if err != nil {
			return nil, &mirrorBusyError{dir: dir, err: err}
		}
		// A grant for dir is written under dir's lock, taken exclusively, so
		// none completes while dir is held: the roots read now are the ones
		// the holder mounts.
		held, err := h.extraRoots(h.policyDir, h.stateDir, dir)
		if err == nil && h.check != nil {
			err = h.check(dir)
		}
		if err == nil && sameRoots(roots, held) {
			return release, nil
		}
		if releaseErr := release(); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release the synced directories of %s: %w", dir, releaseErr))
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("the extra roots synced with %s kept changing while they were being held; try again", dir)
}

// sameRoots reports whether a and b hold the same roots, in any order.
func sameRoots(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// checkDirectory returns the mirror sync made on this machine that dir lies
// in, and refuses dir unless it is its own real path in one.
func (r *nodeCommandRunner) checkDirectory(dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", &coord.Error{Code: coord.CodeNotFound, Message: dir + " doesn't exist on this node; sync the project first"}
	}
	if err != nil || resolved != dir {
		return "", notSynced(dir)
	}
	mirror, ok := syncedRoot(r.stateDir, dir)
	if !ok {
		return "", notSynced(dir)
	}
	return mirror, nil
}

// notSynced refuses a command in dir, which lies in no mirror.
func notSynced(dir string) error {
	return &coord.Error{Code: coord.CodeNotFound, Message: dir + " isn't in a directory Tau synced to this node; sync the project first"}
}

// run satisfies coord.NodeCommandFunc. When cmd.Root is set, it runs a
// sandboxed command only while its directory still lies in that mirror, the
// one its lease holds, so that it never mounts a mirror nobody holds. The
// sandbox is planned for that mirror, not for whatever the directory's path
// leads to later. An unsafe command runs without the sandbox, in any
// existing directory, with the same environment, only while its directory
// still resolves where its lease found it.
func (r *nodeCommandRunner) run(ctx context.Context, cmd coord.NodeCommand, stdout, stderr io.Writer) (int, error) {
	dir := cmd.Directory
	argv, env, err := r.commandLine(cmd)
	if err != nil {
		return -1, err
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
	child.Env = env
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
	stopErr := stopProcessGroup(exited, r.grace, r.reap, func(sig syscall.Signal) error { return r.signalGroup(group, sig) })
	// A descendant outside the group may still hold a write end, so closing
	// the read ends is what unblocks a copy waiting in a read. A copy
	// waiting in a write returns because the writers fail once ctx is done.
	closeErr = closeFiles(reads...)
	<-copied
	if err := errors.Join(stopErr, closeErr); err != nil {
		return -1, fmt.Errorf("command stopped, but its cleanup failed: %w", err)
	}
	return -1, nil
}

// commandLine returns the argv and environment that run cmd: the shell inside
// the sandbox, or for an unsafe command, the shell itself.
func (r *nodeCommandRunner) commandLine(cmd coord.NodeCommand) (argv, env []string, err error) {
	dir := cmd.Directory
	// "--" keeps a command line that starts with "-" from being read as the
	// shell's own options.
	shell := []string{r.shell, "-c", "--", cmd.Command}
	if cmd.Unsafe {
		resolved, err := existingDirectory(dir)
		if err != nil {
			return nil, nil, err
		}
		if mirror, ok := syncedRoot(r.stateDir, resolved); ok {
			resolved = mirror
		}
		if resolved != cmd.Resolved {
			return nil, nil, &coord.Error{Code: coord.CodeNotFound, Message: dir + " leads elsewhere than when the command was leased; run it again"}
		}
		return shell, nodeCommandEnvironment(os.Environ()), nil
	}
	mirror, err := r.checkDirectory(dir)
	if err != nil {
		return nil, nil, err
	}
	if cmd.Root != "" && mirror != cmd.Root {
		return nil, nil, notSynced(dir)
	}
	argv, extra, err := r.wrap(cmp.Or(cmd.Root, mirror), dir, shell)
	if err != nil {
		return nil, nil, fmt.Errorf("sandbox the command: %w", err)
	}
	return argv, nodeLauncherEnvironment(os.Environ(), extra), nil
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
// runs a command: the variables of env that a command from another machine
// may see, then extra. It also asks the launcher not to warn about bind-list
// entries it skips, which would otherwise start the command's error output.
func nodeLauncherEnvironment(env, extra []string) []string {
	out := append(nodeCommandEnvironment(env), extra...)
	return append(out, sandbox.QuietEnv+"=1")
}

// nodeCommandVariables are the variables of this daemon's environment that a
// command from another machine gets, with every LC_* variable. Anything else
// may hold this user's keys and tokens, or reach their desktop: the display
// variables also make the default launcher bind the display's sockets.
var nodeCommandVariables = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LANGUAGE", "TERM", "TZ"}

// nodeCommandEnvironment returns the entries of env that nodeCommandVariables
// allows.
func nodeCommandEnvironment(env []string) []string {
	var out []string
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if slices.Contains(nodeCommandVariables, name) || strings.HasPrefix(name, "LC_") {
			out = append(out, entry)
		}
	}
	return out
}

// nodeRunArgsStart returns the index in args, a whole command line, of the
// first argument after the subcommand words "node run", or len(args) when
// the subcommand is something else. What follows belongs to `tau node run`
// and to the command it runs on a node, so the scans of the root's arguments
// stop there. The subcommand is the first word that is neither a flag nor a
// root flag's value, before any "--". A flag the root doesn't know, such as
// a plugin's, is taken to have no value.
func nodeRunArgsStart(args []string) int {
	valued := rootValueFlags()
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return len(args)
		case len(arg) > 1 && arg[0] == '-':
			name := strings.TrimPrefix(arg[1:], "-")
			if _, ok := valued[name]; ok {
				i++
			}
		case arg == "node" && i+1 < len(args) && args[i+1] == "run":
			return i + 2
		default:
			return len(args)
		}
	}
	return len(args)
}

// rootValueFlags returns the names of the root's flags that take the next
// argument as their value when written without "=". A name a boolean flag
// also uses counts as taking none. So do -r and --resume, whose value is
// optional: a word after them is more likely the subcommand than a session.
func rootValueFlags() map[string]struct{} {
	valued := make(map[string]struct{})
	noValue := []string{"resume", "r"}
	for _, flag := range slices.Concat(RootFlags, ConversationFlags) {
		if _, ok := flag.(*cli.BoolFlag); ok {
			noValue = append(noValue, flag.Names()...)
			continue
		}
		for _, name := range flag.Names() {
			valued[name] = struct{}{}
		}
	}
	for _, name := range noValue {
		delete(valued, name)
	}
	return valued
}

const nodeRunUsage = "usage: tau node run [flags] <node> [flags] [--] <command> [args...]; flags: [--project DIR] [--no-sync] [--timeout DURATION] [--result PATH]... [--unsafe] [--socket PATH]"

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

// nodeRunResults checks the --result paths and drops repeats, keeping the
// first of each, since the node sends a file once for each time it is named.
func nodeRunResults(named []string) ([]string, error) {
	var paths []string
	for _, p := range named {
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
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

// nodeRunFileLines describes what became of each result file, from what
// coord.ResultFiles.Commit returned.
func nodeRunFileLines(files []coord.CommandFile) []string {
	lines := make([]string, 0, len(files))
	for _, f := range files {
		path := terminalSafe(f.Path)
		if f.Error != "" {
			lines = append(lines, fmt.Sprintf("Result file %s: %s", path, terminalSafe(f.Error)))
			continue
		}
		lines = append(lines, fmt.Sprintf("Saved %s (%s)", path, formatBytes(f.Size)))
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
		return fmt.Sprintf("%s: the link was lost; the node stops the command when it notices, and its exit status is unknown", node)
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

// nodeRunOutput writes a command's output to the terminal and remembers how
// it ended, so the status lines after it start on a line of their own.
type nodeRunOutput struct {
	stdout, stderr io.Writer
	last           byte
	// stdoutErr and stderrErr are the first errors writing the command's
	// output to each stream. A stream that failed gets no more of it.
	stdoutErr, stderrErr error
}

func (o *nodeRunOutput) write(w io.Writer, failed *error, data []byte) {
	if len(data) == 0 || *failed != nil {
		return
	}
	if _, err := w.Write(data); err != nil {
		*failed = err
		return
	}
	o.last = data[len(data)-1]
}

// writeErr reports why some of the command's output couldn't be written.
func (o *nodeRunOutput) writeErr() error {
	return errors.Join(o.stdoutErr, o.stderrErr)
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
		Stdout: func(data []byte) { out.write(out.stdout, &out.stdoutErr, data) },
		Stderr: func(data []byte) { out.write(out.stderr, &out.stderrErr, data) },
	}
}

// nodeRunReport writes what became of the result files, files as
// coord.ResultFiles.Commit returned them, and how the command on node ended,
// and returns the exit status of `tau node run`. Output that couldn't be
// written here makes a command that succeeded fail.
func nodeRunReport(w io.Writer, node string, timeout time.Duration, outcome coord.CommandOutcome, files []coord.CommandFile, out *nodeRunOutput) int {
	for _, line := range nodeRunFileLines(files) {
		writeLine(w, "%s\n", line)
	}
	writeLine(w, "%s\n", nodeRunEndLine(node, timeout, outcome))
	code := nodeRunExitCode(outcome)
	if err := out.writeErr(); err != nil {
		writeLine(w, "couldn't write the command's output here: %s\n", singleLine(err.Error()))
		if code == 0 {
			code = ExitSubsystemError
		}
	}
	return code
}

// keepExitStatus returns err, the result of `tau node run`, after a failure
// to close what it used. A close error is printed on w rather than joined
// onto err, which would lose the command's exit status; it fails a run that
// had succeeded.
func keepExitStatus(err, closeErr error, w io.Writer) error {
	if closeErr == nil {
		return err
	}
	writeLine(w, "%s\n", singleLine(closeErr.Error()))
	if err == nil {
		return cli.Exit("", ExitSubsystemError)
	}
	return err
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
	stderr := cmd.Root().ErrWriter
	defer func() {
		if closeErr := c.Close(); closeErr != nil {
			err = keepExitStatus(err, fmt.Errorf("close coordinator connection: %w", closeErr), stderr)
		}
	}()
	if !c.CanRunCommands() {
		return cli.Exit("The running daemon doesn't offer remote commands. Restart tau daemon; if that doesn't help, see its log.", ExitSubsystemError)
	}
	// --unsafe may come after `node run`, or before it as the root's flag.
	unsafe := cmd.Bool("unsafe") || cmd.Root().Bool("unsafe")
	if unsafe && !c.CanStartUnsafeOnNodes() {
		return cli.Exit("The running daemon doesn't run commands outside the sandbox on nodes. Restart tau daemon on the current build.", ExitSubsystemError)
	}
	out := &nodeRunOutput{stdout: cmd.Root().Writer, stderr: stderr}
	h := nodeRunHandler(node, out)
	var files *coord.ResultFiles
	if len(results) > 0 {
		files, err = coord.NewResultFiles(tree.root, results)
		if err != nil {
			return cli.Exit(fmt.Sprintf("result files: %v", err), ExitSubsystemError)
		}
		defer func() {
			if closeErr := files.Close(); closeErr != nil {
				err = keepExitStatus(err, fmt.Errorf("close result files: %w", closeErr), stderr)
			}
		}()
		// A file that fails here is reported by Commit, so the rest still
		// arrive.
		h.File = func(path string, data []byte) error {
			if err := files.Write(path, data); err != nil {
				slog.Debug("node run: result file not written", "path", path, "error", err)
			}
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
		Unsafe:    unsafe,
	}, h)
	out.endLine()
	currentProject := fetchHintProject(cmd.String("project"), tree.root)
	if err != nil {
		return nodeRunFailure(ctx, stderr, node, currentProject, err)
	}
	if syncSavedNodeChanges(outcome.Sync) {
		writeSyncReport(stderr, node, currentProject, *outcome.Sync)
	}
	var saved []coord.CommandFile
	if files != nil {
		saved = files.Commit(outcome.Files)
	}
	if code := nodeRunReport(stderr, node, timeout, outcome, saved, out); code != 0 {
		return cli.Exit("", code)
	}
	return nil
}

// nodeRunFailure writes to w what the sync before a failed or refused
// command saved on node, when it saved anything, and returns nodeRunError's
// result for err. currentProject is as for writeSyncReport.
func nodeRunFailure(ctx context.Context, w io.Writer, node, currentProject string, err error) error {
	if e, ok := errors.AsType[*rpcclient.CommandSyncedError](err); ok && syncSavedNodeChanges(&e.Sync) {
		writeSyncReport(w, node, currentProject, e.Sync)
	}
	return nodeRunError(ctx, node, err)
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
