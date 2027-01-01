// Package build turns a git commit into a runnable image (or a static site
// directory) using git and BuildKit.
package build

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/thesunbg/paas/internal/detect"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/safeyaml"
	"github.com/thesunbg/paas/internal/templates"
)

// Builder runs builds on a build node.
type Builder struct {
	BuildkitAddr  string
	WorkDir       string // scratch space for checkouts
	StaticDir     string // where static site outputs are stored
	AllowLocalGit bool
	sem           chan struct{}
}

func New(buildkitAddr, dataDir string, concurrency int) *Builder {
	if concurrency <= 0 {
		concurrency = 2
	}
	return &Builder{
		BuildkitAddr: buildkitAddr,
		WorkDir:      filepath.Join(dataDir, "builds"),
		StaticDir:    filepath.Join(dataDir, "static"),
		sem:          make(chan struct{}, concurrency),
	}
}

// Logger receives build output lines.
type Logger func(line string)

// Build executes the full pipeline and returns the result.
func (b *Builder) Build(ctx context.Context, req proto.BuildRequest, log Logger) (rep proto.BuildReply) {
	select {
	case b.sem <- struct{}{}:
	case <-ctx.Done():
		return proto.BuildReply{Error: ctx.Err().Error()}
	default:
		log("waiting for a free build slot...")
		select {
		case b.sem <- struct{}{}:
		case <-ctx.Done():
			return proto.BuildReply{Error: ctx.Err().Error()}
		}
	}
	defer func() { <-b.sem }()

	start := time.Now()
	work := filepath.Join(b.WorkDir, req.DeploymentID)
	_ = os.RemoveAll(work)
	if err := os.MkdirAll(work, 0o755); err != nil {
		return proto.BuildReply{Error: err.Error()}
	}
	defer os.RemoveAll(work)

	src := filepath.Join(work, "src")
	sha, msg, err := b.checkout(ctx, req, src, log)
	if err != nil {
		return proto.BuildReply{Error: err.Error()}
	}
	rep.CommitSHA, rep.CommitMessage = sha, msg

	root := src
	if req.RootDir != "" && req.RootDir != "/" && req.RootDir != "." {
		root = filepath.Join(src, filepath.Clean("/"+req.RootDir))
		if !strings.HasPrefix(root, src) {
			return proto.BuildReply{Error: "invalid root directory"}
		}
		if _, err := os.Stat(root); err != nil {
			return proto.BuildReply{Error: fmt.Sprintf("root directory %q not found in repository", req.RootDir)}
		}
	}

	if req.Build.DockerfileContent != "" {
		const name = "Dockerfile.paas"
		if err := os.WriteFile(filepath.Join(root, name), []byte(req.Build.DockerfileContent), 0o644); err != nil {
			return proto.BuildReply{Error: err.Error()}
		}
		req.Dockerfile, req.Build.Builder = name, "dockerfile"
		log("==> using the Dockerfile provided by the template")
	}

	keys := make([]string, 0, len(req.BuildEnv))
	for k := range req.BuildEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	plan, err := detect.Detect(root, detect.Options{ServiceType: req.ServiceType, Build: req.Build, Dockerfile: req.Dockerfile, BuildEnvKeys: keys, CacheScope: req.ProjectID})
	if err != nil {
		return proto.BuildReply{Error: err.Error()}
	}
	rep.Detected = plan.Summary()
	rep.Port = plan.Port
	rep.Prisma = plan.Prisma
	log(fmt.Sprintf("==> detected %s", plan.Summary()))
	if plan.UserDockerfile != "" {
		if err := vetDockerfile(filepath.Join(root, plan.UserDockerfile), req.ProjectID); err != nil {
			return proto.BuildReply{Error: err.Error(), CommitSHA: sha, CommitMessage: msg, Detected: rep.Detected}
		}
	}

	dfDir := root
	dfName := plan.UserDockerfile
	if plan.Dockerfile != "" {
		dfDir = filepath.Join(work, "dockerfile")
		if err := os.MkdirAll(dfDir, 0o755); err != nil {
			return proto.BuildReply{Error: err.Error()}
		}
		dfName = "Dockerfile"
		if err := os.WriteFile(filepath.Join(dfDir, dfName), []byte(plan.Dockerfile), 0o644); err != nil {
			return proto.BuildReply{Error: err.Error()}
		}
		log("==> generated Dockerfile:")
		for _, l := range strings.Split(strings.TrimSpace(plan.Dockerfile), "\n") {
			log("    " + l)
		}
		ensureDockerignore(root)
	}

	envFile := filepath.Join(work, "build.env")
	if err := writeEnvFile(envFile, req.BuildEnv); err != nil {
		return proto.BuildReply{Error: err.Error()}
	}

	args := []string{"--addr", b.BuildkitAddr, "build", "--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + root,
		"--local", "dockerfile=" + dfDir,
		"--opt", "filename=" + dfName,
		"--secret", "id=paasenv,src=" + envFile,
	}
	if plan.UserDockerfile != "" {
		// Generated Dockerfiles read env through the secret mount only; for user Dockerfiles pass
		// just the variables they declare with ARG.
		// Never resolve a base from the node's local image store: images built for other tenants
		// live there as paas.local/<service>:<deployment>. With pull, paas.local fails to resolve.
		args = append(args, "--opt", "image-resolve-mode=pull")
		declared := declaredArgs(filepath.Join(root, plan.UserDockerfile))
		for _, k := range keys {
			if declared[k] {
				args = append(args, "--opt", "build-arg:"+k+"="+req.BuildEnv[k])
			}
		}
	}
	if plan.Static {
		dest := filepath.Join(b.StaticDir, req.ServiceID, req.DeploymentID)
		_ = os.RemoveAll(dest)
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return proto.BuildReply{Error: err.Error()}
		}
		args = append(args, "--output", "type=local,dest="+dest)
		rep.StaticPath = dest
	} else {
		args = append(args, "--output", "type=image,name="+req.ImageName+",unpack=true")
		rep.Image = req.ImageName
	}
	log("==> building with BuildKit")
	if err := runStreaming(ctx, log, "", nil, "buildctl", args...); err != nil {
		if rep.StaticPath != "" {
			_ = os.RemoveAll(rep.StaticPath)
		}
		return proto.BuildReply{Error: "build failed: " + err.Error(), CommitSHA: sha, CommitMessage: msg, Detected: rep.Detected, Prisma: rep.Prisma}
	}
	if plan.Static {
		if err := removeSpecial(rep.StaticPath, log); err != nil {
			_ = os.RemoveAll(rep.StaticPath)
			return proto.BuildReply{Error: "build failed: clean static output: " + err.Error(), CommitSHA: sha, CommitMessage: msg, Detected: rep.Detected, Prisma: rep.Prisma}
		}
		if _, err := os.Stat(filepath.Join(rep.StaticPath, "index.html")); err != nil {
			log("warning: build output has no index.html")
		}
	}
	log(fmt.Sprintf("==> build finished in %s", time.Since(start).Round(100*time.Millisecond)))
	return rep
}

