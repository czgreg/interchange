// Package mihomo renders a complete mihomo (clash.meta) Clash YAML config
// from leap-gateway's parsed subscription outbounds + node config + whitelist.
// It mirrors internal/singbox/renderer.go's high-level behavior but produces
// a different proxy engine's config.
//
// Key architectural difference from the sing-box renderer:
//
//	sing-box: out (selector) → urltest-primary → [first sub's nodes]
//	                        → urltest-backup  → [other subs' nodes]   (dormant)
//	                        → direct
//	          single-active. backup pool only used during primary failure.
//
//	mihomo:   out (selector) → us-pool (load-balance, consistent-hashing)
//	                        → pin    (manual selector for ops override)
//	                        → DIRECT
//	          us-pool MEMBER LIST = ALL enabled subs' nodes filtered by
//	          NodePattern. consistent-hashing: same destination → same node
//	          (sticky), different destinations → spread across nodes. All
//	          nodes are simultaneously active under different flows.
//
// Config schema mappings (sing-box → mihomo):
//
//	dns.servers / dns.rules     → dns: { nameserver, fallback, ... } block
//	inbounds[type=tun]          → tun: { enable, device, stack, ... } block
//	inbounds[type=http loopback]→ mixed-port + ports: { http: ... }
//	outbounds                   → proxies: + proxy-groups:
//	route.rule_set              → rule-providers: + rules: with RULE-SET,...
//	experimental.clash_api      → external-controller + secret
package mihomo

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/leap-gateway/leap-gateway/internal/config"
	"github.com/leap-gateway/leap-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
)

// Loopback-only HTTP proxy ports (kept stable across sing-box and mihomo
// renderers so leap-gateway control-plane code that targets these ports
// doesn't change). Note: in mihomo we use a single mixed-port + a
// per-pool selector approach instead of three separate HTTP inbounds, so
// only the primary one is preserved as the "leap-internal" proxy port.
const (
	// LeapInternalProxyPort: the loopback HTTP proxy that rulesets.Manager
	// uses to fetch .srs blobs through the airport. Equivalent to sing-box
	// renderer's LeapInternalProxyPort (11080).
	LeapInternalProxyPort = 11080
)

// Renderer turns parsed subscription outbounds + node config into a complete
// mihomo Clash YAML config. The public API mirrors internal/singbox.Renderer
// so the control plane can swap engines via a single config switch.
type Renderer struct {
	cfg  config.DataPlaneConfig // reused: schema is engine-agnostic
	node config.NodeConfig
	subs []config.SubscriptionEntry
	// qualifiedOverride, when non-nil, limits us-pool members to the given
	// set of node tags (used by nodescorer during hot-reload). nil = use all
	// NodePattern-matched nodes (normal rendering path).
	qualifiedOverride []string
	// routingMembers, when non-nil, limits the per-terminal HRW assignment
	// pool to this subset of qualifiedOverride. Decouples "what mihomo
	// probes" (qualifiedOverride — full us-pool, so probe history keeps
	// flowing for ranking) from "what carries production traffic" (this
	// field — top-K best). nil = per-terminal slices use the full us-pool
	// (legacy / Plan A behavior).
	//
	// Guarded by stateMu when read by AssignmentForIP (the API endpoint
	// can race with scorer hot-reloads). Render paths use a clone so
	// they're naturally isolated from concurrent reads — but they MUST
	// also update the receiver via storeRoutingMembers so subsequent
	// AssignmentForIP calls see the post-render pool.
	routingMembers []string
	// pools are the named select/load-balance groups rendered alongside
	// us-pool (e.g. openai-pool). Their rule_sets route to them instead of
	// the default `out` selector.
	pools []config.PoolConfig
	// poolMembers maps pool name → member node tags, set by nodescorer at
	// hot-reload time (members = us-pool-qualified ∩ passing the pool's
	// required probes). nil/absent for a pool name → that pool falls back
	// to the full us-pool member set (so it works before the first probe
	// round completes).
	poolMembers map[string][]string
	// probeListener toggles emission of the leap-probe HTTP listener +
	// probe-out selector group used by nodescorer's per-node site probes.
	probeListener bool
	// perTerminal, when true, pins each client terminal's whitelisted
	// traffic to one egress node via SRC-IP-CIDR slices under a `perterm`
	// sub-rule. Requires data_plane.tproxy_port (TPROXY preserves real srcIP).
	perTerminal bool

	// stateMu guards routingMembers + qualifiedOverride + cfg.Route + subs
	// against the race between AssignmentForIP / Set* (called by API
	// handlers) and RenderWithPools (called by scorer hot-reload). Render
	// paths still clone-and-mutate, but they also publish the new pool
	// back to the receiver under this lock so subsequent reads see fresh
	// state.
	//
	// Pointer (not value) so `clone := *r` doesn't copy the mutex —
	// vet correctly flags struct-copying-with-Mutex. The clone shares
	// the same mutex, which is fine because the clone is stack-local
	// inside the render call and never sees concurrent access; it just
	// uses the mutex via the publish step at the end.
	stateMu *sync.RWMutex
}

