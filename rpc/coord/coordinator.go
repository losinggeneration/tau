package coord

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	sessionpkg "github.com/losinggeneration/tau/agent/session"
)

const (
	launchTimeout     = 20 * time.Second
	maxClients        = 64
	maxWorkers        = 64
	maxLaunches       = 8
	maxDirectoryReads = 8
	// localNodeTTL bounds how long the local node callback's answer is reused.
	localNodeTTL      = time.Second
	maxConnections    = maxClients + maxWorkers + 16
	heartbeatInterval = 2 * time.Second
	heartbeatTimeout  = 8 * time.Second
	// launchReceiptTTL is how old a launch request ID may be, and
	// launchClockSkew how far ahead of this machine's clock, for a new launch.
	launchReceiptTTL = 24 * time.Hour
	launchClockSkew  = 5 * time.Minute
	// trustTimeout bounds settling project trust for one launch.
	trustTimeout = 5 * time.Second
)

// maxPeerClients bounds the other nodes' coordinators connected at once,
// apart from maxClients so they can't take local clients' slots. Tests
// shrink it.
var maxPeerClients = 32

// resumeLaunchTimeout bounds a launch that resumes a saved session. The
// worker loads the session before it registers, and a large one takes
// longer than a fresh start. Tests shorten it.
var resumeLaunchTimeout = 10 * time.Minute

var shutdownCommand = json.RawMessage(`{"type":"shutdown"}`)

// LaunchRequest describes a worker the coordinator expects to register.
// The worker must Dial with role worker, Token, and an Instance whose ID is
// InstanceID and whose LaunchRequestID echoes the requesting client's launch
// ID, so the instance can later be matched to the start request.
type LaunchRequest struct {
	InstanceID      string
	LaunchRequestID string
	Token           string
	CWD             string
	SessionID       string
	Name            string
	Ready           <-chan struct{}
	// Lifetime, when set, must be inherited by the child and held open
	// until process exit. The launcher must not unlock or close this copy.
	Lifetime *os.File
	// Unsafe asks the launcher to run the worker outside the sandbox.
	Unsafe bool
	// Linked says another machine's coordinator asked for the launch, so,
	// unless Unsafe is set, the launcher must start it only inside a
	// directory project sync manages on this machine.
	Linked bool
}

// LaunchFunc starts a detached worker for a request. It may wait for Ready
// or for ctx. The coordinator cancels ctx only after it has either accepted
// the worker's registration (Ready is closed first) or revoked the launch
// token so the worker can no longer register; a launcher may therefore kill
// its worker when ctx is done and Ready is still open. A registered worker's
// lifetime must not depend on ctx. Returned errors are reported to the
// requesting client unless the worker registered.
type LaunchFunc func(context.Context, LaunchRequest) error

// resolveProjectDir validates a start_instance directory. It runs without
// the coordinator lock because filesystem checks can block indefinitely.
var resolveProjectDir = func(dir string) (string, error) {
	cwd, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("project directory is unavailable: %w", err)
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return "", fmt.Errorf("project directory must exist: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("project directory must be a directory")
	}
	return filepath.Clean(cwd), nil
}

// SessionDirectoryFunc resolves the daemon's saved-session storage for a project.
type SessionDirectoryFunc func(context.Context, string) (string, error)

// SessionLocatorFunc finds a saved session's canonical ID and project from an
// ID or unique prefix. hint is the client's directory, which may not exist on
// this machine; it only disambiguates sessions that never recorded a project.
type SessionLocatorFunc func(ctx context.Context, ref, hint string) (id, project string, err error)

// restartWatchTTL bounds how long a restarted session's viewers are remembered.
const restartWatchTTL = time.Minute

type coordinator struct {
	ctx            context.Context
	launch         LaunchFunc
	launchTimeout  time.Duration
	generation     string
	receipts       *receiptStore
	running        *runningSet
	noRestore      bool
	unsandboxed    bool
	isolated       bool
	resolveDir     func(string) (string, error)
	sessionDir     SessionDirectoryFunc
	locateSession  SessionLocatorFunc
	sessionList    SessionListFunc
	workerBuild    func() string
	directoryReads chan struct{}
	wg             sync.WaitGroup

	localNode  func() Node
	localMu    sync.Mutex
	localCache Node
	localAt    time.Time

	peerList   PeerListFunc
	peerDial   PeerDialFunc
	peerTiming peerTiming
	peers      *peerManager

	projectSync ProjectSyncFunc
	syncTimeout time.Duration
	sessionCopy SessionCopyFunc

	nodeLease   NodeLeaseFunc
	nodeCommand NodeCommandFunc
	nodeDir     func(Peer, string) string

	projectTrust *ProjectTrust
	peerStarts   func(context.Context, PeerStart) error

	buildMu     sync.Mutex
	mu          sync.Mutex
	launchBuild string
	clients     map[string]*client
	// peerClients counts the clients in clients that are peers.
	peerClients      int
	workers          map[string]*worker
	launches         map[string]*pendingLaunch
	startingIDs      map[string]struct{}
	startingSessions map[string]struct{}
	restarts         map[string]restartWatch // by session ID
	// gate keeps syncs and commands in one directory on one node apart.
	gate projectGate
	// nodeQueues holds the commands relayed to each node, by node name.
	nodeQueues map[string]*nodeQueue
	// runningCommands counts the commands running here for peers.
	runningCommands int
	// remotes holds the instances on other nodes, by instance ID.
	remotes map[string]*remoteInstance
	// nodeRoutes holds each node's link while it carries instance traffic,
	// by node name.
	nodeRoutes map[string]*instanceRoute
	// nodeGenerations is each node coordinator's generation as of its last
	// listing, by node name. It outlives the node's links.
	nodeGenerations map[string]string
	// lostStarts holds, oldest first, the starts relayed to a node whose link
	// was lost before the node answered. A retry of one is relayed without a
	// push, for the node to reconcile against its receipt, or refused once
	// the node's name leads to another link. They outlive the node's removal.
	lostStarts []lostStart
	// copyRecords holds, oldest first, the copies of saved sessions that
	// starts made, on this machine or a node, so that a retry of a start
	// resumes its copy instead of copying again. They outlive the node's
	// removal.
	copyRecords []copyRecord
	// validating counts starts whose directory check holds a launch slot.
	validating int
	stopping   int
	// copies counts the starts holding a session copy slot.
	copies int
}

type client struct {
	id       string
	identity string
	link     *Link
	// ctx ends when the client is dropped or the coordinator stops.
	ctx    context.Context
	cancel context.CancelFunc
	// peer marks another node's coordinator.
	peer bool
	// restricted marks a peer whose hello says its link came in through a
	// key limited to node links.
	restricted      bool
	pending         map[string]pendingRef
	subs            map[string]struct{}
	watching        bool
	instancePrompts bool
	instanceNames   bool
	instanceRename  bool
	instanceBuild   bool
	replacements    bool
	// instanceNodes marks a local client that asked to see instances on
	// other nodes.
	instanceNodes bool
	// answersTrust marks a client or peer whose hello listed start_on_node:
	// it can answer a trust_required refusal.
	answersTrust bool
	// commands holds the commands a peer runs here, by request ID.
	commands map[string]*peerCommand
	// lastHeard is when a frame from a peer was last read, in Unix
	// nanoseconds.
	lastHeard atomic.Int64
	// remoteCommands holds the commands relayed to nodes for this client, by
	// request ID.
	remoteCommands map[string]*remoteCommand
}

// pendingRef locates an in-flight client request. An empty routeID marks a
// start_instance request awaiting registration.
type pendingRef struct {
	instanceID string
	routeID    string
	// node names the node a request was routed to.
	node string
	// gather collects an all_nodes list_sessions.
	gather *sessionGather
}

type route struct {
	client        *client
	requestID     string
	correlationID string
}

// restartWatch remembers who to tell when a restarting session returns.
type restartWatch struct {
	instanceID string
	clients    []*client
	expires    time.Time
}

type worker struct {
	stopped      bool // a plain stop was routed; never record it as running again
	restarting   bool
	restartRoute string // pending shutdown; a refusal cancels restarting
	instance     Instance
	firstPrompt  string
	sessionName  string
	name         string
	buildID      string
	link         *Link
	routes       map[string]route
	tokenHash    [sha256.Size]byte
	epoch        string
	receiptID    string
	lastPong     time.Time
	// remoteCommands holds the commands relayed to nodes for this link, by
	// request ID. commandCtx ends with the link.
	remoteCommands map[string]*remoteCommand
	commandCtx     context.Context
	endCommands    context.CancelFunc
}

type pendingLaunch struct {
	token      string
	cwd        string
	sessionID  string
	name       string
	requestID  string
	unsafe     bool
	linked     bool
	ready      chan Instance
	registered chan struct{}
	lifetime   *os.File
}

// Run owns the coordinator endpoint at path until ctx is canceled. It returns
// an error wrapping ErrAlreadyRunning when another process owns path.
// Cancellation disconnects clients and workers but never stops workers.
func Run(ctx context.Context, path string, launch LaunchFunc) error {
	return run(ctx, path, launch, launchTimeout)
}

// RunRecoverable is Run with private launch receipts in a persistent directory
// dedicated to path. Its parent must already exist.
// The launcher must honor LaunchRequest.Lifetime for restart recovery. New
// launches require a UUIDv7 issued in the last 24 hours (up to five minutes
// of future clock skew is allowed). Live receipts do not expire.
// The endpoint accepts at most 4096 retained receipts.
func RunRecoverable(ctx context.Context, path, receiptDir string, launch LaunchFunc, opts ...RecoverableOption) error {
	if !filepath.IsAbs(receiptDir) {
		return errors.New("recoverable coordinator requires an absolute receipt directory")
	}
	return runWithReceipts(ctx, path, launch, launchTimeout, receiptDir, opts...)
}

func run(ctx context.Context, path string, launch LaunchFunc, timeout time.Duration) error {
	return runWithReceipts(ctx, path, launch, timeout, "")
}

