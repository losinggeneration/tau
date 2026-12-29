package coord

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// maxNodeInstances bounds the instances tracked for one node, and
	// maxRemoteInstances those tracked for every node together. With the
	// maxWorkers local ones they fit in MaxListedInstances.
	maxNodeInstances   = 64
	maxRemoteInstances = 192
)

// maxRouteRequests bounds the requests routed to one node and not yet
// answered. A node past it answers probes but not requests, so its link is
// failed and relinked. Tests lower it.
var maxRouteRequests = 1024

var errNodeUnanswered = errors.New("node stopped answering requests")

// remoteRegisterGrace is how long an instance missing from a restarted
// node's first listing is kept, so that its worker can register with the
// node again. Tests shorten it.
var remoteRegisterGrace = 15 * time.Second

// maxLostStarts bounds the launch request IDs remembered from starts whose
// link was lost before the node answered, and maxCopyRecords the copies
// remembered from starts that continued a saved session of another machine.
const (
	maxLostStarts  = 64
	maxCopyRecords = 64
)

// peerHelloOperations are the opt-ins a link to a node sends, so the node's
// summaries carry everything a local client may ask for and the node may
// refuse a start with trust_required.
var peerHelloOperations = []string{OperationInstancePrompts, OperationInstanceNames, OperationInstanceBuild, OperationInstanceRename, OperationNodeStart}

// lostStart is a start_instance relayed to node whose link was lost before
// the node answered.
type lostStart struct {
	node     string
	launchID string
	// peer is the configuration the link that carried the start was dialed
	// with. It isn't part of the record's identity.
	peer Peer
}

// copyRecord is the copy of a saved session that the start under launchID
// made, so that every retry of the start resumes it instead of copying
// again, whatever became of the start after the copy.
type copyRecord struct {
	launchID string
	// node is the machine the copy went to: a configured node, or "" for
	// this machine.
	node string
	// cwd is the start's project directory, as this machine names it.
	cwd string
	// target is the node's directory the copy was saved for, where every
	// resume of it runs, or "" for a copy made to this machine.
	target string
	pull   SessionPull
	// peer is the configuration of node the copy went to.
	peer Peer
	// pushed reports that the project was pushed to node after the copy,
	// so no push needs to precede a resume of the copy.
	pushed bool
}

// refusal says why the retry f, of the start that made rec, can't resume
// rec's copy on node: it names another saved session, source, target or
// project directory.
func (rec copyRecord) refusal(f Frame, node string) *Error {
	if rec.node == node && rec.cwd == f.CWD && rec.pull.Session == f.SessionID && rec.pull.From == f.SessionNode {
		return nil
	}
	return launchIDReused()
}

// resumes reports whether f, a start without session_node under the launch
// ID of the start that made rec, resumes rec's copy on node in rec's
// project directory, as a client does after trust_required.
func (rec copyRecord) resumes(f Frame, node string) bool {
	return rec.node == node && rec.cwd == f.CWD && f.SessionID == rec.pull.Copy
}

// launchIDReused refuses a start under the launch request ID of a start
// that copied another saved session, or to another target or directory.
func launchIDReused() *Error {
	return &Error{Code: CodeInvalidFrame, Message: "this launch request ID was already used for a start of another saved session; start again as a new request"}
}

// copyReplaced refuses a retry of a start whose copy was resumed by an
// instance that now works in another session.
func copyReplaced() *Error {
	return &Error{Code: CodeOutcomeUnknown, Message: "the instance this start launched now runs another session; resume the copy directly"}
}

// leftCopy reports whether inst, the instance that carries the launch ID
// of the start that made the copy pull, works in another session now.
func leftCopy(inst Instance, pull SessionPull) bool {
	return inst.SessionID != "" && inst.SessionID != pull.Copy
}

// copyForgotten refuses a retry under the launch request ID of an instance
// whose copy this coordinator no longer records, as after a restart.
func copyForgotten() *Error {
	return &Error{Code: CodeOutcomeUnknown, Message: "an instance already runs under this launch request ID, but the copy this start made isn't known here any more; resume the instance's session directly"}
}

// instanceRoute is a node's long-lived link while it carries instance
// traffic. name, peer, link, generation, nodeStart, nodeSessions,
// nodeUnsafe and done never change once the route opens; the other fields
// are guarded by co.mu.
type instanceRoute struct {
	name string
	// peer is the configuration the link was dialed with.
	peer Peer
	link *Link
	// generation is the node coordinator's generation from its welcome.
	generation string
	// nodeStart reports that the node's welcome listed start_on_node: it
	// starts new instances for this coordinator and reads trust.
	nodeStart bool
	// nodeSessions reports that the node's welcome listed node_sessions: it
	// answers list_sessions with all_nodes.
	nodeSessions bool
	// nodeUnsafe reports that the node's welcome listed unsafe_on_node: it
	// starts and controls instances and runs commands outside the sandbox
	// for this coordinator.
	nodeUnsafe bool
	// stopInSession reports that the node's welcome listed stop_in_session:
	// it reads restart on a stop_instance with session_id.
	stopInSession bool
	// done is closed when the route closes.
	done chan struct{}
	// watchID is the ID of the watch_instances request until it is answered.
	watchID string
	// listed is set once the node's first listing arrived.
	listed bool
	// requests holds the requests routed to the node and not yet answered,
	// by route ID.
	requests map[string]*nodeRequest
	// full and ignored keep the log to one line per bound and per refused
	// instance ID for the route.
	full    bool
	ignored map[string]struct{}
}

func newInstanceRoute(peer Peer, link *Link, generation string) *instanceRoute {
	return &instanceRoute{
		name: peer.Name, peer: peer, link: link, generation: generation, done: make(chan struct{}),
		requests: make(map[string]*nodeRequest), ignored: make(map[string]struct{}),
	}
}

// nodeRequest is a request routed to a node. Its reply answers each waiter;
// a detach has none, so its reply is dropped.
type nodeRequest struct {
	kind       string
	instanceID string
	waiters    []nodeWaiter
	// sync reports the push that preceded a start_instance, and pull the
	// copy it resumes. Every reply to the start carries them.
	sync *SyncReport
	pull *SessionPull
	// launchID is a start's launch request ID.
	launchID string
	// gateKey is the project gate entry a start that pushed holds, together
	// with launchID in startingIDs, until the node answers it or the link is
	// lost.
	gateKey string
}

// nodeWaiter is a client's request that a node's reply answers.
type nodeWaiter struct {
	client *client
	// id is the client's frame ID and requestID its request_id.
	id        string
	requestID string
	// collect, when set, takes the node's reply under co.mu instead of a
	// client, which is then nil. A lost link hands it a refusal.
	collect func(Frame)
}

// remoteInstance is an instance on another node, as that node last reported
// it. It is guarded by co.mu.
type remoteInstance struct {
	node string
	// instance has Node set to the configured name of node.
	instance Instance
	// subscribed marks that this coordinator is attached to the instance on
	// its node, on behalf of the clients whose subs name it.
	subscribed bool
	// attachRoute is the route ID of an attach sent to the node and not yet
	// answered.
	attachRoute string
	// grace is the route whose first listing lacked the instance, while the
	// instance waits for its worker to register with the restarted node.
	grace *instanceRoute
}

func nodeUnreachable(name string) *Error {
	return &Error{Code: CodeUnavailable, Message: fmt.Sprintf("node %s is unreachable", name)}
}

