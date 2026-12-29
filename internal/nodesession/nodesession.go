// Package nodesession copies a saved session between machines over a byte
// stream, such as an SSH session that runs `tau node session --stdio` on the
// other machine.
//
// Each end writes newline-terminated JSON lines of at most 64 KiB. The client
// greets with {"tau_session":1} and the server answers in kind. The client
// then sends one request: a read of a session, which the server answers with
// {} followed by the archive, or a write, which the server answers with {},
// reads the archive and answers with the new session. A refusal is
// {"error":{"code":...,"message":...}}.
//
// An archive, the tar stream session.Storage.ExportArchive writes, travels as
// chunks of a 4-byte big-endian length and that many bytes, ended by a zero
// length. A stream that stops without the zero length was cut off.
package nodesession

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/losinggeneration/tau/agent/session"
)

const (
	protocolVersion   = 1
	maxLineBytes      = 64 << 10
	maxChunkBytes     = 64 << 10
	maxMessageBytes   = 1024
	maxParentNodeSize = 255

	opRead  = "read"
	opWrite = "write"
)

// Codes of an *Error.
const (
	// CodeNotFound means the session doesn't exist on the server.
	CodeNotFound = "not_found"
	// CodeInvalidRequest means a request or an argument was rejected.
	CodeInvalidRequest = "invalid_request"
	// CodeIncompatible means the two ends don't speak the same protocol.
	CodeIncompatible = "incompatible"
	// CodeFailed is any other failure.
	CodeFailed = "failed"
)

var (
	knownCodes = []string{CodeNotFound, CodeInvalidRequest, CodeIncompatible, CodeFailed}

	errLineTooLong   = fmt.Errorf("message exceeds %d bytes", maxLineBytes)
	errTrailingData  = errors.New("message has data after its JSON value")
	errChunkTooLarge = fmt.Errorf("archive chunk exceeds %d bytes", maxChunkBytes)
)

// Error is a refusal or failure with a stable code.
type Error struct {
	// Code is one of the Code constants.
	Code string
	// Message explains the refusal to a user.
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Message
}

// Is reports a CodeNotFound refusal as session.ErrSessionNotFound.
func (e *Error) Is(target error) bool {
	return e.Code == CodeNotFound && target == session.ErrSessionNotFound
}

func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

type hello struct {
	TauSession int        `json:"tau_session,omitzero"`
	Error      *wireError `json:"error,omitzero"`
}

type request struct {
	Op         string `json:"op"`
	ID         string `json:"id,omitzero"`
	CWD        string `json:"cwd"`
	ParentNode string `json:"parent_node,omitzero"`
}

type response struct {
	Session string     `json:"session,omitzero"`
	Bytes   int64      `json:"bytes,omitzero"`
	Error   *wireError `json:"error,omitzero"`
}

type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// toError turns an error the other end sent into an *Error. The text is
// untrusted, so it is clipped like an outgoing message.
func (w *wireError) toError() *Error {
	code := w.Code
	if !slices.Contains(knownCodes, code) {
		code = CodeFailed
	}
	return &Error{Code: code, Message: clipMessage(w.Message)}
}

func toWireError(err error) *wireError {
	if e, ok := errors.AsType[*Error](err); ok {
		return &wireError{Code: e.Code, Message: clipMessage(e.Message)}
	}
	return &wireError{Code: CodeFailed, Message: clipMessage(err.Error())}
}

// clipMessage replaces control characters and invalid UTF-8 with '?' and
// cuts the result to maxMessageBytes at a rune boundary.
func clipMessage(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) {
			r = '?'
		}
		if b.Len()+utf8.RuneLen(r) > maxMessageBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Server is the end that holds the sessions.
type Server struct {
	// Storage returns the session store the daemon on this machine uses for
	// the project cwd, which a write stores the copy in. It is required.
	Storage func(ctx context.Context, cwd string) (*session.Storage, error)
	// Source returns the session store a read of the saved session id of
	// the project cwd exports it from. It is required.
	Source func(ctx context.Context, cwd, id string) (*session.Storage, error)
}

