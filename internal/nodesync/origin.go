package nodesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	maxRoots        = 16
	maxIncludes     = 256
	maxPathBytes    = 4096
	maxExcludeBytes = 256 << 10
	maxHaves        = 16
	// maxLayoutBytes bounds a .git, commondir, or HEAD file, which holds one
	// path or ref.
	maxLayoutBytes         = maxPathBytes + 64
	maxWorktreeConfigBytes = 64 << 10
	privateGitDirPrefix    = "gitdir-"

	appliedRef       = "refs/tau/applied"
	capturedPrefix   = "refs/tau/captured/"
	sentRefPrefix    = "refs/tau/sent/"
	fetchedRefPrefix = "refs/tau/fetched/"
)

var (
	nodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	// maxFetchBytes is a variable so that tests can lower it.
	maxFetchBytes int64 = 2 << 30
	// stagingArgs keep git add from rewriting line endings, so that a
	// snapshot holds the bytes in the working tree, and make git write the
	// temporary index whole rather than as a split index, which would add a
	// shared index file to the git directory. Attributes in the tree still
	// apply.
	stagingArgs = []string{
		"-c", "core.autocrlf=false", "-c", "core.safecrlf=false", "-c", "core.splitIndex=false",
	}
	// worktreeConfigKeys are the settings sync accepts in a config.worktree.
	// They describe the checkout, which sync checks on its own, rather than
	// change what git does.
	worktreeConfigKeys = []string{
		"core.sparsecheckout", "core.sparsecheckoutcone", "index.sparse", "core.bare", "core.worktree",
	}
)

// Root is one directory to sync: a project or another checkout it builds
// against.
type Root struct {
	Dir     string   // on the origin: the top of a git work tree
	Target  string   // on the target
	Include []string // ignored paths to send, relative to Dir
}

// Origin says where this machine keeps snapshots and what it calls the target.
type Origin struct {
	// StoreDir holds a private bare repository for each synced directory.
	// It is created with mode 0700 when missing.
	StoreDir string
	// Node names the target. It must match ^[a-z0-9][a-z0-9._-]{0,62}$ and
	// be usable in a git ref name.
	Node string
}

// RootReport describes what a push or fetch did for one root.
type RootReport struct {
	Dir    string
	Target string
	// Snapshot is the commit pushed, or the captured commit fetched.
	Snapshot string
	// Files counts the paths a push changed relative to what the target
	// already had, or every file on a first push. It is zero when
	// Unchanged and for a fetch.
	Files int
	// Bytes counts the pack data sent by a push or received by a fetch.
	Bytes int64
	// Unchanged reports that the target already matched the snapshot.
	Unchanged bool
	// Captured names the snapshot of the target's own changes that a push
	// committed before overwriting them, or that a fetch brought back.
	Captured string
	// Kept names the commit of the target's own that a push found and kept
	// under refs/tau/kept/ on the target.
	Kept string
	// Dropped names the captured snapshots the target deleted to keep only
	// the newest few.
	Dropped []string
	// Fetched is the ref a fetch created in the origin repository, or ""
	// when there was nothing to fetch.
	Fetched string
}

// Push makes each root's target directory equal to its working tree.
// roots[0] is the project; the rest are its extra roots.
//
// Push validates every root and builds every snapshot before it sends
// anything, then pushes the roots in order and stops at the first error,
// returning the reports of the roots that finished. After all roots succeed
// it asks the target to let programs confined to the project read the extra
// roots. A blocked read or write on conn can't be interrupted; the caller
// closes conn to abandon a push.
func Push(ctx context.Context, conn io.ReadWriter, origin Origin, roots []Root) ([]RootReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateOrigin(ctx, origin); err != nil {
		return nil, err
	}
	if err := validateRoots(roots); err != nil {
		return nil, err
	}
	prepared := make([]preparedRoot, 0, len(roots))
	for _, root := range roots {
		prep, err := prepareRoot(ctx, origin, root)
		if err != nil {
			return nil, fmt.Errorf("push %s: %w", root.Dir, err)
		}
		prepared = append(prepared, prep)
	}
	p, err := dial(conn)
	if err != nil {
		return nil, err
	}
	reports := make([]RootReport, 0, len(roots))
	for _, prep := range prepared {
		report, err := pushRoot(ctx, p, origin, prep)
		if err != nil {
			return reports, fmt.Errorf("push %s: %w", prep.root.Dir, err)
		}
		reports = append(reports, report)
	}
	extra := make([]string, 0, len(roots)-1)
	for _, root := range roots[1:] {
		extra = append(extra, root.Target)
	}
	if err := p.send(request{Op: opGrant, Dir: roots[0].Target, Roots: extra}); err != nil {
		return reports, err
	}
	if _, err := p.receiveResult(); err != nil {
		return reports, fmt.Errorf("grant access from %s: %w", roots[0].Target, err)
	}
	return reports, nil
}

