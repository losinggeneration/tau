package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofrs/flock"
	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/sandbox"
	rpcclient "github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
)

const (
	maxConfiguredNodes      = 16
	maxNodeDestinationBytes = 255
	maxNodeCommandBytes     = 1024
	// maxNodeFileBytes fits the largest valid list even when JSON escapes
	// every byte of every destination and command to six bytes.
	maxNodeFileBytes = 256 << 10
	nodesFileName    = "nodes.json"
	nodeLockRetry    = 10 * time.Millisecond
	// maxNodeMaxCommands bounds a node's max_commands setting by what a node
	// runs at once. The origin queues what doesn't fit.
	maxNodeMaxCommands = coord.MaxNodeCommands
)

var nodeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

var (
	errNodeExists   = errors.New("already exists")
	errTooManyNodes = fmt.Errorf("at most %d nodes are supported", maxConfiguredNodes)
	errNoNode       = errors.New("no node named")
)

// nodeConfig is one configured node.
type nodeConfig struct {
	Name        string `json:"name"`
	Destination string `json:"destination"`
	Command     string `json:"command,omitempty"`
	// AgentCommands allows agents on this machine to run commands on the
	// node.
	AgentCommands bool `json:"agent_commands,omitempty"`
	// MaxCommands bounds the commands this machine runs on the node at once.
	// Zero means one, which is saved as zero so the default stays absent.
	MaxCommands int `json:"max_commands,omitempty"`
}

// maxCommands returns how many commands this machine runs on n at once.
func (n nodeConfig) maxCommands() int {
	return max(n.MaxCommands, 1)
}

// peer returns n as the coordinator sees it.
func (n nodeConfig) peer() coord.Peer {
	return coord.Peer{
		Name:          n.Name,
		Destination:   n.Destination,
		Command:       n.Command,
		AgentCommands: n.AgentCommands,
		MaxCommands:   n.MaxCommands,
	}
}

// nodeSettings names the settings `tau node set` changes; nil leaves one as
// it is.
type nodeSettings struct {
	agentCommands *bool
	maxCommands   *int
}

type nodesFile struct {
	Nodes []nodeConfig `json:"nodes"`
}

// nodeStore keeps the configured nodes in nodes.json in the sandbox policy
// directory, one list per user. That directory is never writable inside a
// sandbox, so only Tau outside the sandbox changes the file, and the daemon
// rereads it when it changes.
type nodeStore struct {
	dir, path string

	mu       sync.Mutex
	snapshot os.FileInfo
	peers    []coord.Peer
}

func newNodeStore(policyDir string) *nodeStore {
	return &nodeStore{dir: policyDir, path: filepath.Join(policyDir, nodesFileName)}
}

func defaultNodeStore() (*nodeStore, error) {
	dir, err := sandbox.Dir()
	if err != nil {
		return nil, fmt.Errorf("locate node configuration: %w", err)
	}
	return newNodeStore(dir), nil
}

// daemonNodeList returns the daemon's source of configured nodes. A daemon
// that can't locate the policy directory still starts, with no nodes.
func daemonNodeList(policyDir func() (string, error)) coord.PeerListFunc {
	dir, err := policyDir()
	if err != nil {
		slog.Warn("nodes disabled: locate node configuration", "error", err)
		return func() ([]coord.Peer, error) { return nil, nil }
	}
	return newNodeStore(dir).Peers
}

// List returns the configured nodes in the order they were added.
func (s *nodeStore) List() ([]nodeConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes, _, err := s.read()
	return nodes, err
}

// Add appends n. It fails with errNodeExists when the name is taken and with
// errTooManyNodes when the list is full.
func (s *nodeStore) Add(ctx context.Context, n nodeConfig) error {
	if err := validateNode(n); err != nil {
		return err
	}
	return s.update(ctx, func(nodes []nodeConfig) ([]nodeConfig, error) {
		if slices.ContainsFunc(nodes, func(existing nodeConfig) bool { return existing.Name == n.Name }) {
			return nil, fmt.Errorf("node %s %w; remove it first with: tau node remove %s", n.Name, errNodeExists, n.Name)
		}
		if len(nodes) >= maxConfiguredNodes {
			return nil, errTooManyNodes
		}
		return append(slices.Clone(nodes), n), nil
	})
}

