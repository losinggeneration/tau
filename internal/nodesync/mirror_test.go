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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveRaw sends a greeting and reqs to s, and returns the replies after
// the greeting together with Serve's error.
func serveRaw(t *testing.T, s *Server, reqs ...request) ([]response, error) {
	t.Helper()
	var in bytes.Buffer
	line, err := encodeLine(hello{TauSync: protocolVersion})
	require.NoError(t, err)
	in.Write(line)
	for _, req := range reqs {
		line, err := encodeLine(req)
		require.NoError(t, err)
		in.Write(line)
	}
	var out bytes.Buffer
	serveErr := s.Serve(t.Context(), &in, &out)
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	require.NotEmpty(t, lines)
	var resps []response
	for _, l := range lines[1:] {
		var resp response
		require.NoError(t, decodeLine([]byte(l), &resp))
		resps = append(resps, resp)
	}
	return resps, serveErr
}

// serveFetch sends one fetch request to s and returns the first reply,
// ignoring the pack data after it, together with Serve's error.
func serveFetch(t *testing.T, s *Server, req request) (response, error) {
	t.Helper()
	var in bytes.Buffer
	for _, msg := range []any{hello{TauSync: protocolVersion}, req} {
		line, err := encodeLine(msg)
		require.NoError(t, err)
		in.Write(line)
	}
	var out bytes.Buffer
	serveErr := s.Serve(t.Context(), &in, &out)
	lines := strings.SplitN(out.String(), "\n", 3)
	require.GreaterOrEqual(t, len(lines), 2)
	var resp response
	require.NoError(t, decodeLine([]byte(lines[1]), &resp))
	return resp, serveErr
}

// pushResults pushes roots and returns the results the server sent, in
// order. The grant at the end of a push answers with a result too.
func pushResults(t *testing.T, h *harness, roots ...Root) []result {
	t.Helper()
	serverIn, originOut := io.Pipe()
	originIn, serverOut := io.Pipe()
	var (
		wg       sync.WaitGroup
		serveErr error
		sent     bytes.Buffer
	)
	wg.Go(func() {
		serveErr = h.server.Serve(t.Context(), serverIn, io.MultiWriter(serverOut, &sent))
		assert.NoError(t, serverOut.Close())
		assert.NoError(t, serverIn.Close())
	})
	conn := struct {
		io.Reader
		io.Writer
	}{originIn, originOut}
	_, err := Push(t.Context(), conn, h.origin, roots)
	assert.NoError(t, originOut.Close())
	assert.NoError(t, originIn.Close())
	wg.Wait()
	require.NoError(t, err)
	require.NoError(t, serveErr)
	var results []result
	for _, line := range strings.Split(strings.TrimSuffix(sent.String(), "\n"), "\n")[1:] {
		var resp response
		require.NoError(t, decodeLine([]byte(line), &resp))
		if resp.Result != nil {
			results = append(results, *resp.Result)
		}
	}
	return results
}

func realTarget(t *testing.T, target string) string {
	t.Helper()
	resolved, err := realPath(target)
	require.NoError(t, err)
	return resolved
}

// stateMirror returns the server's view of the mirror at target.
func stateMirror(t *testing.T, h *harness, target string) *mirror {
	t.Helper()
	return h.server.newMirror(realTarget(t, target))
}

// runState runs git in the repository the server keeps for target.
func runState(t *testing.T, h *harness, target string, args ...string) string {
	t.Helper()
	out, err := stateMirror(t, h, target).git.run(t.Context(), args...)
	require.NoError(t, err, "git %s", strings.Join(args, " "))
	return string(out)
}

func capturedRefs(t *testing.T, h *harness, target string) []string {
	t.Helper()
	return strings.Fields(runState(t, h, target, "for-each-ref", "--format=%(refname)", capturedPrefix))
}

// captureState captures the mirror's current state the way a request
// would, at now, and returns the capture's name.
func captureState(t *testing.T, m *mirror, now time.Time) string {
	t.Helper()
	st, err := m.readApplied(t.Context())
	require.NoError(t, err)
	tree, err := m.stage(t.Context(), st.meta.Include, "")
	require.NoError(t, err)
	c, err := m.capture(t.Context(), tree, st.captureParents(), now)
	require.NoError(t, err)
	require.True(t, c.made)
	return c.name
}

func TestPushCapturesTargetChangesBeforeOverwriting(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "build/out.txt", "origin build\n")
	target := newTarget(t)
	root := Root{Dir: src, Target: target, Include: []string{"build"}}
	h.mustPush(root)
	writeFile(t, target, "README.md", "target edit\n")
	writeFile(t, target, "scratch.txt", "target file\n")
	writeFile(t, target, "build/extra.txt", "target build\n")

	reports := h.mustPush(root)

	name := reports[0].Captured
	require.Regexp(t, capturePattern, name)
	ref := capturedPrefix + name
	assert.Equal(t, "target edit\n", runState(t, h, target, "show", ref+":README.md"))
	assert.Equal(t, "target file\n", runState(t, h, target, "show", ref+":scratch.txt"))
	assert.Equal(t, "target build\n", runState(t, h, target, "show", ref+":build/extra.txt"))
	assert.Equal(t, "origin build\n", runState(t, h, target, "show", ref+":build/out.txt"))
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
	assert.Empty(t, reports[0].Dropped)
}

func TestCaptureHasOnlyTheAppliedSnapshotAsParent(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	applied := strings.TrimSpace(runState(t, h, target, "rev-parse", appliedRef))
	writeFile(t, target, "fix.go", "package main // fixed on the target\n")
	runGit(t, target, "add", "fix.go")
	runGit(t, target, "commit", "-q", "-m", "fix on the target")
	writeFile(t, src, "README.md", "changed\n")

	reports := h.mustPush(root)

	name := reports[0].Captured
	require.Regexp(t, capturePattern, name)
	parents := strings.Fields(runState(t, h, target, "rev-list", "--parents", "-n", "1", capturedPrefix+name))
	assert.Equal(t, []string{applied}, parents[1:])
	assert.Equal(t, "package main // fixed on the target\n", runState(t, h, target, "show", capturedPrefix+name+":fix.go"))
	assert.NoFileExists(t, filepath.Join(target, "fix.go"))
}