// Fetch brings a captured snapshot of root from the target into the origin
// repository as a ref: the newest when capture is empty, or the one capture
// names.
//
// The ref is refs/tau/<node>/<name>. The target first captures its current
// state when it differs from the last push. Fetch never changes the origin's
// working tree, index, branches, or HEAD. When the target has nothing to
// fetch, the report's Fetched is empty and the error is nil.
func Fetch(ctx context.Context, conn io.ReadWriter, origin Origin, root Root, capture string) (report RootReport, err error) {
	report = RootReport{Dir: root.Dir, Target: root.Target}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := validateOrigin(ctx, origin); err != nil {
		return report, err
	}
	if err := validateRoots([]Root{root}); err != nil {
		return report, err
	}
	if capture != "" && !capturePattern.MatchString(capture) {
		return report, errorf(CodeInvalidRequest, "%q isn't the name of a captured snapshot", clipMessage(capture))
	}
	proj, err := openProject(ctx, origin.StoreDir, root.Dir)
	if err != nil {
		return report, err
	}
	defer func() {
		if closeErr := proj.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	st, err := openStore(ctx, origin.StoreDir, proj)
	if err != nil {
		return report, err
	}
	haves, err := st.fetchBases(ctx, origin.Node, proj.head)
	if err != nil {
		return report, err
	}

	p, err := dial(conn)
	if err != nil {
		return report, err
	}
	if err := p.send(request{Op: opFetch, Dir: root.Target, Name: capture, Have: haves}); err != nil {
		return report, err
	}
	reply, err := p.receiveResponse()
	if err != nil {
		return report, err
	}
	if err := checkNames(reply.Dropped); err != nil {
		return report, err
	}
	report.Dropped = reply.Dropped
	if reply.None && reply.Snapshot == "" && reply.Result == nil {
		return report, nil
	}
	if reply.None || reply.Result != nil || len(reply.Have) > 0 ||
		!validObjectID(reply.Snapshot) || !capturePattern.MatchString(reply.Name) ||
		(capture != "" && reply.Name != capture) {
		return report, errorf(CodeFailed, "the target sent an invalid fetch reply")
	}
	dest := "refs/tau/" + origin.Node + "/" + reply.Name
	ok, err := validRefName(ctx, dest)
	if err != nil {
		return report, err
	}
	if !ok {
		return report, errorf(CodeInvalidRequest, "node name %q can't be part of the git ref %s", origin.Node, dest)
	}

	in := &limitedReader{r: newChunkReader(p.r), max: maxFetchBytes}
	err = st.git.feed(ctx, in, "index-pack", "--stdin", "--fix-thin", "--strict")
	report.Bytes = in.n
	if err != nil {
		return report, fmt.Errorf("receive snapshot from %s: %w", root.Target, err)
	}
	kind, err := st.git.line(ctx, "cat-file", "-t", reply.Snapshot)
	if err != nil {
		return report, err
	}
	if kind != "commit" {
		return report, errorf(CodeFailed, "the target's snapshot %s isn't a commit", reply.Snapshot)
	}
	if _, err := st.git.run(ctx, "update-ref", fetchedRefPrefix+origin.Node, reply.Snapshot); err != nil {
		return report, err
	}
	if err := checkFetchDest(proj.commonDir, origin.Node); err != nil {
		return report, err
	}
	// The fetch updates no ref: a fetch into dest would follow dest when
	// it is a symbolic ref and move whatever it points at.
	_, err = proj.git.withArgs("-c", "fetch.writeCommitGraph=false").run(ctx, "fetch", "-q", "--no-tags",
		"--no-write-fetch-head", "--no-recurse-submodules", "--no-auto-maintenance", st.path,
		fetchedRefPrefix+origin.Node)
	if err != nil {
		return report, err
	}
	if _, err := proj.git.run(ctx, "update-ref", "--no-deref", dest, reply.Snapshot); err != nil {
		return report, err
	}
	report.Snapshot, report.Captured, report.Fetched = reply.Snapshot, reply.Name, dest
	return report, nil
}

// checkFetchDest refuses a refs/tau or refs/tau/<node> directory in the
// common directory that is a symlink, through which git would write the
// fetched ref somewhere else.
func checkFetchDest(commonDir, node string) error {
	for _, p := range []string{filepath.Join(commonDir, "refs", "tau"), filepath.Join(commonDir, "refs", "tau", node)} {
		info, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			return nil
		case err != nil:
			return fmt.Errorf("check %s: %w", p, err)
		case info.Mode()&fs.ModeSymlink != 0:
			return errorf(CodeUnsupportedProject, "%s is a symlink; sync won't write the fetched ref through it", p)
		}
	}
	return nil
}

func validateOrigin(ctx context.Context, origin Origin) error {
	if !cleanAbs(origin.StoreDir) {
		return errorf(CodeInvalidRequest, "store directory %q must be an absolute, clean path", origin.StoreDir)
	}
	if !nodePattern.MatchString(origin.Node) {
		return errorf(CodeInvalidRequest, "node name %q must match %s", clipMessage(origin.Node), nodePattern)
	}
	ok, err := validRefName(ctx, fetchedRefPrefix+origin.Node)
	if err != nil {
		return err
	}
	if !ok {
		return errorf(CodeInvalidRequest, "node name %q can't be part of a git ref name", origin.Node)
	}
	return nil
}

func validRefName(ctx context.Context, ref string) (bool, error) {
	_, err := isolatedGit("").run(ctx, "check-ref-format", ref)
	if exitCode(err) > 0 {
		return false, nil
	}
	return err == nil, err
}

func validateRoots(roots []Root) error {
	if len(roots) == 0 || len(roots) > maxRoots {
		return errorf(CodeInvalidRequest, "sync takes 1 to %d roots, not %d", maxRoots, len(roots))
	}
	for i, root := range roots {
		if !cleanAbs(root.Dir) {
			return errorf(CodeInvalidRequest, "directory %q must be an absolute, clean path", clipMessage(root.Dir))
		}
		if !cleanAbs(root.Target) {
			return errorf(CodeInvalidRequest, "target directory %q must be an absolute, clean path", clipMessage(root.Target))
		}
		for _, other := range roots[:i] {
			if overlaps(root.Dir, other.Dir) {
				return errorf(CodeInvalidRequest, "directories %s and %s overlap", other.Dir, root.Dir)
			}
			if overlaps(root.Target, other.Target) {
				return errorf(CodeInvalidRequest, "target directories %s and %s overlap", other.Target, root.Target)
			}
		}
		if _, err := cleanIncludes(root.Include); err != nil {
			return err
		}
	}
	return nil
}

