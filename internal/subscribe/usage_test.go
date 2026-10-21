package subscribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
)

func TestParseUserinfo(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		in   string
		want *Usage
	}{
		{"empty", "", nil},
		{"no known keys", "foo=1; bar=2", nil},
		// 沃迪 on 2026-10-19: over quota.
		{"full", "upload=1000; download=538600000000; total=536900000000; expire=1763942400",
			&Usage{Upload: 1000, Download: 538600000000, Total: 536900000000,
				Expire: time.Unix(1763942400, 0).UTC(), FetchedAt: now}},
		{"no spaces, float, expire 0", "upload=0;download=1.5E9;total=0;expire=0",
			&Usage{Download: 1500000000, FetchedAt: now}},
		{"malformed value skipped", "upload=abc; download=5; total=-1",
			&Usage{Download: 5, FetchedAt: now}},
	}
	for _, c := range cases {
		got := parseUserinfo(c.in, now)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: parseUserinfo(%q) = %+v, want %+v", c.name, c.in, got, c.want)
		}
	}
}

// The usage report survives a later failed fetch: a provider whose quota ran
// out often starts answering 403, and that is when the operator needs to see
// the last report.
func TestRefresh_UsageKeptAcrossFailure(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Subscription-Userinfo", "upload=1; download=2; total=10; expire=1763942400")
		_, _ = w.Write([]byte(minimalClash))
	}))
	defer srv.Close()

	m := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "wd", URL: srv.URL + "/link/SECRETTOKEN?token=SECRETTOKEN", Enabled: true, UserAgent: "clash/1"},
	}, 5*time.Second, "clash/1")
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	u, ok := m.Usage()["wd"]
	if !ok || u.Total != 10 || u.Download != 2 || u.Expire.IsZero() {
		t.Fatalf("usage after ok fetch = %+v (present=%v)", u, ok)
	}

	fail.Store(true)
	_, err := m.Refresh(context.Background())
	if err == nil {
		t.Fatal("second refresh should report the 403")
	}
	if got, ok := m.Usage()["wd"]; !ok || got != u {
		t.Errorf("usage after failed fetch = %+v (present=%v), want the earlier %+v", got, ok, u)
	}
	// The token must not leak through the error or the health record.
	if strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("refresh error leaks the token: %v", err)
	}
	for _, h := range m.LastHealth() {
		if strings.Contains(h.Err, "SECRETTOKEN") {
			t.Errorf("health err leaks the token: %q", h.Err)
		}
	}
}

// Transport errors from net/http quote the full URL; Fetch must redact it.
func TestFetch_TransportErrorRedacted(t *testing.T) {
	t.Parallel()
	f := newFetcher(2*time.Second, "test")
	_, _, err := f.Fetch(context.Background(), "http://127.0.0.1:1/link/SECRETTOKEN?token=SECRETTOKEN", "")
	if err == nil {
		t.Fatal("expected a dial error")
	}
	if strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("transport error leaks the token: %v", err)
	}
	if !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Errorf("redacted error should still name the host: %v", err)
	}
}
