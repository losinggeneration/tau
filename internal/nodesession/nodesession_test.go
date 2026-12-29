package nodesession

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/losinggeneration/tau/agent/session"
)

const project = "/work/app"

func newStorage(t *testing.T) *session.Storage {
	t.Helper()
	storage, err := session.NewStorageAt(t.TempDir())
	require.NoError(t, err)
	return storage
}

// storeSession saves a session of project with one message.
func storeSession(t *testing.T, storage *session.Storage) session.Header {
	t.Helper()
	header := session.NewHeader(project, nil, nil, "fixer")
	w, err := storage.Create(header)
	require.NoError(t, err)
	require.NoError(t, w.Append(session.NewMessageEntry(nil, json.RawMessage(`{"role":"user","content":"hello"}`), nil)))
	require.NoError(t, w.Close())
	return header
}

// serve runs a Server of storage on one end of a pipe and returns the other
// end with a function that waits for Serve to return.
func serve(t *testing.T, storage *session.Storage) (net.Conn, func() error) {
	t.Helper()
	client, server := net.Pipe()
	srv := &Server{
		Storage: func(context.Context, string) (*session.Storage, error) { return storage, nil },
		Source:  func(context.Context, string, string) (*session.Storage, error) { return storage, nil },
	}
	done := make(chan error, 1)
	go func() { done <- errors.Join(srv.Serve(t.Context(), server, server), server.Close()) }()
	wait := sync.OnceValue(func() error { return <-done })
	t.Cleanup(func() {
		assert.NoError(t, client.Close())
		if err := wait(); err != nil {
			t.Logf("server: %v", err)
		}
	})
	return client, wait
}

// assertNothingStored fails when storage holds a session or a staging
// directory.
func assertNothingStored(t *testing.T, storage *session.Storage) {
	t.Helper()
	list, err := storage.List()
	require.NoError(t, err)
	assert.Empty(t, list)
	entries, err := os.ReadDir(storage.Dir())
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".incoming-"), "staging directory %s was left", e.Name())
	}
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	e, ok := errors.AsType[*Error](err)
	require.True(t, ok, "error %v isn't an *Error", err)
	assert.Equal(t, code, e.Code, "message: %s", e.Message)
}

func TestHelloMismatch(t *testing.T) {
	conn, _ := serve(t, newStorage(t))
	_, err := conn.Write([]byte(`{"tau_session":2}` + "\n"))
	require.NoError(t, err)
	line, err := readLine(bufio.NewReader(conn))
	require.NoError(t, err)
	var h hello
	require.NoError(t, decodeLine(line, &h))
	require.NotNil(t, h.Error)
	assert.Equal(t, CodeIncompatible, h.Error.Code)
	assert.Contains(t, h.Error.Message, "version 2")
}

func TestDialRefusesOtherVersion(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { assert.NoError(t, errors.Join(client.Close(), server.Close())) })
	go func() {
		_, err := readLine(bufio.NewReader(server))
		if assert.NoError(t, err) {
			_, err = server.Write([]byte(`{"tau_session":7}` + "\n"))
			assert.NoError(t, err)
		}
	}()
	_, err := Read(t.Context(), client, "id", project)
	requireCode(t, err, CodeIncompatible)
}

