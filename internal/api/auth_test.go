package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leap-gateway/leap-gateway/internal/config"
	"github.com/leap-gateway/leap-gateway/internal/configstore"
	"github.com/leap-gateway/leap-gateway/internal/notify"
)

const (
	tokA = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" // 43 chars, base64url
	tokB = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	tokC = "Cc-_0123456789abcdefghijklmnopqrstuvwxyzABC"
)

// authFixture builds a real Server (NewServer, so the real mux and the real
// s.auth are under test) with only what the auth routes touch.
func authFixture(t *testing.T, mutate func(c *config.Config)) (*Server, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	c := &config.Config{}
	c.API.TokenFile = filepath.Join(dir, "api-token")
	if mutate != nil {
		mutate(c)
	}
	return NewServer(Deps{Cfg: c}), c
}

type reqOpt func(*http.Request)

func bearer(tok string) reqOpt {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func fromLoopback(r *http.Request) {
	r.RemoteAddr = "127.0.0.1:52000"
	r.Host = "127.0.0.1:18080"
}

func do(s *Server, method, path, body string, opts ...reqOpt) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	for _, o := range opts {
		o(req)
	}
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	return rec
}

func setTok(tok string) string { return `{"token":"` + tok + `"}` }

func writeTokenFile(t *testing.T, path, tok string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The core promise: after a rotation the old token is dead on the very
// next request and the new one works — no restart.
func TestToken_RotationHotSwaps(t *testing.T) {
	s, c := authFixture(t, nil)
	writeTokenFile(t, c.API.TokenFile, tokA)
	s, _ = authFixture(t, func(cc *config.Config) { cc.API.TokenFile = c.API.TokenFile })

	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokA)); rec.Code != 200 {
		t.Fatalf("old token before rotation: %d", rec.Code)
	}
	rec := do(s, "POST", "/api/auth/token", setTok(tokB), bearer(tokA))
	if rec.Code != 200 {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), tokB) {
		t.Fatal("rotation response echoes the token")
	}
	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokA)); rec.Code != 401 {
		t.Fatalf("old token after rotation: want 401, got %d", rec.Code)
	}
	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokB)); rec.Code != 200 {
		t.Fatalf("new token after rotation: want 200, got %d", rec.Code)
	}

	b, err := os.ReadFile(c.API.TokenFile)
	if err != nil || strings.TrimSpace(string(b)) != tokB {
		t.Fatalf("token file not updated: %q %v", b, err)
	}
	if st, _ := os.Stat(c.API.TokenFile); st.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %o", st.Mode().Perm())
	}

	// Restart: a fresh server reads the file back.
	s2, _ := authFixture(t, func(cc *config.Config) { cc.API.TokenFile = c.API.TokenFile })
	if rec := do(s2, "GET", "/api/auth/token", "", bearer(tokB)); rec.Code != 200 {
		t.Fatalf("after restart, new token: %d", rec.Code)
	}
	if rec := do(s2, "GET", "/api/auth/token", "", bearer(tokA)); rec.Code != 401 {
		t.Fatalf("after restart, old token: %d", rec.Code)
	}
}

func TestToken_RotationRequiresCurrentToken(t *testing.T) {
	s, _ := authFixture(t, func(c *config.Config) { c.API.Token = tokA })
	for name, opts := range map[string][]reqOpt{
		"no header":   nil,
		"wrong token": {bearer(tokC)},
		// Loopback does not bypass auth once a token exists.
		"loopback no token": {fromLoopback},
	} {
		if rec := do(s, "POST", "/api/auth/token", setTok(tokB), opts...); rec.Code != 401 {
			t.Errorf("%s: want 401, got %d", name, rec.Code)
		}
	}
	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokA)); rec.Code != 200 {
		t.Fatalf("a rejected rotation must not change the token: %d", rec.Code)
	}
}

// A failed write must leave the old token fully working.
func TestToken_PersistFailureKeepsOldToken(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	// Token file absent at startup (yaml token in effect), then the
	// directory turns read-only, so the write fails at rotation time.
	dir := t.TempDir()
	s, _ := authFixture(t, func(c *config.Config) {
		c.API.Token = tokA
		c.API.TokenFile = filepath.Join(dir, "api-token")
	})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	if rec := do(s, "POST", "/api/auth/token", setTok(tokB), bearer(tokA)); rec.Code != 500 {
		t.Fatalf("want 500, got %d", rec.Code)
	}
	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokA)); rec.Code != 200 {
		t.Fatalf("old token after failed rotation: %d", rec.Code)
	}
	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokB)); rec.Code != 401 {
		t.Fatalf("new token must not work after failed rotation: %d", rec.Code)
	}
}

