package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/losinggeneration/tau/agent/artifacts"
	"github.com/losinggeneration/tau/agent/packages"
	sessionpkg "github.com/losinggeneration/tau/agent/session"
	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/internal/app/tui"
	"github.com/losinggeneration/tau/rpc/client"
	"github.com/losinggeneration/tau/rpc/coord"
	"github.com/losinggeneration/tau/sdk"
	"github.com/urfave/cli/v3"
)

const (
	coordinatorStartupTimeout = 2 * time.Second
	// Listing a node's sessions crosses its link and reads its disk.
	nodeSessionListTimeout = 10 * time.Second
	// The coordinator answers a list of every machine's sessions within
	// 10 seconds, reporting the nodes that hadn't answered by then.
	allSessionsListTimeout = 15 * time.Second
)

func findInteractiveCoordinator(ctx context.Context, socket string) (*client.CoordinatedClient, error) {
	if err := checkInteractiveSocket(socket); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect Tau coordinator (use --standalone to bypass it): %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, coordinatorStartupTimeout)
	defer cancel()
	c, err := client.NewCoordinatedClient(ctx, socket)
	if err == nil {
		return c, nil
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, nil
	}
	return nil, fmt.Errorf("connect to Tau coordinator at %s (use --standalone to bypass it): %w", socket, err)
}

func checkInteractiveSocket(path string) error {
	for _, name := range []string{path, filepath.Dir(path)} {
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		mode := os.ModeSocket
		if name != path {
			mode = os.ModeDir
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if info.Mode().Type() != mode || info.Mode().Perm()&0o077 != 0 || !ok || stat.Uid != uint32(os.Getuid()) {
			return fmt.Errorf("%s is not a private user-owned %s", name, mode)
		}
	}
	return nil
}

func coordinatedStartupFlags(cmd *cli.Command) error {
	// Worker launch uses settings from the daemon, not the client's flags or
	// credentials. Don't silently ignore a tool, trust, or model override.
	for _, flag := range cmd.Flags {
		name := flag.Names()[0]
		switch name {
		case "help", "version", "standalone", "unsafe", "message", "image", "session", "session-id", "resume", "continue", "mode", "print", "json", "stdin", "node", "no-sync", "from-node":
			continue
		}
		if cmd.IsSet(name) {
			return fmt.Errorf("--%s applies to standalone Tau; use --standalone to apply it", name)
		}
	}
	return nil
}

// errNodeNeedsDaemon refuses --node when no daemon will start the instance.
var errNodeNeedsDaemon = errors.New("--node starts the instance through the daemon; start one with: tau daemon")

// nodeStartFlags refuses --node and --no-sync where they can't apply, before
// anything starts. mode is the resolved app mode. Whether a daemon answers,
// and whether it starts instances on nodes, is checked once it is dialed.
func nodeStartFlags(cmd *cli.Command, mode string) error {
	if err := fromNodeFlags(cmd, mode); err != nil {
		return err
	}
	node := cmd.String("node")
	switch {
	case node == "" && cmd.Bool("no-sync"):
		return errors.New("--no-sync applies only with --node")
	case node == "":
		return nil
	case mode != "interactive":
		return errors.New("--node applies to the interactive terminal UI")
	case cmd.Bool("standalone"):
		return errNodeNeedsDaemon
	case cmd.Bool("continue"):
		return errors.New("--continue reads this machine's sessions; use --resume with --node")
	}
	return validateNodeName(node)
}

// nodeStartSupport refuses --node, and --unsafe with it, when the daemon c
// is connected to can't start such instances on other nodes.
func nodeStartSupport(cmd *cli.Command, c *client.CoordinatedClient) error {
	switch {
	case cmd.String("node") == "":
		return nil
	case !c.CanStartOnNodes():
		return errors.New("this daemon can't start instances on other nodes; restart it on the current build")
	case cmd.Bool("unsafe") && !c.CanStartUnsafeOnNodes():
		return errors.New("this daemon can't start instances outside the sandbox on other nodes; restart it on the current build")
	}
	return nil
}

// errFromNodeNeedsDaemon refuses --from-node when no daemon will copy the
// session.
var errFromNodeNeedsDaemon = errors.New("--from-node copies the session through the daemon; start one with: tau daemon")

// fromNodeFlags refuses --from-node where it can't apply. --from-node local
// names this machine.
func fromNodeFlags(cmd *cli.Command, mode string) error {
	from := cmd.String("from-node")
	switch {
	case from == "":
		return nil
	case cmd.Bool("continue"):
		return errors.New("--from-node applies to --resume <id>, not --continue")
	case strings.TrimSpace(cmd.String("resume")) == "" || cmd.String("session") != "" || cmd.String("session-id") != "":
		return errors.New("--from-node applies only with --resume <id>")
	case mode != "interactive":
		return errors.New("--from-node applies to the interactive terminal UI")
	case cmd.Bool("standalone"):
		return errFromNodeNeedsDaemon
	case cmd.Bool("unsafe"):
		return errors.New("a copied session resumes inside the sandbox; drop --unsafe or --from-node")
	case from == coord.LocalNodeName:
		return nil
	}
	return validateNodeName(from)
}

func coordinatedStartupAction(cmd *cli.Command, hasPrompt bool) (action, arg string) {
	if id := cmp.Or(cmd.String("session-id"), cmd.String("session"), cmd.String("resume")); id != "" {
		return "resume", id
	}
	if cmd.Bool("continue") {
		return "continue", ""
	}
	if resumeSelectionRequested(cmd) {
		return "resume-picker", ""
	}
	if hasPrompt {
		return "new", ""
	}
	return "", ""
}

// Load presentation and storage settings without starting a runtime or loading plugins.
func coordinatedViewSettings(ctx context.Context, cwd string) (*ai.Settings, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home directory: %w", err)
	}
	return loadTrustedSettingsCached(ctx, cwd, home, nil, nil, nil)
}

func coordinatedThemes(cwd string, settings *ai.Settings) (*artifacts.Loader, error) {
	userDir, projectDir := packageDirsFromSettings(settings)
	resolved, err := packages.ResolvePackageSources(settings, userDir, filepath.Join(cwd, projectDir))
	if err != nil {
		return nil, fmt.Errorf("resolve theme packages: %w", err)
	}
	return artifacts.NewLoader(artifacts.LoaderOptions{
		CWD: cwd, ProjectTrusted: new(settings.ProjectResourcesTrusted()), SettingsScopes: getSettingsArtifactScopes(settings),
		UserDirs: artifactUserDirs(settings), Packages: append([]packages.ResolvedPackage{}, resolved...),
		DisableSkills: true, DisablePrompts: true,
		ThemeValidator: func(raw []byte) error { _, err := tui.DecodeThemeColors(raw); return err },
	})
}