// nodeMovedAfterStart refuses a retry of a lost start once the node's
// endpoint differs from the one the start was relayed over, also when the
// node was removed and added again under the same name.
func nodeMovedAfterStart(name string) *Error {
	return &Error{Code: CodeOutcomeUnknown, Message: boundedText(fmt.Sprintf(
		"node %s was reconfigured after this start was sent to it; whether an instance started on the earlier machine is unknown, so start again as a new request", name))}
}

func nodeNotFound() *Error {
	return &Error{Code: CodeNotFound, Message: "node not found"}
}

func nodeLinkLost(name string) *Error {
	return &Error{Code: CodeNodeLinkLost, Message: fmt.Sprintf("link to node %s was lost; the instance may still be running", name)}
}

// nodeReconfigured refuses a start or a command that syncs first once the
// node's endpoint changed under it. nothing says what wasn't done.
func nodeReconfigured(name, nothing string) *Error {
	return &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf("node %s was reconfigured during the sync; %s", name, nothing))}
}

// endpointChanged reports whether the node named name is no longer
// configured with the endpoint a push went to, or r, its route when it has
// one, was dialed with another endpoint. It requires co.peers.
func (co *coordinator) endpointChanged(name string, pushed Peer, r *instanceRoute) bool {
	now, _, ok := co.peers.lookup(name)
	return !ok || !now.sameLink(pushed) || (r != nil && !r.peer.sameLink(pushed))
}

func missingFrom(name string) *Error {
	return &Error{Code: CodeNotFound, Message: fmt.Sprintf("instance is no longer on node %s", name)}
}

// remoteSummary is the summary c gets for ri, honoring c's own opt-ins as
// instanceSummary does for a local worker.
func remoteSummary(c *client, ri *remoteInstance) Instance {
	inst := ri.instance
	if !c.instancePrompts {
		inst.FirstPrompt = ""
	}
	if !c.instanceNames {
		inst.SessionName = ""
	}
	if !c.instanceRename {
		inst.Name = ""
	}
	if !c.instanceBuild {
		inst.Outdated = false
	}
	return inst
}

// openNodeRoute makes r the route to its node's instances and asks the node
// for them. The node's instances stay as they are, unreachable after an
// earlier session, until the listing arrives.
func (co *coordinator) openNodeRoute(r *instanceRoute) {
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.nodeRoutes == nil {
		co.nodeRoutes = make(map[string]*instanceRoute)
	}
	if co.remotes == nil {
		co.remotes = make(map[string]*remoteInstance)
	}
	if co.nodeGenerations == nil {
		co.nodeGenerations = make(map[string]string)
	}
	// A link replaced by a reconcile may still be closing.
	if old := co.nodeRoutes[r.name]; old != nil {
		co.loseNodeRouteLocked(old)
	}
	co.nodeRoutes[r.name] = r
	r.watchID = uuid.NewString()
	send(r.link, Frame{Type: TypeWatchInstances, ID: r.watchID})
}

// closeNodeRoute closes r after its link ended. When the node is no longer
// configured its instances are forgotten. Otherwise, including a relink
// with new settings, they become unreachable, though they may still be
// running, until the next link lists them.
func (co *coordinator) closeNodeRoute(r *instanceRoute) {
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.ctx.Err() == nil && !co.nodeConfigured(r.name) {
		if co.closeRouteLocked(r) {
			co.forgetNodeLocked(r.name)
		}
		return
	}
	co.loseNodeRouteLocked(r)
}

// nodeConfigured reports whether the node named name is configured. It
// takes the peer manager's lock, which nests inside co.mu.
func (co *coordinator) nodeConfigured(name string) bool {
	if co.peers == nil {
		return false
	}
	_, _, ok := co.peers.lookup(name)
	return ok
}

func (co *coordinator) loseNodeRouteLocked(r *instanceRoute) {
	if !co.closeRouteLocked(r) {
		return
	}
	for id, ri := range co.remotes {
		if ri.node != r.name {
			continue
		}
		if ri.instance.LinkState != LinkExited {
			ri.instance.LinkState = LinkUnreachable
		}
		ri.subscribed, ri.attachRoute, ri.grace = false, "", nil
		co.announceRemote(ri, nil)
		co.endSubscriptions(id, ri, nodeLinkLost(r.name))
	}
}

// forgetNode forgets the instances of a node that is no longer configured,
// unless the coordinator is stopping or a new link already took over.
func (co *coordinator) forgetNode(name string) {
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.ctx.Err() != nil || co.nodeRoutes[name] != nil || co.nodeConfigured(name) {
		return
	}
	co.forgetNodeLocked(name)
}

// forgetNodeLocked forgets the instances and generation of a node that is
// no longer configured. Its lost starts are kept: each records the link it
// went over, so a retry after the node is added again elsewhere is still
// refused, and maxLostStarts bounds them.
func (co *coordinator) forgetNodeLocked(name string) {
	delete(co.nodeGenerations, name)
	gone := &Error{Code: CodeNotFound, Message: fmt.Sprintf("node %s is no longer configured", name)}
	for id, ri := range co.remotes {
		if ri.node == name {
			co.endSubscriptions(id, ri, nodeLinkLost(name))
			co.removeRemote(id, ri, gone)
		}
	}
}

// closeRouteLocked unregisters r and answers every request still routed
// over it. Nothing is resent: a request that may have reached the node has
// an unknown outcome. It reports whether r was registered.
func (co *coordinator) closeRouteLocked(r *instanceRoute) bool {
	if co.nodeRoutes[r.name] != r {
		return false
	}
	delete(co.nodeRoutes, r.name)
	close(r.done)
	unknown := &Error{Code: CodeOutcomeUnknown, Message: fmt.Sprintf("link to node %s was lost after the request was sent; its outcome is unknown", r.name)}
	for routeID, rq := range r.requests {
		e := unknown
		if rq.kind == TypeAttach || rq.kind == TypeListSessions {
			e = nodeUnreachable(r.name)
		}
		for _, w := range rq.waiters {
			if w.collect != nil {
				w.collect(Frame{Type: TypeResponse, Error: e})
				continue
			}
			if takeWaiter(routeID, w) {
				send(w.client.link, Frame{Type: TypeResponse, ID: w.id, RequestID: w.requestID, InstanceID: rq.instanceID, Error: e, Sync: rq.sync, Pull: rq.pull})
			}
		}
		if isStartType(rq.kind) && rq.launchID != "" {
			co.rememberLostStart(lostStart{launchID: rq.launchID, peer: r.peer})
		}
		co.releaseStart(rq)
	}
	clear(r.requests)
	return true
}

// releaseStart ends what a start that pushed held until its node answered
// or its link was lost. It does nothing for any other request, or a second
// time.
func (co *coordinator) releaseStart(rq *nodeRequest) {
	if rq.gateKey == "" {
		return
	}
	co.gate.endSync(rq.gateKey)
	delete(co.startingIDs, rq.launchID)
	rq.gateKey = ""
}

// rememberLostStart records l, for the node its peer names, replacing an
// earlier record of its launch ID there and dropping the oldest record when
// full.
func (co *coordinator) rememberLostStart(l lostStart) {
	l.node = l.peer.Name
	co.forgetLostStart(l.node, l.launchID)
	if len(co.lostStarts) >= maxLostStarts {
		co.lostStarts = slices.Delete(co.lostStarts, 0, 1)
	}
	co.lostStarts = append(co.lostStarts, l)
}

func (co *coordinator) forgetLostStart(node, launchID string) {
	co.lostStarts = slices.DeleteFunc(co.lostStarts, func(l lostStart) bool { return l.node == node && l.launchID == launchID })
}

