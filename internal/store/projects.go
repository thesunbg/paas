package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thesunbg/paas/internal/model"
)

type Project struct {
	ID        string    `json:"id"`
	TeamID    string    `json:"team_id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"`
	NetIndex  int       `json:"net_index"`
	CreatedAt time.Time `json:"created_at"`
}

const projectCols = `id, team_id, name, slug, net_index, created_at`

func scanProject(row pgx.Row) (*Project, error) {
	var p Project
	if err := row.Scan(&p.ID, &p.TeamID, &p.Name, &p.Slug, &p.NetIndex, &p.CreatedAt); err != nil {
		return nil, notFound(err)
	}
	return &p, nil
}

// netIndexCooldown keeps a deleted project's network index unused long enough for
// nodes that were offline at deletion to reconnect and stop its containers.
const netIndexCooldown = "24 hours"

// CreateProject allocates the lowest free network index (1..1021, see
// network.MaxProjects); concurrent creates that pick the same one retry.
func (s *Store) CreateProject(ctx context.Context, teamID, name, slug string) (*Project, error) {
	for attempt := 0; ; attempt++ {
		p, err := scanProject(s.q(ctx).QueryRow(ctx, `INSERT INTO projects (team_id, name, slug, net_index)
			SELECT $1, $2, $3, min(i) FROM generate_series(1, 1021) i
			WHERE i NOT IN (SELECT net_index FROM projects)
			  AND i NOT IN (SELECT net_index FROM net_index_released WHERE released_at > now() - interval '`+netIndexCooldown+`')
			RETURNING `+projectCols, teamID, name, slug))
		if err != nil && isNotNullViolation(err) {
			return nil, errors.New("no free project network: every slot is in use or cooling down")
		}
		if err != nil && attempt < 5 && isConstraint(err, "projects_net_index_key") {
			continue
		}
		return p, err
	}
}

func (s *Store) ProjectByID(ctx context.Context, id string) (*Project, error) {
	return scanProject(s.q(ctx).QueryRow(ctx, `SELECT `+projectCols+` FROM projects WHERE id=$1`, id))
}

func (s *Store) ProjectBySlug(ctx context.Context, teamID, slug string) (*Project, error) {
	return scanProject(s.q(ctx).QueryRow(ctx, `SELECT `+projectCols+` FROM projects WHERE team_id=$1 AND slug=$2`, teamID, slug))
}

func (s *Store) ProjectsForTeam(ctx context.Context, teamID string) ([]Project, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+projectCols+` FROM projects WHERE team_id=$1 ORDER BY created_at`, teamID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Project, error) {
		p, err := scanProject(r)
		if err != nil {
			return Project{}, err
		}
		return *p, nil
	})
}

// RenameProject changes the display name; the slug (used in domains and
// internal DNS names) stays.
func (s *Store) RenameProject(ctx context.Context, id, name string) (*Project, error) {
	return scanProject(s.q(ctx).QueryRow(ctx, `UPDATE projects SET name=$2 WHERE id=$1 RETURNING `+projectCols, id, name))
}

func (s *Store) DeleteProject(ctx context.Context, id string) error {
	_, err := s.q(ctx).Exec(ctx, `WITH d AS (DELETE FROM projects WHERE id=$1 RETURNING net_index)
		INSERT INTO net_index_released (net_index) SELECT net_index FROM d
		ON CONFLICT (net_index) DO UPDATE SET released_at = now()`, id)
	return err
}

// Services.