// RecoverableOption configures the daemon's local coordinator.
type RecoverableOption func(*coordinator)

// WithSessionDirectory enables directory lookup for local clients.
func WithSessionDirectory(fn SessionDirectoryFunc) RecoverableOption {
	return func(co *coordinator) { co.sessionDir = fn }
}

// WithSessionLocator enables resuming a session by ID from any directory.
func WithSessionLocator(fn SessionLocatorFunc) RecoverableOption {
	return func(co *coordinator) { co.locateSession = fn }
}

// WithoutInstanceRestore keeps the coordinator from relaunching instances
// that were running when the host went down. It still tracks them.
func WithoutInstanceRestore() RecoverableOption {
	return func(co *coordinator) { co.noRestore = true }
}

// WithoutSandbox marks every launch unsafe, for a launcher that runs all
// workers outside the sandbox.
func WithoutSandbox() RecoverableOption {
	return func(co *coordinator) { co.unsandboxed = true }
}

// WithIsolatedInstances says the launcher isolates every instance it
// doesn't start as unsafe. Without it a peer may list and watch this
// machine's instances and saved sessions, but not start, attach to, command,
// stop or resume them, unless this node offers it unsafe_on_node: then
// every instance counts as one outside the sandbox.
func WithIsolatedInstances() RecoverableOption {
	return func(co *coordinator) { co.isolated = true }
}

// ProjectTrust decides project trust for the instances another machine
// starts here.
type ProjectTrust struct {
	// Undecided reports whether dir holds project resources that need a
	// trust decision nobody has made on this machine.
	Undecided func(ctx context.Context, dir string) (bool, error)
	// Grant saves that dir is trusted on this machine.
	Grant func(ctx context.Context, dir string) error
}

// WithProjectTrust makes the coordinator settle project trust before it
// launches an instance for a peer. Without it a peer's start is launched as
// a local one is.
func WithProjectTrust(t ProjectTrust) RecoverableOption {
	return func(co *coordinator) { co.projectTrust = &t }
}

// PeerStart is a launch a linked coordinator asks this node for.
type PeerStart struct {
	// Directory is the resolved directory the instance would start in.
	Directory string
	// SessionID is set when the start resumes a saved session.
	SessionID string
	// Trust is the peer's answer to a trust_required refusal, or empty.
	Trust string
	// Unsafe says the instance would run outside the sandbox, so it can
	// reach more than its directory anyway.
	Unsafe bool
}

// WithPeerStarts makes the coordinator ask check before it launches an
// instance for a linked coordinator, before any project trust is saved. A
// non-nil error refuses the start and records nothing: a *Error reaches the
// peer as it is, any other error as unauthorized with its text. check runs
// off the registry lock with a bounded context that also ends when the peer
// disconnects. It shares a small budget with saved-session reads; a call
// that hasn't returned keeps its share, and a start that finds none free is
// refused as limit_exceeded. A peer's stop_instance that
// stops an instance for a restart is checked too, as the resume of that
// session in the instance's directory, and refused when check refuses.
// Without this option a peer can't start or resume instances here, nor stop
// one for a restart, and this node offers neither start_on_node nor
// unsafe_on_node to peers. With it, a peer whose link isn't restricted is
// offered unsafe_on_node, and its starts outside the sandbox reach check
// with PeerStart.Unsafe set.
func WithPeerStarts(check func(ctx context.Context, start PeerStart) error) RecoverableOption {
	return func(co *coordinator) { co.peerStarts = check }
}

// WithLocalNode enables list_nodes. node supplies this machine's identity:
// node ID, host, platform, version, build, and the git and sandbox flags. It
// runs outside the registry lock, one call at a time, and its answer is reused
// for a second. The coordinator fills in the link state, last contact, and
// instance count. An empty Name is reported as "local".
func WithLocalNode(node func() Node) RecoverableOption {
	return func(co *coordinator) { co.localNode = node }
}

// WithWorkerBuild supplies the build identity of the executable used for new workers.
// The callback runs outside the registry lock and returns empty when unknown.
func WithWorkerBuild(build func() string) RecoverableOption {
	return func(co *coordinator) { co.workerBuild = build }
}

func runWithReceipts(ctx context.Context, path string, launch LaunchFunc, timeout time.Duration, receiptDir string, opts ...RecoverableOption) (err error) {
	if launch == nil {
		return errors.New("coordinator: launch function required")
	}
	ep, err := listen(path)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := ep.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	var (
		receipts *receiptStore
		running  *runningSet
	)
	if receiptDir != "" {
		receipts, err = openReceiptStore(receiptDir)
		if err != nil {
			return fmt.Errorf("initialize launch receipts: %w", err)
		}
		if _, err := receipts.prune(time.Now()); err != nil {
			return fmt.Errorf("initialize launch receipts: %w", err)
		}
		running, err = openRunningSet(receiptDir)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	co := &coordinator{
		ctx:              ctx,
		launch:           launch,
		launchTimeout:    timeout,
		generation:       uuid.NewString(),
		receipts:         receipts,
		running:          running,
		resolveDir:       resolveProjectDir,
		clients:          make(map[string]*client),
		workers:          make(map[string]*worker),
		launches:         make(map[string]*pendingLaunch),
		startingIDs:      make(map[string]struct{}),
		startingSessions: make(map[string]struct{}),
		restarts:         make(map[string]restartWatch),
		syncTimeout:      syncTimeout,
		directoryReads:   make(chan struct{}, maxDirectoryReads),
		peerTiming:       defaultPeerTiming(),
	}
	for _, opt := range opts {
		opt(co)
	}
	if co.peerList != nil && co.peerDial != nil {
		co.peers = newPeerManager(co)
	}
	defer co.wg.Wait()
	defer cancel()
	co.wg.Go(co.monitorWorkers)
	if co.peers != nil {
		co.wg.Go(co.peers.run)
	}
	if running != nil {
		co.wg.Go(func() { running.run(ctx) })
		co.wg.Go(co.restoreInstances)
	}
	stop := context.AfterFunc(ctx, ep.closeListener)
	defer stop()

	accepted := make(chan error, 2)
	co.wg.Go(func() { accepted <- co.accept(ep.workers, RoleWorker) })
	co.wg.Go(func() { accepted <- co.accept(ep.listener, RoleClient) })
	err = <-accepted
	cancel()
	return err
}

// accept serves connections on listener until it closes. Each socket has
// its own connection limit, so filling the worker socket, which sandboxes
// can reach, never locks clients out.
func (co *coordinator) accept(listener net.Listener, role string) error {
	slots := make(chan struct{}, maxConnections)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if co.ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept coordinator connection: %w", err)
		}
		select {
		case slots <- struct{}{}:
		default:
			if closeErr := conn.Close(); closeErr != nil {
				logf("close rejected connection: %v", closeErr)
			}
			continue
		}
		co.wg.Go(func() {
			defer func() { <-slots }()
			co.serve(conn, role)
		})
	}
}

// serve handles one connection from the socket for role. The worker socket
// admits only workers, so a sandbox can expose it without the client API.
// The client socket also admits workers launched before the sockets split;
// reaching it already grants full client access.
func (co *coordinator) serve(conn net.Conn, role string) {
	link := NewLink(conn)
	stop := context.AfterFunc(co.ctx, func() { link.fail(co.ctx.Err()) })
	defer func() {
		stop()
		if err := link.Close(); err != nil {
			logf("%v", err)
		}
	}()
	if err := conn.SetReadDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		logf("set handshake deadline: %v", err)
		return
	}
	line, err := link.readLine()
	if err != nil {
		return
	}
	hello, err := decodeFrame(line)
	if err != nil {
		return
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		logf("clear handshake deadline: %v", err)
		return
	}
	if rejection := checkHello(hello); rejection != nil {
		reject(link, rejection)
		return
	}
	if role == RoleWorker && hello.Role != RoleWorker {
		reject(link, &Error{Code: CodeInvalidRole, Message: "this socket only accepts workers"})
		return
	}
	if hello.Role == RoleWorker {
		co.serveWorker(link, hello)
		return
	}
	co.serveClient(link, hello)
}

func checkHello(f Frame) *Error {
	switch {
	case f.Type != TypeHello:
		return &Error{Code: CodeInvalidFrame, Message: "expected hello"}
	case f.Version != Version:
		return &Error{Code: CodeUnsupportedVersion, Message: fmt.Sprintf("version %d unsupported; want %d", f.Version, Version)}
	case f.Role != RoleClient && f.Role != RoleWorker && f.Role != RolePeer:
		return &Error{Code: CodeInvalidRole, Message: "role must be client, worker, or peer"}
	}
	return nil
}

func reject(link *Link, e *Error) {
	send(link, Frame{Type: TypeResponse, Version: Version, Error: e})
}