// Serve answers one request from in on out. It returns nil when in ends
// before the request. After it answers with an error, or fails while it
// sends an archive, it returns the error. A blocked read on in can't be
// interrupted; the caller closes the stream to stop Serve.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if s.Storage == nil || s.Source == nil {
		return errors.New("nodesession: Server.Storage and Server.Source are required")
	}
	p := newPeer(in, out)
	if err := s.handshake(p); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	line, err := readLine(p.r)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if errors.Is(err, errLineTooLong) {
		return fail(p, errorf(CodeInvalidRequest, "%v", err))
	}
	if err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	var req request
	if err := decodeLine(line, &req); err != nil {
		return fail(p, errorf(CodeInvalidRequest, "malformed request: %v", err))
	}
	if err := ctx.Err(); err != nil {
		return fail(p, err)
	}
	if err := checkCWD(req.CWD); err != nil {
		return fail(p, err)
	}
	switch req.Op {
	case opRead:
		return s.read(ctx, p, req)
	case opWrite:
		return s.write(ctx, p, req)
	default:
		return fail(p, errorf(CodeInvalidRequest, "unknown request %q", clipMessage(req.Op)))
	}
}

// handshake answers the client's greeting. It returns io.EOF when in ends
// before the greeting.
func (s *Server) handshake(p *peer) error {
	line, err := readLine(p.r)
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	if err != nil && !errors.Is(err, errLineTooLong) {
		return fmt.Errorf("read greeting: %w", err)
	}
	var h hello
	if err == nil {
		err = decodeLine(line, &h)
	}
	if err != nil {
		return failHello(p, errorf(CodeIncompatible, "the other machine didn't greet with the Tau session protocol: %v", err))
	}
	if h.TauSession != protocolVersion {
		return failHello(p, errorf(CodeIncompatible,
			"the other machine speaks session protocol version %d and this machine speaks %d; run the same Tau version on both",
			h.TauSession, protocolVersion))
	}
	return p.send(hello{TauSession: protocolVersion})
}

func failHello(p *peer, err error) error {
	if sendErr := p.send(hello{Error: toWireError(err)}); sendErr != nil {
		return errors.Join(err, sendErr)
	}
	return err
}

func fail(p *peer, err error) error {
	if sendErr := p.send(response{Error: toWireError(err)}); sendErr != nil {
		return errors.Join(err, sendErr)
	}
	return err
}

func checkCWD(cwd string) error {
	switch {
	case cwd == "":
		return errorf(CodeInvalidRequest, "the request names no project directory")
	case !filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd:
		return errorf(CodeInvalidRequest, "project directory %q must be an absolute, clean path", clipMessage(cwd))
	}
	return nil
}

func (s *Server) store(ctx context.Context, cwd string) (*session.Storage, error) {
	storage, err := s.Storage(ctx, cwd)
	if err != nil {
		return nil, errorf(CodeFailed, "open the session store for %s: %v", cwd, err)
	}
	return storage, nil
}

func (s *Server) read(ctx context.Context, p *peer, req request) error {
	if req.ID == "" || req.ParentNode != "" {
		return fail(p, errorf(CodeInvalidRequest, "a read must name a session and no parent node"))
	}
	storage, err := s.Source(ctx, req.CWD, req.ID)
	if err != nil {
		return fail(p, errorf(CodeFailed, "open the session store for %s: %v", req.CWD, err))
	}
	// The answer goes out with the archive's first bytes, so a session that
	// can't be read is still refused with an error line.
	acked := &ackWriter{p: p}
	buf := bufio.NewWriterSize(acked, maxChunkBytes)
	_, err = storage.ExportArchive(ctx, req.ID, req.CWD, buf)
	if err == nil {
		err = buf.Flush()
	}
	if err != nil {
		if !acked.sent {
			return fail(p, exportError(err))
		}
		return fmt.Errorf("send session %s: %w", req.ID, err)
	}
	if !acked.sent {
		if err := p.send(response{}); err != nil {
			return err
		}
	}
	return writeEnd(p.w)
}

func exportError(err error) error {
	switch {
	case errors.Is(err, session.ErrSessionNotFound):
		return errorf(CodeNotFound, "%v", err)
	case errors.Is(err, session.ErrOtherProject):
		return errorf(CodeInvalidRequest, "%v", err)
	default:
		return errorf(CodeFailed, "%v", err)
	}
}

func (s *Server) write(ctx context.Context, p *peer, req request) error {
	if req.ID != "" {
		return fail(p, errorf(CodeInvalidRequest, "a write must not name a session"))
	}
	if err := checkParentNode(req.ParentNode); err != nil {
		return fail(p, err)
	}
	storage, err := s.store(ctx, req.CWD)
	if err != nil {
		return fail(p, err)
	}
	if err := p.send(response{}); err != nil {
		return err
	}
	imported, err := storage.ImportArchive(ctx, req.CWD, req.ParentNode, newChunkReader(p.r))
	if err != nil {
		return fail(p, errorf(CodeFailed, "store the session: %v", err))
	}
	return p.send(response{Session: imported.ID, Bytes: imported.Bytes})
}

