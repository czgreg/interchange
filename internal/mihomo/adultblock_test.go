package mihomo

import (
	"strings"
	"testing"

	"github.com/leap-gateway/leap-gateway/internal/config"
	"gopkg.in/yaml.v3"
)

// renderAdultBlock writes a config with adult blocking enabled and returns
// the decoded rules + rule-providers for assertions.
func renderAdultBlock(t *testing.T, r *Renderer) ([]string, map[string]any) {
	t.Helper()
	body, err := r.Write(sampleOutbounds())
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("invalid yaml: %v\n%s", err, body)
	}
	raw, _ := doc["rules"].([]any)
	rules := make([]string, 0, len(raw))
	for _, e := range raw {
		if s, ok := e.(string); ok {
			rules = append(rules, s)
		}
	}
	rp, _ := doc["rule-providers"].(map[string]any)
	return rules, rp
}

func indexOf(rules []string, exact string) int {
	for i, r := range rules {
		if r == exact {
			return i
		}
	}
	return -1
}

// The two REJECT lines must sit ahead of geosite-cn DIRECT: a CN-hosted
// adult domain would otherwise hit the CN-direct rule first and be
// forwarded instead of rejected. Exemptions must precede the REJECTs.
func TestRenderer_AdultBlockOverseas(t *testing.T) {
	r := newTestRenderer(t)
	r.cfg.URLTest.NodePattern = `美国|🇺🇸|\bUS`
	r.cfg.Route.AdultBlock = true
	r.cfg.Route.AdultBlockAllow = config.StringList{
		"Example-Health.org", "+.example.net", "*.example.io", "", "bad entry",
	}

	rules, rp := renderAdultBlock(t, r)

	geositeCN := indexOf(rules, "RULE-SET,geosite-cn,DIRECT")
	if geositeCN < 0 {
		t.Fatal("missing geosite-cn DIRECT rule")
	}
	allow := indexOf(rules, "DOMAIN-SUFFIX,example-health.org,out")
	if allow < 0 {
		t.Fatalf("missing normalized allow rule; rules=%v", rules)
	}
	for _, want := range []string{
		"DOMAIN-SUFFIX,example.net,out",
		"DOMAIN-SUFFIX,example.io,out",
	} {
		if indexOf(rules, want) < 0 {
			t.Errorf("missing allow rule %q; rules=%v", want, rules)
		}
	}
	for _, tag := range []string{"category-porn", "nsfw"} {
		rej := indexOf(rules, "RULE-SET,"+tag+",REJECT")
		if rej < 0 {
			t.Fatalf("missing REJECT rule for %s; rules=%v", tag, rules)
		}
		if rej > geositeCN {
			t.Errorf("%s REJECT (index %d) must precede geosite-cn DIRECT (index %d)", tag, rej, geositeCN)
		}
		if rej < allow {
			t.Errorf("%s REJECT (index %d) must follow the exemption rules (first at %d)", tag, rej, allow)
		}
	}
	if strings.Contains(strings.Join(rules, "\n"), "bad entry") {
		t.Error("malformed allow entry must be dropped")
	}

	for _, want := range []struct{ tag, format, suffix string }{
		{"category-porn", "mrs", ".mrs"},
		{"nsfw", "text", ".txt"},
	} {
		p, ok := rp[want.tag].(map[string]any)
		if !ok {
			t.Fatalf("missing rule-provider %q", want.tag)
		}
		if p["format"] != want.format {
			t.Errorf("%s format = %v, want %s", want.tag, p["format"], want.format)
		}
		if path, _ := p["path"].(string); !strings.HasSuffix(path, want.suffix) {
			t.Errorf("%s path = %q, want suffix %s", want.tag, path, want.suffix)
		}
	}
	if last := rules[len(rules)-1]; last != "MATCH,out" {
		t.Errorf("last rule = %q, want MATCH,out", last)
	}
}