type Service struct {
	ID                  string              `json:"id"`
	ProjectID           string              `json:"project_id"`
	Name                string              `json:"name"`
	Slug                string              `json:"slug"`
	Type                string              `json:"type"`
	Source              model.ServiceSource `json:"source"`
	Build               model.BuildConfig   `json:"build"`
	Spec                model.ServiceSpec   `json:"spec"`
	GitTokenEnc         string              `json:"-"`
	Version             int64               `json:"version"` // bumped by UpdateService
	HasGitToken         bool                `json:"has_git_token"`
	WebhookSecret       string              `json:"-"`
	NodeID              *string             `json:"node_id"`
	CurrentDeploymentID *string             `json:"current_deployment_id"`
	ParentID            *string             `json:"parent_id"`
	PreviewPR           *int                `json:"preview_pr"`
	Status              string              `json:"status"`
	LastRequestAt       *time.Time          `json:"last_request_at"`
	CreatedAt           time.Time           `json:"created_at"`
	UpdatedAt           time.Time           `json:"updated_at"`
}

const serviceCols = `id, project_id, name, slug, type, source, build, spec, git_token_enc, webhook_secret, node_id, current_deployment_id, parent_id, preview_pr, status, last_request_at, version, created_at, updated_at`

func scanService(row pgx.Row) (*Service, error) {
	var s Service
	err := row.Scan(&s.ID, &s.ProjectID, &s.Name, &s.Slug, &s.Type, &s.Source, &s.Build, &s.Spec, &s.GitTokenEnc,
		&s.WebhookSecret, &s.NodeID, &s.CurrentDeploymentID, &s.ParentID, &s.PreviewPR, &s.Status, &s.LastRequestAt, &s.Version, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	s.HasGitToken = s.GitTokenEnc != ""
	return &s, nil
}

func collectServices(rows pgx.Rows, err error) ([]Service, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Service, error) {
		s, err := scanService(r)
		if err != nil {
			return Service{}, err
		}
		return *s, nil
	})
}

func (s *Store) CreateService(ctx context.Context, svc *Service) (*Service, error) {
	return scanService(s.q(ctx).QueryRow(ctx, `INSERT INTO services (project_id, name, slug, type, source, build, spec, git_token_enc, webhook_secret, node_id, parent_id, preview_pr)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING `+serviceCols,
		svc.ProjectID, svc.Name, svc.Slug, svc.Type, svc.Source, svc.Build, svc.Spec, svc.GitTokenEnc, svc.WebhookSecret, svc.NodeID, svc.ParentID, svc.PreviewPR))
}

// UpdateService applies fn to the current row and writes the result only if nobody
// changed it meanwhile (compare-and-swap on version); otherwise it re-reads and runs
// fn again, so fn must only apply its own delta to the value it is given. An error
// from fn aborts and is returned as is (ErrStale for a failed If-Match check).
func (s *Store) UpdateService(ctx context.Context, id string, fn func(*Service) error) (*Service, error) {
	for range casAttempts {
		svc, err := s.ServiceByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := fn(svc); err != nil {
			return nil, err
		}
		next, err := scanService(s.q(ctx).QueryRow(ctx, `UPDATE services SET name=$2, source=$3, build=$4, spec=$5, git_token_enc=$6, version=version+1, updated_at=now()
			WHERE id=$1 AND version=$7 RETURNING `+serviceCols,
			id, svc.Name, svc.Source, svc.Build, svc.Spec, svc.GitTokenEnc, svc.Version))
		if errors.Is(err, ErrNotFound) {
			continue // lost the race (or the row is gone: the next ServiceByID says so)
		}
		return next, err
	}
	return nil, ErrConflict
}

func (s *Store) ServiceByID(ctx context.Context, id string) (*Service, error) {
	return scanService(s.q(ctx).QueryRow(ctx, `SELECT `+serviceCols+` FROM services WHERE id=$1`, id))
}

func (s *Store) ServicesForProject(ctx context.Context, projectID string) ([]Service, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+serviceCols+` FROM services WHERE project_id=$1 ORDER BY created_at`, projectID)
	return collectServices(rows, err)
}

func (s *Store) AllServices(ctx context.Context) ([]Service, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+serviceCols+` FROM services ORDER BY created_at`)
	return collectServices(rows, err)
}

