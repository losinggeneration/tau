package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/internal/sandbox"
	"github.com/losinggeneration/tau/logging"
	"github.com/losinggeneration/tau/paths"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
	"github.com/losinggeneration/tau/sdk"
	"github.com/losinggeneration/tau/ui"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"
)

func runCoordinator(ctx context.Context, cmd *cli.Command) error {
	ctx, stop := daemonContext(ctx)
	defer stop()
	cfgDir, err := filepath.Abs(configDir())
	if err != nil {
		return fmt.Errorf("resolve coordinator configuration directory: %w", err)
	}
	node, err := coordinatorNodeID(cfgDir)
	if err != nil {
		return err
	}
	path := cmd.String("socket")
	if path == "" {
		path = server.SocketPath()
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve coordinator socket: %w", err)
	}
	executable, err := workerExecutable()
	if err != nil {
		return err
	}
	sessionDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonSessionDirectory(ctx, cfgDir, cwd)
	}
	defaultSessionDirectory := func(ctx context.Context, cwd string) (string, error) {
		return daemonDefaultSessionDirectory(ctx, cfgDir, cwd)
	}
	workerSocket := coord.WorkerSocketPath(path)
	// A daemon that already runs in a sandbox keeps its workers in it.
	sandboxWorkers := !cmd.Bool("unsafe") && !alreadySandboxed(cmd)
	launchHold := newLaunchHold()
	launch := func(ctx context.Context, request coord.LaunchRequest) error {
		// Resolve storage in the daemon for fresh and resumed workers, so
		// worker-only plugin trust decisions cannot redirect persistence away
		// from the directory shown by the local picker.
		var (
			sessionDir string
			err        error
		)
		if request.SessionID != "" {
			sessionDir, err = resumeSessionDirectory(ctx, cfgDir, request.CWD, request.SessionID)
		} else {
			sessionDir, err = sessionDirectory(ctx, request.CWD)
		}
		if err != nil {
			return err
		}
		if request.Unsafe && alreadySandboxed(cmd) {
			return errors.New("this daemon runs inside a sandbox, so it can't start unsafe instances")
		}
		// launchWorkerProcess returns once the worker registered or failed,
		// so a push into the mirror waits until the instance is known.
		return launchHold.launch(ctx, request, func(mirror string) error {
			var wrap workerSandbox
			if sandboxWorkers && !request.Unsafe {
				wrap = func(cwd string, argv []string) ([]string, []string, error) {
					return sandboxedCommand(cfgDir, "", cwd, mirror, path, argv)
				}
			}
			return launchWorkerProcess(ctx, executable, workerSocket, node, request, sessionDir, wrap)
		})
	}
	// Keep recovery state outside the socket's volatile runtime directory.
	receiptDir := filepath.Join(cfgDir, fmt.Sprintf("coordinator-%x.workers", sha256.Sum256([]byte(path))))
	sandboxUsable := newSandboxCheck()
	opts := []coord.RecoverableOption{
		coord.WithSessionDirectory(sessionDirectory),
		coord.WithSessionLocator(func(ctx context.Context, ref, hint string) (string, string, error) {
			return locateDaemonSession(ctx, sessionDirectory, ref, hint)
		}),
		coord.WithSessionList(func(ctx context.Context, cwd string) ([]coord.SessionSummary, error) {
			return listDaemonSessions(ctx, sessionDirectory, defaultSessionDirectory, cwd)
		}),
		coord.WithWorkerBuild(func() string { return coord.ExecutableBuildID(executable) }),
		coord.WithLocalNode(localNodeInfo{id: node, executable: executable, unsafe: cmd.Bool("unsafe"), sandbox: sandboxUsable}.node),
		coord.WithPeers(daemonNodeList(sandbox.Dir), dialNode),
		coord.WithProjectTrust(daemonProjectTrust(cfgDir)),
		coord.WithPeerStarts(launchHold.checkPeerStart),
	}
	// A daemon inside a sandbox can't run ssh for the sync or reach the
	// projects' other checkouts, so it offers neither sync nor session
	// copies.
	if !alreadySandboxed(cmd) {
		copier := daemonSessionCopy{storage: daemonSessionStorage(cfgDir), source: daemonSessionSource(cfgDir), dial: dialSessionNode, hostname: os.Hostname, nodeDir: nodeProjectDir}
		opts = append(opts, coord.WithSessionCopy(copier.copySession))
		syncer, err := newProjectSyncer(sandbox.Dir, dialMirror)
		if err != nil {
			slog.Warn("project sync disabled", "error", err)
		} else {
			opts = append(opts, coord.WithProjectSync(syncer.syncProject), coord.WithNodeDirectory(nodeProjectDir))
		}
	}
	// Other machines' commands only ever run in the sandbox, so a daemon
	// that doesn't sandbox its workers doesn't offer them, and neither does
	// one where the default launcher doesn't sandbox.
	if sandboxWorkers && runtime.GOOS == "linux" {
		runner, err := newNodeCommandRunner(path, sandboxUsable)
		if err != nil {
			slog.Warn("commands from other machines disabled", "error", err)
		} else {
			opts = append(opts, coord.WithNodeCommands(runner.lease, runner.run))
		}
	}
	if !cmd.Bool("restore-instances") {
		opts = append(opts, coord.WithoutInstanceRestore())
	}
	if cmd.Bool("unsafe") && !alreadySandboxed(cmd) {
		opts = append(opts, coord.WithoutSandbox())
	}
	if isolatesInstances(runtime.GOOS, cmd) {
		opts = append(opts, coord.WithIsolatedInstances())
	}
	run := func(ctx context.Context, path string, launch coord.LaunchFunc) error {
		return coord.RunRecoverable(ctx, path, receiptDir, launch, opts...)
	}
	addr := cmd.String("websocket")
	if addr == "" {
		return run(ctx, path, launch)
	}
	bridge, err := server.NewCoordinatedBridge(addr, path, cmd.String("websocket-token"), remoteTokenStore())
	if err != nil {
		return cli.Exit(fmt.Sprintf("websocket bridge: %v", err), ExitUserError)
	}
	writeLine(os.Stderr, "tau websocket bridge listening on %s/rpc\n", bridge.Addr())
	return serveCoordinator(ctx, path, bridge, launch, run)
}

