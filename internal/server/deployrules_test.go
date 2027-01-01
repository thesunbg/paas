package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/thesunbg/paas/internal/bus"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/scan"
	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/templates"
)

func TestPlatformImage(t *testing.T) {
	s := &Server{clusterBase: [2]int{10, 100}}
	for ref, want := range map[string]bool{
		"paas.local/a:b": true, " paas.local/a:b": true, "PAAS.local/a:b": true, "paas.local:443/a:b": true, "paas.local./a:b": true,
		"10.101.0.9:5000/a:b": true, "10.101.255.254/a": true, "[::ffff:10.101.0.9]:5000/a:b": true,
		"nginx": false, "docker.io/library/nginx:1": false, "paas.local.example.com/a:b": false, "ghcr.io/paas.local/a:b": false,
		"10.100.0.9:5000/a:b": false, "192.168.1.5:5000/a:b": false,
	} {
		if got := s.platformImage(ref); got != want {
			t.Errorf("platformImage(%q) = %v", ref, got)
		}
	}
	for image, ok := range map[string]bool{"paas.local/me:1": true, "paas.local/other:1": false, "paas.local/me2:1": false, "10.101.0.9:5000/me:1": false, "nginx:1": true} {
		if err := s.checkOwnImage(&store.Deployment{ServiceID: "me", Image: image}); (err == nil) != ok {
			t.Errorf("checkOwnImage(%q) = %v", image, err)
		}
	}
}

func TestPlatformImagesAreNotSources(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	e.s.clusterBase = [2]int{10, 100}
	for _, ref := range []string{"paas.local/x:y", "10.101.0.9:5000/x:y"} {
		src := map[string]any{"kind": "image", "image": ref}
		if w := do(t, e.h, "POST", "/api/v1/projects/"+e.proj.ID+"/services", e.dev, map[string]any{"name": "x", "type": "web", "source": src}); w.Code != 400 {
			t.Errorf("create with %s = %d %s", ref, w.Code, w.Body)
		}
		w := do(t, e.h, "POST", "/api/v1/projects/"+e.proj.ID+"/compose", e.dev, map[string]string{"compose": "services:\n  x:\n    image: " + ref + "\n"})
		if w.Code != 400 {
			t.Errorf("compose with %s = %d %s", ref, w.Code, w.Body)
		}
		if _, _, err := e.s.installPlan(ctx, e.proj, []templates.Service{{Name: "x", Image: ref, Type: "web", Port: 80}}, nil, templateOpts{}); err == nil {
			t.Errorf("template with %s was installed", ref)
		}
		// Stored before it was refused: the deployment fails.
		svc, err := e.s.store.CreateService(ctx, &store.Service{ProjectID: e.proj.ID, Name: "old", Slug: "old", Type: model.TypeWeb, Source: model.ServiceSource{Kind: "image", Image: ref}})
		if err != nil {
			t.Fatal(err)
		}
		if d := runQueued(t, e.s, svc, "manual"); d.Status != model.DeployFailed || !strings.Contains(d.Error, "internal registry") {
			t.Errorf("deployment of %s = %s %q", ref, d.Status, d.Error)
		}
		_ = e.s.store.DeleteService(ctx, svc.ID)
	}
	if list, _ := e.s.store.ServicesForProject(ctx, e.proj.ID); len(list) != 0 {
		t.Fatalf("services = %d", len(list))
	}
}

// runQueued queues a deployment, runs it and returns how it ended.
func runQueued(t *testing.T, s *Server, svc *store.Service, trigger string) *store.Deployment {
	t.Helper()
	ctx := context.Background()
	if _, err := s.store.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: model.DeployQueued, Trigger: trigger}); err != nil {
		t.Fatal(err)
	}
	return runNext(t, s)
}

