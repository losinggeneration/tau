package nodesync

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	protocolVersion = 1
	maxLineBytes    = 1 << 20
	maxChunkBytes   = 64 << 10
	maxMessageBytes = 1024
	// maxDropped bounds the dropped snapshots one reply may list. A request
	// makes at most one capture, so it normally drops one.
	maxDropped = 16

	opPush  = "push"
	opGrant = "grant"
	opFetch = "fetch"

	snapshotSubject = "tau sync\n\n"
)

// Codes of an *Error.
const (
	// CodeUnsupportedProject means the origin project can't be synced: it
	// isn't the top of a git work tree, or it uses something sync doesn't
	// support, such as submodules, filters, or a shallow clone.
	CodeUnsupportedProject = "unsupported_project"
	// CodeInUse means something on the target is using the directory.
	CodeInUse = "in_use"
	// CodeNotAMirror means the target directory wasn't created by sync.
	CodeNotAMirror = "not_a_mirror"
	// CodeInvalidRequest means an argument or a request was rejected.
	CodeInvalidRequest = "invalid_request"
	// CodeIncompatible means the two ends don't speak the same protocol.
	CodeIncompatible = "incompatible"
	// CodeFailed is any other failure.
	CodeFailed = "failed"
)

var (
	knownCodes = []string{
		CodeUnsupportedProject, CodeInUse, CodeNotAMirror,
		CodeInvalidRequest, CodeIncompatible, CodeFailed,
	}
	capturePattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$`)

	errLineTooLong   = fmt.Errorf("message exceeds %d bytes", maxLineBytes)
	errTrailingData  = errors.New("message has data after its JSON value")
	errChunkTooLarge = fmt.Errorf("pack chunk exceeds %d bytes", maxChunkBytes)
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

func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

type hello struct {
	TauSync int        `json:"tau_sync,omitzero"`
	Error   *wireError `json:"error,omitzero"`
}

type request struct {
	Op       string   `json:"op"`
	Dir      string   `json:"dir"`
	Snapshot string   `json:"snapshot,omitzero"`
	Exclude  string   `json:"exclude,omitzero"`
	Have     []string `json:"have,omitzero"`
	Roots    []string `json:"roots,omitzero"`
	// Name is the captured snapshot a fetch asks for; empty means the
	// newest.
	Name string `json:"name,omitzero"`
}

type response struct {
	Have     []string `json:"have,omitzero"`
	Need     bool     `json:"need,omitzero"`
	Result   *result  `json:"result,omitzero"`
	Snapshot string   `json:"snapshot,omitzero"`
	Name     string   `json:"name,omitzero"`
	// Dropped, sent with a fetch's Snapshot, names the captured snapshots
	// the fetch's capture deleted.
	Dropped []string   `json:"dropped,omitzero"`
	None    bool       `json:"none,omitzero"`
	Error   *wireError `json:"error,omitzero"`
}

type result struct {
	Unchanged bool     `json:"unchanged,omitzero"`
	Captured  string   `json:"captured,omitzero"`
	Dropped   []string `json:"dropped,omitzero"`
	// Kept is the name under refs/tau/kept/ that a push wrote in the
	// mirror's .git, if any.
	Kept string `json:"kept,omitzero"`
}

// checkNames refuses a reply whose snapshot or kept-ref names sync wouldn't
// create, or that lists more than maxDropped dropped snapshots. Empty names
// are allowed.
func checkNames(dropped []string, names ...string) error {
	if len(dropped) > maxDropped {
		return errorf(CodeFailed, "the target dropped more than %d captured snapshots at once", maxDropped)
	}
	for _, name := range names {
		if name != "" && !capturePattern.MatchString(name) {
			return errorf(CodeFailed, "the target sent an invalid snapshot name %q", clipMessage(name))
		}
	}
	for _, name := range dropped {
		if !capturePattern.MatchString(name) {
			return errorf(CodeFailed, "the target sent an invalid snapshot name %q", clipMessage(name))
		}
	}
	return nil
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

// peer is one end of a connection. Lines and pack data share r, so that
// nothing read ahead while reading a line is lost.
type peer struct {
	r *bufio.Reader
	w io.Writer
}

func newPeer(r io.Reader, w io.Writer) *peer {
	return &peer{r: bufio.NewReaderSize(r, maxChunkBytes), w: w}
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
		return resp, errorf(CodeIncompatible, "the target sent a malformed reply: %v", err)
	}
	if err != nil {
		return resp, fmt.Errorf("read reply: %w", err)
	}
	if err := decodeLine(line, &resp); err != nil {
		return resp, errorf(CodeIncompatible, "the target sent a malformed reply: %v", err)
	}
	if resp.Error != nil {
		return resp, resp.Error.toError()
	}
	return resp, nil
}

func (p *peer) receiveResult() (*result, error) {
	resp, err := p.receiveResponse()
	if err != nil {
		return nil, err
	}
	if resp.Result == nil {
		return nil, errorf(CodeIncompatible, "the target sent an unexpected reply")
	}
	return resp.Result, nil
}

// dial greets the target on conn and returns the origin's end.
func dial(conn io.ReadWriter) (*peer, error) {
	p := newPeer(conn, conn)
	if err := p.send(hello{TauSync: protocolVersion}); err != nil {
		return nil, err
	}
	line, err := readLine(p.r)
	if err != nil && !errors.Is(err, errLineTooLong) {
		return nil, fmt.Errorf("read the target's greeting: %w", err)
	}
	var h hello
	if err == nil {
		err = decodeLine(line, &h)
	}
	if err != nil {
		return nil, errorf(CodeIncompatible, "the target didn't answer with the Tau sync protocol: %v", err)
	}
	if h.Error != nil {
		return nil, h.Error.toError()
	}
	if h.TauSync != protocolVersion {
		return nil, errorf(CodeIncompatible,
			"the target speaks sync protocol version %d and this machine speaks %d; run the same Tau version on both",
			h.TauSync, protocolVersion)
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

// chunkWriter frames pack data as chunks of a 4-byte big-endian length and
// that many bytes. Close ends the pack with a zero length.
type chunkWriter struct {
	w   io.Writer
	buf []byte
}

func newChunkWriter(w io.Writer) *chunkWriter {
	return &chunkWriter{w: w, buf: make([]byte, 4, 4+maxChunkBytes)}
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	var n int
	for len(p) > 0 {
		k := min(len(p), cap(c.buf)-len(c.buf))
		c.buf = append(c.buf, p[:k]...)
		p = p[k:]
		n += k
		if len(c.buf) == cap(c.buf) {
			if err := c.flush(); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

func (c *chunkWriter) flush() error {
	size := len(c.buf) - 4
	if size == 0 {
		return nil
	}
	binary.BigEndian.PutUint32(c.buf[:4], uint32(size))
	_, err := c.w.Write(c.buf)
	c.buf = c.buf[:4]
	if err != nil {
		return fmt.Errorf("send pack data: %w", err)
	}
	return nil
}

func (c *chunkWriter) Close() error {
	if err := c.flush(); err != nil {
		return err
	}
	var end [4]byte
	if _, err := c.w.Write(end[:]); err != nil {
		return fmt.Errorf("end pack data: %w", err)
	}
	return nil
}

// chunkReader reads what a chunkWriter wrote. It returns io.EOF at the
// terminator and io.ErrUnexpectedEOF when r ends before it.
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
	if c.left == 0 {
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

// snapshotMeta is the JSON line in a snapshot commit's message. It is part
// of the message so that changing the branch, the ignore rules, or the
// include list changes the snapshot's ID.
type snapshotMeta struct {
	Branch  string   `json:"branch"`
	Exclude string   `json:"exclude"`
	Include []string `json:"include"`
}

func snapshotMessage(meta snapshotMeta) (string, error) {
	if meta.Include == nil {
		meta.Include = []string{}
	}
	line, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("encode snapshot metadata: %w", err)
	}
	return snapshotSubject + string(line) + "\n", nil
}

// parseSnapshotMessage reads and validates the metadata in a snapshot
// commit's message, which may come from an untrusted repository.
func parseSnapshotMessage(message string) (snapshotMeta, error) {
	var meta snapshotMeta
	body, ok := strings.CutPrefix(message, snapshotSubject)
	if !ok {
		return meta, errors.New("not a snapshot")
	}
	body, ok = strings.CutSuffix(body, "\n")
	if !ok || strings.Contains(body, "\n") {
		return meta, errors.New("malformed snapshot metadata")
	}
	if err := decodeLine([]byte(body), &meta); err != nil {
		return meta, fmt.Errorf("malformed snapshot metadata: %w", err)
	}
	if len(meta.Exclude) != sha256.Size*2 || !isLowerHex(meta.Exclude) {
		return meta, errors.New("malformed ignore rule hash in snapshot metadata")
	}
	if len(meta.Include) > maxIncludes {
		return meta, fmt.Errorf("snapshot includes more than %d paths", maxIncludes)
	}
	for _, p := range meta.Include {
		if err := validateInclude(p); err != nil {
			return meta, err
		}
	}
	return meta, nil
}

// validateInclude checks one included path in its cleaned form.
func validateInclude(p string) error {
	switch {
	case p == "" || len(p) > maxPathBytes:
		return errorf(CodeInvalidRequest, "included path %q must have 1 to %d bytes", clipMessage(p), maxPathBytes)
	case strings.ContainsAny(p, "\x00\n") || !utf8.ValidString(p):
		return errorf(CodeInvalidRequest, "included path %q contains a NUL, a newline, or invalid UTF-8", clipMessage(p))
	case filepath.IsAbs(p) || !filepath.IsLocal(p) || filepath.Clean(p) != p || p == ".":
		return errorf(CodeInvalidRequest, "included path %q must be a clean path inside the project", p)
	}
	for part := range strings.SplitSeq(p, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return errorf(CodeInvalidRequest, "included path %q names a .git directory", p)
		}
	}
	return nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// dirKey names the per-directory store or state for dir.
func dirKey(dir string) string {
	return sha256Hex(dir)[:32]
}