// lostStartFor returns the record of a start under launchID relayed to node
// whose link was lost before the node answered.
func (co *coordinator) lostStartFor(node, launchID string) (lostStart, bool) {
	i := slices.IndexFunc(co.lostStarts, func(l lostStart) bool { return l.node == node && l.launchID == launchID })
	if i < 0 {
		return lostStart{}, false
	}
	return co.lostStarts[i], true
}

// startLost reports whether a start under launchID relayed to node lost its
// link before the node answered.
func (co *coordinator) startLost(node, launchID string) bool {
	_, lost := co.lostStartFor(node, launchID)
	return lost
}

// rememberCopy records rec, replacing an earlier record of its launch ID.
// When full, it drops the oldest record whose start isn't in progress;
// copyRecordsFull keeps a copy from starting when there may be none, so
// only retries that began during the copy can push the records past
// maxCopyRecords. It requires co.mu.
func (co *coordinator) rememberCopy(rec copyRecord) {
	co.copyRecords = slices.DeleteFunc(co.copyRecords, func(r copyRecord) bool { return r.launchID == rec.launchID })
	if len(co.copyRecords) >= maxCopyRecords {
		if i := slices.IndexFunc(co.copyRecords, co.copyUnpinned); i >= 0 {
			co.copyRecords = slices.Delete(co.copyRecords, i, i+1)
		}
	}
	co.copyRecords = append(co.copyRecords, rec)
}

// copyUnpinned reports whether no start under rec's launch ID is in
// progress, so rec may be dropped. It requires co.mu.
func (co *coordinator) copyUnpinned(rec copyRecord) bool {
	_, starting := co.startingIDs[rec.launchID]
	return !starting
}

// copyRecordsFull reports whether a new copy might find no room for its
// record: the free room and the records that may be dropped are all
// claimed by the copies already running. It requires co.mu.
func (co *coordinator) copyRecordsFull() bool {
	room := maxCopyRecords - len(co.copyRecords)
	for _, rec := range co.copyRecords {
		if co.copyUnpinned(rec) {
			room++
		}
	}
	return room <= co.copies
}

// copyRecordFor returns the copy the start under launchID made. It requires
// co.mu.
func (co *coordinator) copyRecordFor(launchID string) (copyRecord, bool) {
	i := slices.IndexFunc(co.copyRecords, func(r copyRecord) bool { return r.launchID == launchID })
	if i < 0 {
		return copyRecord{}, false
	}
	return co.copyRecords[i], true
}

// copyPushed records that no push needs to precede a resume of the copy
// the start under launchID made on node. It requires co.mu.
func (co *coordinator) copyPushed(node, launchID string) {
	i := slices.IndexFunc(co.copyRecords, func(r copyRecord) bool { return r.launchID == launchID && r.node == node })
	if i >= 0 {
		co.copyRecords[i].pushed = true
	}
}

// takeWaiter ends w's request, which waited on routeID, and reports whether
// its client is still there to be answered.
func takeWaiter(routeID string, w nodeWaiter) bool {
	ref, ok := w.client.pending[w.id]
	if !ok || ref.routeID != routeID {
		return false
	}
	delete(w.client.pending, w.id)
	return true
}

// nodeResponse handles a response from r's node to a request routed over
// r. It reports false for any other response.
func (co *coordinator) nodeResponse(r *instanceRoute, f Frame) bool {
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.nodeRoutes[r.name] != r {
		return false
	}
	if f.ID != "" && f.ID == r.watchID {
		r.watchID = ""
		co.applyListing(r, f)
		return true
	}
	rq := r.requests[f.ID]
	if rq == nil {
		return false
	}
	delete(r.requests, f.ID)
	switch rq.kind {
	case TypeAttach:
		co.attached(r, f.ID, rq, f)
	case TypeStartInstance, TypeStartUnsafeInstance:
		co.started(r, f.ID, rq, f)
	case TypeListSessions:
		for _, w := range rq.waiters {
			if w.collect != nil {
				w.collect(f)
				continue
			}
			if !takeWaiter(f.ID, w) {
				continue
			}
			if f.Error != nil {
				send(w.client.link, Frame{Type: TypeResponse, ID: w.id, Error: f.Error})
				continue
			}
			send(w.client.link, sessionsReply(w.id, plainSessions(BoundSessions(f.Sessions))))
		}
	default:
		for _, w := range rq.waiters {
			if takeWaiter(f.ID, w) {
				send(w.client.link, Frame{Type: TypeResponse, ID: w.id, RequestID: w.requestID, InstanceID: f.InstanceID, Result: f.Result, Error: f.Error})
			}
		}
	}
	return true
}

// nodeFrame handles an instance_update or event from r's node.
func (co *coordinator) nodeFrame(r *instanceRoute, f Frame) {
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.nodeRoutes[r.name] != r || !r.listed {
		return
	}
	switch f.Type {
	case TypeInstanceUpdate:
		if f.Instance != nil {
			co.learnRemote(r, *f.Instance, f.Error)
			return
		}
		// Without a summary, the node no longer has the instance.
		if ri := co.remotes[f.InstanceID]; ri != nil && ri.node == r.name && f.Error != nil {
			co.removeRemote(f.InstanceID, ri, f.Error)
		}
	case TypeEvent:
		co.relayNodeEvent(r, f)
	}
}

// applyListing reconciles the node's instances with the answer to the
// route's watch_instances. An instance missing from it is gone, unless the
// node's coordinator restarted since the last listing and its worker may not
// have registered again yet. A refusal fails the link, which is relinked
// after the usual backoff.
func (co *coordinator) applyListing(r *instanceRoute, f Frame) {
	if f.Error != nil {
		logf("node %.64q refused to list its instances: %s", r.name, flatten(f.Error.Error(), maxPeerDiagnosticBytes))
		r.link.fail(fmt.Errorf("node refused to list its instances: %w", f.Error))
		return
	}
	r.listed = true
	listed := make(map[string]struct{}, len(f.Instances))
	for _, inst := range f.Instances {
		listed[inst.ID] = struct{}{}
		co.learnRemote(r, inst, nil)
	}
	last := co.nodeGenerations[r.name]
	restarted := last != "" && last != r.generation
	var waiting bool
	for id, ri := range co.remotes {
		if ri.node != r.name {
			continue
		}
		if _, ok := listed[id]; ok {
			continue
		}
		if !restarted {
			co.removeRemote(id, ri, missingFrom(r.name))
			continue
		}
		ri.instance.LinkState = LinkDisconnected
		ri.grace = r
		co.announceRemote(ri, nil)
		waiting = true
	}
	co.nodeGenerations[r.name] = r.generation
	if waiting {
		grace := remoteRegisterGrace
		co.wg.Go(func() { co.awaitRegistration(r, grace) })
	}
}

// awaitRegistration removes the instances kept for r's node after a restart
// that are still missing once grace has passed.
func (co *coordinator) awaitRegistration(r *instanceRoute, grace time.Duration) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.done:
		return
	case <-co.ctx.Done():
		return
	}
	co.mu.Lock()
	defer co.mu.Unlock()
	for id, ri := range co.remotes {
		if ri.grace == r {
			co.removeRemote(id, ri, missingFrom(r.name))
		}
	}
}

