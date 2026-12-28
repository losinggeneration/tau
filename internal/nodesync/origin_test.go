package nodesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type grantCall struct {
	project string
	roots   []string
}

// harness connects Push and Fetch to a Server in the same process.
type harness struct {
	t      *testing.T
	origin Origin
	server *Server
	// serveCtx, when set, replaces the context Serve runs with.
	serveCtx context.Context

	mu     sync.Mutex
	inUse  error
	grants []grantCall
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	requireGit(t)
	h := &harness{t: t, origin: Origin{StoreDir: filepath.Join(t.TempDir(), "store"), Node: "node1"}}
	h.server = &Server{
		StateDir: filepath.Join(t.TempDir(), "state"),
		InUse: func(context.Context, string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.inUse
		},
		Grant: func(_ context.Context, project string, roots []string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.grants = append(h.grants, grantCall{project: project, roots: roots})
			return nil
		},
	}
	return h
}

func (h *harness) setInUse(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.inUse = err
}

func (h *harness) grantCalls() []grantCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.grants)
}

// connect runs Serve on one end of an in-memory stream while fn uses the
// other, then closes the stream and returns Serve's error.
func (h *harness) connect(ctx context.Context, fn func(conn io.ReadWriter)) error {
	serveCtx := ctx
	if h.serveCtx != nil {
		serveCtx = h.serveCtx
	}
	serverIn, originOut := io.Pipe()
	originIn, serverOut := io.Pipe()
	var (
		wg       sync.WaitGroup
		serveErr error
	)
	wg.Go(func() {
		serveErr = h.server.Serve(serveCtx, serverIn, serverOut)
		assert.NoError(h.t, serverOut.Close())
		assert.NoError(h.t, serverIn.Close())
	})
	fn(struct {
		io.Reader
		io.Writer
	}{originIn, originOut})
	assert.NoError(h.t, originOut.Close())
	assert.NoError(h.t, originIn.Close())
	wg.Wait()
	return serveErr
}

type pushOutcome struct {
	reports  []RootReport
	err      error
	serveErr error
}

func (h *harness) push(ctx context.Context, roots ...Root) pushOutcome {
	var out pushOutcome
	out.serveErr = h.connect(ctx, func(conn io.ReadWriter) {
		out.reports, out.err = Push(ctx, conn, h.origin, roots)
	})
	return out
}

// mustPush pushes and requires both ends to succeed.
func (h *harness) mustPush(roots ...Root) []RootReport {
	h.t.Helper()
	out := h.push(h.t.Context(), roots...)
	require.NoError(h.t, out.err)
	require.NoError(h.t, out.serveErr)
	require.Len(h.t, out.reports, len(roots))
	return out.reports
}

type fetchOutcome struct {
	report   RootReport
	err      error
	serveErr error
}

// fetch fetches the newest captured snapshot of root.
func (h *harness) fetch(root Root) fetchOutcome {
	return h.fetchCapture(root, "")
}

// fetchCapture fetches the captured snapshot of root that name names.
func (h *harness) fetchCapture(root Root, name string) fetchOutcome {
	var out fetchOutcome
	ctx := h.t.Context()
	out.serveErr = h.connect(ctx, func(conn io.ReadWriter) {
		out.report, out.err = Fetch(ctx, conn, h.origin, root, name)
	})
	return out
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func readFile(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, rel))
	require.NoError(t, err)
	return string(data)
}

// newOriginRepo returns a repository on branch main with one commit.
func newOriginRepo(t *testing.T) string {
	t.Helper()
	requireGit(t)
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	writeFile(t, dir, ".gitignore", "*.log\nbuild/\n")
	writeFile(t, dir, "README.md", "hello\n")
	writeFile(t, dir, "src/main.go", "package main\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "initial")
	return dir
}

func newTarget(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "mirror")
}

// treeFiles maps each file and symlink under dir, except the top-level
// .git, to its content or link target.
func treeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		switch {
		case rel == ".git" && d.IsDir():
			return filepath.SkipDir
		case d.IsDir():
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			files[rel] = "symlink:" + target
			return err
		}
		data, err := os.ReadFile(path)
		files[rel] = string(data)
		return err
	})
	require.NoError(t, err)
	return files
}

func without(files map[string]string, names ...string) map[string]string {
	out := map[string]string{}
	for name, content := range files {
		if !slices.Contains(names, name) {
			out[name] = content
		}
	}
	return out
}

func TestPushCreatesMirrorMatchingOrigin(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "README.md", "changed\n")
	require.NoError(t, os.Remove(filepath.Join(src, "src", "main.go")))
	writeFile(t, src, "new.txt", "new\n")
	writeFile(t, src, "debug.log", "ignored\n")
	target := newTarget(t)

	reports := h.mustPush(Root{Dir: src, Target: target})

	r := reports[0]
	assert.Equal(t, src, r.Dir)
	assert.Equal(t, target, r.Target)
	assert.True(t, validObjectID(r.Snapshot))
	assert.False(t, r.Unchanged)
	assert.Positive(t, r.Bytes)
	assert.Equal(t, 3, r.Files)
	assert.Empty(t, r.Captured)
	assert.Equal(t, without(treeFiles(t, src), "debug.log"), treeFiles(t, target))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Equal(t, "main\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.Equal(t, runGit(t, src, "status", "--porcelain"), runGit(t, target, "status", "--porcelain"))
	assert.NotContains(t, runGit(t, target, "config", "--list", "--local"), "remote.")
}

func TestPushHonorsOriginIgnoreRules(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, ".git/info/exclude", "local-only.txt\nnotes.local\n")
	globalIgnore := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "git", "ignore")
	writeFile(t, filepath.Dir(globalIgnore), "ignore", "global-only.txt\n")
	t.Cleanup(func() { assert.NoError(t, os.Remove(globalIgnore)) })
	writeFile(t, src, "debug.log", "ignored by .gitignore\n")
	writeFile(t, src, "local-only.txt", "ignored by info/exclude\n")
	writeFile(t, src, "global-only.txt", "ignored by the global file\n")
	writeFile(t, src, "notes.local", "included\n")
	target := newTarget(t)

	h.mustPush(Root{Dir: src, Target: target, Include: []string{"notes.local"}})

	files := treeFiles(t, target)
	assert.NotContains(t, files, "debug.log")
	assert.NotContains(t, files, "local-only.txt")
	assert.NotContains(t, files, "global-only.txt")
	assert.Equal(t, "included\n", files["notes.local"])
	status := runGit(t, target, "status", "--porcelain")
	assert.NotContains(t, status, "notes.local")
	assert.Equal(t, runGit(t, src, "status", "--porcelain"), status)
}

