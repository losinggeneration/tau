package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/urfave/cli/v3"

	rpcclient "github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/rpc/server"
)

const (
	maxConfiguredNodes      = 16
	maxNodeDestinationBytes = 255
	maxNodeCommandBytes     = 1024
	maxNodeFileBytes        = 64 << 10
)

var nodeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

var (
	errNodeExists   = errors.New("already exists")
	errTooManyNodes = fmt.Errorf("at most %d nodes are supported", maxConfiguredNodes)
)

// nodeConfig is one configured node. Its fields match coord.Peer so one
// converts to the other.
type nodeConfig struct {
	Name        string `json:"name"`
	Destination string `json:"destination"`
	Command     string `json:"command,omitempty"`
}

type nodesFile struct {
	Nodes []nodeConfig `json:"nodes"`
}

// nodeStore keeps the configured nodes in <config dir>/nodes/nodes.json. The
// directory is read-only inside the sandbox, so only the CLI outside it
// changes the file, and the daemon rereads it when it changes.
type nodeStore struct {
	path string

	mu       sync.Mutex
	snapshot os.FileInfo
	peers    []coord.Peer
}

func newNodeStore(cfgDir string) *nodeStore {
	return &nodeStore{path: filepath.Join(cfgDir, "nodes", "nodes.json")}
}

func defaultNodeStore() *nodeStore {
	return newNodeStore(configDir())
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
func (s *nodeStore) Add(n nodeConfig) error {
	if err := validateNode(n); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes, _, err := s.read()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(nodes, func(existing nodeConfig) bool { return existing.Name == n.Name }) {
		return fmt.Errorf("node %s %w; remove it first with: tau node remove %s", n.Name, errNodeExists, n.Name)
	}
	if len(nodes) >= maxConfiguredNodes {
		return errTooManyNodes
	}
	return s.save(append(nodes, n))
}

// Remove deletes the named node and reports whether it existed.
func (s *nodeStore) Remove(name string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes, _, err := s.read()
	if err != nil {
		return false, err
	}
	kept := slices.DeleteFunc(slices.Clone(nodes), func(n nodeConfig) bool { return n.Name == name })
	if len(kept) == len(nodes) {
		return false, nil
	}
	return true, s.save(kept)
}

// Peers returns the configured nodes for the coordinator, which calls it every
// few seconds. It stats the file each time and parses it again only when the
// file was replaced or modified.
func (s *nodeStore) Peers() ([]coord.Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.snapshot, s.peers = nil, nil
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("inspect node configuration: %w", err)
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
		peers = append(peers, coord.Peer(n))
	}
	s.snapshot, s.peers = snapshot, peers
	return slices.Clone(peers), nil
}

func sameFileVersion(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// read returns the stored nodes and the metadata of the file it parsed. A
// missing file is an empty list with no metadata.
func (s *nodeStore) read() (_ []nodeConfig, _ os.FileInfo, err error) {
	file, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open node configuration: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close node configuration: %w", closeErr))
		}
	}()
	// The path may have been replaced since the caller's stat, so the cached
	// metadata must describe the file actually parsed.
	info, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("inspect node configuration: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxNodeFileBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read node configuration: %w", err)
	}
	if len(data) > maxNodeFileBytes {
		return nil, nil, fmt.Errorf("node configuration %s is larger than %d bytes", s.path, maxNodeFileBytes)
	}
	nodes, err := decodeNodes(data)
	if err != nil {
		return nil, nil, fmt.Errorf("node configuration %s: %w", s.path, err)
	}
	return nodes, info, nil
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
	if err := validateNodes(f.Nodes); err != nil {
		return nil, err
	}
	return f.Nodes, nil
}

func (s *nodeStore) save(nodes []nodeConfig) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create node configuration directory: %w", err)
	}
	if nodes == nil {
		nodes = []nodeConfig{}
	}
	data, err := json.MarshalIndent(nodesFile{Nodes: nodes}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode node configuration: %w", err)
	}
	if err := writeFileAtomic(s.path, append(data, '\n')); err != nil {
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

func validateNode(n nodeConfig) error {
	if !nodeNamePattern.MatchString(n.Name) {
		return fmt.Errorf("node name %q must be up to 63 lowercase letters, digits, '.', '_', or '-', starting with a letter or digit", n.Name)
	}
	if n.Name == "local" {
		return errors.New(`node name "local" is reserved for this machine`)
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
	return nil
}

func runNodeAdd(_ context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 2 {
		return cli.Exit("usage: tau node add <name> <ssh-destination> [--command <remote tau>]", ExitUserError)
	}
	n := nodeConfig{Name: cmd.Args().Get(0), Destination: cmd.Args().Get(1), Command: cmd.String("command")}
	if err := validateNode(n); err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	err := defaultNodeStore().Add(n)
	switch {
	case errors.Is(err, errNodeExists) || errors.Is(err, errTooManyNodes):
		return cli.Exit(fmt.Sprintf("add node: %v", err), ExitUserError)
	case err != nil:
		return cli.Exit(fmt.Sprintf("add node: %v", err), ExitSubsystemError)
	}
	writeLine(os.Stdout, "Added node %s (%s). A running daemon links to it within a few seconds; check it with: tau node status\n", n.Name, n.Destination)
	return nil
}

func runNodeRemove(_ context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return cli.Exit("usage: tau node remove <name>", ExitUserError)
	}
	name := cmd.Args().First()
	found, err := defaultNodeStore().Remove(name)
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
	nodes, err := defaultNodeStore().List()
	if err != nil {
		return cli.Exit(fmt.Sprintf("list nodes: %v", err), ExitSubsystemError)
	}
	if len(nodes) == 0 {
		writeLine(os.Stdout, "No nodes. Add one with: tau node add <name> <ssh-destination>\n")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	writeLine(tw, "NAME\tDESTINATION\tCOMMAND\n")
	for _, n := range nodes {
		writeLine(tw, "%s\t%s\t%s\n", n.Name, n.Destination, cmp.Or(n.Command, "tau"))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write node list: %w", err)
	}
	return nil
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
	c, err := rpcclient.NewCoordinatedClient(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return cli.Exit("The coordinator isn't running. Start it with: tau daemon", ExitSubsystemError)
		}
		return cli.Exit(fmt.Sprintf("connect to the coordinator: %v", err), ExitSubsystemError)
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