// SetWebhookSecret replaces the secret that signs a service's webhooks.
func (s *Store) SetWebhookSecret(ctx context.Context, id, secret string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE services SET webhook_secret=$2, updated_at=now() WHERE id=$1`, id, secret)
	return err
}

func (s *Store) SetServiceStatus(ctx context.Context, id, status string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE services SET status=$2, updated_at=now() WHERE id=$1`, id, status)
	return err
}

func (s *Store) SetServiceCurrentDeployment(ctx context.Context, id, deploymentID, status string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE services SET current_deployment_id=$2, status=$3, updated_at=now() WHERE id=$1`, id, deploymentID, status)
	return err
}

func (s *Store) SetServiceNode(ctx context.Context, id string, nodeID *string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE services SET node_id=$2 WHERE id=$1`, id, nodeID)
	return err
}

func (s *Store) TouchServiceRequest(ctx context.Context, id string, at time.Time) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE services SET last_request_at=GREATEST(COALESCE(last_request_at, $2), $2) WHERE id=$1`, id, at)
	return err
}

func (s *Store) DeleteService(ctx context.Context, id string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM services WHERE id=$1`, id)
	return err
}

// Env vars.

type EnvVar struct {
	Key      string `json:"key"`
	ValueEnc string `json:"-"`
}

func (s *Store) EnvVars(ctx context.Context, serviceID string) ([]EnvVar, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT key, value_enc FROM env_vars WHERE service_id=$1 ORDER BY key`, serviceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (EnvVar, error) {
		var e EnvVar
		err := r.Scan(&e.Key, &e.ValueEnc)
		return e, err
	})
}

func (s *Store) SetEnvVar(ctx context.Context, serviceID, key, valueEnc string) error {
	_, err := s.q(ctx).Exec(ctx, `INSERT INTO env_vars (service_id, key, value_enc) VALUES ($1,$2,$3)
		ON CONFLICT (service_id, key) DO UPDATE SET value_enc=EXCLUDED.value_enc`, serviceID, key, valueEnc)
	return err
}

func (s *Store) DeleteEnvVar(ctx context.Context, serviceID, key string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM env_vars WHERE service_id=$1 AND key=$2`, serviceID, key)
	return err
}

// Domains.

// ErrHostnameTaken: another service holds the hostname and has proven it.
var ErrHostnameTaken = errors.New("domain already in use")

type Domain struct {
	ID          string `json:"id"`
	ServiceID   string `json:"service_id"`
	Hostname    string `json:"hostname"`
	IsGenerated bool   `json:"is_generated"`
	Verified    bool   `json:"verified"`
	Published   bool   `json:"published"`
	// TXTName and TXTValue are the DNS record that proves an unverified hostname.
	TXTName   string    `json:"txt_name,omitempty"`
	TXTValue  string    `json:"txt_value,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Served reports whether the edge proxies answer for the hostname.
func (d *Domain) Served() bool { return d.Verified && d.Published }

// AddDomain adds a hostname that needs no proof (generated, or added by an administrator).
func (s *Store) AddDomain(ctx context.Context, serviceID, host string, generated bool) (*Domain, error) {
	return s.CreateDomain(ctx, Domain{ServiceID: serviceID, Hostname: host, IsGenerated: generated, Verified: true, Published: true})
}

// CreateDomain inserts a hostname. A verified one replaces the unverified claims on it;
// ErrHostnameTaken when a verified one exists (or the service already has the name).
func (s *Store) CreateDomain(ctx context.Context, d Domain) (*Domain, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		if d.Verified {
			if _, err := tx.Exec(ctx, `DELETE FROM domains WHERE hostname=lower($1) AND verified_at IS NULL`, d.Hostname); err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, `INSERT INTO domains (service_id, hostname, is_generated, published, verified_at)
			SELECT $1, lower($2), $3, $4, CASE WHEN $5 THEN now() END
			WHERE $5 OR NOT EXISTS (SELECT 1 FROM domains WHERE hostname=lower($2) AND verified_at IS NOT NULL)
			RETURNING id`, d.ServiceID, d.Hostname, d.IsGenerated, d.Published, d.Verified).Scan(&id)
	})
	if errors.Is(err, pgx.ErrNoRows) || IsUniqueViolation(err) {
		return nil, ErrHostnameTaken
	}
	if err != nil {
		return nil, err
	}
	return s.DomainByID(ctx, id)
}

// VerifyDomain records that a hostname was proven and drops the other claims on it.
func (s *Store) VerifyDomain(ctx context.Context, id string) error {
	err := pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		var host string
		if err := tx.QueryRow(ctx, `UPDATE domains SET verified_at=COALESCE(verified_at, now()) WHERE id=$1 RETURNING hostname`, id).Scan(&host); err != nil {
			return notFound(err)
		}
		_, err := tx.Exec(ctx, `DELETE FROM domains WHERE hostname=$1 AND verified_at IS NULL`, host)
		return err
	})
	if IsUniqueViolation(err) {
		return ErrHostnameTaken
	}
	return err
}

// HostnameTaken reports whether a verified domain holds the hostname.
func (s *Store) HostnameTaken(ctx context.Context, host string) (bool, error) {
	var taken bool
	err := s.q(ctx).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM domains WHERE hostname=lower($1) AND verified_at IS NOT NULL)`, host).Scan(&taken)
	return taken, err
}

