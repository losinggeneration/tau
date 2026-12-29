package server

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/losinggeneration/tau/agent"
	"github.com/losinggeneration/tau/rpc/coord"
)

// nodeHarness connects NodeCommands to an in-memory coordinator link and
// runs the worker's read loop on it.
type nodeHarness struct {
	nodes  *NodeCommands
	writer *workerWriter
	link   *coord.Link
	peer   *coord.Link
	frames chan coord.Frame
	dir    string
}

func startNodeCommands(t *testing.T, operations []string) *nodeHarness {
	t.Helper()
	workerSide, coordinatorSide := net.Pipe()
	h := &nodeHarness{
		nodes: NewNodeCommands([]string{"n64", "build"}),
		link:  coord.NewLink(workerSide), peer: coord.NewLink(coordinatorSide),
		frames: make(chan coord.Frame, 256), dir: t.TempDir(),
	}
	h.writer = &workerWriter{server: &Server{projectCWD: h.dir}, link: h.link, operations: operations, instance: coord.Instance{ID: "instance"}}
	h.nodes.attach(h.writer)
	ctx, cancel := context.WithCancel(t.Context())
	var reads sync.WaitGroup
	reads.Go(func() {
		h.writer.readCommands(ctx, ctx, h.link, make(chan coord.Frame))
		h.writer.loseLink(h.link)
	})
	reads.Go(func() {
		defer close(h.frames)
		for {
			f, err := h.peer.Read()
			if err != nil {
				return
			}
			h.frames <- f
		}
	})
	t.Cleanup(func() {
		cancel()
		if err := h.peer.Close(); err != nil {
			t.Error(err)
		}
		reads.Wait()
		h.writer.closing.Wait()
	})
	return h
}

func (h *nodeHarness) next(t *testing.T) coord.Frame {
	t.Helper()
	select {
	case f, ok := <-h.frames:
		if !ok {
			t.Fatal("link closed")
		}
		return f
	case <-time.After(time.Second):
		t.Fatal("no frame from the worker")
		return coord.Frame{}
	}
}

// quiet fails if the worker sends anything for a short while.
func (h *nodeHarness) quiet(t *testing.T) {
	t.Helper()
	select {
	case f, ok := <-h.frames:
		if ok {
			t.Fatalf("unexpected frame %+v", f)
		}
	case <-time.After(30 * time.Millisecond):
	}
}

func (h *nodeHarness) send(t *testing.T, f coord.Frame) {
	t.Helper()
	if err := h.peer.Send(f); err != nil {
		t.Fatal(err)
	}
}

// update sends u for id and waits for its acknowledgment.
func (h *nodeHarness) update(t *testing.T, id string, u coord.CommandUpdate) {
	t.Helper()
	h.send(t, coord.Frame{Type: coord.TypeCommandUpdate, ID: id, Update: &u})
	if ack := h.next(t); ack.Type != coord.TypeCommandAck || ack.ID != id || ack.Acked != 1 {
		t.Fatalf("expected an acknowledgment for %s, got %+v", id, ack)
	}
}

func (h *nodeHarness) respond(t *testing.T, id string, outcome coord.CommandOutcome) {
	t.Helper()
	h.send(t, coord.Frame{Type: coord.TypeResponse, ID: id, Outcome: &outcome})
}

func (h *nodeHarness) request(t *testing.T) coord.Frame {
	t.Helper()
	req := h.next(t)
	if req.Type != coord.TypeRunCommand || req.Run == nil {
		t.Fatalf("expected run_command, got %+v", req)
	}
	return req
}

type nodeCall struct {
	updates chan string
	done    chan *agent.ToolResult
}

func (h *nodeHarness) call(ctx context.Context, args map[string]any) *nodeCall {
	c := &nodeCall{updates: make(chan string, 256), done: make(chan *agent.ToolResult, 1)}
	tool := h.nodes.Tool()
	go func() {
		res, err := tool.Execute(agent.ToolContext{Context: ctx, Args: args, OnUpdate: func(r *agent.ToolResult) { c.updates <- r.Content }})
		if err != nil {
			res = &agent.ToolResult{Content: "execute: " + err.Error()}
		}
		c.done <- res
	}()
	return c
}

func (c *nodeCall) result(t *testing.T) *agent.ToolResult {
	t.Helper()
	select {
	case res := <-c.done:
		return res
	case <-time.After(time.Second):
		t.Fatal("node_run did not return")
		return nil
	}
}