func TestPushSendsIncludedPathsAndTheirRemovals(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "build/a.txt", "a\n")
	writeFile(t, src, "build/sub/b.txt", "b\n")
	writeFile(t, src, "app.log", "log\n")
	target := newTarget(t)
	root := Root{Dir: src, Target: target, Include: []string{"build/", "app.log", "build"}}

	h.mustPush(root)
	assert.Equal(t, "a\n", readFile(t, target, "build/a.txt"))
	assert.Equal(t, "b\n", readFile(t, target, "build/sub/b.txt"))
	assert.Equal(t, "log\n", readFile(t, target, "app.log"))

	require.NoError(t, os.Remove(filepath.Join(src, "build", "a.txt")))
	reports := h.mustPush(root)
	assert.Empty(t, reports[0].Captured)
	assert.NoFileExists(t, filepath.Join(target, "build", "a.txt"))
	assert.Equal(t, "b\n", readFile(t, target, "build/sub/b.txt"))
}

func TestPushLeavesTargetIgnoredFilesAlone(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	h.mustPush(Root{Dir: src, Target: target})
	writeFile(t, target, "cache.log", "the target's own\n")

	writeFile(t, src, "README.md", "changed\n")
	reports := h.mustPush(Root{Dir: src, Target: target})

	assert.Empty(t, reports[0].Captured)
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
	assert.Equal(t, "the target's own\n", readFile(t, target, "cache.log"))
}

func TestPushOfUnchangedTreeWritesNothing(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "new.txt", "untracked\n")
	target := newTarget(t)
	first := h.mustPush(Root{Dir: src, Target: target})

	watched := []string{"README.md", "new.txt", ".git/index", ".git/HEAD", ".git/info/exclude", ".git/refs/heads/main", ".git/config"}
	stat := func() map[string]int64 {
		times := map[string]int64{}
		for _, rel := range watched {
			info, err := os.Stat(filepath.Join(target, rel))
			require.NoError(t, err)
			times[rel] = info.ModTime().UnixNano()
		}
		return times
	}
	before := stat()
	applied := runState(t, h, target, "rev-parse", appliedRef)

	second := h.mustPush(Root{Dir: src, Target: target})

	r := second[0]
	assert.True(t, r.Unchanged)
	assert.Zero(t, r.Bytes)
	assert.Zero(t, r.Files)
	assert.Empty(t, r.Captured)
	assert.Equal(t, first[0].Snapshot, r.Snapshot)
	assert.Equal(t, before, stat())
	assert.Equal(t, applied, runState(t, h, target, "rev-parse", appliedRef))
}

func TestSnapshotIDIsStable(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	writeFile(t, src, "README.md", "changed\n")
	writeFile(t, src, "new.txt", "new\n")
	storeDir := filepath.Join(t.TempDir(), "store")
	build := func() string {
		proj := originOpenProject(t, storeDir, src)
		st, err := openStore(t.Context(), storeDir, proj)
		require.NoError(t, err)
		snap, err := st.buildSnapshot(t.Context(), proj, []string{})
		require.NoError(t, err)
		return snap.id
	}
	assert.Equal(t, build(), build())
}

func TestPushAfterSmallChangeSendsSmallPack(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	rng := rand.New(rand.NewPCG(3, 4))
	data := make([]byte, 64<<10)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	writeFile(t, src, "data.bin", string(data))
	target := newTarget(t)
	first := h.mustPush(Root{Dir: src, Target: target})

	writeFile(t, src, "README.md", "a small change\n")
	second := h.mustPush(Root{Dir: src, Target: target})

	assert.Equal(t, 1, second[0].Files)
	assert.Positive(t, second[0].Bytes)
	assert.Less(t, second[0].Bytes*10, first[0].Bytes)
}

func TestPushFollowsBranchAndDetachedHead(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)

	runGit(t, src, "branch", "-m", "main", "feature")
	reports := h.mustPush(root)
	assert.False(t, reports[0].Unchanged)
	assert.Equal(t, "feature\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.Equal(t, "refs/heads/feature\n", runGit(t, target, "for-each-ref", "--format=%(refname)", "refs/heads/"))

	runGit(t, src, "checkout", "-q", "--detach")
	reports = h.mustPush(root)
	assert.False(t, reports[0].Unchanged)
	_, err := projectGit(target).run(t.Context(), "symbolic-ref", "-q", "HEAD")
	assert.Equal(t, 1, exitCode(err), "target HEAD should be detached")
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Empty(t, runGit(t, target, "for-each-ref", "refs/heads/"))
}

func TestPushMovesTargetHeadAfterOriginCommit(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)

	writeFile(t, src, "feature.go", "package main\n")
	runGit(t, src, "add", "feature.go")
	runGit(t, src, "commit", "-q", "-m", "feature")
	h.mustPush(root)

	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Empty(t, runGit(t, target, "status", "--porcelain"))
}

// removeLooseObject deletes the loose object file of id in repo, and fails
// when git keeps the object some other way.
func removeLooseObject(t *testing.T, repo, id string) {
	t.Helper()
	path := filepath.Join(repo, ".git", "objects", id[:2], id[2:])
	require.FileExists(t, path, "object %s isn't a loose object", id)
	require.NoError(t, os.Remove(path))
}

func TestPushAfterTheBasesTreeIsGone(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	tree := strings.TrimSpace(runGit(t, src, "rev-parse", "HEAD^{tree}"))

	// The snapshot of the clean tree shares HEAD's tree, which only the
	// project holds. Rewriting the commit leaves that tree unreachable, as
	// a recreated or pruned project would.
	writeFile(t, src, "README.md", "rewritten\n")
	runGit(t, src, "commit", "-q", "-a", "--amend", "-m", "rewritten")
	removeLooseObject(t, src, tree)
	writeFile(t, src, "src/main.go", "package main // changed\n")

	out := h.push(t.Context(), root)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
}

func objectFiles(t *testing.T, repo string) []string {
	t.Helper()
	var files []string
	root := filepath.Join(repo, ".git", "objects")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	})
	require.NoError(t, err)
	return files
}

