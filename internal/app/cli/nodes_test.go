package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/sandbox"
	"github.com/losinggeneration/tau/rpc/coord"
)

// nodePolicyDir returns a directory only the current user can write. The
// store refuses one group or others can write, and a temporary directory's
// mode follows the umask.
func nodePolicyDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

func TestNodeStoreAddListRemove(t *testing.T) {
	dir := nodePolicyDir(t)
	store := newNodeStore(dir)

	nodes, err := store.List()
	require.NoError(t, err)
	assert.Empty(t, nodes, "a missing file lists nothing")
	peers, err := store.Peers()
	require.NoError(t, err)
	assert.Empty(t, peers)

	build := nodeConfig{Name: "build", Destination: "user@build.example.com"}
	web := nodeConfig{Name: "web-1", Destination: "web", Command: "~/.local/bin/tau"}
	require.NoError(t, store.Add(t.Context(), build))
	require.NoError(t, store.Add(t.Context(), web))

	nodes, err = store.List()
	require.NoError(t, err)
	assert.Equal(t, []nodeConfig{build, web}, nodes)

	info, err := os.Stat(filepath.Join(dir, "nodes.json"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(filepath.Join(dir, "nodes.json.lock"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	data, err := os.ReadFile(filepath.Join(dir, "nodes.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"command": ""`, "an empty command is omitted")

	found, err := store.Remove(t.Context(), "build")
	require.NoError(t, err)
	assert.True(t, found)
	found, err = store.Remove(t.Context(), "build")
	require.NoError(t, err)
	assert.False(t, found)

	nodes, err = store.List()
	require.NoError(t, err)
	assert.Equal(t, []nodeConfig{web}, nodes)
}

func TestNodeStoreCreatesPrivateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tau-sandbox")
	store := newNodeStore(dir)
	nodes, err := store.List()
	require.NoError(t, err)
	assert.Empty(t, nodes, "a missing directory lists nothing")

	require.NoError(t, store.Add(t.Context(), nodeConfig{Name: "build", Destination: "build"}))
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	nodes, err = store.List()
	require.NoError(t, err)
	assert.Equal(t, []nodeConfig{{Name: "build", Destination: "build"}}, nodes)
}

func TestNodeStoreRefusesUnsafeFiles(t *testing.T) {
	valid := []byte(`{"nodes":[{"name":"a","destination":"h"}]}`)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, base string) (dir string)
		want  string
	}{
		{name: "symlinked file", setup: func(t *testing.T, base string) string {
			dir := filepath.Join(base, "policy")
			require.NoError(t, os.Mkdir(dir, 0o700))
			target := filepath.Join(base, "elsewhere.json")
			require.NoError(t, os.WriteFile(target, valid, 0o600))
			require.NoError(t, os.Symlink(target, filepath.Join(dir, "nodes.json")))
			return dir
		}, want: "symbolic link"},
		{name: "FIFO", setup: func(t *testing.T, base string) string {
			dir := filepath.Join(base, "policy")
			require.NoError(t, os.Mkdir(dir, 0o700))
			require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "nodes.json"), 0o600))
			return dir
		}, want: "not a regular file"},
		{name: "directory named nodes.json", setup: func(t *testing.T, base string) string {
			dir := filepath.Join(base, "policy")
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "nodes.json"), 0o700))
			return dir
		}, want: "not a regular file"},
		{name: "group-writable file", setup: func(t *testing.T, base string) string {
			dir := filepath.Join(base, "policy")
			require.NoError(t, os.Mkdir(dir, 0o700))
			path := filepath.Join(dir, "nodes.json")
			require.NoError(t, os.WriteFile(path, valid, 0o600))
			require.NoError(t, os.Chmod(path, 0o620))
			return dir
		}, want: "must not be able to write"},
		{name: "symlinked directory", setup: func(t *testing.T, base string) string {
			target := filepath.Join(base, "real")
			require.NoError(t, os.Mkdir(target, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(target, "nodes.json"), valid, 0o600))
			link := filepath.Join(base, "policy")
			require.NoError(t, os.Symlink(target, link))
			return link
		}, want: "symbolic link"},
		{name: "group-writable directory", setup: func(t *testing.T, base string) string {
			dir := filepath.Join(base, "policy")
			require.NoError(t, os.Mkdir(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "nodes.json"), valid, 0o600))
			require.NoError(t, os.Chmod(dir, 0o770))
			return dir
		}, want: "must not be able to write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newNodeStore(tc.setup(t, t.TempDir()))
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, err := store.List()
				assert.ErrorContains(t, err, tc.want)
				peers, err := store.Peers()
				assert.ErrorContains(t, err, tc.want)
				assert.Empty(t, peers)
				assert.ErrorContains(t, store.Add(t.Context(), nodeConfig{Name: "b", Destination: "h"}), tc.want, "add must not replace an unsafe file")
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("reading the node configuration blocked")
			}
		})
	}
}

