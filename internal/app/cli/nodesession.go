package cli

import (
	"cmp"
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
	if err := nodeSessionServer(configDir()).Serve(ctx, os.Stdin, os.Stdout); err != nil {
		// Not ExitSubsystemError: the origin reads that code from a node as
		// a coordinator socket failure.
		return cli.Exit("tau node session: "+singleLine(err.Error()), 1)
	}
	return nil
}

// nodeSessionServer serves the sessions of the daemon using cfgDir to
// another machine.
func nodeSessionServer(cfgDir string) *nodesession.Server {
	return &nodesession.Server{Storage: daemonSessionStorage(cfgDir), Source: daemonSessionSource(cfgDir)}
}

// daemonSessionStorage returns the session store that the daemon using
// cfgDir keeps for a project, the one a copy of a session is stored in.
func daemonSessionStorage(cfgDir string) func(ctx context.Context, cwd string) (*sessionpkg.Storage, error) {
	return func(ctx context.Context, cwd string) (*sessionpkg.Storage, error) {
		dir, err := daemonSessionDirectory(ctx, cfgDir, cwd)
		if err != nil {
			return nil, err
		}
		return sessionpkg.NewStorageAt(dir)
	}
}

// daemonSessionSource returns the session store that the daemon using
// cfgDir copies the saved session id of a project from: the project's
// store, or the daemon's default store when only that one holds the
// session for the project, as resumeSessionDirectory picks it. A session
// that is open is copied as it stands, so its writer doesn't matter. When
// neither store holds it for the project, the project's store is returned
// and the export reports the session missing. Any other failure to look in
// the default store is returned.
func daemonSessionSource(cfgDir string) func(ctx context.Context, cwd, id string) (*sessionpkg.Storage, error) {
	return func(ctx context.Context, cwd, id string) (*sessionpkg.Storage, error) {
		dir, err := daemonSessionDirectory(ctx, cfgDir, cwd)
		if err != nil {
			return nil, err
		}
		storage, err := sessionpkg.NewStorageAt(dir)
		if err != nil {
			return nil, err
		}
		// Another project's session, or one that can't be read, is left for
		// the export to refuse.
		if err := storage.ProjectSession(ctx, id, cwd); !errors.Is(err, sessionpkg.ErrSessionNotFound) {
			return storage, nil
		}
		fallback, err := defaultStoreSession(ctx, cfgDir, cwd, id, dir, fmt.Errorf("session %q %w", id, sessionpkg.ErrSessionNotFound))
		switch {
		case errors.Is(err, sessionpkg.ErrSessionNotFound), errors.Is(err, errOtherProjectSession):
			return storage, nil
		case err != nil:
			return nil, fmt.Errorf("look for session %s in the default session store: %w", id, err)
		}
		return fallback, nil
	}
}

// daemonSessionCopy copies saved sessions for the daemon's coordinator.
type daemonSessionCopy struct {
	// storage returns this machine's session store for a project.
	storage func(ctx context.Context, cwd string) (*sessionpkg.Storage, error)
	// source returns the session store this machine copies a project's
	// session from.
	source func(ctx context.Context, cwd, id string) (*sessionpkg.Storage, error)
	// dial opens a connection to a node's `tau node session --stdio`.
	dial func(ctx context.Context, peer coord.Peer) (io.ReadWriteCloser, error)
	// hostname names this machine in the copies it makes of its sessions.
	hostname func() (string, error)
	// nodeDir returns where a project of this machine lives on a node.
	nodeDir func(peer coord.Peer, dir string) string
}

// copySession satisfies coord.SessionCopyFunc. Each node end uses the
// node's directory for the project, and this machine's end the resolved
// directory the coordinator gave. A source without the session is
// refused as not_found; any other failure is returned as it is.
func (d daemonSessionCopy) copySession(ctx context.Context, req coord.SessionCopy) (coord.SessionCopied, error) {
	source := d.machineName(req.From)
	imported, err := copySavedSession(ctx, sessionCopyRequest{
		From: req.From, To: req.To, SessionID: req.SessionID,
		FromCWD: d.endDir(req.From, req), ToCWD: d.endDir(req.To, req),
		ParentNode: source, Storage: d.storage, Source: d.source, Dial: d.dial,
	})
	if errors.Is(err, sessionpkg.ErrSessionNotFound) {
		return coord.SessionCopied{}, &coord.Error{
			Code:    coord.CodeNotFound,
			Message: fmt.Sprintf("session %s isn't saved on %s for this project", req.SessionID, cmp.Or(source, coord.LocalNodeName)),
		}
	}
	if err != nil {
		return coord.SessionCopied{}, err
	}
	return coord.SessionCopied{Session: imported.ID, Bytes: imported.Bytes}, nil
}

// machineName is the name of the machine peer, or this machine's host name
// for nil; empty when the host name is unknown.
func (d daemonSessionCopy) machineName(peer *coord.Peer) string {
	if peer != nil {
		return peer.Name
	}
	host, err := d.hostname()
	if err != nil {
		slog.Debug("session copy: host name", "error", err)
		return ""
	}
	return host
}

// endDir is where req's project lives on the end peer of the copy, nil for
// this machine.
func (d daemonSessionCopy) endDir(peer *coord.Peer, req coord.SessionCopy) string {
	if peer == nil {
		return cmp.Or(req.LocalCWD, req.CWD)
	}
	return d.nodeDir(*peer, req.CWD)
}

// sessionCopyRequest asks copySavedSession for a copy of a saved session.
type sessionCopyRequest struct {
	// From and To are the nodes the session is copied from and to; nil
	// means this machine.
	From, To  *coord.Peer
	SessionID string
	// FromCWD is the session's project directory on the source and ToCWD
	// the copy's on the target.
	FromCWD, ToCWD string
	// ParentNode is what the copy records as the machine it came from.
	ParentNode string
	// Storage returns this machine's session store for a project, which a
	// copy to this machine is stored in.
	Storage func(ctx context.Context, cwd string) (*sessionpkg.Storage, error)
	// Source returns this machine's session store that a copy from this
	// machine reads the project's session from.
	Source func(ctx context.Context, cwd, id string) (*sessionpkg.Storage, error)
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
	storage, err := req.Source(ctx, req.FromCWD, req.SessionID)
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
		_, err := storage.ExportArchive(ctx, req.SessionID, req.FromCWD, export)
		if err != nil {
			cancel()
		}
		exported <- errors.Join(err, export.CloseWithError(err))
	}()
	imported, writeErr := nodesession.Write(ctx, conn, req.ToCWD, req.ParentNode, archive)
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
	storage, err := req.Storage(ctx, req.ToCWD)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("open this machine's session store: %w", err)
	}
	conn, err := openSessionNode(ctx, req.Dial, *req.From)
	if err != nil {
		return sessionpkg.Imported{}, err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()

	archive, err := nodesession.Read(ctx, conn, req.SessionID, req.FromCWD)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s from %s: %w", req.SessionID, req.From.Name, err)
	}
	imported, err := storage.ImportArchive(ctx, req.ToCWD, req.ParentNode, archive)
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
	archive, err := nodesession.Read(ctx, src, req.SessionID, req.FromCWD)
	if err != nil {
		return sessionpkg.Imported{}, fmt.Errorf("copy session %s from %s: %w", req.SessionID, req.From.Name, err)
	}

	dst, err := openSessionNode(ctx, req.Dial, *req.To)
	if err != nil {
		return sessionpkg.Imported{}, err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	imported, err := nodesession.Write(ctx, dst, req.ToCWD, req.ParentNode, archive)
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