func runNext(t *testing.T, s *Server) *store.Deployment {
	t.Helper()
	ctx := context.Background()
	d, err := s.store.ClaimQueuedDeployment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.runDeployment(ctx, d)
	d, err = s.store.DeploymentByID(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestImageIsPinnedToScannedDigest(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for name, c := range map[string]struct{ digest, want string }{
		"digest":    {digest, "docker.io/library/nginx@" + digest},
		"old agent": {"", "docker.io/library/nginx:1.25"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScanFixture(t)
			ctx := context.Background()
			f.fakeScanAgent(t, proto.ScanReply{Result: &proto.ScanResult{Scanner: "trivy", Digest: c.digest}})
			d := f.deployment(t)
			if err := f.s.scanDeployment(ctx, f.svc, d, ""); err != nil {
				t.Fatal(err)
			}
			got, _ := f.s.store.DeploymentByID(ctx, d.ID)
			x, err := f.s.store.ImageScanForDeployment(ctx, d.ID)
			if err != nil || d.Image != c.want || got.Image != c.want || x.Image != c.want {
				t.Fatalf("image = %q, stored %q, scan %+v %v", d.Image, got.Image, x, err)
			}
		})
	}
}

func TestRollbackNeedsLiveSource(t *testing.T) {
	f := newScanFixture(t)
	ctx := context.Background()
	for status, ok := range map[string]bool{model.DeployActive: true, model.DeploySuperseded: true, model.DeployFailed: false, model.DeployCancelled: false, model.DeployBuilding: false} {
		d := f.deployment(t)
		_ = f.s.store.SetDeploymentStatus(ctx, d.ID, status, "")
		d.Status = status
		if _, err := f.s.redeploy(ctx, f.svc, d, "rollback", nil); (err == nil) != ok {
			t.Errorf("rollback to a %s deployment: %v", status, err)
		}
	}
}

func TestRollbackObeysScanPolicy(t *testing.T) {
	f := newScanFixture(t)
	ctx := context.Background()
	f.fakeScanAgent(t, proto.ScanReply{Result: fixtureResult(t)}) // 1 critical, 2 high
	pinned := "docker.io/library/nginx@sha256:" + strings.Repeat("b", 64)
	src, err := f.s.store.CreateDeployment(ctx, &store.Deployment{ServiceID: f.svc.ID, Status: model.DeploySuperseded, Trigger: "test", Image: pinned})
	if err != nil {
		t.Fatal(err)
	}
	check := func(trigger string) error {
		d, err := f.s.store.CreateDeployment(ctx, &store.Deployment{ServiceID: f.svc.ID, Status: model.DeployBuilding, Trigger: trigger, Image: pinned})
		if err != nil {
			t.Fatal(err)
		}
		return f.s.checkReuse(ctx, f.svc, d)
	}
	if err := check("rollback"); err != nil || len(f.reqs) != 0 {
		t.Fatalf("warn: %v, %d scans", err, len(f.reqs))
	}
	// Never scanned: scanned now.
	f.setPolicy(t, scan.ModeBlock, "CRITICAL")
	if err := check("rollback"); err == nil || len(f.reqs) != 1 {
		t.Fatalf("block without a scan: %v, %d scans", err, len(f.reqs))
	}
	if err := check("restart"); err != nil {
		t.Fatalf("restart of what is live: %v", err)
	}
	// Scanned before: that result counts, under the policy of today.
	if err := f.s.store.SaveImageScan(ctx, &store.ImageScan{DeploymentID: src.ID, ServiceID: f.svc.ID, Image: pinned, Status: store.ScanScanned, High: 1, PolicyMode: "warn", Threshold: "CRITICAL"}); err != nil {
		t.Fatal(err)
	}
	if err := check("rollback"); err != nil || len(f.reqs) != 1 {
		t.Fatalf("accepted scan: %v, %d scans", err, len(f.reqs))
	}
	f.setPolicy(t, scan.ModeBlock, "HIGH")
	if err := check("rollback"); err == nil || len(f.reqs) != 1 {
		t.Fatalf("stricter policy: %v, %d scans", err, len(f.reqs))
	}
}

func TestDeploymentHidesServerSpec(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	svc, err := e.s.store.CreateService(ctx, &store.Service{ProjectID: e.proj.ID, Name: "db", Slug: "db", Type: model.TypeDatabase,
		Source: model.ServiceSource{Kind: "image", Image: "postgres:17"},
		Spec:   model.ServiceSpec{Env: map[string]string{"PW": "hidden-value"}, Command: []string{"run", "hidden-value"}}})
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.s.store.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: model.DeployActive, Trigger: "system"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/deployments/" + d.ID, "/api/v1/services/" + svc.ID} {
		if w := do(t, e.h, "GET", path, e.view, nil); w.Code != 200 || strings.Contains(w.Body.String(), "hidden-value") {
			t.Errorf("viewer GET %s = %d %s", path, w.Code, w.Body)
		}
		if w := do(t, e.h, "GET", path, e.dev, nil); !strings.Contains(w.Body.String(), "hidden-value") {
			t.Errorf("developer GET %s = %d", path, w.Code)
		}
	}
}

