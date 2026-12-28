package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxNodeCommands bounds the commands a node runs for all peers together.
const maxNodeCommands = 4

var (
	// commandPingInterval and commandPongTimeout pace the heartbeat on a
	// peer connection that runs commands. Tests shorten them.
	commandPingInterval = 15 * time.Second
	commandPongTimeout  = 45 * time.Second
	// resultFileLimit and resultTotalLimit bound result files. Tests shrink
	// them.
	resultFileLimit  int64 = MaxResultFileBytes
	resultTotalLimit int64 = MaxResultTotalBytes
)

var (
	errCommandTimeout   = errors.New("command timed out")
	errCommandCancelled = errors.New("command cancelled")
	errPeerSilent       = errors.New("peer stopped answering pings")
	errStreamClosed     = errors.New("command output is closed")
)

// NodeCommand is one command a node is asked to run.
type NodeCommand struct {
	// Directory is the project directory on this machine.
	Directory string
	Command   string
	// Merge gives the command one pipe for standard output and standard
	// error, copied to stdout, so their order is kept.
	Merge bool
}

// NodeCommandFunc runs cmd for another machine, inside the sandbox, with
// Directory as its working directory. It writes the command's output to
// stdout and stderr as it is produced; a write blocks while the requester is
// behind and fails once ctx is done. When ctx ends it terminates the
// command's whole process group and returns. It returns the command's exit
// code, or -1 when a signal ended it. To refuse with a specific code it
// returns an *Error; any other error is reported as command_failed.
type NodeCommandFunc func(ctx context.Context, cmd NodeCommand, stdout, stderr io.Writer) (exitCode int, err error)

// WithNodeCommands lets other machines' coordinators run commands here.
func WithNodeCommands(fn NodeCommandFunc) RecoverableOption {
	return func(co *coordinator) { co.nodeCommand = fn }
}

// peerCommand is a command running here for a peer.
type peerCommand struct {
	stream *commandStream
	// cancel ends the command and the delivery of what it produced.
	cancel context.CancelCauseFunc
}

// nodeResult is what running a command produced.
type nodeResult struct {
	code    int
	err     error
	elapsed time.Duration
	// interrupted says why the command's context ended early.
	interrupted string
}

// handlePeer serves what a peer may send besides list_nodes.
func (co *coordinator) handlePeer(c *client, f Frame) {
	switch f.Type {
	case TypeRunCommand:
		co.runPeerCommand(c, f)
	case TypeCancelCommand:
		co.mu.Lock()
		if cmd := c.commands[f.ID]; cmd != nil {
			cmd.cancel(errCommandCancelled)
		}
		co.mu.Unlock()
	case TypeCommandAck:
		co.mu.Lock()
		cmd := c.commands[f.ID]
		co.mu.Unlock()
		if cmd != nil {
			cmd.stream.ack(f.Acked)
		}
	case TypePong:
		co.mu.Lock()
		c.lastPong = time.Now()
		co.mu.Unlock()
	default:
		replyError(c, f, CodeUnauthorized, "not available to peers")
	}
}

// runPeerCommand checks a peer's run_command, then runs it without blocking
// the peer's read loop, which keeps serving acknowledgments, pongs and
// cancellation.
func (co *coordinator) runPeerCommand(c *client, f Frame) {
	switch {
	case f.ID == "":
		replyError(c, f, CodeInvalidFrame, "id required")
		return
	case f.Run == nil || strings.TrimSpace(f.Run.Command) == "":
		replyError(c, f, CodeInvalidFrame, "command required")
		return
	case f.Node != "":
		replyError(c, f, CodeInvalidFrame, "a node runs commands only for itself")
		return
	case !filepath.IsAbs(f.CWD) || filepath.Clean(f.CWD) != f.CWD:
		replyError(c, f, CodeInvalidFrame, "clean absolute project directory required")
		return
	case co.nodeCommand == nil:
		replyError(c, f, CodeUnavailable, "this node doesn't run remote commands")
		return
	}
	life, cancel := context.WithCancelCause(c.ctx)
	cmd := &peerCommand{stream: newCommandStream(c.link, f.ID), cancel: cancel}
	if e := co.reserveCommand(c, f.ID, cmd); e != nil {
		cancel(nil)
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
		return
	}
	co.wg.Go(func() {
		defer cancel(nil)
		co.runCommand(life, c, f, cmd)
	})
}

