package tui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/losinggeneration/tau/sdk"
)

// hostileSessionText holds an OSC 8 link, a CSI erase, a carriage return,
// a newline and a C1 CSI, as another machine's store could hold.
const hostileSessionText = "a\x1b]8;;http://x\x07b\x1b[2Jc\rd\ne\u009bf"

// cleanHostileSessionText is hostileSessionText as a row shows it.
const cleanHostileSessionText = "abc d ef"

func assertTerminalSafe(t *testing.T, s string) {
	t.Helper()
	for _, unsafe := range []string{"\x1b", "\x07", "\r", "\n", "\u009b", "]8;;", "[2J"} {
		assert.NotContains(t, s, unsafe)
	}
}

func TestSessionInfoDialogPickerItemsCleanOtherMachinesText(t *testing.T) {
	sessions := []sdk.SessionInfo{
		{ID: "prompt", FirstPrompt: hostileSessionText, Name: hostileSessionText, Node: hostileSessionText, ParentNode: hostileSessionText, Model: hostileSessionText, Status: hostileSessionText, CWD: hostileSessionText, Created: "2026-01-02T00:00:00Z"},
		{ID: "named", Name: hostileSessionText, Node: hostileSessionText, Created: "2026-01-01T00:00:00Z"},
	}

	items := sessionInfoDialogPickerItems(sessions, "")
	require.Len(t, items, 2)
	for _, item := range items {
		assertTerminalSafe(t, item.Name)
		assertTerminalSafe(t, item.Description)
	}
	assert.Equal(t, cleanHostileSessionText+" · "+cleanHostileSessionText, items[0].Name)
	assert.Equal(t, cleanHostileSessionText+" · "+cleanHostileSessionText, items[1].Name)
	assert.Contains(t, items[0].Description, "copied from "+cleanHostileSessionText)
	assert.True(t, strings.HasPrefix(items[0].Description, cleanHostileSessionText+" "), "status isn't cleaned: %q", items[0].Description)
}

func TestSessionInfoDialogPickerItemsLabelOtherMachines(t *testing.T) {
	sessions := []sdk.SessionInfo{
		{ID: "own", FirstPrompt: "fix the build", Status: "idle", MessageCount: 2, Created: "2026-01-04T00:00:00Z"},
		{ID: "remote", FirstPrompt: "port the parser", Status: "idle", MessageCount: 5, Created: "2026-01-03T00:00:00Z", Node: "n64"},
		{ID: "here", Name: "notes", Status: "idle", MessageCount: 1, Created: "2026-01-02T00:00:00Z", Node: "local"},
		{ID: "copied", FirstPrompt: "keep going", Status: "idle", MessageCount: 3, Created: "2026-01-01T00:00:00Z", ParentNode: "n64"},
		{ID: "hostile", FirstPrompt: "x", Created: "2025-12-31T00:00:00Z", Node: "n\x1b[2J64", ParentNode: "a\x07b"},
	}

	items := sessionInfoDialogPickerItems(sessions, "")
	require.Len(t, items, 5)

	assert.Equal(t, "fix the build", items[0].Name, "the view's own machine needs no label")
	assert.Equal(t, "own", items[0].Value)
	assert.NotContains(t, items[0].Description, "copied from")

	assert.Equal(t, "n64 · port the parser", items[1].Name)
	assert.Equal(t, "n64:remote", items[1].Value, "the key names the machine as well as the ID")

	assert.Equal(t, "this machine · notes", items[2].Name, "local is this machine in a node's view")
	assert.Equal(t, "local:here", items[2].Value)

	assert.Equal(t, "keep going", items[3].Name)
	assert.Equal(t, "copied", items[3].Value)
	assert.Contains(t, items[3].Description, "copied from n64")

	assert.NotContains(t, items[4].Name, "\x1b")
	assert.NotContains(t, items[4].Description, "\x07")

	filtered := sessionInfoDialogPickerItems(sessions, "n64")
	values := make([]string, 0, len(filtered))
	for _, item := range filtered {
		values = append(values, item.Value)
	}
	assert.Equal(t, []string{"n64:remote", "copied"}, values, "the filter matches the machine and the copy's origin")
}

func TestSessionSourcesErrorJoinsNotices(t *testing.T) {
	err := &SessionSourcesError{Notices: []string{"n64: unreachable", "build: didn't answer in time"}}
	assert.Equal(t, "n64: unreachable; build: didn't answer in time", err.Error())
}