func TestPreviewCaps(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	a, b := e.service(t, "a", "https://gitlab.com/g/a"), e.service(t, "b", "https://gitlab.com/g/b")
	open := func(parent *store.Service, pr int) error {
		var ev pullRequestEvent
		ev.Number = pr
		ev.PullRequest.Head.Ref = "f"
		_, _, err := e.s.ensurePreview(ctx, parent, ev)
		return err
	}
	limit := e.s.teamLimits(ctx).MaxServices
	if limit >= maxPreviewsPerService {
		t.Fatalf("default service limit = %d", limit)
	}
	for i := 1; i <= limit; i++ {
		if err := open(a, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := open(b, 1); err == nil {
		t.Fatal("previews exceed the team's service limit")
	}
	if err := open(a, 1); err != nil {
		t.Fatalf("update of an open preview: %v", err)
	}
	// Teams without limits: the cap per service.
	if _, err := e.s.store.Q(ctx).Exec(ctx, `UPDATE users SET is_admin=true WHERE email='owner@example.com'`); err != nil {
		t.Fatal(err)
	}
	for i := limit + 1; i <= maxPreviewsPerService; i++ {
		if err := open(a, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := open(a, 99); err == nil {
		t.Fatal("more previews than a service may have")
	}
	if err := open(b, 1); err != nil {
		t.Fatal(err)
	}
	// A quota replaces the defaults.
	setTeamQuota(t, e.s, e.team, map[string]int{"max_previews": 12})
	if err := open(a, 99); err != nil {
		t.Fatal(err)
	}
	if err := open(a, 100); err == nil {
		t.Fatal("over the preview quota")
	}
}

func TestBuildDatabaseLimits(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	in := CreateDatabaseInput{Name: "x", Engine: "postgres", Mode: "shared", Size: "micro"}
	if err := e.s.checkBuildDatabase(ctx, e.team, in); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < e.s.teamLimits(ctx).MaxDatabases; i++ {
		if _, err := e.s.store.CreateDatabase(ctx, &store.Database{ProjectID: e.proj.ID, Name: fmt.Sprint("d", i), DBName: fmt.Sprint("d", i), Username: fmt.Sprint("d", i), Engine: "postgres", Mode: "shared", SizePreset: "micro"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.s.checkBuildDatabase(ctx, e.team, in); err == nil {
		t.Fatal("over the team's database limit")
	}
	svc := e.service(t, "app", "https://gitlab.com/g/a")
	d, err := e.s.store.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: model.DeployBuilding, Trigger: "test"})
	if err != nil {
		t.Fatal(err)
	}
	e.s.provisionPrisma(ctx, svc, d, &proto.Prisma{Provider: "postgresql"})
	if dbs, _ := e.s.store.DatabasesForProject(ctx, e.proj.ID); len(dbs) != e.s.teamLimits(ctx).MaxDatabases {
		t.Fatalf("databases = %d", len(dbs))
	}
	// Teams of administrators have no limits, but quotas.
	if _, err := e.s.store.Q(ctx).Exec(ctx, `UPDATE users SET is_admin=true WHERE email='owner@example.com'`); err != nil {
		t.Fatal(err)
	}
	if err := e.s.checkBuildDatabase(ctx, e.team, in); err != nil {
		t.Fatal(err)
	}
	setTeamQuota(t, e.s, e.team, map[string]int{"max_databases": 1})
	if err := e.s.checkBuildDatabase(ctx, e.team, in); err == nil {
		t.Fatal("over the quota")
	}
}

func TestInstallationFollowsTeam(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	o2 := mkUser(t, e.s, "o2@example.com", "password1", false)
	team2, _ := e.s.store.CreateTeam(ctx, "t2", "t2", o2.ID, false)
	if err := e.s.store.UpsertGitHubInstallation(ctx, store.GitHubInstallation{InstallationID: 7, TeamID: team2.ID, AccountLogin: "x"}); err != nil {
		t.Fatal(err)
	}
	svc := &store.Service{ProjectID: e.proj.ID, Source: model.ServiceSource{Kind: "git", Repo: "https://github.com/x/r", InstallationID: 7}}
	const want = "unknown GitHub installation"
	if _, err := e.s.gitToken(ctx, svc); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("gitToken: %v", err)
	}
	if err := e.s.githubPost(ctx, svc, "/x", nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("githubPost: %v", err)
	}
	p2, _ := e.s.store.CreateProject(ctx, team2.ID, "p2", "p2")
	svc.ProjectID = p2.ID // its own team gets past the check (no App is configured here)
	if _, err := e.s.gitToken(ctx, svc); err == nil || strings.Contains(err.Error(), want) {
		t.Fatalf("own team: %v", err)
	}
}

func TestGitTokenStaysWithItsHost(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	svc := e.service(t, "a", "https://git.example.com/g/a")
	patch := func(src map[string]any, extra map[string]any) string {
		t.Helper()
		in := map[string]any{"source": src}
		for k, v := range extra {
			in[k] = v
		}
		if w := do(t, e.h, "PATCH", "/api/v1/services/"+svc.ID, e.dev, in); w.Code != 200 {
			t.Fatalf("patch %v = %d %s", src, w.Code, w.Body)
		}
		got, err := e.s.store.ServiceByID(ctx, svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		tok, _ := e.s.box.Decrypt(got.GitTokenEnc)
		if got.GitTokenEnc == "" {
			return ""
		}
		return tok
	}
	git := func(repo string) map[string]any { return map[string]any{"kind": "git", "repo": repo, "branch": "main"} }
	if got := patch(git("https://git.example.com/g/a"), map[string]any{"git_token": "one"}); got != "one" {
		t.Fatalf("token = %q", got)
	}
	if got := patch(git("https://GIT.example.com/g/b"), nil); got != "one" {
		t.Fatalf("same host: token = %q", got)
	}
	if got := patch(git("https://other.example.com/g/b"), map[string]any{"git_token": "two"}); got != "two" {
		t.Fatalf("new host with a token: %q", got)
	}
	if got := patch(git("https://git.example.com/g/b"), nil); got != "" {
		t.Fatalf("new host without a token keeps %q", got)
	}
	patch(git("https://git.example.com/g/b"), map[string]any{"git_token": "three"})
	if got := patch(map[string]any{"kind": "image", "image": "nginx"}, nil); got != "" {
		t.Fatalf("image source keeps %q", got)
	}
}

func TestRotateWebhookSecret(t *testing.T) {
	e := newGitEnv(t)
	svc := e.service(t, "a", "https://gitlab.com/g/a")
	path := "/api/v1/services/" + svc.ID + "/webhook/rotate"
	if w := do(t, e.h, "POST", path, e.view, nil); w.Code != 403 {
		t.Fatalf("viewer = %d", w.Code)
	}
	w := do(t, e.h, "POST", path, e.dev, nil)
	var out struct{ Secret, URL string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	got, _ := e.s.store.ServiceByID(context.Background(), svc.ID)
	if w.Code != 200 || out.Secret == "" || out.Secret == "hooksecret" || out.URL == "" || got.WebhookSecret != out.Secret {
		t.Fatalf("rotate = %d %s, stored %q", w.Code, w.Body, got.WebhookSecret)
	}
}

// Commits named by a webhook must be on the branch; those a person asks for need not.
func TestBuildRequestCommitOnBranch(t *testing.T) {
	s := newTestServerBus(t)
	ctx := context.Background()
	svc := seedDeployService(t, s)
	n, err := s.store.UpsertNodeLegacy(ctx, &proto.RegisterRequest{Name: "build", Address: "10.0.0.1", Roles: []string{"build"}, CPUCores: 2, MemoryMB: 2048, Capabilities: map[string]string{}}, 16)
	if err != nil {
		t.Fatal(err)
	}
	reqs := make(chan proto.BuildRequest, 1)
	if _, err := bus.Handle(s.nc, proto.AgentSubject(n.ID, proto.CmdBuild), func(_ context.Context, r *proto.BuildRequest) *proto.BuildReply {
		reqs <- *r
		return &proto.BuildReply{Error: "stop here"}
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.nc.Flush()
	for trigger, want := range map[string]bool{"webhook": true, "preview": true, "manual": false} {
		runQueued(t, s, svc, trigger)
		if r := <-reqs; r.CommitOnBranch != want {
			t.Errorf("%s: commit_on_branch = %v", trigger, r.CommitOnBranch)
		}
	}
}

func TestRunJobOnce(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	svc := mkService(t, e.s, e.proj.ID, "job", model.TypeCron, model.ServiceSpec{Schedule: "* * * * *"}, nil)
	n, err := e.s.store.UpsertNodeLegacy(ctx, &proto.RegisterRequest{Name: "w", Address: "10.0.0.1", Roles: []string{"worker"}, CPUCores: 4, MemoryMB: 8192, Capabilities: map[string]string{}}, 16)
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	defer close(gate)
	if _, err := bus.Handle(e.s.nc, proto.AgentSubject(n.ID, proto.CmdJob), func(context.Context, *proto.RunRequest) *proto.JobReply {
		<-gate
		return &proto.JobReply{}
	}); err != nil {
		t.Fatal(err)
	}
	_ = e.s.nc.Flush()
	d, err := e.s.store.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: model.DeployActive, Trigger: "test", Image: "docker.io/library/busybox:1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.SetServiceCurrentDeployment(ctx, svc.ID, d.ID, model.StatusRunning); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/services/" + svc.ID + "/run"
	if w := do(t, e.h, "POST", path, e.dev, nil); w.Code != 202 {
		t.Fatalf("first run = %d %s", w.Code, w.Body)
	}
	if w := do(t, e.h, "POST", path, e.dev, nil); w.Code != 409 {
		t.Fatalf("second run = %d %s", w.Code, w.Body)
	}
}