// reserveCommand records the command as pending and running, or says why it
// can't run.
func (co *coordinator) reserveCommand(c *client, id string, cmd *peerCommand) *Error {
	co.mu.Lock()
	defer co.mu.Unlock()
	if e := admit(c, id); e != nil {
		return e
	}
	if co.runningCommands >= maxNodeCommands {
		return &Error{Code: CodeLimitExceeded, Message: fmt.Sprintf("this node already runs %d commands", maxNodeCommands)}
	}
	if c.commands == nil {
		c.commands = make(map[string]*peerCommand)
	}
	if len(c.commands) == 0 {
		// A peer that never answers gets the full timeout from now.
		c.lastPong = time.Now()
	}
	c.commands[id] = cmd
	c.pending[id] = pendingRef{}
	co.runningCommands++
	if !c.heartbeat {
		c.heartbeat = true
		co.wg.Go(func() { co.heartbeat(c) })
	}
	return nil
}

// runCommand runs one admitted command and replies. life ends when the
// command is cancelled or its connection is gone; the command's own context
// also ends at its timeout, after which output and result files are still
// delivered.
func (co *coordinator) runCommand(life context.Context, c *client, f Frame, cmd *peerCommand) {
	var (
		run  context.Context
		stop context.CancelFunc
	)
	if f.Run.TimeoutMS > 0 {
		timeout := time.Duration(min(f.Run.TimeoutMS, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
		run, stop = context.WithTimeoutCause(life, timeout, errCommandTimeout)
	} else {
		run, stop = context.WithCancel(life)
	}
	defer stop()
	s := cmd.stream
	stopRunWake, stopLifeWake := s.wakeOn(run), s.wakeOn(life)
	defer stopRunWake()
	defer stopLifeWake()

	res := nodeResult{err: s.update(life, CommandUpdate{Stage: CommandRunning})}
	if res.err == nil {
		start := time.Now()
		res.code, res.err = co.nodeCommand(run, NodeCommand{Directory: f.CWD, Command: f.Run.Command, Merge: f.Run.Merge}, s.writer(run, stdoutStream), s.writer(run, stderrStream))
		res.elapsed = time.Since(start)
	}
	var lost bool
	res.interrupted, lost = interruption(run)
	var reply Frame
	if !lost {
		reply = finishCommand(life, f, s, res)
	}
	s.close()

	co.mu.Lock()
	defer co.mu.Unlock()
	co.runningCommands--
	delete(c.commands, f.ID)
	// dropClient clears pending, so a peer that left gets no reply.
	if _, waiting := c.pending[f.ID]; !waiting {
		return
	}
	delete(c.pending, f.ID)
	if !lost && c.ctx.Err() == nil {
		send(c.link, reply)
	}
}

// interruption says why ctx ended early, or reports lost when the command's
// connection is gone and nothing can be reported.
func interruption(ctx context.Context) (reason string, lost bool) {
	if ctx.Err() == nil {
		return "", false
	}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errCommandTimeout):
		return InterruptTimeout, false
	case errors.Is(cause, errCommandCancelled):
		return InterruptCancelled, false
	}
	return "", true
}

