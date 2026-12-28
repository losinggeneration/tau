// Package nodesync makes a directory on another machine, the target, equal
// to a project's git working tree on this machine, the origin, including
// uncommitted work, and brings the target's changes back.
//
// The origin builds a snapshot commit of the working tree in a private bare
// store, without touching the project's index, refs, or objects, and sends it
// as a git pack. The target keeps its own repository outside the synced
// directory and applies the snapshot with that directory as the work tree,
// first committing any changes it finds there as a captured snapshot. It
// then writes the directory's .git as plain files, so that git works there
// without sync ever trusting what a program in the directory wrote. Both
// ends talk over one byte stream that the caller supplies; see Push, Fetch,
// and Server.Serve.
package nodesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	stderrTailBytes = 4 << 10
	// gitWaitDelay bounds how long a finished or killed git may keep its
	// output pipes open through children it started.
	gitWaitDelay = time.Second
	emptyTreeID  = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var (
	baseGitArgs     = []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}
	isolatedGitArgs = slices.Concat(baseGitArgs, []string{"-c", "core.excludesFile=/dev/null", "-c", "gc.autoDetach=false"})
	isolatedGitEnv  = []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	identityEnv     = []string{
		"GIT_AUTHOR_NAME=Tau", "GIT_AUTHOR_EMAIL=tau@localhost",
		"GIT_COMMITTER_NAME=Tau", "GIT_COMMITTER_EMAIL=tau@localhost",
	}
	fixedDateEnv = []string{"GIT_AUTHOR_DATE=@0 +0000", "GIT_COMMITTER_DATE=@0 +0000"}
)

// gitRunner runs git in one directory with a fixed environment and fixed
// leading arguments.
type gitRunner struct {
	dir  string
	env  []string
	args []string
}

// projectGit runs git in a user's project. It keeps the user's global and
// system configuration so that git sees what it normally would. Sync adds
// GIT_DIR, GIT_COMMON_DIR, and GIT_WORK_TREE before it trusts the runner;
// see openProject.
func projectGit(dir string) *gitRunner {
	return &gitRunner{dir: dir, args: baseGitArgs}
}

// isolatedGit runs git in a repository this package owns, ignoring global
// and system configuration.
func isolatedGit(dir string) *gitRunner {
	return &gitRunner{dir: dir, env: isolatedGitEnv, args: isolatedGitArgs}
}

// with returns a runner that also sets env, which overrides earlier entries
// with the same name.
func (g *gitRunner) with(env ...string) *gitRunner {
	return &gitRunner{dir: g.dir, env: slices.Concat(g.env, env), args: g.args}
}

// withArgs returns a runner that also passes args, such as -c options,
// before every command.
func (g *gitRunner) withArgs(args ...string) *gitRunner {
	return &gitRunner{dir: g.dir, env: g.env, args: slices.Concat(g.args, args)}
}

func (g *gitRunner) command(ctx context.Context, args []string) (*exec.Cmd, *tailBuffer) {
	cmd := exec.CommandContext(ctx, "git", slices.Concat(g.args, args)...)
	cmd.Dir = g.dir
	inherited := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	cmd.Env = slices.Concat(inherited,
		[]string{
			"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C", "GIT_LITERAL_PATHSPECS=1",
			"GIT_NO_REPLACE_OBJECTS=1",
		},
		g.env)
	cmd.WaitDelay = gitWaitDelay
	tail := &tailBuffer{}
	cmd.Stderr = tail
	return cmd, tail
}

// stream runs git with stdin and stdout, either of which may be nil.
func (g *gitRunner) stream(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	cmd, tail := g.command(ctx, args)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	return gitFailure(ctx, args, tail, cmd.Run())
}

func (g *gitRunner) run(ctx context.Context, args ...string) ([]byte, error) {
	return g.runInput(ctx, nil, args...)
}

func (g *gitRunner) runInput(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := g.stream(ctx, stdin, &out, args...)
	return out.Bytes(), err
}

// line runs git and returns its output without the final newline.
func (g *gitRunner) line(ctx context.Context, args ...string) (string, error) {
	return g.lineInput(ctx, nil, args...)
}

