package nodesync

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func packIndexes(t *testing.T, target string) []string {
	t.Helper()
	idx, err := filepath.Glob(filepath.Join(target, ".git", "objects", "pack", "*.idx"))
	require.NoError(t, err)
	return idx
}

// packObjects counts the objects in the pack whose index is idx.
func packObjects(t *testing.T, idx string) int {
	t.Helper()
	f, err := os.Open(idx)
	require.NoError(t, err)
	out, err := projectGit(t.TempDir()).runInput(t.Context(), f, "show-index")
	require.NoError(t, f.Close())
	require.NoError(t, err)
	return strings.Count(string(out), "\n")
}

func emptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, dir)
}

func TestPushExportsOriginRepository(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	writeFile(t, src, "README.md", "changed\n")
	require.NoError(t, os.Remove(filepath.Join(src, "src", "main.go")))
	writeFile(t, src, "new.txt", "untracked\n")
	target := newTarget(t)

	h.mustPush(Root{Dir: src, Target: target})

	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Equal(t, "main\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.Equal(t, runGit(t, src, "status", "--porcelain"), runGit(t, target, "status", "--porcelain"))
	assert.Equal(t, runGit(t, src, "log", "--format=%H %s"), runGit(t, target, "log", "--format=%H %s"))
	runGit(t, target, "fsck", "--no-progress")
	assert.Equal(t, mirrorConfig, readFile(t, target, ".git/config"))
	for _, rel := range skeletonDirs {
		assert.DirExists(t, filepath.Join(target, gitPath(rel)))
	}
	assert.NoFileExists(t, filepath.Join(target, gitPath(exportTemp)))
}

func TestSecondPushExportsOnlyNewObjects(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	first := packIndexes(t, target)
	require.Len(t, first, 1)
	// The content must be new; a blob the first commit has isn't sent again.
	writeFile(t, src, "feature.go", "package main // feature\n")
	runGit(t, src, "add", "feature.go")
	runGit(t, src, "commit", "-q", "-m", "feature")

	h.mustPush(root)

	added := slices.DeleteFunc(packIndexes(t, target), func(idx string) bool { return slices.Contains(first, idx) })
	require.Len(t, added, 1)
	assert.Equal(t, 3, packObjects(t, added[0]), "the commit, its tree, and the new file")
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Empty(t, runGit(t, target, "status", "--porcelain"))
	runGit(t, target, "fsck", "--no-progress")
}

func TestPushIgnoresPlantedCommondir(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	common := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	touch := "touch '" + marker + "'"
	writeFile(t, common, "config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n"+
		"\tfsmonitor = "+touch+"\n"+
		"[filter \"x\"]\n\tclean = "+touch+" && cat\n\tsmudge = "+touch+" && cat\n")
	writeFile(t, common, "HEAD", "ref: refs/heads/main\n")
	writeFile(t, common, "refs/heads/main", strings.Repeat("1", 40)+"\n")
	writeFile(t, common, "objects/info/keep", "\n")
	writeFile(t, target, ".git/commondir", common+"\n")
	writeFile(t, target, ".git/info/attributes", "* filter=x\n")
	writeFile(t, target, "local.txt", "forces a capture\n")
	writeFile(t, src, "README.md", "changed\n")
	before := treeFiles(t, common)

	reports := h.mustPush(root)

	require.NotEmpty(t, reports[0].Captured)
	assert.Equal(t, before, treeFiles(t, common))
	assert.NoFileExists(t, marker)
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
	assert.Equal(t, "forces a capture\n",
		runState(t, h, target, "show", capturedPrefix+reports[0].Captured+":local.txt"))

	assert.NoFileExists(t, filepath.Join(target, ".git", "commondir"))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Equal(t, "main\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.Equal(t, runGit(t, src, "status", "--porcelain"), runGit(t, target, "status", "--porcelain"))
	assert.NoFileExists(t, marker, "plain git in the mirror should no longer read the planted configuration")
	assert.Equal(t, before, treeFiles(t, common))
}

func TestPushRemovesPlantedAlternates(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	other := newOriginRepo(t)
	writeFile(t, other, "secret.txt", "the other repository's secret\n")
	runGit(t, other, "add", "secret.txt")
	runGit(t, other, "commit", "-q", "-m", "secret")
	secret := strings.TrimSpace(runGit(t, other, "rev-parse", "HEAD:secret.txt"))
	writeFile(t, target, ".git/objects/info/alternates", filepath.Join(other, ".git", "objects")+"\n")
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)

	assert.NoFileExists(t, filepath.Join(target, ".git", "objects", "info", "alternates"))
	runGit(t, target, "fsck", "--no-progress")
	_, err := projectGit(target).run(t.Context(), "cat-file", "-e", secret)
	assert.Error(t, err, "plain git in the mirror should no longer read the other repository's objects")
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
}

func TestPushRemovesEveryRedirectEntry(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	outsideDir := t.TempDir()
	writeFile(t, outsideDir, "outside", "outside\n")
	outside := filepath.Join(outsideDir, "outside")
	plant := map[string]func(rel string){
		"file": func(rel string) { writeFile(t, target, gitPath(rel), "planted\n") },
		"symlink": func(rel string) {
			require.NoError(t, os.Symlink(outside, filepath.Join(target, gitPath(rel))))
		},
		"directory": func(rel string) { writeFile(t, target, filepath.Join(gitPath(rel), "inner"), "planted\n") },
	}
	// Each case is one push to the same mirror, which keeps the test fast.
	cases := []struct {
		kind    string
		entries []string
	}{
		{"file", redirectEntries},
		{"symlink", []string{"commondir", "objects/info/alternates", "shallow"}},
		{"directory", []string{"gitdir", "objects/info/alternates", "info/grafts"}},
	}
	for _, tc := range cases {
		for _, rel := range tc.entries {
			plant[tc.kind](rel)
		}
		writeFile(t, src, "README.md", "changed before the "+tc.kind+" push\n")

		reports := h.mustPush(root)

		assert.False(t, reports[0].Unchanged, tc.kind)
		for _, rel := range redirectEntries {
			_, err := os.Lstat(filepath.Join(target, gitPath(rel)))
			assert.ErrorIs(t, err, fs.ErrNotExist, "%s %s", tc.kind, rel)
		}
	}
	assert.Equal(t, map[string]string{"outside": "outside\n"}, treeFiles(t, outsideDir))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	runGit(t, target, "fsck", "--no-progress")
}

func TestUnchangedPushRemovesPlantedCommondir(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	common := t.TempDir()
	writeFile(t, common, "HEAD", "ref: refs/heads/main\n")
	writeFile(t, common, "objects/info/keep", "\n")
	writeFile(t, target, ".git/commondir", common+"\n")

	reports := h.mustPush(root)

	assert.True(t, reports[0].Unchanged)
	assert.Empty(t, reports[0].Kept)
	assert.NoFileExists(t, filepath.Join(target, ".git", "commondir"))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	assert.Equal(t, "main\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
}

func TestPushKeepsOtherGitEntries(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, ".git/COMMIT_EDITMSG", "node message\n")
	writeFile(t, target, ".git/logs/HEAD", "node log\n")
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)

	assert.Equal(t, "node message\n", readFile(t, target, ".git/COMMIT_EDITMSG"))
	assert.Equal(t, "node log\n", readFile(t, target, ".git/logs/HEAD"))
}

