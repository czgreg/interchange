package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
	"github.com/leap-gateway/leap-gateway/internal/configstore"
	"github.com/leap-gateway/leap-gateway/internal/dataplane"
	"github.com/leap-gateway/leap-gateway/internal/nodescorer"
	"github.com/leap-gateway/leap-gateway/internal/nodeinfo"
	"github.com/leap-gateway/leap-gateway/internal/notify"
	"github.com/leap-gateway/leap-gateway/internal/rulesets"
	"github.com/leap-gateway/leap-gateway/internal/subscribe"
	"github.com/leap-gateway/leap-gateway/internal/whitelistexpand"
)

type Deps struct {
	Subscribe  *subscribe.Manager
	Scheduler  *subscribe.Scheduler
	Renderer   Renderer
	Controller *dataplane.Controller
	Cfg        *config.Config
	Store      *configstore.Store
	NodeInfo   *nodeinfo.Reporter
	Expander   *whitelistexpand.Expander
	RuleSets   *rulesets.Manager
	// NodeScorer is non-nil only when NodeQualify.Enabled=true (the
	// default under mihomo). Powers /api/nodes/health and the pool-
	// summary fields in /api/status.
	NodeScorer *nodescorer.Scorer
	// Notifier carries operator-facing alerts (Lark webhook + local
	// JSONL log). Always non-nil — even when notifications.enabled=false,
	// API handlers can read status / recent log entries.
	Notifier *notify.Notifier
	// Asserter backs /healthz with real data-path assertions. Nil when
	// gateway.yaml declares no TPROXY data path (client_subnet empty or
	// tproxy_port 0), in which case /healthz reports liveness only and
	// says so, rather than claiming a path it never checked.
	Asserter *dataplane.Asserter
	// TLS is the API's cert (EnsureCert). Required by ListenAndServe: the
	// API is HTTPS-only and refuses to come up in cleartext. Handler-level
	// tests leave it nil and drive s.srv.Handler directly.
	TLS *TLSMaterial
}

// Renderer is the interface internal/mihomo.Renderer satisfies. Kept as
// an interface (rather than collapsing to *mihomo.Renderer directly) so
// API handlers stay decoupled from the rendering package — and so a
// future second engine can slot in without touching every call site.
type Renderer interface {
	// Path returns the on-disk path the next Write produces.
	Path() string
	// Write renders a complete engine config from the given outbounds and
	// writes it to disk. Returns the rendered bytes for inspection.
	Write(outbounds []subscribe.Outbound) ([]byte, error)
	// RenderOnly renders the config and returns the bytes WITHOUT writing to
	// disk. Used by --validate to avoid touching the live production config.
	RenderOnly(outbounds []subscribe.Outbound) ([]byte, error)
	// SetSubscriptions replaces the captured subscription order in place.
	// Used by API handlers that mutate cfg and need a re-render.
	SetSubscriptions(subs []config.SubscriptionEntry)
	// SetWhitelist re-seats the renderer's snapshot of route mode + WL.
	// The renderer holds cfg by value, so the live cfg pointer's
	// mutations don't propagate automatically. Handlers that mutate the
	// whitelist must call this before triggering a re-render — otherwise
	// rendered config is stale (rule-providers / rules drop new tags).
	SetWhitelist(mode string, wl config.WhitelistConfig)
	// SetFakeIPSkip re-seats the DNS intranet skip-suffix list.
	// Synced on every PUT /api/whitelist so the renderer emits the updated
	// nameserver-policy without a separate config reload.
	SetFakeIPSkip(suffixes []string)
	// SetAdultBlock re-seats the adult-content switch and its exemption
	// list. Called on PUT /api/adult-block and on every re-render so a
	// toggle survives renders triggered from other endpoints.
	SetAdultBlock(enabled bool, allow []string)
	// AssignmentForIP returns the HRW-ordered routing members assigned to
	// one terminal IP. ([primary, secondary, ...], true) when the IP is
	// inside the configured client_subnet AND the routing pool is non-empty,
	// (nil, false) otherwise. Used by /api/pool/terminal.
	AssignmentForIP(ip string, outbounds []subscribe.Outbound) ([]string, bool)
}

type Server struct {
	deps   Deps
	srv    *http.Server
	egress *egressCache

	// refreshMu guards refreshing, the single-flight flag for
	// POST /api/subscribe/refresh. See handleRefresh for why a second
	// concurrent refresh became reachable at all.
	refreshMu  sync.Mutex
	refreshing bool

	// authState is the live bearer-token state, read on every request by
	// s.auth and swapped whole by POST /api/auth/token (auth.go).
	authState atomic.Pointer[tokenState]
	// tokenMu serializes token writes so two concurrent rotations cannot
	// each pass the "current token" check and race on the file.
	tokenMu sync.Mutex
}

