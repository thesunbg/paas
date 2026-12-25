package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/thesunbg/paas/internal/bus"
	"github.com/thesunbg/paas/internal/github"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/store"
)

// An account registered with someone else's address: the real owner's first
// verified sign-in takes it over, nothing of the first holder keeps working.
func TestPreRegisteredAccountIsClaimed(t *testing.T) {
	s, h := newTestServer(t)
	ctx := context.Background()
	f := newFakeIdP(t)
	mkUser(t, s, "owner@example.com", "password1", true)
	squat := mkUser(t, s, "victim@corp.test", "password1", false)
	tok := mustLogin(t, h, "victim@corp.test", "password1")
	w := do(t, h, "POST", "/api/v1/tokens", tok, map[string]string{"name": "x"})
	var api struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &api)
	if api.Token == "" {
		t.Fatalf("api token: %d %s", w.Code, w.Body)
	}
	if err := s.store.SetTOTP(ctx, squat.ID, s.box.MustEncrypt("JBSWY3DPEHPK3PXP"), true); err != nil {
		t.Fatal(err)
	}
	if err := s.store.LinkGitHub(ctx, squat.ID, 666, "squatter"); err != nil {
		t.Fatal(err)
	}
	addProvider(t, s, f, func(p *store.OIDCProvider) { p.TrustedDomains = []string{"corp.test"} })
	victim := wantSignedIn(t, f.run(t, h, "corp", "victim-sub", "victim@corp.test", oidcCase{}))
	if w := do(t, h, "GET", "/api/v1/me", victim, nil); !strings.Contains(w.Body.String(), squat.ID) || !strings.Contains(w.Body.String(), `"email_verified":true`) {
		t.Fatalf("me = %s", w.Body)
	}
	for name, old := range map[string]string{"session": tok, "api token": api.Token} {
		if w := do(t, h, "GET", "/api/v1/me", old, nil); w.Code != 401 {
			t.Errorf("the old %s still works: %d", name, w.Code)
		}
	}
	if code, _ := login(t, h, "victim@corp.test", "password1", "198.51.100.9"); code != 401 {
		t.Errorf("the old password: %d", code)
	}
	u, _ := s.store.UserByID(ctx, squat.ID)
	if u.TOTPEnabled || u.GitHubID != 0 {
		t.Errorf("left on the account: %+v", u)
	}

	// A proven account keeps its credentials when it is linked.
	known := mkUser(t, s, "known@corp.test", "password1", false)
	if err := s.store.VerifyEmail(ctx, known.ID); err != nil {
		t.Fatal(err)
	}
	wantSignedIn(t, f.run(t, h, "corp", "known-sub", "known@corp.test", oidcCase{}))
	if code, _ := login(t, h, "known@corp.test", "password1", "198.51.100.10"); code != 200 {
		t.Errorf("a proven account lost its password: %d", code)
	}
}

func TestAddUnverifiedMember(t *testing.T) {
	s, h := newTestServer(t)
	ctx := context.Background()
	admin := userWithTeam(t, s, "admin@example.com", true)
	team := s.firstTeam(ctx, admin)
	tok := mustLogin(t, h, "admin@example.com", "password1")
	userWithTeam(t, s, "someone@example.com", false)
	add := func(body map[string]any) *httptest.ResponseRecorder {
		return do(t, h, "POST", "/api/v1/teams/"+team+"/members", tok, body)
	}
	if w := add(map[string]any{"email": "someone@example.com", "role": "admin"}); w.Code != 409 || !strings.Contains(w.Body.String(), "email_unverified") {
		t.Fatalf("unproven account added silently: %d %s", w.Code, w.Body)
	}
	if w := add(map[string]any{"email": "someone@example.com", "role": "viewer", "allow_unverified": true}); w.Code != 201 {
		t.Fatalf("confirmed: %d %s", w.Code, w.Body)
	}
	if w := add(map[string]any{"email": "someone@example.com", "role": "developer"}); w.Code != 201 {
		t.Fatalf("role change of a member: %d %s", w.Code, w.Body)
	}
	// An account the administrator creates is proven.
	if w := add(map[string]any{"email": "new@example.com", "role": "viewer"}); w.Code != 201 {
		t.Fatalf("new account: %d %s", w.Code, w.Body)
	}
	if u, err := s.store.UserByEmail(ctx, "new@example.com"); err != nil || !u.EmailVerified {
		t.Errorf("%+v %v", u, err)
	}
	other, _ := s.store.UserByEmail(ctx, "someone@example.com")
	if w := do(t, h, "PATCH", "/api/v1/users/"+other.ID, tok, map[string]any{"verify_email": true}); w.Code != 200 || !strings.Contains(w.Body.String(), `"email_verified":true`) {
		t.Errorf("verify: %d %s", w.Code, w.Body)
	}
}