// fiveCaptures makes keepCaptured captures of target, one second apart
// from base, and returns their names.
func fiveCaptures(t *testing.T, h *harness, target string, base time.Time) []string {
	t.Helper()
	m := stateMirror(t, h, target)
	var names []string
	for i := range keepCaptured {
		writeFile(t, target, "scratch.txt", fmt.Sprintf("version %d\n", i))
		names = append(names, captureState(t, m, base.Add(time.Duration(i)*time.Second)))
	}
	return names
}

func TestCaptureRetainsNewestFive(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	names := fiveCaptures(t, h, target, base)
	assert.True(t, strings.HasPrefix(names[0], "20260102T030405Z-"), names[0])
	writeFile(t, target, "scratch.txt", "last version\n")
	h.server.now = func() time.Time { return base.Add(time.Hour) }

	reports := h.mustPush(root)

	assert.True(t, strings.HasPrefix(reports[0].Captured, "20260102T040405Z-"), reports[0].Captured)
	assert.Equal(t, []string{names[0]}, reports[0].Dropped)
	refs := capturedRefs(t, h, target)
	assert.Len(t, refs, keepCaptured)
	assert.NotContains(t, refs, capturedPrefix+names[0])
	assert.Contains(t, refs, capturedPrefix+names[1])
}

func TestCaptureRetentionKeepsCaptureMadeWithClockBehind(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	names := fiveCaptures(t, h, target, base)
	writeFile(t, target, "scratch.txt", "last version\n")
	h.server.now = func() time.Time { return base.Add(-time.Hour) }

	reports := h.mustPush(root)

	made := reports[0].Captured
	assert.True(t, strings.HasPrefix(made, "20260102T020405Z-"), made)
	assert.NotContains(t, reports[0].Dropped, made)
	assert.Equal(t, []string{names[0]}, reports[0].Dropped)
	refs := capturedRefs(t, h, target)
	assert.Len(t, refs, keepCaptured)
	assert.Contains(t, refs, capturedPrefix+made)
}

func TestRetriedPushReusesCapture(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "local.txt", "node work\n")
	writeFile(t, src, "README.md", "changed\n")
	// A file where the ignore rules go makes the push fail after it
	// captured and before it changed the work tree.
	info := filepath.Join(stateMirror(t, h, target).repo, "info")
	require.NoError(t, os.RemoveAll(info))
	require.NoError(t, os.WriteFile(info, []byte("in the way\n"), 0o644))

	out := h.push(t.Context(), root)

	require.Error(t, out.err)
	first := capturedRefs(t, h, target)
	require.Len(t, first, 1)
	assert.Equal(t, "node work\n", readFile(t, target, "local.txt"))
	require.NoError(t, os.Remove(info))

	reports := h.mustPush(root)

	assert.Equal(t, capturedPrefix+reports[0].Captured, first[0])
	assert.Equal(t, first, capturedRefs(t, h, target))
	assert.NoFileExists(t, filepath.Join(target, "local.txt"))
}

func TestPushCapturesDeletionOfEveryFile(t *testing.T) {
	cases := map[string]func(t *testing.T, target string){
		"deleted": func(t *testing.T, target string) {},
		"committed, then deleted": func(t *testing.T, target string) {
			writeFile(t, target, "new.txt", "node commit\n")
			runGit(t, target, "add", "new.txt")
			runGit(t, target, "commit", "-q", "-m", "node commit")
		},
	}
	for name, before := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			src := newOriginRepo(t)
			target := newTarget(t)
			root := Root{Dir: src, Target: target}
			h.mustPush(root)
			before(t, target)
			for rel := range treeFiles(t, target) {
				require.NoError(t, os.Remove(filepath.Join(target, rel)))
			}

			reports := h.mustPush(root)

			captured := reports[0].Captured
			require.Regexp(t, capturePattern, captured)
			assert.Empty(t, runState(t, h, target, "ls-tree", "-r", capturedPrefix+captured))
			assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
		})
	}
}

func TestPushRefusedWhileInUse(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, src, "README.md", "new origin content\n")
	writeFile(t, target, "local.txt", "target work\n")
	beforeFiles := treeFiles(t, target)
	beforeRefs := runGit(t, target, "for-each-ref")
	beforeState := runState(t, h, target, "for-each-ref")
	h.setInUse(errors.New("instance 7f3a is running in this directory"))

	out := h.push(t.Context(), root)

	e := requireCode(t, out.err, CodeInUse)
	assert.Contains(t, e.Message, "instance 7f3a is running")
	requireCode(t, out.serveErr, CodeInUse)
	assert.Equal(t, beforeFiles, treeFiles(t, target))
	assert.Equal(t, beforeRefs, runGit(t, target, "for-each-ref"))
	assert.Equal(t, beforeState, runState(t, h, target, "for-each-ref"))
}

func TestPushNeverAdoptsExistingDirectory(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	occupied := t.TempDir()
	writeFile(t, occupied, "keep.txt", "mine\n")

	out := h.push(t.Context(), Root{Dir: src, Target: occupied})

	requireCode(t, out.err, CodeNotAMirror)
	assert.Equal(t, map[string]string{"keep.txt": "mine\n"}, treeFiles(t, occupied))
	assert.NoDirExists(t, filepath.Join(occupied, ".git"))

	empty := t.TempDir()
	h.mustPush(Root{Dir: src, Target: empty})
	assert.Equal(t, treeFiles(t, src), treeFiles(t, empty))
}

func TestPushRefusesMirrorInsideMirror(t *testing.T) {
	h := newHarness(t)
	src, lib := newOriginRepo(t), newOriginRepo(t)
	outer := newTarget(t)
	h.mustPush(Root{Dir: src, Target: outer})
	inner := filepath.Join(outer, "sub")
	before := treeFiles(t, outer)

	out := h.push(t.Context(), Root{Dir: lib, Target: inner})

	e := requireCode(t, out.err, CodeNotAMirror)
	requireCode(t, out.serveErr, CodeNotAMirror)
	assert.Contains(t, e.Message, realTarget(t, inner)+" is inside "+realTarget(t, outer)+", which Tau already syncs into")
	assert.Contains(t, e.Message, "can't hold another")
	assert.NotContains(t, e.Message, "is gone")
	assert.NoDirExists(t, inner)
	assert.NoDirExists(t, stateMirror(t, h, inner).state)
	assert.Equal(t, before, treeFiles(t, outer))
}