// Remove deletes the named node and reports whether it existed.
func (s *nodeStore) Remove(ctx context.Context, name string) (bool, error) {
	var found bool
	err := s.update(ctx, func(nodes []nodeConfig) ([]nodeConfig, error) {
		kept := slices.DeleteFunc(slices.Clone(nodes), func(n nodeConfig) bool { return n.Name == name })
		found = len(kept) != len(nodes)
		return kept, nil
	})
	return found, err
}

// Set changes the settings of the named node that settings names and
// returns the node as saved. It fails with errNoNode for an unknown node.
func (s *nodeStore) Set(ctx context.Context, name string, settings nodeSettings) (nodeConfig, error) {
	if m := settings.maxCommands; m != nil && (*m < 1 || *m > maxNodeMaxCommands) {
		return nodeConfig{}, fmt.Errorf("node %s: at most 1 to %d commands at once are supported", name, maxNodeMaxCommands)
	}
	var saved nodeConfig
	err := s.update(ctx, func(nodes []nodeConfig) ([]nodeConfig, error) {
		i := slices.IndexFunc(nodes, func(n nodeConfig) bool { return n.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("%w %q", errNoNode, name)
		}
		changed := slices.Clone(nodes)
		n := &changed[i]
		if settings.agentCommands != nil {
			n.AgentCommands = *settings.agentCommands
		}
		if settings.maxCommands != nil {
			n.MaxCommands = *settings.maxCommands
			if n.MaxCommands == 1 {
				n.MaxCommands = 0
			}
		}
		saved = *n
		return changed, nil
	})
	if err != nil {
		return nodeConfig{}, err
	}
	return saved, nil
}

// update applies change to the stored nodes while holding a lock every Tau
// process shares, so concurrent commands can't lose each other's changes.
// Readers skip the lock because saving replaces the file atomically.
func (s *nodeStore) update(ctx context.Context, change func([]nodeConfig) ([]nodeConfig, error)) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create node configuration directory: %w", err)
	}
	if _, err := s.checkDir(); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(s.dir, nodesFileName+".lock"), flock.SetPermissions(0o600))
	if _, err := lock.TryLockContext(ctx, nodeLockRetry); err != nil {
		return fmt.Errorf("lock node configuration: %w", err)
	}
	defer func() {
		if unlockErr := lock.Close(); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("unlock node configuration: %w", unlockErr))
		}
	}()
	nodes, _, err := s.read()
	if err != nil {
		return err
	}
	changed, err := change(nodes)
	if err != nil {
		return err
	}
	if slices.Equal(nodes, changed) {
		return nil
	}
	return s.save(changed)
}

// Peers returns the configured nodes for the coordinator, which calls it every
// few seconds. It checks the file each time and parses it again only when the
// file was replaced or modified.
func (s *nodeStore) Peers() ([]coord.Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, exists, err := s.stat()
	if err != nil || !exists {
		s.snapshot, s.peers = nil, nil
		return nil, err
	}
	if s.snapshot != nil && sameFileVersion(s.snapshot, info) {
		return slices.Clone(s.peers), nil
	}
	nodes, snapshot, err := s.read()
	if err != nil {
		s.snapshot, s.peers = nil, nil
		return nil, err
	}
	peers := make([]coord.Peer, 0, len(nodes))
	for _, n := range nodes {
		peers = append(peers, n.peer())
	}
	s.snapshot, s.peers = snapshot, peers
	return slices.Clone(peers), nil
}

