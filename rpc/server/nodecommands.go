package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/losinggeneration/tau/agent"
	"github.com/losinggeneration/tau/rpc/coord"
)

// nodeCancelWait bounds how long a cancelled node_run keeps waiting for the
// command's outcome.
var nodeCancelWait = 10 * time.Second

const (
	nodeDefaultTimeoutSeconds = 600
	nodeMaxTimeoutSeconds     = 3600
)

var (
	errNodeLinkLost       = errors.New("the link to the coordinator was lost; the command was stopped on the node and its exit status is unknown")
	errNodeWorkerStopping = errors.New("this instance is stopping; the command was stopped on the node and its exit status is unknown")
	errNodeWindow         = errors.New("the coordinator sent more updates than the flow-control window allows; the command was stopped on the node")
)

// NodeCommands lets an agent run commands on nodes through its worker's
// coordinator.
type NodeCommands struct {
	nodes []string

	mu      sync.Mutex
	writer  *workerWriter
	running map[string]*nodeCommand
	stopped bool
}

// NewNodeCommands returns the bridge for the nodes an agent may use.
func NewNodeCommands(nodes []string) *NodeCommands {
	return &NodeCommands{nodes: slices.Clone(nodes), running: make(map[string]*nodeCommand)}
}

// Tool returns the node_run tool.
func (n *NodeCommands) Tool() agent.Tool {
	return agent.Tool{
		Name: "node_run",
		Description: "Run a shell command on another machine (a node) against a synced copy of this project's working tree, " +
			"including uncommitted changes. Use it for builds and tests that can't or shouldn't run here. " +
			"The node may have a different OS, CPU architecture and installed tools. " +
			"Files the command creates stay on the node unless listed in result_files. " +
			"Available nodes: " + strings.Join(n.nodes, ", ") + ".",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node": map[string]any{
					"type":        "string",
					"enum":        slices.Clone(n.nodes),
					"description": "The node to run on.",
				},
				"command": map[string]any{
					"type":        "string",
					"description": "The shell command to run in the project directory on the node.",
				},
				"timeout": map[string]any{
					"type":        "integer",
					"description": "Maximum run time in seconds (default 600, max 3600).",
				},
				"sync": map[string]any{
					"type":        "boolean",
					"description": "Sync the working tree to the node first (default true). Turn off only to rerun against what the node already has.",
				},
				"result_files": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Files to copy back when the command ends, as paths relative to the project directory, such as screenshots and logs. They are written to the same paths here.",
				},
			},
			"required": []string{"node", "command"},
		},
		Execute: n.execute,
	}
}

// attach connects n to the writer that owns the worker's coordinator link.
// Call it before the link is dialed.
func (n *NodeCommands) attach(w *workerWriter) {
	w.nodes = n
	n.mu.Lock()
	n.writer = w
	n.mu.Unlock()
}

// nodeCommand is one run_command in flight on one coordinator link.
type nodeCommand struct {
	id     string
	writer *workerWriter
	link   *coord.Link
	// frames holds command_update and response frames routed from the link.
	frames chan coord.Frame
	// done closes when the command can't continue; failure says why.
	done       chan struct{}
	failure    error
	failOnce   sync.Once
	cancelOnce sync.Once
}

func (c *nodeCommand) fail(err error) {
	c.failOnce.Do(func() {
		c.failure = err
		close(c.done)
	})
}

// send writes f on the command's link, if that link is still current.
func (c *nodeCommand) send(f coord.Frame) {
	w := c.writer
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.link == nil || w.link != c.link {
		return
	}
	if err := w.link.Send(f); err != nil {
		w.disconnect(err)
	}
}

func (c *nodeCommand) cancel() {
	c.cancelOnce.Do(func() { c.send(coord.Frame{Type: coord.TypeCancelCommand, ID: c.id}) })
}

