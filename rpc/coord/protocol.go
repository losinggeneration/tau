// Package coord implements the local multi-instance coordinator and its
// JSONL wire protocol.
package coord

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	// Version is the coordinated protocol version negotiated in hello.
	Version = 1
	// MaxFrameBytes bounds one encoded frame, including its newline.
	MaxFrameBytes = 1 << 20
	// MaxPending bounds in-flight requests per client connection.
	MaxPending = 128
)

// Frame types.
const (
	TypeHello         = "hello"
	TypeWelcome       = "welcome"
	TypeListInstances = "list_instances"
	// TypeListNodes reports the coordinator's own node, then each configured
	// node. Only a response to it carries Nodes.
	TypeListNodes = "list_nodes"
	// TypeSyncProject pushes a project directory to a node, or fetches the
	// node's captured changes back. Only a response to it carries Sync.
	TypeSyncProject      = "sync_project"
	TypeSessionDirectory = "session_directory"
	TypeLocateSession    = "locate_session"
	// TypeListSessions lists the sessions saved for a project. Only a
	// response to it carries Sessions.
	TypeListSessions     = "list_sessions"
	TypeWatchInstances   = "watch_instances"
	TypeUnwatchInstances = "unwatch_instances"
	TypeInstanceUpdate   = "instance_update"
	// TypeInstanceReplacement tells a client attached to a restarting worker
	// that it is going away. A second frame carries the replacement in Instance.
	TypeInstanceReplacement = OperationInstanceReplacement
	TypeStartInstance       = "start_instance"
	// TypeStartUnsafeInstance starts an instance outside the sandbox. Only
	// the client socket accepts it, which sandboxed agents can't reach, and
	// a node from a peer it offers unsafe_on_node.
	TypeStartUnsafeInstance = "start_unsafe_instance"
	TypeAttach              = "attach"
	TypeDetach              = "detach"
	TypeCommand             = "command"
	TypeStopInstance        = "stop_instance"
	TypeResponse            = "response"
	TypeEvent               = "event"
	TypeRegister            = "register"
	TypePing                = "ping"
	TypePong                = "pong"
	// TypeRunCommand starts a command. Any number of command_update frames
	// with the same id come before its one response.
	TypeRunCommand = "run_command"
	// TypeCancelCommand stops the command whose run_command had this id. It
	// gets no reply of its own.
	TypeCancelCommand = "cancel_command"
	// TypeCommandUpdate reports progress of the run_command with this id.
	TypeCommandUpdate = "command_update"
	// TypeCommandAck says Acked more command_update frames for this id were
	// handled.
	TypeCommandAck = "command_ack"
)

// Actions a sync_project request may name.
const (
	SyncPush  = "push"
	SyncFetch = "fetch"
)

// OperationSavedSessionLaunch advertises that start_instance honors session_id.
const OperationSavedSessionLaunch = "start_saved_session"

// OperationInstancePrompts opts clients into prompt previews.
const OperationInstancePrompts = "instance_prompts"

// OperationInstanceNames opts clients into session names.
const OperationInstanceNames = "instance_names"

// OperationInstanceBuild opts local clients into the outdated indicator.
const OperationInstanceBuild = "instance_build"

// OperationInstanceReplacement opts clients into instance_replacement frames.
const OperationInstanceReplacement = "instance_replacement"

// OperationInstanceRename opts clients into instance names.
const OperationInstanceRename = "instance_rename"

// OperationInstanceNodes opts clients into instances on other nodes. A
// coordinator advertises it, and every operation added after it, only to
// clients whose hello carries it.
const OperationInstanceNodes = "instance_nodes"

// OperationNodeStart advertises starts of new instances on another node. A
// coordinator sends it to a client that opted into instance_nodes: it reads
// no_sync and trust on a start_instance that names a node and answers with
// the sync report. A node sends it to a peer: it starts new instances for
// the peer and reads trust. In a hello, from a client or a peer, it says the
// sender can answer trust_required; a start from a sender without it that
// carries no trust is launched as if it had answered TrustNo.
const OperationNodeStart = "start_on_node"

// OperationNodeSessions advertises saved sessions across nodes. A
// coordinator sends it to a client that opted into instance_nodes: it
// answers list_sessions with all_nodes from this machine and every node,
// and copies a saved session for a start_instance with session_node. A node
// sends it to a peer: it answers the peer's list_sessions with all_nodes,
// adding parent_node to each summary.
const OperationNodeSessions = "node_sessions"

// OperationNodeUnsafe advertises instances and commands outside the
// sandbox on another node. A node sends it to a peer whose link isn't
// restricted when it checks peer starts: it starts instances outside the
// sandbox for the peer, lets it control them, and runs its commands outside
// the sandbox. A coordinator sends it to a client that opted into
// instance_nodes when nodes are configured: it relays unsafe starts,
// control of unsafe instances and unsafe commands to the nodes that offer
// them. No hello carries it.
const OperationNodeUnsafe = "unsafe_on_node"

// OperationStopInSession advertises stop_instance with session_id as a
// stop that only ends the instance while it runs that session, and refuses
// with CodeConflict otherwise; restart makes it a restart. A coordinator
// sends it to a client that opted into instance_nodes, and a node sends it
// to a peer. A coordinator without it reads any stop_instance with
// session_id as a restart and refuses restart.
const OperationStopInSession = "stop_in_session"

// LocalNodeName names, wherever a node name is accepted, the machine of the
// coordinator that reads it. No configured node may use it.
const LocalNodeName = "local"

// Answers to a trust_required refusal.
const (
	TrustYes = "yes"
	TrustNo  = "no"
)

// MaxInstanceNameBytes bounds a user-assigned instance name.
const MaxInstanceNameBytes = 128

