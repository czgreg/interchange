package nodescorer

import (
	"testing"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
)

func buildProxyEntry(alive bool, probeURL string, delays []int) map[string]interface{} {
	// One entry per 30s health-check tick, like a node probed by us-pool
	// alone. Entries sharing a timestamp would collapse into one round.
	base := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	history := make([]interface{}, len(delays))
	for i, d := range delays {
		history[i] = map[string]interface{}{
			"time":  base.Add(time.Duration(i) * 30 * time.Second).Format(time.RFC3339Nano),
			"delay": float64(d),
		}
	}
	return map[string]interface{}{
		"alive": alive,
		"extra": map[string]interface{}{
			probeURL: map[string]interface{}{
				"alive":   alive,
				"history": history,
			},
		},
	}
}

func defaultCfg() config.NodeQualifyConfig {
	return config.NodeQualifyConfig{
		MaxRTTP50Ms:    500,
		MaxRTTP95Ms:    800,
		MaxJitterMs:    300,
		MaxFailRate:    0.25,
		MinProbes:      2,
		EvictStrikes:   2,
		ReadmitStrikes: 1,
	}
}

func newTestScorer(cfg config.NodeQualifyConfig) *Scorer {
	return &Scorer{
		probeURL:           "http://test",
		cfg:                cfg,
		probeResults:       map[string]map[string]ProbeResult{},
		probeLast:          map[string]map[string]time.Time{},
		rollbackQuarantine: map[string]time.Time{},
		poolSet:            map[string]bool{},
	}
}

// TestComputePoolMembers verifies probe-gated named-pool membership: only
// us-pool nodes that pass ALL of a pool's required probes are members; a
// node missing any required probe result (or failing it) is excluded.
func TestComputePoolMembers(t *testing.T) {
	s := newTestScorer(defaultCfg())
	s.pools = []config.PoolConfig{{
		Name:            "openai-pool",
		RequiresPassing: []string{"chatgpt.com", "claude.ai"},
		RuleSets:        []string{"geosite-openai"},
	}}
	// nodeA passes both → member. nodeB fails chatgpt (cf challenge) →
	// excluded. nodeC has no claude.ai result yet → excluded.
	// nodePassesProbes reads probeOKHistory (sliding window), not the
	// raw .OK on the latest result — populate both since storeProbeResult
	// keeps them in lockstep at runtime.
	s.probeResults = map[string]map[string]ProbeResult{
		"nodeA": {
			"chatgpt.com": {OK: true},
			"claude.ai":   {OK: true},
		},
		"nodeB": {
			"chatgpt.com": {OK: false, CFMitigated: true},
			"claude.ai":   {OK: true},
		},
		"nodeC": {
			"chatgpt.com": {OK: true},
		},
	}
	s.probeOKHistory = map[string]map[string][]bool{
		"nodeA": {
			"chatgpt.com": {true},
			"claude.ai":   {true},
		},
		"nodeB": {
			"chatgpt.com": {false},
			"claude.ai":   {true},
		},
		"nodeC": {
			"chatgpt.com": {true},
		},
	}
	usPool := map[string]bool{"nodeA": true, "nodeB": true, "nodeC": true}

	got := s.computePoolMembers(usPool)
	members := got["openai-pool"]
	if len(members) != 1 || members[0] != "nodeA" {
		t.Errorf("openai-pool members = %v, want [nodeA]", members)
	}
}

// TestComputePoolMembers_NoGating: a pool with empty RequiresPassing is not
// included in the explicit member map (renderer falls back to full us-pool).
func TestComputePoolMembers_NoGating(t *testing.T) {
	s := newTestScorer(defaultCfg())
	s.pools = []config.PoolConfig{{Name: "plain-pool", RuleSets: []string{"geosite-x"}}}
	got := s.computePoolMembers(map[string]bool{"nodeA": true})
	if _, ok := got["plain-pool"]; ok {
		t.Error("ungated pool should not appear in poolMembers (renderer falls back to us-pool)")
	}
}

func TestPoolMembersEqual(t *testing.T) {
	a := map[string][]string{"p": {"x", "y"}}
	if !poolMembersEqual(a, map[string][]string{"p": {"y", "x"}}) {
		t.Error("order-insensitive equal should be true")
	}
	if poolMembersEqual(a, map[string][]string{"p": {"x"}}) {
		t.Error("different size should be unequal")
	}
	if poolMembersEqual(a, map[string][]string{"q": {"x", "y"}}) {
		t.Error("different key should be unequal")
	}
}

