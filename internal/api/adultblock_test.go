package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
	"github.com/leap-gateway/leap-gateway/internal/configstore"
	"github.com/leap-gateway/leap-gateway/internal/dataplane"
	"github.com/leap-gateway/leap-gateway/internal/mihomo"
	"github.com/leap-gateway/leap-gateway/internal/subscribe"
)

// adultRenderer records the re-seat calls the PUT path makes, so the test
// can prove the toggle reaches the renderer without a restart.
type adultRenderer struct {
	mu      sync.Mutex
	enabled bool
	allow   []string
	writes  int
}

func (r *adultRenderer) Path() string { return "/tmp/leap-adult-test.yaml" }
func (r *adultRenderer) Write(_ []subscribe.Outbound) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes++
	return []byte("rendered"), nil
}
func (r *adultRenderer) RenderOnly(_ []subscribe.Outbound) ([]byte, error) {
	return []byte("rendered"), nil
}
func (r *adultRenderer) SetSubscriptions(_ []config.SubscriptionEntry)   {}
func (r *adultRenderer) SetWhitelist(_ string, _ config.WhitelistConfig) {}
func (r *adultRenderer) SetFakeIPSkip(_ []string)                        {}
func (r *adultRenderer) AssignmentForIP(_ string, _ []subscribe.Outbound) ([]string, bool) {
	return nil, false
}
func (r *adultRenderer) SetAdultBlock(enabled bool, allow []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enabled = enabled
	r.allow = append([]string(nil), allow...)
}
func (r *adultRenderer) state() (bool, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.enabled, append([]string(nil), r.allow...)
}

func adultBlockServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.DataPlane.RuleSetsDir = dir
	return &Server{deps: Deps{Cfg: cfg}}, dir
}

func putAdultBlock(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/adult-block", strings.NewReader(body))
	s.handleAdultBlockPut(rec, req)
	return rec
}

// writeAdultRuleSets creates every file adult blocking depends on, except `skip`.
func writeAdultRuleSets(t *testing.T, dir, skip string) {
	t.Helper()
	for _, rs := range mihomo.AdultRuleSets {
		if rs.File == skip {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, rs.File), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// mihomo logs "no such file" and keeps serving when a rule-provider file is
// absent — the rule then matches nothing while the console says "blocking".
// Enabling in that state must be refused.
func TestAdultBlockPut_RefusesWhenRuleSetMissing(t *testing.T) {
	for _, rs := range mihomo.AdultRuleSets {
		t.Run(rs.File, func(t *testing.T) {
			s, dir := adultBlockServer(t)
			writeAdultRuleSets(t, dir, rs.File)

			rec := putAdultBlock(t, s, `{"enabled":true}`)
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), rs.File) {
				t.Errorf("409 body must name the missing file %q, got %s", rs.File, rec.Body.String())
			}
			if s.deps.Cfg.DataPlane.Route.AdultBlock {
				t.Error("cfg must not be mutated when a rule-set is missing")
			}
		})
	}
}

func TestAdultBlockGet_ReportsInstalledRuleSetsAndAllow(t *testing.T) {
	s, dir := adultBlockServer(t)
	s.deps.Cfg.DataPlane.Route.AdultBlockAllow = config.StringList{"example-health.org"}

	get := func() string {
		rec := httptest.NewRecorder()
		s.handleAdultBlockGet(rec, httptest.NewRequest(http.MethodGet, "/api/adult-block", nil))
		return rec.Body.String()
	}

	got := get()
	if !strings.Contains(got, `"rule_set_installed":false`) {
		t.Fatalf("expected rule_set_installed=false, got %s", got)
	}
	for _, rs := range mihomo.AdultRuleSets {
		if !strings.Contains(got, `"`+rs.File+`"`) {
			t.Errorf("missing list must name %q, got %s", rs.File, got)
		}
	}
	if !strings.Contains(got, `"allow":["example-health.org"]`) {
		t.Errorf("allow list not surfaced, got %s", got)
	}

	writeAdultRuleSets(t, dir, "")
	if got := get(); !strings.Contains(got, `"rule_set_installed":true`) {
		t.Fatalf("expected rule_set_installed=true, got %s", got)
	}

	if err := os.Remove(filepath.Join(dir, mihomo.AdultRuleSets[1].File)); err != nil {
		t.Fatal(err)
	}
	got = get()
	if !strings.Contains(got, `"rule_set_installed":false`) {
		t.Fatalf("expected rule_set_installed=false after removing one file, got %s", got)
	}
	if !strings.Contains(got, `"`+mihomo.AdultRuleSets[1].File+`"`) {
		t.Errorf("expected the removed file in missing, got %s", got)
	}
}

