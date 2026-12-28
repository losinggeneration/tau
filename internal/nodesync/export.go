package nodesync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	keptPrefix  = "refs/tau/kept/"
	exportedRef = "refs/tau/exported"
	// maxRefFileBytes bounds what is read of HEAD and of a loose ref.
	maxRefFileBytes    = 4 << 10
	maxPackedRefsBytes = 4 << 20
	// exportTemp, relative to .git, is where a file is written before it is
	// renamed into place.
	exportTemp = "tau-new"
)

// skeletonDirs are the directories, relative to .git, that an export makes
// sure are real directories.
var skeletonDirs = []string{
	"", "objects", "objects/pack", "objects/info", "refs", "refs/heads", "refs/tags", "info", "hooks",
}

// redirectEntries are entries, relative to .git, each of which makes git
// read objects, refs, history or configuration from somewhere other than
// what the export wrote. Every export removes them.
var redirectEntries = []string{
	"commondir",
	"gitdir",
	"config.worktree",
	"objects/info/alternates",
	"objects/info/http-alternates",
	"info/grafts",
	"shallow",
}

// gitPath returns the path in the mirror of rel, a slash-separated path
// relative to .git.
func gitPath(rel string) string {
	return filepath.Join(".git", filepath.FromSlash(rel))
}

// exportRecord is what the last export wrote into a mirror's .git.
type exportRecord struct {
	Commit string `json:"commit"`
	Branch string `json:"branch"`
}

func (m *mirror) recordPath() string { return filepath.Join(m.state, "export") }

// readExportRecord returns what the last export wrote, or nothing when no
// valid record exists.
func (m *mirror) readExportRecord() (exportRecord, error) {
	var rec exportRecord
	data, err := os.ReadFile(m.recordPath())
	if errors.Is(err, fs.ErrNotExist) {
		return rec, nil
	}
	if err != nil {
		return rec, fmt.Errorf("read export record of %s: %w", m.dir, err)
	}
	// A damaged record counts as missing: the next push then exports again
	// and keeps what the mirror's HEAD names.
	if err := json.Unmarshal(data, &rec); err != nil || !validObjectID(rec.Commit) {
		return exportRecord{}, nil
	}
	return rec, nil
}

func (m *mirror) writeExportRecord(rec exportRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode export record: %w", err)
	}
	if err := os.WriteFile(m.recordPath(), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write export record of %s: %w", m.dir, err)
	}
	return nil
}

// mirrorHead is what a mirror's .git says HEAD is, read as plain files.
type mirrorHead struct {
	// ref is the ref HEAD names, or "" when HEAD is detached or unreadable.
	ref string
	// commit is the object ID HEAD resolves to, or "" when it resolves to
	// none.
	commit string
}

// says reports whether h is what the export rec wrote.
func (h mirrorHead) says(rec exportRecord) bool {
	var ref string
	if rec.Branch != "" {
		ref = "refs/heads/" + rec.Branch
	}
	return rec.Commit != "" && h.commit == rec.Commit && h.ref == ref
}

// exportStatus is how a mirror's .git compares with what the last export
// wrote.
type exportStatus int

const (
	// exportStale means the last export didn't write the commit and branch,
	// or the mirror's .git no longer says it did.
	exportStale exportStatus = iota
	// exportRedirected means the mirror's .git says what the last export
	// wrote, but has an entry of redirectEntries.
	exportRedirected
	exportCurrent
)

// exportState reports whether the last export wrote commit and branch, the
// mirror's .git still says so, and nothing in it redirects git.
func (m *mirror) exportState(commit, branch string) (exportStatus, error) {
	rec, err := m.readExportRecord()
	if err != nil || rec.Commit != commit || rec.Branch != branch {
		return exportStale, err
	}
	var status exportStatus
	err = m.inRoot(func(root *os.Root) error {
		head, err := readMirrorHead(root)
		if err != nil || !head.says(rec) {
			return err
		}
		redirected, err := hasRedirect(root)
		switch {
		case err != nil:
			return err
		case redirected:
			status = exportRedirected
		default:
			status = exportCurrent
		}
		return nil
	})
	if err != nil {
		return exportStale, err
	}
	return status, nil
}

