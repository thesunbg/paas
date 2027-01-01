package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/store"
)

func (s *Server) onHeartbeat(m *nats.Msg) {
	// Legacy subject: sender named and authenticated by payload.
	// Legacy: remove when no node has nkey IS NULL (plan 261017-cluster-trust).
	var hb proto.Heartbeat
	if err := json.Unmarshal(m.Data, &hb); err != nil || !s.validToken(hb.Token) || hb.NodeID == "" {
		return
	}
	s.handleHeartbeat(m, &hb)
}

// onNodeHeartbeat serves paas.node.<id>.heartbeat: the id comes from the subject, never the payload.
func (s *Server) onNodeHeartbeat(m *nats.Msg) {
	id := proto.NodeIDFromSubject(m.Subject)
	if id == "" {
		return
	}
	s.beats.push(id, m, s.nodeHeartbeat)
}

// beatInterval is the least time between two heartbeats of one node (they send one every few seconds).
const beatInterval = time.Second

// beatQueue handles the heartbeats of each node apart from those of the others, so a
// slow or noisy node delays only itself. Of the waiting ones only the latest is kept.
type beatQueue struct {
	mu    sync.Mutex
	nodes map[string]*nats.Msg // node -> waiting heartbeat; present while a worker runs
}

func (q *beatQueue) push(id string, m *nats.Msg, handle func(string, *nats.Msg)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.nodes == nil {
		q.nodes = map[string]*nats.Msg{}
	}
	if _, busy := q.nodes[id]; busy {
		q.nodes[id] = m
		return
	}
	q.nodes[id] = nil
	go func() {
		for {
			start := time.Now()
			handle(id, m)
			time.Sleep(beatInterval - time.Since(start))
			q.mu.Lock()
			if m = q.nodes[id]; m == nil {
				delete(q.nodes, id)
				q.mu.Unlock()
				return
			}
			q.nodes[id] = nil
			q.mu.Unlock()
		}
	}()
}

func (s *Server) nodeHeartbeat(id string, m *nats.Msg) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("panic in a heartbeat", "node", id, "panic", p)
		}
	}()
	var hb proto.Heartbeat
	if json.Unmarshal(m.Data, &hb) != nil {
		return
	}
	hb.NodeID = id
	s.handleHeartbeat(m, &hb)
}