func (co *coordinator) serveClient(link *Link, hello Frame) {
	identity := hello.ClientID
	if identity == "" {
		identity = uuid.NewString()
	}
	peer := hello.Role == RolePeer
	co.mu.Lock()
	if rejection := co.admitClient(hello.Role); rejection != nil {
		co.mu.Unlock()
		reject(link, rejection)
		return
	}
	ctx, cancel := context.WithCancel(co.ctx)
	c := &client{
		id:              uuid.NewString(),
		identity:        identity,
		link:            link,
		ctx:             ctx,
		cancel:          cancel,
		peer:            peer,
		restricted:      peer && hello.Restricted,
		pending:         make(map[string]pendingRef),
		subs:            make(map[string]struct{}),
		instancePrompts: slices.Contains(hello.Operations, OperationInstancePrompts),
		instanceNames:   slices.Contains(hello.Operations, OperationInstanceNames),
		instanceRename:  slices.Contains(hello.Operations, OperationInstanceRename),
		instanceBuild:   slices.Contains(hello.Operations, OperationInstanceBuild),
		replacements:    !peer && slices.Contains(hello.Operations, OperationInstanceReplacement),
		instanceNodes:   !peer && slices.Contains(hello.Operations, OperationInstanceNodes),
		answersTrust:    slices.Contains(hello.Operations, OperationNodeStart),
	}
	co.clients[c.id] = c
	if peer {
		co.peerClients++
		c.lastHeard.Store(time.Now().UnixNano())
		co.wg.Go(func() { co.heartbeat(c) })
	}
	send(link, Frame{Type: TypeWelcome, Version: Version, Role: hello.Role, CoordinatorTimeUnixMS: time.Now().UnixMilli(), Generation: co.generation, PID: os.Getpid(), ClientID: c.identity, Operations: co.welcomeOperations(c), Limits: protocolLimits()})
	co.mu.Unlock()
	defer co.dropClient(c)

	for {
		f, err := link.Read()
		if err != nil {
			return
		}
		if c.peer {
			c.lastHeard.Store(time.Now().UnixNano())
			if f.Type != TypeListNodes {
				co.handlePeer(c, f)
				continue
			}
		}
		if f.Type == TypeSessionDirectory {
			co.lookupSessionDirectory(c, f)
			continue
		}
		if f.Type == TypeLocateSession {
			co.lookupSession(c, f)
			continue
		}
		if f.Type == TypeListSessions {
			co.listSessions(c, f)
			continue
		}
		if f.Type == TypeListNodes {
			co.listNodes(c, f)
			continue
		}
		if f.Type == TypeSyncProject {
			co.syncProject(c, f)
			continue
		}
		if f.Type == TypeRunCommand {
			co.runRemoteCommand(c, f)
			continue
		}
		if f.Type == TypeCancelCommand || f.Type == TypeCommandAck {
			co.controlRemote(c, f)
			continue
		}
		co.serveInstances(c, f)
	}
}

// admitClient requires co.mu. Peers and local clients have separate budgets.
func (co *coordinator) admitClient(role string) *Error {
	if role == RolePeer {
		if co.peerClients >= maxPeerClients {
			return &Error{Code: CodeLimitExceeded, Message: "too many node links"}
		}
		return nil
	}
	if len(co.clients)-co.peerClients >= maxClients {
		return &Error{Code: CodeLimitExceeded, Message: "too many clients"}
	}
	return nil
}

// welcomeOperations requires co.mu. Binaries built before instance_nodes
// reject a welcome with more than 16 operations, so a local client sees the
// operations added since only when its hello opted in.
func (co *coordinator) welcomeOperations(c *client) []string {
	if c.peer {
		var ops []string
		if co.localNode != nil {
			ops = append(ops, TypeListNodes)
		}
		if co.runsNodeCommands() {
			ops = append(ops, TypeRunCommand)
		}
		ops = append(ops,
			TypeListInstances, TypeWatchInstances, TypeUnwatchInstances, TypeAttach, TypeDetach, TypeCommand,
			TypeStopInstance, OperationSavedSessionLaunch, OperationStopInSession,
		)
		if co.sessionList != nil {
			ops = append(ops, TypeListSessions, OperationNodeSessions)
		}
		if co.isolated && !co.unsandboxed && co.peerStarts != nil {
			ops = append(ops, OperationNodeStart)
		}
		if co.offersUnsafe(c) {
			ops = append(ops, OperationNodeUnsafe)
		}
		return ops
	}
	ops := []string{
		TypeListInstances, TypeWatchInstances, TypeUnwatchInstances, TypeStartInstance, TypeStartUnsafeInstance,
		TypeAttach, TypeDetach, TypeCommand, TypeStopInstance, OperationSavedSessionLaunch,
	}
	if co.sessionDir != nil {
		ops = append(ops, TypeSessionDirectory)
	}
	if co.locateSession != nil {
		ops = append(ops, TypeLocateSession)
	}
	if co.localNode != nil {
		ops = append(ops, TypeListNodes)
	}
	if co.projectSync != nil && co.peers != nil {
		ops = append(ops, TypeSyncProject)
	}
	if co.peers != nil {
		ops = append(ops, TypeRunCommand)
	}
	if c.instanceNodes {
		ops = append(ops, OperationStopInSession)
		if co.peers != nil {
			ops = append(ops, OperationInstanceNodes, OperationNodeStart)
		}
		if co.sessionList != nil {
			ops = append(ops, TypeListSessions)
		}
		if co.peers != nil && co.sessionList != nil && co.sessionCopy != nil {
			ops = append(ops, OperationNodeSessions)
		}
		if co.peers != nil {
			ops = append(ops, OperationNodeUnsafe)
		}
	}
	return ops
}

// offersUnsafe reports whether this node starts and controls instances and
// runs commands outside the sandbox for c: a peer whose link isn't
// restricted, when the daemon checks peer starts.
func (co *coordinator) offersUnsafe(c *client) bool {
	return c.peer && !c.restricted && co.peerStarts != nil
}

// serveInstances serves an instance request from a local client or a peer.
func (co *coordinator) serveInstances(c *client, f Frame) {
	if c.instanceBuild && (f.Type == TypeListInstances || f.Type == TypeWatchInstances) {
		co.refreshLaunchBuild()
	}
	co.handleClient(c, f)
}

func (co *coordinator) serveWorker(link *Link, hello Frame) {
	w, rejection := co.register(link, hello)
	if rejection != nil {
		reject(link, rejection)
		return
	}
	defer co.dropWorker(w)

	for {
		f, err := link.Read()
		if err != nil {
			return
		}
		co.handleWorker(w, f)
	}
}

func (co *coordinator) register(link *Link, hello Frame) (*worker, *Error) {
	inst := hello.Instance
	if inst == nil || inst.ID == "" || hello.Token == "" {
		return nil, &Error{Code: CodeUnauthorized, Message: "worker hello requires instance and token"}
	}
	buildID := inst.BuildID
	hash := sha256.Sum256([]byte(hello.Token))
	var epoch string
	if p := hello.Position; p != nil && p.InstanceID == inst.ID {
		epoch = p.Epoch
	}
	key := inst.LaunchRequestID
	var recoverable, receiptUnsafe bool
	if co.receipts != nil && ValidLaunchRequestID(key) {
		// Prevent pruning from racing the receipt lookup/exit check and registry insertion.
		co.receipts.mu.RLock()
		defer co.receipts.mu.RUnlock()
		r, err := co.receipts.read(key)
		if err == nil && r.Generation != co.generation && r.InstanceID == inst.ID && r.CWD == inst.CWD &&
			subtle.ConstantTimeCompare(hash[:], r.TokenHash[:]) == 1 {
			if exited, err := co.receipts.exited(key); err == nil && !exited {
				recoverable, receiptUnsafe = true, r.Unsafe
			}
		}
	}

	co.mu.Lock()
	defer co.mu.Unlock()
	pl, existing := co.launches[inst.ID], co.workers[inst.ID]
	switch {
	case existing != nil:
		if subtle.ConstantTimeCompare(hash[:], existing.tokenHash[:]) != 1 || existing.epoch == "" || epoch != existing.epoch {
			return nil, &Error{Code: CodeUnauthorized, Message: "unknown worker identity"}
		}
		if existing.link != nil || existing.instance.LinkState == LinkExited || inst.PID != existing.instance.PID ||
			inst.NodeID != existing.instance.NodeID || inst.CWD != existing.instance.CWD || inst.LaunchRequestID != existing.instance.LaunchRequestID {
			return nil, &Error{Code: CodeConflict, Message: "instance identity conflict"}
		}
	case pl != nil:
		if subtle.ConstantTimeCompare([]byte(pl.token), []byte(hello.Token)) != 1 {
			return nil, &Error{Code: CodeUnauthorized, Message: "unknown instance or token"}
		}
		if inst.CWD != pl.cwd || (pl.sessionID != "" && inst.SessionID != pl.sessionID) || inst.LaunchRequestID != pl.requestID {
			return nil, &Error{Code: CodeConflict, Message: "worker readiness metadata does not match launch"}
		}
	case recoverable && epoch != "" && inst.PID > 0:
		if len(co.workers)+len(co.launches)+co.validating >= maxWorkers && !co.evictExited() {
			return nil, &Error{Code: CodeLimitExceeded, Message: "too many instances"}
		}
	default:
		return nil, &Error{Code: CodeUnauthorized, Message: "unknown instance or token"}
	}
	if inst.NodeID == "" || inst.SessionID == "" || (co.receipts != nil && (epoch == "" || inst.PID <= 0)) {
		return nil, &Error{Code: CodeConflict, Message: "worker readiness metadata is incomplete"}
	}
	for id, w := range co.workers {
		if id != inst.ID && w.instance.LinkState != LinkExited && w.instance.NodeID == inst.NodeID && w.instance.SessionID == inst.SessionID {
			return nil, &Error{Code: CodeConflict, Message: "session already owned by a worker"}
		}
	}
	record := *inst
	record.Name, record.FirstPrompt, record.SessionName, record.BuildID, record.Outdated = "", "", "", "", false
	switch {
	case existing != nil:
		record.Unsafe = existing.instance.Unsafe
	case pl != nil:
		record.Unsafe = pl.unsafe
	default:
		record.Unsafe = receiptUnsafe
	}
	record.LinkState = LinkConnected
	if record.State == "" {
		record.State = StateAwaitingUser
	}
	if existing != nil {
		buildID = cmp.Or(existing.buildID, buildID)
	}
	firstPrompt, sessionName := inst.FirstPrompt, inst.SessionName
	if existing != nil && existing.instance.SessionID == inst.SessionID {
		firstPrompt = cmp.Or(existing.firstPrompt, firstPrompt)
		sessionName = cmp.Or(sessionName, existing.sessionName)
	}
	w := &worker{instance: record, name: inst.Name, firstPrompt: firstPrompt, sessionName: sessionName, buildID: buildID, link: link, routes: make(map[string]route), tokenHash: hash, epoch: epoch}
	if existing != nil {
		w.stopped = existing.stopped
	}
	if co.receipts != nil {
		w.receiptID = key
		w.lastPong = time.Now()
	}
	co.workers[record.ID] = w
	co.evictRemote(record.ID)
	co.recordRunning(w)
	ops := []string{TypeCommand, TypeRegister, TypeEvent, TypeResponse}
	if co.peers != nil {
		ops = append(ops, TypeRunCommand)
	}
	send(link, Frame{Type: TypeWelcome, Version: Version, Role: RoleWorker, Generation: co.generation, InstanceID: record.ID, Instance: &record, Operations: ops, Limits: protocolLimits()})
	co.broadcast(Frame{Type: TypeInstanceUpdate, InstanceID: record.ID, SessionID: record.SessionID, Instance: &record})
	co.announceReplacement(w)
	if pl != nil {
		delete(co.launches, record.ID)
		if pl.registered != nil {
			close(pl.registered)
		}
		pl.ready <- record
	}
	return w, nil
}

