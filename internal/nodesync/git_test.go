package nodesync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests isolates every test from the machine's git setup with a
// temporary home directory.
func runTests(m *testing.M) int {
	home, err := os.MkdirTemp("", "nodesync-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	code := runInHome(m, home)
	if err := os.RemoveAll(home); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func runInHome(m *testing.M, home string) int {
	config := "[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n[commit]\n\tgpgSign = false\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(config), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	env := map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"GIT_CONFIG_NOSYSTEM": "1",
	}
	for key, value := range env {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return m.Run()
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git isn't on PATH")
	}
}

// runGit runs git in dir the way a user would and returns its output.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := projectGit(dir).run(t.Context(), args...)
	require.NoError(t, err, "git %s", strings.Join(args, " "))
	return string(out)
}

func TestGitRunnerDropsInheritedGitVariables(t *testing.T) {
	requireGit(t)
	repo := newOriginRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "missing-index"))

	head, err := resolveCommit(t.Context(), projectGit(repo), "HEAD")
	require.NoError(t, err)
	assert.True(t, validObjectID(head))
	status, err := projectGit(repo).line(t.Context(), "status", "--porcelain")
	require.NoError(t, err)
	assert.Empty(t, status)
}

func TestGitRunnerIgnoresReplaceRefs(t *testing.T) {
	requireGit(t)
	repo := newOriginRepo(t)
	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	other := strings.TrimSpace(runGit(t, repo, "commit-tree", "-m", "replacement", head+"^{tree}"))
	runGit(t, repo, "replace", head, other)

	for name, g := range map[string]*gitRunner{"project": projectGit(repo), "isolated": isolatedGit(repo)} {
		c, err := readCommit(t.Context(), g, head)
		require.NoError(t, err, name)
		assert.Equal(t, "initial\n", c.message, name)
	}
}

func TestCurrentBranch(t *testing.T) {
	requireGit(t)
	repo := newOriginRepo(t)
	g := projectGit(repo)
	runGit(t, repo, "tag", "main")

	branch, err := currentBranch(t.Context(), g)
	require.NoError(t, err)
	assert.Equal(t, "main", branch, "a tag of the same name mustn't add heads/")

	runGit(t, repo, "update-ref", "refs/x/y", "HEAD")
	runGit(t, repo, "symbolic-ref", "HEAD", "refs/x/y")
	_, err = currentBranch(t.Context(), g)
	e := requireCode(t, err, CodeUnsupportedProject)
	assert.Contains(t, e.Message, "refs/x/y")

	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	runGit(t, repo, "update-ref", "--no-deref", "HEAD", head)
	branch, err = currentBranch(t.Context(), g)
	require.NoError(t, err)
	assert.Empty(t, branch)
}

func TestHasCommitTree(t *testing.T) {
	requireGit(t)
	repo := newOriginRepo(t)
	g := projectGit(repo)
	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD^{tree}"))

	ok, err := hasCommitTree(t.Context(), g, head)
	require.NoError(t, err)
	assert.True(t, ok)

	ok, err = hasCommitTree(t.Context(), g, tree)
	require.NoError(t, err)
	assert.False(t, ok, "a tree isn't a commit")

	ok, err = hasCommitTree(t.Context(), g, strings.Repeat("1", 40))
	require.NoError(t, err)
	assert.False(t, ok, "an ID the repository doesn't have")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = hasCommitTree(canceled, g, head)
	assert.ErrorIs(t, err, context.Canceled)

	removeLooseObject(t, repo, tree)
	ok, err = hasCommit(t.Context(), g, head)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = hasCommitTree(t.Context(), g, head)
	require.NoError(t, err)
	assert.False(t, ok, "the commit's tree is gone")
}

func TestGitErrorHasExitStatusAndBoundedStderr(t *testing.T) {
	requireGit(t)
	dir := t.TempDir()
	_, err := isolatedGit(dir).run(t.Context(), "init", "-q")
	require.NoError(t, err)

	name := strings.Repeat("x", 3*stderrTailBytes)
	_, err = isolatedGit(dir).run(t.Context(), "cat-file", "-t", name)
	require.Error(t, err)
	gitErr, ok := errors.AsType[*gitError](err)
	require.True(t, ok, "%T", err)
	assert.Positive(t, exitCode(err))
	assert.Contains(t, err.Error(), "exit status")
	assert.LessOrEqual(t, len(gitErr.stderr), stderrTailBytes)
	assert.Contains(t, gitErr.stderr, "Not a valid object name")
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	var tail tailBuffer
	for i := range 3000 {
		_, err := fmt.Fprintf(&tail, "%04d", i)
		require.NoError(t, err)
	}
	got := tail.String()
	assert.Len(t, got, stderrTailBytes)
	assert.True(t, strings.HasSuffix(got, "2999"))

	big := strings.Repeat("a", stderrTailBytes) + "tail"
	_, err := tail.Write([]byte(big))
	require.NoError(t, err)
	assert.Len(t, tail.String(), stderrTailBytes)
	assert.True(t, strings.HasSuffix(tail.String(), "tail"))
}

func TestValidObjectID(t *testing.T) {
	for id, want := range map[string]bool{
		"4b825dc642cb6eb9a060e54bf8d69288fbee4904":  true,
		"4B825DC642CB6EB9A060E54BF8D69288FBEE4904":  false,
		"4b825dc642cb6eb9a060e54bf8d69288fbee490":   false,
		"4b825dc642cb6eb9a060e54bf8d69288fbee49044": false,
		"-b825dc642cb6eb9a060e54bf8d69288fbee4904":  false,
		"4b825dc642cb6eb9a060e54bf8d69288fbee490g":  false,
		"": false,
	} {
		assert.Equal(t, want, validObjectID(id), id)
	}
}

func TestParseCommit(t *testing.T) {
	raw := "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n" +
		"parent 1111111111111111111111111111111111111111\n" +
		"parent 2222222222222222222222222222222222222222\n" +
		"author A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n" +
		"gpgsig -----BEGIN-----\n tree 3333333333333333333333333333333333333333\n -----END-----\n" +
		"\nmessage\n"
	c, err := parseCommit([]byte(raw))
	require.NoError(t, err)
	assert.Equal(t, emptyTreeID, c.tree)
	assert.Equal(t, []string{
		"1111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222",
	}, c.parents)
	assert.Equal(t, "message\n", c.message)

	_, err = parseCommit([]byte("tree nothex\n\nmessage"))
	assert.Error(t, err)
	_, err = parseCommit([]byte("no header end"))
	assert.Error(t, err)
}