// hasRedirect reports whether an entry of redirectEntries is in the
// mirror's .git. One under a parent that isn't a real directory counts as
// there, because git may follow that parent. Nothing is opened.
func hasRedirect(root *os.Root) (bool, error) {
	for _, rel := range redirectEntries {
		_, state, err := lstatPlain(root, gitPath(rel))
		if err != nil {
			return false, err
		}
		if state != fileMissing {
			return true, nil
		}
	}
	return false, nil
}

// export makes the mirror's .git say what the origin's repository says:
// HEAD at commit, on branch when it isn't empty and detached otherwise,
// with the index of commit and exclude as its ignore rules, and without any
// of redirectEntries. Everything is written through a root opened on the
// mirror; no git runs in it.
//
// export returns the name under refs/tau/kept/ it wrote, if any.
func (m *mirror) export(ctx context.Context, commit, branch, exclude string, now time.Time) (string, error) {
	rec, err := m.readExportRecord()
	if err != nil {
		return "", err
	}
	var kept string
	err = m.inRoot(func(root *os.Root) error {
		e := &exporter{m: m, root: root, aside: timedName(now, commit)}
		freshPack, err := e.skeleton()
		if err != nil {
			return err
		}
		if err := e.dropRedirects(); err != nil {
			return err
		}
		if err := m.writeConfig(root); err != nil {
			return err
		}
		if err := e.objects(ctx, commit, rec.Commit, freshPack); err != nil {
			return err
		}
		if err := e.index(ctx, commit); err != nil {
			return err
		}
		if err := e.writeFile(gitPath("info/exclude"), []byte(exclude)); err != nil {
			return err
		}
		kept, err = e.head(commit, branch, rec, now)
		return err
	})
	if err != nil {
		return "", err
	}
	if err := m.writeExportRecord(exportRecord{Commit: commit, Branch: branch}); err != nil {
		return "", err
	}
	// The ref keeps the exported commit's objects from being pruned, so that
	// the next export can leave them out of its pack.
	if _, err := m.git.run(ctx, "update-ref", exportedRef, commit); err != nil {
		return "", err
	}
	return kept, nil
}

// exporter writes a mirror's .git through a root opened on the mirror.
type exporter struct {
	m    *mirror
	root *os.Root
	// aside names the directory under refs/tau/kept/ that the node's refs
	// standing in the way of the branch move to.
	aside      string
	movedAside bool
}

func (e *exporter) errorf(verb, name string, err error) error {
	return fmt.Errorf("%s %s: %w", verb, filepath.Join(e.m.dir, name), err)
}

// skeleton makes the directories git needs in .git real directories. It
// reports whether it had to create .git/objects/pack, in which case the
// objects of earlier exports are gone.
func (e *exporter) skeleton() (bool, error) {
	var freshPack bool
	for _, rel := range skeletonDirs {
		made, err := e.ensureDir(gitPath(rel))
		if err != nil {
			return false, err
		}
		if made && rel == "objects/pack" {
			freshPack = true
		}
	}
	return freshPack, nil
}

// dropRedirects removes each entry of redirectEntries from .git, whatever
// it is. skeleton has made their parents real directories.
func (e *exporter) dropRedirects() error {
	for _, rel := range redirectEntries {
		if err := e.clear(gitPath(rel)); err != nil {
			return err
		}
	}
	return nil
}

// ensureDir makes name a real directory, removing whatever else is there.
// Its parent must already be one. It reports whether it created name.
func (e *exporter) ensureDir(name string) (bool, error) {
	info, err := e.root.Lstat(name)
	switch {
	case err == nil && info.IsDir():
		return false, nil
	case err == nil:
		if err := e.remove(name, info); err != nil {
			return false, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return false, e.errorf("check", name, err)
	}
	if err := e.root.Mkdir(name, 0o755); err != nil {
		return false, e.errorf("create", name, err)
	}
	return true, nil
}

// ensureDirs makes name and each of its parents a real directory.
func (e *exporter) ensureDirs(name string) error {
	parts := strings.Split(name, string(filepath.Separator))
	for i := range parts {
		if _, err := e.ensureDir(filepath.Join(parts[:i+1]...)); err != nil {
			return err
		}
	}
	return nil
}

func (e *exporter) remove(name string, info fs.FileInfo) error {
	var err error
	if info.IsDir() {
		err = e.root.RemoveAll(name)
	} else {
		err = e.root.Remove(name)
	}
	if err != nil {
		return e.errorf("remove", name, err)
	}
	return nil
}

// clear removes whatever is at name.
func (e *exporter) clear(name string) error {
	info, err := e.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return e.errorf("check", name, err)
	}
	return e.remove(name, info)
}