// savedSessionDir remembers where the attached project's sessions live so
// quitting never depends on the coordinator.
type savedSessionDir struct {
	project, path string
}

func savedTUISessionDir(ctx context.Context, c *client.CoordinatedClient, cwd string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, coordinatorStartupTimeout)
	defer cancel()
	dir, err := c.SessionDirectory(ctx, cwd)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("coordinator did not return an absolute session directory")
	}
	return dir, nil
}

// The session and the picker use separate links and may have reconnected
// independently, so a dead picker link falls back to a fresh connection.
func lookupSavedSessionDir(ctx context.Context, c *client.CoordinatedClient, socket, project string) (dir string, err error) {
	ctx, cancel := context.WithTimeout(ctx, coordinatorStartupTimeout)
	defer cancel()
	if c == nil || c.Err() != nil {
		c, err = findInteractiveCoordinator(ctx, socket)
		if err != nil {
			return "", err
		}
		if c == nil {
			return "", errors.New("coordinator is not listening")
		}
		defer func() { err = errors.Join(err, c.Close()) }()
	}
	return savedTUISessionDir(ctx, c, project)
}

func savedTUISessions(ctx context.Context, c *client.CoordinatedClient, cwd string) (*sessionpkg.Storage, error) {
	dir, err := savedTUISessionDir(ctx, c, cwd)
	if err != nil {
		return nil, err
	}
	return sessionpkg.NewStorageAt(dir)
}

func listSavedTUISessions(ctx context.Context, c *client.CoordinatedClient, cwd string) ([]sdk.SessionInfo, error) {
	storage, err := savedTUISessions(ctx, c, cwd)
	if err != nil {
		return nil, err
	}
	summaries, err := storage.ListCWD(cwd)
	if err != nil {
		return nil, err
	}
	sessions := make([]sdk.SessionInfo, 0, len(summaries))
	for _, info := range summaries {
		sessions = append(sessions, sdk.SessionInfo{
			ID: info.ID, Name: info.Name, Filename: info.Filename, CWD: info.CWD,
			Created: info.Created, LastModified: info.LastModified, Model: info.Model, Status: info.Status, MessageCount: info.MessageCount,
			FirstPrompt: info.FirstPrompt, Pinned: info.Pinned, PinnedAt: info.PinnedAt, Tokens: info.Tokens, ParentID: info.ParentID,
		})
	}
	return sessions, nil
}

// listViewSessions lists the sessions saved for the view's directory. A
// remote view's sessions are on its node, not on this machine. A
// coordinator that offers node_sessions lists every machine's, with each
// session on another machine than node's labeled with it; the machines it
// couldn't list are reported as a *tui.SessionSourcesError returned with
// the others' sessions.
func listViewSessions(ctx context.Context, c *client.CoordinatedClient, node, cwd string) ([]sdk.SessionInfo, error) {
	if c.CanListAllSessions() {
		listCtx, cancel := context.WithTimeout(ctx, allSessionsListTimeout)
		defer cancel()
		all, err := c.ListAllSessions(listCtx, cwd)
		if err != nil {
			return nil, fmt.Errorf("list saved sessions: %w", err)
		}
		sessions, notices := viewSessions(all, node)
		if len(notices) > 0 {
			return sessions, &tui.SessionSourcesError{Notices: notices}
		}
		return sessions, nil
	}
	if node == "" {
		return listSavedTUISessions(ctx, c, cwd)
	}
	summaries, err := listNodeSessions(ctx, c, node, cwd)
	if err != nil {
		return nil, err
	}
	sessions := make([]sdk.SessionInfo, 0, len(summaries))
	for _, summary := range summaries {
		sessions = append(sessions, sessionInfoFromSummary(summary))
	}
	return sessions, nil
}

func listNodeSessions(ctx context.Context, c *client.CoordinatedClient, node, cwd string) ([]coord.SessionSummary, error) {
	if !c.CanListSessions() {
		return nil, fmt.Errorf("this coordinator can't list the sessions saved on %s", node)
	}
	ctx, cancel := context.WithTimeout(ctx, nodeSessionListTimeout)
	defer cancel()
	summaries, err := c.ListSessions(ctx, node, cwd)
	if err != nil {
		return nil, fmt.Errorf("list sessions saved on %s: %w", node, err)
	}
	return summaries, nil
}

// viewSessions is the history list of a view on node, empty for this
// machine, from every machine's sessions: a session on the view's machine
// has no Node. Each machine that couldn't be listed becomes a notice.
func viewSessions(all client.AllSessions, node string) ([]sdk.SessionInfo, []string) {
	own := cmp.Or(node, coord.LocalNodeName)
	sessions := make([]sdk.SessionInfo, 0, len(all.Sessions))
	for _, s := range all.Sessions {
		info := sessionInfoFromSummary(s)
		if info.Node == own {
			info.Node = ""
		}
		sessions = append(sessions, info)
	}
	var notices []string
	for _, source := range all.Sources {
		if source.Error != nil {
			notices = append(notices, terminalSafe(source.Node+": "+cmp.Or(source.Error.Message, source.Error.Code)))
		}
	}
	return sessions, notices
}

// sessionInfoFromSummary has no Filename: the file is on another machine.
func sessionInfoFromSummary(s coord.SessionSummary) sdk.SessionInfo {
	info := sdk.SessionInfo{
		ID: s.ID, Name: s.Name, CWD: s.CWD, Created: s.Created, LastModified: s.LastModified,
		Model: s.Model, Status: s.Status, MessageCount: s.MessageCount, FirstPrompt: s.FirstPrompt,
		Pinned: s.Pinned, PinnedAt: s.PinnedAt, Node: s.Node, ParentNode: s.ParentNode,
		Tokens: sessionpkg.TokenCounts{Input: s.Tokens.Input, Output: s.Tokens.Output, CachedInput: s.Tokens.CachedInput},
	}
	if s.ParentID != "" {
		info.ParentID = new(s.ParentID)
	}
	return info
}

// resolveNodeSession finds ref, a session ID or a unique ID prefix, among
// the sessions node saved for one directory. The listing is capped, so a
// complete ID missing from it is passed on for the node to decide.
func resolveNodeSession(sessions []coord.SessionSummary, node, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("session ID required")
	}
	var matches []string
	for _, s := range sessions {
		if s.ID == ref {
			return s.ID, nil
		}
		if strings.HasPrefix(s.ID, ref) {
			matches = append(matches, s.ID)
		}
	}
	switch len(matches) {
	case 0:
		if completeSessionID(ref) {
			return ref, nil
		}
		return "", fmt.Errorf("no saved session %s on %s for this directory", ref, node)
	case 1:
		return matches[0], nil
	}
	return "", fmt.Errorf("session prefix %s is ambiguous on %s: %d sessions match", ref, node, len(matches))
}

