package nodesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	keepCaptured      = 5
	captureTimeLayout = "20060102T150405Z"
	// mirrorConfig is the whole of a mirror's .git/config. Sync owns it,
	// because programs confined to the mirror can write inside .git and git
	// runs commands that its configuration names.
	mirrorConfig = "[core]\n" +
		"\trepositoryformatversion = 0\n" +
		"\tfilemode = true\n" +
		"\tbare = false\n" +
		"\tlogallrefupdates = true\n"
)

// Server is the target end.
//
// A mirror is a target directory that Server syncs into. Programs confined
// to a mirror can change anything inside it, so Server never runs git with
// the mirror's .git as a repository. It keeps a repository of its own for
// each mirror under StateDir, uses the mirror only as a work tree, and
// writes the mirror's .git as plain files so that git run in the mirror sees
// the origin's commit, branch, and status.
//
// A push creates a mirror only in a new or empty directory that neither lies
// inside another mirror nor holds one, so that each mirror's top can be
// changed only by its own programs and its own lock covers all of its files.
type Server struct {
	// StateDir holds the state of every mirror. It must be absolute and is
	// created with mode 0700.
	StateDir string
	// InUse returns an error naming what on this machine is using dir.
	// Server asks it while holding dir's lock: a push about its target, and
	// a grant about its project, so a project's grants never change while
	// an instance runs in it. It is required.
	InUse func(ctx context.Context, dir string) error
	// Grant records that programs confined to project may read roots.
	// It is required.
	Grant func(ctx context.Context, project string, roots []string) error

	now func() time.Time
}

// IsMirror reports whether dir is a directory that sync on this machine
// keeps state for under stateDir.
func IsMirror(stateDir, dir string) bool {
	if !cleanAbs(stateDir) || !cleanAbs(dir) {
		return false
	}
	resolved, err := realPath(dir)
	if err != nil {
		return false
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return false
	}
	info, err := os.Lstat(filepath.Join(stateDir, dirKey(resolved)))
	return err == nil && info.IsDir()
}

// Serve answers requests from in on out until in ends.
//
// Serve returns nil when in ends between requests. After it answers a
// request with an error, it stops and returns that error. Requests that
// name the same directory, on this or any other connection, wait for each
// other. A blocked read on in can't be interrupted; the caller closes the
// stream to stop Serve.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if !cleanAbs(s.StateDir) {
		return errors.New("nodesync: Server.StateDir must be an absolute, clean path")
	}
	if s.InUse == nil || s.Grant == nil {
		return errors.New("nodesync: Server.InUse and Server.Grant are required")
	}
	p := newPeer(in, out)
	if err := s.handshake(p); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	for {
		line, err := readLine(p.r)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if errors.Is(err, errLineTooLong) {
			return s.fail(p, errorf(CodeInvalidRequest, "%v", err))
		}
		if err != nil {
			return fmt.Errorf("read request: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return s.fail(p, err)
		}
		var req request
		if err := decodeLine(line, &req); err != nil {
			return s.fail(p, errorf(CodeInvalidRequest, "malformed request: %v", err))
		}
		if err := s.handle(ctx, p, req); err != nil {
			return s.fail(p, err)
		}
	}
}

// handshake answers the origin's greeting. It returns io.EOF when in ends
// before the greeting.
func (s *Server) handshake(p *peer) error {
	line, err := readLine(p.r)
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	if err != nil && !errors.Is(err, errLineTooLong) {
		return fmt.Errorf("read greeting: %w", err)
	}
	var h hello
	if err == nil {
		err = decodeLine(line, &h)
	}
	if err != nil {
		return s.fail(p, errorf(CodeIncompatible, "the origin didn't greet with the Tau sync protocol: %v", err))
	}
	if h.TauSync != protocolVersion {
		return s.fail(p, errorf(CodeIncompatible,
			"the origin speaks sync protocol version %d and this machine speaks %d; run the same Tau version on both",
			h.TauSync, protocolVersion))
	}
	return p.send(hello{TauSync: protocolVersion})
}

func (s *Server) fail(p *peer, err error) error {
	if sendErr := p.send(response{Error: toWireError(err)}); sendErr != nil {
		return errors.Join(err, sendErr)
	}
	return err
}

func (s *Server) handle(ctx context.Context, p *peer, req request) error {
	switch req.Op {
	case opPush:
		return s.push(ctx, p, req)
	case opGrant:
		return s.grant(ctx, p, req)
	case opFetch:
		return s.fetch(ctx, p, req)
	default:
		return errorf(CodeInvalidRequest, "unknown request %q", clipMessage(req.Op))
	}
}

func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Server) statePath(dir string) string {
	return filepath.Join(s.StateDir, dirKey(dir))
}

func (s *Server) lockPath(dir string) string {
	return mirrorLockPath(s.StateDir, dir)
}

// createLockPath is the lock every creation of a mirror takes. Its name
// can't be a mirror's lock, whose names are hexadecimal.
func (s *Server) createLockPath() string {
	return filepath.Join(s.StateDir, "create.lock")
}

// mirrorLockPath sits beside the state directory rather than inside it,
// because a push takes the lock before it knows whether dir becomes a
// mirror.
func mirrorLockPath(stateDir, dir string) string {
	return filepath.Join(stateDir, dirKey(dir)) + ".lock"
}

// lock holds the locks of dirs exclusively until release.
func (s *Server) lock(ctx context.Context, dirs ...string) (release func() error, err error) {
	return lockMirrors(ctx, s.StateDir, dirs, acquireLock)
}

