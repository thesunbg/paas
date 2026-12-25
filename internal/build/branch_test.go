package build

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thesunbg/paas/internal/proto"
)

func TestCheckoutCommitOnBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "f"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-q", "-m", content)
		return git("rev-parse", "HEAD")
	}
	git("init", "-q", "-b", "main")
	git("config", "uploadpack.allowAnySHA1InWant", "true")
	old := commit("one")
	commit("two")
	git("checkout", "-q", "-b", "side")
	side := commit("side")
	git("checkout", "-q", "main")
	for _, c := range []string{"three", "four", "five"} {
		commit(c)
	}
	head := git("rev-parse", "HEAD")

	b := New("", t.TempDir(), 1)
	b.AllowLocalGit = true
	defer func(d []string) { branchDepth = d }(branchDepth)
	branchDepth = []string{"2", "10"} // old is found in the second step
	run := func(sha string, onBranch bool) (string, error) {
		dest := filepath.Join(t.TempDir(), "src")
		_, _, err := b.checkout(ctx, proto.BuildRequest{Repo: "file://" + repo, Branch: "main", CommitSHA: sha, CommitOnBranch: onBranch}, dest, func(string) {})
		if err != nil {
			return "", err
		}
		c, err := os.ReadFile(filepath.Join(dest, "f"))
		return string(c), err
	}
	for _, c := range []struct {
		name, sha string
		onBranch  bool
		want      string // "": refused
	}{
		{"tip", head, true, "five"},
		{"earlier commit of the branch", old, true, "one"},
		{"commit of another branch", side, true, ""},
		{"commit of another branch, asked for by hand", side, false, "side"},
	} {
		got, err := run(c.sha, c.onBranch)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
}