// TestPassiveStats verifies close-event classification: a connection that
// closed having moved < minHandshakeBytes counts as failed; one that moved
// real data does not. FailRate = failed/closed.
func TestPassiveStats(t *testing.T) {
	s := newTestScorer(defaultCfg())
	s.activeConns = map[string]int{"nodeA": 3}
	now := time.Now()
	s.closeEvents = map[string][]closeEvent{
		"nodeA": {
			{at: now, failed: true},  // RST before handshake
			{at: now, failed: true},  // ditto
			{at: now, failed: false}, // real transfer
			{at: now, failed: false},
		},
	}
	ps := s.passiveStatsLocked("nodeA")
	if ps == nil {
		t.Fatal("expected stats for nodeA")
	}
	if ps.ActiveConns != 3 || ps.ClosedWindow != 4 || ps.FailedWindow != 2 {
		t.Errorf("got active=%d closed=%d failed=%d, want 3/4/2",
			ps.ActiveConns, ps.ClosedWindow, ps.FailedWindow)
	}
	if ps.FailRate != 0.5 {
		t.Errorf("fail_rate = %v, want 0.5", ps.FailRate)
	}
	// A node with nothing observed → nil (absent JSON field).
	if s.passiveStatsLocked("ghost") != nil {
		t.Error("unobserved node should yield nil passive stats")
	}
}

func TestScoreNode_AllGood(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	pData := buildProxyEntry(true, "http://test", []int{150, 155, 148, 162, 151, 153, 149, 157})
	h := s.scoreNode("ctc/US-01", pData, 0)
	if !h.Alive {
		t.Error("expected alive=true")
	}
	if !h.Qualified {
		t.Errorf("expected qualified, got reason=%q", h.Reason)
	}
	if h.RTTP50Ms <= 0 {
		t.Errorf("p50 not computed: %d", h.RTTP50Ms)
	}
	if h.RTTP95Ms < h.RTTP50Ms {
		t.Errorf("p95 < p50: %d < %d", h.RTTP95Ms, h.RTTP50Ms)
	}
}

func TestScoreNode_HighFailRateStillQualified(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	// 3 of 8 probes failed = 0.375. Under the post-Plan-A policy this no
	// longer disqualifies (mihomo's 30s health-check is the fast gate;
	// scorer only filters chronic / window-wide failure). FailRate is
	// still computed and exposed for /api/nodes/health observability.
	pData := buildProxyEntry(true, "http://test", []int{0, 150, 0, 155, 0, 148, 162, 151})
	h := s.scoreNode("ash/US-01", pData, 0)
	if !h.Qualified {
		t.Errorf("expected qualified (fail_rate is observability-only now), reason=%q", h.Reason)
	}
	if h.FailRate <= 0 {
		t.Errorf("fail_rate not computed: %f", h.FailRate)
	}
}

func TestScoreNode_RTTP95SpikeStillQualified(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	// One massive spike makes p95 > 800ms. No longer disqualifying — a
	// flapping airport node is mihomo's problem, not the scorer's.
	pData := buildProxyEntry(true, "http://test", []int{200, 210, 190, 205, 195, 215, 200, 2000})
	h := s.scoreNode("yuyun/US-01", pData, 0)
	if !h.Qualified {
		t.Errorf("expected qualified (rtt_p95 is observability-only now), reason=%q", h.Reason)
	}
	if h.RTTP95Ms <= 800 {
		t.Errorf("p95 should have been computed > 800, got %d", h.RTTP95Ms)
	}
}

func TestScoreNode_HighJitterStillQualified(t *testing.T) {
	t.Parallel()
	cfg := defaultCfg()
	cfg.MaxJitterMs = 80
	s := newTestScorer(cfg)
	// p50≈160ms but occasional 700ms → jitter > 80ms. Observability-only.
	pData := buildProxyEntry(true, "http://test", []int{155, 160, 158, 162, 155, 165, 700, 720})
	h := s.scoreNode("nideming/US-01", pData, 0)
	if !h.Qualified {
		t.Errorf("expected qualified (jitter is observability-only now), reason=%q", h.Reason)
	}
	if h.JitterMs <= 0 {
		t.Errorf("jitter not computed: %d", h.JitterMs)
	}
}

func TestScoreNode_NoRecentSuccessDisqualified(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	// Last 5 of 8 are all zero → window-wide failure → disqualified.
	// (First 3 succeeded — irrelevant since they fall outside the window.)
	pData := buildProxyEntry(true, "http://test", []int{200, 210, 190, 0, 0, 0, 0, 0})
	h := s.scoreNode("ash/US-01", pData, 0)
	if h.Qualified {
		t.Error("expected disqualified — last 5 probes all failed")
	}
	if h.Reason == "" {
		t.Error("expected non-empty reason")
	}
}

func TestScoreNode_DeadNode(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	pData := buildProxyEntry(false, "http://test", []int{})
	h := s.scoreNode("nideming/dead", pData, 0)
	if h.Qualified {
		t.Error("dead node must not qualify")
	}
	if h.Reason == "" {
		t.Error("expected non-empty reason for dead node")
	}
}

func TestScoreNode_NotEnoughProbes(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	// Only 1 probe when MinProbes=2 → benefit of doubt (don't evict new nodes)
	pData := buildProxyEntry(true, "http://test", []int{9999})
	h := s.scoreNode("new/US-01", pData, 0)
	if !h.Qualified {
		t.Error("node with insufficient probe history should get benefit of doubt")
	}
}