func TestPushLeavesOriginRepositoryUntouched(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "README.md", "stashed\n")
	runGit(t, src, "stash", "-q")
	writeFile(t, src, "README.md", "staged\n")
	runGit(t, src, "add", "README.md")
	writeFile(t, src, "src/main.go", "package main // unstaged\n")
	writeFile(t, src, "new.txt", "untracked\n")
	snapshotOrigin := func() []string {
		return []string{
			readFile(t, src, ".git/index"),
			runGit(t, src, "for-each-ref"),
			runGit(t, src, "stash", "list"),
			strings.Join(objectFiles(t, src), "\n"),
		}
	}
	before := snapshotOrigin()

	h.mustPush(Root{Dir: src, Target: newTarget(t)})

	assert.Equal(t, before, snapshotOrigin())
}

func TestPushRefusesUnsupportedProjects(t *testing.T) {
	requireGit(t)
	cases := map[string]struct {
		setup func(t *testing.T) string
		cause string
	}{
		"not a repository": {
			setup: func(t *testing.T) string { return t.TempDir() },
			cause: "isn't the top of a git work tree",
		},
		"subdirectory": {
			setup: func(t *testing.T) string { return filepath.Join(newOriginRepo(t), "src") },
			cause: "isn't the top of a git work tree",
		},
		"no commits": {
			setup: func(t *testing.T) string {
				dir := t.TempDir()
				runGit(t, dir, "init", "-q")
				return dir
			},
			cause: "has no commits",
		},
		"gitlink": {
			setup: func(t *testing.T) string {
				dir := newOriginRepo(t)
				nested := filepath.Join(dir, "vendor", "lib")
				require.NoError(t, os.MkdirAll(nested, 0o755))
				runGit(t, nested, "init", "-q")
				writeFile(t, nested, "lib.go", "package lib\n")
				runGit(t, nested, "add", "lib.go")
				runGit(t, nested, "commit", "-q", "-m", "lib")
				return dir
			},
			cause: "vendor/lib is a submodule or nested repository",
		},
		"filter": {
			setup: func(t *testing.T) string {
				dir := newOriginRepo(t)
				writeFile(t, dir, ".gitattributes", "*.bin filter=lfs\n")
				writeFile(t, dir, "model.bin", "weights\n")
				return dir
			},
			cause: `model.bin uses the git filter "lfs"`,
		},
		"shallow": {
			setup: func(t *testing.T) string {
				src := newOriginRepo(t)
				writeFile(t, src, "second.txt", "second\n")
				runGit(t, src, "add", "second.txt")
				runGit(t, src, "commit", "-q", "-m", "second")
				dir := filepath.Join(t.TempDir(), "shallow")
				runGit(t, src, "clone", "-q", "--depth", "1", "file://"+src, dir)
				return dir
			},
			cause: "shallow",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			out := h.push(t.Context(), Root{Dir: tc.setup(t), Target: newTarget(t)})
			e := requireCode(t, out.err, CodeUnsupportedProject)
			assert.Contains(t, e.Message, tc.cause)
			assert.Empty(t, out.reports)
		})
	}
}

func TestPushRefusesBadIncludes(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	for _, include := range []string{"/etc/passwd", "../outside", "a/../../outside", ".git", ".git/config", "sub/.GIT/hooks", ""} {
		out := h.push(t.Context(), Root{Dir: src, Target: newTarget(t), Include: []string{include}})
		requireCode(t, out.err, CodeInvalidRequest)
		require.NoError(t, out.serveErr)
	}
}

func TestPushTwoRootsGrantsAccess(t *testing.T) {
	h := newHarness(t)
	project, lib := newOriginRepo(t), newOriginRepo(t)
	writeFile(t, lib, "lib.go", "package lib\n")
	projectTarget, libTarget := newTarget(t), newTarget(t)

	reports := h.mustPush(Root{Dir: project, Target: projectTarget}, Root{Dir: lib, Target: libTarget})

	assert.Equal(t, lib, reports[1].Dir)
	assert.Equal(t, treeFiles(t, project), treeFiles(t, projectTarget))
	assert.Equal(t, treeFiles(t, lib), treeFiles(t, libTarget))
	assert.Equal(t, []grantCall{{project: projectTarget, roots: []string{libTarget}}}, h.grantCalls())

	h.mustPush(Root{Dir: project, Target: projectTarget})
	calls := h.grantCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, projectTarget, calls[1].project)
	assert.NotNil(t, calls[1].roots)
	assert.Empty(t, calls[1].roots)
}

// recordingConn fails reads and records writes.
type recordingConn struct {
	written bytes.Buffer
}

func (c *recordingConn) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func (c *recordingConn) Write(p []byte) (int, error) { return c.written.Write(p) }

func TestPushRefusesOverlappingRootsBeforeSending(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	lib := newOriginRepo(t)
	origin := Origin{StoreDir: filepath.Join(t.TempDir(), "store"), Node: "node1"}
	target := newTarget(t)
	for name, roots := range map[string][]Root{
		"same directory":   {{Dir: src, Target: target}, {Dir: src, Target: newTarget(t)}},
		"nested directory": {{Dir: src, Target: target}, {Dir: filepath.Join(src, "src"), Target: newTarget(t)}},
		"nested target":    {{Dir: src, Target: target}, {Dir: lib, Target: filepath.Join(target, "lib")}},
		"relative target":  {{Dir: src, Target: "mirror"}},
		"no roots":         {},
	} {
		var conn recordingConn
		_, err := Push(t.Context(), &conn, origin, roots)
		requireCode(t, err, CodeInvalidRequest)
		assert.Zero(t, conn.written.Len(), name)
	}
}

func TestPushRefusesBadNodeNames(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	for _, node := range []string{"", "Upper", "-dash", "a..b", "node.lock", strings.Repeat("a", 64)} {
		var conn recordingConn
		origin := Origin{StoreDir: filepath.Join(t.TempDir(), "store"), Node: node}
		_, err := Push(t.Context(), &conn, origin, []Root{{Dir: src, Target: newTarget(t)}})
		requireCode(t, err, CodeInvalidRequest)
		assert.Zero(t, conn.written.Len(), node)
	}
}