// clearNonRegular removes whatever is at name unless it is a regular file,
// which a rename replaces.
func (e *exporter) clearNonRegular(name string) error {
	info, err := e.root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return e.errorf("check", name, err)
	case info.Mode().IsRegular():
		return nil
	}
	return e.remove(name, info)
}

// writeFile replaces name with data.
func (e *exporter) writeFile(name string, data []byte) error {
	return e.replaceFile(name, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// copyIn replaces name with a copy of src, a file in the state directory.
func (e *exporter) copyIn(src, name string) (err error) {
	f, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", src, closeErr))
		}
	}()
	return e.replaceFile(name, func(w io.Writer) error {
		_, err := io.Copy(w, f)
		return err
	})
}

// replaceFile writes name with fill. It writes a new file in .git and
// renames it into place, so that it never opens an existing file, which
// may be a FIFO, for writing.
func (e *exporter) replaceFile(name string, fill func(io.Writer) error) (err error) {
	tmp := gitPath(exportTemp)
	if err := e.clear(tmp); err != nil {
		return err
	}
	f, err := e.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return e.errorf("create", tmp, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, e.clear(tmp))
		}
	}()
	if err := errors.Join(fill(f), f.Close()); err != nil {
		return e.errorf("write", name, err)
	}
	if err := e.clearNonRegular(name); err != nil {
		return err
	}
	if err := e.root.Rename(tmp, name); err != nil {
		return e.errorf("write", name, err)
	}
	return nil
}

