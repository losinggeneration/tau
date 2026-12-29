package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/sdk"
)

const (
	coordinatedEventBuffer = 256
	maxClientIDBytes       = 256
	// Live frames withheld for one instance while its view is rebuilt.
	maxStagedFrames = coordinatedEventBuffer
	maxStagedBytes  = 8 << 20
	// A worker journal holds at most 2048 frames and 8 MiB, so a resume that
	// needs more is chasing an unbounded stream.
	maxReplayFrames = 4096
	maxReplayBytes  = 16 << 20
	// The coordinator's bounds on an identifier and on a directory in a frame.
	maxFrameIDBytes   = 256
	maxFrameTextBytes = 4096
)

// commandCancelWait bounds how long RunCommand waits for the coordinator's
// answer after asking it to cancel a command.
var commandCancelWait = 10 * time.Second

// Worker reconstruction commands.
const (
	cmdGetSnapshot  = "get_snapshot"
	cmdReplayEvents = "replay_events"
	cmdGetHistory   = "get_history"
	cmdEntryContent = "get_entry_content"
)

var (
	// ErrTargetRequired reports a targeted request without an instance ID.
	// The coordinated client never falls back to an implicitly selected
	// instance.
	ErrTargetRequired = errors.New("coordinated client: instance id required")
	// ErrTooManyPending reports that coord.MaxPending requests are already in
	// flight. The request was not sent.
	ErrTooManyPending = errors.New("coordinated client: too many pending requests")
	// ErrOutcomeUnknown reports that a request was sent but no definite reply
	// arrived. The coordinator may or may not have acted on it; requests are
	// never retried automatically. See
	// OutcomeUnknownError for the request's identity.
	ErrOutcomeUnknown = errors.New("coordinated client: request outcome unknown")
	// ErrSlowEventConsumer reports that Events was not drained quickly enough.
	// The client disconnects rather than dropping events.
	ErrSlowEventConsumer = errors.New("coordinated client: event consumer too slow")
	// ErrClientClosed reports use of a client after Close.
	ErrClientClosed = errors.New("coordinated client: closed")
	// ErrInvalidClientID reports an unusable stable client ID, or a
	// coordinator that bound the connection to a different one.
	ErrInvalidClientID = errors.New("coordinated client: invalid client id")
	// ErrInvalidRequestID reports a caller-supplied request ID that is not
	// a canonical UUID of the supported version for the operation. The
	// request was not sent.
	ErrInvalidRequestID = errors.New("coordinated client: invalid request id for operation")
	// ErrReconstructionBusy reports a second concurrent reconstruction of one
	// instance on the same client.
	ErrReconstructionBusy = errors.New("coordinated client: instance reconstruction already in progress")

	// ErrResyncRequired reports that a view cannot be continued from its
	// cursor. Discard the view and rebuild it with AttachSnapshot.
	ErrResyncRequired = errors.New("coordinated client: resync required")
	// ErrStaleCursor reports an event from another worker epoch.
	ErrStaleCursor = errors.New("coordinated client: event cursor stale")
	// ErrEventGap reports an event that skips past the next expected offset.
	ErrEventGap = errors.New("coordinated client: event gap")
	// ErrEventOmitted reports a placeholder for an event too large to deliver.
	ErrEventOmitted = errors.New("coordinated client: worker omitted event")
	// ErrEventTarget reports an event for an instance other than the cursor's.
	ErrEventTarget = errors.New("coordinated client: event for another instance")
	// ErrReconstructionOverflow reports staged live events or replay pages
	// exceeding the client's bounds. Nothing was silently dropped: the whole
	// reconstruction failed.
	ErrReconstructionOverflow = errors.New("coordinated client: reconstruction exceeded bounds")
)

// OutcomeUnknownError identifies a request whose outcome is unknown: the
// client gave up waiting, the connection ended, or the coordinator lost the
// worker after routing it (coord.CodeOutcomeUnknown). The client never
// resends it. Reconcile by inspecting state before repeating a mutation.
type OutcomeUnknownError struct {
	// Op is the coordinated frame type, such as coord.TypeCommand.
	Op         string
	InstanceID string
	// RequestID is the mutation's correlation ID; empty for reads.
	RequestID string
	// Err is the cause: a context error, the disconnect reason, or the
	// coordinator's *coord.Error.
	Err error
}

func (e *OutcomeUnknownError) Error() string {
	msg := e.Op
	if e.InstanceID != "" {
		msg += " " + e.InstanceID
	}
	if e.RequestID != "" {
		msg += " request " + e.RequestID
	}
	return fmt.Sprintf("%s: %v: %v", msg, ErrOutcomeUnknown, e.Err)
}

// Unwrap matches both ErrOutcomeUnknown and the cause.
func (e *OutcomeUnknownError) Unwrap() []error {
	return []error{ErrOutcomeUnknown, e.Err}
}

// ResyncError reports why an instance's event stream cannot continue from
// Cursor. It matches ErrResyncRequired and its cause: ErrStaleCursor,
// ErrEventGap, ErrEventTarget, ErrReconstructionOverflow, or the worker's
// *coord.Error with coord.CodeResyncRequired.
type ResyncError struct {
	InstanceID string
	// Cursor is the last position applied.
	Cursor coord.Position
	// Got is the offending event position, when there is one.
	Got *coord.Position
	Err error
}

func (e *ResyncError) Error() string {
	msg := fmt.Sprintf("%v: %s at %s/%d", ErrResyncRequired, e.InstanceID, e.Cursor.Epoch, e.Cursor.Offset)
	if e.Got != nil {
		msg += fmt.Sprintf(", got %s %s/%d", e.Got.InstanceID, e.Got.Epoch, e.Got.Offset)
	}
	return fmt.Sprintf("%s: %v", msg, e.Err)
}

// Unwrap matches both ErrResyncRequired and the cause.
func (e *ResyncError) Unwrap() []error {
	return []error{ErrResyncRequired, e.Err}
}

// CoordinatedOption configures NewCoordinatedClient.
type CoordinatedOption func(*coordinatedOptions)

type coordinatedOptions struct {
	clientID string
	stable   bool
}

// WithClientID announces id instead of a freshly generated client ID. Reuse
// it across reconnects so the coordinator binds each authenticated
// connection to the same client identity. It identifies the client and
// grants no authority. The handshake fails with ErrInvalidClientID if id is
// empty or too long, or if the coordinator assigns a different identity.
func WithClientID(id string) CoordinatedOption {
	return func(o *coordinatedOptions) {
		o.clientID, o.stable = id, true
	}
}

// NewRequestID returns a random request ID for a mutation. Persist it with
// the intent before sending so an unknown outcome can be matched later.
func NewRequestID() string {
	return uuid.NewString()
}

// NewLaunchRequestID returns a UUIDv7 for a start intent. Persist it with the
// intent before sending so a lost reply can be reconciled without a new launch.
func NewLaunchRequestID() string {
	return uuid.Must(uuid.NewV7()).String()
}

// CoordinatedClient talks to a local coordinator that owns many tau
// instances. Every instance-scoped request names its target explicitly, and
// attaching or detaching only changes event subscriptions; it never stops an
// instance.
type CoordinatedClient struct {
	link     *coord.Link
	clientID string
	welcome  coord.Frame
	welcomed time.Time
	events   chan coord.Frame
	done     chan struct{}

	closeOnce sync.Once
	closed    chan struct{}

	mu      sync.Mutex
	err     error
	pending map[string]chan coord.Frame
	// commands holds running commands by request ID. They share the
	// coord.MaxPending budget with pending.
	commands map[string]*commandStream
	stages   map[string]*liveStage
}

// NewCoordinatedClient connects to the coordinator socket at path and
// completes the handshake, under a freshly generated client ID unless
// WithClientID supplies a stable one.
func NewCoordinatedClient(ctx context.Context, path string, opts ...CoordinatedOption) (*CoordinatedClient, error) {
	return dialCoordinated(ctx, path, coordinatedEventBuffer, opts...)
}

func dialCoordinated(ctx context.Context, path string, eventBuffer int, opts ...CoordinatedOption) (*CoordinatedClient, error) {
	var o coordinatedOptions
	for _, opt := range opts {
		opt(&o)
	}
	clientID := uuid.NewString()
	if o.stable {
		if o.clientID == "" || len(o.clientID) > maxClientIDBytes {
			return nil, ErrInvalidClientID
		}
		clientID = o.clientID
	}
	link, welcome, err := coord.Dial(ctx, path, coord.Frame{
		Type:       coord.TypeHello,
		Version:    coord.Version,
		Role:       coord.RoleClient,
		ClientID:   clientID,
		Operations: []string{coord.OperationInstancePrompts, coord.OperationInstanceNames, coord.OperationInstanceBuild, coord.OperationInstanceReplacement, coord.OperationInstanceRename, coord.OperationInstanceNodes, coord.OperationNodeStart},
	})
	if err != nil {
		return nil, err
	}
	if o.stable && welcome.ClientID != clientID {
		err := fmt.Errorf("%w: coordinator assigned %q", ErrInvalidClientID, welcome.ClientID)
		if closeErr := link.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}
	return newCoordinatedClient(link, welcome, clientID, eventBuffer), nil
}