func TestFetchBringsTargetChangesBack(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "wip.txt", "origin work\n")
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "README.md", "edited on the target\n")
	writeFile(t, target, "result.txt", "made on the target\n")
	originState := func() []string {
		return []string{
			readFile(t, src, ".git/index"),
			runGit(t, src, "rev-parse", "HEAD"),
			runGit(t, src, "for-each-ref", "refs/heads/"),
			runGit(t, src, "status", "--porcelain"),
		}
	}
	beforeFiles, beforeState := treeFiles(t, src), originState()

	out := h.fetch(root)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	r := out.report
	require.NotEmpty(t, r.Captured)
	assert.Equal(t, "refs/tau/node1/"+r.Captured, r.Fetched)
	assert.Positive(t, r.Bytes)
	assert.Equal(t, strings.TrimSpace(runGit(t, src, "rev-parse", r.Fetched)), r.Snapshot)
	assert.Equal(t, "edited on the target\n", runGit(t, src, "show", r.Fetched+":README.md"))
	assert.Equal(t, "made on the target\n", runGit(t, src, "show", r.Fetched+":result.txt"))
	assert.Equal(t, "origin work\n", runGit(t, src, "show", r.Fetched+":wip.txt"))
	assert.Equal(t, beforeFiles, treeFiles(t, src))
	assert.Equal(t, beforeState, originState())

	again := h.fetch(root)
	require.NoError(t, again.err)
	assert.Equal(t, r.Captured, again.report.Captured)
	assert.Equal(t, r.Fetched, again.report.Fetched)
	assert.Equal(t, []string{capturedPrefix + r.Captured}, capturedRefs(t, h, target))
}

func TestFetchWithNothingCaptured(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	root := Root{Dir: src, Target: newTarget(t)}
	h.mustPush(root)

	out := h.fetch(root)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	assert.Empty(t, out.report.Fetched)
	assert.Empty(t, out.report.Captured)
	assert.Empty(t, runGit(t, src, "for-each-ref", "refs/tau/"))
}

func TestFetchAfterSmallChangeReceivesSmallPack(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	rng := rand.New(rand.NewPCG(5, 6))
	data := make([]byte, 64<<10)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	writeFile(t, src, "data.bin", string(data))
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "README.md", "a small change on the target\n")

	out := h.fetch(root)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	require.NotEmpty(t, out.report.Fetched)
	assert.Positive(t, out.report.Bytes)
	assert.Less(t, out.report.Bytes*10, int64(len(data)))
	assert.Equal(t, "a small change on the target\n", runGit(t, src, "show", out.report.Fetched+":README.md"))
	assert.Equal(t, string(data), runGit(t, src, "show", out.report.Fetched+":data.bin"))
}

func TestFetchStopsAtByteLimit(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "result.txt", strings.Repeat("target output\n", 100))
	limit := maxFetchBytes
	maxFetchBytes = 16
	t.Cleanup(func() { maxFetchBytes = limit })

	out := h.fetch(root)

	requireCode(t, out.err, CodeFailed)
	assert.ErrorContains(t, out.err, "larger than 16 bytes")
	assert.Empty(t, out.report.Fetched)
	assert.Empty(t, runGit(t, src, "for-each-ref", "refs/tau/"))
}

func TestPushReturnsWhenContextIsCancelled(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	out := h.push(ctx, Root{Dir: src, Target: newTarget(t)})

	assert.ErrorIs(t, out.err, context.Canceled)
	assert.Empty(t, out.reports)
}

// pushRefused pushes roots over a connection that records writes and
// requires Push to fail with code before writing anything.
func pushRefused(t *testing.T, code string, roots ...Root) *Error {
	t.Helper()
	var conn recordingConn
	origin := Origin{StoreDir: filepath.Join(t.TempDir(), "store"), Node: "node1"}
	_, err := Push(t.Context(), &conn, origin, roots)
	e := requireCode(t, err, code)
	assert.Zero(t, conn.written.Len(), "Push wrote to the connection before refusing")
	return e
}

// originOpenProject opens the project at dir with its private git
// directory under storeDir, and closes it when the test ends.
func originOpenProject(t *testing.T, storeDir, dir string) *project {
	t.Helper()
	proj, err := openProject(t.Context(), storeDir, dir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, proj.close()) })
	return proj
}

// buildTestSnapshot builds a snapshot of dir in a new store.
func buildTestSnapshot(t *testing.T, dir string) (*store, snapshot) {
	t.Helper()
	storeDir := filepath.Join(t.TempDir(), "store")
	proj := originOpenProject(t, storeDir, dir)
	st, err := openStore(t.Context(), storeDir, proj)
	require.NoError(t, err)
	snap, err := st.buildSnapshot(t.Context(), proj, nil)
	require.NoError(t, err)
	return st, snap
}

func snapshotBlob(t *testing.T, st *store, id, path string) string {
	t.Helper()
	out, err := st.git.run(t.Context(), "cat-file", "blob", id+":"+path)
	require.NoError(t, err)
	return string(out)
}

// removeInfoExclude removes the repository's info/exclude, which git init
// usually creates, and returns its path.
func removeInfoExclude(t *testing.T, repo string) string {
	t.Helper()
	path := filepath.Join(repo, ".git", "info", "exclude")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		require.NoError(t, err)
	}
	return path
}

// moveAndLink moves path elsewhere and leaves a symlink to it.
func moveAndLink(t *testing.T, path string) {
	t.Helper()
	moved := filepath.Join(t.TempDir(), filepath.Base(path))
	require.NoError(t, os.Rename(path, moved))
	require.NoError(t, os.Symlink(moved, path))
}

// scriptedConn answers reads from r and records writes.
type scriptedConn struct {
	r       io.Reader
	written bytes.Buffer
}

func (c *scriptedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (c *scriptedConn) Write(p []byte) (int, error) { return c.written.Write(p) }

// sentRequests decodes the requests among the lines the origin wrote. It
// suits fetches, where the origin writes no pack data.
func sentRequests(written []byte) []request {
	var reqs []request
	for line := range bytes.Lines(written) {
		var req request
		if err := json.Unmarshal(line, &req); err == nil && req.Op != "" {
			reqs = append(reqs, req)
		}
	}
	return reqs
}

func TestPushRefusesSpecialInfoExclude(t *testing.T) {
	requireGit(t)
	for name, plant := range map[string]func(t *testing.T, path string){
		"symlink to a file outside the repository": func(t *testing.T, path string) {
			secret := filepath.Join(t.TempDir(), "id_ed25519")
			require.NoError(t, os.WriteFile(secret, []byte("PRIVATE KEY\n"), 0o600))
			require.NoError(t, os.Symlink(secret, path))
		},
		"directory": func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0o755))
		},
	} {
		t.Run(name, func(t *testing.T) {
			src := newOriginRepo(t)
			exclude := removeInfoExclude(t, src)
			plant(t, exclude)

			e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

			assert.Contains(t, e.Message, exclude)
		})
	}
}