// objects copies into .git/objects/pack a pack of commit and its history.
// The pack leaves out what the export of last, the commit exported before,
// already copied, unless that copy is gone.
func (e *exporter) objects(ctx context.Context, commit, last string, freshPack bool) (err error) {
	if commit == last && !freshPack {
		return nil
	}
	revs := commit + "\n"
	if last != "" && !freshPack {
		has, err := hasCommit(ctx, e.m.git, last)
		if err != nil {
			return err
		}
		if has {
			revs += "^" + last + "\n"
		}
	}
	tmp, err := os.MkdirTemp(e.m.state, "export-")
	if err != nil {
		return fmt.Errorf("create export directory: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmp); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove export directory: %w", rmErr))
		}
	}()
	_, err = e.m.git.runInput(ctx, strings.NewReader(revs),
		"pack-objects", "--revs", "--delta-base-offset", "-q", filepath.Join(tmp, "pack"))
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return fmt.Errorf("read export directory: %w", err)
	}
	// Git finds a pack through its .idx file, so that is copied last.
	slices.SortStableFunc(entries, func(a, b os.DirEntry) int {
		aIdx, bIdx := strings.HasSuffix(a.Name(), ".idx"), strings.HasSuffix(b.Name(), ".idx")
		switch {
		case aIdx == bIdx:
			return 0
		case aIdx:
			return 1
		}
		return -1
	})
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if err := e.copyIn(filepath.Join(tmp, entry.Name()), gitPath("objects/pack/"+entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// index writes .git/index for commit. Its stat data is refreshed against the
// work tree, so that the first git status in the mirror needn't hash every
// file.
func (e *exporter) index(ctx context.Context, commit string) error {
	path := e.m.exportIndex()
	if err := removeIfExists(path); err != nil {
		return err
	}
	g := e.m.indexGit(path)
	if _, err := g.run(ctx, "read-tree", commit); err != nil {
		return err
	}
	if _, err := g.run(ctx, "update-index", "-q", "--refresh"); err != nil {
		return err
	}
	if err := e.copyIn(path, gitPath("index")); err != nil {
		return err
	}
	return removeIfExists(path)
}

// head points HEAD at commit, on branch when it isn't empty.
//
// Nothing the node made is lost: when HEAD resolves to a commit that the
// last export didn't write, head first keeps it as a ref under
// refs/tau/kept/ and returns that ref's name. The node's refs that stand in
// the way of the branch move under refs/tau/kept/ too. The only branch head
// deletes is the one the last export wrote, and only while it holds what
// that export wrote.
func (e *exporter) head(commit, branch string, rec exportRecord, now time.Time) (string, error) {
	current, err := readMirrorHead(e.root)
	if err != nil {
		return "", err
	}
	var kept string
	if current.commit != "" && current.commit != rec.Commit && current.commit != commit {
		kept = timedName(now, current.commit)
		if err := e.putKept(keptPrefix+kept, current.commit); err != nil {
			return "", err
		}
	}
	packed, err := e.packedRefs()
	if err != nil {
		return "", err
	}
	if rec.Branch != "" && rec.Branch != branch {
		if err := e.dropExported(rec); err != nil {
			return "", err
		}
	}
	content := commit + "\n"
	if branch != "" {
		ref := "refs/heads/" + branch
		// Loose refs move aside before packed ones are kept, so that a moved
		// directory never replaces a kept ref.
		if err := e.putBranch(ref, commit); err != nil {
			return "", err
		}
		if err := e.dropPackedConflicts(packed, ref); err != nil {
			return "", err
		}
		content = "ref: " + ref + "\n"
	}
	if err := e.writeFile(gitPath("HEAD"), []byte(content)); err != nil {
		return "", err
	}
	if kept == "" && e.movedAside {
		kept = e.aside
	}
	return kept, nil
}

// packedRefs reads .git/packed-refs. One that can't be parsed within the
// bounds is moved aside under a name that says so.
func (e *exporter) packedRefs() (packedRefs, error) {
	p, ok, err := readPackedRefs(e.root)
	if err != nil || ok {
		return p, err
	}
	name := gitPath("packed-refs")
	aside := name + ".tau-unreadable-" + e.aside
	if err := e.clear(aside); err != nil {
		return p, err
	}
	if err := e.root.Rename(name, aside); err != nil {
		return p, e.errorf("move aside", name, err)
	}
	return packedRefs{ids: map[string]string{}}, nil
}

// dropExported deletes the branch the last export wrote, when its loose ref
// still holds what that export wrote.
func (e *exporter) dropExported(rec exportRecord) error {
	name := gitPath("refs/heads/" + rec.Branch)
	data, state, err := readRegular(e.root, name, maxRefFileBytes)
	if err != nil || state != fileRegular || strings.TrimSuffix(string(data), "\n") != rec.Commit {
		return err
	}
	if err := e.root.Remove(name); err != nil {
		return e.errorf("remove", name, err)
	}
	return nil
}

// dropPackedConflicts rewrites packed-refs without the refs that can't exist
// beside ref, first keeping each as a loose ref under the aside directory.
func (e *exporter) dropPackedConflicts(packed packedRefs, ref string) error {
	var conflicts []string
	for name := range packed.ids {
		if strings.HasPrefix(ref, name+"/") || strings.HasPrefix(name, ref+"/") {
			conflicts = append(conflicts, name)
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	slices.Sort(conflicts)
	for _, name := range conflicts {
		if err := e.putKept(e.asideRef(name), packed.ids[name]); err != nil {
			return err
		}
	}
	return e.writeFile(gitPath("packed-refs"), []byte(packed.without(conflicts)))
}

// asideRef returns where under the aside directory ref is kept.
func (e *exporter) asideRef(ref string) string {
	e.movedAside = true
	return keptPrefix + e.aside + "/" + strings.TrimPrefix(ref, "refs/")
}

// putKept writes the loose ref ref, under refs/tau/kept/, replacing
// whatever stands in its way.
func (e *exporter) putKept(ref, id string) error {
	name := gitPath(ref)
	if err := e.ensureDirs(filepath.Dir(name)); err != nil {
		return err
	}
	return e.writeFile(name, []byte(id+"\n"))
}

// putBranch writes the loose ref ref, under refs/heads/. The node's refs
// that stand in the way move under the aside directory.
func (e *exporter) putBranch(ref, id string) error {
	parts := strings.Split(ref, "/")
	for i := 3; i < len(parts); i++ {
		if err := e.makeRefDir(gitPath(strings.Join(parts[:i], "/"))); err != nil {
			return err
		}
	}
	name := gitPath(ref)
	info, err := e.root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return e.errorf("check", name, err)
	case info.IsDir():
		empty, err := e.isEmptyDir(name)
		if err != nil {
			return err
		}
		if empty {
			err = e.remove(name, info)
		} else {
			err = e.moveAside(name)
		}
		if err != nil {
			return err
		}
	}
	return e.writeFile(name, []byte(id+"\n"))
}

// makeRefDir makes name, a directory under .git/refs/heads whose parent is a
// real directory, a real directory. A loose ref there moves aside; anything
// else that isn't a directory is removed.
func (e *exporter) makeRefDir(name string) error {
	info, err := e.root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return e.errorf("check", name, err)
	case info.IsDir():
		return nil
	case info.Mode().IsRegular():
		if err := e.moveAside(name); err != nil {
			return err
		}
	default:
		if err := e.remove(name, info); err != nil {
			return err
		}
	}
	if err := e.root.Mkdir(name, 0o755); err != nil {
		return e.errorf("create", name, err)
	}
	return nil
}

func (e *exporter) isEmptyDir(name string) (_ bool, err error) {
	f, err := e.root.Open(name)
	if err != nil {
		return false, e.errorf("open", name, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, e.errorf("close", name, closeErr))
		}
	}()
	_, err = f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, e.errorf("read", name, err)
	}
	return false, nil
}