// daemonContext is the context the daemon runs under. SIGTERM, which
// systemctl and kill send, ends it as SIGINT ends ctx, so the coordinator
// stops and waits for what it runs before the daemon exits.
func daemonContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, syscall.SIGTERM)
}

// daemonProjectTrust settles project trust for the instances other machines
// start on this daemon, with the decisions and default policy in cfgDir.
func daemonProjectTrust(cfgDir string) coord.ProjectTrust {
	return coord.ProjectTrust{
		Undecided: func(ctx context.Context, dir string) (bool, error) {
			home, err := os.UserHomeDir()
			if err != nil {
				return false, fmt.Errorf("resolve home directory: %w", err)
			}
			return ai.ProjectTrustUndecided(ctx, cfgDir, dir, home)
		},
		Grant: func(ctx context.Context, dir string) error {
			return ai.ProjectTrustStore{Path: filepath.Join(cfgDir, "trust.json")}.Set(ctx, dir, new(true))
		},
	}
}

// launchHold keeps the mirror an instance starts in, and the extra roots sync
// granted it, from being synced while the instance starts. A push checks
// whether an instance uses the mirror under the same lock, taken
// exclusively, so it either sees the instance or finishes first.
type launchHold struct {
	mirrorHold
	home string
}

// newLaunchHold returns the hold of this daemon's launcher. It returns nil,
// after logging why, when it can't tell where the mirrors are: a daemon that
// never synced anything still starts instances.
func newLaunchHold() *launchHold {
	stateDir, err := mirrorStateDir()
	if err != nil {
		slog.Warn("instances start without holding synced directories", "error", err)
		return nil
	}
	policyDir, err := sandbox.Dir()
	if err != nil {
		slog.Warn("instances start without holding synced directories", "error", err)
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn("instances start without holding synced directories", "error", err)
		return nil
	}
	return &launchHold{mirrorHold: mirrorHold{stateDir: stateDir, policyDir: policyDir, extraRoots: grantedRoots}, home: home}
}

// hold holds the mirror cwd lies in, and returns it with the release. It
// holds nothing, and returns no mirror, for a directory sync doesn't manage.
func (h *launchHold) hold(ctx context.Context, cwd string) (string, func(), error) {
	nothing := func() {}
	if h == nil {
		return "", nothing, nil
	}
	dir, mirror, err := h.project(cwd)
	if errors.Is(err, os.ErrNotExist) {
		// The launch reports the missing directory itself.
		return "", nothing, nil
	}
	if err != nil {
		return "", nil, err
	}
	if !mirror {
		return "", nothing, nil
	}
	release, err := holdProject(ctx, h.mirrorHold, dir)
	if err != nil {
		return "", nil, err
	}
	return dir, release, nil
}

// holdLinked holds the mirror for a start another machine asked for in cwd,
// and returns it with the release. It refuses cwd unless linkedMirror
// accepts it, both before and once the mirror is held.
func (h *launchHold) holdLinked(ctx context.Context, cwd string) (string, func(), error) {
	mirror, err := h.linkedMirror(cwd)
	if err != nil {
		return "", nil, err
	}
	hold := h.mirrorHold
	hold.check = func(string) error {
		again, err := h.linkedMirror(cwd)
		if err == nil && again != mirror {
			err = outsideMirrors(cwd)
		}
		return err
	}
	release, err := holdProject(ctx, hold, mirror)
	if err != nil {
		return "", nil, err
	}
	return mirror, release, nil
}

// holdProject holds the mirror dir through hold, and returns the release.
func holdProject(ctx context.Context, hold mirrorHold, dir string) (func(), error) {
	release, err := holdMirror(ctx, hold, dir)
	if busy, ok := errors.AsType[*mirrorBusyError](err); ok {
		return nil, fmt.Errorf("%s is being synced; try again when the sync finishes: %w", dir, busy.err)
	}
	if err != nil {
		return nil, err
	}
	return func() {
		if err := release(); err != nil {
			slog.Warn("launch: release the synced directories", "directory", dir, "error", err)
		}
	}, nil
}

