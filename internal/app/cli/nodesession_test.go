package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/internal/nodesession"
	"github.com/losinggeneration/tau/rpc/coord"
)

const copyProject = "/work/app"

func TestNodeSessionRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "without --stdio", args: []string{"session"}, want: "usage: tau node session --stdio"},
		{name: "with a positional argument", args: []string{"session", "--stdio", "extra"}, want: "usage: tau node session --stdio"},
		// The package's TestMain marks every test as sandboxed.
		{name: "inside a sandbox", args: []string{"session", "--stdio"}, want: "inside a sandbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withStdin(t, `{"tau_session":1}`+"\n")
			out, err := runNodeCommand(t, tc.args...)
			require.Error(t, err)
			assert.Equal(t, ExitUserError, nodeExitCode(t, err))
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, out, "the session end answered on standard output")
		})
	}
}

// sessionNodes serves a session store per node name over pipes, as each
// node's `tau node session --stdio` would over SSH.
type sessionNodes struct {
	t      *testing.T
	stores map[string]*sessionpkg.Storage
	served sync.WaitGroup
}

func newSessionNodes(t *testing.T, stores map[string]*sessionpkg.Storage) *sessionNodes {
	t.Helper()
	n := &sessionNodes{t: t, stores: stores}
	t.Cleanup(n.served.Wait)
	return n
}

func (n *sessionNodes) dial(_ context.Context, peer coord.Peer) (io.ReadWriteCloser, error) {
	storage, ok := n.stores[peer.Name]
	if !ok {
		return nil, fmt.Errorf("no node %s", peer.Name)
	}
	client, server := net.Pipe()
	srv := &nodesession.Server{Storage: localStore(storage), Source: localSource(storage)}
	n.served.Go(func() {
		if err := srv.Serve(context.Background(), server, server); err != nil {
			n.t.Logf("node %s: %v", peer.Name, err)
		}
		assert.NoError(n.t, server.Close())
	})
	return client, nil
}

func newCopyStorage(t *testing.T) *sessionpkg.Storage {
	t.Helper()
	storage, err := sessionpkg.NewStorageAt(t.TempDir())
	require.NoError(t, err)
	return storage
}

// saveCopySession stores a session of copyProject with messages entries of
// about 1.5 KB each and returns its header.
func saveCopySession(t *testing.T, storage *sessionpkg.Storage, messages int) sessionpkg.Header {
	t.Helper()
	header := sessionpkg.NewHeader(copyProject, nil, nil, "fixer")
	w, err := storage.Create(header)
	require.NoError(t, err)
	content, err := json.Marshal(strings.Repeat("x", 1500))
	require.NoError(t, err)
	var parent *string
	for range messages {
		entry := sessionpkg.NewMessageEntry(parent, json.RawMessage(`{"role":"user","content":`+string(content)+`}`), nil)
		require.NoError(t, w.Append(entry))
		parent = &entry.ID
	}
	require.NoError(t, w.Close())
	return header
}

func localStore(storage *sessionpkg.Storage) func(context.Context, string) (*sessionpkg.Storage, error) {
	return func(context.Context, string) (*sessionpkg.Storage, error) { return storage, nil }
}

func localSource(storage *sessionpkg.Storage) func(context.Context, string, string) (*sessionpkg.Storage, error) {
	return func(context.Context, string, string) (*sessionpkg.Storage, error) { return storage, nil }
}

// requireCopied checks that target holds the copy of source's session
// header as a resumable session that came from parentNode.
func requireCopied(t *testing.T, target *sessionpkg.Storage, imported sessionpkg.Imported, source sessionpkg.Header, parentNode string) {
	t.Helper()
	require.NotEqual(t, source.ID, imported.ID)
	list, err := target.ListCWD(copyProject)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, imported.ID, list[0].ID)
	require.NotNil(t, list[0].ParentID)
	assert.Equal(t, source.ID, *list[0].ParentID)
	assert.Equal(t, parentNode, list[0].ParentNode)
	r, err := target.Open(imported.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, r.MessageCount())
}