func checkParentNode(name string) error {
	if len(name) > maxParentNodeSize || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return errorf(CodeInvalidRequest, "the parent node must be at most %d bytes of printable UTF-8", maxParentNodeSize)
	}
	return nil
}

// ackWriter sends the empty answer before the first chunk of the archive.
type ackWriter struct {
	p    *peer
	sent bool
}

func (a *ackWriter) Write(b []byte) (int, error) {
	if !a.sent {
		if err := a.p.send(response{}); err != nil {
			return 0, err
		}
		a.sent = true
	}
	return writeChunks(a.p.w, b)
}

// Read asks the server on conn for the archive of session id of the project
// cwd and returns a reader of it. The reader ends with io.EOF after the whole
// archive and fails if the stream is cut off. A refusal is an *Error; a
// missing session's matches session.ErrSessionNotFound. A blocked read
// can't be interrupted; the caller closes conn when ctx ends.
func Read(ctx context.Context, conn io.ReadWriter, id, cwd string) (io.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := dial(conn)
	if err != nil {
		return nil, err
	}
	if err := p.send(request{Op: opRead, ID: id, CWD: cwd}); err != nil {
		return nil, err
	}
	if err := p.receiveAck(); err != nil {
		return nil, err
	}
	return newChunkReader(p.r), nil
}

// Write sends archive to the server on conn, to store as a new session of
// the project cwd that came from parentNode, and returns what the server
// stored. A refusal is an *Error. When it fails, Write may return before it
// stops reading archive and writing conn; the caller closes conn, and the
// source of archive, to end that.
func Write(ctx context.Context, conn io.ReadWriter, cwd, parentNode string, archive io.Reader) (session.Imported, error) {
	if err := ctx.Err(); err != nil {
		return session.Imported{}, err
	}
	p, err := dial(conn)
	if err != nil {
		return session.Imported{}, err
	}
	if err := p.send(request{Op: opWrite, CWD: cwd, ParentNode: parentNode}); err != nil {
		return session.Imported{}, err
	}
	if err := p.receiveAck(); err != nil {
		return session.Imported{}, err
	}
	// The server may refuse before it has read the whole archive, so its
	// answer is read while the archive is sent.
	answered := make(chan answer, 1)
	go func() {
		resp, err := p.receiveResponse()
		answered <- answer{resp: resp, err: err}
	}()
	sent := make(chan error, 1)
	go func() { sent <- sendArchive(p.w, archive) }()

	select {
	case err := <-sent:
		if _, ok := errors.AsType[*sourceError](err); ok {
			return session.Imported{}, err
		}
		a, waitErr := wait(ctx, answered)
		if waitErr != nil {
			return session.Imported{}, errors.Join(waitErr, err)
		}
		// The server's answer says why a send failed.
		if a.err != nil {
			return session.Imported{}, a.err
		}
		if err != nil {
			return session.Imported{}, err
		}
		return a.imported()
	case a := <-answered:
		if a.err != nil {
			return session.Imported{}, a.err
		}
		if err, waitErr := wait(ctx, sent); waitErr != nil || err != nil {
			return session.Imported{}, errors.Join(waitErr, err)
		}
		return a.imported()
	case <-ctx.Done():
		return session.Imported{}, ctx.Err()
	}
}

type answer struct {
	resp response
	err  error
}

func (a answer) imported() (session.Imported, error) {
	if a.resp.Session == "" {
		return session.Imported{}, errorf(CodeIncompatible, "the other machine sent an unexpected reply")
	}
	return session.Imported{ID: a.resp.Session, Bytes: a.resp.Bytes}, nil
}