// project returns the real path of the project dir belongs to, and whether
// it is a mirror. Inside a mirror the project is the mirror. dir is resolved
// before its project is looked for, so a symlink in a mirror that leads
// elsewhere doesn't count as the mirror. The error for a dir that doesn't
// exist wraps os.ErrNotExist.
func (h *launchHold) project(dir string) (root string, mirror bool, err error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false, fmt.Errorf("resolve %s: %w", dir, err)
	}
	if synced, ok := syncedRoot(h.stateDir, resolved); ok {
		return synced, true, nil
	}
	home, err := resolvePath(h.home)
	if err != nil {
		return "", false, err
	}
	tree, err := projectRoot(resolved, home)
	if err != nil {
		return "", false, fmt.Errorf("find the project of %s: %w", dir, err)
	}
	root, err = filepath.EvalSymlinks(tree.root)
	if err != nil {
		return "", false, fmt.Errorf("resolve the project directory %s: %w", tree.root, err)
	}
	return root, false, nil
}

// checkPeerStart satisfies the check of coord.WithPeerStarts. Another
// machine starts and resumes sandboxed instances, and saves project trust
// for them, only in mirrors: a sandboxed instance writes its project and
// nothing else, so that keeps the link confined to synced directories. A
// saved session doesn't vouch for its directory, since sandboxed instances
// can write session files. A directory that doesn't exist is refused rather
// than left to the launch, because it could reappear as a symlink before the
// launcher looks. A nil hold can't tell where the mirrors are, so it refuses
// every sandboxed start. An unsafe instance reaches everything anyway, so an
// unsafe start, and its trust, only needs an existing directory.
func (h *launchHold) checkPeerStart(ctx context.Context, start coord.PeerStart) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if start.Unsafe {
		_, err := existingDirectory(start.Directory)
		return err
	}
	_, _, err := h.peerMirror(start.Directory)
	return err
}

// existingDirectory returns the real path of dir, or a not_found refusal
// when dir doesn't exist on this machine or isn't a directory.
func existingDirectory(dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return "", &coord.Error{Code: coord.CodeNotFound, Message: dir + " doesn't exist on this node"}
	case err != nil:
		return "", fmt.Errorf("resolve %s: %w", dir, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", dir, err)
	}
	if !info.IsDir() {
		return "", &coord.Error{Code: coord.CodeNotFound, Message: dir + " isn't a directory on this node"}
	}
	return resolved, nil
}

// peerMirror returns the mirror dir lies in and dir's real path, or the
// refusal of a start another machine asks for in dir.
func (h *launchHold) peerMirror(dir string) (mirror, resolved string, err error) {
	if h == nil {
		return "", "", &coord.Error{Code: coord.CodeUnauthorized, Message: "this node can't tell which directories Tau synced to it, so it doesn't start or resume instances for another machine"}
	}
	resolved, err = filepath.EvalSymlinks(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", "", &coord.Error{Code: coord.CodeNotFound, Message: dir + " doesn't exist on this node"}
	case err != nil:
		return "", "", fmt.Errorf("resolve %s: %w", dir, err)
	}
	var ok bool
	if mirror, ok = syncedRoot(h.stateDir, resolved); !ok {
		return "", "", outsideMirrors(dir)
	}
	return mirror, resolved, nil
}

// linkedMirror is peerMirror for the launcher, which also refuses a dir that
// isn't its own real path: the launcher uses dir as given.
func (h *launchHold) linkedMirror(dir string) (string, error) {
	mirror, resolved, err := h.peerMirror(dir)
	if err != nil {
		return "", err
	}
	if resolved != dir {
		return "", outsideMirrors(dir)
	}
	return mirror, nil
}

// outsideMirrors refuses a start another machine asks for in dir, which
// lies in no mirror.
func outsideMirrors(dir string) error {
	return &coord.Error{Code: coord.CodeUnauthorized, Message: dir + " isn't in a directory Tau synced to this node; a node starts and resumes instances for another machine only in one, so sync the project first"}
}

// launch runs start while it holds the mirror of the request's directory,
// and releases it only once start returns. start gets the held mirror, or
// empty when nothing is held, so the worker's sandbox is planned for it
// rather than for a mirror looked up again from the directory's path. start
// isn't called when the hold fails. A sandboxed start another machine asked
// for runs only in a mirror; an unsafe one runs anywhere, as a local start
// does.
func (h *launchHold) launch(ctx context.Context, request coord.LaunchRequest, start func(mirror string) error) error {
	var (
		mirror  string
		release func()
		err     error
	)
	if request.Linked && !request.Unsafe {
		mirror, release, err = h.holdLinked(ctx, request.CWD)
	} else {
		mirror, release, err = h.hold(ctx, request.CWD)
	}
	if err != nil {
		return err
	}
	defer release()
	return start(mirror)
}

// daemonSessionDirectory returns the session store the daemon uses for the
// project at cwd. A cwd that doesn't exist on this machine has no project
// settings, so only the global settings pick the store.
func daemonSessionDirectory(ctx context.Context, cfgDir, cwd string) (string, error) {
	settings, err := daemonSessionSettings(ctx, cfgDir, cwd)
	if err != nil {
		return "", err
	}
	return sessionStoreDirectory(cfgDir, cwd, settings), nil
}