// start registers a command on the current link and sends its run_command.
func (n *NodeCommands) start(node string, run coord.CommandRun) (*nodeCommand, error) {
	n.mu.Lock()
	w, stopped := n.writer, n.stopped
	n.mu.Unlock()
	if stopped {
		return nil, errors.New("this instance is stopping")
	}
	if w == nil {
		return nil, errors.New("this instance isn't connected to its coordinator")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.link == nil {
		return nil, errors.New("this instance isn't connected to its coordinator")
	}
	if !slices.Contains(w.operations, coord.TypeRunCommand) {
		return nil, errors.New("its coordinator doesn't offer them; it may run an older Tau or have no nodes configured")
	}
	c := &nodeCommand{
		id: uuid.NewString(), writer: w, link: w.link,
		frames: make(chan coord.Frame, 2*coord.CommandWindow),
		done:   make(chan struct{}),
	}
	n.mu.Lock()
	if n.stopped {
		n.mu.Unlock()
		return nil, errors.New("this instance is stopping")
	}
	n.running[c.id] = c
	n.mu.Unlock()
	if err := w.link.Send(coord.Frame{Type: coord.TypeRunCommand, ID: c.id, Node: node, Run: &run}); err != nil {
		n.forget(c)
		if !errors.Is(err, coord.ErrFrameTooLarge) {
			w.disconnect(err)
		}
		return nil, fmt.Errorf("sending the request to the coordinator failed: %w", err)
	}
	return c, nil
}

func (n *NodeCommands) forget(c *nodeCommand) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.running[c.id] == c {
		delete(n.running, c.id)
	}
}

// route hands a frame read from link to the command it belongs to. It never
// blocks: a command whose buffer is full has had its window broken.
func (n *NodeCommands) route(link *coord.Link, f coord.Frame) {
	if f.Type != coord.TypeCommandUpdate && f.Type != coord.TypeResponse {
		return
	}
	n.mu.Lock()
	c := n.running[f.ID]
	n.mu.Unlock()
	if c == nil || c.link != link {
		return
	}
	select {
	case c.frames <- f:
	default:
		c.fail(errNodeWindow)
	}
}

// linkLost ends every command running on link. The caller holds the
// writer's mu.
func (n *NodeCommands) linkLost(link *coord.Link) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.running {
		if c.link == link {
			c.fail(errNodeLinkLost)
		}
	}
}

// stop cancels every running command and refuses new ones.
func (n *NodeCommands) stop() {
	n.mu.Lock()
	n.stopped = true
	running := slices.Collect(maps.Values(n.running))
	n.mu.Unlock()
	for _, c := range running {
		c.cancel()
		c.fail(errNodeWorkerStopping)
	}
}

func nodeToolError(text string) *agent.ToolResult {
	return &agent.ToolResult{Content: text, IsError: true}
}

func (n *NodeCommands) execute(tc agent.ToolContext) (*agent.ToolResult, error) {
	req, problem := n.parse(tc.Args)
	if problem != "" {
		return nodeToolError(problem), nil
	}
	ctx := tc.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nodeToolError(req.node + ": cancelled before it was sent"), nil
	}
	c, err := n.start(req.node, req.run)
	if err != nil {
		return nodeToolError("Remote commands aren't available from this instance right now: " + err.Error() + "."), nil
	}
	defer n.forget(c)
	run := &nodeRun{
		node: req.node, timeoutSeconds: req.timeoutSeconds, results: req.run.Results,
		onUpdate: tc.OnUpdate, fileErrs: make(map[string]error),
	}
	if c.writer.server != nil {
		run.dir = c.writer.server.projectCWD
	}
	ctxDone := ctx.Done()
	var expired <-chan time.Time
	for {
		select {
		case f := <-c.frames:
			if f.Type == coord.TypeResponse {
				return run.finish(f), nil
			}
			run.handle(f.Update)
			c.send(coord.Frame{Type: coord.TypeCommandAck, ID: c.id, Acked: 1})
		case <-c.done:
			c.cancel()
			if f, ok := run.drain(c.frames); ok {
				return run.finish(f), nil
			}
			return run.failed(c.failure.Error()), nil
		case <-ctxDone:
			ctxDone = nil
			c.cancel()
			expired = time.After(nodeCancelWait)
		case <-expired:
			return run.failed("cancelled, but the coordinator didn't report how the command ended, so its outcome is unknown"), nil
		}
	}
}

type nodeRequest struct {
	node           string
	run            coord.CommandRun
	timeoutSeconds float64
}

