package coord

import (
	"context"
	"crypto/rand"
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

// MaxNodeCommands bounds the commands a node runs for all peers together.
const MaxNodeCommands = 4

var (
	// peerPingInterval paces the pings on every peer connection, and
	// peerSilenceTimeout drops a peer that sent no frame for that long.
	// Tests shorten them.
	peerPingInterval   = 15 * time.Second
	peerSilenceTimeout = 45 * time.Second
	// resultFileLimit and resultTotalLimit bound result files. Tests shrink
	// them.
	resultFileLimit  int64 = MaxResultFileBytes
	resultTotalLimit int64 = MaxResultTotalBytes
	// resultStatHook runs after a result file to send is examined and before
	// it is read. Tests use it to change the file in between.
	resultStatHook = func(*os.Root, string) {}
	// commandLogf writes the node's command log. Tests capture it.
	commandLogf = logf
)

var (
	errCommandTimeout   = errors.New("command timed out")
	errCommandCancelled = errors.New("command cancelled")
	errPeerSilent       = errors.New("peer stopped sending frames")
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
	// Root is the NodeLease.Root the command's lease returned.
	Root string
	// Resolved is the NodeLease.Resolved the command's lease returned.
	Resolved string
	// Unsafe runs the command outside the sandbox.
	Unsafe bool
}

// NodeCommandFunc runs cmd for another machine, inside the sandbox unless
// cmd.Unsafe is set, with Directory as its working directory. It writes the command's output to
// stdout and stderr as it is produced; a write blocks while the requester is
// behind and fails once ctx is done. It returns the command's exit code, or
// -1 when a signal ended it. When ctx ends it terminates the command's whole
// process group and, once that cleanup succeeded, returns -1 with a nil
// error. An error means the command didn't run to a known end: it refused
// to start, or its cleanup failed and processes may be left behind. The peer
// then gets that error instead of an outcome and result files. To refuse
// with a specific code it returns an *Error; any other error is reported as
// command_failed.
type NodeCommandFunc func(ctx context.Context, cmd NodeCommand, stdout, stderr io.Writer) (exitCode int, err error)

// NodeLease is what a NodeLeaseFunc holds for one command.
type NodeLease struct {
	// Root is the directory, the command's own or one above it, that the
	// command's sandbox may write. Result files are opened through it, so a
	// link the command leaves on the way to its directory can't lead them
	// out. Empty means the command's own directory.
	Root string
	// Resolved is, for an unsafe command, where the lease found its
	// directory: the mirror it holds when the directory's real path lies in
	// one, and that real path otherwise. The command runs only while its
	// directory still resolves there.
	Resolved string
	// Release ends the hold.
	Release func()
}

// NodeLeaseFunc checks that cmd.Directory may run cmd for other machines
// and keeps it from being synced until the lease's Release is called; a
// nil Release has nothing to release. cmd.Root is empty. It waits while a
// sync of the directory is in progress, until ctx, which carries the
// command's timeout, ends. For a cmd.Unsafe command any existing directory
// will do; the lease holds it only when it lies in a synced directory, and
// otherwise returns an empty Root. To refuse with a specific code it
// returns an *Error; any other error is reported as command_failed.
type NodeLeaseFunc func(ctx context.Context, cmd NodeCommand) (NodeLease, error)

// WithNodeCommands lets other machines' coordinators run commands here.
// lease runs first, within the command's timeout, and is held until the
// command's process group is gone and its result files are sent; run
// executes the command.
func WithNodeCommands(lease NodeLeaseFunc, run NodeCommandFunc) RecoverableOption {
	return func(co *coordinator) { co.nodeLease, co.nodeCommand = lease, run }
}

// runsNodeCommands reports whether other machines may run commands here.
func (co *coordinator) runsNodeCommands() bool {
	return co.nodeLease != nil && co.nodeCommand != nil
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
	case TypeListInstances, TypeWatchInstances, TypeUnwatchInstances, TypeAttach, TypeDetach, TypeCommand,
		TypeStopInstance, TypeStartInstance, TypeStartUnsafeInstance:
		co.serveInstances(c, f)
	case TypeListSessions:
		co.listSessions(c, f)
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
		// The read loop already recorded that the peer is alive.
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
	case !co.runsNodeCommands():
		replyError(c, f, CodeUnavailable, "this node doesn't run remote commands")
		return
	case f.Run.Unsafe && !co.offersUnsafe(c):
		replyError(c, f, CodeUnauthorized, "this node doesn't run commands outside the sandbox for this machine")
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
	if co.runningCommands >= MaxNodeCommands {
		return &Error{Code: CodeLimitExceeded, Message: fmt.Sprintf("this node already runs %d commands", MaxNodeCommands)}
	}
	if c.commands == nil {
		c.commands = make(map[string]*peerCommand)
	}
	c.commands[id] = cmd
	c.pending[id] = pendingRef{}
	co.runningCommands++
	return nil
}

// runCommand runs one admitted command and replies. life ends when the
// command is cancelled or its connection is gone.
func (co *coordinator) runCommand(life context.Context, c *client, f Frame, cmd *peerCommand) {
	s := cmd.stream
	stopLifeWake := s.wakeOn(life)
	defer stopLifeWake()
	reply, lost := co.leasedCommand(life, f, s)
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

// leasedCommand takes the lease on the command's directory, runs the command
// under it, and returns the reply, or reports lost when the command's
// connection is gone and nothing can be reported. The lease is released
// before it returns. The command's timeout starts before the lease is asked
// for, so it covers the wait for a sync of the directory; output and result
// files are still delivered after it. A command with result files runs only
// once its directory is open through the lease's root, and the files are
// read through that handle, which follows the directory if the command
// renames it.
func (co *coordinator) leasedCommand(life context.Context, f Frame, s *commandStream) (Frame, bool) {
	reply := Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID}
	var (
		run  context.Context
		stop context.CancelFunc
	)
	if f.Run.TimeoutMS > 0 {
		run, stop = context.WithTimeoutCause(life, millis(f.Run.TimeoutMS), errCommandTimeout)
	} else {
		run, stop = context.WithCancel(life)
	}
	defer stop()

	lease, err := co.nodeLease(run, NodeCommand{Directory: f.CWD, Command: f.Run.Command, Merge: f.Run.Merge, Unsafe: f.Run.Unsafe})
	if err == nil && lease.Release == nil {
		lease.Release = func() {}
	}
	if reason, lost, ended := leaseWaitEnded(life, run, err); ended {
		if err == nil {
			lease.Release()
		}
		reply.Outcome = &CommandOutcome{ExitCode: -1, Interrupted: reason}
		return reply, lost
	}
	if err != nil {
		reply.Error = commandError(err)
		return reply, false
	}
	defer lease.Release()

	var dir *os.Root
	if len(f.Run.Results) > 0 {
		dir, err = openCommandDir(lease.Root, f.CWD)
		if err != nil {
			reply.Error = &Error{Code: CodeCommandFailed, Message: boundedText("couldn't open the command's directory for its result files: " + err.Error())}
			return reply, false
		}
		defer func() {
			if err := dir.Close(); err != nil {
				logf("close %s: %v", f.CWD, err)
			}
		}()
	}

	stopRunWake := s.wakeOn(run)
	defer stopRunWake()

	res := nodeResult{err: s.update(life, CommandUpdate{Stage: CommandRunning})}
	if res.err == nil {
		start := time.Now()
		cmd := NodeCommand{Directory: f.CWD, Command: f.Run.Command, Merge: f.Run.Merge, Root: lease.Root, Resolved: lease.Resolved, Unsafe: f.Run.Unsafe}
		res.code, res.err = co.nodeCommand(run, cmd, s.writer(run, stdoutStream), s.writer(run, stderrStream))
		res.elapsed = time.Since(start)
		if res.err != nil && run.Err() != nil {
			// This is the only trace on the node of a command that may have
			// left processes behind.
			commandLogf("command in %q failed after it was interrupted: %v", f.CWD, res.err)
		}
	}
	var lost bool
	res.interrupted, lost = interruption(run)
	if lost {
		return Frame{}, true
	}
	return finishCommand(life, f, s, dir, res), false
}

// openCommandDir opens dir through root, or opens dir itself when root is
// empty. os.Root refuses a path that leaves it, so a link on the way from
// root to dir can't lead elsewhere.
func openCommandDir(root, dir string) (*os.Root, error) {
	if root == "" || root == dir {
		return os.OpenRoot(dir)
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return nil, err
	}
	if !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%s isn't inside %s", dir, root)
	}
	top, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	sub, err := top.OpenRoot(rel)
	if closeErr := top.Close(); closeErr != nil {
		logf("close %s: %v", root, closeErr)
	}
	return sub, err
}