// daemonDefaultSessionDirectory returns the session store the global
// settings alone pick for cwd, the one a project that is missing or
// untrusted uses.
func daemonDefaultSessionDirectory(ctx context.Context, cfgDir, cwd string) (string, error) {
	settings, err := daemonGlobalSettings(ctx, cfgDir)
	if err != nil {
		return "", err
	}
	return sessionStoreDirectory(cfgDir, cwd, settings), nil
}

// sessionStoreDirectory returns the session store settings pick for cwd.
func sessionStoreDirectory(cfgDir, cwd string, settings *ai.Settings) string {
	dir := paths.Dir("TAU_SESSION_DIR", settings.SessionDir, filepath.Join(cfgDir, "sessions"))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return filepath.Clean(dir)
}

// resumeSessionDirectory checks that the saved session id belongs to the
// project at cwd and is free, and returns the store a worker resuming it
// uses. That is the project's store, or the daemon's default store when
// only the default store holds the session: a copy from another machine
// lands in the store picked when it is made, the default one while the
// project is missing or untrusted, and the project's trusted settings may
// pick another store once it is synced or trusted.
func resumeSessionDirectory(ctx context.Context, cfgDir, cwd, id string) (string, error) {
	dir, err := daemonSessionDirectory(ctx, cfgDir, cwd)
	if err != nil {
		return "", err
	}
	notFound := checkSavedSession(dir, cwd, id)
	if notFound == nil {
		return dir, nil
	}
	if !errors.Is(notFound, sessionpkg.ErrSessionNotFound) {
		return "", notFound
	}
	storage, err := defaultStoreSession(ctx, cfgDir, cwd, id, dir, notFound)
	if err != nil {
		return "", err
	}
	if err := storage.CheckResumeOwner(id); err != nil {
		return "", err
	}
	return storage.Dir(), nil
}

// defaultStoreSession returns the daemon's default store for the project at
// cwd when it is another directory than dir, the project's store, and holds
// the saved session whose ID is exactly id for the project. It returns
// notFound when that store is dir, doesn't exist or lacks the session, and
// errOtherProjectSession when the session there belongs to another project.
func defaultStoreSession(ctx context.Context, cfgDir, cwd, id, dir string, notFound error) (*sessionpkg.Storage, error) {
	fallback, err := daemonDefaultSessionDirectory(ctx, cfgDir, cwd)
	if err != nil {
		return nil, err
	}
	if fallback == dir {
		return nil, notFound
	}
	// Looking never creates a default store that doesn't exist yet.
	if _, err := os.Stat(fallback); errors.Is(err, os.ErrNotExist) {
		return nil, notFound
	} else if err != nil {
		return nil, fmt.Errorf("inspect session storage: %w", err)
	}
	storage, err := sessionpkg.NewStorageAt(fallback)
	if err != nil {
		return nil, err
	}
	err = storage.ProjectSession(ctx, id, cwd)
	switch {
	case errors.Is(err, sessionpkg.ErrSessionNotFound):
		return nil, notFound
	case errors.Is(err, sessionpkg.ErrOtherProject):
		return nil, errOtherProjectSession
	case err != nil:
		return nil, err
	}
	return storage, nil
}

// daemonSessionSettings loads the settings that pick the session store for
// cwd: the trusted settings of an existing directory, or the global ones of
// a missing directory.
func daemonSessionSettings(ctx context.Context, cfgDir, cwd string) (*ai.Settings, error) {
	if _, statErr := os.Stat(cwd); errors.Is(statErr, os.ErrNotExist) {
		return daemonGlobalSettings(ctx, cfgDir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home directory: %w", err)
	}
	return ai.LoadTrustedSettings(ctx, cfgDir, cwd, home, ai.ProjectTrustOptions{})
}

// daemonGlobalSettings loads the daemon's global settings in cfgDir.
func daemonGlobalSettings(ctx context.Context, cfgDir string) (*ai.Settings, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	settings, err := ai.LoadSettings(filepath.Join(cfgDir, "settings.json"))
	if err != nil {
		return nil, fmt.Errorf("load user settings: %w", err)
	}
	return settings, nil
}

// locateDaemonSession searches the storage of the client's directory, when it
// exists on this machine, and then the daemon's default storage.
func locateDaemonSession(ctx context.Context, sessionDirectory coord.SessionDirectoryFunc, ref, hint string) (id, project string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("resolve home directory: %w", err)
	}
	if hint != "" {
		if hint, err = filepath.EvalSymlinks(hint); err != nil {
			slog.Debug("locate session: ignore client directory", "error", err)
			hint = ""
		}
	}
	var searched []string
	for _, base := range []string{hint, home} {
		if base == "" {
			continue
		}
		dir, err := sessionDirectory(ctx, base)
		if err != nil {
			if base == hint {
				slog.Debug("locate session: skip client directory storage", "error", err)
				continue
			}
			return "", "", err
		}
		if slices.Contains(searched, dir) {
			continue
		}
		searched = append(searched, dir)
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", "", fmt.Errorf("inspect session storage: %w", err)
		}
		storage, err := sessionpkg.NewStorageAt(dir)
		if err != nil {
			return "", "", err
		}
		header, project, err := storage.LocateSession(ref, hint)
		if errors.Is(err, sessionpkg.ErrSessionNotFound) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		return header.ID, project, nil
	}
	return "", "", fmt.Errorf("session %q %w", ref, sessionpkg.ErrSessionNotFound)
}