// HoldMirrors keeps the mirrors at dirs under stateDir from being synced
// until release is called: it takes, shared, the lock a push or a fetch
// takes exclusively on each. It waits for a sync in progress until ctx
// ends.
func HoldMirrors(ctx context.Context, stateDir string, dirs ...string) (release func() error, err error) {
	if !cleanAbs(stateDir) {
		return nil, errors.New("nodesync: the state directory must be an absolute, clean path")
	}
	resolved := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !cleanAbs(dir) {
			return nil, fmt.Errorf("nodesync: mirror %q must be an absolute, clean path", clipMessage(dir))
		}
		r, err := realPath(dir)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, r)
	}
	return lockMirrors(ctx, stateDir, resolved, acquireSharedLock)
}

// lockMirrors takes the lock of each of dirs once through acquire, in the
// order of their lock paths. Every holder takes them in that order, so two
// holders of several locks can't deadlock.
func lockMirrors(ctx context.Context, stateDir string, dirs []string,
	acquire func(context.Context, string) (func() error, error),
) (release func() error, err error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	paths := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		paths = append(paths, mirrorLockPath(stateDir, dir))
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	var releases []func() error
	releaseAll := func() error {
		var errs []error
		for _, r := range slices.Backward(releases) {
			errs = append(errs, r())
		}
		return errors.Join(errs...)
	}
	for _, path := range paths {
		r, err := acquire(ctx, path)
		if err != nil {
			return nil, errors.Join(err, releaseAll())
		}
		releases = append(releases, r)
	}
	return releaseAll, nil
}

func validateTargetDir(dir string) error {
	if !cleanAbs(dir) {
		return errorf(CodeInvalidRequest, "target directory %q must be an absolute, clean path", clipMessage(dir))
	}
	if dir == string(filepath.Separator) {
		return errorf(CodeInvalidRequest, "the target directory can't be %s", dir)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	homes := []string{filepath.Clean(home)}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		homes = append(homes, resolved)
	}
	for _, h := range homes {
		if within(dir, h) {
			return errorf(CodeInvalidRequest, "target directory %s is the home directory or contains it", dir)
		}
	}
	return nil
}