func (b *Builder) checkout(ctx context.Context, req proto.BuildRequest, dest string, log Logger) (string, string, error) {
	repo := strings.TrimSpace(req.Repo)
	if repo == "" {
		return "", "", errors.New("repository url is empty")
	}
	guard, err := b.vetRepo(ctx, repo)
	if err != nil {
		return "", "", err
	}
	cloneURL := repo
	redact := func(s string) string { return s }
	if req.GitToken != "" && strings.HasPrefix(repo, "http") {
		u, err := url.Parse(repo)
		if err != nil {
			return "", "", err
		}
		u.User = url.UserPassword(firstNonEmpty(req.GitUser, "x-access-token"), req.GitToken)
		cloneURL = u.String()
		redact = func(s string) string { return strings.ReplaceAll(s, req.GitToken, "***") }
	}
	logR := func(l string) { log(redact(l)) }
	branch := req.Branch
	log(fmt.Sprintf("==> cloning %s (branch %s)", repo, firstNonEmpty(branch, "default")))
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	args := append(guard, "clone", "--depth", "1", "--single-branch", "--no-tags")
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, cloneURL, dest)
	if err := runStreaming(ctx, logR, "", env, "git", args...); err != nil {
		return "", "", fmt.Errorf("git clone failed: %s", redact(err.Error()))
	}
	if req.CommitSHA != "" && !shaRe.MatchString(req.CommitSHA) {
		return "", "", errors.New("invalid commit sha")
	}
	if req.CommitSHA != "" {
		head, _ := gitOut(ctx, dest, "rev-parse", "HEAD")
		if !strings.HasPrefix(head, req.CommitSHA) {
			if req.CommitOnBranch {
				ref := "HEAD"
				if branch != "" {
					ref = "refs/heads/" + branch
				}
				fetch := func(depth string) error {
					return runStreaming(ctx, logR, dest, env, "git", append(slices.Clone(guard), "fetch", "--quiet", "--no-tags", "--depth", depth, "origin", ref)...)
				}
				if err := onBranch(ctx, dest, req.CommitSHA, fetch); err != nil {
					return "", "", errors.New(redact(err.Error()))
				}
			}
			if err := runStreaming(ctx, logR, dest, env, "git", append(slices.Clone(guard), "fetch", "--depth", "1", "origin", req.CommitSHA)...); err != nil {
				return "", "", fmt.Errorf("fetch commit %s: %s", req.CommitSHA, redact(err.Error()))
			}
			if err := runStreaming(ctx, logR, dest, env, "git", "checkout", "--quiet", "FETCH_HEAD"); err != nil {
				return "", "", err
			}
		}
	}
	sha, _ := gitOut(ctx, dest, "rev-parse", "HEAD")
	msg, _ := gitOut(ctx, dest, "log", "-1", "--format=%s")
	if len(sha) >= 7 {
		log(fmt.Sprintf("==> commit %s %s", sha[:7], msg))
	}
	_ = os.RemoveAll(filepath.Join(dest, ".git"))
	// After this, nothing under dest resolves outside dest.
	if err := sanitizeSymlinks(dest, log); err != nil {
		return "", "", err
	}
	return sha, msg, nil
}