func (co *coordinator) evictExited() bool {
	for id, w := range co.workers {
		if w.instance.LinkState == LinkExited && w.link == nil {
			delete(co.workers, id)
			co.broadcast(Frame{Type: TypeInstanceUpdate, InstanceID: id, Error: &Error{Code: CodeNotFound, Message: "exited worker removed from registry"}})
			return true
		}
	}
	return false
}

func (co *coordinator) dropClient(c *client) {
	co.mu.Lock()
	defer co.mu.Unlock()
	c.cancel()
	delete(co.clients, c.id)
	if c.peer {
		co.peerClients--
	}
	co.leaveRemotes(c)
	for _, ref := range c.pending {
		if w := co.workers[ref.instanceID]; w != nil && ref.routeID != "" {
			delete(w.routes, ref.routeID)
		}
	}
	clear(c.pending)
	clear(c.subs)
}

func (co *coordinator) dropWorker(w *worker) {
	co.mu.Lock()
	defer co.mu.Unlock()
	// A worker's commands belong to the link they arrived on.
	if w.endCommands != nil {
		w.endCommands()
	}
	id := w.instance.ID
	if co.workers[id] != w {
		return
	}
	link := w.link
	w.link = nil
	if co.receipts == nil {
		delete(co.workers, id)
	}
	if w.instance.LinkState != LinkExited {
		w.instance.LinkState = LinkDisconnected
	}
	// Routed commands were queued for the worker and may have run.
	unknown := &Error{Code: CodeOutcomeUnknown, Message: "worker link lost after routing; command outcome unknown"}
	for _, r := range w.routes {
		delete(r.client.pending, r.requestID)
		send(r.client.link, Frame{Type: TypeResponse, ID: r.requestID, RequestID: r.correlationID, InstanceID: id, Error: unknown})
	}
	clear(w.routes)
	message := "worker link closed; the worker may still be running"
	if w.instance.LinkState == LinkExited {
		message = "worker exited"
	} else if errors.Is(link.Err(), ErrSlowConsumer) {
		message = "worker link closed: outbound queue full; the worker may still be running"
	}
	if w.restarting {
		co.announceRestart(w)
	}
	lost := Frame{Type: TypeInstanceUpdate, InstanceID: id, SessionID: w.instance.SessionID, Error: &Error{
		Code: CodeWorkerLinkLost, Message: message,
	}}
	if co.receipts != nil {
		inst := w.instance
		lost.Instance = &inst
	}
	co.broadcast(lost)
	lost.Type = TypeEvent
	co.broadcast(lost)
	for _, c := range co.clients {
		delete(c.subs, id)
	}
}

// announceRestart requires co.mu. It runs before the link-loss event so
// attached clients keep their connection open for the replacement.
func (co *coordinator) announceRestart(w *worker) {
	now := time.Now()
	maps.DeleteFunc(co.restarts, func(_ string, r restartWatch) bool { return now.After(r.expires) })
	id := w.instance.ID
	var clients []*client
	for _, c := range co.clients {
		if _, attached := c.subs[id]; attached && c.replacements {
			clients = append(clients, c)
			send(c.link, Frame{Type: TypeInstanceReplacement, InstanceID: id, SessionID: w.instance.SessionID})
		}
	}
	if len(clients) != 0 {
		co.restarts[w.instance.SessionID] = restartWatch{instanceID: id, clients: clients, expires: now.Add(restartWatchTTL)}
	}
}

// announceReplacement requires co.mu.
func (co *coordinator) announceReplacement(w *worker) {
	r, ok := co.restarts[w.instance.SessionID]
	if !ok {
		return
	}
	delete(co.restarts, w.instance.SessionID)
	if time.Now().After(r.expires) {
		return
	}
	for _, c := range r.clients {
		if co.clients[c.id] == c {
			inst := co.instanceSummary(c, w)
			send(c.link, Frame{Type: TypeInstanceReplacement, InstanceID: r.instanceID, SessionID: inst.SessionID, Instance: &inst})
		}
	}
}

func (w *worker) trackRestart(c *client, requestID string) {
	w.restarting = true
	w.restartRoute = c.pending[requestID].routeID
}

// monitorWorkers probes the transport, not the agent. A pending approval or
// idle session still responds. A closed socket alone never proves exit.
func (co *coordinator) monitorWorkers() {
	if co.receipts == nil && co.workerBuild == nil {
		return
	}
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	prune := time.NewTicker(time.Minute)
	defer prune.Stop()
	for {
		select {
		case <-co.ctx.Done():
			return
		case now := <-ticker.C:
			if co.receipts != nil {
				co.checkWorkers(now)
			}
			co.refreshLaunchBuild()
		case now := <-prune.C:
			if co.receipts == nil {
				continue
			}
			removed, err := co.receipts.prune(now)
			if err != nil {
				logf("prune launch receipts: %v", err)
			}
			co.mu.Lock()
			for _, w := range co.workers {
				if _, ok := removed[w.receiptID]; ok {
					co.markExited(w)
				}
			}
			co.mu.Unlock()
		}
	}
}

func (co *coordinator) checkWorkers(now time.Time) {
	type suspect struct{ id, receipt string }
	var disconnected []suspect
	co.mu.Lock()
	for id, w := range co.workers {
		switch {
		case w.link != nil:
			if now.Sub(w.lastPong) >= heartbeatTimeout {
				w.link.fail(errors.New("worker heartbeat timed out"))
			} else {
				send(w.link, Frame{Type: TypePing})
			}
		case w.instance.LinkState == LinkDisconnected:
			disconnected = append(disconnected, suspect{id, w.receiptID})
		}
	}
	co.mu.Unlock()
	for _, worker := range disconnected {
		exited, err := co.receipts.exited(worker.receipt)
		if err != nil || !exited {
			continue
		}
		co.mu.Lock()
		if w := co.workers[worker.id]; w != nil {
			co.markExited(w)
		}
		co.mu.Unlock()
	}
}

// markExited requires co.mu and proof that the worker released its lifetime lock.
func (co *coordinator) markExited(w *worker) {
	if w.instance.LinkState == LinkExited {
		return
	}
	w.instance.LinkState = LinkExited
	if w.link != nil {
		w.link.fail(errors.New("worker exited"))
		return // dropWorker publishes the exit after draining the routes.
	}
	inst := w.instance
	co.broadcast(Frame{Type: TypeInstanceUpdate, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst})
}

// This local read is serialized on its client link, not on the registry lock.
// Bound filesystem work even if a lookup stalls beyond its deadline.
func (co *coordinator) lookupSessionDirectory(c *client, f Frame) {
	if co.sessionDir == nil {
		replyError(c, f, CodeUnavailable, "saved session directory lookup is unavailable")
		return
	}
	if f.ID == "" || f.RequestID != "" || !filepath.IsAbs(f.CWD) {
		replyError(c, f, CodeInvalidFrame, "request id and absolute project directory required")
		return
	}
	co.mu.Lock()
	_, duplicate := c.pending[f.ID]
	co.mu.Unlock()
	if duplicate {
		replyError(c, f, CodeDuplicateID, "request id already in flight")
		return
	}
	select {
	case co.directoryReads <- struct{}{}:
	default:
		replyError(c, f, CodeLimitExceeded, "too many session directory lookups")
		return
	}
	ctx, cancel := context.WithTimeout(co.ctx, 5*time.Second)
	defer cancel()
	type result struct {
		dir string
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-co.directoryReads }()
		cwd, err := co.resolveDir(f.CWD)
		var dir string
		if err == nil {
			dir, err = co.sessionDir(ctx, cwd)
		}
		done <- result{dir, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			replyError(c, f, CodeUnavailable, boundedText(r.err.Error()))
			return
		}
		if !filepath.IsAbs(r.dir) || len(r.dir) > maxTextBytes {
			replyError(c, f, CodeUnavailable, "invalid session directory")
			return
		}
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, CWD: r.dir})
	case <-ctx.Done():
		replyError(c, f, CodeUnavailable, "session directory lookup timed out")
	}
}

// lookupSession resolves a session reference to the project that owns it. A
// running worker is authoritative, since its session may not be saved yet.
// Like directory lookups, the disk read is bounded and off the registry lock.
func (co *coordinator) lookupSession(c *client, f Frame) {
	if co.locateSession == nil {
		replyError(c, f, CodeUnavailable, "session lookup is unavailable")
		return
	}
	if f.ID == "" || f.RequestID != "" || f.SessionID == "" || (f.CWD != "" && !filepath.IsAbs(f.CWD)) {
		replyError(c, f, CodeInvalidFrame, "request id and session reference required")
		return
	}
	live := make(map[string]string)
	co.mu.Lock()
	_, duplicate := c.pending[f.ID]
	for _, w := range co.workers {
		if w.instance.LinkState != LinkExited && strings.HasPrefix(w.instance.SessionID, f.SessionID) {
			live[w.instance.SessionID] = w.instance.CWD
		}
	}
	co.mu.Unlock()
	if duplicate {
		replyError(c, f, CodeDuplicateID, "request id already in flight")
		return
	}
	if project, ok := live[f.SessionID]; ok {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, SessionID: f.SessionID, CWD: project})
		return
	}
	select {
	case co.directoryReads <- struct{}{}:
	default:
		replyError(c, f, CodeLimitExceeded, "too many session lookups")
		return
	}
	ctx, cancel := context.WithTimeout(co.ctx, 5*time.Second)
	defer cancel()
	type result struct {
		id, project string
		err         error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-co.directoryReads }()
		id, project, err := co.locateSession(ctx, f.SessionID, f.CWD)
		done <- result{id, project, err}
	}()
	select {
	case r := <-done:
		if errors.Is(r.err, sessionpkg.ErrSessionNotFound) && len(live) == 1 {
			for id, project := range live {
				r = result{id: id, project: project}
			}
		}
		if r.err != nil {
			replyError(c, f, CodeUnavailable, boundedText(r.err.Error()))
			return
		}
		if project, ok := live[r.id]; ok {
			r.project = project
		}
		if len(live) > 1 || (len(live) == 1 && live[r.id] == "") {
			replyError(c, f, CodeConflict, "ambiguous session ID")
			return
		}
		if !filepath.IsAbs(r.project) || len(r.project) > maxTextBytes || len(r.id) > maxIDBytes {
			replyError(c, f, CodeUnavailable, "invalid saved session location")
			return
		}
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, SessionID: r.id, CWD: r.project})
	case <-ctx.Done():
		replyError(c, f, CodeUnavailable, "session lookup timed out")
	}
}