// resolveTargetDir validates dir and returns its real path, so that two
// paths to one directory share a lock and a state directory.
func resolveTargetDir(dir string) (string, error) {
	if err := validateTargetDir(dir); err != nil {
		return "", err
	}
	resolved, err := realPath(dir)
	if err != nil {
		return "", err
	}
	if err := validateTargetDir(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// realPath returns dir with the symlinks in its longest existing prefix
// resolved and the rest appended.
func realPath(dir string) (string, error) {
	var rest []string
	for p := dir; ; {
		resolved, err := filepath.EvalSymlinks(p)
		if err == nil {
			slices.Reverse(rest)
			return filepath.Join(append([]string{resolved}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve %s: %w", dir, err)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", fmt.Errorf("resolve %s: %w", dir, err)
		}
		rest = append(rest, filepath.Base(p))
		p = parent
	}
}

func (s *Server) push(ctx context.Context, p *peer, req request) (err error) {
	dir, err := resolveTargetDir(req.Dir)
	if err != nil {
		return err
	}
	if !validObjectID(req.Snapshot) {
		return errorf(CodeInvalidRequest, "snapshot %q isn't an object ID", clipMessage(req.Snapshot))
	}
	if len(req.Exclude) > maxExcludeBytes {
		return errorf(CodeInvalidRequest, "the ignore rules exceed %d bytes", maxExcludeBytes)
	}
	release, err := s.lock(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	if err := s.InUse(ctx, dir); err != nil {
		return &Error{Code: CodeInUse, Message: err.Error()}
	}
	m, err := s.prepareMirror(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, m.removeScratch()) }()
	if err := m.removeStaleLocks(); err != nil {
		return err
	}
	if _, err := m.git.run(ctx, "gc", "--auto", "--quiet"); err != nil {
		return err
	}
	st, err := m.readApplied(ctx)
	if err != nil {
		return err
	}
	has, err := hasCommit(ctx, m.git, req.Snapshot)
	if err != nil {
		return err
	}
	if err := p.send(response{Have: st.bases(), Need: !has}); err != nil {
		return err
	}
	if !has {
		if err := m.git.feed(ctx, newChunkReader(p.r), "index-pack", "--stdin", "--fix-thin", "--strict"); err != nil {
			return fmt.Errorf("receive snapshot %s: %w", req.Snapshot, err)
		}
	}
	snap, meta, err := m.checkSnapshot(ctx, req.Snapshot, req.Exclude)
	if err != nil {
		return err
	}
	// The collision scan runs even when the snapshot is already applied,
	// because the node may have put ignored files where it writes. On an
	// untouched mirror the index tracks every snapshot path, so the scan
	// finds nothing.
	current, err := m.stage(ctx, st.meta.Include, req.Snapshot)
	if err != nil {
		return err
	}
	if req.Snapshot == st.id && current == snap.tree {
		return s.pushUnchanged(ctx, p, m, snap.parents[0], meta.Branch, req.Exclude)
	}

	var c captureResult
	if st.needsCapture(current, snap.tree) {
		if c, err = m.capture(ctx, current, st.captureParents(), s.clock()); err != nil {
			return err
		}
	}
	// The ignore rules change only after the capture, so that the capture
	// used the rules the previous push installed.
	if err := m.writeStateExclude(req.Exclude); err != nil {
		return err
	}
	if err := m.promoteStage(); err != nil {
		return err
	}
	tree, c, err := m.applySnapshot(ctx, st, req.Snapshot, snap.tree, meta.Include, current, c, s.clock())
	if err != nil {
		return err
	}
	var res result
	if c.name != "" {
		dropped, err := m.dropOldCaptures(ctx, c.name)
		if err != nil {
			return err
		}
		res.Captured, res.Dropped = c.name, dropped
	}
	if res.Kept, err = m.export(ctx, snap.parents[0], meta.Branch, req.Exclude, s.clock()); err != nil {
		return err
	}
	if tree != snap.tree {
		return errorf(CodeFailed, "%s doesn't match the snapshot after applying it", dir)
	}
	// refs/tau/applied moves last, so that an interrupted push leaves a
	// mirror the next push sees as changed.
	if _, err := m.git.run(ctx, "update-ref", appliedRef, req.Snapshot); err != nil {
		return err
	}
	return p.send(response{Result: &res})
}

// pushUnchanged answers a push whose snapshot is already applied and whose
// work tree still matches it. Only when the mirror's .git no longer says
// what the last export wrote, or holds something an export removes or moves
// aside, does it export again. An export that only did that and kept
// nothing still reports the push as unchanged.
func (s *Server) pushUnchanged(ctx context.Context, p *peer, m *mirror, commit, branch, exclude string) error {
	status, err := m.exportState(commit, branch)
	if err != nil {
		return err
	}
	if status == exportCurrent {
		return p.send(response{Result: &result{Unchanged: true}})
	}
	kept, err := m.export(ctx, commit, branch, exclude, s.clock())
	if err != nil {
		return err
	}
	return p.send(response{Result: &result{Unchanged: status == exportRedirected && kept == "", Kept: kept}})
}

func (s *Server) fetch(ctx context.Context, p *peer, req request) (err error) {
	dir, err := resolveTargetDir(req.Dir)
	if err != nil {
		return err
	}
	if len(req.Have) > maxHaves {
		return errorf(CodeInvalidRequest, "a fetch lists at most %d base commits", maxHaves)
	}
	for _, id := range req.Have {
		if !validObjectID(id) {
			return errorf(CodeInvalidRequest, "base commit %q isn't an object ID", clipMessage(id))
		}
	}
	if req.Name != "" && !capturePattern.MatchString(req.Name) {
		return errorf(CodeInvalidRequest, "%q isn't the name of a captured snapshot", clipMessage(req.Name))
	}
	release, err := s.lock(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	m, err := s.openMirror(dir)
	if err != nil {
		return err
	}
	if err := m.ensureRepo(ctx); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, m.removeScratch()) }()
	if err := m.removeStaleLocks(); err != nil {
		return err
	}
	var (
		chosen  captureResult
		dropped []string
	)
	if req.Name != "" {
		chosen, err = m.findCapture(ctx, req.Name)
	} else {
		chosen, dropped, err = s.captureNewest(ctx, m)
	}
	if err != nil {
		return err
	}
	if chosen.id == "" {
		return p.send(response{None: true})
	}
	var bases []string
	for _, id := range req.Have {
		ok, err := hasCommit(ctx, m.git, id)
		if err != nil {
			return err
		}
		if ok {
			bases = append(bases, id)
		}
	}
	if err := p.send(response{Snapshot: chosen.id, Name: chosen.name, Dropped: dropped}); err != nil {
		return err
	}
	_, err = sendPack(ctx, m.git, p.w, chosen.id, bases)
	return err
}

// captureNewest captures the mirror's changes, if it has any, and returns
// the newest captured snapshot, or none, with the names of the captured
// snapshots it dropped to make room.
func (s *Server) captureNewest(ctx context.Context, m *mirror) (captureResult, []string, error) {
	st, err := m.readApplied(ctx)
	if err != nil {
		return captureResult{}, nil, err
	}
	current, err := m.stage(ctx, st.meta.Include, "")
	if err != nil {
		return captureResult{}, nil, err
	}
	var dropped []string
	if st.needsCapture(current, "") {
		c, err := m.capture(ctx, current, st.captureParents(), s.clock())
		if err != nil {
			return captureResult{}, nil, err
		}
		if dropped, err = m.dropOldCaptures(ctx, c.name); err != nil {
			return captureResult{}, nil, err
		}
	}
	chosen, err := m.findCapture(ctx, "")
	return chosen, dropped, err
}

// grant records the extra roots of a project. It refuses while the project
// is in use: an instance running there mounted the roots its grants listed
// when it started, and InUse learns which roots are in use from the grants.
func (s *Server) grant(ctx context.Context, p *peer, req request) (err error) {
	project, err := resolveTargetDir(req.Dir)
	if err != nil {
		return err
	}
	if len(req.Roots) >= maxRoots {
		return errorf(CodeInvalidRequest, "a grant lists at most %d extra roots", maxRoots-1)
	}
	roots := make([]string, 0, len(req.Roots))
	for _, root := range req.Roots {
		resolved, err := resolveTargetDir(root)
		if err != nil {
			return err
		}
		roots = append(roots, resolved)
	}
	dirs := slices.Concat([]string{project}, roots)
	release, err := s.lock(ctx, dirs...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	for _, dir := range dirs {
		if _, err := s.openMirror(dir); err != nil {
			return err
		}
	}
	if err := s.InUse(ctx, project); err != nil {
		return &Error{Code: CodeInUse, Message: err.Error()}
	}
	if err := s.Grant(ctx, project, roots); err != nil {
		return errorf(CodeFailed, "grant %s access to its extra roots: %v", project, err)
	}
	return p.send(response{Result: &result{}})
}

// mirror is a target directory and its state.
type mirror struct {
	dir   string
	state string
	// repo is the bare repository sync keeps for the mirror.
	repo string
	git  *gitRunner
}

func (s *Server) newMirror(dir string) *mirror {
	state := s.statePath(dir)
	repo := filepath.Join(state, "git")
	// Every location git would otherwise look up is fixed, so that nothing
	// in the mirror, including its .git, can point git elsewhere. Git skips
	// .git entries in a work tree.
	g := isolatedGit(dir).with(
		"GIT_DIR="+repo,
		"GIT_COMMON_DIR="+repo,
		"GIT_OBJECT_DIRECTORY="+filepath.Join(repo, "objects"),
		"GIT_WORK_TREE="+dir,
	)
	return &mirror{dir: dir, state: state, repo: repo, git: g}
}

// openMirror returns the mirror at dir, which must already be one.
func (s *Server) openMirror(dir string) (*mirror, error) {
	m := s.newMirror(dir)
	_, err := os.Lstat(m.state)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errorf(CodeNotAMirror, "%s isn't a directory that Tau syncs into", dir)
	}
	if err != nil {
		return nil, fmt.Errorf("check mirror state: %w", err)
	}
	return m, nil
}

// prepareMirror returns the mirror at dir for a push, creating it when dir
// is missing or empty. It never adopts a directory with files in it, and
// never creates a mirror inside another mirror or around one: programs
// confined to the outer mirror could then replace the inner one's top, plant
// files above it, and have pushes rewrite files under the inner one's
// programs without its lock. A mirror that already exists is returned even
// when it is nested. The caller holds dir's lock, and dir is resolved, so
// that its parents are real paths whose state paths match.
func (s *Server) prepareMirror(ctx context.Context, dir string) (*mirror, error) {
	m := s.newMirror(dir)
	_, err := os.Lstat(m.state)
	switch {
	case err == nil:
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
		return m, m.ensureRepo(ctx)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("check mirror state: %w", err)
	}
	if err := s.createMirror(ctx, m); err != nil {
		return nil, err
	}
	return m, m.ensureRepo(ctx)
}

// createMirror creates the directory and the state of the new mirror m.
//
// It holds the creation lock from the overlap check until the state names
// m's directory, because two pushes creating nested mirrors hold different
// mirror locks and would otherwise each pass the other's check. The caller
// holds m's lock. Nothing waits for another lock while holding the creation
// lock, so taking it inside a mirror's lock can't deadlock.
//
// The overlap check comes before the check for an empty directory, because
// a directory around a mirror holds the path to it and isn't empty.
func (s *Server) createMirror(ctx context.Context, m *mirror) (err error) {
	release, err := acquireLock(ctx, s.createLockPath())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	o, found, err := s.findOverlap(m.dir)
	if err != nil {
		return err
	}
	if found {
		return o.refusal(m.dir)
	}
	empty, err := emptyOrMissing(m.dir)
	if err != nil {
		return err
	}
	if !empty {
		return errorf(CodeNotAMirror,
			"%s already exists and isn't empty; Tau syncs only into a new or empty directory", m.dir)
	}
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", m.dir, err)
	}
	if err := os.Mkdir(m.state, 0o700); err != nil {
		return fmt.Errorf("create mirror state: %w", err)
	}
	if err := os.WriteFile(filepath.Join(m.state, "dir"), []byte(m.dir+"\n"), 0o600); err != nil {
		return fmt.Errorf("write mirror state: %w", err)
	}
	return nil
}

// mirrorOverlap is a mirror that holds another directory or lies inside it.
type mirrorOverlap struct {
	dir   string
	state string
	// outer reports that the mirror holds the other directory.
	outer bool
	// gone reports that the mirror's directory no longer exists. Its state
	// still counts, because a push recreates the directory.
	gone bool
}

// findOverlap returns a mirror, other than one at dir itself, that holds dir
// or lies inside it. It reports false when there is none.
func (s *Server) findOverlap(dir string) (mirrorOverlap, bool, error) {
	o, found, err := s.findOuterMirror(dir)
	if err == nil && !found {
		o, found, err = s.findInnerMirror(dir)
	}
	if err != nil || !found {
		return mirrorOverlap{}, false, err
	}
	_, err = os.Lstat(o.dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		o.gone = true
	case err != nil:
		return mirrorOverlap{}, false, fmt.Errorf("check %s: %w", o.dir, err)
	}
	return o, true, nil
}

// findOuterMirror returns the mirror at the nearest parent of dir.
func (s *Server) findOuterMirror(dir string) (mirrorOverlap, bool, error) {
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		state := s.statePath(p)
		_, err := os.Lstat(state)
		if err == nil {
			return mirrorOverlap{dir: p, state: state, outer: true}, true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return mirrorOverlap{}, false, fmt.Errorf("check mirror state: %w", err)
		}
		if filepath.Dir(p) == p {
			return mirrorOverlap{}, false, nil
		}
	}
}

// findInnerMirror returns a mirror inside dir. It learns each mirror's
// directory from the dir file in its state. It skips a state without one,
// and any entry whose name isn't the key of the directory it names, such as
// a copy of a mirror's state kept under another name.
func (s *Server) findInnerMirror(dir string) (mirrorOverlap, bool, error) {
	entries, err := os.ReadDir(s.StateDir)
	if err != nil {
		return mirrorOverlap{}, false, fmt.Errorf("read %s: %w", s.StateDir, err)
	}
	for _, e := range entries {
		if !e.IsDir() || !isDirKey(e.Name()) {
			continue
		}
		state := filepath.Join(s.StateDir, e.Name())
		data, err := os.ReadFile(filepath.Join(state, "dir"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return mirrorOverlap{}, false, fmt.Errorf("read mirror state: %w", err)
		}
		other := strings.TrimSuffix(string(data), "\n")
		if dirKey(other) != e.Name() {
			continue
		}
		if other != dir && within(dir, other) {
			return mirrorOverlap{dir: other, state: state}, true, nil
		}
	}
	return mirrorOverlap{}, false, nil
}

// isDirKey reports whether name has the form dirKey gives.
func isDirKey(name string) bool {
	if len(name) != len(dirKey("")) {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// refusal refuses to create a mirror at dir because of o.
func (o mirrorOverlap) refusal(dir string) *Error {
	format := "%s holds %s, which Tau already syncs into; a synced directory can't hold another"
	if o.outer {
		format = "%s is inside %s, which Tau already syncs into; a synced directory can't hold another, so sync that one instead"
	}
	args := []any{dir, o.dir}
	if o.gone {
		format += "; its directory is gone, and its state is kept in %s"
		args = append(args, o.state)
	}
	return errorf(CodeNotAMirror, format, args...)
}

func emptyOrMissing(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("check %s: %w", dir, err)
	}
	if !info.IsDir() {
		return false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", dir, err)
	}
	return len(entries) == 0, nil
}

// ensureRepo creates the mirror's repository when it is missing. A mirror
// without one counts as never synced.
func (m *mirror) ensureRepo(ctx context.Context) error {
	_, err := os.Lstat(m.repo)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check mirror repository: %w", err)
	}
	_, err = isolatedGit(m.state).run(ctx, "init", "-q", "--bare", "--template=", "--", m.repo)
	return err
}

func (m *mirror) syncIndex() string    { return filepath.Join(m.state, "index") }
func (m *mirror) stageIndex() string   { return filepath.Join(m.state, "index.stage") }
func (m *mirror) captureIndex() string { return filepath.Join(m.state, "index.capture") }
func (m *mirror) exportIndex() string  { return filepath.Join(m.state, "index.export") }

func (m *mirror) indexGit(index string) *gitRunner {
	return m.git.with("GIT_INDEX_FILE=" + index)
}

// removeScratch removes the temporary indexes a request may leave behind.
func (m *mirror) removeScratch() error {
	return errors.Join(
		removeIfExists(m.stageIndex()),
		removeIfExists(m.captureIndex()),
		removeIfExists(m.exportIndex()),
	)
}

// removeStaleLocks removes the lock files a sync killed while git held them
// leaves behind: index*.lock in the state directory, and *.lock in the
// state repository and under its refs. They are stale by construction,
// because the caller holds the mirror's lock for the whole request and git
// here never runs detached, so no live process owns them.
func (m *mirror) removeStaleLocks() error {
	if err := removeLockFiles(m.state, "index*.lock"); err != nil {
		return err
	}
	if err := removeLockFiles(m.repo, "*.lock"); err != nil {
		return err
	}
	refs := filepath.Join(m.repo, "refs")
	// WalkDir doesn't follow symlinks, so a symlinked lock is removed and a
	// symlinked directory isn't entered.
	err := filepath.WalkDir(refs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == refs && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		ok, err := filepath.Match("*.lock", d.Name())
		if err != nil || !ok {
			return err
		}
		return removeIfExists(p)
	})
	if err != nil {
		return fmt.Errorf("remove stale locks in %s: %w", refs, err)
	}
	return nil
}

// removeLockFiles removes the entries directly in dir, other than
// directories, whose names match pattern.
func removeLockFiles(dir, pattern string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ok, err := filepath.Match(pattern, e.Name())
		if err != nil {
			return fmt.Errorf("match %s: %w", pattern, err)
		}
		if !ok {
			continue
		}
		if err := removeIfExists(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// promoteStage makes the staged index the sync index.
func (m *mirror) promoteStage() error {
	_, err := os.Lstat(m.stageIndex())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return removeIfExists(m.syncIndex())
	case err != nil:
		return fmt.Errorf("check staged index: %w", err)
	}
	if err := os.Rename(m.stageIndex(), m.syncIndex()); err != nil {
		return fmt.Errorf("replace sync index: %w", err)
	}
	return nil
}

// inRoot calls fn with a root opened on the mirror's directory.
func (m *mirror) inRoot(fn func(root *os.Root) error) (err error) {
	root, err := os.OpenRoot(m.dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", m.dir, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", m.dir, closeErr))
		}
	}()
	return fn(root)
}

