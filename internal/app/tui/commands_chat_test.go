package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/losinggeneration/rovel/backend/headless"
	"github.com/losinggeneration/rovel/geom"
	"github.com/losinggeneration/tau/sdk"
	tauui "github.com/losinggeneration/tau/tui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCmdCopyReportsLocalClipboardFailure(t *testing.T) {
	for _, key := range []string{"WAYLAND_DISPLAY", "TERMUX_VERSION", "SSH_CLIENT", "SSH_CONNECTION", "MOSH_CONNECTION", "PI_CLIPBOARD_OSC52"} {
		t.Setenv(key, "")
	}
	t.Setenv("DISPLAY", ":0")
	t.Setenv("PATH", t.TempDir())
	a := newTestApp(t)
	a.conv.AddAssistantMessage("answer")
	be := headless.New(geom.Size{W: 20, H: 4})
	defer be.Close()
	var err error
	a.app, err = tauui.New(tauui.Opts{Root: tauui.NewText("test"), Backend: be})
	require.NoError(t, err)
	a.loopCtx = &tauui.Ctx{ClipboardWrite: func(string) { t.Fatal("error-returning copy path bypassed") }}
	var last string
	var poll func(*tauui.UpdateCtx)
	poll = func(*tauui.UpdateCtx) {
		msgs := a.conv.Messages()
		if last = msgs[len(msgs)-1].Text; strings.HasPrefix(last, "copy:") {
			a.app.Quit()
			return
		}
		go func() { assert.NoError(t, a.app.Post(poll)) }()
	}
	require.NoError(t, a.app.Post(func(u *tauui.UpdateCtx) {
		cmdCopy(a, "")
		poll(u)
	}))
	require.NoError(t, a.app.Run())
	assert.Contains(t, last, "copy: clipboard unavailable")
	assert.NotContains(t, last, "copied last")
}

func TestCmdImportConfirmsImportsAndResumes(t *testing.T) {
	for _, answer := range []string{"yes", "no", "fail"} {
		t.Run(answer, func(t *testing.T) {
			a, _ := nativeDialogApp(t)
			a.sess.(*fakeSession).stateCWD = "/work"
			var imported []string
			a.importSession = func(_ context.Context, src, cwd string) (string, error) {
				imported = append(imported, src+"|"+cwd)
				if answer == "fail" {
					return "", errors.New("session x is already stored")
				}
				return "imported-id", nil
			}
			var resumed string
			a.sessionFactory = func(_ context.Context, opts sdk.SessionOptions) (sdk.Session, error) {
				resumed = opts.SessionID
				return &fakeSession{stateID: "imported-id", stateCWD: "/work"}, nil
			}
			require.NoError(t, a.app.Post(func(*tauui.UpdateCtx) { cmdImport(a, `"/tmp/my session.jsonl" extra`) }))
			onFocusedDialog(t, a, "Import session\nReplace current session with /tmp/my session.jsonl?", func(*tauui.UpdateCtx) {
				if answer == "no" {
					a.dialogPicker.HandleAction(int(tauui.ActionMoveDown), nil)
				}
				a.dialogPicker.HandleAction(int(tauui.ActionActivate), nil)
				var settled func(*tauui.UpdateCtx)
				settled = func(*tauui.UpdateCtx) {
					msgs := a.conv.Messages()
					if len(msgs) == 0 {
						require.NoError(t, a.app.Post(settled))
						return
					}
					a.app.Quit()
				}
				require.NoError(t, a.app.Post(settled))
			})
			require.NoError(t, a.app.Run())

			msgs := a.conv.Messages()
			last := msgs[len(msgs)-1].Text
			switch answer {
			case "yes":
				assert.Equal(t, []string{"/tmp/my session.jsonl|/work"}, imported)
				assert.Equal(t, "imported-id", resumed)
				assert.Equal(t, "Session imported from: /tmp/my session.jsonl", last)
				assert.Equal(t, "imported-id", a.sess.State().SessionID())
			case "no":
				assert.Empty(t, imported)
				assert.Empty(t, resumed)
				assert.Equal(t, "Import cancelled", last)
			case "fail":
				assert.Empty(t, resumed)
				assert.Equal(t, "Failed to import session: session x is already stored", last)
			}
		})
	}
}

// sessionTreeWithin draws sessions, failing the test when drawing doesn't
// finish promptly.
func sessionTreeWithin(t *testing.T, sessions []sdk.SessionInfo, activeID string) string {
	t.Helper()
	done := make(chan string, 1)
	go func() { done <- formatSessionTree(sessions, activeID) }()
	select {
	case out := <-done:
		return out
	case <-time.After(time.Second):
		t.Fatal("drawing the session tree didn't finish")
		return ""
	}
}

func sessionTreeRow(t *testing.T, tree, label string) string {
	t.Helper()
	for row := range strings.SplitSeq(tree, "\n") {
		if strings.Contains(row, label) {
			return row
		}
	}
	t.Fatalf("tree has no row for %q:\n%s", label, tree)
	return ""
}

func TestFormatSessionTreeDuplicateIDCycleFinishes(t *testing.T) {
	x := "x"
	for _, tc := range []struct {
		name       string
		parentNode string
	}{
		{name: "parent on its own machine"},
		{name: "copy", parentNode: "a-host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := sessionTreeWithin(t, []sdk.SessionInfo{
				{ID: x, Node: "a", Name: "first", Created: "2026-01-01T00:00:00Z"},
				{ID: x, Node: "b", Name: "second", ParentID: &x, ParentNode: tc.parentNode, Created: "2026-01-02T00:00:00Z"},
			}, "")
			assert.Equal(t, "Session tree:\n├─   x  a · first\n└─   x  b · second", tree)
		})
	}
}