func sameFileVersion(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// stat returns the node file's metadata without following a symlink, and
// whether the file exists.
func (s *nodeStore) stat() (os.FileInfo, bool, error) {
	exists, err := s.checkDir()
	if err != nil || !exists {
		return nil, false, err
	}
	info, err := os.Lstat(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("inspect node configuration: %w", err)
	}
	return info, true, nil
}

// checkDir reports whether the policy directory exists. It refuses a
// directory that a symlink or another user could redirect.
func (s *nodeStore) checkDir() (bool, error) {
	return checkPrivateDir(s.dir, "node configuration directory")
}

// checkPrivateDir reports whether dir exists. It refuses a directory that a
// symlink or another user could redirect. label names dir in errors.
func checkPrivateDir(dir, label string) (bool, error) {
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("inspect %s: %w", label, err)
	case info.Mode()&os.ModeSymlink != 0:
		return false, fmt.Errorf("%s %s is a symbolic link; it must be a real directory", label, dir)
	case !info.IsDir():
		return false, fmt.Errorf("%s %s is not a directory", label, dir)
	}
	if err := checkUserWritableOnly(dir, info); err != nil {
		return false, fmt.Errorf("%s: %w", label, err)
	}
	return true, nil
}

// checkUserWritableOnly refuses a path the current user doesn't own, or one
// that group or others can write.
func checkUserWritableOnly(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("%s is not owned by the current user", path)
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("%s has mode %o; group and others must not be able to write it", path, perm)
	}
	return nil
}

// read returns the stored nodes and the metadata of the file it parsed. A
// missing file is an empty list with no metadata. The daemon acts on this
// file, so it must be a regular file only the current user can change.
func (s *nodeStore) read() ([]nodeConfig, os.FileInfo, error) {
	exists, err := s.checkDir()
	if err != nil || !exists {
		return nil, nil, err
	}
	data, info, err := readPrivateFile(s.path, "node configuration", maxNodeFileBytes)
	if err != nil || info == nil {
		return nil, nil, err
	}
	nodes, err := decodeNodes(data)
	if err != nil {
		return nil, nil, fmt.Errorf("node configuration %s: %w", s.path, err)
	}
	return nodes, info, nil
}

// readPrivateFile reads path, which must be a regular file of at most limit
// bytes that only the current user can change, and returns its contents and
// the metadata of the file it read. A missing file returns no metadata.
// label names the file in errors.
func readPrivateFile(path, label string, limit int64) (_ []byte, _ os.FileInfo, err error) {
	// O_NONBLOCK keeps a FIFO from blocking the open. The type is checked on
	// the opened descriptor, so nothing can be swapped in after the check.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil, nil
	case errors.Is(err, syscall.ELOOP):
		return nil, nil, fmt.Errorf("%s %s is a symbolic link; it must be a regular file", label, path)
	case err != nil:
		return nil, nil, fmt.Errorf("open %s: %w", label, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", label, closeErr))
		}
	}()
	// The path may have been replaced since the caller's stat, so the
	// returned metadata must describe the file actually read.
	info, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("inspect %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s %s is not a regular file", label, path)
	}
	if err := checkUserWritableOnly(path, info); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", label, err)
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("%s %s is larger than %d bytes", label, path, limit)
	}
	return data, info, nil
}

func decodeNodes(data []byte) ([]nodeConfig, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f nodesFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse: unexpected data after the node list")
	}
	// An earlier build accepted more commands at once than a node runs, and
	// the file may be edited by hand. Such a value means as many as a node
	// runs, so one entry can't make every node unreadable.
	for i := range f.Nodes {
		f.Nodes[i].MaxCommands = min(f.Nodes[i].MaxCommands, maxNodeMaxCommands)
	}
	if err := validateNodes(f.Nodes); err != nil {
		return nil, err
	}
	return f.Nodes, nil
}