// resumeSource splits ref, a picked session key or a typed /resume
// reference, for a resume placed at place. from is the machine the saved
// session is on when it isn't place's: coord.LocalNodeName or a node.
func resumeSource(place startPlacement, ref string) (from, id string, err error) {
	from, id = tui.SplitSessionKey(ref)
	if from == "" || from == cmp.Or(place.node, coord.LocalNodeName) {
		return "", id, nil
	}
	if from != coord.LocalNodeName {
		if err = validateNodeName(from); err != nil {
			return "", "", err
		}
	}
	return from, id, nil
}

// resolveResume resolves ref, a /resume reference, for a resume placed at
// place, and returns the session ID with where to start it. A session saved
// on another machine than place's is resumed from a copy: the placement's
// from names that machine.
func resolveResume(ctx context.Context, c *client.CoordinatedClient, place startPlacement, ref string) (string, startPlacement, error) {
	from, ref, err := resumeSource(place, ref)
	if err != nil {
		return "", place, err
	}
	if from == "" {
		id, project, err := resolveViewSession(ctx, c, place.node, place.dir, ref)
		if err != nil {
			return "", place, err
		}
		place.dir = project
		return id, place, nil
	}
	id, err := resolveSessionOn(ctx, c, from, place.dir, ref)
	if err != nil {
		return "", place, err
	}
	place.from = from
	return id, place, nil
}

// resolveSessionOn resolves ref among the sessions that from,
// coord.LocalNodeName or a node, saved for dir. A complete ID is left for
// the copy to find.
func resolveSessionOn(ctx context.Context, c *client.CoordinatedClient, from, dir, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if completeSessionID(ref) {
		return ref, nil
	}
	if !c.CanListSessions() {
		return "", fmt.Errorf("this coordinator can't list the sessions saved on %s", from)
	}
	node := from
	if node == coord.LocalNodeName {
		node = ""
	}
	ctx, cancel := context.WithTimeout(ctx, nodeSessionListTimeout)
	defer cancel()
	sessions, err := c.ListSessions(ctx, node, dir)
	if err != nil {
		return "", fmt.Errorf("list sessions saved on %s: %w", from, err)
	}
	return resolveNodeSession(sessions, from, ref)
}

func completeSessionID(ref string) bool {
	_, err := uuid.Parse(ref)
	return err == nil && len(ref) == 36
}

// newInstanceDir is where /new starts an instance: arg resolved against the
// directory of the view it was typed in, on that view's machine.
func newInstanceDir(viewCWD, arg string) string {
	if arg == "" {
		return viewCWD
	}
	if filepath.IsAbs(arg) {
		return arg
	}
	return filepath.Join(viewCWD, arg)
}

// startSource says what asked for an instance.
type startSource int

const (
	// startPrompt is a message sent with no instance attached.
	startPrompt startSource = iota
	// startPicked is "Start a new instance" in the instance picker.
	startPicked
	// startTyped is /new typed in a view, or the command line's prompt.
	startTyped
	// startResume resumes a saved session.
	startResume
)

// startView is what placeStart decides from.
type startView struct {
	// launchCWD is the directory Tau was started in.
	launchCWD string
	// viewCWD and viewNode describe the instance in view; attached is false
	// when there is none.
	viewCWD, viewNode string
	attached          bool
	// node and noSync are --node and --no-sync.
	node   string
	noSync bool
}

// startPlacement is where an instance starts. An empty node is this
// machine. For a resume, dir is where the session is looked up.
type startPlacement struct {
	node, dir string
	// sync pushes dir to node before the start.
	sync bool
	// from is where the session a resume continues is saved when that
	// isn't node: coord.LocalNodeName or another node. The session is
	// copied to node, and the copy resumed.
	from string
	// unsafe starts the instance outside node's sandbox, as --unsafe asks.
	// It applies only to a start on another node.
	unsafe bool
}

// placeStart decides where source starts an instance; arg is the directory
// /new named. --node applies to starts that don't come from a view. A view
// on a node keeps its starts there, in the node's directories as they are.
func placeStart(source startSource, v startView, arg string) startPlacement {
	fromFlags := startPlacement{node: v.node, dir: v.launchCWD, sync: v.node != "" && !v.noSync}
	switch source {
	case startPrompt, startPicked:
		return fromFlags
	case startResume:
		if v.attached {
			return startPlacement{node: v.viewNode, dir: v.viewCWD}
		}
		return startPlacement{node: v.node, dir: v.launchCWD}
	}
	if !v.attached {
		fromFlags.dir = newInstanceDir(v.launchCWD, arg)
		return fromFlags
	}
	return startPlacement{node: v.viewNode, dir: newInstanceDir(v.viewCWD, arg)}
}

// sessionListNode is the node whose sessions the view lists: its own, or
// --node's when no instance is attached.
func sessionListNode(v startView) string {
	if v.attached {
		return v.viewNode
	}
	return v.node
}

// nodeSyncTimeout bounds a start on a node that syncs the project first.
const nodeSyncTimeout = 10 * time.Minute

// trustDeclinedError reports that the user started nothing on a node that
// needs a trust decision.
type trustDeclinedError struct{ node string }

func (e *trustDeclinedError) Error() string {
	return fmt.Sprintf("Not started on %s: the project needs a trust decision there.", e.node)
}

// trustPromptError is a failure of the trust prompt itself, which ends the
// terminal UI as other prompt failures do.
type trustPromptError struct{ err error }

func (e *trustPromptError) Error() string { return e.err.Error() }

func (e *trustPromptError) Unwrap() error { return e.err }

// nodeTrustAsker asks the user how a node should settle project trust.
type nodeTrustAsker func(ctx context.Context, node, dir string) (tui.ProjectTrustAnswer, error)