func TestPushLeavesSymlinkedRefsTargetAlone(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	other := newOriginRepo(t)
	runGit(t, other, "branch", "b1")
	runGit(t, other, "branch", "b2")
	otherRefs := filepath.Join(other, ".git", "refs")
	beforeRefs, beforeFiles := runGit(t, other, "for-each-ref"), treeFiles(t, otherRefs)
	heads := filepath.Join(target, ".git", "refs", "heads")
	require.NoError(t, os.RemoveAll(heads))
	require.NoError(t, os.Symlink(filepath.Join(otherRefs, "heads"), heads))
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)

	assert.Equal(t, beforeRefs, runGit(t, other, "for-each-ref"))
	assert.Equal(t, beforeFiles, treeFiles(t, otherRefs))
	info, err := os.Lstat(heads)
	require.NoError(t, err)
	assert.True(t, info.IsDir(), info.Mode().String())
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
}

func TestPushWritesNothingOutsideThroughGitSymlinks(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	logsOutside, objectsOutside := t.TempDir(), t.TempDir()
	logs := filepath.Join(target, ".git", "logs", "refs")
	require.NoError(t, os.MkdirAll(filepath.Dir(logs), 0o755))
	require.NoError(t, os.RemoveAll(logs))
	require.NoError(t, os.Symlink(logsOutside, logs))
	objects := filepath.Join(target, ".git", "objects")
	require.NoError(t, os.RemoveAll(objects))
	require.NoError(t, os.Symlink(objectsOutside, objects))
	writeFile(t, target, "local.txt", "forces a capture\n")
	writeFile(t, src, "README.md", "changed\n")

	reports := h.mustPush(root)

	require.NotEmpty(t, reports[0].Captured)
	emptyDir(t, logsOutside)
	emptyDir(t, objectsOutside)
	info, err := os.Lstat(objects)
	require.NoError(t, err)
	assert.True(t, info.IsDir(), info.Mode().String())
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	runGit(t, target, "fsck", "--no-progress")
}

