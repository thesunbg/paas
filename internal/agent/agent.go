// Package agent runs on every node. It registers with the control plane,
// executes commands (run/stop/build/exec/logs) and reports node health.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/thesunbg/paas/internal/build"
	"github.com/thesunbg/paas/internal/bus"
	"github.com/thesunbg/paas/internal/config"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/network"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/proxy"
	rt "github.com/thesunbg/paas/internal/runtime"
	"github.com/thesunbg/paas/internal/scan"
	"github.com/thesunbg/paas/internal/update"
)

// Version of this paasd build, set at link time from `git describe --tags`
// (Makefile: -X github.com/thesunbg/paas/internal/agent.Version=...). Releases are
// tagged vX.Y.Z; anything else is a development build (internal/update.IsDev).
var Version = "dev"

type Agent struct {
	cfg     config.Agent
	nc      *nats.Conn
	rt      *rt.Runtime
	net     *network.Manager
	builder *build.Builder
	scanner *scan.Trivy // image vulnerability scans (build nodes)
	// buildBlocked explains why this node refuses builds (empty when it accepts them).
	buildBlocked string
	nodeID       string
	legacy       bool // registers on paas.agent.* with the cluster token instead of paas.node.<id>.*
	mesh         *network.Mesh
	base         [2]int
	index        int

	standalone bool         // own process (joined node), not embedded in the control plane
	busy       atomic.Int32 // builds, jobs and transfers in progress (see work)
	postponed  int          // self-update checks skipped because of busy

	fz *fencer // lease + self-fence of HA postgres

	recvs  volumeRecvs // volume moves being received (volmove.go)
	moveIP string      // tests only: the address volume moves use instead of the mesh address

	archiving sync.Map // directories being archived
	execMu    sync.Mutex
	execs     map[string]int // users' commands running, per container (see execSlot)

	jobsMu sync.Mutex
	jobs   map[string]string // job run IDs being handled (see handleJob), reported in the heartbeat

	cpuMu       sync.Mutex
	lastCPU     [2]uint64
	lastNet     [2]uint64 // physical NIC rx, tx at lastNetAt
	lastNetAt   time.Time
	lastEvictAt time.Time
}

// New prepares an agent. If nc is nil the agent dials cfg.NATSURL.
func New(ctx context.Context, cfg config.Agent, nc *nats.Conn) (*Agent, error) {
	if cfg.NodeAddress == "" {
		cfg.NodeAddress = network.HostIP()
	}
	nm, err := network.NewManager(cfg.CNIBinDir, cfg.DataDir, cfg.SubnetPrefix)
	if err != nil {
		return nil, err
	}
	r, err := rt.New(ctx, cfg.ContainerdSock, cfg.Namespace, cfg.DataDir, cfg.OCIRuntime, nm)
	if err != nil {
		return nil, err
	}
	standalone := nc == nil
	if nc == nil {
		nc, err = connectStandalone(ctx, &cfg)
		if err != nil {
			return nil, err
		}
	}
	// No node id means the legacy cluster-token path: old subjects, token in the payload.
	// Legacy: remove when no node has nkey IS NULL (plan 261017-cluster-trust).
	a := &Agent{cfg: cfg, nc: nc, rt: r, net: nm, standalone: standalone, fz: newFencer(r), nodeID: cfg.NodeID, legacy: cfg.NodeID == ""}
	if cfg.Mesh {
		m, err := network.NewMesh(cfg.DataDir, cfg.WGPort)
		if err != nil {
			slog.Warn("wireguard mesh disabled", "err", err)
		} else {
			a.mesh = m
			nm.Mesh = m
		}
	}
	if slices.Contains(cfg.Roles, "build") {
		a.builder = build.New(cfg.BuildkitAddr, cfg.DataDir, 2)
		a.scanner = scan.NewTrivy(filepath.Join(cfg.DataDir, "trivy"))
	}
	return a, nil
}