// finishCommand delivers what the command's writers still hold and its
// result files, and returns its reply.
func finishCommand(life context.Context, f Frame, s *commandStream, res nodeResult) Frame {
	reply := Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID}
	drained := s.drain(life) == nil
	if res.err != nil && res.interrupted == "" {
		reply.Error = commandError(res.err)
		return reply
	}
	outcome := CommandOutcome{ExitCode: res.code, DurationMS: res.elapsed.Milliseconds(), Interrupted: res.interrupted}
	if res.err != nil {
		outcome.ExitCode = -1
	}
	if drained && res.interrupted != InterruptCancelled && len(f.Run.Results) > 0 {
		outcome.Files = sendResults(life, s, f.CWD, f.Run.Results)
	}
	reply.Outcome = &outcome
	return reply
}

func commandError(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok && e.Code != "" && len(e.Code) <= maxIDBytes {
		return &Error{Code: e.Code, Message: boundedText(e.Message)}
	}
	return &Error{Code: CodeCommandFailed, Message: boundedText(err.Error())}
}

// heartbeat pings c while it runs commands, and drops it when it stops
// answering.
func (co *coordinator) heartbeat(c *client) {
	ticker := time.NewTicker(commandPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			co.mu.Lock()
			c.heartbeat = false
			co.mu.Unlock()
			return
		case now := <-ticker.C:
			if !co.beat(c, now) {
				return
			}
		}
	}
}

// beat pings c once, or reports that its heartbeat is over.
func (co *coordinator) beat(c *client, now time.Time) bool {
	co.mu.Lock()
	defer co.mu.Unlock()
	switch {
	case len(c.commands) == 0:
		c.heartbeat = false
		return false
	case now.Sub(c.lastPong) >= commandPongTimeout:
		c.heartbeat = false
		c.link.fail(errPeerSilent)
		c.cancel()
		return false
	}
	send(c.link, Frame{Type: TypePing})
	return true
}

// Streams a command's writers feed.
const (
	stdoutStream = iota
	stderrStream
)

// commandStream sends one command's command_update frames, keeping at most
// CommandWindow of them unacknowledged. Output written while the window is
// full waits in pending, up to CommandChunkBytes for both streams together;
// past that, writes block.
type commandStream struct {
	link *Link
	id   string

	mu      sync.Mutex
	cond    sync.Cond
	unacked int
	pending [2][]byte
	closed  bool
}

func newCommandStream(link *Link, id string) *commandStream {
	s := &commandStream{link: link, id: id}
	s.cond.L = &s.mu
	return s
}

// wakeOn wakes waiters when ctx ends, so they see it.
func (s *commandStream) wakeOn(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
}

// waitLocked waits until ready or ctx ends. ctx must be one wakeOn watches.
func (s *commandStream) waitLocked(ctx context.Context, ready func() bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ready() {
			return nil
		}
		s.cond.Wait()
	}
}

func (s *commandStream) pendingLocked() int {
	return len(s.pending[stdoutStream]) + len(s.pending[stderrStream])
}

// flushLocked sends pending output while the window has room.
func (s *commandStream) flushLocked() {
	for !s.closed && s.unacked < CommandWindow && s.pendingLocked() > 0 {
		var u CommandUpdate
		u.Stdout, s.pending[stdoutStream] = takeChunk(s.pending[stdoutStream])
		u.Stderr, s.pending[stderrStream] = takeChunk(s.pending[stderrStream])
		s.sendLocked(u)
	}
}

// takeChunk splits at most CommandChunkBytes off b. Link.Send encodes a
// frame before returning, so the chunk may share b's memory.
func takeChunk(b []byte) (chunk, rest []byte) {
	n := min(len(b), CommandChunkBytes)
	if n == len(b) {
		return b, nil
	}
	return b[:n], b[n:]
}

func (s *commandStream) sendLocked(u CommandUpdate) {
	s.unacked++
	send(s.link, Frame{Type: TypeCommandUpdate, ID: s.id, Update: &u})
}

// update sends u after any pending output, once the window has room.
func (s *commandStream) update(ctx context.Context, u CommandUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
	if err := s.waitLocked(ctx, func() bool { return s.unacked < CommandWindow && s.pendingLocked() == 0 }); err != nil {
		return err
	}
	s.sendLocked(u)
	return nil
}