func NewServer(deps Deps) *Server {
	mux := http.NewServeMux()
	s := &Server{deps: deps, egress: newEgressCache()}
	st := loadTokenState(deps.Cfg.API)
	s.authState.Store(st)
	switch {
	case st.broken != "":
		slog.Error("api: token file unusable — every authenticated route will answer 503", "err", st.broken)
	case !st.configured():
		slog.Warn("api: no token configured — API is unauthenticated; set one from the UI over an SSH tunnel")
	default:
		slog.Info("api: token loaded", "source", st.source, "fingerprint", st.fingerprint())
	}
	mux.HandleFunc("GET /healthz", s.handleHealth)

	// Token status / rotation. POST is deliberately not behind s.auth:
	// it enforces its own rules (see handleTokenPost).
	mux.HandleFunc("GET /api/auth/token", s.auth(s.handleTokenGet))
	mux.HandleFunc("POST /api/auth/token", s.handleTokenPost)
	mux.HandleFunc("GET /api/status", s.auth(s.handleStatus))
	mux.HandleFunc("GET /api/nodes", s.auth(s.handleNodes))
	mux.HandleFunc("POST /api/subscribe/refresh", s.auth(s.handleRefresh))
	mux.HandleFunc("GET /api/subscribe/refresh-interval", s.auth(s.handleRefreshIntervalGet))
	mux.HandleFunc("PUT /api/subscribe/refresh-interval", s.auth(s.handleRefreshIntervalPut))

	mux.HandleFunc("GET /api/proxies/active", s.auth(s.handleProxiesActive))
	mux.HandleFunc("POST /api/proxies/select", s.auth(s.handleProxiesSelect))

	mux.HandleFunc("GET /api/whitelist", s.auth(s.handleWhitelistGet))
	mux.HandleFunc("PUT /api/whitelist", s.auth(s.handleWhitelistPut))
	mux.HandleFunc("GET /api/whitelist/resolved", s.auth(s.handleWhitelistResolved))

	mux.HandleFunc("GET /api/rule-sets", s.auth(s.handleRuleSetsGet))

	mux.HandleFunc("GET /api/adult-block", s.auth(s.handleAdultBlockGet))
	mux.HandleFunc("PUT /api/adult-block", s.auth(s.handleAdultBlockPut))

	mux.HandleFunc("GET /api/subscriptions", s.auth(s.handleSubscriptionsGet))
	mux.HandleFunc("POST /api/subscriptions", s.auth(s.handleSubscriptionsPost))
	mux.HandleFunc("PUT /api/subscriptions/{name}", s.auth(s.handleSubscriptionsPut))
	mux.HandleFunc("DELETE /api/subscriptions/{name}", s.auth(s.handleSubscriptionsDelete))


	// Node health scoring — mihomo only, shows per-node RTT stats +
	// passive throughput + qualified/in-pool state.
	mux.HandleFunc("GET /api/nodes/health", s.auth(s.handleNodesHealth))

	// Manual-mode pool surfaces removed: /api/pool/state and
	// /api/pool/clear-emergency assumed pool_mode=manual semantics. With
	// auto mode the canonical entry points are /api/status.pool_sizing
	// (current K), /api/nodes/health (current pool by in_pool:true), and
	// /api/pool/transitions (audit log).
	mux.HandleFunc("GET /api/pool/terminal", s.auth(s.handlePoolTerminal))
	mux.HandleFunc("GET /api/pool/transitions", s.auth(s.handlePoolTransitions))
	mux.HandleFunc("POST /api/pool/rollback", s.auth(s.handlePoolRollback))

	// Notification subsystem — Lark webhook configuration + local log
	// inspection + ad-hoc test send.
	mux.HandleFunc("GET /api/notifications/status", s.auth(s.handleNotificationsStatus))
	mux.HandleFunc("POST /api/notifications/lark", s.auth(s.handleNotificationsLark))
	mux.HandleFunc("DELETE /api/notifications/lark", s.auth(s.handleNotificationsLarkDelete))
	mux.HandleFunc("POST /api/notifications/test", s.auth(s.handleNotificationsTest))
	mux.HandleFunc("GET /api/notifications/recent", s.auth(s.handleNotificationsRecent))

	// Web UI at /ui/ — static assets only; all data flows through the
	// authenticated /api/* routes above. See ui.go for why these are not
	// wrapped in s.auth.
	s.registerUI(mux)

	s.srv = &http.Server{
		Addr:              deps.Cfg.API.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          log.New(httpErrorLog{}, "", 0),
	}
	if deps.TLS != nil {
		s.srv.TLSConfig = tlsServerConfig(deps.TLS)
	}
	return s
}

