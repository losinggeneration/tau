package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"

	"github.com/losinggeneration/tau/rpc/coord"
)

// listenCoordinator stands in for a coordinator socket and returns its
// first accepted connection.
func listenCoordinator(t *testing.T) (string, <-chan net.Conn) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.sock")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- conn
	}()
	return path, accepted
}

func waitLink(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Second):
		t.Fatal("the link did not end")
		return nil
	}
}

func TestLinkCoordinatorCopiesBothWays(t *testing.T) {
	path, accepted := listenCoordinator(t)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- linkCoordinator(t.Context(), path, inR, outW) }()

	server, ok := <-accepted
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	_, err := inW.Write([]byte("hello\n"))
	require.NoError(t, err)
	got := make([]byte, len("hello\n"))
	_, err = io.ReadFull(server, got)
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(got))

	_, err = server.Write([]byte("welcome\n"))
	require.NoError(t, err)
	got = make([]byte, len("welcome\n"))
	_, err = io.ReadFull(outR, got)
	require.NoError(t, err)
	assert.Equal(t, "welcome\n", string(got))

	require.NoError(t, inW.Close())
	require.NoError(t, waitLink(t, done), "closing the input is a normal end")

	require.NoError(t, server.SetReadDeadline(time.Now().Add(time.Second)))
	n, err := server.Read(got)
	assert.Zero(t, n)
	assert.ErrorIs(t, err, io.EOF, "the socket stayed open after the input closed")
}

func TestLinkCoordinatorEndsWhenSocketCloses(t *testing.T) {
	path, accepted := listenCoordinator(t)
	inR, inW := io.Pipe()
	t.Cleanup(func() { require.NoError(t, inW.Close()) })
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- linkCoordinator(t.Context(), path, inR, &out) }()

	server, ok := <-accepted
	require.True(t, ok)
	require.NoError(t, server.Close())
	require.NoError(t, waitLink(t, done), "the coordinator closing is a normal end")
	assert.Empty(t, out.String())
}

func TestLinkCoordinatorReportsUnavailableCoordinator(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.sock")
	err := linkCoordinator(t.Context(), missing, strings.NewReader(""), io.Discard)
	require.ErrorIs(t, err, errCoordinatorUnavailable)
	_, statErr := os.Lstat(missing)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "the link must never start a coordinator")

	refusing := filepath.Join(t.TempDir(), "refusing.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: refusing, Net: "unix"})
	require.NoError(t, err)
	listener.SetUnlinkOnClose(false)
	require.NoError(t, listener.Close())
	err = linkCoordinator(t.Context(), refusing, strings.NewReader(""), io.Discard)
	require.ErrorIs(t, err, errCoordinatorUnavailable)

	for _, path := range []string{missing, refusing} {
		cmd := newRootCommand()
		cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
		var runErr error
		out := captureStdout(t, func() {
			runErr = cmd.Run(t.Context(), []string{"tau", "daemon", "link", "--socket", path})
		})
		assert.Equal(t, ExitUnavailable, nodeExitCode(t, runErr))
		assert.Empty(t, out, "the link wrote a diagnostic to standard output")
	}
}

func TestSSHArgs(t *testing.T) {
	args := sshArgs("user@build", "")
	assert.Equal(t, []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"--", "user@build", "'tau' daemon link",
	}, args)
	i := slices.Index(args, "--")
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "user@build", args[i+1], "the destination must follow --")
	for _, arg := range args {
		for _, weakening := range []string{"StrictHostKeyChecking", "KnownHostsFile", "CheckHostIP", "Control", "Identity", "Password", "PreferredAuthentications"} {
			assert.NotContains(t, arg, weakening)
		}
		assert.NotContains(t, []string{"-i", "-S", "-M", "-A", "-F"}, arg)
	}
}

func TestRemoteLinkCommand(t *testing.T) {
	for _, tc := range []struct{ command, want string }{
		{"", `'tau' daemon link`},
		{"/opt/tau/bin/tau", `'/opt/tau/bin/tau' daemon link`},
		{"/opt/my tau/it's tau", `'/opt/my tau/it'\''s tau' daemon link`},
		{"~/.local/bin/tau", `~/'.local/bin/tau' daemon link`},
		{"~other/bin/tau", `'~other/bin/tau' daemon link`},
		{"$(reboot); tau", `'$(reboot); tau' daemon link`},
	} {
		assert.Equal(t, tc.want, remoteLinkCommand(tc.command), "command %q", tc.command)
	}
}

func TestClassifySSHExit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		code         int
		stderr       string
		state, wants string
	}{
		{"key rejected", 255, "user@build: Permission denied (publickey).", coord.NodeAuthFailed, msgSSHAuth},
		{"too many keys", 255, "Received disconnect from 10.0.0.2: Too many authentication failures", coord.NodeAuthFailed, msgSSHAuth},
		{"unknown host key", 255, "No ED25519 host key is known for build.\nHost key verification failed.", coord.NodeAuthFailed, msgSSHHostKey},
		{"connection refused", 255, "ssh: connect to host build port 22: Connection refused", coord.NodeUnreachable, msgSSHUnreachable},
		{"no route", 255, "", coord.NodeUnreachable, msgSSHUnreachable},
		{"tau not found", 127, "bash: line 1: tau: command not found", coord.NodeCoordinatorUnavailable, msgTauMissing},
		{"tau not executable", 126, "bash: line 1: /opt/tau: Permission denied", coord.NodeCoordinatorUnavailable, msgTauMissing},
		{"coordinator stopped", ExitUnavailable, "tau daemon link: the coordinator isn't running", coord.NodeCoordinatorUnavailable, msgCoordinatorDown},
		{"clean exit before the handshake", 0, "", coord.NodeIncompatible, msgIncompatible},
		{"old tau without link", ExitUserError, "unknown daemon command \"link\"", coord.NodeIncompatible, msgIncompatible},
		{"other failure", 1, "panic: secret /home/user/.ssh/id_ed25519", coord.NodeIncompatible, msgIncompatible},
		{"killed by a signal", -1, "", coord.NodeUnreachable, msgSSHStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, message := classifySSHExit(tc.code, tc.stderr)
			assert.Equal(t, tc.state, state)
			assert.Equal(t, tc.wants, message)
			if tc.stderr != "" {
				assert.NotContains(t, message, tc.stderr, "standard error reached the message")
			}
			assert.LessOrEqual(t, len(message), 256, "the coordinator clips details longer than 256 bytes")
		})
	}
}