// drain waits until all pending output is sent.
func (s *commandStream) drain(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitLocked(ctx, func() bool { return s.pendingLocked() == 0 })
}

// ack releases n frames of the window. A count past what is outstanding
// only empties it.
func (s *commandStream) ack(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unacked = max(s.unacked-n, 0)
	s.flushLocked()
	s.cond.Broadcast()
}

// close drops what is still pending and fails later writes, so nothing
// follows the command's response.
func (s *commandStream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.pending = [2][]byte{}
	s.cond.Broadcast()
}

func (s *commandStream) writer(ctx context.Context, stream int) io.Writer {
	return streamWriter{s: s, ctx: ctx, stream: stream}
}

// streamWriter feeds one of a command's output streams.
type streamWriter struct {
	s      *commandStream
	ctx    context.Context
	stream int
}

// Write queues p and sends what the window allows at once, so interactive
// output isn't delayed.
func (w streamWriter) Write(p []byte) (int, error) {
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	for len(p) > 0 {
		if err := s.waitLocked(w.ctx, func() bool { return s.closed || s.pendingLocked() < CommandChunkBytes }); err != nil {
			return n, err
		}
		if s.closed {
			return n, errStreamClosed
		}
		k := min(CommandChunkBytes-s.pendingLocked(), len(p))
		s.pending[w.stream] = append(s.pending[w.stream], p[:k]...)
		p, n = p[k:], n+k
		s.flushLocked()
	}
	if err := w.ctx.Err(); err != nil {
		return n, err
	}
	return n, nil
}

// sendResults sends each result file in paths through s and reports what
// became of it. Every lookup goes through the project directory's root, so
// a symlink can't lead outside it.
func sendResults(ctx context.Context, s *commandStream, dir string, paths []string) []CommandFile {
	files := make([]CommandFile, 0, len(paths))
	root, err := os.OpenRoot(dir)
	if err != nil {
		for _, p := range paths {
			files = append(files, CommandFile{Path: p, Error: unreadable(err)})
		}
		return files
	}
	defer func() {
		if err := root.Close(); err != nil {
			logf("close %s: %v", dir, err)
		}
	}()
	var total int64
	for _, p := range paths {
		if ctx.Err() != nil {
			files = append(files, CommandFile{Path: p, Error: notSent(ctx)})
			continue
		}
		file := sendResult(ctx, s, root, p, total)
		total += file.Size
		files = append(files, file)
	}
	return files
}

func sendResult(ctx context.Context, s *commandStream, root *os.Root, p string, total int64) CommandFile {
	f, err := root.OpenFile(p, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return CommandFile{Path: p, Error: openError(err)}
	}
	defer func() {
		if err := f.Close(); err != nil {
			logf("close result file %s: %v", p, err)
		}
	}()
	info, err := f.Stat()
	switch {
	case err != nil:
		return CommandFile{Path: p, Error: unreadable(err)}
	case !info.Mode().IsRegular():
		return CommandFile{Path: p, Error: "not a regular file"}
	case info.Size() > resultFileLimit:
		return CommandFile{Path: p, Error: fmt.Sprintf("is %s; one result file may be at most %s", humanSize(info.Size()), humanSize(resultFileLimit))}
	case total+info.Size() > resultTotalLimit:
		return CommandFile{Path: p, Error: fmt.Sprintf("would take this command's result files past %s", humanSize(resultTotalLimit))}
	}
	// A file that grows after Stat is cut at the limit.
	r := io.LimitReader(f, min(resultFileLimit, resultTotalLimit-total))
	buf := make([]byte, CommandChunkBytes)
	var size int64
	for first := true; ; first = false {
		n, err := io.ReadFull(r, buf)
		if n > 0 || first {
			if sendErr := s.update(ctx, CommandUpdate{File: p, Data: buf[:n]}); sendErr != nil {
				return CommandFile{Path: p, Error: notSent(ctx)}
			}
			size += int64(n)
		}
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return CommandFile{Path: p, Size: size}
		case err != nil:
			return CommandFile{Path: p, Error: unreadable(err)}
		}
	}
}