// handled returns the update reported before the last acknowledgment.
func (c *nodeCall) handled(t *testing.T) string {
	t.Helper()
	select {
	case u := <-c.updates:
		return u
	default:
		t.Fatal("acknowledged before reporting the update")
		return ""
	}
}

func (c *nodeCall) noUpdate(t *testing.T) {
	t.Helper()
	select {
	case u := <-c.updates:
		t.Fatalf("unexpected update %q", u)
	default:
	}
}

func nodeDetails(t *testing.T, res *agent.ToolResult) map[string]any {
	t.Helper()
	details, ok := res.Details.(map[string]any)
	if !ok {
		t.Fatalf("details = %#v", res.Details)
	}
	return details
}

func TestNodeRunToolShape(t *testing.T) {
	tool := NewNodeCommands([]string{"n64", "build"}).Tool()
	if tool.Name != "node_run" {
		t.Fatalf("name = %q", tool.Name)
	}
	if !strings.HasSuffix(tool.Description, "Available nodes: n64, build.") {
		t.Fatalf("description = %q", tool.Description)
	}
	if required := tool.Parameters["required"]; !reflect.DeepEqual(required, []string{"node", "command"}) {
		t.Fatalf("required = %#v", required)
	}
	properties, ok := tool.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties = %#v", tool.Parameters["properties"])
	}
	node, ok := properties["node"].(map[string]any)
	if !ok || !reflect.DeepEqual(node["enum"], []string{"n64", "build"}) {
		t.Fatalf("node = %#v", properties["node"])
	}
	for _, name := range []string{"command", "timeout", "sync", "result_files"} {
		if _, ok := properties[name]; !ok {
			t.Fatalf("missing parameter %s", name)
		}
	}
}

func TestNodeRunRefusesBadArguments(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	tooMany := make([]any, coord.MaxCommandResults+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("f%d", i)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing node", map[string]any{"command": "make"}, "node must be one of: n64, build"},
		{"unknown node", map[string]any{"node": "other", "command": "make"}, "node must be one of"},
		{"missing command", map[string]any{"node": "n64"}, "command"},
		{"blank command", map[string]any{"node": "n64", "command": " \t\n"}, "command"},
		{"long command", map[string]any{"node": "n64", "command": strings.Repeat("x", coord.MaxCommandBytes+1)}, "command"},
		{"zero timeout", map[string]any{"node": "n64", "command": "make", "timeout": float64(0)}, "timeout"},
		{"negative timeout", map[string]any{"node": "n64", "command": "make", "timeout": float64(-5)}, "timeout"},
		{"text timeout", map[string]any{"node": "n64", "command": "make", "timeout": "ten"}, "timeout"},
		{"text sync", map[string]any{"node": "n64", "command": "make", "sync": "yes"}, "sync"},
		{"result files not a list", map[string]any{"node": "n64", "command": "make", "result_files": "a.log"}, "result_files"},
		{"result file not text", map[string]any{"node": "n64", "command": "make", "result_files": []any{1}}, "result_files"},
		{"too many result files", map[string]any{"node": "n64", "command": "make", "result_files": tooMany}, "result_files"},
		{"escaping result file", map[string]any{"node": "n64", "command": "make", "result_files": []any{"../a.log"}}, "result_files"},
		{"git result file", map[string]any{"node": "n64", "command": "make", "result_files": []any{".git/config"}}, "result_files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := h.nodes.Tool().Execute(agent.ToolContext{Context: t.Context(), Args: tc.args})
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError || !strings.Contains(res.Content, tc.want) {
				t.Fatalf("result = %+v, want an error naming %q", res, tc.want)
			}
		})
	}
	h.quiet(t)
}

func TestNodeRunUnavailable(t *testing.T) {
	args := map[string]any{"node": "n64", "command": "make"}
	check := func(t *testing.T, nodes *NodeCommands, want string) {
		t.Helper()
		res, err := nodes.Tool().Execute(agent.ToolContext{Context: t.Context(), Args: args})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.Content, "Remote commands aren't available from this instance right now") || !strings.Contains(res.Content, want) {
			t.Fatalf("result = %+v", res)
		}
	}
	t.Run("never attached", func(t *testing.T) {
		check(t, NewNodeCommands([]string{"n64"}), "isn't connected")
	})
	t.Run("disconnected", func(t *testing.T) {
		nodes := NewNodeCommands([]string{"n64"})
		nodes.attach(&workerWriter{})
		check(t, nodes, "isn't connected")
	})
	t.Run("not offered", func(t *testing.T) {
		h := startNodeCommands(t, []string{coord.TypeCommand})
		check(t, h.nodes, "doesn't offer them")
		h.quiet(t)
	})
}

