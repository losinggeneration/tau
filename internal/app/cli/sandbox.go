package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/internal/nodesync"
	"github.com/losinggeneration/tau/internal/sandbox"
	"github.com/losinggeneration/tau/paths"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
)

// protectedConfigEntries stay read-only inside the sandbox, in tau's config
// directory and in a project's .tau directory. They hold code, or settings
// that start code, which only CLI commands change and which tau processes
// outside the sandbox trust.
var protectedConfigEntries = []string{
	"packages", "extensions", "skills", "prompts", "themes", "agents", "pi-ext-shim",
	"models.json", "mcp.json", "SYSTEM.md", "APPEND_SYSTEM.md", "AGENTS.md",
	"remote-tokens.json", "keybindings.json",
}

// protectedConfigDirs are created before mounting, so an agent can't create
// one that tau later trusts. Protected files are only covered once they exist.
var protectedConfigDirs = []string{"packages", "extensions", "skills", "prompts", "themes", "agents", "pi-ext-shim"}

// daemonState is the daemon's own state in tau's config directory: launch
// receipts and running instances, which decide how instances are restored,
// plus worker logs and the node identity. Only the daemon writes them.
var daemonState = []string{"coordinator-*.workers", "workers", "node-id"}

// protectedGitEntries run code when the user next uses git outside the sandbox.
var protectedGitEntries = []string{"hooks", "config"}

var contextFileNames = []string{"AGENTS.override.md", "AGENTS.md", "AGENTS.MD", "CLAUDE.md", "CLAUDE.MD"}

// sandboxTarget describes the process a sandbox is built for. A command
// another machine runs here leaves cfgDir, sessionDir, workerSocket and
// executables empty.
type sandboxTarget struct {
	cfgDir, sessionDir, cwd, home string
	// clientSocket is the coordinator's client socket, which no mount may
	// expose. workerSocket is the socket a daemon worker dials; its
	// directory is bound read-only so the agent can't replace it.
	clientSocket, workerSocket string
	// policyDir is the sandbox policy directory, which must never be
	// writable inside the sandbox. It must exist; empty skips the check.
	policyDir string
	// stateDir holds the state of the mirrors sync made on this machine.
	// A granted root is mounted only while it is one of them; empty mounts
	// no granted roots.
	stateDir string
	// mirror is the mirror the caller holds for cwd, or empty. Planning uses
	// it rather than looking the mirror up again from cwd's path.
	mirror      string
	executables []string
}

// sandboxMounts lists what an agent process needs and returns its project.
// The paths come only from global settings, the environment and flags, so
// project settings can't widen the sandbox. The policy directory is bound
// read-only when a read-write mount contains it, and a read-write mount at or
// inside it is refused.
func sandboxMounts(global *ai.Settings, target sandboxTarget) (sandbox.Mounts, workTree, error) {
	mounts, tree, err := projectMounts(target)
	if err != nil {
		return mounts, tree, err
	}
	if err := addAgentMounts(&mounts, global, target, tree.root); err != nil {
		return mounts, tree, err
	}
	return finishMounts(mounts, target, tree)
}

// nodeCommandMounts lists what a command another machine runs in a project
// here needs, and returns the project: the project and its git directories,
// and the extra roots sync granted it, read-only. It gets none of Tau's
// configuration, sessions or sockets.
func nodeCommandMounts(target sandboxTarget) (sandbox.Mounts, workTree, error) {
	mounts, tree, err := projectMounts(target)
	if err != nil {
		return mounts, tree, err
	}
	return finishMounts(mounts, target, tree)
}

