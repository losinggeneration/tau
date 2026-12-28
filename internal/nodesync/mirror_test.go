package nodesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	assert.Equal(t, "target edit\n", runGit(t, target, "show", ref+":README.md"))
	assert.Equal(t, "target file\n", runGit(t, target, "show", ref+":scratch.txt"))
	assert.Equal(t, "target build\n", runGit(t, target, "show", ref+":build/extra.txt"))
	assert.Equal(t, "origin build\n", runGit(t, target, "show", ref+":build/out.txt"))
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
	assert.Empty(t, reports[0].Dropped)
}

func TestCaptureKeepsTargetCommitsReachable(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "fix.go", "package main // fixed on the target\n")
	runGit(t, target, "add", "fix.go")
	runGit(t, target, "commit", "-q", "-m", "fix on the target")
	commit := strings.TrimSpace(runGit(t, target, "rev-parse", "HEAD"))

	reports := h.mustPush(root)

	require.NotEmpty(t, reports[0].Captured)
	_, err := projectGit(target).run(t.Context(), "merge-base", "--is-ancestor", commit, capturedPrefix+reports[0].Captured)
	require.NoError(t, err, "the target's commit should be reachable from the captured snapshot")
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.NoFileExists(t, filepath.Join(target, "fix.go"))
}

func TestCaptureRetainsNewestFive(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	m := h.server.newMirror(target)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var names []string
	for i := range keepCaptured {
		writeFile(t, target, "scratch.txt", fmt.Sprintf("version %d\n", i))
		st, err := m.readState(t.Context())
		require.NoError(t, err)
		c, err := m.capture(t.Context(), st, base.Add(time.Duration(i)*time.Second))
		require.NoError(t, err)
		assert.Empty(t, c.dropped)
		names = append(names, c.name)
	}
	assert.True(t, strings.HasPrefix(names[0], "20260102T030405Z-"), names[0])
	writeFile(t, target, "scratch.txt", "last version\n")
	h.server.now = func() time.Time { return base.Add(time.Hour) }

	reports := h.mustPush(root)

	assert.True(t, strings.HasPrefix(reports[0].Captured, "20260102T040405Z-"), reports[0].Captured)
	assert.Equal(t, []string{names[0]}, reports[0].Dropped)
	refs := runGit(t, target, "for-each-ref", "--format=%(refname)", capturedPrefix)
	assert.Len(t, strings.Fields(refs), keepCaptured)
	assert.NotContains(t, refs, names[0])
	assert.Contains(t, refs, names[1])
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
	h.setInUse(errors.New("instance 7f3a is running in this directory"))

	out := h.push(t.Context(), root)

	e := requireCode(t, out.err, CodeInUse)
	assert.Contains(t, e.Message, "instance 7f3a is running")
	requireCode(t, out.serveErr, CodeInUse)
	assert.Equal(t, beforeFiles, treeFiles(t, target))
	assert.Equal(t, beforeRefs, runGit(t, target, "for-each-ref"))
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

func TestPushRefusesMirrorWithSymlinkedGitDir(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	moved := filepath.Join(t.TempDir(), "git")
	require.NoError(t, os.Rename(filepath.Join(target, ".git"), moved))
	require.NoError(t, os.Symlink(moved, filepath.Join(target, ".git")))
	writeFile(t, src, "README.md", "changed\n")

	out := h.push(t.Context(), root)

	e := requireCode(t, out.err, CodeNotAMirror)
	assert.Contains(t, e.Message, ".git")
	assert.Equal(t, "hello\n", readFile(t, target, "README.md"))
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

func TestPushWritesNothingThroughSymlinkedInfoDir(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	outside := t.TempDir()
	info := filepath.Join(target, ".git", "info")
	require.NoError(t, os.RemoveAll(info))
	require.NoError(t, os.Symlink(outside, info))
	writeFile(t, src, "README.md", "changed\n")

	out := h.push(t.Context(), root)

	require.Error(t, out.err)
	entries, err := os.ReadDir(outside)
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
	config := filepath.Join(target, ".git", "config")
	require.NoError(t, os.Remove(config))
	writeFile(t, config, "inside", "planted\n")
	writeFile(t, src, "README.md", "changed\n")

	out := h.push(t.Context(), root)

	requireCode(t, out.err, CodeNotAMirror)
	assert.Equal(t, "hello\n", readFile(t, target, "README.md"))
	assert.Equal(t, "planted\n", readFile(t, config, "inside"))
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
				assert.Equal(t, content, runGit(t, target, "show", capturedPrefix+captured+":"+rel), rel)
			}
			assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
		})
	}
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
	assert.Empty(t, runGit(t, target, "for-each-ref", capturedPrefix))
	assert.Equal(t, treeFiles(t, src), treeFiles(t, target))
}

func TestPushWaitsForMirrorLock(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	release, err := acquireLock(t.Context(), h.server.lockPath(target))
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
