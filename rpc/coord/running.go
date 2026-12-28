package coord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	sessionpkg "github.com/losinggeneration/tau/agent/session"
)

// runningFile lists the instances to relaunch when the daemon starts again
// after the host went down with its workers.
const runningFile = "running.json"

// maxRunningBytes bounds the file read at startup; entries are small and the
// registry holds at most maxWorkers of them.
const maxRunningBytes = 1 << 20

// runningEntry is what a relaunch needs. LaunchRequestID names the receipt
// whose lock proves whether the original worker is still alive.
type runningEntry struct {
	InstanceID      string `json:"instance_id"`
	LaunchRequestID string `json:"launch_request_id"`
	CWD             string `json:"cwd"`
	SessionID       string `json:"session_id"`
	Name            string `json:"name,omitempty"`
	Unsafe          bool   `json:"unsafe,omitempty"`
}

// runningSet persists the instances the user has not stopped. A hard lockup
// loses anything still in the page cache, so each change is synced. Changes
// only happen on start, stop, session switch, and rename, never per event.
type runningSet struct {
	path    string
	mu      sync.Mutex
	entries map[string]runningEntry
	dirty   chan struct{}
}

func openRunningSet(dir string) (*runningSet, error) {
	r := &runningSet{path: filepath.Join(dir, runningFile), entries: make(map[string]runningEntry), dirty: make(chan struct{}, 1)}
	f, err := os.Open(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open running instances: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRunningBytes))
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, fmt.Errorf("read running instances: %w", err)
	}
	var list []runningEntry
	if err := json.Unmarshal(data, &list); err != nil {
		// A damaged list must not keep the daemon from starting.
		logf("ignore unreadable running instances: %v", err)
		return r, nil
	}
	for _, e := range list {
		if e.InstanceID != "" && filepath.IsAbs(e.CWD) {
			r.entries[e.InstanceID] = e
		}
	}
	return r, nil
}

func (r *runningSet) list() []runningEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.SortedFunc(maps.Values(r.entries), func(a, b runningEntry) int { return cmp.Compare(a.InstanceID, b.InstanceID) })
}

// set records e. A session has one owner, so an older entry for the same
// session belongs to a worker that is gone.
func (r *runningSet) set(e runningEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.entries[e.InstanceID]; ok && old == e {
		return
	}
	maps.DeleteFunc(r.entries, func(id string, old runningEntry) bool {
		return id != e.InstanceID && old.SessionID == e.SessionID
	})
	r.entries[e.InstanceID] = e
	r.changed()
}

func (r *runningSet) remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[id]; !ok {
		return
	}
	delete(r.entries, id)
	r.changed()
}

func (r *runningSet) changed() {
	select {
	case r.dirty <- struct{}{}:
	default:
	}
}

// run writes changes off the registry lock. Coalescing is safe because each
// write snapshots the latest state.
func (r *runningSet) run(ctx context.Context) {
	for {
		select {
		case <-r.dirty:
		case <-ctx.Done():
			select {
			case <-r.dirty:
			default:
				return
			}
		}
		if err := r.flush(); err != nil {
			logf("save running instances: %v", err)
		}
	}
}

func (r *runningSet) flush() error {
	data, err := json.Marshal(r.list())
	if err != nil {
		return err
	}
	return writeFileSynced(r.path, data)
}

// recordRunning requires co.mu.
func (co *coordinator) recordRunning(w *worker) {
	inst := w.instance
	if co.running == nil || w.stopped || !ValidLaunchRequestID(inst.LaunchRequestID) {
		return
	}
	co.running.set(runningEntry{InstanceID: inst.ID, LaunchRequestID: inst.LaunchRequestID, CWD: inst.CWD, SessionID: inst.SessionID, Name: w.name, Unsafe: inst.Unsafe})
}

