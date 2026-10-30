package mihomo

import (
	"strings"
	"testing"
)

func TestWrite_EmitsResolvedSecret(t *testing.T) {
	r := newTestRenderer(t)
	r.cfg.ClashAPI.Secret = "resolved-from-file"
	body, err := r.Write(sampleOutbounds())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "secret: resolved-from-file") {
		t.Fatalf("rendered config lacks the controller secret:\n%s", body)
	}
}