func (g *gitRunner) lineInput(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	out, err := g.runInput(ctx, stdin, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

// feed runs git with src as its standard input. When git exits before it
// has read all of src, feed still reads src to its end so that a stream
// carrying src stays in step.
func (g *gitRunner) feed(ctx context.Context, src io.Reader, args ...string) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("git %s: create pipe: %w", args[0], err)
	}
	cmd, tail := g.command(ctx, args)
	cmd.Stdin = pr
	if err := cmd.Start(); err != nil {
		_, drainErr := io.Copy(io.Discard, src)
		return errors.Join(gitFailure(ctx, args, tail, err), drainErr, pr.Close(), pw.Close())
	}
	// The parent's copy of the read end must go, or writes after git exits
	// block instead of failing.
	closeErr := pr.Close()
	sink := &discardOnError{stop: ctx.Err, w: pw}
	_, copyErr := io.Copy(sink, src)
	closeErr = errors.Join(closeErr, pw.Close())
	waitErr := gitFailure(ctx, args, tail, cmd.Wait())
	switch {
	case copyErr != nil:
		return errors.Join(fmt.Errorf("git %s: read input: %w", args[0], copyErr), closeErr)
	case waitErr != nil:
		return errors.Join(waitErr, closeErr)
	case sink.err != nil:
		return errors.Join(fmt.Errorf("git %s: write input: %w", args[0], sink.err), closeErr)
	}
	return closeErr
}

func gitFailure(ctx context.Context, args []string, tail *tailBuffer, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("git %s: %w", args[0], ctxErr)
	}
	return &gitError{command: args[0], err: err, stderr: tail.String()}
}

// gitError is a failed git command. It wraps the exit status and keeps the
// end of what git wrote to standard error.
type gitError struct {
	command string
	err     error
	stderr  string
}

func (e *gitError) Error() string {
	msg := fmt.Sprintf("git %s: %v", e.command, e.err)
	if s := strings.TrimSpace(e.stderr); s != "" {
		msg += ": " + s
	}
	return msg
}

func (e *gitError) Unwrap() error { return e.err }

// exitCode returns git's exit status, or -1 when err isn't an exit status.
func exitCode(err error) int {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return -1
}