func TestExcludeTextPutsRepositoryRulesLast(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	writeFile(t, src, ".git/info/exclude", "cache\n")
	globalIgnore := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "git", "ignore")
	writeFile(t, filepath.Dir(globalIgnore), "ignore", "!cache\n")
	t.Cleanup(func() { assert.NoError(t, os.Remove(globalIgnore)) })
	writeFile(t, src, "cache", "cached\n")
	require.Contains(t, runGit(t, src, "status", "--porcelain", "--ignored", "--", "cache"), "!! cache")
	proj := originOpenProject(t, filepath.Join(t.TempDir(), "store"), src)

	text, err := proj.excludeText(t.Context())

	require.NoError(t, err)
	scratch := t.TempDir()
	_, err = isolatedGit(scratch).run(t.Context(), "init", "-q")
	require.NoError(t, err)
	writeFile(t, scratch, ".git/info/exclude", text)
	writeFile(t, scratch, "cache", "cached\n")
	status, err := isolatedGit(scratch).run(t.Context(), "status", "--porcelain", "--ignored", "--", "cache")
	require.NoError(t, err)
	assert.Contains(t, string(status), "!! cache", "the merged rules should ignore cache: %q", text)
}

func TestSnapshotIgnoresIndexFlags(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	runGit(t, src, "update-index", "--assume-unchanged", "README.md")
	runGit(t, src, "update-index", "--skip-worktree", "src/main.go")
	writeFile(t, src, "README.md", "edited behind assume-unchanged\n")
	writeFile(t, src, "src/main.go", "package main // edited behind skip-worktree\n")
	index := readFile(t, src, ".git/index")

	st, snap := buildTestSnapshot(t, src)

	assert.Equal(t, "edited behind assume-unchanged\n", snapshotBlob(t, st, snap.id, "README.md"))
	assert.Equal(t, "package main // edited behind skip-worktree\n", snapshotBlob(t, st, snap.id, "src/main.go"))
	assert.Equal(t, index, readFile(t, src, ".git/index"))
	assert.Equal(t, "h README.md\n", runGit(t, src, "ls-files", "-v", "README.md"))
	assert.Equal(t, "S src/main.go\n", runGit(t, src, "ls-files", "-v", "src/main.go"))
}

func TestPushRefusesFilterBeforeRunningIt(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	marker := filepath.Join(t.TempDir(), "filtered")
	runGit(t, src, "config", "filter.mark.clean", "touch '"+marker+"' && cat")
	writeFile(t, src, ".gitattributes", "*.dat filter=mark\n")
	writeFile(t, src, "data.dat", "data\n")

	e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

	assert.Contains(t, e.Message, `data.dat uses the git filter "mark"`)
	assert.NoFileExists(t, marker)
}

func TestSnapshotKeepsLineEndings(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	runGit(t, src, "config", "core.autocrlf", "true")
	writeFile(t, src, "dos.txt", "one\r\ntwo\r\n")

	st, snap := buildTestSnapshot(t, src)

	assert.Equal(t, "one\r\ntwo\r\n", snapshotBlob(t, st, snap.id, "dos.txt"))
}

func TestPushRefusesPlantedCommondir(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	planted := filepath.Join(t.TempDir(), "planted.git")
	runGit(t, src, "clone", "-q", "--bare", src, planted)
	marker := filepath.Join(t.TempDir(), "ran")
	// The runner overrides core.fsmonitor and core.hooksPath, but not a
	// filter, which git add runs from the configuration it reads.
	runGit(t, planted, "config", "filter.planted.clean", "touch '"+marker+"' && cat")
	runGit(t, planted, "config", "core.bare", "false")
	writeFile(t, planted, "info/attributes", "* filter=planted\n")
	writeFile(t, src, ".git/commondir", planted+"\n")

	e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

	assert.Contains(t, e.Message, "commondir")
	assert.NoFileExists(t, marker)
}

func TestPushRefusesBorrowedObjectsAndRefs(t *testing.T) {
	requireGit(t)
	cases := map[string]struct {
		plant func(t *testing.T, gitDir string)
		cause string
	}{
		"alternates": {
			plant: func(t *testing.T, gitDir string) {
				other := newOriginRepo(t)
				writeFile(t, gitDir, "objects/info/alternates", filepath.Join(other, ".git", "objects")+"\n")
			},
			cause: "alternates",
		},
		"symlinked objects": {
			plant: func(t *testing.T, gitDir string) { moveAndLink(t, filepath.Join(gitDir, "objects")) },
			cause: "symlink",
		},
		"symlinked refs": {
			plant: func(t *testing.T, gitDir string) { moveAndLink(t, filepath.Join(gitDir, "refs")) },
			cause: "symlink",
		},
		"symlinked pack directory": {
			plant: func(t *testing.T, gitDir string) { moveAndLink(t, filepath.Join(gitDir, "objects", "pack")) },
			cause: "symlink",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			src := newOriginRepo(t)
			tc.plant(t, filepath.Join(src, ".git"))

			e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

			assert.Contains(t, e.Message, tc.cause)
		})
	}
}

func TestPushSyncsLinkedWorktree(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, src, "worktree", "add", "-q", wt)
	writeFile(t, wt, "wip.txt", "worktree work\n")
	target := newTarget(t)

	reports := h.mustPush(Root{Dir: wt, Target: target})

	assert.False(t, reports[0].Unchanged)
	assert.Equal(t, without(treeFiles(t, wt), ".git"), treeFiles(t, target))
}

func TestPushRefusesWorktreeOfAnotherRepository(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, src, "worktree", "add", "-q", wt)
	other := newOriginRepo(t)
	writeFile(t, src, ".git/worktrees/wt/commondir", filepath.Join(other, ".git")+"\n")

	e := pushRefused(t, CodeUnsupportedProject, Root{Dir: wt, Target: newTarget(t)})

	assert.Contains(t, e.Message, "isn't a worktree of")
}