func TestPushReplacesSymlinkedGitDir(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	moved := filepath.Join(t.TempDir(), "git")
	require.NoError(t, os.Rename(filepath.Join(target, ".git"), moved))
	require.NoError(t, os.Symlink(moved, filepath.Join(target, ".git")))
	before := treeFiles(t, moved)
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)

	assert.Equal(t, before, treeFiles(t, moved))
	info, err := os.Lstat(filepath.Join(target, ".git"))
	require.NoError(t, err)
	assert.True(t, info.IsDir(), info.Mode().String())
	assert.Equal(t, "changed\n", readFile(t, target, "README.md"))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	runGit(t, target, "fsck", "--no-progress")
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

	h.mustPush(root)

	emptyDir(t, outside)
	fi, err := os.Lstat(info)
	require.NoError(t, err)
	assert.True(t, fi.IsDir(), fi.Mode().String())
	assert.FileExists(t, filepath.Join(info, "exclude"))
}

func TestCaptureIgnoresPlantedAlternates(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	other := newOriginRepo(t)
	writeFile(t, other, "secret.txt", "the other repository's secret\n")
	runGit(t, other, "add", "secret.txt")
	runGit(t, other, "commit", "-q", "-m", "secret")
	otherHead := strings.TrimSpace(runGit(t, other, "rev-parse", "HEAD"))
	secret := strings.TrimSpace(runGit(t, other, "rev-parse", "HEAD:secret.txt"))
	writeFile(t, target, ".git/objects/info/alternates", filepath.Join(other, ".git", "objects")+"\n")
	writeFile(t, target, ".git/refs/heads/main", otherHead+"\n")
	writeFile(t, target, "local.txt", "node work\n")

	reports := h.mustPush(root)

	name := reports[0].Captured
	require.Regexp(t, capturePattern, name)
	objects := runState(t, h, target, "rev-list", "--objects", capturedPrefix+name)
	assert.NotContains(t, objects, otherHead)
	assert.NotContains(t, objects, secret)
	_, err := stateMirror(t, h, target).git.run(t.Context(), "cat-file", "-e", secret)
	assert.Error(t, err, "the mirror's repository should never have the other repository's objects")

	writeFile(t, target, "more.txt", "more node work\n")
	fetched := h.fetch(root)
	require.NoError(t, fetched.err)
	require.NoError(t, fetched.serveErr)
	_, err = projectGit(src).run(t.Context(), "cat-file", "-e", secret)
	assert.Error(t, err, "the fetched pack should hold none of the other repository's objects")
}

func TestPushKeepsCommitTheNodeMadeOnItsBranch(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, "fix.go", "package main // fixed on the node\n")
	runGit(t, target, "add", "fix.go")
	runGit(t, target, "commit", "-q", "-m", "fix on the node")
	node := strings.TrimSpace(runGit(t, target, "rev-parse", "HEAD"))
	writeFile(t, src, "feature.go", "package main\n")
	runGit(t, src, "add", "feature.go")
	runGit(t, src, "commit", "-q", "-m", "feature")

	results := pushResults(t, h, root)

	require.NotEmpty(t, results)
	kept := results[0].Kept
	require.Regexp(t, capturePattern, kept)
	assert.True(t, strings.HasSuffix(kept, "-"+node[:8]), kept)
	assert.NotEmpty(t, results[0].Captured)
	assert.Equal(t, node+"\n", runGit(t, target, "rev-parse", keptPrefix+kept))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "refs/heads/main"))
	assert.Equal(t, "main\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.NoFileExists(t, filepath.Join(target, "fix.go"))
	runGit(t, target, "fsck", "--no-progress")
}

func TestUnchangedPushRestoresMovedHead(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	runGit(t, target, "commit", "-q", "--allow-empty", "-m", "empty on the node")
	node := strings.TrimSpace(runGit(t, target, "rev-parse", "HEAD"))

	results := pushResults(t, h, root)

	require.NotEmpty(t, results)
	assert.False(t, results[0].Unchanged)
	assert.Empty(t, results[0].Captured)
	require.Regexp(t, capturePattern, results[0].Kept)
	assert.Equal(t, node+"\n", runGit(t, target, "rev-parse", keptPrefix+results[0].Kept))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))

	again := h.mustPush(root)

	assert.True(t, again[0].Unchanged)
}