func TestPushRefusesMirrorAroundMirror(t *testing.T) {
	h := newHarness(t)
	src, lib := newOriginRepo(t), newOriginRepo(t)
	outer := newTarget(t)
	inner := filepath.Join(outer, "vendor", "lib")
	h.mustPush(Root{Dir: lib, Target: inner})
	before := treeFiles(t, inner)

	out := h.push(t.Context(), Root{Dir: src, Target: outer})

	e := requireCode(t, out.err, CodeNotAMirror)
	requireCode(t, out.serveErr, CodeNotAMirror)
	assert.Contains(t, e.Message, realTarget(t, outer)+" holds "+realTarget(t, inner)+", which Tau already syncs into")
	assert.Contains(t, e.Message, "can't hold another")
	assert.NotContains(t, e.Message, "isn't empty")
	assert.NotContains(t, e.Message, "is gone")
	assert.NoDirExists(t, stateMirror(t, h, outer).state)
	assert.NoDirExists(t, filepath.Join(outer, ".git"))
	assert.Equal(t, before, treeFiles(t, inner))
}

func TestPushAcceptsSiblingWhoseNameStartsWithAnother(t *testing.T) {
	h := newHarness(t)
	src, lib := newOriginRepo(t), newOriginRepo(t)
	parent := t.TempDir()
	app, app2 := filepath.Join(parent, "app"), filepath.Join(parent, "app2")

	h.mustPush(Root{Dir: lib, Target: app2})
	h.mustPush(Root{Dir: src, Target: app})

	assert.Equal(t, treeFiles(t, src), treeFiles(t, app))
	assert.Equal(t, treeFiles(t, lib), treeFiles(t, app2))
	assert.True(t, IsMirror(h.server.StateDir, app))
	assert.True(t, IsMirror(h.server.StateDir, app2))
}

func TestDeletedMirrorStillBlocksMirrorAroundIt(t *testing.T) {
	h := newHarness(t)
	src, lib := newOriginRepo(t), newOriginRepo(t)
	outer := newTarget(t)
	inner := filepath.Join(outer, "lib")
	h.mustPush(Root{Dir: lib, Target: inner})
	m := stateMirror(t, h, inner)
	require.NoError(t, os.RemoveAll(inner))

	out := h.push(t.Context(), Root{Dir: src, Target: outer})

	e := requireCode(t, out.err, CodeNotAMirror)
	assert.Contains(t, e.Message, realTarget(t, outer)+" holds "+m.dir)
	assert.Contains(t, e.Message, "its directory is gone, and its state is kept in "+m.state)
	assert.NoDirExists(t, stateMirror(t, h, outer).state)
	assert.NoDirExists(t, filepath.Join(outer, ".git"))
	assert.DirExists(t, m.state)
}

func TestStrayStateDoesNotBlockMirrorAroundIt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry func(stateDir, elsewhere string) string
	}{
		{
			name:  "copy under another name",
			entry: func(stateDir, _ string) string { return filepath.Join(stateDir, "backup-of-lib") },
		},
		{
			name: "key of another directory",
			entry: func(stateDir, elsewhere string) string {
				return filepath.Join(stateDir, dirKey(elsewhere))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			src := newOriginRepo(t)
			outer := newTarget(t)
			inner := filepath.Join(realTarget(t, outer), "lib")
			writeFile(t, tc.entry(h.server.StateDir, t.TempDir()), "dir", inner+"\n")

			h.mustPush(Root{Dir: src, Target: outer})

			assert.Equal(t, treeFiles(t, src), treeFiles(t, outer))
			assert.True(t, IsMirror(h.server.StateDir, outer))
		})
	}
}

func TestPushIntoExistingNestedMirror(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	outer := newTarget(t)
	inner := filepath.Join(outer, "lib")
	for _, dir := range []string{realTarget(t, outer), realTarget(t, inner)} {
		writeFile(t, h.server.statePath(dir), "dir", dir+"\n")
	}
	root := Root{Dir: src, Target: inner}
	h.mustPush(root)
	writeFile(t, src, "README.md", "changed\n")

	reports := h.mustPush(root)

	assert.False(t, reports[0].Unchanged)
	assert.Equal(t, treeFiles(t, src), treeFiles(t, inner))
	assert.Equal(t, "changed\n", readFile(t, inner, "README.md"))
}

func TestMirrorCreationWaitsForCreateLock(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	existing := newTarget(t)
	root := Root{Dir: src, Target: existing}
	h.mustPush(root)
	release, err := acquireLock(t.Context(), h.server.createLockPath())
	require.NoError(t, err)
	released := sync.OnceValue(release)
	t.Cleanup(func() { assert.NoError(t, released()) })
	fresh := realTarget(t, newTarget(t))

	err = serveWaitingPush(t, h.server, fresh, 100*time.Millisecond)

	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "lock "+h.server.createLockPath(), "the push wasn't waiting for the creation lock")
	assert.NoDirExists(t, h.server.statePath(fresh))
	writeFile(t, src, "README.md", "changed\n")
	h.mustPush(root)
	assert.Equal(t, "changed\n", readFile(t, existing, "README.md"))
	require.NoError(t, released())
}

