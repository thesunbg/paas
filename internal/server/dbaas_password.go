package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/thesunbg/paas/internal/databases"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/util"
)

// The main password of a database is known to every developer of its team. It can
// be replaced, for example after somebody left: on the server, in the database's
// row, and wherever the platform itself put it (server and pooler specs, the
// standby, linked services, env vars written by templates, the DB studio).

// POST /api/v1/databases/{id}/password
func (s *Server) handleRotateDatabasePassword(w http.ResponseWriter, r *http.Request) {
	db, p := s.databaseFor(w, r, "admin")
	if db == nil {
		return
	}
	ctx := context.WithoutCancel(r.Context())
	unlock, ok := s.tryLock("db-" + db.ID)
	if !ok {
		writeError(w, 409, "another operation on this database is running: try again when it is done")
		return
	}
	// Sessions are closed and some servers restart: not under a backup or restore.
	unlockDump, ok := s.tryLock(dumpLock(db.ID))
	if !ok {
		unlock()
		writeError(w, 409, errBackupRunning.Error())
		return
	}
	release := func() { unlockDump(); unlock() }
	db, err := s.store.DatabaseByID(ctx, db.ID)
	if err != nil || dbBusy(db) || db.ServerServiceID == nil {
		release()
		writeError(w, 409, "the database is not ready")
		return
	}
	c, srv, err := s.dbCreds(ctx, db)
	if err != nil {
		release()
		writeError(w, 500, err.Error())
		return
	}
	pass := util.RandomPassword(24)
	if err := s.setMainPassword(ctx, db, c, srv, pass); err != nil {
		release()
		writeError(w, 500, "change the password: "+err.Error())
		return
	}
	u := currentUser(r)
	s.store.Audit(ctx, &u.ID, &p.TeamID, "database.password", db.Name)
	restart := db.Engine == databases.Redis || db.Engine == databases.Mongo
	if restart {
		_ = s.store.SetDatabaseStatus(ctx, db.ID, "upgrading", "")
	}
	go func() {
		defer release()
		msg := ""
		if err := s.spreadMainPassword(ctx, db, c, srv, restart); err != nil {
			slog.Warn("password change", "db", db.Name, "err", err)
			msg = "the password was changed, but: " + err.Error()
		}
		if restart || msg != "" {
			_ = s.store.SetDatabaseStatus(ctx, db.ID, "ready", msg)
		}
		s.restartLinked(ctx, db.ID)
	}()
	fresh := c // the goroutine still needs the old one
	fresh.Password = pass
	writeJSON(w, 200, map[string]any{"username": c.Username, "password": pass, "url": databases.URL(db.Engine, fresh), "restarting": restart})
}

// setMainPassword changes the password on the server and in the database's row, or
// in neither. c holds the old one; db is updated. Redis has it in its command line:
// there it changes with the restart that follows (spreadMainPassword).
func (s *Server) setMainPassword(ctx context.Context, db *store.Database, c databases.Credentials, srv *store.Service, pass string) error {
	exec := func(from databases.Credentials, to string) error {
		if db.Engine == databases.Redis {
			return nil
		}
		cmd, err := databases.SetMainPassword(db.Engine, db.Mode == "shared", from, to)
		if err != nil {
			return err
		}
		_, err = s.execOutput(ctx, srv.ID, cmd, time.Minute)
		return err
	}
	changed := c
	changed.Password = pass
	if err := exec(c, pass); err != nil {
		_ = exec(changed, c.Password) // it may have failed after the change; fails itself when before
		return err
	}
	enc := s.box.MustEncrypt(pass)
	if err := s.store.SetDatabasePassword(ctx, db.ID, enc); err != nil {
		if uerr := exec(changed, c.Password); uerr != nil {
			slog.Error("password change could not be undone on the server", "db", db.Name, "err", uerr)
		}
		return err
	}
	db.PasswordEnc = enc
	return nil
}

