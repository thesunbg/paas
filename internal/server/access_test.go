package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/util"
)

func TestSetupToken(t *testing.T) {
	s, h := newTestServer(t)
	s.cfg.DataDir = t.TempDir()
	s.announceSetup(context.Background())
	raw, err := os.ReadFile(s.setupTokenFile())
	if err != nil {
		t.Fatal(err)
	}
	reg := func(tok string) int {
		return do(t, h, "POST", "/api/v1/auth/register", "", map[string]string{"email": "a@example.com", "password": "password1", "setup_token": tok}).Code
	}
	for _, tok := range []string{"", "wrong"} {
		if c := reg(tok); c != 403 {
			t.Fatalf("token %q: %d", tok, c)
		}
	}
	if c := reg(strings.TrimSpace(string(raw))); c != 200 {
		t.Fatalf("right token: %d", c)
	}
	if _, err := os.Stat(s.setupTokenFile()); err == nil {
		t.Error("the token file stays after the first account")
	}
	u, err := s.store.UserByEmail(context.Background(), "a@example.com")
	if err != nil || !u.IsAdmin {
		t.Fatalf("%+v %v", u, err)
	}
}

func apiToken(t *testing.T, h http.Handler, session string) string {
	t.Helper()
	w := do(t, h, "POST", "/api/v1/tokens", session, map[string]string{"name": "x"})
	var out struct{ Token string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out.Token == "" {
		t.Fatalf("api token: %d %s", w.Code, w.Body)
	}
	return out.Token
}

func TestAPITokensCannotCreateCredentials(t *testing.T) {
	s, h := newTestServer(t)
	mkUser(t, s, "a@example.com", "password1", false)
	tok := apiToken(t, h, mustLogin(t, h, "a@example.com", "password1"))
	for _, p := range []string{"/api/v1/tokens", "/api/v1/me/github/link", "/api/v1/me/oidc/x/link", "/api/v1/me/2fa/setup", "/api/v1/me/password"} {
		if w := do(t, h, "POST", p, tok, map[string]string{"name": "y"}); w.Code != 403 {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	if w := do(t, h, "GET", "/api/v1/me", tok, nil); w.Code != 200 {
		t.Errorf("the token itself: %d", w.Code)
	}
}

// slowBody runs fn once the request was authenticated and before its body ends.
type slowBody struct {
	fn   func()
	rest io.Reader
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.fn != nil {
		b.fn()
		b.fn = nil
	}
	return b.rest.Read(p)
}

func TestRevokedWhileTheBodyArrives(t *testing.T) {
	s, h := newTestServer(t)
	ctx := context.Background()
	u := mkUser(t, s, "a@example.com", "password1", true)
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/v1/tokens", `{"name":"x"}`},
		{"POST", "/api/v1/me/password", `{"current":"password1","new":"password2"}`},
		{"PATCH", "/api/v1/users/" + u.ID, `{"is_admin":true}`},
	} {
		tok := mustLogin(t, h, "a@example.com", "password1")
		r := httptest.NewRequest(c.method, c.path, &slowBody{rest: strings.NewReader(c.body), fn: func() {
			if err := s.store.RevokeCredentials(ctx, u.ID, ""); err != nil {
				t.Fatal(err)
			}
		}})
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Errorf("%s: %d %s", c.path, w.Code, w.Body)
		}
	}
	// The same at the store: nothing is made for a session or password that is gone.
	if _, err := s.store.CreateAPIToken(ctx, util.HashToken("gone"), "x", "h"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("token for an ended session: %v", err)
	}
	old := *u
	if err := s.store.UpdatePassword(ctx, u.ID, "other"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateSession(ctx, "h", &old, store.SignIn{}, time.Now().Add(time.Hour)); !errors.Is(err, store.ErrConflict) {
		t.Errorf("session after a password change: %v", err)
	}
	if err := s.store.UpdateUser(ctx, u.ID, nil, new(true), "00000000-0000-0000-0000-000000000000"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("update by someone who is no administrator: %v", err)
	}
}

func TestSignInsEndWithTheirIdentity(t *testing.T) {
	s, h := newTestServer(t)
	ctx := context.Background()
	f := newFakeIdP(t)
	owner := mkUser(t, s, "owner@corp.test", "password1", true)
	p := addProvider(t, s, f, func(p *store.OIDCProvider) { p.TrustedDomains = []string{"corp.test"}; p.AutoProvision = true })
	signIn := func(sub, email string) string { return wantSignedIn(t, f.run(t, h, "corp", sub, email, oidcCase{})) }

	ann := signIn("ann", "ann@corp.test")
	// A new holder of the address at the provider does not get the account.
	wantRefused(t, f.run(t, h, "corp", "ann-2", "ann@corp.test", oidcCase{}), "another")

	// Unlinking ends the other sessions opened through the provider.
	other := signIn("ann", "ann@corp.test")
	if w := do(t, h, "DELETE", "/api/v1/me/oidc/corp", ann, nil); w.Code != 200 {
		t.Fatal(w.Body)
	}
	wantStatus(t, h, ann, 200, "the session that unlinked")
	wantStatus(t, h, other, 401, "another session of the provider")

	// Another issuer: subjects mean other people.
	bob := signIn("bob", "bob@corp.test")
	p.Issuer += "/other"
	if _, err := s.store.SaveOIDCProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, h, bob, 401, "session of the old issuer")
	if u, err := s.store.UserByOIDCSubject(ctx, p.ID, "bob"); err == nil {
		t.Errorf("identity of the old issuer still signs in %s", u.Email)
	}

	// Enforcing a domain signs out its password sessions, not the owner's.
	mkUser(t, s, "carl@corp.test", "password1", false)
	carl, own := mustLogin(t, h, "carl@corp.test", "password1"), mustLogin(t, h, "owner@corp.test", "password1")
	if err := s.store.EndSessionsOutside(ctx, p.ID, []string{"corp.test"}, owner.ID, ""); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, h, carl, 401, "password session in an enforced domain")
	wantStatus(t, h, own, 200, "the owner")

	// An administrator's password reset removes linked identities.
	do(t, h, "POST", "/api/v1/users", own, map[string]string{"email": "dan@corp.test"})
	dan, _ := s.store.UserByEmail(ctx, "dan@corp.test")
	if err := s.store.LinkGitHub(ctx, dan.ID, 9, "dan"); err != nil {
		t.Fatal(err)
	}
	if w := do(t, h, "PATCH", "/api/v1/users/"+dan.ID, own, map[string]any{"reset_password": true}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if dan, _ = s.store.UserByID(ctx, dan.ID); dan.GitHubID != 0 {
		t.Error("GitHub is still linked after a reset")
	}
	if ok, _ := s.store.MayAutoLinkGitHub(ctx, dan.ID); ok {
		t.Error("GitHub would link itself again by email")
	}
}

func TestLinkNeedsTheSessionThatStartedIt(t *testing.T) {
	s, h := newTestServer(t)
	f := newFakeIdP(t)
	mkUser(t, s, "a@example.com", "password1", false)
	mkUser(t, s, "b@example.com", "password1", false)
	addProvider(t, s, f, nil)
	a, b := mustLogin(t, h, "a@example.com", "password1"), mustLogin(t, h, "b@example.com", "password1")
	w := f.run(t, h, "corp", "x", "x@example.com", oidcCase{start: "/api/v1/me/oidc/corp/link", token: a, session: b})
	wantRefused(t, w, "sign in to the account")
}

func TestForeignPagesCannotSignVisitorsIn(t *testing.T) {
	s, h := newTestServer(t)
	mkUser(t, s, "a@example.com", "password1", false)
	for _, hd := range []map[string]string{{"Origin": "https://evil.test"}, {"Sec-Fetch-Site": "cross-site"}, {"Sec-Fetch-Site": "same-site"}} {
		r := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(`{"email":"a@example.com","password":"password1"}`))
		for k, v := range hd {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Errorf("%v: %d", hd, w.Code)
		}
	}
}

