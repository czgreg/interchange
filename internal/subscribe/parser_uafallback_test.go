package subscribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
)

// minimalClash is the smallest Clash-YAML body the parser accepts, with one
// trojan proxy. parseClash will produce 1 outbound from this.
const minimalClash = `proxies:
- {name: probe-trojan, type: trojan, server: example.com, port: 443, password: x, sni: example.com}
`

// emptyClash mimics yuyun's anti-Clash-UA gimmick: status 200, valid YAML,
// proxies list empty.
const emptyClash = `proxies: []
`

// minimalSingBox is the smallest sing-box JSON the parser accepts.
const minimalSingBox = `{"outbounds":[{"type":"trojan","tag":"probe-trojan","server":"example.com","server_port":443,"password":"x"}]}`

// dualBehavior wraps two http.HandlerFuncs keyed by the User-Agent prefix.
// Returns the matching one or 500 if neither matches.
func dualBehavior(t *testing.T, clashHandler, singboxHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.Header.Get("User-Agent")
		switch {
		case strings.Contains(strings.ToLower(ua), "clash"):
			if clashHandler != nil {
				clashHandler(w, r)
				return
			}
		case strings.Contains(strings.ToLower(ua), "sing-box"):
			if singboxHandler != nil {
				singboxHandler(w, r)
				return
			}
		}
		http.Error(w, "no handler for ua "+ua, http.StatusInternalServerError)
	}))
}

// twoClash / threeSingBox model 沃迪 since 2026-10-30: the Clash UA gets a
// partial list, the sing-box UA the full one.
const twoClash = `proxies:
- {name: t1, type: trojan, server: example.com, port: 443, password: x, sni: example.com}
- {name: t2, type: trojan, server: example.com, port: 444, password: x, sni: example.com}
`

const threeSingBox = `{"outbounds":[
{"type":"trojan","tag":"t1","server":"example.com","server_port":443,"password":"x"},
{"type":"trojan","tag":"t2","server":"example.com","server_port":444,"password":"x"},
{"type":"hysteria2","tag":"us1","server":"example.com","server_port":8443,"password":"x"}]}`

// TestRefresh_TieKeepsPrimary: both UAs return the same node count → the
// alternate is fetched for comparison, but the primary answer is kept and
// no override is reported.
func TestRefresh_TieKeepsPrimary(t *testing.T) {
	t.Parallel()
	var clashHits, singboxHits atomic.Int32
	srv := dualBehavior(t,
		func(w http.ResponseWriter, _ *http.Request) {
			clashHits.Add(1)
			_, _ = w.Write([]byte(minimalClash))
		},
		func(w http.ResponseWriter, _ *http.Request) {
			singboxHits.Add(1)
			_, _ = w.Write([]byte(minimalSingBox))
		},
	)
	defer srv.Close()

	cbFired := false
	mgr := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "ok", URL: srv.URL, Format: "auto", Enabled: true},
	}, 5*time.Second, "ClashforWindows/0.20.39").
		WithUADiscoveryCallback(func(_, _ string) { cbFired = true })

	results, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(results) != 1 || len(results[0].Outbounds) != 1 {
		t.Fatalf("results = %v", results)
	}
	if results[0].Format != "clash" {
		t.Errorf("format = %q, want clash (primary kept on tie)", results[0].Format)
	}
	if clashHits.Load() != 1 || singboxHits.Load() != 1 {
		t.Errorf("expected 1 Clash + 1 sing-box hits, got Clash=%d sing-box=%d",
			clashHits.Load(), singboxHits.Load())
	}
	if cbFired {
		t.Error("discovery callback must not fire on a tie")
	}
}