func TestPushKeepsBranchTheNodeMade(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	runGit(t, target, "branch", "node-work")
	node := runGit(t, target, "rev-parse", "node-work")
	writeFile(t, src, "feature.go", "package main\n")
	runGit(t, src, "add", "feature.go")
	runGit(t, src, "commit", "-q", "-m", "feature")

	h.mustPush(root)

	assert.Equal(t, node, runGit(t, target, "rev-parse", "refs/heads/node-work"))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
}

func TestPushFollowsBranchRenamedToNestedName(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	rename := func(from, to string) {
		runGit(t, src, "checkout", "-q", "--detach")
		runGit(t, src, "branch", "-D", from)
		runGit(t, src, "checkout", "-q", "-b", to)
	}
	runGit(t, src, "branch", "-m", "main", "topic")
	h.mustPush(root)
	assert.Equal(t, "topic\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))

	rename("topic", "topic/sub")
	reports := h.mustPush(root)

	assert.False(t, reports[0].Unchanged)
	assert.Equal(t, "topic/sub\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.Equal(t, "refs/heads/topic/sub\n", runGit(t, target, "for-each-ref", "--format=%(refname)", "refs/heads/"))

	rename("topic/sub", "topic")
	reports = h.mustPush(root)

	assert.False(t, reports[0].Unchanged)
	assert.Equal(t, "topic\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.Equal(t, "refs/heads/topic\n", runGit(t, target, "for-each-ref", "--format=%(refname)", "refs/heads/"))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
	runGit(t, target, "fsck", "--no-progress")
}

func TestPushMovesNodeRefsInTheWayAside(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	head := strings.TrimSpace(runGit(t, target, "rev-parse", "HEAD"))
	writeFile(t, target, ".git/packed-refs", "# pack-refs with: peeled fully-peeled sorted \n"+head+" refs/heads/topic/y\n")
	runGit(t, target, "branch", "topic/x")
	runGit(t, src, "checkout", "-q", "-b", "topic")

	results := pushResults(t, h, root)

	require.NotEmpty(t, results)
	kept := results[0].Kept
	require.Regexp(t, capturePattern, kept)
	assert.True(t, strings.HasSuffix(kept, "-"+head[:8]), kept)
	assert.Equal(t, head+"\n", runGit(t, target, "rev-parse", keptPrefix+kept+"/heads/topic/x"))
	assert.Equal(t, head+"\n", runGit(t, target, "rev-parse", keptPrefix+kept+"/heads/topic/y"))
	assert.Equal(t, "topic\n", runGit(t, target, "symbolic-ref", "--short", "HEAD"))
	assert.Equal(t, "refs/heads/topic\n", runGit(t, target, "for-each-ref", "--format=%(refname)", "refs/heads/"))
	assert.NotContains(t, readFile(t, target, ".git/packed-refs"), "topic/y")
	runGit(t, target, "fsck", "--no-progress")
}

func TestPushMovesUnreadablePackedRefsAside(t *testing.T) {
	h := newHarness(t)
	src := newOriginRepo(t)
	target := newTarget(t)
	root := Root{Dir: src, Target: target}
	h.mustPush(root)
	writeFile(t, target, ".git/packed-refs", "not a packed-refs file\n")
	writeFile(t, src, "README.md", "changed\n")

	h.mustPush(root)

	assert.NoFileExists(t, filepath.Join(target, ".git", "packed-refs"))
	aside, err := filepath.Glob(filepath.Join(target, ".git", "packed-refs.tau-unreadable-*"))
	require.NoError(t, err)
	require.Len(t, aside, 1)
	assert.Equal(t, "not a packed-refs file\n", readFile(t, filepath.Dir(aside[0]), filepath.Base(aside[0])))
	assert.Equal(t, runGit(t, src, "rev-parse", "HEAD"), runGit(t, target, "rev-parse", "HEAD"))
}

func TestParsePackedRefs(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	text := "# pack-refs with: peeled fully-peeled sorted \n" +
		a + " refs/heads/main\n" +
		b + " refs/tags/v1\n^" + a + "\n" +
		a + " refs/heads/topic/x\n"
	p, ok := parsePackedRefs(text)
	require.True(t, ok)
	assert.Equal(t, map[string]string{"refs/heads/main": a, "refs/tags/v1": b, "refs/heads/topic/x": a}, p.ids)
	assert.Equal(t, "# pack-refs with: peeled fully-peeled sorted \n"+a+" refs/heads/main\n"+a+" refs/heads/topic/x\n",
		p.without([]string{"refs/tags/v1"}))
	assert.Equal(t, "# pack-refs with: peeled fully-peeled sorted \n"+b+" refs/tags/v1\n^"+a+"\n",
		p.without([]string{"refs/heads/main", "refs/heads/topic/x"}))

	empty, ok := parsePackedRefs("")
	require.True(t, ok)
	assert.Empty(t, empty.ids)

	for name, bad := range map[string]string{
		"no final newline": a + " refs/heads/main",
		"short ID":         "abc refs/heads/main\n",
		"no name":          a + "\n",
		"escaping name":    a + " refs/../../config\n",
		"peel first":       "^" + a + "\n",
		"two peels":        a + " refs/tags/v1\n^" + a + "\n^" + a + "\n",
		"late header":      a + " refs/heads/main\n# header\n",
		"not a ref":        a + " HEAD\n",
	} {
		_, ok := parsePackedRefs(bad)
		assert.False(t, ok, name)
	}
}

func TestValidRefPath(t *testing.T) {
	for ref, want := range map[string]bool{
		"refs/heads/main":      true,
		"refs/heads/topic/sub": true,
		"HEAD":                 false,
		"refs/heads/../config": false,
		"refs//heads":          false,
		"refs/heads/":          false,
		"refs/heads/a\\b":      false,
		"refs/heads/c:d":       false,
		"/refs/heads/main":     false,
	} {
		assert.Equal(t, want, validRefPath(ref), ref)
	}
}

func TestReadMirrorHead(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	cases := map[string]struct {
		files map[string]string
		link  [2]string
		want  mirrorHead
	}{
		"detached":   {files: map[string]string{"HEAD": a + "\n"}, want: mirrorHead{commit: a}},
		"loose ref":  {files: map[string]string{"HEAD": "ref: refs/heads/main\n", "refs/heads/main": a + "\n"}, want: mirrorHead{ref: "refs/heads/main", commit: a}},
		"packed ref": {files: map[string]string{"HEAD": "ref: refs/heads/main\n", "packed-refs": b + " refs/heads/main\n"}, want: mirrorHead{ref: "refs/heads/main", commit: b}},
		"loose ref wins": {
			files: map[string]string{"HEAD": "ref: refs/heads/main\n", "refs/heads/main": a + "\n", "packed-refs": b + " refs/heads/main\n"},
			want:  mirrorHead{ref: "refs/heads/main", commit: a},
		},
		"unborn branch":   {files: map[string]string{"HEAD": "ref: refs/heads/main\n"}, want: mirrorHead{ref: "refs/heads/main"}},
		"short ID":        {files: map[string]string{"HEAD": "ref: refs/heads/main\n", "refs/heads/main": "abc\n"}, want: mirrorHead{ref: "refs/heads/main"}},
		"escaping ref":    {files: map[string]string{"HEAD": "ref: refs/../config\n"}, want: mirrorHead{}},
		"oversized HEAD":  {files: map[string]string{"HEAD": a + strings.Repeat("\n", maxRefFileBytes)}, want: mirrorHead{}},
		"no HEAD":         {want: mirrorHead{}},
		"symlinked ref":   {files: map[string]string{"HEAD": "ref: refs/heads/main\n", "main": a + "\n"}, link: [2]string{"../../main", "refs/heads/main"}, want: mirrorHead{ref: "refs/heads/main"}},
		"symlinked HEAD":  {files: map[string]string{"head": a + "\n"}, link: [2]string{"head", "HEAD"}, want: mirrorHead{}},
		"bad packed-refs": {files: map[string]string{"HEAD": "ref: refs/heads/main\n", "packed-refs": "junk\n"}, want: mirrorHead{ref: "refs/heads/main"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git", "refs", "heads"), 0o755))
			for rel, content := range tc.files {
				writeFile(t, filepath.Join(dir, ".git"), rel, content)
			}
			if tc.link[1] != "" {
				require.NoError(t, os.Symlink(tc.link[0], filepath.Join(dir, ".git", tc.link[1])))
			}
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			got, err := readMirrorHead(root)
			require.NoError(t, root.Close())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMirrorHeadSays(t *testing.T) {
	a := strings.Repeat("a", 40)
	assert.True(t, mirrorHead{ref: "refs/heads/main", commit: a}.says(exportRecord{Commit: a, Branch: "main"}))
	assert.True(t, mirrorHead{commit: a}.says(exportRecord{Commit: a}))
	assert.False(t, mirrorHead{commit: a}.says(exportRecord{Commit: a, Branch: "main"}))
	assert.False(t, mirrorHead{ref: "refs/heads/main", commit: a}.says(exportRecord{Commit: a}))
	assert.False(t, mirrorHead{}.says(exportRecord{}))
}