// learnRemote records inst as r's node reported it and announces it, with
// e when the node sent one. It returns nil when the instance was left out.
func (co *coordinator) learnRemote(r *instanceRoute, inst Instance, e *Error) *remoteInstance {
	id := inst.ID
	ri := co.remotes[id]
	switch {
	case ri != nil && ri.node != r.name:
		co.ignoreRemote(r, id, "another node")
		return nil
	case ri == nil:
		if !co.remoteRoom(r, id) {
			return nil
		}
		ri = &remoteInstance{node: r.name}
		co.remotes[id] = ri
	}
	inst.Node = r.name
	ri.instance = inst
	ri.grace = nil
	co.announceRemote(ri, e)
	return ri
}

// remoteRoom reports whether r's node may add the instance id: its ID is
// free and the bounds leave room.
func (co *coordinator) remoteRoom(r *instanceRoute, id string) bool {
	if id == "" {
		return false
	}
	if co.workers[id] != nil || co.launches[id] != nil {
		co.ignoreRemote(r, id, "a local instance")
		return false
	}
	var n int
	for _, ri := range co.remotes {
		if ri.node == r.name {
			n++
		}
	}
	if n < maxNodeInstances && len(co.remotes) < maxRemoteInstances {
		return true
	}
	if !r.full {
		r.full = true
		logf("node %.64q: ignoring instances beyond %d per node and %d in total", r.name, maxNodeInstances, maxRemoteInstances)
	}
	return false
}

func (co *coordinator) ignoreRemote(r *instanceRoute, id, owner string) {
	if _, logged := r.ignored[id]; logged {
		return
	}
	r.ignored[id] = struct{}{}
	logf("node %.64q: ignoring instance %.64q, which %s already has", r.name, id, owner)
}

// evictRemote drops the node instance whose ID a local worker just
// registered under, ending its subscriptions. The local registration
// announces the instance.
func (co *coordinator) evictRemote(id string) {
	ri := co.remotes[id]
	if ri == nil {
		return
	}
	logf("node %.64q: dropping instance %.64q, which a local worker registered", ri.node, id)
	co.endSubscriptions(id, ri, missingFrom(ri.node))
	co.dropRemote(id, ri)
}

// removeRemote drops ri and tells watchers why with e.
func (co *coordinator) removeRemote(id string, ri *remoteInstance, e *Error) {
	co.dropRemote(id, ri)
	f := Frame{Type: TypeInstanceUpdate, Generation: co.generation, InstanceID: id, SessionID: ri.instance.SessionID, Error: e}
	data, err := encodeOrLimit(f)
	for _, c := range co.clients {
		if c.watching && c.instanceNodes {
			queueFrame(c.link, data, err)
		}
	}
}

func (co *coordinator) dropRemote(id string, ri *remoteInstance) {
	delete(co.remotes, id)
	if r := co.nodeRoutes[ri.node]; r != nil && ri.subscribed {
		co.detachOnNode(r, id)
	}
	for _, c := range co.clients {
		delete(c.subs, id)
	}
}

// announceRemote sends ri's summary, with e, to the watching clients that
// see other nodes.
func (co *coordinator) announceRemote(ri *remoteInstance, e *Error) {
	for _, c := range co.clients {
		if c.watching && c.instanceNodes {
			inst := remoteSummary(c, ri)
			send(c.link, Frame{Type: TypeInstanceUpdate, Generation: co.generation, InstanceID: inst.ID, SessionID: inst.SessionID, Instance: &inst, Error: e})
		}
	}
}

// endSubscriptions ends every client's subscription to ri with one event
// carrying e, as dropWorker does for a local worker.
func (co *coordinator) endSubscriptions(id string, ri *remoteInstance, e *Error) {
	f := Frame{Type: TypeEvent, InstanceID: id, SessionID: ri.instance.SessionID, Error: e}
	for _, c := range co.clients {
		if _, attached := c.subs[id]; attached {
			send(c.link, f)
			delete(c.subs, id)
		}
	}
}

// relayNodeEvent passes an event from r's node to the instance's
// subscribers as the node sent it. A worker_link_lost event means the node
// dropped this coordinator's subscription.
func (co *coordinator) relayNodeEvent(r *instanceRoute, f Frame) {
	id := f.InstanceID
	ri := co.remotes[id]
	if ri == nil || ri.node != r.name {
		return
	}
	ri.instance.LastActivity = time.Now().UTC()
	out := Frame{Type: TypeEvent, InstanceID: id, SessionID: f.SessionID, Position: f.Position, Event: f.Event, Error: f.Error}
	if f.Instance != nil {
		inst := *f.Instance
		inst.Node = r.name
		out.Instance = &inst
	}
	lost := f.Error != nil && f.Error.Code == CodeWorkerLinkLost
	data, err := encodeOrLimit(out)
	for _, c := range co.clients {
		if _, attached := c.subs[id]; !attached {
			continue
		}
		queueFrame(c.link, data, err)
		if lost {
			delete(c.subs, id)
		}
	}
	if lost {
		ri.subscribed = false
	}
}

// remoteTarget returns the node instance f acts on, when c may reach it.
// For any other client a node instance doesn't exist.
func (co *coordinator) remoteTarget(c *client, f Frame) *remoteInstance {
	if !c.instanceNodes {
		return nil
	}
	switch f.Type {
	case TypeAttach, TypeDetach, TypeCommand, TypeStopInstance:
		return co.remotes[f.InstanceID]
	}
	return nil
}

// routeToNode serves c's attach, detach, command or stop_instance for an
// instance on another node. Refusals here are definite: nothing reached the
// node.
func (co *coordinator) routeToNode(c *client, f Frame, ri *remoteInstance) {
	id := f.InstanceID
	if f.Type == TypeDetach {
		delete(c.subs, id)
		co.abandonAttach(c, ri)
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, InstanceID: id})
		co.releaseRemote(id, ri)
		return
	}
	if f.Type == TypeCommand {
		if msg := commandRefusal(f.Command); msg != "" {
			replyError(c, f, CodeInvalidFrame, msg)
			return
		}
	}
	r := co.nodeRoutes[ri.node]
	switch {
	case r == nil || ri.instance.LinkState == LinkUnreachable:
		e := nodeUnreachable(ri.node)
		replyError(c, f, e.Code, e.Message)
		return
	case ri.instance.Unsafe && !r.nodeUnsafe:
		replyError(c, f, CodeUnauthorized, fmt.Sprintf("instance runs outside the sandbox on %s; control it from that machine", ri.node))
		return
	case f.Type == TypeStopInstance && f.SessionID != "" && !r.stopInSession:
		// Such a node would read any stop with a session as a restart.
		replyError(c, f, CodeUnavailable, fmt.Sprintf("node %s runs an older Tau that can't stop an instance in a session; update it", ri.node))
		return
	}
	switch f.Type {
	case TypeAttach:
		co.attachRemote(c, f, ri, r)
	case TypeCommand:
		co.relayToNode(c, f, r, Frame{Type: TypeCommand, InstanceID: id, RequestID: f.RequestID, Command: f.Command}, "command not delivered")
	case TypeStopInstance:
		co.relayToNode(c, f, r, Frame{Type: TypeStopInstance, InstanceID: id, SessionID: f.SessionID, Restart: f.Restart, RequestID: f.RequestID}, "command not delivered")
	}
}

