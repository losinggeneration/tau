package tui

import (
	"testing"

	"github.com/losinggeneration/rovel/backend/ansi"
	"github.com/losinggeneration/tau/rpc/coord"
	tauui "github.com/losinggeneration/tau/tui"
	"github.com/losinggeneration/tau/tui/keymap"
	"github.com/stretchr/testify/require"
)

func TestInstancePickerShowsAndFiltersFirstPrompt(t *testing.T) {
	const cwd = "/project"
	instances := []coord.Instance{
		{ID: "worker-a", CWD: cwd, SessionID: "session-a", FirstPrompt: "Fix\n  the picker", State: coord.StateWorking},
		{ID: "worker-b", CWD: cwd, SessionID: "session-b", FirstPrompt: "Review the tests", State: coord.StateAwaitingUser},
		{ID: "worker-c", CWD: cwd, SessionID: "session-c", State: coord.StateAwaitingUser},
	}
	items := instancePickerItems(instances, cwd, "", "worker-a", "")
	require.Len(t, items, 4)
	require.Equal(t, cwd, items[0].Name)
	require.Equal(t, "worker-a | working · current", items[0].Description)
	require.Equal(t, "Fix the picker", items[0].Detail)
	require.Equal(t, "Review the tests", items[1].Detail)
	require.Equal(t, "No messages yet", items[2].Detail)
	require.Equal(t, NewInstanceChoice, items[3].Value)
	require.Equal(t, cwd, items[3].Detail)

	filtered := instancePickerItems(instances, cwd, "", "worker-a", "PICKER")
	require.Len(t, filtered, 1)
	require.Equal(t, "worker-a", filtered[0].Value)
}

func TestInstancePickerNamesStartNode(t *testing.T) {
	items := instancePickerItems(nil, "/a", "", "", "")
	require.Len(t, items, 1)
	require.Equal(t, "Start a new instance", items[0].Name)
	require.Equal(t, NewInstanceChoice, items[0].Value)

	items = instancePickerItems(nil, "/a", "n64", "", "")
	require.Len(t, items, 1)
	require.Equal(t, "Start a new instance on n64", items[0].Name)
	require.Equal(t, "/a", items[0].Detail)
	require.Equal(t, NewInstanceChoice, items[0].Value)
	require.Len(t, instancePickerItems(nil, "/a", "n64", "", "N64"), 1, "the node matches the filter")
	require.Empty(t, instancePickerItems(nil, "/a", "", "", "n64"))

	unsafe := "n64\x1b[2J"
	items = instancePickerItems(nil, "/a", unsafe, "", "")
	require.Equal(t, "Start a new instance on "+sanitizeStatus(unsafe), items[0].Name)
	require.NotContains(t, items[0].Name, "\x1b")
}

func TestInstancePickerMarksOutdatedStatus(t *testing.T) {
	instances := []coord.Instance{
		{ID: "worker-a", CWD: "/a", State: coord.StateAwaitingUser, Outdated: true},
		{ID: "worker-b", CWD: "/b", State: coord.StateWorking, PendingInputs: 2, Outdated: true},
		{ID: "worker-c", CWD: "/c", State: coord.StateWorking},
	}
	items := instancePickerItems(instances, "/a", "", "worker-a", "")
	require.Equal(t, "worker-a | awaiting user ⟳ · current", items[0].Description)
	require.Equal(t, "worker-b | needs input (2) ⟳", items[1].Description)
	require.Equal(t, "worker-c | working", items[2].Description)
}

func TestInstancePickerShowsInstanceAndSessionNames(t *testing.T) {
	instances := []coord.Instance{
		{ID: "worker-a", Name: "API work", CWD: "/a", SessionName: "Auth fixes", FirstPrompt: "Fix auth", State: coord.StateWorking},
		{ID: "worker-b", CWD: "/b", SessionName: "review-the-tests", FirstPrompt: "Review the tests", State: coord.StateWorking},
	}
	items := instancePickerItems(instances, "/a", "", "", "")
	require.Equal(t, "API work | /a", items[0].Name)
	require.Equal(t, "Auth fixes", items[0].Detail)
	require.Equal(t, "/b", items[1].Name)
	require.Equal(t, "Review the tests", items[1].Detail, "a derived slug should not replace the prompt")
	for _, filter := range []string{"api work", "auth fixes"} {
		filtered := instancePickerItems(instances, "/a", "", "", filter)
		require.Len(t, filtered, 1, filter)
		require.Equal(t, "worker-a", filtered[0].Value)
	}
}