// MaxInstancePromptBytes bounds a preview before JSON escaping.
const MaxInstancePromptBytes = 256

// Connection roles advertised in hello.
const (
	RoleClient = "client"
	RoleWorker = "worker"
	// RolePeer is another node's coordinator. It sees only this node and
	// its own instances. It may list nodes, run commands, list, watch,
	// attach to, command and stop instances that run in the sandbox, start
	// instances in the sandbox, and list and resume saved sessions; anything
	// else is refused as unauthorized. A peer offered unsafe_on_node may also
	// start, control and run commands outside the sandbox.
	RolePeer = "peer"
)

// Worker states reported in Instance summaries.
const (
	// StateAwaitingUser means the run finished and it's the user's turn.
	StateAwaitingUser = "awaiting_user"
	// StateWorking means a run is active, or a plugin expects to start the next
	// one. StateDetail.Message then says what it's waiting for.
	StateWorking = "working"
	// StateNeedsInput means a run is blocked on a dialog answer.
	StateNeedsInput = "needs_input"
	// StateUsageLimited means a run is asleep until a provider quota resets.
	// Switching models wakes it early.
	StateUsageLimited = "usage_limited"
	// StateRetrying means a run is backing off after a provider failure.
	StateRetrying = "retrying"
	StatePaused   = "paused"
	// StateError means the last run failed and won't continue on its own.
	StateError = "error"
)

// StateDetail explains the current State. Fields apply only to some states.
type StateDetail struct {
	Provider    string    `json:"provider,omitempty"`
	ResetsAt    time.Time `json:"resets_at,omitzero"`
	Attempt     int       `json:"attempt,omitempty"`
	MaxAttempts int       `json:"max_attempts,omitempty"`
	Target      string    `json:"target,omitempty"`
	Message     string    `json:"message,omitempty"`
}

// Worker link states are separate from the agent lifecycle.
const (
	LinkConnected    = "connected"
	LinkDisconnected = "disconnected"
	LinkExited       = "exited"
	// LinkUnreachable marks a remote instance whose node can't be reached.
	LinkUnreachable = "unreachable"
)

// Error codes.
const (
	CodeInvalidFrame       = "invalid_frame"
	CodeUnsupportedVersion = "unsupported_version"
	CodeInvalidRole        = "invalid_role"
	CodeUnauthorized       = "unauthorized"
	CodeNotFound           = "not_found"
	CodeDuplicateID        = "duplicate_id"
	CodeTooManyPending     = "too_many_pending"
	CodeLimitExceeded      = "limit_exceeded"
	CodeLaunchFailed       = "launch_failed"
	CodeUnavailable        = "unavailable"
	CodeOutcomeUnknown     = "outcome_unknown"
	CodeResyncRequired     = "resync_required"
	CodeWorkerLinkLost     = "worker_link_lost"
	// CodeNodeLinkLost ends a subscription to a remote instance when its
	// node's link drops.
	CodeNodeLinkLost = "node_link_lost"
	CodeConflict     = "conflict"
	CodeBusy         = "busy"
	CodeSyncFailed   = "sync_failed"
	// CodeClockSkew definitely refuses a launch request ID whose timestamp is
	// outside the receipt window although it was never recorded. Nothing was
	// started; a new ID from a corrected clock may be used.
	CodeClockSkew = "clock_skew"
	// CodeCommandFailed reports a command that couldn't be started.
	CodeCommandFailed = "command_failed"
	// CodeTrustRequired refuses a start on another node whose project holds
	// resources that need a trust decision that machine hasn't made. Nothing
	// was launched. Send the start again with trust set. Only a client or
	// peer whose hello listed start_on_node is ever refused with it.
	CodeTrustRequired = "trust_required"
	// CodeCopyFailed reports a saved session that couldn't be copied to the
	// machine a start_instance with session_node continues it on.
	CodeCopyFailed = "copy_failed"
)

// Stages a command_update may report.
const (
	CommandQueued  = "queued"
	CommandSyncing = "syncing"
	CommandRunning = "running"
)

// Reasons a command ended early.
const (
	InterruptTimeout   = "timeout"
	InterruptCancelled = "cancelled"
	InterruptLinkLost  = "link_lost"
)

const (
	// MaxCommandBytes bounds a command line.
	MaxCommandBytes = 32 << 10
	// MaxCommandResults bounds the result files one command may name.
	MaxCommandResults = 16
	// MaxResultPathBytes bounds one result file's path.
	MaxResultPathBytes = 1024
	// MaxResultFileBytes bounds one result file. It matches the limit for
	// an inline attachment.
	MaxResultFileBytes = 16 << 20
	// MaxResultTotalBytes bounds one command's result files together.
	MaxResultTotalBytes = 64 << 20
	// CommandChunkBytes bounds the output or file data in one
	// command_update frame.
	CommandChunkBytes = 32 << 10
	// CommandWindow bounds a command's unacknowledged command_update frames.
	CommandWindow = 16
)

const (
	// MaxOperations bounds the operations a hello or welcome may carry.
	MaxOperations = 64
	// MaxListedInstances bounds the instances one frame may carry.
	MaxListedInstances = 256
	// MaxListedSessions bounds the saved sessions one frame may carry.
	MaxListedSessions = 256
)

const (
	maxIDBytes         = 256
	maxTextBytes       = 4096
	maxNodes           = maxPeers + 1
	maxNodeDetailBytes = 256
	maxSyncRoots       = 16
	maxSyncDropped     = 16
	maxCaptureBytes    = 64
)