// NewCoordinatedWebSocketClient connects to the authenticated bridge's /rpc
// endpoint. Use ws on loopback through an SSH forward, or wss with a trusted
// TLS certificate. The bridge assigns a new client identity on each dial.
func NewCoordinatedWebSocketClient(ctx context.Context, endpoint, token string) (_ *CoordinatedClient, err error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path != "/rpc" || u.Hostname() == "" {
		return nil, errors.New("expected a WebSocket /rpc endpoint without credentials, query or fragment")
	}
	if u.Scheme == "ws" {
		host := u.Hostname()
		ip, err := netip.ParseAddr(host)
		if !strings.EqualFold(host, "localhost") && (err != nil || !ip.IsLoopback()) {
			return nil, errors.New("plaintext WebSocket requires a loopback endpoint; use an SSH forward or wss")
		}
	} else if u.Scheme != "wss" {
		return nil, errors.New("expected a ws or wss endpoint")
	}
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("a valid WebSocket bearer token is required")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dialer := websocket.Dialer{Subprotocols: []string{"tau.coord.v1"}}
	ws, response, err := dialer.DialContext(ctx, u.String(), http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		if response != nil {
			return nil, errors.Join(fmt.Errorf("WebSocket upgrade failed (HTTP %d): %w", response.StatusCode, err), response.Body.Close())
		}
		return nil, fmt.Errorf("dial coordinated WebSocket: %w", err)
	}
	link := coord.NewWebSocketLink(ws)
	defer func() {
		if err != nil {
			err = errors.Join(err, link.Close())
		}
	}()
	if ws.Subprotocol() != "tau.coord.v1" {
		return nil, fmt.Errorf("%w: missing coordinated WebSocket subprotocol", coord.ErrInvalidFrame)
	}
	stop := context.AfterFunc(ctx, func() {
		if err := ws.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return // Read reports the connection failure.
		}
	})
	defer stop()
	welcome, err := link.Read()
	if !stop() {
		return nil, fmt.Errorf("read WebSocket welcome: %w", ctx.Err())
	}
	if err != nil {
		return nil, fmt.Errorf("read WebSocket welcome: %w", err)
	}
	if welcome.Type != coord.TypeWelcome || welcome.Version != coord.Version || welcome.Role != coord.RoleClient || welcome.ClientID == "" {
		return nil, fmt.Errorf("%w: unexpected WebSocket welcome", coord.ErrInvalidFrame)
	}
	return newCoordinatedClient(link, welcome, welcome.ClientID, coordinatedEventBuffer), nil
}

func newCoordinatedClient(link *coord.Link, welcome coord.Frame, clientID string, eventBuffer int) *CoordinatedClient {
	c := &CoordinatedClient{
		link:     link,
		clientID: clientID,
		welcome:  welcome,
		welcomed: time.Now(),
		events:   make(chan coord.Frame, eventBuffer),
		done:     make(chan struct{}),
		closed:   make(chan struct{}),
		pending:  make(map[string]chan coord.Frame),
		commands: make(map[string]*commandStream),
		stages:   make(map[string]*liveStage),
	}
	go c.readLoop()
	return c
}

// ClientID returns the identity announced by a local client or assigned by the bridge.
func (c *CoordinatedClient) ClientID() string {
	return c.clientID
}

// Welcome returns the coordinator's handshake reply, including its
// generation and the client ID it assigned.
func (c *CoordinatedClient) Welcome() coord.Frame {
	return c.welcome
}

// Generation identifies this connection's registry baseline. After reconnect,
// call WatchInstances again and replace all previous registry summaries.
func (c *CoordinatedClient) Generation() string { return c.welcome.Generation }

// CoordinatorPID is the process ID reported by the coordinator, or zero.
func (c *CoordinatedClient) CoordinatorPID() int { return c.welcome.PID }

// Events returns chat frames (TypeEvent) for attached instances and summary
// frames (TypeInstanceUpdate) when watching. Both identify the instance and
// session. Event holds a raw Tau RPC event; Instance holds updated metadata.
// Error reports an omitted event or a lost worker link. Drain the channel to
// stay connected. When it closes, Err reports why.
//
// While AttachSnapshot or Resume rebuilds an instance's view, that
// instance's chat frames are withheld here and returned in the Handoff
// instead; frames for other instances keep flowing.
func (c *CoordinatedClient) Events() <-chan coord.Frame {
	return c.events
}

// Done is closed once the connection has ended and Events is closed.
func (c *CoordinatedClient) Done() <-chan struct{} {
	return c.done
}

// Err reports why the client disconnected, or nil while it is connected.
func (c *CoordinatedClient) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// SessionDirectory returns the daemon's saved-session storage for cwd.
// The lookup is only available on the local daemon socket.
func (c *CoordinatedClient) SessionDirectory(ctx context.Context, cwd string) (string, error) {
	if !slices.Contains(c.welcome.Operations, coord.TypeSessionDirectory) {
		return "", errors.New("this connection does not support looking up saved sessions")
	}
	reply, err := c.request(ctx, coord.Frame{Type: coord.TypeSessionDirectory, CWD: cwd})
	return reply.CWD, err
}

// CanLocateSession reports whether the coordinator resolves sessions by ID.
func (c *CoordinatedClient) CanLocateSession() bool {
	return slices.Contains(c.welcome.Operations, coord.TypeLocateSession)
}

// CanListNodes reports whether the coordinator reports node status.
func (c *CoordinatedClient) CanListNodes() bool {
	return slices.Contains(c.welcome.Operations, coord.TypeListNodes)
}

// ShowsNodeInstances reports whether the coordinator lists and routes to
// instances on other nodes.
func (c *CoordinatedClient) ShowsNodeInstances() bool {
	return slices.Contains(c.welcome.Operations, coord.OperationInstanceNodes)
}

// CanListSessions reports whether the coordinator lists saved sessions.
func (c *CoordinatedClient) CanListSessions() bool {
	return slices.Contains(c.welcome.Operations, coord.TypeListSessions)
}

// ListSessions lists the sessions saved for the project at cwd on node, or
// on the coordinator's own machine when node is empty.
func (c *CoordinatedClient) ListSessions(ctx context.Context, node, cwd string) ([]coord.SessionSummary, error) {
	if !c.CanListSessions() {
		return nil, errors.New("this connection does not support listing saved sessions")
	}
	if node != "" && !c.ShowsNodeInstances() {
		return nil, errors.New("this connection does not support listing saved sessions on other nodes")
	}
	// The coordinator drops the whole connection over a malformed frame, so
	// bad input is refused here.
	switch {
	case len(node) > maxFrameIDBytes:
		return nil, fmt.Errorf("list sessions: %w: node name exceeds %d bytes", coord.ErrInvalidFrame, maxFrameIDBytes)
	case len(cwd) > maxFrameTextBytes:
		return nil, fmt.Errorf("list sessions: %w: directory exceeds %d bytes", coord.ErrInvalidFrame, maxFrameTextBytes)
	case !filepath.IsAbs(cwd):
		return nil, fmt.Errorf("list sessions: directory %.80q must be absolute", cwd)
	}
	reply, err := c.request(ctx, coord.Frame{Type: coord.TypeListSessions, Node: node, CWD: cwd})
	if err != nil {
		return nil, err
	}
	return reply.Sessions, nil
}

// CanListAllSessions reports whether the coordinator lists the saved
// sessions of every node at once and continues a saved session of another
// machine (it advertised node_sessions).
func (c *CoordinatedClient) CanListAllSessions() bool {
	return slices.Contains(c.welcome.Operations, coord.OperationNodeSessions)
}

// AllSessions is the saved sessions of a project on every machine.
type AllSessions struct {
	// Sessions is newest first, each with Node set to coord.LocalNodeName or
	// the node it is saved on.
	Sessions []coord.SessionSummary
	// Sources reports each machine asked, coord.LocalNodeName first, with
	// an error for one that contributed no sessions.
	Sources []coord.SessionSource
}

// ListAllSessions lists the sessions saved for the project at cwd, a
// directory on the coordinator's machine, there and on every node.
func (c *CoordinatedClient) ListAllSessions(ctx context.Context, cwd string) (AllSessions, error) {
	if !c.CanListAllSessions() {
		return AllSessions{}, errors.New("this coordinator can't list the saved sessions of other nodes; update the daemon")
	}
	switch {
	case len(cwd) > maxFrameTextBytes:
		return AllSessions{}, fmt.Errorf("list sessions: %w: directory exceeds %d bytes", coord.ErrInvalidFrame, maxFrameTextBytes)
	case !filepath.IsAbs(cwd):
		return AllSessions{}, fmt.Errorf("list sessions: directory %.80q must be absolute", cwd)
	}
	reply, err := c.request(ctx, coord.Frame{Type: coord.TypeListSessions, CWD: cwd, AllNodes: true})
	if err != nil {
		return AllSessions{}, err
	}
	return AllSessions{Sessions: reply.Sessions, Sources: reply.SessionSources}, nil
}

// LocateSession asks the coordinator which project owns a session ID or
// unique prefix. hint is the client's directory and may be empty.
func (c *CoordinatedClient) LocateSession(ctx context.Context, ref, hint string) (id, project string, err error) {
	if !c.CanLocateSession() {
		return "", "", errors.New("this connection does not support locating sessions")
	}
	reply, err := c.request(ctx, coord.Frame{Type: coord.TypeLocateSession, SessionID: ref, CWD: hint})
	if err != nil {
		return "", "", err
	}
	if reply.SessionID == "" || !filepath.IsAbs(reply.CWD) {
		return "", "", fmt.Errorf("locate session: %w: incomplete reply", coord.ErrInvalidFrame)
	}
	return reply.SessionID, reply.CWD, nil
}

// ListInstances returns the coordinator registry, including any retained
// disconnected or exited workers. Check LinkState before attaching.
func (c *CoordinatedClient) ListInstances(ctx context.Context) ([]coord.Instance, error) {
	reply, err := c.request(ctx, coord.Frame{Type: coord.TypeListInstances})
	if err != nil {
		return nil, err
	}
	return reply.Instances, nil
}

// ListNodes returns the coordinator's own node, marked Local, then each
// configured node with its link state.
func (c *CoordinatedClient) ListNodes(ctx context.Context) ([]coord.Node, error) {
	if !c.CanListNodes() {
		return nil, errors.New("this connection does not support listing nodes")
	}
	reply, err := c.request(ctx, coord.Frame{Type: coord.TypeListNodes})
	if err != nil {
		return nil, err
	}
	return reply.Nodes, nil
}

// CanSyncProjects reports whether the coordinator syncs projects with nodes.
func (c *CoordinatedClient) CanSyncProjects() bool {
	return slices.Contains(c.welcome.Operations, coord.TypeSyncProject)
}

