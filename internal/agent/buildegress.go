package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/thesunbg/paas/internal/netguard"
	"github.com/thesunbg/paas/internal/network"
)

// buildkitd is confined by nftables rules that match its cgroup. The kernel ties
// such a rule to the cgroup that exists when it is loaded, and systemd makes a new
// one at every start, so the unit loads the rules itself before buildkitd runs:
// a drop-in runs egress.sh (in the unit's own cgroup), which fills in egress.nft.

const egressScript = `#!/bin/sh
# Written by paas-agent: confines buildkitd's own network access (see egress.nft).
# Usage: egress.sh [cgroup] (default: the caller's)
set -eu
cg=${1:-$(sed -n 's/^0:://p' /proc/self/cgroup)}
cg=${cg#/}
cg=${cg%/.control}
[ -n "$cg" ] || { echo "not in a cgroup of its own" >&2; exit 1; }
level=$(printf '%s\n' "$cg" | awk -F/ '{ print NF }')
dir=$(dirname "$0")
sed -e "s|@CGROUP@|$cg|" -e "s|@LEVEL@|$level|" "$dir/egress.nft" | nft -f -
`

// Overridden by tests.
var (
	buildkitDropIn = "/etc/systemd/system/buildkit.service.d/paas-egress.conf"
	daemonReload   = func() error {
		if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// cgroupRulesWork checks, without changing anything, that the kernel and nft can
	// match a cgroup (Linux 5.13, cgroup v2).
	cgroupRulesWork = func() error {
		cg, err := ownCgroup()
		if err != nil {
			return err
		}
		cmd := exec.Command("nft", "-c", "-f", "-")
		cmd.Stdin = strings.NewReader(fmt.Sprintf("table inet paas_probe {\n chain c {\n type filter hook output priority 0;\n socket cgroupv2 level %d %q accept\n }\n}\n",
			strings.Count(cg, "/")+1, cg))
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("nft cannot match cgroups (needs Linux 5.13 and cgroup v2): %s", strings.TrimSpace(string(out)))
		}
		return nil
	}
)

func ownCgroup() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(data), "\n") {
		if cg, ok := strings.CutPrefix(l, "0::/"); ok && cg != "" {
			return cg, nil
		}
	}
	return "", fmt.Errorf("no cgroup v2")
}

// setupBuildEgress writes the rules, the script and the drop-in; changed reports
// whether buildkit must be restarted for them.
func (a *Agent) setupBuildEgress(toml []byte) (changed bool, err error) {
	if err := cgroupRulesWork(); err != nil {
		return false, err
	}
	rules := a.net.BuildEgressRules("@CGROUP@", "@LEVEL@", privateMirrors(toml))
	script := filepath.Join(buildkitDir, "egress.sh")
	for _, f := range []struct {
		path, content string
		mode          os.FileMode
	}{
		{filepath.Join(buildkitDir, "egress.nft"), rules, 0o644},
		{script, egressScript, 0o755},
		{buildkitDropIn, "# Written by paas-agent.\n[Service]\nExecStartPre=/bin/sh " + script + "\n", 0o644},
	} {
		if old, err := os.ReadFile(f.path); err == nil && bytes.Equal(old, []byte(f.content)) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
			return false, err
		}
		tmp := f.path + ".tmp"
		if err := os.WriteFile(tmp, []byte(f.content), f.mode); err != nil {
			return false, err
		}
		if err := os.Rename(tmp, f.path); err != nil {
			return false, err
		}
		changed = true
	}
	if changed {
		err = daemonReload()
	}
	return changed, err
}

// ensureBuildEgress loads the rules again when something flushed the host's ruleset.
func (a *Agent) ensureBuildEgress() {
	if a.builder == nil || exec.Command("nft", "list", "table", "inet", network.BuildEgressTable).Run() == nil {
		return
	}
	if _, err := os.Stat(buildkitDropIn); err != nil {
		return // not confined on this node, reported at startup
	}
	out, err := exec.Command("systemctl", "show", "-p", "ControlGroup", "--value", "buildkit.service").Output()
	cg := strings.TrimSpace(string(out))
	if err != nil || cg == "" {
		return // not running: its next start loads them
	}
	slog.Warn("buildkit firewall rules missing, re-applying")
	if out, err := exec.Command("/bin/sh", filepath.Join(buildkitDir, "egress.sh"), cg).CombinedOutput(); err != nil {
		slog.Error("buildkit firewall", "err", err, "output", strings.TrimSpace(string(out)))
	}
}

var (
	mirrorsRe  = regexp.MustCompile(`(?m)^\s*mirrors\s*=\s*\[([^\]]*)\]`)
	registryRe = regexp.MustCompile(`(?m)^\s*\[registry\."([^"]+)"\]`)
	quotedRe   = regexp.MustCompile(`"([^"]+)"`)
)

// privateMirrors returns the addresses (ip:port) of the registries and mirrors the
// operator configured in buildkitd.toml and that are not public.
func privateMirrors(toml []byte) []string {
	var hosts []string
	for _, m := range registryRe.FindAllSubmatch(toml, -1) {
		hosts = append(hosts, string(m[1]))
	}
	for _, m := range mirrorsRe.FindAllSubmatch(toml, -1) {
		for _, q := range quotedRe.FindAllSubmatch(m[1], -1) {
			hosts = append(hosts, string(q[1]))
		}
	}
	var out []string
	for _, h := range hosts {
		if !strings.Contains(h, "://") {
			h = "//" + h
		}
		u, err := url.Parse(h)
		if err != nil || u.Hostname() == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
		cancel()
		if err != nil {
			slog.Warn("registry of buildkitd.toml does not resolve", "host", u.Hostname(), "err", err)
			continue
		}
		ports := []string{u.Port()}
		if u.Port() == "" {
			ports = []string{"443", "80"}
		}
		for _, ip := range ips {
			if netguard.Public(ip.IP) {
				continue // never blocked
			}
			for _, p := range ports {
				out = append(out, net.JoinHostPort(ip.IP.String(), p))
			}
		}
	}
	return out
}
