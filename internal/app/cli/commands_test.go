package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestRootRejectsRemovedRPCMode(t *testing.T) {
	cmd := newRootCommand()
	cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	require.ErrorContains(t, cmd.Run(t.Context(), []string{"tau", "--mode", "rpc"}), "invalid --mode")
}

func TestRootExitsWithStatusWithoutMessageSilently(t *testing.T) {
	exiter, errWriter := cli.OsExiter, cli.ErrWriter
	t.Cleanup(func() { cli.OsExiter, cli.ErrWriter = exiter, errWriter })
	for _, tc := range []struct {
		err        error
		wantCode   int
		wantStderr string
	}{
		{cli.Exit("", 3), 3, ""},
		{cli.Exit("boom", 4), 4, "boom\n"},
	} {
		var (
			stderr bytes.Buffer
			code   int
		)
		cli.OsExiter = func(c int) { code = c }
		cli.ErrWriter = &stderr
		root := newRootCommand()
		node := root.Command("node")
		require.NotNil(t, node)
		run := node.Command("run")
		require.NotNil(t, run)
		run.Action = func(context.Context, *cli.Command) error { return tc.err }
		require.Error(t, root.Run(t.Context(), []string{"tau", "node", "run", "n64", "false"}))
		assert.Equal(t, tc.wantCode, code)
		assert.Equal(t, tc.wantStderr, stderr.String())
	}
}

func TestPipedStdinUsesJavaScriptWhitespaceTrimming(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []string
	}{
		{" \n\t\r\u00a0\u2003\u2028\u2029\ufeff", nil},
		{"\ufeff \n hello\nworld \t\u2029", []string{"hello\nworld"}},
		{" \u0085 \n", []string{"\u0085"}},
	} {
		prompts, err := buildPromptSequence(nil, nil, strings.NewReader(tc.input), false, false)
		require.NoError(t, err)
		assert.Equal(t, tc.want, prompts)
	}
	prompts, err := buildPromptSequence([]string{" positional "}, []string{" message "}, strings.NewReader(" \n stdin \n"), true, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"stdin positional ", " message "}, prompts)
	prompts, err = buildPromptSequence([]string{" positional "}, nil, strings.NewReader("ignored"), true, false)
	require.NoError(t, err)
	assert.Equal(t, []string{" positional "}, prompts)
}

func TestInitialPromptCombinesFirstMessageFlagWithContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "context.md")
	require.NoError(t, os.WriteFile(path, []byte("context"), 0o600))
	wrapped, _, err := expandFileArg(path)
	require.NoError(t, err)
	for _, tc := range []struct {
		args, messages []string
		stdin          string
		want           []string
	}{
		{nil, []string{"first", "second"}, "stdin", []string{"stdinfirst", "second"}},
		{[]string{"@" + path}, []string{"first", "second"}, "stdin", []string{"stdin" + wrapped + "first", "second"}},
		{[]string{"positional", "next"}, []string{"first", "second"}, "stdin", []string{"stdinpositional", "next", "first", "second"}},
		{nil, []string{"first", "second"}, "", []string{"first", "second"}},
	} {
		prompts, _, err := buildPromptSequenceWithFiles(tc.args, tc.messages, strings.NewReader(tc.stdin), false, false)
		require.NoError(t, err)
		assert.Equal(t, tc.want, prompts)
	}
}