// listDaemonSessions lists the sessions saved for the project at cwd in the
// storage the daemon uses for it, newest first. When the daemon's default
// store is another directory, its sessions of the project are listed too,
// since resumeSessionDirectory resumes a copy from there; a session in both
// stores is listed once, as the project's store has it.
func listDaemonSessions(ctx context.Context, sessionDirectory, defaultDirectory coord.SessionDirectoryFunc, cwd string) ([]coord.SessionSummary, error) {
	dir, err := sessionDirectory(ctx, cwd)
	if err != nil {
		return nil, err
	}
	fallback, err := defaultDirectory(ctx, cwd)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	saved, err := listStoreSessions(dir, cwd)
	if err != nil {
		return nil, err
	}
	if fallback != dir {
		copies, err := listStoreSessions(fallback, cwd)
		if err != nil {
			return nil, err
		}
		listed := make(map[string]bool, len(saved))
		for _, s := range saved {
			listed[s.ID] = true
		}
		for _, s := range copies {
			if !listed[s.ID] {
				listed[s.ID] = true
				saved = append(saved, s)
			}
		}
	}
	sessions := make([]coord.SessionSummary, 0, len(saved))
	for _, s := range saved {
		var parent string
		if s.ParentID != nil {
			parent = *s.ParentID
		}
		sessions = append(sessions, coord.SessionSummary{
			ID:           s.ID,
			Name:         s.Name,
			CWD:          s.CWD,
			Created:      s.Created,
			LastModified: s.LastModified,
			Model:        s.Model,
			Status:       s.Status,
			MessageCount: s.MessageCount,
			FirstPrompt:  s.FirstPrompt,
			Pinned:       s.Pinned,
			PinnedAt:     s.PinnedAt,
			Tokens:       coord.SessionTokens{Input: s.Tokens.Input, Output: s.Tokens.Output, CachedInput: s.Tokens.CachedInput},
			ParentID:     parent,
			ParentNode:   s.ParentNode,
		})
	}
	return coord.BoundSessions(sessions), nil
}

// listStoreSessions lists the sessions saved for the project at cwd in the
// store at dir, and nothing when that store doesn't exist. Projects whose
// directories file under the same name in a store, such as /w/a-b and
// /w/a/b, keep their sessions apart by the directory each one records.
func listStoreSessions(dir, cwd string) ([]sessionpkg.SessionSummary, error) {
	// Listing never creates a session store that doesn't exist yet.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect session storage: %w", err)
	}
	storage, err := sessionpkg.NewStorageAt(dir)
	if err != nil {
		return nil, err
	}
	saved, err := storage.ListCWD(cwd)
	if err != nil {
		return nil, fmt.Errorf("list saved sessions: %w", err)
	}
	return slices.DeleteFunc(saved, func(s sessionpkg.SessionSummary) bool {
		return !savedForProject(s.CWD, cwd)
	}), nil
}

// savedForProject reports whether a session that records the directory
// recorded and is filed under the store directory of project belongs to
// project, as Storage.ProjectSession decides it: recorded is project as
// text, or it is an older relative directory, whose project is the one it
// is filed under. A store directory's name comes from the project path's
// text, so another absolute path, even a symlink to project, is a
// different project whose name collided.
func savedForProject(recorded, project string) bool {
	return !filepath.IsAbs(recorded) || filepath.Clean(recorded) == project
}

var errOtherProjectSession = errors.New("saved session does not belong to the requested project")

func checkSavedSession(dir, cwd, id string) error {
	storage, err := sessionpkg.NewStorageAt(dir)
	if err != nil {
		return err
	}
	header, err := storage.ProjectHeader(id, cwd)
	if errors.Is(err, sessionpkg.ErrOtherProject) || (err == nil && header.ID != id) {
		return errOtherProjectSession
	}
	if err != nil {
		return err
	}
	return storage.CheckResumeOwner(id)
}

// serveCoordinator runs the coordinator and its WebSocket bridge together.
// Either one stopping stops the other; the bridge only dials the
// coordinator per connection, so neither waits for the other to start.
func serveCoordinator(ctx context.Context, path string, bridge *server.CoordinatedBridge, launch coord.LaunchFunc, run func(context.Context, string, coord.LaunchFunc) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	bridgeDone := make(chan error, 1)
	go func() {
		err := bridge.Run(ctx)
		cancel()
		bridgeDone <- err
	}()
	err := run(ctx, path, launch)
	cancel()
	return errors.Join(err, <-bridgeDone)
}

// isolatesInstances reports whether this daemon's instances run in the
// sandbox. Only Linux counts: the default launcher on other systems runs
// workers without one. A daemon that runs inside a sandbox keeps its workers
// in it even with --unsafe.
func isolatesInstances(goos string, cmd *cli.Command) bool {
	return goos == "linux" && (!cmd.Bool("unsafe") || alreadySandboxed(cmd))
}

