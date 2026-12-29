package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/nodesync"
	"github.com/losinggeneration/tau/internal/sandbox"
	rpcclient "github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
)

// errInstancesUnchecked reports that the target couldn't ask its coordinator
// which instances are running, so it refuses the sync.
var errInstancesUnchecked = errors.New("running instances couldn't be checked")

// nodeProjectDir returns where dir lives on node. Paths match on every node
// today; a per-node mapping belongs here.
func nodeProjectDir(_ coord.Peer, dir string) string {
	return dir
}

// nodeSessionFunc opens a byte stream to the node end of a project sync.
type nodeSessionFunc func(ctx context.Context, peer coord.Peer) (io.ReadWriteCloser, error)

// projectSyncer runs the daemon's project syncs.
type projectSyncer struct {
	// policyDir locates the sandbox policy directory, which holds the sync
	// configuration.
	policyDir func() (string, error)
	// storeDir holds this machine's snapshot repositories.
	storeDir string
	dial     nodeSessionFunc
	// targetDir is nodeProjectDir; a test that runs both ends on one
	// machine replaces it.
	targetDir func(coord.Peer, string) string
}

// newProjectSyncer returns a syncer that keeps snapshots in the user's cache
// directory.
func newProjectSyncer(policyDir func() (string, error), dial nodeSessionFunc) (*projectSyncer, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("locate the sync store: %w", err)
	}
	return &projectSyncer{
		policyDir: policyDir,
		storeDir:  filepath.Join(cache, "tau", "sync"),
		dial:      dial,
		targetDir: nodeProjectDir,
	}, nil
}

// syncProject satisfies coord.ProjectSyncFunc.
func (s *projectSyncer) syncProject(ctx context.Context, req coord.SyncRequest) (_ coord.SyncReport, err error) {
	if req.Action != coord.SyncPush && req.Action != coord.SyncFetch {
		return coord.SyncReport{}, &coord.Error{Code: coord.CodeInvalidFrame, Message: "action must be push or fetch"}
	}
	roots, err := s.roots(req)
	if err != nil {
		return coord.SyncReport{}, syncError(req.Peer.Name, err)
	}
	conn, err := s.dial(ctx, req.Peer)
	if err != nil {
		return coord.SyncReport{}, syncError(req.Peer.Name, err)
	}
	closeConn := sync.OnceValue(conn.Close)
	// A read blocked on the node can only be interrupted by closing the
	// connection.
	stop := context.AfterFunc(ctx, func() {
		if err := closeConn(); err != nil {
			slog.Debug("project sync: close the node session", "node", req.Peer.Name, "error", err)
		}
	})
	defer func() {
		stop()
		if closeErr := closeConn(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the node session: %w", closeErr))
		}
	}()

	origin := nodesync.Origin{StoreDir: s.storeDir, Node: req.Peer.Name}
	if req.Action == coord.SyncPush {
		var reports []nodesync.RootReport
		if reports, err = nodesync.Push(ctx, conn, origin, roots); err != nil {
			return coord.SyncReport{}, finishedRootsError(syncError(req.Peer.Name, err), req.Peer.Name, reports)
		}
		return syncReport(reports), nil
	}
	var report nodesync.RootReport
	if report, err = nodesync.Fetch(ctx, conn, origin, roots[0], req.Capture); err != nil {
		return coord.SyncReport{}, syncError(req.Peer.Name, err)
	}
	return syncReport([]nodesync.RootReport{report}), nil
}

// finishedRootsError appends to err, the failure of a push, what the roots
// it finished before failing saved on the node and which roots the node now
// holds, since no report will say so. The message stays one line with err's
// message first, because the coordinator shortens long messages.
func finishedRootsError(err error, node string, reports []nodesync.RootReport) error {
	if len(reports) == 0 {
		return err
	}
	var notes []string
	synced := make([]string, 0, len(reports))
	for _, r := range reports {
		synced = append(synced, r.Dir)
		if r.Captured != "" {
			notes = append(notes, fmt.Sprintf("Before that, %s's changes in %s were saved as %s.", node, r.Dir, r.Captured))
		}
		if r.Kept != "" {
			notes = append(notes, fmt.Sprintf("Before that, %s's own commits in %s were kept under refs/tau/kept/%s.", node, r.Dir, r.Kept))
		}
	}
	notes = append(notes, "Synced before the failure: "+strings.Join(synced, ", ")+".")
	code, message := coord.CodeSyncFailed, err.Error()
	if e, ok := errors.AsType[*coord.Error](err); ok {
		code, message = e.Code, cmp.Or(e.Message, e.Code)
	}
	if !strings.HasSuffix(message, ".") {
		message += "."
	}
	return &coord.Error{Code: code, Message: singleLine(message + " " + strings.Join(notes, " "))}
}