func cleanAbs(p string) bool {
	return p != "" && len(p) <= maxPathBytes && utf8.ValidString(p) && !strings.ContainsAny(p, "\x00\n") &&
		filepath.IsAbs(p) && filepath.Clean(p) == p
}

func overlaps(a, b string) bool {
	return within(a, b) || within(b, a)
}

// within reports whether path is parent or inside it.
func within(parent, path string) bool {
	if parent == path {
		return true
	}
	rel, err := filepath.Rel(parent, path)
	return err == nil && filepath.IsLocal(rel)
}

// cleanIncludes returns paths cleaned, validated, sorted, and deduplicated.
func cleanIncludes(paths []string) ([]string, error) {
	if len(paths) > maxIncludes {
		return nil, errorf(CodeInvalidRequest, "at most %d included paths are supported", maxIncludes)
	}
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" || filepath.IsAbs(p) {
			return nil, errorf(CodeInvalidRequest, "included path %q must be relative to the project", clipMessage(p))
		}
		c := filepath.Clean(p)
		if err := validateInclude(c); err != nil {
			return nil, err
		}
		cleaned = append(cleaned, c)
	}
	slices.Sort(cleaned)
	return slices.Compact(cleaned), nil
}

// preparedRoot is a root whose snapshot is built and ready to send.
type preparedRoot struct {
	root Root
	st   *store
	snap snapshot
}

func prepareRoot(ctx context.Context, origin Origin, root Root) (_ preparedRoot, err error) {
	includes, err := cleanIncludes(root.Include)
	if err != nil {
		return preparedRoot{}, err
	}
	proj, err := openProject(ctx, origin.StoreDir, root.Dir)
	if err != nil {
		return preparedRoot{}, err
	}
	defer func() {
		if closeErr := proj.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	st, err := openStore(ctx, origin.StoreDir, proj)
	if err != nil {
		return preparedRoot{}, err
	}
	snap, err := st.buildSnapshot(ctx, proj, includes)
	if err != nil {
		return preparedRoot{}, err
	}
	return preparedRoot{root: root, st: st, snap: snap}, nil
}

func pushRoot(ctx context.Context, p *peer, origin Origin, prep preparedRoot) (RootReport, error) {
	st, snap := prep.st, prep.snap
	report := RootReport{Dir: prep.root.Dir, Target: prep.root.Target, Snapshot: snap.id}
	if err := p.send(request{Op: opPush, Dir: prep.root.Target, Snapshot: snap.id, Exclude: snap.exclude}); err != nil {
		return report, err
	}
	reply, err := p.receiveResponse()
	if err != nil {
		return report, err
	}
	if reply.Result != nil || reply.Snapshot != "" || reply.None {
		return report, errorf(CodeIncompatible, "the target sent an unexpected reply")
	}
	bases, err := st.commonBases(ctx, reply.Have)
	if err != nil {
		return report, err
	}
	if reply.Need {
		report.Bytes, err = sendPack(ctx, st.git, p.w, snap.id, bases)
		if err != nil {
			return report, err
		}
	}
	res, err := p.receiveResult()
	if err != nil {
		return report, err
	}
	if err := checkNames(res.Dropped, res.Captured, res.Kept); err != nil {
		return report, err
	}
	report.Unchanged, report.Captured, report.Kept, report.Dropped = res.Unchanged, res.Captured, res.Kept, res.Dropped
	if !res.Unchanged {
		if report.Files, err = countFiles(ctx, st.git, snap.id, bases); err != nil {
			return report, err
		}
	}
	if _, err := st.git.run(ctx, "update-ref", sentRefPrefix+origin.Node, snap.id); err != nil {
		return report, err
	}
	return report, nil
}

// project is a git work tree on the origin that passed the checks sync
// needs. Its git runs with the git directories pinned, the git directory
// being a private one; see privateGitDir. close removes that directory.
type project struct {
	dir        string
	commonDir  string
	privateDir string
	git        *gitRunner
	objects    string
	index      string
	head       string
	branch     string
}

// openProject checks the project at dir and creates its private git
// directory under storeDir. The caller must close the project.
func openProject(ctx context.Context, storeDir, dir string) (_ *project, err error) {
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errorf(CodeUnsupportedProject, "%s doesn't exist", dir)
	case err != nil:
		return nil, fmt.Errorf("check project %s: %w", dir, err)
	case !info.IsDir():
		return nil, errorf(CodeUnsupportedProject, "%s isn't a directory", dir)
	}
	l, err := findLayout(dir)
	if err != nil {
		return nil, err
	}
	gitRoot, err := os.OpenRoot(l.gitDir)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", l.gitDir, err)
	}
	defer func() {
		if closeErr := gitRoot.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", l.gitDir, closeErr))
		}
	}()
	private, err := privateGitDir(ctx, storeDir, l, gitRoot)
	if err != nil {
		return nil, err
	}
	p := &project{
		dir:        dir,
		commonDir:  l.commonDir,
		privateDir: private,
		objects:    filepath.Join(l.commonDir, "objects"),
		index:      filepath.Join(l.gitDir, "index"),
	}
	defer func() {
		if err == nil {
			return
		}
		if closeErr := p.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	// Git otherwise rediscovers the layout itself and follows a commondir
	// file, core.worktree, or a .git file that changed since findLayout.
	g := projectGit(dir).with("GIT_DIR="+private, "GIT_COMMON_DIR="+l.commonDir, "GIT_WORK_TREE="+dir)
	p.git = g
	out, err := g.line(ctx, "rev-parse", "--is-shallow-repository", "--show-object-format")
	if exitCode(err) > 0 {
		return nil, errorf(CodeUnsupportedProject, "git can't read the repository in %s: %v", l.gitDir, err)
	}
	if err != nil {
		return nil, err
	}
	fields := strings.Split(out, "\n")
	if len(fields) != 2 {
		return nil, fmt.Errorf("git rev-parse in %s: unexpected output %q", dir, out)
	}
	switch {
	case fields[0] == "true":
		return nil, errorf(CodeUnsupportedProject,
			"%s is a shallow clone, which sync doesn't support; run git fetch --unshallow there first", dir)
	case fields[1] != "sha1":
		return nil, errorf(CodeUnsupportedProject, "%s uses %s object IDs; sync supports only SHA-1 repositories", dir, fields[1])
	}
	sparse, err := g.line(ctx, "config", "--type=bool", "--get", "core.sparseCheckout")
	if err != nil && exitCode(err) != 1 {
		return nil, err
	}
	if sparse == "true" {
		return nil, sparseCheckoutError(dir)
	}
	if err := p.checkWorktreeConfig(ctx, gitRoot, filepath.Join(l.gitDir, "config.worktree")); err != nil {
		return nil, err
	}
	head, err := resolveCommit(ctx, g, "HEAD")
	if err != nil {
		return nil, err
	}
	if head == "" {
		return nil, errorf(CodeUnsupportedProject, "%s has no commits; commit once before syncing", dir)
	}
	branch, err := currentBranch(ctx, g)
	if err != nil {
		return nil, err
	}
	p.head, p.branch = head, branch
	return p, nil
}