// localNodeInfo describes this machine to clients listing nodes.
type localNodeInfo struct {
	id, executable string
	// unsafe reports a daemon started with --unsafe, whose instances run
	// outside the sandbox.
	unsafe  bool
	sandbox *sandboxCheck
}

// node reports this machine's identity. The sandbox counts as usable when
// the daemon uses it and bubblewrap can create its namespaces here.
func (l localNodeInfo) node() coord.Node {
	host, err := os.Hostname()
	if err != nil {
		slog.Debug("local node: host name", "error", err)
	}
	_, gitErr := exec.LookPath("git")
	return coord.Node{
		NodeID:  l.id,
		Host:    host,
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
		Version: tauVersion(),
		BuildID: coord.ExecutableBuildID(l.executable),
		Git:     gitErr == nil,
		Sandbox: !l.unsafe && l.sandbox != nil && l.sandbox.usable(),
	}
}

const (
	// sandboxCheckTTL is how long a sandbox probe's answer is reused. Node
	// status is asked for every few seconds.
	sandboxCheckTTL = time.Minute
	// sandboxProbeTimeout stays below the wait of `tau node status`, since
	// status callers wait for the probe. Bubblewrap answers in milliseconds
	// when it works.
	sandboxProbeTimeout = 2 * time.Second
)

// sandboxCheck caches whether the sandbox works on this machine.
type sandboxCheck struct {
	// probe reports whether the sandbox works; it must return once ctx is
	// done.
	probe func(ctx context.Context) bool
	now   func() time.Time

	mu      sync.Mutex
	checked time.Time
	ok      bool
}

func newSandboxCheck() *sandboxCheck {
	return &sandboxCheck{probe: probeBubblewrap, now: time.Now}
}

// usable returns the cached answer, probing again once it is a minute old.
// Callers wait for a probe at most once a minute.
func (s *sandboxCheck) usable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checked.IsZero() && s.now().Sub(s.checked) < sandboxCheckTTL {
		return s.ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxProbeTimeout)
	defer cancel()
	s.ok = s.probe(ctx)
	s.checked = s.now()
	return s.ok
}

// probeBubblewrap runs bubblewrap with the namespaces the default launcher
// uses. It runs bwrap itself, since the launcher would write its files, and
// fails on a host that blocks unprivileged user namespaces.
func probeBubblewrap(ctx context.Context) bool {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return false
	}
	probe := exec.CommandContext(ctx, bwrap, "--unshare-user", "--unshare-pid", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "true")
	probe.WaitDelay = time.Second
	if err := probe.Run(); err != nil {
		slog.Debug("local node: the sandbox doesn't work here", "error", err)
		return false
	}
	return true
}

func coordinatorNodeID(dir string) (id string, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create node configuration directory: %w", err)
	}
	lock := flock.New(filepath.Join(dir, "node-id.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return "", fmt.Errorf("lock node identity: %w", err)
	}
	if !locked {
		return "", errors.New("node identity is being initialized; retry coordinator startup")
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	path := filepath.Join(dir, "node-id")
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", fmt.Errorf("read node identity: %w", err)
	default:
		// An empty file is an interrupted first save; no identity was ever
		// published, so generating one is safe.
		if id = strings.TrimSpace(string(data)); id != "" {
			if _, err := uuid.Parse(id); err != nil {
				return "", fmt.Errorf("invalid saved node identity: %w", err)
			}
			return id, nil
		}
	}
	id = uuid.NewString()
	if err := writeFileAtomic(path, []byte(id+"\n")); err != nil {
		return "", fmt.Errorf("save node identity: %w", err)
	}
	return id, nil
}

// writeFileAtomic replaces path with a fully synced private file, so a crash
// leaves either the old contents or the new ones.
func writeFileAtomic(path string, data []byte) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if removeErr := os.Remove(tmp.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, removeErr)
			}
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Sync(); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

var workerLaunchVariables = []string{"TAU_COORD_TOKEN", "TAU_COORD_INSTANCE", "TAU_COORD_NODE", "TAU_COORD_LAUNCH_REQUEST", "TAU_COORD_LIFETIME", "TAU_COORD_SESSION", "TAU_COORD_SESSION_DIR", "TAU_COORD_INSTANCE_NAME", "TAU_COORD_AGENT_NODES"}

// workerEnvironment returns a worker's environment. agentNodes names the
// nodes its agent may run commands on.
func workerEnvironment(env []string, node string, request coord.LaunchRequest, sessionDir string, agentNodes []string) []string {
	out := make([]string, 0, len(env)+len(workerLaunchVariables))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		// PWD describes the coordinator's directory, not the worker's.
		if name == "PWD" || name == "TAU_WEBSOCKET_TOKEN" || slices.Contains(workerLaunchVariables, name) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "TAU_COORD_TOKEN="+request.Token, "TAU_COORD_INSTANCE="+request.InstanceID, "TAU_COORD_NODE="+node)
	if request.LaunchRequestID != "" {
		out = append(out, "TAU_COORD_LAUNCH_REQUEST="+request.LaunchRequestID)
	}
	if request.SessionID != "" {
		out = append(out, "TAU_COORD_SESSION="+request.SessionID)
	}
	if request.Name != "" {
		out = append(out, "TAU_COORD_INSTANCE_NAME="+request.Name)
	}
	if sessionDir != "" {
		out = append(out, "TAU_COORD_SESSION_DIR="+sessionDir)
	}
	if request.Lifetime != nil {
		out = append(out, "TAU_COORD_LIFETIME=3")
	}
	if len(agentNodes) > 0 {
		out = append(out, "TAU_COORD_AGENT_NODES="+strings.Join(agentNodes, ","))
	}
	return out
}

