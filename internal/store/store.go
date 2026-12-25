// Package store is the PostgreSQL persistence layer of the control plane.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var ErrNotFound = errors.New("not found")

var (
	// ErrConflict: a compare-and-swap update kept losing to concurrent writers.
	ErrConflict = errors.New("concurrent update, try again")
	// ErrStale: the caller's If-Match version is not the current one.
	ErrStale = errors.New("this was changed elsewhere; reload and try again")
)

// casAttempts bounds the read-modify-write retries of UpdateService / UpdateDatabaseOptions.
const casAttempts = 5

type Store struct {
	DB *pgxpool.Pool

	// Every advisory lock of this process is held by one connection of its own, so
	// that waiting for locks never uses up the pool that the lock holders need.
	lockMu   sync.Mutex
	lockConn *pgx.Conn
	held     map[string]bool
}

func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 32
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	return &Store{DB: pool}, nil
}

func (s *Store) Close() {
	s.lockMu.Lock()
	if s.lockConn != nil {
		_ = s.lockConn.Close(context.Background())
		s.lockConn = nil
	}
	s.lockMu.Unlock()
	s.DB.Close()
}

// Migrate applies embedded migrations in lexical order, once each.
func (s *Store) Migrate(ctx context.Context) error {
	if _, err := s.DB.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		var exists bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE name=$1)`, name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, name)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func isConstraint(err error, name string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == name
}

func isNotNullViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23502"
}

// IsUniqueViolation reports whether err is a unique constraint violation.
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Settings.

func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.q(ctx).QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
	return v, notFound(err)
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.q(ctx).Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, key, value)
	return err
}

func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM settings WHERE key=$1`, key)
	return err
}

func (s *Store) Audit(ctx context.Context, userID, teamID *string, action, target string) {
	_, _ = s.q(ctx).Exec(ctx, `INSERT INTO audit_logs (user_id, team_id, action, target) VALUES ($1,$2,$3,$4)`, userID, teamID, action, target)
}

// AdvisoryLock takes a cluster-wide lock for key, polling until it is free. The
// returned function releases it. When ctx ends first the lock is not held: the
// caller's next query fails with the same ctx.
func (s *Store) AdvisoryLock(ctx context.Context, key string) func() {
	for {
		if release, ok := s.TryAdvisoryLock(ctx, key); ok {
			return release
		}
		select {
		case <-ctx.Done():
			return func() {}
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// TryAdvisoryLock makes a single attempt at the lock. For background loops, which
// must skip a busy key instead of queueing behind it.
func (s *Store) TryAdvisoryLock(ctx context.Context, key string) (func(), bool) {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if ctx.Err() != nil || s.held[key] {
		return nil, false
	}
	// Not ctx: cancelling a query closes the connection, and with it every lock.
	qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if s.lockConn == nil || s.lockConn.IsClosed() {
		conn, err := pgx.ConnectConfig(qctx, s.DB.Config().ConnConfig.Copy())
		if err != nil {
			return nil, false
		}
		s.lockConn = conn
	}
	conn := s.lockConn
	var ok bool
	if err := conn.QueryRow(qctx, `SELECT pg_try_advisory_lock(hashtext($1))`, key).Scan(&ok); err != nil || !ok {
		return nil, false
	}
	if s.held == nil {
		s.held = map[string]bool{}
	}
	s.held[key] = true
	return func() {
		s.lockMu.Lock()
		defer s.lockMu.Unlock()
		delete(s.held, key)
		if s.lockConn != conn || conn.IsClosed() {
			return // the lock went with its connection
		}
		qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = conn.Exec(qctx, `SELECT pg_advisory_unlock(hashtext($1))`, key)
	}, true
}