// handleHeartbeat records a node's heartbeat and answers it (HeartbeatAck) once it is committed:
// the ack renews the agent's lease on its HA postgres, so it must never be sent for a
// heartbeat that was not recorded (last_seen_at is what the failover decision looks at).
func (s *Server) handleHeartbeat(m *nats.Msg, hb *proto.Heartbeat) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.store.NodeHeartbeat(ctx, hb.NodeID, hb.Usage); err != nil {
		return
	}
	ack := proto.HeartbeatAck{}
	acked := false
	reply := func() {
		if !acked && m.Reply != "" { // agents before the lease did not wait for an answer
			_ = respondJSON(m, ack)
		}
		acked = true
	}
	defer reply()
	known, err := s.store.InstancesForNode(ctx, hb.NodeID)
	if err != nil {
		return
	}
	byContainer := map[string]*store.Instance{}
	for i := range known {
		byContainer[known[i].ContainerID] = &known[i]
	}
	for _, c := range hb.Containers {
		if in := byContainer[c.ContainerID]; c.Fenced && in != nil {
			if pending, err := s.store.FailoverPending(ctx, in.ServiceID); err == nil && !pending {
				ack.Unfence = append(ack.Unfence, c.ContainerID)
			}
		}
	}
	reply()
	if hb.Jobs != nil {
		if _, err := s.store.FailLostJobs(ctx, hb.NodeID, hb.Jobs); err != nil {
			slog.Warn("fail lost jobs", "node", hb.NodeID, "err", err)
		}
		s.stopUnknownJobs(ctx, hb.NodeID, hb.JobContainers)
	}
	reported := map[string]bool{}
	changed := false
	for _, c := range hb.Containers {
		reported[c.ContainerID] = true
		in := byContainer[c.ContainerID]
		if in == nil {
			// Not ours any more (e.g. deleted while the node was offline): clean it up.
			go func(id string) {
				_ = s.requestAgent(context.Background(), hb.NodeID, proto.CmdStop, proto.StopRequest{ContainerID: id, GraceSec: 5}, &proto.GenericReply{}, time.Minute)
			}(c.ContainerID)
			continue
		}
		if c.Evicted && in.Status != model.InstStopping {
			go s.onEvicted(hb.NodeID, *in)
			continue
		}
		wasRunning := in.Status == model.InstRunning
		_ = s.store.ApplyContainerStatus(ctx, hb.NodeID, c)
		if in.Status == model.InstStarting && time.Since(in.CreatedAt) > startingLostAfter {
			// The start request that would settle it was cut short (agent or control plane
			// restarted mid-start), so no reply will ever come. Settle it from what the node
			// sees: running stays, anything else fails and the reconciler replaces it.
			st := model.InstFailed
			if c.Running {
				st = model.InstRunning
			}
			slog.Warn("settling an instance stuck in starting", "container", in.ContainerID, "status", st)
			_ = s.store.SetInstanceStatus(ctx, in.ID, st)
			changed = true
		}
		if c.ImageDigest != "" && c.ImageDigest != in.ImageDigest {
			s.pinFirstDigest(ctx, in, c.ImageDigest)
		}
		if (in.Status == model.InstRunning || in.Status == model.InstFailed || in.Status == model.InstLost) && wasRunning != c.Running {
			changed = true
		}
		if c.IP != "" && c.IP != in.IP { // e.g. the host rebooted: same container, new address
			changed = true
		}
	}
	for _, in := range known {
		if reported[in.ContainerID] {
			continue
		}
		// A running instance the node stopped reporting is gone, and so is a starting one it has
		// not reported for longer than any image pull plus health check.
		if in.Status == model.InstRunning && time.Since(in.UpdatedAt) > 30*time.Second ||
			in.Status == model.InstStarting && time.Since(in.UpdatedAt) > startingLostAfter {
			_ = s.store.SetInstanceStatus(ctx, in.ID, model.InstLost)
			changed = true
		}
	}
	if changed {
		s.publishAll(ctx)
	}
}

// startingLostAfter is how long an instance may stay "starting" without its node reporting it.
const startingLostAfter = 20 * time.Minute

// onEvicted handles an instance the agent stopped under memory pressure.
func (s *Server) onEvicted(nodeID string, in store.Instance) {
	ctx := context.Background()
	slog.Warn("instance evicted under memory pressure", "container", in.ContainerID, "node", nodeID)
	if svc, err := s.store.ServiceByID(ctx, in.ServiceID); err == nil {
		s.notify(ctx, s.teamOfService(ctx, svc), "instance.evicted", fmt.Sprintf("%s was stopped to relieve memory pressure on its node", svc.Slug), nil)
	}
	s.evictMu.Lock()
	s.evictedOn[in.ServiceID+"/"+nodeID] = time.Now()
	s.evictMu.Unlock()
	s.stopInstance(ctx, &in, 1)
	svc, err := s.store.ServiceByID(ctx, in.ServiceID)
	if err == nil && (svc.Spec.Sleep.Enabled || svc.Spec.QoS == model.QoSBestEffort) && len(s.instancesOf(ctx, svc.ID)) == 0 {
		// Sleep-capable services wake up on the next request instead of being rescheduled.
		_ = s.store.SetServiceStatus(ctx, svc.ID, model.StatusSleeping)
	}
	s.publishAll(ctx)
}

func (s *Server) excludedNodes(serviceID string) map[string]bool {
	s.evictMu.Lock()
	defer s.evictMu.Unlock()
	out := map[string]bool{}
	for k, t := range s.evictedOn {
		if strings.HasPrefix(k, "failing/") {
			continue
		}
		if time.Since(t) > 5*time.Minute {
			delete(s.evictedOn, k)
			continue
		}
		if svc, node, ok := strings.Cut(k, "/"); ok && svc == serviceID {
			out[node] = true
		}
	}
	return out
}

func (s *Server) reconcileLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.reconcileOnce(ctx)
	}
}