// close removes the project's private git directory.
func (p *project) close() error {
	if err := os.RemoveAll(p.privateDir); err != nil {
		return fmt.Errorf("remove private git directory: %w", err)
	}
	return nil
}

func sparseCheckoutError(dir string) *Error {
	return errorf(CodeUnsupportedProject,
		"%s uses sparse checkout, which sync doesn't support; run git sparse-checkout disable there first", dir)
}

// privateGitDir creates the git directory that sync's git uses for the
// project with layout l, in a new directory under storeDir, and returns
// its path. Git reads config.worktree from the git directory it is given,
// and the sandbox can write the project's, so sync never hands git the
// project's git directory. The private one holds a copy of HEAD, a
// commondir file naming the project's common directory (git's ref code
// reads that file and ignores GIT_COMMON_DIR), and copies of the shared
// index files that a split index needs, which git looks for in its git
// directory. gitRoot is opened on l.gitDir.
func privateGitDir(ctx context.Context, storeDir string, l layout, gitRoot *os.Root) (_ string, err error) {
	head, err := readHead(ctx, gitRoot, filepath.Join(l.gitDir, "HEAD"))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		return "", fmt.Errorf("create store directory: %w", err)
	}
	dir, err := os.MkdirTemp(storeDir, privateGitDirPrefix)
	if err != nil {
		return "", fmt.Errorf("create private git directory: %w", err)
	}
	defer func() {
		if err == nil {
			return
		}
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove private git directory: %w", rmErr))
		}
	}()
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), head, 0o600); err != nil {
		return "", fmt.Errorf("write private HEAD: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte(l.commonDir+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write private commondir: %w", err)
	}
	entries, err := fs.ReadDir(gitRoot.FS(), ".")
	if err != nil {
		return "", fmt.Errorf("read %s: %w", l.gitDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "sharedindex.") || !entry.Type().IsRegular() {
			continue
		}
		if _, err := copyFileIfExists(filepath.Join(l.gitDir, name), filepath.Join(dir, name)); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// readHead returns the bytes of the HEAD file at display, which gitRoot
// holds as HEAD, when it holds an object ID or a symbolic ref to a branch,
// followed by a newline.
func readHead(ctx context.Context, gitRoot *os.Root, display string) ([]byte, error) {
	data, err := readRegularIn(gitRoot, "HEAD", display, maxLayoutBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errorf(CodeUnsupportedProject, "%s doesn't exist; sync needs a complete git repository", display)
	}
	if err != nil {
		return nil, err
	}
	line, ok := strings.CutSuffix(string(data), "\n")
	if ok && len(data) <= maxLayoutBytes && !strings.ContainsAny(line, "\x00\n") {
		if validObjectID(line) {
			return data, nil
		}
		if ref, isRef := strings.CutPrefix(line, "ref: "); isRef && strings.HasPrefix(ref, "refs/heads/") {
			valid, err := validRefName(ctx, ref)
			if err != nil {
				return nil, err
			}
			if valid {
				return data, nil
			}
		}
	}
	return nil, errorf(CodeUnsupportedProject,
		"%s holds %s, but sync supports only an object ID or ref: refs/heads/<branch>, followed by a newline",
		display, clipMessage(strconv.Quote(string(data))))
}

// checkWorktreeConfig refuses settings in the project's config.worktree at
// display, which gitRoot holds, when extensions.worktreeConfig makes git
// read it. Sync's git never reads that file, so a setting there that
// matters would otherwise be silently dropped. Git lists the settings from
// a copy read once, with no repository, so that what the file names can't
// reach the project.
func (p *project) checkWorktreeConfig(ctx context.Context, gitRoot *os.Root, display string) error {
	on, err := p.git.line(ctx, "config", "--local", "--type=bool", "--get", "extensions.worktreeConfig")
	switch {
	case exitCode(err) == 1:
		return nil
	case err != nil:
		return err
	case on != "true":
		return nil
	}
	data, err := readRegularIn(gitRoot, "config.worktree", display, maxWorktreeConfigBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(data) > maxWorktreeConfigBytes {
		return errorf(CodeUnsupportedProject, "%s is longer than %d bytes", display, maxWorktreeConfigBytes)
	}
	g := isolatedGit(filepath.Dir(p.privateDir)).with("GIT_DIR=" + filepath.Join(p.privateDir, "no-repository"))
	out, err := g.runInput(ctx, bytes.NewReader(data), "config", "--file", "-", "--list", "-z")
	if exitCode(err) > 0 {
		return errorf(CodeUnsupportedProject, "git can't read %s: %v", display, err)
	}
	if err != nil {
		return err
	}
	var keys []string
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		key, _, _ := bytes.Cut(entry, []byte{'\n'})
		keys = append(keys, string(key))
	}
	if slices.Contains(keys, "core.sparsecheckout") {
		sparse, err := g.lineInput(ctx, bytes.NewReader(data),
			"config", "--file", "-", "--type=bool", "--get", "core.sparseCheckout")
		if exitCode(err) > 0 {
			return errorf(CodeUnsupportedProject, "git can't read %s: %v", display, err)
		}
		if err != nil {
			return err
		}
		if sparse == "true" {
			return sparseCheckoutError(p.dir)
		}
	}
	for _, key := range keys {
		if !slices.Contains(worktreeConfigKeys, key) {
			return errorf(CodeUnsupportedProject,
				"%s sets %q, but sync doesn't read per-worktree git settings; "+
					"move the setting to the repository's config or remove it",
				display, clipMessage(key))
		}
	}
	return nil
}

// layout is where a project's git directory and common directory are.
type layout struct {
	gitDir    string
	commonDir string
}

// findLayout works out dir's git directories from plain files, without
// running git, because git follows a commondir file in the git directory
// to a configuration that can run commands.
func findLayout(dir string) (l layout, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return l, fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", dir, closeErr))
		}
	}()
	dotGit := filepath.Join(dir, ".git")
	info, err := root.Lstat(".git")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return l, errorf(CodeUnsupportedProject, "%s isn't the top of a git work tree: it has no .git", dir)
	case err != nil:
		return l, fmt.Errorf("check %s: %w", dotGit, err)
	case info.IsDir():
		_, statErr := root.Lstat(filepath.Join(".git", "commondir"))
		switch {
		case statErr == nil:
			return l, errorf(CodeUnsupportedProject,
				"%s has a commondir file, which can point git at another repository; sync refuses it", dotGit)
		case !errors.Is(statErr, fs.ErrNotExist):
			return l, fmt.Errorf("check %s: %w", filepath.Join(dotGit, "commondir"), statErr)
		}
		l = layout{gitDir: dotGit, commonDir: dotGit}
	case info.Mode().IsRegular():
		if l, err = linkedLayout(root, dir); err != nil {
			return l, err
		}
	default:
		return l, errorf(CodeUnsupportedProject,
			"%s isn't the top of a git work tree: its .git is a %s, not a directory or a file", dir, fileKind(info.Mode()))
	}
	return l, checkCommonDir(l.commonDir)
}

