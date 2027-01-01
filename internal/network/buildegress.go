package network

import (
	"fmt"
	"net"
	"os"
	"strings"
)

// BuildEgressTable is the nftables table that confines buildkitd.
const BuildEgressTable = "paas_build"

// BuildEgressRules renders the rules for the traffic of buildkitd itself. RUN
// steps have their own bridge, but buildkitd fetches the sources of a Dockerfile
// (ADD <url>, FROM) from the host's network, where the cluster, the local network
// and services of the host are in reach. Only DNS and the registry mirrors
// (host:port, of which only non-public addresses matter) are let through.
//
// cgroup and level select buildkitd's sockets, for example
// "system.slice/buildkit.service" and "2".
func (m *Manager) BuildEgressRules(cgroup, level string, mirrors []string) string {
	m.mu.Lock()
	base := m.base
	m.mu.Unlock()
	return buildEgressRules(base, cgroup, level, daemonResolvers("/etc/resolv.conf"), mirrors)
}

func buildEgressRules(base [2]int, cgroup, level string, resolvers, mirrors []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %[1]s\ndelete table inet %[1]s\ntable inet %[1]s {\n", BuildEgressTable)
	b.WriteString("  chain output {\n    type filter hook output priority 0; policy accept;\n")
	fmt.Fprintf(&b, "    socket cgroupv2 level %s %q jump buildkit\n  }\n", level, cgroup)
	b.WriteString("  chain buildkit {\n    ct state established,related accept\n")
	for _, r := range resolvers {
		if ip := net.ParseIP(r); ip != nil {
			fmt.Fprintf(&b, "    %s meta l4proto { tcp, udp } th dport 53 accept\n", daddr(ip))
		}
	}
	for _, r := range mirrors {
		host, port, err := net.SplitHostPort(r)
		if ip := net.ParseIP(host); err == nil && ip != nil {
			fmt.Fprintf(&b, "    %s tcp dport %s accept\n", daddr(ip), port)
		}
	}
	b.WriteString("    ip daddr { 0.0.0.0/8, 127.0.0.0/8, 169.254.0.0/16, 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10 } drop\n")
	fmt.Fprintf(&b, "    ip daddr %s drop\n", clusterRange(base))
	b.WriteString("    ip6 daddr { ::, ::1, ::ffff:0:0/96, fc00::/7, fe80::/10 } drop\n")
	// The host's own public addresses are reached over lo, past any firewall in front
	// of the host: only its web ports, which everyone reaches.
	b.WriteString("    oifname \"lo\" tcp dport { 80, 443 } accept\n    oifname \"lo\" drop\n  }\n}\n")
	return b.String()
}

func daddr(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return "ip daddr " + v4.String()
	}
	return "ip6 daddr " + ip.String()
}

// daemonResolvers are the name servers host programs use (glibc and Go read the same file).
func daemonResolvers(path string) []string {
	var out []string
	data, _ := os.ReadFile(path)
	for _, l := range strings.Split(string(data), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "nameserver" {
			ip, _, _ := strings.Cut(f[1], "%")
			out = append(out, ip)
		}
	}
	if len(out) == 0 {
		out = []string{"127.0.0.1", "::1"}
	}
	return out
}
