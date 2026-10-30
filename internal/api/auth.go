// auth.go — bearer-token auth with a hot-swappable token.
//
//	GET  /api/auth/token  — token status: configured, source, rotated_at,
//	                        fingerprint. Never the token itself.
//	POST /api/auth/token  — set or rotate the token. {"token": "<new>"}
//
// The token is generated in the browser (web/src/TokenModal.tsx), shown to
// the operator, and only sent here after they confirm they saved it. This
// handler persists it to api.token_file (0600) and swaps it in memory: the
// old token stops working on the next request, no restart.
//
// Before this, the token lived inline in gateway.yaml, was read once when
// routes were registered, and was compared with `!=`. Changing it meant
// SSH + hand-edit + restart, and the yaml carried it into redeploy's /tmp
// pull and every .bak on the node.
package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
	"github.com/leap-gateway/leap-gateway/internal/notify"
)

// tokenState is one immutable snapshot of the auth configuration. Swapped
// whole through Server.authState so a request never sees a half-updated
// mix of hash and source.
type tokenState struct {
	// hash is sha256(token); nil when no token is configured. Comparing
	// fixed-size digests keeps ConstantTimeCompare from leaking the token
	// length through its early return on unequal lengths.
	hash []byte
	// source is "file", "yaml" or "none".
	source string
	// broken is set when token_file exists but cannot be used. Every
	// authenticated route then answers 503: an unreadable token file must
	// never degrade to "no auth".
	broken    string
	rotatedAt time.Time
}

func (t *tokenState) configured() bool { return t != nil && t.hash != nil }

func (t *tokenState) fingerprint() string {
	if !t.configured() {
		return ""
	}
	return hex.EncodeToString(t.hash)[:8]
}

func hashToken(tok string) []byte {
	h := sha256.Sum256([]byte(tok))
	return h[:]
}

// loadTokenState resolves the token at startup: token_file wins when it
// exists; otherwise the legacy inline api.token (which may be empty — the
// historical "no auth" mode, kept so existing nodes do not lock out).
func loadTokenState(c config.APIConfig) *tokenState {
	if c.TokenFile != "" {
		b, err := os.ReadFile(c.TokenFile)
		switch {
		case err == nil:
			tok := strings.TrimSpace(string(b))
			if tok == "" {
				return &tokenState{source: "file", broken: c.TokenFile + " is empty"}
			}
			st := &tokenState{hash: hashToken(tok), source: "file"}
			if fi, err := os.Stat(c.TokenFile); err == nil {
				st.rotatedAt = fi.ModTime()
			}
			return st
		case !errors.Is(err, os.ErrNotExist):
			return &tokenState{source: "file", broken: "read " + c.TokenFile + ": " + err.Error()}
		}
	}
	if c.Token != "" {
		return &tokenState{hash: hashToken(c.Token), source: "yaml"}
	}
	return &tokenState{source: "none"}
}

// currentAuth returns the live token state. A Server built without
// NewServer (tests) has no state and behaves as "no token configured".
func (s *Server) currentAuth() *tokenState {
	if st := s.authState.Load(); st != nil {
		return st
	}
	return &tokenState{source: "none"}
}

// bearerMatches reports whether r carries the token st holds, in constant
// time with respect to the token's content and length.
func bearerMatches(st *tokenState, r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare(hashToken(got), st.hash) == 1
}

// auth wraps a handler with the bearer check. The token is read per
// request, not captured at registration, so a rotation takes effect on the
// very next call.
func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := s.currentAuth()
		if st.broken != "" {
			http.Error(w, "api token unavailable: "+st.broken+" — fix or remove it on the node and restart leap-gateway", http.StatusServiceUnavailable)
			return
		}
		if st.configured() && !bearerMatches(st, r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

type tokenStatusDTO struct {
	Configured  bool   `json:"configured"`
	Source      string `json:"source"` // file | yaml | none
	RotatedAt   string `json:"rotated_at,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"` // first 8 hex of sha256
	Warning     string `json:"warning,omitempty"`
}

func statusDTO(st *tokenState) tokenStatusDTO {
	d := tokenStatusDTO{Configured: st.configured(), Source: st.source, Fingerprint: st.fingerprint()}
	if !st.rotatedAt.IsZero() {
		d.RotatedAt = st.rotatedAt.UTC().Format(time.RFC3339)
	}
	return d
}

// handleTokenGet is behind s.auth: when a token is set, only its holder
// may see its fingerprint.
func (s *Server) handleTokenGet(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, statusDTO(s.currentAuth()))
}

// Token shape: what the UI generates is 32 random bytes as base64url
// (43 chars). Accept that alphabet only, 32-256 chars, so a hand-set
// token cannot be trivially short or smuggle header-breaking bytes.
const (
	minTokenLen = 32
	maxTokenLen = 256
)

func validToken(tok string) error {
	if len(tok) < minTokenLen || len(tok) > maxTokenLen {
		return fmt.Errorf("token must be %d-%d characters, got %d", minTokenLen, maxTokenLen, len(tok))
	}
	for _, c := range tok {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return errors.New("token may only contain A-Z a-z 0-9 - _")
		}
	}
	return nil
}

