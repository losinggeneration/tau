package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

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
)

// runDaemonLink handles `tau daemon link`, which another node's daemon runs
// over SSH to reach this machine's coordinator.
func runDaemonLink(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Present() {
		return cli.Exit("usage: tau daemon link [--socket <path>]", ExitUserError)
	}
	err := linkCoordinator(ctx, cmp.Or(cmd.String("socket"), server.SocketPath()), os.Stdin, os.Stdout)
	switch {
	case err == nil:
		return nil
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

// linkCoordinator connects in and out to the coordinator socket at path and
// copies both ways until either side closes, then closes the socket. Only
// bytes from the socket are written to out. It never starts a coordinator.
func linkCoordinator(ctx context.Context, path string, in io.Reader, out io.Writer) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("%w: %w", errCoordinatorUnavailable, err)
		}
		return fmt.Errorf("connect to the coordinator: %w", err)
	}
	toSocket := make(chan error, 1)
	fromSocket := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, in)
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
		// Closing the socket ends the other copy with net.ErrClosed.
		if err := <-fromSocket; !errors.Is(err, net.ErrClosed) {
			copyErr = errors.Join(copyErr, err)
		}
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

const (
	sshStderrTail = 4 << 10
	// sshExitWait bounds how long a read that hit the end of the stream
	// waits for ssh to exit, so its exit code can explain the failure.
	sshExitWait = 2 * time.Second
	// sshWaitDelay bounds how long reaping waits for a descendant of ssh
	// that still holds its standard error.
	sshWaitDelay = time.Second
	// sshExitError is the exit code ssh uses for its own failures.
	sshExitError = 255
)

// The messages a node link failure shows every client. They never include
// the destination, the remote command, or anything ssh printed.
const (
	msgSSHMissing      = "ssh isn't installed on this machine."
	msgSSHStart        = "ssh couldn't be started on this machine."
	msgSSHAuth         = "SSH authentication failed. Check that ssh -o BatchMode=yes reaches the node without a prompt."
	msgSSHHostKey      = "The node's SSH host key isn't trusted. Connect to it once with ssh to verify the key."
	msgSSHUnreachable  = "SSH couldn't reach the node."
	msgSSHStopped      = "ssh stopped unexpectedly."
	msgTauMissing      = "Tau isn't installed on the node or isn't on the PATH ssh commands get. Add the node again with --command naming Tau's path."
	msgCoordinatorDown = "The node's coordinator isn't running. Start tau daemon on the node."
	msgIncompatible    = "The node's Tau can't link to this one. Update Tau on the node."
)

// sshArgs returns the ssh arguments that run the node's link command. Host
// key checking and authentication come from the user's OpenSSH
// configuration; BatchMode makes any prompt fail instead.
func sshArgs(destination, command string) []string {
	return []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"--", destination, remoteLinkCommand(command),
	}
}

// remoteLinkCommand is the command line the node's shell runs.
func remoteLinkCommand(command string) string {
	return shellQuotePath(cmp.Or(command, "tau")) + " daemon link"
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

// classifySSHExit maps how ssh ended to a node state and a message that is
// safe to show any client. A negative code means a signal ended it.
func classifySSHExit(code int, stderr string) (state, message string) {
	switch {
	case code == sshExitError && strings.Contains(stderr, "Host key verification failed"):
		return coord.NodeAuthFailed, msgSSHHostKey
	case code == sshExitError && (strings.Contains(stderr, "Permission denied") || strings.Contains(stderr, "Too many authentication failures")):
		return coord.NodeAuthFailed, msgSSHAuth
	case code == sshExitError:
		return coord.NodeUnreachable, msgSSHUnreachable
	case code == 126 || code == 127:
		return coord.NodeCoordinatorUnavailable, msgTauMissing
	case code == ExitUnavailable:
		return coord.NodeCoordinatorUnavailable, msgCoordinatorDown
	case code < 0:
		return coord.NodeUnreachable, msgSSHStopped
	}
	return coord.NodeIncompatible, msgIncompatible
}

func nodeLinkError(state, message string) *coord.PeerDialError {
	return &coord.PeerDialError{State: state, Err: errors.New(message)}
}

// dialNode runs ssh to peer and returns a connection over its standard input
// and output. It satisfies coord.PeerDialFunc. ssh outlives ctx, which ends
// when the dial returns; closing the connection stops it.
func dialNode(ctx context.Context, peer coord.Peer) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		slog.Warn("node link: find ssh", "node", peer.Name, "error", err)
		return nil, nodeLinkError(coord.NodeUnreachable, msgSSHMissing)
	}
	conn, childEnd, err := socketPair()
	if err != nil {
		slog.Warn("node link: create socket pair", "node", peer.Name, "error", err)
		return nil, nodeLinkError(coord.NodeUnreachable, msgSSHStart)
	}
	stderr := &tailBuffer{}
	child := exec.Command(sshPath, sshArgs(peer.Destination, peer.Command)...)
	child.Stdin, child.Stdout, child.Stderr = childEnd, childEnd, stderr
	child.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "TAU_WEBSOCKET_TOKEN=") })
	// Its own session keeps terminal signals sent to the daemon from reaching
	// ssh, and leaves it no controlling terminal to prompt on.
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	child.WaitDelay = sshWaitDelay
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, conn.Close(), childEnd.Close())
	}
	startErr := child.Start()
	if closeErr := childEnd.Close(); closeErr != nil {
		slog.Warn("node link: close the child's socket", "node", peer.Name, "error", closeErr)
	}
	if startErr != nil {
		slog.Warn("node link: start ssh", "node", peer.Name, "error", startErr)
		if closeErr := conn.Close(); closeErr != nil {
			slog.Warn("node link: close socket", "node", peer.Name, "error", closeErr)
		}
		return nil, nodeLinkError(coord.NodeUnreachable, msgSSHStart)
	}
	c := newSSHConn(peer.Name, conn, stderr, child.Process.Kill)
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
	node   string
	stderr *tailBuffer
	kill   func() error
	done   chan struct{}
	code   int // set before done is closed

	closed    atomic.Bool
	received  atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func newSSHConn(node string, conn net.Conn, stderr *tailBuffer, kill func() error) *sshConn {
	return &sshConn{Conn: conn, node: node, stderr: stderr, kill: kill, done: make(chan struct{})}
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
	tail := strings.TrimSpace(c.stderr.String())
	slog.Warn("node link ended", "node", c.node, "exit_code", c.code, "stderr", tail)
	// The node's link exits 0 when its coordinator closes an established
	// link, which is a lost connection rather than a classified failure.
	if c.code == 0 && c.received.Load() {
		return err
	}
	return nodeLinkError(classifySSHExit(c.code, tail))
}

// Close implements net.Conn. It stops the child if it is still running and
// waits until it is reaped.
func (c *sshConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		err := c.Conn.Close()
		select {
		case <-c.done:
		default:
			if killErr := c.kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				c.closeErr = errors.Join(err, fmt.Errorf("stop ssh: %w", killErr))
				return
			}
			<-c.done
		}
		c.closeErr = err
	})
	return c.closeErr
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