// TestRefresh_FallbackOnPartialList: 沃迪-class — the Clash UA gets a
// non-empty but smaller list. The old zero-only rule kept it; the alternate
// with more nodes must win, and its usage header must be the one recorded.
func TestRefresh_FallbackOnPartialList(t *testing.T) {
	t.Parallel()
	srv := dualBehavior(t,
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("subscription-userinfo", "upload=1; download=1; total=100")
			_, _ = w.Write([]byte(twoClash))
		},
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("subscription-userinfo", "upload=2; download=2; total=200")
			_, _ = w.Write([]byte(threeSingBox))
		},
	)
	defer srv.Close()

	var cbMu sync.Mutex
	var cbUA string
	mgr := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "woodi-like", URL: srv.URL, Format: "auto", Enabled: true},
	}, 5*time.Second, "ClashforWindows/0.20.39").
		WithUADiscoveryCallback(func(_, ua string) {
			cbMu.Lock()
			cbUA = ua
			cbMu.Unlock()
		})

	results, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(results) != 1 || len(results[0].Outbounds) != 3 {
		t.Fatalf("want 3 outbounds from sing-box, got %+v", results)
	}
	if h := mgr.LastHealth(); len(h) != 1 || h[0].Outcome != "ok" || h[0].NodeCount != 3 {
		t.Errorf("health = %+v, want ok/3", h)
	}
	if u := mgr.Usage()["woodi-like"]; u.Total != 200 {
		t.Errorf("usage total = %d, want 200 (from the winning fetch)", u.Total)
	}
	cbMu.Lock()
	defer cbMu.Unlock()
	if cbUA != "sing-box/1.10.7" {
		t.Errorf("callback ua = %q, want sing-box/1.10.7", cbUA)
	}
}

// TestRefresh_AlternateErrorKeepsPrimary: the alternate UA answers 500 (ash
// class seen from the other side) → the primary's nodes stand, no error.
func TestRefresh_AlternateErrorKeepsPrimary(t *testing.T) {
	t.Parallel()
	srv := dualBehavior(t,
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(twoClash))
		},
		nil, // sing-box UA → 500
	)
	defer srv.Close()

	mgr := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "clash-only", URL: srv.URL, Format: "auto", Enabled: true},
	}, 5*time.Second, "ClashforWindows/0.20.39")

	results, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(results) != 1 || len(results[0].Outbounds) != 2 {
		t.Fatalf("want primary's 2 outbounds, got %+v", results)
	}
}

// TestRefresh_FallbackOnZeroNodes: yuyun-class — Clash UA returns 200 with
// empty proxies; sing-box UA returns full content. Refresh should retry,
// pick sing-box, and fire the discovery callback with sing-box/1.10.7.
func TestRefresh_FallbackOnZeroNodes(t *testing.T) {
	t.Parallel()
	srv := dualBehavior(t,
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(emptyClash))
		},
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(minimalSingBox))
		},
	)
	defer srv.Close()

	var cbMu sync.Mutex
	var cbName, cbUA string
	mgr := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "yuyun-like", URL: srv.URL, Format: "auto", Enabled: true},
	}, 5*time.Second, "ClashforWindows/0.20.39").
		WithUADiscoveryCallback(func(name, ua string) {
			cbMu.Lock()
			cbName, cbUA = name, ua
			cbMu.Unlock()
		})

	results, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(results) != 1 || len(results[0].Outbounds) != 1 {
		t.Fatalf("results = %+v", results)
	}
	cbMu.Lock()
	defer cbMu.Unlock()
	if cbName != "yuyun-like" || cbUA != "sing-box/1.10.7" {
		t.Errorf("callback fired with name=%q ua=%q, want yuyun-like / sing-box/1.10.7",
			cbName, cbUA)
	}
}