func (n *NodeCommands) parse(args map[string]any) (nodeRequest, string) {
	var req nodeRequest
	node, _ := args["node"].(string)
	if !slices.Contains(n.nodes, node) {
		return req, "node must be one of: " + strings.Join(n.nodes, ", ")
	}
	command, ok := args["command"].(string)
	if !ok || strings.TrimSpace(command) == "" {
		return req, "command must be a non-empty shell command"
	}
	if len(command) > coord.MaxCommandBytes {
		return req, fmt.Sprintf("command must be at most %d bytes", coord.MaxCommandBytes)
	}
	timeout := float64(nodeDefaultTimeoutSeconds)
	if v, present := args["timeout"]; present && v != nil {
		seconds, ok := nodeNumber(v)
		if !ok || !(seconds > 0) {
			return req, "timeout must be a positive number of seconds"
		}
		timeout = min(seconds, nodeMaxTimeoutSeconds)
	}
	syncFirst := true
	if v, present := args["sync"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			return req, "sync must be true or false"
		}
		syncFirst = b
	}
	results, problem := nodeResultFiles(args["result_files"])
	if problem != "" {
		return req, problem
	}
	req.node = node
	req.timeoutSeconds = timeout
	// The agent reads both streams as one text, so they keep the order the
	// command wrote them in.
	req.run = coord.CommandRun{Command: command, TimeoutMS: int64(timeout * 1000), Results: results, NoSync: !syncFirst, Merge: true}
	return req, ""
}

func nodeNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func nodeResultFiles(v any) ([]string, string) {
	const shape = "result_files must be an array of strings"
	var paths []string
	switch list := v.(type) {
	case nil:
		return nil, ""
	case []string:
		paths = slices.Clone(list)
	case []any:
		for _, item := range list {
			p, ok := item.(string)
			if !ok {
				return nil, shape
			}
			paths = append(paths, p)
		}
	default:
		return nil, shape
	}
	if len(paths) > coord.MaxCommandResults {
		return nil, fmt.Sprintf("result_files may name at most %d files", coord.MaxCommandResults)
	}
	for _, p := range paths {
		if !coord.ValidResultPath(p) {
			return nil, fmt.Sprintf("result_files entry %q must be a clean relative path inside the project and outside .git", p)
		}
	}
	return paths, ""
}

// nodeRun gathers what one command sends back.
type nodeRun struct {
	node           string
	timeoutSeconds float64
	results        []string
	dir            string
	onUpdate       func(*agent.ToolResult)

	output      []byte
	queuedShown bool
	files       *coord.ResultFiles
	filesErr    error
	fileErrs    map[string]error
	saved       []string
}

func (r *nodeRun) report(text string) {
	if r.onUpdate != nil {
		r.onUpdate(&agent.ToolResult{Content: text})
	}
}

func (r *nodeRun) handle(u *coord.CommandUpdate) {
	if u == nil {
		return
	}
	switch u.Stage {
	case coord.CommandQueued:
		if !r.queuedShown {
			r.queuedShown = true
			noun := "commands"
			if u.Ahead == 1 {
				noun = "command"
			}
			r.report(fmt.Sprintf("Waiting for %s: %d %s ahead\n", r.node, u.Ahead, noun))
		}
	case coord.CommandSyncing:
		r.report(fmt.Sprintf("Syncing to %s...\n", r.node))
	}
	for _, chunk := range [][]byte{u.Stdout, u.Stderr} {
		if len(chunk) > 0 {
			r.output = append(r.output, chunk...)
			r.report(string(chunk))
		}
	}
	if u.File != "" {
		r.writeFile(u.File, u.Data)
	}
}

// drain handles the frames already routed to a command that can't continue,
// and returns its response if one arrived.
func (r *nodeRun) drain(frames <-chan coord.Frame) (coord.Frame, bool) {
	for {
		select {
		case f := <-frames:
			if f.Type == coord.TypeResponse {
				return f, true
			}
			r.handle(f.Update)
		default:
			return coord.Frame{}, false
		}
	}
}

// writeFile keeps the first error for each file and drops its later chunks.
func (r *nodeRun) writeFile(path string, data []byte) {
	if _, failed := r.fileErrs[path]; failed {
		return
	}
	if r.files == nil && r.filesErr == nil {
		r.files, r.filesErr = coord.NewResultFiles(r.dir, r.results)
	}
	err := r.filesErr
	if err == nil {
		err = r.files.Write(path, data)
	}
	if err != nil {
		r.fileErrs[path] = err
	}
}

func (r *nodeRun) closeFiles() {
	if r.files == nil {
		return
	}
	err := r.files.Close()
	r.saved = r.files.Saved()
	r.files = nil
	if err != nil && len(r.saved) > 0 {
		last := r.saved[len(r.saved)-1]
		if _, failed := r.fileErrs[last]; !failed {
			r.fileErrs[last] = err
		}
	}
}

// text finishes the output like the bash tool and appends facts after it.
func (r *nodeRun) text(facts ...string) (content, fullOutputPath string) {
	output, _, fullOutputPath := agent.NewDefaultBashOps().FinishOutput(string(r.output))
	content = strings.Join(facts, "\n")
	if output = strings.TrimRight(output, "\n"); output != "" {
		content = output + "\n\n" + content
	}
	return content, fullOutputPath
}