func TestFindOverlap(t *testing.T) {
	s := testServer(t)
	require.NoError(t, os.MkdirAll(s.StateDir, 0o700))
	writeState := func(dir string) string {
		state := s.statePath(dir)
		writeFile(t, state, "dir", dir+"\n")
		return state
	}
	base := t.TempDir()
	app := filepath.Join(base, "app")
	require.NoError(t, os.Mkdir(app, 0o755))
	appState := writeState(app)
	require.NoError(t, os.Mkdir(filepath.Join(s.StateDir, "without-dir-file"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(s.StateDir, dirKey(filepath.Join(base, "no-dir-file"))), 0o700))
	writeFile(t, s.StateDir, "create.lock", "")

	o, found, err := s.findOverlap(filepath.Join(app, "sub", "deeper"))
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, mirrorOverlap{dir: app, state: appState, outer: true}, o)

	o, found, err = s.findOverlap(base)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, mirrorOverlap{dir: app, state: appState}, o)

	for _, dir := range []string{filepath.Join(base, "app2"), filepath.Join(base, "ap"), app, t.TempDir()} {
		_, found, err = s.findOverlap(dir)
		require.NoError(t, err, dir)
		assert.False(t, found, dir)
	}

	other := t.TempDir()
	gone := filepath.Join(other, "gone")
	goneState := writeState(gone)
	o, found, err = s.findOverlap(other)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, mirrorOverlap{dir: gone, state: goneState, gone: true}, o)
	msg := o.refusal(other).Message
	assert.Contains(t, msg, other+" holds "+gone)
	assert.Contains(t, msg, "its state is kept in "+goneState)

	require.NoError(t, os.MkdirAll(filepath.Join(s.StateDir, "unreadable", "dir"), 0o700))
	_, found, err = s.findOverlap(t.TempDir())
	require.NoError(t, err)
	assert.False(t, found)

	unreadable := dirKey(filepath.Join(t.TempDir(), "unreadable"))
	require.NoError(t, os.MkdirAll(filepath.Join(s.StateDir, unreadable, "dir"), 0o700))
	_, _, err = s.findOverlap(t.TempDir())
	assert.ErrorContains(t, err, "read mirror state")
}

func TestServerRefusesBadTargetDirectories(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	s := testServer(t)
	for _, dir := range []string{"relative/dir", "/tmp/a/../b", "/tmp/a/", "/", home, filepath.Dir(home)} {
		resps, err := serveRaw(t, s, request{Op: opPush, Dir: dir, Snapshot: strings.Repeat("0", 40)})
		requireCode(t, err, CodeInvalidRequest)
		require.Len(t, resps, 1, dir)
		require.NotNil(t, resps[0].Error, dir)
		assert.Equal(t, CodeInvalidRequest, resps[0].Error.Code, dir)
	}
}

func TestServerRefusesSymlinkToHome(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.Symlink(home, link))

	resps, err := serveRaw(t, testServer(t), request{Op: opPush, Dir: link, Snapshot: strings.Repeat("0", 40)})

	e := requireCode(t, err, CodeInvalidRequest)
	assert.Contains(t, e.Message, "home directory")
	require.Len(t, resps, 1)
}

func TestPushRunsNoMirrorHooks(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	markers := t.TempDir()
	for _, hook := range []string{"reference-transaction", "post-index-change"} {
		script := "#!/bin/sh\ntouch '" + filepath.Join(markers, hook) + "'\n"
		require.NoError(t, os.WriteFile(filepath.Join(target, ".git", "hooks", hook), []byte(script), 0o755))
	}
	writeFile(t, src, "README.md", "changed\n")
	writeFile(t, target, "local.txt", "forces a capture\n")

	reports := h.mustPush(root)

	require.NotEmpty(t, reports[0].Captured)
	entries, err := os.ReadDir(markers)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestGrantRefusesRootThatIsNotAMirror(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	h.mustPush(Root{Dir: src, Target: target})
	calls := len(h.grantCalls())

	resps, err := serveRaw(t, h.server, request{Op: opGrant, Dir: target, Roots: []string{t.TempDir()}})

	requireCode(t, err, CodeNotAMirror)
	require.Len(t, resps, 1)
	require.NotNil(t, resps[0].Error)
	assert.Len(t, h.grantCalls(), calls)
}

func TestGrantResolvesPaths(t *testing.T) {
	h := newHarness(t)
	project, lib := newOriginRepo(t), newOriginRepo(t)
	projectTarget, libTarget := newTarget(t), newTarget(t)
	h.mustPush(Root{Dir: project, Target: projectTarget}, Root{Dir: lib, Target: libTarget})
	link := filepath.Join(t.TempDir(), "lib")
	require.NoError(t, os.Symlink(libTarget, link))

	resps, err := serveRaw(t, h.server, request{Op: opGrant, Dir: projectTarget, Roots: []string{link}})

	require.NoError(t, err)
	require.Len(t, resps, 1)
	calls := h.grantCalls()
	assert.Equal(t, grantCall{project: realTarget(t, projectTarget), roots: []string{realTarget(t, libTarget)}},
		calls[len(calls)-1])
}

func TestGrantRefusedWhileProjectInUse(t *testing.T) {
	h := newHarness(t)
	project, lib := newOriginRepo(t), newOriginRepo(t)
	projectTarget, libTarget := newTarget(t), newTarget(t)
	h.mustPush(Root{Dir: project, Target: projectTarget}, Root{Dir: lib, Target: libTarget})
	calls := len(h.grantCalls())
	h.setInUse(errors.New("instance 7f3a is running in this directory"))

	resps, err := serveRaw(t, h.server, request{Op: opGrant, Dir: projectTarget})

	e := requireCode(t, err, CodeInUse)
	assert.Equal(t, "instance 7f3a is running in this directory", e.Message)
	require.Len(t, resps, 1)
	require.NotNil(t, resps[0].Error)
	assert.Equal(t, CodeInUse, resps[0].Error.Code)
	assert.Contains(t, resps[0].Error.Message, "instance 7f3a is running")
	assert.Len(t, h.grantCalls(), calls)
}

func TestGrantAsksInUseAboutProjectWhileLocked(t *testing.T) {
	h := newHarness(t)
	project, lib := newOriginRepo(t), newOriginRepo(t)
	projectTarget, libTarget := newTarget(t), newTarget(t)
	h.mustPush(Root{Dir: project, Target: projectTarget}, Root{Dir: lib, Target: libTarget})
	link := filepath.Join(t.TempDir(), "project")
	require.NoError(t, os.Symlink(projectTarget, link))
	var (
		asked    []string
		holdErrs []error
	)
	// serveRaw runs Serve on the test goroutine, so InUse needs no locking.
	h.server.InUse = func(ctx context.Context, dir string) error {
		asked = append(asked, dir)
		for _, held := range []string{dir, realTarget(t, libTarget)} {
			holdCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			release, err := HoldMirrors(holdCtx, h.server.StateDir, held)
			cancel()
			if err == nil {
				err = errors.Join(fmt.Errorf("%s wasn't locked", held), release())
			}
			holdErrs = append(holdErrs, err)
		}
		return nil
	}

	resps, err := serveRaw(t, h.server, request{Op: opGrant, Dir: link, Roots: []string{libTarget}})

	require.NoError(t, err)
	require.Len(t, resps, 1)
	assert.Nil(t, resps[0].Error)
	assert.Equal(t, []string{realTarget(t, projectTarget)}, asked)
	require.Len(t, holdErrs, 2)
	for _, holdErr := range holdErrs {
		assert.ErrorIs(t, holdErr, context.DeadlineExceeded)
	}
	calls := h.grantCalls()
	require.NotEmpty(t, calls)
	assert.Equal(t, grantCall{project: realTarget(t, projectTarget), roots: []string{realTarget(t, libTarget)}},
		calls[len(calls)-1])
}

func TestMirrorIgnoresPlantedConfig(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	assert.Equal(t, mirrorConfig, readFile(t, target, ".git/config"))
	config := filepath.Join(target, ".git", "config")
	original, err := os.Stat(config)
	require.NoError(t, err)
	markers := t.TempDir()
	touch := func(name string) string { return "touch '" + filepath.Join(markers, name) + "'" }
	planted := "[filter \"x\"]\n" +
		"\tclean = " + touch("clean") + " && cat\n" +
		"\tsmudge = " + touch("smudge") + " && cat\n" +
		"[gc]\n\trecentObjectsHook = " + touch("gc") + "\n" +
		"[core]\n\tfsmonitor = " + touch("fsmonitor") + "\n"
	writeFile(t, target, ".git/config", readFile(t, target, ".git/config")+planted)
	writeFile(t, target, ".git/info/attributes", "* filter=x\n")
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)
	writeFile(t, target, "result.txt", "made on the target\n")
	out := h.fetch(root)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	require.NotEmpty(t, out.report.Fetched)
	assert.Equal(t, "made on the target\n", runGit(t, src, "show", out.report.Fetched+":result.txt"))
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
	entries, err := os.ReadDir(markers)
	require.NoError(t, err)
	assert.Empty(t, entries)
	current, err := os.Stat(config)
	require.NoError(t, err)
	assert.True(t, os.SameFile(original, current), "the configuration should be rewritten in place")
	assert.Equal(t, mirrorConfig, readFile(t, target, ".git/config"))
}