// save replaces the node file. It refuses an encoding that reading would
// reject, so a saved list always loads again.
func (s *nodeStore) save(nodes []nodeConfig) error {
	if nodes == nil {
		nodes = []nodeConfig{}
	}
	data, err := json.MarshalIndent(nodesFile{Nodes: nodes}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode node configuration: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxNodeFileBytes {
		return fmt.Errorf("node configuration would be %d bytes; at most %d are supported", len(data), maxNodeFileBytes)
	}
	if err := writeFileAtomic(s.path, data); err != nil {
		return fmt.Errorf("save node configuration: %w", err)
	}
	return nil
}

func validateNodes(nodes []nodeConfig) error {
	if len(nodes) > maxConfiguredNodes {
		return fmt.Errorf("lists %d nodes; at most %d are supported", len(nodes), maxConfiguredNodes)
	}
	seen := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if err := validateNode(n); err != nil {
			return err
		}
		if _, dup := seen[n.Name]; dup {
			return fmt.Errorf("node %s is listed more than once", n.Name)
		}
		seen[n.Name] = struct{}{}
	}
	return nil
}

func validateNodeName(name string) error {
	if !nodeNamePattern.MatchString(name) {
		return fmt.Errorf("node name %q must be up to 63 lowercase letters, digits, '.', '_', or '-', starting with a letter or digit", name)
	}
	if name == "local" {
		return errors.New(`node name "local" is reserved for this machine`)
	}
	return nil
}

func validateNode(n nodeConfig) error {
	if err := validateNodeName(n.Name); err != nil {
		return err
	}
	switch d := n.Destination; {
	case d == "":
		return fmt.Errorf("node %s needs an SSH destination", n.Name)
	case len(d) > maxNodeDestinationBytes:
		return fmt.Errorf("node %s: the SSH destination is longer than %d bytes", n.Name, maxNodeDestinationBytes)
	case strings.HasPrefix(d, "-"):
		return fmt.Errorf("node %s: the SSH destination can't start with '-'", n.Name)
	case !utf8.ValidString(d) || strings.ContainsFunc(d, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }):
		return fmt.Errorf("node %s: the SSH destination can't contain spaces or control characters", n.Name)
	}
	switch c := n.Command; {
	case len(c) > maxNodeCommandBytes:
		return fmt.Errorf("node %s: the command is longer than %d bytes", n.Name, maxNodeCommandBytes)
	case strings.HasPrefix(c, "-"):
		return fmt.Errorf("node %s: the command can't start with '-'", n.Name)
	case !utf8.ValidString(c) || strings.ContainsFunc(c, unicode.IsControl):
		return fmt.Errorf("node %s: the command can't contain control characters", n.Name)
	}
	if n.MaxCommands < 0 || n.MaxCommands > maxNodeMaxCommands {
		return fmt.Errorf("node %s: max_commands must be 1 to %d", n.Name, maxNodeMaxCommands)
	}
	return nil
}

func runNodeAdd(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 2 {
		return cli.Exit("usage: tau node add <name> <ssh-destination> [--command <remote tau>]", ExitUserError)
	}
	n := nodeConfig{Name: cmd.Args().Get(0), Destination: cmd.Args().Get(1), Command: cmd.String("command")}
	if err := validateNode(n); err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	store, err := defaultNodeStore()
	if err != nil {
		return cli.Exit(fmt.Sprintf("add node: %v", err), ExitSubsystemError)
	}
	err = store.Add(ctx, n)
	switch {
	case errors.Is(err, errNodeExists) || errors.Is(err, errTooManyNodes):
		return cli.Exit(fmt.Sprintf("add node: %v", err), ExitUserError)
	case err != nil:
		return cli.Exit(fmt.Sprintf("add node: %v", err), ExitSubsystemError)
	}
	writeLine(os.Stdout, "Added node %s (%s). A running daemon links to it within a few seconds; check it with: tau node status\n", n.Name, n.Destination)
	return nil
}

