package session

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

	dstPath, err := dst.findExactID(imported.ID)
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

func TestImportArchiveRefuses(t *testing.T) {
	const header = `{"type":"session","version":3,"id":"source","name":"fixer","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/app"}` + "\n"
	session := testEntry{name: archiveSessionName, body: header + "{\"type\":\"message\",\"id\":\"m1\"}\n"}
	data := testEntry{name: "data/x", body: "x"}
	valid := tarEntries(t, session, data)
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
		{name: "cut off inside an entry", archive: valid[:len(valid)-2*tarBlockSize-tarBlockSize/2], want: "ends early"},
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
			err = filepath.WalkDir(storage.Dir(), func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				assert.True(t, d.IsDir() || d.Name() == indexFileName, "a refused archive stored %s", p)
				return nil
			})
			require.NoError(t, err)
			list, err := storage.List()
			require.NoError(t, err)
			assert.Empty(t, list)
		})
	}
}

func TestImportArchiveRefusesRelativeCWD(t *testing.T) {
	storage := newArchiveStorage(t)
	_, err := storage.ImportArchive(t.Context(), "work/app", "build", bytes.NewReader(nil))
	require.ErrorContains(t, err, "absolute, clean")
	assertNoStaging(t, storage)
}
