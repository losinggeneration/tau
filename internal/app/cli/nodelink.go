package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
)

var (
	// errCoordinatorUnavailable reports a coordinator socket that is missing
	// or refuses connections.
	errCoordinatorUnavailable = errors.New("the coordinator isn't running")
	// errLinkEnded wraps a copy failure after the link was established.
	errLinkEnded = errors.New("link ended")
	// errNotPeerLink reports input that doesn't start with a peer hello.
	errNotPeerLink = errors.New("refused: this command only carries a peer link from another node's daemon")
)

var (
	// linkHelloTimeout bounds the wait for the first line of a link.
	linkHelloTimeout = 10 * time.Second
	// linkDrainTimeout bounds how long a link whose input ended waits for
	// the copy to its output to finish.
	linkDrainTimeout = time.Second
)

// linkScope is what a link lets the origin ask of this machine's
// coordinator.
type linkScope int

const (
	// linkFull lets the origin ask for whatever the coordinator offers peers.
	linkFull linkScope = iota
	// linkRestricted marks the link restricted, as for a key limited to node
	// links, which keeps this machine sandboxed-only for it.
	linkRestricted
)

// runDaemonLink handles `tau daemon link --peer`, which another node's daemon
// runs over SSH to reach this machine's coordinator. --peer exists so that a
// Tau too old to have this command fails on the unknown flag instead of
// starting a coordinator. --restricted, or SSH_ORIGINAL_COMMAND, which sshd
// sets only when a forced command replaced the one the client asked for,
// restricts the link.
func runDaemonLink(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Present() || !cmd.Bool("peer") {
		return cli.Exit("usage: tau daemon link --peer [--restricted] [--socket <path>]", ExitUserError)
	}
	scope := linkFull
	if cmd.Bool("restricted") || os.Getenv("SSH_ORIGINAL_COMMAND") != "" {
		scope = linkRestricted
	}
	err := linkCoordinator(ctx, cmp.Or(cmd.String("socket"), server.SocketPath()), scope, os.Stdin, os.Stdout)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errNotPeerLink):
		return cli.Exit(fmt.Sprintf("tau daemon link: %v", err), ExitUserError)
	case errors.Is(err, errLinkEnded):
		// The origin classifies a nonzero exit as a failed link, so a link
		// that worked and then broke still exits 0.
		writeLine(os.Stderr, "tau daemon link: %v\n", err)
		return nil
	case errors.Is(err, errCoordinatorUnavailable):
		return cli.Exit("tau daemon link: the coordinator isn't running; start it with: tau daemon", ExitUnavailable)
	}
	return cli.Exit(fmt.Sprintf("tau daemon link: %v", err), ExitSubsystemError)
}

// linkCoordinator reads a peer hello from in, connects to the coordinator
// socket at path, forwards the hello and then copies both ways until either
// side closes. Only bytes from the socket are written to out. Input that
// doesn't start with a peer hello never reaches the socket, so the link only
// grants what the coordinator allows peers. The hello is restricted when the
// origin asked for it or scope is restricted. It never starts a coordinator.
func linkCoordinator(ctx context.Context, path string, scope linkScope, in io.Reader, out io.Writer) error {
	hello, rest, err := readPeerHello(ctx, in)
	if err != nil {
		return err
	}
	if hello, err = scopeHello(hello, scope); err != nil {
		return err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("%w: %w", errCoordinatorUnavailable, err)
		}
		return fmt.Errorf("connect to the coordinator: %w", err)
	}
	// A coordinator that accepts but never reads would block the write past
	// cancellation, which is only watched once the copies start.
	if err := conn.SetWriteDeadline(time.Now().Add(linkHelloTimeout)); err != nil {
		return fmt.Errorf("%w: %w", errLinkEnded, errors.Join(err, conn.Close()))
	}
	if _, err := conn.Write(hello); err != nil {
		return fmt.Errorf("%w: %w", errLinkEnded, errors.Join(err, conn.Close()))
	}
	if err := conn.SetWriteDeadline(time.Time{}); err != nil {
		return fmt.Errorf("%w: %w", errLinkEnded, errors.Join(err, conn.Close()))
	}
	toSocket := make(chan error, 1)
	fromSocket := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, rest)
		toSocket <- err
	}()
	go func() {
		_, err := io.Copy(out, conn)
		fromSocket <- err
	}()

	var copyErr error
	select {
	case copyErr = <-toSocket:
		closeErr := conn.Close()
		// Closing the socket ends the other copy with net.ErrClosed unless
		// it is blocked writing to out. The process exits after the link,
		// so a copy still blocked after the wait is abandoned.
		timer := time.NewTimer(linkDrainTimeout)
		select {
		case err := <-fromSocket:
			if !errors.Is(err, net.ErrClosed) {
				copyErr = errors.Join(copyErr, err)
			}
		case <-timer.C:
		}
		timer.Stop()
		copyErr = errors.Join(copyErr, closeErr)
	case copyErr = <-fromSocket:
		// The input copy may stay blocked reading in, which the caller owns;
		// with the socket closed it can't write anything more.
		copyErr = errors.Join(copyErr, conn.Close())
	case <-ctx.Done():
		copyErr = conn.Close()
	}
	if copyErr != nil {
		return fmt.Errorf("%w: %w", errLinkEnded, copyErr)
	}
	return nil
}