// projectMounts starts the mounts every sandbox for a project gets: the
// project and its git directories read-write, with the entries in them that
// run code outside the sandbox read-only. Inside a mirror the mirror is the
// project, whatever its contents say. A held mirror is refused unless cwd
// lies in it as written.
func projectMounts(target sandboxTarget) (sandbox.Mounts, workTree, error) {
	if target.mirror != "" {
		if !within(target.cwd, target.mirror) {
			return sandbox.Mounts{}, workTree{}, fmt.Errorf("the sandbox's directory %s isn't in %s, the synced directory held for it", target.cwd, target.mirror)
		}
		return mirrorMounts(target.mirror)
	}
	if mirror, ok := syncedRoot(target.stateDir, target.cwd); ok {
		return mirrorMounts(mirror)
	}
	var mounts sandbox.Mounts
	tree, err := projectRoot(target.cwd, target.home)
	if err != nil {
		return mounts, tree, err
	}
	mounts.ReadWrite = append(mounts.ReadWrite, tree.root)
	mounts.ReadWrite = append(mounts.ReadWrite, tree.gitDirs...)
	for _, name := range protectedConfigEntries {
		mounts.ReadOnly = appendExisting(mounts.ReadOnly, filepath.Join(tree.root, ".tau", name))
	}
	for _, dir := range tree.gitDirs {
		for _, name := range protectedGitEntries {
			mounts.ReadOnly = appendExisting(mounts.ReadOnly, filepath.Join(dir, name))
		}
	}
	return mounts, tree, nil
}

// mirrorMounts is projectMounts for a mirror. Programs confined to the mirror
// can change everything in it, so nothing in it leads a mount out of it: a
// .git that isn't a directory names no git directory, and a protected entry
// is mounted only where it resolves to a path in the mirror.
func mirrorMounts(mirror string) (sandbox.Mounts, workTree, error) {
	mounts := sandbox.Mounts{ReadWrite: []string{mirror}}
	tree := workTree{root: mirror}
	real, err := filepath.EvalSymlinks(mirror)
	if err != nil {
		return mounts, tree, fmt.Errorf("resolve %s: %w", mirror, err)
	}
	gitDir := filepath.Join(mirror, ".git")
	info, err := os.Lstat(gitDir)
	switch {
	case err == nil && info.IsDir():
		tree.gitDirs = []string{gitDir}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return mounts, tree, fmt.Errorf("inspect %s: %w", mirror, err)
	}
	for _, name := range protectedConfigEntries {
		mounts.ReadOnly = appendConfined(mounts.ReadOnly, real, filepath.Join(mirror, ".tau", name))
	}
	for _, dir := range tree.gitDirs {
		for _, name := range protectedGitEntries {
			mounts.ReadOnly = appendConfined(mounts.ReadOnly, real, filepath.Join(dir, name))
		}
	}
	return mounts, tree, nil
}

// syncedRoot returns the mirror under stateDir that dir is or lies in,
// looking only at dir's own path: the nearest of dir and its parents that
// is a mirror.
func syncedRoot(stateDir, dir string) (string, bool) {
	if stateDir == "" {
		return "", false
	}
	for d := dir; ; d = filepath.Dir(d) {
		if nodesync.IsMirror(stateDir, d) {
			return d, true
		}
		if d == filepath.Dir(d) {
			return "", false
		}
	}
}

