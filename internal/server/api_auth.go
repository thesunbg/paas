package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/totp"
	"github.com/thesunbg/paas/internal/util"
)

const sessionTTL = 30 * 24 * time.Hour

var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not-a-real-password"), bcrypt.DefaultCost)

func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.CountUsers(r.Context())
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	signup, _ := s.store.GetSetting(r.Context(), settingAllowSignup)
	_, ghErr := s.githubApp(r.Context())
	sso := []map[string]string{}
	if n > 0 {
		sso = s.ssoButtons(r.Context())
	}
	writeJSON(w, 200, map[string]any{"needs_setup": n == 0, "allow_signup": signup == "true", "base_domain": s.cfg.BaseDomain, "github_login": ghErr == nil && n > 0,
		"sso": sso})
}

type credentialsInput struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
	Code     string `json:"code"`        // two-factor code
	Setup    string `json:"setup_token"` // first account of an installation
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var in credentialsInput
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	if _, err := mail.ParseAddress(in.Email); err != nil {
		writeError(w, 400, "invalid email")
		return
	}
	if len(in.Password) < 8 {
		writeError(w, 400, "password must be at least 8 characters")
		return
	}
	n, err := s.store.CountUsers(r.Context())
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	first := n == 0
	if first {
		// Whoever reaches a new installation first is not necessarily who installed it.
		key := "setup|" + clientAddr(r)
		if !loginGuard.allowed(key, maxPerEmailIP) {
			writeError(w, 429, "too many failed attempts; try again in 15 minutes")
			return
		}
		want, err := s.setupToken(r.Context())
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(in.Setup)), []byte(want)) != 1 {
			loginGuard.fail(key)
			writeJSON(w, 403, map[string]any{"setup_token": true, "error": "the setup token is wrong or missing: the installer printed it, and it is in " + s.setupTokenFile() + " on the server"})
			return
		}
		release := s.store.AdvisoryLock(r.Context(), "register")
		defer release()
		if n, err := s.store.CountUsers(r.Context()); err != nil || n > 0 {
			writeError(w, 409, "the first account was just created; sign in")
			return
		}
	} else {
		signup, _ := s.store.GetSetting(r.Context(), settingAllowSignup)
		if signup != "true" {
			writeError(w, 403, "registration is closed; ask an administrator to invite you")
			return
		}
		if p := s.ssoEnforced(r.Context(), in.Email); p != nil {
			writeError(w, 403, fmt.Sprintf("accounts for %s addresses are created by signing in with %s", emailDomain(in.Email), p.Name))
			return
		}
		if max := s.teamLimits(r.Context()).MaxPerIPPerDay; max > 0 && !signupGuard.take(clientAddr(r), max) {
			writeError(w, 429, "too many accounts created from this address today")
			return
		}
	}
	u, err := s.createUser(r, in, first)
	if err != nil {
		if store.IsUniqueViolation(err) {
			writeError(w, 409, "email already registered")
			return
		}
		writeError(w, 500, err.Error())
		return
	}
	if first {
		s.dropSetupToken(r.Context())
	}
	s.startSession(w, r, u)
}

const settingSetupToken = "setup_token"

func (s *Server) setupTokenFile() string { return filepath.Join(s.cfg.DataDir, "setup-token") }