func TestSnapshotNamesBranchShadowedByTag(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	runGit(t, src, "tag", "main")

	st, snap := buildTestSnapshot(t, src)

	c, err := readCommit(t.Context(), st.git, snap.id)
	require.NoError(t, err)
	meta, err := parseSnapshotMessage(c.message)
	require.NoError(t, err)
	assert.Equal(t, "main", meta.Branch)
}

func TestPushRefusesHeadOutsideBranches(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	runGit(t, src, "update-ref", "refs/x/y", "HEAD")
	runGit(t, src, "symbolic-ref", "HEAD", "refs/x/y")

	e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

	assert.Contains(t, e.Message, "refs/x/y")
}

func TestPushChecksEveryRootBeforeSending(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)

	e := pushRefused(t, CodeUnsupportedProject,
		Root{Dir: src, Target: newTarget(t)}, Root{Dir: t.TempDir(), Target: newTarget(t)})

	assert.Contains(t, e.Message, "isn't the top of a git work tree")
}

func TestFetchSendsCaptureName(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	origin := Origin{StoreDir: filepath.Join(t.TempDir(), "store"), Node: "node1"}
	root := Root{Dir: src, Target: newTarget(t)}
	name, dropped := "20261228T101500Z-0123abcd", "20261201T000000Z-89abcdef"
	conn := &scriptedConn{r: strings.NewReader(`{"tau_sync":1}` + "\n" + `{"none":true,"dropped":["` + dropped + `"]}` + "\n")}

	report, err := Fetch(t.Context(), conn, origin, root, name)

	require.NoError(t, err)
	assert.Empty(t, report.Fetched)
	assert.Equal(t, []string{dropped}, report.Dropped)
	reqs := sentRequests(conn.written.Bytes())
	require.Len(t, reqs, 1)
	assert.Equal(t, opFetch, reqs[0].Op)
	assert.Equal(t, name, reqs[0].Name)

	bad := &scriptedConn{r: strings.NewReader(`{"tau_sync":1}` + "\n" + `{"none":true,"dropped":["../x"]}` + "\n")}
	_, err = Fetch(t.Context(), bad, origin, root, "")
	requireCode(t, err, CodeFailed)

	for _, invalid := range []string{"latest", "../../etc/passwd", name + "\n"} {
		var refused recordingConn
		_, err := Fetch(t.Context(), &refused, origin, root, invalid)
		requireCode(t, err, CodeInvalidRequest)
		assert.Zero(t, refused.written.Len(), invalid)
	}
}

func TestFetchSkipsBaseWithMissingObjects(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	writeFile(t, src, "untracked.txt", "only in a loose object of the project\n")
	blob := strings.TrimSpace(runGit(t, src, "hash-object", "-w", "untracked.txt"))
	head := strings.TrimSpace(runGit(t, src, "rev-parse", "HEAD"))
	st, snap := buildTestSnapshot(t, src)
	_, err := st.git.run(t.Context(), "update-ref", sentRefPrefix+"node1", snap.id)
	require.NoError(t, err)

	bases, err := st.fetchBases(t.Context(), "node1", head)
	require.NoError(t, err)
	assert.Equal(t, []string{snap.id, head}, bases)

	require.NoError(t, os.Remove(filepath.Join(src, ".git", "objects", blob[:2], blob[2:])))
	bases, err = st.fetchBases(t.Context(), "node1", head)
	require.NoError(t, err)
	assert.Equal(t, []string{head}, bases)
}

func TestFetchSkipsBaseWhoseTreeIsGone(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	tree := strings.TrimSpace(runGit(t, src, "rev-parse", "HEAD^{tree}"))
	st, snap := buildTestSnapshot(t, src)
	_, err := st.git.run(t.Context(), "update-ref", sentRefPrefix+"node1", snap.id)
	require.NoError(t, err)
	writeFile(t, src, "README.md", "changed\n")
	runGit(t, src, "commit", "-q", "-a", "-m", "second")
	head := strings.TrimSpace(runGit(t, src, "rev-parse", "HEAD"))
	removeLooseObject(t, src, tree)

	bases, err := st.fetchBases(t.Context(), "node1", head)

	require.NoError(t, err)
	assert.Equal(t, []string{head}, bases)
}

func TestFetchAgainOffersFetchedCapture(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "result.txt", "made on the target\n")
	first := h.fetch(root)
	require.NoError(t, first.err)
	require.NoError(t, first.serveErr)
	require.NotEmpty(t, first.report.Fetched)

	var (
		written bytes.Buffer
		again   fetchOutcome
	)
	ctx := t.Context()
	again.serveErr = h.connect(ctx, func(conn io.ReadWriter) {
		rec := struct {
			io.Reader
			io.Writer
		}{conn, io.MultiWriter(conn, &written)}
		again.report, again.err = Fetch(ctx, rec, h.origin, root, first.report.Captured)
	})

	require.NoError(t, again.err)
	require.NoError(t, again.serveErr)
	assert.Equal(t, first.report.Snapshot, again.report.Snapshot)
	reqs := sentRequests(written.Bytes())
	require.Len(t, reqs, 1)
	assert.Equal(t, first.report.Captured, reqs[0].Name)
	assert.Contains(t, reqs[0].Have, first.report.Snapshot)
}

// originEnableWorktreeConfig turns on extensions.worktreeConfig in repo,
// which makes git read <git dir>/config.worktree.
func originEnableWorktreeConfig(t *testing.T, repo string) {
	t.Helper()
	runGit(t, repo, "config", "extensions.worktreeConfig", "true")
}

// originPrivateDirs lists the private git directories left in storeDir.
func originPrivateDirs(t *testing.T, storeDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(storeDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	var dirs []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), privateGitDirPrefix) {
			dirs = append(dirs, entry.Name())
		}
	}
	return dirs
}

type originEntryState struct {
	mode    fs.FileMode
	size    int64
	modTime int64
}

// originGitDirEntries records each entry directly in repo's .git.
func originGitDirEntries(t *testing.T, repo string) map[string]originEntryState {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repo, ".git"))
	require.NoError(t, err)
	states := map[string]originEntryState{}
	for _, entry := range entries {
		info, err := entry.Info()
		require.NoError(t, err)
		states[entry.Name()] = originEntryState{mode: info.Mode(), size: info.Size(), modTime: info.ModTime().UnixNano()}
	}
	return states
}