func TestDaemonNodeList(t *testing.T) {
	peers, err := daemonNodeList(func() (string, error) { return "", errors.New("no home directory") })()
	require.NoError(t, err)
	assert.Empty(t, peers, "a daemon without a policy directory has no nodes")

	dir := nodePolicyDir(t)
	require.NoError(t, newNodeStore(dir).Add(t.Context(), nodeConfig{Name: "build", Destination: "build"}))
	peers, err = daemonNodeList(func() (string, error) { return dir, nil })()
	require.NoError(t, err)
	assert.Equal(t, []coord.Peer{{Name: "build", Destination: "build"}}, peers)
}

func TestNodeStoreConcurrentWriters(t *testing.T) {
	dir := nodePolicyDir(t)
	first, second := newNodeStore(dir), newNodeStore(dir)
	// Leave room under the node limit for the add in the second phase.
	const rounds = 6
	var wg sync.WaitGroup
	for _, w := range []struct {
		store  *nodeStore
		prefix string
	}{{first, "a"}, {second, "b"}} {
		wg.Go(func() {
			for i := range rounds {
				assert.NoError(t, w.store.Add(t.Context(), nodeConfig{Name: fmt.Sprintf("%s%d", w.prefix, i), Destination: "h"}))
			}
		})
	}
	wg.Wait()
	nodes, err := first.List()
	require.NoError(t, err)
	var want, got []string
	for i := range rounds {
		want = append(want, fmt.Sprintf("a%d", i), fmt.Sprintf("b%d", i))
	}
	for _, n := range nodes {
		got = append(got, n.Name)
	}
	assert.ElementsMatch(t, want, got, "a concurrent add was lost")

	for i := range 24 {
		keep := fmt.Sprintf("keep%d", i)
		var wg sync.WaitGroup
		wg.Go(func() { assert.NoError(t, first.Add(t.Context(), nodeConfig{Name: keep, Destination: "h"})) })
		wg.Go(func() {
			found, err := second.Remove(t.Context(), fmt.Sprintf("a%d", i%rounds))
			assert.NoError(t, err)
			assert.True(t, found, "a concurrent remove missed a%d", i%rounds)
		})
		wg.Wait()
		nodes, err := second.List()
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(nodes, func(n nodeConfig) bool { return n.Name == keep }), "a concurrent remove lost the add of %s", keep)
		found, err := first.Remove(t.Context(), keep)
		require.NoError(t, err)
		require.True(t, found)
		if i%rounds == rounds-1 {
			remaining, err := first.List()
			require.NoError(t, err)
			require.False(t, slices.ContainsFunc(remaining, func(n nodeConfig) bool { return strings.HasPrefix(n.Name, "a") }),
				"a removed node is still listed: %v", remaining)
			for j := range rounds {
				require.NoError(t, first.Add(t.Context(), nodeConfig{Name: fmt.Sprintf("a%d", j), Destination: "h"}))
			}
		}
	}
}