// roots returns the project, then for a push each of its extra roots, with
// their included paths. The project is the top of the work tree that holds
// the requested directory, as `tau node sync` resolves it, so a start from a
// subdirectory syncs the whole project. An extra root's own configuration
// supplies its included paths; its root lines aren't followed. A fetch reads
// only the project's configuration, so a broken one for an extra root can't
// block it.
func (s *projectSyncer) roots(req coord.SyncRequest) ([]nodesync.Root, error) {
	policyDir, err := s.policyDir()
	if err != nil {
		return nil, &syncConfigError{err: fmt.Errorf("locate the sync configuration: %w", err)}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, &syncConfigError{err: fmt.Errorf("resolve home directory: %w", err)}
	}
	tree, err := projectRoot(req.Directory, home)
	if err != nil {
		return nil, fmt.Errorf("find the project of %s: %w", req.Directory, err)
	}
	project := tree.root
	cfg, err := readSyncConfig(policyDir, project, home)
	if err != nil {
		return nil, &syncConfigError{err: err}
	}
	roots := []nodesync.Root{{Dir: project, Target: s.targetDir(req.Peer, project), Include: cfg.Include}}
	if req.Action == coord.SyncFetch {
		return roots, nil
	}
	for _, dir := range cfg.Roots {
		extra, err := readSyncConfig(policyDir, dir, home)
		if err != nil {
			return nil, &syncConfigError{err: err}
		}
		roots = append(roots, nodesync.Root{Dir: dir, Target: s.targetDir(req.Peer, dir), Include: extra.Include})
	}
	return roots, nil
}

// syncError turns a failed sync into an error whose code the client sees.
func syncError(node string, err error) error {
	if e, ok := errors.AsType[*nodesync.Error](err); ok {
		code := e.Code
		if code == nodesync.CodeFailed {
			code = coord.CodeSyncFailed
		}
		return &coord.Error{Code: code, Message: e.Error()}
	}
	if e, ok := errors.AsType[*coord.PeerDialError](err); ok {
		slog.Warn("project sync: node session failed", "node", node, "state", e.State, "diagnostic", e.Diagnostic)
		message := e.State
		if e.Err != nil {
			message = e.Err.Error()
		}
		return &coord.Error{Code: coord.CodeUnavailable, Message: message}
	}
	if e, ok := errors.AsType[*syncConfigError](err); ok {
		return &coord.Error{Code: coord.CodeSyncFailed, Message: e.Error()}
	}
	return err
}

func syncReport(reports []nodesync.RootReport) coord.SyncReport {
	out := coord.SyncReport{Roots: make([]coord.SyncRoot, 0, len(reports))}
	for _, r := range reports {
		out.Roots = append(out.Roots, coord.SyncRoot{
			Directory: r.Dir,
			Target:    r.Target,
			Snapshot:  r.Snapshot,
			Files:     r.Files,
			Bytes:     r.Bytes,
			Unchanged: r.Unchanged,
			Captured:  r.Captured,
			Kept:      r.Kept,
			Dropped:   r.Dropped,
			Fetched:   r.Fetched,
		})
	}
	return out
}

