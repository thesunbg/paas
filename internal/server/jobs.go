package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/thesunbg/paas/internal/cron"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/scheduler"
	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/util"
)

// maxJobTimeoutSec stays well below the time a deleted project's network index is
// kept unused (store.netIndexCooldown): no job outlives its project's network.
const maxJobTimeoutSec = 12 * 3600

// cronLoop starts scheduled jobs at the top of every minute (UTC).
func (s *Server) cronLoop(ctx context.Context) {
	for {
		now := time.Now().UTC()
		next := now.Truncate(time.Minute).Add(time.Minute)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
		services, err := s.store.AllServices(ctx)
		if err != nil {
			continue
		}
		for _, svc := range services {
			if svc.Type != model.TypeCron || svc.Status != model.StatusRunning || svc.CurrentDeploymentID == nil {
				continue
			}
			sched, err := cron.Parse(svc.Spec.Schedule)
			if err != nil || !sched.Matches(next) {
				continue
			}
			if busy, _ := s.store.RunningJob(ctx, svc.ID); busy {
				slog.Info("cron: previous run still in progress, skipping", "service", svc.Slug)
				continue
			}
			go func(svc store.Service) {
				if _, err := s.runJob(ctx, &svc, "schedule", true); err != nil {
					slog.Warn("cron job", "service", svc.Slug, "err", err)
				}
			}(svc)
		}
	}
}

// runJob starts one run of a cron service. With wait=false it returns as soon as the run is recorded.
func (s *Server) runJob(ctx context.Context, svc *store.Service, trigger string, wait bool) (*store.JobRun, error) {
	if svc.CurrentDeploymentID == nil {
		return nil, errors.New("job has not been deployed yet")
	}
	d, err := s.store.DeploymentByID(ctx, *svc.CurrentDeploymentID)
	if err != nil {
		return nil, err
	}
	proj, err := s.store.ProjectByID(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	if busy, err := s.store.RunningJob(ctx, svc.ID); err != nil {
		return nil, err
	} else if busy {
		return nil, store.ErrJobRunning
	}
	env, err := s.runtimeEnv(ctx, svc, proj)
	if err != nil {
		return nil, err
	}
	containerID := fmt.Sprintf("%s-job-%s", util.Slugify(svc.Slug), util.RandomToken(4))
	want := scheduler.Request{Resources: svc.Spec.Resources, QoS: svc.Spec.QoS, RuntimeClass: svc.Spec.RuntimeClass}
	var node *store.Node
	var run *store.JobRun
	var image, plain string
	for attempt := 1; ; attempt++ {
		nodes, err := s.store.Nodes(ctx)
		if err != nil {
			return nil, err
		}
		committed, err := s.store.NodeCommitted(ctx)
		if err != nil {
			return nil, err
		}
		if node, err = scheduler.Pick(nodes, committed, want); err != nil {
			return nil, err
		}
		// Bringing the image to the node can take minutes: the run is recorded after it.
		if image, plain, err = s.imageFor(ctx, d, node, ""); err != nil {
			return nil, err
		}
		run, err = s.store.PlaceJobRun(ctx, svc.ID, containerID, trigger, func(nodes []store.Node, committed map[string][2]int) (*store.Node, error) {
			here := want
			here.PinnedNode = node.ID
			return scheduler.Pick(nodes, committed, here)
		})
		if errors.Is(err, scheduler.ErrNoCapacity) && attempt < 3 {
			continue // the node filled up meanwhile
		}
		if err != nil {
			return nil, err
		}
		break
	}
	timeout := svc.Spec.JobTimeoutSec
	if timeout <= 0 {
		timeout = 3600
	}
	timeout = min(timeout, maxJobTimeoutSec) // set before there was a limit
	req := proto.RunRequest{
		InstanceID: run.ID, ServiceID: svc.ID, ContainerID: containerID, NetIndex: proj.NetIndex, DNSSearch: proj.Slug + ".internal", Hostname: svc.Slug,
		Image: image, PullImage: !strings.HasPrefix(image, "paas.local/"), PlainHTTPRegistry: plain, Env: env,
		Command: svc.Spec.Command, Resources: svc.Spec.Resources, QoS: svc.Spec.QoS, RuntimeClass: svc.Spec.RuntimeClass,
		Once: true, TimeoutSec: timeout,
	}
	exec := func() {
		var rep proto.JobReply
		err := s.requestAgent(ctx, node.ID, proto.CmdJob, req, &rep, time.Duration(timeout)*time.Second+15*time.Minute)
		status := "succeeded"
		if err != nil {
			rep.Error, rep.ExitCode = err.Error(), -1
		}
		if rep.Error != "" || rep.ExitCode != 0 {
			status = "failed"
		}
		out := rep.Output
		if rep.Error != "" {
			out += "\n" + rep.Error
		}
		_ = s.store.FinishJobRun(ctx, run.ID, status, rep.ExitCode, out)
		if status == "failed" {
			s.notify(ctx, proj.TeamID, "job.failed", fmt.Sprintf("Job %s/%s failed (exit %d)", proj.Slug, svc.Slug, rep.ExitCode), map[string]any{"service": svc.Slug, "run": run.ID})
		}
	}
	if wait {
		exec()
		return s.store.JobRunByID(ctx, run.ID)
	}
	go exec()
	return run, nil
}

// stopJobs stops the running jobs of a service that is about to be deleted. What
// this misses (a job still pulling its image, a node that is offline) the
// heartbeat of the node reports later, see stopUnknownJobs.
func (s *Server) stopJobs(ctx context.Context, serviceID string) {
	runs, err := s.store.JobRuns(ctx, serviceID, 100)
	if err != nil {
		slog.Warn("stop jobs", "service", serviceID, "err", err)
		return
	}
	for _, run := range runs {
		if run.Status != "running" || run.NodeID == nil {
			continue
		}
		var rep proto.GenericReply
		if err := s.requestAgent(ctx, *run.NodeID, proto.CmdStop, proto.StopRequest{ContainerID: run.ContainerID, GraceSec: 5}, &rep, time.Minute); err != nil {
			slog.Warn("stop job", "container", run.ContainerID, "err", err)
		}
	}
}

// stopUnknownJobs stops the jobs a node still runs for services that were deleted.
func (s *Server) stopUnknownJobs(ctx context.Context, nodeID string, running map[string]string) {
	for runID, containerID := range running {
		if _, err := s.store.JobRunByID(ctx, runID); !errors.Is(err, store.ErrNotFound) {
			continue
		}
		slog.Info("stopping the job of a deleted service", "container", containerID, "node", nodeID)
		go func() {
			_ = s.requestAgent(context.Background(), nodeID, proto.CmdStop, proto.StopRequest{ContainerID: containerID, GraceSec: 5}, &proto.GenericReply{}, time.Minute)
		}()
	}
}