// SyncProject makes dir on node equal to the project directory dir. A sync
// can take minutes; only ctx bounds the wait.
func (c *CoordinatedClient) SyncProject(ctx context.Context, node, dir string) (coord.SyncReport, error) {
	return c.syncProject(ctx, coord.Frame{Action: coord.SyncPush, Node: node, CWD: dir})
}

// FetchProject brings one of node's captured snapshots of dir back as a ref.
// capture names the snapshot; empty asks for the newest. Only ctx bounds the
// wait.
func (c *CoordinatedClient) FetchProject(ctx context.Context, node, dir, capture string) (coord.SyncReport, error) {
	// The coordinator drops the whole connection over a malformed frame, so
	// a bad name is refused here instead.
	if !coord.ValidCapture(capture) {
		return coord.SyncReport{}, fmt.Errorf("fetch project: %w: capture %.80q must be at most 64 letters, digits or hyphens", coord.ErrInvalidFrame, capture)
	}
	return c.syncProject(ctx, coord.Frame{Action: coord.SyncFetch, Node: node, CWD: dir, Capture: capture})
}

func (c *CoordinatedClient) syncProject(ctx context.Context, req coord.Frame) (coord.SyncReport, error) {
	if !c.CanSyncProjects() {
		return coord.SyncReport{}, errors.New("this connection does not support syncing projects")
	}
	req.Type = coord.TypeSyncProject
	reply, err := c.request(ctx, req)
	if err != nil {
		return coord.SyncReport{}, err
	}
	if reply.Sync == nil {
		return coord.SyncReport{}, fmt.Errorf("sync project: %w: reply missing report", coord.ErrInvalidFrame)
	}
	return *reply.Sync, nil
}

// CommandRequest describes a command to run on a node.
type CommandRequest struct {
	// Node names a configured node.
	Node string
	// Directory is the project directory: a clean absolute path.
	Directory string
	// Command is a shell command line.
	Command string
	// Timeout ends the command after this long. Zero means no timeout.
	Timeout time.Duration
	// Results names files, relative to Directory, to send back when the
	// command ends.
	Results []string
	// NoSync runs against what the node already has.
	NoSync bool
	// Merge sends standard error with standard output, in the order the
	// command wrote them.
	Merge bool
	// Unsafe runs the command outside the node's sandbox. It needs a
	// coordinator that offers it (CanStartUnsafeOnNodes).
	Unsafe bool
}

// CommandHandler receives a running command's progress. Its functions are
// called one at a time, in order, and the next update isn't requested until
// they return. Nil functions are skipped.
type CommandHandler struct {
	Stage  func(stage string, ahead int)
	Stdout func(data []byte)
	Stderr func(data []byte)
	// File receives the next chunk of a result file. Only paths named in
	// CommandRequest.Results reach it; chunks for any other path are
	// acknowledged and dropped. An error ends the command.
	File func(path string, data []byte) error
}

func (h CommandHandler) deliver(u *coord.CommandUpdate) error {
	if u == nil {
		return nil
	}
	if u.Stage != "" && h.Stage != nil {
		h.Stage(u.Stage, u.Ahead)
	}
	if len(u.Stdout) > 0 && h.Stdout != nil {
		h.Stdout(u.Stdout)
	}
	if len(u.Stderr) > 0 && h.Stderr != nil {
		h.Stderr(u.Stderr)
	}
	if u.File != "" && h.File != nil {
		if err := h.File(u.File, u.Data); err != nil {
			return fmt.Errorf("run command: result file %q: %w", u.File, err)
		}
	}
	return nil
}

// CommandSyncedError is a command that failed or was refused after the
// coordinator pushed the project to the node. Sync reports that push.
type CommandSyncedError struct {
	Err  error
	Sync coord.SyncReport
}

func (e *CommandSyncedError) Error() string { return e.Err.Error() }
func (e *CommandSyncedError) Unwrap() error { return e.Err }

// commandStream carries one running command's updates and response from the
// read loop, in arrival order.
type commandStream struct {
	frames chan coord.Frame
	// overrun is closed when the coordinator sent more than frames holds.
	overrun chan struct{}
}

// CanRunCommands reports whether the coordinator runs commands on nodes.
func (c *CoordinatedClient) CanRunCommands() bool {
	return slices.Contains(c.welcome.Operations, coord.TypeRunCommand)
}

// RunCommand runs req.Command on req.Node against the project directory and
// passes its progress to h. Each update is acknowledged only after h
// returns, so a slow handler slows the command down. A command that never
// started is reported as *coord.Error. When the coordinator had already
// pushed the project to the node, that error is wrapped in a
// *CommandSyncedError carrying the push's report, which may name node
// changes the push saved or dropped.
//
// When ctx ends or h.File fails, the command is cancelled and RunCommand
// keeps delivering updates until the coordinator answers, for at most ten
// seconds. After ctx ends, the answer is returned with a nil error; after
// h.File fails, with that error. Without an answer, or when the connection
// closes first, it returns an *OutcomeUnknownError.
func (c *CoordinatedClient) RunCommand(ctx context.Context, req CommandRequest, h CommandHandler) (coord.CommandOutcome, error) {
	f, err := c.runCommandFrame(req)
	if err != nil {
		return coord.CommandOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return coord.CommandOutcome{}, err
	}
	s, err := c.startCommand(f)
	if err != nil {
		return coord.CommandOutcome{}, err
	}
	defer c.endCommand(f.ID)
	r := &commandRun{c: c, sent: f, stream: s, h: h}
	return r.follow(ctx)
}

// runCommandFrame builds the run_command request. The coordinator drops the
// whole connection over a malformed frame, so bad input is refused here.
func (c *CoordinatedClient) runCommandFrame(req CommandRequest) (coord.Frame, error) {
	if !c.CanRunCommands() {
		return coord.Frame{}, errors.New("this connection does not support running commands on nodes")
	}
	if req.Unsafe && !c.CanStartUnsafeOnNodes() {
		return coord.Frame{}, errors.New("this coordinator doesn't run commands outside the sandbox on nodes: it or its Tau is too old; update the daemon")
	}
	invalid := func(problem string) (coord.Frame, error) {
		return coord.Frame{}, fmt.Errorf("run command: %w: %s", coord.ErrInvalidFrame, problem)
	}
	switch {
	case req.Node == "":
		return invalid("node required")
	case len(req.Node) > maxFrameIDBytes:
		return invalid(fmt.Sprintf("node name exceeds %d bytes", maxFrameIDBytes))
	case !filepath.IsAbs(req.Directory) || filepath.Clean(req.Directory) != req.Directory:
		return invalid(fmt.Sprintf("directory %.80q must be a clean absolute path", req.Directory))
	case len(req.Directory) > maxFrameTextBytes:
		return invalid(fmt.Sprintf("directory exceeds %d bytes", maxFrameTextBytes))
	case strings.TrimSpace(req.Command) == "":
		return invalid("command required")
	case len(req.Command) > coord.MaxCommandBytes:
		return invalid(fmt.Sprintf("command exceeds %d bytes", coord.MaxCommandBytes))
	case len(req.Results) > coord.MaxCommandResults:
		return invalid(fmt.Sprintf("more than %d result files", coord.MaxCommandResults))
	case req.Timeout < 0:
		return invalid(fmt.Sprintf("negative timeout %s", req.Timeout))
	}
	for _, path := range req.Results {
		if !coord.ValidResultPath(path) {
			return invalid(fmt.Sprintf("result path %.80q must be a clean relative path outside .git", path))
		}
	}
	// Rounded up so a sub-millisecond timeout isn't sent as none.
	timeout := int64(req.Timeout / time.Millisecond)
	if req.Timeout%time.Millisecond != 0 {
		timeout++
	}
	return coord.Frame{
		Type: coord.TypeRunCommand,
		ID:   uuid.NewString(),
		Node: req.Node,
		CWD:  req.Directory,
		Run:  &coord.CommandRun{Command: req.Command, TimeoutMS: timeout, Results: req.Results, NoSync: req.NoSync, Merge: req.Merge, Unsafe: req.Unsafe},
	}, nil
}

// startCommand registers a stream for f and sends it, under one lock so no
// update can arrive for an unregistered ID.
func (c *CoordinatedClient) startCommand(f coord.Frame) (*commandStream, error) {
	s := &commandStream{frames: make(chan coord.Frame, 2*coord.CommandWindow), overrun: make(chan struct{})}
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	if len(c.pending)+len(c.commands) >= coord.MaxPending {
		c.mu.Unlock()
		return nil, ErrTooManyPending
	}
	if err := c.link.Send(f); err != nil {
		c.mu.Unlock()
		err = fmt.Errorf("send %s: %w", f.Type, err)
		if !errors.Is(err, coord.ErrFrameTooLarge) {
			c.fail(err)
		}
		return nil, err
	}
	c.commands[f.ID] = s
	c.mu.Unlock()
	return s, nil
}

func (c *CoordinatedClient) endCommand(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.commands, id)
}

// routeCommandLocked hands f to its command without blocking. A full stream
// means the coordinator ignored the window, which fails that command alone.
// Frames for unknown commands are dropped, since the command may have just
// ended. c.mu must be held.
func (c *CoordinatedClient) routeCommandLocked(f coord.Frame) {
	s, ok := c.commands[f.ID]
	if !ok {
		return
	}
	select {
	case s.frames <- f:
		if f.Type == coord.TypeResponse {
			delete(c.commands, f.ID)
		}
	default:
		delete(c.commands, f.ID)
		close(s.overrun)
	}
}

// sendFrame sends a frame that gets no reply. A failure ends the connection.
func (c *CoordinatedClient) sendFrame(f coord.Frame) error {
	if err := c.link.Send(f); err != nil {
		err = fmt.Errorf("send %s: %w", f.Type, err)
		c.fail(err)
		return err
	}
	return nil
}

