package nodesync

import (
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
// A mirror is a git repository that Server created in a target directory.
// Its trusted state lives outside it, under StateDir, because programs
// confined to the mirror can change anything inside it.
type Server struct {
	// StateDir holds the state of every mirror. It must be absolute and is
	// created with mode 0700.
	StateDir string
	// InUse returns an error naming what on this machine is using dir.
	// It is required.
	InUse func(ctx context.Context, dir string) error
	// Grant records that programs confined to project may read roots.
	// It is required.
	Grant func(ctx context.Context, project string, roots []string) error

	now func() time.Time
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

// lockPath sits beside the state directory rather than inside it, because
// a push takes the lock before it knows whether dir becomes a mirror.
func (s *Server) lockPath(dir string) string {
	return s.statePath(dir) + ".lock"
}

// lock holds the locks of dirs, taken in a fixed order, until release.
func (s *Server) lock(ctx context.Context, dirs ...string) (release func() error, err error) {
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	paths := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		paths = append(paths, s.lockPath(dir))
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
		r, err := acquireLock(ctx, path)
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
	if home, err := os.UserHomeDir(); err == nil && home != "" && within(dir, filepath.Clean(home)) {
		return errorf(CodeInvalidRequest, "target directory %s is the home directory or contains it", dir)
	}
	return nil
}

func (s *Server) push(ctx context.Context, p *peer, req request) (err error) {
	if err := validateTargetDir(req.Dir); err != nil {
		return err
	}
	if !validObjectID(req.Snapshot) {
		return errorf(CodeInvalidRequest, "snapshot %q isn't an object ID", clipMessage(req.Snapshot))
	}
	if len(req.Exclude) > maxExcludeBytes {
		return errorf(CodeInvalidRequest, "the ignore rules exceed %d bytes", maxExcludeBytes)
	}
	release, err := s.lock(ctx, req.Dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	if err := s.InUse(ctx, req.Dir); err != nil {
		return &Error{Code: CodeInUse, Message: err.Error()}
	}
	m, err := s.prepareMirror(ctx, req.Dir)
	if err != nil {
		return err
	}
	if _, err := m.git.run(ctx, "gc", "--auto", "--quiet"); err != nil {
		return err
	}
	st, err := m.readRefs(ctx)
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
		if err := m.git.feed(ctx, newChunkReader(p.r), "index-pack", "--stdin", "--fix-thin"); err != nil {
			return fmt.Errorf("receive snapshot %s: %w", req.Snapshot, err)
		}
	}
	snap, meta, err := m.checkSnapshot(ctx, req.Snapshot, req.Exclude)
	if err != nil {
		return err
	}
	if err := m.readWorkTree(ctx, &st, req.Snapshot); err != nil {
		return err
	}
	if st.clean && st.applied == req.Snapshot {
		return p.send(response{Result: &result{Unchanged: true}})
	}

	var res result
	if !st.clean && st.current != emptyTreeID {
		c, err := m.capture(ctx, st, s.clock())
		if err != nil {
			return err
		}
		res.Captured, res.Dropped = c.name, c.dropped
	}
	// The exclude rules change only after the capture, so that the capture
	// used the rules the previous push installed.
	if err := m.writeExclude(req.Exclude); err != nil {
		return err
	}
	if _, err := m.indexGit().run(ctx, "read-tree", "--reset", "-u", req.Snapshot); err != nil {
		return err
	}
	if err := m.pointHead(ctx, meta.Branch, snap.parents[0]); err != nil {
		return err
	}
	tree, err := m.workTree(ctx, meta.Include)
	if err != nil {
		return err
	}
	if tree != snap.tree {
		return errorf(CodeFailed, "%s doesn't match the snapshot after applying it", req.Dir)
	}
	// refs/tau/applied moves last, so that an interrupted push leaves a
	// mirror the next push sees as changed.
	if _, err := m.git.run(ctx, "update-ref", appliedRef, req.Snapshot); err != nil {
		return err
	}
	return p.send(response{Result: &res})
}

func (s *Server) fetch(ctx context.Context, p *peer, req request) (err error) {
	if err := validateTargetDir(req.Dir); err != nil {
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
	release, err := s.lock(ctx, req.Dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	m, err := s.openMirror(req.Dir)
	if err != nil {
		return err
	}
	st, err := m.readState(ctx)
	if err != nil {
		return err
	}
	newest, err := m.newestCapture(ctx)
	if err != nil {
		return err
	}
	if !st.clean && st.current != emptyTreeID {
		var reuse bool
		if newest.id != "" {
			c, err := readCommit(ctx, m.git, newest.id)
			if err != nil {
				return err
			}
			reuse = c.tree == st.current && slices.Equal(c.parents, st.captureParents())
		}
		if !reuse {
			if newest, err = m.capture(ctx, st, s.clock()); err != nil {
				return err
			}
		}
	}
	if newest.id == "" {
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
	if err := p.send(response{Snapshot: newest.id, Name: newest.name}); err != nil {
		return err
	}
	_, err = sendPack(ctx, m.git, p.w, newest.id, bases)
	return err
}

func (s *Server) grant(ctx context.Context, p *peer, req request) (err error) {
	if err := validateTargetDir(req.Dir); err != nil {
		return err
	}
	if len(req.Roots) >= maxRoots {
		return errorf(CodeInvalidRequest, "a grant lists at most %d extra roots", maxRoots-1)
	}
	for _, root := range req.Roots {
		if err := validateTargetDir(root); err != nil {
			return err
		}
	}
	dirs := slices.Concat([]string{req.Dir}, req.Roots)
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
	if err := s.Grant(ctx, req.Dir, append([]string{}, req.Roots...)); err != nil {
		return errorf(CodeFailed, "grant %s access to its extra roots: %v", req.Dir, err)
	}
	return p.send(response{Result: &result{}})
}

// mirror is a target directory and its state.
type mirror struct {
	dir   string
	state string
	git   *gitRunner
}

func (s *Server) newMirror(dir string) *mirror {
	// GIT_DIR and GIT_WORK_TREE override what the mirror's own files say,
	// so that core.worktree or a .git file can't point git elsewhere.
	g := isolatedGit(dir).with("GIT_DIR="+filepath.Join(dir, ".git"), "GIT_WORK_TREE="+dir)
	return &mirror{dir: dir, state: s.statePath(dir), git: g}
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
	if err := m.claim(); err != nil {
		return nil, err
	}
	return m, nil
}

// prepareMirror returns the mirror at dir for a push, creating it when dir
// is missing or empty. It never adopts a directory with files in it.
func (s *Server) prepareMirror(ctx context.Context, dir string) (*mirror, error) {
	m := s.newMirror(dir)
	_, err := os.Lstat(m.state)
	switch {
	case err == nil:
		if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
			if err := m.init(ctx); err != nil {
				return nil, err
			}
		}
		if err := m.claim(); err != nil {
			return nil, err
		}
		return m, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("check mirror state: %w", err)
	}
	empty, err := emptyOrMissing(dir)
	if err != nil {
		return nil, err
	}
	if !empty {
		return nil, errorf(CodeNotAMirror,
			"%s already exists and isn't empty; Tau syncs only into a new or empty directory", dir)
	}
	if err := m.init(ctx); err != nil {
		return nil, err
	}
	if err := os.Mkdir(m.state, 0o700); err != nil {
		return nil, fmt.Errorf("create mirror state: %w", err)
	}
	if err := os.WriteFile(filepath.Join(m.state, "dir"), []byte(dir+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("write mirror state: %w", err)
	}
	if err := m.claim(); err != nil {
		return nil, err
	}
	return m, nil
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

func (m *mirror) init(ctx context.Context) (err error) {
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", m.dir, err)
	}
	if _, err := isolatedGit(m.dir).run(ctx, "init", "-q"); err != nil {
		return err
	}
	root, err := os.OpenRoot(m.dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", m.dir, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", m.dir, closeErr))
		}
	}()
	// The sandbox protects .git/hooks only when it exists.
	if err := root.MkdirAll(filepath.Join(".git", "hooks"), 0o755); err != nil {
		return fmt.Errorf("create hooks directory in %s: %w", m.dir, err)
	}
	return nil
}

// claim checks the mirror's directories and replaces its configuration. It
// runs before any git command in an existing mirror.
func (m *mirror) claim() error {
	if err := m.checkDirs(); err != nil {
		return err
	}
	return m.writeConfig()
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
func (m *mirror) writeConfig() error {
	name := filepath.Join(".git", "config")
	return m.inRoot(func(root *os.Root) error {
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
	})
}

// rewriteConfig writes mirrorConfig into the existing regular file name,
// unless it already holds exactly that.
func (m *mirror) rewriteConfig(root *os.Root, name string) (err error) {
	current, err := m.readConfig(root, name)
	if err != nil || current == mirrorConfig {
		return err
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_TRUNC, 0)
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
	f, err := root.Open(name)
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

// checkDirs refuses a mirror whose directory or .git isn't a real
// directory.
func (m *mirror) checkDirs() error {
	for _, path := range []string{m.dir, filepath.Join(m.dir, ".git")} {
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("check mirror: %w", err)
		}
		if !info.IsDir() {
			return errorf(CodeNotAMirror, "%s must be a directory, not a symlink or file", path)
		}
	}
	return nil
}

func (m *mirror) indexGit() *gitRunner {
	return m.git.with("GIT_INDEX_FILE=" + filepath.Join(m.state, "index"))
}

// mirrorState is what a mirror holds before a push or fetch changes it.
type mirrorState struct {
	applied       string
	appliedCommit commitInfo
	appliedMeta   snapshotMeta
	current       string
	head          string
	branch        string
	clean         bool
}

// bases lists the commits the mirror has that may serve as a pack base.
func (st mirrorState) bases() []string {
	have := []string{}
	if st.applied != "" {
		have = append(have, st.applied)
	}
	if st.head != "" && st.head != st.applied {
		have = append(have, st.head)
	}
	return have
}

// captureParents keeps the last applied snapshot and, when the target
// committed on top of what sync set, the target's own commits reachable.
func (st mirrorState) captureParents() []string {
	var parents []string
	if st.applied != "" {
		parents = append(parents, st.applied)
	}
	if st.head != "" && st.head != st.applied && (st.applied == "" || st.head != st.appliedCommit.parents[0]) {
		parents = append(parents, st.head)
	}
	return parents
}

// readState reads the mirror's refs and records its working tree.
func (m *mirror) readState(ctx context.Context) (mirrorState, error) {
	st, err := m.readRefs(ctx)
	if err != nil {
		return st, err
	}
	err = m.readWorkTree(ctx, &st, "")
	return st, err
}

// readRefs reads the applied snapshot, HEAD, and the branch, leaving
// current and clean unset.
func (m *mirror) readRefs(ctx context.Context) (mirrorState, error) {
	var st mirrorState
	applied, err := resolveCommit(ctx, m.git, appliedRef)
	if err != nil {
		return st, err
	}
	if applied != "" {
		c, err := readCommit(ctx, m.git, applied)
		if err != nil {
			return st, err
		}
		// A damaged refs/tau/applied counts as missing: the mirror is then
		// changed, and the next push captures and replaces it.
		if meta, err := parseSnapshotMessage(c.message); err == nil && len(c.parents) == 1 {
			st.applied, st.appliedCommit, st.appliedMeta = applied, c, meta
		}
	}
	if st.head, err = resolveCommit(ctx, m.git, "HEAD"); err != nil {
		return st, err
	}
	if st.branch, err = currentBranch(ctx, m.git); err != nil {
		return st, err
	}
	return st, nil
}

// readWorkTree records the working tree in the sync index and sets
// st.current and st.clean. When incoming names a snapshot other than the
// applied one, the index also records what on disk applying incoming would
// replace, so that the mirror counts as changed and a capture keeps it.
func (m *mirror) readWorkTree(ctx context.Context, st *mirrorState, incoming string) error {
	if err := m.stageWorkTree(ctx, st.appliedMeta.Include); err != nil {
		return err
	}
	if incoming != "" && incoming != st.applied {
		paths, err := m.collisions(ctx, incoming)
		if err != nil {
			return err
		}
		if err := addForced(ctx, m.indexGit(), paths); err != nil {
			return err
		}
	}
	tree, err := m.writeTree(ctx)
	if err != nil {
		return err
	}
	st.current = tree
	st.clean = st.applied != "" &&
		st.current == st.appliedCommit.tree &&
		st.head == st.appliedCommit.parents[0] &&
		st.branch == st.appliedMeta.Branch
	return nil
}

// workTree records the working tree, untracked files git doesn't ignore,
// and the included paths in the sync index, and returns their tree.
func (m *mirror) workTree(ctx context.Context, includes []string) (string, error) {
	if err := m.stageWorkTree(ctx, includes); err != nil {
		return "", err
	}
	return m.writeTree(ctx)
}

func (m *mirror) stageWorkTree(ctx context.Context, includes []string) error {
	g := m.indexGit()
	if _, err := g.run(ctx, "add", "-A", "--", "."); err != nil {
		return err
	}
	present, err := m.existing(includes)
	if err != nil {
		return err
	}
	return addForced(ctx, g, present)
}

func (m *mirror) writeTree(ctx context.Context) (string, error) {
	tree, err := m.indexGit().line(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	if !validObjectID(tree) {
		return "", fmt.Errorf("git write-tree: unexpected output %q", tree)
	}
	return tree, nil
}

// collisions returns what is on disk in the mirror, untracked by the sync
// index, that applying snapshot would replace: anything at the path of one
// of its files, and anything but a directory at the path of one of its
// directories.
func (m *mirror) collisions(ctx context.Context, snapshot string) ([]string, error) {
	g := m.indexGit()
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

func (m *mirror) existing(paths []string) (_ []string, err error) {
	if len(paths) == 0 {
		return nil, nil
	}
	root, err := os.OpenRoot(m.dir)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", m.dir, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", m.dir, closeErr))
		}
	}()
	return existingPaths(paths, func(p string) error {
		_, err := root.Lstat(p)
		return err
	})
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
	name    string
	id      string
	dropped []string
}

// capture commits st.current as a captured snapshot, then deletes all but
// the newest keepCaptured captured snapshots.
func (m *mirror) capture(ctx context.Context, st mirrorState, now time.Time) (captureResult, error) {
	args := []string{"commit-tree", "--no-gpg-sign", st.current}
	for _, parent := range st.captureParents() {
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
	c := captureResult{name: now.UTC().Format(captureTimeLayout) + "-" + id[:8], id: id}
	if _, err := m.git.run(ctx, "update-ref", capturedPrefix+c.name, id); err != nil {
		return captureResult{}, err
	}
	names, err := m.capturedNames(ctx)
	if err != nil {
		return captureResult{}, err
	}
	if len(names) > keepCaptured {
		c.dropped = slices.Clone(names[:len(names)-keepCaptured])
		refs := make([]string, 0, len(c.dropped))
		for _, name := range c.dropped {
			refs = append(refs, capturedPrefix+name)
		}
		if err := deleteRefs(ctx, m.git, refs); err != nil {
			return captureResult{}, err
		}
	}
	return c, nil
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

func (m *mirror) newestCapture(ctx context.Context) (captureResult, error) {
	names, err := m.capturedNames(ctx)
	if err != nil || len(names) == 0 {
		return captureResult{}, err
	}
	name := names[len(names)-1]
	id, err := resolveCommit(ctx, m.git, capturedPrefix+name)
	if err != nil {
		return captureResult{}, err
	}
	if id == "" {
		return captureResult{}, errorf(CodeFailed, "captured snapshot %s in %s isn't a commit", name, m.dir)
	}
	return captureResult{name: name, id: id}, nil
}

// writeExclude installs the origin's ignore rules as .git/info/exclude,
// writing only through a root opened on the mirror.
func (m *mirror) writeExclude(text string) (err error) {
	root, err := os.OpenRoot(m.dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", m.dir, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", m.dir, closeErr))
		}
	}()
	info := filepath.Join(".git", "info")
	if err := root.MkdirAll(info, 0o755); err != nil {
		return fmt.Errorf("create %s in %s: %w", info, m.dir, err)
	}
	if err := root.WriteFile(filepath.Join(info, "exclude"), []byte(text), 0o644); err != nil {
		return fmt.Errorf("write ignore rules in %s: %w", m.dir, err)
	}
	return nil
}

// pointHead points HEAD at commit, on branch when it isn't empty and
// detached otherwise, resets the default index to it without touching the
// working tree, and deletes every other branch.
func (m *mirror) pointHead(ctx context.Context, branch, commit string) error {
	var keep string
	if branch != "" {
		keep = "refs/heads/" + branch
		if _, err := m.git.run(ctx, "symbolic-ref", "HEAD", keep); err != nil {
			return err
		}
	} else if _, err := m.git.run(ctx, "update-ref", "--no-deref", "HEAD", commit); err != nil {
		return err
	}
	if _, err := m.git.run(ctx, "reset", "-q", "--mixed", commit, "--"); err != nil {
		return err
	}
	refs, err := listRefs(ctx, m.git, "refs/heads/")
	if err != nil {
		return err
	}
	return deleteRefs(ctx, m.git, slices.DeleteFunc(refs, func(ref string) bool { return ref == keep }))
}