func TestMirrorLeavesFixedConfigUntouched(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	config := filepath.Join(target, ".git", "config")
	// An old modification time makes any rewrite visible, however coarse
	// the file system's clock.
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(config, old, old))
	before, err := os.Stat(config)
	require.NoError(t, err)
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)
	writeFile(t, target, "result.txt", "made on the target\n")
	out := h.fetch(root)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	require.NotEmpty(t, out.report.Fetched)
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
	after, err := os.Stat(config)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the configuration should be the same file")
	assert.True(t, before.ModTime().Equal(after.ModTime()), "modified at %v, want %v", after.ModTime(), before.ModTime())
	assert.Equal(t, mirrorConfig, readFile(t, target, ".git/config"))
}

func TestPushReplacesSymlinkedMirrorConfig(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	outside := t.TempDir()
	writeFile(t, outside, "config", "outside\n")
	config := filepath.Join(target, ".git", "config")
	require.NoError(t, os.Remove(config))
	require.NoError(t, os.Symlink(filepath.Join(outside, "config"), config))
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)

	assert.Equal(t, "outside\n", readFile(t, outside, "config"))
	info, err := os.Lstat(config)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), info.Mode().String())
	assert.Equal(t, mirrorConfig, readFile(t, target, ".git/config"))
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
}

func TestPushRefusesMirrorWithConfigDirectory(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	applied := runState(t, h, target, "rev-parse", appliedRef)
	config := filepath.Join(target, ".git", "config")
	require.NoError(t, os.Remove(config))
	writeFile(t, config, "inside", "planted\n")
	writeFile(t, src, "README.md", "changed\n")

	out := h.push(t.Context(), root)

	requireCode(t, out.err, CodeNotAMirror)
	assert.Equal(t, "planted\n", readFile(t, config, "inside"))
	assert.Equal(t, applied, runState(t, h, target, "rev-parse", appliedRef))
}

func TestPushRestoresMissingMirrorConfig(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	config := filepath.Join(target, ".git", "config")
	require.NoError(t, os.Remove(config))
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)

	info, err := os.Lstat(config)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), info.Mode().String())
	assert.Equal(t, mirrorConfig, readFile(t, target, ".git/config"))
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
}

func TestPushCapturesIgnoredTargetPathsItReplaces(t *testing.T) {
	cases := map[string]struct {
		// target holds the files the target writes, all ignored.
		target  map[string]string
		change  func(t *testing.T, src string)
		include []string
	}{
		"file the origin commits": {
			target: map[string]string{"x.log": "target log\n"},
			change: func(t *testing.T, src string) {
				writeFile(t, src, "x.log", "origin log\n")
				runGit(t, src, "add", "-f", "x.log")
				runGit(t, src, "commit", "-q", "-m", "add x.log")
			},
		},
		"file the origin includes": {
			target:  map[string]string{"x.log": "target log\n"},
			change:  func(t *testing.T, src string) { writeFile(t, src, "x.log", "origin log\n") },
			include: []string{"x.log"},
		},
		"file where the origin has a directory": {
			target: map[string]string{"gen": "target gen\n"},
			change: func(t *testing.T, src string) {
				writeFile(t, src, "gen/x", "origin gen\n")
				runGit(t, src, "add", "-f", "gen/x")
				runGit(t, src, "commit", "-q", "-m", "add gen/x")
			},
		},
		"directory where the origin has a file": {
			target: map[string]string{"out/f.txt": "target out\n"},
			change: func(t *testing.T, src string) {
				writeFile(t, src, "out", "origin out\n")
				runGit(t, src, "add", "-f", "out")
				runGit(t, src, "commit", "-q", "-m", "add out")
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			src := newOriginRepo(t)
			writeFile(t, src, ".gitignore", "*.log\nbuild/\ngen\nout\n")
			runGit(t, src, "commit", "-q", "-a", "-m", "ignore gen and out")
			target := newTarget(t)
			h.mustPush(Root{Dir: src, Target: target})
			for rel, content := range tc.target {
				writeFile(t, target, rel, content)
			}
			require.Empty(t, runGit(t, target, "status", "--porcelain"))
			tc.change(t, src)

			reports := h.mustPush(Root{Dir: src, Target: target, Include: tc.include})

			captured := reports[0].Captured
			require.Regexp(t, capturePattern, captured)
			for rel, content := range tc.target {
				assert.Equal(t, content, runState(t, h, target, "show", capturedPrefix+captured+":"+rel), rel)
			}
			assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
		})
	}
}