// commandRun follows one running command for RunCommand.
type commandRun struct {
	c      *CoordinatedClient
	sent   coord.Frame
	stream *commandStream
	h      CommandHandler
	// failed is h.File's error. Once it is set, file chunks are acknowledged
	// without being delivered.
	failed error
	// timer bounds the wait for an answer once the command was cancelled.
	timer *time.Timer
}

func (r *commandRun) follow(ctx context.Context) (coord.CommandOutcome, error) {
	defer func() {
		if r.timer != nil {
			r.timer.Stop()
		}
	}()
	done := ctx.Done()
	for {
		// An overrun stream fails the command before anything else is handled.
		select {
		case <-r.stream.overrun:
			return r.overrun()
		default:
		}
		select {
		case f := <-r.stream.frames:
			if f.Type == coord.TypeResponse {
				return r.result(f)
			}
			if err := r.handle(f); err != nil {
				return coord.CommandOutcome{}, outcomeUnknown(r.sent, errors.Join(r.failed, err))
			}
		case <-r.stream.overrun:
		case <-r.c.closed:
			return r.drain()
		case <-done:
			done = nil
			if err := r.cancel(); err != nil {
				return coord.CommandOutcome{}, outcomeUnknown(r.sent, errors.Join(ctx.Err(), err))
			}
		case <-r.expired():
			cause := r.failed
			if cause == nil {
				cause = ctx.Err()
			}
			return coord.CommandOutcome{}, outcomeUnknown(r.sent, cause)
		}
	}
}

// handle delivers one update, then acknowledges it.
func (r *commandRun) handle(f coord.Frame) error {
	r.deliver(f)
	if r.failed != nil {
		if err := r.cancel(); err != nil {
			return err
		}
	}
	return r.c.sendFrame(coord.Frame{Type: coord.TypeCommandAck, ID: r.sent.ID, Acked: 1})
}

// deliver passes f's update to the handler. A file chunk for a path the
// request didn't name is dropped, so h.File only ever sees requested paths.
func (r *commandRun) deliver(f coord.Frame) {
	u := f.Update
	if u != nil && u.File != "" && !slices.Contains(r.sent.Run.Results, u.File) {
		kept := *u
		kept.File, kept.Data = "", nil
		u = &kept
	}
	if err := r.h.deliver(u); err != nil {
		r.failed = err
		r.h.File = nil
	}
}

// cancel asks the coordinator once to stop the command and starts the wait
// for its answer.
func (r *commandRun) cancel() error {
	if r.timer != nil {
		return nil
	}
	r.timer = time.NewTimer(commandCancelWait)
	return r.c.sendFrame(coord.Frame{Type: coord.TypeCancelCommand, ID: r.sent.ID})
}

func (r *commandRun) expired() <-chan time.Time {
	if r.timer == nil {
		return nil
	}
	return r.timer.C
}

func (r *commandRun) overrun() (coord.CommandOutcome, error) {
	err := fmt.Errorf("run command: %w: coordinator sent more than %d unacknowledged updates", coord.ErrInvalidFrame, 2*coord.CommandWindow)
	cancelErr := r.cancel()
	return coord.CommandOutcome{}, errors.Join(err, r.failed, cancelErr)
}

// drain delivers what arrived before the connection closed.
func (r *commandRun) drain() (coord.CommandOutcome, error) {
	for {
		select {
		case f := <-r.stream.frames:
			if f.Type == coord.TypeResponse {
				return r.result(f)
			}
			r.deliver(f)
		default:
			return coord.CommandOutcome{}, outcomeUnknown(r.sent, errors.Join(r.c.Err(), r.failed))
		}
	}
}

func (r *commandRun) result(f coord.Frame) (coord.CommandOutcome, error) {
	if _, err := replyResult(r.sent, f); err != nil {
		if f.Sync != nil {
			err = &CommandSyncedError{Err: err, Sync: *f.Sync}
		}
		if r.failed != nil {
			return coord.CommandOutcome{}, errors.Join(r.failed, err)
		}
		return coord.CommandOutcome{}, err
	}
	if f.Outcome == nil {
		return coord.CommandOutcome{}, errors.Join(fmt.Errorf("run command: %w: reply missing outcome", coord.ErrInvalidFrame), r.failed)
	}
	return *f.Outcome, r.failed
}

// WatchInstances subscribes to status and attention without subscribing to
// chat. The initial list is a full baseline for Generation(); replace any
// older registry view with it before applying subsequent summary frames.
func (c *CoordinatedClient) WatchInstances(ctx context.Context) ([]coord.Instance, error) {
	reply, err := c.request(ctx, coord.Frame{Type: coord.TypeWatchInstances})
	if err != nil {
		return nil, err
	}
	return reply.Instances, nil
}

// UnwatchInstances ends summary updates without changing chat subscriptions.
func (c *CoordinatedClient) UnwatchInstances(ctx context.Context) error {
	_, err := c.request(ctx, coord.Frame{Type: coord.TypeUnwatchInstances})
	return err
}

// StartOption configures an instance launch.
type StartOption func(*startOptions)

type startOptions struct {
	frameType string
}

// Unsafe starts the instance outside the sandbox. The coordinator only
// accepts it from clients, which sandboxed agents can't reach.
func Unsafe() StartOption {
	return func(o *startOptions) { o.frameType = coord.TypeStartUnsafeInstance }
}

// StartInstance asks the coordinator to launch an instance rooted at cwd,
// which must be absolute, and waits for it to register. It sends a fresh
// request ID; see StartInstanceWithRequestID.
func (c *CoordinatedClient) StartInstance(ctx context.Context, cwd string, opts ...StartOption) (*coord.Instance, error) {
	return c.StartInstanceWithRequestID(ctx, cwd, "", opts...)
}

// StartInstanceWithRequestID is StartInstance under the caller's UUIDv7
// request ID, which should come from c.NewStartRequestID; empty generates
// one. The started instance reports it as LaunchRequestID. A recoverable
// coordinator records the ID before spawning. Reusing it can return the
// matching live worker, regardless of cwd, but cannot launch a replacement
// for a recorded intent. An expired ID or a recorded ID with no live match
// reports *OutcomeUnknownError. Other mutations do not deduplicate.
func (c *CoordinatedClient) StartInstanceWithRequestID(ctx context.Context, cwd, requestID string, opts ...StartOption) (*coord.Instance, error) {
	return c.startInstance(ctx, cwd, "", "", requestID, opts)
}

// StartSavedSession returns the connected worker for the saved session in cwd,
// or launches one if it has no worker. If a worker is starting or reconnecting,
// it waits for the worker within ctx. It does not attach to the returned worker.
func (c *CoordinatedClient) StartSavedSession(ctx context.Context, cwd, sessionID string, opts ...StartOption) (*coord.Instance, error) {
	return c.StartNamedSavedSession(ctx, cwd, sessionID, "", opts...)
}

// StartNamedSavedSession is StartSavedSession for a worker labeled name. An
// already running worker keeps its own name.
func (c *CoordinatedClient) StartNamedSavedSession(ctx context.Context, cwd, sessionID, name string, opts ...StartOption) (*coord.Instance, error) {
	if sessionID == "" {
		return nil, errors.New("saved session ID required")
	}
	if !slices.Contains(c.welcome.Operations, coord.OperationSavedSessionLaunch) {
		return nil, errors.New("this connection does not support launching saved sessions")
	}
	for {
		inst, err := c.startInstance(ctx, cwd, sessionID, name, "", opts)
		retry, waitErr := retryAfterBusy(ctx, err)
		if waitErr != nil {
			return nil, waitErr
		}
		if !retry {
			return inst, err
		}
	}
}

// CheckResume reports why ResumeInstance would refuse target through this
// connection, without sending anything. Check it before stopping a worker to
// restart it, so a worker that can't come back isn't stopped.
func (c *CoordinatedClient) CheckResume(target coord.Instance) error {
	switch {
	case target.SessionID == "":
		return errors.New("the instance has no saved session to resume")
	case !slices.Contains(c.welcome.Operations, coord.OperationSavedSessionLaunch):
		return errors.New("this daemon can't resume saved sessions; restart it on the current Tau build")
	case target.Node != "":
		_, err := c.nodeStartFrame(nodeResume(target, ""))
		return err
	case !filepath.IsAbs(target.CWD):
		return errors.New("the instance has no absolute project directory to resume in")
	case target.Unsafe && !slices.Contains(c.welcome.Operations, coord.TypeStartUnsafeInstance):
		return errors.New("this daemon can't start instances without the sandbox")
	}
	return nil
}

// ResumeInstance starts target's saved session again where target ran: in
// its directory, on its node, under its name, and outside the sandbox when
// target ran there. A connected worker already running the session is
// returned instead. A node's trust_required is answered with coord.TrustNo:
// the session ran without the project's resources, and a resume never
// grants trust.
func (c *CoordinatedClient) ResumeInstance(ctx context.Context, target coord.Instance) (*coord.Instance, error) {
	if err := c.CheckResume(target); err != nil {
		return nil, err
	}
	if target.Node == "" {
		var opts []StartOption
		if target.Unsafe {
			opts = append(opts, Unsafe())
		}
		return c.StartNamedSavedSession(ctx, target.CWD, target.SessionID, target.Name, opts...)
	}
	start := nodeResume(target, c.NewStartRequestID())
	started, err := c.StartOnNode(ctx, start)
	if e, ok := errors.AsType[*coord.Error](err); ok && e.Code == coord.CodeTrustRequired {
		start.Trust = coord.TrustNo
		started, err = c.StartOnNode(ctx, start)
	}
	return started.Instance, err
}

func nodeResume(target coord.Instance, requestID string) NodeStart {
	return NodeStart{Node: target.Node, Directory: target.CWD, SessionID: target.SessionID, Name: target.Name, RequestID: requestID, Unsafe: target.Unsafe}
}

