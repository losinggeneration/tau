package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"

	"github.com/losinggeneration/tau/rpc/coord"
)

const peerHello = `{"type":"hello","version":1,"role":"peer"}` + "\n"

// listenSocket stands in for a coordinator socket without accepting.
func listenSocket(t *testing.T) (string, net.Listener) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.sock")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	return path, listener
}

// listenCoordinator stands in for a coordinator socket and returns its
// first accepted connection.
func listenCoordinator(t *testing.T) (string, <-chan net.Conn) {
	t.Helper()
	path, listener := listenSocket(t)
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

// assertNothingConnected checks that no connection reached listener before
// the call. Connections are accepted in the order they arrive, so the first
// one accepted must be the probe made here.
func assertNothingConnected(t *testing.T, listener net.Listener) {
	t.Helper()
	probe, err := net.Dial("unix", listener.Addr().String())
	require.NoError(t, err)
	_, err = probe.Write([]byte("probe"))
	require.NoError(t, err)
	require.NoError(t, probe.Close())
	conn, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "probe", string(got), "a refused link connected to the coordinator")
}

func shortenLinkTimeouts(t *testing.T, hello, drain time.Duration) {
	t.Helper()
	oldHello, oldDrain := linkHelloTimeout, linkDrainTimeout
	linkHelloTimeout, linkDrainTimeout = hello, drain
	t.Cleanup(func() { linkHelloTimeout, linkDrainTimeout = oldHello, oldDrain })
}

// withStdin replaces standard input with data for the rest of the test.
func withStdin(t *testing.T, data string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = orig
		require.NoError(t, r.Close())
	})
}

func runDaemonLinkCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCommand()
	cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	var err error
	out := captureStdout(t, func() {
		err = cmd.Run(t.Context(), append([]string{"tau", "daemon", "link"}, args...))
	})
	return out, err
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

func TestLinkCoordinatorForwardsPeerHello(t *testing.T) {
	path, accepted := listenCoordinator(t)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- linkCoordinator(t.Context(), path, linkFull, inR, outW) }()

	// The hello keeps its odd spacing and key order, and the bytes after it
	// arrive in the same write, so they are buffered with the first line.
	hello := `{ "role" : "peer", "type":"hello",  "version":1 }` + "\n"
	sent := hello + `{"type":"list_nodes","id":"1"}` + "\n"
	_, err := inW.Write([]byte(sent))
	require.NoError(t, err)

	server, ok := <-accepted
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	got := make([]byte, len(sent))
	_, err = io.ReadFull(server, got)
	require.NoError(t, err)
	assert.Equal(t, sent, string(got), "the hello and what followed it were not forwarded byte for byte")

	_, err = server.Write([]byte("welcome\n"))
	require.NoError(t, err)
	got = make([]byte, len("welcome\n"))
	_, err = io.ReadFull(outR, got)
	require.NoError(t, err)
	assert.Equal(t, "welcome\n", string(got))

	_, err = inW.Write([]byte("more\n"))
	require.NoError(t, err)
	got = make([]byte, len("more\n"))
	_, err = io.ReadFull(server, got)
	require.NoError(t, err)
	assert.Equal(t, "more\n", string(got))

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
	go func() { done <- linkCoordinator(t.Context(), path, linkFull, inR, &out) }()
	_, err := inW.Write([]byte(peerHello))
	require.NoError(t, err)

	server, ok := <-accepted
	require.True(t, ok)
	// Closing with the hello unread would reset the link instead of ending it.
	got := make([]byte, len(peerHello))
	_, err = io.ReadFull(server, got)
	require.NoError(t, err)
	assert.Equal(t, peerHello, string(got))
	require.NoError(t, server.Close())
	require.NoError(t, waitLink(t, done), "the coordinator closing is a normal end")
	assert.Empty(t, out.String())
}