// Run registers the node and serves commands until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.register(ctx); err != nil {
		return err
	}
	if a.mesh != nil {
		if err := a.mesh.Up(a.base, a.index); err != nil {
			slog.Warn("wireguard mesh unavailable; containers on other nodes will be unreachable", "err", err)
			a.mesh = nil
		} else {
			sub, err := a.nc.Subscribe(proto.SubjMesh, func(m *nats.Msg) { a.applyMesh(m.Data) })
			if err != nil {
				return err
			}
			defer sub.Unsubscribe()
			if msg, err := a.nc.Request(proto.SubjMeshGet, nil, 5*time.Second); err == nil {
				a.applyMesh(msg.Data)
			}
			defer a.mesh.Close()
		}
	}
	// Before Recover starts any container: no container ever runs without isolation.
	if err := a.net.SyncFirewall(); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	if a.builder != nil {
		if err := a.setupBuildNetwork(); err != nil {
			slog.Error("builds disabled on this node", "err", err)
			a.buildBlocked = err.Error()
		}
	}
	// Every node serves its static copies: build nodes their builds, others the
	// copies restored from off-site storage when a build node is lost.
	go a.serveStaticOrigin(ctx)
	a.rt.OnChange = func() { a.heartbeat(context.Background()) }
	a.rt.Recover(ctx)

	subs := []struct {
		cmd string
		fn  func(*nats.Conn, string) (*nats.Subscription, error)
	}{
		{proto.CmdRun, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleRun) }},
		{proto.CmdStop, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleStop) }},
		{proto.CmdExec, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleExec) }},
		{proto.CmdLogs, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleLogs) }},
		{proto.CmdImageGC, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleImageGC) }},
		{proto.CmdRemoveFiles, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleRemoveFiles)
		}},
		{proto.CmdPITRPrepare, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handlePITRPrepare)
		}},
		{proto.CmdArchive, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleArchive) }},
		{proto.CmdExtract, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleExtract) }},
		{proto.CmdTermOpen, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleTermOpen) }},
		{proto.CmdBuild, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleBuild) }},
		{proto.CmdPush, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handlePush) }},
		{proto.CmdScan, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleScan) }},
		{proto.CmdJob, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleJob) }},
		{proto.CmdTransfer, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleTransfer) }},
		{proto.CmdVolumeRecv, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleVolumeRecv)
		}},
		{proto.CmdVolumeSend, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleVolumeSend)
		}},
		{proto.CmdVolumeDigest, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleVolumeDigest)
		}},
		{proto.CmdVolumeCommit, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleVolumeCommit)
		}},
		{proto.CmdDetect, func(nc *nats.Conn, s string) (*nats.Subscription, error) { return bus.Handle(nc, s, a.handleDetect) }},
		{proto.CmdRefreshImage, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleRefreshImage)
		}},
		{proto.CmdUpdateBinary, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleUpdateBinary)
		}},
		{proto.CmdRollbackBinary, func(nc *nats.Conn, s string) (*nats.Subscription, error) {
			return bus.Handle(nc, s, a.handleRollbackBinary)
		}},
	}
	for _, s := range subs {
		if (s.cmd == proto.CmdBuild || s.cmd == proto.CmdDetect || s.cmd == proto.CmdPush || s.cmd == proto.CmdScan) && a.builder == nil {
			continue
		}
		sub, err := s.fn(a.nc, proto.AgentSubject(a.nodeID, s.cmd))
		if err != nil {
			return err
		}
		defer sub.Unsubscribe()
	}
	dnsSub, err := a.nc.Subscribe(proto.SubjDNS, func(m *nats.Msg) { a.applyDNS(m.Data) })
	if err != nil {
		return err
	}
	defer dnsSub.Unsubscribe()
	if msg, err := a.nc.Request(proto.SubjDNSGet, nil, 5*time.Second); err == nil {
		a.applyDNS(msg.Data)
	}

	if a.standalone {
		go a.selfUpdateLoop(ctx)
		// Registered and serving commands: tell the local rollback guard of an update
		// that this binary came up (internal/update.Self).
		update.Confirm(a.cfg.DataDir, Version)
	}
	go a.fenceLoop(ctx)
	go func() {
		t := time.NewTicker(diskCheckInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.checkDisk(ctx)
			}
		}
	}()
	slog.Info("agent ready", "node", a.cfg.NodeName, "id", a.nodeID, "roles", a.cfg.Roles, "address", a.cfg.NodeAddress)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	fwTick := time.NewTicker(30 * time.Second)
	defer fwTick.Stop()
	a.heartbeat(ctx)
	for {
		select {
		case <-ctx.Done():
			a.net.DNS.Shutdown()
			return nil
		case <-fwTick.C:
			a.net.EnsureFirewall()
			a.ensureBuildEgress()
		case <-tick.C:
			a.net.EnsureDNS()
			a.heartbeat(ctx)
			a.checkMemoryPressure(ctx)
			a.rt.CapLogs()
		}
	}
}

