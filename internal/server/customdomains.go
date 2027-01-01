package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/thesunbg/paas/internal/store"
)

// A custom domain added by a non-administrator is served only once its owner has
// published a TXT record holding the team's token (store.Domain.TXTName/TXTValue).
// Until then any team may claim the name; the first one to prove it keeps it.

// addCustomDomain adds a hostname to a service; verified skips the proof (administrators).
// A record that is already in place verifies it at once.
func (s *Server) addCustomDomain(ctx context.Context, serviceID, host string, verified, published bool) (*store.Domain, error) {
	d, err := s.store.CreateDomain(ctx, store.Domain{ServiceID: serviceID, Hostname: host, Verified: verified, Published: published})
	if err != nil || d.Verified {
		return d, err
	}
	if ok, err := s.verifyDomain(ctx, d); ok {
		return s.store.DomainByID(ctx, d.ID)
	} else if err != nil {
		slog.Debug("verify domain", "host", d.Hostname, "err", err)
	}
	return d, nil
}

// verifyDomain looks the TXT record of an unverified domain up and records the proof.
func (s *Server) verifyDomain(ctx context.Context, d *store.Domain) (bool, error) {
	if d.Verified {
		return true, nil
	}
	lookup := s.lookupTXT
	if lookup == nil {
		lookup = net.DefaultResolver.LookupTXT
	}
	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	txts, err := lookup(lctx, d.TXTName+".") // absolute: no search domains
	if err != nil {
		var dns *net.DNSError
		if errors.As(err, &dns) && dns.IsNotFound {
			return false, nil
		}
		return false, fmt.Errorf("look up %s: %w", d.TXTName, err)
	}
	for _, txt := range txts {
		if strings.TrimSpace(txt) == d.TXTValue {
			return true, s.store.VerifyDomain(ctx, d.ID)
		}
	}
	return false, nil
}

// domainTick verifies recent claims whose record has appeared meanwhile.
func (s *Server) domainTick(ctx context.Context) {
	list, err := s.store.UnverifiedDomains(ctx, 20)
	if err != nil {
		return
	}
	changed := false
	for i := range list {
		if ok, err := s.verifyDomain(ctx, &list[i]); ok && err == nil {
			slog.Info("domain verified", "host", list[i].Hostname)
			changed = true
		}
	}
	if changed {
		s.publishRoutes(ctx)
	}
}

// hostnameFree returns store.ErrHostnameTaken when a verified domain holds the hostname.
func (s *Server) hostnameFree(ctx context.Context, host string) error {
	taken, err := s.store.HostnameTaken(ctx, host)
	if err == nil && taken {
		err = store.ErrHostnameTaken
	}
	return err
}

// published reports whether a service's hostnames are served; new ones follow the others.
func (s *Server) published(ctx context.Context, serviceID string) bool {
	doms, _ := s.store.DomainsForService(ctx, serviceID)
	for _, d := range doms {
		if !d.Published {
			return false
		}
	}
	return true
}

func writeDomainError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrHostnameTaken) {
		writeError(w, 409, err.Error())
		return
	}
	writeError(w, 500, err.Error())
}

// POST /api/v1/services/{id}/domains/{domain}/verify
func (s *Server) handleVerifyDomain(w http.ResponseWriter, r *http.Request) {
	svc, p := s.serviceFor(w, r, "developer")
	if svc == nil {
		return
	}
	d, err := s.store.DomainByID(r.Context(), r.PathValue("domain"))
	if err != nil || d.ServiceID != svc.ID {
		writeError(w, 404, "domain not found")
		return
	}
	wasVerified := d.Verified
	ok, err := s.verifyDomain(r.Context(), d)
	switch {
	case ok && err != nil:
		writeDomainError(w, err)
		return
	case err != nil:
		writeError(w, 502, err.Error())
		return
	case !ok:
		writeError(w, 409, fmt.Sprintf("no TXT record %s with the value %s was found yet; DNS changes can take a while", d.TXTName, d.TXTValue))
		return
	}
	if !wasVerified {
		u := currentUser(r)
		s.store.Audit(r.Context(), &u.ID, &p.TeamID, "domain.verify", d.Hostname)
		s.publishRoutes(r.Context())
	}
	if d, err = s.store.DomainByID(r.Context(), d.ID); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, d)
}

// POST /api/v1/services/{id}/publish starts serving a service whose template keeps it
// without a public address until its owner is there to set it up.
func (s *Server) handlePublishService(w http.ResponseWriter, r *http.Request) {
	svc, p := s.serviceFor(w, r, "developer")
	if svc == nil {
		return
	}
	if err := s.store.PublishDomains(r.Context(), svc.ID); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	u := currentUser(r)
	s.store.Audit(r.Context(), &u.ID, &p.TeamID, "service.publish", svc.Slug)
	s.publishRoutes(r.Context())
	d, err := s.store.DomainsForService(r.Context(), svc.ID)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, d)
}