func (s *Server) reconcileOnce(ctx context.Context) {
	if ids, err := s.store.MarkStaleNodesOffline(ctx, 20*time.Second); err == nil && len(ids) > 0 {
		for _, id := range ids {
			slog.Warn("node offline", "id", id)
			if n, err := s.store.NodeByID(ctx, id); err == nil {
				msg := fmt.Sprintf("Node %s (%s) stopped responding; rescheduling its stateless workloads", n.Name, n.Address)
				if stuck := s.stuckOnNode(ctx, id); len(stuck) > 0 {
					// Never moved automatically: a restore from backup loses what was written after it.
					msg += fmt.Sprintf(". %d service(s) or database(s) keep their data on it and wait for it to come back; if it does not, recover them on another node from their latest backups (Nodes page, POST /api/v1/nodes/%s/recover)", len(stuck), id)
				}
				s.notifyAdmins(ctx, "node.offline", msg, map[string]any{"node": id})
			}
			_, _ = s.store.Q(ctx).Exec(ctx, `UPDATE instances SET status='lost' WHERE node_id=$1 AND status IN ('running','starting')`, id)
		}
		s.publishAll(ctx)
	}
	services, err := s.store.AllServices(ctx)
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, svc := range services {
		if svc.Status != model.StatusRunning || svc.CurrentDeploymentID == nil {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer func() { <-sem; wg.Done() }()
			s.reconcileService(ctx, id)
		}(svc.ID)
	}
	wg.Wait()
	s.sleepIdle(ctx, services)
}

// reconcileService converges a running service to its desired replica count.
// Busy services are skipped; the next reconcile tick converges them.
func (s *Server) reconcileService(ctx context.Context, serviceID string) {
	unlock, ok := s.tryLock(serviceID)
	if !ok {
		return
	}
	defer unlock()
	s.reconcileLocked(ctx, serviceID)
}

// reconcileLocked is the body of reconcileService; the caller holds the service lock.
func (s *Server) reconcileLocked(ctx context.Context, serviceID string) {
	svc, err := s.store.ServiceByID(ctx, serviceID)
	if err != nil || svc.Status != model.StatusRunning || svc.CurrentDeploymentID == nil {
		return
	}
	if svc.Type == model.TypeCron {
		return
	}
	d, err := s.store.DeploymentByID(ctx, *svc.CurrentDeploymentID)
	if err != nil || d.StaticPath != "" {
		return
	}
	proj, err := s.store.ProjectByID(ctx, svc.ProjectID)
	if err != nil {
		return
	}
	desired := svc.Spec.Replicas
	if desired <= 0 {
		desired = 1
	}
	var healthy []store.Instance
	changed := false
	for _, in := range s.instancesOf(ctx, svc.ID) {
		current := in.DeploymentID != nil && *in.DeploymentID == d.ID
		switch {
		case in.Status == model.InstLost:
			if node, err := s.store.NodeByID(ctx, in.NodeID); err != nil || node.Status != "online" {
				if current && node != nil && (len(svc.Spec.Volumes) > 0 || svc.NodeID != nil) {
					// Its data lives on that node: keep the row. When the node reports the container
					// again it is running again (ApplyContainerStatus); replacing it would start an
					// empty server elsewhere, and the scheduler can only place a pinned service on that node.
					healthy = append(healthy, in)
					continue
				}
				_ = s.store.DeleteInstance(ctx, in.ID)
			} else {
				s.stopInstance(ctx, &in, 2)
			}
			changed = true
		case !current && in.Status == model.InstRunning:
			// Leftover from an interrupted rollout.
			s.stopInstance(ctx, &in, 10)
			changed = true
		case current && in.Status == model.InstFailed && s.failingFor(in.ID) > 90*time.Second:
			// Crash-looping for too long: replace it (possibly on another node).
			slog.Warn("replacing crash-looping instance", "container", in.ContainerID, "restarts", in.Restarts)
			s.notify(ctx, proj.TeamID, "instance.crashloop", fmt.Sprintf("%s/%s keeps crashing (%d restarts); replacing instance %s", proj.Slug, svc.Slug, in.Restarts, in.ContainerID), nil)
			s.stopInstance(ctx, &in, 2)
			s.clearFailing(in.ID)
			changed = true
		case current && (in.Status == model.InstRunning || in.Status == model.InstFailed || in.Status == model.InstStarting):
			if in.Status != model.InstFailed {
				s.clearFailing(in.ID)
			}
			healthy = append(healthy, in)
		}
	}
	for len(healthy) > desired {
		last := healthy[len(healthy)-1]
		s.stopInstance(ctx, &last, 10)
		healthy = healthy[:len(healthy)-1]
		changed = true
	}
	for i := len(healthy); i < desired; i++ {
		in, err := s.startInstance(ctx, svc, proj, d, "", s.excludedNodes(svc.ID))
		if err != nil {
			slog.Warn("reconcile: cannot start instance", "service", svc.Slug, "err", err)
			break
		}
		healthy = append(healthy, *in)
		changed = true
	}
	if changed {
		s.publishAll(ctx)
	}
}