// TestRefresh_FallbackOn5xx: ash-class — Clash UA returns 500; sing-box UA
// returns full content. Same fallback path as zero-nodes, different trigger.
func TestRefresh_FallbackOn5xx(t *testing.T) {
	t.Parallel()
	srv := dualBehavior(t,
		func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "wrong UA", http.StatusInternalServerError)
		},
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(minimalSingBox))
		},
	)
	defer srv.Close()

	var cbMu sync.Mutex
	var cbUA string
	mgr := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "ash-like", URL: srv.URL, Format: "auto", Enabled: true},
	}, 5*time.Second, "ClashforWindows/0.20.39").
		WithUADiscoveryCallback(func(_, ua string) {
			cbMu.Lock()
			cbUA = ua
			cbMu.Unlock()
		})

	results, err := mgr.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	cbMu.Lock()
	defer cbMu.Unlock()
	if cbUA != "sing-box/1.10.7" {
		t.Errorf("callback fired with ua=%q, want sing-box/1.10.7", cbUA)
	}
}

// TestRefresh_NoFallbackOn4xx: 403/401/etc are auth/token problems —
// retrying with a different UA is futile and just doubles upstream load.
// Ensure no retry, no callback, error surfaces from primary.
func TestRefresh_NoFallbackOn4xx(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "token bad", http.StatusForbidden)
	}))
	defer srv.Close()

	cbFired := false
	mgr := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "rec", URL: srv.URL, Format: "auto", Enabled: true},
	}, 5*time.Second, "ClashforWindows/0.20.39").
		WithUADiscoveryCallback(func(_, _ string) { cbFired = true })

	_, err := mgr.Refresh(context.Background())
	if err == nil {
		t.Fatal("expected fetch error on 403")
	}
	if hits.Load() != 1 {
		t.Errorf("expected exactly 1 upstream hit on 403, got %d", hits.Load())
	}
	if cbFired {
		t.Error("discovery callback must not fire on 4xx")
	}
}

// TestRefresh_NoFallbackWhenOperatorSetUA: operator override is sticky.
// Even a 0-nodes result with explicit UA shouldn't trigger fallback —
// the operator presumably knows what they're doing, and we don't want to
// silently overwrite their config decision.
func TestRefresh_NoFallbackWhenOperatorSetUA(t *testing.T) {
	t.Parallel()
	var clashHits, singboxHits atomic.Int32
	srv := dualBehavior(t,
		func(w http.ResponseWriter, _ *http.Request) {
			clashHits.Add(1)
			_, _ = w.Write([]byte(emptyClash))
		},
		func(w http.ResponseWriter, _ *http.Request) {
			singboxHits.Add(1)
			_, _ = w.Write([]byte(minimalSingBox))
		},
	)
	defer srv.Close()

	cbFired := false
	mgr := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "explicit", URL: srv.URL, Format: "auto", Enabled: true,
			UserAgent: "ClashforWindows/0.20.39"},
	}, 5*time.Second, "sing-box/1.10.7").
		WithUADiscoveryCallback(func(_, _ string) { cbFired = true })

	_, _ = mgr.Refresh(context.Background())
	if clashHits.Load() != 1 || singboxHits.Load() != 0 {
		t.Errorf("expected 1 Clash + 0 sing-box (no fallback when explicit UA), got %d/%d",
			clashHits.Load(), singboxHits.Load())
	}
	if cbFired {
		t.Error("callback must not fire when entry has explicit UserAgent")
	}
}

func TestAlternateUA(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want string
	}{
		{"", "sing-box/1.10.7"},
		{"ClashforWindows/0.20.39", "sing-box/1.10.7"},
		{"clash.meta/v1.18.0", "sing-box/1.10.7"},
		{"ClashX Pro/1.92.1", "sing-box/1.10.7"},
		{"Stash/2.6.0", "sing-box/1.10.7"},
		{"mihomo/Meta v1.18.0", "sing-box/1.10.7"},
		{"leap-gateway/0.1", "sing-box/1.10.7"},
		{"sing-box/1.10.7", "ClashforWindows/0.20.39"},
		{"sing-box/1.18", "ClashforWindows/0.20.39"},
		{"Mozilla/5.0", ""}, // unknown family: no fallback
	}
	for _, c := range cases {
		if got := alternateUA(c.in); got != c.want {
			t.Errorf("alternateUA(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