func runNodeRemove(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return cli.Exit("usage: tau node remove <name>", ExitUserError)
	}
	name := cmd.Args().First()
	store, err := defaultNodeStore()
	if err != nil {
		return cli.Exit(fmt.Sprintf("remove node: %v", err), ExitSubsystemError)
	}
	found, err := store.Remove(ctx, name)
	if err != nil {
		return cli.Exit(fmt.Sprintf("remove node: %v", err), ExitSubsystemError)
	}
	if !found {
		return cli.Exit(fmt.Sprintf("no node named %q", name), ExitUserError)
	}
	writeLine(os.Stdout, "Removed node %s\n", name)
	return nil
}

func runNodeList(_ context.Context, cmd *cli.Command) error {
	if cmd.Args().Present() {
		return cli.Exit("usage: tau node list", ExitUserError)
	}
	store, err := defaultNodeStore()
	if err != nil {
		return cli.Exit(fmt.Sprintf("list nodes: %v", err), ExitSubsystemError)
	}
	nodes, err := store.List()
	if err != nil {
		return cli.Exit(fmt.Sprintf("list nodes: %v", err), ExitSubsystemError)
	}
	if len(nodes) == 0 {
		writeLine(os.Stdout, "No nodes. Add one with: tau node add <name> <ssh-destination>\n")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	writeLine(tw, "NAME\tDESTINATION\tCOMMAND\tAGENT_COMMANDS\tMAX_COMMANDS\n")
	for _, n := range nodes {
		writeLine(tw, "%s\t%s\t%s\t%s\t%d\n", n.Name, n.Destination, cmp.Or(n.Command, "tau"), onOff(n.AgentCommands), n.maxCommands())
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write node list: %w", err)
	}
	return nil
}

const nodeSetUsage = "usage: tau node set <name> [--agent-commands on|off] [--max-commands N]"

func runNodeSet(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return cli.Exit(nodeSetUsage, ExitUserError)
	}
	name := cmd.Args().First()
	var settings nodeSettings
	if cmd.IsSet("agent-commands") {
		on, err := parseOnOff(cmd.String("agent-commands"))
		if err != nil {
			return cli.Exit("--agent-commands: "+err.Error(), ExitUserError)
		}
		settings.agentCommands = &on
	}
	if cmd.IsSet("max-commands") {
		count := cmd.Int("max-commands")
		if count < 1 || count > maxNodeMaxCommands {
			return cli.Exit(fmt.Sprintf("--max-commands must be 1 to %d", maxNodeMaxCommands), ExitUserError)
		}
		settings.maxCommands = &count
	}
	if settings.agentCommands == nil && settings.maxCommands == nil {
		return cli.Exit("name a setting to change. "+nodeSetUsage, ExitUserError)
	}
	store, err := defaultNodeStore()
	if err != nil {
		return cli.Exit(fmt.Sprintf("set node: %v", err), ExitSubsystemError)
	}
	n, err := store.Set(ctx, name, settings)
	switch {
	case errors.Is(err, errNoNode):
		return cli.Exit(err.Error(), ExitUserError)
	case err != nil:
		return cli.Exit(fmt.Sprintf("set node: %v", err), ExitSubsystemError)
	}
	writeLine(os.Stdout, "%s\n", nodeSettingsText(n))
	return nil
}

// nodeSettingsText describes n's settings, such as "n64: agent commands on,
// at most 2 commands at once".
func nodeSettingsText(n nodeConfig) string {
	commands := "commands"
	if n.maxCommands() == 1 {
		commands = "command"
	}
	return fmt.Sprintf("%s: agent commands %s, at most %d %s at once", n.Name, onOff(n.AgentCommands), n.maxCommands(), commands)
}

