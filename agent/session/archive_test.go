package session

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newArchiveStorage(t *testing.T) *Storage {
	t.Helper()
	storage, err := NewStorageAt(t.TempDir())
	require.NoError(t, err)
	return storage
}

// writeArchivedSession stores a session named fixer of cwd with two
// messages, a subagent file, a symlink beside it and two data files. It
// returns the session's header and file.
func writeArchivedSession(t *testing.T, storage *Storage, cwd string) (Header, string) {
	t.Helper()
	header := NewHeader(cwd, nil, nil, "fixer")
	w, err := storage.Create(header)
	require.NoError(t, err)
	user := NewMessageEntry(nil, json.RawMessage(`{"role":"user","content":"hello"}`), nil)
	reply := NewMessageEntry(&user.ID, json.RawMessage(`{"role":"assistant","content":"hi"}`), nil)
	require.NoError(t, w.Append(user))
	require.NoError(t, w.Append(reply))
	path := w.Path()
	require.NoError(t, w.Close())

	sub := filepath.Join(filepath.Dir(path), header.ID+subagentsDirSuffix, "nested")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "child.jsonl"), []byte("{\"type\":\"message\"}\n"), 0o600))
	data := filepath.Join(storage.Dir(), dataDirName, header.ID)
	require.NoError(t, os.MkdirAll(filepath.Join(data, "a"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(data, "blob.bin"), []byte("blob"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(data, "blob.bin"), filepath.Join(sub, "link.bin")))
	require.NoError(t, os.WriteFile(filepath.Join(data, "a", "b.txt"), []byte("nested"), 0o600))
	return header, path
}

func afterHeader(t *testing.T, data []byte) []byte {
	t.Helper()
	_, rest, ok := bytes.Cut(data, []byte("\n"))
	require.True(t, ok, "the session file has no header line")
	return rest
}

func TestArchiveRoundTrip(t *testing.T) {
	src := newArchiveStorage(t)
	header, srcPath := writeArchivedSession(t, src, "/work/app")
	var archive bytes.Buffer
	written, err := src.ExportArchive(t.Context(), header.ID, "/work/app", &archive)
	require.NoError(t, err)

	dst := newArchiveStorage(t)
	imported, err := dst.ImportArchive(t.Context(), "/home/u/app", "build", &archive)
	require.NoError(t, err)
	assert.Equal(t, written, imported.Bytes)
	assert.NotEqual(t, header.ID, imported.ID, "the copy kept the source's ID")

	dstPath, err := dst.findExactID(t.Context(), imported.ID)
	require.NoError(t, err)
	assert.Equal(t, dst.DirForCWD("/home/u/app"), filepath.Dir(dstPath))
	got, err := ReadHeader(dstPath)
	require.NoError(t, err)
	require.NotNil(t, got.ParentSession)
	assert.Equal(t, header.ID, *got.ParentSession)
	assert.Nil(t, got.ParentEntry)
	assert.Equal(t, "build", got.ParentNode)
	assert.Equal(t, "/home/u/app", got.CWD)
	assert.Equal(t, "fixer", got.Name)
	assert.Equal(t, header.Version, got.Version)

	srcData, err := os.ReadFile(srcPath)
	require.NoError(t, err)
	dstData, err := os.ReadFile(dstPath)
	require.NoError(t, err)
	assert.Equal(t, afterHeader(t, srcData), afterHeader(t, dstData), "the entries changed")

	sub := filepath.Join(filepath.Dir(dstPath), imported.ID+subagentsDirSuffix, "nested")
	for file, want := range map[string]string{
		filepath.Join(sub, "child.jsonl"):                                "{\"type\":\"message\"}\n",
		filepath.Join(dst.Dir(), dataDirName, imported.ID, "blob.bin"):   "blob",
		filepath.Join(dst.Dir(), dataDirName, imported.ID, "a", "b.txt"): "nested",
	} {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, want, string(data), file)
	}
	_, err = os.Lstat(filepath.Join(sub, "link.bin"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "a symlink was copied")

	list, err := dst.ListCWD("/home/u/app")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, imported.ID, list[0].ID)
	assert.Equal(t, "build", list[0].ParentNode)
	r, err := dst.Open(imported.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, r.MessageCount())
	assertNoStaging(t, dst)
}

