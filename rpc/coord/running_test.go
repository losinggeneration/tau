//go:build unix

package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	sessionpkg "github.com/losinggeneration/tau/agent/session"
)

func TestRunningSetPersistsAndDedupesSessions(t *testing.T) {
	dir := t.TempDir()
	r, err := openRunningSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	r.set(runningEntry{InstanceID: "a", LaunchRequestID: newLaunchID(), CWD: cwd, SessionID: "s1"})
	r.set(runningEntry{InstanceID: "b", LaunchRequestID: newLaunchID(), CWD: cwd, SessionID: "s2", Name: "two"})
	// "c" took over s1, so "a" can only be a dead worker.
	r.set(runningEntry{InstanceID: "c", LaunchRequestID: newLaunchID(), CWD: cwd, SessionID: "s1"})
	r.remove("b")
	if err := r.flush(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openRunningSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.list()
	if len(got) != 1 || got[0].InstanceID != "c" || got[0].SessionID != "s1" {
		t.Fatalf("reopened = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, runningFile+".tmp")); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind: %v", err)
	}
}

func TestRunningSetOnlyMarksRealChanges(t *testing.T) {
	r, err := openRunningSet(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := runningEntry{InstanceID: "a", CWD: "/p", SessionID: "s"}
	r.set(e)
	<-r.dirty
	r.set(e)
	r.remove("missing")
	select {
	case <-r.dirty:
		t.Fatal("an unchanged set was marked for writing")
	default:
	}
}

func TestRunningSetIgnoresDamagedFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, runningFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := openRunningSet(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.list(); len(got) != 0 {
		t.Fatalf("damaged file produced %+v", got)
	}
}

type recoverableHarness struct {
	t    *testing.T
	path string
	dir  string
	// cwd is resolved, as the coordinator records directories.
	cwd      string
	launches chan LaunchRequest
	workers  chan *fakeWorker
}

func newRecoverableHarness(t *testing.T) *recoverableHarness {
	return &recoverableHarness{
		t: t, path: filepath.Join(socketDir(t), "c.sock"), dir: filepath.Join(t.TempDir(), "receipts"), cwd: resolvedDir(t, t.TempDir()),
		launches: make(chan LaunchRequest, 8), workers: make(chan *fakeWorker, 8),
	}
}

// launch models a worker that resumes the requested session, or a fresh one.
func (h *recoverableHarness) launch(ctx context.Context, r LaunchRequest) error {
	h.launches <- r
	if r.SessionID == "unsaved" {
		return fmt.Errorf("session %q %w", r.SessionID, sessionpkg.ErrSessionNotFound)
	}
	inst := &Instance{
		ID: r.InstanceID, Name: r.Name, NodeID: "node", CWD: r.CWD, SessionID: cmp.Or(r.SessionID, "fresh-"+r.InstanceID),
		PID: 42, LaunchRequestID: r.LaunchRequestID,
	}
	// The launch context ends once registration is accepted, which can be
	// before the worker has read its welcome.
	dialCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), testTimeout)
	defer cancel()
	link, welcome, err := Dial(dialCtx, WorkerSocketPath(h.path), Frame{Role: RoleWorker, Token: r.Token, Instance: inst, Position: &Position{InstanceID: inst.ID, Epoch: "epoch"}})
	if err != nil {
		return err
	}
	w := &fakeWorker{req: r, link: link, welcome: welcome, frames: make(chan Frame, 2*MaxPending)}
	h.t.Cleanup(func() { _ = link.Close() })
	go func() {
		for {
			f, err := link.Read()
			if err != nil {
				close(w.frames)
				return
			}
			w.frames <- f
		}
	}()
	h.workers <- w
	return nil
}

func (h *recoverableHarness) run(opts ...RecoverableOption) *Link {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunRecoverable(ctx, h.path, h.dir, h.launch, opts...) }()
	h.t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				h.t.Errorf("run: %v", err)
			}
		case <-time.After(testTimeout):
			h.t.Errorf("coordinator did not stop")
		}
	})
	c, _ := (&harness{t: h.t, path: h.path}).dial(RoleClient)
	return c
}