// branchDepth is how far behind the tip of its branch a commit may be when CommitOnBranch
// is set. The clone is shallow, so the history is fetched in two steps.
var branchDepth = []string{"50", "1000"}

// onBranch checks that a commit is in the history of the branch that fetch brings to dest.
func onBranch(ctx context.Context, dest, sha string, fetch func(depth string) error) error {
	for _, depth := range branchDepth {
		if err := fetch(depth); err != nil {
			return fmt.Errorf("fetch the branch history: %w", err)
		}
		if _, err := gitOut(ctx, dest, "merge-base", "--is-ancestor", sha, "FETCH_HEAD"); err == nil {
			return nil
		}
	}
	return fmt.Errorf("commit %s is not in the last %s commits of the branch; deploy it by hand if it is the one you want", sha, branchDepth[len(branchDepth)-1])
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// maxLogLine is where a longer output line is cut.
const maxLogLine = 64 << 10

// runStreaming runs a command, forwarding combined output line by line.
func runStreaming(ctx context.Context, log Logger, dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	// Children that outlive the command keep its output open: do not wait for them.
	cmd.WaitDelay = 10 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardLines(pr, log)
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		return fmt.Errorf("%s: %v", name, err)
	}
	return nil
}

// forwardLines logs every line of r, cutting long ones. It always reads r to
// the end: the writer blocks otherwise.
func forwardLines(r io.Reader, log Logger) {
	br := bufio.NewReaderSize(r, maxLogLine)
	for {
		line, err := br.ReadSlice('\n')
		text := strings.TrimRight(string(line), "\r\n")
		if errors.Is(err, bufio.ErrBufferFull) {
			text += " ... (line cut)"
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
		}
		if len(line) > 0 {
			log(text)
		}
		if err != nil {
			return
		}
	}
}