var (
	// ErrInvalidFrame reports a malformed or out-of-bounds frame.
	ErrInvalidFrame = errors.New("invalid frame")
	// ErrFrameTooLarge reports a frame exceeding MaxFrameBytes.
	ErrFrameTooLarge = errors.New("frame too large")
)

// ValidRequestID reports whether id is a canonical UUIDv4. It grants no authority.
func ValidRequestID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.Version() == 4 && parsed.Variant() == uuid.RFC4122 && parsed.String() == id
}

// ValidLaunchRequestID reports whether id is a canonical UUIDv7.
func ValidLaunchRequestID(id string) bool {
	return !launchTime(id).IsZero()
}

func launchTime(id string) time.Time {
	u, err := uuid.Parse(id)
	if err != nil || u.Version() != 7 || u.Variant() != uuid.RFC4122 || u.String() != id {
		return time.Time{}
	}
	sec, ns := u.Time().UnixTime()
	return time.Unix(sec, ns)
}

// ValidCapture reports whether name may name a captured snapshot on a
// sync_project fetch: at most 64 bytes of ASCII letters, digits and hyphens.
// The empty name, meaning the newest snapshot, is valid.
func ValidCapture(name string) bool {
	if len(name) > maxCaptureBytes {
		return false
	}
	for i := range len(name) {
		switch c := name[i]; {
		case '0' <= c && c <= '9', 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', c == '-':
		default:
			return false
		}
	}
	return true
}

// ValidOperationRequestID checks the correlation ID for a client operation.
func ValidOperationRequestID(operation, id string) bool {
	if isStartType(operation) {
		return ValidLaunchRequestID(id)
	}
	return ValidRequestID(id)
}