func (s *Server) onProxyStats(m *nats.Msg) {
	var st proto.ProxyStats
	if err := json.Unmarshal(m.Data, &st); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ids := make([]string, 0, len(st.Hits))
	for id := range st.Hits {
		ids = append(ids, id)
	}
	known, err := s.store.KnownServices(ctx, ids)
	if err != nil {
		slog.Warn("proxy stats", "err", err)
		return
	}
	now := time.Now().Unix()
	for id, h := range st.Hits {
		if !known[id] {
			continue
		}
		h.LastRequest = min(h.LastRequest, now)
		s.traffic.add(id, h.Requests, h.Errors5xx)
		if h.LastRequest > 0 {
			_ = s.store.TouchServiceRequest(ctx, id, time.Unix(h.LastRequest, 0))
		}
	}
}

// sleepIdle stops services that opted into sleep mode and had no traffic for a while.
func (s *Server) sleepIdle(ctx context.Context, services []store.Service) {
	for _, svc := range services {
		if svc.Status != model.StatusRunning || !svc.Spec.Sleep.Enabled || svc.Type != model.TypeWeb || svc.CurrentDeploymentID == nil {
			continue
		}
		last := svc.UpdatedAt
		if svc.LastRequestAt != nil && svc.LastRequestAt.After(last) {
			last = *svc.LastRequestAt
		}
		if time.Since(last) < time.Duration(svc.Spec.Sleep.IdleMinutes)*time.Minute {
			continue
		}
		unlock, ok := s.tryLock(svc.ID)
		if !ok {
			continue
		}
		go s.putToSleep(ctx, svc.ID, unlock)
	}
}

// putToSleep runs with the service lock already held and releases it when done.
func (s *Server) putToSleep(ctx context.Context, serviceID string, unlock func()) {
	defer unlock()
	svc, err := s.store.ServiceByID(ctx, serviceID)
	if err != nil || svc.Status != model.StatusRunning {
		return
	}
	slog.Info("service idle, going to sleep", "service", svc.Slug)
	_ = s.store.SetServiceStatus(ctx, svc.ID, model.StatusSleeping)
	s.publishRoutes(ctx) // new requests are now held by the proxy and trigger a wake-up
	for _, in := range s.instancesOf(ctx, svc.ID) {
		s.stopInstance(ctx, &in, 5)
	}
	s.publishDNS(ctx)
}

// wakeGroup coalesces concurrent wake-up requests for the same service.
type wakeGroup struct {
	mu    sync.Mutex
	calls map[string]*wakeCall
}

type wakeCall struct {
	done chan struct{}
	rep  proto.WakeReply
}

func newWakeGroup() *wakeGroup { return &wakeGroup{calls: map[string]*wakeCall{}} }