// retryAfterBusy waits before a saved session's start is sent again. Busy
// guarantees that the refused request didn't start a worker. Any other
// result, including an unknown outcome, reports false: a launch whose
// outcome is unknown is never retried.
func retryAfterBusy(ctx context.Context, err error) (bool, error) {
	if e, ok := errors.AsType[*coord.Error](err); !ok || e.Code != coord.CodeBusy || errors.Is(err, ErrOutcomeUnknown) {
		return false, nil
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, fmt.Errorf("waiting for saved session worker: %w", errors.Join(ctx.Err(), err))
	case <-timer.C:
		return true, nil
	}
}

func (c *CoordinatedClient) startInstance(ctx context.Context, cwd, sessionID, name, requestID string, opts []StartOption) (*coord.Instance, error) {
	o := startOptions{frameType: coord.TypeStartInstance}
	for _, opt := range opts {
		opt(&o)
	}
	if o.frameType == coord.TypeStartUnsafeInstance && !slices.Contains(c.welcome.Operations, o.frameType) {
		return nil, errors.New("this connection does not support unsafe instances")
	}
	if requestID == "" {
		requestID = c.NewStartRequestID()
	} else if !coord.ValidLaunchRequestID(requestID) {
		return nil, ErrInvalidRequestID
	}
	reply, err := c.request(ctx, coord.Frame{Type: o.frameType, CWD: cwd, SessionID: sessionID, Name: name, RequestID: requestID})
	if err != nil {
		return nil, err
	}
	if reply.Instance == nil {
		return nil, fmt.Errorf("start instance: %w: reply missing instance", coord.ErrInvalidFrame)
	}
	if sessionID != "" && reply.Instance.SessionID != sessionID {
		return nil, fmt.Errorf("start saved session: %w: reply names a different session", coord.ErrInvalidFrame)
	}
	return reply.Instance, nil
}

// NewStartRequestID makes a UUIDv7 launch ID from the coordinator clock
// advertised in Welcome. Persist it before sending if you may need to
// reconcile a lost reply.
func (c *CoordinatedClient) NewStartRequestID() string {
	ms := c.welcome.CoordinatorTimeUnixMS + time.Since(c.welcomed).Milliseconds()
	id := uuid.New()
	for i := 5; i >= 0; i-- {
		id[i] = byte(ms)
		ms >>= 8
	}
	id[6] = id[6]&0x0f | 0x70
	return id.String()
}

// NodeStart describes an instance to start on another node, or on this
// machine from a saved session of another node.
type NodeStart struct {
	// Node is the node's configured name. It may be empty with SessionNode,
	// to start on the coordinator's own machine.
	Node string
	// Directory is the project directory: on this machine when the start
	// syncs it first or sets SessionNode, on the node with NoSync or
	// SessionID.
	Directory string
	// SessionID resumes a saved session of the node. A resume never syncs,
	// unless SessionNode is set.
	SessionID string
	// SessionNode is where the saved session SessionID is:
	// coord.LocalNodeName or a configured node other than Node. The session
	// is copied to Node, the project synced there unless NoSync, and the
	// copy resumed. Send the same RequestID again after a trust_required
	// refusal with SessionID set to the copy and SessionNode empty.
	SessionNode string
	// Name labels the instance.
	Name string
	// RequestID is the launch ID, from NewStartRequestID; empty generates
	// one. Send the same ID again after an *OutcomeUnknownError or a
	// trust_required refusal: it never starts a second instance.
	RequestID string
	// NoSync starts in the node's directory as it is.
	NoSync bool
	// Trust answers a trust_required refusal: coord.TrustYes or
	// coord.TrustNo.
	Trust string
	// Unsafe starts the instance outside the node's sandbox. It needs a
	// coordinator that offers it (CanStartUnsafeOnNodes) and a Node.
	Unsafe bool
}

// NodeStarted is the outcome of StartOnNode.
type NodeStarted struct {
	Instance *coord.Instance
	// Sync reports the push that preceded the start. It is also set when
	// the start failed after the push.
	Sync *coord.SyncReport
	// Joined reports that a sync was asked for but nothing was pushed for
	// this request: an instance on the node already works in the directory,
	// or the request repeats a launch ID the node was already asked to start.
	Joined bool
	// Pull reports the copy a start with SessionNode resumed. It is also set
	// when the start failed after the copy.
	Pull *coord.SessionPull
}

// CanStartOnNodes reports whether the coordinator starts new instances on
// other nodes (it advertised start_on_node).
func (c *CoordinatedClient) CanStartOnNodes() bool {
	return slices.Contains(c.welcome.Operations, coord.OperationNodeStart)
}

// CanStartUnsafeOnNodes reports whether the coordinator relays starts
// outside the sandbox, control of such instances and commands outside the
// sandbox to the nodes that allow them (it advertised unsafe_on_node).
func (c *CoordinatedClient) CanStartUnsafeOnNodes() bool {
	return slices.Contains(c.welcome.Operations, coord.OperationNodeUnsafe)
}

// StartOnNode starts an instance on another node and waits for it to
// register there. Unless the start resumes a saved session or sets NoSync,
// the coordinator first syncs Directory to the node, which can take as long
// as a sync does. A *coord.Error with Code coord.CodeTrustRequired means the
// node needs a trust answer. With SessionNode set, the saved session is
// copied first, and Node may be empty to start on the coordinator's machine.
func (c *CoordinatedClient) StartOnNode(ctx context.Context, start NodeStart) (NodeStarted, error) {
	f, err := c.nodeStartFrame(start)
	if err != nil {
		return NodeStarted{}, err
	}
	for {
		started, err := c.startOnNode(ctx, f)
		// A start that copies would copy again.
		if start.SessionID == "" || start.SessionNode != "" {
			return started, err
		}
		retry, waitErr := retryAfterBusy(ctx, err)
		if waitErr != nil {
			return NodeStarted{}, waitErr
		}
		if !retry {
			return started, err
		}
	}
}

// nodeStartFrame builds the start_instance or start_unsafe_instance request
// for StartOnNode. An older
// coordinator would ignore the fields it doesn't know and start something
// else, and a malformed frame costs the whole connection, so both are
// refused here.
func (c *CoordinatedClient) nodeStartFrame(start NodeStart) (coord.Frame, error) {
	switch {
	case !c.ShowsNodeInstances():
		return coord.Frame{}, errors.New("this connection does not support instances on other nodes; start the instance on this machine instead")
	case start.Unsafe && !c.CanStartUnsafeOnNodes():
		return coord.Frame{}, errors.New("this coordinator doesn't start instances outside the sandbox on other nodes: it or its Tau is too old; update the daemon")
	case start.SessionNode != "":
		if err := c.checkSessionNode(start); err != nil {
			return coord.Frame{}, err
		}
	case (start.SessionID == "" || start.NoSync || start.Trust != "") && !c.CanStartOnNodes():
		return coord.Frame{}, errors.New("this coordinator can only resume saved sessions on other nodes; update the daemon")
	case start.Node == "":
		return coord.Frame{}, errors.New("start on node: node name required; name one of the configured nodes")
	}
	switch {
	case len(start.Node) > maxFrameIDBytes:
		return coord.Frame{}, fmt.Errorf("start on node: %w: node name exceeds %d bytes", coord.ErrInvalidFrame, maxFrameIDBytes)
	case start.Trust != "" && start.Trust != coord.TrustYes && start.Trust != coord.TrustNo:
		return coord.Frame{}, fmt.Errorf("start on node: trust %.20q must be empty, %q or %q", start.Trust, coord.TrustYes, coord.TrustNo)
	}
	requestID := start.RequestID
	if requestID == "" {
		requestID = c.NewStartRequestID()
	} else if !coord.ValidLaunchRequestID(requestID) {
		return coord.Frame{}, ErrInvalidRequestID
	}
	frameType := coord.TypeStartInstance
	if start.Unsafe {
		frameType = coord.TypeStartUnsafeInstance
	}
	return coord.Frame{
		Type:        frameType,
		Node:        start.Node,
		CWD:         start.Directory,
		SessionID:   start.SessionID,
		SessionNode: start.SessionNode,
		Name:        start.Name,
		RequestID:   requestID,
		NoSync:      start.NoSync,
		Trust:       start.Trust,
	}, nil
}

// checkSessionNode refuses a start from a saved session of another machine
// that the coordinator can't serve or would refuse.
func (c *CoordinatedClient) checkSessionNode(start NodeStart) error {
	target := start.Node
	if target == "" {
		target = coord.LocalNodeName
	}
	switch {
	case !c.CanListAllSessions():
		return errors.New("this coordinator can't continue a saved session of another machine; update the daemon")
	case start.SessionID == "":
		return errors.New("start from another node: saved session ID required")
	case len(start.SessionNode) > maxFrameIDBytes:
		return fmt.Errorf("start from another node: %w: node name exceeds %d bytes", coord.ErrInvalidFrame, maxFrameIDBytes)
	case start.SessionNode == target:
		return fmt.Errorf("start from another node: the saved session is already on %.64s; resume it without SessionNode", target)
	case start.Node == "" && (start.NoSync || start.Trust != "" || start.Unsafe):
		return errors.New("start from another node: NoSync, Trust and Unsafe are only for a start on another node")
	}
	return nil
}

// startOnNode sends one attempt of a start on a node. The sync report is
// returned with any error the coordinator answered with.
func (c *CoordinatedClient) startOnNode(ctx context.Context, f coord.Frame) (NodeStarted, error) {
	reply, err := c.exchange(ctx, f)
	started := NodeStarted{Sync: reply.Sync, Pull: reply.Pull}
	if err != nil {
		return started, err
	}
	if reply.Instance == nil {
		return started, fmt.Errorf("start on node: %w: reply missing instance", coord.ErrInvalidFrame)
	}
	session := f.SessionID
	if f.SessionNode != "" {
		if reply.Pull == nil {
			return started, fmt.Errorf("start from another node: %w: reply missing the copy", coord.ErrInvalidFrame)
		}
		session = reply.Pull.Copy
	}
	if session != "" && reply.Instance.SessionID != session {
		return started, fmt.Errorf("start saved session: %w: reply names a different session", coord.ErrInvalidFrame)
	}
	started.Instance = reply.Instance
	syncs := f.SessionID == "" || (f.SessionNode != "" && f.Node != "")
	started.Joined = syncs && !f.NoSync && reply.Sync == nil
	return started, nil
}