// readPeerHello reads the first line of in, which must be a hello frame
// declaring the peer role, within linkHelloTimeout. It returns that line
// unchanged and a reader for the rest of in, including any bytes already
// buffered. The coordinator validates everything else in the hello.
func readPeerHello(ctx context.Context, in io.Reader) ([]byte, io.Reader, error) {
	type result struct {
		line []byte
		err  error
	}
	buffered := bufio.NewReaderSize(in, coord.MaxFrameBytes)
	done := make(chan result, 1)
	// Standard input may not support deadlines, so a timer bounds the read.
	// A read still blocked after the timer is abandoned; the process exits.
	go func() {
		line, err := buffered.ReadSlice('\n')
		done <- result{line: bytes.Clone(line), err: err}
	}()
	timer := time.NewTimer(linkHelloTimeout)
	defer timer.Stop()
	var r result
	select {
	case r = <-done:
	case <-timer.C:
		return nil, nil, fmt.Errorf("%w; no peer hello arrived within %s", errNotPeerLink, linkHelloTimeout)
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	switch {
	case errors.Is(r.err, bufio.ErrBufferFull):
		return nil, nil, fmt.Errorf("%w; the first line is longer than %d bytes", errNotPeerLink, coord.MaxFrameBytes)
	case r.err != nil:
		return nil, nil, fmt.Errorf("%w; reading the first line failed: %w", errNotPeerLink, r.err)
	}
	var hello struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if err := json.Unmarshal(r.line, &hello); err != nil || hello.Type != coord.TypeHello || hello.Role != coord.RolePeer {
		return nil, nil, fmt.Errorf("%w; the first line isn't a peer hello", errNotPeerLink)
	}
	return r.line, buffered, nil
}

// scopeHello returns hello, a peer hello line, restricted when the origin
// asked for it or scope is restricted. A full link, or a hello that already
// asks for the restriction, is returned as it is. Any other hello on a
// restricted link is decoded as a frame, as the coordinator decodes it, and
// encoded again with the field set, so no spelling of it the coordinator
// would read survives. A hello with fields this Tau doesn't know can't be
// encoded again without losing them, so it is refused.
func scopeHello(hello []byte, scope linkScope) ([]byte, error) {
	if scope == linkFull {
		return hello, nil
	}
	var f coord.Frame
	if err := json.Unmarshal(hello, &f); err != nil {
		return nil, fmt.Errorf("%w; the first line isn't a peer hello", errNotPeerLink)
	}
	if f.Restricted {
		return hello, nil
	}
	dec := json.NewDecoder(bytes.NewReader(hello))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&coord.Frame{}); err != nil {
		return nil, fmt.Errorf("%w; the peer hello has fields this node's Tau doesn't know", errNotPeerLink)
	}
	f.Restricted = true
	line, err := json.Marshal(f)
	if err != nil {
		return nil, fmt.Errorf("encode the peer hello: %w", err)
	}
	return append(line, '\n'), nil
}