// Off must emit exactly what the renderer emitted before the feature
// existed — no providers, no rules.
func TestRenderer_AdultBlockOffEmitsNothing(t *testing.T) {
	r := newTestRenderer(t)
	r.cfg.URLTest.NodePattern = `美国|🇺🇸|\bUS`

	rules, rp := renderAdultBlock(t, r)

	if len(rp) != 2 {
		t.Errorf("rule-providers count = %d, want 2 with adult blocking off", len(rp))
	}
	for _, rl := range rules {
		if strings.Contains(rl, "category-porn") || strings.Contains(rl, "nsfw") {
			t.Errorf("unexpected adult rule while off: %q", rl)
		}
	}
}

// In whitelist mode the MATCH fallthrough is DIRECT, so an exempt domain
// must also go DIRECT — routing it to the pool would break the exemption
// by hurling it at the airport the operator deliberately excluded.
func TestRenderer_AdultBlockAllowWhitelistTarget(t *testing.T) {
	r := newTestRenderer(t)
	r.cfg.URLTest.NodePattern = `美国|🇺🇸|\bUS`
	r.cfg.Route.Mode = "whitelist"
	r.cfg.Route.AdultBlock = true
	r.cfg.Route.AdultBlockAllow = config.StringList{"example-health.org"}

	rules, _ := renderAdultBlock(t, r)

	if indexOf(rules, "DOMAIN-SUFFIX,example-health.org,DIRECT") < 0 {
		t.Errorf("whitelist-mode exemption must target DIRECT; rules=%v", rules)
	}
	if indexOf(rules, "MATCH,DIRECT") != len(rules)-1 {
		t.Errorf("whitelist mode must still end with MATCH,DIRECT; rules=%v", rules)
	}
}

// per-terminal mode pins one terminal to one egress. An exemption routed
// straight to `out` would spread that terminal's traffic across egresses —
// the exact pattern per-terminal exists to avoid — so it must dispatch
// through the perterm sub-rule like every other domain match.
func TestRenderer_AdultBlockAllowPerTerminal(t *testing.T) {
	r := newTestRenderer(t)
	r.cfg.URLTest.NodePattern = `美国|🇺🇸|\bUS`
	r.cfg.Route.AdultBlock = true
	r.cfg.Route.AdultBlockAllow = config.StringList{"example-health.org"}
	r = r.WithLoadBalance(true)

	rules, _ := renderAdultBlock(t, r)

	if indexOf(rules, "SUB-RULE,(DOMAIN-SUFFIX,example-health.org),perterm") < 0 {
		t.Errorf("per-term exemption must dispatch via perterm; rules=%v", rules)
	}
	// REJECT is terminal-independent — exactly one copy, ahead of CN direct.
	if n := strings.Count(strings.Join(rules, "\n"), "RULE-SET,category-porn,REJECT"); n != 1 {
		t.Errorf("category-porn REJECT appears %d times, want 1", n)
	}
}

// The API flips the switch through SetAdultBlock after persisting config;
// the renderer captured cfg by value, so without the reseat a toggle would
// need a process restart.
func TestRenderer_SetAdultBlockReseat(t *testing.T) {
	r := newTestRenderer(t)
	r.cfg.URLTest.NodePattern = `美国|🇺🇸|\bUS`

	r.SetAdultBlock(true, []string{"+.example-health.org"})
	rules, _ := renderAdultBlock(t, r)
	if indexOf(rules, "RULE-SET,nsfw,REJECT") < 0 {
		t.Error("SetAdultBlock(true) did not take effect")
	}
	if indexOf(rules, "DOMAIN-SUFFIX,example-health.org,out") < 0 {
		t.Error("SetAdultBlock allow list not normalized/applied")
	}

	r.SetAdultBlock(false, nil)
	rules, _ = renderAdultBlock(t, r)
	for _, rl := range rules {
		if strings.Contains(rl, "nsfw") {
			t.Errorf("SetAdultBlock(false) left rule behind: %q", rl)
		}
	}
}