func TestSessionCookieOverHTTPS(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "planted"})
	if got := sessionFromCookie(r); got != "" {
		t.Errorf("a cookie any subdomain can set was used: %s", got)
	}
	r.AddCookie(&http.Cookie{Name: "__Host-" + sessionCookie, Value: "ours"})
	if got := sessionFromCookie(r); got != "ours" {
		t.Errorf("got %q", got)
	}
}

func TestSecureTransport(t *testing.T) {
	s, h := newTestServer(t)
	s.cfg.PublicURL = "https://paas.example.com"
	h = s.secureTransport(h)
	get := func(method, path, remote string, hd map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = remote
		for k, v := range hd {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := get("GET", "/x?y=1", "203.0.113.5:1", nil); w.Header().Get("Location") != "https://paas.example.com/x?y=1" {
		t.Errorf("page: %d %v", w.Code, w.Header())
	}
	if w := get("POST", "/api/v1/auth/login", "203.0.113.5:1", nil); w.Code != 403 {
		t.Errorf("api: %d", w.Code)
	}
	if w := get("GET", "/healthz", "203.0.113.5:1", nil); w.Code != 200 {
		t.Errorf("healthz: %d", w.Code)
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"loopback":      get("GET", "/api/v1/setup", "127.0.0.1:1", nil),
		"load balancer": get("GET", "/api/v1/setup", "10.0.0.9:1", map[string]string{"X-Forwarded-Proto": "https"}),
	} {
		if w.Code != 200 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
}

func TestClientAddrBehindARemoteEdge(t *testing.T) {
	old := edgePeers.Load()
	defer edgePeers.Store(old)
	edgePeers.Store(&map[string]bool{"10.101.0.1": true})
	for remote, want := range map[string]string{"10.101.0.1:5": "198.51.100.7", "203.0.113.5:5": "203.0.113.5"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", "192.0.2.1, 198.51.100.7")
		if got := clientAddr(r); got != want {
			t.Errorf("%s: %s, want %s", remote, got, want)
		}
	}
}

func TestLoginGuardStaysBounded(t *testing.T) {
	g := &attemptGuard{failures: map[string][]time.Time{}}
	for i := 0; i < maxPerEmailIP; i++ {
		g.fail("victim")
	}
	for i := 0; i < maxGuardKeys+10; i++ {
		g.fail(fmt.Sprint(i))
	}
	if len(g.failures) > maxGuardKeys {
		t.Errorf("%d keys", len(g.failures))
	}
	if g.allowed("victim", maxPerEmailIP) {
		t.Error("a flood of other keys lifted a lock")
	}
	n := len(g.failures)
	g.allowed("asked only", 1)
	if len(g.failures) != n {
		t.Error("asking stores a key")
	}
}

func TestAdvisoryLockEndsWithItsContext(t *testing.T) {
	s, _ := newTestServer(t)
	release := s.store.AdvisoryLock(context.Background(), "k")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { s.store.AdvisoryLock(ctx, "k")(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
	if _, ok := s.store.TryAdvisoryLock(context.Background(), "k"); ok {
		t.Fatal("the waiter released a lock it did not hold")
	}
	// Held locks take nothing from the pool.
	var all []func()
	for i := 0; i < 64; i++ {
		all = append(all, s.store.AdvisoryLock(context.Background(), fmt.Sprint("n", i)))
	}
	if _, err := s.store.CountUsers(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, r := range append(all, release) {
		r()
	}
	r, ok := s.store.TryAdvisoryLock(context.Background(), "k")
	if !ok {
		t.Fatal("not released")
	}
	r()
}

func TestDeleteUserKeepsTeamsAnswerable(t *testing.T) {
	s, h := newTestServer(t)
	ctx := context.Background()
	mkUser(t, s, "admin@example.com", "password1", true)
	id := userWithTeam(t, s, "a@example.com", false)
	admin := mustLogin(t, h, "admin@example.com", "password1")
	p, err := s.store.CreateProject(ctx, s.firstTeam(ctx, id), "shop", "shop-1")
	if err != nil {
		t.Fatal(err)
	}
	if w := do(t, h, "DELETE", "/api/v1/users/"+id, admin, nil); w.Code != 409 {
		t.Fatalf("sole member: %d %s", w.Code, w.Body)
	}
	if err := s.store.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if w := do(t, h, "DELETE", "/api/v1/users/"+id, admin, nil); w.Code != 200 {
		t.Fatalf("without projects: %d %s", w.Code, w.Body)
	}
}

func TestStudioGateFollowsMembership(t *testing.T) {
	s, _ := newTestServer(t)
	ctx := context.Background()
	id := userWithTeam(t, s, "a@example.com", false)
	b := mkUser(t, s, "b@example.com", "password1", false)
	team := s.firstTeam(ctx, id)
	epoch := func() (n int64) {
		if err := s.store.Q(ctx).QueryRow(ctx, `SELECT access_epoch FROM teams WHERE id=$1`, team).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	start := epoch()
	if err := s.store.AddMember(ctx, team, b.ID, "developer"); err != nil || epoch() != start {
		t.Fatalf("adding a member: %v %d", err, epoch())
	}
	if err := s.store.AddMember(ctx, team, b.ID, "viewer"); err != nil || epoch() != start+1 {
		t.Fatalf("changing a role: %v %d", err, epoch())
	}
	if err := s.store.RemoveMember(ctx, team, b.ID); err != nil || epoch() != start+2 {
		t.Fatalf("removing a member: %v %d", err, epoch())
	}
	if studioGate("k", "svc", 1).Key == studioGate("k", "svc", 2).Key {
		t.Error("the gate key does not depend on the epoch")
	}
}