// linkedLayout reads the .git file of a linked worktree at dir.
func linkedLayout(root *os.Root, dir string) (layout, error) {
	dotGit := filepath.Join(dir, ".git")
	data, err := readRegularIn(root, ".git", dotGit, maxLayoutBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return layout{}, errorf(CodeUnsupportedProject, "%s isn't the top of a git work tree: its .git disappeared", dir)
	}
	if err != nil {
		return layout{}, err
	}
	if len(data) > maxLayoutBytes {
		return layout{}, errorf(CodeUnsupportedProject, "%s is longer than %d bytes", dotGit, maxLayoutBytes)
	}
	// Like git, ignore white space at the end.
	path, ok := strings.CutPrefix(strings.TrimRight(string(data), " \t\r\n\v\f"), "gitdir: ")
	if !ok || path == "" || strings.ContainsAny(path, "\x00\n") {
		return layout{}, errorf(CodeUnsupportedProject, "%s isn't a gitdir file: it doesn't hold one gitdir: line", dotGit)
	}
	gitDir := resolvePath(dir, path)
	common, err := readCommondir(dotGit, gitDir)
	if err != nil {
		return layout{}, err
	}
	name := filepath.Base(gitDir)
	if filepath.Dir(gitDir) != filepath.Join(common, "worktrees") || name == "." || name == ".." {
		return layout{}, errorf(CodeUnsupportedProject,
			"%s names the git directory %s, which isn't a worktree of the repository %s that its commondir file names",
			dotGit, gitDir, common)
	}
	// Git never puts a worktree's repository inside the worktree, and
	// anything in the work tree can be written from the sandbox.
	if within(dir, common) || within(dir, gitDir) {
		return layout{}, errorf(CodeUnsupportedProject,
			"%s names the git directory %s inside the work tree; sync refuses it", dotGit, gitDir)
	}
	return layout{gitDir: gitDir, commonDir: common}, nil
}

// readCommondir returns the common directory that gitDir's commondir file
// names.
func readCommondir(dotGit, gitDir string) (_ string, err error) {
	info, err := os.Lstat(gitDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", errorf(CodeUnsupportedProject, "%s names the git directory %s, which doesn't exist", dotGit, gitDir)
	case err != nil:
		return "", fmt.Errorf("check %s: %w", gitDir, err)
	case !info.IsDir():
		return "", errorf(CodeUnsupportedProject,
			"%s names the git directory %s, which is a %s", dotGit, gitDir, fileKind(info.Mode()))
	}
	root, err := os.OpenRoot(gitDir)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", gitDir, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", gitDir, closeErr))
		}
	}()
	file := filepath.Join(gitDir, "commondir")
	data, err := readRegularIn(root, "commondir", file, maxLayoutBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errorf(CodeUnsupportedProject,
			"%s has no commondir file; sync supports a .git file only in a linked worktree", gitDir)
	}
	if err != nil {
		return "", err
	}
	if len(data) > maxLayoutBytes {
		return "", errorf(CodeUnsupportedProject, "%s is longer than %d bytes", file, maxLayoutBytes)
	}
	path := strings.TrimRight(string(data), "\r\n")
	if path == "" || strings.ContainsAny(path, "\x00\n") {
		return "", errorf(CodeUnsupportedProject, "%s doesn't hold one path", file)
	}
	return resolvePath(gitDir, path), nil
}