func TestPushRefusesWorktreeConfigSettings(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	originEnableWorktreeConfig(t, src)
	marker := "origin-planted-marker-7c1f"
	secret := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secret, []byte(marker+"\n"), 0o600))
	config := filepath.Join(src, ".git", "config.worktree")
	writeFile(t, src, ".git/config.worktree", "[core]\n\texcludesFile = "+secret+"\n")
	origin := Origin{StoreDir: filepath.Join(t.TempDir(), "store"), Node: "node1"}
	var conn recordingConn

	_, err := Push(t.Context(), &conn, origin, []Root{{Dir: src, Target: newTarget(t)}})

	e := requireCode(t, err, CodeUnsupportedProject)
	assert.Contains(t, e.Message, config)
	assert.Contains(t, e.Message, `"core.excludesfile"`)
	assert.Contains(t, e.Message, "per-worktree git settings")
	assert.NotContains(t, conn.written.String(), marker)
	for _, req := range sentRequests(conn.written.Bytes()) {
		assert.NotContains(t, req.Exclude, marker)
	}
	assert.Empty(t, originPrivateDirs(t, origin.StoreDir))
}

func TestPushRefusesUnreadableWorktreeConfig(t *testing.T) {
	requireGit(t)
	cases := map[string]struct {
		plant func(t *testing.T, path string)
		cause string
	}{
		"include": {
			plant: func(t *testing.T, path string) {
				require.NoError(t, os.WriteFile(path, []byte("[include]\n\tpath = /etc/gitconfig\n"), 0o644))
			},
			cause: `"include.path"`,
		},
		"unparseable": {
			plant: func(t *testing.T, path string) {
				require.NoError(t, os.WriteFile(path, []byte("[core\n"), 0o644))
			},
			cause: "git can't read",
		},
		"symlink": {
			plant: func(t *testing.T, path string) {
				clean := filepath.Join(t.TempDir(), "config.worktree")
				require.NoError(t, os.WriteFile(clean, []byte("[index]\n\tsparse = false\n"), 0o644))
				require.NoError(t, os.Symlink(clean, path))
			},
			cause: "symlink",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			src := newOriginRepo(t)
			originEnableWorktreeConfig(t, src)
			config := filepath.Join(src, ".git", "config.worktree")
			tc.plant(t, config)

			e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

			assert.Contains(t, e.Message, config)
			assert.Contains(t, e.Message, tc.cause)
		})
	}
}

func TestProjectGitUsesPrivateGitDir(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	originEnableWorktreeConfig(t, src)
	writeFile(t, src, ".git/config.worktree", "[index]\n\tsparse = false\n")
	storeDir := filepath.Join(t.TempDir(), "store")

	proj := originOpenProject(t, storeDir, src)

	assert.Equal(t, storeDir, filepath.Dir(proj.privateDir))
	assert.Contains(t, proj.git.env, "GIT_DIR="+proj.privateDir)
	assert.NotContains(t, proj.git.env, "GIT_DIR="+filepath.Join(src, ".git"))
	info, err := os.Stat(proj.privateDir)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o700), info.Mode().Perm())
	entries, err := os.ReadDir(proj.privateDir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.ElementsMatch(t, []string{"HEAD", "commondir"}, names)
	assert.Equal(t, readFile(t, src, ".git/HEAD"), readFile(t, proj.privateDir, "HEAD"))
	assert.Equal(t, filepath.Join(src, ".git")+"\n", readFile(t, proj.privateDir, "commondir"))

	st, err := openStore(t.Context(), storeDir, proj)
	require.NoError(t, err)
	snap, err := st.buildSnapshot(t.Context(), proj, nil)
	require.NoError(t, err)
	assert.Equal(t, "hello\n", snapshotBlob(t, st, snap.id, "README.md"))
	assert.NoFileExists(t, filepath.Join(proj.privateDir, "config.worktree"))
}

func TestSnapshotIgnoresWorktreeConfigWrittenAfterCheck(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	originEnableWorktreeConfig(t, src)
	writeFile(t, src, ".git/config.worktree", "[core]\n\tbare = false\n")
	storeDir := filepath.Join(t.TempDir(), "store")
	proj := originOpenProject(t, storeDir, src)
	rules := filepath.Join(t.TempDir(), "rules")
	require.NoError(t, os.WriteFile(rules, []byte("planted.txt\n"), 0o600))
	writeFile(t, src, ".git/config.worktree", "[core]\n\texcludesFile = "+rules+"\n")
	writeFile(t, src, "planted.txt", "kept\n")
	st, err := openStore(t.Context(), storeDir, proj)
	require.NoError(t, err)

	snap, err := st.buildSnapshot(t.Context(), proj, nil)

	require.NoError(t, err)
	assert.NotContains(t, snap.exclude, "planted.txt")
	assert.Equal(t, "kept\n", snapshotBlob(t, st, snap.id, "planted.txt"))
}

func TestSnapshotIgnoresWorktreeConfigWithExtensionOff(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	rules := filepath.Join(t.TempDir(), "rules")
	require.NoError(t, os.WriteFile(rules, []byte("planted.txt\n"), 0o600))
	writeFile(t, src, ".git/config.worktree", "[core]\n\texcludesFile = "+rules+"\n")
	writeFile(t, src, "planted.txt", "kept\n")

	st, snap := buildTestSnapshot(t, src)

	assert.NotContains(t, snap.exclude, "planted.txt")
	assert.Equal(t, "kept\n", snapshotBlob(t, st, snap.id, "planted.txt"))
}

func TestPushRefusesSparseCheckoutInWorktreeConfig(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	originEnableWorktreeConfig(t, src)
	writeFile(t, src, ".git/config.worktree", "[core]\n\tsparseCheckout = true\n")

	e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

	assert.Contains(t, e.Message, "uses sparse checkout")
}

