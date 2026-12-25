package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/thesunbg/paas/internal/bus"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/s3"
	"github.com/thesunbg/paas/internal/store"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never happened: " + what)
}

func (e *minorEnv) execs(parts ...string) int {
	n := 0
	for _, l := range e.agent.tlCopy() {
		if at([]string{l}, parts...) == 0 {
			n++
		}
	}
	return n
}

func (e *minorEnv) hook(f func(*proto.ExecRequest) *proto.ExecReply) {
	e.agent.mu.Lock()
	defer e.agent.mu.Unlock()
	e.agent.execHook = f
}

func plainOf(t *testing.T, s *Server, enc string) string {
	t.Helper()
	p, err := s.box.Decrypt(enc)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func isDump(r *proto.ExecRequest) bool { return r.Cmd[0] == "pg_dump" }

func TestQuotaReadOnlyIsAppliedAgain(t *testing.T) {
	e := newMinorEnv(t)
	ctx := context.Background()
	db, srv := e.database(t, "d1", "shared", nil)
	sample := func(mb int64) *store.Database {
		t.Helper()
		db, err := e.s.store.DatabaseByID(ctx, db.ID)
		if err != nil {
			t.Fatal(err)
		}
		c, _, err := e.s.dbCreds(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		e.s.enforceQuota(ctx, db, c, srv.ID, mb<<20)
		db, _ = e.s.store.DatabaseByID(ctx, db.ID)
		return db
	}
	const on, off = "CREATE EVENT TRIGGER", "DROP EVENT TRIGGER"
	if got := sample(100); got.Options.ReadOnly || e.execs("psql") != 0 {
		t.Fatal("acted on a database under its quota")
	}
	// The first run fails: the mode is recorded, so the next sample tries again.
	e.hook(func(*proto.ExecRequest) *proto.ExecReply { return &proto.ExecReply{ExitCode: 3} })
	if got := sample(2000); !got.Options.ReadOnly {
		t.Fatal("a failed run was forgotten")
	}
	e.hook(nil)
	sample(2000)
	sample(1000) // 98 %: not under the limit by enough
	if n := e.execs(on); n != 3 {
		t.Fatalf("applied %d times in 3 samples over the quota", n)
	}
	if w := do(t, e.h, "POST", "/api/v1/databases/"+db.ID+"/import", e.tok["tadmin"], map[string]string{"source_url": "postgres://a@b.example/c"}); w.Code != 409 {
		t.Errorf("import over quota = %d", w.Code)
	}
	e.hook(func(*proto.ExecRequest) *proto.ExecReply { return &proto.ExecReply{ExitCode: 3} })
	if got := sample(100); !got.Options.ReadOnly {
		t.Fatal("lifting failed but is recorded as done")
	}
	e.hook(nil)
	if got := sample(100); got.Options.ReadOnly || e.execs(off) != 2 {
		t.Fatalf("not lifted: %+v", got.Options)
	}
	sample(100)
	if e.execs(off) != 2 {
		t.Fatal("lifted again")
	}
}

func TestOneDumpPerDatabase(t *testing.T) {
	e := newMinorEnv(t)
	ctx := context.Background()
	gate := make(chan struct{})
	e.hook(func(r *proto.ExecRequest) *proto.ExecReply {
		if isDump(r) {
			<-gate
		}
		return nil
	})
	var dbs []*store.Database
	for i := range 3 {
		db, _ := e.database(t, fmt.Sprintf("d%d", i), "dedicated", nil)
		dbs = append(dbs, db)
	}
	backup := func(db *store.Database) int {
		return do(t, e.h, "POST", "/api/v1/databases/"+db.ID+"/backups", e.tok["dev"], nil).Code
	}
	first := make(chan int, 2)
	for i := range maxTeamDumps {
		go func() { first <- backup(dbs[i]) }()
	}
	eventually(t, "two dumps", func() bool { return e.execs("pg_dump") == maxTeamDumps })
	if code := backup(dbs[0]); code != 409 {
		t.Errorf("second backup of a database = %d", code)
	}
	if code := backup(dbs[2]); code != 409 {
		t.Errorf("backup over the team's part = %d", code)
	}
	bs, _ := e.s.store.BackupsForDatabase(ctx, dbs[0].ID)
	if code := do(t, e.h, "POST", "/api/v1/databases/"+dbs[0].ID+"/backups/"+bs[0].ID+"/restore", e.tok["tadmin"], nil).Code; code != 409 {
		t.Errorf("restore during a backup = %d", code)
	}
	if code := do(t, e.h, "POST", "/api/v1/databases/"+dbs[0].ID+"/password", e.tok["tadmin"], nil).Code; code != 409 {
		t.Errorf("password change during a backup = %d", code)
	}
	close(gate)
	for range maxTeamDumps {
		if code := <-first; code != 201 {
			t.Errorf("backup = %d", code)
		}
	}
	if code := backup(dbs[0]); code != 201 {
		t.Errorf("backup after the first = %d", code)
	}
	bs, _ = e.s.store.BackupsForDatabase(ctx, dbs[0].ID)
	if len(bs) != 2 || bs[0].Path == bs[1].Path {
		t.Errorf("backups %+v", bs)
	}
	if backupStamp() == backupStamp() {
		t.Error("two backups of the same second share a name")
	}
}

func TestSlots(t *testing.T) {
	var l slots
	a, _ := l.take("a", 3, 2)
	if _, ok := l.take("a", 3, 2); !ok {
		t.Fatal("second slot refused")
	}
	if _, ok := l.take("a", 3, 2); ok {
		t.Fatal("a team got more than its part")
	}
	if _, ok := l.take("b", 3, 2); !ok {
		t.Fatal("another team was refused")
	}
	if _, ok := l.take("c", 3, 2); ok {
		t.Fatal("more slots than there are")
	}
	a()
	a() // once
	if _, ok := l.take("c", 3, 2); !ok {
		t.Fatal("a released slot is not free")
	}
	if _, ok := l.take("b", 3, 2); ok {
		t.Fatal("a slot was released twice")
	}
}

// A dump that hangs delays neither the loop nor the backups of others.
func TestScheduledBackupsDoNotBlock(t *testing.T) {
	e := newMinorEnv(t)
	ctx := context.Background()
	gate := make(chan struct{})
	defer close(gate)
	e.hook(func(r *proto.ExecRequest) *proto.ExecReply {
		if isDump(r) && r.ContainerID == "stuck-c" {
			<-gate
		}
		return nil
	})
	stuck, _ := e.database(t, "stuck", "dedicated", nil)
	other, _ := e.database(t, "other", "dedicated", nil)
	if _, err := e.s.store.Q(ctx).Exec(ctx, `UPDATE databases SET backup_schedule_hours=1, created_at=now()-interval '3 days'`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	e.s.runScheduledBackups(ctx)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the loop waited %s", d)
	}
	eventually(t, "the other backup", func() bool {
		bs, _ := e.s.store.BackupsForDatabase(ctx, other.ID)
		return len(bs) == 1 && bs[0].Status == "completed"
	})
	eventually(t, "the stuck dump", func() bool { return e.execs("stuck-c", "pg_dump") == 1 })
	e.s.runScheduledBackups(ctx) // the next minute
	time.Sleep(300 * time.Millisecond)
	if n := e.execs("pg_dump"); n != 2 {
		t.Fatalf("%d dumps started", n)
	}
	if bs, _ := e.s.store.BackupsForDatabase(ctx, stuck.ID); len(bs) != 1 || bs[0].Status != "running" {
		t.Fatalf("stuck: %+v", bs)
	}
}

func TestVolumeBackupsSkipAndBackOff(t *testing.T) {
	e := newMinorEnv(t)
	ctx := context.Background()
	s := e.s
	s.s3.Store(&s3.Config{Endpoint: "http://127.0.0.1:9", Bucket: "b", AccessKey: "k", SecretKey: "s"})
	archived := make(chan string, 10)
	if _, err := bus.Handle(s.nc, proto.AgentSubject(e.node.ID, proto.CmdArchive), func(_ context.Context, r *proto.ArchiveRequest) *proto.ArchiveReply {
		archived <- r.PauseContainer
		return &proto.ArchiveReply{Error: "disk full"}
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.nc.Flush()
	add := func(slug string, instance bool) *store.Service {
		t.Helper()
		svc, err := s.store.CreateService(ctx, &store.Service{ProjectID: e.proj.ID, Name: slug, Slug: slug, Type: model.TypeWeb,
			Source: model.ServiceSource{Kind: "image", Image: "app:1"}, NodeID: &e.node.ID,
			Spec: model.ServiceSpec{Image: "app:1", Replicas: 1, Volumes: []model.Volume{{Name: "data", Path: "/data"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.store.SetServiceStatus(ctx, svc.ID, model.StatusRunning); err != nil {
			t.Fatal(err)
		}
		if instance {
			if _, err := s.store.CreateInstance(ctx, &store.Instance{ServiceID: svc.ID, NodeID: e.node.ID, ContainerID: slug + "-c", Status: model.InstRunning}); err != nil {
				t.Fatal(err)
			}
		}
		return svc
	}
	add("none", false)
	first, second := add("first", true), add("second", true)
	next := func(want *store.Service) {
		t.Helper()
		s.volumeBackupTick(ctx)
		select {
		case got := <-archived:
			if got != want.Slug+"-c" {
				t.Fatalf("archived %s, want %s", got, want.Slug)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s was not backed up", want.Slug)
		}
		eventually(t, "the end of the backup", func() bool { return s.volumeBackupWaits(want.ID) })
	}
	next(first)
	next(second) // one at a time for a team; the service without an instance is passed over
	// Both failed: due again by the clock, but they wait.
	if _, err := s.store.Q(ctx).Exec(ctx, `DELETE FROM volume_backups`); err != nil {
		t.Fatal(err)
	}
	s.volumeBackupTick(ctx)
	select {
	case got := <-archived:
		t.Fatalf("%s was tried again at once", got)
	case <-time.After(300 * time.Millisecond):
	}
	s.volRetry = nil
	next(first)

	release, err := s.startVolumeBackup(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if code := do(t, e.h, "POST", "/api/v1/services/"+second.ID+"/volume-backups", e.tok["dev"], nil).Code; code != 409 {
		t.Errorf("second backup of the same volumes = %d", code)
	}
	release()
}

func TestRotateMainPassword(t *testing.T) {
	e := newMinorEnv(t)
	ctx := context.Background()
	s := e.s
	db, srv := e.database(t, "d1", "dedicated", nil)
	if _, err := s.store.Q(ctx).Exec(ctx, `UPDATE databases SET password_enc=$2 WHERE id=$1`, db.ID, s.box.MustEncrypt("old-secret")); err != nil {
		t.Fatal(err)
	}
	spec := func(id string) map[string]string {
		sv, err := s.store.ServiceByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return sv.Spec.Env
	}
	setEnv := func(id, k string) {
		t.Helper()
		if _, err := s.store.UpdateService(ctx, id, func(f *store.Service) error { f.Spec.Env = map[string]string{k: "old-secret"}; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	setEnv(srv.ID, "POSTGRES_PASSWORD")
	e.linked(t, db, "app")
	pool := e.linked(t, db, "pool")
	_ = s.store.UnlinkDatabase(ctx, pool.ID, db.ID)
	setEnv(pool.ID, "DB_PASSWORD")
	standby := e.linked(t, db, "standby")
	_ = s.store.UnlinkDatabase(ctx, standby.ID, db.ID)
	setEnv(standby.ID, "REPL_PASSWORD")
	if _, err := s.store.UpdateDatabaseOptions(ctx, db.ID, func(o *store.DBOptions) error {
		o.Pooler, o.PoolerServiceID, o.HA, o.ReplicaServiceID = true, pool.ID, true, standby.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tpl := e.linked(t, db, "tpl") // a template wrote the connection into its env
	_ = s.store.UnlinkDatabase(ctx, tpl.ID, db.ID)
	c, _, _ := s.dbCreds(ctx, db)
	_ = s.store.SetEnvVar(ctx, tpl.ID, "DB_HOST", s.box.MustEncrypt(c.Host))
	_ = s.store.SetEnvVar(ctx, tpl.ID, "DB_URL", s.box.MustEncrypt("postgres://d1:old-secret@"+c.Host))
	foreign := e.linked(t, db, "foreign") // the same words, another server
	_ = s.store.UnlinkDatabase(ctx, foreign.ID, db.ID)
	_ = s.store.SetEnvVar(ctx, foreign.ID, "SECRET", s.box.MustEncrypt("old-secret"))

	path := "/api/v1/databases/" + db.ID + "/password"
	for _, who := range []string{"dev", "viewer"} {
		if code := do(t, e.h, "POST", path, e.tok[who], nil).Code; code != 403 {
			t.Errorf("%s = %d", who, code)
		}
	}
	// A server that refuses keeps the password everywhere.
	e.hook(func(*proto.ExecRequest) *proto.ExecReply { return &proto.ExecReply{ExitCode: 1} })
	if code := do(t, e.h, "POST", path, e.tok["tadmin"], nil).Code; code != 500 {
		t.Errorf("failing server = %d", code)
	}
	if got, _ := s.store.DatabaseByID(ctx, db.ID); plainOf(t, s, got.PasswordEnc) != "old-secret" {
		t.Fatal("the row changed though the server did not")
	}
	e.hook(nil)
	before := len(e.agent.tlCopy())

	w := do(t, e.h, "POST", path, e.tok["tadmin"], nil)
	var out struct{ Username, Password, URL string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || len(out.Password) < 20 || !strings.Contains(out.URL, out.Password) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got, _ := s.store.DatabaseByID(ctx, db.ID)
	if p := plainOf(t, s, got.PasswordEnc); p != out.Password {
		t.Fatalf("stored %q", p)
	}
	env := func(id, k string) string {
		vars, _ := s.store.EnvVars(ctx, id)
		for _, v := range vars {
			if v.Key == k {
				return plainOf(t, s, v.ValueEnc)
			}
		}
		return ""
	}
	eventually(t, "the env of the template's service", func() bool { return strings.Contains(env(tpl.ID, "DB_URL"), out.Password) })
	if spec(srv.ID)["POSTGRES_PASSWORD"] != out.Password || spec(pool.ID)["DB_PASSWORD"] != out.Password || spec(standby.ID)["REPL_PASSWORD"] != out.Password {
		t.Error("a spec keeps the old password")
	}
	if env(foreign.ID, "SECRET") != "old-secret" {
		t.Error("an env var that has nothing to do with the database changed")
	}
	eventually(t, "restarts", func() bool {
		tl := e.agent.tlCopy()[before:]
		return at(tl, "stop app-c") >= 0 && at(tl, "stop pool-c") >= 0 && at(tl, "stop tpl-c") >= 0
	})
	tl := e.agent.tlCopy()[before:]
	if at(tl, "exec d1-c", "ALTER ROLE", out.Password) < 0 || at(tl, "exec standby-c", "primary_conninfo", out.Password) < 0 {
		t.Errorf("timeline %v", tl)
	}
	if at(tl, "stop d1-c") >= 0 || at(tl, "stop foreign-c") >= 0 {
		t.Error("a service was restarted for nothing")
	}
}

func TestPublicPortAllocation(t *testing.T) {
	e := newMinorEnv(t)
	ctx := context.Background()
	s := e.s
	s.cfg.DBPortMin, s.cfg.DBPortMax = 20000, 20002
	s.cfg.PublicURL = "https://paas.test"
	team2, err := s.store.CreateTeam(ctx, "t2", "t2", "", false)
	if err != nil {
		t.Fatal(err)
	}
	proj2, err := s.store.CreateProject(ctx, team2.ID, "p2", "p2")
	if err != nil {
		t.Fatal(err)
	}
	public := func(db *store.Database, on bool) (int, int) {
		t.Helper()
		w := do(t, e.h, "POST", "/api/v1/databases/"+db.ID+"/public", e.tok["root"], map[string]any{"enabled": on, "allowed_cidrs": []string{"192.0.2.0/24"}})
		var out struct {
			Port int `json:"public_port"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Port
	}
	a, _ := e.database(t, "a", "dedicated", nil)
	b, _ := e.database(t, "b", "dedicated", nil)
	other := func(name string) *store.Database {
		db, _ := e.database(t, name, "dedicated", nil)
		if _, err := s.store.Q(ctx).Exec(ctx, `UPDATE databases SET project_id=$2 WHERE id=$1`, db.ID, proj2.ID); err != nil {
			t.Fatal(err)
		}
		return db
	}
	x, y, z := other("x"), other("y"), other("z")
	want := func(db *store.Database, port int) {
		t.Helper()
		if code, got := public(db, true); code != 200 || got != port {
			t.Fatalf("%s got port %d (%d), want %d", db.Name, got, code, port)
		}
	}
	want(a, 20000)
	public(a, false)
	want(x, 20001) // not the one released just now
	want(a, 20000) // its own again
	public(a, false)
	want(y, 20002)
	want(b, 20000) // nothing else is left: a port of its own team
	public(b, false)
	want(z, 20000) // nor for the other team
	public(z, false)
	// After the quarantine it is a port like any other.
	if _, err := s.store.Q(ctx).Exec(ctx, `UPDATE released_public_ports SET released_at=now()-interval '31 days'`); err != nil {
		t.Fatal(err)
	}
	want(other("late"), 20000)
}

func TestSharedDatabasesHaveNoPublicPort(t *testing.T) {
	e := newMinorEnv(t)
	ctx := context.Background()
	s := e.s
	s.cfg.DBPortMin, s.cfg.DBPortMax = 20000, 20010
	s.cfg.PublicURL = "https://paas.test"
	db, srv := e.database(t, "s1", "shared", nil)
	body := map[string]any{"enabled": true, "allowed_cidrs": []string{"0.0.0.0/0"}}
	if code := do(t, e.h, "POST", "/api/v1/databases/"+db.ID+"/public", e.tok["tadmin"], body).Code; code != 409 {
		t.Errorf("enable = %d", code)
	}
	if _, err := s.store.UpdateDatabaseOptions(ctx, db.ID, func(o *store.DBOptions) error { o.PublicPort = 20000; return nil }); err != nil {
		t.Fatal(err)
	}
	if r := s.tcpRoutes(ctx, map[string][]string{srv.ID: {"10.0.0.9:5432"}}); len(r) != 0 {
		t.Errorf("routes %+v", r)
	}
	if code := do(t, e.h, "POST", "/api/v1/databases/"+db.ID+"/public", e.tok["tadmin"], map[string]any{"enabled": false}).Code; code != 200 {
		t.Errorf("disable = %d", code)
	}
	ded, dsrv := e.database(t, "d1", "dedicated", nil)
	if code := do(t, e.h, "POST", "/api/v1/databases/"+ded.ID+"/public", e.tok["tadmin"], body).Code; code != 200 {
		t.Errorf("dedicated = %d", code)
	}
	if r := s.tcpRoutes(ctx, map[string][]string{dsrv.ID: {"10.0.0.9:5432"}}); len(r) != 1 {
		t.Errorf("routes %+v", r)
	}
}
