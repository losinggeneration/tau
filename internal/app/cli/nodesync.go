package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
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
	var reports []nodesync.RootReport
	if req.Action == coord.SyncPush {
		reports, err = nodesync.Push(ctx, conn, origin, roots)
	} else {
		var report nodesync.RootReport
		report, err = nodesync.Fetch(ctx, conn, origin, roots[0], req.Capture)
		reports = []nodesync.RootReport{report}
	}
	if err != nil {
		return coord.SyncReport{}, syncError(req.Peer.Name, err)
	}
	return syncReport(reports), nil
}

// roots returns the project, then each of its extra roots, with their
// included paths. An extra root's own configuration supplies its included
// paths; its root lines aren't followed.
func (s *projectSyncer) roots(req coord.SyncRequest) ([]nodesync.Root, error) {
	policyDir, err := s.policyDir()
	if err != nil {
		return nil, &syncConfigError{err: fmt.Errorf("locate the sync configuration: %w", err)}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, &syncConfigError{err: fmt.Errorf("resolve home directory: %w", err)}
	}
	cfg, err := readSyncConfig(policyDir, req.Directory, home)
	if err != nil {
		return nil, &syncConfigError{err: err}
	}
	roots := []nodesync.Root{{Dir: req.Directory, Target: s.targetDir(req.Peer, req.Directory), Include: cfg.Include}}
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
		InUse:    mirrorInUse(server.SocketPath()),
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
// running instance on this machine uses. It fails closed when the
// coordinator at socket can't say which instances are running.
func mirrorInUse(socket string) func(ctx context.Context, dir string) error {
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
		return instanceUsing(instances, dir, home)
	}
}

// instanceUsing returns an error naming the first instance that hasn't
// exited whose project contains dir or lies inside it.
func instanceUsing(instances []coord.Instance, dir, home string) error {
	for _, inst := range instances {
		if inst.LinkState == coord.LinkExited {
			continue
		}
		name := cmp.Or(inst.Name, inst.ID)
		if inst.CWD == "" {
			return fmt.Errorf("%w: instance %s has no directory", errInstancesUnchecked, name)
		}
		tree, err := projectRoot(inst.CWD, home)
		if err != nil {
			return fmt.Errorf("%w: %w", errInstancesUnchecked, err)
		}
		if within(tree.root, dir) || within(dir, tree.root) {
			return fmt.Errorf("instance %s is running in %s; stop it before syncing", name, tree.root)
		}
	}
	return nil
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
	if action == coord.SyncFetch {
		verb = "fetch"
	}
	if cmd.Args().Len() != 1 {
		return cli.Exit(fmt.Sprintf("usage: tau node %s <node> [--project <dir>] [--socket <path>]", verb), ExitUserError)
	}
	node := cmd.Args().First()
	if err := validateNodeName(node); err != nil {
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
	if !c.CanSyncProjects() {
		return cli.Exit("The running daemon predates sync. Restart tau daemon to sync projects.", ExitSubsystemError)
	}
	var report coord.SyncReport
	if action == coord.SyncPush {
		report, err = c.SyncProject(ctx, node, tree.root)
	} else {
		report, err = c.FetchProject(ctx, node, tree.root, "")
	}
	if err != nil {
		if e, ok := errors.AsType[*coord.Error](err); ok {
			return cli.Exit(terminalSafe(cmp.Or(e.Message, e.Code)), ExitSubsystemError)
		}
		return cli.Exit(fmt.Sprintf("%s: %v", verb, err), ExitSubsystemError)
	}
	w := cmd.Root().Writer
	if action == coord.SyncPush {
		writeSyncReport(w, node, tree.root, report)
	} else {
		writeFetchReport(w, node, tree.root, report)
	}
	return nil
}

// writeSyncReport prints one block per root of a push, then the total time.
func writeSyncReport(w io.Writer, node, project string, report coord.SyncReport) {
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
			hint := "tau node fetch " + node
			if root.Directory != project {
				hint += " --project " + shellWord(root.Directory)
			}
			writeLine(w, "  %s had changes there; saved as %s\n", node, terminalSafe(root.Captured))
			writeLine(w, "  Get them with: %s\n", terminalSafe(hint))
		}
		for _, name := range root.Dropped {
			writeLine(w, "  dropped old snapshot %s\n", terminalSafe(name))
		}
	}
	writeLine(w, "Synced in %.1f s.\n", float64(report.DurationMS)/1000)
}

// writeFetchReport prints what a fetch brought back and how to use it.
func writeFetchReport(w io.Writer, node, project string, report coord.SyncReport) {
	if len(report.Roots) == 0 || report.Roots[0].Fetched == "" {
		writeLine(w, "%s has no changes to fetch for %s.\n", node, project)
		return
	}
	root := report.Roots[0]
	ref := terminalSafe(root.Fetched)
	writeLine(w, "Fetched %s from %s (%s) as\n", terminalSafe(root.Captured), node, formatBytes(root.Bytes))
	writeLine(w, "  %s\n", ref)
	writeLine(w, "See what changed on %s since the last sync:\n", node)
	writeLine(w, "  git diff %s^ %s\n", ref, ref)
	writeLine(w, "Apply it to this working tree:\n")
	writeLine(w, "  git restore --source=%s --worktree -- .\n", ref)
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