func TestPushInspectsLinkedWorktreeConfig(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	originEnableWorktreeConfig(t, src)
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, src, "worktree", "add", "-q", wt)
	writeFile(t, src, ".git/config.worktree", "[alias]\n\tmainonly = status\n")
	wtGitDir := filepath.Join(src, ".git", "worktrees", "wt")
	writeFile(t, wtGitDir, "config.worktree", "[index]\n\tsparse = false\n")
	writeFile(t, wt, "wip.txt", "worktree work\n")
	target := newTarget(t)
	root := Root{Dir: wt, Target: target}

	h.mustPush(root)
	assert.Equal(t, "worktree work\n", readFile(t, target, "wip.txt"))

	writeFile(t, wtGitDir, "config.worktree", "[alias]\n\twtonly = status\n")
	out := h.push(t.Context(), root)
	e := requireCode(t, out.err, CodeUnsupportedProject)
	assert.Contains(t, e.Message, filepath.Join("worktrees", "wt", "config.worktree"))
	assert.Contains(t, e.Message, `"alias.wtonly"`)
}

func TestPushChecksHeadFile(t *testing.T) {
	requireGit(t)
	t.Run("detached", func(t *testing.T) {
		h := newHarness(t)
		src := newOriginRepo(t)
		runGit(t, src, "checkout", "-q", "--detach")
		target := newTarget(t)

		h.mustPush(Root{Dir: src, Target: target})

		assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	})
	cases := map[string]struct {
		plant func(t *testing.T, head string)
		cause string
	}{
		"symlink": {
			plant: func(t *testing.T, head string) {
				require.NoError(t, os.Remove(head))
				require.NoError(t, os.Symlink("refs/heads/main", head))
			},
			cause: "symlink",
		},
		"unknown content": {
			plant: func(t *testing.T, head string) {
				require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/main"), 0o644))
			},
			cause: `holds "ref: refs/heads/main"`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			src := newOriginRepo(t)
			head := filepath.Join(src, ".git", "HEAD")
			tc.plant(t, head)

			e := pushRefused(t, CodeUnsupportedProject, Root{Dir: src, Target: newTarget(t)})

			assert.Contains(t, e.Message, head)
			assert.Contains(t, e.Message, tc.cause)
		})
	}
}

func TestPrivateGitDirIsRemovedAfterEachRequest(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}

	h.mustPush(root)
	require.DirExists(t, h.origin.StoreDir)
	assert.Empty(t, originPrivateDirs(t, h.origin.StoreDir), "after a push")

	writeFile(t, target, "result.txt", "made on the target\n")
	out := h.fetch(root)
	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	require.NotEmpty(t, out.report.Fetched)
	assert.Empty(t, originPrivateDirs(t, h.origin.StoreDir), "after a fetch")

	writeFile(t, src, ".gitattributes", "*.bin filter=lfs\n")
	writeFile(t, src, "model.bin", "weights\n")
	refused := h.push(t.Context(), root)
	requireCode(t, refused.err, CodeUnsupportedProject)
	assert.Empty(t, originPrivateDirs(t, h.origin.StoreDir), "after a refused push")
}

func TestFetchReplacesPlantedSymbolicRef(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "result.txt", "made on the target\n")
	pushed := h.mustPush(root)
	name := pushed[0].Captured
	require.NotEmpty(t, name)
	mainID := runGit(t, src, "rev-parse", "refs/heads/main")
	dest := "refs/tau/node1/" + name
	runGit(t, src, "symbolic-ref", dest, "refs/heads/main")

	out := h.fetchCapture(root, name)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	assert.Equal(t, dest, out.report.Fetched)
	assert.Equal(t, mainID, runGit(t, src, "rev-parse", "refs/heads/main"))
	_, err := projectGit(src).run(t.Context(), "symbolic-ref", "-q", dest)
	assert.Equal(t, 1, exitCode(err), "%s should no longer be a symbolic ref", dest)
	assert.Equal(t, out.report.Snapshot+"\n", runGit(t, src, "rev-parse", dest))
	assert.Equal(t, "made on the target\n", runGit(t, src, "show", out.report.Snapshot+":result.txt"))
}

func TestFetchRefusesSymlinkedRefDirectory(t *testing.T) {
	for _, rel := range []string{"refs/tau", "refs/tau/node1"} {
		t.Run(rel, func(t *testing.T) {
			h := newHarness(t)
			src := newOriginRepo(t)
			target := newTarget(t)
			root := Root{Dir: src, Target: target}
			h.mustPush(root)
			writeFile(t, target, "result.txt", "made on the target\n")
			outside := t.TempDir()
			link := filepath.Join(src, ".git", filepath.FromSlash(rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
			require.NoError(t, os.Symlink(outside, link))

			out := h.fetch(root)

			e := requireCode(t, out.err, CodeUnsupportedProject)
			assert.Contains(t, e.Message, link)
			assert.Empty(t, out.report.Fetched)
			entries, err := os.ReadDir(outside)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestPushWithSplitIndexLeavesGitDirectoryAlone(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	runGit(t, src, "config", "core.splitIndex", "true")
	runGit(t, src, "update-index", "--split-index")
	writeFile(t, src, "staged.txt", "staged\n")
	runGit(t, src, "add", "staged.txt")
	shared, err := filepath.Glob(filepath.Join(src, ".git", "sharedindex.*"))
	require.NoError(t, err)
	require.NotEmpty(t, shared)
	before := originGitDirEntries(t, src)
	target := newTarget(t)

	h.mustPush(Root{Dir: src, Target: target})

	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
	assert.Equal(t, "staged\n", readFile(t, target, "staged.txt"))
	assert.Equal(t, before, originGitDirEntries(t, src))
}

func TestPushWithoutIndexKeepsTrackedIgnoredFiles(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "settings.local", "tracked\n")
	runGit(t, src, "add", "settings.local")
	runGit(t, src, "commit", "-q", "-m", "settings")
	writeFile(t, src, ".gitignore", "*.log\nbuild/\n*.local\n")
	index := filepath.Join(src, ".git", "index")
	require.NoError(t, os.Remove(index))
	target := newTarget(t)

	reports := h.mustPush(Root{Dir: src, Target: target})

	st := isolatedGit(filepath.Join(h.origin.StoreDir, dirKey(src)+".git"))
	blob, err := st.run(t.Context(), "cat-file", "blob", reports[0].Snapshot+":settings.local")
	require.NoError(t, err)
	assert.Equal(t, "tracked\n", string(blob))
	assert.Equal(t, "tracked\n", readFile(t, target, "settings.local"))
	assert.NoFileExists(t, index)
}