// spreadMainPassword brings what the platform runs with the old password (in c) to
// the new one (in db). Linked services are left to the caller.
func (s *Server) spreadMainPassword(ctx context.Context, db *store.Database, c databases.Credentials, srv *store.Service, restart bool) error {
	pass, err := s.box.Decrypt(db.PasswordEnc)
	if err != nil {
		return err
	}
	var errs []error
	switch {
	case restart:
		if err := s.applyServerSpec(ctx, db); err != nil {
			errs = append(errs, fmt.Errorf("restart the server: %w", err))
		}
	case db.Mode == "dedicated":
		// Read when the server initialises an empty volume; it keeps running as it is.
		if _, err := s.replaceSpecEnv(ctx, srv.ID, c.Password, pass); err != nil {
			errs = append(errs, fmt.Errorf("update the server: %w", err))
		}
	}
	if id := db.Options.ReplicaServiceID; id != "" {
		_, err := s.replaceSpecEnv(ctx, id, c.Password, pass)
		if err == nil {
			_, err = s.execOutput(ctx, id, databases.StandbyPassword(c, pass), 30*time.Second)
		}
		if err != nil {
			// It could not follow the primary any more: haTick makes a new one.
			slog.Warn("standby keeps the old password: replacing it", "db", db.Name, "err", err)
			s.removeStandby(ctx, db)
		}
	}
	if id := db.Options.PoolerServiceID; id != "" {
		pool, err := s.replaceSpecEnv(ctx, id, c.Password, pass)
		if err == nil {
			_, err = s.restartService(ctx, pool, nil)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("restart the pooler: %w", err))
		}
	}
	skip := map[string]bool{}
	if links, err := s.store.LinksForDatabase(ctx, db.ID); err == nil {
		for _, l := range links {
			skip[l.ServiceID] = true // the caller restarts them
		}
	}
	s.replaceEnv(ctx, s.passwordDependents(ctx, db, c), c.Password, pass, skip)
	if err := s.refreshStudio(ctx, db.ProjectID); err != nil {
		errs = append(errs, fmt.Errorf("update the DB studio: %w", err))
	}
	return errors.Join(errs...)
}

// replaceSpecEnv replaces a value in the env of a service's spec, for its next start.
func (s *Server) replaceSpecEnv(ctx context.Context, serviceID, old, fresh string) (*store.Service, error) {
	return s.store.UpdateService(ctx, serviceID, func(f *store.Service) error {
		for k, v := range f.Spec.Env {
			if v == old {
				f.Spec.Env[k] = fresh
			}
		}
		return nil
	})
}

// passwordDependents are the services of db's project whose env vars hold its main
// password and name its server (a restored copy of a database has the same
// password), written there when a template was installed.
func (s *Server) passwordDependents(ctx context.Context, db *store.Database, c databases.Credentials) []string {
	hosts := []string{c.Host}
	for _, id := range []string{*db.ServerServiceID, db.Options.PoolerServiceID} { // c.Host is an alias with a standby
		if id == "" {
			continue
		}
		if srv, err := s.store.ServiceByID(ctx, id); err == nil {
			if p, err := s.store.ProjectByID(ctx, srv.ProjectID); err == nil {
				hosts = append(hosts, internalHost(srv.Slug, p.Slug))
			}
		}
	}
	svcs, err := s.store.ServicesForProject(ctx, db.ProjectID)
	if err != nil {
		return nil
	}
	var ids []string
	for _, svc := range svcs {
		if svc.Type == model.TypeDatabase || svc.Spec.Role != "" {
			continue
		}
		vars, err := s.store.EnvVars(ctx, svc.ID)
		if err != nil {
			continue
		}
		hasPass, hasHost := false, false
		for _, v := range vars {
			if plain, err := s.box.Decrypt(v.ValueEnc); err == nil {
				hasPass = hasPass || strings.Contains(plain, c.Password)
				hasHost = hasHost || slices.ContainsFunc(hosts, func(h string) bool { return strings.Contains(plain, h) })
			}
		}
		if hasPass && hasHost {
			ids = append(ids, svc.ID)
		}
	}
	return ids
}

// refreshStudio gives a project's DB studio, if it has one, the current credentials.
func (s *Server) refreshStudio(ctx context.Context, projectID string) error {
	svcs, err := s.store.ServicesForProject(ctx, projectID)
	if err != nil {
		return err
	}
	for _, sv := range svcs {
		if sv.Spec.Role == roleStudio {
			p, err := s.store.ProjectByID(ctx, projectID)
			if err == nil {
				_, err = s.ensureStudio(ctx, p)
			}
			return err
		}
	}
	return nil
}