// PublishDomains starts serving the hostnames reserved for a service.
func (s *Store) PublishDomains(ctx context.Context, serviceID string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE domains SET published=true WHERE service_id=$1`, serviceID)
	return err
}

func (s *Store) DomainByID(ctx context.Context, id string) (*Domain, error) {
	list, err := s.queryDomains(ctx, `WHERE d.id=$1 ORDER BY d.created_at`, id)
	if err == nil && len(list) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &list[0], nil
}

func (s *Store) DomainsForService(ctx context.Context, serviceID string) ([]Domain, error) {
	return s.queryDomains(ctx, `WHERE d.service_id=$1 ORDER BY d.created_at, d.id`, serviceID)
}

func (s *Store) AllDomains(ctx context.Context) ([]Domain, error) {
	return s.queryDomains(ctx, `ORDER BY d.created_at`)
}

// UnverifiedDomains returns up to limit recent claims that still wait for their DNS record,
// in random order so that each gets its turn.
func (s *Store) UnverifiedDomains(ctx context.Context, limit int) ([]Domain, error) {
	return s.queryDomains(ctx, `WHERE d.verified_at IS NULL AND d.created_at > now() - interval '7 days' ORDER BY random() LIMIT $1`, limit)
}

func (s *Store) queryDomains(ctx context.Context, tail string, args ...any) ([]Domain, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT d.id, d.service_id, d.hostname, d.is_generated, d.verified_at IS NOT NULL, d.published, t.domain_token, d.created_at
		FROM domains d JOIN services sv ON sv.id=d.service_id JOIN projects p ON p.id=sv.project_id JOIN teams t ON t.id=p.team_id `+tail, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Domain, error) {
		var d Domain
		var token string
		err := r.Scan(&d.ID, &d.ServiceID, &d.Hostname, &d.IsGenerated, &d.Verified, &d.Published, &token, &d.CreatedAt)
		if !d.Verified {
			d.TXTName, d.TXTValue = "_paas."+d.Hostname, "paas-verify="+token
		}
		return d, err
	})
}

func (s *Store) DeleteDomain(ctx context.Context, serviceID, id string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM domains WHERE service_id=$1 AND id=$2`, serviceID, id)
	return err
}

func (s *Store) PreviewsOf(ctx context.Context, parentID string) ([]Service, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+serviceCols+` FROM services WHERE parent_id=$1 ORDER BY preview_pr`, parentID)
	return collectServices(rows, err)
}

func (s *Store) PreviewFor(ctx context.Context, parentID string, pr int) (*Service, error) {
	return scanService(s.q(ctx).QueryRow(ctx, `SELECT `+serviceCols+` FROM services WHERE parent_id=$1 AND preview_pr=$2`, parentID, pr))
}
