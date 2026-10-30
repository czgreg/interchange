package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestResolveSecret_InlineWins(t *testing.T) {
	c := ClashAPIConfig{SecretInline: "inline", SecretFile: filepath.Join(t.TempDir(), "never-created")}
	if err := c.ResolveSecret(); err != nil {
		t.Fatal(err)
	}
	if c.Secret != "inline" {
		t.Fatalf("want inline secret, got %q", c.Secret)
	}
	if _, err := os.Stat(c.SecretFile); !os.IsNotExist(err) {
		t.Fatalf("inline secret must not touch secret_file, stat err=%v", err)
	}
}

func TestResolveSecret_GeneratesOnceThenReuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "clash-secret") // parent dir absent
	c := ClashAPIConfig{SecretFile: path}
	if err := c.ResolveSecret(); err != nil {
		t.Fatal(err)
	}
	first := c.Secret
	if len(first) != 43 {
		t.Fatalf("want 43-char base64url secret, got %d: %q", len(first), first)
	}
	if strings.ContainsAny(first, "+/=") {
		t.Fatalf("secret is not base64url: %q", first)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := st.Mode().Perm(); mode != 0o600 {
		t.Fatalf("want 0600, got %o", mode)
	}
	if left, _ := filepath.Glob(path + ".*.tmp"); len(left) != 0 {
		t.Fatalf("temp file left behind: %v", left)
	}

	// Second start: same file, same secret — a regenerated secret would
	// invalidate the config.yaml mihomo is already running.
	c2 := ClashAPIConfig{SecretFile: path}
	if err := c2.ResolveSecret(); err != nil {
		t.Fatal(err)
	}
	if c2.Secret != first {
		t.Fatalf("second ResolveSecret changed the secret: %q → %q", first, c2.Secret)
	}
}

func TestResolveSecret_TrimsTrailingNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	if err := os.WriteFile(path, []byte("  hand-written\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := ClashAPIConfig{SecretFile: path}
	if err := c.ResolveSecret(); err != nil {
		t.Fatal(err)
	}
	if c.Secret != "hand-written" {
		t.Fatalf("got %q", c.Secret)
	}
}

func TestResolveSecret_EmptyFileIsAnError(t *testing.T) {
	// An empty file would silently mean "no secret" — the exact state this
	// feature exists to end. Refuse to start instead.
	path := filepath.Join(t.TempDir(), "s")
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := ClashAPIConfig{SecretFile: path}
	if err := c.ResolveSecret(); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("want empty-file error, got %v", err)
	}
}

func TestResolveSecret_NoFileConfiguredIsAnError(t *testing.T) {
	c := ClashAPIConfig{}
	if err := c.ResolveSecret(); err == nil {
		t.Fatal("want error when both secret and secret_file are empty")
	}
}

// The resolved secret must never round-trip into gateway.yaml:
// configstore.Mutate marshals the whole Config on every API edit.
func TestResolvedSecretIsNotMarshalled(t *testing.T) {
	c := ClashAPIConfig{SecretFile: filepath.Join(t.TempDir(), "s")}
	if err := c.ResolveSecret(); err != nil {
		t.Fatal(err)
	}
	out, err := yaml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), c.Secret) {
		t.Fatalf("resolved secret leaked into yaml:\n%s", out)
	}
	if !strings.Contains(string(out), "secret_file:") {
		t.Fatalf("secret_file path should round-trip:\n%s", out)
	}
	if strings.Contains(string(out), "secret: ") {
		t.Fatalf("empty inline secret should be omitted:\n%s", out)
	}
}

// Legacy yaml with `secret: x` still loads into the inline field, and the
// secret_file default is filled in beside it.
func TestLegacyInlineSecretLoads(t *testing.T) {
	var c DataPlaneConfig
	if err := yaml.Unmarshal([]byte("clash_api:\n  secret: legacy\n"), &c); err != nil {
		t.Fatal(err)
	}
	c.ApplyDefaults()
	if c.ClashAPI.SecretInline != "legacy" {
		t.Fatalf("inline not loaded: %#v", c.ClashAPI)
	}
	if c.ClashAPI.SecretFile != "/var/lib/leap/clash-secret" {
		t.Fatalf("default secret_file missing: %q", c.ClashAPI.SecretFile)
	}
}
