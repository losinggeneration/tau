package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/urfave/cli/v3"

	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/internal/nodesession"
	"github.com/losinggeneration/tau/rpc/coord"
)

// runNodeSession handles `tau node session --stdio`, the node end of a saved
// session copy, which another machine's daemon runs over SSH. Only the
// session protocol may reach standard output.
func runNodeSession(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Present() || !cmd.Bool("stdio") {
		return cli.Exit("usage: tau node session --stdio", ExitUserError)
	}
	if alreadySandboxed(cmd) {
		return cli.Exit("tau node session: refused inside a sandbox", ExitUserError)
	}
	srv := &nodesession.Server{Storage: daemonSessionStorage(configDir())}
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		// Not ExitSubsystemError: the origin reads that code from a node as
		// a coordinator socket failure.
		return cli.Exit("tau node session: "+singleLine(err.Error()), 1)
	}
	return nil
}

// daemonSessionStorage returns the session store that the daemon using
// cfgDir keeps for a project.
func daemonSessionStorage(cfgDir string) func(ctx context.Context, cwd string) (*sessionpkg.Storage, error) {
	return func(ctx context.Context, cwd string) (*sessionpkg.Storage, error) {
		dir, err := daemonSessionDirectory(ctx, cfgDir, cwd)
		if err != nil {
			return nil, err
		}
		return sessionpkg.NewStorageAt(dir)
	}
}

// sessionCopyRequest asks copySavedSession for a copy of a saved session.
type sessionCopyRequest struct {
	// From and To are the nodes the session is copied from and to; nil
	// means this machine.
	From, To *coord.Peer
	// SessionID is the saved session's ID and CWD its project.
	SessionID, CWD string
	// ParentNode is what the copy records as the machine it came from.
	ParentNode string
	// Storage returns this machine's session store for a project.
	Storage func(ctx context.Context, cwd string) (*sessionpkg.Storage, error)
	// Dial opens a connection to a node's `tau node session --stdio`.
	Dial func(ctx context.Context, peer coord.Peer) (io.ReadWriteCloser, error)
}

// errCopyStopped ends an export whose archive is no longer read.
var errCopyStopped = errors.New("the session copy stopped")

// copySavedSession copies a saved session to another machine as a new
// session and returns it. A session the source doesn't have is an error
// matching sessionpkg.ErrSessionNotFound.
func copySavedSession(ctx context.Context, req sessionCopyRequest) (sessionpkg.Imported, error) {
	// A blocked read ends only when its connection closes, so a failure on
	// one side cancels ctx, which closes every connection.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	switch {
	case req.From == nil && req.To == nil:
		return sessionpkg.Imported{}, errors.New("copy a saved session: the source and the target are both this machine")
	case req.From == nil:
		return copyToNode(ctx, cancel, req)
	case req.To == nil:
		return copyFromNode(ctx, req)
	default:
		return copyBetweenNodes(ctx, req)
	}
}

func copyToNode(ctx context.Context, cancel context.CancelFunc, req sessionCopyRequest) (_ sessionpkg.Imported, err error) {
	storage, err := req.Storage(ctx, req.CWD)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("open this machine's session store: %w", err)
	}
	conn, err := openSessionNode(ctx, req.Dial, *req.To)
	if err != nil {
		return sessionpkg.Imported{}, err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()

	archive, export := io.Pipe()
	exported := make(chan error, 1)
	go func() {
		_, err := storage.ExportArchive(ctx, req.SessionID, req.CWD, export)
		if err != nil {
			cancel()
		}
		exported <- errors.Join(err, export.CloseWithError(err))
	}()
	imported, writeErr := nodesession.Write(ctx, conn, req.CWD, req.ParentNode, archive)
	// Write may return before it has read the whole archive.
	writeErr = errors.Join(writeErr, archive.CloseWithError(errCopyStopped))
	if exportErr := <-exported; exportErr != nil && !errors.Is(exportErr, errCopyStopped) {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s to %s: %w", req.SessionID, req.To.Name, exportErr)
	}
	if writeErr != nil {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s to %s: %w", req.SessionID, req.To.Name, writeErr)
	}
	return imported, nil
}

func copyFromNode(ctx context.Context, req sessionCopyRequest) (_ sessionpkg.Imported, err error) {
	storage, err := req.Storage(ctx, req.CWD)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("open this machine's session store: %w", err)
	}
	conn, err := openSessionNode(ctx, req.Dial, *req.From)
	if err != nil {
		return sessionpkg.Imported{}, err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()

	archive, err := nodesession.Read(ctx, conn, req.SessionID, req.CWD)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s from %s: %w", req.SessionID, req.From.Name, err)
	}
	imported, err := storage.ImportArchive(ctx, req.CWD, req.ParentNode, archive)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s from %s: %w", req.SessionID, req.From.Name, err)
	}
	return imported, nil
}

func copyBetweenNodes(ctx context.Context, req sessionCopyRequest) (_ sessionpkg.Imported, err error) {
	src, err := openSessionNode(ctx, req.Dial, *req.From)
	if err != nil {
		return sessionpkg.Imported{}, err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	archive, err := nodesession.Read(ctx, src, req.SessionID, req.CWD)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s from %s: %w", req.SessionID, req.From.Name, err)
	}

	dst, err := openSessionNode(ctx, req.Dial, *req.To)
	if err != nil {
		return sessionpkg.Imported{}, err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	imported, err := nodesession.Write(ctx, dst, req.CWD, req.ParentNode, archive)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s from %s to %s: %w", req.SessionID, req.From.Name, req.To.Name, err)
	}
	return imported, nil
}

// sessionNodeConn is a connection to a node's end of a session copy that
// closes when the copy's context ends.
type sessionNodeConn struct {
	io.ReadWriteCloser
	node      string
	closeOnce func() error
	stop      func() bool
}

func openSessionNode(ctx context.Context, dial func(context.Context, coord.Peer) (io.ReadWriteCloser, error), peer coord.Peer) (*sessionNodeConn, error) {
	conn, err := dial(ctx, peer)
	if err != nil {
		return nil, fmt.Errorf("connect to %s for the session copy: %w", peer.Name, err)
	}
	c := &sessionNodeConn{ReadWriteCloser: conn, node: peer.Name, closeOnce: sync.OnceValue(conn.Close)}
	c.stop = context.AfterFunc(ctx, func() {
		if err := c.closeOnce(); err != nil {
			slog.Debug("session copy: close the node session", "node", peer.Name, "error", err)
		}
	})
	return c, nil
}

func (c *sessionNodeConn) Close() error {
	c.stop()
	if err := c.closeOnce(); err != nil {
		return fmt.Errorf("close the session copy connection to %s: %w", c.node, err)
	}
	return nil
}