func parseOnOff(s string) (bool, error) {
	switch s {
	case "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, fmt.Errorf("%.40q must be on or off", s)
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// nodeStatusTimeout bounds the handshake and listing together, so a hung
// coordinator can't stall the command.
var nodeStatusTimeout = 3 * time.Second

func runNodeStatus(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Present() {
		return cli.Exit("usage: tau node status [--socket <path>]", ExitUserError)
	}
	return writeNodeStatus(ctx, os.Stdout, cmp.Or(cmd.String("socket"), server.SocketPath()), time.Now())
}

// writeNodeStatus asks the coordinator at path for every node's status. It
// never starts a coordinator.
func writeNodeStatus(ctx context.Context, w io.Writer, path string, now time.Time) (err error) {
	ctx, cancel := context.WithTimeout(ctx, nodeStatusTimeout)
	defer cancel()
	c, err := dialCoordinator(ctx, path)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := c.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close coordinator connection: %w", closeErr))
		}
	}()
	if !c.CanListNodes() {
		return cli.Exit("The running daemon predates nodes. Restart tau daemon to see node status.", ExitSubsystemError)
	}
	nodes, err := c.ListNodes(ctx)
	if err != nil {
		return cli.Exit(fmt.Sprintf("list nodes: %v", err), ExitSubsystemError)
	}
	writeNodes(w, nodes, now)
	return nil
}

// dialCoordinator connects to the coordinator's client socket at path. It
// never starts a coordinator, and returns errors ready for the command line.
func dialCoordinator(ctx context.Context, path string) (*rpcclient.CoordinatedClient, error) {
	c, err := rpcclient.NewCoordinatedClient(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, cli.Exit("The coordinator isn't running. Start it with: tau daemon", ExitSubsystemError)
		}
		return nil, cli.Exit(fmt.Sprintf("connect to the coordinator: %v", err), ExitSubsystemError)
	}
	return c, nil
}

// writeNodes prints one block per node, this machine first.
func writeNodes(w io.Writer, nodes []coord.Node, now time.Time) {
	sorted := slices.Clone(nodes)
	slices.SortStableFunc(sorted, func(a, b coord.Node) int {
		switch {
		case a.Local == b.Local:
			return 0
		case a.Local:
			return -1
		}
		return 1
	})
	for i, n := range sorted {
		if i > 0 {
			writeLine(w, "\n")
		}
		for _, line := range nodeStatusLines(n, now) {
			writeLine(w, "%s\n", line)
		}
	}
}

// nodeStatusLines describes one node. A node keeps its last known identity
// while it is disconnected, so only the link state and instance count change.
func nodeStatusLines(n coord.Node, now time.Time) []string {
	title := terminalSafe(n.Name)
	if n.Local {
		title += " (this machine)"
	}
	status := nodeStateText(n.State)
	if n.Detail != "" {
		status += ": " + terminalSafe(n.Detail)
	}
	lines := []string{title + ": " + status}
	if n.NodeID == "" && n.LastContact.IsZero() {
		return append(lines, "  Not reached yet")
	}
	instances := "unknown"
	if n.State == coord.NodeConnected {
		instances = strconv.Itoa(n.Instances)
	}
	return append(lines,
		"  Node ID: "+orUnknown(n.NodeID),
		fmt.Sprintf("  Host: %s (%s/%s)", orUnknown(n.Host), orUnknown(n.OS), orUnknown(n.Arch)),
		fmt.Sprintf("  Tau: %s, build %s", orUnknown(n.Version), orUnknown(n.BuildID)),
		"  Last contact: "+contactText(n.LastContact, now),
		"  Instances: "+instances,
		fmt.Sprintf("  Git: %s, sandbox: %s", yesNo(n.Git), yesNo(n.Sandbox)),
	)
}

func nodeStateText(state string) string {
	switch state {
	case coord.NodeAuthFailed:
		return "authentication failed"
	case coord.NodeCoordinatorUnavailable:
		return "coordinator unavailable"
	case "":
		return "unknown"
	}
	return terminalSafe(state)
}

func contactText(t, now time.Time) string {
	if t.IsZero() {
		return "never"
	}
	age := max(now.Sub(t), 0).Round(time.Second)
	return fmt.Sprintf("%s (%s ago)", t.Format(time.RFC3339), age)
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return terminalSafe(s)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// terminalSafe replaces control characters, so a remote node can't send
// terminal escape sequences through its status.
func terminalSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}