func TestFormatSessionTreeParentCycleShowsEverySession(t *testing.T) {
	a, b := "a", "b"
	tree := sessionTreeWithin(t, []sdk.SessionInfo{
		{ID: "root", Name: "root", Created: "2026-01-01T00:00:00Z"},
		{ID: a, Name: "loop a", ParentID: &b, Created: "2026-01-02T00:00:00Z"},
		{ID: b, Name: "loop b", ParentID: &a, Created: "2026-01-03T00:00:00Z"},
	}, "")
	assert.Equal(t, "Session tree:\n├─   root  root\n└─   a  loop a\n   └─   b  loop b", tree)
}

func TestFormatSessionTreeMarksActiveMachineOnly(t *testing.T) {
	tree := sessionTreeWithin(t, []sdk.SessionInfo{
		{ID: "x", Node: "n64", Name: "theirs", Created: "2026-01-01T00:00:00Z"},
		{ID: "x", Name: "mine", Created: "2026-01-02T00:00:00Z"},
	}, "x")
	assert.Contains(t, sessionTreeRow(t, tree, "mine"), "─ * x")
	assert.NotContains(t, sessionTreeRow(t, tree, "theirs"), "*", "the other machine's session with the active ID is marked")
}

func TestFormatSessionTreeCopyUnderParentOnOtherMachine(t *testing.T) {
	src := "src"
	tree := sessionTreeWithin(t, []sdk.SessionInfo{
		{ID: src, Node: "n64", Name: "source", Created: "2026-01-01T00:00:00Z"},
		{ID: "copy", Name: "copy", ParentID: &src, ParentNode: "n64-host", Created: "2026-01-02T00:00:00Z"},
	}, "copy")
	assert.Equal(t, "Session tree:\n└─   src  n64 · source\n   └─ * copy  copy", tree)

	t.Run("parent on two machines", func(t *testing.T) {
		tree := sessionTreeWithin(t, []sdk.SessionInfo{
			{ID: src, Node: "n64", Name: "source", Created: "2026-01-01T00:00:00Z"},
			{ID: src, Node: "build", Name: "other source", Created: "2026-01-02T00:00:00Z"},
			{ID: "copy", Name: "copy", ParentID: &src, ParentNode: "n64-host", Created: "2026-01-03T00:00:00Z"},
		}, "")
		assert.True(t, strings.HasPrefix(sessionTreeRow(t, tree, "copy  copy"), "└─ "), "a copy whose parent ID is on two machines isn't a root:\n%s", tree)
	})

	t.Run("not a copy", func(t *testing.T) {
		tree := sessionTreeWithin(t, []sdk.SessionInfo{
			{ID: src, Node: "n64", Name: "source", Created: "2026-01-01T00:00:00Z"},
			{ID: "child", Name: "child", ParentID: &src, Created: "2026-01-02T00:00:00Z"},
		}, "")
		assert.Equal(t, "Session tree:\n├─   src  n64 · source\n└─   child  child", tree, "a parent was looked up on another machine")
	})
}

func TestFormatSessionTreeKeepsColonIDApartFromOtherMachine(t *testing.T) {
	const id = "0d9a1c2e-0000-4000-8000-000000000001"
	tree := sessionTreeWithin(t, []sdk.SessionInfo{
		{ID: "n64:" + id, Name: "mine", Created: "2026-01-01T00:00:00Z"},
		{ID: id, Node: "n64", Name: "theirs", Created: "2026-01-02T00:00:00Z"},
	}, "")
	assert.Equal(t, "Session tree:\n├─   n64:0d9a  mine\n└─   0d9a1c2e  n64 · theirs", tree)
}

func TestFormatSessionTreeCleansOtherMachinesText(t *testing.T) {
	tree := sessionTreeWithin(t, []sdk.SessionInfo{
		{ID: "named", Node: hostileSessionText, Name: hostileSessionText, Created: "2026-01-01T00:00:00Z"},
		{ID: "prompted", Node: hostileSessionText, FirstPrompt: hostileSessionText, Created: "2026-01-02T00:00:00Z"},
	}, "")
	rows := strings.Split(tree, "\n")
	require.Len(t, rows, 3, "a session's text broke the tree's rows:\n%q", tree)
	for _, row := range rows {
		assertTerminalSafe(t, row)
	}
	label := cleanHostileSessionText + " · " + cleanHostileSessionText
	assert.Equal(t, "Session tree:\n├─   named  "+label+"\n└─   prompted  "+label, tree)
}

func TestPathCommandArgumentHonorsQuotes(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "",
		"  a.jsonl b":       "a.jsonl",
		`"my file.jsonl" x`: "my file.jsonl",
		`'it.jsonl'`:        "it.jsonl",
		`"unclosed.jsonl`:   "",
	} {
		assert.Equal(t, want, pathCommandArgument(in), in)
	}
	a := newTestApp(t)
	cmdImport(a, "")
	msgs := a.conv.Messages()
	require.NotEmpty(t, msgs)
	assert.Equal(t, "Usage: /import <path.jsonl>", msgs[len(msgs)-1].Text)
}