// assertNoCopy fails when storage holds a session or a staging directory.
func assertNoCopy(t *testing.T, storage *sessionpkg.Storage) {
	t.Helper()
	list, err := storage.List()
	require.NoError(t, err)
	assert.Empty(t, list, "a failed copy stored a session")
	entries, err := os.ReadDir(storage.Dir())
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".incoming-"), "a failed copy left %s", e.Name())
	}
}

func TestCopySavedSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to *coord.Peer
	}{
		{name: "to a node", to: &coord.Peer{Name: "build"}},
		{name: "from a node", from: &coord.Peer{Name: "build"}},
		{name: "between nodes", from: &coord.Peer{Name: "build"}, to: &coord.Peer{Name: "web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := map[string]*sessionpkg.Storage{"build": newCopyStorage(t), "web": newCopyStorage(t)}
			local := newCopyStorage(t)
			source, target := local, local
			if tc.from != nil {
				source = stores[tc.from.Name]
			}
			if tc.to != nil {
				target = stores[tc.to.Name]
			}
			header := saveCopySession(t, source, 3)
			nodes := newSessionNodes(t, stores)

			imported, err := copySavedSession(t.Context(), sessionCopyRequest{
				From: tc.from, To: tc.to, SessionID: header.ID, FromCWD: copyProject, ToCWD: copyProject, ParentNode: "laptop",
				Storage: localStore(local), Source: localSource(local), Dial: nodes.dial,
			})
			require.NoError(t, err)
			nodes.served.Wait()
			requireCopied(t, target, imported, header, "laptop")
		})
	}
}

func TestCopySavedSessionMapsDirectories(t *testing.T) {
	const elsewhere = "/srv/checkouts/app"
	for _, tc := range []struct {
		name     string
		from, to *coord.Peer
	}{
		{name: "to a node", to: &coord.Peer{Name: "build"}},
		{name: "from a node", from: &coord.Peer{Name: "build"}},
		{name: "between nodes", from: &coord.Peer{Name: "build"}, to: &coord.Peer{Name: "web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := map[string]*sessionpkg.Storage{"build": newCopyStorage(t), "web": newCopyStorage(t)}
			local := newCopyStorage(t)
			source, target := local, local
			if tc.from != nil {
				source = stores[tc.from.Name]
			}
			if tc.to != nil {
				target = stores[tc.to.Name]
			}
			header := saveCopySession(t, source, 1)
			nodes := newSessionNodes(t, stores)

			imported, err := copySavedSession(t.Context(), sessionCopyRequest{
				From: tc.from, To: tc.to, SessionID: header.ID, FromCWD: copyProject, ToCWD: elsewhere, ParentNode: "laptop",
				Storage: localStore(local), Source: localSource(local), Dial: nodes.dial,
			})
			require.NoError(t, err)
			nodes.served.Wait()
			list, err := target.ListCWD(elsewhere)
			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.Equal(t, imported.ID, list[0].ID)
			assert.Equal(t, elsewhere, list[0].CWD)
		})
	}
}

func laptopHost() (string, error) { return "laptop", nil }

// nodeSubdir places this machine's projects under /nodes/<name> on a node.
func nodeSubdir(peer coord.Peer, dir string) string { return "/nodes/" + peer.Name + dir }