func TestLinkCoordinatorRefusesAnythingButAPeerHello(t *testing.T) {
	for _, tc := range []struct {
		name, input string
	}{
		{"client hello", `{"type":"hello","version":1,"role":"client"}` + "\n"},
		{"worker hello", `{"type":"hello","version":1,"role":"worker"}` + "\n"},
		{"hello without a role", `{"type":"hello","version":1}` + "\n"},
		{"peer role on another frame", `{"type":"start_instance","role":"peer"}` + "\n"},
		{"two frames on one line", `{"type":"hello","role":"peer"} {"type":"hello","role":"client"}` + "\n"},
		{"not JSON", "SSH-2.0-OpenSSH\n"},
		{"JSON array", `["hello","peer"]` + "\n"},
		{"oversized first line", `{"type":"hello","role":"peer","pad":"` + strings.Repeat("x", coord.MaxFrameBytes) + `"}` + "\n"},
		{"no newline before the input ends", strings.TrimSuffix(peerHello, "\n")},
		{"empty input", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, listener := listenSocket(t)
			err := linkCoordinator(t.Context(), path, linkFull, strings.NewReader(tc.input), io.Discard)
			require.ErrorIs(t, err, errNotPeerLink)
			assert.NotContains(t, err.Error(), "\n", "the refusal must be one line")
			assertNothingConnected(t, listener)
		})
	}
}

func TestLinkCoordinatorRefusesSilentInput(t *testing.T) {
	shortenLinkTimeouts(t, 50*time.Millisecond, time.Second)
	path, listener := listenSocket(t)
	inR, inW := io.Pipe()
	t.Cleanup(func() { require.NoError(t, inW.Close()) })
	done := make(chan error, 1)
	go func() { done <- linkCoordinator(t.Context(), path, linkFull, inR, io.Discard) }()
	err := waitLink(t, done)
	require.ErrorIs(t, err, errNotPeerLink)
	assert.Contains(t, err.Error(), "no peer hello arrived")
	assertNothingConnected(t, listener)
}

func TestLinkCoordinatorBoundsShutdownWhenOutputBlocks(t *testing.T) {
	shortenLinkTimeouts(t, time.Second, 100*time.Millisecond)
	path, accepted := listenCoordinator(t)
	inR, inW := io.Pipe()
	out := &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(out.release) })
	done := make(chan error, 1)
	go func() { done <- linkCoordinator(t.Context(), path, linkFull, inR, out) }()
	_, err := inW.Write([]byte(peerHello))
	require.NoError(t, err)

	server, ok := <-accepted
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	got := make([]byte, len(peerHello))
	_, err = io.ReadFull(server, got)
	require.NoError(t, err)
	assert.Equal(t, peerHello, string(got))
	_, err = server.Write([]byte("nobody reads this\n"))
	require.NoError(t, err)
	select {
	case <-out.started:
	case <-time.After(time.Second):
		t.Fatal("the link never wrote to its output")
	}

	start := time.Now()
	require.NoError(t, inW.Close())
	require.NoError(t, waitLink(t, done))
	assert.Less(t, time.Since(start), 500*time.Millisecond, "the link waited past its bound for a blocked output")
}

func TestLinkCoordinatorBoundsHelloForward(t *testing.T) {
	shortenLinkTimeouts(t, 100*time.Millisecond, time.Second)
	path, accepted := listenCoordinator(t)
	prefix := `{"type":"hello","version":1,"role":"peer","pad":"`
	suffix := `"}` + "\n"
	hello := prefix + strings.Repeat("x", coord.MaxFrameBytes-len(prefix)-len(suffix)-16) + suffix
	require.LessOrEqual(t, len(hello), coord.MaxFrameBytes)
	done := make(chan error, 1)
	go func() { done <- linkCoordinator(t.Context(), path, linkFull, strings.NewReader(hello), io.Discard) }()

	// The coordinator never reads. If the socket buffers can hold the whole
	// hello, the write doesn't block and the link ends normally when the
	// input runs out, so only an error's kind is checked.
	if err := waitLink(t, done); err != nil {
		require.ErrorIs(t, err, errLinkEnded)
	}
	server, ok := <-accepted
	require.True(t, ok)
	require.NoError(t, server.Close())
}

// blockingWriter blocks every write until release is closed.
type blockingWriter struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