// listNodes answers off the registry lock because the local node callback
// can touch the file system. A peer sees only this node, so routing stays
// one hop.
func (co *coordinator) listNodes(c *client, f Frame) {
	if f.ID == "" {
		replyError(c, f, CodeInvalidFrame, "id required")
		return
	}
	if f.RequestID != "" && !ValidOperationRequestID(f.Type, f.RequestID) {
		f.RequestID = ""
		replyError(c, f, CodeInvalidFrame, "invalid request_id for operation")
		return
	}
	co.mu.Lock()
	_, duplicate := c.pending[f.ID]
	co.mu.Unlock()
	if duplicate {
		replyError(c, f, CodeDuplicateID, "request id already in flight")
		return
	}
	if co.localNode == nil {
		replyError(c, f, CodeUnavailable, "node listing is unavailable")
		return
	}
	nodes := []Node{co.localNodeStatus()}
	if !c.peer && co.peers != nil {
		nodes = append(nodes, co.peers.snapshot()...)
	}
	send(c.link, Frame{Type: TypeResponse, ID: f.ID, Nodes: nodes})
}

func (co *coordinator) localNodeStatus() Node {
	n := co.localIdentity()
	var running int
	co.mu.Lock()
	for _, w := range co.workers {
		if w.link != nil && w.instance.LinkState == LinkConnected {
			running++
		}
	}
	co.mu.Unlock()
	n.Name = cmp.Or(n.Name, "local")
	n.State, n.Detail = NodeConnected, ""
	n.LastContact = time.Now().UTC()
	n.Instances = running
	n.Local = true
	return n
}

// localIdentity returns the local node callback's answer, or a zero Node
// without WithLocalNode.
func (co *coordinator) localIdentity() Node {
	if co.localNode == nil {
		return Node{}
	}
	co.localMu.Lock()
	defer co.localMu.Unlock()
	if co.localAt.IsZero() || time.Since(co.localAt) >= localNodeTTL {
		co.localCache = boundNode(co.localNode())
		co.localAt = time.Now()
	}
	return co.localCache
}

func (co *coordinator) refreshLaunchBuild() {
	if co.workerBuild == nil {
		return
	}
	co.buildMu.Lock()
	defer co.buildMu.Unlock()
	build := co.workerBuild()
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.launchBuild == build {
		return
	}
	previous := co.launchBuild
	co.launchBuild = build
	for _, w := range co.workers {
		if buildOutdated(previous, w.buildID) == buildOutdated(build, w.buildID) {
			continue
		}
		for _, c := range co.clients {
			if c.watching && c.instanceBuild {
				inst := co.instanceSummary(c, w)
				send(c.link, Frame{Type: TypeInstanceUpdate, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst})
			}
		}
	}
}

func buildOutdated(launchBuild, workerBuild string) bool {
	return launchBuild != "" && workerBuild != "" && launchBuild != workerBuild
}

func (co *coordinator) handleClient(c *client, f Frame) {
	co.mu.Lock()
	defer co.mu.Unlock()
	if f.ID == "" {
		replyError(c, f, CodeInvalidFrame, "id required")
		return
	}
	if f.RequestID != "" && !ValidOperationRequestID(f.Type, f.RequestID) {
		f.RequestID = ""
		replyError(c, f, CodeInvalidFrame, "invalid request_id for operation")
		return
	}
	if _, duplicate := c.pending[f.ID]; duplicate {
		replyError(c, f, CodeDuplicateID, "request id already in flight")
		return
	}
	if c.peer {
		if e := co.authorizePeer(c, f); e != nil {
			send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: f.InstanceID, Error: e})
			return
		}
	}
	if ri := co.remoteTarget(c, f); ri != nil {
		co.routeToNode(c, f, ri)
		return
	}
	switch f.Type {
	case TypeListInstances:
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, Generation: co.generation, Instances: co.instances(c)})
	case TypeWatchInstances:
		c.watching = true
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, Generation: co.generation, Instances: co.instances(c)})
	case TypeUnwatchInstances:
		c.watching = false
		send(c.link, Frame{Type: TypeResponse, ID: f.ID})
	case TypeStartInstance, TypeStartUnsafeInstance:
		co.startInstance(c, f)
	case TypeAttach:
		w := co.workers[f.InstanceID]
		if w == nil {
			replyError(c, f, CodeNotFound, "instance not found")
			return
		}
		if w.link == nil {
			replyError(c, f, CodeUnavailable, "worker is not connected")
			return
		}
		c.subs[f.InstanceID] = struct{}{}
		inst := co.instanceSummary(c, w)
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst})
	case TypeDetach:
		if f.InstanceID == "" {
			replyError(c, f, CodeInvalidFrame, "instance_id required")
			return
		}
		delete(c.subs, f.InstanceID)
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, InstanceID: f.InstanceID})
	case TypeCommand:
		if msg := commandRefusal(f.Command); msg != "" {
			replyError(c, f, CodeInvalidFrame, msg)
			return
		}
		co.forward(c, f, f.Command)
	case TypeStopInstance:
		if c.peer && f.Restart {
			co.stopForPeerRestart(c, f)
			return
		}
		co.stopInstance(c, f)
	default:
		replyError(c, f, CodeInvalidFrame, "unexpected frame type")
	}
}

// stopInstance routes c's stop_instance to its worker. A stop that carries
// the session ID stops the worker only while it runs that session, and with
// restart, saves the session for the restart. It requires co.mu.
func (co *coordinator) stopInstance(c *client, f Frame) {
	cmd := shutdownCommand
	w := co.workers[f.InstanceID]
	if f.SessionID != "" && w != nil && w.link != nil {
		if w.instance.SessionID != f.SessionID {
			replyError(c, f, CodeConflict, "instance switched sessions; select it again")
			return
		}
		// The worker checks the session again, as it switches sessions itself.
		args := map[string]any{"expected_session_id": f.SessionID}
		if f.Restart {
			args["restart"] = true
		}
		var err error
		cmd, err = json.Marshal(map[string]any{"type": "shutdown", "args": args})
		if err != nil {
			replyError(c, f, CodeInvalidFrame, "cannot encode shutdown target")
			return
		}
	}
	if co.forward(c, f, cmd) {
		w.restarting, w.restartRoute = false, ""
		if f.Restart {
			w.trackRestart(c, f.ID)
		} else if co.running != nil {
			// A plain shutdown ends the worker even when its cleanup fails.
			// A restart keeps the entry until the replacement registers.
			w.stopped = true
			co.running.remove(f.InstanceID)
		}
	}
}

// stopForPeerRestart serves a peer's stop_instance for a restart. The peer
// resumes the session afterwards, so the instance is stopped only if the
// peer start check would let that resume through: stopping one it can't
// bring back would leave nothing to resume. The check runs off co.mu and
// off the peer's read loop, with the request pending meanwhile, and asks
// about the directory this node launched the worker in. The request is
// authorized again once the check returns, since the worker may have
// changed meanwhile. It requires co.mu.
func (co *coordinator) stopForPeerRestart(c *client, f Frame) {
	w := co.workers[f.InstanceID]
	if w == nil || w.link == nil || w.instance.SessionID != f.SessionID {
		// Nothing would be stopped for a restart; stopInstance answers why.
		co.stopInstance(c, f)
		return
	}
	if e := admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: f.InstanceID, Error: e})
		return
	}
	ref := pendingRef{instanceID: f.InstanceID}
	c.pending[f.ID] = ref
	// Where nothing is isolated, the instance runs outside the sandbox
	// whatever its launch asked for.
	start := PeerStart{Directory: w.instance.CWD, SessionID: f.SessionID, Unsafe: w.instance.Unsafe || !co.isolated}
	co.wg.Go(func() {
		refusal := co.checkPeerStart(c.ctx, start)
		co.mu.Lock()
		defer co.mu.Unlock()
		// dropClient clears pending, so a peer that left gets no reply.
		if c.pending[f.ID] != ref {
			return
		}
		delete(c.pending, f.ID)
		switch {
		case co.ctx.Err() != nil:
			refusal = &Error{Code: CodeUnavailable, Message: "coordinator is shutting down"}
		case refusal == nil:
			refusal = co.authorizePeer(c, f)
		}
		if refusal != nil {
			replyError(c, f, refusal.Code, refusal.Message)
			return
		}
		now := co.workers[f.InstanceID]
		if now == nil || now.instance.CWD != start.Directory {
			replyError(c, f, CodeNotFound, "instance not found")
			return
		}
		// The check was for a resume in or outside the sandbox, as the
		// instance ran when it began.
		if (now.instance.Unsafe || !co.isolated) != start.Unsafe {
			replyError(c, f, CodeUnavailable, "the instance changed while its restart was checked; try again")
			return
		}
		co.stopInstance(c, f)
	})
}