func TestInstancePickerShowsRemoteNode(t *testing.T) {
	instances := []coord.Instance{
		{ID: "worker-a", Name: "API work", CWD: "/a", State: coord.StateAwaitingUser},
		{ID: "worker-r", Name: "Builds", CWD: "/srv/build", Node: "n64", State: coord.StateWorking, LinkState: coord.LinkConnected},
	}
	items := instancePickerItems(instances, "/a", "", "", "")
	require.Len(t, items, 3)
	require.Equal(t, "API work | /a", items[0].Name, "a local title has no node")
	require.Equal(t, "worker-a | awaiting user", items[0].Description)
	require.Equal(t, "n64: Builds | /srv/build", items[1].Name)
	require.Equal(t, "worker-r | working", items[1].Description)
	require.True(t, pickerCanOpen(instances, "worker-r"))

	filtered := instancePickerItems(instances, "/a", "", "", "N64")
	require.Len(t, filtered, 1)
	require.Equal(t, "worker-r", filtered[0].Value)
}

func TestInstancePickerListsUnreachableRemoteInstance(t *testing.T) {
	instances := []coord.Instance{
		{ID: "worker-a", CWD: "/a", State: coord.StateWorking, LinkState: coord.LinkDisconnected},
		{ID: "worker-b", CWD: "/b", State: coord.StateWorking, LinkState: coord.LinkExited},
		{ID: "worker-c", CWD: "/c", Node: "n64", State: coord.StateWorking, LinkState: coord.LinkDisconnected},
		{ID: "worker-d", CWD: "/d", Node: "n64", State: coord.StateWorking, LinkState: coord.LinkExited},
		{ID: "worker-u", CWD: "/u", Node: "n64", State: coord.StateWorking, LinkState: coord.LinkUnreachable, Outdated: true},
	}
	items := instancePickerItems(instances, "/a", "", "", "")
	require.Len(t, items, 2, "only the unreachable remote instance and the start row are listed")
	require.Equal(t, "worker-u", items[0].Value)
	require.Equal(t, "n64: /u", items[0].Name)
	require.Equal(t, "worker-u | unreachable ⟳", items[0].Description)
	require.False(t, pickerCanOpen(instances, "worker-u"))
	require.True(t, pickerCanOpen(instances, NewInstanceChoice))
}

func TestInstancePickerListsRemoteUnsafeInstance(t *testing.T) {
	instances := []coord.Instance{
		{ID: "worker-l", CWD: "/l", State: coord.StateAwaitingUser, Unsafe: true},
		{ID: "worker-x", CWD: "/x", Node: "n64", State: coord.StateAwaitingUser, Unsafe: true},
	}
	items := instancePickerItems(instances, "/l", "", "", "")
	require.Len(t, items, 3)
	require.Equal(t, "worker-l | awaiting user", items[0].Description)
	require.Equal(t, "worker-x | awaiting user", items[1].Description, "an unsafe instance on a node is listed as a local one")
	require.True(t, pickerCanOpen(instances, "worker-l"))
	require.True(t, pickerCanOpen(instances, "worker-x"), "an unsafe instance on a node opens as a local one")
	for _, act := range []tauui.Action{instancePickerRestart, instancePickerStop, instancePickerRename} {
		got, handled := instancePickerAction(act, instances, "worker-x")
		require.True(t, handled)
		require.Equal(t, []coord.Instance{instances[1]}, got.Targets, "%v on an unsafe instance on a node", act)
	}
}

func TestInstancePickerFollowsRemoteReachability(t *testing.T) {
	remote := coord.Instance{ID: "worker-r", CWD: "/r", Node: "n64", State: coord.StateAwaitingUser, LinkState: coord.LinkConnected}
	instances := []coord.Instance{{ID: "worker-a", CWD: "/a", State: coord.StateAwaitingUser}, remote}

	lost := remote
	lost.LinkState = coord.LinkUnreachable
	instances = updatePickerInstances(instances, coord.Frame{Type: coord.TypeInstanceUpdate, InstanceID: remote.ID, Instance: &lost})
	items := instancePickerItems(instances, "/a", "", "", "")
	require.Equal(t, "worker-r | unreachable", items[1].Description)
	require.False(t, pickerCanOpen(instances, remote.ID))

	instances = updatePickerInstances(instances, coord.Frame{Type: coord.TypeInstanceUpdate, InstanceID: remote.ID, Instance: &remote})
	items = instancePickerItems(instances, "/a", "", "", "")
	require.Equal(t, "worker-r | awaiting user", items[1].Description)
	require.True(t, pickerCanOpen(instances, remote.ID))
}