// Attach subscribes to events from instanceID.
func (c *CoordinatedClient) Attach(ctx context.Context, instanceID string) error {
	_, err := c.attach(ctx, instanceID)
	return err
}

// attach is Attach returning the summary the coordinator sent with its
// reply, or nil when it sent none.
func (c *CoordinatedClient) attach(ctx context.Context, instanceID string) (*coord.Instance, error) {
	reply, err := c.targeted(ctx, coord.Frame{Type: coord.TypeAttach, InstanceID: instanceID})
	if err != nil {
		return nil, err
	}
	return reply.Instance, nil
}

// Detach unsubscribes from instanceID's events. The instance keeps running.
func (c *CoordinatedClient) Detach(ctx context.Context, instanceID string) error {
	_, err := c.targeted(ctx, coord.Frame{Type: coord.TypeDetach, InstanceID: instanceID})
	return err
}

// Command sends a tau command to instanceID and returns the instance's
// response. A missing cmd.ID is filled in, and a fresh request ID is sent;
// see CommandWithRequestID. Routing failures are returned as *coord.Error;
// command failures are reported in the Response.
func (c *CoordinatedClient) Command(ctx context.Context, instanceID string, cmd Command) (*Response, error) {
	return c.CommandWithRequestID(ctx, instanceID, "", cmd)
}

// CommandWithRequestID is Command under the caller's request ID, which must
// be a random UUID; empty generates one. Reuse one ID for one mutation
// intent. The ID correlates the request for the worker and in an
// *OutcomeUnknownError; it does not deduplicate, so sending it again may
// apply the mutation twice.
func (c *CoordinatedClient) CommandWithRequestID(ctx context.Context, instanceID, requestID string, cmd Command) (*Response, error) {
	if instanceID == "" {
		return nil, ErrTargetRequired
	}
	requestID, err := requestIDOrNew(requestID)
	if err != nil {
		return nil, err
	}
	reply, cmdID, err := c.command(ctx, instanceID, requestID, cmd)
	if err != nil {
		return nil, err
	}
	return commandResponse(cmdID, reply.Result)
}

// RenameInstance sets the instance's name. An empty name clears it.
func (c *CoordinatedClient) RenameInstance(ctx context.Context, instanceID, name string) error {
	name, err := coord.NormalizeInstanceName(name)
	if err != nil {
		return err
	}
	response, err := c.Command(ctx, instanceID, Command{Type: "set_instance_name", Args: map[string]string{"name": name}})
	if err != nil {
		return err
	}
	if !response.OK {
		if response.Error != nil {
			return &coord.Error{Code: response.Error.Code, Message: response.Error.Message}
		}
		return errors.New("worker rename failed without error details")
	}
	return nil
}

// StopInstance asks instanceID to shut down. It sends a fresh request ID;
// see StopInstanceWithRequestID.
func (c *CoordinatedClient) StopInstance(ctx context.Context, instanceID string) error {
	return c.StopInstanceWithRequestID(ctx, instanceID, "")
}

// StopInstanceWithRequestID is StopInstance under the caller's request ID,
// which must be a random UUID; empty generates one.
func (c *CoordinatedClient) StopInstanceWithRequestID(ctx context.Context, instanceID, requestID string) error {
	return c.stopInstance(ctx, coord.Frame{InstanceID: instanceID, RequestID: requestID})
}

// CanStopInSession reports whether the coordinator stops an instance only
// while it runs a given session (it advertised stop_in_session).
func (c *CoordinatedClient) CanStopInSession() bool {
	return slices.Contains(c.welcome.Operations, coord.OperationStopInSession)
}

// StopInstanceInSession asks instanceID to shut down only while it runs
// sessionID. Otherwise the coordinator refuses with coord.CodeConflict and
// nothing stops.
func (c *CoordinatedClient) StopInstanceInSession(ctx context.Context, instanceID, sessionID string) error {
	switch {
	case sessionID == "":
		return errors.New("a stop in a session requires a session ID")
	case !c.CanStopInSession():
		return errors.New("this daemon can't stop an instance only in its session; restart it on the current Tau build")
	}
	return c.stopInstance(ctx, coord.Frame{InstanceID: instanceID, SessionID: sessionID})
}

// StopInstanceForRestart gracefully stops the worker after it saves sessionID,
// so StartSavedSession can resume it. It refuses with coord.CodeConflict and
// stops nothing when the worker no longer runs sessionID. Restarts need the
// saved-session launch, which the WebSocket bridge does not relay.
func (c *CoordinatedClient) StopInstanceForRestart(ctx context.Context, instanceID, sessionID string) error {
	switch {
	case sessionID == "":
		return errors.New("restart requires a session ID")
	case !slices.Contains(c.welcome.Operations, coord.OperationSavedSessionLaunch):
		return errors.New("this connection does not support session-preserving restart")
	case !c.CanStopInSession():
		return errors.New("this daemon can't restart instances; restart it on the current Tau build")
	}
	return c.stopInstance(ctx, coord.Frame{InstanceID: instanceID, SessionID: sessionID, Restart: true})
}

// stopInstance sends f as a stop_instance under f's request ID, or a fresh one.
func (c *CoordinatedClient) stopInstance(ctx context.Context, f coord.Frame) error {
	if f.InstanceID == "" {
		return ErrTargetRequired
	}
	requestID, err := requestIDOrNew(f.RequestID)
	if err != nil {
		return err
	}
	f.Type, f.RequestID = coord.TypeStopInstance, requestID
	reply, err := c.targeted(ctx, f)
	if err != nil {
		return err
	}
	response, err := commandResponse(reply.ID, reply.Result)
	if err != nil {
		return err
	}
	if !response.OK {
		if response.Error != nil {
			return &coord.Error{Code: response.Error.Code, Message: response.Error.Message}
		}
		return errors.New("worker stop failed without error details")
	}
	return nil
}

// Close disconnects from the coordinator. Instances keep running, and any
// waiting requests return ErrOutcomeUnknown.
func (c *CoordinatedClient) Close() error {
	c.fail(ErrClientClosed)
	err := c.link.Close()
	<-c.done
	return err
}

// Snapshot is a bounded baseline of one instance. Position anchors Live.
// Persisted history, session state and pending requests can already reflect
// later events, so merge messages and requests by ID and apply state updates
// as replacements.
type Snapshot struct {
	Position coord.Position `json:"position"`
	Instance coord.Instance `json:"instance"`
	History  History        `json:"history"`
	State    SnapshotState  `json:"state"`
	// Live holds in-progress messages, tool calls, and bash runs.
	Live       json.RawMessage   `json:"live,omitempty"`
	UIRequests []json.RawMessage `json:"ui_requests"`
}

// SnapshotState holds the session state read during snapshot capture.
type SnapshotState struct {
	SessionID     string          `json:"session_id"`
	Model         json.RawMessage `json:"model,omitempty"`
	ThinkingLevel string          `json:"thinking_level,omitempty"`
	IsStreaming   bool            `json:"is_streaming"`
	// IsCompacting reflects the compaction events through Snapshot.Position.
	IsCompacting bool              `json:"is_compacting,omitempty"`
	Queue        json.RawMessage   `json:"queue,omitempty"`
	Stats        *sdk.SessionStats `json:"stats,omitempty"`
	// Statuses are the plugin status lines by key, as set through
	// ui_set_status. Later ui_set_status events replace them.
	Statuses map[string]string `json:"statuses,omitempty"`
}

// History is one page of persisted conversation, newest last. Pass Before
// to History to fetch the preceding page; empty means no earlier entries.
type History struct {
	Entries []HistoryEntry `json:"entries"`
	Before  string         `json:"before"`
}