func (h *recoverableHarness) seed(entries ...runningEntry) {
	h.t.Helper()
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		h.t.Fatal(err)
	}
	data, err := json.Marshal(entries)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, runningFile), data, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// waitRunning polls because the coordinator writes the file asynchronously.
func (h *recoverableHarness) waitRunning(want func([]runningEntry) bool) []runningEntry {
	h.t.Helper()
	var got []runningEntry
	for deadline := time.Now().Add(testTimeout); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		data, err := os.ReadFile(filepath.Join(h.dir, runningFile))
		if err != nil {
			continue
		}
		got = nil
		if json.Unmarshal(data, &got) == nil && want(got) {
			return got
		}
	}
	h.t.Fatalf("running instances never matched: %+v", got)
	return nil
}

func (h *recoverableHarness) nextWorker() *fakeWorker {
	h.t.Helper()
	select {
	case w := <-h.workers:
		return w
	case <-time.After(testTimeout):
		h.t.Fatal("worker did not register")
		return nil
	}
}

func TestRunningInstancesFollowSessionsAndStops(t *testing.T) {
	h := newRecoverableHarness(t)
	c := h.run()
	reqID := launchIDAt(time.Now().Add(time.Second))
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "start", RequestID: reqID, CWD: h.cwd, Name: "alpha"})
	if resp := readFrame(t, c); resp.Error != nil {
		t.Fatalf("start: %+v", resp.Error)
	}
	w := h.nextWorker()
	id := w.req.InstanceID
	h.waitRunning(func(got []runningEntry) bool {
		return len(got) == 1 && got[0] == runningEntry{InstanceID: id, LaunchRequestID: reqID, CWD: h.cwd, SessionID: "fresh-" + id, Name: "alpha"}
	})

	// /new switches the worker to another session.
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "new", Instance: &Instance{ID: id, Name: "alpha", SessionID: "second"}})
	if f := w.next(t); f.ID != "new" || f.Error != nil {
		t.Fatalf("register reply = %+v", f)
	}
	h.waitRunning(func(got []runningEntry) bool { return len(got) == 1 && got[0].SessionID == "second" })

	mustSend(t, c, Frame{Type: TypeStopInstance, ID: "stop", InstanceID: id})
	if cmd := w.next(t); cmd.Type != TypeCommand || string(cmd.Command) != string(shutdownCommand) {
		t.Fatalf("worker got %+v", cmd)
	}
	// A late update from the stopping worker must not record it again.
	mustSend(t, w.link, Frame{Type: TypeRegister, ID: "late", Instance: &Instance{ID: id, SessionID: "second"}})
	if f := w.next(t); f.ID != "late" {
		t.Fatalf("late register reply = %+v", f)
	}
	mustSend(t, c, Frame{Type: TypeStartInstance, ID: "other", RequestID: launchIDAt(time.Now().Add(time.Second)), CWD: h.cwd})
	other := h.nextWorker()
	h.waitRunning(func(got []runningEntry) bool {
		return len(got) == 1 && got[0].InstanceID == other.req.InstanceID
	})
}