// Frame is one JSONL message exchanged with the coordinator.
type Frame struct {
	Type       string          `json:"type"`
	ID         string          `json:"id,omitempty"`
	RequestID  string          `json:"request_id,omitempty"`
	Position   *Position       `json:"position,omitempty"`
	Version    int             `json:"version,omitempty"`
	Role       string          `json:"role,omitempty"`
	Generation string          `json:"generation,omitempty"`
	PID        int             `json:"pid,omitempty"`
	InstanceID string          `json:"instance_id,omitempty"`
	SessionID  string          `json:"session_id,omitempty"`
	CWD        string          `json:"cwd,omitempty"`
	ClientID   string          `json:"client_id,omitempty"`
	Token      string          `json:"token,omitempty"`
	Command    json.RawMessage `json:"command,omitempty"`
	Event      json.RawMessage `json:"event,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *Error          `json:"error,omitempty"`
	Instance   *Instance       `json:"instance,omitempty"`
	Instances  []Instance      `json:"instances,omitempty"`
	Nodes      []Node          `json:"nodes,omitempty"`
	Operations []string        `json:"operations,omitempty"`
	Limits     *Limits         `json:"limits,omitempty"`
	// CoordinatorTimeUnixMS is the coordinator's wall clock when it sent a
	// client welcome. Clients derive UUIDv7 launch IDs from it plus their own
	// monotonic elapsed time, so their wall clock does not matter.
	CoordinatorTimeUnixMS int64 `json:"coordinator_time_unix_ms,omitempty"`
	// Name labels the worker launched by start_instance.
	Name string `json:"name,omitempty"`
	// Node is the configured node a sync_project, run_command,
	// list_sessions or start_instance request is for. Empty means this
	// coordinator's own machine.
	Node   string `json:"node,omitempty"`
	Action string `json:"action,omitempty"`
	// Capture names the captured snapshot a sync_project fetch asks for.
	// Empty means the newest.
	Capture string      `json:"capture,omitempty"`
	Sync    *SyncReport `json:"sync,omitempty"`
	// Run is what a run_command request asks for.
	Run *CommandRun `json:"run,omitempty"`
	// Update is the payload of a command_update frame.
	Update *CommandUpdate `json:"update,omitempty"`
	// Outcome is how a command ended, on the response to run_command.
	Outcome *CommandOutcome `json:"outcome,omitempty"`
	// Acked counts command_update frames handled, on a command_ack frame.
	Acked int `json:"acked,omitempty"`
	// Sessions is the answer to list_sessions.
	Sessions []SessionSummary `json:"sessions,omitempty"`
	// NoSync starts an instance on another node in that node's directory as
	// it is. Only on a start_instance that names a node.
	NoSync bool `json:"no_sync,omitempty"`
	// Trust answers a trust_required refusal: TrustYes or TrustNo. Only on a
	// start_instance that names a node, or from a peer.
	Trust string `json:"trust,omitempty"`
	// AllNodes asks a list_sessions without node for every machine's
	// sessions: from a client, this machine's and every node's; from a peer,
	// this machine's with ParentNode filled. Without it a reply's summaries
	// never carry Node or ParentNode.
	AllNodes bool `json:"all_nodes,omitempty"`
	// SessionSources reports, on the reply to a client's all_nodes
	// list_sessions, each machine asked: LocalNodeName first, then the
	// nodes by name.
	SessionSources []SessionSource `json:"session_sources,omitempty"`
	// SessionNode names where the saved session a start_instance resumes is:
	// LocalNodeName or a configured node, other than where the instance
	// starts. The session is copied there first and the copy resumed. Only
	// on a start_instance with session_id, and never from a peer.
	SessionNode string `json:"session_node,omitempty"`
	// Pull reports the copy a start with session_node made, on every reply
	// once the copy exists, also when the start then failed.
	Pull *SessionPull `json:"pull,omitempty"`
	// Restart has a stop_instance with session_id save that session for a
	// restart, and keeps the instance listed until its replacement
	// registers. Only on a stop_instance with session_id, to a coordinator
	// that advertised stop_in_session.
	Restart bool `json:"restart,omitempty"`
	// Restricted marks a peer hello that arrived through a key limited to
	// node links. The link sets it, whatever the origin sent; the node then
	// keeps everything this link asks for inside the sandbox. Only on a hello
	// with role peer.
	Restricted bool `json:"restricted,omitempty"`
}

// SessionSource is one machine an all_nodes list_sessions asked. Error says
// why it contributed no sessions.
type SessionSource struct {
	Node  string `json:"node"`
	Error *Error `json:"error,omitempty"`
}

// SessionPull describes the copy of a saved session that a start continued.
type SessionPull struct {
	// From is where the session was: LocalNodeName or a configured node.
	From string `json:"from"`
	// Session is the copied session's ID and Copy the new session's.
	Session string `json:"session"`
	Copy    string `json:"copy"`
	// Running says an instance was working in the session, so the copy holds
	// what it had saved when the copy was made.
	Running bool  `json:"running,omitempty"`
	Bytes   int64 `json:"bytes,omitempty"`
}

func (p *SessionPull) validate() error {
	if len(p.From) > maxIDBytes || len(p.Session) > maxIDBytes || len(p.Copy) > maxIDBytes {
		return fmt.Errorf("%w: session copy field exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
	}
	if p.Bytes < 0 {
		return fmt.Errorf("%w: negative session copy size", ErrInvalidFrame)
	}
	return nil
}

// SessionSummary describes one saved session.
type SessionSummary struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	CWD  string `json:"cwd,omitempty"`
	// Created, LastModified and PinnedAt are timestamps as the session
	// store writes them.
	Created      string        `json:"created,omitempty"`
	LastModified string        `json:"last_modified,omitempty"`
	Model        string        `json:"model,omitempty"`
	Status       string        `json:"status,omitempty"`
	MessageCount int           `json:"message_count,omitempty"`
	FirstPrompt  string        `json:"first_prompt,omitempty"`
	Pinned       bool          `json:"pinned,omitempty"`
	PinnedAt     string        `json:"pinned_at,omitempty"`
	Tokens       SessionTokens `json:"tokens,omitzero"`
	ParentID     string        `json:"parent_id,omitempty"`
	// Node is where the session is saved: LocalNodeName or a configured
	// node. Only a reply to a client's all_nodes list_sessions sets it.
	Node string `json:"node,omitempty"`
	// ParentNode is the machine a copied session came from, as the machine
	// that made the copy names it. Only an all_nodes reply carries it.
	ParentNode string `json:"parent_node,omitempty"`
}

// SessionTokens counts the tokens a saved session used.
type SessionTokens struct {
	Input       int `json:"input,omitempty"`
	Output      int `json:"output,omitempty"`
	CachedInput int `json:"cached_input,omitempty"`
}

func (s *SessionSummary) validate() error {
	if s.MessageCount < 0 || s.Tokens.Input < 0 || s.Tokens.Output < 0 || s.Tokens.CachedInput < 0 {
		return fmt.Errorf("%w: negative session count", ErrInvalidFrame)
	}
	for _, v := range s.idFields() {
		if len(*v) > maxIDBytes {
			return fmt.Errorf("%w: session field exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
		}
	}
	if len(s.Name) > MaxInstancePromptBytes || len(s.FirstPrompt) > MaxInstancePromptBytes {
		return fmt.Errorf("%w: session name or prompt exceeds %d bytes", ErrInvalidFrame, MaxInstancePromptBytes)
	}
	if len(s.CWD) > maxTextBytes {
		return fmt.Errorf("%w: session cwd exceeds %d bytes", ErrInvalidFrame, maxTextBytes)
	}
	return nil
}

func (s *SessionSummary) idFields() []*string {
	return []*string{&s.ID, &s.Model, &s.Status, &s.ParentID, &s.Created, &s.LastModified, &s.PinnedAt, &s.Node, &s.ParentNode}
}

// BoundSessions returns the MaxListedSessions most recently modified of
// sessions, newest first, with every field clipped to what a frame accepts.
// It doesn't modify sessions.
func BoundSessions(sessions []SessionSummary) []SessionSummary {
	out := slices.Clone(sessions)
	slices.SortStableFunc(out, func(a, b SessionSummary) int { return cmp.Compare(b.LastModified, a.LastModified) })
	if len(out) > MaxListedSessions {
		out = out[:MaxListedSessions]
	}
	for i := range out {
		s := &out[i]
		for _, v := range s.idFields() {
			*v = clipText(*v, maxIDBytes)
		}
		s.Name = clipText(s.Name, MaxInstancePromptBytes)
		s.FirstPrompt = clipText(s.FirstPrompt, MaxInstancePromptBytes)
		s.CWD = clipText(s.CWD, maxTextBytes)
		s.MessageCount = max(s.MessageCount, 0)
		s.Tokens.Input = max(s.Tokens.Input, 0)
		s.Tokens.Output = max(s.Tokens.Output, 0)
		s.Tokens.CachedInput = max(s.Tokens.CachedInput, 0)
	}
	return out
}

// CommandRun describes the command a run_command request starts.
type CommandRun struct {
	// Command is a shell command line.
	Command string `json:"command"`
	// TimeoutMS ends the command after this long. Zero means no timeout.
	TimeoutMS int64 `json:"timeout_ms,omitempty"`
	// Results names files, relative to the project directory, to send back
	// when the command ends.
	Results []string `json:"results,omitempty"`
	// NoSync runs against what the node already has.
	NoSync bool `json:"no_sync,omitempty"`
	// Merge sends standard error with standard output, in the order the
	// command wrote them.
	Merge bool `json:"merge,omitempty"`
	// Unsafe runs the command outside the sandbox. Only a client may ask for
	// it, and only of a node that offers unsafe_on_node.
	Unsafe bool `json:"unsafe,omitempty"`
}

// CommandUpdate is one step of a running command.
type CommandUpdate struct {
	Stage string `json:"stage,omitempty"`
	// Ahead counts the commands queued or running before this one, with
	// stage queued.
	Ahead  int    `json:"ahead,omitempty"`
	Stdout []byte `json:"stdout,omitempty"`
	Stderr []byte `json:"stderr,omitempty"`
	// File names the result file that Data continues. A frame with File and
	// no Data starts an empty file.
	File string `json:"file,omitempty"`
	Data []byte `json:"data,omitempty"`
}

// CommandOutcome is how a command ended.
type CommandOutcome struct {
	// ExitCode is the command's exit status, or -1 when a signal ended it.
	ExitCode   int   `json:"exit_code"`
	DurationMS int64 `json:"duration_ms"`
	// Interrupted says why the command was ended early; empty when it ran
	// to completion.
	Interrupted string        `json:"interrupted,omitempty"`
	Files       []CommandFile `json:"files,omitempty"`
	// Sync reports the sync that ran before the command.
	Sync *SyncReport `json:"sync,omitempty"`
}

// CommandFile is the fate of one requested result file.
type CommandFile struct {
	Path string `json:"path"`
	Size int64  `json:"size,omitempty"`
	// Error says why the file wasn't sent.
	Error string `json:"error,omitempty"`
}

// ValidResultPath reports whether path may name a result file: a clean,
// local, relative path of at most MaxResultPathBytes of valid UTF-8 without
// control characters, and not inside a .git directory at the top.
func ValidResultPath(path string) bool {
	if path == "" || len(path) > MaxResultPathBytes || !utf8.ValidString(path) || strings.ContainsFunc(path, unicode.IsControl) {
		return false
	}
	if path == "." || !filepath.IsLocal(path) || filepath.ToSlash(filepath.Clean(path)) != path {
		return false
	}
	// Case-insensitive file systems treat .GIT as .git.
	top, _, _ := strings.Cut(path, "/")
	return !strings.EqualFold(top, ".git")
}

func (r *CommandRun) validate() error {
	if len(r.Command) > MaxCommandBytes {
		return fmt.Errorf("%w: command exceeds %d bytes", ErrInvalidFrame, MaxCommandBytes)
	}
	if r.TimeoutMS < 0 {
		return fmt.Errorf("%w: negative command timeout", ErrInvalidFrame)
	}
	if len(r.Results) > MaxCommandResults {
		return fmt.Errorf("%w: more than %d result files", ErrInvalidFrame, MaxCommandResults)
	}
	// A path named twice would arrive as two copies that the requester can't
	// tell from one file in two chunks.
	seen := make(map[string]struct{}, len(r.Results))
	for _, p := range r.Results {
		if !ValidResultPath(p) {
			return fmt.Errorf("%w: invalid result file path %.64q", ErrInvalidFrame, p)
		}
		if _, dup := seen[p]; dup {
			return fmt.Errorf("%w: result file %.64q is named twice", ErrInvalidFrame, p)
		}
		seen[p] = struct{}{}
	}
	return nil
}

func (u *CommandUpdate) validate() error {
	if len(u.Stage) > maxIDBytes {
		return fmt.Errorf("%w: command stage exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
	}
	if u.Ahead < 0 {
		return fmt.Errorf("%w: negative queue position", ErrInvalidFrame)
	}
	if len(u.Stdout) > CommandChunkBytes || len(u.Stderr) > CommandChunkBytes || len(u.Data) > CommandChunkBytes {
		return fmt.Errorf("%w: command chunk exceeds %d bytes", ErrInvalidFrame, CommandChunkBytes)
	}
	if u.File != "" && !ValidResultPath(u.File) {
		return fmt.Errorf("%w: invalid result file path %.64q", ErrInvalidFrame, u.File)
	}
	return nil
}

func (o *CommandOutcome) validate() error {
	if o.DurationMS < 0 {
		return fmt.Errorf("%w: negative command duration", ErrInvalidFrame)
	}
	if len(o.Interrupted) > maxIDBytes {
		return fmt.Errorf("%w: interruption reason exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
	}
	if len(o.Files) > MaxCommandResults {
		return fmt.Errorf("%w: more than %d result files", ErrInvalidFrame, MaxCommandResults)
	}
	for _, f := range o.Files {
		if !ValidResultPath(f.Path) {
			return fmt.Errorf("%w: invalid result file path %.64q", ErrInvalidFrame, f.Path)
		}
		if f.Size < 0 {
			return fmt.Errorf("%w: negative result file size", ErrInvalidFrame)
		}
		if len(f.Error) > maxTextBytes {
			return fmt.Errorf("%w: result file error exceeds %d bytes", ErrInvalidFrame, maxTextBytes)
		}
	}
	if o.Sync != nil {
		return o.Sync.validate()
	}
	return nil
}

// SyncReport is the result of one sync_project request.
type SyncReport struct {
	Roots      []SyncRoot `json:"roots"`
	DurationMS int64      `json:"duration_ms"`
}

// SyncRoot describes what a sync did for one directory.
type SyncRoot struct {
	Directory string   `json:"directory"`
	Target    string   `json:"target"`
	Snapshot  string   `json:"snapshot,omitempty"`
	Files     int      `json:"files,omitempty"`
	Bytes     int64    `json:"bytes,omitempty"`
	Unchanged bool     `json:"unchanged,omitempty"`
	Captured  string   `json:"captured,omitempty"`
	Dropped   []string `json:"dropped,omitempty"`
	Fetched   string   `json:"fetched,omitempty"`
	// Kept names where the node kept commits of its own that a push moved
	// its branch away from.
	Kept string `json:"kept,omitempty"`
}

func (r *SyncReport) validate() error {
	if r.DurationMS < 0 {
		return fmt.Errorf("%w: negative sync duration", ErrInvalidFrame)
	}
	if len(r.Roots) > maxSyncRoots {
		return fmt.Errorf("%w: more than %d sync roots", ErrInvalidFrame, maxSyncRoots)
	}
	for i := range r.Roots {
		if err := r.Roots[i].validate(); err != nil {
			return err
		}
	}
	return nil
}

func (r *SyncRoot) validate() error {
	if r.Files < 0 || r.Bytes < 0 {
		return fmt.Errorf("%w: negative sync count", ErrInvalidFrame)
	}
	if len(r.Directory) > maxTextBytes || len(r.Target) > maxTextBytes {
		return fmt.Errorf("%w: sync directory exceeds %d bytes", ErrInvalidFrame, maxTextBytes)
	}
	if len(r.Dropped) > maxSyncDropped {
		return fmt.Errorf("%w: more than %d dropped snapshots", ErrInvalidFrame, maxSyncDropped)
	}
	for _, s := range append([]string{r.Snapshot, r.Captured, r.Fetched, r.Kept}, r.Dropped...) {
		if len(s) > maxIDBytes {
			return fmt.Errorf("%w: sync field exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
		}
	}
	return nil
}

// Position identifies a point in one worker's event stream. Offset zero is
// the position before the first event, not a missing position.
type Position struct {
	InstanceID string `json:"instance_id"`
	Epoch      string `json:"epoch"`
	Offset     uint64 `json:"offset"`
}

// Limits describes the coordinator's negotiated resource budgets.
type Limits struct {
	FrameBytes         int   `json:"frame_bytes"`
	PendingRequests    int   `json:"pending_requests"`
	OutboundFrames     int   `json:"outbound_frames"`
	OutboundBytes      int   `json:"outbound_bytes"`
	Clients            int   `json:"clients"`
	Workers            int   `json:"workers"`
	ConcurrentLaunches int   `json:"concurrent_launches"`
	WriteTimeoutMS     int64 `json:"write_timeout_ms"`
	HandshakeTimeoutMS int64 `json:"handshake_timeout_ms"`
}

func protocolLimits() *Limits {
	return &Limits{FrameBytes: MaxFrameBytes, PendingRequests: MaxPending, OutboundFrames: maxQueuedFrames, OutboundBytes: maxQueuedBytes, Clients: maxClients, Workers: maxWorkers, ConcurrentLaunches: maxLaunches, WriteTimeoutMS: writeTimeout.Milliseconds(), HandshakeTimeoutMS: handshakeTimeout.Milliseconds()}
}

// Error is a structured protocol error.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// Error implements error so protocol errors can be matched with errors.As.
func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// Instance summarizes one registered worker.
type Instance struct {
	ID              string      `json:"instance_id"`
	Name            string      `json:"name,omitempty"`
	NodeID          string      `json:"node_id,omitempty"`
	CWD             string      `json:"cwd,omitempty"`
	SessionID       string      `json:"session_id,omitempty"`
	SessionName     string      `json:"session_name,omitempty"`
	FirstPrompt     string      `json:"first_prompt,omitempty"`
	BuildID         string      `json:"build_id,omitempty"`
	Outdated        bool        `json:"outdated,omitempty"`
	State           string      `json:"state,omitempty"`
	StateDetail     StateDetail `json:"state_detail,omitzero"`
	PID             int         `json:"pid,omitempty"`
	PendingInputs   int         `json:"pending_inputs,omitempty"`
	LaunchRequestID string      `json:"launch_request_id,omitempty"`
	LinkState       string      `json:"link_state,omitempty"`
	LastActivity    time.Time   `json:"last_activity,omitzero"`
	// Unsafe marks an instance started outside the sandbox. The coordinator
	// sets it from the launch; a worker can't claim it.
	Unsafe bool `json:"unsafe,omitempty"`
	// Node is the configured name of the node the instance runs on. Empty
	// means this coordinator's own machine.
	Node string `json:"node,omitempty"`
}

// Node link states.
const (
	NodeConnecting             = "connecting"
	NodeConnected              = "connected"
	NodeUnreachable            = "unreachable"
	NodeAuthFailed             = "auth_failed"
	NodeIncompatible           = "incompatible"
	NodeCoordinatorUnavailable = "coordinator_unavailable"
)

// Node describes one machine running a coordinator.
type Node struct {
	Name    string `json:"name"`
	NodeID  string `json:"node_id,omitempty"`
	Host    string `json:"host,omitempty"`
	OS      string `json:"os,omitempty"`
	Arch    string `json:"arch,omitempty"`
	Version string `json:"version,omitempty"`
	BuildID string `json:"build_id,omitempty"`
	State   string `json:"state,omitempty"`
	// Detail explains State briefly, such as why a node is unreachable.
	Detail      string    `json:"detail,omitempty"`
	LastContact time.Time `json:"last_contact,omitzero"`
	// Instances counts instances whose worker link is connected.
	Instances int  `json:"instances,omitempty"`
	Git       bool `json:"git,omitempty"`
	Sandbox   bool `json:"sandbox,omitempty"`
	// Local marks the answering coordinator's own node.
	Local bool `json:"local,omitempty"`
}

func (n *Node) validate() error {
	if n.Instances < 0 {
		return fmt.Errorf("%w: negative node instance count", ErrInvalidFrame)
	}
	for _, s := range []string{n.Name, n.NodeID, n.Host, n.OS, n.Arch, n.Version, n.BuildID, n.State} {
		if len(s) > maxIDBytes {
			return fmt.Errorf("%w: node field exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
		}
	}
	if len(n.Detail) > maxNodeDetailBytes {
		return fmt.Errorf("%w: node detail exceeds %d bytes", ErrInvalidFrame, maxNodeDetailBytes)
	}
	return nil
}

// boundNode clips every field to what validate accepts, so a long host name
// can't make the whole reply unreadable.
func boundNode(n Node) Node {
	for _, s := range []*string{&n.Name, &n.NodeID, &n.Host, &n.OS, &n.Arch, &n.Version, &n.BuildID, &n.State} {
		*s = clipText(*s, maxIDBytes)
	}
	n.Detail = clipText(n.Detail, maxNodeDetailBytes)
	n.Instances = max(n.Instances, 0)
	return n
}

// Active reports whether stopping the worker would interrupt a run.
func (i *Instance) Active() bool {
	if i.PendingInputs > 0 {
		return true
	}
	switch i.State {
	case StateWorking, StateNeedsInput, StateUsageLimited, StateRetrying, StatePaused:
		return true
	}
	return false
}

// StatusText describes the state for people.
func (i *Instance) StatusText() string {
	if i.PendingInputs > 0 {
		return fmt.Sprintf("needs input (%d)", i.PendingInputs)
	}
	d := i.StateDetail
	switch i.State {
	case StateAwaitingUser:
		return "awaiting user"
	case StateWorking:
		if d.Message != "" {
			return "working: " + d.Message
		}
	case StateNeedsInput:
		return "needs input"
	case StateUsageLimited:
		if d.ResetsAt.IsZero() {
			return "usage limit: " + d.Provider
		}
		return fmt.Sprintf("usage limit: %s, resets %s", d.Provider, d.ResetsAt.Local().Format("Mon Jan 2 15:04"))
	case StateRetrying:
		return fmt.Sprintf("retrying (%d/%d)", d.Attempt, d.MaxAttempts)
	case StatePaused:
		if d.Target == "" {
			return "paused"
		}
		return "paused: " + d.Target
	case StateError:
		if d.Message == "" {
			return "error"
		}
		return "error: " + d.Message
	case "":
		return "unknown"
	}
	return i.State
}

func decodeFrame(line []byte) (Frame, error) {
	var f Frame
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return Frame{}, fmt.Errorf("%w: %w", ErrInvalidFrame, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Frame{}, fmt.Errorf("%w: trailing data", ErrInvalidFrame)
	}
	if err := f.validate(); err != nil {
		return Frame{}, err
	}
	return f, nil
}

func isFrameType(t string) bool {
	switch t {
	case TypeHello, TypeWelcome, TypeListInstances, TypeListNodes, TypeSyncProject, TypeSessionDirectory, TypeLocateSession, TypeListSessions, TypeStartInstance, TypeStartUnsafeInstance, TypeAttach,
		TypeDetach, TypeCommand, TypeStopInstance, TypeResponse, TypeEvent, TypeRegister,
		TypeWatchInstances, TypeUnwatchInstances, TypeInstanceUpdate, TypeInstanceReplacement, TypePing, TypePong,
		TypeRunCommand, TypeCancelCommand, TypeCommandUpdate, TypeCommandAck:
		return true
	}
	return false
}

// isStartType reports whether t starts an instance, inside the sandbox or
// outside it.
func isStartType(t string) bool {
	return t == TypeStartInstance || t == TypeStartUnsafeInstance
}

func (f *Frame) validate() error {
	if !isFrameType(f.Type) {
		return fmt.Errorf("%w: unknown type %.32q", ErrInvalidFrame, f.Type)
	}
	for _, s := range []string{f.ID, f.Role, f.Generation, f.InstanceID, f.SessionID, f.ClientID, f.Token, f.RequestID, f.Node, f.Action, f.SessionNode} {
		if len(s) > maxIDBytes {
			return fmt.Errorf("%w: identifier exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
		}
	}
	if !ValidCapture(f.Capture) {
		return fmt.Errorf("%w: capture must be at most %d letters, digits or hyphens", ErrInvalidFrame, maxCaptureBytes)
	}
	if f.Trust != "" && f.Trust != TrustYes && f.Trust != TrustNo {
		return fmt.Errorf("%w: trust must be %s or %s", ErrInvalidFrame, TrustYes, TrustNo)
	}
	if (f.NoSync || f.Trust != "") && !isStartType(f.Type) {
		return fmt.Errorf("%w: no_sync and trust are only for start_instance", ErrInvalidFrame)
	}
	if f.Restricted && (f.Type != TypeHello || f.Role != RolePeer) {
		return fmt.Errorf("%w: restricted is only for a peer's hello", ErrInvalidFrame)
	}
	if f.AllNodes && (f.Type != TypeListSessions || f.Node != "") {
		return fmt.Errorf("%w: all_nodes is only for list_sessions without node", ErrInvalidFrame)
	}
	if f.Restart && (f.Type != TypeStopInstance || f.SessionID == "") {
		return fmt.Errorf("%w: restart only on a stop_instance with session_id", ErrInvalidFrame)
	}
	if f.SessionNode != "" && (!isStartType(f.Type) || f.SessionID == "") {
		return fmt.Errorf("%w: session_node is only for start_instance with session_id", ErrInvalidFrame)
	}
	if (f.Pull != nil || len(f.SessionSources) > 0) && f.Type != TypeResponse {
		return fmt.Errorf("%w: pull and session_sources are only for responses", ErrInvalidFrame)
	}
	if f.Pull != nil {
		if err := f.Pull.validate(); err != nil {
			return err
		}
	}
	if len(f.SessionSources) > maxNodes {
		return fmt.Errorf("%w: more than %d session sources", ErrInvalidFrame, maxNodes)
	}
	for _, s := range f.SessionSources {
		if len(s.Node) > maxIDBytes || (s.Error != nil && (len(s.Error.Code) > maxIDBytes || len(s.Error.Message) > maxTextBytes)) {
			return fmt.Errorf("%w: session source exceeds limits", ErrInvalidFrame)
		}
	}
	if f.Position != nil && (len(f.Position.InstanceID) > maxIDBytes || len(f.Position.Epoch) > maxIDBytes) {
		return fmt.Errorf("%w: event position exceeds limits", ErrInvalidFrame)
	}
	if len(f.CWD) > maxTextBytes {
		return fmt.Errorf("%w: cwd exceeds %d bytes", ErrInvalidFrame, maxTextBytes)
	}
	if len(f.Name) > MaxInstanceNameBytes {
		return fmt.Errorf("%w: instance name exceeds %d bytes", ErrInvalidFrame, MaxInstanceNameBytes)
	}
	if f.CoordinatorTimeUnixMS < 0 {
		return fmt.Errorf("%w: negative coordinator time", ErrInvalidFrame)
	}
	if f.Error != nil && (len(f.Error.Code) > maxIDBytes || len(f.Error.Message) > maxTextBytes) {
		return fmt.Errorf("%w: error exceeds limits", ErrInvalidFrame)
	}
	if len(f.Operations) > MaxOperations {
		return fmt.Errorf("%w: too many operations", ErrInvalidFrame)
	}
	for _, op := range f.Operations {
		if len(op) > maxIDBytes {
			return fmt.Errorf("%w: operation exceeds limit", ErrInvalidFrame)
		}
	}
	if f.Instance != nil {
		if err := f.Instance.validate(); err != nil {
			return err
		}
	}
	if len(f.Instances) > MaxListedInstances {
		return fmt.Errorf("%w: more than %d instances", ErrInvalidFrame, MaxListedInstances)
	}
	for i := range f.Instances {
		if err := f.Instances[i].validate(); err != nil {
			return err
		}
	}
	if len(f.Nodes) > maxNodes {
		return fmt.Errorf("%w: more than %d nodes", ErrInvalidFrame, maxNodes)
	}
	for i := range f.Nodes {
		if err := f.Nodes[i].validate(); err != nil {
			return err
		}
	}
	if len(f.Sessions) > MaxListedSessions {
		return fmt.Errorf("%w: more than %d sessions", ErrInvalidFrame, MaxListedSessions)
	}
	for i := range f.Sessions {
		if err := f.Sessions[i].validate(); err != nil {
			return err
		}
	}
	if f.Acked < 0 || f.Acked > CommandWindow {
		return fmt.Errorf("%w: acked must be between 0 and %d", ErrInvalidFrame, CommandWindow)
	}
	if f.Run != nil {
		if err := f.Run.validate(); err != nil {
			return err
		}
	}
	if f.Update != nil {
		if err := f.Update.validate(); err != nil {
			return err
		}
	}
	if f.Outcome != nil {
		if err := f.Outcome.validate(); err != nil {
			return err
		}
	}
	if f.Sync != nil {
		return f.Sync.validate()
	}
	return nil
}

func (i *Instance) validate() error {
	if i.PendingInputs < 0 {
		return fmt.Errorf("%w: negative pending input count", ErrInvalidFrame)
	}
	for _, s := range []string{i.ID, i.NodeID, i.Node, i.SessionID, i.State, i.LaunchRequestID, i.LinkState, i.BuildID, i.StateDetail.Provider, i.StateDetail.Target} {
		if len(s) > maxIDBytes {
			return fmt.Errorf("%w: instance identifier exceeds %d bytes", ErrInvalidFrame, maxIDBytes)
		}
	}
	if len(i.Name) > MaxInstanceNameBytes {
		return fmt.Errorf("%w: instance name exceeds %d bytes", ErrInvalidFrame, MaxInstanceNameBytes)
	}
	if len(i.FirstPrompt) > MaxInstancePromptBytes {
		return fmt.Errorf("%w: instance prompt exceeds %d bytes", ErrInvalidFrame, MaxInstancePromptBytes)
	}
	if len(i.SessionName) > MaxInstancePromptBytes {
		return fmt.Errorf("%w: instance session name exceeds %d bytes", ErrInvalidFrame, MaxInstancePromptBytes)
	}
	if len(i.StateDetail.Message) > MaxInstancePromptBytes {
		return fmt.Errorf("%w: instance state message exceeds %d bytes", ErrInvalidFrame, MaxInstancePromptBytes)
	}
	if len(i.CWD) > maxTextBytes {
		return fmt.Errorf("%w: instance cwd exceeds %d bytes", ErrInvalidFrame, maxTextBytes)
	}
	return nil
}

// ErrInvalidInstanceName reports an instance name NormalizeInstanceName
// refuses. Its errors also match ErrInvalidFrame.
var ErrInvalidInstanceName = fmt.Errorf("instance name must be one line of at most %d bytes", MaxInstanceNameBytes)

// NormalizeInstanceName collapses whitespace and rejects names that can't be
// displayed on one line or passed through a process environment.
func NormalizeInstanceName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", fmt.Errorf("%w: %w: it contains invalid characters", ErrInvalidFrame, ErrInvalidInstanceName)
	}
	if len(name) > MaxInstanceNameBytes {
		return "", fmt.Errorf("%w: %w", ErrInvalidFrame, ErrInvalidInstanceName)
	}
	return name, nil
}

func isObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}
