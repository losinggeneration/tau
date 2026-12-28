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

	appliedRef       = "refs/tau/applied"
	capturedPrefix   = "refs/tau/captured/"
	sentRefPrefix    = "refs/tau/sent/"
	fetchedRefPrefix = "refs/tau/fetched/"
)

var (
	nodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	// maxFetchBytes is a variable so that tests can lower it.
	maxFetchBytes int64 = 2 << 30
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
// Push validates every root before it sends anything, then pushes the roots
// in order and stops at the first error, returning the reports of the roots
// that finished. After all roots succeed it asks the target to let programs
// confined to the project read the extra roots. A blocked read or write on
// conn can't be interrupted; the caller closes conn to abandon a push.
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
	p, err := dial(conn)
	if err != nil {
		return nil, err
	}
	reports := make([]RootReport, 0, len(roots))
	for _, root := range roots {
		report, err := pushRoot(ctx, p, origin, root)
		if err != nil {
			return reports, fmt.Errorf("push %s: %w", root.Dir, err)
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

// Fetch brings the target's newest captured snapshot of root into the
// origin repository as a ref.
//
// The ref is refs/tau/<node>/<name>. The target first captures its current
// state when it differs from the last push. Fetch never changes the origin's
// working tree, index, branches, or HEAD. When the target has nothing to
// fetch, the report's Fetched is empty and the error is nil.
func Fetch(ctx context.Context, conn io.ReadWriter, origin Origin, root Root) (RootReport, error) {
	report := RootReport{Dir: root.Dir, Target: root.Target}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := validateOrigin(ctx, origin); err != nil {
		return report, err
	}
	if err := validateRoots([]Root{root}); err != nil {
		return report, err
	}
	proj, err := openProject(ctx, root.Dir)
	if err != nil {
		return report, err
	}
	st, err := openStore(ctx, origin.StoreDir, proj)
	if err != nil {
		return report, err
	}
	sent, err := resolveCommit(ctx, st.git, sentRefPrefix+origin.Node)
	if err != nil {
		return report, err
	}
	var haves []string
	if sent != "" {
		haves = append(haves, sent)
	}
	if proj.head != sent {
		haves = append(haves, proj.head)
	}

	p, err := dial(conn)
	if err != nil {
		return report, err
	}
	if err := p.send(request{Op: opFetch, Dir: root.Target, Have: haves}); err != nil {
		return report, err
	}
	reply, err := p.receiveResponse()
	if err != nil {
		return report, err
	}
	if reply.None && reply.Snapshot == "" && reply.Result == nil {
		return report, nil
	}
	if reply.None || reply.Result != nil || len(reply.Have) > 0 ||
		!validObjectID(reply.Snapshot) || !capturePattern.MatchString(reply.Name) {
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
	_, err = proj.git.run(ctx, "fetch", "-q", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--no-auto-maintenance", st.path, "+"+fetchedRefPrefix+origin.Node+":"+dest)
	if err != nil {
		return report, err
	}
	report.Snapshot, report.Captured, report.Fetched = reply.Snapshot, reply.Name, dest
	return report, nil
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

func pushRoot(ctx context.Context, p *peer, origin Origin, root Root) (RootReport, error) {
	report := RootReport{Dir: root.Dir, Target: root.Target}
	includes, err := cleanIncludes(root.Include)
	if err != nil {
		return report, err
	}
	proj, err := openProject(ctx, root.Dir)
	if err != nil {
		return report, err
	}
	st, err := openStore(ctx, origin.StoreDir, proj)
	if err != nil {
		return report, err
	}
	snap, err := st.buildSnapshot(ctx, proj, includes)
	if err != nil {
		return report, err
	}
	report.Snapshot = snap.id

	if err := p.send(request{Op: opPush, Dir: root.Target, Snapshot: snap.id, Exclude: snap.exclude}); err != nil {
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
	for i, name := range slices.Concat([]string{res.Captured}, res.Dropped) {
		if (i > 0 || name != "") && !capturePattern.MatchString(name) {
			return report, errorf(CodeFailed, "the target sent an invalid snapshot name %q", clipMessage(name))
		}
	}
	report.Unchanged, report.Captured, report.Dropped = res.Unchanged, res.Captured, res.Dropped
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
// needs.
type project struct {
	dir         string
	git         *gitRunner
	objects     string
	index       string
	infoExclude string
	head        string
	branch      string
}

func openProject(ctx context.Context, dir string) (*project, error) {
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errorf(CodeUnsupportedProject, "%s doesn't exist", dir)
	case err != nil:
		return nil, fmt.Errorf("check project %s: %w", dir, err)
	case !info.IsDir():
		return nil, errorf(CodeUnsupportedProject, "%s isn't a directory", dir)
	}
	g := projectGit(dir)
	out, err := g.line(ctx, "rev-parse", "--is-bare-repository", "--is-shallow-repository", "--show-object-format",
		"--path-format=absolute", "--git-path", "objects", "--git-path", "index", "--git-path", "info/exclude")
	if exitCode(err) > 0 {
		return nil, errorf(CodeUnsupportedProject, "%s isn't in a git repository; sync works on git work trees", dir)
	}
	if err != nil {
		return nil, err
	}
	fields := strings.Split(out, "\n")
	if len(fields) != 6 {
		return nil, fmt.Errorf("git rev-parse in %s: unexpected output %q", dir, out)
	}
	switch {
	case fields[0] == "true":
		return nil, errorf(CodeUnsupportedProject, "%s is a bare repository; sync needs a work tree", dir)
	case fields[1] == "true":
		return nil, errorf(CodeUnsupportedProject,
			"%s is a shallow clone, which sync doesn't support; run git fetch --unshallow there first", dir)
	case fields[2] != "sha1":
		return nil, errorf(CodeUnsupportedProject, "%s uses %s object IDs; sync supports only SHA-1 repositories", dir, fields[2])
	}
	if err := checkTopLevel(ctx, g, dir); err != nil {
		return nil, err
	}
	sparse, err := g.line(ctx, "config", "--type=bool", "--get", "core.sparseCheckout")
	if err != nil && exitCode(err) != 1 {
		return nil, err
	}
	if sparse == "true" {
		return nil, errorf(CodeUnsupportedProject,
			"%s uses sparse checkout, which sync doesn't support; run git sparse-checkout disable there first", dir)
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
	return &project{
		dir:         dir,
		git:         g,
		objects:     fields[3],
		index:       fields[4],
		infoExclude: fields[5],
		head:        head,
		branch:      branch,
	}, nil
}

func checkTopLevel(ctx context.Context, g *gitRunner, dir string) error {
	top, err := g.line(ctx, "rev-parse", "--show-toplevel")
	if exitCode(err) > 0 {
		return errorf(CodeUnsupportedProject, "%s isn't the top of a git work tree", dir)
	}
	if err != nil {
		return err
	}
	realTop, err := filepath.EvalSymlinks(top)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", top, err)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", dir, err)
	}
	if realTop != realDir {
		return errorf(CodeUnsupportedProject,
			"%s is inside the git work tree %s; sync the top of the work tree instead", dir, top)
	}
	return nil
}

// excludeText returns the project's ignore rules that live outside the
// tree: the repository's info/exclude, then the global ignore file.
func (p *project) excludeText(ctx context.Context) (string, error) {
	local, err := readOptionalFile(p.infoExclude)
	if err != nil {
		return "", err
	}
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
	text := string(local) + "\n" + string(global)
	if len(text) > maxExcludeBytes {
		return "", errorf(CodeUnsupportedProject,
			"the ignore rules in %s and %s total more than %d bytes", p.infoExclude, globalPath, maxExcludeBytes)
	}
	if !utf8.ValidString(text) {
		return "", errorf(CodeUnsupportedProject, "the ignore rules in %s or %s aren't valid UTF-8", p.infoExclude, globalPath)
	}
	return text, nil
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
// path, and nothing when path doesn't exist.
func readOptionalFile(path string) (data []byte, err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()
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
	if err := copyFileIfExists(proj.index, index); err != nil {
		return snap, err
	}
	g := proj.git.with(
		"GIT_INDEX_FILE="+index,
		"GIT_OBJECT_DIRECTORY="+filepath.Join(s.path, "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+proj.objects,
	)
	if _, err := g.run(ctx, "add", "-A", "--", "."); err != nil {
		return snap, err
	}
	present, err := existingPaths(includes, func(p string) error {
		_, err := os.Lstat(filepath.Join(proj.dir, p))
		return err
	})
	if err != nil {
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
	if paths.Len() == 0 {
		return nil
	}
	attrs, err := g.runInput(ctx, &paths, "check-attr", "--stdin", "-z", "filter")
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

func copyFileIfExists(src, dst string) (err error) {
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

// commonBases returns the commits in haves that the store also has.
func (s *store) commonBases(ctx context.Context, haves []string) ([]string, error) {
	if len(haves) > maxHaves {
		return nil, errorf(CodeFailed, "the target listed more than %d base commits", maxHaves)
	}
	var bases []string
	for _, id := range haves {
		if !validObjectID(id) {
			return nil, errorf(CodeFailed, "the target sent an invalid object ID %q", clipMessage(id))
		}
		ok, err := hasCommit(ctx, s.git, id)
		if err != nil {
			return nil, err
		}
		if ok {
			bases = append(bases, id)
		}
	}
	return bases, nil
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
