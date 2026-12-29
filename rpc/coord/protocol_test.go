package coord

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestFrameUsesSnakeCaseTags(t *testing.T) {
	f := Frame{
		Type:       TypeEvent,
		InstanceID: "i",
		SessionID:  "s",
		ClientID:   "c",
		Instance:   &Instance{ID: "i", NodeID: "n", PID: 7},
	}
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"type":"event"`, `"instance_id":"i"`, `"session_id":"s"`, `"client_id":"c"`, `"node_id":"n"`, `"pid":7`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("encoded frame %s missing %s", data, want)
		}
	}
	if strings.Contains(string(data), `"token"`) || strings.Contains(string(data), `"version"`) {
		t.Errorf("encoded frame %s includes empty fields", data)
	}
	got, err := decodeFrame(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.InstanceID != "i" || got.Instance == nil || got.Instance.NodeID != "n" {
		t.Fatalf("round trip = %+v", got)
	}
}

func TestDecodeFrameRejects(t *testing.T) {
	long := strings.Repeat("x", maxIDBytes+1)
	tests := map[string]string{
		"unknown field":        `{"type":"hello","admin":true}`,
		"unknown type":         `{"type":"launch_missiles"}`,
		"missing type":         `{"id":"1"}`,
		"trailing data":        `{"type":"hello"}{"type":"hello"}`,
		"not json":             `hello`,
		"long id":              `{"type":"command","id":"` + long + `"}`,
		"long token":           `{"type":"hello","token":"` + long + `"}`,
		"long cwd":             `{"type":"start_instance","cwd":"` + strings.Repeat("x", maxTextBytes+1) + `"}`,
		"long instance id":     `{"type":"hello","instance":{"instance_id":"` + long + `"}}`,
		"long instance prompt": `{"type":"register","instance":{"instance_id":"a","first_prompt":"` + strings.Repeat("x", MaxInstancePromptBytes+1) + `"}}`,
		"unknown inst key":     `{"type":"hello","instance":{"instance_id":"a","secret":1}}`,
		"long error":           `{"type":"response","error":{"code":"` + long + `"}}`,
		"wrong field types":    `{"type":"hello","version":"1"}`,
		"too many nodes":       `{"type":"response","nodes":[` + strings.Repeat(`{"name":"n"},`, maxNodes) + `{"name":"n"}]}`,
		"long node host":       `{"type":"response","nodes":[{"name":"n","host":"` + long + `"}]}`,
		"long node detail":     `{"type":"response","nodes":[{"name":"n","detail":"` + strings.Repeat("x", maxNodeDetailBytes+1) + `"}]}`,
		"negative instances":   `{"type":"response","nodes":[{"name":"n","instances":-1}]}`,
		"unknown node key":     `{"type":"response","nodes":[{"name":"n","destination":"x"}]}`,
	}
	for name, line := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%.60s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
}

func TestNodeStartFieldRules(t *testing.T) {
	for name, line := range map[string]string{
		"unknown trust answer":    `{"type":"start_instance","id":"1","node":"n","trust":"maybe"}`,
		"no_sync on another type": `{"type":"sync_project","id":"1","node":"n","no_sync":true}`,
		"trust on another type":   `{"type":"attach","id":"1","trust":"yes"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
	for name, tc := range map[string]struct {
		line string
		want Frame
	}{
		"trust yes": {`{"type":"start_instance","id":"1","node":"n","trust":"yes"}`, Frame{Type: TypeStartInstance, ID: "1", Node: "n", Trust: TrustYes}},
		"trust no":  {`{"type":"start_instance","id":"1","node":"n","trust":"no"}`, Frame{Type: TypeStartInstance, ID: "1", Node: "n", Trust: TrustNo}},
		"no_sync with a session": {
			`{"type":"start_instance","id":"1","node":"n","no_sync":true,"session_id":"s"}`,
			Frame{Type: TypeStartInstance, ID: "1", Node: "n", NoSync: true, SessionID: "s"},
		},
		"trust and no_sync on an unsafe start": {
			`{"type":"start_unsafe_instance","id":"1","node":"n","trust":"no","no_sync":true}`,
			Frame{Type: TypeStartUnsafeInstance, ID: "1", Node: "n", Trust: TrustNo, NoSync: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := decodeFrame([]byte(tc.line))
			if err != nil {
				t.Fatalf("decodeFrame(%s): %v", tc.line, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decoded %+v, want %+v", got, tc.want)
			}
		})
	}
	data, err := json.Marshal(Frame{Type: TypeStartInstance, ID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "no_sync") || strings.Contains(string(data), "trust") {
		t.Fatalf("encoded frame %s includes empty node start fields", data)
	}
}

func TestSavedSessionFieldRules(t *testing.T) {
	long := strings.Repeat("x", maxIDBytes+1)
	for name, line := range map[string]string{
		"all_nodes on another type":       `{"type":"list_instances","id":"1","all_nodes":true}`,
		"all_nodes with a node":           `{"type":"list_sessions","id":"1","cwd":"/w","node":"n","all_nodes":true}`,
		"session_node without session_id": `{"type":"start_instance","id":"1","node":"n","session_node":"pi"}`,
		"session_node on another type":    `{"type":"attach","id":"1","session_id":"s","session_node":"pi"}`,
		"long session_node":               `{"type":"start_instance","id":"1","session_id":"s","session_node":"` + long + `"}`,
		"pull on a request":               `{"type":"start_instance","id":"1","pull":{"from":"pi","session":"s","copy":"c"}}`,
		"long pull copy":                  `{"type":"response","id":"1","pull":{"from":"pi","session":"s","copy":"` + long + `"}}`,
		"negative pull bytes":             `{"type":"response","id":"1","pull":{"from":"pi","session":"s","copy":"c","bytes":-1}}`,
		"unknown pull key":                `{"type":"response","id":"1","pull":{"from":"pi","session":"s","copy":"c","path":"/x"}}`,
		"sources on a request":            `{"type":"list_sessions","id":"1","cwd":"/w","session_sources":[{"node":"local"}]}`,
		"long source node":                `{"type":"response","id":"1","session_sources":[{"node":"` + long + `"}]}`,
		"too many sources":                `{"type":"response","id":"1","session_sources":[` + strings.Repeat(`{"node":"n"},`, maxNodes) + `{"node":"n"}]}`,
		"long session node":               `{"type":"response","id":"1","sessions":[{"id":"s","node":"` + long + `"}]}`,
		"long session parent node":        `{"type":"response","id":"1","sessions":[{"id":"s","parent_node":"` + long + `"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%.80s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
	for name, tc := range map[string]struct {
		line string
		want Frame
	}{
		"all_nodes": {`{"type":"list_sessions","id":"1","cwd":"/w","all_nodes":true}`, Frame{Type: TypeListSessions, ID: "1", CWD: "/w", AllNodes: true}},
		"session_node": {
			`{"type":"start_instance","id":"1","session_id":"s","session_node":"local","node":"n"}`,
			Frame{Type: TypeStartInstance, ID: "1", SessionID: "s", SessionNode: LocalNodeName, Node: "n"},
		},
		"session_node on an unsafe start": {
			`{"type":"start_unsafe_instance","id":"1","session_id":"s","session_node":"local","node":"n"}`,
			Frame{Type: TypeStartUnsafeInstance, ID: "1", SessionID: "s", SessionNode: LocalNodeName, Node: "n"},
		},
		"reply": {
			`{"type":"response","id":"1","sessions":[{"id":"s","node":"pi","parent_node":"local"}],"session_sources":[{"node":"local"},{"node":"pi","error":{"code":"unavailable"}}],"pull":{"from":"pi","session":"s","copy":"c","running":true,"bytes":9}}`,
			Frame{
				Type: TypeResponse, ID: "1", Sessions: []SessionSummary{{ID: "s", Node: "pi", ParentNode: LocalNodeName}},
				SessionSources: []SessionSource{{Node: LocalNodeName}, {Node: "pi", Error: &Error{Code: CodeUnavailable}}},
				Pull:           &SessionPull{From: "pi", Session: "s", Copy: "c", Running: true, Bytes: 9},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := decodeFrame([]byte(tc.line))
			if err != nil {
				t.Fatalf("decodeFrame(%s): %v", tc.line, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decoded %+v, want %+v", got, tc.want)
			}
		})
	}
	data, err := json.Marshal(Frame{Type: TypeResponse, ID: "1", Sessions: []SessionSummary{{ID: "s"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"all_nodes", "session_node", "session_sources", "pull", `"node"`, "parent_node"} {
		if strings.Contains(string(data), field) {
			t.Fatalf("encoded frame %s includes empty field %s", data, field)
		}
	}
}

func TestUnsafeOnNodeFieldRules(t *testing.T) {
	for name, line := range map[string]string{
		"restricted on a client hello": `{"type":"hello","version":1,"role":"client","restricted":true}`,
		"restricted on a worker hello": `{"type":"hello","version":1,"role":"worker","restricted":true}`,
		"restricted on a welcome":      `{"type":"welcome","version":1,"role":"peer","restricted":true}`,
		"restricted on a start":        `{"type":"start_unsafe_instance","id":"1","restricted":true}`,
		"restricted on a command":      `{"type":"run_command","id":"1","run":{"command":"make"},"restricted":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
	for name, tc := range map[string]struct {
		line string
		want Frame
	}{
		"restricted peer hello": {`{"type":"hello","version":1,"role":"peer","restricted":true}`, Frame{Type: TypeHello, Version: Version, Role: RolePeer, Restricted: true}},
		"unsafe command": {
			`{"type":"run_command","id":"1","node":"n","cwd":"/w","run":{"command":"make","unsafe":true}}`,
			Frame{Type: TypeRunCommand, ID: "1", Node: "n", CWD: "/w", Run: &CommandRun{Command: "make", Unsafe: true}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := decodeFrame([]byte(tc.line))
			if err != nil {
				t.Fatalf("decodeFrame(%s): %v", tc.line, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decoded %+v, want %+v", got, tc.want)
			}
		})
	}
	data, err := json.Marshal(Frame{Type: TypeRunCommand, ID: "1", Role: RolePeer, Run: &CommandRun{Command: "make"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "restricted") || strings.Contains(string(data), "unsafe") {
		t.Fatalf("encoded frame %s includes empty unsafe fields", data)
	}
}

func TestRestartFieldRules(t *testing.T) {
	for name, line := range map[string]string{
		"restart without a session": `{"type":"stop_instance","id":"1","instance_id":"i","restart":true}`,
		"restart on a start":        `{"type":"start_instance","id":"1","cwd":"/w","session_id":"s","restart":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
	line := `{"type":"stop_instance","id":"1","instance_id":"i","session_id":"s","restart":true}`
	got, err := decodeFrame([]byte(line))
	if err != nil {
		t.Fatalf("decodeFrame(%s): %v", line, err)
	}
	if want := (Frame{Type: TypeStopInstance, ID: "1", InstanceID: "i", SessionID: "s", Restart: true}); !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %+v, want %+v", got, want)
	}
}

func TestBoundSessionsClipsNodes(t *testing.T) {
	long := strings.Repeat("n", 2*maxIDBytes)
	got := BoundSessions([]SessionSummary{{ID: "s", Node: long, ParentNode: long}})
	if len(got[0].Node) != maxIDBytes || len(got[0].ParentNode) != maxIDBytes {
		t.Fatalf("bounded node %d bytes, parent node %d bytes, want %d", len(got[0].Node), len(got[0].ParentNode), maxIDBytes)
	}
}

func TestListNodesFrameRoundTrip(t *testing.T) {
	if _, err := decodeFrame([]byte(`{"type":"list_nodes","id":"1"}`)); err != nil {
		t.Fatalf("decode list_nodes: %v", err)
	}
	nodes := make([]Node, maxNodes)
	for i := range nodes {
		nodes[i] = Node{Name: "n", NodeID: "id", State: NodeConnected, Instances: 3, Git: true, Local: i == 0}
	}
	data, err := json.Marshal(Frame{Type: TypeResponse, ID: "1", Nodes: nodes})
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeFrame(data)
	if err != nil {
		t.Fatalf("decode %d nodes: %v", maxNodes, err)
	}
	if len(got.Nodes) != maxNodes || !got.Nodes[0].Local || got.Nodes[1].Local || got.Nodes[0].Instances != 3 || !got.Nodes[0].Git {
		t.Fatalf("round trip = %+v", got.Nodes)
	}
}

func TestSyncProjectFrameRoundTrip(t *testing.T) {
	req, err := decodeFrame([]byte(`{"type":"sync_project","id":"1","node":"n64","action":"push","cwd":"/work/a"}`))
	if err != nil {
		t.Fatalf("decode sync_project: %v", err)
	}
	if req.Node != "n64" || req.Action != SyncPush || req.CWD != "/work/a" || req.Capture != "" {
		t.Fatalf("request = %+v", req)
	}
	capture := strings.Repeat("aZ9-", maxCaptureBytes/4)
	fetch, err := decodeFrame([]byte(`{"type":"sync_project","id":"2","node":"n64","action":"fetch","cwd":"/work/a","capture":"` + capture + `"}`))
	if err != nil {
		t.Fatalf("decode sync_project with a %d-byte capture: %v", len(capture), err)
	}
	if fetch.Capture != capture {
		t.Fatalf("capture = %q, want %q", fetch.Capture, capture)
	}

	dropped := make([]string, maxSyncDropped)
	for i := range dropped {
		dropped[i] = "snap"
	}
	roots := make([]SyncRoot, maxSyncRoots)
	for i := range roots {
		roots[i] = SyncRoot{
			Directory: "/work/a", Target: "/home/n64/work/a", Snapshot: "abc", Files: 3, Bytes: 4096,
			Unchanged: i%2 == 0, Captured: "cap", Dropped: dropped, Fetched: "refs/tau/n64", Kept: "20261228T101500Z-abc12345",
		}
	}
	want := SyncReport{Roots: roots, DurationMS: 1500}
	data, err := json.Marshal(Frame{Type: TypeResponse, ID: "1", Sync: &want})
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeFrame(data)
	if err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if got.Sync == nil || !reflect.DeepEqual(*got.Sync, want) {
		t.Fatalf("round trip = %+v, want %+v", got.Sync, want)
	}
}

func TestSyncReportValidation(t *testing.T) {
	root := `{"directory":"/a","target":"/b"}`
	dropName := `"n",`
	tests := map[string]string{
		"too many roots":     `{"roots":[` + strings.Repeat(root+",", maxSyncRoots) + root + `]}`,
		"too many dropped":   `{"roots":[{"directory":"/a","target":"/b","dropped":[` + strings.Repeat(dropName, maxSyncDropped) + `"n"]}]}`,
		"long directory":     `{"roots":[{"directory":"/` + strings.Repeat("x", maxTextBytes) + `","target":"/b"}]}`,
		"long target":        `{"roots":[{"directory":"/a","target":"/` + strings.Repeat("x", maxTextBytes) + `"}]}`,
		"long snapshot":      `{"roots":[{"directory":"/a","target":"/b","snapshot":"` + strings.Repeat("x", maxIDBytes+1) + `"}]}`,
		"long dropped name":  `{"roots":[{"directory":"/a","target":"/b","dropped":["` + strings.Repeat("x", maxIDBytes+1) + `"]}]}`,
		"long kept":          `{"roots":[{"directory":"/a","target":"/b","kept":"` + strings.Repeat("x", maxIDBytes+1) + `"}]}`,
		"negative files":     `{"roots":[{"directory":"/a","target":"/b","files":-1}]}`,
		"negative bytes":     `{"roots":[{"directory":"/a","target":"/b","bytes":-1}]}`,
		"negative duration":  `{"roots":[],"duration_ms":-1}`,
		"unknown report key": `{"roots":[],"progress":1}`,
	}
	for name, report := range tests {
		t.Run(name, func(t *testing.T) {
			line := `{"type":"response","id":"1","sync":` + report + `}`
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%.80s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
	for name, line := range map[string]string{
		"long node":            `{"type":"sync_project","id":"1","node":"` + strings.Repeat("x", maxIDBytes+1) + `"}`,
		"long action":          `{"type":"sync_project","id":"1","action":"` + strings.Repeat("x", maxIDBytes+1) + `"}`,
		"long capture":         `{"type":"sync_project","id":"1","action":"fetch","capture":"` + strings.Repeat("x", maxCaptureBytes+1) + `"}`,
		"capture with a slash": `{"type":"sync_project","id":"1","action":"fetch","capture":"refs/tau"}`,
		"capture with a dot":   `{"type":"sync_project","id":"1","action":"fetch","capture":".."}`,
		"capture with unicode": `{"type":"sync_project","id":"1","action":"fetch","capture":"café"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%.80s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
}

func TestValidResultPath(t *testing.T) {
	for path, want := range map[string]bool{
		"out.txt":                               true,
		"a/b/c.txt":                             true,
		"a/.git/x":                              true,
		".gitignore":                            true,
		"build/.git":                            true,
		"résumé.pdf":                            true,
		strings.Repeat("a", MaxResultPathBytes): true,
		strings.Repeat("a", MaxResultPathBytes+1): false,
		"":            false,
		".":           false,
		"..":          false,
		"../x":        false,
		"a/../b":      false,
		"./a":         false,
		"a//b":        false,
		"a/":          false,
		"/etc/passwd": false,
		".git":        false,
		".git/config": false,
		".GIT/config": false,
		"a\x00b":      false,
		"a\nb":        false,
		"a\x7fb":      false,
		"\xff.txt":    false,
		strings.Repeat("a/", MaxResultPathBytes/2) + "x": false,
	} {
		if got := ValidResultPath(path); got != want {
			t.Errorf("ValidResultPath(%.40q) = %v, want %v", path, got, want)
		}
	}
}

func TestCommandFramesRoundTrip(t *testing.T) {
	results := make([]string, MaxCommandResults)
	files := make([]CommandFile, MaxCommandResults)
	for i := range results {
		results[i] = "out/" + strings.Repeat("r", i+1)
		files[i] = CommandFile{Path: results[i], Size: int64(i)}
	}
	files[0].Error = strings.Repeat("e", maxTextBytes)
	chunk := []byte(strings.Repeat("c", CommandChunkBytes))
	for _, f := range []Frame{
		{Type: TypeRunCommand, ID: "1", Node: "n64", CWD: "/work/a", Run: &CommandRun{
			Command: strings.Repeat("x", MaxCommandBytes), TimeoutMS: 60000, Results: results, NoSync: true, Merge: true,
		}},
		{Type: TypeCommandUpdate, ID: "1", Update: &CommandUpdate{Stage: CommandQueued, Ahead: 3}},
		{Type: TypeCommandUpdate, ID: "1", Update: &CommandUpdate{Stdout: chunk, Stderr: chunk, File: "out/r", Data: chunk}},
		{Type: TypeCommandAck, ID: "1", Acked: CommandWindow},
		{Type: TypeCancelCommand, ID: "1"},
		{Type: TypeResponse, ID: "1", Outcome: &CommandOutcome{
			ExitCode: -1, DurationMS: 1500, Interrupted: InterruptLinkLost, Files: files,
			Sync: &SyncReport{Roots: []SyncRoot{{Directory: "/work/a", Target: "/home/n64/work/a"}}, DurationMS: 20},
		}},
		{Type: TypeResponse, ID: "1", Error: &Error{Code: CodeCommandFailed, Message: "no sandbox"}},
	} {
		data, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeFrame(data)
		if err != nil {
			t.Fatalf("decode %s: %v", f.Type, err)
		}
		if !reflect.DeepEqual(got, f) {
			t.Fatalf("round trip of %s = %+v, want %+v", f.Type, got, f)
		}
	}

	data, err := json.Marshal(Frame{Type: TypeResponse, ID: "1", Outcome: &CommandOutcome{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"exit_code":0`) || !strings.Contains(string(data), `"duration_ms":0`) {
		t.Fatalf("outcome %s omits its exit code or duration", data)
	}
}

func TestCommandFrameValidation(t *testing.T) {
	over := make([]byte, CommandChunkBytes+1)
	tooMany := make([]string, MaxCommandResults+1)
	manyFiles := make([]CommandFile, MaxCommandResults+1)
	for i := range tooMany {
		tooMany[i] = "r"
		manyFiles[i] = CommandFile{Path: "r"}
	}
	run := func(r CommandRun) Frame { return Frame{Type: TypeRunCommand, ID: "1", CWD: "/w", Run: &r} }
	update := func(u CommandUpdate) Frame { return Frame{Type: TypeCommandUpdate, ID: "1", Update: &u} }
	outcome := func(o CommandOutcome) Frame { return Frame{Type: TypeResponse, ID: "1", Outcome: &o} }
	for name, f := range map[string]Frame{
		"long command":          run(CommandRun{Command: strings.Repeat("x", MaxCommandBytes+1)}),
		"negative timeout":      run(CommandRun{Command: "x", TimeoutMS: -1}),
		"too many results":      run(CommandRun{Command: "x", Results: tooMany}),
		"result outside":        run(CommandRun{Command: "x", Results: []string{"../x"}}),
		"result in .git":        run(CommandRun{Command: "x", Results: []string{".git/config"}}),
		"absolute result":       run(CommandRun{Command: "x", Results: []string{"/etc/passwd"}}),
		"repeated result":       run(CommandRun{Command: "x", Results: []string{"a", "b", "a"}}),
		"long stdout":           update(CommandUpdate{Stdout: over}),
		"long stderr":           update(CommandUpdate{Stderr: over}),
		"long data":             update(CommandUpdate{File: "a", Data: over}),
		"negative ahead":        update(CommandUpdate{Stage: CommandQueued, Ahead: -1}),
		"long stage":            update(CommandUpdate{Stage: strings.Repeat("s", maxIDBytes+1)}),
		"update file outside":   update(CommandUpdate{File: "../a"}),
		"negative acked":        {Type: TypeCommandAck, ID: "1", Acked: -1},
		"acked past window":     {Type: TypeCommandAck, ID: "1", Acked: CommandWindow + 1},
		"negative duration":     outcome(CommandOutcome{DurationMS: -1}),
		"long interruption":     outcome(CommandOutcome{Interrupted: strings.Repeat("i", maxIDBytes+1)}),
		"too many files":        outcome(CommandOutcome{Files: manyFiles}),
		"file path outside":     outcome(CommandOutcome{Files: []CommandFile{{Path: "/a"}}}),
		"negative file size":    outcome(CommandOutcome{Files: []CommandFile{{Path: "a", Size: -1}}}),
		"long file error":       outcome(CommandOutcome{Files: []CommandFile{{Path: "a", Error: strings.Repeat("e", maxTextBytes+1)}}}),
		"invalid nested sync":   outcome(CommandOutcome{Sync: &SyncReport{DurationMS: -1}}),
		"too many nested roots": outcome(CommandOutcome{Sync: &SyncReport{Roots: make([]SyncRoot, maxSyncRoots+1)}}),
	} {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeFrame(data); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%.80s) error = %v, want ErrInvalidFrame", data, err)
			}
		})
	}
	for name, line := range map[string]string{
		"unknown run key":     `{"type":"run_command","id":"1","run":{"command":"x","shell":"bash"}}`,
		"unknown update key":  `{"type":"command_update","id":"1","update":{"progress":1}}`,
		"unknown outcome key": `{"type":"response","id":"1","outcome":{"exit_code":0,"duration_ms":0,"signal":9}}`,
		"unknown file key":    `{"type":"response","id":"1","outcome":{"exit_code":0,"duration_ms":0,"files":[{"path":"a","mode":420}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeFrame([]byte(line)); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decodeFrame(%.80s) error = %v, want ErrInvalidFrame", line, err)
			}
		})
	}
}

func TestCommandRunRefusesRepeatedResult(t *testing.T) {
	err := (&CommandRun{Command: "x", Results: []string{"out/a.txt", "b.txt", "out/a.txt"}}).validate()
	if !errors.Is(err, ErrInvalidFrame) || !strings.Contains(err.Error(), `result file "out/a.txt" is named twice`) {
		t.Fatalf("validate = %v, want the repeated path refused", err)
	}
	if err := (&CommandRun{Command: "x", Results: []string{"out/a.txt", "out/b.txt"}}).validate(); err != nil {
		t.Fatalf("validate distinct paths = %v", err)
	}
}

func TestBoundNodeFitsValidation(t *testing.T) {
	long := strings.Repeat("é", maxIDBytes)
	n := boundNode(Node{Name: long, Host: long, Detail: strings.Repeat("x", 2*maxNodeDetailBytes), Instances: -2})
	if err := n.validate(); err != nil {
		t.Fatalf("bounded node fails validation: %v", err)
	}
	if n.Instances != 0 || n.Host == "" {
		t.Fatalf("bounded node = %+v", n)
	}
}

func TestFrameListLimits(t *testing.T) {
	ops := func(n int) Frame {
		f := Frame{Type: TypeWelcome}
		for i := range n {
			f.Operations = append(f.Operations, fmt.Sprintf("op%d", i))
		}
		return f
	}
	instances := func(n int) Frame {
		f := Frame{Type: TypeResponse, ID: "1"}
		for i := range n {
			f.Instances = append(f.Instances, Instance{ID: fmt.Sprint(i)})
		}
		return f
	}
	sessions := func(n int) Frame {
		f := Frame{Type: TypeResponse, ID: "1"}
		for i := range n {
			f.Sessions = append(f.Sessions, SessionSummary{ID: fmt.Sprint(i)})
		}
		return f
	}
	for _, tc := range []struct {
		name  string
		frame func(int) Frame
		limit int
	}{
		{"operations", ops, MaxOperations},
		{"instances", instances, MaxListedInstances},
		{"sessions", sessions, MaxListedSessions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.frame(tc.limit))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeFrame(data); err != nil {
				t.Fatalf("decode %d %s: %v", tc.limit, tc.name, err)
			}
			if data, err = json.Marshal(tc.frame(tc.limit + 1)); err != nil {
				t.Fatal(err)
			}
			if _, err := decodeFrame(data); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decode %d %s error = %v, want ErrInvalidFrame", tc.limit+1, tc.name, err)
			}
		})
	}
}

func TestInstanceNodeRoundTrip(t *testing.T) {
	f := Frame{Type: TypeInstanceUpdate, InstanceID: "i", Instance: &Instance{ID: "i", Node: "n64", LinkState: LinkUnreachable}}
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"node":"n64"`) {
		t.Fatalf("encoded frame %s lacks the node", data)
	}
	got, err := decodeFrame(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !reflect.DeepEqual(got, f) {
		t.Fatalf("round trip = %+v, want %+v", got.Instance, f.Instance)
	}
	f.Instance.Node = strings.Repeat("n", maxIDBytes+1)
	if data, err = json.Marshal(f); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeFrame(data); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("decode long node error = %v, want ErrInvalidFrame", err)
	}
}

func TestSessionSummaryValidation(t *testing.T) {
	id := strings.Repeat("i", maxIDBytes+1)
	prompt := strings.Repeat("p", MaxInstancePromptBytes+1)
	for name, s := range map[string]SessionSummary{
		"long id":            {ID: id},
		"long model":         {ID: "s", Model: id},
		"long status":        {ID: "s", Status: id},
		"long parent":        {ID: "s", ParentID: id},
		"long created":       {ID: "s", Created: id},
		"long last modified": {ID: "s", LastModified: id},
		"long pinned at":     {ID: "s", PinnedAt: id},
		"long name":          {ID: "s", Name: prompt},
		"long first prompt":  {ID: "s", FirstPrompt: prompt},
		"long cwd":           {ID: "s", CWD: "/" + strings.Repeat("d", maxTextBytes)},
		"negative messages":  {ID: "s", MessageCount: -1},
		"negative input":     {ID: "s", Tokens: SessionTokens{Input: -1}},
		"negative output":    {ID: "s", Tokens: SessionTokens{Output: -1}},
		"negative cached":    {ID: "s", Tokens: SessionTokens{CachedInput: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := json.Marshal(Frame{Type: TypeResponse, ID: "1", Sessions: []SessionSummary{s}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeFrame(data); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("decode error = %v, want ErrInvalidFrame", err)
			}
		})
	}
	if _, err := decodeFrame([]byte(`{"type":"response","id":"1","sessions":[{"id":"s","filename":"/x"}]}`)); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("decode unknown session key error = %v, want ErrInvalidFrame", err)
	}

	full := SessionSummary{
		ID: "s", Name: "n", CWD: "/w", Created: "2026-12-01T00:00:00Z", LastModified: "2026-12-02T00:00:00Z", Model: "m",
		Status: "active", MessageCount: 3, FirstPrompt: "p", Pinned: true, PinnedAt: "2026-12-03T00:00:00Z",
		Tokens: SessionTokens{Input: 1, Output: 2, CachedInput: 3}, ParentID: "parent",
	}
	data, err := json.Marshal(Frame{Type: TypeListSessions, ID: "1", CWD: "/w", Node: "n64", Sessions: []SessionSummary{full}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeFrame(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Sessions) != 1 || got.Sessions[0] != full || got.Node != "n64" {
		t.Fatalf("round trip = %+v", got)
	}
}

func TestBoundSessions(t *testing.T) {
	long := strings.Repeat("é", maxTextBytes)
	in := make([]SessionSummary, MaxListedSessions+10)
	for i := range in {
		// Out of order, so the result has to be sorted.
		j := (i * 11) % len(in)
		in[i] = SessionSummary{
			ID: fmt.Sprintf("s%03d-", j) + long, LastModified: fmt.Sprintf("2026-12-01T%02d:%02d:00Z", j/60, j%60),
			Name: long, FirstPrompt: long, CWD: "/" + long, Model: long, Status: long, ParentID: long, Created: long, PinnedAt: long,
			MessageCount: -1, Tokens: SessionTokens{Input: -1, Output: -2, CachedInput: -3},
		}
	}
	before := slices.Clone(in)
	out := BoundSessions(in)
	if !reflect.DeepEqual(in, before) {
		t.Fatal("BoundSessions modified its argument")
	}
	if len(out) != MaxListedSessions {
		t.Fatalf("kept %d sessions, want %d", len(out), MaxListedSessions)
	}
	if err := (&Frame{Type: TypeResponse, ID: "1", Sessions: out}).validate(); err != nil {
		t.Fatalf("bounded sessions fail validation: %v", err)
	}
	for i := range out {
		if want := fmt.Sprintf("s%03d-", len(in)-1-i); !strings.HasPrefix(out[i].ID, want) {
			t.Fatalf("session %d = %.8s, want %s: newest first", i, out[i].ID, want)
		}
		if out[i].MessageCount != 0 || out[i].Tokens != (SessionTokens{}) {
			t.Fatalf("session %d counts = %d %+v, want zero", i, out[i].MessageCount, out[i].Tokens)
		}
	}
	if got := BoundSessions(nil); len(got) != 0 {
		t.Fatalf("BoundSessions(nil) = %+v", got)
	}
}

func TestErrorMatchesWithErrorsAs(t *testing.T) {
	err := error(&Error{Code: CodeUnauthorized, Message: "nope"})
	var protoErr *Error
	if !errors.As(err, &protoErr) || protoErr.Code != CodeUnauthorized {
		t.Fatalf("errors.As = %v", protoErr)
	}
	if err.Error() != "unauthorized: nope" {
		t.Fatalf("Error() = %q", err.Error())
	}
}

func TestNormalizeInstanceNameRefusals(t *testing.T) {
	for _, name := range []string{"bad\x1bname", strings.Repeat("x", MaxInstanceNameBytes+1)} {
		_, err := NormalizeInstanceName(name)
		if !errors.Is(err, ErrInvalidInstanceName) || !errors.Is(err, ErrInvalidFrame) {
			t.Errorf("NormalizeInstanceName(%.20q) = %v, want ErrInvalidInstanceName and ErrInvalidFrame", name, err)
		}
	}
	if got, err := NormalizeInstanceName("  API   work "); err != nil || got != "API work" {
		t.Errorf("NormalizeInstanceName = %q, %v", got, err)
	}
}
