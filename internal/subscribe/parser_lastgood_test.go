package subscribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
)

// switchable serves minimalClash, or whatever mode it was last set to.
type switchable struct {
	mode  atomic.Value // "ok" | "hang" | "403" | "empty"
	calls atomic.Int32
}

func newSwitchable(t *testing.T, mode string) (*switchable, *httptest.Server) {
	s := &switchable{}
	s.mode.Store(mode)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls.Add(1)
		switch s.mode.Load().(string) {
		case "hang":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "403":
			http.Error(w, "forbidden", http.StatusForbidden)
		case "empty":
			_, _ = w.Write([]byte(emptyClash))
		default:
			_, _ = w.Write([]byte(minimalClash))
		}
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

// TestRefresh_FetchErrorKeepsLastGood reproduces 2026-10-27: hongxingyun's
// server stalled past http_timeout and every one of its nodes left the
// render until the next manual refresh happened to land.
func TestRefresh_FetchErrorKeepsLastGood(t *testing.T) {
	for _, mode := range []string{"hang", "403"} {
		t.Run(mode, func(t *testing.T) {
			s, srv := newSwitchable(t, "ok")
			entries := []config.SubscriptionEntry{
				{Name: "hx", URL: srv.URL, Format: "auto", Enabled: true, UserAgent: "clash/1"},
			}
			m := NewManagerWithFetch(entries, 200*time.Millisecond, "clash/1")

			if _, err := m.Refresh(context.Background()); err != nil {
				t.Fatalf("first refresh: %v", err)
			}
			s.mode.Store(mode)
			results, err := m.Refresh(context.Background())
			if err == nil {
				t.Error("a failed fetch must still surface as a Refresh error")
			}
			if len(results) != 1 || len(m.AllOutbounds()) != 1 {
				t.Fatalf("results=%d outbounds=%d, want the last good node carried over",
					len(results), len(m.AllOutbounds()))
			}
			h := m.LastHealth()[0]
			if h.Outcome != "fetch_error" || h.StaleNodes != 1 || h.NodeCount != 0 {
				t.Errorf("health = %+v, want fetch_error with StaleNodes=1", h)
			}

			// Carried-over results are themselves last-good: a second failed
			// round must not lose them.
			if results, _ = m.Refresh(context.Background()); len(results) != 1 {
				t.Errorf("second failed round: results = %d, want 1", len(results))
			}
		})
	}
}

// An answer from the upstream wins over the cache: zero nodes means zero.
func TestRefresh_ZeroNodesDoesNotFallBack(t *testing.T) {
	s, srv := newSwitchable(t, "ok")
	entries := []config.SubscriptionEntry{
		{Name: "hx", URL: srv.URL, Format: "auto", Enabled: true, UserAgent: "clash/1"},
	}
	m := NewManagerWithFetch(entries, time.Second, "clash/1")
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.mode.Store("empty")
	_, _ = m.Refresh(context.Background())
	if n := len(m.AllOutbounds()); n != 0 {
		t.Errorf("outbounds = %d, want 0", n)
	}
	// ...and the emptied subscription is no longer a fallback source.
	s.mode.Store("403")
	_, _ = m.Refresh(context.Background())
	if n := len(m.AllOutbounds()); n != 0 {
		t.Errorf("after 403: outbounds = %d, want 0 (last good was the empty round)", n)
	}
}

// Editing a subscription's URL must not resurrect the old URL's nodes.
func TestRefresh_LastGoodKeyedByURL(t *testing.T) {
	_, okSrv := newSwitchable(t, "ok")
	_, badSrv := newSwitchable(t, "403")
	m := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "hx", URL: okSrv.URL, Format: "auto", Enabled: true, UserAgent: "clash/1"},
	}, time.Second, "clash/1")
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.SetEntries([]config.SubscriptionEntry{
		{Name: "hx", URL: badSrv.URL, Format: "auto", Enabled: true, UserAgent: "clash/1"},
	})
	_, _ = m.Refresh(context.Background())
	if n := len(m.AllOutbounds()); n != 0 {
		t.Errorf("outbounds = %d, want 0 after re-pointing the URL", n)
	}
}

func TestRefresh_RetriesOnceOnTimeout(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-r.Context().Done() // first attempt: never answer
			return
		}
		_, _ = w.Write([]byte(minimalClash))
	}))
	defer srv.Close()
	m := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "hx", URL: srv.URL, Format: "auto", Enabled: true, UserAgent: "clash/1"},
	}, 200*time.Millisecond, "clash/1")

	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("calls = %d, want 2", got)
	}
	if h := m.LastHealth()[0]; h.Outcome != "ok" || h.NodeCount != 1 {
		t.Errorf("health = %+v, want ok/1", h)
	}
}

// A body that starts then stalls is a timeout too — seen on 2026-10-27
// (15.9 KB of 22.8 KB, then nothing until the deadline).
func TestRefresh_RetriesOnStalledBody(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("proxies:\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(minimalClash))
	}))
	defer srv.Close()
	m := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "hx", URL: srv.URL, Format: "auto", Enabled: true, UserAgent: "clash/1"},
	}, 200*time.Millisecond, "clash/1")

	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("calls = %d, want 2", got)
	}
}

// 429 is an answer: retrying it at once only deepens the rate limit.
func TestRefresh_NoRetryOnHTTPStatus(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	m := NewManagerWithFetch([]config.SubscriptionEntry{
		{Name: "hx", URL: srv.URL, Format: "auto", Enabled: true, UserAgent: "clash/1"},
	}, time.Second, "clash/1")

	_, _ = m.Refresh(context.Background())
	if got := calls.Load(); got != 1 {
		t.Errorf("calls = %d, want 1", got)
	}
}