func TestPushCapturesVisibleAndIgnoredFilesInReplacedDirectory(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "d/a.txt", "visible\n")
	writeFile(t, target, "d/x.log", "ignored\n")
	writeFile(t, src, "d", "origin file\n")

	reports := h.mustPush(root)

	ref := capturedPrefix + reports[0].Captured
	assert.Equal(t, "visible\n", runState(t, h, target, "show", ref+":d/a.txt"))
	assert.Equal(t, "ignored\n", runState(t, h, target, "show", ref+":d/x.log"))
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
}

func TestRepeatPushCapturesIgnoredFilesItReplaces(t *testing.T) {
	cases := map[string]struct {
		setup func(t *testing.T, src string)
		node  func(t *testing.T, target string)
		// want maps each path the capture must hold to its content.
		want map[string]string
	}{
		"directory where the snapshot has a file": {
			setup: func(t *testing.T, src string) {},
			node: func(t *testing.T, target string) {
				require.NoError(t, os.Remove(filepath.Join(target, "README.md")))
				writeFile(t, target, "README.md/a.txt", "visible\n")
				writeFile(t, target, "README.md/x.log", "ignored\n")
			},
			want: map[string]string{"README.md/a.txt": "visible\n", "README.md/x.log": "ignored\n"},
		},
		"ignored file where the snapshot has a directory": {
			setup: func(t *testing.T, src string) {
				writeFile(t, src, ".gitignore", "*.log\nbuild/\ngen\n")
				writeFile(t, src, "gen/x", "origin gen\n")
				runGit(t, src, "add", "-f", ".gitignore", "gen/x")
				runGit(t, src, "commit", "-q", "-m", "add gen/x")
			},
			node: func(t *testing.T, target string) {
				require.NoError(t, os.RemoveAll(filepath.Join(target, "gen")))
				writeFile(t, target, "gen", "node gen\n")
			},
			want: map[string]string{"gen": "node gen\n"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			src := newOriginRepo(t)
			tc.setup(t, src)
			target := newTarget(t)
			root := Root{Dir: src, Target: target}
			first := h.mustPush(root)
			tc.node(t, target)

			reports := h.mustPush(root)

			require.Equal(t, first[0].Snapshot, reports[0].Snapshot, "the origin didn't change")
			assert.False(t, reports[0].Unchanged)
			captured := reports[0].Captured
			require.Regexp(t, capturePattern, captured)
			for rel, content := range tc.want {
				assert.Equal(t, content, runState(t, h, target, "show", capturedPrefix+captured+":"+rel), rel)
			}
			assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
		})
	}
}

func TestInterruptedPushIsRecovered(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	applied := runState(t, h, target, "rev-parse", appliedRef)
	writeFile(t, target, "local.txt", "node work\n")
	writeFile(t, src, "README.md", "changed\n")
	serveCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.serveCtx = serveCtx
	// The push reads the clock for its export after it applied the
	// snapshot, which removed local.txt. Cancelling then interrupts the push
	// before refs/tau/applied moves.
	h.server.now = func() time.Time {
		if _, err := os.Lstat(filepath.Join(target, "local.txt")); errors.Is(err, fs.ErrNotExist) {
			cancel()
		}
		return time.Now()
	}

	out := h.push(t.Context(), root)

	require.Error(t, out.err)
	assert.ErrorIs(t, out.serveErr, context.Canceled)
	assert.Equal(t, applied, runState(t, h, target, "rev-parse", appliedRef))
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
	captured := capturedRefs(t, h, target)
	require.Len(t, captured, 1)
	h.serveCtx = nil
	h.server.now = nil

	reports := h.mustPush(root)

	assert.False(t, reports[0].Unchanged)
	assert.Empty(t, reports[0].Captured)
	assert.Equal(t, reports[0].Snapshot+"\n", runState(t, h, target, "rev-parse", appliedRef))
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
	assert.Equal(t, captured, capturedRefs(t, h, target))
	assert.Equal(t, "node work\n", runState(t, h, target, "show", captured[0]+":local.txt"))
}

func TestPushRemovesStaleLocks(t *testing.T) {
	state := func(m *mirror) string { return m.state }
	repo := func(m *mirror) string { return m.repo }
	cases := []struct {
		rel string
		dir func(m *mirror) string
	}{
		{"index.lock", state},
		{"index.stage.lock", state},
		{"index.export.lock", state},
		{"index.capture.lock", state},
		{"refs/tau/applied.lock", repo},
		{"packed-refs.lock", repo},
	}
	for _, tc := range cases {
		t.Run(tc.rel, func(t *testing.T) {
			h := newHarness(t)
			src := newOriginRepo(t)
			target := newTarget(t)
			root := Root{Dir: src, Target: target}
			h.mustPush(root)
			dir := tc.dir(stateMirror(t, h, target))
			writeFile(t, dir, tc.rel, "")
			writeFile(t, src, "README.md", "changed\n")

			reports := h.mustPush(root)

			assert.False(t, reports[0].Unchanged)
			assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
			assert.Equal(t, reports[0].Snapshot+"\n", runState(t, h, target, "rev-parse", appliedRef))
			assert.NoFileExists(t, filepath.Join(dir, tc.rel))
		})
	}
}

func TestFetchRemovesStaleLockSymlink(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	outside := t.TempDir()
	writeFile(t, outside, "file", "not a lock\n")
	lock := filepath.Join(stateMirror(t, h, target).state, "index.stage.lock")
	require.NoError(t, os.Symlink(filepath.Join(outside, "file"), lock))
	writeFile(t, target, "result.txt", "node work\n")

	out := h.fetch(root)

	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	require.NotEmpty(t, out.report.Fetched)
	assert.Equal(t, "node work\n", runGit(t, src, "show", out.report.Fetched+":result.txt"))
	_, err := os.Lstat(lock)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.Equal(t, "not a lock\n", readFile(t, outside, "file"))
}