// GET must never emit null for allow — the console renders the editor
// without a null check.
func TestAdultBlockGet_AllowIsNeverNull(t *testing.T) {
	s, _ := adultBlockServer(t)
	rec := httptest.NewRecorder()
	s.handleAdultBlockGet(rec, httptest.NewRequest(http.MethodGet, "/api/adult-block", nil))
	if !strings.Contains(rec.Body.String(), `"allow":[]`) {
		t.Fatalf("allow must be [], got %s", rec.Body.String())
	}
}

// Turning it off when it is already off must not touch the store or trigger
// a reload — the console polls this endpoint on every page load.
func TestAdultBlockPut_NoOpWhenUnchanged(t *testing.T) {
	s, _ := adultBlockServer(t)
	rec := putAdultBlock(t, s, `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdultBlockPut_RequiresEnabledField(t *testing.T) {
	s, _ := adultBlockServer(t)
	if rec := putAdultBlock(t, s, `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestAdultBlockPut_RejectsInvalidAllowEntry(t *testing.T) {
	s, _ := adultBlockServer(t)
	for _, body := range []string{
		`{"enabled":false,"allow":["https://example.com"]}`,
		`{"enabled":false,"allow":["not a domain"]}`,
		`{"enabled":false,"allow":["nodot"]}`,
	} {
		rec := putAdultBlock(t, s, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400; resp=%s", body, rec.Code, rec.Body.String())
		}
	}
}

func TestNormalizeAdultAllow(t *testing.T) {
	in := []string{" +.Example.ORG ", "*.example.net", ".example.io", "example.org", ""}
	got, err := normalizeAdultAllow(&in)
	if err != nil {
		t.Fatalf("normalizeAdultAllow: %v", err)
	}
	want := []string{"example.org", "example.net", "example.io"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Omitted vs empty is load-bearing: nil means "leave unchanged",
	// an explicit [] means "clear".
	if got, err := normalizeAdultAllow(nil); err != nil || got != nil {
		t.Errorf("nil input must return nil,nil; got %v, %v", got, err)
	}
}

// Happy path: files present, the toggle persists, re-seats the renderer and
// reloads once; a second identical PUT is a no-op; an explicit [] clears
// the exemption list.
func TestAdultBlockPut_AppliesAndReseats(t *testing.T) {
	var reloads atomic.Int32
	clash := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/configs" {
			reloads.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(clash.Close)

	s, dir := adultBlockServer(t)
	writeAdultRuleSets(t, dir, "")
	cfgPath := filepath.Join(t.TempDir(), "gateway.yaml")
	rend := &adultRenderer{}
	s.deps.Renderer = rend
	s.deps.Subscribe = subscribe.NewManagerWithFetch(nil, time.Second, "test-ua")
	s.deps.Store = configstore.New(cfgPath)
	s.deps.Controller = dataplane.NewController(config.ClashAPIConfig{
		ExternalController: clash.Listener.Addr().String(),
	})

	rec := putAdultBlock(t, s, `{"enabled":true,"allow":["+.Example.ORG"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !s.deps.Cfg.DataPlane.Route.AdultBlock {
		t.Error("cfg.AdultBlock not persisted")
	}
	enabled, allow := rend.state()
	if !enabled || len(allow) != 1 || allow[0] != "example.org" {
		t.Errorf("renderer reseat = (%v, %v), want (true, [example.org])", enabled, allow)
	}
	if reloads.Load() != 1 {
		t.Errorf("reloads = %d, want 1", reloads.Load())
	}

	// Identical PUT (allow omitted) — no reload, list preserved.
	rec = putAdultBlock(t, s, `{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if reloads.Load() != 1 {
		t.Errorf("no-op PUT reloaded: %d", reloads.Load())
	}
	if _, allow := rend.state(); len(allow) != 1 {
		t.Errorf("omitted allow must keep the old list, got %v", allow)
	}

	// Explicit [] clears.
	rec = putAdultBlock(t, s, `{"enabled":true,"allow":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if _, allow := rend.state(); len(allow) != 0 {
		t.Errorf("explicit [] must clear the list, got %v", allow)
	}
	if reloads.Load() != 2 {
		t.Errorf("reloads = %d, want 2", reloads.Load())
	}
}
