package store

import (
	"bytes"
	"context"
	"os"
	"testing"
)

func TestReleasedPublicPorts(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	p := seedProject(t, st)
	setPort := func(id string, port int) {
		t.Helper()
		if _, err := st.UpdateDatabaseOptions(ctx, id, func(o *DBOptions) error { o.PublicPort = port; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	mk := func(name, mode string, port int) *Database {
		d, err := st.CreateDatabase(ctx, &Database{ProjectID: p.ID, Name: name, Engine: "postgres", Mode: mode, DBName: name, Username: name, SizePreset: "nano"})
		if err != nil {
			t.Fatal(err)
		}
		setPort(d.ID, port)
		return d
	}
	released := func() map[int]ReleasedPort {
		t.Helper()
		l, err := st.ReleasedPublicPorts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m := map[int]ReleasedPort{}
		for _, r := range l {
			m[r.Port] = r
		}
		return m
	}

	off, del, keep, last := mk("off", "dedicated", 1), mk("del", "dedicated", 2), mk("keep", "dedicated", 3), mk("last", "dedicated", 4)
	if _, err := st.UpdateDatabaseOptions(ctx, keep.ID, func(o *DBOptions) error { o.QuotaMB = 5; return nil }); err != nil {
		t.Fatal(err)
	}
	if r := released(); len(r) != 0 {
		t.Fatalf("released before any was given back: %v", r)
	}
	setPort(off.ID, 0)
	if err := st.DeleteDatabase(ctx, del.ID); err != nil {
		t.Fatal(err)
	}
	r := released()
	if len(r) != 2 || r[1].DatabaseID != off.ID || r[2].DatabaseID != del.ID || r[1].TeamID == nil || *r[1].TeamID != p.TeamID {
		t.Fatalf("released: %+v", r)
	}

	// The migration closes the ports of databases on shared servers, and remembers them too.
	shared := mk("shared", "shared", 5)
	body, err := os.ReadFile("migrations/038_databases.sql")
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndex(body, []byte("UPDATE databases"))
	if _, err := st.DB.Exec(ctx, string(body[i:])); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.DatabaseByID(ctx, shared.ID); got.Options.PublicPort != 0 {
		t.Errorf("the shared database keeps port %d", got.Options.PublicPort)
	}
	if got, _ := st.DatabaseByID(ctx, last.ID); got.Options.PublicPort != 4 {
		t.Error("a dedicated database lost its port")
	}

	// With its project gone a port is still remembered.
	if _, err := st.DB.Exec(ctx, `DELETE FROM projects WHERE id=$1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if r := released(); len(r) != 5 || r[4].DatabaseID != last.ID {
		t.Fatalf("after the project: %+v", r)
	}
}