// commandRefusal says why cmd can't be routed as a command, or returns "".
func commandRefusal(cmd json.RawMessage) string {
	if !isObject(cmd) {
		return "command object required"
	}
	var nested struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(cmd, &nested); err != nil || nested.Type == "" || nested.Type == "shutdown" {
		return "command type required; use stop_instance for shutdown"
	}
	return ""
}

// authorizePeer decides what peer c's request may do here. It requires
// co.mu, held until the request is served, so the worker it checks is the
// one the request acts on. A type it doesn't name is refused. A peer this
// node offers unsafe_on_node may also start instances outside the sandbox
// and control them; where nothing is isolated, every instance runs outside
// the sandbox, so such a peer may control any of them but start only
// unsafe ones.
func (co *coordinator) authorizePeer(c *client, f Frame) *Error {
	if f.NoSync {
		return &Error{Code: CodeInvalidFrame, Message: "a node link never sends no_sync"}
	}
	if f.SessionNode != "" {
		return &Error{Code: CodeInvalidFrame, Message: "a node link never sends session_node"}
	}
	offered := co.offersUnsafe(c)
	isolation := &Error{Code: CodeUnauthorized, Message: "this node can't isolate its instances; control them on that machine"}
	controls := f.Type == TypeAttach || f.Type == TypeCommand || f.Type == TypeStopInstance || f.Type == TypeStartInstance
	if controls && !co.isolated && !offered {
		return isolation
	}
	switch f.Type {
	case TypeListInstances, TypeWatchInstances, TypeUnwatchInstances, TypeDetach:
		return nil
	case TypeAttach, TypeCommand, TypeStopInstance:
		if w := co.workers[f.InstanceID]; !offered && w != nil && w.instance.Unsafe {
			return unsafeInstanceRefusal()
		}
		return nil
	case TypeStartUnsafeInstance:
		switch {
		case !offered:
			return &Error{Code: CodeUnauthorized, Message: "a node link can't start an instance outside the sandbox"}
		case f.Node != "":
			return &Error{Code: CodeInvalidFrame, Message: "a node starts instances only for itself"}
		}
		return nil
	case TypeStartInstance:
		switch {
		case f.Node != "":
			return &Error{Code: CodeInvalidFrame, Message: "a node starts instances only for itself"}
		case co.unsandboxed && !offered:
			return &Error{Code: CodeUnauthorized, Message: "this node runs its instances outside the sandbox"}
		case !co.isolated && !co.unsandboxed:
			// Only reached with unsafe_on_node: the instance would run
			// outside the sandbox though the start asked for it inside.
			return isolation
		case offered:
			return nil
		}
		// startInstance answers with a live worker for the session or the
		// launch request ID instead of launching.
		for _, w := range co.workers {
			if !w.instance.Unsafe || w.instance.LinkState == LinkExited {
				continue
			}
			if (f.SessionID != "" && w.instance.SessionID == f.SessionID) || (f.RequestID != "" && w.instance.LaunchRequestID == f.RequestID) {
				return unsafeInstanceRefusal()
			}
		}
		return nil
	}
	return &Error{Code: CodeUnauthorized, Message: "not available to peers"}
}

func unsafeInstanceRefusal() *Error {
	return &Error{Code: CodeUnauthorized, Message: "instance runs outside the sandbox; control it from its own machine"}
}

func (co *coordinator) startInstance(c *client, f Frame) {
	if f.RequestID == "" {
		replyError(c, f, CodeInvalidFrame, "start_instance requires a UUIDv7 request_id")
		return
	}
	if name, err := NormalizeInstanceName(f.Name); err != nil || name != f.Name {
		replyError(c, f, CodeInvalidFrame, "invalid instance name")
		return
	}
	if f.SessionID != "" {
		id, err := uuid.Parse(f.SessionID)
		if err != nil || id.String() != f.SessionID {
			replyError(c, f, CodeInvalidFrame, "canonical session ID required")
			return
		}
	}
	if !filepath.IsAbs(f.CWD) {
		replyError(c, f, CodeInvalidFrame, "enter an absolute project directory")
		return
	}
	if f.Node == "" && !c.peer && (f.NoSync || f.Trust != "") {
		replyError(c, f, CodeInvalidFrame, "no_sync and trust are only for a start on another node")
		return
	}
	if f.Node != "" {
		co.startOnNode(c, f)
		return
	}
	if f.SessionNode != "" {
		co.startCopyHere(c, f)
		return
	}
	co.startLocal(c, f)
}

// startLocal starts f on this machine, or answers it with the worker that
// already serves its launch request ID or session. Every reply carries
// f.Pull. A start without f.Pull under the launch ID of a start that copied
// a session here may only resume that copy in the same project directory,
// as a client does after trust_required; it then reports the copy too. A
// start that resumes a copy isn't answered by a worker that carries its
// launch ID but works in another session now. It requires co.mu.
func (co *coordinator) startLocal(c *client, f Frame) {
	if f.Pull == nil {
		if rec, ok := co.copyRecordFor(f.RequestID); ok {
			if !rec.resumes(f, "") {
				e := launchIDReused()
				replyError(c, f, e.Code, e.Message)
				return
			}
			pull := rec.pull
			f.Pull = &pull
		}
	}
	if e := admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, Error: e, Pull: f.Pull})
		return
	}
	// A registered worker answers a retry even while its launch is still
	// winding down.
	for _, w := range co.workers {
		if w.instance.LaunchRequestID == f.RequestID {
			if f.Pull != nil && leftCopy(w.instance, *f.Pull) {
				e := copyReplaced()
				replyError(c, f, e.Code, e.Message)
				return
			}
			co.reconcileLaunch(c, f, w)
			return
		}
	}
	if _, ok := co.startingIDs[f.RequestID]; ok {
		replyError(c, f, CodeOutcomeUnknown, "launch intent already in progress; check the registry")
		return
	}
	if f.SessionID != "" {
		for _, w := range co.workers {
			if w.instance.SessionID != f.SessionID || w.instance.LinkState == LinkExited {
				continue
			}
			if f.CWD != w.instance.CWD {
				replyError(c, f, CodeConflict, "session already has a worker in another project")
				return
			}
			// A plain start attaches to either kind; only an unsafe request
			// can't be met by a sandboxed worker, judged as c sees it.
			if f.Type == TypeStartUnsafeInstance && !co.peerView(c, w.instance).Unsafe {
				replyError(c, f, CodeConflict, "session's worker runs in the sandbox; stop it to restart it unsafe")
				return
			}
			if w.link == nil || w.instance.LinkState != LinkConnected {
				replyError(c, f, CodeBusy, "session's worker is disconnected")
				return
			}
			inst := co.instanceSummary(c, w)
			send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst, Pull: f.Pull})
			return
		}
		if _, starting := co.startingSessions[f.SessionID]; starting {
			replyError(c, f, CodeBusy, "another worker is starting this session")
			return
		}
	}
	starting := len(co.launches) + co.validating + co.stopping
	if starting >= maxLaunches || (len(co.workers)+starting >= maxWorkers && !co.evictExited()) {
		replyError(c, f, CodeLimitExceeded, "too many instances")
		return
	}
	id := uuid.NewString()
	co.startingIDs[f.RequestID] = struct{}{}
	if f.SessionID != "" {
		co.startingSessions[f.SessionID] = struct{}{}
	}
	co.validating++
	c.pending[f.ID] = pendingRef{instanceID: id}
	co.wg.Go(func() { co.runLaunch(c, f, id) })
}

// An existing intent identifies one worker; resolving cwd is only for a new launch.
func (co *coordinator) reconcileLaunch(c *client, f Frame, w *worker) {
	if w.link == nil || w.instance.LinkState == LinkExited {
		replyError(c, f, CodeOutcomeUnknown, "launch intent already recorded; no running worker has confirmed its outcome")
		return
	}
	inst := w.instance
	send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst, Pull: f.Pull})
}

// projectDir validates dir off the coordinator lock. The caller holds a
// launch slot until this returns, which bounds blocked checks to
// maxLaunches; shutdown abandons a blocked check rather than waiting.
func (co *coordinator) projectDir(dir string) (string, error) {
	type result struct {
		cwd string
		err error
	}
	done := make(chan result, 1)
	resolve := co.resolveDir
	go func() {
		cwd, err := resolve(dir)
		done <- result{cwd, err}
	}()
	select {
	case r := <-done:
		return r.cwd, r.err
	case <-co.ctx.Done():
		return "", co.ctx.Err()
	}
}