func TestDaemonSessionCopy(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		from, to             *coord.Peer
		sourceDir, targetDir string
		parent               string
		// localDir is the resolved directory of this machine's end.
		localDir string
	}{
		{name: "to a node", to: &coord.Peer{Name: "build"}, sourceDir: copyProject, targetDir: "/nodes/build/work/app", parent: "laptop"},
		{name: "from a node", from: &coord.Peer{Name: "build"}, sourceDir: "/nodes/build/work/app", targetDir: copyProject, parent: "build"},
		{name: "to a node from a resolved directory", to: &coord.Peer{Name: "build"}, sourceDir: "/real/work/app", targetDir: "/nodes/build/work/app", parent: "laptop", localDir: "/real/work/app"},
		{name: "from a node to a resolved directory", from: &coord.Peer{Name: "build"}, sourceDir: "/nodes/build/work/app", targetDir: "/real/work/app", parent: "build", localDir: "/real/work/app"},
		{name: "between nodes", from: &coord.Peer{Name: "build"}, to: &coord.Peer{Name: "web"}, sourceDir: "/nodes/build/work/app", targetDir: "/nodes/web/work/app", parent: "build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := map[string]*sessionpkg.Storage{"build": newCopyStorage(t), "web": newCopyStorage(t)}
			local := newCopyStorage(t)
			source, target := local, local
			if tc.from != nil {
				source = stores[tc.from.Name]
			}
			if tc.to != nil {
				target = stores[tc.to.Name]
			}
			header := sessionpkg.NewHeader(tc.sourceDir, nil, nil, "fixer")
			w, err := source.Create(header)
			require.NoError(t, err)
			require.NoError(t, w.Close())
			nodes := newSessionNodes(t, stores)
			copier := daemonSessionCopy{storage: localStore(local), source: localSource(local), dial: nodes.dial, hostname: laptopHost, nodeDir: nodeSubdir}

			copied, err := copier.copySession(t.Context(), coord.SessionCopy{From: tc.from, To: tc.to, SessionID: header.ID, CWD: copyProject, LocalCWD: tc.localDir})
			require.NoError(t, err)
			nodes.served.Wait()
			assert.Positive(t, copied.Bytes)
			list, err := target.ListCWD(tc.targetDir)
			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.Equal(t, copied.Session, list[0].ID)
			assert.Equal(t, tc.targetDir, list[0].CWD)
			assert.Equal(t, tc.parent, list[0].ParentNode)
			require.NotNil(t, list[0].ParentID)
			assert.Equal(t, header.ID, *list[0].ParentID)
		})
	}
}

func TestDaemonSessionCopyNotFound(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to *coord.Peer
		hostname func() (string, error)
		machine  string
	}{
		{name: "on this machine", to: &coord.Peer{Name: "build"}, hostname: laptopHost, machine: "laptop"},
		{name: "on this machine without a host name", to: &coord.Peer{Name: "build"}, hostname: func() (string, error) { return "", errors.New("no host name") }, machine: coord.LocalNodeName},
		{name: "on a node", from: &coord.Peer{Name: "build"}, hostname: laptopHost, machine: "build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := map[string]*sessionpkg.Storage{"build": newCopyStorage(t)}
			nodes := newSessionNodes(t, stores)
			copier := daemonSessionCopy{storage: localStore(newCopyStorage(t)), source: localSource(newCopyStorage(t)), dial: nodes.dial, hostname: tc.hostname, nodeDir: nodeProjectDir}
			id := sessionpkg.NewID()

			_, err := copier.copySession(t.Context(), coord.SessionCopy{From: tc.from, To: tc.to, SessionID: id, CWD: copyProject})
			var refusal *coord.Error
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, coord.CodeNotFound, refusal.Code)
			assert.Contains(t, refusal.Message, id)
			assert.Contains(t, refusal.Message, tc.machine)
		})
	}
}

