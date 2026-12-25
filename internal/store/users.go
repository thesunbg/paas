package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type User struct {
	ID           string `json:"id"`
	Email        string `json:"email"`
	Name         string `json:"name"`
	PasswordHash string `json:"-"`
	IsAdmin      bool   `json:"is_admin"`
	TOTPEnabled  bool   `json:"totp_enabled"`
	TOTPSecret   string `json:"-"`
	GitHubID     int64  `json:"-"`
	GitHubLogin  string `json:"github_login,omitempty"`
	// EmailVerified: the holder has proven to own Email (see migration 036).
	EmailVerified bool      `json:"email_verified"`
	CreatedAt     time.Time `json:"created_at"`
}

const userCols = `id, email, name, password_hash, is_admin, totp_enabled, totp_secret_enc, COALESCE(github_id, 0), COALESCE(github_login, ''), email_verified, created_at`

func scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.IsAdmin, &u.TOTPEnabled, &u.TOTPSecret, &u.GitHubID, &u.GitHubLogin, &u.EmailVerified, &u.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &u, nil
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.q(ctx).QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) CreateUser(ctx context.Context, email, name, hash string, admin bool) (*User, error) {
	return scanUser(s.q(ctx).QueryRow(ctx, `INSERT INTO users (email, name, password_hash, is_admin) VALUES (lower($1),$2,$3,$4) RETURNING `+userCols, email, name, hash, admin))
}

func (s *Store) UserByEmail(ctx context.Context, email string) (*User, error) {
	return scanUser(s.q(ctx).QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE email=lower($1)`, email))
}

func (s *Store) UserByID(ctx context.Context, id string) (*User, error) {
	return scanUser(s.q(ctx).QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1`, id))
}

func (s *Store) UpdatePassword(ctx context.Context, id, hash string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE users SET password_hash=$2 WHERE id=$1`, id, hash)
	return err
}

// ChangePassword replaces the password the holder proved to know, unless it (or the
// session they are using) was replaced meanwhile: then it returns ErrConflict.
func (s *Store) ChangePassword(ctx context.Context, id, sessionHash, oldHash, hash string) error {
	tag, err := s.q(ctx).Exec(ctx, `UPDATE users SET password_hash=$3 WHERE id=$1 AND password_hash=$2
		AND EXISTS (SELECT 1 FROM sessions WHERE token_hash=$4 AND user_id=$1 AND expires_at > now())`, id, oldHash, hash, sessionHash)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return err
}

// VerifyEmail records that the account's holder owns its email address.
func (s *Store) VerifyEmail(ctx context.Context, id string) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE users SET email_verified=true WHERE id=$1`, id)
	return err
}

// ClaimUser gives an account to the proven owner of its email address: everything
// that let whoever registered it sign in goes (password, second factor, sessions, API
// tokens, linked identities), and the address counts as verified.
func (s *Store) ClaimUser(ctx context.Context, id, passwordHash string) error {
	return pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		for _, q := range []string{
			`DELETE FROM sessions WHERE user_id=$1`,
			`DELETE FROM api_tokens WHERE user_id=$1`,
			`DELETE FROM oidc_identities WHERE user_id=$1`,
			`DELETE FROM oidc_logins WHERE link_user_id=$1`,
		} {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2, totp_secret_enc='', totp_enabled=false,
			github_id=NULL, github_login=NULL, email_verified=true WHERE id=$1`, id, passwordHash)
		return err
	})
}

// DeleteAllSessions signs everyone out of the dashboard (API tokens stay).
func (s *Store) DeleteAllSessions(ctx context.Context) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM sessions`)
	return err
}

// Sessions.

// SignIn says how a session was opened: it ends when that way in is taken away.
type SignIn struct {
	Method     string // "" password, "github", "oidc"
	ProviderID string // of an "oidc" sign-in
}

// CreateSession opens a session for u, unless the password changed since u was read
// (ErrConflict): a reset ends every session, also those being opened.
func (s *Store) CreateSession(ctx context.Context, tokenHash string, u *User, how SignIn, expires time.Time) error {
	tag, err := s.q(ctx).Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at, method, provider_id)
		SELECT $1, id, $3, $5, NULLIF($6,'')::uuid FROM users WHERE id=$2 AND password_hash=$4 FOR SHARE`,
		tokenHash, u.ID, expires, u.PasswordHash, how.Method, how.ProviderID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return err
}

// EndSignIns closes the user's sessions that were opened with how, except keep.
func (s *Store) EndSignIns(ctx context.Context, userID string, how SignIn, keep string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM sessions WHERE user_id=$1 AND method=$2 AND provider_id IS NOT DISTINCT FROM NULLIF($3,'')::uuid AND token_hash <> $4`,
		userID, how.Method, how.ProviderID, keep)
	return err
}