const (
	sshStderrTail = 4 << 10
	// sshExitWait bounds how long a read that hit the end of the stream
	// waits for ssh to exit, so its exit code can explain the failure.
	sshExitWait = 2 * time.Second
	// sshWaitDelay bounds how long reaping waits for a descendant of ssh
	// that still holds its standard error.
	sshWaitDelay = time.Second
	// sshStopGrace is how long Close waits for ssh's process group to exit
	// after SIGTERM before it sends SIGKILL.
	sshStopGrace = time.Second
	// sshExitError is the exit code ssh uses for its own failures.
	sshExitError = 255
	// maxDiagnosticBytes bounds the detail the coordinator logs for a failed
	// link.
	maxDiagnosticBytes = 512
)

// The messages a node link failure shows every client. They never include
// the destination, the remote command, or anything ssh printed.
const (
	msgSSHMissing        = "ssh isn't installed on this machine."
	msgSSHStart          = "ssh couldn't be started on this machine."
	msgSSHAuth           = "SSH authentication failed. Check that ssh -o BatchMode=yes reaches the node without a prompt."
	msgSSHHostKey        = "The node's SSH host key isn't trusted. Connect to it once with ssh to verify the key."
	msgSSHUnreachable    = "SSH couldn't reach the node."
	msgSSHStopped        = "ssh stopped unexpectedly."
	msgLinkClosedEarly   = "The node closed the link before answering."
	msgTauMissing        = "Tau isn't installed on the node or isn't on the PATH ssh commands get. Add the node again with --command naming Tau's path."
	msgCoordinatorDown   = "The node's coordinator isn't running. Start tau daemon on the node."
	msgCoordinatorSocket = "The node's coordinator socket couldn't be opened."
	msgIncompatible      = "The node's link command failed. If the node's Tau is older than this one, update it. Otherwise see this machine's daemon log."
)

// sshArgs returns the ssh arguments that run remote, a command line for the
// node's shell. Host key checking and authentication come from the user's
// OpenSSH configuration; BatchMode makes any prompt fail instead. A session
// never forwards the agent, X11 or ports, even when the user's configuration
// enables them for the host.
func sshArgs(destination, remote string) []string {
	return []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "ClearAllForwardings=yes",
		"--", destination, remote,
	}
}

// remoteTauCommand is the command line the node's shell runs for a Tau
// subcommand. command is the node's configured Tau; args must be words that
// need no quoting.
func remoteTauCommand(command string, args ...string) string {
	return strings.Join(append([]string{shellQuotePath(cmp.Or(command, "tau"))}, args...), " ")
}

// remoteLinkCommand runs the node's end of a peer link.
func remoteLinkCommand(command string) string {
	return remoteTauCommand(command, "daemon", "link", "--peer")
}

// remoteMirrorCommand runs the node's end of a project sync.
func remoteMirrorCommand(command string) string {
	return remoteTauCommand(command, "node", "mirror", "--stdio")
}

// remoteSessionCommand runs the node's end of a saved session copy.
func remoteSessionCommand(command string) string {
	return remoteTauCommand(command, "node", "session", "--stdio")
}

// sshEnvironment returns ssh's environment: env without the WebSocket
// bridge's token, and with SSH_ASKPASS_REQUIRE=never so that a child of ssh
// that doesn't inherit BatchMode, such as a ProxyJump connection, can't open
// an askpass prompt.
func sshEnvironment(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "TAU_WEBSOCKET_TOKEN" || name == "SSH_ASKPASS_REQUIRE" {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "SSH_ASKPASS_REQUIRE=never")
}

// shellQuotePath quotes path for a POSIX shell. A leading ~/ stays unquoted
// so the node's shell expands it to the node's home directory.
func shellQuotePath(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return "~/" + shellQuote(rest)
	}
	return shellQuote(path)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// classifySSHExit maps how ssh ended, before any byte arrived from the node,
// to a node state and a message that is safe to show any client. A negative
// code means a signal ended it.
func classifySSHExit(code int, stderr string) (state, message string) {
	switch {
	case code == sshExitError && strings.Contains(stderr, "Host key verification failed"):
		return coord.NodeAuthFailed, msgSSHHostKey
	case code == sshExitError && (strings.Contains(stderr, "Permission denied") || strings.Contains(stderr, "Too many authentication failures")):
		return coord.NodeAuthFailed, msgSSHAuth
	case code == sshExitError:
		return coord.NodeUnreachable, msgSSHUnreachable
	case code == 0:
		return coord.NodeUnreachable, msgLinkClosedEarly
	case code == 126 || code == 127:
		return coord.NodeCoordinatorUnavailable, msgTauMissing
	case code == ExitUnavailable:
		return coord.NodeCoordinatorUnavailable, msgCoordinatorDown
	case code == ExitSubsystemError:
		return coord.NodeCoordinatorUnavailable, msgCoordinatorSocket
	case code < 0:
		return coord.NodeUnreachable, msgSSHStopped
	}
	return coord.NodeIncompatible, msgIncompatible
}