// writeConfig makes .git/config hold exactly mirrorConfig. A regular file
// is rewritten in place, because replacing it would detach a read-only
// mount that a sandbox holds on it.
func (m *mirror) writeConfig(root *os.Root) error {
	name := filepath.Join(".git", "config")
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return m.createConfig(root, name)
	case err != nil:
		return fmt.Errorf("check %s in %s: %w", name, m.dir, err)
	case info.IsDir():
		return errorf(CodeNotAMirror, "%s must be a file, not a directory", filepath.Join(m.dir, name))
	case info.Mode().IsRegular():
		return m.rewriteConfig(root, name)
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s in %s: %w", name, m.dir, err)
	}
	return m.createConfig(root, name)
}

// rewriteConfig writes mirrorConfig into the existing regular file name,
// unless it already holds exactly that.
func (m *mirror) rewriteConfig(root *os.Root, name string) (err error) {
	current, err := m.readConfig(root, name)
	if err != nil || current == mirrorConfig {
		return err
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_TRUNC|openNonblock, 0)
	if err != nil {
		return fmt.Errorf("open %s in %s: %w", name, m.dir, err)
	}
	defer m.closeFile(f, name, &err)
	if err := m.checkRegular(f, name); err != nil {
		return err
	}
	return m.putConfig(f, name)
}