// isLoopbackRequest reports whether r came from this host AND names it.
//
// RemoteAddr alone is not enough: with api.listen on 0.0.0.0, a page the
// operator happens to open while their SSH tunnel is up could DNS-rebind
// its own name to 127.0.0.1 and POST through the operator's browser — the
// connection would arrive from loopback. Such a request still carries the
// attacker's name in Host, so Host must be a loopback name too.
//
// Spoofing is not a concern for RemoteAddr itself: the kernel drops
// packets with a 127/8 source arriving on a non-loopback interface, and
// TPROXY'd client connections keep their real 10.8.x.x source. If a
// reverse proxy is ever put in front of this listener, every request
// becomes "loopback" and this check must be revisited.
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.Unmap().IsLoopback() {
		return false
	}
	name := r.Host
	if h, _, err := net.SplitHostPort(name); err == nil {
		name = h
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	if name == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(name)
	return err == nil && a.Unmap().IsLoopback()
}

// handleTokenPost sets (bootstrap) or rotates the token. Not wrapped in
// s.auth — it has its own rules:
//
//   - token source broken → 503. Recover over SSH, not over the API.
//   - token configured     → the current token is required (rotation).
//   - no token configured  → loopback only (bootstrap). With an empty token
//     every other route is open, so without this the first caller from
//     anywhere on the LAN would pick the token and lock the operator out.
func (s *Server) handleTokenPost(w http.ResponseWriter, r *http.Request) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()

	cur := s.currentAuth()
	bootstrap := false
	switch {
	case cur.broken != "":
		http.Error(w, "api token unavailable: "+cur.broken+" — recover on the node over SSH", http.StatusServiceUnavailable)
		return
	case cur.configured():
		if !bearerMatches(cur, r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	default:
		if !isLoopbackRequest(r) {
			http.Error(w, "no token is set yet: the first token can only be set from the node itself — "+
				"ssh -L 18080:127.0.0.1:18080 <node>, then open https://127.0.0.1:18080/ui/", http.StatusForbidden)
			return
		}
		bootstrap = true
	}

	// application/json is required so a cross-origin page cannot send this
	// as a CORS "simple request" without a preflight (which we never answer).
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	var dto struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&dto); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := validToken(dto.Token); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	newHash := hashToken(dto.Token)
	if cur.configured() && subtle.ConstantTimeCompare(newHash, cur.hash) == 1 {
		http.Error(w, "new token equals the current one", http.StatusBadRequest)
		return
	}

	path := s.deps.Cfg.API.TokenFile
	if path == "" {
		http.Error(w, "api.token_file is not configured", http.StatusInternalServerError)
		return
	}
	// The file is the source of truth from here on: once it is written,
	// a restart loads it, so memory must switch now too — otherwise the
	// running process and the next one would disagree on the token.
	if err := config.WriteSecretFile(path, dto.Token); err != nil {
		slog.Error("api: persist token failed — current token unchanged", "path", path, "err", err)
		http.Error(w, "persist token: "+err.Error()+" (current token unchanged)", http.StatusInternalServerError)
		return
	}
	next := &tokenState{hash: newHash, source: "file", rotatedAt: time.Now()}
	s.authState.Store(next)

	resp := statusDTO(next)
	// Drop the legacy inline token from gateway.yaml. Best effort: the file
	// already wins over it on the next start, so a failure here leaves a
	// stale secret on disk, not a wrong one.
	if s.deps.Store != nil && s.deps.Cfg.API.Token != "" {
		if err := s.deps.Store.Mutate(s.deps.Cfg, func(c *config.Config) error {
			c.API.Token = ""
			return nil
		}); err != nil {
			slog.Warn("api: token rotated but clearing api.token from gateway.yaml failed", "err", err)
			resp.Warning = "token rotated, but the old api.token is still in gateway.yaml: " + err.Error()
		}
	}

	slog.Info("api: token set", "bootstrap", bootstrap, "previous_source", cur.source,
		"fingerprint", next.fingerprint(), "remote", r.RemoteAddr)
	if s.deps.Notifier != nil {
		subject := "API token rotated"
		if bootstrap {
			subject = "API token set for the first time"
		}
		s.deps.Notifier.Emit(notify.Event{
			// Urgent: never deduped or rate-limited. Two rotations in a row
			// are exactly what an operator wants to see twice.
			Severity: notify.SeverityUrgent,
			Type:     "api_token_rotated",
			Subject:  subject,
			Body:     fmt.Sprintf("from %s, new fingerprint %s. If this was not you, rotate again and check who has node access.", r.RemoteAddr, next.fingerprint()),
			Metadata: map[string]any{
				"remote": r.RemoteAddr, "bootstrap": bootstrap,
				"previous_source": cur.source, "fingerprint": next.fingerprint(),
			},
		})
	}
	writeJSON(w, http.StatusOK, resp)
}