// WithLoadBalance sets the load-balance behavior. perTerminal=true emits
// the per-terminal SRC-IP-CIDR pinning (see config.LoadBalanceConfig).
func (r *Renderer) WithLoadBalance(perTerminal bool) *Renderer {
	r.perTerminal = perTerminal
	return r
}

// WithRoutingMembers seeds the per-terminal HRW routing set at construction
// time. Used by main.go when PoolMode=manual so that the FIRST render after
// startup (e.g. an early subscription refresh that races the scorer's 10s
// warmup) already restricts traffic to the operator-pinned PoolMembers,
// rather than falling back to the full us-pool set. The scorer's hotReload
// path overwrites this on subsequent reloads.
func (r *Renderer) WithRoutingMembers(members []string) *Renderer {
	r.routingMembers = append([]string(nil), members...)
	return r
}

// NewRenderer constructs a Renderer with the given engine-agnostic config.
// Node + subscriptions are attached later via WithNode / WithSubscriptions.
func NewRenderer(cfg config.DataPlaneConfig) *Renderer {
	return &Renderer{
		cfg:     cfg,
		stateMu: &sync.RWMutex{},
	}
}

// WithNode attaches the FeiLian forwarding-node info (CIDR, tun0 gw, egress
// iface). Required for production rendering — without it we omit the TUN
// inbound and the rendered config is only useful for static validation.
func (r *Renderer) WithNode(n config.NodeConfig) *Renderer {
	r.node = n
	return r
}

// WithSubscriptions captures the configured subscription order so render
// decisions that depend on it (e.g. fallback-priority subs) can use it.
func (r *Renderer) WithSubscriptions(subs []config.SubscriptionEntry) *Renderer {
	r.subs = append([]config.SubscriptionEntry(nil), subs...)
	return r
}

// WithPools attaches the named-pool config (openai-pool etc.). Enables the
// probe listener automatically when any pool declares requires_passing —
// the probes those pools gate on need a way to run.
func (r *Renderer) WithPools(pools []config.PoolConfig) *Renderer {
	r.pools = append([]config.PoolConfig(nil), pools...)
	for _, p := range pools {
		if len(p.RequiresPassing) > 0 {
			r.probeListener = true
			break
		}
	}
	return r
}

// SetSubscriptions replaces the subscription order in place. Used by API
// handlers that mutate the config and need a re-render with the new state.
// Guarded by stateMu so a concurrent render reading r.subs sees a coherent
// snapshot.
func (r *Renderer) SetSubscriptions(subs []config.SubscriptionEntry) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.subs = append([]config.SubscriptionEntry(nil), subs...)
}

// SetWhitelist re-seats the renderer's route mode + whitelist snapshot.
// Guarded by stateMu — same race concern as SetSubscriptions.
func (r *Renderer) SetWhitelist(mode string, wl config.WhitelistConfig) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.cfg.Route.Mode = mode
	r.cfg.Route.Whitelist = wl
}