func (a *Agent) register(ctx context.Context) error {
	caps := a.rt.Capabilities()
	caps["arch"] = runtime.GOARCH // which release binary the node needs (updates)
	req := proto.RegisterRequest{
		Name: a.cfg.NodeName, Address: a.cfg.NodeAddress, Roles: a.cfg.Roles,
		CPUCores: runtime.NumCPU(), MemoryMB: memTotalMB(), Capabilities: caps, Version: Version,
	}
	if a.mesh != nil {
		req.WGPublicKey, req.WGPort = a.mesh.PublicKey(), a.mesh.Port()
	}
	subj := proto.SubjNodeRegister(a.nodeID)
	if a.legacy {
		req.Token = a.cfg.ClusterToken // Legacy: remove when no node has nkey IS NULL (plan 261017-cluster-trust).
		subj = proto.SubjRegister
	}
	for attempt := 0; ; attempt++ {
		var rep proto.RegisterReply
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := bus.Request(rctx, a.nc, subj, req, &rep)
		cancel()
		if err == nil && rep.Error == "" {
			a.nodeID = rep.NodeID
			base, berr := network.ParseBase(firstNonEmpty(rep.ClusterBase, a.cfg.SubnetPrefix))
			if berr != nil {
				return berr
			}
			a.base, a.index = base, max(rep.NodeIndex, 1)
			a.net.Configure(base, a.index, rep.SharedNetIndex)
			if a.builder != nil {
				a.builder.AllowLocalGit = rep.AllowLocalGit
			}
			return nil
		}
		if err == nil {
			return fmt.Errorf("registration rejected: %s", rep.Error)
		}
		if attempt%5 == 0 {
			slog.Warn("waiting for control plane", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (a *Agent) applyDNS(data []byte) {
	var t model.DNSTable
	if err := json.Unmarshal(data, &t); err == nil && t.Records != nil {
		a.net.DNS.SetRecords(t.Records)
	}
}

func (a *Agent) heartbeat(ctx context.Context) {
	hb := proto.Heartbeat{Usage: a.usage(), Containers: a.rt.Statuses(ctx), Jobs: make([]string, 0), JobContainers: map[string]string{}}
	subj := proto.SubjNodeHeartbeat(a.nodeID)
	if a.legacy {
		hb.NodeID, hb.Token, subj = a.nodeID, a.cfg.ClusterToken, proto.SubjHeartbeat // Legacy: remove when no node has nkey IS NULL (plan 261017-cluster-trust).
	}
	a.jobsMu.Lock()
	for id, container := range a.jobs {
		hb.Jobs = append(hb.Jobs, id)
		hb.JobContainers[id] = container
	}
	a.jobsMu.Unlock()
	sentAt := time.Now() // the lease starts here, not when the ack arrives
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ack proto.HeartbeatAck
	if err := bus.Request(rctx, a.nc, subj, hb, &ack); err != nil {
		slog.Warn("heartbeat", "err", err)
		return
	}
	a.fz.grant(sentAt)
	a.fz.applyUnfence(ctx, ack.Unfence)
}

func (a *Agent) handleRun(ctx context.Context, req *proto.RunRequest) *proto.RunReply {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	ip, err := a.rt.Run(ctx, *req)
	if err != nil {
		slog.Warn("run failed", "container", req.ContainerID, "err", err)
		msg := err.Error()
		if strings.Contains(msg, "did not pass within") {
			// A start that never answers is often a node out of memory: say how much was left.
			mi := readMeminfo()
			msg += fmt.Sprintf("\n(node memory when it gave up: %d MB available of %d MB", mi["MemAvailable"]/1024, mi["MemTotal"]/1024)
			if psi := psiMemorySome10(); psi > 0 {
				msg += fmt.Sprintf(", memory pressure %.0f%%", psi)
			}
			msg += ")"
		}
		return &proto.RunReply{ContainerID: req.ContainerID, Error: msg}
	}
	return &proto.RunReply{ContainerID: req.ContainerID, IP: ip}
}

func (a *Agent) handleRefreshImage(ctx context.Context, req *proto.RefreshImageRequest) *proto.RefreshImageReply {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	digest, err := a.rt.RefreshImage(ctx, req.Image, req.PlainHTTPRegistry)
	if err != nil {
		slog.Warn("refresh image failed", "image", req.Image, "err", err)
		return &proto.RefreshImageReply{Error: err.Error()}
	}
	return &proto.RefreshImageReply{Digest: digest}
}

func (a *Agent) handleStop(ctx context.Context, req *proto.StopRequest) *proto.GenericReply {
	if err := a.rt.Remove(ctx, req.ContainerID, time.Duration(req.GraceSec)*time.Second); err != nil {
		return &proto.GenericReply{Error: err.Error()}
	}
	return &proto.GenericReply{}
}

const (
	maxTenantExecs    = 32 // on the node
	maxContainerExecs = 8
	diskCheckInterval = 5 * time.Minute
)

// execSlot limits the commands that users run through the API: each holds its output in memory.
func (a *Agent) execSlot(container string) (release func(), ok bool) {
	a.execMu.Lock()
	defer a.execMu.Unlock()
	if a.execs == nil {
		a.execs = map[string]int{}
	}
	n := 0
	for _, c := range a.execs {
		n += c
	}
	if n >= maxTenantExecs || a.execs[container] >= maxContainerExecs {
		return nil, false
	}
	a.execs[container]++
	return func() {
		a.execMu.Lock()
		defer a.execMu.Unlock()
		if a.execs[container]--; a.execs[container] <= 0 {
			delete(a.execs, container)
		}
	}, true
}

// checkDisk evicts containers whose writable layer outgrew the limit, before they fill the node.
func (a *Agent) checkDisk(ctx context.Context) {
	if a.cfg.EphemeralMB <= 0 {
		return
	}
	for id, size := range a.rt.OverDisk(ctx, int64(a.cfg.EphemeralMB)<<20) {
		slog.Warn("disk limit: evicting container", "id", id, "size_mb", size>>20, "limit_mb", a.cfg.EphemeralMB)
		if err := a.rt.Evict(ctx, id); err != nil {
			slog.Error("evict", "id", id, "err", err)
		}
	}
}

func (a *Agent) handleExec(ctx context.Context, req *proto.ExecRequest) *proto.ExecReply {
	var err error
	if req.Tenant {
		release, ok := a.execSlot(req.ContainerID)
		if !ok {
			return &proto.ExecReply{Error: "too many commands are running in this service or on its node; wait for one to finish"}
		}
		defer release()
	}
	if req.StdinFile, err = a.dataPath(req.StdinFile); err != nil {
		return &proto.ExecReply{Error: err.Error()}
	}
	if req.StdoutFile, err = a.dataPath(req.StdoutFile); err != nil {
		return &proto.ExecReply{Error: err.Error()}
	}
	if req.StdoutFile != "" {
		if err := os.MkdirAll(filepath.Dir(req.StdoutFile), 0o700); err != nil {
			return &proto.ExecReply{Error: err.Error()}
		}
	}
	rep := a.rt.Exec(ctx, *req)
	return &rep
}

// dataPath resolves a path relative to the agent data directory, refusing escapes.
// The check is on the text only: open files below a volume through openRoot.
func (a *Agent) dataPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	root := filepath.Clean(a.cfg.DataDir)
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	clean := filepath.Clean(p)
	if clean != root && !strings.HasPrefix(clean, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q is outside the data directory", p)
	}
	return clean, nil
}

func (a *Agent) handleLogs(ctx context.Context, req *proto.LogsRequest) *proto.LogsReply {
	lines, err := a.rt.Logs(req.ContainerID, req.Tail)
	if err != nil && !os.IsNotExist(err) {
		return &proto.LogsReply{Error: err.Error()}
	}
	if req.Follow && req.Subject != "" {
		fctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		if req.StopSubject != "" {
			sub, err := a.nc.Subscribe(req.StopSubject, func(*nats.Msg) { cancel() })
			if err == nil {
				go func() { <-fctx.Done(); _ = sub.Unsubscribe() }()
			}
		}
		go func() {
			defer cancel()
			_ = a.rt.Follow(fctx, req.ContainerID, func(line string) { _ = a.nc.Publish(req.Subject, []byte(line)) })
		}()
	}
	return &proto.LogsReply{Lines: lines}
}

func (a *Agent) handleImageGC(ctx context.Context, req *proto.ImageGCRequest) *proto.GenericReply {
	n, err := a.rt.GCImages(ctx, req.Prefix, req.Keep, req.Pinned)
	if err != nil {
		return &proto.GenericReply{Error: err.Error()}
	}
	if n > 0 {
		slog.Info("image gc", "removed", n)
	}
	return &proto.GenericReply{}
}

// handleRemoveFiles deletes static outputs / backups, restricted to the agent data dir.
func (a *Agent) handleRemoveFiles(ctx context.Context, req *proto.RemoveFilesRequest) *proto.GenericReply {
	for _, p := range req.Paths {
		clean, err := a.dataPath(p)
		if err != nil || clean == filepath.Clean(a.cfg.DataDir) {
			continue
		}
		if err := a.removePath(clean); err != nil {
			slog.Warn("remove files", "path", clean, "err", err)
		}
	}
	return &proto.GenericReply{}
}

func (a *Agent) handleBuild(ctx context.Context, req *proto.BuildRequest) *proto.BuildReply {
	if a.buildBlocked != "" {
		return &proto.BuildReply{Error: "builds are disabled on this node: " + a.buildBlocked}
	}
	defer a.work()()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	lb := newLineBatcher(a.nc, req.LogSubject)
	defer lb.Close()
	rep := a.builder.Build(ctx, *req, lb.Add)
	if rep.Error != "" {
		lb.Add("==> " + rep.Error)
	}
	return &rep
}

// lineBatcher groups log lines into messages to reduce bus traffic.
type lineBatcher struct {
	nc      *nats.Conn
	subject string
	mu      sync.Mutex
	buf     []string
	done    chan struct{}
	wg      sync.WaitGroup
}

func newLineBatcher(nc *nats.Conn, subject string) *lineBatcher {
	b := &lineBatcher{nc: nc, subject: subject, done: make(chan struct{})}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				b.flush()
			case <-b.done:
				b.flush()
				return
			}
		}
	}()
	return b
}