func TestNodeRunRequestFrame(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	var ids []string
	for _, tc := range []struct {
		name string
		args map[string]any
		want coord.CommandRun
	}{
		{"defaults", map[string]any{"node": "n64", "command": "make test"}, coord.CommandRun{Command: "make test", TimeoutMS: 600000, Merge: true}},
		{
			"given",
			map[string]any{"node": "build", "command": "go test ./...", "timeout": float64(30), "sync": false, "result_files": []any{"shot.png", "logs/run.log"}},
			coord.CommandRun{Command: "go test ./...", TimeoutMS: 30000, NoSync: true, Results: []string{"shot.png", "logs/run.log"}, Merge: true},
		},
		{"capped timeout", map[string]any{"node": "n64", "command": "make", "timeout": float64(7200), "sync": true}, coord.CommandRun{Command: "make", TimeoutMS: 3600000, Merge: true}},
		{
			"repeated result files",
			map[string]any{"node": "n64", "command": "make", "result_files": []any{"a.txt", "a.txt", "b.txt"}},
			coord.CommandRun{Command: "make", TimeoutMS: 600000, Results: []string{"a.txt", "b.txt"}, Merge: true},
		},
		{"unsafe ignored", map[string]any{"node": "n64", "command": "make", "unsafe": true}, coord.CommandRun{Command: "make", TimeoutMS: 600000, Merge: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := h.call(t.Context(), tc.args)
			req := h.request(t)
			if !coord.ValidRequestID(req.ID) || slices.Contains(ids, req.ID) {
				t.Fatalf("id %q isn't a fresh UUID (seen %q)", req.ID, ids)
			}
			ids = append(ids, req.ID)
			if req.Node != tc.args["node"] || req.CWD != "" || !reflect.DeepEqual(*req.Run, tc.want) {
				t.Fatalf("request = %+v run = %+v", req, *req.Run)
			}
			h.send(t, coord.Frame{Type: coord.TypeResponse, ID: req.ID, Error: &coord.Error{Code: coord.CodeUnavailable, Message: "not now"}})
			call.result(t)
		})
	}
}

func TestNodeRunFullRun(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make shot", "result_files": []any{"shot.png", "logs/run.log"}})
	id := h.request(t).ID

	h.update(t, id, coord.CommandUpdate{Stage: coord.CommandQueued, Ahead: 2})
	if got := call.handled(t); got != "Waiting for n64: 2 commands ahead\n" {
		t.Fatalf("queued update = %q", got)
	}
	h.update(t, id, coord.CommandUpdate{Stage: coord.CommandQueued, Ahead: 1})
	call.noUpdate(t)
	h.update(t, id, coord.CommandUpdate{Stage: coord.CommandSyncing})
	if got := call.handled(t); got != "Syncing to n64...\n" {
		t.Fatalf("syncing update = %q", got)
	}
	h.update(t, id, coord.CommandUpdate{Stage: coord.CommandRunning})
	call.noUpdate(t)
	for _, u := range []coord.CommandUpdate{{Stdout: []byte("out1\n")}, {Stderr: []byte("err1\n")}, {Stdout: []byte("out2\n")}} {
		h.update(t, id, u)
		if got, want := call.handled(t), string(u.Stdout)+string(u.Stderr); got != want {
			t.Fatalf("output update = %q, want %q", got, want)
		}
	}
	h.update(t, id, coord.CommandUpdate{File: "shot.png", Data: []byte("PNG")})
	h.update(t, id, coord.CommandUpdate{File: "logs/run.log", Data: []byte("log ")})
	h.update(t, id, coord.CommandUpdate{File: "logs/run.log", Data: []byte("line\n")})
	call.noUpdate(t)
	h.respond(t, id, coord.CommandOutcome{DurationMS: 1234, Files: []coord.CommandFile{{Path: "shot.png", Size: 3}, {Path: "logs/run.log", Size: 9}}})

	res := call.result(t)
	want := "out1\nerr1\nout2\n\n[n64: exit 0 after 1.2s]\n[result files saved here: shot.png (3 B), logs/run.log (9 B)]"
	if res.IsError || res.Content != want {
		t.Fatalf("result = %q (error %v), want %q", res.Content, res.IsError, want)
	}
	for path, content := range map[string]string{"shot.png": "PNG", "logs/run.log": "log line\n"} {
		data, err := os.ReadFile(filepath.Join(h.dir, path))
		if err != nil || string(data) != content {
			t.Fatalf("%s = %q, %v", path, data, err)
		}
	}
	details := nodeDetails(t, res)
	if details["node"] != "n64" || details["exit_code"] != 0 || details["duration_ms"] != int64(1234) {
		t.Fatalf("details = %#v", details)
	}
	for _, key := range []string{"interrupted", "full_output_path"} {
		if _, ok := details[key]; ok {
			t.Fatalf("details carry %s: %#v", key, details)
		}
	}
	files, ok := details["files"].([]map[string]any)
	if !ok || len(files) != 2 || files[0]["path"] != "shot.png" || files[0]["saved"] != true || files[1]["size"] != int64(9) {
		t.Fatalf("files = %#v", details["files"])
	}
	h.quiet(t)
}