func writeEnvFile(path string, env map[string]string) error {
	var b strings.Builder
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s='%s'\n", k, strings.ReplaceAll(env[k], "'", `'"'"'`))
	}
	return os.WriteFile(path, []byte(b.String()), 0o600)
}

func ensureDockerignore(root string) {
	p := filepath.Join(root, ".dockerignore")
	if _, err := os.Stat(p); err == nil {
		return
	}
	_ = os.WriteFile(p, []byte(".git\nnode_modules\n.next\n.nuxt\n__pycache__\n*.pyc\n.venv\nvendor/bundle\ntarget\n.env\n.env.*\n"), 0o644)
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ImageName returns the local image reference for a deployment.
func ImageName(serviceID, deploymentID string) string {
	return fmt.Sprintf("paas.local/%s:%s", serviceID, deploymentID)
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// removeSpecial deletes everything but directories and regular files from a
// static build output: the edge proxy runs as root on the host, so a symlink
// would serve files outside the site, a device node the host's disk, and a FIFO
// would block the request that opens it.
func removeSpecial(root string, log Logger) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Type().IsRegular() {
			return nil
		}
		if err := os.Remove(p); err != nil {
			return err
		}
		what := "special file"
		if d.Type()&os.ModeSymlink != 0 {
			what = "symlink"
		}
		log("removed " + what + " from static output: " + strings.TrimPrefix(p, root))
		return nil
	})
}

var argRe = regexp.MustCompile(`(?im)^\s*ARG\s+([A-Za-z_][A-Za-z0-9_]*)`)

func declaredArgs(dockerfile string) map[string]bool {
	out := map[string]bool{}
	data, _ := detect.ReadFile(dockerfile)
	for _, m := range argRe.FindAllStringSubmatch(string(data), -1) {
		out[m[1]] = true
	}
	return out
}

// Inspect clones a repository and reports what it would be built as.
func (b *Builder) Inspect(ctx context.Context, req proto.DetectRequest) proto.DetectReply {
	work, err := os.MkdirTemp(b.WorkDir, "detect-")
	if err != nil {
		if err := os.MkdirAll(b.WorkDir, 0o755); err != nil {
			return proto.DetectReply{Error: err.Error()}
		}
		if work, err = os.MkdirTemp(b.WorkDir, "detect-"); err != nil {
			return proto.DetectReply{Error: err.Error()}
		}
	}
	defer os.RemoveAll(work)
	src := filepath.Join(work, "src")
	sha, msg, err := b.checkout(ctx, proto.BuildRequest{Repo: req.Repo, Branch: req.Branch, GitToken: req.GitToken, GitUser: req.GitUser}, src, func(string) {})
	if err != nil {
		return proto.DetectReply{Error: err.Error()}
	}
	root := src
	if req.RootDir != "" && req.RootDir != "/" && req.RootDir != "." {
		root = filepath.Join(src, filepath.Clean("/"+req.RootDir))
		if _, err := os.Stat(root); err != nil || !strings.HasPrefix(root, src) {
			return proto.DetectReply{Error: fmt.Sprintf("root directory %q not found in repository", req.RootDir)}
		}
	}
	compose, cerr := findCompose(src, req.ComposePath)
	if req.ComposePath != "" && cerr != nil {
		return proto.DetectReply{CommitSHA: sha, CommitMessage: msg, Error: cerr.Error()}
	}
	plan, err := detect.Detect(root, detect.Options{ServiceType: model.TypeWeb, Dockerfile: req.Dockerfile})
	if err != nil {
		if compose != nil {
			return proto.DetectReply{CommitSHA: sha, CommitMessage: msg, Compose: compose, Summary: "docker compose (" + compose.Path + ")"}
		}
		return proto.DetectReply{CommitSHA: sha, CommitMessage: msg, Error: err.Error()}
	}
	rep := proto.DetectReply{
		Compose:  compose,
		Language: plan.Language, Framework: plan.Framework, Static: plan.Static, Port: plan.Port,
		Dockerfile: plan.UserDockerfile != "", CommitSHA: sha, CommitMessage: msg, Summary: plan.Summary(), SuggestedType: model.TypeWeb,
		Prisma: plan.Prisma,
	}
	if plan.Static {
		rep.SuggestedType = model.TypeStatic
	}
	if rep.Port == 0 && !plan.Static {
		rep.Port = detect.DefaultPort
	}
	rep.EnvFile, rep.Env = exampleEnv(root, src)
	return rep
}