// startTUIInstanceOnNode starts the instance place describes, resuming
// sessionID when set, or a copy of it when place.from is set; place.node
// may then be empty for this machine. A node that needs a trust decision
// gets the answer ask returns, under the same request ID, and a copy
// already made is resumed without copying again. It writes its progress to
// w and, once the start succeeds, the lines describing it. A failure
// returns the lines its notice must keep.
func startTUIInstanceOnNode(ctx context.Context, w io.Writer, c *client.CoordinatedClient, place startPlacement, sessionID, launchCWD string, ask nodeTrustAsker) (*coord.Instance, []string, error) {
	start := client.NodeStart{
		Node: place.node, SessionNode: place.from, Directory: place.dir, SessionID: sessionID, RequestID: c.NewStartRequestID(),
		Unsafe: place.unsafe && place.node != "",
	}
	timeout := 20 * time.Second
	switch {
	case place.from != "":
		timeout = nodeSyncTimeout
		start.NoSync = place.node != "" && !place.sync
		writeLine(w, "Copying session %s from %s…\n", terminalSafe(shortID(sessionID)), machineName(place.from))
	case sessionID == "":
		start.NoSync = !place.sync
		if place.sync {
			timeout = nodeSyncTimeout
			writeLine(w, "Syncing %s to %s and starting an instance there…\n", terminalSafe(place.dir), place.node)
		}
	}
	attempt := func() (client.NodeStarted, error) {
		startCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return c.StartOnNode(startCtx, start)
	}
	started, err := attempt()
	var earlier []string
	if e, ok := errors.AsType[*coord.Error](err); ok && e.Code == coord.CodeTrustRequired {
		if started.Sync != nil {
			earlier = nodeCaptureLines(place.node, launchCWD, *started.Sync)
		}
		pull := started.Pull
		answer, askErr := ask(ctx, place.node, place.dir)
		if askErr != nil {
			return nil, keptCopyLines(earlier, place.node, pull), &trustPromptError{err: askErr}
		}
		switch answer {
		case tui.TrustStartUntrusted:
			start.Trust = coord.TrustNo
		case tui.TrustOnNode:
			start.Trust = coord.TrustYes
		default:
			return nil, keptCopyLines(earlier, place.node, pull), &trustDeclinedError{node: place.node}
		}
		if pull != nil {
			start.SessionID, start.SessionNode = pull.Copy, ""
		}
		started, err = attempt()
		if started.Pull == nil {
			started.Pull = pull
		}
	}
	instance, lines, err := nodeStartOutcome(place.node, launchCWD, started, earlier, err)
	if err != nil {
		return nil, lines, err
	}
	printStartLines(w, lines)
	return instance, nil, nil
}

// printStartLines writes the lines describing a start to w, one per line,
// where they stay in the terminal's scrollback above the next view. The view
// shows startup messages only until the first turn starts, which a message
// sent with no instance attached does at once. The lines are terminal-safe
// already.
func printStartLines(w io.Writer, lines []string) {
	for _, line := range lines {
		writeLine(w, "%s\n", line)
	}
}

// nodeStartOutcome returns the instance a start on node started and the
// lines to show, after earlier lines kept from a refused attempt. A failure
// keeps only what the user must not miss: changes the sync saved aside, and
// the copy of a session it made.
func nodeStartOutcome(node, launchCWD string, started client.NodeStarted, earlier []string, err error) (*coord.Instance, []string, error) {
	if err != nil {
		if started.Sync != nil {
			earlier = append(earlier, nodeCaptureLines(node, launchCWD, *started.Sync)...)
		}
		return nil, keptCopyLines(earlier, node, started.Pull), err
	}
	lines := earlier
	if started.Pull != nil {
		lines = append(lines, sessionPullLine(*started.Pull))
	}
	switch {
	case started.Sync != nil:
		lines = append(lines, nodeSyncLines(node, launchCWD, *started.Sync)...)
	case started.Joined:
		lines = append(lines, fmt.Sprintf("Joined the working copy an instance on %s already uses; nothing was synced.", node))
	}
	return started.Instance, lines, nil
}

// sessionPullLine describes the copy a start resumed.
func sessionPullLine(pull coord.SessionPull) string {
	line := fmt.Sprintf("Copied session %s from %s as %s", terminalSafe(shortID(pull.Session)), machineName(pull.From), terminalSafe(shortID(pull.Copy)))
	if pull.Running {
		line += " (it was running there; copied up to its last complete entry)"
	}
	return line
}

// keptCopyLines adds to lines, for a start on node that failed after it
// copied a session, how to resume the copy. pull is nil when nothing was
// copied.
func keptCopyLines(lines []string, node string, pull *coord.SessionPull) []string {
	if pull == nil {
		return lines
	}
	hint := "tau --resume " + shellWord(pull.Copy)
	if node != "" {
		hint += " --node " + shellWord(node)
	}
	return append(lines, sessionPullLine(*pull)+". Resume the copy with: "+terminalSafe(hint))
}

// machineName names a machine the coordinator calls name: this machine for
// coord.LocalNodeName, otherwise the node.
func machineName(name string) string {
	if name == coord.LocalNodeName {
		return "this machine"
	}
	return terminalSafe(name)
}

