package server

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thesunbg/paas/internal/bus"
	"github.com/thesunbg/paas/internal/model"
	"github.com/thesunbg/paas/internal/proto"
	"github.com/thesunbg/paas/internal/store"
	"github.com/thesunbg/paas/internal/util"
)

// routesEpoch tells the versions of this process from those of another one.
var routesEpoch = util.RandomToken(8)

// routeTable computes what every hostname should serve.
func (s *Server) routeTable(ctx context.Context) (*model.RouteTable, error) {
	services, err := s.store.AllServices(ctx)
	if err != nil {
		return nil, err
	}
	domains, err := s.store.AllDomains(ctx)
	if err != nil {
		return nil, err
	}
	instances, err := s.store.AllInstances(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]*store.Service{}
	for i := range services {
		byID[services[i].ID] = &services[i]
	}
	upstreams := map[string][]string{}
	for _, in := range instances {
		svc := byID[in.ServiceID]
		if svc == nil || in.Status != model.InstRunning || in.IP == "" || in.Port == 0 {
			continue
		}
		if svc.CurrentDeploymentID == nil || in.DeploymentID == nil || *in.DeploymentID != *svc.CurrentDeploymentID {
			continue
		}
		upstreams[in.ServiceID] = append(upstreams[in.ServiceID], net.JoinHostPort(in.IP, strconv.Itoa(in.Port)))
	}
	nodes, _ := s.store.Nodes(ctx)
	nodeByID := map[string]*store.Node{}
	for i := range nodes {
		nodeByID[nodes[i].ID] = &nodes[i]
	}
	peers := map[string]bool{}
	for i := range nodes {
		if addr := s.nodeMeshAddr(&nodes[i], 0); addr != "" && slices.Contains(nodes[i].Roles, "edge") {
			host, _, _ := net.SplitHostPort(addr)
			peers[host] = true
		}
	}
	edgePeers.Store(&peers)
	staticPaths := map[string]string{}
	staticOrigins := map[string]string{}
	for _, svc := range services {
		if svc.CurrentDeploymentID == nil {
			continue
		}
		if svc.Type == model.TypeStatic || svc.Type == model.TypeWeb {
			d, err := s.store.DeploymentByID(ctx, *svc.CurrentDeploymentID)
			if err == nil && d.StaticPath != "" {
				staticPaths[svc.ID] = d.StaticPath
				if d.BuildNodeID != nil {
					if addr := s.nodeMeshAddr(nodeByID[*d.BuildNodeID], StaticOriginPort); addr != "" {
						staticOrigins[svc.ID] = "http://" + addr
					}
				}
			}
		}
	}

	s.routesMu.Lock()
	s.routesVersion++
	version := s.routesVersion
	s.routesMu.Unlock()
	t := &model.RouteTable{Version: version, Epoch: routesEpoch, Generated: time.Now(), DBHost: s.cfg.DBHost}
	t.TCP = s.tcpRoutes(ctx, upstreams)
	if s.cfg.DashboardDomain != "" {
		t.Routes = append(t.Routes, model.Route{Host: s.cfg.DashboardDomain, Kind: "dashboard"})
	}
	studioKey, err := s.studioKey(ctx)
	if err != nil {
		slog.Warn("studio key", "err", err)
		studioKey = ""
	}
	epochs, err := s.store.ServiceAccessEpochs(ctx, roleStudio)
	if err != nil {
		slog.Warn("studio access", "err", err)
		studioKey = ""
	}
	for _, d := range domains {
		svc := byID[d.ServiceID]
		// The dashboard and database hosts belong to the platform; a service row
		// claiming one (created before this was validated) must not shadow them.
		if svc == nil || !d.Served() || strings.EqualFold(d.Hostname, s.cfg.DashboardDomain) || strings.EqualFold(d.Hostname, s.cfg.DBHost) {
			continue
		}
		r := model.Route{Host: d.Hostname, ServiceID: svc.ID}
		if svc.Spec.Role == roleStudio {
			if studioKey == "" {
				continue // never serve a studio ungated
			}
			r.Gate = studioGate(studioKey, svc.ID, epochs[svc.ID])
		}
		switch {
		case staticPaths[svc.ID] != "":
			r.Kind = "static"
			r.StaticRoot = staticPaths[svc.ID]
			r.StaticOrigin = staticOrigins[svc.ID]
			r.SPA = svc.Spec.SPA || svc.Type == model.TypeStatic
		case svc.Status == model.StatusSleeping:
			r.Kind = "sleeping"
		case len(upstreams[svc.ID]) > 0:
			r.Kind = "upstream"
			r.Upstreams = upstreams[svc.ID]
		default:
			r.Kind = "unavailable"
		}
		t.Routes = append(t.Routes, r)
	}
	return t, nil
}

func (s *Server) publishRoutes(ctx context.Context) {
	t, err := s.routeTable(ctx)
	if err != nil {
		slog.Warn("route table", "err", err)
		return
	}
	_ = bus.Publish(s.nc, proto.SubjRoutes, t)
}

// dnsTable maps <service>.<project>.internal to the IPs of running instances.
func (s *Server) dnsTable(ctx context.Context) (*model.DNSTable, error) {
	rows, err := s.store.Q(ctx).Query(ctx, `SELECT s.slug, p.slug, i.ip FROM instances i
		JOIN services s ON s.id=i.service_id JOIN projects p ON p.id=s.project_id
		WHERE i.status='running' AND i.ip<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	t := &model.DNSTable{Records: map[string][]string{}}
	for rows.Next() {
		var svc, proj, ip string
		if err := rows.Scan(&svc, &proj, &ip); err != nil {
			return nil, err
		}
		name := internalHost(svc, proj)
		t.Records[name] = append(t.Records[name], ip)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Aliases (HA databases) resolve to the instances of the service holding them.
	arows, err := s.store.Q(ctx).Query(ctx, `SELECT a.alias, i.ip FROM services s
		CROSS JOIN LATERAL jsonb_array_elements_text(COALESCE(s.spec->'dns_aliases', '[]'::jsonb)) AS a(alias)
		JOIN instances i ON i.service_id=s.id WHERE i.status='running' AND i.ip<>''`)
	if err != nil {
		return nil, err
	}
	defer arows.Close()
	for arows.Next() {
		var name, ip string
		if err := arows.Scan(&name, &ip); err != nil {
			return nil, err
		}
		t.Records[name] = append(t.Records[name], ip)
	}
	return t, arows.Err()
}

func (s *Server) publishDNS(ctx context.Context) {
	t, err := s.dnsTable(ctx)
	if err != nil {
		slog.Warn("dns table", "err", err)
		return
	}
	_ = bus.Publish(s.nc, proto.SubjDNS, t)
}

// publishAll pushes routes and DNS after a topology change.
func (s *Server) publishAll(ctx context.Context) {
	s.publishDNS(ctx)
	s.publishRoutes(ctx)
}