func TestRestoreRelaunchesInstancesThatWentDown(t *testing.T) {
	h := newRecoverableHarness(t)
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A worker that outlived the daemon still holds its receipt lock.
	receipts, err := openReceiptStore(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	liveReq := launchIDAt(time.Now().Add(time.Second))
	lock, err := receipts.create(liveReq, launchReceipt{InstanceID: "live", CWD: h.cwd})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	live := runningEntry{InstanceID: "live", LaunchRequestID: liveReq, CWD: h.cwd, SessionID: "busy"}
	h.seed(
		runningEntry{InstanceID: "saved", LaunchRequestID: newLaunchID(), CWD: h.cwd, SessionID: "kept", Name: "one", Unsafe: true},
		runningEntry{InstanceID: "unsaved", LaunchRequestID: newLaunchID(), CWD: h.cwd, SessionID: "unsaved", Name: "two"},
		runningEntry{InstanceID: "gone", LaunchRequestID: newLaunchID(), CWD: filepath.Join(h.cwd, "deleted"), SessionID: "lost"},
		live,
	)
	h.run()

	got := h.waitRunning(func(got []runningEntry) bool {
		return len(got) == 3 && !slices.ContainsFunc(got, func(e runningEntry) bool {
			return e.InstanceID == "saved" || e.InstanceID == "unsaved" || e.InstanceID == "gone"
		})
	})
	byName := make(map[string]runningEntry)
	for _, e := range got {
		byName[e.Name] = e
	}
	if e := byName["one"]; e.SessionID != "kept" || e.InstanceID == "saved" || e.CWD != h.cwd || !e.Unsafe {
		t.Fatalf("saved session was not resumed by a new worker: %+v", got)
	}
	if e := byName["two"]; e.InstanceID == "unsaved" || e.SessionID != "fresh-"+e.InstanceID {
		t.Fatalf("unsaved session did not start fresh: %+v", got)
	}
	if !slices.Contains(got, live) {
		t.Fatalf("live worker's entry was dropped: %+v", got)
	}
	close(h.launches)
	var sessions []string
	for r := range h.launches {
		if r.InstanceID == "live" || r.SessionID == "busy" || r.CWD != h.cwd {
			t.Fatalf("unexpected launch %+v", r)
		}
		if r.Unsafe != (r.SessionID == "kept") {
			t.Fatalf("launch for session %q unsafe = %t", r.SessionID, r.Unsafe)
		}
		sessions = append(sessions, r.SessionID)
	}
	slices.Sort(sessions)
	if !slices.Equal(sessions, []string{"", "kept", "unsaved"}) {
		t.Fatalf("launched sessions = %q", sessions)
	}
}

func TestRestoreRefusesADirectoryThatBecameALink(t *testing.T) {
	h := newRecoverableHarness(t)
	project := h.cwd
	elsewhere := filepath.Join(project, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(project, "moved")
	if err := os.Symlink(elsewhere, moved); err != nil {
		t.Fatal(err)
	}
	kept := uuid.NewString()
	h.seed(
		runningEntry{InstanceID: "moved", LaunchRequestID: newLaunchID(), CWD: moved, SessionID: uuid.NewString()},
		runningEntry{InstanceID: "kept", LaunchRequestID: newLaunchID(), CWD: project, SessionID: kept},
	)
	h.run()

	got := h.waitRunning(func(got []runningEntry) bool {
		return len(got) == 1 && got[0].InstanceID != "kept" && got[0].SessionID == kept
	})
	if got[0].CWD != project {
		t.Fatalf("restored entry = %+v, want it in %s", got[0], project)
	}
	for len(h.launches) > 0 {
		if r := <-h.launches; r.CWD != project || r.SessionID != kept {
			t.Fatalf("unexpected launch %+v", r)
		}
	}
}

func TestRestoreCanBeDisabled(t *testing.T) {
	h := newRecoverableHarness(t)
	h.seed(runningEntry{InstanceID: "dead", LaunchRequestID: newLaunchID(), CWD: h.cwd, SessionID: uuid.NewString()})
	h.run(WithoutInstanceRestore())
	h.waitRunning(func(got []runningEntry) bool { return len(got) == 0 })
	select {
	case r := <-h.launches:
		t.Fatalf("disabled restore launched %+v", r)
	default:
	}
}

func TestUnsandboxedRestoreMarksInstancesUnsafe(t *testing.T) {
	h := newRecoverableHarness(t)
	h.seed(runningEntry{InstanceID: "dead", LaunchRequestID: newLaunchID(), CWD: h.cwd, SessionID: uuid.NewString()})
	h.run(WithoutSandbox())
	if r := <-h.launches; !r.Unsafe {
		t.Fatalf("restored launch %+v is not marked unsafe", r)
	}
	h.waitRunning(func(got []runningEntry) bool { return len(got) == 1 && got[0].Unsafe })
}