func TestDaemonSessionCopyFromDefaultStore(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	other, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))
	defaultStore, err := sessionpkg.NewStorageAt(filepath.Join(cfg, "sessions"))
	require.NoError(t, err)
	copied := sessionpkg.NewHeader(project, nil, nil, "copied")
	running, err := defaultStore.Create(copied)
	require.NoError(t, err)
	elsewhere := sessionpkg.NewHeader(other, nil, nil, "elsewhere")
	w, err := defaultStore.Create(elsewhere)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	build := newCopyStorage(t)
	nodes := newSessionNodes(t, map[string]*sessionpkg.Storage{"build": build})
	copier := daemonSessionCopy{storage: daemonSessionStorage(cfg), source: daemonSessionSource(cfg), dial: nodes.dial, hostname: laptopHost, nodeDir: nodeProjectDir}

	// The session is still open, which doesn't stop a copy of it.
	onward, err := copier.copySession(t.Context(), coord.SessionCopy{To: &coord.Peer{Name: "build"}, SessionID: copied.ID, CWD: project})
	require.NoError(t, running.Close())
	require.NoError(t, err, "the session only the default store holds wasn't copied onward")
	nodes.served.Wait()
	list, err := build.ListCWD(project)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, onward.Session, list[0].ID)
	require.NotNil(t, list[0].ParentID)
	assert.Equal(t, copied.ID, *list[0].ParentID)

	_, err = copier.copySession(t.Context(), coord.SessionCopy{To: &coord.Peer{Name: "build"}, SessionID: elsewhere.ID, CWD: project})
	var refusal *coord.Error
	require.ErrorAs(t, err, &refusal, "another project's session in the default store was copied")
	assert.Equal(t, coord.CodeNotFound, refusal.Code)
	nodes.served.Wait()
	list, err = build.ListCWD(other)
	require.NoError(t, err)
	assert.Empty(t, list)

	// The node end, `tau node session --stdio`, reads from the same store.
	client, server := net.Pipe()
	served := make(chan error, 1)
	go func() {
		err := nodeSessionServer(cfg).Serve(t.Context(), server, server)
		served <- errors.Join(err, server.Close())
	}()
	archive, err := nodesession.Read(t.Context(), client, copied.ID, project)
	require.NoError(t, err, "the node end didn't find the session only the default store holds")
	imported, err := newCopyStorage(t).ImportArchive(t.Context(), project, "n64", archive)
	require.NoError(t, err)
	assert.NotEqual(t, copied.ID, imported.ID)
	require.NoError(t, client.Close())
	require.NoError(t, <-served)
}

func TestDaemonSessionSourceIgnoresLongerIDs(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))
	projectStore, err := sessionpkg.NewStorageAt(filepath.Join(project, "project-sessions"))
	require.NoError(t, err)
	defaultStore, err := sessionpkg.NewStorageAt(filepath.Join(cfg, "sessions"))
	require.NoError(t, err)
	create := func(storage *sessionpkg.Storage, id string) {
		t.Helper()
		h := sessionpkg.NewHeader(project, nil, nil, "copied")
		h.ID = id
		w, err := storage.Create(h)
		require.NoError(t, err)
		require.NoError(t, w.Close())
	}
	id := sessionpkg.NewID()
	create(projectStore, id+"a")
	create(projectStore, id+"b")
	create(defaultStore, id)

	got, err := daemonSessionSource(cfg)(t.Context(), project, id)
	require.NoError(t, err)
	assert.Equal(t, defaultStore.Dir(), got.Dir(), "sessions whose IDs only start with the ID kept the copy in the project's store")

	got, err = daemonSessionSource(cfg)(t.Context(), project, id+"a")
	require.NoError(t, err)
	assert.Equal(t, projectStore.Dir(), got.Dir())

	got, err = daemonSessionSource(cfg)(t.Context(), project, sessionpkg.NewID())
	require.NoError(t, err)
	assert.Equal(t, projectStore.Dir(), got.Dir(), "a session neither store holds isn't left for the project's store to refuse")
}

func TestDaemonSessionSourceReportsDefaultStoreFailures(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAU_SESSION_DIR", "")
	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(project, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".tau", "settings.json"), []byte(`{"sessionDir":"project-sessions"}`), 0o600))
	require.NoError(t, ai.ProjectTrustStore{Path: filepath.Join(cfg, "trust.json")}.Set(t.Context(), project, new(true)))
	defaultStore, err := sessionpkg.NewStorageAt(filepath.Join(cfg, "sessions"))
	require.NoError(t, err)
	header := sessionpkg.NewHeader(project, nil, nil, "copied")
	w, err := defaultStore.Create(header)
	require.NoError(t, err)
	path := w.Path()
	require.NoError(t, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	// A second file with the same ID leaves the default store unable to say
	// which session the ID names.
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "duplicate-"+filepath.Base(path)), data, 0o600))

	got, err := daemonSessionSource(cfg)(t.Context(), project, header.ID)
	require.ErrorContains(t, err, "ambiguous session ID")
	assert.NotErrorIs(t, err, sessionpkg.ErrSessionNotFound)
	assert.Nil(t, got, "the project's store was returned for a session the default store couldn't read")
}