// UnlinkIdentities removes every external account the user signs in with.
func (s *Store) UnlinkIdentities(ctx context.Context, userID string) error {
	return pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM oidc_identities WHERE user_id=$1`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM oidc_logins WHERE link_user_id=$1`, userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE users SET github_unlinked = github_unlinked OR github_id IS NOT NULL, github_id=NULL, github_login=NULL WHERE id=$1`, userID)
		return err
	})
}

func (s *Store) UserBySession(ctx context.Context, tokenHash string) (*User, error) {
	return scanUser(s.q(ctx).QueryRow(ctx, `SELECT u.id, u.email, u.name, u.password_hash, u.is_admin, u.totp_enabled, u.totp_secret_enc, COALESCE(u.github_id, 0), COALESCE(u.github_login, ''), u.email_verified, u.created_at
		FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.token_hash=$1 AND s.expires_at > now()`, tokenHash))
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM sessions WHERE token_hash=$1`, tokenHash)
	return err
}

// RevokeCredentials drops a user's API tokens and every session except keepSessionHash ("" keeps none).
func (s *Store) RevokeCredentials(ctx context.Context, userID, keepSessionHash string) error {
	tx, err := s.q(ctx).Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1 AND token_hash <> $2`, userID, keepSessionHash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM api_tokens WHERE user_id=$1`, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) PurgeExpiredSessions(ctx context.Context) {
	_, _ = s.q(ctx).Exec(ctx, `DELETE FROM sessions WHERE expires_at < now()`)
}

// API tokens.

type APIToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	LastUsedAt *time.Time `json:"last_used_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// CreateAPIToken mints a token for the holder of a session, or returns ErrNotFound when
// that session ended. The row lock makes a revocation wait for this insert, so that it
// removes the new token too.
func (s *Store) CreateAPIToken(ctx context.Context, sessionHash, name, tokenHash string) (*APIToken, error) {
	var t APIToken
	err := s.q(ctx).QueryRow(ctx, `WITH holder AS (SELECT user_id FROM sessions WHERE token_hash=$1 AND expires_at > now() FOR UPDATE)
		INSERT INTO api_tokens (user_id, name, token_hash) SELECT user_id, $2, $3 FROM holder RETURNING id, name, last_used_at, created_at`,
		sessionHash, name, tokenHash).Scan(&t.ID, &t.Name, &t.LastUsedAt, &t.CreatedAt)
	return &t, notFound(err)
}

func (s *Store) ListAPITokens(ctx context.Context, userID string) ([]APIToken, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT id, name, last_used_at, created_at FROM api_tokens WHERE user_id=$1 ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (APIToken, error) {
		var t APIToken
		err := r.Scan(&t.ID, &t.Name, &t.LastUsedAt, &t.CreatedAt)
		return t, err
	})
}

func (s *Store) DeleteAPIToken(ctx context.Context, userID, id string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM api_tokens WHERE user_id=$1 AND id=$2`, userID, id)
	return err
}

func (s *Store) UserByAPIToken(ctx context.Context, tokenHash string) (*User, error) {
	u, err := scanUser(s.q(ctx).QueryRow(ctx, `UPDATE api_tokens t SET last_used_at=now() FROM users u
		WHERE t.token_hash=$1 AND u.id=t.user_id
		RETURNING u.id, u.email, u.name, u.password_hash, u.is_admin, u.totp_enabled, u.totp_secret_enc, COALESCE(u.github_id, 0), COALESCE(u.github_login, ''), u.email_verified, u.created_at`, tokenHash))
	return u, err
}

// Teams.

type Team struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"`
	Role      string    `json:"role,omitempty"`
	IsSystem  bool      `json:"-"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) CreateTeam(ctx context.Context, name, slug, ownerID string, system bool) (*Team, error) {
	var t Team
	err := pgx.BeginFunc(ctx, s.q(ctx), func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO teams (name, slug, is_system) VALUES ($1,$2,$3) RETURNING id, name, slug, is_system, created_at`,
			name, slug, system).Scan(&t.ID, &t.Name, &t.Slug, &t.IsSystem, &t.CreatedAt); err != nil {
			return err
		}
		if ownerID != "" {
			t.Role = "owner"
			_, err := tx.Exec(ctx, `INSERT INTO memberships (team_id, user_id, role) VALUES ($1,$2,'owner')`, t.ID, ownerID)
			return err
		}
		return nil
	})
	return &t, err
}

func (s *Store) TeamsForUser(ctx context.Context, userID string) ([]Team, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT t.id, t.name, t.slug, m.role, t.is_system, t.created_at FROM teams t
		JOIN memberships m ON m.team_id=t.id WHERE m.user_id=$1 AND NOT t.is_system ORDER BY t.created_at`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Team, error) {
		var t Team
		err := r.Scan(&t.ID, &t.Name, &t.Slug, &t.Role, &t.IsSystem, &t.CreatedAt)
		return t, err
	})
}

// MemberRole returns the user's role in the team, or ErrNotFound.
func (s *Store) MemberRole(ctx context.Context, teamID, userID string) (string, error) {
	var role string
	err := s.q(ctx).QueryRow(ctx, `SELECT role FROM memberships WHERE team_id=$1 AND user_id=$2`, teamID, userID).Scan(&role)
	return role, notFound(err)
}

func (s *Store) SystemTeam(ctx context.Context) (*Team, error) {
	var t Team
	err := s.q(ctx).QueryRow(ctx, `SELECT id, name, slug, is_system, created_at FROM teams WHERE is_system LIMIT 1`).
		Scan(&t.ID, &t.Name, &t.Slug, &t.IsSystem, &t.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &t, nil
}

type Member struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"`
}