func wait[T any](ctx context.Context, ch <-chan T) (T, error) {
	select {
	case v := <-ch:
		return v, nil
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// sourceError is a failure to read the archive being sent.
type sourceError struct{ err error }

func (e *sourceError) Error() string { return "read the session archive: " + e.err.Error() }
func (e *sourceError) Unwrap() error { return e.err }

// sendArchive writes archive as chunks and the end marker.
func sendArchive(w io.Writer, archive io.Reader) error {
	buf := make([]byte, maxChunkBytes)
	for {
		n, err := archive.Read(buf)
		if n > 0 {
			if _, writeErr := writeChunks(w, buf[:n]); writeErr != nil {
				return writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			return writeEnd(w)
		}
		if err != nil {
			return &sourceError{err: err}
		}
	}
}

// writeChunks writes b as chunks of at most maxChunkBytes.
func writeChunks(w io.Writer, b []byte) (int, error) {
	var written int
	for len(b) > 0 {
		n := min(len(b), maxChunkBytes)
		chunk := make([]byte, 4, 4+n)
		binary.BigEndian.PutUint32(chunk, uint32(n))
		if _, err := w.Write(append(chunk, b[:n]...)); err != nil {
			return written, fmt.Errorf("send the session archive: %w", err)
		}
		written += n
		b = b[n:]
	}
	return written, nil
}

func writeEnd(w io.Writer) error {
	var end [4]byte
	if _, err := w.Write(end[:]); err != nil {
		return fmt.Errorf("end the session archive: %w", err)
	}
	return nil
}

// chunkReader reads what writeChunks and writeEnd wrote. It returns io.EOF
// at the end marker and io.ErrUnexpectedEOF when r ends before it.
type chunkReader struct {
	r    io.Reader
	left int
	done bool
}

func newChunkReader(r io.Reader) *chunkReader {
	return &chunkReader{r: r}
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	for c.left == 0 {
		var header [4]byte
		if _, err := io.ReadFull(c.r, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		size := binary.BigEndian.Uint32(header[:])
		if size == 0 {
			c.done = true
			return 0, io.EOF
		}
		if size > maxChunkBytes {
			return 0, errChunkTooLarge
		}
		c.left = int(size)
	}
	if len(p) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= n
	if errors.Is(err, io.EOF) {
		if c.left > 0 {
			return n, io.ErrUnexpectedEOF
		}
		err = nil
	}
	return n, err
}

// peer is one end of a connection. Lines and archive data share r, so that
// nothing read ahead while reading a line is lost.
type peer struct {
	r *bufio.Reader
	w io.Writer
}

func newPeer(r io.Reader, w io.Writer) *peer {
	return &peer{r: bufio.NewReaderSize(r, maxLineBytes), w: w}
}

func (p *peer) send(v any) error {
	line, err := encodeLine(v)
	if err != nil {
		return err
	}
	if _, err := p.w.Write(line); err != nil {
		return fmt.Errorf("send message: %w", err)
	}
	return nil
}

// receiveResponse reads the next reply and turns an error reply into an
// *Error.
func (p *peer) receiveResponse() (response, error) {
	var resp response
	line, err := readLine(p.r)
	if errors.Is(err, errLineTooLong) {
		return resp, errorf(CodeIncompatible, "the other machine sent a malformed reply: %v", err)
	}
	if err != nil {
		return resp, fmt.Errorf("read reply: %w", err)
	}
	if err := decodeLine(line, &resp); err != nil {
		return resp, errorf(CodeIncompatible, "the other machine sent a malformed reply: %v", err)
	}
	if resp.Error != nil {
		return resp, resp.Error.toError()
	}
	return resp, nil
}

// receiveAck reads the empty answer that accepts a request.
func (p *peer) receiveAck() error {
	resp, err := p.receiveResponse()
	if err != nil {
		return err
	}
	if resp != (response{}) {
		return errorf(CodeIncompatible, "the other machine sent an unexpected reply")
	}
	return nil
}

// dial greets the server on conn and returns the client's end.
func dial(conn io.ReadWriter) (*peer, error) {
	p := newPeer(conn, conn)
	if err := p.send(hello{TauSession: protocolVersion}); err != nil {
		return nil, err
	}
	line, err := readLine(p.r)
	if err != nil && !errors.Is(err, errLineTooLong) {
		return nil, fmt.Errorf("read the other machine's greeting: %w", err)
	}
	var h hello
	if err == nil {
		err = decodeLine(line, &h)
	}
	if err != nil {
		return nil, errorf(CodeIncompatible, "the other machine didn't answer with the Tau session protocol: %v", err)
	}
	if h.Error != nil {
		return nil, h.Error.toError()
	}
	if h.TauSession != protocolVersion {
		return nil, errorf(CodeIncompatible,
			"the other machine speaks session protocol version %d and this machine speaks %d; run the same Tau version on both",
			h.TauSession, protocolVersion)
	}
	return p, nil
}

// readLine reads one newline-terminated line of at most maxLineBytes,
// newline included. It returns io.EOF only when r ends before the line
// starts.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(line)+len(frag) > maxLineBytes {
			return nil, errLineTooLong
		}
		line = append(line, frag...)
		switch {
		case err == nil:
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(line) == 0:
			return nil, io.EOF
		case errors.Is(err, io.EOF):
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// decodeLine decodes exactly one JSON value from line into v, rejecting
// unknown fields and anything after the value other than white space.
func decodeLine(line []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errTrailingData
	}
	return nil
}

func encodeLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode message: %w", err)
	}
	if buf.Len() > maxLineBytes {
		return nil, errLineTooLong
	}
	return buf.Bytes(), nil
}