// addAgentMounts adds what an agent process needs besides its project:
// Tau's configuration directory and its session directory read-write, the
// worker socket's directory, protected configuration, daemon state,
// packages, artifacts, its executables and the context files above project
// read-only.
func addAgentMounts(mounts *sandbox.Mounts, global *ai.Settings, target sandboxTarget, project string) error {
	mounts.ReadWrite = append(mounts.ReadWrite, target.cfgDir)
	if target.workerSocket != "" {
		mounts.ReadOnly = append(mounts.ReadOnly, filepath.Dir(target.workerSocket))
	}
	for _, name := range protectedConfigDirs {
		if err := os.MkdirAll(filepath.Join(target.cfgDir, name), 0o700); err != nil {
			return fmt.Errorf("create protected directory: %w", err)
		}
	}
	if err := os.MkdirAll(target.sessionDir, 0o700); err != nil {
		return fmt.Errorf("create sandbox directory: %w", err)
	}
	mounts.ReadWrite = append(mounts.ReadWrite, target.sessionDir)

	for _, name := range protectedConfigEntries {
		mounts.ReadOnly = appendExisting(mounts.ReadOnly, filepath.Join(target.cfgDir, name))
	}
	for _, pattern := range daemonState {
		matches, err := filepath.Glob(filepath.Join(target.cfgDir, pattern))
		if err != nil {
			return fmt.Errorf("find daemon state: %w", err)
		}
		mounts.ReadOnly = append(mounts.ReadOnly, matches...)
	}
	userPackages, _ := packageDirsFromSettings(global)
	mounts.ReadOnly = appendExisting(mounts.ReadOnly, userPackages)
	for _, dir := range artifactUserDirs(global) {
		mounts.ReadOnly = appendExisting(mounts.ReadOnly, dir)
	}
	for _, executable := range target.executables {
		resolved, err := filepath.EvalSymlinks(executable)
		if err != nil {
			return fmt.Errorf("resolve executable: %w", err)
		}
		mounts.ReadOnly = append(mounts.ReadOnly, executable, resolved)
	}
	for dir := filepath.Dir(project); ; dir = filepath.Dir(dir) {
		for _, name := range contextFileNames {
			mounts.ReadOnly = appendExisting(mounts.ReadOnly, filepath.Join(dir, name))
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return nil
}

// finishMounts adds the granted roots and the policy directory's
// protection, refuses mounts that expose the coordinator's client socket,
// and sorts the result. It must see every read-write mount. It also refuses
// any path holding a tab or a line break: the launcher keeps each bind as a
// line of tab-separated fields, so such a path, which a link in a mirror may
// name, could add binds of its own.
func finishMounts(mounts sandbox.Mounts, target sandboxTarget, tree workTree) (sandbox.Mounts, workTree, error) {
	if target.policyDir != "" {
		if target.stateDir != "" {
			granted, err := grantedRoots(target.policyDir, target.stateDir, tree.root)
			if err != nil {
				return mounts, tree, err
			}
			mounts.ReadOnly = append(mounts.ReadOnly, granted...)
		}
		protected, err := policyMounts(target.policyDir, mounts.ReadWrite)
		if err != nil {
			return mounts, tree, err
		}
		mounts.ReadOnly = append(mounts.ReadOnly, protected...)
	}
	for _, mount := range slices.Concat(mounts.ReadOnly, mounts.ReadWrite) {
		if strings.ContainsAny(mount, "\t\n\r") {
			return mounts, tree, fmt.Errorf("the sandbox can't mount %q: its path holds a tab or a line break", mount)
		}
		if within(target.clientSocket, mount) {
			return mounts, tree, fmt.Errorf("the sandbox would expose the coordinator socket %s through %s", target.clientSocket, mount)
		}
	}
	slices.Sort(mounts.ReadOnly)
	slices.Sort(mounts.ReadWrite)
	mounts.ReadOnly = slices.Compact(mounts.ReadOnly)
	mounts.ReadWrite = slices.Compact(mounts.ReadWrite)
	return mounts, tree, nil
}

// grantedRoots returns the extra roots a sync granted project that are still
// mirrors under stateDir, reached without a symlink. A grant outlives its
// mirror, so whatever is at the path now is skipped unless sync still
// manages it, and a path that has become a symlink is skipped so that the
// mount can't follow it elsewhere. The node keys a grant by the project's
// real path, so project is resolved before the grant is read.
func grantedRoots(policyDir, stateDir, project string) ([]string, error) {
	project, err := resolvePath(project)
	if err != nil {
		return nil, err
	}
	roots, err := readGrants(policyDir, project)
	if err != nil {
		return nil, fmt.Errorf("read the extra roots synced with %s: %w", project, err)
	}
	var mirrors []string
	for _, root := range roots {
		if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved == root && nodesync.IsMirror(stateDir, root) {
			mirrors = append(mirrors, root)
		}
	}
	return mirrors, nil
}

// policyMounts returns the read-only binds that keep policyDir unwritable
// under the read-write mounts. Paths are compared as given and with symlinks
// resolved, so a mount reached through a symlink can't expose the directory.
// When the resolved forms nest, the directory is bound at its resolved path
// and under the mount's path as given, since a launcher may bind the mount at
// either.
func policyMounts(policyDir string, readWrite []string) ([]string, error) {
	policyDir = filepath.Clean(policyDir)
	resolvedPolicy, err := resolvePath(policyDir)
	if err != nil {
		return nil, err
	}
	var protected []string
	for _, mount := range readWrite {
		resolved, err := resolvePath(mount)
		if err != nil {
			return nil, err
		}
		if within(mount, policyDir) || within(resolved, resolvedPolicy) {
			return nil, fmt.Errorf("the sandbox would make the policy directory %s writable through %s", policyDir, mount)
		}
		if within(policyDir, mount) {
			protected = append(protected, policyDir)
		}
		if within(resolvedPolicy, resolved) {
			rel, err := filepath.Rel(resolved, resolvedPolicy)
			if err != nil {
				return nil, fmt.Errorf("locate the policy directory under %s: %w", mount, err)
			}
			protected = append(protected, policyDir, resolvedPolicy, filepath.Join(mount, rel))
		}
	}
	return protected, nil
}

// resolvePath resolves symlinks in path, or returns it cleaned when it
// doesn't exist.
func resolvePath(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, os.ErrNotExist) {
		return filepath.Clean(path), nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	return resolved, nil
}

func appendExisting(list []string, path string) []string {
	if _, err := os.Stat(path); err != nil {
		return list
	}
	return append(list, path)
}

// appendConfined appends the real path of path to list when it exists and
// lies in mirror. A symlink that stays in the mirror is followed, so that
// what it names is protected; one that leaves the mirror is skipped rather
// than its target mounted.
func appendConfined(list []string, mirror, path string) []string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !within(resolved, mirror) {
		return list
	}
	return append(list, resolved)
}

// workTree is the project an agent works in.
type workTree struct {
	root string
	// main is the main work tree of a linked worktree, or the bare
	// repository it belongs to, and empty for anything else.
	main string
	// gitDirs are the git directories the work tree writes to.
	gitDirs []string
}

// projectRoot returns the git work tree containing cwd, or cwd outside one.
// The search stops below home, so a repository at $HOME (dotfiles) never
// makes all of it the project.
func projectRoot(cwd, home string) (workTree, error) {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if dir == home && dir != cwd {
			return workTree{root: cwd}, nil
		}
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil && info.IsDir() {
			return workTree{root: dir, gitDirs: []string{filepath.Join(dir, ".git")}}, nil
		}
		if err == nil && info.Mode().IsRegular() {
			return linkedWorkTree(dir)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return workTree{}, fmt.Errorf("inspect %s: %w", dir, err)
		}
		if dir == filepath.Dir(dir) {
			return workTree{root: cwd}, nil
		}
	}
}