func (r *nodeRun) failed(reason string) *agent.ToolResult {
	r.closeFiles()
	content, full := r.text(fmt.Sprintf("[%s: %s]", r.node, reason))
	details := map[string]any{"node": r.node, "error": reason}
	if full != "" {
		details["full_output_path"] = full
	}
	return &agent.ToolResult{Content: content, IsError: true, Details: details}
}

func (r *nodeRun) finish(f coord.Frame) *agent.ToolResult {
	r.closeFiles()
	o := f.Outcome
	if o == nil {
		message := "the coordinator replied without an outcome"
		details := map[string]any{"node": r.node}
		if f.Error != nil {
			message = f.Error.Message
			if message == "" {
				message = f.Error.Code
			}
			details["error_code"] = f.Error.Code
		}
		content, full := r.text(r.node + ": " + message)
		if full != "" {
			details["full_output_path"] = full
		}
		return &agent.ToolResult{Content: content, IsError: true, Details: details}
	}
	facts := append([]string{r.endLine(o)}, r.fileLines(o.Files)...)
	content, full := r.text(facts...)
	details := map[string]any{"node": r.node, "exit_code": o.ExitCode, "duration_ms": o.DurationMS}
	if o.Interrupted != "" {
		details["interrupted"] = o.Interrupted
	}
	if len(r.results) > 0 {
		details["files"] = r.fileDetails(o.Files)
	}
	if full != "" {
		details["full_output_path"] = full
	}
	return &agent.ToolResult{Content: content, IsError: o.ExitCode != 0 || o.Interrupted != "", Details: details}
}

func (r *nodeRun) endLine(o *coord.CommandOutcome) string {
	switch o.Interrupted {
	case "":
		duration := strconv.FormatFloat(float64(o.DurationMS)/1000, 'f', 1, 64) + "s"
		if o.ExitCode == -1 {
			return fmt.Sprintf("[%s: ended by a signal after %s]", r.node, duration)
		}
		return fmt.Sprintf("[%s: exit %d after %s]", r.node, o.ExitCode, duration)
	case coord.InterruptTimeout:
		return fmt.Sprintf("[%s: timed out after %ss and was stopped]", r.node, strconv.FormatFloat(r.timeoutSeconds, 'f', -1, 64))
	case coord.InterruptCancelled:
		return fmt.Sprintf("[%s: cancelled and stopped]", r.node)
	case coord.InterruptLinkLost:
		return fmt.Sprintf("[%s: the link to the node was lost; the command was stopped there and its exit status is unknown]", r.node)
	default:
		return fmt.Sprintf("[%s: stopped early (%s)]", r.node, o.Interrupted)
	}
}

// fileProblem says why a reported file isn't here, or "" when it was saved.
func (r *nodeRun) fileProblem(f coord.CommandFile) string {
	switch {
	case f.Error != "":
		return f.Error
	case r.fileErrs[f.Path] != nil:
		return "couldn't be saved here: " + r.fileErrs[f.Path].Error()
	case !slices.Contains(r.saved, f.Path):
		return "couldn't be saved here: no data arrived"
	}
	return ""
}

func (r *nodeRun) fileLines(files []coord.CommandFile) []string {
	var saved, lines []string
	for _, f := range files {
		if problem := r.fileProblem(f); problem != "" {
			lines = append(lines, fmt.Sprintf("[result file %s: %s]", f.Path, problem))
			continue
		}
		saved = append(saved, fmt.Sprintf("%s (%s)", f.Path, decimalSize(f.Size)))
	}
	if len(saved) > 0 {
		lines = append([]string{"[result files saved here: " + strings.Join(saved, ", ") + "]"}, lines...)
	}
	return lines
}

func (r *nodeRun) fileDetails(files []coord.CommandFile) []map[string]any {
	details := make([]map[string]any, 0, len(files))
	for _, f := range files {
		entry := map[string]any{"path": f.Path, "size": f.Size}
		if problem := r.fileProblem(f); problem != "" {
			entry["error"] = problem
		} else {
			entry["saved"] = true
		}
		details = append(details, entry)
	}
	return details
}

// decimalSize formats n in decimal units, such as 512 B or 1.4 kB.
func decimalSize(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10) + " B"
	}
	units := []string{"kB", "MB", "GB", "TB"}
	v := float64(n) / 1000
	var i int
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0") + " " + units[i]
}