func TestExportArchiveStopsAtLastCompleteLine(t *testing.T) {
	storage := newArchiveStorage(t)
	header, path := writeArchivedSession(t, storage, "/work/app")
	complete, err := os.ReadFile(path)
	require.NoError(t, err)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"message","id":"partial"`)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	var archive bytes.Buffer
	_, err = storage.ExportArchive(t.Context(), header.ID, "/work/app", &archive)
	require.NoError(t, err)
	tr := tar.NewReader(&archive)
	hdr, err := tr.Next()
	require.NoError(t, err)
	require.Equal(t, archiveSessionName, hdr.Name)
	got, err := io.ReadAll(tr)
	require.NoError(t, err)
	assert.Equal(t, string(complete), string(got), "the partial last line was exported")
}

func TestExportArchiveRefuses(t *testing.T) {
	storage := newArchiveStorage(t)
	header, _ := writeArchivedSession(t, storage, "/work/app")

	_, err := storage.ExportArchive(t.Context(), NewID(), "/work/app", io.Discard)
	require.ErrorIs(t, err, ErrSessionNotFound)
	_, err = storage.ExportArchive(t.Context(), header.ID[:8], "/work/app", io.Discard)
	require.ErrorIs(t, err, ErrSessionNotFound, "a prefix matched")
	_, err = storage.ExportArchive(t.Context(), header.ID, "/work/other", io.Discard)
	require.ErrorIs(t, err, ErrOtherProject)
	_, err = storage.ExportArchive(t.Context(), header.ID, "work/app", io.Discard)
	require.ErrorContains(t, err, "absolute, clean")
}

func TestExportArchiveLegacyRelativeCWD(t *testing.T) {
	storage := newArchiveStorage(t)
	header := NewHeader("app", nil, nil)
	w, err := storage.Create(header)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	project, err := filepath.Abs("app")
	require.NoError(t, err)

	_, err = storage.ExportArchive(t.Context(), header.ID, project, io.Discard)
	require.NoError(t, err, "a session filed under the project wasn't exported")
	_, err = storage.ExportArchive(t.Context(), header.ID, "/elsewhere", io.Discard)
	require.ErrorIs(t, err, ErrOtherProject)
}

type testEntry struct {
	name     string
	body     string
	typeflag byte
	link     string
}

// tarEntries returns a complete tar stream of entries, regular files unless
// they say otherwise.
func tarEntries(t *testing.T, entries ...testEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Linkname: e.link, Mode: 0o600}
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
			hdr.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(hdr))
		_, err := tw.Write([]byte(e.body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// assertNoStaging fails when a staging directory is left in storage.
func assertNoStaging(t *testing.T, storage *Storage) {
	t.Helper()
	entries, err := os.ReadDir(storage.Dir())
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), incomingDirPrefix), "staging directory %s was left", e.Name())
	}
}

// assertStoresNothing fails when storage holds a file other than an index,
// a subagent directory or a session's data directory, or lists a session.
// Symlinks a test made are allowed.
func assertStoresNothing(t *testing.T, storage *Storage) {
	t.Helper()
	dataDir := filepath.Join(storage.Dir(), dataDirName)
	err := filepath.WalkDir(storage.Dir(), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0, !d.IsDir() && d.Name() == indexFileName:
		case !d.IsDir(), strings.HasSuffix(d.Name(), subagentsDirSuffix), filepath.Dir(p) == dataDir:
			assert.Failf(t, "an import that failed stored a file", "stored %s", p)
		}
		return nil
	})
	require.NoError(t, err)
	list, err := storage.List()
	require.NoError(t, err)
	assert.Empty(t, list)
}

// exportArchivedSession returns the archive of a session writeArchivedSession
// stored.
func exportArchivedSession(t *testing.T) []byte {
	t.Helper()
	src := newArchiveStorage(t)
	header, _ := writeArchivedSession(t, src, "/work/app")
	var archive bytes.Buffer
	_, err := src.ExportArchive(t.Context(), header.ID, "/work/app", &archive)
	require.NoError(t, err)
	return archive.Bytes()
}

// swapDir replaces dir with a symlink to target and puts it back, over and
// over until stop is closed.
func swapDir(dir, target string, stop <-chan struct{}) error {
	aside := dir + ".aside"
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		if err := os.Rename(dir, aside); err != nil {
			return err
		}
		if err := os.Symlink(target, dir); err != nil {
			return err
		}
		runtime.Gosched()
		if err := os.Remove(dir); err != nil {
			return err
		}
		if err := os.Rename(aside, dir); err != nil {
			return err
		}
	}
}

func TestExportArchiveNeverLeavesTheStorage(t *testing.T) {
	for _, tc := range []struct {
		name string
		dir  func(storage *Storage, header Header, sessionPath string) string
	}{
		{name: "subagents", dir: func(_ *Storage, header Header, sessionPath string) string {
			return filepath.Join(filepath.Dir(sessionPath), header.ID+subagentsDirSuffix, "nested")
		}},
		{name: "data", dir: func(storage *Storage, header Header, _ string) string {
			return filepath.Join(storage.Dir(), dataDirName, header.ID, "a")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := newArchiveStorage(t)
			header, sessionPath := writeArchivedSession(t, storage, "/work/app")
			const secret = "outside-the-storage"
			outside := t.TempDir()
			for _, name := range []string{"child.jsonl", "b.txt", "secret.bin"} {
				require.NoError(t, os.WriteFile(filepath.Join(outside, name), []byte(secret+"\n"), 0o600))
			}

			stop := make(chan struct{})
			swapped := make(chan error, 1)
			go func() { swapped <- swapDir(tc.dir(storage, header, sessionPath), outside, stop) }()
			var leaked string
			deadline := time.Now().Add(500 * time.Millisecond)
			for i := 0; i < 300 && leaked == "" && time.Now().Before(deadline); i++ {
				var archive bytes.Buffer
				_, err := storage.ExportArchive(t.Context(), header.ID, "/work/app", &archive)
				if bytes.Contains(archive.Bytes(), []byte(secret)) {
					leaked = fmt.Sprintf("export %d (error %v) archived a file outside the storage", i, err)
				}
			}
			close(stop)
			require.NoError(t, <-swapped)
			assert.Empty(t, leaked)
		})
	}
}

func TestExportArchiveSkipsAFIFOWithoutBlocking(t *testing.T) {
	storage := newArchiveStorage(t)
	header, _ := writeArchivedSession(t, storage, "/work/app")
	for _, dir := range []string{
		filepath.Join(storage.Dir(), dataDirName, header.ID),
		filepath.Join(storage.DirForCWD("/work/app"), header.ID+subagentsDirSuffix),
	} {
		require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "pipe.jsonl"), 0o600))
	}
	root, err := os.OpenRoot(storage.Dir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })

	var archive bytes.Buffer
	done := make(chan error, 1)
	go func() {
		// As if the walk had listed a regular file that became a FIFO.
		n, err := addArchiveFile(t.Context(), tar.NewWriter(io.Discard), root, dataDirName+"/"+header.ID+"/pipe.jsonl", "data/pipe.jsonl")
		if err == nil && n != 0 {
			err = fmt.Errorf("a FIFO gave %d bytes", n)
		}
		if err == nil {
			_, err = storage.ExportArchive(t.Context(), header.ID, "/work/app", &archive)
		}
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("a FIFO blocked the export")
	}
	tr := tar.NewReader(&archive)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		assert.NotContains(t, hdr.Name, "pipe", "a FIFO was archived")
	}
}

func TestSessionLookupSkipsAFIFO(t *testing.T) {
	storage := newArchiveStorage(t)
	header, sessionPath := writeArchivedSession(t, storage, "/work/app")
	fifo := filepath.Join(filepath.Dir(sessionPath), header.Timestamp[:10]+"-"+header.ID[:8]+"-pipe.jsonl")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	done := make(chan error, 1)
	go func() {
		_, err := storage.ExportArchive(t.Context(), header.ID, "/work/app", io.Discard)
		if err != nil {
			done <- fmt.Errorf("export: %w", err)
			return
		}
		for _, id := range []string{header.ID, header.ID[:8]} {
			r, err := storage.Open(id)
			if err != nil {
				done <- fmt.Errorf("open %s: %w", id, err)
				return
			}
			if r.Header().ID != header.ID {
				done <- fmt.Errorf("open %s opened %s", id, r.Header().ID)
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("a FIFO named like a session blocked the lookup")
	}
}

func TestImportArchiveRefusesASymlinkedTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		link   func(storage *Storage) string
		inside bool
	}{
		{name: "data outside", link: func(s *Storage) string { return filepath.Join(s.Dir(), dataDirName) }},
		{name: "data inside", link: func(s *Storage) string { return filepath.Join(s.Dir(), dataDirName) }, inside: true},
		{name: "project outside", link: func(s *Storage) string { return s.DirForCWD("/home/u/app") }},
		{name: "project inside", link: func(s *Storage) string { return s.DirForCWD("/home/u/app") }, inside: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := exportArchivedSession(t)
			dst := newArchiveStorage(t)
			target := t.TempDir()
			if tc.inside {
				target = filepath.Join(dst.Dir(), "elsewhere")
				require.NoError(t, os.Mkdir(target, 0o700))
			}
			require.NoError(t, os.Symlink(target, tc.link(dst)))

			_, err := dst.ImportArchive(t.Context(), "/home/u/app", "build", bytes.NewReader(archive))
			require.ErrorContains(t, err, "isn't a directory")
			entries, err := os.ReadDir(target)
			require.NoError(t, err)
			assert.Empty(t, entries, "the import wrote through a symlink")
			assertNoStaging(t, dst)
			assertStoresNothing(t, dst)
		})
	}
}

func TestImportArchiveRemovesAllOnPlacementFailure(t *testing.T) {
	for _, failAt := range []string{archiveSessionName, archiveSubagentsDir, archiveDataDir} {
		t.Run(failAt, func(t *testing.T) {
			archive := exportArchivedSession(t)
			dst := newArchiveStorage(t)
			saved := afterPlaced
			t.Cleanup(func() { afterPlaced = saved })
			var placed []string
			afterPlaced = func(part string) error {
				placed = append(placed, part)
				if part == failAt {
					return errors.New("placement failed")
				}
				return nil
			}

			_, err := dst.ImportArchive(t.Context(), "/home/u/app", "build", bytes.NewReader(archive))
			require.ErrorContains(t, err, "placement failed")
			require.NotEmpty(t, placed)
			assert.Equal(t, archiveSessionName, placed[0], "the session file wasn't placed first")
			assertNoStaging(t, dst)
			assertStoresNothing(t, dst)
		})
	}
}

func TestImportArchiveRemovesStaleStaging(t *testing.T) {
	storage := newArchiveStorage(t)
	stale := filepath.Join(storage.Dir(), incomingDirPrefix+"stale")
	fresh := filepath.Join(storage.Dir(), incomingDirPrefix+"fresh")
	for _, dir := range []string{stale, fresh} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, archiveDataDir), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, archiveDataDir, "x"), []byte("x"), 0o600))
	}
	old := time.Now().Add(-staleStagingAge - time.Hour)
	require.NoError(t, os.Chtimes(stale, old, old))

	_, err := storage.ImportArchive(t.Context(), "/work/app", "build", bytes.NewReader(nil))
	require.ErrorContains(t, err, "empty")
	_, err = os.Lstat(stale)
	require.ErrorIs(t, err, fs.ErrNotExist, "a stale staging directory was kept")
	_, err = os.Lstat(filepath.Join(fresh, archiveDataDir, "x"))
	require.NoError(t, err, "a fresh staging directory was removed")
}

func TestImportArchiveSurvivesStaleStagingItCannotRemove(t *testing.T) {
	archive := exportArchivedSession(t)
	storage := newArchiveStorage(t)
	stale := filepath.Join(storage.Dir(), incomingDirPrefix+"x")
	locked := filepath.Join(stale, archiveDataDir)
	require.NoError(t, os.MkdirAll(locked, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "x"), []byte("x"), 0o600))
	require.NoError(t, os.Chmod(locked, 0o500))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(locked, 0o700)) })
	old := time.Now().Add(-staleStagingAge - time.Hour)
	require.NoError(t, os.Chtimes(stale, old, old))

	for i := range 2 {
		imported, err := storage.ImportArchive(t.Context(), "/work/app", "build", bytes.NewReader(archive))
		require.NoError(t, err, "import %d", i)
		_, err = storage.Open(imported.ID)
		require.NoError(t, err, "import %d", i)
	}
}

func TestAddArchiveFileSkipsASymlink(t *testing.T) {
	storage := newArchiveStorage(t)
	header, sessionPath := writeArchivedSession(t, storage, "/work/app")
	subDir := filepath.Join(filepath.Dir(sessionPath), header.ID+subagentsDirSuffix)
	link := filepath.Join(subDir, "evil.jsonl")
	target, err := filepath.Rel(subDir, sessionPath)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(target, link))
	name, err := filepath.Rel(storage.Dir(), link)
	require.NoError(t, err)
	root, err := os.OpenRoot(storage.Dir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })

	// As if the walk had listed a regular file that became a symlink.
	var archive bytes.Buffer
	n, err := addArchiveFile(t.Context(), tar.NewWriter(&archive), root, filepath.ToSlash(name), "subagents/evil.jsonl")
	require.NoError(t, err)
	assert.Zero(t, n, "a symlink was followed")
	assert.Zero(t, archive.Len(), "a symlink was archived")
}

func TestImportArchiveWithoutHardLinks(t *testing.T) {
	noLinks := func(name string) error {
		return &os.LinkError{Op: "link", Old: "staged", New: name, Err: syscall.EPERM}
	}
	for _, tc := range []struct {
		name  string
		taken bool
	}{
		{name: "name free"},
		{name: "name taken after the lookup", taken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := exportArchivedSession(t)
			dst := newArchiveStorage(t)
			saved := linkFile
			t.Cleanup(func() { linkFile = saved })
			var planted string
			linkFile = func(_ *os.Root, _, newname string) error {
				if tc.taken && planted == "" {
					planted = filepath.Join(dst.Dir(), newname)
					if err := os.WriteFile(planted, []byte("someone else's\n"), 0o600); err != nil {
						return err
					}
				}
				return noLinks(newname)
			}

			imported, err := dst.ImportArchive(t.Context(), "/home/u/app", "build", bytes.NewReader(archive))
			require.NoError(t, err)
			r, err := dst.Open(imported.ID)
			require.NoError(t, err)
			assert.Equal(t, 2, r.MessageCount())
			dstPath, err := dst.findExactID(t.Context(), imported.ID)
			require.NoError(t, err)
			assert.Equal(t, dst.DirForCWD("/home/u/app"), filepath.Dir(dstPath))
			assertNoStaging(t, dst)
			if tc.taken {
				assert.NotEqual(t, planted, dstPath, "the import took a name another file had")
				data, err := os.ReadFile(planted)
				require.NoError(t, err)
				assert.Equal(t, "someone else's\n", string(data), "the import replaced an existing file")
			}
		})
	}
}

func TestImportArchiveWithoutHardLinksPlacesOnlyTheStagedSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(root *os.Root, name string) error
	}{
		{name: "directory", replace: func(root *os.Root, name string) error {
			if err := root.Mkdir(name, 0o700); err != nil {
				return err
			}
			return root.WriteFile(filepath.Join(name, "planted"), []byte("planted\n"), 0o600)
		}},
		{name: "another file", replace: func(root *os.Root, name string) error {
			return root.WriteFile(name, []byte("{\"type\":\"session\"}\n"), 0o600)
		}},
		{name: "symlink", replace: func(root *os.Root, name string) error {
			return root.Symlink("/etc/passwd", name)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := exportArchivedSession(t)
			dst := newArchiveStorage(t)
			saved := linkFile
			t.Cleanup(func() { linkFile = saved })
			var replaced bool
			linkFile = func(root *os.Root, oldname, newname string) error {
				if !replaced {
					replaced = true
					if err := root.Remove(oldname); err != nil {
						return err
					}
					if err := tc.replace(root, oldname); err != nil {
						return err
					}
				}
				return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EPERM}
			}

			_, err := dst.ImportArchive(t.Context(), "/home/u/app", "build", bytes.NewReader(archive))
			require.ErrorContains(t, err, "isn't the staged session file")
			require.True(t, replaced)
			assertNoStaging(t, dst)
			assertStoresNothing(t, dst)
			entries, err := os.ReadDir(dst.DirForCWD("/home/u/app"))
			if !errors.Is(err, fs.ErrNotExist) {
				require.NoError(t, err)
			}
			assert.Empty(t, entries, "the import placed something other than the staged session")
		})
	}
}

func TestProjectSession(t *testing.T) {
	storage := newArchiveStorage(t)
	header, _ := writeArchivedSession(t, storage, "/work/app")

	require.NoError(t, storage.ProjectSession(t.Context(), header.ID, "/work/app"))
	err := storage.ProjectSession(t.Context(), header.ID, "/work/other")
	require.ErrorIs(t, err, ErrOtherProject)
	err = storage.ProjectSession(t.Context(), NewID(), "/work/app")
	require.ErrorIs(t, err, ErrSessionNotFound)
	err = storage.ProjectSession(t.Context(), header.ID, "work/app")
	require.ErrorContains(t, err, "absolute, clean")
}

func TestProjectSessionIgnoresPrefixMatches(t *testing.T) {
	storage := newArchiveStorage(t)
	const id = "5ab0c0de-0000-7000-8000-00000000000"
	for _, suffix := range []string{"1", "2"} {
		header := NewHeader("/work/app", nil, nil)
		header.ID = id + suffix
		w, err := storage.Create(header)
		require.NoError(t, err)
		require.NoError(t, w.Close())
	}

	err := storage.ProjectSession(t.Context(), id, "/work/app")
	require.ErrorIs(t, err, ErrSessionNotFound)
	err = storage.ProjectSession(t.Context(), id[:8], "/work/app")
	require.ErrorIs(t, err, ErrSessionNotFound)
	require.NoError(t, storage.ProjectSession(t.Context(), id+"1", "/work/app"))
}

func TestProjectSessionLegacyRelativeCWD(t *testing.T) {
	storage := newArchiveStorage(t)
	header := NewHeader("app", nil, nil)
	w, err := storage.Create(header)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	project, err := filepath.Abs("app")
	require.NoError(t, err)

	require.NoError(t, storage.ProjectSession(t.Context(), header.ID, project))
	err = storage.ProjectSession(t.Context(), header.ID, "/elsewhere")
	require.ErrorIs(t, err, ErrOtherProject)
}

func TestProjectSessionSkipsAFIFOWithoutBlocking(t *testing.T) {
	storage := newArchiveStorage(t)
	header, sessionPath := writeArchivedSession(t, storage, "/work/app")
	require.NoError(t, os.Remove(sessionPath))
	require.NoError(t, syscall.Mkfifo(sessionPath, 0o600))

	done := make(chan error, 1)
	go func() { done <- storage.ProjectSession(t.Context(), header.ID, "/work/app") }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrSessionNotFound)
	case <-time.After(time.Second):
		t.Fatal("a FIFO named like the session blocked the lookup")
	}
}

func TestProjectSessionSkipsASymlink(t *testing.T) {
	storage := newArchiveStorage(t)
	header, sessionPath := writeArchivedSession(t, storage, "/work/app")
	outside := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.Rename(sessionPath, outside))
	require.NoError(t, os.Symlink(outside, sessionPath))

	err := storage.ProjectSession(t.Context(), header.ID, "/work/app")
	require.ErrorIs(t, err, ErrSessionNotFound)
}

func TestImportedFilesNeverHideASession(t *testing.T) {
	storage := newArchiveStorage(t)
	existing := NewHeader("/elsewhere", nil, nil, "existing")
	w, err := storage.Create(existing)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	sessionHeader := func(id, cwd string) string {
		return fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-01-01T00:00:00Z","cwd":%q}`+"\n", id, cwd)
	}
	// Sessions made the same moment share an ID prefix, so the subagent
	// session gets one of its own.
	only, data := "5ab0c0de-0000-7000-8000-000000000001", NewID()
	existingPrefix := existing.ID[:len(existing.ID)-2]
	archive := tarEntries(t,
		testEntry{name: archiveSessionName, body: sessionHeader("source", "/work/app")},
		testEntry{name: "subagents/child.jsonl", body: sessionHeader(existing.ID, "/copied")},
		testEntry{name: "subagents/only.jsonl", body: sessionHeader(only, "/subagent")},
		testEntry{name: "data/copy.jsonl", body: sessionHeader(data, "/data")},
	)
	_, err = storage.ImportArchive(t.Context(), "/work/app", "build", bytes.NewReader(archive))
	require.NoError(t, err)

	for id, cwd := range map[string]string{
		existing.ID:    "/elsewhere",
		existingPrefix: "/elsewhere",
		only:           "/subagent",
		only[:8]:       "/subagent",
	} {
		r, err := storage.Open(id)
		require.NoError(t, err, id)
		assert.Equal(t, cwd, r.Header().CWD, id)
	}
	_, err = storage.Open(data)
	require.ErrorIs(t, err, ErrSessionNotFound, "a data file opened as a session")
}

