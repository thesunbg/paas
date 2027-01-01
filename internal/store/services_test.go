package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
)

// One team never holds every deployment slot; the platform's own team is not limited.
func TestClaimLimitsTeams(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	queue := func(team string, system bool, n int) {
		tm, err := st.CreateTeam(ctx, team, team, "", system)
		if err != nil {
			t.Fatal(err)
		}
		p, err := st.CreateProject(ctx, tm.ID, team, team)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			slug := fmt.Sprintf("%s%d", team, i)
			svc, err := st.CreateService(ctx, &Service{ProjectID: p.ID, Name: slug, Slug: slug, Type: model.TypeWeb})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateDeployment(ctx, &Deployment{ServiceID: svc.ID, Status: model.DeployQueued, Trigger: "test", Branch: team}); err != nil {
				t.Fatal(err)
			}
		}
	}
	queue("busy", false, teamDeploySlots+2)
	queue("other", false, 1)
	queue("sys", true, teamDeploySlots+2)
	got := map[string]int{}
	var first *Deployment
	for {
		d, err := st.ClaimQueuedDeployment(ctx)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = d
		}
		got[d.Branch]++
	}
	if got["busy"] != teamDeploySlots || got["other"] != 1 || got["sys"] != teamDeploySlots+2 {
		t.Fatalf("claimed = %v", got)
	}
	// A slot of the team that frees up goes to its next deployment.
	if err := st.SetDeploymentStatus(ctx, first.ID, model.DeployActive, ""); err != nil {
		t.Fatal(err)
	}
	if d, err := st.ClaimQueuedDeployment(ctx); err != nil || d.Branch != "busy" {
		t.Fatalf("next = %+v %v", d, err)
	}
}

func TestPlaceJobRun(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	svc := seedService(t, st, seedProject(t, st))
	if _, err := st.UpdateService(ctx, svc.ID, func(f *Service) error {
		f.Spec.Resources = model.Resources{MemoryRequestMB: 300, CPURequestMillis: 200}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	n, err := st.UpsertNodeLegacy(ctx, &proto.RegisterRequest{Name: "w", Address: "10.0.0.1", Roles: []string{"worker"}, CPUCores: 2, MemoryMB: 2048, Capabilities: map[string]string{}}, 16)
	if err != nil {
		t.Fatal(err)
	}
	pick := func(nodes []Node, _ map[string][2]int) (*Node, error) { return &nodes[0], nil }
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = st.PlaceJobRun(ctx, svc.ID, fmt.Sprint("c", i), "manual", pick)
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrJobRunning) {
			t.Fatal(err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d runs at the same time", ok)
	}
	c, err := st.NodeCommitted(ctx)
	if err != nil || c[n.ID] != [2]int{300, 200} {
		t.Fatalf("committed = %v %v", c, err)
	}
	runs, err := st.JobRuns(ctx, svc.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %v %v", runs, err)
	}
	if err := st.FinishJobRun(ctx, runs[0].ID, "succeeded", 0, ""); err != nil {
		t.Fatal(err)
	}
	if c, _ := st.NodeCommitted(ctx); c[n.ID] != [2]int{} {
		t.Fatalf("committed after the run = %v", c)
	}
}

// Domains from before the proof was asked for keep being served.
func TestMigrationKeepsDomains(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	svc := seedService(t, st, seedProject(t, st))
	if _, err := st.DB.Exec(ctx, `DROP INDEX domains_verified_hostname, domains_service_hostname, domains_hostname;
		ALTER TABLE domains DROP COLUMN verified_at, DROP COLUMN published, ADD CONSTRAINT domains_hostname_key UNIQUE (hostname);
		ALTER TABLE teams DROP COLUMN domain_token`); err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO domains (service_id, hostname) VALUES ($1,$2)`
	if _, err := st.DB.Exec(ctx, insert, svc.ID, "old.example.com"); err != nil {
		t.Fatal(err)
	}
	body, err := migrationsFS.ReadFile("migrations/039_services.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, string(body)); err != nil {
		t.Fatal(err)
	}
	// A control plane of the previous version still inserts without the new columns.
	if _, err := st.DB.Exec(ctx, insert, svc.ID, "rolling.example.com"); err != nil {
		t.Fatal(err)
	}
	list, err := st.DomainsForService(ctx, svc.ID)
	if err != nil || len(list) != 2 || !list[0].Served() || !list[1].Served() {
		t.Fatalf("domains = %+v %v", list, err)
	}
}