// attachRemote subscribes c to ri. This coordinator holds at most one
// subscription per instance on its node, shared by its attached clients.
func (co *coordinator) attachRemote(c *client, f Frame, ri *remoteInstance, r *instanceRoute) {
	id := f.InstanceID
	if ri.subscribed {
		c.subs[id] = struct{}{}
		inst := remoteSummary(c, ri)
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, InstanceID: id, SessionID: inst.SessionID, Instance: &inst})
		return
	}
	if rq := r.requests[ri.attachRoute]; rq != nil {
		if e := admit(c, f.ID); e != nil {
			send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: id, Error: e})
			return
		}
		rq.waiters = append(rq.waiters, nodeWaiter{client: c, id: f.ID, requestID: f.RequestID})
		c.pending[f.ID] = pendingRef{instanceID: id, routeID: ri.attachRoute, node: r.name}
		return
	}
	if routeID := co.relayToNode(c, f, r, Frame{Type: TypeAttach, InstanceID: id}, "attach not delivered"); routeID != "" {
		ri.attachRoute = routeID
	}
}

// abandonAttach answers c's requests waiting on the attach in flight for
// ri, so that the node's reply can't subscribe c after it detached.
func (co *coordinator) abandonAttach(c *client, ri *remoteInstance) {
	r := co.nodeRoutes[ri.node]
	if r == nil {
		return
	}
	routeID := ri.attachRoute
	rq := r.requests[routeID]
	if rq == nil {
		return
	}
	e := &Error{Code: CodeUnavailable, Message: "detached before the attach completed"}
	rq.waiters = slices.DeleteFunc(rq.waiters, func(w nodeWaiter) bool {
		if w.client != c {
			return false
		}
		if takeWaiter(routeID, w) {
			send(c.link, Frame{Type: TypeResponse, ID: w.id, RequestID: w.requestID, InstanceID: rq.instanceID, Error: e})
		}
		return true
	})
}

// attached answers the clients waiting on the attach that routeID sent.
func (co *coordinator) attached(r *instanceRoute, routeID string, rq *nodeRequest, f Frame) {
	id := rq.instanceID
	ri := co.remotes[id]
	if ri != nil && ri.node != r.name {
		ri = nil
	}
	if ri != nil && ri.attachRoute == routeID {
		ri.attachRoute = ""
	}
	if f.Error == nil && ri != nil {
		ri.subscribed = true
	}
	for _, w := range rq.waiters {
		if !takeWaiter(routeID, w) {
			continue
		}
		c := w.client
		switch {
		case f.Error != nil:
			send(c.link, Frame{Type: TypeResponse, ID: w.id, RequestID: w.requestID, InstanceID: id, Error: f.Error})
		case ri == nil:
			send(c.link, Frame{Type: TypeResponse, ID: w.id, RequestID: w.requestID, InstanceID: id, Error: &Error{Code: CodeNotFound, Message: "instance not found"}})
		default:
			c.subs[id] = struct{}{}
			inst := remoteSummary(c, ri)
			send(c.link, Frame{Type: TypeResponse, ID: w.id, InstanceID: id, SessionID: inst.SessionID, Instance: &inst})
		}
	}
	switch {
	case f.Error != nil:
	case ri == nil:
		co.detachOnNode(r, id)
	default:
		// Every waiter may have left before the reply.
		co.releaseRemote(id, ri)
	}
}

// releaseRemote gives up the subscription to ri on its node once no client
// is subscribed.
func (co *coordinator) releaseRemote(id string, ri *remoteInstance) {
	if !ri.subscribed {
		return
	}
	for _, c := range co.clients {
		if _, attached := c.subs[id]; attached {
			return
		}
	}
	ri.subscribed = false
	if r := co.nodeRoutes[ri.node]; r != nil {
		co.detachOnNode(r, id)
	}
}

// detachOnNode ends the subscription to instance id on r's node. Its reply
// is dropped.
func (co *coordinator) detachOnNode(r *instanceRoute, id string) {
	if len(r.requests) >= maxRouteRequests {
		r.link.fail(errNodeUnanswered)
		return
	}
	routeID := uuid.NewString()
	r.requests[routeID] = &nodeRequest{kind: TypeDetach, instanceID: id}
	send(r.link, Frame{Type: TypeDetach, ID: routeID, InstanceID: id})
}

// relayToNode admits c's request f and sends out to r's node under a fresh
// route ID, as forward does for a local worker. It returns the route ID, or
// "" when it already answered c.
func (co *coordinator) relayToNode(c *client, f Frame, r *instanceRoute, out Frame, failure string) string {
	if e := admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: f.InstanceID, Error: e})
		return ""
	}
	return co.sendToNode(c, f, r, out, failure, nil, nil)
}

// sendToNode sends out to r's node for c's admitted request f and records
// it as routed, replacing whatever pending entry f had. Every reply to f,
// including a refusal here, carries report and pull. It returns the route
// ID, or "" when it already answered c.
func (co *coordinator) sendToNode(c *client, f Frame, r *instanceRoute, out Frame, failure string, report *SyncReport, pull *SessionPull) string {
	refuse := func(code, msg string) string {
		delete(c.pending, f.ID)
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, InstanceID: f.InstanceID, Error: &Error{Code: code, Message: msg}, Sync: report, Pull: pull})
		return ""
	}
	if len(r.requests) >= maxRouteRequests {
		r.link.fail(errNodeUnanswered)
		return refuse(CodeUnavailable, fmt.Sprintf("node %s isn't answering requests", r.name))
	}
	out.ID = uuid.NewString()
	if err := r.link.Send(out); err != nil {
		code := CodeUnavailable
		if errors.Is(err, ErrFrameTooLarge) {
			code = CodeLimitExceeded
		}
		return refuse(code, failure)
	}
	rq := &nodeRequest{kind: out.Type, instanceID: f.InstanceID, waiters: []nodeWaiter{{client: c, id: f.ID, requestID: f.RequestID}}, sync: report, pull: pull}
	if isStartType(out.Type) {
		rq.launchID = out.RequestID
	}
	r.requests[out.ID] = rq
	c.pending[f.ID] = pendingRef{instanceID: f.InstanceID, routeID: out.ID, node: r.name}
	return out.ID
}

// nodeRouteFor returns the route to the node named name, or why c can't
// use it.
func (co *coordinator) nodeRouteFor(c *client, name string) (*instanceRoute, *Error) {
	if !c.instanceNodes || co.peers == nil {
		return nil, nodeNotFound()
	}
	if _, _, ok := co.peers.lookup(name); !ok {
		return nil, nodeNotFound()
	}
	r := co.nodeRoutes[name]
	if r == nil {
		return nil, nodeUnreachable(name)
	}
	return r, nil
}