func TestNodeStoreStopsWaitingForLock(t *testing.T) {
	holdLock := func(t *testing.T, dir string) {
		t.Helper()
		other := flock.New(filepath.Join(dir, "nodes.json.lock"), flock.SetPermissions(0o600))
		locked, err := other.TryLock()
		require.NoError(t, err)
		require.True(t, locked)
		t.Cleanup(func() { require.NoError(t, other.Close()) })
	}
	lockedAdd := func(t *testing.T, dir string) {
		t.Helper()
		store := newNodeStore(dir)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		require.ErrorIs(t, store.Add(ctx, nodeConfig{Name: "web", Destination: "web"}), context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 500*time.Millisecond, "add waited past its deadline")

		cancelled, cancelNow := context.WithCancel(t.Context())
		cancelNow()
		require.ErrorIs(t, store.Add(cancelled, nodeConfig{Name: "web", Destination: "web"}), context.Canceled)
	}

	fresh := nodePolicyDir(t)
	holdLock(t, fresh)
	lockedAdd(t, fresh)
	_, err := os.Lstat(filepath.Join(fresh, "nodes.json"))
	assert.ErrorIs(t, err, os.ErrNotExist, "add created the node file without the lock")

	seeded := nodePolicyDir(t)
	require.NoError(t, newNodeStore(seeded).Add(t.Context(), nodeConfig{Name: "build", Destination: "build"}))
	before, err := os.ReadFile(filepath.Join(seeded, "nodes.json"))
	require.NoError(t, err)
	holdLock(t, seeded)
	lockedAdd(t, seeded)
	after, err := os.ReadFile(filepath.Join(seeded, "nodes.json"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "add changed the node file without the lock")
}

func TestNodeStoreLargestConfigurationRoundTrips(t *testing.T) {
	store := newNodeStore(nodePolicyDir(t))
	escaped := strings.Repeat("<>&", maxNodeCommandBytes)
	var want []nodeConfig
	for i := range maxConfiguredNodes {
		n := nodeConfig{
			Name:        fmt.Sprintf("%02d", i) + strings.Repeat("n", 61),
			Destination: escaped[:maxNodeDestinationBytes],
			Command:     escaped[:maxNodeCommandBytes],
		}
		require.NoError(t, store.Add(t.Context(), n))
		want = append(want, n)
	}
	info, err := os.Stat(store.path)
	require.NoError(t, err)
	assert.Greater(t, info.Size(), int64(64<<10), "the list should exceed the old limit")
	nodes, err := store.List()
	require.NoError(t, err)
	assert.Equal(t, want, nodes)
}

func TestNodeStoreSaveRefusesOversizedList(t *testing.T) {
	store := newNodeStore(nodePolicyDir(t))
	kept := nodeConfig{Name: "build", Destination: "h"}
	require.NoError(t, store.Add(t.Context(), kept))
	huge := []nodeConfig{{Name: "big", Destination: "h", Command: strings.Repeat("c", maxNodeFileBytes)}}
	require.ErrorContains(t, store.save(huge), "at most")
	nodes, err := store.List()
	require.NoError(t, err)
	assert.Equal(t, []nodeConfig{kept}, nodes, "an oversized list replaced the file")
}

func TestNodeStoreRejectsInvalidNodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		node nodeConfig
		want string
	}{
		{name: "empty name", node: nodeConfig{Destination: "h"}, want: "node name"},
		{name: "uppercase name", node: nodeConfig{Name: "Build", Destination: "h"}, want: "node name"},
		{name: "name starting with a dot", node: nodeConfig{Name: ".build", Destination: "h"}, want: "node name"},
		{name: "name too long", node: nodeConfig{Name: strings.Repeat("a", 64), Destination: "h"}, want: "node name"},
		{name: "reserved name", node: nodeConfig{Name: "local", Destination: "h"}, want: "reserved"},
		{name: "empty destination", node: nodeConfig{Name: "a"}, want: "needs an SSH destination"},
		{name: "destination too long", node: nodeConfig{Name: "a", Destination: strings.Repeat("h", 256)}, want: "longer than 255"},
		{name: "destination as an option", node: nodeConfig{Name: "a", Destination: "-oProxyCommand=x"}, want: "can't start with '-'"},
		{name: "destination with a space", node: nodeConfig{Name: "a", Destination: "user@host x"}, want: "spaces or control"},
		{name: "destination with a newline", node: nodeConfig{Name: "a", Destination: "host\n"}, want: "spaces or control"},
		{name: "destination not UTF-8", node: nodeConfig{Name: "a", Destination: "host\xff"}, want: "spaces or control"},
		{name: "command too long", node: nodeConfig{Name: "a", Destination: "h", Command: strings.Repeat("c", 1025)}, want: "longer than 1024"},
		{name: "command as an option", node: nodeConfig{Name: "a", Destination: "h", Command: "-x"}, want: "can't start with '-'"},
		{name: "command with a control character", node: nodeConfig{Name: "a", Destination: "h", Command: "tau\x1b"}, want: "control characters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newNodeStore(nodePolicyDir(t))
			require.ErrorContains(t, store.Add(t.Context(), tc.node), tc.want)
			nodes, err := store.List()
			require.NoError(t, err)
			assert.Empty(t, nodes)
		})
	}

	accepted := nodeConfig{Name: "a0._-z", Destination: strings.Repeat("h", 255), Command: "/opt/my tau/it's tau"}
	require.NoError(t, newNodeStore(nodePolicyDir(t)).Add(t.Context(), accepted))
}