// readConfig returns the start of name, at most one byte longer than
// mirrorConfig.
func (m *mirror) readConfig(root *os.Root, name string) (_ string, err error) {
	f, err := root.OpenFile(name, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return "", fmt.Errorf("open %s in %s: %w", name, m.dir, err)
	}
	defer m.closeFile(f, name, &err)
	if err := m.checkRegular(f, name); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(mirrorConfig)+1)))
	if err != nil {
		return "", fmt.Errorf("read %s in %s: %w", name, m.dir, err)
	}
	return string(data), nil
}

func (m *mirror) createConfig(root *os.Root, name string) (err error) {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create %s in %s: %w", name, m.dir, err)
	}
	defer m.closeFile(f, name, &err)
	return m.putConfig(f, name)
}

func (m *mirror) putConfig(f *os.File, name string) error {
	if _, err := f.WriteString(mirrorConfig); err != nil {
		return fmt.Errorf("write %s in %s: %w", name, m.dir, err)
	}
	return nil
}

// checkRegular refuses the opened file f when it isn't a regular file,
// which happens when name changed after it was checked.
func (m *mirror) checkRegular(f *os.File, name string) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("check %s in %s: %w", name, m.dir, err)
	}
	if !info.Mode().IsRegular() {
		return errorf(CodeFailed, "%s stopped being a regular file while Tau wrote it", filepath.Join(m.dir, name))
	}
	return nil
}