// startOnNode serves c's start_instance for the node it names. Unless the
// start resumes a saved session, asks for no_sync, joins an instance
// already in the directory, or retries a start whose link was lost after
// the relay, it first pushes the project to the node. A retry of a start
// whose relay may have reached the node never pushes: the first start may
// still be launching there, which the node's listing doesn't show, and a
// retry may not ask for more than it; this holds for a copying start too.
// A start that pushes keeps its launch request ID in progress until the
// node answers it; the node reconciles any other retry under the same ID
// against its receipt.
// A retry of a lost start is refused once the node's endpoint changed since
// the start was relayed, since the start may have reached another machine.
// A start with session_node continues a copy of a saved session of another
// machine; see startCopyOnNode. One without it under the launch ID of such
// a start may only resume that copy; see continueCopyOnNode.
// A start_unsafe_instance goes the same way, and is relayed as one, to a
// node whose welcome offered unsafe_on_node.
func (co *coordinator) startOnNode(c *client, f Frame) {
	r, e := co.nodeRouteFor(c, f.Node)
	if e != nil {
		replyError(c, f, e.Code, e.Message)
		return
	}
	outside := f.Type == TypeStartUnsafeInstance
	fresh := f.SessionID == ""
	copies := f.SessionNode != ""
	switch {
	case outside && !r.nodeUnsafe:
		e = nodeUnsafeRefusal(f.Node)
	case !outside && (fresh || f.Trust != "" || copies) && !r.nodeStart:
		e = cannotStartNew(f.Node)
	default:
		e = co.nodeClockRefusal(f.Node)
	}
	if e != nil {
		replyError(c, f, e.Code, e.Message)
		return
	}
	syncs := (fresh || copies) && !f.NoSync
	target := f.CWD
	var peer Peer
	// A copy's directory is this machine's, as the session list's is.
	if syncs || copies {
		if syncs && co.projectSync == nil {
			replyError(c, f, CodeUnavailable, "project sync is unavailable here; start with no_sync to use the node's own copy")
			return
		}
		if filepath.Clean(f.CWD) != f.CWD {
			replyError(c, f, CodeInvalidFrame, "clean absolute project directory required")
			return
		}
		var configured bool
		peer, _, configured = co.peers.lookup(f.Node)
		if !configured {
			e = nodeNotFound()
			replyError(c, f, e.Code, e.Message)
			return
		}
		if co.nodeDir != nil {
			target = co.nodeDir(peer, f.CWD)
		}
	}
	if !filepath.IsAbs(target) || filepath.Clean(target) != target || len(target) > maxTextBytes {
		replyError(c, f, CodeInvalidFrame, boundedText(fmt.Sprintf("node %s has no clean absolute directory for this project", f.Node)))
		return
	}
	if _, ok := co.startingIDs[f.RequestID]; ok {
		reply := errorReply(f, CodeOutcomeUnknown, "launch intent already in progress; check the registry")
		// A retry of a copying start still under way learns its copy.
		if rec, recorded := co.copyRecordFor(f.RequestID); recorded && copies && rec.refusal(f, f.Node) == nil {
			pull := rec.pull
			reply.Pull = &pull
		}
		send(c.link, reply)
		return
	}
	// The record is kept, so every retry under the launch ID is refused.
	if lost, ok := co.lostStartFor(f.Node, f.RequestID); ok && !r.peer.sameLink(lost.peer) {
		e = nodeMovedAfterStart(f.Node)
		replyError(c, f, e.Code, e.Message)
		return
	}
	if copies {
		co.startCopyOnNode(c, f, r, peer, target)
		return
	}
	if rec, ok := co.copyRecordFor(f.RequestID); ok {
		co.continueCopyOnNode(c, f, r, rec)
		return
	}
	if !syncs || co.startLost(f.Node, f.RequestID) {
		co.relayToNode(c, f, r, nodeStartFrame(c, r, f, target), "start_instance not delivered")
		return
	}
	// Without the node's listing, a start that should join can't be told
	// from one that needs a push.
	if !r.listed {
		e = instancesNotListed(f.Node)
		replyError(c, f, e.Code, e.Message)
		return
	}
	if co.joinsNodeInstance(f.Node, target, f.RequestID) {
		co.relayToNode(c, f, r, nodeStartFrame(c, r, f, target), "start_instance not delivered")
		return
	}
	if e = admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
		return
	}
	co.startingIDs[f.RequestID] = struct{}{}
	c.pending[f.ID] = pendingRef{node: f.Node}
	req := SyncRequest{Peer: peer, Action: SyncPush, Directory: f.CWD}
	co.wg.Go(func() { co.syncAndStart(c, f, target, req, nil) })
}

// startCopyOnNode serves c's start on r's node, in the node's directory
// target, that continues a saved session of another machine: syncAndStart
// copies the session to the node, pushes the project unless the start asks
// for no_sync or joins an instance there, then resumes the copy. A retry of
// a start that made a copy resumes it without copying again, in the node's
// directory the copy was saved for, and pushes only while the first start
// can't have reached the node; see retryCopyOnNode. One of a start whose
// copy isn't recorded, but whose instance runs on the node, is refused,
// since its copy is unknown.
func (co *coordinator) startCopyOnNode(c *client, f Frame, r *instanceRoute, peer Peer, target string) {
	if rec, ok := co.copyRecordFor(f.RequestID); ok {
		co.retryCopyOnNode(c, f, r, peer, rec)
		return
	}
	// Without the node's listing, a retry of a start that already launched
	// there can't be told from a new start, which would copy again.
	if !r.listed {
		replyError(c, f, CodeOutcomeUnknown, boundedText(fmt.Sprintf("node %s's instances aren't listed yet, so whether this start already ran there is unknown; try again in a moment", f.Node)))
		return
	}
	if _, ok := co.nodeLaunch(f.Node, f.RequestID); ok {
		e := copyForgotten()
		replyError(c, f, e.Code, e.Message)
		return
	}
	plan, e := co.planCopy(c, f, &peer)
	if e != nil {
		replyError(c, f, e.Code, e.Message)
		return
	}
	if e = admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e})
		return
	}
	co.startingIDs[f.RequestID] = struct{}{}
	co.copies++
	c.pending[f.ID] = pendingRef{node: f.Node}
	req := SyncRequest{Peer: peer, Action: SyncPush, Directory: f.CWD}
	co.wg.Go(func() { co.syncAndStart(c, f, target, req, plan) })
}

// retryCopyOnNode serves c's retry f of the start that made rec, on r's
// node, configured as peer. A retry for another saved session, source,
// target or project directory than rec's is refused, as is one whose node
// has another endpoint than the copy went to. Otherwise the retry resumes
// rec's copy in the node's directory it was saved for: the instance that
// already carries the launch ID answers it, through the node, unless it
// now works in another session. Without one, the project is pushed first
// when no push followed the copy, f doesn't ask for no_sync, the start's
// relay wasn't lost, and no instance on the node works in the directory. A
// start whose relay was lost may still be launching on the node, which its
// listing doesn't show, so its retry may not ask for more than it did.
// Every reply carries rec's pull.
func (co *coordinator) retryCopyOnNode(c *client, f Frame, r *instanceRoute, peer Peer, rec copyRecord) {
	if e := rec.refusal(f, f.Node); e != nil {
		replyError(c, f, e.Code, e.Message)
		return
	}
	if co.endpointChanged(f.Node, rec.peer, r) {
		e := nodeMovedAfterStart(f.Node)
		replyError(c, f, e.Code, e.Message)
		return
	}
	pull := rec.pull
	inst, launched := co.nodeLaunch(f.Node, f.RequestID)
	if launched && leftCopy(inst, pull) {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: copyReplaced(), Pull: &pull})
		return
	}
	if launched || rec.pushed || f.NoSync || co.startLost(f.Node, f.RequestID) {
		co.resumeCopyOnNode(c, f, r, rec.target, &pull)
		return
	}
	if e := admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e, Pull: &pull})
		return
	}
	resume := f
	resume.SessionID, resume.SessionNode, resume.Pull = pull.Copy, "", &pull
	co.startingIDs[f.RequestID] = struct{}{}
	c.pending[f.ID] = pendingRef{node: f.Node}
	req := SyncRequest{Peer: peer, Action: SyncPush, Directory: f.CWD}
	co.wg.Go(func() { co.syncAndStart(c, resume, rec.target, req, nil) })
}