func TestInstancePickerActionsIgnoreUncontrollableInstances(t *testing.T) {
	instances := []coord.Instance{
		{ID: "worker-a", CWD: "/a", State: coord.StateAwaitingUser, Outdated: true},
		{ID: "worker-u", CWD: "/u", Node: "n64", State: coord.StateAwaitingUser, LinkState: coord.LinkUnreachable, Outdated: true},
		{ID: "worker-x", CWD: "/x", Node: "n64", State: coord.StateAwaitingUser, Unsafe: true, Outdated: true},
	}
	for _, act := range []tauui.Action{instancePickerRestart, instancePickerStop, instancePickerRename} {
		got, handled := instancePickerAction(act, instances, "worker-u")
		require.True(t, handled)
		require.Zero(t, got, "%v on an unreachable instance", act)
	}
	got, handled := instancePickerAction(instancePickerRestartOutdated, instances, "worker-a")
	require.True(t, handled)
	require.Equal(t, InstanceSelection{Action: InstanceActionRestartOutdated, Targets: []coord.Instance{instances[0], instances[2]}}, got)
}

func TestInstancePromptsNameRemoteNode(t *testing.T) {
	local := coord.Instance{ID: "a", CWD: "/local", State: coord.StateWorking}
	remote := coord.Instance{ID: "b", CWD: "/remote", Node: "n64", State: coord.StateWorking}

	require.Equal(t, "Stop this worker for all clients?\n/local", instanceStopPrompt(local))
	require.Equal(t, "Stop this worker for all clients?\nn64: /remote", instanceStopPrompt(remote))
	require.Equal(t, "Name this instance — Enter save · Esc cancel\nn64: /remote", instanceNameHeader(remote))
	prompt, ok := instanceManagementPrompt(InstanceActionRestart, []coord.Instance{local, remote})
	require.True(t, ok)
	require.Equal(t, "Restart 2 workers for all clients? Working or awaiting input:\n/local\nn64: /remote", prompt)
}

func TestNodeProjectTrustPrompt(t *testing.T) {
	require.Equal(t, "Trust this project on n64?\n/srv/app\nIt holds project settings or extensions. n64 hasn't been told to trust it.",
		nodeTrustPrompt("n64", "/srv/app"))

	items := nodeTrustItems("n64")
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.Name)
	}
	require.Equal(t, []string{"Don't start", "Start without project resources", "Trust on n64 and start"}, names)

	answers := []ProjectTrustAnswer{TrustDontStart, TrustStartUntrusted, TrustOnNode}
	for i, item := range items {
		require.Equal(t, answers[i], nodeTrustAnswer(item.Value), item.Name)
	}
	require.Equal(t, TrustDontStart, nodeTrustAnswer(""), "escape doesn't start")
}

func TestInstanceNameItems(t *testing.T) {
	require.Equal(t, "Clear name", instanceNameItems("  ")[0].Name)
	require.Equal(t, "Save name", instanceNameItems("API")[0].Name)
}

func TestInstancePickerKeymap(t *testing.T) {
	keymap := sessionSelectorKeymap{keys: instancePickerKey}
	for _, tc := range []struct {
		ks   tauui.Keystroke
		want tauui.Action
	}{
		{tauui.Keystroke{Key: tauui.KeyF1}, instancePickerRestart},
		{tauui.Keystroke{Key: tauui.KeyF1, Mod: tauui.ModShift}, instancePickerRestartOutdated},
		{tauui.Keystroke{Key: tauui.KeyF2}, instancePickerStop},
		{tauui.Keystroke{Key: tauui.KeyF3}, instancePickerRename},
		{tauui.Keystroke{Key: tauui.KeyEsc}, tauui.ActionQuit},
	} {
		act, ok := keymap.Resolve(tauui.KeyCtxGlobal, tc.ks)
		require.True(t, ok, "%+v", tc.ks)
		require.Equal(t, tc.want, act, "%+v", tc.ks)
	}
	_, ok := instancePickerKey(tauui.Keystroke{Key: tauui.KeyF2, Mod: tauui.ModShift})
	require.False(t, ok)
}

func TestInstancePickerTerminalShortcuts(t *testing.T) {
	pickerKeys := sessionSelectorKeymap{keys: instancePickerKey}
	for _, tc := range []struct {
		name, sequence string
		want           tauui.Action
	}{
		{"F1", "\x1bOP", instancePickerRestart},
		{"Shift+F1", "\x1b[1;2P", instancePickerRestartOutdated},
		{"Shift+F1 (legacy)", "\x1b[25~", instancePickerRestartOutdated},
		{"F2", "\x1bOQ", instancePickerStop},
		{"F3", "\x1bOR", instancePickerRename},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var decoder ansi.DecodeInput
			events := decoder.Push(nil, []byte(tc.sequence))
			require.Len(t, events, 1, "terminal sequence %q should produce one key", tc.sequence)
			ke, ok := events[0].(tauui.KeyEvent)
			require.True(t, ok, "%T", events[0])
			action, found := pickerKeys.Resolve(tauui.KeyCtxGlobal, keymap.KeystrokeOf(ke))
			require.True(t, found, "%+v", ke)
			require.Equal(t, tc.want, action)
		})
	}
}