func TestGitHubStateIsBoundToTheBrowser(t *testing.T) {
	s, _ := newTestServer(t)
	for _, https := range []bool{false, true} {
		start := httptest.NewRequest("GET", "/", nil)
		if https {
			start.Header.Set("X-Forwarded-Proto", "https")
		}
		w := httptest.NewRecorder()
		st, err := s.browserState(w, start, ghState{Kind: "install", UserID: "u"})
		if err != nil {
			t.Fatal(err)
		}
		cookie := w.Result().Cookies()[0]
		if !cookie.HttpOnly || cookie.Secure != https || strings.HasPrefix(cookie.Name, "__Host-") != https {
			t.Errorf("cookie = %+v", cookie)
		}
		back := func(c *http.Cookie) error {
			r := httptest.NewRequest("GET", "/api/v1/github/installed?state="+url.QueryEscape(st), nil)
			r.Header = start.Header.Clone()
			if c != nil {
				r.AddCookie(c)
			}
			_, err := s.verifyBrowserState(r, "install")
			return err
		}
		if err := back(cookie); err != nil {
			t.Errorf("same browser: %v", err)
		}
		if back(nil) == nil || back(&http.Cookie{Name: cookie.Name, Value: strings.Repeat("x", 40)}) == nil {
			t.Error("accepted in another browser")
		}
		// A second tab keeps the first one working.
		again := httptest.NewRequest("GET", "/", nil)
		again.Header = start.Header.Clone()
		again.AddCookie(cookie)
		w = httptest.NewRecorder()
		if _, err := s.browserState(w, again, ghState{Kind: "login"}); err != nil || w.Result().Cookies()[0].Value != cookie.Value {
			t.Error("a second flow replaced the cookie")
		}
	}
}

func TestFormerHostsStayReserved(t *testing.T) {
	s, h := newTestServer(t)
	ctx := context.Background()
	mkUser(t, s, "admin@example.com", "password1", true)
	userWithTeam(t, s, "dev@example.com", false)
	dev, _ := s.store.UserByEmail(ctx, "dev@example.com")
	s.cfg.BaseDomain, s.cfg.DashboardDomain, s.cfg.DBHost = "1.2.3.4.sslip.io", "paas.1.2.3.4.sslip.io", "db.1.2.3.4.sslip.io"
	s.rememberHosts(ctx)
	tok := mustLogin(t, h, "dev@example.com", "password1")
	s.rememberHosts(ctx)
	if w := do(t, h, "GET", "/api/v1/me", tok, nil); w.Code != 200 {
		t.Fatalf("a restart signed everyone out: %d", w.Code)
	}
	s.cfg.BaseDomain, s.cfg.DashboardDomain, s.cfg.DBHost = "apps.example.net", "paas.example.net", "db.example.net"
	check := func(host string, u *store.User) error {
		r := httptest.NewRequest("POST", "/", nil)
		return s.checkCustomDomain(r.WithContext(context.WithValue(r.Context(), userKey, u)), host)
	}
	for _, recorded := range []bool{false, true} { // before and after the new leader ran
		for _, host := range []string{"paas.1.2.3.4.sslip.io", "x.1.2.3.4.sslip.io", "1.2.3.4.sslip.io"} {
			if check(host, dev) == nil {
				t.Errorf("recorded=%v: %s is free for tenants", recorded, host)
			}
			if err := check(host, &store.User{IsAdmin: true}); err != nil {
				t.Errorf("administrator: %v", err)
			}
		}
		if err := check("www.customer.test", dev); err != nil {
			t.Error(err)
		}
		s.rememberHosts(ctx)
	}
	if w := do(t, h, "GET", "/api/v1/me", tok, nil); w.Code != 401 {
		t.Errorf("sessions survive a move of the dashboard: %d", w.Code)
	}
}