// continueCopyOnNode serves c's start f without session_node on r's node
// under the launch ID of the start that made rec. Only a resume of rec's
// copy on rec's node in rec's project directory, as a client sends after
// trust_required, may use the ID: it resumes the copy in the node's
// directory it was saved for, without a push, and every reply carries
// rec's pull. Any other start is refused, so that a retry of the copying
// start never finds another instance under the ID.
func (co *coordinator) continueCopyOnNode(c *client, f Frame, r *instanceRoute, rec copyRecord) {
	if !rec.resumes(f, f.Node) {
		e := launchIDReused()
		replyError(c, f, e.Code, e.Message)
		return
	}
	if co.endpointChanged(f.Node, rec.peer, r) {
		e := nodeMovedAfterStart(f.Node)
		replyError(c, f, e.Code, e.Message)
		return
	}
	pull := rec.pull
	if inst, launched := co.nodeLaunch(f.Node, f.RequestID); launched && leftCopy(inst, pull) {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: copyReplaced(), Pull: &pull})
		return
	}
	co.resumeCopyOnNode(c, f, r, rec.target, &pull)
}

// resumeCopyOnNode relays c's start f to r's node, in the node's directory
// target, as a resume of the copy pull made. Every reply carries pull.
func (co *coordinator) resumeCopyOnNode(c *client, f Frame, r *instanceRoute, target string, pull *SessionPull) {
	if e := admit(c, f.ID); e != nil {
		send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e, Pull: pull})
		return
	}
	out := nodeStartFrame(c, r, f, target)
	out.SessionID = pull.Copy
	co.sendToNode(c, f, r, out, "start_instance not delivered", nil, pull)
}

// nodeLaunch returns the instance of the node named node that carries the
// launch request ID, as the node last listed it.
func (co *coordinator) nodeLaunch(node, requestID string) (Instance, bool) {
	for _, ri := range co.remotes {
		if ri.node == node && ri.instance.LaunchRequestID == requestID {
			return ri.instance, true
		}
	}
	return Instance{}, false
}

// nodeStartFrame is the start relayed to r's node for c's start f in the
// node's directory target; it keeps f's type. When c can't answer
// trust_required and the node reads trust, the start declines trust, so
// the node never asks.
func nodeStartFrame(c *client, r *instanceRoute, f Frame, target string) Frame {
	trust := f.Trust
	if trust == "" && !c.answersTrust && (r.nodeStart || r.nodeUnsafe) {
		trust = TrustNo
	}
	return Frame{Type: f.Type, RequestID: f.RequestID, CWD: target, SessionID: f.SessionID, Name: f.Name, Trust: trust}
}

func nodeUnsafeRefusal(name string) *Error {
	return &Error{Code: CodeUnauthorized, Message: boundedText(fmt.Sprintf("node %s doesn't start instances outside the sandbox for this machine: its Tau is older, or it was reached with a key limited to node links", name))}
}

func cannotStartNew(name string) *Error {
	return &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf("node %s doesn't start new instances for other machines: its Tau is older than this one, or its daemon doesn't isolate instances", name))}
}

func instancesNotListed(name string) *Error {
	return &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf("node %s's instances aren't listed yet; try again in a moment", name))}
}

// nodeClockRefusal says why the node named name would refuse a launch
// request ID from this machine's clock, judged by the clocks at the node's
// last probe. It requires co.peers.
func (co *coordinator) nodeClockRefusal(name string) *Error {
	ahead, ok := co.peers.clockAhead(name)
	if !ok {
		return nil
	}
	var (
		by   time.Duration
		side string
	)
	switch {
	case ahead < -(launchClockSkew - 30*time.Second):
		by, side = -ahead, "behind"
	case ahead > launchReceiptTTL-time.Hour:
		by, side = ahead, "ahead of"
	default:
		return nil
	}
	return &Error{Code: CodeClockSkew, Message: boundedText(fmt.Sprintf(
		"node %s's clock is %s %s this machine's, so it would refuse the start; set the clock on %s", name, by.Round(time.Second), side, name))}
}

// joinsNodeInstance reports whether a start in dir on the node named node
// needs no sync: a live instance there already uses dir, a directory inside
// it, or one containing it, or carries the launch request ID.
func (co *coordinator) joinsNodeInstance(node, dir, requestID string) bool {
	for _, ri := range co.remotes {
		if ri.node != node {
			continue
		}
		inst := ri.instance
		if inst.LaunchRequestID == requestID {
			return true
		}
		if inst.LinkState == LinkExited || inst.CWD == "" {
			continue
		}
		if pathWithin(inst.CWD, dir) || pathWithin(dir, inst.CWD) {
			return true
		}
	}
	return false
}

// pathWithin reports whether path is dir or lies inside it. Both must be
// absolute; they are compared cleaned.
func pathWithin(path, dir string) bool {
	if !filepath.IsAbs(path) || !filepath.IsAbs(dir) {
		return false
	}
	path, dir = filepath.Clean(path), filepath.Clean(dir)
	if path == dir {
		return true
	}
	prefix := dir
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(path, prefix)
}

// syncAndStart pushes c's project to the node under the project gate, as a
// remote command's sync does, then relays the start f. The start keeps its
// gate entry and its launch request ID in progress until the node answers
// it or the link is lost, so a start waiting behind it in the directory
// can join the instance it starts. A start that joins an instance by the
// time it gets through the gate is relayed without a push, and one whose
// node has no route then, or another endpoint than when the start arrived,
// is refused without one. A start that pushed is relayed only to the
// endpoint the push went to.
//
// A start with plan, which holds a copy slot, takes the gate entry whatever
// it then finds there, copies the session to the node, and only then checks
// for an instance to join and pushes, unless it asked for no_sync. It
// resumes the copy, and every reply after the copy carries it. The copy
// runs on when c leaves. A start without plan whose f.Pull is set resumes
// that copy the same way. The copy is recorded once made, and so is a push
// that follows it, so that a retry resumes the copy without copying again
// whatever happens to the start. A copy is only resumed over the endpoint
// req.Peer names, the one the copy went to.
func (co *coordinator) syncAndStart(c *client, f Frame, target string, req SyncRequest, plan *sessionCopyPlan) {
	key := gateKey(f.Node, f.CWD)
	nothing := "nothing was synced or started"
	if plan != nil {
		nothing = "nothing was copied, synced or started"
	}
	var (
		refused *Error
		joined  bool
	)
	waitErr := co.awaitGate(c.ctx, func() bool {
		if s := co.gate.state(key); s.syncing || s.commands > 0 {
			return false
		}
		switch r := co.nodeRoutes[f.Node]; {
		case co.endpointChanged(f.Node, req.Peer, r):
			refused = nodeReconfigured(f.Node, nothing)
		case r == nil:
			refused = nodeUnreachable(f.Node)
		case plan != nil:
			co.gate.startSync(key)
		case !r.listed:
			refused = instancesNotListed(f.Node)
		case co.joinsNodeInstance(f.Node, target, f.RequestID):
			joined = true
		case co.gate.syncs >= maxSyncs:
			refused = syncLimitError()
		default:
			co.gate.startSync(key)
		}
		return true
	})
	entered := waitErr == nil && refused == nil && !joined
	var (
		report *SyncReport
		pull   = f.Pull
		e      = refused
		pushes = entered && plan == nil
	)
	if entered && plan != nil {
		copyCtx, stop := co.copyContext(c)
		pull, e = co.copySession(copyCtx, f, plan)
		stop()
		pushes, e = co.afterCopy(c, f, target, req, pull, e)
	}
	if pushes {
		syncCtx, stop := context.WithTimeoutCause(c.ctx, co.syncTimeout, errSyncTimeout)
		report, e = co.callSync(syncCtx, req)
		stop()
	}

	co.mu.Lock()
	defer co.mu.Unlock()
	if plan != nil && !entered {
		co.copies--
	}
	if pushes && e == nil && pull != nil {
		co.copyPushed(f.Node, f.RequestID)
	}
	release := func() {
		if entered {
			co.gate.endSync(key)
		}
		delete(co.startingIDs, f.RequestID)
	}
	// dropClient clears pending, so a client that left gets no reply and
	// nothing is started for it.
	if _, waiting := c.pending[f.ID]; !waiting {
		release()
		return
	}
	if waitErr != nil {
		e = &Error{Code: CodeUnavailable, Message: "coordinator is shutting down"}
	}
	if e == nil {
		r, lost := co.nodeRouteFor(c, f.Node)
		switch {
		case (entered || pull != nil) && co.endpointChanged(f.Node, req.Peer, r):
			e = nodeReconfigured(f.Node, "nothing was started")
		case lost != nil && pushes:
			e = &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf("node %s became unreachable after the sync; nothing was started", f.Node))}
		case lost != nil && pull != nil:
			e = copyUnsent(f.Node)
		case lost != nil:
			e = lost
		case f.Type == TypeStartUnsafeInstance && !r.nodeUnsafe:
			e = nodeUnsafeRefusal(f.Node)
		case f.Type != TypeStartUnsafeInstance && !r.nodeStart:
			e = cannotStartNew(f.Node)
		default:
			out := nodeStartFrame(c, r, f, target)
			if pull != nil {
				out.SessionID = pull.Copy
			}
			routeID := co.sendToNode(c, f, r, out, "start_instance not delivered", report, pull)
			if routeID != "" && entered {
				r.requests[routeID].gateKey = key
				return
			}
			release()
			return
		}
	}
	release()
	delete(c.pending, f.ID)
	send(c.link, Frame{Type: TypeResponse, ID: f.ID, RequestID: f.RequestID, Error: e, Sync: report, Pull: pull})
}