// setupToken is the secret that whoever creates the first account must know. It is
// made once for all control planes; each keeps a copy only root can read.
func (s *Server) setupToken(ctx context.Context) (string, error) {
	if s.cfg.SetupToken != "" {
		return s.cfg.SetupToken, nil
	}
	if _, err := s.store.Q(ctx).Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1,$2) ON CONFLICT (key) DO NOTHING`,
		settingSetupToken, s.box.MustEncrypt(util.RandomToken(16))); err != nil {
		return "", err
	}
	enc, err := s.store.GetSetting(ctx, settingSetupToken)
	if err != nil {
		return "", err
	}
	tok, err := s.box.Decrypt(enc)
	if err != nil {
		return "", err
	}
	if s.cfg.DataDir == "" {
		return tok, nil
	}
	if have, err := os.ReadFile(s.setupTokenFile()); err != nil || strings.TrimSpace(string(have)) != tok {
		if err := os.WriteFile(s.setupTokenFile(), []byte(tok+"\n"), 0o600); err != nil {
			return "", fmt.Errorf("write the setup token: %w", err)
		}
	}
	return tok, nil
}

func (s *Server) dropSetupToken(ctx context.Context) {
	_ = s.store.DeleteSetting(ctx, settingSetupToken)
	_ = os.Remove(s.setupTokenFile())
}

// announceSetup prepares the setup token of an installation without accounts.
func (s *Server) announceSetup(ctx context.Context) {
	n, err := s.store.CountUsers(ctx)
	if err != nil || n > 0 {
		_ = os.Remove(s.setupTokenFile())
		return
	}
	if _, err := s.setupToken(ctx); err != nil {
		slog.Error("setup token", "err", err)
		return
	}
	slog.Info("no account yet: create the administrator in the dashboard with the setup token", "file", s.setupTokenFile())
}

func (s *Server) createUser(r *http.Request, in credentialsInput, admin bool) (*store.User, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	name := in.Name
	if name == "" {
		name = strings.SplitN(in.Email, "@", 2)[0]
	}
	u, err := s.store.CreateUser(r.Context(), in.Email, name, string(hash), admin)
	if err != nil {
		return nil, err
	}
	slug := util.Slugify(name) + "-" + util.RandomToken(2)
	if _, err := s.store.CreateTeam(r.Context(), name+"'s team", slug, u.ID, false); err != nil {
		return nil, err
	}
	return u, nil
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in credentialsInput
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if len(in.Email) > 254 { // the longest address there is
		writeError(w, 401, "invalid email or password")
		return
	}
	email, ip := strings.ToLower(strings.TrimSpace(in.Email)), clientAddr(r)
	pairKey, emailKey := email+"|"+ip, "email:"+email
	if !loginGuard.allowed(pairKey, maxPerEmailIP) || !loginGuard.allowed(ip, maxPerIP) || !loginGuard.allowed(emailKey, maxPerEmail) {
		writeError(w, 429, "too many failed attempts; try again in 15 minutes")
		return
	}
	failed := func() { loginGuard.fail(pairKey); loginGuard.fail(ip); loginGuard.fail(emailKey) }
	// Enforced SSO is decided by the email's domain alone, before looking the
	// account up, so the answer does not reveal whether an account exists.
	if p := s.ssoEnforced(r.Context(), email); p != nil {
		writeJSON(w, 403, map[string]any{"error": ssoEnforcedMessage(p, email), "sso": p.Slug})
		return
	}
	u, err := s.store.UserByEmail(r.Context(), strings.TrimSpace(in.Email))
	if err != nil {
		// Spend comparable time to avoid user enumeration.
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(in.Password))
		failed()
		writeError(w, 401, "invalid email or password")
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(in.Password)) != nil {
		failed()
		writeError(w, 401, "invalid email or password")
		return
	}
	if u.TOTPEnabled {
		secret, err := s.box.Decrypt(u.TOTPSecret)
		if err != nil {
			writeError(w, 500, "cannot read two-factor secret")
			return
		}
		if in.Code == "" {
			writeJSON(w, 401, map[string]any{"error": "two-factor code required", "two_factor": true})
			return
		}
		key := "2fa:" + u.ID
		if !loginGuard.allowed(key, maxPer2FA) {
			writeError(w, 429, "too many failed attempts; try again in 15 minutes")
			return
		}
		if !s.verifyTOTP(r.Context(), u.ID, secret, in.Code) {
			loginGuard.fail(key)
			failed()
			writeJSON(w, 401, map[string]any{"error": "invalid two-factor code", "two_factor": true})
			return
		}
	}
	s.startSession(w, r, u)
}

// verifyTOTP checks a code and burns its time step so it cannot be replayed.
func (s *Server) verifyTOTP(ctx context.Context, userID, secret, code string) bool {
	step, ok := totp.Match(secret, code, time.Now())
	if !ok {
		return false
	}
	used, err := s.store.ConsumeTOTPStep(ctx, userID, step)
	return err == nil && used
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User, how ...store.SignIn) {
	tok, err := s.newSession(w, r, u, how...)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, 401, "the password was just changed; sign in again")
		return
	}
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"user": u, "token": tok})
}

// newSession creates a session and sets its cookie.
func (s *Server) newSession(w http.ResponseWriter, r *http.Request, u *store.User, how ...store.SignIn) (string, error) {
	tok := util.RandomToken(32)
	var by store.SignIn
	if len(how) > 0 {
		by = how[0]
	}
	if err := s.store.CreateSession(r.Context(), util.HashToken(tok), u, by, time.Now().Add(sessionTTL)); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName(r), Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: isHTTPS(r), MaxAge: int(sessionTTL.Seconds()),
	})
	return tok, nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if tok := sessionFromCookie(r); tok != "" {
		_ = s.store.DeleteSession(r.Context(), util.HashToken(tok))
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		_ = s.store.DeleteSession(r.Context(), util.HashToken(strings.TrimPrefix(h, "Bearer ")))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookieName(r), Value: "", Path: "/", Secure: isHTTPS(r), HttpOnly: true, MaxAge: -1})
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	teams, err := s.store.TeamsForUser(r.Context(), u.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	out := map[string]any{"user": u, "teams": teams}
	if u.IsAdmin {
		// The dashboard opens the first-run setup wizard while this is true.
		prog, err := s.setupProgress(r.Context())
		out["setup_pending"] = err == nil && prog.pending()
	}
	writeJSON(w, 200, out)
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	u := currentUser(r)
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(in.Current)) != nil {
		writeError(w, 400, "current password is wrong")
		return
	}
	if len(in.New) < 8 {
		writeError(w, 400, "password must be at least 8 characters")
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(in.New), bcrypt.DefaultCost)
	err := s.store.ChangePassword(r.Context(), u.ID, currentSessionHash(r), u.PasswordHash, string(hash))
	if errors.Is(err, store.ErrConflict) {
		writeError(w, 409, "the password was just changed elsewhere; sign in again")
		return
	}
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if err := s.store.RevokeCredentials(r.Context(), u.ID, currentSessionHash(r)); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := s.store.ListAPITokens(r.Context(), currentUser(r).ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, toks)
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeError(w, 400, "name required")
		return
	}
	tok := "paas_" + util.RandomToken(24)
	t, err := s.store.CreateAPIToken(r.Context(), currentSessionHash(r), in.Name, util.HashToken(tok))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, 401, "invalid or expired credentials")
		return
	}
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 201, map[string]any{"token": tok, "info": t})
}

func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteAPIToken(r.Context(), currentUser(r).ID, r.PathValue("id")); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// Teams.

func (s *Server) handleListTeams(w http.ResponseWriter, r *http.Request) {
	teams, err := s.store.TeamsForUser(r.Context(), currentUser(r).ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, teams)
}

func (s *Server) handleCreateTeam(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		writeError(w, 400, "name required")
		return
	}
	if l := s.teamLimits(r.Context()); limited(r) && l.MaxTeams > 0 {
		var n int
		err := s.store.Q(r.Context()).QueryRow(r.Context(), `SELECT count(*) FROM memberships WHERE user_id=$1 AND role='owner'`, currentUser(r).ID).Scan(&n)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if n >= l.MaxTeams {
			writeError(w, 403, fmt.Sprintf("you can own at most %d teams; ask an administrator for more", l.MaxTeams))
			return
		}
	}
	t, err := s.store.CreateTeam(r.Context(), in.Name, util.Slugify(in.Name)+"-"+util.RandomToken(2), currentUser(r).ID, false)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 201, t)
}

func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("team")
	if !s.requireTeam(w, r, team, "viewer") {
		return
	}
	m, err := s.store.TeamMembers(r.Context(), team)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, m)
}

// handleAddMember adds an existing user, or creates an account with a temporary password.
func (s *Server) handleAddMember(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("team")
	if !s.requireTeam(w, r, team, "admin") {
		return
	}
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
		// AllowUnverified adds an account whose holder never proved to own the address.
		AllowUnverified bool `json:"allow_unverified"`
	}
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if _, ok := roleRank[in.Role]; !ok || in.Role == "owner" {
		writeError(w, 400, "role must be admin, developer or viewer")
		return
	}
	resp := map[string]any{}
	if existing, err := s.store.UserByEmail(r.Context(), in.Email); err == nil {
		if role, err := s.store.MemberRole(r.Context(), team, existing.ID); err == nil && role == "owner" {
			writeError(w, 403, "the team owner's role cannot be changed")
			return
		} else if err != nil && !existing.EmailVerified && !in.AllowUnverified {
			// Anyone can register any address while sign-up is open: whoever adds the
			// account has to know that it is really their colleague's.
			writeJSON(w, 409, map[string]any{"code": "email_unverified",
				"error": "there is an account with this address, but its holder has not proven to own it: check with them that they created it, then add them again with allow_unverified"})
			return
		}
	}
	u, err := s.store.UserByEmail(r.Context(), in.Email)
	if errors.Is(err, store.ErrNotFound) {
		if _, perr := mail.ParseAddress(in.Email); perr != nil {
			writeError(w, 400, "invalid email")
			return
		}
		// Without this, AddMember would sidestep the registration switch and per-IP cap.
		if !currentUser(r).IsAdmin {
			if signup, _ := s.store.GetSetting(r.Context(), settingAllowSignup); signup != "true" {
				writeError(w, 403, "registration is closed; ask an administrator to create the account")
				return
			}
			if max := s.teamLimits(r.Context()).MaxPerIPPerDay; max > 0 && !signupGuard.take(clientAddr(r), max) {
				writeError(w, 429, "too many accounts created from this address today")
				return
			}
		}
		pass := util.RandomPassword(16)
		u, err = s.createUser(r, credentialsInput{Email: in.Email, Password: pass}, false)
		resp["temporary_password"] = pass
		if err == nil && currentUser(r).IsAdmin {
			_ = s.store.VerifyEmail(r.Context(), u.ID)
		}
	}
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if err := s.store.AddMember(r.Context(), team, u.ID, in.Role); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	// Only echo what the caller supplied: an existing account's profile is not theirs to read.
	resp["email"], resp["role"] = u.Email, in.Role
	writeJSON(w, 201, resp)
}

func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("team")
	if !s.requireTeam(w, r, team, "admin") {
		return
	}
	if r.PathValue("user") == currentUser(r).ID {
		writeError(w, 400, "you cannot remove yourself")
		return
	}
	if role, err := s.store.MemberRole(r.Context(), team, r.PathValue("user")); err == nil && role == "owner" {
		writeError(w, 403, "the team owner cannot be removed")
		return
	}
	if err := s.store.RemoveMember(r.Context(), team, r.PathValue("user")); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "removed"})
}

// handle2FASetup creates a new (not yet enabled) TOTP secret.
func (s *Server) handle2FASetup(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u.TOTPEnabled {
		writeError(w, 400, "two-factor authentication is already enabled")
		return
	}
	secret := totp.NewSecret()
	if err := s.store.SetTOTP(r.Context(), u.ID, s.box.MustEncrypt(secret), false); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"secret": secret, "otpauth_url": totp.URI("paas", u.Email, secret)})
}

func (s *Server) handle2FAEnable(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	u := currentUser(r)
	secret, err := s.box.Decrypt(u.TOTPSecret)
	if err != nil || secret == "" {
		writeError(w, 400, "call /me/2fa/setup first")
		return
	}
	key := "2fa:" + u.ID
	if !loginGuard.allowed(key, maxPer2FA) {
		writeError(w, 429, "too many failed attempts; try again in 15 minutes")
		return
	}
	if !s.verifyTOTP(r.Context(), u.ID, secret, in.Code) {
		loginGuard.fail(key)
		writeError(w, 400, "invalid code")
		return
	}
	if err := s.store.SetTOTP(r.Context(), u.ID, u.TOTPSecret, true); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "enabled"})
}

func (s *Server) handle2FADisable(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	u := currentUser(r)
	if !u.TOTPEnabled {
		writeError(w, 400, "two-factor authentication is not enabled")
		return
	}
	key := "2fa:" + u.ID
	if !loginGuard.allowed(key, maxPer2FA) {
		writeError(w, 429, "too many failed attempts; try again in 15 minutes")
		return
	}
	secret, _ := s.box.Decrypt(u.TOTPSecret)
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(in.Password)) != nil || !s.verifyTOTP(r.Context(), u.ID, secret, in.Code) {
		loginGuard.fail(key)
		writeError(w, 400, "password or code is wrong")
		return
	}
	if err := s.store.SetTOTP(r.Context(), u.ID, "", false); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if err := s.store.RevokeCredentials(r.Context(), u.ID, currentSessionHash(r)); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "disabled"})
}

// attemptGuard locks out a key after repeated failures. Login counts three keys
// so one attacker cannot lock a victim out: email+IP protects a single account
// from a single address, IP stops spraying passwords across accounts yet
// tolerates a NAT (hence the higher cap), and email alone is a ceiling against
// a distributed attack.
// In-memory per control plane; remove when the counters move to a table.
type attemptGuard struct {
	mu       sync.Mutex
	failures map[string][]time.Time
}

var loginGuard = &attemptGuard{failures: map[string][]time.Time{}}

const (
	maxPerEmailIP = 10
	maxPerIP      = 50
	maxPerEmail   = 100
	maxPer2FA     = 10
	failureWindow = 15 * time.Minute
)

func (g *attemptGuard) recent(key string) []time.Time {
	var keep []time.Time
	for _, t := range g.failures[key] {
		if time.Since(t) < failureWindow {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(g.failures, key)
	} else {
		g.failures[key] = keep
	}
	return keep
}

func (g *attemptGuard) allowed(key string, max int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.recent(key)) < max
}

func (g *attemptGuard) fail(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failures[key] = append(g.recent(key), time.Now())
	if len(g.failures) <= maxGuardKeys {
		return
	}
	for k := range g.failures {
		g.recent(k)
	}
	// Still full: single failures go first, so that a flood of made-up addresses
	// does not lift the lock on an account under attack.
	for _, few := range []int{1, maxPerEmail} {
		for k, f := range g.failures {
			if len(g.failures) <= maxGuardKeys*9/10 {
				return
			}
			if k != key && len(f) <= few {
				delete(g.failures, k)
			}
		}
	}
}

const maxGuardKeys = 100000

// edgePeers holds the addresses that the edge proxies on other nodes come from.
var edgePeers atomic.Pointer[map[string]bool]

// trustedPeer reports whether the request comes from an edge proxy of the cluster.
func trustedPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	peers := edgePeers.Load()
	return peers != nil && (*peers)[host]
}

// clientAddr is the caller's IP. Behind an edge proxy of the cluster
// the last X-Forwarded-For entry, which that proxy appends, is the real client.
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if trustedPeer(r) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return host
}

// handleDeleteUser removes an account (administrators only, not themselves).
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == currentUser(r).ID {
		writeError(w, 400, "you cannot delete your own account")
		return
	}
	if _, err := s.store.UserByID(r.Context(), id); err != nil {
		writeError(w, 404, "user not found")
		return
	}
	// What a team runs must keep having someone to answer for it.
	teams, err := s.store.OrphanedTeams(r.Context(), id)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if len(teams) > 0 {
		names := make([]string, len(teams))
		for i, t := range teams {
			names[i] = t.Name
		}
		writeJSON(w, 409, map[string]any{"teams": teams,
			"error": "nobody else belongs to " + strings.Join(names, ", ") + ", and its projects keep running: delete them or add another member first"})
		return
	}
	if _, err := s.store.Q(r.Context()).Exec(r.Context(), `DELETE FROM users WHERE id=$1`, id); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// signupGuard limits account creation per client address per day.
var signupGuard = &dailyCounter{hits: map[string][]time.Time{}}

type dailyCounter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func (c *dailyCounter) take(key string, max int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	var keep []time.Time
	for _, t := range c.hits[key] {
		if time.Since(t) < 24*time.Hour {
			keep = append(keep, t)
		}
	}
	if len(keep) >= max {
		c.hits[key] = keep
		return false
	}
	c.hits[key] = append(keep, time.Now())
	if len(c.hits) > 100000 {
		c.hits = map[string][]time.Time{}
	}
	return true
}
