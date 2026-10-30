package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
)

func tlsPaths(t *testing.T) config.APITLSConfig {
	t.Helper()
	d := t.TempDir()
	return config.APITLSConfig{CertFile: filepath.Join(d, "api-cert.pem"), KeyFile: filepath.Join(d, "api-key.pem")}
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func TestEnsureCert_FirstStart(t *testing.T) {
	c := tlsPaths(t)
	m, err := EnsureCert(c)
	if err != nil {
		t.Fatal(err)
	}
	if !m.NewKey || !m.Issued {
		t.Fatalf("first start must create key and cert: %+v", m)
	}
	if mode(t, c.KeyFile) != 0o600 {
		t.Fatalf("key mode %o", mode(t, c.KeyFile))
	}
	if mode(t, c.CertFile) != 0o644 {
		t.Fatalf("cert mode %o", mode(t, c.CertFile))
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(c.KeyFile), "*.tmp")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}

	leaf := m.Cert.Leaf
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		t.Fatalf("want ECDSA P-256, got %T", leaf.PublicKey)
	}
	if v := leaf.NotAfter.Sub(leaf.NotBefore); v > 826*24*time.Hour {
		t.Fatalf("validity %v exceeds Apple's 825-day limit", v)
	}
	if leaf.IsCA {
		t.Fatal("leaf must not be a CA")
	}
	if len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Fatalf("EKU %v", leaf.ExtKeyUsage)
	}
	hasLoopback := false
	for _, ip := range leaf.IPAddresses {
		if ip.Equal(net.IPv4(127, 0, 0, 1)) {
			hasLoopback = true
		}
	}
	if !hasLoopback || !contains(leaf.DNSNames, "localhost") {
		t.Fatalf("SANs must cover the SSH-tunnel names: ips=%v dns=%v", leaf.IPAddresses, leaf.DNSNames)
	}
	if !strings.HasPrefix(m.Pin, "sha256//") || strings.Count(m.Fingerprint, ":") != 31 {
		t.Fatalf("pin %q fingerprint %q", m.Pin, m.Fingerprint)
	}
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// Restart: same key, same cert, nothing rewritten.
func TestEnsureCert_ReuseOnRestart(t *testing.T) {
	c := tlsPaths(t)
	first, err := EnsureCert(c)
	if err != nil {
		t.Fatal(err)
	}
	keyBefore, _ := os.ReadFile(c.KeyFile)
	certBefore, _ := os.ReadFile(c.CertFile)

	again, err := EnsureCert(c)
	if err != nil {
		t.Fatal(err)
	}
	if again.NewKey || again.Issued {
		t.Fatalf("restart must not regenerate: %+v", again)
	}
	if again.Pin != first.Pin || again.Fingerprint != first.Fingerprint {
		t.Fatal("restart changed pin or cert")
	}
	keyAfter, _ := os.ReadFile(c.KeyFile)
	certAfter, _ := os.ReadFile(c.CertFile)
	if !bytes.Equal(keyBefore, keyAfter) || !bytes.Equal(certBefore, certAfter) {
		t.Fatal("restart rewrote key or cert")
	}
}