func TestNodeRunOutcomes(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	for _, tc := range []struct {
		name    string
		outcome coord.CommandOutcome
		want    string
		isError bool
	}{
		{"exit 2", coord.CommandOutcome{ExitCode: 2, DurationMS: 500}, "[n64: exit 2 after 0.5s]", true},
		{"signal", coord.CommandOutcome{ExitCode: -1, DurationMS: 500}, "[n64: ended by a signal after 0.5s]", true},
		{"timeout", coord.CommandOutcome{ExitCode: -1, DurationMS: 30000, Interrupted: coord.InterruptTimeout}, "[n64: timed out after 30s and was stopped]", true},
		{"cancelled", coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptCancelled}, "[n64: cancelled and stopped]", true},
		{"link lost", coord.CommandOutcome{ExitCode: -1, Interrupted: coord.InterruptLinkLost}, "[n64: the link to the node was lost; the node stops the command when it notices, and its exit status is unknown]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make", "timeout": float64(30)})
			h.respond(t, h.request(t).ID, tc.outcome)
			res := call.result(t)
			if res.Content != tc.want || res.IsError != tc.isError {
				t.Fatalf("result = %q (error %v)", res.Content, res.IsError)
			}
			details := nodeDetails(t, res)
			if tc.outcome.Interrupted != "" && details["interrupted"] != tc.outcome.Interrupted {
				t.Fatalf("details = %#v", details)
			}
			if _, ok := details["files"]; ok {
				t.Fatalf("details list files nobody asked for: %#v", details)
			}
		})
	}
}

func TestNodeRunErrorResponse(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make"})
	id := h.request(t).ID
	h.update(t, id, coord.CommandUpdate{Stdout: []byte("hi\n")})
	h.send(t, coord.Frame{Type: coord.TypeResponse, ID: id, Error: &coord.Error{Code: coord.CodeUnavailable, Message: "node n64 isn't connected"}})
	res := call.result(t)
	if !res.IsError || res.Content != "hi\n\nn64: node n64 isn't connected" {
		t.Fatalf("result = %q (error %v)", res.Content, res.IsError)
	}
	if details := nodeDetails(t, res); details["error_code"] != coord.CodeUnavailable {
		t.Fatalf("details = %#v", details)
	}
}

func TestNodeRunErrorAfterSyncNamesTheCapture(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make"})
	id := h.request(t).ID
	h.update(t, id, coord.CommandUpdate{Stage: coord.CommandSyncing})
	call.handled(t)
	report := coord.SyncReport{Roots: []coord.SyncRoot{
		{Directory: h.dir, Target: "/home/u/app", Snapshot: "abc123", Captured: "20261228T064512Z-576ecf0c", Dropped: []string{"20261201T000000Z-0badc0de"}},
		{Directory: "/home/me/other lib", Target: "/home/u/lib", Kept: "20261228T064512Z-11111111"},
	}}
	h.send(t, coord.Frame{
		Type: coord.TypeResponse, ID: id, Sync: &report,
		Error: &coord.Error{Code: coord.CodeBusy, Message: "another origin holds the lease on the project"},
	})
	res := call.result(t)
	want := strings.Join([]string{
		fmt.Sprintf("[n64 had changes in %s; the sync saved them as 20261228T064512Z-576ecf0c. Get them with: tau node fetch n64 --snapshot 20261228T064512Z-576ecf0c]", h.dir),
		fmt.Sprintf("[n64 dropped its old snapshot 20261201T000000Z-0badc0de of %s]", h.dir),
		"[n64's own commits in /home/me/other lib are kept there under refs/tau/kept/20261228T064512Z-11111111]",
		"n64: another origin holds the lease on the project",
	}, "\n")
	if !res.IsError || res.Content != want {
		t.Fatalf("result = %q (error %v), want %q", res.Content, res.IsError, want)
	}
	if details := nodeDetails(t, res); details["error_code"] != coord.CodeBusy {
		t.Fatalf("details = %#v", details)
	}
}