func resolvePath(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// checkCommonDir refuses a repository whose refs or objects could come
// from another repository: through alternates or through symlinks.
func checkCommonDir(common string) error {
	objects := filepath.Join(common, "objects")
	for _, p := range []string{common, objects, filepath.Join(common, "refs")} {
		info, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return errorf(CodeUnsupportedProject, "%s doesn't exist; sync needs a complete git repository", p)
		case err != nil:
			return fmt.Errorf("check %s: %w", p, err)
		case !info.IsDir():
			return errorf(CodeUnsupportedProject, "%s is a %s; sync needs a real directory there", p, fileKind(info.Mode()))
		}
	}
	alternates := filepath.Join(objects, "info", "alternates")
	_, err := os.Lstat(alternates)
	switch {
	case err == nil:
		return errorf(CodeUnsupportedProject,
			"%s exists; sync doesn't support a repository that borrows objects from another", alternates)
	case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
		return fmt.Errorf("check %s: %w", alternates, err)
	}
	// A symlinked fan-out or pack directory brings in another repository's
	// objects without naming any of them.
	for _, dir := range []string{objects, filepath.Join(objects, "pack")} {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", dir, err)
		}
		for _, entry := range entries {
			if entry.Type()&fs.ModeSymlink != 0 {
				return errorf(CodeUnsupportedProject,
					"%s is a symlink; sync refuses objects that live outside the repository", filepath.Join(dir, entry.Name()))
			}
		}
	}
	return nil
}

func fileKind(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "symlink"
	case mode.IsDir():
		return "directory"
	case mode.IsRegular():
		return "regular file"
	case mode&fs.ModeNamedPipe != 0:
		return "named pipe"
	case mode&fs.ModeSocket != 0:
		return "socket"
	case mode&fs.ModeDevice != 0:
		return "device"
	}
	return "special file"
}

// readRegularIn reads at most limit+1 bytes of name in root. name must be
// a regular file, not a symlink or anything else, both before it is opened,
// so that opening can't block on a FIFO, and once open, so that it can't be
// swapped for another file in between. When name doesn't exist the error
// wraps fs.ErrNotExist. display names the file in errors.
func readRegularIn(root *os.Root, name, display string, limit int64) (data []byte, err error) {
	before, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return nil, fmt.Errorf("read %s: %w", display, fs.ErrNotExist)
	case err != nil:
		return nil, fmt.Errorf("check %s: %w", display, err)
	case !before.Mode().IsRegular():
		return nil, errorf(CodeUnsupportedProject,
			"%s is a %s; sync reads only a regular file there", display, fileKind(before.Mode()))
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", display, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", display, closeErr))
		}
	}()
	after, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("check %s: %w", display, err)
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return nil, errorf(CodeUnsupportedProject, "%s changed while sync opened it", display)
	}
	data, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", display, err)
	}
	return data, nil
}

// excludeText returns the project's ignore rules that live outside the
// tree: the global ignore file, then the repository's info/exclude, which
// git gives precedence by reading it later.
func (p *project) excludeText(ctx context.Context) (string, error) {
	globalPath, err := p.globalExcludesFile(ctx)
	if err != nil {
		return "", err
	}
	var global []byte
	if globalPath != "" {
		if global, err = readOptionalFile(globalPath); err != nil {
			return "", err
		}
	}
	localPath := filepath.Join(p.commonDir, "info", "exclude")
	local, err := p.readInfoExclude(localPath)
	if err != nil {
		return "", err
	}
	text := string(global) + "\n" + string(local)
	if len(text) > maxExcludeBytes {
		return "", errorf(CodeUnsupportedProject,
			"the ignore rules in %s and %s total more than %d bytes", globalPath, localPath, maxExcludeBytes)
	}
	if !utf8.ValidString(text) {
		return "", errorf(CodeUnsupportedProject, "the ignore rules in %s or %s aren't valid UTF-8", globalPath, localPath)
	}
	return text, nil
}