// moveAside renames name, an entry under .git/refs, to the same place under
// the aside directory, so that the refs in it stay refs.
func (e *exporter) moveAside(name string) error {
	rel, err := filepath.Rel(gitPath("refs"), name)
	if err != nil {
		return fmt.Errorf("move aside %s: %w", name, err)
	}
	dest := gitPath(e.asideRef("refs/" + filepath.ToSlash(rel)))
	if err := e.ensureDirs(filepath.Dir(dest)); err != nil {
		return err
	}
	if err := e.clear(dest); err != nil {
		return err
	}
	if err := e.root.Rename(name, dest); err != nil {
		return e.errorf("move aside", name, err)
	}
	return nil
}

// fileState is what readRegular found.
type fileState int

const (
	fileMissing fileState = iota
	fileRegular
	// fileOther is something other than a regular file within the bound,
	// or anything under a parent that isn't a real directory.
	fileOther
)

func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// lstatPlain looks at name without following a symlink in it, not even one
// that stays inside root.
func lstatPlain(root *os.Root, name string) (fs.FileInfo, fileState, error) {
	parts := strings.Split(name, string(filepath.Separator))
	for i := 1; i < len(parts); i++ {
		dir := filepath.Join(parts[:i]...)
		info, err := root.Lstat(dir)
		switch {
		case isMissing(err):
			return nil, fileMissing, nil
		case err != nil:
			return nil, fileMissing, fmt.Errorf("check %s: %w", dir, err)
		case !info.IsDir():
			return nil, fileOther, nil
		}
	}
	info, err := root.Lstat(name)
	switch {
	case isMissing(err):
		return nil, fileMissing, nil
	case err != nil:
		return nil, fileMissing, fmt.Errorf("check %s: %w", name, err)
	case info.Mode().IsRegular():
		return info, fileRegular, nil
	}
	return info, fileOther, nil
}