// SetFakeIPSkip re-seats the DNS skip-suffix list. Called by the API
// layer after PUT /api/whitelist so the updated nameserver-policy is
// emitted in the next Write without needing a full config reload. Under
// redir-host these suffixes only steer intranet domains to CN DoH (they
// no longer carve out a fake-ip-filter, since nothing is hijacked); the
// field name is kept for API/config back-compat.
func (r *Renderer) SetFakeIPSkip(suffixes []string) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.cfg.DNS.FakeIPSkipSuffixes = append([]string(nil), suffixes...)
}

// SetAdultBlock re-seats the adult-content switch and its exemption list.
// Called by PUT /api/adult-block after the config is persisted; without it
// the renderer keeps the value it captured at construction and the toggle
// would need a process restart.
func (r *Renderer) SetAdultBlock(enabled bool, allow []string) {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	r.cfg.Route.AdultBlock = enabled
	r.cfg.Route.AdultBlockAllow = append(config.StringList(nil), allow...)
}

// RenderWithPools is the nodescorer hot-reload entry that also assigns
// named-pool memberships. usPool is the full us-pool member set (probed
// by mihomo's url-test for ranking); routingMembers ⊆ usPool is the
// subset that actually carries traffic via per-terminal HRW (top-K). When
// routingMembers is nil/empty the per-terminal slicing falls back to
// usPool (legacy behavior — every member of us-pool is also a routing
// target). poolMembers maps each named pool → its members (us-pool ∩
// passing the pool's probes); a pool absent from poolMembers falls back
// to the full us-pool.
//
// After a successful render, publishes the new (qualifiedOverride,
// routingMembers, poolMembers) back to the receiver via stateMu so
// AssignmentForIP returns the fresh pool. Without this, /api/pool/
// terminal lags hot-reloads — observed 2026-06-09 with stale cyberguard
// primary returned for terminals after pool moved to ctc-02.
func (r *Renderer) RenderWithPools(outbounds []subscribe.Outbound, usPool, routingMembers []string, poolMembers map[string][]string) ([]byte, error) {
	clone := *r
	clone.qualifiedOverride = usPool
	clone.routingMembers = routingMembers
	clone.poolMembers = poolMembers
	out, err := clone.Write(outbounds)
	if err != nil {
		return nil, err
	}
	r.stateMu.Lock()
	r.qualifiedOverride = append([]string(nil), usPool...)
	r.routingMembers = append([]string(nil), routingMembers...)
	r.poolMembers = poolMembers
	r.stateMu.Unlock()
	return out, nil
}

// Path returns the on-disk path the rendered config should be written to.
// For mihomo this is typically /etc/leap/mihomo/config.yaml.
func (r *Renderer) Path() string { return r.cfg.ConfigPath }

// RenderOnly renders the config and returns the bytes WITHOUT writing to disk.
// Safe to call when you need the rendered YAML for inspection or temp-path
// validation without touching the production config.
func (r *Renderer) RenderOnly(outbounds []subscribe.Outbound) ([]byte, error) {
	doc := r.build(outbounds)
	return yaml.Marshal(doc)
}