func openError(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "not found"
	case escapesRoot(err):
		return "outside the project directory"
	}
	return unreadable(err)
}

// escapesRoot reports whether err is os.Root refusing a path that leads
// outside it. The os package doesn't export that error.
func escapesRoot(err error) bool {
	pathErr, ok := errors.AsType[*fs.PathError](err)
	return ok && pathErr.Err != nil && pathErr.Err.Error() == "path escapes from parent"
}

func unreadable(err error) string {
	return boundedText("unreadable: " + err.Error())
}

func notSent(ctx context.Context) string {
	return boundedText("not sent: " + context.Cause(ctx).Error())
}

// humanSize formats n in binary units, such as 512 B or 16 MiB.
func humanSize(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	v := float64(n) / 1024
	var i int
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0") + " " + units[i]
}

// ResultFiles writes the result files a command sends back under one
// directory. Paths are confined to that directory.
type ResultFiles struct {
	root     *os.Root
	expected map[string]struct{}
	saved    []string
	file     *os.File
	current  string
	size     int64
	total    int64
}

// NewResultFiles returns a sink that accepts only the paths in expected.
func NewResultFiles(dir string, expected []string) (*ResultFiles, error) {
	want := make(map[string]struct{}, len(expected))
	for _, p := range expected {
		if !ValidResultPath(p) {
			return nil, fmt.Errorf("result file %q isn't a clean relative path inside the project", p)
		}
		want[p] = struct{}{}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open result directory: %w", err)
	}
	return &ResultFiles{root: root, expected: want}, nil
}

// Write appends data to path, creating it and its parent directories when
// path is first named and replacing what was there. It refuses a path that
// wasn't expected and data past MaxResultFileBytes or MaxResultTotalBytes.
func (r *ResultFiles) Write(path string, data []byte) error {
	if _, ok := r.expected[path]; !ok {
		return fmt.Errorf("result file %s wasn't requested", path)
	}
	if path != r.current {
		if err := r.open(path); err != nil {
			return err
		}
	}
	size := int64(len(data))
	if r.size+size > resultFileLimit {
		return fmt.Errorf("result file %s is larger than %s", path, humanSize(resultFileLimit))
	}
	if r.total+size > resultTotalLimit {
		return fmt.Errorf("result file %s takes this command's result files past %s", path, humanSize(resultTotalLimit))
	}
	if _, err := r.file.Write(data); err != nil {
		return fmt.Errorf("write result file %s: %w", path, err)
	}
	r.size += size
	r.total += size
	return nil
}

// open starts path, closing the file before it. A node sends each file
// once, in one piece.
func (r *ResultFiles) open(path string) error {
	if slices.Contains(r.saved, path) {
		return fmt.Errorf("result file %s was already received", path)
	}
	if err := r.closeFile(); err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := r.root.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create the directory for result file %s: %w", path, err)
		}
	}
	f, err := r.root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNonblock, 0o644)
	if err != nil {
		return fmt.Errorf("create result file %s: %w", path, err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return fmt.Errorf("create result file %s: %w", path, err)
	}
	r.saved = append(r.saved, path)
	r.file, r.current, r.size = f, path, 0
	return nil
}

func (r *ResultFiles) closeFile() error {
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	if err != nil {
		return fmt.Errorf("close result file %s: %w", r.current, err)
	}
	return nil
}

// Saved returns the paths written so far, in the order they were first named.
func (r *ResultFiles) Saved() []string {
	return slices.Clone(r.saved)
}

// Close closes the open file and the directory.
func (r *ResultFiles) Close() error {
	err := r.closeFile()
	r.current = ""
	if closeErr := r.root.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close result directory: %w", closeErr))
	}
	return err
}