func TestLinkCoordinatorReportsUnavailableCoordinator(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.sock")
	err := linkCoordinator(t.Context(), missing, linkFull, strings.NewReader(peerHello), io.Discard)
	require.ErrorIs(t, err, errCoordinatorUnavailable)
	_, statErr := os.Lstat(missing)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "the link must never start a coordinator")

	refusing := filepath.Join(t.TempDir(), "refusing.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: refusing, Net: "unix"})
	require.NoError(t, err)
	listener.SetUnlinkOnClose(false)
	require.NoError(t, listener.Close())
	err = linkCoordinator(t.Context(), refusing, linkFull, strings.NewReader(peerHello), io.Discard)
	require.ErrorIs(t, err, errCoordinatorUnavailable)

	for _, path := range []string{missing, refusing} {
		withStdin(t, peerHello)
		out, runErr := runDaemonLinkCommand(t, "--peer", "--socket", path)
		assert.Equal(t, ExitUnavailable, nodeExitCode(t, runErr))
		assert.Empty(t, out, "the link wrote a diagnostic to standard output")
	}
}

func TestDaemonLinkRequiresPeerFlag(t *testing.T) {
	path, listener := listenSocket(t)
	for _, args := range [][]string{
		{"--socket", path},
		{"--peer", "--socket", path, "extra"},
	} {
		withStdin(t, peerHello)
		out, err := runDaemonLinkCommand(t, args...)
		require.Error(t, err, "tau daemon link %v", args)
		assert.Equal(t, ExitUserError, nodeExitCode(t, err), "tau daemon link %v", args)
		assert.Contains(t, err.Error(), "--peer")
		assert.Empty(t, out)
	}
	assertNothingConnected(t, listener)
}

func TestDaemonLinkRefusesClientHello(t *testing.T) {
	path, listener := listenSocket(t)
	withStdin(t, `{"type":"hello","version":1,"role":"client"}`+"\n")
	out, err := runDaemonLinkCommand(t, "--peer", "--socket", path)
	require.Error(t, err)
	assert.Equal(t, ExitUserError, nodeExitCode(t, err))
	assert.NotContains(t, err.Error(), "\n")
	assert.Empty(t, out)
	assertNothingConnected(t, listener)
}

// linkedHello runs tau daemon link with args and hello as its input against
// a stand-in coordinator, and returns what the coordinator received.
func linkedHello(t *testing.T, hello string, args ...string) string {
	t.Helper()
	path, accepted := listenCoordinator(t)
	withStdin(t, hello)
	out, err := runDaemonLinkCommand(t, append(args, "--socket", path)...)
	require.NoError(t, err)
	assert.Empty(t, out)
	server, ok := <-accepted
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	require.NoError(t, server.SetReadDeadline(time.Now().Add(time.Second)))
	got, err := io.ReadAll(server)
	require.NoError(t, err)
	return string(got)
}

// forwardedHello decodes the one line the coordinator received as a frame.
func forwardedHello(t *testing.T, got string) coord.Frame {
	t.Helper()
	line, ok := strings.CutSuffix(got, "\n")
	require.True(t, ok, "the hello doesn't end its line: %q", got)
	require.NotContains(t, line, "\n", "more than the hello arrived")
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	var f coord.Frame
	require.NoError(t, dec.Decode(&f))
	return f
}

func TestDaemonLinkMarksRestrictedLinks(t *testing.T) {
	for name, tc := range map[string]struct {
		args            []string
		originalCommand string
		hello           string
	}{
		"with --restricted": {args: []string{"--peer", "--restricted"}, hello: peerHello},
		"with --restricted and an origin that clears it": {
			args:  []string{"--peer", "--restricted"},
			hello: `{"type":"hello","version":1,"role":"peer","restricted":false}` + "\n",
		},
		"with --restricted and an origin that clears it in another case": {
			args:  []string{"--peer", "--restricted"},
			hello: `{"type":"hello","version":1,"role":"peer","Restricted":false}` + "\n",
		},
		"through a forced command": {
			args: []string{"--peer"}, originalCommand: "tau daemon link --peer", hello: peerHello,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SSH_ORIGINAL_COMMAND", tc.originalCommand)
			f := forwardedHello(t, linkedHello(t, tc.hello, tc.args...))
			assert.Equal(t, coord.Frame{Type: coord.TypeHello, Version: 1, Role: coord.RolePeer, Restricted: true}, f)
		})
	}
}