// Deleting a service stops its running job; one that was missed is stopped when its node reports it.
func TestDeletedServiceJobsStop(t *testing.T) {
	f := newLockFixture(t)
	s := f.s
	ctx := context.Background()
	stopped := make(chan string, 10)
	if _, err := bus.Handle(s.nc, proto.AgentSubject(f.nodeB.ID, proto.CmdStop), func(_ context.Context, r *proto.StopRequest) *proto.GenericReply {
		stopped <- r.ContainerID
		return &proto.GenericReply{}
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.nc.Flush()
	expect := func(want string) {
		t.Helper()
		for {
			select {
			case id := <-stopped:
				if id == want {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s was not stopped", want)
			}
		}
	}
	svc := f.seedService(t, "job", model.InstRunning)
	other := f.seedService(t, "other", model.InstRunning)
	run, err := s.store.CreateJobRun(ctx, svc.ID, f.nodeB.ID, "job-container", "manual")
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.store.CreateJobRun(ctx, other.ID, f.nodeB.ID, "live-container", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.deleteService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	expect("job-container")
	hb, _ := json.Marshal(proto.Heartbeat{NodeID: f.nodeB.ID, Token: s.ClusterToken, Jobs: []string{run.ID, live.ID},
		JobContainers: map[string]string{run.ID: "job-container", live.ID: "live-container"}})
	s.onHeartbeat(&nats.Msg{Data: hb})
	expect("job-container")
	select {
	case id := <-stopped:
		if id == "live-container" {
			t.Error("stopped the job of an existing service")
		}
	case <-time.After(300 * time.Millisecond):
	}
	for _, sec := range []int{-1, maxJobTimeoutSec + 1} {
		sp := *other
		if err := s.applyInput(&sp, &serviceInput{JobTimeoutSec: &sec}); err == nil {
			t.Errorf("job timeout %d accepted", sec)
		}
	}
}

func TestPreviewOfDeletedFork(t *testing.T) {
	e := newGitEnv(t)
	svc := e.service(t, "web", "https://github.com/o/r.git")
	svc, err := e.s.store.UpdateService(context.Background(), svc.ID, func(f *store.Service) error { f.Spec.Previews = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]int{`null`: 200, `{"clone_url":"https://github.com/evil/r.git"}`: 200, `{"clone_url":"https://github.com/o/r.git"}`: 202} {
		var ev pullRequestEvent
		body := fmt.Sprintf(`{"action":"ready_for_review","number":3,"pull_request":{"title":"T","head":{"ref":"main","sha":"%s","repo":%s},"base":{"ref":"main"}}}`, strings.Repeat("a", 40), repo)
		if err := json.Unmarshal([]byte(body), &ev); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		e.s.handlePullRequestEvent(w, httptest.NewRequest("POST", "/", nil), svc, ev)
		if w.Code != want {
			t.Errorf("head repo %s: %d %s", repo, w.Code, w.Body)
		}
	}
}

// The whole return from GitHub: only the browser and session that asked, only from who controls the
// installation, and never away from another team.
func TestGitHubInstalledCallback(t *testing.T) {
	s, h := newTestServer(t)
	ctx := context.Background()
	admin := true
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			fmt.Fprint(w, `{"access_token":"ghu_x"}`)
		case "/user/installations":
			fmt.Fprint(w, `{"installations":[{"id":7}]}`)
		case "/app/installations/7":
			fmt.Fprint(w, `{"id":7,"account":{"id":5,"login":"acme","type":"Organization"}}`)
		case "/app/installations/7/access_tokens":
			fmt.Fprint(w, `{"token":"ghs_i","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/installation/repositories":
			fmt.Fprint(w, `{"total_count":1}`)
		case "/user/installations/7/repositories":
			fmt.Fprintf(w, `{"repositories":[{"permissions":{"admin":%v}}]}`, admin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()
	oldAPI, oldWeb := github.API, github.Web
	github.API, github.Web = gh.URL, gh.URL
	defer func() { github.API, github.Web = oldAPI, oldWeb }()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app, _ := json.Marshal(github.App{ID: 1, Slug: "paas", ClientID: "c", ClientSecret: "s",
		PEM: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))})
	if err := s.store.SetSetting(ctx, settingGitHubApp, s.box.MustEncrypt(string(app))); err != nil {
		t.Fatal(err)
	}
	type browser struct{ team, session, state, cookie string }
	start := func(email string) browser {
		t.Helper()
		userWithTeam(t, s, email, false)
		u, _ := s.store.UserByEmail(ctx, email)
		b := browser{team: s.firstTeam(ctx, u.ID), session: mustLogin(t, h, email, "password1")}
		w := do(t, h, "GET", "/api/v1/teams/"+b.team+"/github", b.session, nil)
		var out struct {
			URL string `json:"install_url"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		u2, err := url.Parse(out.URL)
		if err != nil || u2.Query().Get("state") == "" || len(w.Result().Cookies()) != 1 {
			t.Fatalf("install url: %s", w.Body)
		}
		b.state, b.cookie = u2.Query().Get("state"), w.Result().Cookies()[0].Value
		return b
	}
	back := func(state, cookie, session string) string {
		r := httptest.NewRequest("GET", "/api/v1/github/installed?installation_id=7&code=abc&state="+url.QueryEscape(state), nil)
		r.AddCookie(&http.Cookie{Name: ghBrowserCookie, Value: cookie})
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Header().Get("Location")
	}
	a, b := start("a@example.com"), start("b@example.com")
	linked := func() string {
		in, err := s.store.GitHubInstallation(ctx, 7)
		if err != nil {
			return ""
		}
		return in.TeamID
	}
	for name, loc := range map[string]string{
		"a's link opened by b":  back(a.state, b.cookie, b.session),
		"a's cookie, b's login": back(a.state, a.cookie, b.session),
	} {
		if !strings.Contains(loc, "github_error") || linked() != "" {
			t.Fatalf("%s: %s", name, loc)
		}
	}
	admin = false
	if loc := back(a.state, a.cookie, a.session); !strings.Contains(loc, "github_error") || linked() != "" {
		t.Fatalf("read access is enough: %s", loc)
	}
	admin = true
	if loc := back(a.state, a.cookie, a.session); !strings.Contains(loc, "connected") || linked() != a.team {
		t.Fatalf("owner refused: %s", loc)
	}
	if loc := back(b.state, b.cookie, b.session); !strings.Contains(loc, "github_error") || linked() != a.team {
		t.Fatalf("moved to another team: %s", loc)
	}
}