// closeFile closes f, joining a failure into *err.
func (m *mirror) closeFile(f *os.File, name string, err *error) {
	if closeErr := f.Close(); closeErr != nil {
		*err = errors.Join(*err, fmt.Errorf("close %s in %s: %w", name, m.dir, closeErr))
	}
}

// appliedState is the snapshot last applied to a mirror.
type appliedState struct {
	id     string
	commit commitInfo
	meta   snapshotMeta
}

// bases lists the commits the mirror's repository has that may serve as a
// pack base.
func (st appliedState) bases() []string {
	have := []string{}
	if st.id != "" {
		have = append(have, st.id)
	}
	return have
}

func (st appliedState) captureParents() []string {
	if st.id == "" {
		return nil
	}
	return []string{st.id}
}

// needsCapture reports whether the staged tree current holds something
// that neither the applied snapshot nor the incoming tree, which may be
// empty, has. A mirror never applied to needs none only while it holds no
// files.
func (st appliedState) needsCapture(current, incoming string) bool {
	if current == incoming {
		return false
	}
	if st.id == "" {
		return current != emptyTreeID
	}
	return current != st.commit.tree
}

func (m *mirror) readApplied(ctx context.Context) (appliedState, error) {
	var st appliedState
	id, err := resolveCommit(ctx, m.git, appliedRef)
	if err != nil || id == "" {
		return st, err
	}
	c, err := readCommit(ctx, m.git, id)
	if err != nil {
		return st, err
	}
	// A damaged refs/tau/applied counts as missing: the mirror is then
	// changed, and the next push captures and replaces it.
	if meta, err := parseSnapshotMessage(c.message); err == nil && len(c.parents) == 1 {
		st = appliedState{id: id, commit: c, meta: meta}
	}
	return st, nil
}

// stage records the work tree in a fresh copy of the sync index and returns
// its tree, leaving the sync index alone. The copy also records the
// included paths that exist and, when incoming isn't empty, what on disk
// applying incoming would replace, so that a capture keeps it. A fetch,
// which applies nothing, passes an empty incoming.
func (m *mirror) stage(ctx context.Context, includes []string, incoming string) (string, error) {
	if err := copyFile(m.syncIndex(), m.stageIndex()); err != nil {
		return "", err
	}
	g := m.indexGit(m.stageIndex())
	if err := m.addWorkTree(ctx, g, includes); err != nil {
		return "", err
	}
	if incoming != "" {
		paths, err := m.collisions(ctx, g, incoming)
		if err != nil {
			return "", err
		}
		if err := addForced(ctx, g, paths); err != nil {
			return "", err
		}
	}
	if err := m.checkNested(ctx, g); err != nil {
		return "", err
	}
	return m.writeTree(ctx, g)
}

// addWorkTree records the working tree, untracked files git doesn't
// ignore, and the included paths in the index g uses.
func (m *mirror) addWorkTree(ctx context.Context, g *gitRunner, includes []string) error {
	if _, err := g.run(ctx, "add", "-A", "--", "."); err != nil {
		return err
	}
	present, err := m.existing(includes)
	if err != nil {
		return err
	}
	return addForced(ctx, g, present)
}

// checkNested refuses an index that holds a nested repository, which sync
// can't capture or replace faithfully.
func (m *mirror) checkNested(ctx context.Context, g *gitRunner) error {
	out, err := g.run(ctx, "ls-files", "-s", "-z")
	if err != nil {
		return err
	}
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if !bytes.HasPrefix(entry, []byte("160000 ")) {
			continue
		}
		_, p, _ := bytes.Cut(entry, []byte{'\t'})
		return errorf(CodeUnsupportedProject,
			"%s holds a nested git repository at %s, which sync can't capture or replace; move it out of %s or ignore it",
			m.dir, p, m.dir)
	}
	return nil
}