func (co *coordinator) runLaunch(c *client, f Frame, id string) {
	defer func() {
		co.mu.Lock()
		delete(co.startingIDs, f.RequestID)
		delete(co.startingSessions, f.SessionID)
		co.mu.Unlock()
	}()
	requestID := f.ID
	ref := pendingRef{instanceID: id}
	var receiptErr error
	if co.receipts != nil {
		receiptErr = co.receipts.check(f.RequestID, time.Now())
	}
	var (
		cwd     string
		err     error
		refusal *Error
	)
	if receiptErr == nil {
		cwd, err = co.projectDir(f.CWD)
	}
	if receiptErr == nil && err == nil && c.peer {
		answer := f.Trust
		// A peer that can't answer trust_required is never refused with it.
		if answer == "" && !c.answersTrust {
			answer = TrustNo
		}
		outside := co.unsandboxed || f.Type == TypeStartUnsafeInstance
		refusal = co.checkPeerStart(c.ctx, PeerStart{Directory: cwd, SessionID: f.SessionID, Trust: answer, Unsafe: outside})
		if refusal == nil {
			refusal = co.settleTrust(cwd, answer)
		}
	}
	reply := Frame{ID: requestID, RequestID: f.RequestID, Pull: f.Pull}

	co.mu.Lock()
	co.validating--
	if c.pending[requestID] != ref {
		co.mu.Unlock()
		return
	}
	if co.ctx.Err() != nil {
		delete(c.pending, requestID)
		replyError(c, reply, CodeUnavailable, "coordinator is shutting down")
		co.mu.Unlock()
		return
	}
	if receiptErr != nil {
		delete(c.pending, requestID)
		co.replyReceiptError(c, f, receiptErr)
		co.mu.Unlock()
		return
	}
	if err != nil {
		delete(c.pending, requestID)
		replyError(c, reply, CodeInvalidFrame, boundedText(err.Error()))
		co.mu.Unlock()
		return
	}
	if refusal != nil {
		delete(c.pending, requestID)
		replyError(c, reply, refusal.Code, refusal.Message)
		co.mu.Unlock()
		return
	}
	pl := newPendingLaunch(cwd, f.SessionID, f.Name, f.RequestID)
	pl.unsafe = co.unsandboxed || f.Type == TypeStartUnsafeInstance
	pl.linked = c.peer
	co.launches[id] = pl
	co.mu.Unlock()

	inst, receiptErr, err := co.spawn(id, pl)

	co.mu.Lock()
	defer co.mu.Unlock()
	if co.launches[id] == pl {
		delete(co.launches, id)
	}
	if c.pending[requestID] != ref {
		return
	}
	delete(c.pending, requestID)
	if receiptErr != nil {
		co.replyReceiptError(c, f, receiptErr)
		return
	}
	if err != nil {
		msg := boundedText(strings.ReplaceAll(err.Error(), pl.token, "[redacted]"))
		send(c.link, Frame{Type: TypeResponse, ID: requestID, RequestID: f.RequestID, InstanceID: id, Error: &Error{Code: CodeLaunchFailed, Message: msg}, Pull: f.Pull})
		return
	}
	send(c.link, Frame{Type: TypeResponse, ID: requestID, RequestID: f.RequestID, InstanceID: id, SessionID: inst.SessionID, Instance: &inst, Pull: f.Pull})
}

// checkPeerStart decides, off the coordinator lock, whether a peer may
// start or resume an instance here at all. Without a check nothing is
// started for a peer: a saved session's directory proves nothing, since an
// agent's sandbox can write the session store.
//
// ctx is the requesting client's. The check holds a directoryReads slot
// until it returns, even after ctx ends, so a check that never returns
// holds nothing else.
func (co *coordinator) checkPeerStart(ctx context.Context, start PeerStart) *Error {
	if co.peerStarts == nil {
		return &Error{Code: CodeUnauthorized, Message: "this node doesn't start instances for other machines"}
	}
	select {
	case co.directoryReads <- struct{}{}:
	default:
		return &Error{Code: CodeLimitExceeded, Message: "too many directory checks"}
	}
	ctx, cancel := context.WithTimeout(ctx, trustTimeout)
	defer cancel()
	done := make(chan error, 1)
	check := co.peerStarts
	go func() {
		defer func() { <-co.directoryReads }()
		done <- check(ctx, start)
	}()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		if co.ctx.Err() != nil {
			return &Error{Code: CodeUnavailable, Message: "coordinator is shutting down"}
		}
		return &Error{Code: CodeUnavailable, Message: "the check of this start timed out"}
	}
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok && e.Code != "" {
		return &Error{Code: e.Code, Message: boundedText(e.Message)}
	}
	return &Error{Code: CodeUnauthorized, Message: boundedText(err.Error())}
}

// settleTrust decides, off the coordinator lock, whether a peer's launch in
// dir may go ahead given its answer to a trust_required refusal. Nothing is
// recorded when it refuses, so the request may be sent again.
func (co *coordinator) settleTrust(dir, answer string) *Error {
	t := co.projectTrust
	if t == nil || t.Undecided == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(co.ctx, trustTimeout)
	defer cancel()
	undecided, err := t.Undecided(ctx, dir)
	if err != nil {
		return &Error{Code: CodeLaunchFailed, Message: boundedText("check project trust: " + err.Error())}
	}
	switch {
	case !undecided, answer == TrustNo:
		return nil
	case answer != TrustYes:
		return &Error{Code: CodeTrustRequired, Message: boundedText(dir + " holds project settings or extensions that this machine hasn't been told to trust")}
	case t.Grant == nil:
		return &Error{Code: CodeLaunchFailed, Message: "save project trust: this machine can't save trust"}
	}
	if err := t.Grant(ctx, dir); err != nil {
		return &Error{Code: CodeLaunchFailed, Message: boundedText("save project trust: " + err.Error())}
	}
	return nil
}

func newPendingLaunch(cwd, sessionID, name, requestID string) *pendingLaunch {
	return &pendingLaunch{token: rand.Text(), cwd: cwd, sessionID: sessionID, name: name, requestID: requestID, ready: make(chan Instance, 1), registered: make(chan struct{})}
}

// spawn records the launch receipt, then runs and supervises the launcher.
// The caller has added pl to co.launches and removes it afterwards.
func (co *coordinator) spawn(id string, pl *pendingLaunch) (inst Instance, receiptErr, err error) {
	if co.receipts != nil {
		pl.lifetime, receiptErr = co.receipts.create(pl.requestID, launchReceipt{
			InstanceID: id, CWD: pl.cwd, Generation: co.generation, TokenHash: sha256.Sum256([]byte(pl.token)), Unsafe: pl.unsafe,
		})
		if receiptErr != nil {
			return inst, receiptErr, nil
		}
	}
	inst, err = co.superviseLaunch(id, pl)
	return inst, nil, err
}

func (co *coordinator) replyReceiptError(c *client, f Frame, err error) {
	switch {
	case errors.Is(err, os.ErrExist), errors.Is(err, errExpiredLaunchIntent),
		errors.Is(err, errFutureLaunchIntent), errors.Is(err, errStaleLaunchIntent):
		// Registration may have completed while the receipt was being checked.
		for _, w := range co.workers {
			if w.instance.LaunchRequestID == f.RequestID {
				co.reconcileLaunch(c, f, w)
				return
			}
		}
	}
	switch {
	case errors.Is(err, os.ErrExist), errors.Is(err, errExpiredLaunchIntent):
		replyError(c, f, CodeOutcomeUnknown, "launch intent was recorded or is outside the receipt window; check the registry")
	case errors.Is(err, errFutureLaunchIntent), errors.Is(err, errStaleLaunchIntent):
		// No receipt exists and the durable cutoff proves none was pruned.
		replyError(c, f, CodeClockSkew, err.Error())
	case errors.Is(err, errReceiptLimit):
		replyError(c, f, CodeLimitExceeded, err.Error())
	default:
		replyError(c, f, CodeLaunchFailed, boundedText(err.Error()))
	}
}

// superviseLaunch runs the launcher and decides its outcome under co.mu.
// A timeout or shutdown first revokes the launch so register can no longer
// accept the token, and only then cancels the launcher; a worker that
// registered first is reported as started and its launch is never canceled
// before Ready closes.
func (co *coordinator) superviseLaunch(id string, pl *pendingLaunch) (Instance, error) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(co.ctx))
	defer cancel()
	launched := make(chan error, 1)
	co.wg.Go(func() {
		err := co.launch(ctx, LaunchRequest{InstanceID: id, LaunchRequestID: pl.requestID, Token: pl.token, CWD: pl.cwd, SessionID: pl.sessionID, Name: pl.name, Ready: pl.registered, Lifetime: pl.lifetime, Unsafe: pl.unsafe, Linked: pl.linked})
		if pl.lifetime != nil {
			err = errors.Join(err, pl.lifetime.Close())
		}
		launched <- err
	})
	timeout := co.launchTimeout
	if pl.sessionID != "" {
		timeout = resumeLaunchTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	running := launched
	var cause error
	for cause == nil {
		select {
		case inst := <-pl.ready:
			return inst, nil
		case err := <-running:
			running = nil
			if err != nil {
				cause = fmt.Errorf("launch worker: %w", err)
			}
		case <-timer.C:
			cause = errors.New("worker did not register before deadline")
		case <-co.ctx.Done():
			cause = fmt.Errorf("launch worker: %w", co.ctx.Err())
		}
	}

	co.mu.Lock()
	if co.launches[id] != pl {
		co.mu.Unlock()
		// register sends on ready before releasing co.mu.
		return <-pl.ready, nil
	}
	delete(co.launches, id)
	co.stopping++
	co.mu.Unlock()
	cancel()
	if running != nil {
		if err := <-running; err != nil {
			cause = errors.Join(cause, fmt.Errorf("stop launch: %w", err))
		}
	}
	co.mu.Lock()
	co.stopping--
	co.mu.Unlock()
	return Instance{}, cause
}

// forward routes a targeted command under a fresh route ID so client request
// IDs never reach workers and cannot collide across clients. The worker sees
// the authenticated client identity, the explicit target, and the client's
// correlation ID, which identifies the request but authorizes nothing. A
// failed enqueue is definitive non-delivery; once queued, a lost link makes
// the outcome unknown.
func (co *coordinator) forward(c *client, f Frame, cmd json.RawMessage) bool {
	if f.InstanceID == "" {
		replyError(c, f, CodeInvalidFrame, "instance_id required")
		return false
	}
	w := co.workers[f.InstanceID]
	if w == nil {
		replyError(c, f, CodeNotFound, "instance not found")
		return false
	}
	if w.link == nil {
		replyError(c, f, CodeUnavailable, "worker is not connected")
		return false
	}
	if e := admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, InstanceID: f.InstanceID, Error: e})
		return false
	}
	routeID := uuid.NewString()
	err := w.link.Send(Frame{
		Type:       TypeCommand,
		ID:         routeID,
		InstanceID: w.instance.ID,
		SessionID:  w.instance.SessionID,
		ClientID:   c.identity,
		RequestID:  f.RequestID,
		Command:    cmd,
	})
	if err != nil {
		code := CodeUnavailable
		if errors.Is(err, ErrFrameTooLarge) {
			code = CodeLimitExceeded
		}
		replyError(c, f, code, "command not delivered")
		return false
	}
	w.routes[routeID] = route{client: c, requestID: f.ID, correlationID: f.RequestID}
	c.pending[f.ID] = pendingRef{instanceID: w.instance.ID, routeID: routeID}
	return true
}