// nodeSyncLines describes the push that preceded a start on node: a line per
// root, and one more for each root whose changes on the node were saved
// aside.
func nodeSyncLines(node, launchCWD string, report coord.SyncReport) []string {
	var lines []string
	for _, root := range report.Roots {
		dir := terminalSafe(root.Directory)
		if root.Unchanged {
			lines = append(lines, fmt.Sprintf("Synced %s to %s: unchanged", dir, node))
		} else {
			files := "files"
			if root.Files == 1 {
				files = "file"
			}
			lines = append(lines, fmt.Sprintf("Synced %s to %s: %d %s, %s", dir, node, root.Files, files, formatBytes(root.Bytes)))
		}
		if line := nodeCaptureLine(node, launchCWD, root); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// nodeCaptureLines is the part of nodeSyncLines about changes saved aside.
func nodeCaptureLines(node, launchCWD string, report coord.SyncReport) []string {
	var lines []string
	for _, root := range report.Roots {
		if line := nodeCaptureLine(node, launchCWD, root); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// nodeCaptureLine names the snapshot holding the changes node had in root,
// or returns "" when it had none.
func nodeCaptureLine(node, launchCWD string, root coord.SyncRoot) string {
	if root.Captured == "" {
		return ""
	}
	// The hint names the snapshot because a later sync can capture again.
	hint := "tau node fetch " + node + " --snapshot " + shellWord(root.Captured)
	if root.Directory != launchCWD {
		hint += " --project " + shellWord(root.Directory)
	}
	return fmt.Sprintf("%s had changes in %s; saved as %s. Get them with: %s", node, terminalSafe(root.Directory), terminalSafe(root.Captured), terminalSafe(hint))
}

// startFailureNotice explains a start that failed, keeping lines the user
// must still see.
func startFailureNotice(err error, kept []string) string {
	notice := "Start instance: " + err.Error()
	if _, ok := errors.AsType[*trustDeclinedError](err); ok {
		notice = err.Error()
	}
	if errors.Is(err, client.ErrOutcomeUnknown) {
		notice += " Check /instances before retrying."
	}
	return strings.Join(append([]string{notice}, kept...), " · ")
}

// presentationDir picks the directory whose themes and display settings
// apply. Presentation is this machine's, so a remote view uses the launch
// directory.
func presentationDir(launchCWD, viewCWD, viewNode string) string {
	if viewNode != "" {
		return launchCWD
	}
	return viewCWD
}

// idleStartupLine is the startup line of a view with no instance attached.
// node is where a sent message starts one; empty is this machine.
func idleStartupLine(node string) string {
	start := "Send a message to start"
	if node != "" {
		start += " on " + node
	}
	return "No instance attached · " + start + " · F8 or /instances to join"
}

func coordinatedStartupLine(instanceID, node string) string {
	line := "Daemon instance " + instanceID[:min(8, len(instanceID))]
	if node != "" {
		line += " on " + node
	}
	return line + " · F8 or /instances to switch · /quit to detach"
}

// openFailureNotice explains why the instance in view couldn't be reopened.
// A node that is unreachable for now still has the instance, so it isn't
// reported as possibly gone.
func openFailureNotice(node, instanceID string, err error) string {
	var coordErr *coord.Error
	if node != "" && errors.As(err, &coordErr) && coordErr.Code == coord.CodeUnavailable {
		return fmt.Sprintf("%s is unreachable, so instance %s can't be opened right now. It stays in the picker (F8).", node, instanceID[:min(8, len(instanceID))])
	}
	return fmt.Sprintf("Could not open worker %s: %s. If it is still running, join it with F8.", instanceID, err)
}

// printRemoteSessionHint replaces the resume instructions for a session saved
// on another machine, which --resume here can't reach, and says how to bring
// the file changes in dir, the view's directory, back here.
func printRemoteSessionHint(w io.Writer, node, sessionID, dir string) error {
	if sessionID == "" {
		return nil
	}
	hint := "\n" + terminalSafe(fmt.Sprintf("Session %s is saved on %s. Open it again from the instance picker (F8).", sessionID, node)) + "\n"
	if dir != "" {
		hint += terminalSafe("Bring its file changes here with: tau node fetch "+node+" --project "+shellWord(dir)) + "\n"
	}
	if _, err := io.WriteString(w, hint); err != nil {
		return fmt.Errorf("write session hint: %w", err)
	}
	return nil
}

// resolveViewSession resolves a /resume reference. A remote view looks in
// its node's sessions for the view's directory; locally the coordinator
// locates the session in any project.
func resolveViewSession(ctx context.Context, c *client.CoordinatedClient, node, cwd, ref string) (id, project string, err error) {
	if node == "" {
		return resolveSavedTUISession(ctx, c, cwd, ref)
	}
	sessions, err := listNodeSessions(ctx, c, node, cwd)
	if err != nil {
		return "", "", err
	}
	if id, err = resolveNodeSession(sessions, node, ref); err != nil {
		return "", "", err
	}
	return id, cwd, nil
}

// A session ID names one session wherever the client runs, so the daemon
// decides its project.
func resolveSavedTUISession(ctx context.Context, c *client.CoordinatedClient, cwd, ref string) (id, project string, err error) {
	ctx, cancel := context.WithTimeout(ctx, coordinatorStartupTimeout)
	defer cancel()
	return c.LocateSession(ctx, ref, cwd)
}

func savedSessionHeader(storage *sessionpkg.Storage, cwd, id string) (sessionpkg.Header, error) {
	return storage.ProjectHeader(id, cwd)
}

func runCoordinatedInteractive(ctx context.Context, cmd *cli.Command, c *client.CoordinatedClient, socket string, prompts []string, fileImages []ai.ContentBlock) (err error) {
	defer func() {
		if c != nil {
			err = errors.Join(err, c.Close())
		}
	}()
	if err := coordinatedStartupFlags(cmd); err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	// startNode is --node: where instances start that no view asked for.
	startNode, noSync := cmd.String("node"), cmd.Bool("no-sync")
	if err := nodeStartSupport(cmd, c); err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	fromNode := cmd.String("from-node")
	if fromNode != "" && !c.CanListAllSessions() {
		return cli.Exit("this daemon can't continue a session saved on another machine; restart it on the current build", ExitUserError)
	}
	if flags, _ := ctx.Value(pluginCLIFlagsKey{}).(map[string]map[string]string); len(flags) != 0 {
		return cli.Exit("plugin CLI options apply to standalone Tau; use --standalone to apply them", ExitUserError)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get launch directory: %w", err)
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return fmt.Errorf("resolve launch directory: %w", err)
	}
	credentials, err := openStore()
	if err != nil {
		return fmt.Errorf("open credentials for coordinated TUI: %w", err)
	}
	var current, notice string
	drafts := make(map[string]string)
	action, arg := coordinatedStartupAction(cmd, len(prompts) > 0)
	if fromNode != "" && action == "resume" {
		arg = tui.SessionKey(sdk.SessionInfo{ID: arg, Node: fromNode})
	}
	var prompt string
	var cliPrompt bool
	if len(prompts) > 0 {
		prompt, cliPrompt = prompts[0], true
	}
	viewCWD := cwd
	// viewNode names the node the current view's instance runs on; empty is
	// this machine.
	var viewNode string
	var savedDir savedSessionDir
	view := func() startView {
		return startView{launchCWD: cwd, viewCWD: viewCWD, viewNode: viewNode, attached: current != "", node: startNode, noSync: noSync}
	}
	pickerState := tui.InstancePickerState{StartNode: startNode}
	var management *tui.InstancePickerJob
	managementCtx, cancelManagement := context.WithCancel(ctx)
	defer cancelManagement()
	startManagement := func(choice tui.InstanceSelection) *tui.InstancePickerJob {
		management = startTUIInstanceManagement(managementCtx, socket, choice, func(result instanceManagementResult) (string, string, map[string]string) {
			current = result.apply(choice.Action, current, drafts, &pickerState)
			if current == "" {
				viewCWD, viewNode = cwd, ""
			}
			management = nil
			return current, result.notice, result.changes
		})
		return management
	}
	finishManagement := func() {
		if management != nil {
			select {
			case <-management.Done:
				_, notice, _ = management.Finish()
			default:
			}
		}
	}
	for ctx.Err() == nil {
		finishManagement()
		if action == "instances" || action == "new" || action == "new-picked" || action == "prompt" || action == "resume" || action == "continue" || action == "resume-picker" {
			if c == nil || c.Err() != nil {
				if c != nil {
					if closeErr := c.Close(); closeErr != nil {
						return closeErr
					}
				}
				c, err = waitForInteractiveCoordinator(ctx, socket)
				if err != nil {
					return err
				}
			}
		}
		switch action {
		case "instances":
			choice, pickErr := pickTUIInstance(ctx, c, cwd, current, notice, &pickerState, management, startManagement)
			if pickErr != nil {
				if c.Err() == nil || ctx.Err() != nil {
					return pickErr
				}
				if closeErr := c.Close(); closeErr != nil {
					return errors.Join(pickErr, closeErr)
				}
				c = nil
				notice = pickErr.Error()
				continue
			}
			notice = ""
			finishManagement()
			switch choice.Action {
			case tui.InstanceActionOpen:
				if choice.Value == tui.NewInstanceChoice {
					action, arg = "new-picked", ""
					continue
				}
				current, viewNode = choice.Value, ""
				if len(choice.Targets) == 1 {
					viewNode = choice.Targets[0].Node
				}
			case tui.InstanceActionRename:
				name, confirmed, promptErr := tui.PromptInstanceName(ctx, choice.Targets[0])
				if promptErr != nil {
					return promptErr
				}
				if confirmed {
					renameCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					if renameErr := c.RenameInstance(renameCtx, choice.Targets[0].ID, name); renameErr != nil {
						notice = "Rename failed: " + renameErr.Error()
					}
					cancel()
				}
				continue
			case tui.InstanceActionStop, tui.InstanceActionRestart, tui.InstanceActionRestartOutdated:
				confirmed, confirmErr := tui.ConfirmInstanceManagement(ctx, choice.Action, choice.Targets)
				if confirmErr != nil {
					return confirmErr
				}
				if confirmed {
					startManagement(choice)
				}
				continue
			default:
				// Escape must not try to attach to a worker that is stopping.
				if management.Includes(current) {
					current, viewCWD, viewNode = "", cwd, ""
				}
			}
		case "continue", "resume-picker":
			var id string
			if action == "continue" {
				storage, err := savedTUISessions(ctx, c, viewCWD)
				if err == nil {
					id, err = storage.LatestResumableCWD(viewCWD)
				}
				if err != nil {
					notice = err.Error()
				} else if id == "" {
					notice = "No saved session to continue."
				}
			} else {
				sessions, listErr := listViewSessions(ctx, c, sessionListNode(view()), viewCWD)
				var unlisted []string
				if sources, ok := errors.AsType[*tui.SessionSourcesError](listErr); ok {
					unlisted, listErr = sources.Notices, nil
				}
				if listErr != nil {
					notice = listErr.Error()
				} else if len(sessions) == 0 {
					notice = strings.Join(append([]string{"No saved sessions in this directory."}, unlisted...), " · ")
				} else {
					id, err = tui.SelectSession(ctx, sessions, unlisted)
					if err != nil {
						return err
					}
				}
			}
			if id != "" {
				action, arg = "resume", id
				continue
			}
			if cliPrompt {
				drafts[current] = prompt
			}
			prompt, cliPrompt = "", false
		case "new", "new-picked", "prompt", "resume":
			var id, newArg string
			source := startTyped
			switch action {
			case "new":
				newArg = arg
			case "new-picked":
				source = startPicked
			case "prompt":
				source = startPrompt
				prompt, cliPrompt = arg, false
			case "resume":
				source = startResume
			}
			place := placeStart(source, view(), newArg)
			if action == "resume" {
				var saveErr error
				id, place, saveErr = resolveResume(ctx, c, place, arg)
				if saveErr != nil {
					notice = "Resume: " + saveErr.Error()
					if cliPrompt {
						drafts[current] = prompt
					} else {
						drafts[current] = "/resume " + arg
					}
					prompt, cliPrompt, action = "", false, ""
					continue
				}
				if place.from != "" {
					place.sync = place.node != "" && !noSync
				}
			}
			place.unsafe = cmd.Bool("unsafe")
			var instance *coord.Instance
			var startErr error
			var lines []string
			if place.node != "" || place.from != "" {
				instance, lines, startErr = startTUIInstanceOnNode(ctx, os.Stderr, c, place, id, cwd, tui.ConfirmNodeProjectTrust)
				if promptErr, ok := errors.AsType[*trustPromptError](startErr); ok {
					printStartLines(os.Stderr, lines)
					return promptErr.err
				}
			} else {
				startCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				if id != "" {
					instance, startErr = c.StartSavedSession(startCtx, place.dir, id, instanceStartOptions(cmd)...)
				} else {
					instance, startErr = c.StartInstance(startCtx, place.dir, instanceStartOptions(cmd)...)
				}
				cancel()
			}
			if startErr != nil {
				notice = startFailureNotice(startErr, lines)
				if prompt != "" {
					drafts[current] = prompt
				} else if id != "" {
					drafts[current] = "/resume " + arg
				}
				prompt, cliPrompt = "", false
			} else {
				current, viewCWD, viewNode = instance.ID, place.dir, instance.Node
			}
		case "stop":
			confirmed, stopErr := tui.ConfirmInstanceStop(ctx, coord.Instance{ID: current, CWD: viewCWD, Node: viewNode})
			if stopErr != nil {
				return stopErr
			}
			if confirmed {
				if stopErr = stopInteractiveInstance(ctx, socket, current); stopErr != nil {
					notice = "Stop instance: " + stopErr.Error()
				} else {
					delete(drafts, current)
				}
				current, viewCWD, viewNode = "", cwd, ""
				action = "instances"
				continue
			}
		}
		var sess *tui.CoordinatedSession
		var appSession sdk.Session
		startup := idleStartupLine(startNode)
		var model string
		if current != "" {
			sess, err = tui.OpenCoordinatedSession(ctx, socket, current)
			if err != nil {
				notice = openFailureNotice(viewNode, current, err)
				if prompt != "" {
					drafts[current] = prompt
					delete(drafts, "")
					notice += " Draft kept for that worker."
					if cliPrompt && (len(fileImages) > 0 || len(cmd.StringSlice("image")) > 0) {
						notice += " Reattach the command-line images before retrying."
					}
				}
				current, action, viewCWD, viewNode = "", "", cwd, ""
				prompt, cliPrompt = "", false
				continue
			}
			appSession = sess
			state := sess.State()
			viewCWD, model, viewNode = state.CWD(), state.Model(), sess.Node()
			if viewNode != "" {
				// The session is saved on the node; a local directory with the
				// same path must not vouch for it.
				savedDir = savedSessionDir{}
			} else {
				dir, dirErr := lookupSavedSessionDir(ctx, c, socket, viewCWD)
				if dirErr != nil {
					slog.Debug("resume hint: look up session directory", "error", dirErr)
				}
				if dir != "" {
					savedDir = savedSessionDir{project: viewCWD, path: dir}
				}
			}
			startup = coordinatedStartupLine(current, viewNode)
			if prompt != "" {
				var sendErr error
				if cliPrompt {
					var msg sdk.Message
					msg, sendErr = buildCLIMessage(ctx, sess, prompt, true, fileImages)
					if sendErr == nil {
						_, sendErr = sess.Send(ctx, msg)
					}
				} else {
					sendErr = sess.SendInitialDraft(ctx, prompt)
				}
				if !cliPrompt {
					delete(drafts, "")
				}
				if sendErr != nil {
					notice = "First message: " + sendErr.Error() + ". Draft text kept."
					if cliPrompt {
						notice += " Reattach any command-line images before retrying."
					}
					if errors.Is(sendErr, client.ErrOutcomeUnknown) {
						notice += " Check the shared transcript and queue before sending again."
					}
					drafts[current] = prompt
				}
				prompt, cliPrompt = "", false
			}
		}
		action, arg = "", ""
		settingsCWD := presentationDir(cwd, viewCWD, viewNode)
		listCWD, listNode := viewCWD, sessionListNode(view())
		settings, settingsErr := coordinatedViewSettings(ctx, settingsCWD)
		var themes *artifacts.Loader
		if settingsErr == nil {
			themes, settingsErr = coordinatedThemes(settingsCWD, settings)
		}
		startupMessages := append([]string{startup}, diagnosticsFromContext(ctx)...)
		if settingsErr != nil {
			startupMessages = append(startupMessages, "Local presentation: "+settingsErr.Error())
		}
		app, appErr := tui.New(tui.Options{
			Session: appSession, Version: pluginsVersion(), CWD: viewCWD, ModelSpec: model, CredentialStore: credentials,
			SettingsPath: filepath.Join(configDir(), "settings.json"), StartupMessages: startupMessages,
			DisplaySettings: settings, ThemeLookup: themeLookup(themes), ThemeNames: themeNames(themes), RefreshTheme: themeRefresher(themes),
			ReloadDisplaySettings: func(ctx context.Context) (*ai.Settings, error) {
				return coordinatedViewSettings(ctx, settingsCWD)
			},
			InitialDraft: drafts[current], InitialNotice: notice,
			ListSessions: func(ctx context.Context) (_ []sdk.SessionInfo, err error) {
				if c.Err() == nil {
					return listViewSessions(ctx, c, listNode, listCWD)
				}
				fresh, err := findInteractiveCoordinator(ctx, socket)
				if err != nil {
					return nil, err
				}
				if fresh == nil {
					return nil, errors.New("coordinator is not listening")
				}
				defer func() { err = errors.Join(err, fresh.Close()) }()
				return listViewSessions(ctx, fresh, listNode, listCWD)
			},
			InstanceAction: func(next, value, draft string) {
				// Another client may have restarted this worker under a new ID.
				if sess != nil {
					current = sess.InstanceID()
				}
				action, arg = next, value
				drafts[current] = draft
			},
		})
		if appErr != nil {
			if sess != nil {
				appErr = errors.Join(appErr, sess.Close(ctx))
			}
			return appErr
		}
		notice = ""
		if err := app.Run(ctx); err != nil {
			return fmt.Errorf("coordinated TUI: %w", err)
		}
		if action == "" {
			if sess == nil {
				return nil
			}
			if node := sess.Node(); node != "" {
				return printRemoteSessionHint(os.Stdout, node, sess.State().SessionID(), sess.State().CWD())
			}
			return printCoordinatedResumeInstructions(os.Stdout, savedDir, cwd, sess.State())
		}
	}
	return nil
}

func printCoordinatedResumeInstructions(w io.Writer, saved savedSessionDir, launchCWD string, state sdk.SessionState) error {
	id, project := state.SessionID(), state.CWD()
	if id == "" || project == "" || saved.project != project {
		return nil
	}
	storage, err := sessionpkg.NewStorageAt(saved.path)
	if err != nil {
		slog.Debug("resume hint: open session storage", "error", err)
		return nil
	}
	// --resume requires a saved session even when its worker is still running.
	if _, err := savedSessionHeader(storage, project, id); err != nil {
		slog.Debug("resume hint: verify saved session", "error", err)
		return nil
	}
	if project == launchCWD {
		project = ""
	}
	return printResumeInstructions(w, id, project)
}

// A picker opened during coordinator replacement must not drop local drafts
// or fall back to a standalone session. Ctrl+C still ends the wait.
func waitForInteractiveCoordinator(ctx context.Context, socket string) (*client.CoordinatedClient, error) {
	for warned := false; ; warned = true {
		c, err := findInteractiveCoordinator(ctx, socket)
		if err != nil || c != nil {
			return c, err
		}
		if !warned {
			writeLine(os.Stderr, "Waiting for the Tau coordinator to return (Ctrl+C to exit)…")
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// The TUI may have reattached after a daemon restart while its picker
// connection stayed disconnected. Confirmed stop uses a fresh connection.
func stopInteractiveInstance(ctx context.Context, socket, instanceID string) (err error) {
	c, err := findInteractiveCoordinator(ctx, socket)
	if err != nil {
		return err
	}
	if c == nil {
		return errors.New("coordinator is not listening; no stop was sent")
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return c.StopInstance(ctx, instanceID)
}

type instanceManagementResult struct {
	changes map[string]string // old instance ID to replacement, or empty if stopped
	notice  string
}

// Apply results on the UI side, which owns the draft map and the current view.
func (r instanceManagementResult) apply(action, current string, drafts map[string]string, picker *tui.InstancePickerState) string {
	for old, replacement := range r.changes {
		if action == tui.InstanceActionStop {
			delete(drafts, old)
		} else if replacement != "" {
			if draft, ok := drafts[old]; ok {
				drafts[replacement] = draft
				delete(drafts, old)
			}
		}
		if current == old {
			current = replacement
		}
		if picker.FocusID == old {
			picker.FocusID = replacement
		}
	}
	return current
}

func startTUIInstanceManagement(ctx context.Context, socket string, choice tui.InstanceSelection, finish func(instanceManagementResult) (string, string, map[string]string)) *tui.InstancePickerJob {
	done := make(chan struct{})
	var result instanceManagementResult
	go func() {
		defer close(done)
		// Stops and relaunches can stall requests on their connection. Keep
		// them off the picker's link as well as off the UI loop.
		c, err := findInteractiveCoordinator(ctx, socket)
		if err != nil {
			result.notice = err.Error()
			return
		}
		if c == nil {
			result.notice = "Coordinator is not listening; no instance action was sent."
			return
		}
		result = manageTUIInstances(ctx, c, choice)
		if err := c.Close(); err != nil {
			result.notice += " · Close instance action connection: " + err.Error()
		}
	}()
	notice := "Restarting 1 instance…"
	if len(choice.Targets) > 1 {
		notice = fmt.Sprintf("Restarting %d instances…", len(choice.Targets))
	}
	if choice.Action == tui.InstanceActionStop {
		notice = "Stopping instance…"
	}
	return &tui.InstancePickerJob{
		Targets: choice.Targets, Notice: notice, Done: done,
		Finish: func() (string, string, map[string]string) { return finish(result) },
	}
}

func manageTUIInstances(ctx context.Context, c *client.CoordinatedClient, choice tui.InstanceSelection) (result instanceManagementResult) {
	result.changes = make(map[string]string, len(choice.Targets))
	if choice.Action == tui.InstanceActionStop {
		instance := choice.Targets[0]
		stopCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		if err := c.StopInstance(stopCtx, instance.ID); err != nil {
			result.notice = "Stop instance: " + err.Error()
			return result
		}
		result.changes[instance.ID] = ""
		if err := waitForInstanceExit(stopCtx, c, instance.ID); err != nil {
			result.notice = "Waiting for stopped instance: " + err.Error()
			return result
		}
		result.notice = "Stopped instance " + instance.ID[:min(8, len(instance.ID))]
		return result
	}
	var restarted int
	var failures []string
	// Restart one at a time so shutdowns and launches don't contend for slots.
	for _, target := range choice.Targets {
		if ctx.Err() != nil {
			break
		}
		targetCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		replacement, stopped, err := restartTUIInstance(targetCtx, c, target)
		cancel()
		if stopped {
			result.changes[target.ID] = ""
		}
		if err != nil {
			if len(failures) < 3 {
				failures = append(failures, fmt.Sprintf("%s: %v", target.ID[:min(8, len(target.ID))], err))
			}
			if c.Err() != nil || errors.Is(err, client.ErrOutcomeUnknown) {
				break
			}
			continue
		}
		restarted++
		result.changes[target.ID] = replacement.ID
	}
	result.notice = fmt.Sprintf("Restarted %d of %d instances", restarted, len(choice.Targets))
	if len(failures) != 0 {
		result.notice += " · " + strings.Join(failures, " · ")
	}
	return result
}

// instanceStartOptions applies --unsafe to the instances this client starts.
func instanceStartOptions(cmd *cli.Command) []client.StartOption {
	if cmd.Bool("unsafe") {
		return []client.StartOption{client.Unsafe()}
	}
	return nil
}

func restartTUIInstance(ctx context.Context, c *client.CoordinatedClient, target coord.Instance) (*coord.Instance, bool, error) {
	if target.Node != "" && target.Unsafe && !c.CanStartUnsafeOnNodes() {
		return nil, false, fmt.Errorf("instance runs outside the sandbox on %s, and this daemon can't start it there again; restart the daemon on the current build", target.Node)
	}
	// Check that the daemon can resume sessions before shutting anything down.
	if !slices.Contains(c.Welcome().Operations, coord.OperationSavedSessionLaunch) || target.SessionID == "" || !filepath.IsAbs(target.CWD) ||
		target.Node != "" && !c.ShowsNodeInstances() {
		return nil, false, errors.New("instance cannot be restarted through this coordinator")
	}
	if err := c.StopInstanceForRestart(ctx, target.ID, target.SessionID); err != nil {
		return nil, false, fmt.Errorf("stop worker: %w", err)
	}
	if err := waitForInstanceExit(ctx, c, target.ID); err != nil {
		return nil, true, fmt.Errorf("wait for worker exit: %w", err)
	}
	startCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var instance *coord.Instance
	var err error
	if target.Node != "" {
		start := client.NodeStart{Node: target.Node, Directory: target.CWD, SessionID: target.SessionID, Name: target.Name, RequestID: c.NewStartRequestID(), Unsafe: target.Unsafe}
		var started client.NodeStarted
		started, err = c.StartOnNode(startCtx, start)
		if e, ok := errors.AsType[*coord.Error](err); ok && e.Code == coord.CodeTrustRequired {
			// The instance ran without a trust decision on the node, so it
			// resumes without the project's resources; a restart never grants trust.
			start.Trust = coord.TrustNo
			started, err = c.StartOnNode(startCtx, start)
		}
		instance = started.Instance
	} else {
		var opts []client.StartOption
		if target.Unsafe {
			opts = append(opts, client.Unsafe())
		}
		instance, err = c.StartNamedSavedSession(startCtx, target.CWD, target.SessionID, target.Name, opts...)
	}
	if err != nil {
		return nil, true, fmt.Errorf("worker stopped but could not resume session %s: %w", target.SessionID, err)
	}
	return instance, true, nil
}

func waitForInstanceExit(ctx context.Context, c *client.CoordinatedClient, id string) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		instances, err := c.ListInstances(ctx)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(instances, func(inst coord.Instance) bool { return inst.ID == id && inst.LinkState != coord.LinkExited }) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func pickTUIInstance(ctx context.Context, c *client.CoordinatedClient, cwd, current, notice string, state *tui.InstancePickerState, job *tui.InstancePickerJob, start func(tui.InstanceSelection) *tui.InstancePickerJob) (choice tui.InstanceSelection, err error) {
	watchCtx, cancel := context.WithTimeout(ctx, coordinatorStartupTimeout)
	instances, err := c.WatchInstances(watchCtx)
	cancel()
	if err != nil {
		return tui.InstanceSelection{}, fmt.Errorf("watch Tau instances: %w", err)
	}
	choice, err = tui.SelectInstance(ctx, instances, c.Events(), cwd, current, notice, state, job, start)
	if c.Err() != nil {
		return tui.InstanceSelection{}, errors.Join(err, c.Err())
	}
	unwatchCtx, cancel := context.WithTimeout(ctx, coordinatorStartupTimeout)
	defer cancel()
	if unwatchErr := c.UnwatchInstances(unwatchCtx); unwatchErr != nil {
		return tui.InstanceSelection{}, errors.Join(err, unwatchErr)
	}
	// Unwatch's acknowledgment follows all updates for this subscription.
	// Drain them before a future WatchInstances takes a fresh baseline.
	for {
		select {
		case _, ok := <-c.Events():
			if !ok {
				return tui.InstanceSelection{}, errors.Join(err, c.Err())
			}
		default:
			return choice, err
		}
	}
}
