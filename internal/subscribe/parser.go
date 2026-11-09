package subscribe

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
)

// Manager owns subscriptions and the latest aggregated outbound list.
type Manager struct {
	entries []config.SubscriptionEntry
	fetcher *fetcher
	// globalUA is the configured Subscribe.UserAgent — captured here so the
	// UA-discovery fallback in Refresh can decide which alternate UA to try
	// without re-reading config every time.
	globalUA string

	mu            sync.RWMutex
	lastResults   []SubscriptionResult
	lastRefreshed time.Time
	lastHealth    []SubscriptionHealth
	// usage is the latest subscription-userinfo report per subscription
	// name. Unlike lastResults it is NOT replaced wholesale each round: a
	// failed fetch keeps the previous report, which is exactly when the
	// operator needs it (a quota-exhausted provider often answers 403).
	usage map[string]Usage
	// lastGood is the most recent successful parse per subscription, keyed
	// by lastGoodKey (name + URL, so editing a subscription's URL never
	// resurrects the old URL's nodes). A fetch_error round reuses it instead
	// of dropping the subscription from the render: before this, one slow
	// round took every node of that provider out of mihomo until someone
	// refreshed again — hongxingyun on 2026-10-27, whose server answers
	// fewer than 1 in 8 fetches within 30s. Parse errors and zero-node
	// answers do NOT fall back: the upstream answered, and its answer wins.
	lastGood map[string]SubscriptionResult

	// onUADiscovered is called (synchronously, off the refresh goroutine)
	// when Refresh's auto-fallback discovered a per-subscription UA that
	// works. The callback's job is to persist the discovery (e.g. write
	// back to gateway.yaml via configstore.Mutate) so future refreshes go
	// straight to the right UA without paying the discovery cost again.
	// Nil disables persistence — discovery still works in-memory.
	onUADiscovered func(name, ua string)
}

// NewManagerWithFetch lets callers thread http_timeout and user_agent from
// config — many subscription providers gate by UA, so the default
// "leap-gateway/0.1" gets connection-reset on some upstreams.
func NewManagerWithFetch(entries []config.SubscriptionEntry, timeout time.Duration, ua string) *Manager {
	return NewManagerWithFetchAndProxy(entries, timeout, ua, "")
}

// NewManagerWithFetchAndProxy is NewManagerWithFetch + proxyURL routing.
// Production wires this with the local mihomo loopback HTTP inbound
// (LeapInternalProxyURL) so subscription fetches egress through the pool
// instead of dialing overseas subscription hosts directly into the GFW,
// where they time out. Caught in production 2026-06-05.
//
// Empty proxyURL → direct OS network (used by tests + standalone CLIs).
func NewManagerWithFetchAndProxy(entries []config.SubscriptionEntry, timeout time.Duration, ua, proxyURL string) *Manager {
	return &Manager{
		entries:  entries,
		fetcher:  newFetcherWithProxy(timeout, ua, proxyURL),
		globalUA: ua,
	}
}

// WithUADiscoveryCallback registers a callback invoked when Refresh's
// auto-fallback finds a working per-subscription UA. Returns the receiver
// for chaining at construction.
func (m *Manager) WithUADiscoveryCallback(cb func(name, ua string)) *Manager {
	m.mu.Lock()
	m.onUADiscovered = cb
	m.mu.Unlock()
	return m
}

// SubscriptionHealth is the per-subscription outcome of one Refresh round.
// Recorded for EVERY enabled entry, including the ones that failed — unlike
// lastResults, which only carries the successes.
//
// Why this exists: before it, a single subscription's transient fetch error
// was observable only as one generic "subscribe refresh had errors" warn
// line, and RunRefresh alerted only when EVERY subscription produced zero
// nodes. A 403 on one of five subscriptions was therefore indistinguishable
// from a clean round at the alerting layer. On 2026-09-08 that let Hutao sit
// at 0 nodes for 17.5 hours: the 403 landed 11s after a process restart, the
// operator had no signal, and refresh_interval: 0s meant nothing retried.
type SubscriptionHealth struct {
	Name string
	// Outcome is one of: "ok", "fetch_error", "parse_error", "zero_nodes".
	Outcome string
	// NodeCount is the parsed node count (0 for every non-ok outcome).
	NodeCount int
	// StaleNodes is how many nodes a fetch_error round carried over from the
	// subscription's last successful fetch (see Manager.lastGood). 0 when
	// there was nothing to carry over, and for every other outcome.
	StaleNodes int
	// Err is the failure detail, empty when Outcome == "ok".
	Err string
}