// Every cert reissue reason keeps the key, so the pin scripts hold survives.
func TestEnsureCert_ReissueKeepsPin(t *testing.T) {
	cases := map[string]func(t *testing.T, c config.APITLSConfig){
		"cert deleted": func(t *testing.T, c config.APITLSConfig) {
			os.Remove(c.CertFile)
		},
		"cert garbage": func(t *testing.T, c config.APITLSConfig) {
			os.WriteFile(c.CertFile, []byte("not a cert"), 0o644)
		},
		"cert for another key": func(t *testing.T, c config.APITLSConfig) {
			other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			der, _ := issueCert(other)
			os.WriteFile(c.CertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
		},
		"cert near expiry": func(t *testing.T, c config.APITLSConfig) {
			key, _ := loadKey(c.KeyFile)
			tmpl := &x509.Certificate{
				SerialNumber: bigOne(), NotBefore: time.Now().Add(-800 * 24 * time.Hour),
				NotAfter: time.Now().Add(10 * 24 * time.Hour),
			}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(c.CertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			c := tlsPaths(t)
			first, err := EnsureCert(c)
			if err != nil {
				t.Fatal(err)
			}
			damage(t, c)
			m, err := EnsureCert(c)
			if err != nil {
				t.Fatal(err)
			}
			if !m.Issued || m.NewKey {
				t.Fatalf("want reissue with the old key: %+v", m)
			}
			if m.Pin != first.Pin {
				t.Fatal("reissue changed the pin")
			}
			if time.Until(m.Cert.Leaf.NotAfter) < 800*24*time.Hour {
				t.Fatal("reissued cert is not fresh")
			}
		})
	}
}

// A damaged key is never replaced: that would silently change the pin.
func TestEnsureCert_CorruptKeyIsFatal(t *testing.T) {
	c := tlsPaths(t)
	if _, err := EnsureCert(c); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.KeyFile, []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(c.KeyFile)
	if _, err := EnsureCert(c); err == nil || !strings.Contains(err.Error(), "changes the pin") {
		t.Fatalf("want fatal error naming the pin consequence, got %v", err)
	}
	after, _ := os.ReadFile(c.KeyFile)
	if !bytes.Equal(before, after) {
		t.Fatal("corrupt key was overwritten")
	}
}

// An operator-supplied SEC1 key (openssl ecparam -genkey) is accepted.
func TestEnsureCert_AcceptsSEC1Key(t *testing.T) {
	c := tlsPaths(t)
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalECPrivateKey(k)
	os.WriteFile(c.KeyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
	m, err := EnsureCert(c)
	if err != nil {
		t.Fatal(err)
	}
	if m.NewKey {
		t.Fatal("must use the supplied key")
	}
	spki, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	sum := sha256.Sum256(spki)
	if want := "sha256//" + base64.StdEncoding.EncodeToString(sum[:]); m.Pin != want {
		t.Fatalf("pin %s, want %s", m.Pin, want)
	}
}

// The pin format must match what openssl/curl compute, not just what Go
// computes. The fixture cert and its pin were produced by openssl alone:
//
//	openssl x509 -in pin-fixture-cert.pem -pubkey -noout \
//	  | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary \
//	  | openssl enc -base64
//
// scripts/test_leaptls.py checks the Python helper against the same pair.
func TestReadPin_MatchesOpenSSL(t *testing.T) {
	want, err := os.ReadFile("testdata/pin-fixture-cert.pin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadPin("testdata/pin-fixture-cert.pem")
	if err != nil {
		t.Fatal(err)
	}
	if got != strings.TrimSpace(string(want)) {
		t.Fatalf("pin %s, openssl says %s", got, want)
	}
}

func TestReadPin_NoCert(t *testing.T) {
	if _, err := ReadPin(filepath.Join(t.TempDir(), "absent.pem")); err == nil {
		t.Fatal("want error for a missing cert")
	}
}

func TestServe_RefusesWithoutTLS(t *testing.T) {
	s := NewServer(Deps{Cfg: &config.Config{}})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Serve(context.Background(), ln); err == nil || !strings.Contains(err.Error(), "plain HTTP") {
		t.Fatalf("want refusal, got %v", err)
	}
}

// End to end over a real socket: a client pinning the right key gets in,
// a client pinning another key is cut off in the handshake, and plain
// HTTP gets Go's explicit 400.
func TestServe_HTTPSOnlyAndPinned(t *testing.T) {
	m, err := EnsureCert(tlsPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(Deps{Cfg: &config.Config{}, TLS: m})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })
	addr := ln.Addr().String()

	pinned := func(pin string) *http.Client {
		return &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
			// Like curl -k --pinnedpubkey: no chain check, the pin is the check.
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				got, err := SPKIPin(cs.PeerCertificates[0])
				if err != nil || got != pin {
					return io.ErrUnexpectedEOF
				}
				return nil
			},
		}}}
	}

	resp, err := pinned(m.Pin).Get("https://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("pinned client: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("healthz over TLS: %d", resp.StatusCode)
	}
	if resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
		t.Fatal("negotiated below TLS 1.2")
	}

	if _, err := pinned("sha256//AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=").Get("https://" + addr + "/healthz"); err == nil {
		t.Fatal("client pinning another key got through")
	}

	plain, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("plain http: %v", err)
	}
	body, _ := io.ReadAll(plain.Body)
	plain.Body.Close()
	if plain.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "HTTPS") {
		t.Fatalf("plain http: want Go's 400 naming HTTPS, got %d %q", plain.StatusCode, body)
	}
}

func bigOne() *big.Int { return big.NewInt(1) }