func TestPushCapturesFilesTheOldRulesIgnored(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "t.log", "node log\n")
	writeFile(t, src, ".gitignore", "build/\n")

	reports := h.mustPush(root)

	name := reports[0].Captured
	require.Regexp(t, capturePattern, name)
	assert.Equal(t, "node log\n", runState(t, h, target, "show", capturedPrefix+name+":t.log"))
	assert.Equal(t, []string{capturedPrefix + name}, capturedRefs(t, h, target))
	assert.NoFileExists(t, filepath.Join(target, "t.log"))
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
}

func TestPushOfNewFileCapturesNothing(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, src, "src/new.go", "package main\n")

	reports := h.mustPush(root)

	assert.False(t, reports[0].Unchanged)
	assert.Empty(t, reports[0].Captured)
	assert.Empty(t, capturedRefs(t, h, target))
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
}

func TestPushWaitsForMirrorLock(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	release, err := acquireLock(t.Context(), h.server.lockPath(realTarget(t, target)))
	require.NoError(t, err)
	serveCtx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	h.serveCtx = serveCtx
	writeFile(t, src, "README.md", "changed\n")

	out := h.push(t.Context(), root)

	require.NoError(t, release())
	assert.ErrorIs(t, out.serveErr, context.DeadlineExceeded)
	require.Error(t, out.err)
	assert.Equal(t, "hello\n", readFile(t, target, "README.md"))
}

// serveWaitingPush sends s a push of dir, lets it run for wait after s has
// read the request, then cancels Serve's context and returns its error. A
// push still waiting for the mirror's lock then fails with an error naming
// the lock.
func serveWaitingPush(t *testing.T, s *Server, dir string, wait time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	in, origin := io.Pipe()
	t.Cleanup(func() { assert.NoError(t, origin.Close()) })
	served := make(chan error, 1)
	go func() {
		err := s.Serve(ctx, in, io.Discard)
		served <- errors.Join(err, in.Close())
	}()
	for _, msg := range []any{hello{TauSync: protocolVersion}, request{Op: opPush, Dir: dir, Snapshot: strings.Repeat("0", 40)}} {
		line, err := encodeLine(msg)
		require.NoError(t, err)
		// A write to the pipe returns only once Serve has read all of it.
		_, err = origin.Write(line)
		require.NoError(t, err)
	}
	time.Sleep(wait)
	cancel()
	require.NoError(t, origin.Close())
	return <-served
}

func TestPushWaitsWhileMirrorIsHeld(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	dir := realTarget(t, target)
	release, err := HoldMirrors(t.Context(), h.server.StateDir, target)
	require.NoError(t, err)
	released := sync.OnceValue(release)
	t.Cleanup(func() { assert.NoError(t, released()) })

	err = serveWaitingPush(t, h.server, dir, 100*time.Millisecond)

	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "lock "+h.server.lockPath(dir), "the push wasn't waiting for the mirror's lock")
	require.NoError(t, released())
	writeFile(t, src, "README.md", "changed\n")
	h.mustPush(root)
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
}

func TestHoldMirrorsCoexist(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	h.mustPush(Root{Dir: src, Target: target})
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link))

	first, err := HoldMirrors(t.Context(), h.server.StateDir, target)
	require.NoError(t, err)
	second, err := HoldMirrors(t.Context(), h.server.StateDir, link, target)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = h.server.lock(ctx, realTarget(t, target))
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	require.NoError(t, first())
	require.NoError(t, second())
	release, err := h.server.lock(t.Context(), realTarget(t, target))
	require.NoError(t, err)
	require.NoError(t, release())
}

func TestHoldMirrorsWaitsForPushInProgress(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, src, "README.md", "changed\n")
	entered, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	// The push reads the clock only while it holds the mirror's lock.
	h.server.now = func() time.Time {
		once.Do(func() {
			close(entered)
			<-proceed
		})
		return time.Now()
	}
	pushed := make(chan pushOutcome, 1)
	go func() { pushed <- h.push(t.Context(), root) }()
	select {
	case <-entered:
	case out := <-pushed:
		t.Fatalf("the push finished without reading the clock: %v, %v", out.err, out.serveErr)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := HoldMirrors(ctx, h.server.StateDir, target)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	close(proceed)
	out := <-pushed
	require.NoError(t, out.err)
	require.NoError(t, out.serveErr)
	release, err := HoldMirrors(t.Context(), h.server.StateDir, target)
	require.NoError(t, err)
	require.NoError(t, release())
}

func TestHoldingProjectAndRootBlocksPushOfEither(t *testing.T) {
	h := newHarness(t)
	project, lib := newOriginRepo(t), newOriginRepo(t)
	projectTarget, libTarget := newTarget(t), newTarget(t)
	h.mustPush(Root{Dir: project, Target: projectTarget}, Root{Dir: lib, Target: libTarget})
	release, err := HoldMirrors(t.Context(), h.server.StateDir, projectTarget, libTarget)
	require.NoError(t, err)
	released := sync.OnceValue(release)
	t.Cleanup(func() { assert.NoError(t, released()) })

	for _, target := range []string{projectTarget, libTarget} {
		dir := realTarget(t, target)
		err := serveWaitingPush(t, h.server, dir, 50*time.Millisecond)
		require.ErrorIs(t, err, context.Canceled, target)
		assert.ErrorContains(t, err, "lock "+h.server.lockPath(dir), "the push wasn't waiting for the mirror's lock")
	}

	require.NoError(t, released())
	writeFile(t, lib, "README.md", "changed\n")
	h.mustPush(Root{Dir: lib, Target: libTarget})
	assert.Equal(t, "changed\n", readFile(t, libTarget, "README.md"))
}

func TestNestedRepositoryIsRefused(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	nested := filepath.Join(target, "vendor", "lib")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	runGit(t, nested, "init", "-q")
	writeFile(t, nested, "lib.go", "package lib\n")
	runGit(t, nested, "add", "lib.go")
	runGit(t, nested, "commit", "-q", "-m", "lib")
	writeFile(t, src, "README.md", "changed\n")
	before := treeFiles(t, target)

	out := h.push(t.Context(), root)

	e := requireCode(t, out.err, CodeUnsupportedProject)
	assert.Contains(t, e.Message, realTarget(t, target))
	assert.Contains(t, e.Message, "vendor/lib")
	assert.Contains(t, e.Message, "ignore it")
	assert.Equal(t, before, treeFiles(t, target))
	assert.Empty(t, capturedRefs(t, h, target))

	fetched := h.fetch(root)

	requireCode(t, fetched.err, CodeUnsupportedProject)
	assert.Equal(t, before, treeFiles(t, target))
	assert.Empty(t, capturedRefs(t, h, target))
}