func TestDaemonLinkKeepsAnOriginsRestriction(t *testing.T) {
	for name, tc := range map[string]struct {
		args            []string
		originalCommand string
	}{
		"full link":                {args: []string{"--peer"}},
		"with --restricted":        {args: []string{"--peer", "--restricted"}},
		"through a forced command": {args: []string{"--peer"}, originalCommand: "tau daemon link --peer"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SSH_ORIGINAL_COMMAND", tc.originalCommand)
			for _, hello := range []string{
				`{"type":"hello","version":1,"role":"peer","restricted":true}` + "\n",
				`{"type":"hello","version":1,"role":"peer","RESTRICTED":true}` + "\n",
				`{"type":"hello","version":1,"role":"peer","restricted":true,"future":1}` + "\n",
			} {
				assert.Equal(t, hello, linkedHello(t, hello, tc.args...), "the link changed the origin's restricted hello")
			}
		})
	}
}

func TestDaemonLinkForwardsUnrestrictedHelloUnchanged(t *testing.T) {
	t.Setenv("SSH_ORIGINAL_COMMAND", "")
	hello := `{ "role" : "peer", "type":"hello",  "version":1 }` + "\n"
	assert.Equal(t, hello, linkedHello(t, hello, "--peer"))
}

func TestLinkCoordinatorRefusesUnknownFieldsItMustRewrite(t *testing.T) {
	path, listener := listenSocket(t)
	hello := `{"type":"hello","version":1,"role":"peer","future":1}` + "\n"

	err := linkCoordinator(t.Context(), path, linkRestricted, strings.NewReader(hello), io.Discard)

	require.ErrorIs(t, err, errNotPeerLink)
	assert.NotContains(t, err.Error(), "\n")
	assertNothingConnected(t, listener)
}

func TestSSHArgs(t *testing.T) {
	args := sshArgs("user@build", remoteLinkCommand(""))
	assert.Equal(t, []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "ClearAllForwardings=yes",
		"--", "user@build", "'tau' daemon link --peer",
	}, args)
	i := slices.Index(args, "--")
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "user@build", args[i+1], "the destination must follow --")
	for _, arg := range args {
		for _, weakening := range []string{"StrictHostKeyChecking", "KnownHostsFile", "CheckHostIP", "Control", "Identity", "Password", "PreferredAuthentications"} {
			assert.NotContains(t, arg, weakening)
		}
		assert.NotContains(t, []string{"-i", "-S", "-M", "-A", "-X", "-Y", "-F"}, arg)
	}
}

func TestRemoteLinkCommand(t *testing.T) {
	for _, tc := range []struct{ command, want string }{
		{"", `'tau' daemon link --peer`},
		{"/opt/tau/bin/tau", `'/opt/tau/bin/tau' daemon link --peer`},
		{"/opt/my tau/it's tau", `'/opt/my tau/it'\''s tau' daemon link --peer`},
		{"~/.local/bin/tau", `~/'.local/bin/tau' daemon link --peer`},
		{"~other/bin/tau", `'~other/bin/tau' daemon link --peer`},
		{"$(reboot); tau", `'$(reboot); tau' daemon link --peer`},
	} {
		assert.Equal(t, tc.want, remoteLinkCommand(tc.command), "command %q", tc.command)
	}
}

func TestMirrorSessionSSHArgs(t *testing.T) {
	for _, command := range []string{"", "/opt/tau/bin/tau", "~/.local/bin/tau", "/opt/my tau/it's tau"} {
		link := sshArgs("user@build", remoteLinkCommand(command))
		mirror := sshArgs("user@build", remoteMirrorCommand(command))
		require.Len(t, mirror, len(link), "command %q", command)
		last := len(link) - 1
		assert.Equal(t, link[:last], mirror[:last], "only the remote command may differ for %q", command)
		assert.Equal(t, remoteMirrorCommand(command), mirror[last])
	}
	for _, tc := range []struct{ command, want string }{
		{"", `'tau' node mirror --stdio`},
		{"/opt/tau/bin/tau", `'/opt/tau/bin/tau' node mirror --stdio`},
		{"/opt/my tau/it's tau", `'/opt/my tau/it'\''s tau' node mirror --stdio`},
		{"~/.local/bin/tau", `~/'.local/bin/tau' node mirror --stdio`},
		{"$(reboot); tau", `'$(reboot); tau' node mirror --stdio`},
	} {
		assert.Equal(t, tc.want, remoteMirrorCommand(tc.command), "command %q", tc.command)
	}
}