// copyUnsent refuses a start whose node had no route once its copy was
// made.
func copyUnsent(name string) *Error {
	return &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf("node %s became unreachable after the copy; nothing was started", name))}
}

// afterCopy gives up the copy slot of c's start f, whose copy ended with
// pull or e, records the copy it made, and decides whether the start
// pushes: unless it asked for no_sync or an instance on the node already
// works in target. A push takes a sync slot besides the start's gate entry,
// so it is refused when the other syncs fill maxSyncs. A start whose node
// has no route now, or another endpoint than the copy began with, is
// refused.
func (co *coordinator) afterCopy(c *client, f Frame, target string, req SyncRequest, pull *SessionPull, e *Error) (bool, *Error) {
	co.mu.Lock()
	defer co.mu.Unlock()
	co.copies--
	if pull != nil {
		co.rememberCopy(copyRecord{launchID: f.RequestID, node: f.Node, cwd: f.CWD, target: target, pull: *pull, peer: req.Peer})
	}
	if _, waiting := c.pending[f.ID]; !waiting || e != nil {
		return false, e
	}
	r := co.nodeRoutes[f.Node]
	switch {
	case co.endpointChanged(f.Node, req.Peer, r):
		return false, &Error{Code: CodeUnavailable, Message: boundedText(fmt.Sprintf("node %s was reconfigured during the copy; nothing was synced or started", f.Node))}
	case r == nil:
		return false, copyUnsent(f.Node)
	case f.NoSync:
		return false, nil
	case !r.listed:
		return false, instancesNotListed(f.Node)
	case co.joinsNodeInstance(f.Node, target, f.RequestID):
		return false, nil
	// The start's own gate entry is one of the syncs counted.
	case co.gate.syncs > maxSyncs:
		return false, syncLimitError()
	}
	return true, nil
}

// started answers the start_instance that routeID sent, adding the
// instance unless the node's update already did. An instance this
// coordinator can't track is refused: a client attaching by its ID could
// reach a different worker. A resume of a copy that the node answers with
// an instance in another session is refused with copyReplaced: this
// coordinator's view of the instance was stale, and the copy didn't run.
// The start's gate entry is released only once the instance is added, so
// the next start in the directory joins it.
func (co *coordinator) started(r *instanceRoute, routeID string, rq *nodeRequest, f Frame) {
	var ri *remoteInstance
	reply := Frame{InstanceID: f.InstanceID, SessionID: f.SessionID, Error: f.Error, Sync: rq.sync, Pull: rq.pull}
	if f.Error == nil && f.Instance != nil {
		ri = co.remotes[f.Instance.ID]
		switch {
		case ri == nil:
			ri = co.learnRemote(r, *f.Instance, nil)
		case ri.node != r.name:
			ri = nil
		}
		if ri == nil {
			reply = Frame{Error: &Error{Code: CodeUnavailable, Message: fmt.Sprintf("node %s started the instance, but this coordinator can't track it", r.name)}, Sync: rq.sync, Pull: rq.pull}
		}
	}
	if f.Error == nil && rq.pull != nil {
		session := f.SessionID
		if f.Instance != nil {
			session = f.Instance.SessionID
		}
		if session != "" && session != rq.pull.Copy {
			reply = Frame{Error: copyReplaced(), Sync: rq.sync, Pull: rq.pull}
			ri = nil
		}
	}
	for _, w := range rq.waiters {
		if !takeWaiter(routeID, w) {
			continue
		}
		out := reply
		out.Type, out.ID, out.RequestID = TypeResponse, w.id, w.requestID
		if ri != nil {
			inst := remoteSummary(w.client, ri)
			out.Instance = &inst
		}
		send(w.client.link, out)
	}
	// The node may answer a retry inconclusively; the next retry is then
	// still relayed without a push. The node's own answer decides: one that
	// shows another session under the launch ID is conclusive, though the
	// copyReplaced reply made from it isn't.
	if f.Error == nil || (f.Error.Code != CodeOutcomeUnknown && f.Error.Code != CodeBusy) {
		co.forgetLostStart(r.name, rq.launchID)
	}
	co.releaseStart(rq)
}

// listSessionsOnNode relays c's list_sessions to the node it names.
func (co *coordinator) listSessionsOnNode(c *client, f Frame) {
	co.mu.Lock()
	defer co.mu.Unlock()
	r, e := co.nodeRouteFor(c, f.Node)
	if e != nil {
		replyError(c, f, e.Code, e.Message)
		return
	}
	co.relayToNode(c, f, r, Frame{Type: TypeListSessions, CWD: f.CWD}, "list_sessions not delivered")
}

// leaveRemotes forgets c's requests and subscriptions on other nodes when it
// disconnects. A routed request stays recorded so that its reply is dropped.
func (co *coordinator) leaveRemotes(c *client) {
	for id, ref := range c.pending {
		if ref.gather != nil {
			co.endGather(ref.gather)
			continue
		}
		if ref.node == "" {
			continue
		}
		r := co.nodeRoutes[ref.node]
		if r == nil {
			continue
		}
		if rq := r.requests[ref.routeID]; rq != nil {
			rq.waiters = slices.DeleteFunc(rq.waiters, func(w nodeWaiter) bool { return w.client == c && w.id == id })
		}
	}
	for id := range c.subs {
		if ri := co.remotes[id]; ri != nil {
			delete(c.subs, id)
			co.releaseRemote(id, ri)
		}
	}
}