// runNodeMirror handles `tau node mirror --stdio`, the node end of a project
// sync, which another machine's daemon runs over SSH. Only the sync protocol
// may reach standard output.
func runNodeMirror(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Present() || !cmd.Bool("stdio") {
		return cli.Exit("usage: tau node mirror --stdio", ExitUserError)
	}
	if alreadySandboxed(cmd) {
		return cli.Exit("tau node mirror: refused inside a sandbox", ExitUserError)
	}
	stateDir, err := mirrorStateDir()
	if err != nil {
		return cli.Exit(fmt.Sprintf("tau node mirror: %v", err), ExitSubsystemError)
	}
	policyDir, err := sandbox.Dir()
	if err != nil {
		return cli.Exit(fmt.Sprintf("tau node mirror: %v", err), ExitSubsystemError)
	}
	srv := &nodesync.Server{
		StateDir: stateDir,
		InUse:    mirrorInUse(server.SocketPath(), policyDir, stateDir),
		Grant: func(_ context.Context, project string, roots []string) error {
			return writeGrants(policyDir, project, roots)
		},
	}
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		// Not ExitSubsystemError: the origin reads that code from a node as
		// a coordinator socket failure.
		return cli.Exit("tau node mirror: "+singleLine(err.Error()), 1)
	}
	return nil
}

// mirrorStateDir is $XDG_STATE_HOME/tau/mirrors, or
// ~/.local/state/tau/mirrors when that isn't an absolute path.
func mirrorStateDir() (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "tau", "mirrors"), nil
}

// mirrorInUse returns the check that refuses a sync into a directory that a
// running instance on this machine uses, as its project or as an extra root
// granted in policyDir to a mirror under stateDir. It fails closed when the
// coordinator at socket can't say which instances are running.
func mirrorInUse(socket, policyDir, stateDir string) func(ctx context.Context, dir string) error {
	return func(ctx context.Context, dir string) (err error) {
		ctx, cancel := context.WithTimeout(ctx, nodeStatusTimeout)
		defer cancel()
		c, err := rpcclient.NewCoordinatedClient(ctx, socket)
		if err != nil {
			return fmt.Errorf("%w: connect to the coordinator: %w", errInstancesUnchecked, err)
		}
		defer func() {
			if closeErr := c.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close coordinator connection: %w", closeErr))
			}
		}()
		instances, err := c.ListInstances(ctx)
		if err != nil {
			return fmt.Errorf("%w: list instances: %w", errInstancesUnchecked, err)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("%w: resolve home directory: %w", errInstancesUnchecked, err)
		}
		return instanceUsing(instances, dir, home, policyDir, stateDir)
	}
}

// instanceUsing returns an error naming the first instance on this machine
// that hasn't exited whose project, or an extra root granted to its project
// in policyDir that is still a mirror under stateDir, contains dir or lies
// inside it. The project of an instance in a mirror is the mirror.
func instanceUsing(instances []coord.Instance, dir, home, policyDir, stateDir string) error {
	for _, inst := range instances {
		// An instance on another node uses that machine's copy of the path.
		if inst.LinkState == coord.LinkExited || inst.Node != "" {
			continue
		}
		name := cmp.Or(inst.Name, inst.ID)
		if inst.CWD == "" {
			return fmt.Errorf("%w: instance %s has no directory", errInstancesUnchecked, name)
		}
		root, project, err := instanceProject(inst.CWD, home, stateDir)
		if err != nil {
			return fmt.Errorf("%w: instance %s: %w", errInstancesUnchecked, name, err)
		}
		if within(root, dir) || within(dir, root) {
			return fmt.Errorf("instance %s is running in %s; stop it before syncing", name, project)
		}
		extras, err := grantedRoots(policyDir, stateDir, root)
		if err != nil {
			return fmt.Errorf("%w: the extra roots of instance %s: %w", errInstancesUnchecked, name, err)
		}
		for _, extra := range extras {
			if within(extra, dir) || within(dir, extra) {
				return fmt.Errorf("instance %s in %s uses %s as an extra root; stop it before syncing", name, project, extra)
			}
		}
	}
	return nil
}

// instanceProject returns the real path of the project an instance in cwd
// uses, and the project as the instance names it. cwd was the instance's real
// path when it started, but programs in its mirror may since have replaced
// parts of it with symlinks or removed them, so its project is first the
// mirror recordedMirror finds on cwd as written. Failing that, the project of
// a cwd that resolves into a mirror under stateDir is the mirror.
func instanceProject(cwd, home, stateDir string) (root, project string, err error) {
	if mirror, ok := recordedMirror(stateDir, cwd); ok {
		return mirror, mirror, nil
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		if mirror, ok := syncedRoot(stateDir, resolved); ok {
			return mirror, mirror, nil
		}
	}
	tree, err := projectRoot(cwd, home)
	if err != nil {
		return "", "", err
	}
	// A synced directory is named by its real path, so an instance started
	// through a symlink is only seen once its project is resolved too.
	root, err = filepath.EvalSymlinks(tree.root)
	if errors.Is(err, fs.ErrNotExist) {
		// A deleted directory, such as a removed worktree, is compared as
		// written, so that it doesn't block every sync until the instance
		// stops.
		root, err = filepath.Abs(tree.root)
	}
	if err != nil {
		return "", "", fmt.Errorf("resolve the directory %s: %w", tree.root, err)
	}
	return root, tree.root, nil
}