func TestImportArchiveRefuses(t *testing.T) {
	const header = `{"type":"session","version":3,"id":"source","name":"fixer","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/app"}` + "\n"
	session := testEntry{name: archiveSessionName, body: header + "{\"type\":\"message\",\"id\":\"m1\"}\n"}
	data := testEntry{name: "data/x", body: "x"}
	valid := tarEntries(t, session, data)
	long := testEntry{name: "data/long", body: strings.Repeat("y", tarBlockSize+100)}
	withLong := tarEntries(t, session, long)
	longEnd := len(withLong) - 2*tarBlockSize - (tarBlockSize-len(long.body)%tarBlockSize)%tarBlockSize
	for _, tc := range []struct {
		name    string
		archive []byte
		limit   func()
		want    string
	}{
		{name: "empty", archive: tarEntries(t), want: "empty"},
		{name: "no session first", archive: tarEntries(t, data, session), want: "starts with"},
		{name: "not a session header", archive: tarEntries(t, testEntry{name: archiveSessionName, body: `{"type":"message","id":"m"}` + "\n"}), want: "not a session header"},
		{name: "no header line", archive: tarEntries(t, testEntry{name: archiveSessionName, body: `{"type":"session"`}), want: "no complete header line"},
		{name: "newer version", archive: tarEntries(t, testEntry{name: archiveSessionName, body: strings.Replace(header, `"version":3`, `"version":99`, 1)}), want: "format version 99"},
		{name: "parent directory", archive: tarEntries(t, session, testEntry{name: "data/../x", body: "x"}), want: "clean relative"},
		{name: "leading parent", archive: tarEntries(t, session, testEntry{name: "../x", body: "x"}), want: "clean relative"},
		{name: "absolute", archive: tarEntries(t, session, testEntry{name: "/data/x", body: "x"}), want: "clean relative"},
		{name: "unclean", archive: tarEntries(t, session, testEntry{name: "data/./x", body: "x"}), want: "clean relative"},
		{name: "empty component", archive: tarEntries(t, session, testEntry{name: "data//x", body: "x"}), want: "clean relative"},
		{name: "too deep", archive: tarEntries(t, session, testEntry{name: "data/" + strings.Repeat("a/", maxArchiveNameParts) + "x", body: "x"}), want: "levels deep"},
		{name: "name too long", archive: tarEntries(t, session, testEntry{name: "data/" + strings.Repeat("a", maxArchiveNameBytes), body: "x"}), want: "bytes"},
		{name: "symlink", archive: tarEntries(t, session, testEntry{name: "data/link", typeflag: tar.TypeSymlink, link: "/etc/passwd"}), want: "isn't a regular file"},
		{name: "hard link", archive: tarEntries(t, session, testEntry{name: "data/hard", typeflag: tar.TypeLink, link: archiveSessionName}), want: "isn't a regular file"},
		{name: "directory", archive: tarEntries(t, session, testEntry{name: "data/dir", typeflag: tar.TypeDir}), want: "isn't a regular file"},
		{name: "duplicate", archive: tarEntries(t, session, data, data), want: "appears twice"},
		{name: "unexpected entry", archive: tarEntries(t, session, testEntry{name: "other/x", body: "x"}), want: "unexpected entry"},
		{name: "cut off between entries", archive: valid[:len(valid)-2*tarBlockSize], want: "ends early"},
		{name: "cut off inside an entry", archive: withLong[:longEnd-1], want: "unexpected EOF"},
		{name: "data after the end", archive: append(append([]byte{}, valid...), "more"...), want: "data after its end"},
		{name: "too many entries", archive: tarEntries(t, session, data, testEntry{name: "data/y", body: "y"}), limit: func() { maxArchiveEntries = 2 }, want: "more than 2 entries"},
		{name: "too many bytes", archive: valid, limit: func() { maxArchiveBytes = int64(len(session.body)) }, want: "holds more than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, bytesLimit := maxArchiveEntries, maxArchiveBytes
			t.Cleanup(func() { maxArchiveEntries, maxArchiveBytes = entries, bytesLimit })
			if tc.limit != nil {
				tc.limit()
			}
			storage := newArchiveStorage(t)
			_, err := storage.ImportArchive(t.Context(), "/work/app", "build", bytes.NewReader(tc.archive))
			require.ErrorContains(t, err, tc.want)
			assertNoStaging(t, storage)
			assertStoresNothing(t, storage)
		})
	}
}

func TestImportArchiveRefusesRelativeCWD(t *testing.T) {
	storage := newArchiveStorage(t)
	_, err := storage.ImportArchive(t.Context(), "work/app", "build", bytes.NewReader(nil))
	require.ErrorContains(t, err, "absolute, clean")
	assertNoStaging(t, storage)
}
