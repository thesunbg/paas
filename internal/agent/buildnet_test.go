package agent

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thesunbg/paas/internal/network"
)

func TestSetupBuildNetwork(t *testing.T) {
	dir := t.TempDir()
	buildkitDir = dir
	restarts := 0
	restartBuildkit = func() error { restarts++; return nil }
	buildkitDropIn = filepath.Join(dir, "unit.d", "paas-egress.conf")
	reloads := 0
	daemonReload = func() error { reloads++; return nil }
	cgroupRulesWork = func() error { return nil }
	nm, err := network.NewManager(t.TempDir(), t.TempDir(), "10.100")
	if err != nil {
		t.Fatal(err)
	}
	nm.Configure([2]int{10, 100}, 3, 0)
	a := &Agent{net: nm}

	toml := filepath.Join(dir, "buildkitd.toml")
	os.WriteFile(toml, []byte("[worker.containerd]\n  enabled = true\n"), 0o644)
	if err := a.setupBuildNetwork(); err == nil || restarts != 0 {
		t.Fatalf("host-network buildkit must be refused: err=%v restarts=%d", err, restarts)
	}

	os.WriteFile(toml, []byte("[worker.containerd]\n  networkMode = \"cni\"\n"), 0o644)
	if err := a.setupBuildNetwork(); err != nil || restarts != 1 {
		t.Fatalf("err=%v restarts=%d", err, restarts)
	}
	conf, _ := os.ReadFile(filepath.Join(dir, "cni.conflist"))
	for _, want := range []string{`"bridge": "pn1022"`, `"subnet": "10.103.255.128/26"`} {
		if !strings.Contains(string(conf), want) {
			t.Errorf("conflist missing %s:\n%s", want, conf)
		}
	}
	if err := a.setupBuildNetwork(); err != nil || restarts != 1 || reloads != 1 {
		t.Fatalf("unchanged config must not restart buildkit: err=%v restarts=%d reloads=%d", err, restarts, reloads)
	}
	if unit, _ := os.ReadFile(buildkitDropIn); !strings.Contains(string(unit), "ExecStartPre=/bin/sh "+dir+"/egress.sh") {
		t.Errorf("drop-in: %s", unit)
	}
	// An upgraded node: only the egress files are new.
	os.Remove(buildkitDropIn)
	if err := a.setupBuildNetwork(); err != nil || restarts != 2 || reloads != 2 {
		t.Fatalf("err=%v restarts=%d reloads=%d", err, restarts, reloads)
	}
	// An old kernel does not disable builds.
	cgroupRulesWork = func() error { return errors.New("old kernel") }
	if err := a.setupBuildNetwork(); err != nil {
		t.Fatal(err)
	}
}

func TestPrivateMirrors(t *testing.T) {
	got := privateMirrors([]byte("[registry.\"docker.io\"]\n  mirrors = [\"10.1.2.3:5000/cache\", \"192.168.7.7\"]\n[registry.\"8.8.8.8:5000\"]\n  http = true\n"))
	want := "10.1.2.3:5000 192.168.7.7:443 192.168.7.7:80"
	// docker.io itself may or may not resolve here; it is public either way.
	if strings.Join(got, " ") != want {
		t.Errorf("mirrors = %v, want %s", got, want)
	}
}

// The script and rules confine a process in its own cgroup, as they do buildkitd.
// Needs root, nft and cgroup v2: PAAS_TEST_NFT=1.
func TestEgressScript(t *testing.T) {
	if os.Getenv("PAAS_TEST_NFT") == "" {
		t.Skip("PAAS_TEST_NFT is not set")
	}
	root, level := "/sys/fs/cgroup", "@LEVEL@"
	if _, err := os.Stat(root + "/unified"); err == nil {
		root, level = root+"/unified", "1" // hybrid host: nft looks below /sys/fs/cgroup, the level counts from the mount
	}
	cg := filepath.Join(root, "paas-egress-test")
	if err := os.MkdirAll(cg, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(cg)
	defer exec.Command("nft", "delete", "table", "inet", network.BuildEgressTable).Run()

	var ports []string
	for _, addr := range []string{"127.0.0.1:0", "127.0.0.1:0"} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		_, p, _ := net.SplitHostPort(l.Addr().String())
		ports = append(ports, p)
	}
	nm, err := network.NewManager(t.TempDir(), t.TempDir(), "10.100")
	if err != nil {
		t.Fatal(err)
	}
	nm.Configure([2]int{10, 100}, 3, 0)
	dir := t.TempDir()
	// The second port stands for a private mirror.
	os.WriteFile(filepath.Join(dir, "egress.nft"), []byte(nm.BuildEgressRules("@CGROUP@", level, []string{"127.0.0.1:" + ports[1]})), 0o644)
	os.WriteFile(filepath.Join(dir, "egress.sh"), []byte(egressScript), 0o755)
	rel := strings.TrimPrefix(cg, "/sys/fs/cgroup/")
	for range 2 { // loading again replaces the rules
		if out, err := exec.Command("/bin/sh", filepath.Join(dir, "egress.sh"), rel).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	dial := func(confined bool, port string) bool {
		script := `exec 3<>/dev/tcp/127.0.0.1/` + port
		if confined {
			script = `echo $$ > ` + cg + `/cgroup.procs || exit 9; ` + script
		}
		return exec.Command("timeout", "2", "bash", "-c", script).Run() == nil
	}
	if !dial(false, ports[0]) {
		t.Error("other processes are blocked")
	}
	if dial(true, ports[0]) {
		t.Error("a confined process reaches a service of the host")
	}
	if !dial(true, ports[1]) {
		t.Error("the mirror is blocked")
	}
}