func TestServeFetchByName(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h.server.now = func() time.Time { return base }
	writeFile(t, target, "result.txt", "first\n")
	first := h.fetch(root)
	require.NoError(t, first.err)
	h.server.now = func() time.Time { return base.Add(time.Minute) }
	writeFile(t, target, "result.txt", "second\n")
	second := h.fetch(root)
	require.NoError(t, second.err)
	require.NotEqual(t, first.report.Captured, second.report.Captured)

	resp, err := serveFetch(t, h.server, request{Op: opFetch, Dir: target, Name: first.report.Captured})

	require.NoError(t, err)
	assert.Equal(t, first.report.Captured, resp.Name)
	assert.Equal(t, first.report.Snapshot, resp.Snapshot)
	assert.Empty(t, resp.Dropped)
	assert.Len(t, capturedRefs(t, h, target), 2)

	unknown := "20000101T000000Z-0123abcd"
	resp, err = serveFetch(t, h.server, request{Op: opFetch, Dir: target, Name: unknown})
	e := requireCode(t, err, CodeInvalidRequest)
	require.NotNil(t, resp.Error)
	assert.Contains(t, e.Message, unknown)
	assert.Contains(t, e.Message, first.report.Captured)
	assert.Contains(t, e.Message, second.report.Captured)

	_, err = serveFetch(t, h.server, request{Op: opFetch, Dir: target, Name: "../../heads/main"})
	requireCode(t, err, CodeInvalidRequest)
}

func TestNamedFetchOnlyReads(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	h.mustPush(Root{Dir: src, Target: target})
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	names := fiveCaptures(t, h, target, base)
	before := capturedRefs(t, h, target)
	writeFile(t, target, "scratch.txt", "last version\n")
	h.server.now = func() time.Time { return base.Add(time.Hour) }

	resp, err := serveFetch(t, h.server, request{Op: opFetch, Dir: target, Name: names[0]})

	require.NoError(t, err)
	assert.Equal(t, names[0], resp.Name)
	assert.Equal(t, runState(t, h, target, "rev-parse", capturedPrefix+names[0]), resp.Snapshot+"\n")
	assert.Empty(t, resp.Dropped)
	assert.Equal(t, before, capturedRefs(t, h, target))
	assert.Equal(t, "last version\n", readFile(t, target, "scratch.txt"))
}

func TestFetchOfUnknownNameChangesNothing(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	h.mustPush(Root{Dir: src, Target: target})
	writeFile(t, target, "scratch.txt", "captured\n")
	kept := captureState(t, stateMirror(t, h, target), time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	writeFile(t, target, "scratch.txt", "not captured\n")
	before := capturedRefs(t, h, target)
	unknown := "20000101T000000Z-0123abcd"

	resp, err := serveFetch(t, h.server, request{Op: opFetch, Dir: target, Name: unknown})

	e := requireCode(t, err, CodeInvalidRequest)
	require.NotNil(t, resp.Error)
	assert.Contains(t, e.Message, unknown)
	assert.Contains(t, e.Message, "the captured snapshots it keeps are: "+kept)
	assert.Equal(t, before, capturedRefs(t, h, target))
}

func TestFetchReportsDroppedCaptures(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	h.mustPush(Root{Dir: src, Target: target})
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	names := fiveCaptures(t, h, target, base)
	writeFile(t, target, "scratch.txt", "last version\n")
	h.server.now = func() time.Time { return base.Add(time.Hour) }

	resp, err := serveFetch(t, h.server, request{Op: opFetch, Dir: target})

	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(resp.Name, "20260102T040405Z-"), resp.Name)
	assert.Equal(t, []string{names[0]}, resp.Dropped)
}

func TestTwoPathsToOneMirrorShareState(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	parent := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(parent, link))
	h.mustPush(Root{Dir: src, Target: filepath.Join(parent, "mirror")})

	reports := h.mustPush(Root{Dir: src, Target: filepath.Join(link, "mirror")})

	assert.True(t, reports[0].Unchanged)
}

func TestUnchangedPushWritesNothingInStateOrExport(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "new.txt", "untracked\n")
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	m := stateMirror(t, h, target)
	watched := []string{
		m.syncIndex(),
		m.recordPath(),
		filepath.Join(m.repo, "refs", "tau", "applied"),
		filepath.Join(m.repo, "refs", "tau", "exported"),
		filepath.Join(target, ".git", "HEAD"),
		filepath.Join(target, ".git", "refs", "heads", "main"),
		filepath.Join(target, ".git", "index"),
	}
	stat := func() map[string]int64 {
		times := map[string]int64{}
		for _, path := range watched {
			info, err := os.Stat(path)
			require.NoError(t, err)
			times[path] = info.ModTime().UnixNano()
		}
		return times
	}
	before := stat()
	refs := runState(t, h, target, "for-each-ref", "--format=%(refname) %(objectname)")

	reports := h.mustPush(root)

	assert.True(t, reports[0].Unchanged)
	assert.Equal(t, before, stat())
	assert.Equal(t, refs, runState(t, h, target, "for-each-ref", "--format=%(refname) %(objectname)"))
}

func TestIsMirror(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	h.mustPush(Root{Dir: src, Target: target})
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link))

	assert.True(t, IsMirror(h.server.StateDir, target))
	assert.True(t, IsMirror(h.server.StateDir, link))
	assert.False(t, IsMirror(h.server.StateDir, t.TempDir()))
	assert.False(t, IsMirror(h.server.StateDir, filepath.Join(target, "src")))
	assert.False(t, IsMirror(h.server.StateDir, "relative"))
	assert.False(t, IsMirror("relative", target))
}

func TestRealPathResolvesExistingPrefix(t *testing.T) {
	parent := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(parent, link))

	got, err := realPath(filepath.Join(link, "missing", "dir"))

	require.NoError(t, err)
	resolved, err := filepath.EvalSymlinks(parent)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(resolved, "missing", "dir"), got)
}
