package coord

import (
	"errors"
	"fmt"
	"slices"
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

// peerHelloOperations are the opt-ins a link to a node sends, so the node's
// summaries carry everything a local client may ask for.
var peerHelloOperations = []string{OperationInstancePrompts, OperationInstanceNames, OperationInstanceBuild, OperationInstanceRename}

// instanceRoute is a node's long-lived link while it carries instance
// traffic. name, link, generation and done never change; the other fields
// are guarded by co.mu.
type instanceRoute struct {
	name string
	link *Link
	// generation is the node coordinator's generation from its welcome.
	generation string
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

func newInstanceRoute(name string, link *Link, generation string) *instanceRoute {
	return &instanceRoute{
		name: name, link: link, generation: generation, done: make(chan struct{}),
		requests: make(map[string]*nodeRequest), ignored: make(map[string]struct{}),
	}
}

// nodeRequest is a request routed to a node. Its reply answers each waiter;
// a detach has none, so its reply is dropped.
type nodeRequest struct {
	kind       string
	instanceID string
	waiters    []nodeWaiter
}

// nodeWaiter is a client's request that a node's reply answers.
type nodeWaiter struct {
	client *client
	// id is the client's frame ID and requestID its request_id.
	id        string
	requestID string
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

func nodeNotFound() *Error {
	return &Error{Code: CodeNotFound, Message: "node not found"}
}

func nodeLinkLost(name string) *Error {
	return &Error{Code: CodeNodeLinkLost, Message: fmt.Sprintf("link to node %s was lost; the instance may still be running", name)}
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
			if takeWaiter(routeID, w) {
				send(w.client.link, Frame{Type: TypeResponse, ID: w.id, RequestID: w.requestID, InstanceID: rq.instanceID, Error: e})
			}
		}
	}
	clear(r.requests)
	return true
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
	case TypeStartInstance:
		co.started(r, f.ID, rq, f)
	case TypeListSessions:
		for _, w := range rq.waiters {
			if !takeWaiter(f.ID, w) {
				continue
			}
			if f.Error != nil {
				send(w.client.link, Frame{Type: TypeResponse, ID: w.id, Error: f.Error})
				continue
			}
			send(w.client.link, sessionsReply(w.id, BoundSessions(f.Sessions)))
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
		logf("node %.64q refused to list its instances: %v", r.name, f.Error)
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
	case ri.instance.Unsafe:
		replyError(c, f, CodeUnauthorized, fmt.Sprintf("instance runs outside the sandbox on %s; control it from that machine", ri.node))
		return
	}
	switch f.Type {
	case TypeAttach:
		co.attachRemote(c, f, ri, r)
	case TypeCommand:
		co.relayToNode(c, f, r, Frame{Type: TypeCommand, InstanceID: id, RequestID: f.RequestID, Command: f.Command}, "command not delivered")
	case TypeStopInstance:
		co.relayToNode(c, f, r, Frame{Type: TypeStopInstance, InstanceID: id, SessionID: f.SessionID, RequestID: f.RequestID}, "command not delivered")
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
	if len(r.requests) >= maxRouteRequests {
		r.link.fail(errNodeUnanswered)
		replyError(c, f, CodeUnavailable, fmt.Sprintf("node %s isn't answering requests", r.name))
		return ""
	}
	out.ID = uuid.NewString()
	if err := r.link.Send(out); err != nil {
		code := CodeUnavailable
		if errors.Is(err, ErrFrameTooLarge) {
			code = CodeLimitExceeded
		}
		replyError(c, f, code, failure)
		return ""
	}
	r.requests[out.ID] = &nodeRequest{kind: out.Type, instanceID: f.InstanceID, waiters: []nodeWaiter{{client: c, id: f.ID, requestID: f.RequestID}}}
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

// startOnNode relays c's start_instance to the node it names. The node
// reconciles a retry under the same launch request ID, so nothing about the
// launch is recorded here.
func (co *coordinator) startOnNode(c *client, f Frame) {
	switch {
	case f.Type == TypeStartUnsafeInstance:
		replyError(c, f, CodeUnauthorized, "an instance outside the sandbox can't be started on another node")
		return
	case f.SessionID == "":
		replyError(c, f, CodeInvalidFrame, "only a saved session can be started on another node")
		return
	}
	r, e := co.nodeRouteFor(c, f.Node)
	if e != nil {
		replyError(c, f, e.Code, e.Message)
		return
	}
	out := Frame{Type: TypeStartInstance, RequestID: f.RequestID, CWD: f.CWD, SessionID: f.SessionID, Name: f.Name}
	co.relayToNode(c, f, r, out, "start_instance not delivered")
}

// started answers the start_instance that routeID sent, adding the
// instance unless the node's update already did. An instance this
// coordinator can't track is refused: a client attaching by its ID could
// reach a different worker.
func (co *coordinator) started(r *instanceRoute, routeID string, rq *nodeRequest, f Frame) {
	var ri *remoteInstance
	reply := Frame{InstanceID: f.InstanceID, SessionID: f.SessionID, Error: f.Error}
	if f.Error == nil && f.Instance != nil {
		ri = co.remotes[f.Instance.ID]
		switch {
		case ri == nil:
			ri = co.learnRemote(r, *f.Instance, nil)
		case ri.node != r.name:
			ri = nil
		}
		if ri == nil {
			reply = Frame{Error: &Error{Code: CodeUnavailable, Message: fmt.Sprintf("node %s started the instance, but this coordinator can't track it", r.name)}}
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