// Usage returns the latest provider-reported plan state per subscription
// name. A subscription whose provider never sent subscription-userinfo is
// absent.
func (m *Manager) Usage() map[string]Usage {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]Usage, len(m.usage))
	for k, v := range m.usage {
		out[k] = v
	}
	return out
}

// LastHealth returns the per-subscription outcome of the most recent Refresh.
// Empty before the first Refresh completes.
func (m *Manager) LastHealth() []SubscriptionHealth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]SubscriptionHealth, len(m.lastHealth))
	copy(out, m.lastHealth)
	return out
}

// Refresh fetches every enabled subscription and parses it. Errors per
// subscription are logged but do not abort the whole refresh. A fetch that
// times out is retried once; a subscription whose fetch still fails keeps
// its last good nodes (see Manager.lastGood).
//
// UA auto-discovery: when an entry has no explicit UserAgent override
// (e.UserAgent == "") AND the first fetch with the global UA either
//   - returns HTTP 5xx (some airports answer "wrong UA" with 500 instead
//     of a clean 4xx — ash class), or
//   - fetches and parses cleanly (any node count, zero included),
//
// Refresh also fetches with the alternate UA family (Clash↔sing-box) and
// keeps whichever answer has MORE nodes; a tie keeps the primary. Comparing
// counts rather than retrying only on zero matters because providers gate
// by UA with partial lists, not just empty ones: on 2026-10-30 沃迪 started
// answering the Clash UA with its 16 trojan nodes only (13 after banners,
// no US) while sing-box got all 49 incl. 33 hy2. The zero-only rule never
// fired, so 33 nodes silently vanished for 10 days. The cost is one extra
// fetch per UA-less subscription per round; refreshes are manual or rare.
//
// When the alternate wins, the discovered UA is fired through the
// onUADiscovered callback so the caller can tell the operator to pin it.
func (m *Manager) Refresh(ctx context.Context) ([]SubscriptionResult, error) {
	results := make([]SubscriptionResult, 0, len(m.entries))
	health := make([]SubscriptionHealth, 0, len(m.entries))
	good := make(map[string]SubscriptionResult, len(m.entries))
	m.mu.RLock()
	prevGood := m.lastGood
	m.mu.RUnlock()
	var firstErr error
	for _, e := range m.entries {
		if !e.Enabled {
			continue
		}
		key := lastGoodKey(e)
		body, usage, fetchErr := m.fetcher.Fetch(ctx, e.URL, e.UserAgent)
		// One retry on timeout only. A slow provider often answers the
		// second time; a 4xx/5xx (429 included) is an answer, and repeating
		// it straight away only deepens a rate limit.
		if isTimeout(fetchErr) && ctx.Err() == nil {
			slog.Info("subscribe: fetch timed out, retrying once", "name", e.Name, "err", fetchErr)
			body, usage, fetchErr = m.fetcher.Fetch(ctx, e.URL, e.UserAgent)
		}
		var parsed SubscriptionResult
		var parseErr error
		if fetchErr == nil {
			parsed, parseErr = ParseBytes(e.Name, e.Format, body)
		}
		// Auto-fallback decision tree. 4xx, timeouts and parse errors are
		// answers about the URL or the network, not the UA: no alternate.
		compare := false
		if e.UserAgent == "" {
			if h := AsHTTPError(fetchErr); h != nil && h.Status >= 500 && h.Status < 600 {
				compare = true
			}
			if fetchErr == nil && parseErr == nil {
				compare = true
			}
		}
		if compare {
			usedUA := m.globalUA
			altUA := alternateUA(usedUA)
			if altUA != "" && altUA != usedUA {
				body2, usage2, err2 := m.fetcher.Fetch(ctx, e.URL, altUA)
				if err2 == nil {
					r2, perr := ParseBytes(e.Name, e.Format, body2)
					primaryNodes := 0
					if fetchErr == nil {
						primaryNodes = len(parsed.Outbounds)
					}
					if perr == nil && len(r2.Outbounds) > primaryNodes {
						slog.Info("subscribe: discovered ua override",
							"name", e.Name, "ua", altUA, "primary_ua", usedUA,
							"primary_outcome", primaryOutcome(fetchErr, parseErr, primaryNodes),
							"primary_nodes", primaryNodes, "nodes", len(r2.Outbounds))
						parsed = r2
						parseErr = nil
						fetchErr = nil
						if usage2 != nil {
							usage = usage2
						}
						if m.onUADiscovered != nil {
							m.onUADiscovered(e.Name, altUA)
						}
					}
				}
				if usage == nil {
					usage = usage2
				}
			}
		}
		if usage != nil {
			m.mu.Lock()
			if m.usage == nil {
				m.usage = make(map[string]Usage)
			}
			m.usage[e.Name] = *usage
			m.mu.Unlock()
		}
		if fetchErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("fetch %s: %w", e.Name, fetchErr)
			}
			h := SubscriptionHealth{Name: e.Name, Outcome: "fetch_error", Err: fetchErr.Error()}
			if prev, ok := prevGood[key]; ok {
				h.StaleNodes = len(prev.Outbounds)
				good[key] = prev
				results = append(results, prev)
			}
			health = append(health, h)
			continue
		}
		if parseErr != nil {
			if firstErr == nil {
				firstErr = parseErr
			}
			health = append(health, SubscriptionHealth{
				Name: e.Name, Outcome: "parse_error", Err: parseErr.Error()})
			continue
		}
		outcome := "ok"
		if len(parsed.Outbounds) == 0 {
			// Fetched and parsed cleanly but yielded nothing. Distinct from
			// fetch_error: the upstream answered, so this is UA gating, an
			// emptied subscription, or a revoked token — all of which need
			// an operator, none of which retry themselves.
			outcome = "zero_nodes"
		}
		health = append(health, SubscriptionHealth{
			Name: e.Name, Outcome: outcome, NodeCount: len(parsed.Outbounds)})
		results = append(results, parsed)
		if len(parsed.Outbounds) > 0 {
			good[key] = parsed
		}
	}
	m.mu.Lock()
	m.lastResults = results
	m.lastRefreshed = time.Now()
	m.lastHealth = health
	// Rebuilt from this round only, so disabled, deleted, and re-pointed
	// subscriptions drop out of it.
	m.lastGood = good
	m.mu.Unlock()
	return results, firstErr
}