func TestServeRefusesBadRequests(t *testing.T) {
	for _, tc := range []struct{ name, line string }{
		{"unknown op", `{"op":"delete","cwd":"/work/app"}`},
		{"unknown field", `{"op":"read","id":"x","cwd":"/work/app","extra":1}`},
		{"trailing data", `{"op":"read","id":"x","cwd":"/work/app"} {}`},
		{"missing cwd", `{"op":"read","id":"x"}`},
		{"relative cwd", `{"op":"read","id":"x","cwd":"work/app"}`},
		{"unclean cwd", `{"op":"read","id":"x","cwd":"/work/../app"}`},
		{"read without a session", `{"op":"read","cwd":"/work/app"}`},
		{"write naming a session", `{"op":"write","id":"x","cwd":"/work/app"}`},
		{"control character in the parent node", `{"op":"write","cwd":"/work/app","parent_node":"a\u0007"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _ := serve(t, newStorage(t))
			p, err := dial(conn)
			require.NoError(t, err)
			_, err = conn.Write([]byte(tc.line + "\n"))
			require.NoError(t, err)
			_, err = p.receiveResponse()
			requireCode(t, err, CodeInvalidRequest)
		})
	}
}

func TestServeRefusesOversizeRequest(t *testing.T) {
	conn, _ := serve(t, newStorage(t))
	p, err := dial(conn)
	require.NoError(t, err)
	written := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte(`{"op":"read","id":"` + strings.Repeat("x", maxLineBytes) + `","cwd":"/work/app"}` + "\n"))
		written <- err
	}()
	_, err = p.receiveResponse()
	requireCode(t, err, CodeInvalidRequest)
	assert.Contains(t, err.Error(), "exceeds")
	require.NoError(t, conn.Close())
	// The server stops reading the line once it is too long.
	if err := <-written; err != nil {
		assert.ErrorIs(t, err, io.ErrClosedPipe)
	}
}

func TestReadNotFound(t *testing.T) {
	storage := newStorage(t)
	conn, wait := serve(t, storage)
	_, err := Read(t.Context(), conn, session.NewID(), project)
	requireCode(t, err, CodeNotFound)
	assert.ErrorIs(t, err, session.ErrSessionNotFound)
	require.NoError(t, conn.Close())
	assert.Error(t, wait(), "the server didn't report the refusal")
}

func TestReadOtherProject(t *testing.T) {
	storage := newStorage(t)
	header := storeSession(t, storage)
	conn, _ := serve(t, storage)
	_, err := Read(t.Context(), conn, header.ID, "/work/other")
	requireCode(t, err, CodeInvalidRequest)
	assert.NotErrorIs(t, err, session.ErrSessionNotFound)
}

func TestReadRoundTrip(t *testing.T) {
	src := newStorage(t)
	header := storeSession(t, src)
	conn, wait := serve(t, src)
	archive, err := Read(t.Context(), conn, header.ID, project)
	require.NoError(t, err)

	dst := newStorage(t)
	imported, err := dst.ImportArchive(t.Context(), "/home/u/app", "build", archive)
	require.NoError(t, err)
	require.NoError(t, wait())
	got, err := dst.ResolveHeader(imported.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ParentSession)
	assert.Equal(t, header.ID, *got.ParentSession)
	assert.Equal(t, "build", got.ParentNode)
}

func TestReadCutOff(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { assert.NoError(t, errors.Join(client.Close(), server.Close())) })
	go func() {
		p := newPeer(server, server)
		_, err := readLine(p.r)
		if assert.NoError(t, err) {
			err = p.send(hello{TauSession: protocolVersion})
		}
		if assert.NoError(t, err) {
			_, err = readLine(p.r)
		}
		if assert.NoError(t, err) {
			err = p.send(response{})
		}
		// Archive data without the end marker, then the stream ends.
		if assert.NoError(t, err) {
			_, err = writeChunks(server, []byte("partial"))
			assert.NoError(t, err)
		}
		assert.NoError(t, server.Close())
	}()
	archive, err := Read(t.Context(), client, "id", project)
	require.NoError(t, err)
	got, err := io.ReadAll(archive)
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "a stream without the end marker read as whole")
	assert.Equal(t, "partial", string(got))
}

func TestWriteRoundTrip(t *testing.T) {
	src := newStorage(t)
	header := storeSession(t, src)
	var archive bytes.Buffer
	written, err := src.ExportArchive(t.Context(), header.ID, project, &archive)
	require.NoError(t, err)

	dst := newStorage(t)
	conn, wait := serve(t, dst)
	imported, err := Write(t.Context(), conn, "/home/u/app", "build", &archive)
	require.NoError(t, err)
	require.NoError(t, wait())
	assert.NotEqual(t, header.ID, imported.ID)
	assert.Equal(t, written, imported.Bytes)
	list, err := dst.ListCWD("/home/u/app")
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, imported.ID, list[0].ID)
	assert.Equal(t, "build", list[0].ParentNode)
}

func TestWriteRefusedArchive(t *testing.T) {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	body := `{"type":"session","version":3,"id":"source","timestamp":"2026-01-01T00:00:00Z","cwd":"/work/app"}` + "\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "session.jsonl", Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0o600}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}))
	require.NoError(t, tw.Close())

	dst := newStorage(t)
	conn, wait := serve(t, dst)
	_, err = Write(t.Context(), conn, project, "build", &archive)
	requireCode(t, err, CodeFailed)
	assert.Contains(t, err.Error(), "isn't a regular file")
	require.NoError(t, conn.Close())
	assert.Error(t, wait())
	assertNothingStored(t, dst)
}

func TestWriteSourceFails(t *testing.T) {
	src := newStorage(t)
	header := storeSession(t, src)
	var archive bytes.Buffer
	_, err := src.ExportArchive(t.Context(), header.ID, project, &archive)
	require.NoError(t, err)
	gone := errors.New("disk gone")
	broken := io.MultiReader(bytes.NewReader(archive.Bytes()[:archive.Len()/2]), iotest.ErrReader(gone))

	dst := newStorage(t)
	conn, wait := serve(t, dst)
	_, err = Write(t.Context(), conn, project, "build", broken)
	require.ErrorIs(t, err, gone)
	require.NoError(t, conn.Close())
	assert.Error(t, wait(), "the server stored a cut-off archive")
	assertNothingStored(t, dst)
}