// readInfoExclude reads the repository's info/exclude through a root on
// the common directory, which the sandbox can write, so that a symlink
// there can't send another file to the target.
func (p *project) readInfoExclude(display string) (data []byte, err error) {
	root, err := os.OpenRoot(p.commonDir)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", p.commonDir, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", p.commonDir, closeErr))
		}
	}()
	data, err = readRegularIn(root, filepath.Join("info", "exclude"), display, maxExcludeBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func (p *project) globalExcludesFile(ctx context.Context) (string, error) {
	path, err := p.git.line(ctx, "config", "--type=path", "--get", "core.excludesFile")
	if err != nil && exitCode(err) != 1 {
		return "", err
	}
	if err == nil && path != "" {
		if !filepath.IsAbs(path) {
			path = filepath.Join(p.dir, path)
		}
		return path, nil
	}
	config := os.Getenv("XDG_CONFIG_HOME")
	if config == "" {
		// Like git, without HOME there is no global ignore file.
		home := os.Getenv("HOME")
		if home == "" {
			return "", nil
		}
		config = filepath.Join(home, ".config")
	}
	return filepath.Join(config, "git", "ignore"), nil
}

// readOptionalFile reads at most one byte more than maxExcludeBytes from
// path, and nothing when path doesn't exist. It follows symlinks, because
// path comes from configuration the sandbox can't write, but reads only a
// regular file.
func readOptionalFile(path string) (data []byte, err error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("check %s: %w", path, err)
	case !info.Mode().IsRegular():
		return nil, errorf(CodeUnsupportedProject, "%s is a %s; sync reads only a regular file there", path, fileKind(info.Mode()))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()
	if info, err = f.Stat(); err != nil {
		return nil, fmt.Errorf("check %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, errorf(CodeUnsupportedProject, "%s changed while sync opened it", path)
	}
	data, err = io.ReadAll(io.LimitReader(f, maxExcludeBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// store is the origin's private bare repository for one root. It borrows
// the project's objects through alternates and holds snapshot objects and
// refs/tau/sent and refs/tau/fetched refs.
type store struct {
	storeDir string
	path     string
	git      *gitRunner
}

func openStore(ctx context.Context, storeDir string, proj *project) (*store, error) {
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create store directory: %w", err)
	}
	s := &store{storeDir: storeDir, path: filepath.Join(storeDir, dirKey(proj.dir)+".git")}
	s.git = isolatedGit(s.path)
	_, err := os.Stat(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if _, err := isolatedGit(storeDir).run(ctx, "init", "--bare", "-q", "--", s.path); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, fmt.Errorf("check store %s: %w", s.path, err)
	}
	info := filepath.Join(s.path, "objects", "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", info, err)
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(proj.objects+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("write store alternates: %w", err)
	}
	if _, err := s.git.run(ctx, "gc", "--auto", "--quiet"); err != nil {
		return nil, err
	}
	return s, nil
}

type snapshot struct {
	id      string
	exclude string
}

// buildSnapshot commits the project's working tree, untracked files git
// doesn't ignore, and the included paths, on top of HEAD. It works on a
// copy of the index and writes objects only to the store.
func (s *store) buildSnapshot(ctx context.Context, proj *project, includes []string) (snap snapshot, err error) {
	exclude, err := proj.excludeText(ctx)
	if err != nil {
		return snap, err
	}
	message, err := snapshotMessage(snapshotMeta{Branch: proj.branch, Exclude: sha256Hex(exclude), Include: includes})
	if err != nil {
		return snap, err
	}
	tmp, err := os.MkdirTemp(s.storeDir, "snapshot-")
	if err != nil {
		return snap, fmt.Errorf("create snapshot directory: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmp); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove snapshot directory: %w", rmErr))
		}
	}()
	index := filepath.Join(tmp, "index")
	copied, err := copyFileIfExists(proj.index, index)
	if err != nil {
		return snap, err
	}
	g := proj.git.withArgs(stagingArgs...).with(
		"GIT_INDEX_FILE="+index,
		"GIT_OBJECT_DIRECTORY="+filepath.Join(s.path, "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+proj.objects,
	)
	// From an empty index, git add would treat tracked files as untracked
	// and leave out those that match an ignore rule.
	if !copied {
		if _, err := g.run(ctx, "read-tree", proj.head); err != nil {
			return snap, err
		}
	}
	if err := clearIndexFlags(ctx, g); err != nil {
		return snap, err
	}
	present, err := existingPaths(includes, func(p string) error {
		_, err := os.Lstat(filepath.Join(proj.dir, p))
		return err
	})
	if err != nil {
		return snap, err
	}
	if err := checkFiltersBeforeStaging(ctx, g, present); err != nil {
		return snap, err
	}
	if _, err := g.run(ctx, "add", "-A", "--", "."); err != nil {
		return snap, err
	}
	if err := addForced(ctx, g, present); err != nil {
		return snap, err
	}
	if err := checkIndex(ctx, g); err != nil {
		return snap, err
	}
	tree, err := g.line(ctx, "write-tree")
	if err != nil {
		return snap, err
	}
	if !validObjectID(tree) {
		return snap, fmt.Errorf("git write-tree: unexpected output %q", tree)
	}
	id, err := g.with(slices.Concat(identityEnv, fixedDateEnv)...).lineInput(ctx, strings.NewReader(message),
		"commit-tree", "--no-gpg-sign", tree, "-p", proj.head, "-F", "-")
	if err != nil {
		return snap, err
	}
	if !validObjectID(id) {
		return snap, fmt.Errorf("git commit-tree: unexpected output %q", id)
	}
	return snapshot{id: id, exclude: exclude}, nil
}

// clearIndexFlags clears the assume-unchanged and skip-worktree bits in the
// index g uses, so that git add looks at every tracked file.
func clearIndexFlags(ctx context.Context, g *gitRunner) error {
	out, err := g.run(ctx, "ls-files", "-z", "-v")
	if err != nil {
		return err
	}
	var assumed, skipped bytes.Buffer
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		if len(entry) < 3 || entry[1] != ' ' {
			return fmt.Errorf("git ls-files: malformed entry %q", entry)
		}
		tag, path := entry[0], entry[2:]
		// -v shows assume-unchanged entries in lowercase. Unmerged entries
		// (M) have no stage-0 entry to update.
		if tag == 'M' || tag == 'm' {
			continue
		}
		if tag >= 'a' && tag <= 'z' {
			assumed.Write(path)
			assumed.WriteByte(0)
		}
		if tag == 'S' || tag == 's' {
			skipped.Write(path)
			skipped.WriteByte(0)
		}
	}
	// update-index applies only the first of these options to a path, so
	// each needs its own run.
	for _, pass := range []struct {
		option string
		paths  *bytes.Buffer
	}{{"--no-assume-unchanged", &assumed}, {"--no-skip-worktree", &skipped}} {
		if pass.paths.Len() == 0 {
			continue
		}
		if _, err := g.runInput(ctx, pass.paths, "update-index", "-z", pass.option, "--stdin"); err != nil {
			return err
		}
	}
	return nil
}

// checkFiltersBeforeStaging refuses files with a filter attribute among
// those git add would stage: tracked files, untracked files git doesn't
// ignore, and every file under the included paths. git add would run the
// filter.
func checkFiltersBeforeStaging(ctx context.Context, g *gitRunner, includes []string) error {
	lists := [][]string{
		{"ls-files", "-z"},
		{"ls-files", "-z", "--others", "--exclude-standard"},
	}
	if len(includes) > 0 {
		lists = append(lists, slices.Concat([]string{"ls-files", "-z", "--others", "--"}, includes))
	}
	var paths bytes.Buffer
	for _, args := range lists {
		out, err := g.run(ctx, args...)
		if err != nil {
			return err
		}
		paths.Write(out)
	}
	return checkFilters(ctx, g, &paths)
}

// checkIndex refuses gitlinks and files with a filter attribute in the
// index g uses.
func checkIndex(ctx context.Context, g *gitRunner) error {
	out, err := g.run(ctx, "ls-files", "-s", "-z")
	if err != nil {
		return err
	}
	var paths bytes.Buffer
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		info, path, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok {
			return fmt.Errorf("git ls-files: malformed entry %q", entry)
		}
		if bytes.HasPrefix(info, []byte("160000 ")) {
			return errorf(CodeUnsupportedProject,
				"%s is a submodule or nested repository; submodules and nested repositories aren't supported yet", path)
		}
		paths.Write(path)
		paths.WriteByte(0)
	}
	return checkFilters(ctx, g, &paths)
}

// checkFilters refuses any of the NUL-terminated paths that has a filter
// attribute.
func checkFilters(ctx context.Context, g *gitRunner, paths *bytes.Buffer) error {
	if paths.Len() == 0 {
		return nil
	}
	attrs, err := g.runInput(ctx, paths, "check-attr", "--stdin", "-z", "filter")
	if err != nil {
		return err
	}
	fields := bytes.Split(attrs, []byte{0})
	for i := 0; i+2 < len(fields); i += 3 {
		switch value := string(fields[i+2]); value {
		case "unspecified", "unset":
		default:
			return errorf(CodeUnsupportedProject,
				"%s uses the git filter %q (large-file storage uses \"lfs\"); files with filters aren't supported",
				fields[i], value)
		}
	}
	return nil
}

// existingPaths returns the paths for which lstat finds something.
func existingPaths(paths []string, lstat func(string) error) ([]string, error) {
	var present []string
	for _, p := range paths {
		err := lstat(p)
		switch {
		case err == nil:
			present = append(present, p)
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		default:
			return nil, fmt.Errorf("check included path %s: %w", p, err)
		}
	}
	return present, nil
}

// copyFileIfExists copies the regular file src to the new file dst and
// reports whether it did; it does nothing when src doesn't exist. Anything
// other than a regular file at src is refused, so that a FIFO can't block
// the copy.
func copyFileIfExists(src, dst string) (copied bool, err error) {
	before, err := os.Lstat(src)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("check %s: %w", src, err)
	case !before.Mode().IsRegular():
		return false, errorf(CodeUnsupportedProject,
			"%s is a %s; sync reads only a regular file there", src, fileKind(before.Mode()))
	}
	in, err := os.Open(src)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s: %w", src, err)
	}
	defer func() {
		if closeErr := in.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", src, closeErr))
		}
	}()
	after, err := in.Stat()
	if err != nil {
		return false, fmt.Errorf("check %s: %w", src, err)
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return false, errorf(CodeUnsupportedProject, "%s changed while sync opened it", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, fmt.Errorf("create %s: %w", dst, err)
	}
	defer func() {
		if closeErr := out.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", dst, closeErr))
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return false, fmt.Errorf("copy %s: %w", src, err)
	}
	return true, nil
}

