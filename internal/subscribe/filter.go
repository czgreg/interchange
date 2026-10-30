package subscribe

import (
	"log/slog"
	"net/netip"
	"strings"
)

// filterOutbounds drops nodes that should never reach the mihomo config:
//
//   - info-banner pseudo-nodes that many providers ship as fake outbounds
//     (remaining quota, expiry, homepage URL). They'd land in the urltest
//     pool and probe forever. Match by tag substring against provider
//     conventions.
//   - nodes whose server is an internal address (loopback, RFC 1918, link
//     local, ...). A provider controls every field of a node, and mihomo
//     dials the server on every health check with a provider-chosen path
//     and headers — so an internal server address is a blind SSRF against
//     the node's own LAN, timed by our own probe interval. Nothing a real
//     airport sells lives on 10/8.
func filterOutbounds(in []Outbound) []Outbound {
	out := make([]Outbound, 0, len(in))
	for _, o := range in {
		if isBannerTag(o.Tag()) {
			continue
		}
		if server, _ := o["server"].(string); isInternalServer(server) {
			slog.Warn("subscribe: node points at an internal address, dropped",
				"tag", o.Tag(), "server", server)
			continue
		}
		out = append(out, o)
	}
	return out
}

// bannerSubstrings catches Chinese subscription banner conventions. Match is
// substring + case-insensitive on ASCII; CJK characters compare literally.
var bannerSubstrings = []string{
	"剩余流量", "套餐到期", "距离下次", "过期时间", "已用流量", "总流量",
	"官网", "订阅", "网址", "重置", "续费", "购买", "充值",
	"工单", "客服", "公告", "通知", "导航", "收藏",
	"重新导入", "请尝试", "节点超时", "套餐",
	"telegram", "tg频道", "tg群",
}

func isBannerTag(tag string) bool {
	if tag == "" {
		return false
	}
	// Real proxy nodes don't embed URLs in their tag — providers do this to
	// advertise their site. Use as a structural fallback for tags that don't
	// match any keyword above.
	if strings.Contains(tag, "://") {
		return true
	}
	low := strings.ToLower(tag)
	for _, s := range bannerSubstrings {
		if strings.Contains(low, strings.ToLower(s)) {
			return true
		}
	}
	return false
}

// internalPrefixes are the IPv4 ranges netip's Is* predicates do not cover
// but that are never a legitimate proxy server either. IPv6 equivalents are
// covered by IsPrivate (fc00::/7), IsLinkLocalUnicast (fe80::/10) and
// IsLoopback (::1); mapped v4 is unmapped before the check.
var internalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // "this" network
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT / shared address space
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking; mihomo fake-ip pool
	netip.MustParsePrefix("240.0.0.0/4"),   // reserved + broadcast
}

// isInternalServer reports whether a node's server field names something on
// the gateway itself or its LAN, as opposed to a public host.
//
// Only literal addresses and the localhost name are checked. A hostname that
// merely resolves to an internal IP passes: resolving here would race DNS
// rebinding (the answer mihomo gets at dial time can differ from ours), so a
// check at parse time would only look like coverage. That residual gap is
// documented rather than papered over.
func isInternalServer(server string) bool {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(server)), ".")
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	// Clash YAML and sing-box JSON may carry a bracketed IPv6 literal.
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false // hostname — see doc comment
	}
	addr = addr.Unmap() // ::ffff:10.0.0.1 is 10.0.0.1
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range internalPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