func TestNodeRunSyncLines(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	for _, tc := range []struct {
		name   string
		report coord.SyncReport
		reply  func(*coord.Frame)
		want   string
	}{
		{
			"nothing saved on an error",
			coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/home/me/app", Target: "/home/u/app", Snapshot: "abc123", Files: 3}}},
			func(f *coord.Frame) {
				f.Error = &coord.Error{Code: coord.CodeCommandFailed, Message: "the sandbox isn't usable"}
			},
			"n64: the sandbox isn't usable",
		},
		{
			"capture elsewhere on success",
			coord.SyncReport{Roots: []coord.SyncRoot{{Directory: "/home/me/other lib", Target: "/home/u/lib", Captured: "it's"}}},
			func(f *coord.Frame) { f.Outcome = &coord.CommandOutcome{DurationMS: 500} },
			"[n64 had changes in /home/me/other lib; the sync saved them as it's. Get them with: tau node fetch n64 --snapshot 'it'\\''s' --project '/home/me/other lib']\n[n64: exit 0 after 0.5s]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make"})
			f := coord.Frame{Type: coord.TypeResponse, ID: h.request(t).ID}
			tc.reply(&f)
			if f.Outcome != nil {
				f.Outcome.Sync = &tc.report
			} else {
				f.Sync = &tc.report
			}
			h.send(t, f)
			if res := call.result(t); res.Content != tc.want || res.IsError != (f.Error != nil) {
				t.Fatalf("result = %q (error %v), want %q", res.Content, res.IsError, tc.want)
			}
		})
	}
}