// leaseWaitEnded says whether the wait for the lease, which returned err,
// ended the command before it started, and why. A cancel or a lost
// connection always does. The timeout does unless the lease was refused for
// a reason other than the timeout itself.
func leaseWaitEnded(life, run context.Context, err error) (reason string, lost, ended bool) {
	switch {
	case life.Err() != nil:
		reason, lost = interruption(life)
		return reason, lost, true
	case run.Err() == nil:
		return "", false, false
	case err == nil || errors.Is(err, run.Err()) || errors.Is(err, context.Cause(run)):
		reason, lost = interruption(run)
		return reason, lost, true
	}
	return "", false, false
}

// millis converts a timeout in milliseconds, saturating instead of
// overflowing.
func millis(ms int64) time.Duration {
	return time.Duration(min(ms, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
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
// result files, read through dir, and returns its reply. A command that
// failed, interrupted or not, gets its error as the reply and sends no
// result files.
func finishCommand(life context.Context, f Frame, s *commandStream, dir *os.Root, res nodeResult) Frame {
	reply := Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID}
	drained := s.drain(life) == nil
	if res.err != nil {
		reply.Error = commandError(res.err)
		return reply
	}
	outcome := CommandOutcome{ExitCode: res.code, DurationMS: res.elapsed.Milliseconds(), Interrupted: res.interrupted}
	if drained && res.interrupted != InterruptCancelled && len(f.Run.Results) > 0 {
		outcome.Files = sendResults(life, s, dir, f.Run.Results)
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

// heartbeat pings peer c until its connection ends, and drops it once it
// has sent nothing for peerSilenceTimeout. Any frame counts, so an origin
// that doesn't answer pings but probes with list_nodes stays connected.
func (co *coordinator) heartbeat(c *client) {
	ticker := time.NewTicker(peerPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case now := <-ticker.C:
			if !co.beat(c, now) {
				return
			}
		}
	}
}

// beat pings c once, or drops it and reports that it went silent.
func (co *coordinator) beat(c *client, now time.Time) bool {
	if now.Sub(time.Unix(0, c.lastHeard.Load())) >= peerSilenceTimeout {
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
// became of it. Every lookup goes through root, the command's directory
// opened before the command ran, so a symlink can't lead outside it.
func sendResults(ctx context.Context, s *commandStream, root *os.Root, paths []string) []CommandFile {
	files := make([]CommandFile, 0, len(paths))
	var total int64
	for _, p := range paths {
		if ctx.Err() != nil {
			files = append(files, CommandFile{Path: p, Error: notSent(ctx)})
			continue
		}
		file, sent := sendResult(ctx, s, root, p, total)
		total += sent
		files = append(files, file)
	}
	return files
}

// sendResult sends the result file p and reports what became of it and how
// many of its bytes were sent, which count toward the total even when the
// file ends in an error.
func sendResult(ctx context.Context, s *commandStream, root *os.Root, p string, total int64) (CommandFile, int64) {
	switch linked, err := linkOnPath(root, p); {
	case err != nil:
		return CommandFile{Path: p, Error: openError(err)}, 0
	case linked:
		return CommandFile{Path: p, Error: "goes through a symbolic link"}, 0
	}
	f, err := root.OpenFile(p, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return CommandFile{Path: p, Error: openError(err)}, 0
	}
	defer func() {
		if err := f.Close(); err != nil {
			logf("close result file %s: %v", p, err)
		}
	}()
	info, err := f.Stat()
	switch {
	case err != nil:
		return CommandFile{Path: p, Error: unreadable(err)}, 0
	case !info.Mode().IsRegular():
		return CommandFile{Path: p, Error: "not a regular file"}, 0
	case info.Size() > resultFileLimit:
		return CommandFile{Path: p, Error: fmt.Sprintf("is %s; one result file may be at most %s", humanSize(info.Size()), humanSize(resultFileLimit))}, 0
	case total+info.Size() > resultTotalLimit:
		return CommandFile{Path: p, Error: fmt.Sprintf("would take this command's result files past %s", humanSize(resultTotalLimit))}, 0
	}
	resultStatHook(root, p)
	// Reading one byte past the size Stat reported, or ending short of it,
	// shows that the file changed, so a file another command is writing
	// isn't reported as complete.
	r := io.LimitReader(f, info.Size()+1)
	buf := make([]byte, CommandChunkBytes)
	var size int64
	for first := true; ; first = false {
		n, err := io.ReadFull(r, buf)
		atEnd := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if read := size + int64(n); read > info.Size() || (atEnd && read != info.Size()) {
			return CommandFile{Path: p, Error: "changed while it was read"}, size
		}
		if n > 0 || first {
			if sendErr := s.update(ctx, CommandUpdate{File: p, Data: buf[:n]}); sendErr != nil {
				return CommandFile{Path: p, Error: notSent(ctx)}, size
			}
			size += int64(n)
		}
		switch {
		case atEnd:
			return CommandFile{Path: p, Size: size}, size
		case err != nil:
			return CommandFile{Path: p, Error: unreadable(err)}, size
		}
	}
}

// linkOnPath reports whether a component of the result path p under root,
// the last one included, is a symbolic link. os.Root follows a link that
// stays inside the root, which could lead into the project's .git. The walk
// ends at the first component that doesn't exist.
func linkOnPath(root *os.Root, p string) (bool, error) {
	var prefix string
	for part := range strings.SplitSeq(p, "/") {
		prefix = filepath.Join(prefix, part)
		info, err := root.Lstat(prefix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil:
			return false, err
		case info.Mode()&fs.ModeSymlink != 0:
			return true, nil
		}
	}
	return false, nil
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

// partSuffix ends the name of a result file that is still arriving.
const partSuffix = ".tau-part"

var (
	errResultFilesClosed = errors.New("result files are closed")
	errResultLink        = errors.New("goes through a symbolic link here")
)

// ResultFiles writes the result files a command sends back under one
// directory. Each file is staged beside its destination and moved into place
// only once the node confirms it, so an incomplete transfer leaves what was
// there. Paths are confined to that directory.
type ResultFiles struct {
	root *os.Root
	// expected lists the paths that may arrive, in the order requested.
	expected []string
	want     map[string]struct{}
	// staged holds each expected path that started arriving.
	staged  map[string]*stagedResult
	current *stagedResult
	total   int64

	committed  []CommandFile
	commitDone bool
	closed     bool
	// cleanupErr joins failures to remove staged files during Commit.
	cleanupErr error
}

// stagedResult is one result file arriving under a temporary name.
type stagedResult struct {
	path string
	// part is the staged copy's path, empty once it is moved or removed.
	part string
	file *os.File
	size int64
	// err is the first thing that went wrong with this file.
	err error
}

// NewResultFiles returns a sink for the result files named in expected,
// which arrive under dir.
func NewResultFiles(dir string, expected []string) (*ResultFiles, error) {
	want := make(map[string]struct{}, len(expected))
	order := make([]string, 0, len(expected))
	for _, p := range expected {
		if !ValidResultPath(p) {
			return nil, fmt.Errorf("result file %q isn't a clean relative path inside the project", p)
		}
		if _, dup := want[p]; dup {
			continue
		}
		want[p] = struct{}{}
		order = append(order, p)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open result directory: %w", err)
	}
	return &ResultFiles{root: root, expected: order, want: want, staged: make(map[string]*stagedResult)}, nil
}

// Write appends data to the staged copy of path, starting it when path is
// first named. Nothing at path itself changes until Commit. It refuses a
// path that wasn't expected and data past the size limits. The first error
// for a path is remembered, later data for that path is dropped, and Commit
// reports it.
func (r *ResultFiles) Write(path string, data []byte) error {
	switch {
	case r.closed:
		return errResultFilesClosed
	case r.commitDone:
		return fmt.Errorf("result file %s arrived after the outcome", path)
	}
	if _, ok := r.want[path]; !ok {
		return fmt.Errorf("result file %s wasn't requested", path)
	}
	sf := r.staged[path]
	switch {
	case sf == nil:
		sf = r.start(path)
	case sf.err == nil && sf != r.current:
		// A node sends each file once, in one piece.
		r.fail(sf, fmt.Errorf("result file %s was already received", path))
	}
	if sf.err != nil {
		return sf.err
	}
	n := int64(len(data))
	switch {
	case sf.size+n > resultFileLimit:
		r.fail(sf, fmt.Errorf("result file %s is larger than %s", path, humanSize(resultFileLimit)))
	case r.total+n > resultTotalLimit:
		r.fail(sf, fmt.Errorf("result file %s takes this command's result files past %s", path, humanSize(resultTotalLimit)))
	default:
		if _, err := sf.file.Write(data); err != nil {
			r.fail(sf, fmt.Errorf("write result file %s: %w", path, err))
			break
		}
		sf.size += n
		r.total += n
	}
	return sf.err
}

// start stages path, which becomes the file later data continues, and
// closes the staged copy before it. Only a missing destination or a regular
// file its owner may write is replaced, and nothing is staged through a
// symbolic link; the staged copy of a regular file takes its permissions
// before any data is written.
func (r *ResultFiles) start(path string) *stagedResult {
	r.finishCurrent()
	sf := &stagedResult{path: path}
	r.staged[path] = sf
	switch linked, err := linkOnPath(r.root, path); {
	case err != nil:
		sf.err = fmt.Errorf("examine result file %s: %w", path, err)
		return sf
	case linked:
		sf.err = errResultLink
		return sf
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := r.root.MkdirAll(dir, 0o755); err != nil {
			sf.err = fmt.Errorf("create the directory for result file %s: %w", path, err)
			return sf
		}
	}
	var perm fs.FileMode
	info, err := r.root.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		sf.err = fmt.Errorf("examine result file %s: %w", path, err)
		return sf
	case !info.Mode().IsRegular():
		sf.err = errors.New("isn't a regular file here")
		return sf
	case info.Mode().Perm()&0o200 == 0:
		sf.err = errors.New("is read-only here")
		return sf
	default:
		perm = info.Mode().Perm()
	}
	part, f, err := r.createPart(path)
	if err != nil {
		sf.err = fmt.Errorf("stage result file %s: %w", path, err)
		return sf
	}
	sf.part, sf.file = part, f
	if perm != 0 {
		if err := f.Chmod(perm); err != nil {
			r.fail(sf, fmt.Errorf("stage result file %s: %w", path, err))
			return sf
		}
	}
	r.current = sf
	return sf
}

// createPart creates a new, empty staged copy beside path.
func (r *ResultFiles) createPart(path string) (string, *os.File, error) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	var err error
	for range 3 {
		part := filepath.Join(dir, "."+clipText(base, 64)+"."+rand.Text()+partSuffix)
		var f *os.File
		f, err = r.root.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return part, f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	return "", nil, err
}

// finishCurrent closes the staged copy that data was continuing.
func (r *ResultFiles) finishCurrent() {
	sf := r.current
	if sf == nil {
		return
	}
	r.current = nil
	if err := sf.closeFile(); err != nil {
		r.fail(sf, err)
	}
}

// fail remembers err as sf's error unless it already has one, and closes its
// staged copy, which Commit or Close removes.
func (r *ResultFiles) fail(sf *stagedResult, err error) {
	if sf.err == nil {
		sf.err = err
	}
	if sf == r.current {
		r.current = nil
	}
	if closeErr := sf.closeFile(); closeErr != nil {
		sf.err = errors.Join(sf.err, closeErr)
	}
}

// discard removes sf's staged copy, if it still has one.
func (r *ResultFiles) discard(sf *stagedResult) error {
	err := sf.closeFile()
	if sf.part != "" {
		if rmErr := r.root.Remove(sf.part); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove staged result file %s: %w", sf.part, rmErr))
		}
		sf.part = ""
	}
	return err
}

func (sf *stagedResult) closeFile() error {
	if sf.file == nil {
		return nil
	}
	err := sf.file.Close()
	sf.file = nil
	if err != nil {
		return fmt.Errorf("close result file %s: %w", sf.path, err)
	}
	return nil
}

// Commit moves into place each staged file that files confirms: the node
// reported no error for it and the size it reported equals the bytes that
// arrived. Every other staged file is discarded and whatever was at its
// path stays. It returns one entry for each expected path, in the order
// they were expected: Size for a file that was saved, Error otherwise (the
// node's error when it reported one, else what went wrong here). Later
// calls return the first result.
func (r *ResultFiles) Commit(files []CommandFile) []CommandFile {
	if r.commitDone {
		return slices.Clone(r.committed)
	}
	r.commitDone = true
	r.finishCurrent()
	reported := make(map[string]CommandFile, len(files))
	for _, f := range files {
		if _, ok := r.want[f.Path]; !ok {
			continue
		}
		if _, dup := reported[f.Path]; !dup {
			reported[f.Path] = f
		}
	}
	r.committed = make([]CommandFile, 0, len(r.expected))
	for _, p := range r.expected {
		rep, ok := reported[p]
		r.committed = append(r.committed, r.commitOne(p, rep, ok))
	}
	return slices.Clone(r.committed)
}

// commitOne moves path's staged copy into place when rep confirms it, and
// otherwise discards it.
func (r *ResultFiles) commitOne(path string, rep CommandFile, reported bool) CommandFile {
	sf := r.staged[path]
	var problem string
	switch {
	case reported && rep.Error != "":
		problem = rep.Error
	case sf == nil:
		problem = "no data arrived"
	case sf.err != nil:
		problem = sf.err.Error()
	case !reported:
		problem = "wasn't confirmed by the node"
	case rep.Size != sf.size:
		problem = fmt.Sprintf("arrived incomplete: %d of %d bytes", sf.size, rep.Size)
	default:
		problem = r.moveIntoPlace(sf)
		if problem == "" {
			return CommandFile{Path: path, Size: sf.size}
		}
	}
	if sf != nil {
		r.cleanupErr = errors.Join(r.cleanupErr, r.discard(sf))
	}
	return CommandFile{Path: path, Error: boundedText(problem)}
}

// moveIntoPlace renames sf's staged copy to its path and returns what went
// wrong, or "". A directory on the path may have become a symbolic link
// since the copy was staged, so the path is examined again first.
func (r *ResultFiles) moveIntoPlace(sf *stagedResult) string {
	switch linked, err := linkOnPath(r.root, sf.path); {
	case err != nil:
		return "couldn't be moved into place: " + err.Error()
	case linked:
		return errResultLink.Error()
	}
	if err := r.root.Rename(sf.part, sf.path); err != nil {
		return "couldn't be moved into place: " + err.Error()
	}
	sf.part = ""
	return ""
}

// Close discards what is still staged and closes the directory.
func (r *ResultFiles) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.current = nil
	err := r.cleanupErr
	for _, p := range r.expected {
		if sf := r.staged[p]; sf != nil {
			err = errors.Join(err, r.discard(sf))
		}
	}
	if closeErr := r.root.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close result directory: %w", closeErr))
	}
	return err
}