func TestRemoteSessionCommand(t *testing.T) {
	for _, tc := range []struct{ command, want string }{
		{"", `'tau' node session --stdio`},
		{"/opt/my tau/it's tau", `'/opt/my tau/it'\''s tau' node session --stdio`},
		{"~/.local/bin/tau", `~/'.local/bin/tau' node session --stdio`},
		{"$(reboot); tau", `'$(reboot); tau' node session --stdio`},
	} {
		assert.Equal(t, tc.want, remoteSessionCommand(tc.command), "command %q", tc.command)
	}
}

func TestSSHEnvironment(t *testing.T) {
	got := sshEnvironment([]string{
		"HOME=/home/user",
		"TAU_WEBSOCKET_TOKEN=secret",
		"SSH_ASKPASS_REQUIRE=force",
		"SSH_AUTH_SOCK=/run/agent",
		"SSH_ASKPASS=/usr/bin/ksshaskpass",
		"PATH=/usr/bin",
	})
	assert.Equal(t, []string{
		"HOME=/home/user",
		"SSH_AUTH_SOCK=/run/agent",
		"SSH_ASKPASS=/usr/bin/ksshaskpass",
		"PATH=/usr/bin",
		"SSH_ASKPASS_REQUIRE=never",
	}, got)
	assert.Equal(t, []string{"SSH_ASKPASS_REQUIRE=never"}, sshEnvironment(nil))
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
		{"coordinator socket unusable", ExitSubsystemError, "tau daemon link: connect to the coordinator: permission denied", coord.NodeCoordinatorUnavailable, msgCoordinatorSocket},
		{"clean exit before answering", 0, "", coord.NodeUnreachable, msgLinkClosedEarly},
		{"old tau rejecting --peer", 1, "flag provided but not defined: -peer", coord.NodeIncompatible, msgIncompatible},
		{"link refused the hello", ExitUserError, "tau daemon link: refused", coord.NodeIncompatible, msgIncompatible},
		{"other failure", 3, "panic: secret /home/user/.ssh/id_ed25519", coord.NodeIncompatible, msgIncompatible},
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

func TestSSHDiagnostic(t *testing.T) {
	assert.Equal(t, "exit 255: ssh: connect to host build port 22: Connection refused",
		sshDiagnostic(255, "ssh: connect to host build port 22: Connection refused\r\n"))
	assert.Equal(t, "exit 4", sshDiagnostic(4, " \n"))
	assert.Equal(t, "stopped by a signal", sshDiagnostic(-1, ""))

	hostile := sshDiagnostic(255, "first\n\x1b[2J\x00bad\xffutf8\nlast")
	assert.Equal(t, "exit 255: first | ?[2J?bad?utf8 | last", hostile)

	long := sshDiagnostic(255, strings.Repeat("noise ", 1000)+"\nssh: Could not resolve hostname build")
	assert.LessOrEqual(t, len(long), maxDiagnosticBytes)
	assert.True(t, strings.HasPrefix(long, "exit 255: ..."), long)
	assert.True(t, strings.HasSuffix(long, "ssh: Could not resolve hostname build"), "the end of standard error was lost: %s", long)

	wide := sshDiagnostic(255, strings.Repeat("é", 1000))
	assert.LessOrEqual(t, len(wide), maxDiagnosticBytes)
	assert.True(t, strings.HasSuffix(wide, "é"))
	assert.NotContains(t, wide, "\uFFFD", "a character was split")

	clipped := clipDiagnostic(strings.Repeat("x", 600) + "\nend")
	assert.Len(t, clipped, maxDiagnosticBytes)
	assert.True(t, strings.HasSuffix(clipped, "..."))
}

func TestDialNodeWithoutSSH(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	conn, err := dialNode(t.Context(), coord.Peer{Name: "build", Destination: "user@build", Command: "/opt/tau"})
	assert.Nil(t, conn)
	dialErr, ok := errors.AsType[*coord.PeerDialError](err)
	require.True(t, ok, "dial error %v", err)
	assert.Equal(t, coord.NodeUnreachable, dialErr.State)
	assert.Equal(t, msgSSHMissing, dialErr.Err.Error())
	assert.Contains(t, dialErr.Diagnostic, `"ssh"`, "the diagnostic should carry the lookup failure")
	assert.NotContains(t, dialErr.Err.Error(), dialErr.Diagnostic)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	conn, err = dialNode(ctx, coord.Peer{Name: "build", Destination: "user@build"})
	assert.Nil(t, conn)
	require.ErrorIs(t, err, context.Canceled)
}

func TestSSHConnReportsHowSSHExited(t *testing.T) {
	local, remote := net.Pipe()
	stderr := &tailBuffer{}
	c := newSSHConn(local, stderr, func(syscall.Signal) error {
		t.Error("an exited child was signaled")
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
	assert.Equal(t, "exit 255: user@build: Permission denied (publickey).", dialErr.Diagnostic)
	assert.NotContains(t, dialErr.Err.Error(), "user@build", "standard error reached the client message")

	require.NoError(t, c.Close())
	require.NoError(t, c.Close(), "a second close")
}

func TestSSHConnClosedBeforeAnswering(t *testing.T) {
	local, remote := net.Pipe()
	c := newSSHConn(local, &tailBuffer{}, func(syscall.Signal) error { return syscall.ESRCH })
	require.NoError(t, remote.Close())
	c.reaped(0)

	_, err := c.Read(make([]byte, 16))
	dialErr, ok := errors.AsType[*coord.PeerDialError](err)
	require.True(t, ok, "read error %v", err)
	assert.Equal(t, coord.NodeUnreachable, dialErr.State)
	assert.Equal(t, msgLinkClosedEarly, dialErr.Err.Error())
	assert.Equal(t, "exit 0", dialErr.Diagnostic)
	require.NoError(t, c.Close())
}

func TestSSHConnEstablishedLinkEndsAsLostConnection(t *testing.T) {
	local, remote := net.Pipe()
	c := newSSHConn(local, &tailBuffer{}, func(syscall.Signal) error {
		t.Error("an exited child was signaled")
		return nil
	})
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

// signalRecorder stands in for ssh's process group.
type signalRecorder struct {
	mu      sync.Mutex
	signals []syscall.Signal
}

func (r *signalRecorder) record(sig syscall.Signal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signals = append(r.signals, sig)
}

func (r *signalRecorder) got() []syscall.Signal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.signals)
}

func TestSSHConnCloseStopsGroupWithSIGTERM(t *testing.T) {
	local, remote := net.Pipe()
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	var (
		signals signalRecorder
		c       *sshConn
	)
	c = newSSHConn(local, &tailBuffer{}, func(sig syscall.Signal) error {
		signals.record(sig)
		if sig == syscall.SIGTERM {
			c.reaped(-1)
		}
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
	assert.Equal(t, []syscall.Signal{syscall.SIGTERM}, signals.got(), "a group that exits on SIGTERM must not get SIGKILL")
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

func TestSSHConnCloseKillsGroupIgnoringSIGTERM(t *testing.T) {
	local, remote := net.Pipe()
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	var (
		signals signalRecorder
		c       *sshConn
	)
	c = newSSHConn(local, &tailBuffer{}, func(sig syscall.Signal) error {
		signals.record(sig)
		if sig == syscall.SIGKILL {
			c.reaped(-1)
		}
		return nil
	})
	c.grace = 30 * time.Millisecond

	start := time.Now()
	require.NoError(t, c.Close())
	assert.GreaterOrEqual(t, time.Since(start), c.grace, "SIGKILL came before the grace period ended")
	assert.Equal(t, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}, signals.got())
}

func TestSSHConnCloseTreatsMissingGroupAsStopped(t *testing.T) {
	local, remote := net.Pipe()
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	var c *sshConn
	c = newSSHConn(local, &tailBuffer{}, func(sig syscall.Signal) error {
		if sig == syscall.SIGTERM {
			c.reaped(-1)
		}
		return syscall.ESRCH
	})
	require.NoError(t, c.Close())

	local, remote = net.Pipe()
	t.Cleanup(func() { require.NoError(t, remote.Close()) })
	failing := newSSHConn(local, &tailBuffer{}, func(syscall.Signal) error { return syscall.EPERM })
	require.ErrorIs(t, failing.Close(), syscall.EPERM)
	require.ErrorIs(t, failing.Close(), syscall.EPERM, "Close must report the same result every time")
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
