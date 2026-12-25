package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/thesunbg/paas/internal/store"
)

// Backups write to the nodes' disks and can take an hour: a database (or a
// service's volumes) has one at a time, and the platform runs a few at once, of
// which one team gets only a part.

const (
	maxDumps, maxTeamDumps                 = 4, 2
	maxVolumeBackups, maxTeamVolumeBackups = 2, 1
)

var (
	errBackupRunning = errors.New("a backup or restore is already running: wait for it to finish")
	errBackupsBusy   = errors.New("too many backups are running: try again in a few minutes")
)

// backupRefused: the backup did not start and the same request can work later.
func backupRefused(err error) bool {
	return errors.Is(err, errBackupRunning) || errors.Is(err, errBackupsBusy)
}

// slots counts running jobs per team. The zero value is ready.
type slots struct {
	mu   sync.Mutex
	n    int
	team map[string]int
}

// take reserves a slot, or reports false when total or the team's part is used up.
func (l *slots) take(team string, total, perTeam int) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n >= total || l.team[team] >= perTeam {
		return nil, false
	}
	if l.team == nil {
		l.team = map[string]int{}
	}
	l.n++
	l.team[team]++
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.n--
		if l.team[team]--; l.team[team] == 0 {
			delete(l.team, team)
		}
	}), true
}

func dumpLock(dbID string) string { return "db-dump-" + dbID }

// startDump claims the right to dump db; wait: queue for it instead of failing with
// errBackupRunning or errBackupsBusy.
func (s *Server) startDump(ctx context.Context, db *store.Database, wait bool) (release func(), err error) {
	var unlock func()
	if wait {
		unlock = s.lock(dumpLock(db.ID))
	} else {
		var ok bool
		if unlock, ok = s.tryLock(dumpLock(db.ID)); !ok {
			return nil, errBackupRunning
		}
	}
	team := s.teamOfDatabase(ctx, db)
	for {
		if free, ok := s.dumps.take(team, maxDumps, maxTeamDumps); ok {
			return func() { free(); unlock() }, nil
		}
		if !wait {
			unlock()
			return nil, errBackupsBusy
		}
		select {
		case <-ctx.Done():
			unlock()
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// startVolumeBackup is startDump for the volumes of a service; it never waits.
func (s *Server) startVolumeBackup(ctx context.Context, svc *store.Service) (release func(), err error) {
	unlock, ok := s.tryLock("volume-backup-" + svc.ID)
	if !ok {
		return nil, errBackupRunning
	}
	team := ""
	if p, err := s.store.ProjectByID(ctx, svc.ProjectID); err == nil {
		team = p.TeamID
	}
	free, ok := s.volBackups.take(team, maxVolumeBackups, maxTeamVolumeBackups)
	if !ok {
		unlock()
		return nil, errBackupsBusy
	}
	return func() { free(); unlock() }, nil
}