func TestDaemonSessionCopyPassesOtherFailures(t *testing.T) {
	nodes := newSessionNodes(t, nil)
	local := newCopyStorage(t)
	header := saveCopySession(t, local, 1)
	copier := daemonSessionCopy{storage: localStore(local), source: localSource(local), dial: nodes.dial, hostname: laptopHost, nodeDir: nodeProjectDir}

	_, err := copier.copySession(t.Context(), coord.SessionCopy{To: &coord.Peer{Name: "gone"}, SessionID: header.ID, CWD: copyProject})
	require.ErrorContains(t, err, "no node gone")
	var refusal *coord.Error
	assert.NotErrorAs(t, err, &refusal)
}

func TestCopySavedSessionRefusesLocalToLocal(t *testing.T) {
	local := newCopyStorage(t)
	header := saveCopySession(t, local, 1)
	nodes := newSessionNodes(t, nil)
	_, err := copySavedSession(t.Context(), sessionCopyRequest{
		SessionID: header.ID, FromCWD: copyProject, ToCWD: copyProject, Storage: localStore(local), Source: localSource(local), Dial: nodes.dial,
	})
	require.ErrorContains(t, err, "both this machine")
}

func TestCopySavedSessionNotFound(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to *coord.Peer
	}{
		{name: "to a node", to: &coord.Peer{Name: "build"}},
		{name: "from a node", from: &coord.Peer{Name: "build"}},
		{name: "between nodes", from: &coord.Peer{Name: "build"}, to: &coord.Peer{Name: "web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := map[string]*sessionpkg.Storage{"build": newCopyStorage(t), "web": newCopyStorage(t)}
			local := newCopyStorage(t)
			nodes := newSessionNodes(t, stores)
			_, err := copySavedSession(t.Context(), sessionCopyRequest{
				From: tc.from, To: tc.to, SessionID: sessionpkg.NewID(), FromCWD: copyProject, ToCWD: copyProject, ParentNode: "laptop",
				Storage: localStore(local), Source: localSource(local), Dial: nodes.dial,
			})
			require.ErrorIs(t, err, sessionpkg.ErrSessionNotFound)
			nodes.served.Wait()
			for _, storage := range []*sessionpkg.Storage{local, stores["build"], stores["web"]} {
				assertNoCopy(t, storage)
			}
		})
	}
}

func TestCopySavedSessionSourceFailsMidway(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without read permission")
	}
	for _, tc := range []struct {
		name     string
		from, to *coord.Peer
	}{
		{name: "to a node", to: &coord.Peer{Name: "build"}},
		{name: "from a node", from: &coord.Peer{Name: "build"}},
		{name: "between nodes", from: &coord.Peer{Name: "build"}, to: &coord.Peer{Name: "web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := map[string]*sessionpkg.Storage{"build": newCopyStorage(t), "web": newCopyStorage(t)}
			local := newCopyStorage(t)
			source, target := local, local
			if tc.from != nil {
				source = stores[tc.from.Name]
			}
			if tc.to != nil {
				target = stores[tc.to.Name]
			}
			// The session file is larger than one buffered write, so the
			// archive is under way when the data file can't be opened.
			header := saveCopySession(t, source, 100)
			data := filepath.Join(source.Dir(), ".data", header.ID)
			require.NoError(t, os.MkdirAll(data, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(data, "locked"), []byte("secret"), 0o000))
			nodes := newSessionNodes(t, stores)

			_, err := copySavedSession(t.Context(), sessionCopyRequest{
				From: tc.from, To: tc.to, SessionID: header.ID, FromCWD: copyProject, ToCWD: copyProject, ParentNode: "laptop",
				Storage: localStore(local), Source: localSource(local), Dial: nodes.dial,
			})
			require.Error(t, err)
			nodes.served.Wait()
			assertNoCopy(t, target)
		})
	}
}