func lastGoodKey(e config.SubscriptionEntry) string {
	return e.Name + "\x00" + e.URL
}

// isTimeout reports whether err is a client-side timeout (dial, TLS,
// awaiting headers, or a body that stalled), as opposed to an answer.
func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	return (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, context.DeadlineExceeded)
}

// alternateUA returns the "other" common subscription-client UA family for
// auto-fallback. Maps Clash-family ↔ sing-box. Returns "" when the input UA
// doesn't fit a known family — caller should not retry in that case.
func alternateUA(ua string) string {
	lc := strings.ToLower(ua)
	switch {
	case strings.Contains(lc, "sing-box"):
		return "ClashforWindows/0.20.39"
	case ua == "" ||
		strings.Contains(lc, "clash") ||
		strings.Contains(lc, "stash") ||
		strings.Contains(lc, "mihomo") ||
		strings.HasPrefix(lc, "leap-gateway"):
		return "sing-box/1.10.7"
	}
	return ""
}

// primaryOutcome turns the (fetchErr, parseErr, nodeCount) of the first
// attempt into a short string for telemetry on the discovery log line.
func primaryOutcome(fetchErr, parseErr error, n int) string {
	if h := AsHTTPError(fetchErr); h != nil {
		return fmt.Sprintf("http_%d", h.Status)
	}
	if fetchErr != nil {
		return "fetch_err"
	}
	if parseErr != nil {
		return "parse_err"
	}
	if n == 0 {
		return "zero_nodes"
	}
	return "ok"
}