// HistoryEntry is one persisted message. Truncated entries exceeded the page
// bound and carry a bounded preview; use EntryContent to read the rest.
// Omitted entries could not fit even a preview and carry no message.
type HistoryEntry struct {
	EntryID   string          `json:"entry_id"`
	Message   json.RawMessage `json:"message,omitempty"`
	Omitted   bool            `json:"omitted,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
}

// ReplayPage is one contiguous page of events after a cursor.
type ReplayPage struct {
	Events []coord.Frame `json:"events"`
	More   bool          `json:"more"`
}

// Handoff is a rebuilt view of one instance and the live events that
// follow it.
type Handoff struct {
	// Snapshot is the baseline from AttachSnapshot. It is nil for Resume,
	// whose caller retained its own view.
	Snapshot *Snapshot
	// Events continue the baseline in position order, with no repeated
	// event positions. When Snapshot is present, merge by entry or request
	// ID because history and dialogs may already reflect these events.
	Events []coord.Frame
	// Cursor is positioned after Events. Pass every later frame for this
	// instance from Events() through Cursor.Accept.
	Cursor *EventCursor
	// Instance is the summary the coordinator returned when attaching, or
	// nil when it sent none.
	Instance *coord.Instance
}

// Snapshot fetches instanceID's current baseline without attaching. Use
// AttachSnapshot to continue it with live events.
func (c *CoordinatedClient) Snapshot(ctx context.Context, instanceID string) (*Snapshot, error) {
	return c.snapshot(ctx, instanceID, Command{Type: cmdGetSnapshot})
}

// SnapshotPreview fetches a snapshot whose history references images by entry ID.
func (c *CoordinatedClient) SnapshotPreview(ctx context.Context, instanceID string) (*Snapshot, error) {
	return c.snapshot(ctx, instanceID, Command{Type: cmdGetSnapshot, Args: map[string]bool{"preview": true}})
}

func (c *CoordinatedClient) snapshot(ctx context.Context, instanceID string, cmd Command) (*Snapshot, error) {
	if instanceID == "" {
		return nil, ErrTargetRequired
	}
	var s Snapshot
	if err := c.call(ctx, instanceID, cmd, &s); err != nil {
		return nil, err
	}
	if s.Position.InstanceID != instanceID || s.Position.Epoch == "" || (s.Instance.ID != "" && s.Instance.ID != instanceID) {
		return nil, fmt.Errorf("%s: %w: snapshot does not identify the target", cmdGetSnapshot, coord.ErrInvalidFrame)
	}
	return &s, nil
}

// History fetches the page of sessionID's persisted conversation before the
// entry ID before; empty fetches the newest page.
func (c *CoordinatedClient) History(ctx context.Context, instanceID, sessionID, before string) (*History, error) {
	return c.history(ctx, instanceID, sessionID, before, false)
}

// HistoryPreview fetches a history page whose images are referenced by entry ID.
func (c *CoordinatedClient) HistoryPreview(ctx context.Context, instanceID, sessionID, before string) (*History, error) {
	return c.history(ctx, instanceID, sessionID, before, true)
}

func (c *CoordinatedClient) history(ctx context.Context, instanceID, sessionID, before string, preview bool) (*History, error) {
	if instanceID == "" {
		return nil, ErrTargetRequired
	}
	if sessionID == "" {
		return nil, fmt.Errorf("%s: session id required", cmdGetHistory)
	}
	args := struct {
		SessionID string `json:"session_id"`
		Before    string `json:"before,omitempty"`
		Preview   bool   `json:"preview,omitempty"`
	}{sessionID, before, preview}
	var h History
	if err := c.call(ctx, instanceID, Command{Type: cmdGetHistory, Args: args}, &h); err != nil {
		return nil, err
	}
	return &h, nil
}

// EntryContentRequest selects a saved entry or a live item. LiveKind can be
// "message", "tool", or "bash". ImageIndex selects a zero-based saved image.
// To continue a read, pass the previous Revision and the total bytes read.
type EntryContentRequest struct {
	SessionID  string `json:"session_id"`
	EntryID    string `json:"entry_id"`
	LiveKind   string `json:"live_kind,omitempty"`
	ImageIndex *int   `json:"image_index,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
	Revision   string `json:"revision,omitempty"`
}

// EntryContentChunk contains bytes of a JSON message or live item, or the
// base64 of a selected image. More indicates another chunk is available.
type EntryContentChunk struct {
	Data     []byte `json:"data"`
	Revision string `json:"revision"`
	More     bool   `json:"more"`
}

// EntryContent reads a bounded chunk from the named instance. If the read
// expired, the worker returns CodeResyncRequired, and the caller can restart
// at offset zero rather than combining bytes from different reads.
func (c *CoordinatedClient) EntryContent(ctx context.Context, instanceID string, req EntryContentRequest) (*EntryContentChunk, error) {
	if instanceID == "" {
		return nil, ErrTargetRequired
	}
	var chunk EntryContentChunk
	if err := c.call(ctx, instanceID, Command{Type: cmdEntryContent, Args: req}, &chunk); err != nil {
		return nil, err
	}
	if chunk.More && (chunk.Revision == "" || len(chunk.Data) == 0) || req.Offset > 0 && req.Revision != chunk.Revision {
		return nil, fmt.Errorf("%s: %w: invalid content chunk", cmdEntryContent, coord.ErrInvalidFrame)
	}
	return &chunk, nil
}

// ReplayEvents fetches the page of events after the position after, from
// the instance it names. The page is verified to continue after exactly;
// otherwise, or when the worker no longer holds that position, it returns a
// *ResyncError.
func (c *CoordinatedClient) ReplayEvents(ctx context.Context, after coord.Position) (*ReplayPage, error) {
	if after.InstanceID == "" {
		return nil, ErrTargetRequired
	}
	args := struct {
		After coord.Position `json:"after"`
	}{after}
	var page ReplayPage
	if err := c.call(ctx, after.InstanceID, Command{Type: cmdReplayEvents, Args: args}, &page); err != nil {
		if rerr, ok := errors.AsType[*ResyncError](err); ok {
			rerr.Cursor = after
		}
		return nil, err
	}
	if page.More && len(page.Events) == 0 {
		return nil, fmt.Errorf("%s: %w: empty page reports more", cmdReplayEvents, coord.ErrInvalidFrame)
	}
	cursor := NewEventCursor(after)
	for _, f := range page.Events {
		if err := cursor.next(f); err != nil {
			return nil, err
		}
	}
	return &page, nil
}

// AttachSnapshot attaches to instanceID, then fetches its snapshot. Live
// events arriving meanwhile are staged rather than sent to Events: those at
// or before the snapshot position are duplicates and dropped, and the rest
// must continue it contiguously. A gap, another epoch, or overflowing the
// stage returns a *ResyncError. On error the instance stays attached.
func (c *CoordinatedClient) AttachSnapshot(ctx context.Context, instanceID string) (*Handoff, error) {
	if instanceID == "" {
		return nil, ErrTargetRequired
	}
	if err := c.beginStage(instanceID); err != nil {
		return nil, err
	}
	inst, snap, err := c.attachSnapshot(ctx, instanceID)
	stage := c.endStage(instanceID)
	if err != nil {
		return nil, err
	}
	cursor := NewEventCursor(snap.Position)
	events, err := cursor.handoff(stage)
	if err != nil {
		return nil, err
	}
	return &Handoff{Snapshot: snap, Events: events, Cursor: cursor, Instance: inst}, nil
}

func (c *CoordinatedClient) attachSnapshot(ctx context.Context, instanceID string) (*coord.Instance, *Snapshot, error) {
	inst, err := c.attach(ctx, instanceID)
	if err != nil {
		return nil, nil, err
	}
	snap, err := c.Snapshot(ctx, instanceID)
	if err != nil {
		return nil, nil, err
	}
	return inst, snap, nil
}

// Resume continues a view the caller retained up to after, typically on a
// new connection. It attaches to after.InstanceID, staging live events, and
// replays pages after the saved cursor until they reach the staged events
// or the journal's end. A cursor from another epoch, one the worker no
// longer holds, a wrong target, or a gap returns a *ResyncError; rebuild
// with AttachSnapshot. On error the instance stays attached.
func (c *CoordinatedClient) Resume(ctx context.Context, after coord.Position) (*Handoff, error) {
	instanceID := after.InstanceID
	if instanceID == "" {
		return nil, ErrTargetRequired
	}
	if err := c.beginStage(instanceID); err != nil {
		return nil, err
	}
	cursor := NewEventCursor(after)
	inst, replayed, err := c.resume(ctx, cursor)
	stage := c.endStage(instanceID)
	if err != nil {
		return nil, err
	}
	live, err := cursor.handoff(stage)
	if err != nil {
		return nil, err
	}
	return &Handoff{Events: append(replayed, live...), Cursor: cursor, Instance: inst}, nil
}

func (c *CoordinatedClient) resume(ctx context.Context, cursor *EventCursor) (*coord.Instance, []coord.Frame, error) {
	inst, err := c.attach(ctx, cursor.position.InstanceID)
	if err != nil {
		return nil, nil, err
	}
	var (
		events []coord.Frame
		size   int
	)
	for {
		page, err := c.ReplayEvents(ctx, cursor.position)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range page.Events {
			size += len(f.Event)
		}
		events = append(events, page.Events...)
		if n := len(page.Events); n > 0 {
			cursor.position = *page.Events[n-1].Position
		}
		if len(events) > maxReplayFrames || size > maxReplayBytes {
			return nil, nil, cursor.resync(nil, ErrReconstructionOverflow)
		}
		covered, overflow := c.stageStatus(cursor.position)
		if overflow {
			return nil, nil, cursor.resync(nil, ErrReconstructionOverflow)
		}
		if !page.More || covered {
			return inst, events, nil
		}
	}
}

// EventCursor tracks the last applied position in one instance's event
// stream.
type EventCursor struct {
	position coord.Position
}

// NewEventCursor returns a cursor after position.
func NewEventCursor(position coord.Position) *EventCursor {
	return &EventCursor{position: position}
}

// Position returns the last applied position. Save it to Resume later.
func (c *EventCursor) Position() coord.Position {
	return c.position
}

// Accept reports whether f should be applied and advances past it. Frames
// without a position, such as instance metadata, are applied without
// advancing. A frame at or before the cursor is a duplicate. A delivery
// error, omitted event, wrong target or epoch, or gap returns a *ResyncError
// without advancing.
func (c *EventCursor) Accept(f coord.Frame) (bool, error) {
	if f.InstanceID != c.position.InstanceID {
		return false, c.resync(f.Position, ErrEventTarget)
	}
	if f.Error != nil {
		return false, c.resync(f.Position, f.Error)
	}
	if f.Position == nil {
		return true, nil
	}
	p := *f.Position
	switch {
	case p.InstanceID != c.position.InstanceID:
		return false, c.resync(f.Position, ErrEventTarget)
	case p.Epoch != c.position.Epoch:
		return false, c.resync(f.Position, ErrStaleCursor)
	case p.Offset <= c.position.Offset:
		return false, nil
	case p.Offset != c.position.Offset+1:
		return false, c.resync(f.Position, ErrEventGap)
	}
	var event struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(f.Event, &event); err != nil {
		return false, c.resync(f.Position, fmt.Errorf("decode event: %w", err))
	}
	if event.Type == "event_omitted" {
		return false, c.resync(f.Position, ErrEventOmitted)
	}
	c.position = p
	return true, nil
}

// next requires f to be exactly the next positioned event.
func (c *EventCursor) next(f coord.Frame) error {
	if f.Position == nil {
		return c.resync(nil, ErrEventGap)
	}
	ok, err := c.Accept(f)
	if err != nil {
		return err
	}
	if !ok {
		return c.resync(f.Position, ErrEventGap)
	}
	return nil
}