// ListenAndServe binds api.listen and serves HTTPS until ctx is done.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve serves HTTPS on ln until ctx is done. There is no cleartext mode:
// without a cert it refuses to start rather than fall back to HTTP. A
// plain-HTTP request to the port gets Go's built-in 400 "Client sent an
// HTTP request to an HTTPS server", which tells the caller what changed.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if s.srv.TLSConfig == nil {
		ln.Close()
		return errors.New("api: no TLS certificate configured — refusing to serve the API over plain HTTP")
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shutdownCtx)
	}()
	// Cert and key come from TLSConfig.Certificates; the file arguments
	// stay empty.
	if err := s.srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// handleHealth reports whether the TPROXY data path actually works.
//
// It used to be `writeJSON(w, 200, {"ok": true})` — a hardcoded constant
// that asserted nothing. On 2026-08-12 proxy traffic was dead for 1h43m
// (the fwmark policy rule had been deleted by a systemd-networkd restart)
// and this endpoint returned 200 the entire time, as did engine_ok, which
// only pings mihomo's clash API and traverses no part of the data path.
// An endpoint that always says 200 is worse than no endpoint: it looks
// like coverage.
//
// 503 when any assertion failed, so an external uptime monitor pointed
// here measures something real. Unauthenticated by design (it is the one
// route outside s.auth) — it exposes check names and states, not secrets.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if s.deps.Asserter == nil {
		// No TPROXY data path declared. Report liveness only, and be
		// explicit that nothing was asserted.
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"scope":  "process-liveness-only",
			"detail": "no data-path asserter configured (client_subnet empty or tproxy_port 0)",
		})
		return
	}
	snap := s.deps.Asserter.Snapshot()
	if snap.At.IsZero() {
		// First assertion round has not completed yet. Do not claim health
		// we have not measured; 503 is the honest answer for the first
		// few seconds after start.
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":     false,
			"detail": "first data-path assertion round has not completed yet",
		})
		return
	}
	code := http.StatusOK
	if !snap.Healthy {
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{
		"ok":       snap.Healthy,
		"asserted": snap.At,
		"checks":   snap.Checks,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	results, last := s.deps.Subscribe.Snapshot()
	count := 0
	for _, r := range results {
		count += len(r.Outbounds)
	}
	engineOK := s.deps.Controller.Health(r.Context()) == nil
	resp := map[string]any{
		"last_refresh":  last,
		"node_count":    count,
		"subscriptions": len(results),
		"engine_ok":     engineOK,
	}
	// Expose NodeScorer pool summary when active (engine=mihomo).
	if s.deps.NodeScorer != nil {
		snap := s.deps.NodeScorer.GetSnapshot()
		// Admission/eligibility readout — two honest, distinct numbers:
		//   pool_size     = nodes actually carrying traffic (InPool).
		//   pool_eligible = nodes passing the LIVENESS gate only
		//                   (Tier1Count = len(qualifiedNodes)). It does NOT
		//                   subtract the admission quality gate, which is
		//                   applied separately in computeEligibleSetLocked.
		//
		// So pool_eligible >= pool_size routinely, and NOT because of K: on 92
		// 2026-09-09 it read 12 vs 7 with the 5 extra nodes all refused on
		// fail_rate. An earlier version of this comment claimed the two are
		// "normally equal under eligibility mode" and that the gap comes from
		// legacy K-capping — both wrong, and it cost a diagnosis: the gap is
		// the admission gate, and it is normal. Read pool_eligible as "alive
		// and reachable", not "would be admitted"; the refusals themselves are
		// in the log ("admission refused on quality").
		// (The former "pool_qualified" field is dropped: its name said
		// "qualified" but it counted InPool, conflating the two and
		// misleading the operator about how many nodes actually pass the
		// gate.)
		resp["pool_size"] = snap.Qualified
		resp["pool_eligible"] = snap.PoolSizing.Tier1Count
		resp["pool_total"] = snap.Total
		resp["pool_last_update"] = snap.LastPoolUpdate
		// sizing_mode tells the consumer how to read pool_sizing below:
		//   "legacy"      — k_target is a real K-gating TARGET (pool is
		//                   capped/filled to it); k_current may differ during
		//                   hysteresis.
		//   "eligibility" — there is NO target; k_target is set equal to the
		//                   eligible pool size purely for display, so
		//                   k_target == k_current always. supply_limited then
		//                   means "eligible count fell to the min_pool floor".
		resp["sizing_mode"] = s.deps.Cfg.NodeQualify.SizingMode
		// pool_sizing: K-gating diagnostics. Interpret per sizing_mode above.
		resp["pool_sizing"] = snap.PoolSizing
		// 24h pool churn metric — answers "is the system thrashing?"
		// without scrolling /api/pool/transitions.
		resp["pool_stability_24h"] = s.deps.NodeScorer.GetStability()
	}
	// Static capacity ceiling from the last offline stress test (see
	// scripts/stress.sh + cfg.capacity). Only surfaced when configured —
	// absent block = nobody has stress-tested this deployment yet.
	if c := s.deps.Cfg.Capacity; c.SustainedMaxUsers > 0 || c.DegradedMaxUsers > 0 {
		resp["capacity"] = map[string]any{
			"sustained_max_users": c.SustainedMaxUsers,
			"degraded_max_users":  c.DegradedMaxUsers,
			"measured_at":         c.MeasuredAt,
			"measured_with":       c.MeasuredWith,
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleNodes(w http.ResponseWriter, _ *http.Request) {
	results, _ := s.deps.Subscribe.Snapshot()
	type nodeView struct {
		Tag    string `json:"tag"`
		Type   string `json:"type"`
		Server string `json:"server"`
		Source string `json:"source"`
	}
	view := []nodeView{}
	for _, r := range results {
		for _, o := range r.Outbounds {
			srv, _ := o["server"].(string)
			view = append(view, nodeView{
				Tag:    o.Tag(),
				Type:   o.Type(),
				Server: srv,
				Source: r.Name,
			})
		}
	}
	writeJSON(w, http.StatusOK, view)
}

// handleRefresh triggers the full subscribe -> render -> reload flow.
//
// CONTEXT: deliberately NOT r.Context(). A refresh has side effects that
// must complete once started — it writes config.yaml and reloads the data
// plane. Binding it to the request means a client disconnect leaves the
// new config on disk while the reload is cancelled, and the systemctl
// fallback inside Controller.Reload is handed the same dead context, so it
// fails instantly too. The engine then keeps serving the OLD config with
// no operator-visible signal. That is exactly what happened on 2026-09-24:
// two refresh rounds died mid-flight, 3 of 6 subscriptions came back
// "context canceled" (213 nodes -> 106), and leap-mihomo showed
// NRestarts=0 / 23 days uptime — the advertised fallback had never once
// run.
//
// No extra timeout is layered on: the flow is already bounded by
// len(subscriptions) x 2 fetches x subscribe.http_timeout, each fetch
// carrying its own deadline. A fixed cap here would be dead code today
// (~6min natural bound vs any round number above it) and would start
// truncating legitimate refreshes as soon as the subscription list grew
// past it — reintroducing the very bug this fixes.
//
// SINGLE-FLIGHT: a consequence of the fix above, not a pre-existing need.
// Before it, a second refresh could not overlap the first — round one
// always died with the disconnect that prompted the retry, and the UI
// button disables itself on click. Now round one survives a disconnect,
// so "reload the page, click again" genuinely runs two refreshes at once,
// and Renderer.Write stages every render through the same fixed `.tmp`
// sibling with no lock. Concurrent writers would corrupt each other's
// config. 409 rather than queueing: a duplicate refresh buys nothing and
// costs another data-plane reload.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	s.refreshMu.Lock()
	if s.refreshing {
		s.refreshMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "refresh already in progress",
		})
		return
	}
	s.refreshing = true
	s.refreshMu.Unlock()
	defer func() {
		s.refreshMu.Lock()
		s.refreshing = false
		s.refreshMu.Unlock()
	}()

	if err := RunRefresh(context.WithoutCancel(r.Context()), s.deps.Subscribe, s.deps.Renderer, s.deps.Controller, s.deps.Notifier); err != nil {
		// Log before responding: the client that triggered this may well be
		// gone (that is the failure mode this handler was fixed for), and
		// writeJSON to a dead connection is the only place this error used
		// to go. grep slog.Error internal/api/ was empty before this line.
		slog.Error("refresh failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RunRefresh is the full subscribe → render → reload flow, exposed so main()
// can also trigger it on startup or on a timer.
//
// Failures inside Refresh (per-subscription fetch / parse errors, transient
// airport RSTs, UA mismatches, even all-subs-zero outcomes) are warn-only.
// Reasons:
//   - Mutation handlers (POST/PUT/DELETE /api/subscriptions) call RunRefresh
//     AFTER the on-disk yaml has already been persisted. Reporting 5xx because
//     the post-mutate refresh hit transient errors makes the API caller think
//     the operation failed when it actually succeeded — observed during DELETE
//     on 2026-06-07 when removing the last bad subscription left the remaining
//     ones in a momentary RST window and we returned 500.
//   - Empty `all` outbounds is a valid steady state: the mihomo renderer's
//     empty-pool fallback emits a DIRECT-only config that loads cleanly.
//     Operators recovering from "all subs broken" want the data plane to
//     stay alive, not refuse to render.
//
// Hard errors (returned to caller) are reserved for problems caused by THIS
// refresh that the caller can act on: render failure, mihomo reload failure.
func RunRefresh(ctx context.Context, mgr *subscribe.Manager, r Renderer, c *dataplane.Controller, n *notify.Notifier) error {
	results, err := mgr.Refresh(ctx)
	if err != nil {
		slog.Warn("subscribe refresh had errors", "err", err)
	}
	emitSubscriptionHealth(mgr.LastHealth(), n)
	all := mgr.AllOutbounds()
	if len(results) == 0 {
		slog.Warn("subscribe: no subscription produced nodes — rendering DIRECT-only fallback",
			"results", len(results), "outbounds", len(all))
	}
	if _, err := r.Write(all); err != nil {
		return fmt.Errorf("render: %w", err)
	}
	slog.Info("subscribe refreshed", "subscriptions", len(results), "nodes", len(all))
	if err := c.Reload(ctx, r.Path()); err != nil {
		return fmt.Errorf("reload: %w", err)
	}
	return nil
}

// emitSubscriptionHealth turns per-subscription Refresh outcomes into one
// operator event per unhealthy subscription, and a log line for every
// subscription regardless of outcome.
//
// Why per-subscription rather than the pre-existing all-subs-zero check:
// RunRefresh used to warn only when len(results)==0, i.e. when EVERY
// subscription produced nothing. One subscription 403ing out of five was
// invisible at the alerting layer — the entire signal was a single generic
// "subscribe refresh had errors" line carrying only the first error. That is
// how Hutao sat at 0 nodes for 17.5h on 2026-09-08.
//
// Severity is info, not urgent: a subscription failing does not by itself
// break the data plane (the pool keeps serving whatever else qualified), and
// urgent bypasses dedup + rate limiting, which would page on every round of
// a multi-hour outage. The scorer's own supply-collapse events stay the
// urgent channel.
func emitSubscriptionHealth(health []subscribe.SubscriptionHealth, n *notify.Notifier) {
	for _, h := range health {
		if h.Outcome == "ok" {
			slog.Info("subscribe: subscription ok", "name", h.Name, "nodes", h.NodeCount)
			continue
		}
		slog.Warn("subscribe: subscription unhealthy",
			"name", h.Name, "outcome", h.Outcome, "stale_nodes", h.StaleNodes, "err", h.Err)
		if n == nil {
			continue
		}
		effect := "该订阅的节点已从渲染出的 mihomo config 中消失（失败的订阅不进结果集）。"
		if h.StaleNodes > 0 {
			effect = fmt.Sprintf("本轮沿用该订阅上次成功拉取的 %d 个节点，节点列表可能已过期。", h.StaleNodes)
		}
		n.Emit(notify.Event{
			Severity: notify.SeverityInfo,
			Type:     "subscription_unhealthy",
			Node:     h.Name,
			Subject:  fmt.Sprintf("订阅 %s 异常：%s", h.Name, h.Outcome),
			Body: fmt.Sprintf(
				"订阅 %s 本轮刷新未成功。\noutcome: %s\nerr: %s\n\n%s"+
					"refresh_interval 为 0 时不会自动重试，"+
					"需要 POST /api/subscribe/refresh 或修正 gateway.yaml。",
				h.Name, h.Outcome, h.Err, effect),
			Metadata: map[string]any{
				"subscription": h.Name,
				"outcome":      h.Outcome,
				"err":          h.Err,
				"node_count":   h.NodeCount,
				"stale_nodes":  h.StaleNodes,
			},
		})
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