// agentCommandNodes returns the configured nodes whose agent_commands is on.
// A list that can't be read allows none.
func agentCommandNodes(store *nodeStore) []string {
	nodes, err := store.List()
	if err != nil {
		slog.Warn("agents can't run commands on nodes: read the node list", "error", err)
		return nil
	}
	var names []string
	for _, n := range nodes {
		if n.AgentCommands {
			names = append(names, n.Name)
		}
	}
	return names
}

// defaultAgentCommandNodes is agentCommandNodes for the user's node list.
func defaultAgentCommandNodes() []string {
	store, err := defaultNodeStore()
	if err != nil {
		slog.Warn("agents can't run commands on nodes", "error", err)
		return nil
	}
	return agentCommandNodes(store)
}

// parseAgentNodes reads TAU_COORD_AGENT_NODES, keeping each valid node name
// once.
func parseAgentNodes(value string) []string {
	var names []string
	for name := range strings.SplitSeq(value, ",") {
		if validateNodeName(name) != nil || slices.Contains(names, name) {
			continue
		}
		names = append(names, name)
	}
	return names
}

// Keep the path used to launch workers, including the managed install's
// current symlink, so replacing the installed binary does not need a daemon restart.
func workerExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve worker executable: %w", err)
	}
	return workerLaunchPath(os.Getenv("TAU_MANAGED_INSTALL_ROOT"), executable)
}

func workerLaunchPath(configuredRoot, executable string) (string, error) {
	root, err := managedInstallRoot(configuredRoot, executable)
	if err != nil {
		return "", err
	}
	if root != "" {
		return filepath.Join(root, "current", managedBinaryName()), nil
	}
	return executable, nil
}

// workerSandbox wraps a worker's argv, and returns extra environment, to run
// it inside the sandbox for an agent working in cwd. A nil workerSandbox runs
// workers unsandboxed.
type workerSandbox func(cwd string, argv []string) (wrapped, env []string, err error)

func launchWorkerProcess(ctx context.Context, executable, socket, node string, request coord.LaunchRequest, sessionDir string, wrap workerSandbox) (err error) {
	instance, cwd, ready := request.InstanceID, request.CWD, request.Ready
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(cwd) {
		return errors.New("worker project directory must be absolute")
	}
	cfg, err := filepath.Abs(configDir())
	if err != nil {
		return fmt.Errorf("resolve worker configuration: %w", err)
	}
	logDir, err := workerLogDirectory(cfg)
	if err != nil {
		return err
	}
	if _, err := uuid.Parse(instance); err != nil {
		return fmt.Errorf("invalid worker identity: %w", err)
	}
	log, err := os.OpenFile(filepath.Join(logDir, instance+".log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("open worker log: %w", err)
	}
	defer func() { err = errors.Join(err, log.Close()) }()
	argv := []string{executable, "--config-dir", cfg, "worker", "--socket", socket}
	env := workerEnvironment(os.Environ(), node, request, sessionDir, defaultAgentCommandNodes())
	if wrap != nil {
		wrapped, extra, err := wrap(cwd, argv)
		if err != nil {
			return fmt.Errorf("sandbox worker (start the daemon with --unsafe to skip it): %w", err)
		}
		argv, env = wrapped, append(env, extra...)
	}
	child := exec.Command(argv[0], argv[1:]...)
	child.Dir = cwd
	child.Env = env
	if request.Lifetime != nil {
		child.ExtraFiles = []*os.File{request.Lifetime}
	}
	child.Stdout = log
	child.Stderr = log
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := child.Start(); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}
	worker := startedProcess(child, instance)
	if ready == nil {
		go worker.reap()
		return nil
	}
	return superviseWorkerStart(ctx, worker, ready, instance+".log")
}

const workerExitPoll = 25 * time.Millisecond

// startedWorker is a started worker whose session leader has not been
// reaped. Until the supervisor reaps it, or hands it to reap, the leader's
// PID and process group ID cannot be reused, so signaling the group is safe.
type startedWorker struct {
	pid int
	// exited reports an exit without reaping the leader.
	exited func() (bool, error)
	kill   func(int, syscall.Signal) error
	// reap waits for and reaps the leader in the background.
	reap func()
}

func startedProcess(child *exec.Cmd, instance string) startedWorker {
	return startedWorker{
		pid:    child.Process.Pid,
		exited: func() (bool, error) { return workerExited(child.Process.Pid) },
		kill:   syscall.Kill,
		reap: func() {
			if err := child.Wait(); err != nil {
				slog.Warn("worker exited", "instance_id", instance, "error", err)
			}
		},
	}
}