// tailBuffer keeps the last stderrTailBytes bytes written to it.
type tailBuffer struct {
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= stderrTailBytes {
		t.buf = append(t.buf[:0], p[len(p)-stderrTailBytes:]...)
		return n, nil
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - stderrTailBytes; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return n, nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

// discardOnError passes writes to w until one fails, then accepts and drops
// the rest, so that a copy into it reads its source to the end. It fails
// once stop reports an error.
type discardOnError struct {
	stop func() error
	w    io.Writer
	err  error
}

func (d *discardOnError) Write(p []byte) (int, error) {
	if err := d.stop(); err != nil {
		return 0, err
	}
	if d.err == nil {
		if _, err := d.w.Write(p); err != nil {
			d.err = err
		}
	}
	return len(p), nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// validObjectID reports whether s is a full SHA-1 object ID in lowercase hex.
func validObjectID(s string) bool {
	return len(s) == 40 && isLowerHex(s)
}

func isLowerHex(s string) bool {
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// resolveCommit returns the commit rev names, or "" when it names none.
func resolveCommit(ctx context.Context, g *gitRunner, rev string) (string, error) {
	out, err := g.line(ctx, "rev-parse", "-q", "--verify", rev+"^{commit}")
	if exitCode(err) == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !validObjectID(out) {
		return "", fmt.Errorf("git rev-parse %s: unexpected output %q", rev, out)
	}
	return out, nil
}

// currentBranch returns the name of the branch HEAD points at, without
// refs/heads/, or "" when HEAD is detached. A symbolic HEAD that points
// outside refs/heads/ is an *Error with CodeUnsupportedProject.
func currentBranch(ctx context.Context, g *gitRunner) (string, error) {
	// --short would print heads/main when a tag is also called main.
	out, err := g.line(ctx, "symbolic-ref", "-q", "HEAD")
	if exitCode(err) == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	branch, ok := strings.CutPrefix(out, "refs/heads/")
	if !ok || branch == "" {
		return "", errorf(CodeUnsupportedProject,
			"HEAD points at %s, which isn't a branch; check out a branch or detach HEAD", clipMessage(out))
	}
	return branch, nil
}

// hasCommit reports whether the repository has the commit id. id must be a
// valid object ID.
func hasCommit(ctx context.Context, g *gitRunner, id string) (bool, error) {
	_, err := g.run(ctx, "cat-file", "-e", id+"^{commit}")
	if err == nil {
		return true, nil
	}
	if exitCode(err) > 0 {
		return false, nil
	}
	return false, err
}

// hasCommitTree reports whether the repository has the commit id and its
// tree, which a pack that excludes id as a base needs. A store can keep a
// commit whose tree lived only in the borrowed project objects and is gone.
// id must be a valid object ID.
func hasCommitTree(ctx context.Context, g *gitRunner, id string) (bool, error) {
	_, err := g.run(ctx, "cat-file", "-e", id+"^{commit}^{tree}")
	if err == nil {
		return true, nil
	}
	if exitCode(err) > 0 {
		return false, nil
	}
	return false, err
}

type commitInfo struct {
	tree    string
	parents []string
	message string
}

func readCommit(ctx context.Context, g *gitRunner, id string) (commitInfo, error) {
	out, err := g.run(ctx, "cat-file", "commit", id)
	if err != nil {
		return commitInfo{}, err
	}
	c, err := parseCommit(out)
	if err != nil {
		return commitInfo{}, fmt.Errorf("commit %s: %w", id, err)
	}
	return c, nil
}

func parseCommit(raw []byte) (commitInfo, error) {
	header, message, ok := bytes.Cut(raw, []byte("\n\n"))
	if !ok {
		return commitInfo{}, errors.New("malformed commit")
	}
	var c commitInfo
	for line := range strings.SplitSeq(string(header), "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tree":
			if c.tree != "" || !validObjectID(value) {
				return commitInfo{}, errors.New("malformed commit tree")
			}
			c.tree = value
		case "parent":
			if !validObjectID(value) {
				return commitInfo{}, errors.New("malformed commit parent")
			}
			c.parents = append(c.parents, value)
		}
	}
	if c.tree == "" {
		return commitInfo{}, errors.New("commit has no tree")
	}
	c.message = string(message)
	return c, nil
}

// addForced adds paths to the index even when git ignores them.
func addForced(ctx context.Context, g *gitRunner, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	var list bytes.Buffer
	for _, p := range paths {
		list.WriteString(p)
		list.WriteByte(0)
	}
	_, err := g.runInput(ctx, &list, "add", "-f", "--pathspec-from-file=-", "--pathspec-file-nul")
	return err
}

// listRefs returns the full names of the refs under prefix.
func listRefs(ctx context.Context, g *gitRunner, prefix string) ([]string, error) {
	out, err := g.run(ctx, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return nil, err
	}
	var refs []string
	for ref := range strings.SplitSeq(string(out), "\n") {
		if ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

func deleteRefs(ctx context.Context, g *gitRunner, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	var batch bytes.Buffer
	for _, ref := range refs {
		batch.WriteString("delete " + ref + "\x00\x00")
	}
	_, err := g.runInput(ctx, &batch, "update-ref", "--stdin", "-z")
	return err
}

// sendPack streams a thin pack of the objects reachable from tip and not
// from bases to w in chunks, and returns the pack's size.
func sendPack(ctx context.Context, g *gitRunner, w io.Writer, tip string, bases []string) (int64, error) {
	var revs strings.Builder
	revs.WriteString(tip + "\n")
	for _, base := range bases {
		// Excluding the base's tree as well marks its files as present when
		// the base isn't an ancestor of tip, as with two snapshots of one
		// HEAD; git otherwise trusts only trees on the walk's boundary.
		revs.WriteString("^" + base + "\n^" + base + "^{tree}\n")
	}
	chunks := newChunkWriter(w)
	counted := &countingWriter{w: chunks}
	err := g.stream(ctx, strings.NewReader(revs.String()), counted,
		"pack-objects", "--thin", "--stdout", "--revs", "--delta-base-offset", "-q")
	if err != nil {
		return counted.n, err
	}
	return counted.n, chunks.Close()
}

// countFiles returns how many paths differ between tip and the first of
// bases, or how many files tip has when there is no base.
func countFiles(ctx context.Context, g *gitRunner, tip string, bases []string) (int, error) {
	args := []string{"ls-tree", "-r", "--name-only", "-z", tip}
	if len(bases) > 0 {
		args = []string{"diff-tree", "-r", "--no-renames", "--name-only", "-z", bases[0], tip}
	}
	out, err := g.run(ctx, args...)
	if err != nil {
		return 0, err
	}
	return bytes.Count(out, []byte{0}), nil
}