func TestNodeRunSyncLinesEscapeControlCharacters(t *testing.T) {
	const hostile = "/home/me/a\nb\x1b[31m"
	r := &nodeRun{node: "n64", dir: "/home/me/app"}
	lines := r.syncLines(&coord.SyncReport{Roots: []coord.SyncRoot{
		{Directory: hostile, Target: "/home/u/a", Captured: "20261228T064512Z-576ecf0c", Kept: "k\x1b[1A", Dropped: []string{"d\u009b2J\x7f"}},
		{Directory: "/home/me/lib", Target: "/home/u/lib", Captured: "20261228T064512Z-11111111"},
	}})
	want := []string{
		`[n64 had changes in /home/me/a\nb\x1b[31m; the sync saved them as 20261228T064512Z-576ecf0c]`,
		`[n64's own commits in /home/me/a\nb\x1b[31m are kept there under refs/tau/kept/k\x1b[1A]`,
		`[n64 dropped its old snapshot d\u009b2J\x7f of /home/me/a\nb\x1b[31m]`,
		"[n64 had changes in /home/me/lib; the sync saved them as 20261228T064512Z-11111111. Get them with: tau node fetch n64 --snapshot 20261228T064512Z-11111111 --project /home/me/lib]",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	for _, line := range lines {
		if strings.ContainsAny(line, "\n\x1b\x7f\u009b") {
			t.Fatalf("line %q holds a raw control character", line)
		}
	}
}

func TestDisplayText(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/home/me/app", "/home/me/app"},
		{"/home/me/café lib", "/home/me/café lib"},
		{"a\tb\rc\nd", `a\tb\rc\nd`},
		{"\x00\x1b\x7f", `\x00\x1b\x7f`},
		{"\u0085\u009b", `\u0085\u009b`},
		{"bad\x9bbyte", `bad\x9bbyte`},
	} {
		if got := displayText(tc.in); got != tc.want {
			t.Errorf("displayText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNodeRunResultFileFailures(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	if err := os.WriteFile(filepath.Join(h.dir, "logs"), []byte("in the way"), 0o600); err != nil {
		t.Fatal(err)
	}
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make", "result_files": []any{"missing.log", "logs/run.log", "ok.txt"}})
	id := h.request(t).ID
	h.update(t, id, coord.CommandUpdate{File: "logs/run.log", Data: []byte("first")})
	h.update(t, id, coord.CommandUpdate{File: "logs/run.log", Data: []byte("second")})
	h.update(t, id, coord.CommandUpdate{File: "ok.txt"})
	h.respond(t, id, coord.CommandOutcome{Files: []coord.CommandFile{
		{Path: "missing.log", Error: "not found"}, {Path: "logs/run.log", Size: 11}, {Path: "ok.txt"},
	}})
	res := call.result(t)
	if res.IsError {
		t.Fatalf("failed result files made the result an error: %q", res.Content)
	}
	lines := strings.Split(res.Content, "\n")
	if len(lines) != 4 || lines[0] != "[n64: exit 0 after 0.0s]" || lines[1] != "[result files saved here: ok.txt (0 B)]" ||
		lines[2] != "[result file missing.log: not found]" || !strings.HasPrefix(lines[3], "[result file logs/run.log: ") {
		t.Fatalf("result = %q", res.Content)
	}
	if info, err := os.Stat(filepath.Join(h.dir, "ok.txt")); err != nil || info.Size() != 0 {
		t.Fatalf("empty result file: %v %v", info, err)
	}
}

func TestNodeRunCancelSendsOneCancel(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	ctx, cancel := context.WithCancel(t.Context())
	call := h.call(ctx, map[string]any{"node": "n64", "command": "sleep 100"})
	id := h.request(t).ID
	cancel()
	if f := h.next(t); f.Type != coord.TypeCancelCommand || f.ID != id {
		t.Fatalf("expected cancel_command, got %+v", f)
	}
	h.update(t, id, coord.CommandUpdate{Stdout: []byte("bye\n")})
	h.respond(t, id, coord.CommandOutcome{ExitCode: -1, DurationMS: 100, Interrupted: coord.InterruptCancelled})
	res := call.result(t)
	if !res.IsError || res.Content != "bye\n\n[n64: cancelled and stopped]" {
		t.Fatalf("result = %q (error %v)", res.Content, res.IsError)
	}
	h.quiet(t)
}

func TestNodeRunCancelWithoutReply(t *testing.T) {
	previous := nodeCancelWait
	nodeCancelWait = 20 * time.Millisecond
	t.Cleanup(func() { nodeCancelWait = previous })
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	ctx, cancel := context.WithCancel(t.Context())
	call := h.call(ctx, map[string]any{"node": "n64", "command": "sleep 100"})
	id := h.request(t).ID
	cancel()
	if f := h.next(t); f.Type != coord.TypeCancelCommand || f.ID != id {
		t.Fatalf("expected cancel_command, got %+v", f)
	}
	res := call.result(t)
	if !res.IsError || !strings.Contains(res.Content, "outcome is unknown") {
		t.Fatalf("result = %q (error %v)", res.Content, res.IsError)
	}
}

func TestNodeRunLinkLost(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make"})
	id := h.request(t).ID
	h.update(t, id, coord.CommandUpdate{Stdout: []byte("partial\n")})
	if err := h.peer.Close(); err != nil {
		t.Fatal(err)
	}
	res := call.result(t)
	want := "partial\n\n[n64: " + errNodeLinkLost.Error() + "]"
	if !res.IsError || res.Content != want {
		t.Fatalf("result = %q (error %v), want %q", res.Content, res.IsError, want)
	}
	if !strings.Contains(res.Content, "coordinator was lost") || !strings.Contains(res.Content, "exit status is unknown") || strings.Contains(res.Content, "was stopped") {
		t.Fatalf("result doesn't explain the lost link without claiming the command stopped: %q", res.Content)
	}
}

func TestNodeRunTimeouts(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	for _, seconds := range []float64{0.001, 0, -1, 0.5, 1.9} {
		res, err := h.nodes.Tool().Execute(agent.ToolContext{Context: t.Context(), Args: map[string]any{"node": "n64", "command": "make", "timeout": seconds}})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(res.Content, "timeout") {
			t.Fatalf("timeout %v: result = %+v, want an error naming timeout", seconds, res)
		}
	}
	h.quiet(t)
	for seconds, want := range map[float64]int64{1: 1000, 90: 90000} {
		call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make", "timeout": seconds})
		req := h.request(t)
		if req.Run.TimeoutMS != want {
			t.Fatalf("timeout %v sent timeout_ms %d, want %d", seconds, req.Run.TimeoutMS, want)
		}
		h.send(t, coord.Frame{Type: coord.TypeResponse, ID: req.ID, Error: &coord.Error{Code: coord.CodeUnavailable, Message: "not now"}})
		call.result(t)
	}
}

func TestNodeRunIncompleteResultFileKeepsExisting(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	path := filepath.Join(h.dir, "big.bin")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make", "result_files": []any{"big.bin"}})
	id := h.request(t).ID
	h.update(t, id, coord.CommandUpdate{File: "big.bin", Data: []byte("0123456789")})
	h.respond(t, id, coord.CommandOutcome{Files: []coord.CommandFile{{Path: "big.bin", Size: 20}}})
	res := call.result(t)
	want := "[n64: exit 0 after 0.0s]\n[result file big.bin: arrived incomplete: 10 of 20 bytes]"
	if res.IsError || res.Content != want {
		t.Fatalf("result = %q (error %v), want %q", res.Content, res.IsError, want)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Fatalf("big.bin = %q, %v; want the file that was already there", data, err)
	}
	files, ok := nodeDetails(t, res)["files"].([]map[string]any)
	if !ok || len(files) != 1 || files[0]["error"] != "arrived incomplete: 10 of 20 bytes" || files[0]["saved"] != nil {
		t.Fatalf("files = %#v", files)
	}
}

func TestNodeRunLinkLostLeavesResultFilesAlone(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	path := filepath.Join(h.dir, "shot.png")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make", "result_files": []any{"shot.png"}})
	id := h.request(t).ID
	h.update(t, id, coord.CommandUpdate{File: "shot.png", Data: []byte("half of a new")})
	if err := h.peer.Close(); err != nil {
		t.Fatal(err)
	}
	res := call.result(t)
	if !res.IsError || !strings.Contains(res.Content, errNodeLinkLost.Error()) {
		t.Fatalf("result = %q (error %v)", res.Content, res.IsError)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "old" {
		t.Fatalf("shot.png = %q, %v; want the file that was already there", data, err)
	}
	err := filepath.WalkDir(h.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(d.Name(), ".tau-part") || (d.Type().IsRegular() && p != path) {
			t.Errorf("left behind %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNodeRunKeepsNoStateForUnrequestedFiles(t *testing.T) {
	r := &nodeRun{node: "n64", results: []string{"a.log"}, dir: t.TempDir()}
	r.openFiles()
	if r.filesErr != nil || r.files == nil {
		t.Fatalf("sink = %v, %v", r.files, r.filesErr)
	}
	before := *r
	data := []byte(strings.Repeat("x", 1024))
	for i := range 100 {
		r.handle(&coord.CommandUpdate{File: fmt.Sprintf("other/%d.log", i), Data: data})
	}
	if !reflect.DeepEqual(*r, before) {
		t.Fatalf("unrequested chunks changed the tool's state: %+v, was %+v", *r, before)
	}
	if res := r.closeFiles(&agent.ToolResult{}); res.Content != "" || r.files != nil {
		t.Fatalf("closing the sink = %q, sink %v", res.Content, r.files)
	}

	none := &nodeRun{node: "n64", dir: t.TempDir()}
	none.openFiles()
	none.handle(&coord.CommandUpdate{File: "a.log", Data: data})
	if none.files != nil || none.filesErr != nil {
		t.Fatalf("a sink was opened with no result files requested: %v, %v", none.files, none.filesErr)
	}
}

func TestNodeRunTruncatesLikeBash(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "seq 3000"})
	id := h.request(t).ID
	var chunk strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&chunk, "line %d\n", i)
		if chunk.Len() > coord.CommandChunkBytes-32 {
			h.update(t, id, coord.CommandUpdate{Stdout: []byte(chunk.String())})
			call.handled(t)
			chunk.Reset()
		}
	}
	h.update(t, id, coord.CommandUpdate{Stdout: []byte(chunk.String())})
	h.respond(t, id, coord.CommandOutcome{DurationMS: 10})
	res := call.result(t)
	details := nodeDetails(t, res)
	path, ok := details["full_output_path"].(string)
	if !ok || path == "" {
		t.Fatalf("details = %#v", details)
	}
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
	})
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(saved), "line 0\n") || !strings.HasSuffix(string(saved), "line 2999\n") {
		t.Fatalf("saved output is incomplete: %d bytes", len(saved))
	}
	if strings.Contains(res.Content, "line 0\n") || !strings.Contains(res.Content, "line 2999\n") ||
		!strings.Contains(res.Content, "[Showing lines ") || !strings.HasSuffix(res.Content, "[n64: exit 0 after 0.0s]") {
		t.Fatalf("result wasn't cut like bash: %q", res.Content[max(0, len(res.Content)-300):])
	}
}

