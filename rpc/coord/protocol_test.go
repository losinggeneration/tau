package coord

import (
	"encoding/json"
	"errors"
	"reflect"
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