// nodeLinkError returns a classified link failure. Clients see only message;
// the coordinator logs diagnostic.
func nodeLinkError(state, message, diagnostic string) *coord.PeerDialError {
	return &coord.PeerDialError{State: state, Err: errors.New(message), Diagnostic: clipDiagnostic(diagnostic)}
}

// sshDiagnostic describes how ssh ended on one line: its exit code and the
// end of its standard error.
func sshDiagnostic(code int, stderr string) string {
	status := fmt.Sprintf("exit %d", code)
	if code < 0 {
		status = "stopped by a signal"
	}
	text := singleLine(stderr)
	if text == "" {
		return status
	}
	// The last lines explain the failure, so a long tail loses its start.
	if room := maxDiagnosticBytes - len(status) - len(": ..."); len(text) > room {
		start := len(text) - room
		for start < len(text) && !utf8.RuneStart(text[start]) {
			start++
		}
		text = "..." + text[start:]
	}
	return status + ": " + text
}

// clipDiagnostic makes s one line of at most maxDiagnosticBytes.
func clipDiagnostic(s string) string {
	s = singleLine(s)
	if len(s) <= maxDiagnosticBytes {
		return s
	}
	end := maxDiagnosticBytes - len("...")
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "..."
}

// singleLine joins the non-empty lines of s with " | " and replaces invalid
// UTF-8 and control characters.
func singleLine(s string) string {
	var lines []string
	for _, line := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return terminalSafe(strings.ToValidUTF8(strings.Join(lines, " | "), "?"))
}

// dialNode runs ssh to peer and returns a connection over its standard input
// and output. It satisfies coord.PeerDialFunc. ssh outlives ctx, which ends
// when the dial returns; closing the connection stops it.
func dialNode(ctx context.Context, peer coord.Peer) (net.Conn, error) {
	c, err := startNodeSession(ctx, peer, remoteLinkCommand(peer.Command))
	if err != nil {
		return nil, err
	}
	return c, nil
}

// dialMirror runs the node's end of a project sync over ssh and returns a
// connection over its standard input and output. Closing it stops ssh.
func dialMirror(ctx context.Context, peer coord.Peer) (io.ReadWriteCloser, error) {
	c, err := startNodeSession(ctx, peer, remoteMirrorCommand(peer.Command))
	if err != nil {
		return nil, err
	}
	return c, nil
}

// dialSessionNode runs the node's end of a saved session copy over ssh and
// returns a connection over its standard input and output. Closing it stops
// ssh.
func dialSessionNode(ctx context.Context, peer coord.Peer) (io.ReadWriteCloser, error) {
	c, err := startNodeSession(ctx, peer, remoteSessionCommand(peer.Command))
	if err != nil {
		return nil, err
	}
	return c, nil
}

// startNodeSession runs ssh to peer with remote as the node's command line.
// A failure to start, or a stream that ends before the node answers, is a
// *coord.PeerDialError whose message is safe to show any client.
func startNodeSession(ctx context.Context, peer coord.Peer, remote string) (*sshConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return nil, nodeLinkError(coord.NodeUnreachable, msgSSHMissing, err.Error())
	}
	conn, childEnd, err := socketPair()
	if err != nil {
		return nil, nodeLinkError(coord.NodeUnreachable, msgSSHStart, fmt.Sprintf("create socket pair: %v", err))
	}
	stderr := &tailBuffer{}
	child := exec.Command(sshPath, sshArgs(peer.Destination, remote)...)
	child.Stdin, child.Stdout, child.Stderr = childEnd, childEnd, stderr
	child.Env = sshEnvironment(os.Environ())
	// Its own session keeps terminal signals sent to the daemon from reaching
	// ssh, leaves it no controlling terminal to prompt on, and puts it and
	// any ProxyCommand in a process group Close can stop.
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	child.WaitDelay = sshWaitDelay
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, conn.Close(), childEnd.Close())
	}
	startErr := child.Start()
	closeErr := childEnd.Close()
	if startErr != nil {
		failure := errors.Join(fmt.Errorf("start ssh: %w", startErr), closeErr, conn.Close())
		return nil, nodeLinkError(coord.NodeUnreachable, msgSSHStart, failure.Error())
	}
	if closeErr != nil {
		slog.Warn("node session: close the child's socket", "node", peer.Name, "error", closeErr)
	}
	// As a session leader ssh's process group ID is its PID.
	group := child.Process.Pid
	c := newSSHConn(conn, stderr, func(sig syscall.Signal) error { return syscall.Kill(-group, sig) })
	go func() { c.reaped(childExitCode(child.Wait())) }()
	return c, nil
}

