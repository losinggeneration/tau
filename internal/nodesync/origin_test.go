package nodesync

import (
	"bytes"
	"context"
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

func (h *harness) fetch(root Root) fetchOutcome {
	var out fetchOutcome
	ctx := h.t.Context()
	out.serveErr = h.connect(ctx, func(conn io.ReadWriter) {
		out.report, out.err = Fetch(ctx, conn, h.origin, root)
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
	applied := runGit(t, target, "rev-parse", appliedRef)

	second := h.mustPush(Root{Dir: src, Target: target})

	r := second[0]
	assert.True(t, r.Unchanged)
	assert.Zero(t, r.Bytes)
	assert.Zero(t, r.Files)
	assert.Empty(t, r.Captured)
	assert.Equal(t, first[0].Snapshot, r.Snapshot)
	assert.Equal(t, before, stat())
	assert.Equal(t, applied, runGit(t, target, "rev-parse", appliedRef))
}

func TestSnapshotIDIsStable(t *testing.T) {
	requireGit(t)
	src := newOriginRepo(t)
	writeFile(t, src, "README.md", "changed\n")
	writeFile(t, src, "new.txt", "new\n")
	storeDir := filepath.Join(t.TempDir(), "store")
	build := func() string {
		proj, err := openProject(t.Context(), src)
		require.NoError(t, err)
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
			cause: "isn't in a git repository",
		},
		"subdirectory": {
			setup: func(t *testing.T) string { return filepath.Join(newOriginRepo(t), "src") },
			cause: "is inside the git work tree",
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
	assert.Equal(t, "refs/tau/captured/"+r.Captured+"\n",
		runGit(t, target, "for-each-ref", "--format=%(refname)", "refs/tau/captured/"))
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
