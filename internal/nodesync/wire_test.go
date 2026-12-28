package nodesync

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	return &Server{
		StateDir: filepath.Join(t.TempDir(), "state"),
		InUse:    func(context.Context, string) error { return nil },
		Grant:    func(context.Context, string, []string) error { return nil },
	}
}

func requireCode(t *testing.T, err error, code string) *Error {
	t.Helper()
	require.Error(t, err)
	e, ok := errors.AsType[*Error](err)
	require.True(t, ok, "want *Error with code %s, got %T: %v", code, err, err)
	require.Equal(t, code, e.Code, e.Message)
	return e
}

func TestServerRejectsForeignHello(t *testing.T) {
	for name, input := range map[string]string{
		"other version": `{"tau_sync":2}` + "\n",
		"not JSON":      "SSH-2.0-OpenSSH\n",
		"unknown field": `{"tau_sync":1,"extra":true}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			err := testServer(t).Serve(t.Context(), strings.NewReader(input), &out)
			requireCode(t, err, CodeIncompatible)
			assert.Contains(t, out.String(), `"code":"incompatible"`)
		})
	}
}

func TestDialRejectsForeignHello(t *testing.T) {
	for name, reply := range map[string]string{
		"other version": `{"tau_sync":2}` + "\n",
		"not JSON":      "bash: tau: command not found\n",
		"error reply":   `{"error":{"code":"incompatible","message":"nope"}}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			var sent bytes.Buffer
			conn := struct {
				io.Reader
				io.Writer
			}{strings.NewReader(reply), &sent}
			_, err := dial(conn)
			requireCode(t, err, CodeIncompatible)
			assert.Equal(t, `{"tau_sync":1}`+"\n", sent.String())
		})
	}
}

func TestServeEndsCleanlyAtEOF(t *testing.T) {
	var out bytes.Buffer
	err := testServer(t).Serve(t.Context(), strings.NewReader(`{"tau_sync":1}`+"\n"), &out)
	require.NoError(t, err)
	assert.Equal(t, `{"tau_sync":1}`+"\n", out.String())
}

func TestServeRequiresHooks(t *testing.T) {
	s := testServer(t)
	s.Grant = nil
	err := s.Serve(t.Context(), strings.NewReader(""), io.Discard)
	assert.ErrorContains(t, err, "required")
}

func TestReadLineLimit(t *testing.T) {
	fits := strings.Repeat("a", maxLineBytes-1) + "\n"
	line, err := readLine(bufio.NewReader(strings.NewReader(fits + "next\n")))
	require.NoError(t, err)
	assert.Len(t, line, maxLineBytes)

	tooLong := strings.Repeat("a", maxLineBytes) + "\n"
	_, err = readLine(bufio.NewReader(strings.NewReader(tooLong)))
	assert.ErrorIs(t, err, errLineTooLong)

	_, err = readLine(bufio.NewReader(strings.NewReader("")))
	assert.ErrorIs(t, err, io.EOF)
	_, err = readLine(bufio.NewReader(strings.NewReader(`{"op":`)))
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestDecodeLineIsStrict(t *testing.T) {
	var req request
	require.NoError(t, decodeLine([]byte(`{"op":"push","dir":"/x"}`+"\n"), &req))
	assert.Equal(t, request{Op: "push", Dir: "/x"}, req)

	assert.ErrorIs(t, decodeLine([]byte(`{"op":"push"} {"op":"fetch"}`+"\n"), &req), errTrailingData)
	assert.ErrorIs(t, decodeLine([]byte(`{"op":"push"}x`), &req), errTrailingData)
	assert.ErrorContains(t, decodeLine([]byte(`{"op":"push","extra":1}`), &req), "unknown field")
	assert.Error(t, decodeLine([]byte(`not json`), &req))
}

func TestNewWireFieldsEncoding(t *testing.T) {
	name := "20260102T030405Z-0123abcd"
	for want, msg := range map[string]any{
		`{"op":"fetch","dir":"/x","name":"` + name + `"}`:                   request{Op: opFetch, Dir: "/x", Name: name},
		`{"op":"fetch","dir":"/x"}`:                                         request{Op: opFetch, Dir: "/x"},
		`{"result":{"kept":"` + name + `"}}`:                                response{Result: &result{Kept: name}},
		`{"result":{}}`:                                                     response{Result: &result{}},
		`{"snapshot":"s","name":"` + name + `","dropped":["` + name + `"]}`: response{Snapshot: "s", Name: name, Dropped: []string{name}},
	} {
		line, err := encodeLine(msg)
		require.NoError(t, err)
		assert.Equal(t, want+"\n", string(line))
	}
	var resp response
	require.NoError(t, decodeLine([]byte(`{"snapshot":"s","name":"n","dropped":["a","b"]}`), &resp))
	assert.Equal(t, []string{"a", "b"}, resp.Dropped)
}

func TestCheckNames(t *testing.T) {
	name := "20260102T030405Z-0123abcd"
	require.NoError(t, checkNames(nil, "", name))
	require.NoError(t, checkNames([]string{name}, name))
	requireCode(t, checkNames(nil, "../heads/main"), CodeFailed)
	requireCode(t, checkNames([]string{""}), CodeFailed)
	requireCode(t, checkNames([]string{"x\x1b"}), CodeFailed)
	requireCode(t, checkNames(make([]string, maxDropped+1)), CodeFailed)
}

func TestServerRejectsOversizedRequest(t *testing.T) {
	input := `{"tau_sync":1}` + "\n" + strings.Repeat(" ", maxLineBytes) + "\n"
	var out bytes.Buffer
	err := testServer(t).Serve(t.Context(), strings.NewReader(input), &out)
	requireCode(t, err, CodeInvalidRequest)
}

func encodeChunks(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := newChunkWriter(&buf)
	for rest := data; len(rest) > 0; {
		n := min(len(rest), 7000)
		_, err := w.Write(rest[:n])
		require.NoError(t, err)
		rest = rest[n:]
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestChunkFramingRoundTrip(t *testing.T) {
	data := make([]byte, 3*maxChunkBytes+123)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	framed := encodeChunks(t, data)
	r := bufio.NewReader(bytes.NewReader(append(framed, "after\n"...)))

	got, err := io.ReadAll(newChunkReader(r))
	require.NoError(t, err)
	assert.Equal(t, data, got)
	line, err := readLine(r)
	require.NoError(t, err)
	assert.Equal(t, "after\n", string(line), "data after the terminator stays readable")
}

func TestChunkReaderDetectsTruncation(t *testing.T) {
	framed := encodeChunks(t, bytes.Repeat([]byte("x"), maxChunkBytes+10))
	for name, cut := range map[string]int{
		"inside a chunk":         100,
		"inside a header":        2,
		"before the terminator":  len(framed) - 4,
		"inside the terminator":  len(framed) - 2,
		"before the first chunk": 0,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := io.ReadAll(newChunkReader(bytes.NewReader(framed[:cut])))
			assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
		})
	}
}

func TestChunkReaderRejectsOversizedChunk(t *testing.T) {
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], maxChunkBytes+1)
	_, err := io.ReadAll(newChunkReader(bytes.NewReader(header[:])))
	assert.ErrorIs(t, err, errChunkTooLarge)
}