// socketPair returns a connected pair: a net.Conn for this process, which
// supports deadlines, and a file to give a child as standard input and output.
func socketPair() (net.Conn, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, os.NewSyscallError("socketpair", err)
	}
	local := os.NewFile(uintptr(fds[0]), "node link")
	child := os.NewFile(uintptr(fds[1]), "node link child")
	conn, err := net.FileConn(local)
	err = errors.Join(err, local.Close())
	if err != nil {
		if conn != nil {
			err = errors.Join(err, conn.Close())
		}
		return nil, nil, errors.Join(err, child.Close())
	}
	return conn, child, nil
}

func childExitCode(err error) int {
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return 0
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return -1
}

// sshConn is a node link over a child's standard input and output. When the
// stream ends, Read reports why the child exited as a *coord.PeerDialError.
type sshConn struct {
	net.Conn
	stderr *tailBuffer
	// signal sends sig to the child's process group.
	signal func(sig syscall.Signal) error
	// grace is how long Close waits after SIGTERM before SIGKILL.
	grace time.Duration
	done  chan struct{}
	code  int // set before done is closed

	closed    atomic.Bool
	received  atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func newSSHConn(conn net.Conn, stderr *tailBuffer, signal func(syscall.Signal) error) *sshConn {
	return &sshConn{Conn: conn, stderr: stderr, signal: signal, grace: sshStopGrace, done: make(chan struct{})}
}

// reaped records the exit code of the reaped child. Call it exactly once.
func (c *sshConn) reaped(code int) {
	c.code = code
	close(c.done)
}

// Read implements net.Conn.
func (c *sshConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.received.Store(true)
	}
	if err == nil || c.closed.Load() || errors.Is(err, os.ErrDeadlineExceeded) {
		return n, err
	}
	return n, c.ended(err)
}

// ended explains why the stream failed with err from how the child exits.
func (c *sshConn) ended(err error) error {
	timer := time.NewTimer(sshExitWait)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
		return err
	}
	// The node's link exits 0 when its coordinator closes an established
	// link, which is a lost connection rather than a classified failure.
	if c.code == 0 && c.received.Load() {
		return err
	}
	tail := c.stderr.String()
	state, message := classifySSHExit(c.code, tail)
	return nodeLinkError(state, message, sshDiagnostic(c.code, tail))
}

// Close implements net.Conn. If the child is still running it stops the
// child's whole process group, SIGTERM first and SIGKILL after the grace
// period, and waits until the child is reaped.
func (c *sshConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.closeErr = errors.Join(c.Conn.Close(), c.stop())
	})
	return c.closeErr
}

func (c *sshConn) stop() error {
	select {
	case <-c.done:
		return nil
	default:
	}
	if err := c.signalGroup(syscall.SIGTERM); err != nil {
		return err
	}
	timer := time.NewTimer(c.grace)
	defer timer.Stop()
	select {
	case <-c.done:
		return nil
	case <-timer.C:
	}
	if err := c.signalGroup(syscall.SIGKILL); err != nil {
		return err
	}
	<-c.done
	return nil
}

// signalGroup sends sig to the child's process group. A group that no longer
// exists has already stopped.
func (c *sshConn) signalGroup(sig syscall.Signal) error {
	if err := c.signal(sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("stop ssh: %w", err)
	}
	return nil
}

// tailBuffer keeps the last sshStderrTail bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

// Write implements io.Writer and never fails.
func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if n >= sshStderrTail {
		b.buf = append(b.buf[:0], p[n-sshStderrTail:]...)
		return n, nil
	}
	if over := len(b.buf) + n - sshStderrTail; over > 0 {
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