func (b *lineBatcher) Add(line string) {
	b.mu.Lock()
	b.buf = append(b.buf, line)
	n := len(b.buf)
	b.mu.Unlock()
	if n >= 200 {
		b.flush()
	}
}

func (b *lineBatcher) flush() {
	b.mu.Lock()
	lines := b.buf
	b.buf = nil
	b.mu.Unlock()
	if len(lines) == 0 || b.subject == "" {
		return
	}
	_ = bus.Publish(b.nc, b.subject, lines)
}

func (b *lineBatcher) Close() {
	close(b.done)
	b.wg.Wait()
	_ = b.nc.Flush()
}

// checkMemoryPressure evicts the least important workload when the node runs out of memory.
func (a *Agent) checkMemoryPressure(ctx context.Context) {
	u := a.usage()
	pressure := u.PSIMemorySome10 >= a.cfg.EvictPSI || (u.MemoryAvailableMB > 0 && u.MemoryAvailableMB < a.cfg.EvictMinFreeMB)
	if !pressure || time.Since(a.lastEvictAt) < 30*time.Second {
		return
	}
	snap := a.rt.Snapshot()
	pick := func(qos string) string {
		best, bestMem := "", -1
		for id, c := range snap {
			if c.Live && c.QoS == qos && c.MemMB > bestMem {
				best, bestMem = id, c.MemMB
			}
		}
		return best
	}
	victim := pick(model.QoSBestEffort)
	if victim == "" {
		victim = pick(model.QoSBurstable)
	}
	if victim == "" {
		return
	}
	a.lastEvictAt = time.Now()
	slog.Warn("memory pressure: evicting container", "id", victim, "psi", u.PSIMemorySome10, "available_mb", u.MemoryAvailableMB)
	if err := a.rt.Evict(ctx, victim); err != nil {
		slog.Error("evict", "id", victim, "err", err)
	}
	a.heartbeat(ctx)
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func (a *Agent) applyMesh(data []byte) {
	if a.mesh == nil {
		return
	}
	var t proto.MeshTable
	if err := json.Unmarshal(data, &t); err != nil {
		return
	}
	if err := a.mesh.SetPeers(t.Peers); err != nil {
		slog.Warn("mesh peers", "err", err)
	}
}

func (a *Agent) handlePush(ctx context.Context, req *proto.PushRequest) *proto.GenericReply {
	defer a.work()()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if err := a.rt.Push(ctx, req.Image, req.Target, req.Insecure); err != nil {
		return &proto.GenericReply{Error: err.Error()}
	}
	return &proto.GenericReply{}
}

// serveStaticOrigin exposes static site outputs to edge proxies on other nodes, over the mesh only.
// plainSegment reports whether p names one entry inside a directory: not empty,
// not "." or "..", no separator. The static origin is reachable from containers.
func plainSegment(p string) bool {
	return p != "" && p != "." && p != ".." && !strings.ContainsAny(p, `/\`)
}

func (a *Agent) serveStaticOrigin(ctx context.Context) {
	if a.mesh == nil {
		return
	}
	addr := net.JoinHostPort(network.NodeMeshIP(a.base, a.index), "7070")
	root := filepath.Join(a.cfg.DataDir, "static")
	srv := &http.Server{Addr: addr, ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Path: /<service>/<deployment>/<file...>
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 3)
		if len(parts) < 2 || !plainSegment(parts[0]) || !plainSegment(parts[1]) {
			http.NotFound(w, r)
			return
		}
		site := filepath.Join(root, parts[0], parts[1])
		rest := "/"
		if len(parts) == 3 {
			rest += parts[2]
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = rest
		proxy.ServeStatic(w, r2, site, r.URL.Query().Get("spa") == "1")
	})}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	slog.Info("static origin listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Warn("static origin", "err", err)
	}
}

func (a *Agent) handleJob(ctx context.Context, req *proto.RunRequest) *proto.JobReply {
	defer a.work()()
	a.jobsMu.Lock()
	if a.jobs == nil {
		a.jobs = map[string]string{}
	}
	a.jobs[req.InstanceID] = req.ContainerID
	a.jobsMu.Unlock()
	defer func() {
		a.jobsMu.Lock()
		delete(a.jobs, req.InstanceID)
		a.jobsMu.Unlock()
	}()
	timeout := time.Duration(req.TimeoutSec)*time.Second + 10*time.Minute
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rep := a.rt.RunJob(ctx, *req)
	return &rep
}

// handleTransfer moves a file between the node and object storage.
func (a *Agent) handleTransfer(ctx context.Context, req *proto.TransferRequest) *proto.TransferReply {
	defer a.work()()
	path, err := a.dataPath(req.Path)
	if err != nil || path == "" {
		return &proto.TransferReply{Error: "invalid path"}
	}
	switch req.Method {
	case http.MethodPut:
		root, rel, err := a.openRoot(path, false)
		if err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
		defer root.Close()
		f, err := openRegular(root, rel)
		if err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
		defer f.Close()
		etags, err := uploadFile(ctx, f, req)
		if err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
		return &proto.TransferReply{ETags: etags}
	case http.MethodGet:
		ctx, cancel := context.WithTimeout(ctx, time.Hour)
		defer cancel()
		hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
		if err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
		resp, err := http.DefaultClient.Do(hreq)
		if err != nil {
			return &proto.TransferReply{Error: withoutURL(err).Error()}
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return &proto.TransferReply{Error: fmt.Sprintf("download failed: HTTP %d", resp.StatusCode)}
		}
		root, rel, err := a.openRoot(path, true)
		if err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
		defer root.Close()
		if err := root.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
		f, err := createFile(root, rel, 0o600)
		if err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
		defer f.Close()
		if _, err := io.Copy(f, resp.Body); err != nil {
			return &proto.TransferReply{Error: err.Error()}
		}
	default:
		return &proto.TransferReply{Error: "method must be GET or PUT"}
	}
	return &proto.TransferReply{}
}

// withoutURL drops the URL from an HTTP client error: a signed one is a credential,
// and these errors reach notifications and the dashboard.
func withoutURL(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	host := "object storage"
	if u, perr := url.Parse(ue.URL); perr == nil && u.Host != "" {
		host = u.Host
	}
	return fmt.Errorf("%s: %w", host, ue.Err)
}

// uploadFile PUTs f to req.URL, or part by part to req.PartURLs (one
// hour per request) and returns the ETag of every part.
func uploadFile(ctx context.Context, f *os.File, req *proto.TransferRequest) ([]string, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	put := func(url string, off, n int64) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Hour)
		defer cancel()
		hreq, err := http.NewRequestWithContext(ctx, http.MethodPut, url, io.NewSectionReader(f, off, n))
		if err != nil {
			return "", err
		}
		hreq.ContentLength = n
		resp, err := http.DefaultClient.Do(hreq)
		if err != nil {
			return "", withoutURL(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return "", fmt.Errorf("upload failed: HTTP %d %s", resp.StatusCode, body)
		}
		return resp.Header.Get("ETag"), nil
	}
	if len(req.PartURLs) == 0 {
		_, err := put(req.URL, 0, st.Size())
		return nil, err
	}
	if req.PartSize <= 0 || int64(len(req.PartURLs))*req.PartSize < st.Size() {
		return nil, fmt.Errorf("%d parts of %d bytes do not cover %d bytes", len(req.PartURLs), req.PartSize, st.Size())
	}
	etags := make([]string, len(req.PartURLs))
	for i, u := range req.PartURLs {
		off := int64(i) * req.PartSize
		n := min(req.PartSize, max(st.Size()-off, 0))
		if etags[i], err = put(u, off, n); err != nil {
			return nil, fmt.Errorf("part %d: %w", i+1, err)
		}
		if etags[i] == "" {
			return nil, fmt.Errorf("part %d: storage returned no ETag", i+1)
		}
	}
	return etags, nil
}

func (a *Agent) handleDetect(ctx context.Context, req *proto.DetectRequest) *proto.DetectReply {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	rep := a.builder.Inspect(ctx, *req)
	return &rep
}