func TestInstancePickerActionTargets(t *testing.T) {
	instances := []coord.Instance{
		{ID: "worker-a", State: coord.StateAwaitingUser, Outdated: true},
		{ID: "worker-b", State: coord.StateAwaitingUser},
		{ID: "worker-c", State: coord.StateWorking, Outdated: true, LinkState: coord.LinkConnected},
		{ID: "worker-d", State: coord.StateAwaitingUser, Outdated: true, LinkState: "disconnected"},
	}

	got, handled := instancePickerAction(instancePickerRestart, instances, "worker-b")
	require.True(t, handled)
	require.Equal(t, InstanceSelection{Action: InstanceActionRestart, Targets: instances[1:2], Value: "worker-b"}, got)

	got, handled = instancePickerAction(instancePickerStop, instances, "worker-a")
	require.True(t, handled)
	require.Equal(t, InstanceSelection{Action: InstanceActionStop, Targets: instances[:1], Value: "worker-a"}, got)

	got, handled = instancePickerAction(instancePickerRestartOutdated, instances, NewInstanceChoice)
	require.True(t, handled)
	require.Equal(t, InstanceSelection{Action: InstanceActionRestartOutdated, Targets: []coord.Instance{instances[0], instances[2]}}, got)

	for _, focused := range []string{NewInstanceChoice, "", "worker-d"} {
		for _, act := range []tauui.Action{instancePickerRestart, instancePickerStop} {
			got, handled = instancePickerAction(act, instances, focused)
			require.True(t, handled)
			require.Zero(t, got)
		}
	}

	got, handled = instancePickerAction(instancePickerRestartOutdated, instances[1:2], "worker-b")
	require.True(t, handled)
	require.Zero(t, got)

	_, handled = instancePickerAction(tauui.ActionQuit, instances, "worker-a")
	require.False(t, handled)
}

func TestInstancePickerFocusRestoresState(t *testing.T) {
	items := []tauui.DialogPickerItem{{Value: "worker-a"}, {Value: "worker-b"}, {Value: NewInstanceChoice}}
	require.Equal(t, 1, instancePickerFocus(items, InstancePickerState{Focused: 0, FocusID: "worker-b"}))
	require.Equal(t, 1, instancePickerFocus(items, InstancePickerState{Focused: 1, FocusID: "stopped"}))
	require.Equal(t, 2, instancePickerFocus(items, InstancePickerState{Focused: 9}))
	require.Equal(t, 0, instancePickerFocus(nil, InstancePickerState{Focused: 3}))
}

func TestInstanceManagementPrompt(t *testing.T) {
	idle := coord.Instance{ID: "a", CWD: "/idle", State: coord.StateAwaitingUser}
	busy := coord.Instance{ID: "b", CWD: "/busy", State: coord.StateWorking}
	waiting := coord.Instance{ID: "c", CWD: "/waiting", State: coord.StateAwaitingUser, PendingInputs: 1}

	_, ok := instanceManagementPrompt(InstanceActionRestartOutdated, []coord.Instance{idle, idle})
	require.False(t, ok)
	confirmed, err := ConfirmInstanceManagement(t.Context(), InstanceActionStop, []coord.Instance{idle})
	require.NoError(t, err)
	require.True(t, confirmed)

	for _, state := range []string{coord.StateUsageLimited, coord.StateRetrying, coord.StatePaused} {
		_, ok = instanceManagementPrompt(InstanceActionStop, []coord.Instance{{ID: "d", CWD: "/stuck", State: state}})
		require.True(t, ok, state)
	}
	_, ok = instanceManagementPrompt(InstanceActionStop, []coord.Instance{{ID: "e", CWD: "/failed", State: coord.StateError}})
	require.False(t, ok)

	prompt, ok := instanceManagementPrompt(InstanceActionStop, []coord.Instance{busy})
	require.True(t, ok)
	require.Equal(t, "Stop this worker for all clients? Working or awaiting input:\n/busy", prompt)

	prompt, ok = instanceManagementPrompt(InstanceActionRestartOutdated, []coord.Instance{idle, busy, waiting})
	require.True(t, ok)
	require.Equal(t, "Restart 3 workers for all clients? Working or awaiting input:\n/busy\n/waiting", prompt)
}