// With no token, every route is open (legacy behaviour), so the first
// token must not be settable from the LAN.
func TestToken_BootstrapLoopbackOnly(t *testing.T) {
	s, _ := authFixture(t, nil)

	// httptest default: RemoteAddr 192.0.2.1, Host example.com.
	if rec := do(s, "POST", "/api/auth/token", setTok(tokA)); rec.Code != 403 {
		t.Fatalf("bootstrap from LAN: want 403, got %d", rec.Code)
	}
	// DNS rebinding: arrives from loopback (operator's tunnel) but names
	// another host.
	rebind := func(r *http.Request) { r.RemoteAddr = "127.0.0.1:52000"; r.Host = "evil.example.com:18080" }
	if rec := do(s, "POST", "/api/auth/token", setTok(tokA), rebind); rec.Code != 403 {
		t.Fatalf("bootstrap via rebinding: want 403, got %d", rec.Code)
	}

	for _, host := range []string{"127.0.0.1:18080", "localhost:18080", "[::1]:18080"} {
		s, _ := authFixture(t, nil)
		ok := func(r *http.Request) { r.RemoteAddr = "[::1]:52000"; r.Host = host }
		if rec := do(s, "POST", "/api/auth/token", setTok(tokA), ok); rec.Code != 200 {
			t.Errorf("bootstrap via %s: want 200, got %d %s", host, rec.Code, rec.Body)
		}
	}

	if rec := do(s, "POST", "/api/auth/token", setTok(tokA), fromLoopback); rec.Code != 200 {
		t.Fatalf("bootstrap from loopback: %d %s", rec.Code, rec.Body)
	}
	// Now the API is closed to tokenless callers, loopback included.
	if rec := do(s, "GET", "/api/auth/token", "", fromLoopback); rec.Code != 401 {
		t.Fatalf("after bootstrap, no token: want 401, got %d", rec.Code)
	}
	// And a second "bootstrap" is a rotation, which needs the token.
	if rec := do(s, "POST", "/api/auth/token", setTok(tokB), fromLoopback); rec.Code != 401 {
		t.Fatalf("second bootstrap: want 401, got %d", rec.Code)
	}
}

// Without a token the existing routes stay open, exactly as before, so a
// node that never set one is not locked out by upgrading.
func TestToken_NoTokenKeepsLegacyOpenAccess(t *testing.T) {
	s, _ := authFixture(t, nil)
	rec := do(s, "GET", "/api/auth/token", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Fatalf("want open + configured:false, got %d %s", rec.Code, rec.Body)
	}
}

// A token file that exists but is unusable must close the API, not open it.
func TestToken_BrokenFileFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-token")
	writeTokenFile(t, path, "   ")
	s, _ := authFixture(t, func(c *config.Config) {
		c.API.TokenFile = path
		c.API.Token = tokA // must NOT be used as a fallback
	})
	for _, opts := range [][]reqOpt{nil, {bearer(tokA)}, {fromLoopback}} {
		if rec := do(s, "GET", "/api/auth/token", "", opts...); rec.Code != 503 {
			t.Errorf("GET with broken file: want 503, got %d", rec.Code)
		}
		if rec := do(s, "POST", "/api/auth/token", setTok(tokB), opts...); rec.Code != 503 {
			t.Errorf("POST with broken file: want 503, got %d", rec.Code)
		}
	}
	if b, _ := os.ReadFile(path); strings.TrimSpace(string(b)) != "" {
		t.Fatal("broken file must not be overwritten through the API")
	}
}