// readRegular reads name when it is a regular file of at most limit bytes
// under real directories.
func readRegular(root *os.Root, name string, limit int64) (_ []byte, _ fileState, err error) {
	info, state, err := lstatPlain(root, name)
	if err != nil || state != fileRegular {
		return nil, state, err
	}
	if info.Size() > limit {
		return nil, fileOther, nil
	}
	f, err := root.OpenFile(name, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, fileMissing, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", name, closeErr))
		}
	}()
	opened, err := f.Stat()
	if err != nil {
		return nil, fileMissing, fmt.Errorf("check %s: %w", name, err)
	}
	if !opened.Mode().IsRegular() {
		return nil, fileOther, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fileMissing, fmt.Errorf("read %s: %w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, fileOther, nil
	}
	return data, fileRegular, nil
}

// readMirrorHead reads what the mirror's .git says HEAD is: .git/HEAD, then
// the loose ref it names or, when that is missing, its line in packed-refs.
// Only full object IDs count.
func readMirrorHead(root *os.Root) (mirrorHead, error) {
	data, state, err := readRegular(root, gitPath("HEAD"), maxRefFileBytes)
	if err != nil || state != fileRegular {
		return mirrorHead{}, err
	}
	line := strings.TrimSuffix(string(data), "\n")
	if validObjectID(line) {
		return mirrorHead{commit: line}, nil
	}
	ref, ok := strings.CutPrefix(line, "ref: ")
	if !ok || !validRefPath(ref) {
		return mirrorHead{}, nil
	}
	head := mirrorHead{ref: ref}
	data, state, err = readRegular(root, gitPath(ref), maxRefFileBytes)
	switch {
	case err != nil:
		return head, err
	case state == fileRegular:
		if id := strings.TrimSuffix(string(data), "\n"); validObjectID(id) {
			head.commit = id
		}
		return head, nil
	case state == fileOther:
		return head, nil
	}
	packed, ok, err := readPackedRefs(root)
	if err != nil || !ok {
		return head, err
	}
	head.commit = packed.ids[ref]
	return head, nil
}

// validRefPath reports whether ref is a ref name sync may treat as a path
// under .git.
func validRefPath(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") || len(ref) > maxPathBytes || strings.ContainsAny(ref, "\\:\x00") {
		return false
	}
	for part := range strings.SplitSeq(ref, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// packedRefs is a parsed .git/packed-refs.
type packedRefs struct {
	lines []string
	ids   map[string]string
}

// readPackedRefs reads .git/packed-refs. ok is false when something is there
// that isn't a regular file of at most maxPackedRefsBytes in the packed-refs
// format.
func readPackedRefs(root *os.Root) (packedRefs, bool, error) {
	data, state, err := readRegular(root, gitPath("packed-refs"), maxPackedRefsBytes)
	switch {
	case err != nil:
		return packedRefs{}, false, err
	case state == fileMissing:
		return packedRefs{ids: map[string]string{}}, true, nil
	case state == fileOther:
		return packedRefs{}, false, nil
	}
	p, ok := parsePackedRefs(string(data))
	return p, ok, nil
}

func parsePackedRefs(text string) (packedRefs, bool) {
	p := packedRefs{ids: map[string]string{}}
	if text == "" {
		return p, true
	}
	body, ok := strings.CutSuffix(text, "\n")
	if !ok {
		return packedRefs{}, false
	}
	p.lines = strings.Split(body, "\n")
	var entry bool
	for i, line := range p.lines {
		switch {
		case strings.HasPrefix(line, "#"):
			if i != 0 {
				return packedRefs{}, false
			}
		case strings.HasPrefix(line, "^"):
			if !entry || !validObjectID(line[1:]) {
				return packedRefs{}, false
			}
			entry = false
		default:
			id, name, found := strings.Cut(line, " ")
			if !found || !validObjectID(id) || !validRefPath(name) {
				return packedRefs{}, false
			}
			p.ids[name] = id
			entry = true
		}
	}
	return p, true
}

// without returns the text of p without the refs names and their peeled
// lines.
func (p packedRefs) without(names []string) string {
	var (
		b    strings.Builder
		skip bool
	)
	for _, line := range p.lines {
		switch {
		case strings.HasPrefix(line, "^"):
		case strings.HasPrefix(line, "#"):
			skip = false
		default:
			_, name, _ := strings.Cut(line, " ")
			skip = slices.Contains(names, name)
		}
		if !skip {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