func TestScoreNode_ThroughputPassThrough(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	pData := buildProxyEntry(true, "http://test", []int{150, 155, 148, 162, 151, 153, 149, 157})
	h := s.scoreNode("ctc/US-01", pData, 12345.6)
	if h.ThroughputBps != 12345.6 {
		t.Errorf("throughput not preserved: %v", h.ThroughputBps)
	}
}

func TestPoolSetsEqual(t *testing.T) {
	a := map[string]bool{"x": true, "y": true}
	b := map[string]bool{"x": true, "y": true}
	c := map[string]bool{"x": true}
	if !poolSetsEqual(a, b) {
		t.Error("equal sets should be equal")
	}
	if poolSetsEqual(a, c) {
		t.Error("different sets should not be equal")
	}
}

func TestPercentile(t *testing.T) {
	vals := []int{100, 200, 300, 400, 500}
	if p50 := percentile(vals, 50); p50 != 300 {
		t.Errorf("p50 = %d, want 300", p50)
	}
	if p95 := percentile(vals, 95); p95 < 480 {
		t.Errorf("p95 = %d, want ≥480", p95)
	}
	if p0 := percentile(vals, 0); p0 != 100 {
		t.Errorf("p0 = %d, want 100", p0)
	}
	if p100 := percentile(vals, 100); p100 != 500 {
		t.Errorf("p100 = %d, want 500", p100)
	}
}

// burstEntry builds one raw mihomo history entry at base+offset.
func burstEntry(base time.Time, offset time.Duration, delay int) map[string]interface{} {
	return map[string]interface{}{
		"time":  base.Add(offset).Format(time.RFC3339Nano),
		"delay": float64(delay),
	}
}

// TestScoreNode_BurstTimeoutDoesNotEvict reproduces the 92 flap: a node in
// many groups is probed many times per tick, so the shared 10-entry history
// holds one or two bursts, and a timeout — finishing ~5s after the successes —
// is always the newest entry. Read per entry, the last 5 were all failures and
// the incumbent was disqualified. Read per round, the node answered in both.
func TestScoreNode_BurstTimeoutDoesNotEvict(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	base := time.Date(2026, 10, 19, 11, 29, 20, 0, time.UTC)
	var hist []interface{}
	// Tick 1: 5 successes.
	for i := 0; i < 5; i++ {
		hist = append(hist, burstEntry(base, time.Duration(200+i*10)*time.Millisecond, 200+i))
	}
	// Tick 2 (30s later): 1 success, then 5 timeouts completing at +5s.
	hist = append(hist, burstEntry(base, 30*time.Second+200*time.Millisecond, 205))
	for i := 0; i < 5; i++ {
		hist = append(hist, burstEntry(base, 35*time.Second+time.Duration(i)*time.Millisecond, 0))
	}
	hist = hist[len(hist)-10:] // mihomo keeps 10
	pData := map[string]interface{}{
		"alive": false, // last-write-wins: the timeout wrote last
		"extra": map[string]interface{}{
			"http://test": map[string]interface{}{"history": hist},
		},
	}
	h := s.scoreNode("Hutao/BGP_C", pData, 0)
	if !h.Qualified {
		t.Fatalf("burst with a success in every round must stay qualified, reason=%q", h.Reason)
	}
	if h.ProbeCount != 2 {
		t.Errorf("probe_count = %d, want 2 rounds", h.ProbeCount)
	}
	if h.FailRate != 0 {
		t.Errorf("fail_rate = %v, want 0 (no round without a success)", h.FailRate)
	}
}

// A node that fails every probe of every round is still disqualified.
func TestScoreNode_BurstAllFailStillDisqualified(t *testing.T) {
	t.Parallel()
	s := newTestScorer(defaultCfg())
	base := time.Date(2026, 10, 19, 11, 0, 0, 0, time.UTC)
	var hist []interface{}
	for tick := 0; tick < 3; tick++ {
		for i := 0; i < 3; i++ {
			hist = append(hist, burstEntry(base, time.Duration(tick)*30*time.Second+5*time.Second, 0))
		}
	}
	pData := map[string]interface{}{
		"alive": false,
		"extra": map[string]interface{}{"http://test": map[string]interface{}{"history": hist}},
	}
	h := s.scoreNode("dead/US", pData, 0)
	if h.Qualified {
		t.Fatal("all-fail rounds must disqualify")
	}
	if h.ProbeCount != 3 || h.FailRate != 1 {
		t.Errorf("probe_count=%d fail_rate=%v, want 3 and 1", h.ProbeCount, h.FailRate)
	}
}

func TestCollapseProbeRounds(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	at := func(sec float64, d int) historyEntry {
		return historyEntry{at: base.Add(time.Duration(sec * float64(time.Second))), delay: d}
	}
	got := collapseProbeRounds([]historyEntry{
		at(0, 300), at(0.1, 100), at(0.2, 200), at(5, 0), // round 1: median of successes
		at(30, 0), at(35, 0), // round 2: all failed
		at(60, 150),              // round 3
		{delay: 120}, {delay: 0}, // no timestamps: one round each
	})
	want := []int{200, 0, 150, 120, 0}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