func TestNodeStoreRejectsDuplicateAndSeventeenthNode(t *testing.T) {
	store := newNodeStore(nodePolicyDir(t))
	for i := range maxConfiguredNodes {
		require.NoError(t, store.Add(t.Context(), nodeConfig{Name: fmt.Sprintf("n%d", i), Destination: "h"}))
	}
	err := store.Add(t.Context(), nodeConfig{Name: "n0", Destination: "other"})
	require.ErrorIs(t, err, errNodeExists)
	assert.Contains(t, err.Error(), "tau node remove n0")
	require.ErrorIs(t, store.Add(t.Context(), nodeConfig{Name: "n16", Destination: "h"}), errTooManyNodes)

	nodes, err := store.List()
	require.NoError(t, err)
	assert.Len(t, nodes, maxConfiguredNodes)
	assert.Equal(t, "h", nodes[0].Destination, "a duplicate replaced the existing node")
}

func TestNodeStoreLoadErrors(t *testing.T) {
	var seventeen []string
	for i := range maxConfiguredNodes + 1 {
		seventeen = append(seventeen, fmt.Sprintf(`{"name":"n%d","destination":"h"}`, i))
	}
	for _, tc := range []struct {
		name, data, want string
	}{
		{name: "unknown top-level field", data: `{"nodes":[],"peers":[]}`, want: "unknown field"},
		{name: "unknown node field", data: `{"nodes":[{"name":"a","destination":"h","port":22}]}`, want: "unknown field"},
		{name: "trailing data", data: `{"nodes":[]} {}`, want: "unexpected data"},
		{name: "not JSON", data: `nodes`, want: "parse"},
		{name: "empty file", data: ``, want: "parse"},
		{name: "invalid entry", data: `{"nodes":[{"name":"a","destination":"-oProxyCommand=x"}]}`, want: "can't start with '-'"},
		{name: "duplicate names", data: `{"nodes":[{"name":"a","destination":"h"},{"name":"a","destination":"i"}]}`, want: "more than once"},
		{name: "too many nodes", data: `{"nodes":[` + strings.Join(seventeen, ",") + `]}`, want: "at most 16"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := nodePolicyDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "nodes.json"), []byte(tc.data), 0o600))
			store := newNodeStore(dir)

			_, err := store.List()
			require.ErrorContains(t, err, tc.want)
			_, err = store.Peers()
			require.ErrorContains(t, err, tc.want)
			require.Error(t, store.Add(t.Context(), nodeConfig{Name: "b", Destination: "h"}), "add must not overwrite an invalid file")
		})
	}
}

func TestNodeStorePeersFollowsOtherWriters(t *testing.T) {
	dir := nodePolicyDir(t)
	daemon, writer := newNodeStore(dir), newNodeStore(dir)

	peers, err := daemon.Peers()
	require.NoError(t, err)
	assert.Empty(t, peers)

	require.NoError(t, writer.Add(t.Context(), nodeConfig{Name: "build", Destination: "user@build", Command: "/opt/tau"}))
	peers, err = daemon.Peers()
	require.NoError(t, err)
	assert.Equal(t, []coord.Peer{{Name: "build", Destination: "user@build", Command: "/opt/tau"}}, peers)

	require.NoError(t, writer.Add(t.Context(), nodeConfig{Name: "web", Destination: "web"}))
	peers, err = daemon.Peers()
	require.NoError(t, err)
	assert.Len(t, peers, 2)

	_, err = writer.Remove(t.Context(), "build")
	require.NoError(t, err)
	peers, err = daemon.Peers()
	require.NoError(t, err)
	assert.Equal(t, []coord.Peer{{Name: "web", Destination: "web"}}, peers)

	require.NoError(t, os.Remove(filepath.Join(dir, "nodes.json")))
	peers, err = daemon.Peers()
	require.NoError(t, err)
	assert.Empty(t, peers)
}

func TestNodeStorePeersSkipsUnchangedFile(t *testing.T) {
	dir := nodePolicyDir(t)
	store := newNodeStore(dir)
	require.NoError(t, store.Add(t.Context(), nodeConfig{Name: "build", Destination: "user@build"}))
	want, err := store.Peers()
	require.NoError(t, err)

	// Rewrite the same file in place with unparseable bytes of the same
	// size and restore its modification time, so only a reparse would
	// notice.
	path := filepath.Join(dir, "nodes.json")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte(" "), int(info.Size())), 0o600))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))

	got, err := store.Peers()
	require.NoError(t, err, "an unchanged file was parsed again")
	assert.Equal(t, want, got)

	_, err = newNodeStore(dir).Peers()
	require.Error(t, err, "the rewritten file should not parse")
}

func runNodeCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCommand()
	cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	var err error
	out := captureStdout(t, func() {
		err = cmd.Run(t.Context(), append([]string{"tau", "node"}, args...))
	})
	return out, err
}

func nodeExitCode(t *testing.T, err error) int {
	t.Helper()
	coder, ok := errors.AsType[cli.ExitCoder](err)
	require.True(t, ok, "error %v has no exit code", err)
	return coder.ExitCode()
}

func TestNodeCommands(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("TAU_CONFIG_DIR", cfg)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	policy, err := sandbox.Dir()
	require.NoError(t, err)
	// A list in the configuration directory is ignored, not migrated.
	stale := filepath.Join(cfg, "nodes", "nodes.json")
	staleData := []byte(`{"nodes":[{"name":"stale","destination":"stale"}]}`)
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o700))
	require.NoError(t, os.WriteFile(stale, staleData, 0o600))

	out, err := runNodeCommand(t, "list")
	require.NoError(t, err)
	assert.Contains(t, out, "No nodes.")
	assert.NotContains(t, out, "stale")
	peers, err := daemonNodeList(sandbox.Dir)()
	require.NoError(t, err)
	assert.Empty(t, peers, "the daemon read the old node list")

	out, err = runNodeCommand(t, "add", "build", "user@build.example.com")
	require.NoError(t, err)
	assert.Contains(t, out, "Added node build (user@build.example.com)")

	_, err = runNodeCommand(t, "add", "web", "web", "--command", "~/.local/bin/tau")
	require.NoError(t, err)

	out, err = runNodeCommand(t, "ls")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, []string{"NAME", "DESTINATION", "COMMAND", "AGENT_COMMANDS", "MAX_COMMANDS"}, strings.Fields(lines[0]))
	assert.Equal(t, []string{"build", "user@build.example.com", "tau", "off", "1"}, strings.Fields(lines[1]))
	assert.Equal(t, []string{"web", "web", "~/.local/bin/tau", "off", "1"}, strings.Fields(lines[2]))

	out, err = runNodeCommand(t, "set", "web", "--agent-commands", "on", "--max-commands", "3")
	require.NoError(t, err)
	assert.Equal(t, "web: agent commands on, at most 3 commands at once\n", out)
	out, err = runNodeCommand(t, "set", "web", "--max-commands", "1")
	require.NoError(t, err)
	assert.Equal(t, "web: agent commands on, at most 1 command at once\n", out, "set changed a setting it didn't name")
	out, err = runNodeCommand(t, "set", "web", "--max-commands", "4")
	require.NoError(t, err)
	assert.Equal(t, "web: agent commands on, at most 4 commands at once\n", out, "the node's own ceiling was refused")
	_, err = runNodeCommand(t, "set", "web", "--max-commands", "2")
	require.NoError(t, err)
	out, err = runNodeCommand(t, "list")
	require.NoError(t, err)
	lines = strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, []string{"web", "web", "~/.local/bin/tau", "on", "2"}, strings.Fields(lines[2]))
	_, err = runNodeCommand(t, "set", "web", "--agent-commands", "off", "--max-commands", "1")
	require.NoError(t, err)

	nodes, err := newNodeStore(policy).List()
	require.NoError(t, err)
	assert.Equal(t, []nodeConfig{{Name: "build", Destination: "user@build.example.com"}, {Name: "web", Destination: "web", Command: "~/.local/bin/tau"}}, nodes)
	assert.NotContains(t, out, "stale")
	peers, err = daemonNodeList(sandbox.Dir)()
	require.NoError(t, err)
	assert.Equal(t, []coord.Peer{{Name: "build", Destination: "user@build.example.com"}, {Name: "web", Destination: "web", Command: "~/.local/bin/tau"}}, peers)
	data, err := os.ReadFile(stale)
	require.NoError(t, err)
	assert.Equal(t, string(staleData), string(data), "the old node list was changed")

	out, err = runNodeCommand(t, "rm", "build")
	require.NoError(t, err)
	assert.Contains(t, out, "Removed node build")
	out, err = runNodeCommand(t, "list")
	require.NoError(t, err)
	assert.NotContains(t, out, "build")

	for _, args := range [][]string{
		{"add", "only-a-name"},
		{"add", "a", "b", "c"},
		{"add", "Bad", "host"},
		{"add", "local", "host"},
		{"add", "web", "elsewhere"},
		{"remove"},
		{"remove", "missing"},
		{"list", "extra"},
		{"set", "web"},
		{"set", "missing", "--agent-commands", "on"},
		{"set", "web", "--agent-commands", "yes"},
		{"set", "web", "--max-commands", "0"},
		{"set", "web", "--max-commands", "5"},
		{"set", "--agent-commands", "on"},
	} {
		_, err := runNodeCommand(t, args...)
		require.Error(t, err, "tau node %v", args)
		assert.Equal(t, ExitUserError, nodeExitCode(t, err), "tau node %v", args)
	}

	require.NoError(t, os.WriteFile(filepath.Join(policy, "nodes.json"), []byte("{"), 0o600))
	_, err = runNodeCommand(t, "list")
	assert.Equal(t, ExitSubsystemError, nodeExitCode(t, err), "a corrupt file is a subsystem failure")
}