// linkedWorkTree follows a .git file to the worktree's git directory and,
// for a linked worktree, the main repository's common directory.
func linkedWorkTree(root string) (workTree, error) {
	tree := workTree{root: root}
	data, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		return tree, fmt.Errorf("read worktree link: %w", err)
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return tree, fmt.Errorf("unrecognized .git file in %s", root)
	}
	gitDir = strings.TrimSpace(gitDir)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(root, gitDir)
	}
	gitDir = filepath.Clean(gitDir)
	tree.gitDirs = []string{gitDir}
	common, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if errors.Is(err, os.ErrNotExist) {
		return tree, nil
	}
	if err != nil {
		return tree, fmt.Errorf("read worktree common directory: %w", err)
	}
	dir := strings.TrimSpace(string(common))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(gitDir, dir)
	}
	dir = filepath.Clean(dir)
	tree.gitDirs = append(tree.gitDirs, dir)
	tree.main = dir
	if filepath.Base(dir) == ".git" {
		tree.main = filepath.Dir(dir)
	}
	return tree, nil
}

// globalSessionDir resolves the session directory without project settings.
func globalSessionDir(global *ai.Settings, cfgDir, cwd, flag string) string {
	dir := flag
	if dir == "" {
		dir = paths.Dir("TAU_SESSION_DIR", global.SessionDir, filepath.Join(cfgDir, "sessions"))
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return filepath.Clean(dir)
}

// sandboxedCommand returns the argv and extra environment that run target
// inside the sandbox for an agent working in cwd. mirror is the mirror the
// caller holds for cwd, or empty; planning uses it rather than looking the
// mirror up again from cwd's path. daemonSocket is the client socket of the
// daemon launching a worker, and empty outside the daemon.
func sandboxedCommand(cfgDir, sessionFlag, cwd, mirror, daemonSocket string, target []string) (argv, env []string, err error) {
	global, err := ai.LoadSettings(filepath.Join(cfgDir, "settings.json"))
	if err != nil {
		return nil, nil, fmt.Errorf("load sandbox settings: %w", err)
	}
	policyDir, err := sandbox.Dir()
	if err != nil {
		return nil, nil, err
	}
	launcher, err := sandbox.Launcher(policyDir)
	if err != nil {
		return nil, nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve home directory: %w", err)
	}
	stateDir, err := mirrorStateDir()
	if err != nil {
		return nil, nil, err
	}
	var workerSocket string
	if daemonSocket != "" {
		workerSocket = coord.WorkerSocketPath(daemonSocket)
	}
	mounts, tree, err := sandboxMounts(global, sandboxTarget{
		cfgDir:       cfgDir,
		sessionDir:   globalSessionDir(global, cfgDir, cwd, sessionFlag),
		cwd:          cwd,
		home:         home,
		clientSocket: cmp.Or(daemonSocket, server.SocketPath()),
		workerSocket: workerSocket,
		policyDir:    policyDir,
		stateDir:     stateDir,
		mirror:       mirror,
		executables:  target[:1],
	})
	if err != nil {
		return nil, nil, fmt.Errorf("compute sandbox mounts: %w", err)
	}
	return sandbox.Command(launcher, mounts, target), sandboxEnvironment(tree), nil
}

// sandboxedNodeCommand returns the argv and extra environment that run
// target inside the sandbox for a command another machine runs at dir in the
// mirror root. root is the mirror the caller holds; planning uses it rather
// than looking the mirror up again from dir's path. daemonSocket is this
// daemon's client socket.
func sandboxedNodeCommand(root, dir, daemonSocket string, target []string) (argv, env []string, err error) {
	policyDir, err := sandbox.Dir()
	if err != nil {
		return nil, nil, err
	}
	launcher, err := sandbox.Launcher(policyDir)
	if err != nil {
		return nil, nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve home directory: %w", err)
	}
	stateDir, err := mirrorStateDir()
	if err != nil {
		return nil, nil, err
	}
	mounts, tree, err := nodeCommandMounts(sandboxTarget{
		cwd:          dir,
		home:         home,
		clientSocket: daemonSocket,
		policyDir:    policyDir,
		stateDir:     stateDir,
		mirror:       root,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("compute sandbox mounts: %w", err)
	}
	return sandbox.Command(launcher, mounts, target), sandboxEnvironment(tree), nil
}

// sandboxEnvironment is what a sandboxed process in tree adds to its
// environment, for itself and the launcher.
func sandboxEnvironment(tree workTree) []string {
	env := []string{sandbox.Env + "=1", sandbox.ProjectEnv + "=" + tree.root}
	if tree.main != "" {
		env = append(env, sandbox.MainProjectEnv+"="+tree.main)
	}
	return env
}

// enterSandbox replaces this process with the same tau command running
// inside the sandbox. It returns nil without doing anything when the process
// is already sandboxed or the user passed --unsafe. The hidden --sandboxed
// flag also marks the re-executed process, in case a launcher clears the
// environment.
func enterSandbox(cmd *cli.Command) error {
	if alreadySandboxed(cmd) || cmd.Bool("unsafe") {
		return nil
	}
	executable, err := workerExecutable()
	if err != nil {
		return err
	}
	cfg, err := filepath.Abs(configDir())
	if err != nil {
		return fmt.Errorf("resolve configuration directory: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	target := append([]string{executable, "--sandboxed"}, os.Args[1:]...)
	argv, env, err := sandboxedCommand(cfg, cmd.String("session-dir"), cwd, "", "", target)
	if err != nil {
		return cli.Exit(fmt.Sprintf("sandbox: %v (run with --unsafe to skip it)", err), ExitSubsystemError)
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return cli.Exit(fmt.Sprintf("sandbox launcher: %v (run with --unsafe to skip it)", err), ExitSubsystemError)
	}
	if err := syscall.Exec(path, argv, append(os.Environ(), env...)); err != nil {
		return cli.Exit(fmt.Sprintf("start sandbox launcher %s: %v", path, err), ExitSubsystemError)
	}
	return nil
}

func alreadySandboxed(cmd *cli.Command) bool {
	return os.Getenv(sandbox.Env) != "" || cmd.Bool("sandboxed")
}

// runSandbox handles `tau sandbox`: it names the bind list for a project, or
// the shared one with --common, and opens it in an editor with --edit.
func runSandbox(ctx context.Context, cmd *cli.Command) error {
	common := cmd.Bool("common")
	if common && cmd.IsSet("project") {
		return cli.Exit("--common and --project can't be combined", ExitUserError)
	}
	dir, err := sandbox.Dir()
	if err != nil {
		return cli.Exit(err.Error(), ExitSubsystemError)
	}
	var tree workTree
	if !common {
		if tree, err = sandboxProject(cmd.String("project")); err != nil {
			return cli.Exit(err.Error(), ExitUserError)
		}
	}
	if !cmd.Bool("edit") {
		describeBinds(cmd.Root().Writer, dir, tree)
		return nil
	}
	path, err := sandbox.CreateBinds(dir, tree.root)
	if err != nil {
		return cli.Exit(err.Error(), ExitSubsystemError)
	}
	return editFile(ctx, path)
}

// sandboxProject resolves dir, or the working directory, to the project the
// launcher would use for it.
func sandboxProject(dir string) (workTree, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return workTree{}, fmt.Errorf("resolve working directory: %w", err)
		}
		dir = wd
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return workTree{}, fmt.Errorf("resolve project directory: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return workTree{}, fmt.Errorf("project directory: %w", err)
	}
	if !info.IsDir() {
		return workTree{}, fmt.Errorf("project %s is not a directory", dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return workTree{}, fmt.Errorf("resolve home directory: %w", err)
	}
	return projectRoot(dir, home)
}

func describeBinds(w io.Writer, dir string, tree workTree) {
	project := tree.root
	if project == "" {
		writeLine(w, "Sandbox binds for every project:\n")
	} else {
		writeLine(w, "Sandbox binds for %s:\n", project)
	}
	writeLine(w, "  %s\n", bindsState(sandbox.BindsFile(dir, project)))
	if tree.main != "" {
		writeLine(w, "Also loaded from its main work tree %s:\n", tree.main)
		writeLine(w, "  %s\n", bindsState(sandbox.BindsFile(dir, tree.main)))
	}
	writeLine(w, "\n")
	writeLine(w, "One \"PATH [ro|rw]\" per line; the mode defaults to ro.\n")
	writeLine(w, "Run with --edit to create and edit it.\n")
	if project != "" {
		writeLine(w, "Use --common for the binds every project shares.\n")
	}
}

func bindsState(path string) string {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return path + " (not created yet)"
	}
	return path
}

// editFile opens path in $VISUAL or $EDITOR, falling back to vi.
func editFile(ctx context.Context, path string) error {
	editor := strings.Fields(cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR")))
	if len(editor) == 0 {
		editor = []string{"vi"}
	}
	run := exec.CommandContext(ctx, editor[0], append(editor[1:], path)...)
	run.Stdin, run.Stdout, run.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := run.Run(); err != nil {
		return cli.Exit(fmt.Sprintf("edit %s: %v", path, err), ExitSubsystemError)
	}
	return nil
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	sep := string(filepath.Separator)
	return path != "" && (path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, sep)+sep))
}
