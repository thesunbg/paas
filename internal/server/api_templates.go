package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thesunbg/paas/internal/databases"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/resources"
	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/templates"
	"github.com/thesunbg/paas/internal/util"
)

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, templates.All)
}

// handleInstallTemplate creates a template's databases and services in a project.
func (s *Server) handleInstallTemplate(w http.ResponseWriter, r *http.Request) {
	p := s.projectFor(w, r, r.PathValue("id"), "developer")
	if p == nil {
		return
	}
	tpl, ok := templates.ByID(r.PathValue("template"))
	if !ok {
		writeError(w, 404, "unknown template")
		return
	}
	if err := s.checkCounts(r, p.TeamID, 0, len(tpl.Services), len(tpl.Databases)); err != nil {
		writeError(w, 403, err.Error())
		return
	}
	var in struct {
		Domain string `json:"domain"`
		// Env holds the values of the template's inputs, by service.
		Env map[string]map[string]string `json:"env"`
		// Name replaces the template's main name (its first service, and the databases
		// named like it); "" keeps it. Names already taken get a -2, -3… suffix.
		Name string `json:"name"`
		// Size and QoS of the main service ("" keeps the template's): medium for heavy
		// workflows, guaranteed so that it is never pushed out when memory runs short.
		Size string `json:"size"`
		QoS  string `json:"qos"`
	}
	_ = decode(r, &in)
	if err := validInstallSize(in.Size, in.QoS); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	in.Domain = strings.ToLower(strings.TrimSpace(in.Domain))
	if in.Domain != "" {
		if err := s.checkCustomDomain(r, in.Domain); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	if err := s.checkQuota(r.Context(), p.TeamID, planUsage(sizedServices(tpl.Services, in.Size, in.QoS), tpl.Databases, nil, in.Domain)); err != nil {
		writeLimitError(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	created, dbs, err := s.installTemplateWith(ctx, p, tpl, in.Name, in.Domain, in.Env, installOptions{Size: in.Size, QoS: in.QoS, DomainVerified: currentUser(r).IsAdmin})
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	u := currentUser(r)
	s.store.Audit(ctx, &u.ID, &p.TeamID, "template.install", tpl.ID)
	writeJSON(w, 201, map[string]any{"services": created, "databases": dbs})
}

// installTemplate installs a built-in template in a project: name replaces its main
// name ("" keeps it; taken names get a -2, -3… suffix), env holds the values of
// its inputs by service.
// sleep, when enabled, is given to the plan's public web services (batches); a
// private service or a worker could not be woken by a request, so they never sleep.
// installOptions are per-install choices on top of a template.
type installOptions struct {
	Sleep model.SleepPolicy
	// SleepExplicit: sleep was asked for, so it also applies to KeepAwake services.
	SleepExplicit bool
	// Size and QoS replace those of the template's main service (its first).
	Size, QoS string
	// Restricted adds each service's Restricted env (a class on one server).
	Restricted bool
	// Published serves SetupFirst services right away.
	Published bool
	// DomainVerified: the custom domain needs no proof (an administrator's request).
	DomainVerified bool
}

// validInstallSize checks the size and QoS a caller asked for ("" keeps the template's).
func validInstallSize(size, qos string) error {
	if size != "" {
		if _, ok := resources.SizeByName(size); !ok {
			return fmt.Errorf("unknown size %q", size)
		}
	}
	switch qos {
	case "", model.QoSGuaranteed, model.QoSBurstable, model.QoSBestEffort:
		return nil
	}
	return fmt.Errorf("qos must be %s, %s or %s", model.QoSGuaranteed, model.QoSBurstable, model.QoSBestEffort)
}

// sizedServices returns a copy of svcs whose first (main) service has size and qos when set.
func sizedServices(svcs []templates.Service, size, qos string) []templates.Service {
	out := slices.Clone(svcs)
	if len(out) > 0 {
		out[0].Size = firstNonEmpty(size, out[0].Size)
		out[0].QoS = firstNonEmpty(qos, out[0].QoS)
	}
	return out
}

func (s *Server) installTemplate(ctx context.Context, p *store.Project, tpl *templates.Template, name, domain string, env map[string]map[string]string, sleep model.SleepPolicy) ([]*store.Service, []*store.Database, error) {
	return s.installTemplateWith(ctx, p, tpl, name, domain, env, installOptions{Sleep: sleep})
}

func (s *Server) installTemplateWith(ctx context.Context, p *store.Project, tpl *templates.Template, name, domain string, env map[string]map[string]string, io installOptions) ([]*store.Service, []*store.Database, error) {
	// Copy the services: the catalogue is shared, the values are this install's.
	svcs := make([]templates.Service, len(tpl.Services))
	for i, ts := range tpl.Services {
		vars := make(map[string]string, len(ts.Env))
		for k, v := range ts.Env {
			vars[k] = v
		}
		for _, input := range ts.Inputs {
			v := strings.TrimSpace(env[ts.Name][input.Key])
			if v == "" {
				if input.Required {
					return nil, nil, fmt.Errorf("%s: %s is required", ts.Name, input.Key)
				}
				continue
			}
			vars[input.Key] = v
		}
		if io.Restricted {
			for k, v := range ts.Restricted { // after the inputs: a learner's value does not lift it
				vars[k] = v
			}
		}
		ts.Env = vars
		svcs[i] = ts
	}
	svcs = sizedServices(svcs, io.Size, io.QoS)
	opts := templateOpts{Domain: domain, Rename: map[string]string{}, Sleep: io.Sleep, SleepExplicit: io.SleepExplicit,
		Published: io.Published, DomainVerified: io.DomainVerified}
	if tpl.Repo != "" {
		opts.Repo = &model.ServiceSource{Kind: "git", Repo: tpl.Repo, Branch: firstNonEmpty(tpl.Branch, "main")}
	}
	if n := util.Slugify(name); strings.TrimSpace(name) != "" && n != tpl.Services[0].Name {
		main := tpl.Services[0].Name
		opts.Rename[main] = n
		for _, d := range tpl.Databases {
			if d.Name == main {
				opts.Rename[d.Name] = n
			}
		}
	}
	if err := s.freeNames(ctx, p, svcs, tpl.Databases, &opts); err != nil {
		return nil, nil, err
	}
	return s.installPlan(ctx, p, svcs, tpl.Databases, opts)
}

// handleImportCompose creates services and managed databases from a pasted docker-compose.yml.
func (s *Server) handleImportCompose(w http.ResponseWriter, r *http.Request) {
	p := s.projectFor(w, r, r.PathValue("id"), "developer")
	if p == nil {
		return
	}
	var in struct {
		Compose string `json:"compose"`
	}
	if err := decode(r, &in); err != nil || in.Compose == "" {
		writeError(w, 400, "compose (the YAML content) is required")
		return
	}
	plan, err := templates.ParseCompose([]byte(in.Compose), templates.ComposeOptions{})
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if err := s.checkCounts(r, p.TeamID, 0, len(plan.Services), len(plan.Databases)); err != nil {
		writeError(w, 403, err.Error())
		return
	}
	if err := s.checkQuota(r.Context(), p.TeamID, planUsage(plan.Services, plan.Databases, nil, "")); err != nil {
		writeLimitError(w, err)
		return
	}
	created, dbs, err := s.installPlan(context.WithoutCancel(r.Context()), p, plan.Services, plan.Databases, templateOpts{})
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	writeJSON(w, 201, map[string]any{"services": created, "databases": dbs, "warnings": plan.Warnings})
}

// handleImportRepo creates every service of a repository's docker-compose file:
// services with a build section are built from the repository, database
// containers become managed databases linked to the services that use them.
// POST /api/v1/projects/{id}/import-repo {repo, branch, installation_id, git_token, compose_path, domain}
func (s *Server) handleImportRepo(w http.ResponseWriter, r *http.Request) {
	p := s.projectFor(w, r, r.PathValue("id"), "developer")
	if p == nil {
		return
	}
	var in struct {
		Repo           string `json:"repo"`
		Branch         string `json:"branch"`
		InstallationID int64  `json:"installation_id"`
		GitToken       string `json:"git_token"`
		ComposePath    string `json:"compose_path"`
		Domain         string `json:"domain"`
		// Env holds the values the user filled in, by service: {"backend": {"OPENAI_API_KEY": "…"}}.
		Env map[string]map[string]string `json:"env"`
		// Rename and Existing resolve names already taken (see templateOpts).
		Rename   map[string]string `json:"rename"`
		Existing map[string]string `json:"existing"`
	}
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if in.Repo == "" {
		writeError(w, 400, "repo is required")
		return
	}
	if in.Branch == "" {
		in.Branch = "main"
	}
	in.Domain = strings.ToLower(strings.TrimSpace(in.Domain))
	if in.Domain != "" {
		if err := s.checkCustomDomain(r, in.Domain); err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	rep, status, err := s.inspectRepo(r.Context(), p, proto.DetectRequest{Repo: in.Repo, Branch: in.Branch, GitToken: in.GitToken, ComposePath: in.ComposePath}, in.InstallationID)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if rep.Compose == nil {
		writeError(w, 422, "no docker-compose file with services built from the repository was found")
		return
	}
	dir := path.Dir(rep.Compose.Path)
	plan, err := templates.ParseCompose([]byte(rep.Compose.Content), templates.ComposeOptions{Dir: dir, Repo: true, Files: rep.Compose.Files})
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	for i := range plan.Services {
		svc := &plan.Services[i]
		for k, v := range in.Env[svc.Name] {
			if !envKeyRe.MatchString(k) {
				writeError(w, 400, "invalid environment variable name "+k)
				return
			}
			if v != "" {
				svc.Env[k] = v
			}
		}
		var unset []string
		for _, i := range svc.Inputs {
			if _, set := svc.Env[i.Key]; i.Required && !set {
				unset = append(unset, i.Key)
			}
		}
		if len(unset) > 0 {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s: %s not set yet (add in the service's Environment)", svc.Name, strings.Join(unset, ", ")))
		}
	}
	if err := s.checkCounts(r, p.TeamID, 0, len(plan.Services), len(plan.Databases)); err != nil {
		writeError(w, 403, err.Error())
		return
	}
	if err := s.checkQuota(r.Context(), p.TeamID, planUsage(plan.Services, plan.Databases, in.Existing, in.Domain)); err != nil {
		writeLimitError(w, err)
		return
	}
	src := &model.ServiceSource{Kind: "git", Repo: in.Repo, Branch: in.Branch, AutoDeploy: true, InstallationID: in.InstallationID}
	opts := templateOpts{Domain: in.Domain, Repo: src, Rename: in.Rename, Existing: in.Existing, DomainVerified: currentUser(r).IsAdmin}
	if in.GitToken != "" {
		enc, err := s.box.Encrypt(in.GitToken)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		opts.GitTokenEnc = enc
	}
	ctx := context.WithoutCancel(r.Context())
	created, dbs, err := s.installPlan(ctx, p, plan.Services, plan.Databases, opts)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	u := currentUser(r)
	s.store.Audit(ctx, &u.ID, &p.TeamID, "repo.import", in.Repo+" "+rep.Compose.Path)
	writeJSON(w, 201, map[string]any{"services": created, "databases": dbs, "warnings": plan.Warnings, "compose_path": rep.Compose.Path})
}

type templateOpts struct {
	// Rename gives a service or database of the plan another name (plan name ->
	// new name), for names already taken in the project.
	Rename map[string]string
	// Existing links a database of the plan to a database of the project
	// instead of creating it (plan name -> database ID).
	Existing    map[string]string
	Domain      string               // custom domain of the first public service
	Repo        *model.ServiceSource // repository of services with a build section
	GitTokenEnc string
	Sleep       model.SleepPolicy // public web services get it (batches)
	// SleepExplicit: Sleep also applies to KeepAwake services.
	SleepExplicit bool
	// Published and DomainVerified: see installOptions.
	Published, DomainVerified bool
}

// freeNames renames the plan's services and databases whose name is already taken in the
// project to the first free name-2, name-3…, so installing a template twice just works.
func (s *Server) freeNames(ctx context.Context, p *store.Project, svcs []templates.Service, tdbs []templates.Database, opts *templateOpts) error {
	existing, err := s.store.ServicesForProject(ctx, p.ID)
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, e := range existing {
		taken[e.Slug] = true
	}
	dbs, err := s.store.DatabasesForProject(ctx, p.ID)
	if err != nil {
		return err
	}
	for _, d := range dbs {
		taken["db:"+d.Name] = true
	}
	// A dedicated database runs as a service of the same name in the project (its
	// host is <name>.<project>.internal), so its name must be free as both.
	free := func(plan string, keys ...func(string) string) {
		base := util.Slugify(opts.name(plan))
		name := base
		clash := func(n string) bool {
			for _, k := range keys {
				if taken[k(n)] {
					return true
				}
			}
			return false
		}
		for i := 2; clash(name); i++ {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		for _, k := range keys {
			taken[k(name)] = true
		}
		if name != plan {
			opts.Rename[plan] = name
		}
	}
	svcKey := func(n string) string { return n }
	dbKey := func(n string) string { return "db:" + n }
	for _, ts := range svcs {
		free(ts.Name, svcKey)
	}
	for _, d := range tdbs {
		switch {
		case opts.Existing[d.Name] != "":
		case d.Mode == "dedicated":
			free(d.Name, dbKey, svcKey)
		default:
			free(d.Name, dbKey)
		}
	}
	return nil
}

// installPlan creates databases and then services, rejecting name clashes up front.
func (o templateOpts) name(plan string) string {
	if r := strings.TrimSpace(o.Rename[plan]); r != "" {
		return r
	}
	return plan
}

func (s *Server) installPlan(ctx context.Context, p *store.Project, svcs []templates.Service, tdbs []templates.Database, opts templateOpts) ([]*store.Service, []*store.Database, error) {
	existing, err := s.store.ServicesForProject(ctx, p.ID)
	if err != nil {
		return nil, nil, err
	}
	// Refuse what cannot work before anything is created.
	for _, ts := range svcs {
		if ts.Build != nil {
			continue
		}
		if err := s.checkSourceImage(ts.Image); err != nil {
			return nil, nil, fmt.Errorf("service %s: %w", ts.Name, err)
		}
	}
	if opts.Domain = strings.ToLower(strings.TrimSpace(opts.Domain)); opts.Domain != "" {
		if err := s.hostnameFree(ctx, opts.Domain); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", opts.Domain, err)
		}
	}
	taken := map[string]bool{}
	for _, e := range existing {
		taken[e.Slug] = true
	}
	if dbs, err := s.store.DatabasesForProject(ctx, p.ID); err == nil {
		for _, d := range dbs {
			taken["db:"+d.Name] = true
		}
	}
	for _, ts := range svcs {
		slug := util.Slugify(opts.name(ts.Name))
		if slug == "" {
			return nil, nil, fmt.Errorf("service %s: the name must contain letters or digits", ts.Name)
		}
		if taken[slug] {
			return nil, nil, fmt.Errorf("a service named %q already exists in this project; choose another name", slug)
		}
		taken[slug] = true
	}
	reuse := map[string]*store.Database{}
	for _, tdb := range tdbs {
		if id := opts.Existing[tdb.Name]; id != "" {
			db, err := s.store.DatabaseByID(ctx, id)
			if err != nil || db.ProjectID != p.ID {
				return nil, nil, fmt.Errorf("database %s: the database to reuse is not in this project", tdb.Name)
			}
			if db.Engine != tdb.Engine {
				return nil, nil, fmt.Errorf("database %s: %s is %s, not %s", tdb.Name, db.Name, db.Engine, tdb.Engine)
			}
			reuse[tdb.Name] = db
			continue
		}
		name := util.Slugify(opts.name(tdb.Name))
		if name == "" {
			return nil, nil, fmt.Errorf("database %s: the name must contain letters or digits", tdb.Name)
		}
		if taken["db:"+name] {
			return nil, nil, fmt.Errorf("a database named %q already exists in this project; choose another name or use the existing one", name)
		}
		taken["db:"+name] = true
	}
	dbValues := map[string]templates.DBValues{}
	var createdDBs []*store.Database
	var dbIDs []string
	for _, tdb := range tdbs {
		if db := reuse[tdb.Name]; db != nil {
			dbValues[tdb.Name] = s.templateDBValues(p, db)
			dbIDs = append(dbIDs, db.ID)
			continue
		}
		version := tdb.Version
		if _, err := databases.CheckCreate(tdb.Engine, version, time.Now()); err != nil {
			version = "" // not offered or past EOL: the engine's default
		}
		dbIn := CreateDatabaseInput{Name: opts.name(tdb.Name), Engine: tdb.Engine, Mode: tdb.Mode, Version: version}
		if tdb.BackupHours > 0 {
			dbIn.BackupHours = &tdb.BackupHours
		}
		db, err := s.createDatabase(ctx, p, dbIn)
		if err != nil {
			return nil, createdDBs, fmt.Errorf("database %s: %v", tdb.Name, err)
		}
		createdDBs = append(createdDBs, db)
		dbIDs = append(dbIDs, db.ID)
		dbValues[tdb.Name] = s.templateDBValues(p, db)
	}
	created, err := s.createTemplateServices(ctx, p, svcs, dbValues, opts, dbIDs...)
	return created, createdDBs, err
}

func (s *Server) templateDBValues(p *store.Project, db *store.Database) templates.DBValues {
	pass, _ := s.box.Decrypt(db.PasswordEnc)
	host := internalHost("shared-"+db.Engine, systemProjectSlug)
	if db.Mode == "dedicated" {
		host = internalHost(util.Slugify(db.Name), p.Slug)
	}
	port := databases.Engines[db.Engine].Port
	c := databases.Credentials{Host: host, Port: port, DBName: db.DBName, Username: db.Username, Password: pass}
	return templates.DBValues{ID: db.ID, Host: host, Port: strconv.Itoa(port), User: db.Username, Password: pass, Name: db.DBName, URL: databases.URL(db.Engine, c)}
}

func (s *Server) createTemplateServices(ctx context.Context, p *store.Project, list []templates.Service, dbs map[string]templates.DBValues, opts templateOpts, waitDBs ...string) ([]*store.Service, error) {
	// Rows first, then their hostnames, then the variables: services reference each other's
	// public URLs (${svc.<name>.url}), which must be the hostnames they really hold.
	var out []*store.Service
	fail := func(err error) ([]*store.Service, error) {
		for _, svc := range out { // nothing was deployed yet
			_ = s.store.DeleteService(ctx, svc.ID)
		}
		return nil, err
	}
	for _, ts := range list {
		name := opts.name(ts.Name)
		slug := util.Slugify(name)
		typ := model.TypeWeb
		if ts.Type == "worker" || ts.Port == 0 {
			typ = model.TypeWorker
		}
		spec := model.ServiceSpec{Port: ts.Port, Replicas: 1, Image: ts.Image, Volumes: ts.Volumes, Command: ts.Command}
		for _, d := range ts.DependsOn {
			spec.DependsOn = append(spec.DependsOn, util.Slugify(opts.name(d)))
		}
		hcTimeout := 180
		if ts.HealthTimeout > hcTimeout {
			hcTimeout = ts.HealthTimeout
		}
		if ts.Health != "" {
			spec.HealthCheck = model.HealthCheck{Type: "http", Path: ts.Health, TimeoutSec: hcTimeout}
		} else {
			spec.HealthCheck = model.HealthCheck{TimeoutSec: hcTimeout}
		}
		size, ok := resources.SizeByName(firstNonEmpty(ts.Size, "small"))
		if !ok {
			size, _ = resources.SizeByName("small")
		}
		resources.Apply(&spec, size, firstNonEmpty(ts.QoS, model.QoSBurstable))
		spec.VolumeBackupHours = ts.VolumeBackupHours
		if opts.Sleep.Enabled && typ == model.TypeWeb && !ts.Private && (!ts.KeepAwake || opts.SleepExplicit) {
			spec.Sleep = opts.Sleep
		}
		if err := resources.Normalize(typ, &spec); err != nil {
			return fail(fmt.Errorf("%s: %w", ts.Name, err))
		}
		svc := &store.Service{
			ProjectID: p.ID, Name: name, Slug: slug, Type: typ,
			Source: model.ServiceSource{Kind: "image", Image: ts.Image}, Spec: spec, WebhookSecret: util.RandomToken(20),
		}
		if ts.Build != nil {
			if opts.Repo == nil {
				return fail(fmt.Errorf("%s is built from source and needs a repository", ts.Name))
			}
			svc.Source = *opts.Repo
			svc.Source.RootDir, svc.Source.Dockerfile = ts.Build.RootDir, ts.Build.Dockerfile
			svc.Build = model.BuildConfig{Builder: "dockerfile", DockerfileContent: ts.Build.Content}
			svc.GitTokenEnc = opts.GitTokenEnc
			svc.Spec.Image = ""
		}
		svc, err := s.store.CreateService(ctx, svc)
		if err != nil {
			if store.IsUniqueViolation(err) {
				return fail(fmt.Errorf("a service named %q already exists in this project", slug))
			}
			return fail(err)
		}
		out = append(out, svc)
	}
	hosts := map[string]string{}
	urls := map[string]string{}
	first := true
	for i, ts := range list {
		if ts.Private || out[i].Type != model.TypeWeb {
			continue
		}
		custom := ""
		if first {
			custom = opts.Domain
		}
		first = false
		host, err := s.reserveHost(ctx, p, out[i], custom, opts.DomainVerified, opts.Published || !ts.SetupFirst)
		if err != nil {
			return fail(fmt.Errorf("%s: %w", ts.Name, err))
		}
		hosts[ts.Name], urls[ts.Name] = host, s.urlFor(host)
	}
	for i, ts := range list {
		svc := out[i]
		for k, v := range ts.Env {
			_ = s.store.SetEnvVar(ctx, svc.ID, k, s.box.MustEncrypt(templates.ExpandWith(v, dbs, urls, urls[ts.Name], hosts[ts.Name])))
		}
		for env, name := range ts.Links {
			if d, ok := dbs[name]; ok {
				_ = s.store.LinkDatabase(ctx, svc.ID, d.ID, env)
			}
		}
		svcCopy := svc
		go func() {
			// Deploy once the databases accept connections and the services it
			// depends on run (their names must resolve when it starts).
			ctx := context.Background()
			if err := s.waitDatabasesReady(ctx, waitDBs, 10*time.Minute); err != nil {
				// Starting it anyway would only fail later with a misleading
				// "password authentication failed": say what is wrong instead.
				s.failUndeployed(ctx, svcCopy, err.Error()+"; fix the database (Databases), then deploy this service")
				return
			}
			s.waitServicesUp(ctx, p.ID, svcCopy.Spec.DependsOn, 20*time.Minute)
			_, _ = s.QueueDeployment(ctx, svcCopy, "template", "", "", nil)
		}()
	}
	return out, nil
}

// reserveHost gives a new service its hostname and returns the one its URLs use: the custom
// domain, else the generated one (with a suffix when another service has it). A custom
// domain that still needs its DNS proof comes with the generated one, to be reachable meanwhile.
func (s *Server) reserveHost(ctx context.Context, p *store.Project, svc *store.Service, custom string, verified, published bool) (string, error) {
	if custom != "" {
		d, err := s.addCustomDomain(ctx, svc.ID, custom, verified, published)
		if err != nil || d.Verified {
			return custom, err
		}
	}
	gen := store.Domain{ServiceID: svc.ID, Hostname: s.generatedDomain(svc.Slug, p.Slug), IsGenerated: true, Verified: true, Published: published}
	_, err := s.store.CreateDomain(ctx, gen)
	if errors.Is(err, store.ErrHostnameTaken) {
		gen.Hostname = s.generatedDomain(svc.Slug+"-"+util.RandomToken(2), p.Slug)
		_, err = s.store.CreateDomain(ctx, gen)
	}
	return firstNonEmpty(custom, gen.Hostname), err
}

// waitDatabasesReady waits for the databases to be provisioned. It reports one
// that failed (or is still not ready at the deadline).
func (s *Server) waitDatabasesReady(ctx context.Context, ids []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for _, id := range ids {
		for {
			db, err := s.store.DatabaseByID(ctx, id)
			if err != nil || db.Status == "ready" {
				break
			}
			if db.Status == "failed" {
				return fmt.Errorf("database %s could not be created: %s", db.Name, db.Error)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("database %s is still %s", db.Name, db.Status)
			}
			time.Sleep(2 * time.Second)
		}
	}
	return nil
}

// failUndeployed records why a new service was not deployed, as a failed deployment.
func (s *Server) failUndeployed(ctx context.Context, svc *store.Service, msg string) {
	d, err := s.store.CreateDeployment(ctx, &store.Deployment{ServiceID: svc.ID, Status: "queued", Trigger: "template"})
	if err == nil {
		_ = s.store.SetDeploymentStatus(ctx, d.ID, "failed", msg)
	}
	_ = s.store.SetServiceStatus(ctx, svc.ID, model.StatusFailed)
	slog.Warn("template service not deployed", "service", svc.Slug, "reason", msg)
}

// inspectRepo clones a repository on a build node and analyzes it.
func (s *Server) inspectRepo(ctx context.Context, p *store.Project, req proto.DetectRequest, installationID int64) (*proto.DetectReply, int, error) {
	if installationID != 0 {
		if err := s.checkInstallation(ctx, p.TeamID, installationID); err != nil {
			return nil, 400, err
		}
		auth, err := s.gitToken(ctx, &store.Service{ProjectID: p.ID, Source: model.ServiceSource{InstallationID: installationID, Repo: req.Repo}})
		if err != nil {
			return nil, 502, err
		}
		req.GitToken, req.GitUser = auth.Token, auth.User
	} else if req.GitToken == "" {
		// The team's credential for the repository's host, if any.
		auth, err := s.teamGitAuth(ctx, p.TeamID, req.Repo)
		if err != nil {
			return nil, 500, err
		}
		req.GitToken, req.GitUser = auth.Token, auth.User
	}
	node, err := s.pickBuildNode(ctx)
	if err != nil {
		return nil, 503, err
	}
	var rep proto.DetectReply
	if err := s.requestAgent(ctx, node.ID, proto.CmdDetect, req, &rep, 3*time.Minute); err != nil {
		return nil, 502, err
	}
	if rep.Error != "" {
		return &rep, 422, errors.New(rep.Error)
	}
	return &rep, 200, nil
}

// handleDetect inspects a repository on a build node so the UI can preselect type and port.
func (s *Server) handleDetect(w http.ResponseWriter, r *http.Request) {
	p := s.projectFor(w, r, r.PathValue("id"), "developer")
	if p == nil {
		return
	}
	var in struct {
		proto.DetectRequest
		InstallationID int64 `json:"installation_id"`
	}
	if err := decode(r, &in); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if in.Repo == "" {
		writeError(w, 400, "repo is required")
		return
	}
	if in.Branch == "" {
		in.Branch = "main"
	}
	rep, status, err := s.inspectRepo(r.Context(), p, in.DetectRequest, in.InstallationID)
	if err != nil {
		if rep != nil {
			writeJSON(w, status, rep)
			return
		}
		writeError(w, status, err.Error())
		return
	}
	out := struct {
		*proto.DetectReply
		ComposePlan *composePreview `json:"compose_plan,omitempty"`
	}{DetectReply: rep}
	if rep.Compose != nil {
		if plan, err := templates.ParseCompose([]byte(rep.Compose.Content), templates.ComposeOptions{Dir: path.Dir(rep.Compose.Path), Repo: true, Files: rep.Compose.Files}); err == nil {
			out.ComposePlan = previewOf(plan)
			s.markConflicts(r.Context(), p, out.ComposePlan)
		}
		// The browser only needs the summary; env files can hold secrets.
		rep.Compose.Content, rep.Compose.Files = "", nil
	}
	writeJSON(w, 200, out)
}

// composePreview is what importing a compose file will create, for the UI to
// show (and collect missing variables) before anything is created.
type composePreview struct {
	Services  []previewService  `json:"services"`
	Databases []previewDatabase `json:"databases"`
	Warnings  []string          `json:"warnings"`
}

type previewDatabase struct {
	templates.Database
	// Taken: the name is used in the project; Suggested is a free one, and
	// Existing the database of the same engine and name that could be reused.
	Taken     bool              `json:"taken,omitempty"`
	Suggested string            `json:"suggested,omitempty"`
	Existing  *existingDatabase `json:"existing,omitempty"`
}

type existingDatabase struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Engine  string `json:"engine"`
	Version string `json:"version"`
}

type previewService struct {
	Name       string               `json:"name"`
	Public     bool                 `json:"public"`
	Port       int                  `json:"port,omitempty"`
	Dockerfile string               `json:"dockerfile,omitempty"`
	Image      string               `json:"image,omitempty"`
	Links      map[string]string    `json:"links,omitempty"`
	DependsOn  []string             `json:"depends_on,omitempty"`
	Inputs     []templates.EnvInput `json:"inputs"`
	EnvCount   int                  `json:"env_count"`
	Taken      bool                 `json:"taken,omitempty"`
	Suggested  string               `json:"suggested,omitempty"`
	// ReachedBy lists the services of the plan that call this one by name.
	ReachedBy []string `json:"reached_by,omitempty"`
}

func previewOf(plan *templates.ComposePlan) *composePreview {
	out := &composePreview{Services: []previewService{}, Databases: []previewDatabase{}, Warnings: plan.Warnings}
	for _, d := range plan.Databases {
		out.Databases = append(out.Databases, previewDatabase{Database: d})
	}
	for _, s := range plan.Services {
		ps := previewService{
			Name: s.Name, Public: !s.Private && s.Port > 0 && s.Type != "worker", Port: s.Port, Image: s.Image,
			Links: s.Links, DependsOn: s.DependsOn, Inputs: s.Inputs, EnvCount: len(s.Env),
		}
		if ps.Inputs == nil {
			ps.Inputs = []templates.EnvInput{}
		}
		if s.Build != nil {
			ps.Dockerfile = path.Join(s.Build.RootDir, firstNonEmpty(s.Build.Dockerfile, "Dockerfile"))
		}
		for _, o := range plan.Services {
			if slices.Contains(o.DependsOn, s.Name) {
				ps.ReachedBy = append(ps.ReachedBy, o.Name)
			}
		}
		out.Services = append(out.Services, ps)
	}
	return out
}

// markConflicts flags the names of a plan already used in the project and
// suggests free ones.
func (s *Server) markConflicts(ctx context.Context, p *store.Project, cp *composePreview) {
	taken := map[string]bool{}
	if svcs, err := s.store.ServicesForProject(ctx, p.ID); err == nil {
		for _, e := range svcs {
			taken[e.Slug] = true
		}
	}
	dbs, _ := s.store.DatabasesForProject(ctx, p.ID)
	dbTaken := map[string]bool{}
	for _, d := range dbs {
		dbTaken[d.Name] = true
	}
	free := func(base string, used map[string]bool) string {
		for i := 2; ; i++ {
			if n := fmt.Sprintf("%s-%d", base, i); !used[n] {
				used[n] = true
				return n
			}
		}
	}
	for i := range cp.Services {
		ps := &cp.Services[i]
		if slug := util.Slugify(ps.Name); taken[slug] {
			ps.Taken, ps.Suggested = true, free(slug, taken)
		}
	}
	for i := range cp.Databases {
		pd := &cp.Databases[i]
		name := util.Slugify(pd.Name)
		if !dbTaken[name] {
			continue
		}
		pd.Taken, pd.Suggested = true, free(name, dbTaken)
		for _, d := range dbs {
			if d.Name == name && d.Engine == pd.Engine {
				pd.Existing = &existingDatabase{ID: d.ID, Name: d.Name, Engine: d.Engine, Version: d.Version}
			}
		}
	}
}