func TestToken_FileWinsOverYaml(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-token")
	writeTokenFile(t, path, tokB)
	s, _ := authFixture(t, func(c *config.Config) { c.API.TokenFile = path; c.API.Token = tokA })
	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokA)); rec.Code != 401 {
		t.Fatalf("yaml token must lose to the file: %d", rec.Code)
	}
	rec := do(s, "GET", "/api/auth/token", "", bearer(tokB))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"source":"file"`) {
		t.Fatalf("file token: %d %s", rec.Code, rec.Body)
	}
}

func TestToken_RejectsBadInput(t *testing.T) {
	s, _ := authFixture(t, func(c *config.Config) { c.API.Token = tokA })
	cases := map[string]struct {
		body string
		ct   string
		want int
	}{
		"too short":       {setTok("short"), "application/json", 400},
		"too long":        {setTok(strings.Repeat("a", 257)), "application/json", 400},
		"bad characters":  {setTok(strings.Repeat("a", 40) + "+/="), "application/json", 400},
		"header breaking": {setTok(strings.Repeat("a", 40) + `\r\nX: y`), "application/json", 400},
		"same as current": {setTok(tokA), "application/json", 400},
		"not json":        {"token=" + tokB, "application/json", 400},
		// A form post is a CORS simple request; refuse it.
		"form content type": {setTok(tokB), "application/x-www-form-urlencoded", 415},
		"no content type":   {setTok(tokB), "", 415},
	}
	for name, c := range cases {
		req := httptest.NewRequest("POST", "/api/auth/token", strings.NewReader(c.body))
		if c.ct != "" {
			req.Header.Set("Content-Type", c.ct)
		}
		req.Header.Set("Authorization", "Bearer "+tokA)
		rec := httptest.NewRecorder()
		s.srv.Handler.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: want %d, got %d %s", name, c.want, rec.Code, rec.Body)
		}
	}
	if rec := do(s, "GET", "/api/auth/token", "", bearer(tokA)); rec.Code != 200 {
		t.Fatal("rejected input changed the token")
	}
}

func TestBearerMatches_StrictPrefix(t *testing.T) {
	st := &tokenState{hash: hashToken(tokA)}
	for _, h := range []string{tokA, "bearer " + tokA, "Bearer  " + tokA, "Bearer " + tokA + " ", "Basic " + tokA, ""} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", h)
		if bearerMatches(st, r) {
			t.Errorf("header %q must not match", h)
		}
	}
}

// Rotating away from a legacy inline token removes it from gateway.yaml,
// and leaves the subscriptions block exactly as it was.
func TestToken_RotationClearsYamlToken(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "gateway.yaml")
	c := &config.Config{}
	c.API.Token = tokA
	c.API.TokenFile = filepath.Join(dir, "api-token")
	c.Subscriptions = []config.SubscriptionEntry{{Name: "keep-me", URL: "https://sub.example/x?token=s3cr3t", Enabled: true}}
	s := NewServer(Deps{Cfg: c, Store: configstore.New(yamlPath)})

	if rec := do(s, "POST", "/api/auth/token", setTok(tokB), bearer(tokA)); rec.Code != 200 {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body)
	}
	b, err := os.ReadFile(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	y := string(b)
	if strings.Contains(y, tokA) || strings.Contains(y, tokB) {
		t.Fatalf("gateway.yaml still carries a token:\n%s", y)
	}
	if !strings.Contains(y, "token_file:") {
		t.Fatalf("gateway.yaml lost token_file:\n%s", y)
	}
	if !strings.Contains(y, "keep-me") || !strings.Contains(y, "token=s3cr3t") {
		t.Fatalf("subscriptions changed:\n%s", y)
	}
}

// The audit trail records the rotation, never the token.
func TestToken_AuditEventHasFingerprintNotToken(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "notify.jsonl")
	n := notify.New(config.NotificationsConfig{LocalLogPath: logPath}, "")
	s, _ := authFixture(t, func(c *config.Config) { c.API.Token = tokA })
	s.deps.Notifier = n

	if rec := do(s, "POST", "/api/auth/token", setTok(tokB), bearer(tokA)); rec.Code != 200 {
		t.Fatalf("rotate: %d", rec.Code)
	}
	n.Close()
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(b)
	if !strings.Contains(log, "api_token_rotated") {
		t.Fatalf("no audit entry:\n%s", log)
	}
	if strings.Contains(log, tokA) || strings.Contains(log, tokB) {
		t.Fatalf("audit log contains a token:\n%s", log)
	}
	if !strings.Contains(log, (&tokenState{hash: hashToken(tokB)}).fingerprint()) {
		t.Fatalf("audit log lacks the new fingerprint:\n%s", log)
	}
}