func (s *Store) TeamMembers(ctx context.Context, teamID string) ([]Member, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT u.id, u.email, u.name, m.role FROM memberships m JOIN users u ON u.id=m.user_id WHERE m.team_id=$1 ORDER BY m.created_at`, teamID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Member, error) {
		var m Member
		err := r.Scan(&m.UserID, &m.Email, &m.Name, &m.Role)
		return m, err
	})
}

func (s *Store) AddMember(ctx context.Context, teamID, userID, role string) error {
	_, err := s.q(ctx).Exec(ctx, `INSERT INTO memberships (team_id, user_id, role) VALUES ($1,$2,$3)
		ON CONFLICT (team_id, user_id) DO UPDATE SET role=EXCLUDED.role`, teamID, userID, role)
	return err
}

func (s *Store) RemoveMember(ctx context.Context, teamID, userID string) error {
	_, err := s.q(ctx).Exec(ctx, `DELETE FROM memberships WHERE team_id=$1 AND user_id=$2`, teamID, userID)
	return err
}

func (s *Store) SetTOTP(ctx context.Context, userID, secretEnc string, enabled bool) error {
	_, err := s.q(ctx).Exec(ctx, `UPDATE users SET totp_secret_enc=$2, totp_enabled=$3 WHERE id=$1`, userID, secretEnc, enabled)
	return err
}

// ConsumeTOTPStep records step as used; false if that step or a later one was already accepted.
func (s *Store) ConsumeTOTPStep(ctx context.Context, userID string, step int64) (bool, error) {
	tag, err := s.q(ctx).Exec(ctx, `UPDATE users SET totp_last_step=$2 WHERE id=$1 AND totp_last_step < $2`, userID, step)
	return tag.RowsAffected() == 1, err
}

func (s *Store) UserByGitHubID(ctx context.Context, id int64) (*User, error) {
	return scanUser(s.q(ctx).QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE github_id=$1`, id))
}

// LinkGitHub attaches (or with id 0 detaches) a GitHub account.
func (s *Store) LinkGitHub(ctx context.Context, userID string, id int64, login string) error {
	if id == 0 {
		_, err := s.q(ctx).Exec(ctx, `UPDATE users SET github_id=NULL, github_login=NULL, github_unlinked=true WHERE id=$1`, userID)
		return err
	}
	_, err := s.q(ctx).Exec(ctx, `UPDATE users SET github_id=$2, github_login=$3, github_unlinked=false WHERE id=$1`, userID, id, login)
	return err
}

// UserSummary is a user with the number of teams they belong to (admin listing).
type UserSummary struct {
	User
	Teams int `json:"teams"`
}

func (s *Store) ListUsers(ctx context.Context) ([]UserSummary, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT `+userCols+`, (SELECT count(*) FROM memberships m WHERE m.user_id=users.id) FROM users ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserSummary{}
	for rows.Next() {
		var u UserSummary
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.PasswordHash, &u.IsAdmin, &u.TOTPEnabled, &u.TOTPSecret, &u.GitHubID, &u.GitHubLogin, &u.EmailVerified, &u.CreatedAt, &u.Teams); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// UpdateUser changes what is given (nil: left alone). byAdmin must still be an administrator.
func (s *Store) UpdateUser(ctx context.Context, id string, name *string, admin *bool, byAdmin string) error {
	tag, err := s.q(ctx).Exec(ctx, `UPDATE users SET name=COALESCE($2, name), is_admin=COALESCE($3, is_admin)
		WHERE id=$1 AND EXISTS (SELECT 1 FROM users a WHERE a.id=$4 AND a.is_admin)`, id, name, admin, byAdmin)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// MayAutoLinkGitHub reports whether a GitHub account with the same verified address may
// be connected without asking: not to administrators, over another one, or after the
// holder disconnected it.
func (s *Store) MayAutoLinkGitHub(ctx context.Context, userID string) (bool, error) {
	var ok bool
	err := s.q(ctx).QueryRow(ctx, `SELECT NOT is_admin AND github_id IS NULL AND NOT github_unlinked FROM users WHERE id=$1`, userID).Scan(&ok)
	return ok, notFound(err)
}

// OrphanedTeams lists the teams with projects that only this user belongs to.
func (s *Store) OrphanedTeams(ctx context.Context, userID string) ([]Team, error) {
	rows, err := s.q(ctx).Query(ctx, `SELECT t.id, t.name, t.slug, t.created_at FROM teams t JOIN memberships m ON m.team_id=t.id AND m.user_id=$1
		WHERE NOT t.is_system AND NOT EXISTS (SELECT 1 FROM memberships o WHERE o.team_id=t.id AND o.user_id<>$1)
		AND EXISTS (SELECT 1 FROM projects p WHERE p.team_id=t.id) ORDER BY t.created_at`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Team, error) {
		var t Team
		err := r.Scan(&t.ID, &t.Name, &t.Slug, &t.CreatedAt)
		return t, err
	})
}