func (w startedWorker) killGroup() error {
	if err := w.kill(-w.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill unready worker group: %w", err)
	}
	return nil
}

// superviseWorkerStart waits for readiness while it alone reaps the leader.
// The coordinator cancels ctx only after revoking registration, so a
// canceled, unready start can no longer register and its whole process group
// is killed before the leader is reaped. A ready worker is left running.
func superviseWorkerStart(ctx context.Context, w startedWorker, ready <-chan struct{}, logName string) error {
	poll := time.NewTicker(workerExitPoll)
	defer poll.Stop()
	for {
		select {
		case <-ready:
			go w.reap()
			return nil
		case <-ctx.Done():
			select {
			case <-ready:
				go w.reap()
				return nil
			default:
			}
			killErr := w.killGroup()
			go w.reap()
			return errors.Join(fmt.Errorf("worker readiness: %w", ctx.Err()), killErr)
		case <-poll.C:
			exited, err := w.exited()
			if !exited && err == nil {
				continue
			}
			select {
			case <-ready:
				go w.reap()
				return nil
			default:
			}
			if err == nil {
				err = errors.New("worker exited before readiness")
			}
			if !errors.Is(err, syscall.ECHILD) {
				err = errors.Join(err, w.killGroup())
			}
			go w.reap()
			return fmt.Errorf("initialize worker; inspect private log %s: %w", logName, err)
		}
	}
}

func workerLogDirectory(cfg string) (string, error) {
	dir := filepath.Join(cfg, "workers")
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("create worker log directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("inspect worker log directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 || !ok || stat.Uid != uint32(os.Getuid()) {
		return "", errors.New("worker log directory must be private and owned by the current user")
	}
	return dir, nil
}

func runWorker(ctx context.Context, cmd *cli.Command) (err error) {
	token := os.Getenv("TAU_COORD_TOKEN")
	instance := os.Getenv("TAU_COORD_INSTANCE")
	node := os.Getenv("TAU_COORD_NODE")
	launchRequest := os.Getenv("TAU_COORD_LAUNCH_REQUEST")
	sessionID := os.Getenv("TAU_COORD_SESSION")
	sessionDir := os.Getenv("TAU_COORD_SESSION_DIR")
	agentNodes := parseAgentNodes(os.Getenv("TAU_COORD_AGENT_NODES"))
	name, err := coord.NormalizeInstanceName(os.Getenv("TAU_COORD_INSTANCE_NAME"))
	if err != nil {
		return fmt.Errorf("read worker name: %w", err)
	}
	if token == "" || instance == "" || node == "" || cmd.String("socket") == "" {
		return errors.New("worker is an internal entry point; launch through the coordinator")
	}
	if os.Getenv("TAU_COORD_LIFETIME") == "3" {
		// Keep the inherited lock held until this process exits. A tool or
		// extension subprocess must not keep it alive after worker exit.
		unix.CloseOnExec(3)
	}
	for _, name := range workerLaunchVariables {
		if err := os.Unsetenv(name); err != nil {
			return fmt.Errorf("clear worker launch environment: %w", err)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve worker directory: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	startupTimer := time.AfterFunc(15*time.Second, cancel)
	defer startupTimer.Stop()
	opts, mgr, loader, reg, err := buildRuntimeOptions(ctx, ui.NewNoOpUI(), nil, func(cfg *runtimeBuildConfig) { cfg.sessionDir = sessionDir })
	if err != nil {
		return fmt.Errorf("initialize worker: %w", err)
	}
	GlobalCommandRegistry = reg
	GlobalPluginManager = mgr
	if loader != nil {
		sdk.GlobalArtifactLoader = loader
		opts.ArtifactLoader = loader
	}
	opts.PluginManager = mgr
	opts.Logger = logging.NewText(os.Stderr, slog.LevelInfo)
	var nodeCommands *server.NodeCommands
	if len(agentNodes) > 0 {
		nodeCommands = server.NewNodeCommands(agentNodes)
		opts.HostTools = append(opts.HostTools, nodeCommands.Tool())
	}
	runtime, err := sdk.NewRuntime(opts)
	if err != nil {
		cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		if mgr != nil {
			err = errors.Join(err, mgr.Shutdown(cleanupCtx))
		}
		return fmt.Errorf("create worker runtime: %w", err)
	}
	if !startupTimer.Stop() {
		cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		return errors.Join(errors.New("worker initialization exceeded deadline"), runtime.Close(cleanupCtx))
	}
	// On Linux this describes the running executable even after the installed
	// path is replaced. Fall back to the process path on other platforms.
	build := coord.ExecutableBuildID("/proc/self/exe")
	if build == "" {
		if exe, err := os.Executable(); err == nil {
			build = coord.ExecutableBuildID(exe)
		}
	}
	worker := server.NewWorker(runtime, reg, mgr)
	if nodeCommands != nil {
		worker.SetNodeCommands(nodeCommands)
	}
	return worker.Run(ctx, cmd.String("socket"), coord.Instance{
		ID: instance, Name: name, NodeID: node, CWD: cwd, SessionID: sessionID, PID: os.Getpid(), State: coord.StateAwaitingUser, LaunchRequestID: launchRequest, BuildID: build,
	}, token)
}