// restoreInstances relaunches the instances that went down with the host.
// A worker that outlived the daemon still holds its receipt lock and
// registers again by itself.
func (co *coordinator) restoreInstances() {
	// A new receipt store sets its cutoff to the current millisecond, and a
	// launch issued within it would be refused as predating the store.
	time.Sleep(time.Millisecond)
	var dead []runningEntry
	live := make(map[string]struct{})
	for _, e := range co.running.list() {
		if !ValidLaunchRequestID(e.LaunchRequestID) {
			dead = append(dead, e)
			continue
		}
		exited, err := co.receipts.exited(e.LaunchRequestID)
		switch {
		case errors.Is(err, os.ErrNotExist), err == nil && exited:
			dead = append(dead, e)
		case err != nil:
			logf("keep instance %s for a later restore: %v", e.InstanceID, err)
		default:
			live[e.SessionID] = struct{}{}
		}
	}
	slots := make(chan struct{}, maxLaunches/2)
	for _, e := range dead {
		if _, ok := live[e.SessionID]; ok || co.noRestore {
			co.running.remove(e.InstanceID)
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-co.ctx.Done():
			return
		}
		co.wg.Go(func() {
			defer func() { <-slots }()
			co.restore(e)
		})
	}
}

var errRestoreLater = errors.New("no launch slot is free")

// restore resumes e's session in a new worker, which records itself once it
// registers. The old entry goes either way unless the attempt never ran. An
// entry whose directory now leads elsewhere is dropped.
func (co *coordinator) restore(e runningEntry) {
	inst, err := co.relaunch(e, e.SessionID)
	if errors.Is(err, sessionpkg.ErrSessionNotFound) {
		// Nothing was ever saved, so start over in the same project.
		inst, err = co.relaunch(e, "")
	}
	switch {
	case co.ctx.Err() != nil, errors.Is(err, errRestoreLater):
		logf("instance %s was not restored: %v", e.InstanceID, err)
		return
	case err != nil:
		logf("drop instance %s in %s: restore failed: %v", e.InstanceID, e.CWD, err)
	default:
		logf("restored instance %s as %s in %s", e.InstanceID, inst.ID, inst.CWD)
	}
	co.running.remove(e.InstanceID)
}

func (co *coordinator) relaunch(e runningEntry, sessionID string) (Instance, error) {
	requestID, err := uuid.NewV7()
	if err != nil {
		return Instance{}, err
	}
	name, err := NormalizeInstanceName(e.Name)
	if err != nil {
		name = ""
	}
	cwd, err := co.projectDir(e.CWD)
	if err != nil {
		return Instance{}, err
	}
	// e.CWD was resolved when it was recorded, so a difference means a link
	// replaced it since, and the worker would start where the instance never
	// was.
	if cwd != e.CWD {
		return Instance{}, fmt.Errorf("the directory of the instance, %s, now leads to %s", e.CWD, cwd)
	}

	co.mu.Lock()
	if sessionID != "" {
		if _, starting := co.startingSessions[sessionID]; starting {
			co.mu.Unlock()
			return Instance{}, errors.New("another worker is starting this session")
		}
		for _, w := range co.workers {
			if w.instance.SessionID == sessionID && w.instance.LinkState != LinkExited {
				co.mu.Unlock()
				return Instance{}, errors.New("session already has a worker")
			}
		}
	}
	starting := len(co.launches) + co.validating + co.stopping
	if starting >= maxLaunches || (len(co.workers)+starting >= maxWorkers && !co.evictExited()) {
		co.mu.Unlock()
		return Instance{}, errRestoreLater
	}
	id := uuid.NewString()
	pl := newPendingLaunch(cwd, sessionID, name, requestID.String())
	pl.unsafe = co.unsandboxed || e.Unsafe
	co.launches[id] = pl
	if sessionID != "" {
		co.startingSessions[sessionID] = struct{}{}
	}
	co.mu.Unlock()

	inst, receiptErr, err := co.spawn(id, pl)

	co.mu.Lock()
	defer co.mu.Unlock()
	if co.launches[id] == pl {
		delete(co.launches, id)
	}
	if sessionID != "" {
		delete(co.startingSessions, sessionID)
	}
	return inst, errors.Join(receiptErr, err)
}

// writeFileSynced replaces path so a crash leaves either the old or the new
// contents on disk.
func writeFileSynced(path string, data []byte) error {
	temp := path + ".tmp"
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", filepath.Base(temp), err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(temp), errors.Join(err, f.Close()))
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("sync %s: %w", filepath.Base(temp), err)
	}
	if err := os.Rename(temp, path); err != nil {
		return fmt.Errorf("publish %s: %w", filepath.Base(path), err)
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}
	return nil
}