func TestNodeStoreSettingsRoundTrip(t *testing.T) {
	dir := nodePolicyDir(t)
	store := newNodeStore(dir)
	require.NoError(t, store.Add(t.Context(), nodeConfig{Name: "n64", Destination: "n64"}))
	require.NoError(t, store.Add(t.Context(), nodeConfig{Name: "web", Destination: "web", Command: "/opt/tau"}))
	defaults, err := os.ReadFile(filepath.Join(dir, "nodes.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(defaults), "agent_commands", "a node with default settings is written as before")
	assert.NotContains(t, string(defaults), "max_commands")

	on, two := true, 2
	saved, err := store.Set(t.Context(), "n64", nodeSettings{agentCommands: &on})
	require.NoError(t, err)
	assert.Equal(t, nodeConfig{Name: "n64", Destination: "n64", AgentCommands: true}, saved)
	saved, err = store.Set(t.Context(), "n64", nodeSettings{maxCommands: &two})
	require.NoError(t, err)
	assert.Equal(t, nodeConfig{Name: "n64", Destination: "n64", AgentCommands: true, MaxCommands: 2}, saved, "set changed a setting it didn't name")

	data, err := os.ReadFile(filepath.Join(dir, "nodes.json"))
	require.NoError(t, err)
	assert.Contains(t, string(data), `"agent_commands": true`)
	assert.Contains(t, string(data), `"max_commands": 2`)
	nodes, err := newNodeStore(dir).List()
	require.NoError(t, err)
	assert.Equal(t, []nodeConfig{
		{Name: "n64", Destination: "n64", AgentCommands: true, MaxCommands: 2},
		{Name: "web", Destination: "web", Command: "/opt/tau"},
	}, nodes, "set changed another node")

	peers, err := newNodeStore(dir).Peers()
	require.NoError(t, err)
	assert.Equal(t, []coord.Peer{
		{Name: "n64", Destination: "n64", AgentCommands: true, MaxCommands: 2},
		{Name: "web", Destination: "web", Command: "/opt/tau"},
	}, peers)

	one := 1
	saved, err = store.Set(t.Context(), "n64", nodeSettings{maxCommands: &one})
	require.NoError(t, err)
	assert.Equal(t, 0, saved.MaxCommands, "one command at once is saved as the default")
	data, err = os.ReadFile(filepath.Join(dir, "nodes.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(data), "max_commands")

	_, err = store.Set(t.Context(), "missing", nodeSettings{agentCommands: &on})
	require.ErrorIs(t, err, errNoNode)
	assert.Contains(t, err.Error(), `"missing"`)
	four := coord.MaxNodeCommands
	saved, err = store.Set(t.Context(), "n64", nodeSettings{maxCommands: &four})
	require.NoError(t, err)
	assert.Equal(t, 4, saved.MaxCommands)
	saved, err = store.Set(t.Context(), "n64", nodeSettings{maxCommands: &one})
	require.NoError(t, err)
	assert.Equal(t, 0, saved.MaxCommands)
	for _, count := range []int{0, -1, 5} {
		_, err = store.Set(t.Context(), "n64", nodeSettings{maxCommands: &count})
		require.Error(t, err, "max commands %d was accepted", count)
	}
	nodes, err = store.List()
	require.NoError(t, err)
	assert.Equal(t, nodeConfig{Name: "n64", Destination: "n64", AgentCommands: true}, nodes[0], "a refused setting changed the node")
}

func TestNodeStoreSettingsOnLoad(t *testing.T) {
	for _, tc := range []struct {
		name, data, wantErr string
		want                []nodeConfig
	}{
		{name: "written before the settings", data: `{"nodes":[{"name":"a","destination":"h"}]}`, want: []nodeConfig{{Name: "a", Destination: "h"}}},
		{name: "both settings", data: `{"nodes":[{"name":"a","destination":"h","agent_commands":true,"max_commands":4}]}`, want: []nodeConfig{{Name: "a", Destination: "h", AgentCommands: true, MaxCommands: 4}}},
		{name: "more than the node runs", data: `{"nodes":[{"name":"a","destination":"h","max_commands":5}]}`, want: []nodeConfig{{Name: "a", Destination: "h", MaxCommands: 4}}},
		{name: "negative commands", data: `{"nodes":[{"name":"a","destination":"h","max_commands":-1}]}`, wantErr: "max_commands"},
		{name: "agent commands not a boolean", data: `{"nodes":[{"name":"a","destination":"h","agent_commands":"on"}]}`, wantErr: "parse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := nodePolicyDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "nodes.json"), []byte(tc.data), 0o600))
			nodes, err := newNodeStore(dir).List()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, nodes)
		})
	}
}

func TestNodeCommandsRepairStoredMaxCommandsAboveLimit(t *testing.T) {
	t.Setenv("TAU_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	policy, err := sandbox.Dir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(policy, 0o700))
	path := filepath.Join(policy, "nodes.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"nodes":[{"name":"big","destination":"big","max_commands":8},{"name":"web","destination":"web"}]}`), 0o600))

	nodes, err := newNodeStore(policy).List()
	require.NoError(t, err, "one node's setting made the whole list unreadable")
	assert.Equal(t, []nodeConfig{{Name: "big", Destination: "big", MaxCommands: 4}, {Name: "web", Destination: "web"}}, nodes)
	peers, err := newNodeStore(policy).Peers()
	require.NoError(t, err)
	assert.Equal(t, []coord.Peer{{Name: "big", Destination: "big", MaxCommands: 4}, {Name: "web", Destination: "web"}}, peers)

	out, err := runNodeCommand(t, "list")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, []string{"big", "big", "tau", "off", "4"}, strings.Fields(lines[1]))
	assert.Equal(t, []string{"web", "web", "tau", "off", "1"}, strings.Fields(lines[2]))

	out, err = runNodeCommand(t, "set", "big", "--max-commands", "2")
	require.NoError(t, err)
	assert.Equal(t, "big: agent commands off, at most 2 commands at once\n", out)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"max_commands": 2`)
	assert.NotContains(t, string(data), `"max_commands": 8`)

	_, err = runNodeCommand(t, "set", "big", "--max-commands", "8")
	require.Error(t, err)
	assert.Equal(t, ExitUserError, nodeExitCode(t, err), "set accepted more commands than a node runs")
}

func TestNodeSettingsText(t *testing.T) {
	assert.Equal(t, "n64: agent commands off, at most 1 command at once", nodeSettingsText(nodeConfig{Name: "n64"}))
	assert.Equal(t, "n64: agent commands on, at most 2 commands at once", nodeSettingsText(nodeConfig{Name: "n64", AgentCommands: true, MaxCommands: 2}))
}

func TestNodeStatusLines(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	local := coord.Node{
		Name: "local", NodeID: "id-local", Host: "laptop", OS: "linux", Arch: "amd64", Version: "1.2.3", BuildID: "b1",
		State: coord.NodeConnected, LastContact: now, Instances: 2, Git: true, Sandbox: true, Local: true,
	}
	assert.Equal(t, []string{
		"local (this machine): connected",
		"  Node ID: id-local",
		"  Host: laptop (linux/amd64)",
		"  Tau: 1.2.3, build b1",
		"  Last contact: 2026-01-02T03:04:05Z (0s ago)",
		"  Instances: 2",
		"  Git: yes, sandbox: yes",
	}, nodeStatusLines(local, now))

	remote := coord.Node{
		Name: "build", NodeID: "id-build", Host: "build", OS: "darwin", Arch: "arm64", Version: "1.2.4", BuildID: "b2",
		State: coord.NodeConnected, LastContact: now.Add(-90 * time.Second), Instances: 5, Git: true,
	}
	assert.Equal(t, []string{
		"build: connected",
		"  Node ID: id-build",
		"  Host: build (darwin/arm64)",
		"  Tau: 1.2.4, build b2",
		"  Last contact: 2026-01-02T03:02:35Z (1m30s ago)",
		"  Instances: 5",
		"  Git: yes, sandbox: no",
	}, nodeStatusLines(remote, now))

	for _, tc := range []struct {
		state, detail, want string
	}{
		{coord.NodeConnecting, "", "build: connecting"},
		{coord.NodeUnreachable, msgSSHUnreachable, "build: unreachable: " + msgSSHUnreachable},
		{coord.NodeAuthFailed, msgSSHAuth, "build: authentication failed: " + msgSSHAuth},
		{coord.NodeIncompatible, msgIncompatible, "build: incompatible: " + msgIncompatible},
		{coord.NodeCoordinatorUnavailable, msgCoordinatorDown, "build: coordinator unavailable: " + msgCoordinatorDown},
	} {
		lines := nodeStatusLines(coord.Node{Name: "build", State: tc.state, Detail: tc.detail}, now)
		assert.Equal(t, []string{tc.want, "  Not reached yet"}, lines)
	}

	lost := remote
	lost.State, lost.Detail, lost.Instances = coord.NodeUnreachable, "connection lost", 0
	lines := nodeStatusLines(lost, now)
	assert.Equal(t, "build: unreachable: connection lost", lines[0])
	assert.Contains(t, lines, "  Node ID: id-build", "a lost node keeps its last known identity")
	assert.Contains(t, lines, "  Instances: unknown")

	hostile := coord.Node{Name: "x", State: coord.NodeUnreachable, Detail: "\x1b]0;owned\x07", NodeID: "id", Host: "h\x1b[2J"}
	for _, line := range nodeStatusLines(hostile, now) {
		assert.NotContains(t, line, "\x1b", "control characters reached the terminal")
	}

	var out bytes.Buffer
	writeNodes(&out, []coord.Node{remote, local}, now)
	assert.True(t, strings.HasPrefix(out.String(), "local (this machine): connected\n"), "the local node prints first:\n%s", out.String())
	assert.Contains(t, out.String(), "\n\nbuild: connected\n")
}

func startNodeCoordinator(t *testing.T, opts ...coord.RecoverableOption) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private", "c.sock")
	receipts := filepath.Join(t.TempDir(), "receipts")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- coord.RunRecoverable(ctx, path, receipts, func(context.Context, coord.LaunchRequest) error {
			return errors.New("node status must never launch workers")
		}, opts...)
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	require.Eventually(t, func() bool {
		conn, err := net.Dial("unix", path)
		if err != nil {
			return false
		}
		return conn.Close() == nil
	}, time.Second, 5*time.Millisecond)
	return path
}

func TestNodeStatusFromCoordinator(t *testing.T) {
	path := startNodeCoordinator(t,
		coord.WithLocalNode(func() coord.Node {
			return coord.Node{NodeID: "id-local", Host: "laptop", OS: "linux", Arch: "amd64", Version: "1.2.3", BuildID: "b1", Git: true}
		}),
		coord.WithPeers(
			func() ([]coord.Peer, error) { return []coord.Peer{{Name: "build", Destination: "user@build"}}, nil },
			func(context.Context, coord.Peer) (net.Conn, error) {
				return nil, nodeLinkError(coord.NodeAuthFailed, msgSSHAuth, "")
			},
		),
	)

	var out bytes.Buffer
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		out.Reset()
		assert.NoError(c, writeNodeStatus(t.Context(), &out, path, time.Now()))
		assert.Contains(c, out.String(), "build: authentication failed: "+msgSSHAuth)
	}, time.Second, 10*time.Millisecond)
	assert.True(t, strings.HasPrefix(out.String(), "local (this machine): connected\n"), out.String())
	assert.Contains(t, out.String(), "  Node ID: id-local\n")
	assert.Contains(t, out.String(), "  Host: laptop (linux/amd64)\n")
	assert.Contains(t, out.String(), "  Instances: 0\n")
	assert.NotContains(t, out.String(), "user@build", "the destination reached the status output")
}

func TestNodeStatusWithoutCoordinator(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sock")
	err := writeNodeStatus(t.Context(), &bytes.Buffer{}, path, time.Now())
	require.Error(t, err)
	assert.Equal(t, ExitSubsystemError, nodeExitCode(t, err))
	assert.Contains(t, err.Error(), "isn't running")
	assert.Contains(t, err.Error(), "tau daemon")
	_, statErr := os.Lstat(path)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "node status must never start a coordinator")
}

func TestNodeStatusOnDaemonThatPredatesNodes(t *testing.T) {
	path := startNodeCoordinator(t)
	err := writeNodeStatus(t.Context(), &bytes.Buffer{}, path, time.Now())
	require.Error(t, err)
	assert.Equal(t, ExitSubsystemError, nodeExitCode(t, err))
	assert.Contains(t, err.Error(), "predates nodes")
}