var composeNames = []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"}

// findCompose looks for a docker-compose file that builds at least one service
// from the repository next to other services (a multi-service application).
// With path set, that file is read whatever it holds.
func findCompose(src, path string) (*proto.ComposeFile, error) {
	var candidates []string
	if path != "" {
		candidates = []string{filepath.ToSlash(filepath.Clean(path))}
	} else {
		for _, dir := range []string{"", "deploy", "docker", ".docker", "deployment", "infra", "ops"} {
			for _, n := range composeNames {
				candidates = append(candidates, filepath.ToSlash(filepath.Join(dir, n)))
			}
		}
	}
	for _, rel := range candidates {
		if strings.HasPrefix(rel, "../") || rel == ".." || filepath.IsAbs(rel) {
			return nil, fmt.Errorf("compose file %s is outside the repository", path)
		}
		full := filepath.Join(src, rel)
		st, err := os.Lstat(full)
		if err != nil || !st.Mode().IsRegular() || st.Size() > safeyaml.MaxSize {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		var f struct {
			Services map[string]struct {
				Build yaml.Node `yaml:"build"`
			} `yaml:"services"`
		}
		if err := safeyaml.Unmarshal(data, &f); err != nil {
			if path != "" {
				return nil, fmt.Errorf("invalid compose file %s: %w", path, err)
			}
			continue
		}
		builds := 0
		names := make([]string, 0, len(f.Services))
		for n, s := range f.Services {
			names = append(names, n)
			if s.Build.Kind != 0 {
				builds++
			}
		}
		sort.Strings(names)
		if path == "" && (builds == 0 || len(names) < 2) {
			continue
		}
		cf := &proto.ComposeFile{Path: rel, Content: string(data), Services: names, Files: map[string]string{}}
		total := 0
		for _, p := range templates.ComposeEnvFiles(data, filepath.ToSlash(filepath.Dir(rel))) {
			if p == ".." || strings.HasPrefix(p, "../") {
				continue
			}
			st, err := os.Lstat(filepath.Join(src, p))
			if err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
				continue
			}
			if total += int(st.Size()); total > templates.MaxEnvFileBytes {
				break
			}
			if b, err := os.ReadFile(filepath.Join(src, p)); err == nil {
				cf.Files[p] = string(b)
			}
		}
		return cf, nil
	}
	if path != "" {
		return nil, fmt.Errorf("compose file %s not found in the repository", path)
	}
	return nil, nil
}

// exampleEnv reads the example env file of an app directory, if it has one.
func exampleEnv(root, src string) (string, []proto.EnvHint) {
	for _, n := range []string{".env.example", ".env.sample", "example.env", ".env.template", ".env.dist", ".env.defaults"} {
		p := filepath.Join(root, n)
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var out []proto.EnvHint
		for _, h := range templates.ExampleEnv(string(b)) {
			out = append(out, proto.EnvHint{Key: h.Key, Kind: h.Kind, Value: h.Value, Hint: h.Hint})
		}
		rel, _ := filepath.Rel(src, p)
		return filepath.ToSlash(rel), out
	}
	return "", nil
}