// recordedMirror returns the nearest of cwd and its parents that is its own
// real path and a mirror under stateDir. One that has become a symlink, or
// is gone, is skipped.
func recordedMirror(stateDir, cwd string) (string, bool) {
	if stateDir == "" {
		return "", false
	}
	for d := filepath.Clean(cwd); ; d = filepath.Dir(d) {
		if nodesync.IsMirror(stateDir, d) {
			if resolved, err := filepath.EvalSymlinks(d); err == nil && resolved == d {
				return d, true
			}
		}
		if d == filepath.Dir(d) {
			return "", false
		}
	}
}

func runNodeSync(ctx context.Context, cmd *cli.Command) error {
	return runProjectSync(ctx, cmd, coord.SyncPush)
}

func runNodeFetch(ctx context.Context, cmd *cli.Command) error {
	return runProjectSync(ctx, cmd, coord.SyncFetch)
}

// runProjectSync asks the local coordinator to push the project to a node,
// or to fetch the node's changes, and prints the result.
func runProjectSync(ctx context.Context, cmd *cli.Command, action string) (err error) {
	verb := "sync"
	usage := "usage: tau node sync <node> [--project <dir>] [--socket <path>]"
	interrupted := "Sync interrupted. The node may hold part of it; run the sync again."
	var capture string
	if action == coord.SyncFetch {
		verb = "fetch"
		usage = "usage: tau node fetch <node> [--snapshot NAME] [--project <dir>] [--socket <path>]"
		interrupted = "Fetch interrupted. Run the fetch again."
		capture = cmd.String("snapshot")
	}
	if cmd.Args().Len() != 1 {
		return cli.Exit(usage, ExitUserError)
	}
	node := cmd.Args().First()
	if err := validateNodeName(node); err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	if !coord.ValidCapture(capture) {
		return cli.Exit(fmt.Sprintf("snapshot name %.80q must be at most 64 letters, digits or hyphens", capture), ExitUserError)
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
	if !c.CanSyncProjects() {
		return cli.Exit("The running daemon doesn't offer sync. Restart tau daemon; if that doesn't help, see its log.", ExitSubsystemError)
	}
	var report coord.SyncReport
	if action == coord.SyncPush {
		report, err = c.SyncProject(ctx, node, tree.root)
	} else {
		report, err = c.FetchProject(ctx, node, tree.root, capture)
	}
	if err != nil {
		if ctx.Err() != nil {
			return cli.Exit(interrupted, ExitSIGINT)
		}
		if e, ok := errors.AsType[*coord.Error](err); ok {
			return cli.Exit(terminalSafe(cmp.Or(e.Message, e.Code)), ExitSubsystemError)
		}
		return cli.Exit(fmt.Sprintf("%s: %v", verb, err), ExitSubsystemError)
	}
	w := cmd.Root().Writer
	if action == coord.SyncPush {
		writeSyncReport(w, node, fetchHintProject(cmd.String("project"), tree.root), report)
	} else {
		writeFetchReport(w, node, tree.root, fetchWorkDir(tree.root), report)
	}
	return nil
}

// fetchWorkDir returns the working directory with symlinks resolved, or root
// when that is root's real path. It returns "" when the working directory
// can't be determined.
func fetchWorkDir(root string) string {
	wd, err := os.Getwd()
	if err != nil {
		slog.Debug("fetch: resolve working directory", "error", err)
		return ""
	}
	if wd, err = filepath.EvalSymlinks(wd); err != nil {
		slog.Debug("fetch: resolve working directory", "error", err)
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil && resolved == wd {
		return root
	}
	return wd
}

// fetchHintProject returns the project whose `tau node fetch` hint may leave
// out --project: synced, the project of the working directory, when
// projectFlag is empty. A project named with --project may be another
// checkout than the one the user is in, so then it returns "".
func fetchHintProject(projectFlag, synced string) string {
	if projectFlag != "" {
		return ""
	}
	return synced
}

// writeSyncReport prints one block per root of a push, then the total time.
// The fetch hint leaves out --project only for the root that is
// currentProject, the project `tau node fetch` would use from the working
// directory; with currentProject empty every hint names its project.
func writeSyncReport(w io.Writer, node, currentProject string, report coord.SyncReport) {
	for _, root := range report.Roots {
		writeLine(w, "%s -> %s:%s\n", terminalSafe(root.Directory), node, terminalSafe(root.Target))
		if root.Unchanged {
			writeLine(w, "  unchanged\n")
		} else {
			files := "files"
			if root.Files == 1 {
				files = "file"
			}
			writeLine(w, "  %d %s, %s sent (snapshot %s)\n", root.Files, files, formatBytes(root.Bytes), terminalSafe(shortID(root.Snapshot)))
		}
		if root.Captured != "" {
			// The hint names the snapshot because a later sync can capture
			// again, and the newest would then be another one.
			hint := "tau node fetch " + node + " --snapshot " + shellWord(root.Captured)
			if root.Directory != currentProject {
				hint += " --project " + shellWord(root.Directory)
			}
			writeLine(w, "  %s had changes there; saved as %s\n", node, terminalSafe(root.Captured))
			writeLine(w, "  Get them with: %s\n", terminalSafe(hint))
		}
		if root.Kept != "" {
			writeLine(w, "  %s's own commits are kept there under refs/tau/kept/%s\n", node, terminalSafe(root.Kept))
		}
		writeDropped(w, "  dropped old snapshot %s\n", root.Dropped)
	}
	writeLine(w, "Synced in %.1f s.\n", float64(report.DurationMS)/1000)
}

// writeFetchReport prints what a fetch brought back and how to use it, the
// old snapshots the node dropped, then the total time. The git commands run
// in project from wd, the working directory with symlinks resolved; outside
// project, or when wd is empty, they name it with -C.
func writeFetchReport(w io.Writer, node, project, wd string, report coord.SyncReport) {
	var root coord.SyncRoot
	if len(report.Roots) > 0 {
		root = report.Roots[0]
	}
	if root.Fetched == "" {
		writeLine(w, "%s has no changes to fetch for %s.\n", node, project)
	} else {
		git := "git"
		if wd != project {
			git = terminalSafe("git -C " + shellQuote(project))
		}
		ref := terminalSafe(root.Fetched)
		writeLine(w, "Fetched %s from %s (%s) as\n", terminalSafe(root.Captured), node, formatBytes(root.Bytes))
		writeLine(w, "  %s\n", ref)
		writeLine(w, "See what %s changed after the sync it was captured from:\n", node)
		writeLine(w, "  %s diff %s^ %s\n", git, ref, ref)
		writeLine(w, "Apply those changes to your working tree:\n")
		writeLine(w, "  %s diff --binary %s^ %s | %s apply\n", git, ref, ref, git)
		writeLine(w, "If git says the patch does not apply, your edits overlap %s's. Commit yours, then merge:\n", node)
		writeLine(w, "  %s diff --binary %s^ %s | %s apply --3way\n", git, ref, ref, git)
	}
	writeDropped(w, "Dropped old snapshot %s\n", root.Dropped)
	writeLine(w, "Fetched in %.1f s.\n", float64(report.DurationMS)/1000)
}

func writeDropped(w io.Writer, format string, names []string) {
	for _, name := range names {
		writeLine(w, format, terminalSafe(name))
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

var shellSafeWord = regexp.MustCompile(`^[A-Za-z0-9_./+:@%=-]+$`)

// shellWord quotes s for a POSIX shell unless it needs no quoting.
func shellWord(s string) string {
	if shellSafeWord.MatchString(s) {
		return s
	}
	return shellQuote(s)
}

// formatBytes formats n in decimal units, such as 794 B or 12.3 kB.
func formatBytes(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"kB", "MB", "GB", "TB"}
	v := float64(n) / 1000
	var i int
	for v >= 999.95 && i < len(units)-1 {
		v /= 1000
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}