func (m *Manager) Snapshot() ([]SubscriptionResult, time.Time) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastResults, m.lastRefreshed
}

// SetEntries swaps the subscription set the next Refresh will iterate. Used by
// the management API after CRUD edits — the underlying cfg.Subscriptions
// slice may have been reallocated, so we cannot rely on shared backing array.
func (m *Manager) SetEntries(entries []config.SubscriptionEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Defensive copy so external mutations to the caller's slice don't show
	// up mid-refresh.
	cp := make([]config.SubscriptionEntry, len(entries))
	copy(cp, entries)
	m.entries = cp
}

// ParseBytes runs the parse + filter + tag-prefix path on a body that the
// caller already has in memory — useful for offline replay (selftest), unit
// tests, and any path that doesn't go through the HTTP fetcher.
func ParseBytes(name, format string, body []byte) (SubscriptionResult, error) {
	out, fmtName, err := parseAuto(body, format)
	if err != nil {
		return SubscriptionResult{}, fmt.Errorf("parse %s: %w", name, err)
	}
	out = filterOutbounds(out)
	for i := range out {
		tag := out[i].Tag()
		if tag == "" {
			tag = fmt.Sprintf("node-%d", i)
		}
		out[i]["tag"] = name + "/" + tag
	}
	return SubscriptionResult{Name: name, Format: fmtName, Outbounds: out}, nil
}

// AllOutbounds returns a flat list of all outbounds from the last refresh.
func (m *Manager) AllOutbounds() []Outbound {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []Outbound
	for _, r := range m.lastResults {
		all = append(all, r.Outbounds...)
	}
	return all
}

func parseAuto(body []byte, hint string) ([]Outbound, string, error) {
	switch hint {
	case "clash":
		o, err := parseClash(body)
		return o, "clash", err
	case "singbox":
		o, err := parseSingBox(body)
		return o, "singbox", err
	case "uri":
		o, err := parseURIList(body)
		return o, "uri", err
	case "sip008":
		o, err := parseSIP008(body)
		return o, "sip008", err
	}
	return detectAndParse(body)
}

func detectAndParse(body []byte) ([]Outbound, string, error) {
	trimmed := strings.TrimSpace(string(body))
	if len(trimmed) == 0 {
		return nil, "", errors.New("empty body")
	}
	// 1. JSON: sing-box (has "outbounds") or SIP008 (array of {server,...}).
	if trimmed[0] == '{' || trimmed[0] == '[' {
		var probe any
		if err := json.Unmarshal([]byte(trimmed), &probe); err == nil {
			switch v := probe.(type) {
			case map[string]any:
				if _, ok := v["outbounds"]; ok {
					o, err := parseSingBox(body)
					return o, "singbox", err
				}
			case []any:
				o, err := parseSIP008(body)
				return o, "sip008", err
			}
		}
	}
	// 2. Clash YAML — looks for "proxies:" near the top.
	if strings.Contains(trimmed, "\nproxies:") || strings.HasPrefix(trimmed, "proxies:") {
		o, err := parseClash(body)
		return o, "clash", err
	}
	// 3. URI list — possibly base64-wrapped.
	if decoded, ok := tryBase64(trimmed); ok {
		trimmed = decoded
	}
	if hasURIScheme(trimmed) {
		o, err := parseURIList([]byte(trimmed))
		return o, "uri", err
	}
	return nil, "", errors.New("unknown subscription format")
}

func tryBase64(s string) (string, bool) {
	s = strings.TrimSpace(s)
	// Subscriptions typically use URL-safe base64 without padding.
	for _, dec := range []*base64.Encoding{
		base64.StdEncoding, base64.URLEncoding,
		base64.RawStdEncoding, base64.RawURLEncoding,
	} {
		if b, err := dec.DecodeString(s); err == nil {
			out := string(b)
			if hasURIScheme(out) {
				return out, true
			}
		}
	}
	return "", false
}

func hasURIScheme(s string) bool {
	for _, scheme := range []string{"vmess://", "vless://", "trojan://", "ss://", "ssr://", "hysteria2://", "hy2://", "tuic://"} {
		if strings.Contains(s, scheme) {
			return true
		}
	}
	return false
}