func TestDialNodeWithoutSSH(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	conn, err := dialNode(t.Context(), coord.Peer{Name: "build", Destination: "user@build", Command: "/opt/tau"})
	assert.Nil(t, conn)
	dialErr, ok := errors.AsType[*coord.PeerDialError](err)
	require.True(t, ok, "dial error %v", err)
	assert.Equal(t, coord.NodeUnreachable, dialErr.State)
	assert.Equal(t, msgSSHMissing, dialErr.Err.Error())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	conn, err = dialNode(ctx, coord.Peer{Name: "build", Destination: "user@build"})
	assert.Nil(t, conn)
	require.ErrorIs(t, err, context.Canceled)
}

func TestSSHConnReportsHowSSHExited(t *testing.T) {
	local, remote := net.Pipe()
	stderr := &tailBuffer{}
	c := newSSHConn("build", local, stderr, func() error {
		t.Error("an exited child was killed")
		return nil
	})
	_, err := stderr.Write([]byte("user@build: Permission denied (publickey).\r\n"))
	require.NoError(t, err)
	require.NoError(t, remote.Close())
	c.reaped(255)

	_, err = c.Read(make([]byte, 16))
	dialErr, ok := errors.AsType[*coord.PeerDialError](err)
	require.True(t, ok, "read error %v", err)
	assert.Equal(t, coord.NodeAuthFailed, dialErr.State)
	assert.Equal(t, msgSSHAuth, dialErr.Err.Error())
	assert.NotContains(t, dialErr.Error(), "user@build")

	require.NoError(t, c.Close())
	require.NoError(t, c.Close(), "a second close")
}

func TestSSHConnEstablishedLinkEndsAsLostConnection(t *testing.T) {
	local, remote := net.Pipe()
	c := newSSHConn("build", local, &tailBuffer{}, func() error { return os.ErrProcessDone })
	go func() {
		_, err := remote.Write([]byte("{}\n"))
		assert.NoError(t, err)
		assert.NoError(t, remote.Close())
	}()
	c.reaped(0)

	buf := make([]byte, 16)
	n, err := c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "{}\n", string(buf[:n]))
	_, err = c.Read(buf)
	require.ErrorIs(t, err, io.EOF, "a node closing an established link is not a classified failure")
	require.NoError(t, c.Close())
}

func TestSSHConnCloseStopsAndReapsChild(t *testing.T) {
	local, remote := net.Pipe()
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	var (
		kills atomic.Int32
		c     *sshConn
	)
	c = newSSHConn("build", local, &tailBuffer{}, func() error {
		kills.Add(1)
		c.reaped(-1)
		return nil
	})
	readErr := make(chan error, 1)
	go func() {
		_, err := c.Read(make([]byte, 1))
		readErr <- err
	}()

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { assert.NoError(t, c.Close()) })
	}
	wg.Wait()
	assert.Equal(t, int32(1), kills.Load(), "the child was not stopped exactly once")
	select {
	case <-c.done:
	default:
		t.Fatal("Close returned before the child was reaped")
	}

	err := <-readErr
	_, classified := errors.AsType[*coord.PeerDialError](err)
	assert.False(t, classified, "a read ended by Close was classified: %v", err)
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestSocketPair(t *testing.T) {
	conn, child, err := socketPair()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
		require.NoError(t, child.Close())
	})

	_, err = child.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(buf))

	_, err = conn.Write([]byte("pong"))
	require.NoError(t, err)
	_, err = io.ReadFull(child, buf)
	require.NoError(t, err)
	assert.Equal(t, "pong", string(buf))

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Millisecond)))
	_, err = conn.Read(buf)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "the link's handshake deadline must work")

	flags, err := unix.FcntlInt(child.Fd(), unix.F_GETFD, 0)
	require.NoError(t, err)
	assert.NotZero(t, flags&unix.FD_CLOEXEC, "the child's end leaks into other processes")
}

func TestTailBuffer(t *testing.T) {
	var b tailBuffer
	for _, chunk := range []string{strings.Repeat("a", 3000), strings.Repeat("b", 3000)} {
		n, err := b.Write([]byte(chunk))
		require.NoError(t, err)
		assert.Equal(t, len(chunk), n)
	}
	assert.Equal(t, strings.Repeat("a", 1096)+strings.Repeat("b", 3000), b.String())

	n, err := b.Write([]byte(strings.Repeat("c", 5000) + "end"))
	require.NoError(t, err)
	assert.Equal(t, 5003, n)
	assert.Len(t, b.String(), sshStderrTail)
	assert.True(t, strings.HasSuffix(b.String(), "cend"))
}