func (c *EventCursor) handoff(s *liveStage) ([]coord.Frame, error) {
	if s.overflow {
		return nil, c.resync(nil, ErrReconstructionOverflow)
	}
	events := make([]coord.Frame, 0, len(s.frames))
	for _, f := range s.frames {
		ok, err := c.Accept(f)
		if err != nil {
			return nil, err
		}
		if ok {
			events = append(events, f)
		}
	}
	return events, nil
}

func (c *EventCursor) resync(got *coord.Position, cause error) *ResyncError {
	return &ResyncError{InstanceID: c.position.InstanceID, Cursor: c.position, Got: got, Err: cause}
}

// liveStage holds one instance's live frames, in arrival order, while its
// view is rebuilt. Guarded by CoordinatedClient.mu.
type liveStage struct {
	frames   []coord.Frame
	bytes    int
	overflow bool
}

func (s *liveStage) add(f coord.Frame) {
	if s.overflow {
		return
	}
	if len(s.frames) == maxStagedFrames || s.bytes+len(f.Event) > maxStagedBytes {
		s.overflow, s.frames = true, nil
		return
	}
	s.frames = append(s.frames, f)
	s.bytes += len(f.Event)
}

func (c *CoordinatedClient) beginStage(instanceID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if c.stages[instanceID] != nil {
		return ErrReconstructionBusy
	}
	c.stages[instanceID] = &liveStage{}
	return nil
}

func (c *CoordinatedClient) endStage(instanceID string) *liveStage {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stages[instanceID]
	delete(c.stages, instanceID)
	return s
}

// stageStatus reports whether staged live events already continue from
// cursor, so replay can stop, and whether the stage overflowed.
func (c *CoordinatedClient) stageStatus(cursor coord.Position) (covered, overflow bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stages[cursor.InstanceID]
	if s == nil {
		return false, false
	}
	for _, f := range s.frames {
		if f.Position != nil {
			return f.Position.Epoch == cursor.Epoch && f.Position.Offset <= cursor.Offset+1, s.overflow
		}
	}
	return false, s.overflow
}

// stageEvent withholds f for an instance under reconstruction.
func (c *CoordinatedClient) stageEvent(f coord.Frame) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stages[f.InstanceID]
	if s == nil {
		return false
	}
	s.add(f)
	return true
}

// call sends a read-only worker command and decodes its result into out.
func (c *CoordinatedClient) call(ctx context.Context, instanceID string, cmd Command, out any) error {
	for attempt := 1; ; attempt++ {
		err := c.readResult(ctx, instanceID, cmd, out)
		perr, ok := errors.AsType[*coord.Error](err)
		retry := ok && (perr.Code == coord.CodeBusy || (cmd.Type == cmdGetSnapshot && perr.Code == coord.CodeResyncRequired))
		if attempt == 4 || !retry {
			return err
		}
		timer := time.NewTimer(time.Duration(50*attempt) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *CoordinatedClient) readResult(ctx context.Context, instanceID string, cmd Command, out any) error {
	reply, _, err := c.command(ctx, instanceID, "", cmd)
	if err != nil {
		if perr, ok := errors.AsType[*coord.Error](err); ok && perr.Code == coord.CodeResyncRequired {
			return &ResyncError{InstanceID: instanceID, Err: perr}
		}
		return err
	}
	if len(reply.Result) == 0 {
		return fmt.Errorf("%s: %w: empty result", cmd.Type, coord.ErrInvalidFrame)
	}
	var resp struct {
		Type   string          `json:"type"`
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *ErrorInfo      `json:"error"`
	}
	if err := json.Unmarshal(reply.Result, &resp); err != nil {
		return fmt.Errorf("decode %s: %w", cmd.Type, err)
	}
	payload := reply.Result
	if resp.Type == "response" {
		if !resp.OK {
			if resp.Error == nil {
				return fmt.Errorf("%s failed without error details", cmd.Type)
			}
			perr := &coord.Error{Code: resp.Error.Code, Message: resp.Error.Message}
			if perr.Code == coord.CodeResyncRequired {
				return &ResyncError{InstanceID: instanceID, Err: perr}
			}
			return perr
		}
		payload = resp.Result
	}
	if len(payload) == 0 || string(payload) == "null" {
		return fmt.Errorf("%s: %w: empty result", cmd.Type, coord.ErrInvalidFrame)
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("decode %s result: %w", cmd.Type, err)
	}
	return nil
}

// command routes cmd to instanceID and returns the reply and the command ID.
func (c *CoordinatedClient) command(ctx context.Context, instanceID, requestID string, cmd Command) (coord.Frame, string, error) {
	if cmd.ID == "" {
		cmd.ID = uuid.NewString()
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		return coord.Frame{}, "", fmt.Errorf("marshal command: %w", err)
	}
	reply, err := c.targeted(ctx, coord.Frame{Type: coord.TypeCommand, InstanceID: instanceID, RequestID: requestID, Command: raw})
	return reply, cmd.ID, err
}

// commandResponse accepts either a full worker response or a bare result
// object from the instance.
func commandResponse(id string, result json.RawMessage) (*Response, error) {
	resp := &Response{Type: "response", ID: id, OK: true}
	if len(result) == 0 || string(result) == "null" {
		return resp, nil
	}
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(result, &probe); err != nil {
		return nil, fmt.Errorf("decode command result: %w", err)
	}
	if probe.Type == "response" {
		if err := json.Unmarshal(result, resp); err != nil {
			return nil, fmt.Errorf("decode command response: %w", err)
		}
		resp.ID = id
		return resp, nil
	}
	if err := json.Unmarshal(result, &resp.Result); err != nil {
		return nil, fmt.Errorf("decode command result: %w", err)
	}
	return resp, nil
}

func requestIDOrNew(id string) (string, error) {
	if id == "" {
		return uuid.NewString(), nil
	}
	if !coord.ValidRequestID(id) {
		return "", ErrInvalidRequestID
	}
	return id, nil
}

func (c *CoordinatedClient) targeted(ctx context.Context, f coord.Frame) (coord.Frame, error) {
	if f.InstanceID == "" {
		return coord.Frame{}, ErrTargetRequired
	}
	return c.request(ctx, f)
}

// request sends f under a fresh ID and waits for the matching response.
// Registration and send happen under one lock so a reply can never arrive
// for an unregistered ID.
func (c *CoordinatedClient) request(ctx context.Context, f coord.Frame) (coord.Frame, error) {
	reply, err := c.exchange(ctx, f)
	if err != nil {
		return coord.Frame{}, err
	}
	return reply, nil
}

// exchange is request that also returns the reply frame when the
// coordinator answered with an error, for replies whose other fields still
// matter then.
func (c *CoordinatedClient) exchange(ctx context.Context, f coord.Frame) (coord.Frame, error) {
	if err := ctx.Err(); err != nil {
		return coord.Frame{}, err
	}
	f.ID = uuid.NewString()
	reply := make(chan coord.Frame, 1)

	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return coord.Frame{}, err
	}
	if len(c.pending)+len(c.commands) >= coord.MaxPending {
		c.mu.Unlock()
		return coord.Frame{}, ErrTooManyPending
	}
	if err := c.link.Send(f); err != nil {
		c.mu.Unlock()
		if !errors.Is(err, coord.ErrFrameTooLarge) {
			c.fail(fmt.Errorf("send %s: %w", f.Type, err))
		}
		return coord.Frame{}, fmt.Errorf("send %s: %w", f.Type, err)
	}
	c.pending[f.ID] = reply
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, f.ID)
		c.mu.Unlock()
	}()

	select {
	case r := <-reply:
		return replyFrame(f, r)
	case <-c.closed:
		select {
		case r := <-reply:
			return replyFrame(f, r)
		default:
		}
		return coord.Frame{}, outcomeUnknown(f, c.Err())
	case <-ctx.Done():
		return coord.Frame{}, outcomeUnknown(f, ctx.Err())
	}
}

func outcomeUnknown(f coord.Frame, cause error) *OutcomeUnknownError {
	return &OutcomeUnknownError{Op: f.Type, InstanceID: f.InstanceID, RequestID: f.RequestID, Err: cause}
}

// replyFrame is replyResult keeping r when it carries an error.
func replyFrame(sent, r coord.Frame) (coord.Frame, error) {
	_, err := replyResult(sent, r)
	return r, err
}

func replyResult(sent, r coord.Frame) (coord.Frame, error) {
	if r.Error != nil {
		if r.Error.Code == coord.CodeOutcomeUnknown {
			return coord.Frame{}, outcomeUnknown(sent, r.Error)
		}
		return coord.Frame{}, r.Error
	}
	return r, nil
}

func (c *CoordinatedClient) readLoop() {
	defer close(c.done)
	defer close(c.events)
	for {
		f, err := c.link.Read()
		if err != nil {
			c.fail(fmt.Errorf("read coordinator: %w", err))
			return
		}
		switch f.Type {
		case coord.TypeResponse:
			c.resolve(f)
		case coord.TypeCommandUpdate:
			c.mu.Lock()
			c.routeCommandLocked(f)
			c.mu.Unlock()
		case coord.TypeEvent, coord.TypeInstanceUpdate, coord.TypeInstanceReplacement:
			if f.Type == coord.TypeEvent && c.stageEvent(f) {
				continue
			}
			select {
			case c.events <- f:
			default:
				c.fail(ErrSlowEventConsumer)
				if err := c.link.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					c.fail(err)
				}
				return
			}
		}
	}
}

func (c *CoordinatedClient) resolve(f coord.Frame) {
	c.mu.Lock()
	reply, ok := c.pending[f.ID]
	delete(c.pending, f.ID)
	if !ok {
		c.routeCommandLocked(f)
	}
	c.mu.Unlock()
	if ok {
		reply <- f
	}
}

// fail records the first disconnect reason and releases every waiter.
func (c *CoordinatedClient) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.closeOnce.Do(func() { close(c.closed) })
}