func (co *coordinator) handleWorker(w *worker, f Frame) {
	co.mu.Lock()
	defer co.mu.Unlock()
	id := w.instance.ID
	switch f.Type {
	case TypePong:
		w.lastPong = time.Now()
	case TypeResponse:
		if w.restartRoute == f.ID {
			w.restartRoute = ""
			w.restarting = shutdownAccepted(f)
		}
		r, ok := w.routes[f.ID]
		if !ok {
			return
		}
		delete(w.routes, f.ID)
		delete(r.client.pending, r.requestID)
		send(r.client.link, Frame{Type: TypeResponse, ID: r.requestID, RequestID: r.correlationID, InstanceID: id, Result: f.Result, Error: f.Error})
	case TypeEvent:
		if !isObject(f.Event) {
			send(w.link, Frame{Type: TypeResponse, ID: f.ID, Error: &Error{Code: CodeInvalidFrame, Message: "event object required"}})
			return
		}
		w.instance.LastActivity = time.Now().UTC()
		// A worker labels events from a newly switched session before its
		// register update arrives, so its own session ID wins.
		session := cmp.Or(f.SessionID, w.instance.SessionID)
		co.broadcast(Frame{Type: TypeEvent, InstanceID: id, SessionID: session, Position: f.Position, Event: f.Event})
		if provider := clearedUsageLimit(f.Event); provider != "" {
			co.wakeUsageLimited(w, provider)
		}
	case TypeRunCommand:
		if e := co.startRemoteLocked(f, nil, w); e != nil {
			send(w.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
		}
	case TypeCancelCommand, TypeCommandAck:
		controlRemoteLocked(w.remoteCommands[f.ID], f)
	case TypeRegister:
		if f.Instance == nil || f.Instance.ID != id {
			send(w.link, Frame{Type: TypeResponse, ID: f.ID, Error: &Error{Code: CodeConflict, Message: "instance mismatch"}})
			return
		}
		if w.instance.SessionID != f.Instance.SessionID || w.firstPrompt == "" {
			w.firstPrompt = f.Instance.FirstPrompt
		}
		w.sessionName = f.Instance.SessionName
		w.name = f.Instance.Name
		w.instance.SessionID = f.Instance.SessionID
		w.buildID = cmp.Or(w.buildID, f.Instance.BuildID)
		if f.Instance.State != "" {
			w.instance.State = f.Instance.State
			w.instance.StateDetail = f.Instance.StateDetail
		}
		w.instance.PendingInputs = f.Instance.PendingInputs
		if f.Instance.LastActivity.After(w.instance.LastActivity) {
			w.instance.LastActivity = f.Instance.LastActivity
		}
		co.recordRunning(w)
		inst := w.instance
		if f.ID != "" {
			send(w.link, Frame{Type: TypeResponse, ID: f.ID, InstanceID: id, Instance: &inst})
		}
		co.broadcast(Frame{Type: TypeInstanceUpdate, InstanceID: id, SessionID: inst.SessionID, Instance: &inst})
		co.broadcast(Frame{Type: TypeEvent, InstanceID: id, SessionID: inst.SessionID, Instance: &inst})
	default:
		send(w.link, Frame{Type: TypeResponse, ID: f.ID, Error: &Error{Code: CodeInvalidFrame, Message: "unexpected frame type"}})
	}
}

var usageLimitClearedType = []byte(`"usage_limit_cleared"`)

// clearedUsageLimit returns the provider a usage_limit_cleared event names.
// The byte check skips decoding every other event.
func clearedUsageLimit(event json.RawMessage) string {
	if !bytes.Contains(event, usageLimitClearedType) {
		return ""
	}
	var e struct {
		Type     string `json:"type"`
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal(event, &e); err != nil || e.Type != "usage_limit_cleared" {
		return ""
	}
	return e.Provider
}

// wakeUsageLimited retries the other runs asleep on provider's usage limit
// now that from got a reply from it. A user who resets a limit early then
// only has to retry one instance. Caller holds co.mu.
func (co *coordinator) wakeUsageLimited(from *worker, provider string) {
	var cmd json.RawMessage
	for _, w := range co.workers {
		if w == from || w.link == nil || w.instance.State != StateUsageLimited || w.instance.StateDetail.Provider != provider {
			continue
		}
		if cmd == nil {
			var err error
			cmd, err = json.Marshal(map[string]any{"type": "wake_usage_limit", "args": map[string]string{"provider": provider}})
			if err != nil {
				logf("encode usage limit wake: %v", err)
				return
			}
		}
		// Nothing routes the reply, so the worker's response is dropped.
		if err := w.link.Send(Frame{Type: TypeCommand, ID: uuid.NewString(), InstanceID: w.instance.ID, SessionID: w.instance.SessionID, Command: cmd}); err != nil {
			logf("wake %s after %s usage limit reset: %v", w.instance.ID, provider, err)
		}
	}
}

func shutdownAccepted(f Frame) bool {
	var result struct {
		OK bool `json:"ok"`
	}
	return f.Error == nil && json.Unmarshal(f.Result, &result) == nil && result.OK
}

// broadcast runs under co.mu so replies and subscription changes are ordered
// with the events they expose. Reuse the encoding across recipients.
func (co *coordinator) broadcast(f Frame) {
	if f.Type == TypeInstanceUpdate {
		f.Generation = co.generation
	}
	var data [32][]byte
	var errs [32]error
	for _, c := range co.clients {
		_, attached := c.subs[f.InstanceID]
		if (f.Type == TypeInstanceUpdate && !c.watching) || (f.Type != TypeInstanceUpdate && !attached) {
			continue
		}
		var key int
		if f.Type == TypeInstanceUpdate && f.Instance != nil {
			if c.instancePrompts {
				key |= 1
			}
			if c.instanceBuild {
				key |= 2
			}
			if c.instanceNames {
				key |= 4
			}
			if c.instanceRename {
				key |= 8
			}
		}
		if f.Instance != nil && c.peer && !co.isolated {
			key |= 16
		}
		if data[key] == nil && errs[key] == nil {
			frame := f
			if key&15 != 0 {
				if w := co.workers[f.InstanceID]; w != nil {
					frame.Instance = new(co.instanceSummary(c, w))
				}
			}
			if key&16 != 0 {
				frame.Instance = new(co.peerView(c, *frame.Instance))
			}
			data[key], errs[key] = encodeOrLimit(frame)
		}
		queueFrame(c.link, data[key], errs[key])
	}
}

func (co *coordinator) instanceSummary(c *client, w *worker) Instance {
	inst := w.instance
	if c.instancePrompts {
		inst.FirstPrompt = w.firstPrompt
	}
	if c.instanceNames {
		inst.SessionName = w.sessionName
	}
	if c.instanceRename {
		inst.Name = w.name
	}
	if c.instanceBuild {
		inst.Outdated = buildOutdated(co.launchBuild, w.buildID)
	}
	return co.peerView(c, inst)
}

// peerView is inst as c may see it. Where nothing is isolated, every
// instance runs outside the sandbox whatever its launch asked for, so a
// peer sees each one as unsafe, as stopForPeerRestart treats it.
func (co *coordinator) peerView(c *client, inst Instance) Instance {
	if c.peer && !co.isolated {
		inst.Unsafe = true
	}
	return inst
}

// instances lists the local workers and, for a client that sees other
// nodes, their instances.
func (co *coordinator) instances(c *client) []Instance {
	list := make([]Instance, 0, len(co.workers))
	for _, w := range co.workers {
		list = append(list, co.instanceSummary(c, w))
	}
	if c.instanceNodes {
		for _, ri := range co.remotes {
			list = append(list, remoteSummary(c, ri))
		}
	}
	slices.SortFunc(list, func(a, b Instance) int { return cmp.Compare(a.ID, b.ID) })
	return list
}

func admit(c *client, requestID string) *Error {
	if _, dup := c.pending[requestID]; dup {
		return &Error{Code: CodeDuplicateID, Message: "request id already in flight"}
	}
	if len(c.pending) >= MaxPending {
		return &Error{Code: CodeTooManyPending, Message: fmt.Sprintf("at most %d requests may be in flight", MaxPending)}
	}
	return nil
}

// replyError refuses f. A start that continues a copied session carries the
// copy in f.Pull, so every refusal of it reports the copy.
func replyError(c *client, f Frame, code, msg string) {
	send(c.link, errorReply(f, code, msg))
}

// send queues f on link. A frame that outgrew MaxFrameBytes in transit, such
// as a worker reply after route-ID rewriting, is replaced by a limit error
// carrying the same routing fields, so a healthy peer stays connected and
// learns what it missed. Any other failure, including a slow consumer, closes
// link so the peer must resynchronize instead of missing a frame silently.
func send(link *Link, f Frame) {
	data, err := encodeOrLimit(f)
	queueFrame(link, data, err)
}

func encodeOrLimit(f Frame) ([]byte, error) {
	data, err := encodeFrame(f)
	if !errors.Is(err, ErrFrameTooLarge) {
		return data, err
	}
	return encodeFrame(Frame{
		Type:       f.Type,
		ID:         f.ID,
		RequestID:  f.RequestID,
		InstanceID: f.InstanceID,
		SessionID:  f.SessionID,
		Position:   f.Position,
		Error:      &Error{Code: CodeLimitExceeded, Message: f.Type + " exceeds frame limit"},
	})
}

func queueFrame(link *Link, data []byte, err error) {
	if err == nil {
		err = link.enqueue(data)
	}
	if err != nil {
		link.fail(err)
	}
}

// boundedText trims s to valid UTF-8 within maxTextBytes so it survives the
// peer's frame validation.
func boundedText(s string) string {
	return clipText(s, maxTextBytes)
}

// clipText trims s to valid UTF-8 within limit bytes.
func clipText(s string, limit int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "")
	}
	return s
}

func logf(format string, args ...any) {
	if _, err := fmt.Fprintf(os.Stderr, "tau coordinator: "+format+"\n", args...); err != nil {
		return
	}
}