func TestNodeRunKeepsConcurrentCommandsApart(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	first := h.call(t.Context(), map[string]any{"node": "n64", "command": "first"})
	firstID := h.request(t).ID
	second := h.call(t.Context(), map[string]any{"node": "build", "command": "second"})
	secondID := h.request(t).ID
	h.update(t, secondID, coord.CommandUpdate{Stdout: []byte("two\n")})
	h.update(t, firstID, coord.CommandUpdate{Stdout: []byte("one\n")})
	h.update(t, secondID, coord.CommandUpdate{Stderr: []byte("two again\n")})
	h.respond(t, secondID, coord.CommandOutcome{ExitCode: 3})
	h.respond(t, firstID, coord.CommandOutcome{})
	if res := first.result(t); res.IsError || res.Content != "one\n\n[n64: exit 0 after 0.0s]" {
		t.Fatalf("first = %q (error %v)", res.Content, res.IsError)
	}
	if res := second.result(t); !res.IsError || res.Content != "two\ntwo again\n\n[build: exit 3 after 0.0s]" {
		t.Fatalf("second = %q (error %v)", res.Content, res.IsError)
	}
}

func TestNodeRunFailsWhenWindowIsBroken(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	block := make(chan struct{})
	release := sync.OnceFunc(func() { close(block) })
	t.Cleanup(release)
	tool := h.nodes.Tool()
	done := make(chan *agent.ToolResult, 1)
	go func() {
		res, err := tool.Execute(agent.ToolContext{Context: t.Context(), Args: map[string]any{"node": "n64", "command": "spam"}, OnUpdate: func(*agent.ToolResult) { <-block }})
		if err != nil {
			res = &agent.ToolResult{Content: err.Error()}
		}
		done <- res
	}()
	id := h.request(t).ID
	// One frame is taken by the blocked handler, a full buffer holds the next
	// 2*CommandWindow, and the last one overflows it.
	for range 2*coord.CommandWindow + 2 {
		h.send(t, coord.Frame{Type: coord.TypeCommandUpdate, ID: id, Update: &coord.CommandUpdate{Stdout: []byte("x")}})
	}
	h.send(t, coord.Frame{Type: coord.TypePing})
	if f := h.next(t); f.Type != coord.TypePong {
		t.Fatalf("expected pong, got %+v", f)
	}
	release()
	select {
	case res := <-done:
		if !res.IsError || !strings.Contains(res.Content, "flow-control window") {
			t.Fatalf("result = %q", res.Content)
		}
	case <-time.After(time.Second):
		t.Fatal("node_run did not fail")
	}
	var cancelled bool
	for !cancelled {
		f := h.next(t)
		cancelled = f.Type == coord.TypeCancelCommand && f.ID == id
	}
}

func TestNodeCommandsStopEndsRunningCommands(t *testing.T) {
	h := startNodeCommands(t, []string{coord.TypeRunCommand})
	call := h.call(t.Context(), map[string]any{"node": "n64", "command": "make"})
	id := h.request(t).ID
	h.nodes.stop()
	if f := h.next(t); f.Type != coord.TypeCancelCommand || f.ID != id {
		t.Fatalf("expected cancel_command, got %+v", f)
	}
	res := call.result(t)
	if !res.IsError || !strings.Contains(res.Content, errNodeWorkerStopping.Error()) {
		t.Fatalf("result = %q", res.Content)
	}
	after, err := h.nodes.Tool().Execute(agent.ToolContext{Context: t.Context(), Args: map[string]any{"node": "n64", "command": "make"}})
	if err != nil || !after.IsError || !strings.Contains(after.Content, "stopping") {
		t.Fatalf("after stop = %+v, %v", after, err)
	}
}

func TestDecimalSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 999: "999 B", 1000: "1 kB", 1400: "1.4 kB", 12000: "12 kB", 3_500_000: "3.5 MB"} {
		if got := decimalSize(n); got != want {
			t.Errorf("decimalSize(%d) = %q, want %q", n, got, want)
		}
	}
}