func (m *mirror) writeTree(ctx context.Context, g *gitRunner) (string, error) {
	tree, err := g.line(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	if !validObjectID(tree) {
		return "", fmt.Errorf("git write-tree: unexpected output %q", tree)
	}
	return tree, nil
}

// applySnapshot applies the snapshot id to the work tree and returns the
// tree the work tree then holds.
//
// Files the old ignore rules hid become visible once the snapshot brings
// the new ones. When any remain that the snapshot doesn't have,
// applySnapshot extends the capture c, or makes one, with them on top of
// current, the tree staged before applying, and applies again. It returns
// the capture that holds what the push removed or overwrote.
func (m *mirror) applySnapshot(ctx context.Context, st appliedState, id, want string, includes []string,
	current string, c captureResult, now time.Time,
) (string, captureResult, error) {
	tree, err := m.applyAndStage(ctx, id, includes)
	if err != nil || tree == want {
		return tree, c, err
	}
	extra, err := m.extraPaths(ctx, id)
	if err != nil || len(extra) == 0 {
		return tree, c, err
	}
	extended, err := m.extendTree(ctx, current, extra)
	if err != nil {
		return tree, c, err
	}
	next, err := m.capture(ctx, extended, st.captureParents(), now)
	if err != nil {
		return tree, c, err
	}
	if c.made && c.name != next.name {
		if err := deleteRefs(ctx, m.git, []string{capturedPrefix + c.name}); err != nil {
			return tree, c, err
		}
	}
	tree, err = m.applyAndStage(ctx, id, includes)
	return tree, next, err
}

// applyAndStage makes the work tree hold the snapshot id, removing what the
// sync index records and id doesn't have, then stages the work tree in the
// sync index and returns its tree.
func (m *mirror) applyAndStage(ctx context.Context, id string, includes []string) (string, error) {
	g := m.indexGit(m.syncIndex())
	if _, err := g.run(ctx, "read-tree", "--reset", "-u", id); err != nil {
		return "", err
	}
	if err := m.addWorkTree(ctx, g, includes); err != nil {
		return "", err
	}
	if err := m.checkNested(ctx, g); err != nil {
		return "", err
	}
	return m.writeTree(ctx, g)
}

// extraPaths returns the paths the sync index has that snapshot doesn't,
// or has with other content.
func (m *mirror) extraPaths(ctx context.Context, snapshot string) ([]string, error) {
	out, err := m.indexGit(m.syncIndex()).run(ctx,
		"diff-index", "--cached", "--no-renames", "--name-only", "-z", "--diff-filter=AMT", snapshot, "--")
	if err != nil {
		return nil, err
	}
	var paths []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// extendTree returns base with paths added as the work tree holds them.
func (m *mirror) extendTree(ctx context.Context, base string, paths []string) (_ string, err error) {
	index := m.captureIndex()
	if err := removeIfExists(index); err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, removeIfExists(index)) }()
	g := m.indexGit(index)
	if _, err := g.run(ctx, "read-tree", base); err != nil {
		return "", err
	}
	if err := addForced(ctx, g, paths); err != nil {
		return "", err
	}
	return m.writeTree(ctx, g)
}