// commonBases returns the commits in haves that the store has along with
// their trees.
func (s *store) commonBases(ctx context.Context, haves []string) ([]string, error) {
	if len(haves) > maxHaves {
		return nil, errorf(CodeFailed, "the target listed more than %d base commits", maxHaves)
	}
	var bases []string
	for _, id := range haves {
		if !validObjectID(id) {
			return nil, errorf(CodeFailed, "the target sent an invalid object ID %q", clipMessage(id))
		}
		ok, err := hasCommitTree(ctx, s.git, id)
		if err != nil {
			return nil, err
		}
		if ok {
			bases = append(bases, id)
		}
	}
	return bases, nil
}

// fetchBases returns the commits a fetch offers the target as pack bases:
// the snapshot last sent to node and the capture last fetched from it, each
// only when the store still has its tree and every object it reaches beyond
// head, then head.
func (s *store) fetchBases(ctx context.Context, node, head string) ([]string, error) {
	var bases []string
	for _, ref := range []string{sentRefPrefix + node, fetchedRefPrefix + node} {
		id, err := resolveCommit(ctx, s.git, ref)
		if err != nil {
			return nil, err
		}
		if id == "" || id == head || slices.Contains(bases, id) {
			continue
		}
		ok, err := hasCommitTree(ctx, s.git, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		ok, err = s.hasAllObjects(ctx, id, head)
		if err != nil {
			return nil, err
		}
		if ok {
			bases = append(bases, id)
		}
	}
	return append(bases, head), nil
}

// hasAllObjects reports whether the store has every object that id reaches
// and head doesn't. The store borrows the project's loose objects, which
// the project's garbage collection can remove.
func (s *store) hasAllObjects(ctx context.Context, id, head string) (bool, error) {
	out, err := s.git.run(ctx, "rev-list", "--objects", "--missing=print", id, "--not", head)
	if exitCode(err) > 0 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for line := range bytes.SplitSeq(out, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte{'?'}) {
			return false, nil
		}
	}
	return true, nil
}

// limitedReader counts what it reads and fails once more than max bytes
// arrive.
type limitedReader struct {
	r   io.Reader
	max int64
	n   int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > l.max {
		return n, errorf(CodeFailed, "the fetched snapshot is larger than %d bytes", l.max)
	}
	return n, err
}