func (s *Server) onWake(ctx context.Context, req *proto.WakeRequest) *proto.WakeReply {
	s.wake.mu.Lock()
	if c, ok := s.wake.calls[req.ServiceID]; ok {
		s.wake.mu.Unlock()
		<-c.done
		return &c.rep
	}
	c := &wakeCall{done: make(chan struct{})}
	s.wake.calls[req.ServiceID] = c
	s.wake.mu.Unlock()

	c.rep = s.wakeService(ctx, req.ServiceID)
	close(c.done)
	s.wake.mu.Lock()
	delete(s.wake.calls, req.ServiceID)
	s.wake.mu.Unlock()
	return &c.rep
}

func (s *Server) wakeService(ctx context.Context, serviceID string) proto.WakeReply {
	start := time.Now()
	svc, err := s.store.ServiceByID(ctx, serviceID)
	if err != nil {
		return proto.WakeReply{Error: "service not found"}
	}
	if svc.Status == model.StatusSleeping {
		_ = s.store.TouchServiceRequest(ctx, svc.ID, time.Now())
		if err := s.store.SetServiceStatus(ctx, svc.ID, model.StatusRunning); err != nil {
			return proto.WakeReply{Error: err.Error()}
		}
	}
	// Wake is a request being waited on, so wait for the lock rather than skip;
	// builds do not hold it, so the wait is short.
	unlock := s.lock(svc.ID)
	s.reconcileLocked(ctx, svc.ID)
	unlock()
	var ups []string
	for _, in := range s.instancesOf(ctx, svc.ID) {
		if in.Status == model.InstRunning && in.IP != "" && in.Port > 0 {
			ups = append(ups, fmt.Sprintf("%s:%d", in.IP, in.Port))
		}
	}
	if len(ups) == 0 {
		return proto.WakeReply{Error: "service could not be started"}
	}
	slog.Info("service woke up", "service", svc.Slug, "took", time.Since(start).Round(time.Millisecond))
	return proto.WakeReply{Upstreams: ups}
}

// maintenanceLoop runs periodic housekeeping: image GC, backups, session cleanup.
func (s *Server) maintenanceLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		tick++
		s.runScheduledBackups(ctx)
		s.stateBackupTick(ctx)
		if tick%10 == 2 {
			s.backupWatchTick(ctx)
		}
		if tick%5 == 0 {
			go s.domainTick(ctx)
		}
		s.volumeBackupTick(ctx)
		if tick%3 == 0 {
			s.staticFailoverTick(ctx)
		}
		s.volumeGCTick(ctx)
		go s.pitrTick(ctx)
		if tick%30 == 1 {
			s.store.PurgeExpiredSessions(ctx)
			s.imageGC(ctx)
			s.eolTick(ctx, time.Now())
		}
	}
}

func (s *Server) imageGC(ctx context.Context) {
	keep, err := s.store.RetainedImages(ctx, s.cfg.ImageRetention)
	if err != nil {
		return
	}
	nodes, err := s.store.Nodes(ctx)
	if err != nil {
		return
	}
	for _, n := range nodes {
		if n.Status != "online" {
			continue
		}
		var rep proto.GenericReply
		if err := s.requestAgent(ctx, n.ID, proto.CmdImageGC, proto.ImageGCRequest{Prefix: localRegistry + "/", Keep: keep, Pinned: true}, &rep, 2*time.Minute); err != nil {
			slog.Warn("image gc", "node", n.Name, "err", err)
		}
	}
}

var errNoInstance = errors.New("service has no running instance")

// firstInstance returns a running instance of a service (for exec, logs, DB commands).
func (s *Server) firstInstance(ctx context.Context, serviceID string) (*store.Instance, error) {
	for _, in := range s.instancesOf(ctx, serviceID) {
		if in.Status == model.InstRunning {
			return &in, nil
		}
	}
	return nil, errNoInstance
}

// failingFor tracks how long an instance has been reported as failed.
func (s *Server) failingFor(instanceID string) time.Duration {
	s.evictMu.Lock()
	defer s.evictMu.Unlock()
	key := "failing/" + instanceID
	t, ok := s.evictedOn[key]
	if !ok {
		s.evictedOn[key] = time.Now()
		return 0
	}
	return time.Since(t)
}

func (s *Server) clearFailing(instanceID string) {
	s.evictMu.Lock()
	delete(s.evictedOn, "failing/"+instanceID)
	s.evictMu.Unlock()
}