// collisions returns what is on disk in the mirror, untracked by the index
// g uses, that applying snapshot would replace: anything at the path of one
// of its files, and anything but a directory at the path of one of its
// directories.
func (m *mirror) collisions(ctx context.Context, g *gitRunner, snapshot string) ([]string, error) {
	files, err := g.run(ctx, "ls-tree", "-r", "-z", "--name-only", snapshot)
	if err != nil {
		return nil, err
	}
	indexed, err := g.run(ctx, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	tracked := map[string]bool{}
	for p := range strings.SplitSeq(string(indexed), "\x00") {
		if p != "" {
			tracked[p] = true
		}
	}
	var found []string
	err = m.inRoot(func(root *os.Root) error {
		c := collisionFinder{root: root, tracked: tracked, dirs: map[string]bool{".": true}}
		for p := range strings.SplitSeq(string(files), "\x00") {
			if p == "" {
				continue
			}
			if err := c.checkFile(p); err != nil {
				return err
			}
		}
		found = c.found
		return nil
	})
	return found, err
}

// collisionFinder looks for untracked entries in a mirror that stand where
// a snapshot puts its files and directories.
type collisionFinder struct {
	root    *os.Root
	tracked map[string]bool
	// dirs records, for each directory checked, whether it and all its
	// parents are real directories on disk.
	dirs  map[string]bool
	found []string
}

// checkFile looks at the snapshot file p and its parent directories. Under
// a parent that isn't a real directory nothing is looked at, because the
// parent itself is either the collision or tracked.
func (c *collisionFinder) checkFile(p string) error {
	ok, err := c.realDir(path.Dir(p))
	if err != nil || !ok || c.tracked[p] {
		return err
	}
	_, exists, err := c.lstat(p)
	if err != nil {
		return err
	}
	if exists {
		c.found = append(c.found, p)
	}
	return nil
}

// realDir reports whether dir and all its parents are real directories on
// disk. When its parents are and dir is something else that the index
// doesn't track, dir is a collision.
func (c *collisionFinder) realDir(dir string) (bool, error) {
	if ok, seen := c.dirs[dir]; seen {
		return ok, nil
	}
	ok, err := c.realDir(path.Dir(dir))
	if err != nil {
		return false, err
	}
	if ok {
		info, exists, err := c.lstat(dir)
		if err != nil {
			return false, err
		}
		ok = exists && info.IsDir()
		if exists && !ok && !c.tracked[dir] {
			c.found = append(c.found, dir)
		}
	}
	c.dirs[dir] = ok
	return ok, nil
}

func (c *collisionFinder) lstat(p string) (fs.FileInfo, bool, error) {
	info, err := c.root.Lstat(p)
	switch {
	case err == nil:
		return info, true, nil
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("check %s: %w", p, err)
	}
}

func (m *mirror) existing(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	var present []string
	err := m.inRoot(func(root *os.Root) error {
		var err error
		present, err = existingPaths(paths, func(p string) error {
			_, err := root.Lstat(p)
			return err
		})
		return err
	})
	return present, err
}

// checkSnapshot validates the snapshot commit id and its metadata against
// the request's ignore rules.
func (m *mirror) checkSnapshot(ctx context.Context, id, exclude string) (commitInfo, snapshotMeta, error) {
	c, err := readCommit(ctx, m.git, id)
	if err != nil {
		if exitCode(err) > 0 {
			return c, snapshotMeta{}, errorf(CodeInvalidRequest, "snapshot %s isn't a commit", id)
		}
		return c, snapshotMeta{}, err
	}
	if len(c.parents) != 1 {
		return c, snapshotMeta{}, errorf(CodeInvalidRequest, "snapshot %s must have exactly one parent", id)
	}
	meta, err := parseSnapshotMessage(c.message)
	if err != nil {
		return c, meta, errorf(CodeInvalidRequest, "snapshot %s: %v", id, err)
	}
	if meta.Branch != "" {
		if err := m.checkBranch(ctx, meta.Branch); err != nil {
			return c, meta, err
		}
	}
	if meta.Exclude != sha256Hex(exclude) {
		return c, meta, errorf(CodeInvalidRequest, "the ignore rules sent don't match snapshot %s", id)
	}
	return c, meta, nil
}

func (m *mirror) checkBranch(ctx context.Context, branch string) error {
	invalid := errorf(CodeInvalidRequest, "%q isn't a valid branch name", clipMessage(branch))
	if strings.HasPrefix(branch, "-") {
		return invalid
	}
	// --branch expands @{-N}, so the output must equal the input.
	out, err := m.git.line(ctx, "check-ref-format", "--branch", branch)
	if exitCode(err) > 0 {
		return invalid
	}
	if err != nil {
		return err
	}
	if out != branch {
		return invalid
	}
	return nil
}

type captureResult struct {
	name string
	id   string
	// made reports that this request created the capture rather than
	// reusing one.
	made bool
}

// timedName names a captured snapshot or a kept ref: the UTC time and the
// first 8 characters of id.
func timedName(now time.Time, id string) string {
	return now.UTC().Format(captureTimeLayout) + "-" + id[:8]
}

// capture returns a captured snapshot of tree on parents. It reuses the
// newest captured snapshot when that has the same tree and parents, so that
// a retried request doesn't capture the same state twice.
func (m *mirror) capture(ctx context.Context, tree string, parents []string, now time.Time) (captureResult, error) {
	newest, err := m.findCapture(ctx, "")
	if err != nil {
		return captureResult{}, err
	}
	if newest.id != "" {
		c, err := readCommit(ctx, m.git, newest.id)
		if err != nil {
			return captureResult{}, err
		}
		if c.tree == tree && slices.Equal(c.parents, parents) {
			return newest, nil
		}
	}
	args := []string{"commit-tree", "--no-gpg-sign", tree}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	args = append(args, "-m", "tau capture")
	id, err := m.git.with(identityEnv...).line(ctx, args...)
	if err != nil {
		return captureResult{}, err
	}
	if !validObjectID(id) {
		return captureResult{}, fmt.Errorf("git commit-tree: unexpected output %q", id)
	}
	c := captureResult{name: timedName(now, id), id: id, made: true}
	if _, err := m.git.run(ctx, "update-ref", capturedPrefix+c.name, id); err != nil {
		return captureResult{}, err
	}
	return c, nil
}

// dropOldCaptures deletes all but the newest keepCaptured captured
// snapshots and returns the names it deleted. It never deletes keep, the
// capture of the current request, however its name sorts: a clock can jump
// backwards.
func (m *mirror) dropOldCaptures(ctx context.Context, keep string) ([]string, error) {
	names, err := m.capturedNames(ctx)
	if err != nil {
		return nil, err
	}
	excess := len(names) - keepCaptured
	var dropped []string
	for _, name := range names {
		if len(dropped) >= excess {
			break
		}
		if name != keep {
			dropped = append(dropped, name)
		}
	}
	refs := make([]string, 0, len(dropped))
	for _, name := range dropped {
		refs = append(refs, capturedPrefix+name)
	}
	if err := deleteRefs(ctx, m.git, refs); err != nil {
		return nil, err
	}
	return dropped, nil
}

// capturedNames returns the names of the captured snapshots, oldest first.
// Refs whose names sync wouldn't create are left out and left alone.
func (m *mirror) capturedNames(ctx context.Context) ([]string, error) {
	refs, err := listRefs(ctx, m.git, capturedPrefix)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ref := range refs {
		if name := strings.TrimPrefix(ref, capturedPrefix); capturePattern.MatchString(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// findCapture returns the captured snapshot called name, or the newest when
// name is empty. With no captured snapshots and an empty name, it returns
// none.
func (m *mirror) findCapture(ctx context.Context, name string) (captureResult, error) {
	names, err := m.capturedNames(ctx)
	if err != nil {
		return captureResult{}, err
	}
	switch {
	case name == "" && len(names) == 0:
		return captureResult{}, nil
	case name == "":
		name = names[len(names)-1]
	case !slices.Contains(names, name):
		kept := "none"
		if len(names) > 0 {
			kept = strings.Join(names, ", ")
		}
		return captureResult{}, errorf(CodeInvalidRequest,
			"%s has no captured snapshot %s; the captured snapshots it keeps are: %s", m.dir, name, kept)
	}
	id, err := resolveCommit(ctx, m.git, capturedPrefix+name)
	if err != nil {
		return captureResult{}, err
	}
	if id == "" {
		return captureResult{}, errorf(CodeFailed, "captured snapshot %s in %s isn't a commit", name, m.dir)
	}
	return captureResult{name: name, id: id}, nil
}

// writeStateExclude installs the origin's ignore rules where sync's own git
// reads them.
func (m *mirror) writeStateExclude(text string) error {
	info := filepath.Join(m.repo, "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", info, err)
	}
	if err := os.WriteFile(filepath.Join(info, "exclude"), []byte(text), 0o644); err != nil {
		return fmt.Errorf("write ignore rules for %s: %w", m.dir, err)
	}
	return nil
}

// copyFile replaces dst with a copy of src, or removes dst when src doesn't
// exist.
func copyFile(src, dst string) (err error) {
	if err := removeIfExists(dst); err != nil {
		return err
	}
	in, err := os.Open(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", src, closeErr))
		}
	}()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer func() {
		if closeErr := out.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", dst, closeErr))
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("copy %s: %w", src, err)
	}
	return nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