// Write renders a complete mihomo Clash YAML config and writes it atomically
// to r.cfg.ConfigPath. Returns the rendered bytes for inspection.
//
// Atomic rename through a temp sibling so a render mid-flight never leaves
// mihomo with a half-written config.
//
// The temp name is unique per call, not a fixed "<path>.tmp". Write runs
// concurrently: the nodescorer hot-reload goroutine (RenderWithPools) plus
// every API handler that re-renders. With one shared staging file, writer A
// could rename B's truncated-and-still-being-written bytes into place.
// Measured with 50 concurrent writers x 20 runs: most writers failed with
// rename ENOENT (another writer had already moved the shared file away), the
// published config was a failed writer's render in 16/20 runs, and TORN — no
// complete render at all — in 3/20. A torn config.yaml fails mihomo's reload
// and its ExecStartPre `-t` check. A private temp file per call means every
// rename publishes a complete render. It does not order writers — the last
// rename still wins.
func (r *Renderer) Write(outbounds []subscribe.Outbound) ([]byte, error) {
	out, err := r.RenderOnly(outbounds)
	if err != nil {
		return nil, fmt.Errorf("mihomo render: %w", err)
	}
	dir := filepath.Dir(r.cfg.ConfigPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("mihomo render: mkdir: %w", err)
	}
	f, err := os.CreateTemp(dir, filepath.Base(r.cfg.ConfigPath)+".*.tmp")
	if err != nil {
		return nil, fmt.Errorf("mihomo render: create tmp: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(out)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	// CreateTemp opens 0600 and that is the mode we want: the rendered file
	// carries the controller secret and every node password. mihomo runs as
	// root and reads it fine. Rename preserves the temp file's mode, so no
	// chmod is needed — but an existing 0644 config.yaml from an older build
	// is replaced by this rename, which is how the mode tightens on upgrade.
	if werr != nil {
		os.Remove(tmp)
		return nil, fmt.Errorf("mihomo render: write tmp: %w", werr)
	}
	if err := os.Rename(tmp, r.cfg.ConfigPath); err != nil {
		os.Remove(tmp)
		return nil, fmt.Errorf("mihomo render: rename: %w", err)
	}
	return out, nil
}

// build is the orchestrator. Each section maps to a top-level Clash YAML key.
// Order matters for human readability of the generated file, not for parser
// behavior — yaml.v3 preserves the map insertion order via yaml.Node when we
// marshal a yaml.Node directly. Plain map[string]any does not preserve order;
// for stable output we'd need yaml.Node, but mihomo accepts any order.
func (r *Renderer) build(outbounds []subscribe.Outbound) map[string]any {
	doc := map[string]any{
		"mode":                "rule",
		"log-level":           defaultIfEmpty(r.cfg.LogLevel, "info"),
		"ipv6":                false,
		"unified-delay":       true,
		"geodata-mode":        false,
		"geo-auto-update":     false,
		"external-controller": r.cfg.ClashAPI.ExternalController,
		"mixed-port":          LeapInternalProxyPort,
	}
	if r.cfg.ClashAPI.Secret != "" {
		doc["secret"] = r.cfg.ClashAPI.Secret
	}

	doc["dns"] = r.buildDNS()
	doc["tun"] = r.buildTUN()
	doc["sniffer"] = r.buildSniffer()
	// TPROXY port: when set, mihomo accepts transparent-proxy connections that
	// the kernel routes via iptables TPROXY + fwmark. This preserves the
	// real client sourceIP (10.8.x.x) unlike TUN mode, enabling per-terminal
	// source-IP-based routing. TUN is kept for DNS hijacking (any:53).
	if r.cfg.TProxyPort > 0 {
		doc["tproxy-port"] = r.cfg.TProxyPort
	}
	doc["proxies"] = r.buildProxies(outbounds)
	doc["proxy-groups"] = r.buildProxyGroups(outbounds)
	doc["rule-providers"] = r.buildRuleProviders()
	rules, subRules := r.buildRules(outbounds)
	doc["rules"] = rules
	if len(subRules) > 0 {
		doc["sub-rules"] = subRules
	}
	// Probe listener: a loopback HTTP inbound pinned (via `proxy:`) to the
	// probe-out selector. nodescorer flips probe-out to each node, then
	// GETs site URLs through this port to read real status + headers
	// (cf-mitigated detection). Only emitted when a pool gates on probes.
	if r.probeListener {
		doc["listeners"] = r.buildListeners()
	}
	// Persist mihomo's cache (DNS answers, fakeip pool if ever re-enabled)
	// across hot-reloads and restarts. store-fake-ip is false under
	// redir-host — there are no fakeip mappings to persist; the DNS
	// answer cache still survives, so warm domains keep their real IPs
	// through a nodescorer hot-reload without a fresh DoH round-trip.
	doc["experimental"] = map[string]any{
		"cache-file": map[string]any{
			"enable":        true,
			"path":          "./cache.db",
			"store-fake-ip": false,
		},
	}

	return doc
}

func defaultIfEmpty(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
