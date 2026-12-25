package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/templates"
)

func routedHosts(t *testing.T, s *Server) map[string]string {
	t.Helper()
	tbl, err := s.routeTable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range tbl.Routes {
		out[r.Host] = r.ServiceID
	}
	return out
}

func decodeDomain(t *testing.T, body []byte) store.Domain {
	t.Helper()
	var d store.Domain
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestCustomDomainVerification(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	mine := e.service(t, "a", "https://gitlab.com/g/a")
	o2 := mkUser(t, e.s, "o2@example.com", "password1", false)
	team2, _ := e.s.store.CreateTeam(ctx, "t2", "t2", o2.ID, false)
	p2, _ := e.s.store.CreateProject(ctx, team2.ID, "p2", "p2")
	theirs, err := e.s.store.CreateService(ctx, &store.Service{ProjectID: p2.ID, Name: "b", Slug: "b", Type: model.TypeWeb,
		Source: model.ServiceSource{Kind: "image", Image: "nginx"}, WebhookSecret: "x"})
	if err != nil {
		t.Fatal(err)
	}
	other := mustLogin(t, e.h, "o2@example.com", "password1")
	mkUser(t, e.s, "admin@example.com", "password1", true)
	admin := mustLogin(t, e.h, "admin@example.com", "password1")
	records := map[string][]string{}
	e.s.lookupTXT = func(_ context.Context, name string) ([]string, error) { return records[name], nil }

	base, base2 := "/api/v1/services/"+mine.ID+"/domains", "/api/v1/services/"+theirs.ID+"/domains"
	in := map[string]string{"hostname": "www.example.com"}
	w := do(t, e.h, "POST", base, e.dev, in)
	d := decodeDomain(t, w.Body.Bytes())
	if w.Code != 201 || d.Verified || d.TXTName != "_paas.www.example.com" || !strings.HasPrefix(d.TXTValue, "paas-verify=") {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	if h := routedHosts(t, e.s); h["www.example.com"] != "" {
		t.Fatal("an unverified domain is routed")
	}
	// A claim does not block another team's, whose token differs.
	w = do(t, e.h, "POST", base2, other, in)
	d2 := decodeDomain(t, w.Body.Bytes())
	if w.Code != 201 || d2.Verified || d2.TXTValue == d.TXTValue {
		t.Fatalf("second claim = %d %s", w.Code, w.Body)
	}
	records["_paas.www.example.com."] = []string{"v=spf1", d2.TXTValue}
	if w := do(t, e.h, "POST", base+"/"+d.ID+"/verify", e.dev, nil); w.Code != 409 {
		t.Fatalf("verify with another team's token = %d %s", w.Code, w.Body)
	}
	if w := do(t, e.h, "POST", base+"/"+d2.ID+"/verify", e.dev, nil); w.Code != 404 {
		t.Fatalf("verify through another service = %d", w.Code)
	}
	if w := do(t, e.h, "POST", base+"/"+d.ID+"/verify", e.view, nil); w.Code != 403 {
		t.Fatalf("viewer verify = %d", w.Code)
	}
	w = do(t, e.h, "POST", base2+"/"+d2.ID+"/verify", other, nil)
	if got := decodeDomain(t, w.Body.Bytes()); w.Code != 200 || !got.Verified || got.TXTValue != "" {
		t.Fatalf("verify = %d %s", w.Code, w.Body)
	}
	if h := routedHosts(t, e.s); h["www.example.com"] != theirs.ID {
		t.Fatalf("routes = %v", h)
	}
	// The proven claim replaced the other one, and the name is taken from now on.
	if l, _ := e.s.store.DomainsForService(ctx, mine.ID); len(l) != 0 {
		t.Fatalf("left claims = %+v", l)
	}
	for who, tok := range map[string]string{"developer": e.dev, "administrator": admin} {
		if w := do(t, e.h, "POST", base, tok, in); w.Code != 409 {
			t.Fatalf("%s adds a verified name = %d %s", who, w.Code, w.Body)
		}
	}
	w = do(t, e.h, "POST", "/api/v1/projects/"+e.proj.ID+"/services", e.dev, map[string]any{"name": "c", "type": "web",
		"source": map[string]string{"kind": "image", "image": "nginx"}, "domain": "www.example.com"})
	if w.Code != 409 {
		t.Fatalf("new service with a verified name = %d %s", w.Code, w.Body)
	}

	// An administrator's domain needs no proof and replaces an open claim.
	in["hostname"] = "app.example.com"
	if w := do(t, e.h, "POST", base2, other, in); w.Code != 201 {
		t.Fatal(w.Code)
	}
	w = do(t, e.h, "POST", base, admin, in)
	if got := decodeDomain(t, w.Body.Bytes()); w.Code != 201 || !got.Verified {
		t.Fatalf("administrator = %d %s", w.Code, w.Body)
	}
	if h := routedHosts(t, e.s); h["app.example.com"] != mine.ID {
		t.Fatalf("routes = %v", h)
	}
	// A record that is there already verifies at once; one that appears later, in the background.
	in["hostname"] = "early.example.com"
	records["_paas.early.example.com."] = []string{d.TXTValue}
	if w := do(t, e.h, "POST", base, e.dev, in); !decodeDomain(t, w.Body.Bytes()).Verified {
		t.Fatalf("early record = %d %s", w.Code, w.Body)
	}
	in["hostname"] = "late.example.com"
	do(t, e.h, "POST", base, e.dev, in)
	records["_paas.late.example.com."] = []string{d.TXTValue}
	e.s.domainTick(ctx)
	if h := routedHosts(t, e.s); h["late.example.com"] != mine.ID {
		t.Fatalf("routes after the tick = %v", h)
	}
	// The service's own platform hostname needs neither proof nor administrator.
	in["hostname"] = "a-p.apps.test"
	if w := do(t, e.h, "POST", base, e.dev, in); w.Code != 201 || !decodeDomain(t, w.Body.Bytes()).Verified {
		t.Fatalf("own generated host = %d %s", w.Code, w.Body)
	}
	in["hostname"] = "b-p2.apps.test"
	if w := do(t, e.h, "POST", base, e.dev, in); w.Code != 400 {
		t.Fatalf("another service's generated host = %d", w.Code)
	}
}

func webTemplate(name string, setupFirst bool) templates.Service {
	return templates.Service{Name: name, Image: "docker.io/library/nginx:1", Type: "web", Port: 80, SetupFirst: setupFirst,
		Env: map[string]string{"SELF": "${url}", "HOST": "${host}", "FIRST": "${svc.web.url}"}}
}

func envOf(t *testing.T, s *Server, serviceID string) map[string]string {
	t.Helper()
	vars, err := s.store.EnvVars(context.Background(), serviceID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, v := range vars {
		out[v.Key], _ = s.box.Decrypt(v.ValueEnc)
	}
	return out
}

// The URLs written into the variables are hostnames the services really hold.
func TestTemplateReservesDomains(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	holder := e.service(t, "holder", "https://gitlab.com/g/a")
	for host, gen := range map[string]bool{"web-p.apps.test": true, "taken.example.com": false} {
		if _, err := e.s.store.AddDomain(ctx, holder.ID, host, gen); err != nil {
			t.Fatal(err)
		}
	}
	list := []templates.Service{webTemplate("web", false), webTemplate("api", false)}
	before, _ := e.s.store.ServicesForProject(ctx, e.proj.ID)
	_, _, err := e.s.installPlan(ctx, e.proj, list, nil, templateOpts{Domain: "taken.example.com", DomainVerified: true})
	if !errors.Is(err, store.ErrHostnameTaken) {
		t.Fatalf("taken domain: %v", err)
	}
	// Taken between the check and the reservation: nothing stays behind.
	if _, err := e.s.createTemplateServices(ctx, e.proj, list, nil, templateOpts{Domain: "taken.example.com", DomainVerified: true}); !errors.Is(err, store.ErrHostnameTaken) {
		t.Fatalf("taken meanwhile: %v", err)
	}
	if after, _ := e.s.store.ServicesForProject(ctx, e.proj.ID); len(after) != len(before) {
		t.Fatalf("services left: %d, had %d", len(after), len(before))
	}

	created, _, err := e.s.installPlan(ctx, e.proj, list, nil, templateOpts{})
	if err != nil {
		t.Fatal(err)
	}
	urls := e.s.servedURLs(ctx, created[0].ID)
	if len(urls) != 1 || urls[0] == "http://web-p.apps.test" || !strings.HasPrefix(urls[0], "http://web-") {
		t.Fatalf("urls = %v", urls)
	}
	web, api := envOf(t, e.s, created[0].ID), envOf(t, e.s, created[1].ID)
	if web["SELF"] != urls[0] || "http://"+web["HOST"] != urls[0] || api["FIRST"] != urls[0] || api["SELF"] != "http://api-p.apps.test" {
		t.Fatalf("env = %v / %v, url %s", web, api, urls[0])
	}

	// A domain that still needs its proof: configured, and reachable on the generated one meanwhile.
	created, _, err = e.s.installPlan(ctx, e.proj, []templates.Service{webTemplate("blog", false)}, nil, templateOpts{Domain: "Blog.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if env := envOf(t, e.s, created[0].ID); env["SELF"] != "http://blog.example.com" {
		t.Fatalf("env = %v", env)
	}
	if urls := e.s.servedURLs(ctx, created[0].ID); len(urls) != 1 || urls[0] != "http://blog-p.apps.test" {
		t.Fatalf("urls = %v", urls)
	}
}

func TestSetupFirstWaitsForPublish(t *testing.T) {
	e := newGitEnv(t)
	ctx := context.Background()
	tpl := &templates.Template{ID: "x", Services: []templates.Service{webTemplate("web", true)}}
	created, _, err := e.s.installTemplateWith(ctx, e.proj, tpl, "app", "", nil, installOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id := created[0].ID
	const host = "app-p.apps.test"
	if env := envOf(t, e.s, id); env["SELF"] != "http://"+host {
		t.Fatalf("env = %v", env)
	}
	if h := routedHosts(t, e.s); h[host] != "" {
		t.Fatal("served before it was published")
	}
	// Another domain does not open it either.
	if _, err := e.s.addCustomDomain(ctx, id, "x.example.com", true, e.s.published(ctx, id)); err != nil {
		t.Fatal(err)
	}
	if h := routedHosts(t, e.s); len(h) != 0 {
		t.Fatalf("routes = %v", h)
	}
	if w := do(t, e.h, "POST", "/api/v1/services/"+id+"/publish", e.view, nil); w.Code != 403 {
		t.Fatalf("viewer publish = %d", w.Code)
	}
	if w := do(t, e.h, "POST", "/api/v1/services/"+id+"/publish", e.dev, nil); w.Code != 200 {
		t.Fatalf("publish = %d %s", w.Code, w.Body)
	}
	if h := routedHosts(t, e.s); h[host] != id || h["x.example.com"] != id {
		t.Fatalf("routes = %v", h)
	}

	// The copies of a batch are handed out as links: public from the start.
	created, _, err = e.s.installTemplateWith(ctx, e.proj, tpl, "copy", "", nil, (&batchInput{}).installOptions())
	if err != nil {
		t.Fatal(err)
	}
	if h := routedHosts(t, e.s); h["copy-p.apps.test"] != created[0].ID {
		t.Fatalf("batch copy is not public: %v", h)
	}
}
