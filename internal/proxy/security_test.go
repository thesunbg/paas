package proxy

import (
	"github.com/thesunbg/paas/internal/config"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/thesunbg/paas/internal/model"
)

func TestGateOrigin(t *testing.T) {
	const host = "dbweb--shop.apps.example.com"
	for name, c := range map[string]struct {
		method string
		h      map[string]string
		want   bool
	}{
		"own page":              {"GET", map[string]string{"Sec-Fetch-Site": "same-origin"}, true},
		"typed address":         {"GET", map[string]string{"Sec-Fetch-Site": "none"}, true},
		"link from dashboard":   {"GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}, true},
		"fetch from a sibling":  {"GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "no-cors"}, false},
		"frame in a sibling":    {"GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}, false},
		"own post":              {"POST", map[string]string{"Origin": "https://" + host}, true},
		"post from a sibling":   {"POST", map[string]string{"Origin": "https://evil.apps.example.com"}, false},
		"form post":             {"POST", map[string]string{"Sec-Fetch-Site": "same-site"}, false},
		"socket from a sibling": {"GET", map[string]string{"Upgrade": "websocket", "Origin": "https://evil.apps.example.com"}, false},
		"own socket":            {"GET", map[string]string{"Upgrade": "websocket", "Origin": "https://" + host}, true},
		"command line":          {"POST", nil, true},
	} {
		r := httptest.NewRequest(c.method, "https://"+host+"/", nil)
		for k, v := range c.h {
			r.Header.Set(k, v)
		}
		if got := gateOrigin(r, host); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestRoutesAfterControlPlaneRestart(t *testing.T) {
	p := New(config.Proxy{}, nil)
	now := time.Now()
	set := func(epoch string, version int64, at time.Time, host string) {
		p.SetRoutes(&model.RouteTable{Epoch: epoch, Version: version, Generated: at, Routes: []model.Route{{Host: host, Kind: "unavailable"}}})
	}
	set("a", 500, now, "one")
	set("a", 499, now, "stale")
	if p.lookup("one") == nil {
		t.Fatal("an older table of the same process was applied")
	}
	set("b", 1, now.Add(time.Second), "two")
	if p.lookup("two") == nil {
		t.Fatal("the table of the restarted control plane was ignored")
	}
	set("a", 501, now.Add(-time.Hour), "one")
	if p.lookup("two") == nil {
		t.Fatal("an old table of the previous process was applied")
	}
}
