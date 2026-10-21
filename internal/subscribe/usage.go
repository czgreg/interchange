package subscribe

import (
	"strconv"
	"strings"
	"time"
)

// Usage is a provider's own report of a subscription's plan, taken from the
// de-facto `subscription-userinfo` response header that Clash-family
// clients display:
//
//	subscription-userinfo: upload=123; download=456; total=789; expire=1763942400
//
// Byte counts are cumulative for the current billing period. It exists so an
// operator sees "quota nearly gone / plan expires Friday" before the nodes
// die: on 2026-10-18 all nine 沃迪 nodes dropped out of the pool at once
// because the plan's quota was used up, and the only place that showed it
// was this header, which nothing read.
type Usage struct {
	Upload   int64
	Download int64
	// Total is the period quota in bytes. 0 means the provider did not
	// report one (unmetered, or time-billed plans).
	Total int64
	// Expire is the plan expiry. Zero means none was reported.
	Expire time.Time
	// FetchedAt is when this report was read. It is kept across failed
	// refreshes, so the report may be older than the last refresh.
	FetchedAt time.Time
}

// parseUserinfo parses a subscription-userinfo header value. It returns nil
// when the header is empty or carries none of the known keys. Unknown keys
// and malformed values are skipped rather than failing the whole header:
// providers disagree on spacing, and a few send floats ("1.2E10").
func parseUserinfo(v string, now time.Time) *Usage {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	u := &Usage{FetchedAt: now}
	known := false
	for _, part := range strings.Split(v, ";") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil || f < 0 {
			continue
		}
		n := int64(f)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "upload":
			u.Upload = n
		case "download":
			u.Download = n
		case "total":
			u.Total = n
		case "expire":
			if n > 0 {
				u.Expire = time.Unix(n, 0).UTC()
			}
		default:
			continue
		}
		known = true
	}
	if !known {
		return nil
	}
	return u
}