func TestClipMessage(t *testing.T) {
	msg := "line one\nline two\x1b[31m\x00" + strings.Repeat("é", maxMessageBytes) + "\xff"
	got := clipMessage(msg)
	assert.LessOrEqual(t, len(got), maxMessageBytes)
	assert.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasPrefix(got, "line one?line two?[31m?é"))
	for _, r := range got {
		assert.False(t, unicode.IsControl(r), "control character %q", r)
	}
	assert.Equal(t, "short", clipMessage("short"))
}

func TestRemoteErrorIsClipped(t *testing.T) {
	remote := &wireError{Code: "made_up", Message: strings.Repeat("\x07", 2*maxMessageBytes)}
	e := remote.toError()
	assert.Equal(t, CodeFailed, e.Code)
	assert.Equal(t, strings.Repeat("?", maxMessageBytes), e.Message)

	assert.Equal(t, CodeInUse, (&wireError{Code: CodeInUse, Message: "busy"}).toError().Code)
}

func TestParseSnapshotMessage(t *testing.T) {
	meta := snapshotMeta{Branch: "main", Exclude: sha256Hex("rules"), Include: []string{"docs", "notes.md"}}
	msg, err := snapshotMessage(meta)
	require.NoError(t, err)
	assert.Equal(t, "tau sync\n\n"+`{"branch":"main","exclude":"`+meta.Exclude+`","include":["docs","notes.md"]}`+"\n", msg)
	got, err := parseSnapshotMessage(msg)
	require.NoError(t, err)
	assert.Equal(t, meta, got)

	empty, err := snapshotMessage(snapshotMeta{Exclude: meta.Exclude})
	require.NoError(t, err)
	assert.Contains(t, empty, `"include":[]`)

	for name, bad := range map[string]string{
		"other subject": "tau capture\n",
		"escape":        "tau sync\n\n" + `{"branch":"","exclude":"` + meta.Exclude + `","include":["../x"]}` + "\n",
		"git dir":       "tau sync\n\n" + `{"branch":"","exclude":"` + meta.Exclude + `","include":["a/.git/config"]}` + "\n",
		"bad hash":      "tau sync\n\n" + `{"branch":"","exclude":"zz","include":[]}` + "\n",
		"extra field":   "tau sync\n\n" + `{"branch":"","exclude":"` + meta.Exclude + `","include":[],"x":1}` + "\n",
		"extra line":    "tau sync\n\n" + `{"branch":"","exclude":"` + meta.Exclude + `","include":[]}` + "\nmore\n",
	} {
		_, err := parseSnapshotMessage(bad)
		assert.Error(t, err, name)
	}
}
