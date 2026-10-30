// tls.go — the management API is HTTPS-only, on a self-signed cert the
// node generates for itself.
//
// Why self-signed: nodes have intranet IPs and no DNS name, so no public CA
// will issue for them, and there is no internal CA to lean on. Trust is
// therefore established out of band: every script pins the key's SPKI
// hash (curl --pinnedpubkey), which the operator reads over SSH — the one
// channel that is already authenticated. A browser shows its usual
// self-signed warning once; the operator checks the cert's SHA-256
// fingerprint (logged at startup) before accepting it.
//
// The private key is generated once and kept; only the cert is reissued.
// That is what makes the pin stable: renewal, a new IP SAN, or deleting
// the cert file all leave the pin every script holds intact.
package api

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"strings"
	"time"

	"github.com/leap-gateway/leap-gateway/internal/config"
)

const (
	// certValidity is 825 days, not longer: macOS and iOS refuse to trust a
	// TLS server cert valid for more than 825 days even after the user
	// accepts it, and the operator's laptop is a Mac.
	certValidity = 825 * 24 * time.Hour
	// certRenewBefore: reissue (same key) when less than this remains.
	certRenewBefore = 30 * 24 * time.Hour
)

// TLSMaterial is what EnsureCert hands to the server and the logs.
type TLSMaterial struct {
	Cert tls.Certificate
	// Pin is "sha256//<base64>" of the SubjectPublicKeyInfo — exactly the
	// string curl --pinnedpubkey takes.
	Pin string
	// Fingerprint is the cert's SHA-256 as colon-separated hex, the form
	// browsers show in their certificate viewer.
	Fingerprint string
	// Issued is true when this call wrote a new cert (key may be old).
	Issued bool
	// NewKey is true when this call also generated the key, i.e. the pin
	// changed and every client's pin must be refreshed.
	NewKey bool
}

// EnsureCert loads the API key + cert, creating or repairing them as
// needed:
//
//   - key missing        → generate ECDSA P-256 (0600), issue a cert.
//   - key unreadable or
//     unparsable          → error. Never silently replace the key: that
//     changes the pin, and every pinned client would then fail closed
//     with no hint why.
//   - cert missing, unparsable, for another key, or within
//     certRenewBefore of expiry → reissue with the existing key.
func EnsureCert(c config.APITLSConfig) (*TLSMaterial, error) {
	if c.CertFile == "" || c.KeyFile == "" {
		return nil, errors.New("api.tls: cert_file and key_file must be set")
	}
	m := &TLSMaterial{}

	key, err := loadKey(c.KeyFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		k, gerr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if gerr != nil {
			return nil, fmt.Errorf("api.tls: generate key: %w", gerr)
		}
		der, merr := x509.MarshalPKCS8PrivateKey(k)
		if merr != nil {
			return nil, fmt.Errorf("api.tls: marshal key: %w", merr)
		}
		pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if werr := config.WriteFileAtomic(c.KeyFile, pemKey, 0o600); werr != nil {
			return nil, fmt.Errorf("api.tls: write %s: %w", c.KeyFile, werr)
		}
		key, m.NewKey = k, true
	case err != nil:
		return nil, fmt.Errorf("api.tls: %s: %w — fix it, or delete key AND cert to generate a new key (this changes the pin every client holds)", c.KeyFile, err)
	}

	certDER, reason := loadMatchingCert(c.CertFile, key.Public())
	if reason != "" {
		if !m.NewKey {
			slog.Warn("api.tls: reissuing certificate with the existing key (pin unchanged)", "reason", reason)
		}
		certDER, err = issueCert(key)
		if err != nil {
			return nil, err
		}
		pemCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
		if err := config.WriteFileAtomic(c.CertFile, pemCert, 0o644); err != nil {
			return nil, fmt.Errorf("api.tls: write %s: %w", c.CertFile, err)
		}
		m.Issued = true
	}

	leaf, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("api.tls: parse issued cert: %w", err)
	}
	m.Cert = tls.Certificate{Certificate: [][]byte{certDER}, PrivateKey: key, Leaf: leaf}
	if m.Pin, err = SPKIPin(leaf); err != nil {
		return nil, err
	}
	m.Fingerprint = certFingerprint(certDER)
	return m, nil
}

// ReadPin returns the SPKI pin of the cert at path without touching the
// key. Used by `leap-gateway --print-tls-pin`, which deploy scripts call
// over SSH: the cert is public, so this needs no access to the key.
func ReadPin(certFile string) (string, error) {
	b, err := os.ReadFile(certFile)
	if err != nil {
		return "", err
	}
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return "", fmt.Errorf("%s: no PEM certificate", certFile)
	}
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return "", err
	}
	return SPKIPin(leaf)
}

// SPKIPin formats a cert's public-key pin the way curl --pinnedpubkey
// expects: "sha256//" + base64(sha256(DER SubjectPublicKeyInfo)).
func SPKIPin(leaf *x509.Certificate) (string, error) {
	spki, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil {
		return "", fmt.Errorf("api.tls: marshal public key: %w", err)
	}
	sum := sha256.Sum256(spki)
	return "sha256//" + base64.StdEncoding.EncodeToString(sum[:]), nil
}

func certFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	var b strings.Builder
	for i := 0; i < len(h); i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(h[i : i+2])
	}
	return b.String()
}

// loadKey reads a PEM private key (PKCS#8, or SEC1 "EC PRIVATE KEY" as
// `openssl ecparam -genkey` writes) that can sign TLS handshakes.
func loadKey(path string) (crypto.Signer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, nil
		}
		return nil, fmt.Errorf("unsupported key type %T", k)
	}
	if k, err := x509.ParseECPrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	return nil, errors.New("not a PKCS#8 or EC private key")
}

// loadMatchingCert returns the cert's DER, or a non-empty reason it must
// be reissued.
func loadMatchingCert(path string, pub crypto.PublicKey) ([]byte, string) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "cert file missing"
	}
	if err != nil {
		return nil, "read cert: " + err.Error()
	}
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, "cert file has no PEM certificate"
	}
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return nil, "parse cert: " + err.Error()
	}
	want, err1 := x509.MarshalPKIXPublicKey(pub)
	got, err2 := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err1 != nil || err2 != nil || !bytes.Equal(want, got) {
		return nil, "cert does not match key"
	}
	if time.Until(leaf.NotAfter) < certRenewBefore {
		return nil, "cert expires " + leaf.NotAfter.UTC().Format(time.RFC3339)
	}
	return blk.Bytes, ""
}

func issueCert(key crypto.Signer) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("api.tls: serial: %w", err)
	}
	host, _ := os.Hostname()
	ips, dns := certSANs(host)
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "leap-gateway@" + host, Organization: []string{"leap-gateway"}},
		// Back-date an hour: a client whose clock runs slightly behind
		// would otherwise see a not-yet-valid cert right after issuance.
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           ips,
		DNSNames:              dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, fmt.Errorf("api.tls: create cert: %w", err)
	}
	return der, nil
}

// certSANs lists loopback plus every global-unicast address on the host,
// and localhost plus the hostname. Pinned clients ignore SANs; these are
// for the browser, so the name the operator types matches the cert. The
// list is fixed at issuance: an IP added later only costs a browser
// name-mismatch warning, while reissuing on every change would cost a
// fresh "accept this cert" each time.
func certSANs(host string) ([]net.IP, []string) {
	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
				ips = append(ips, n.IP)
			}
		}
	}
	dns := []string{"localhost"}
	if host != "" && host != "localhost" {
		dns = append(dns, host)
	}
	return ips, dns
}

// tlsServerConfig is the server side of the API's TLS: the one cert, TLS
// 1.2 minimum, Go's default (modern) suites.
func tlsServerConfig(m *TLSMaterial) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{m.Cert},
	}
}

// httpErrorLog routes net/http's internal error log through slog. TLS
// handshake failures go to Debug: every browser that has not accepted the
// self-signed cert yet, and every port scanner, produces one, and at Warn
// they would bury real errors.
type httpErrorLog struct{}

func (httpErrorLog) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "TLS handshake error") {
		slog.Debug("api: " + msg)
	} else {
		slog.Warn("api: http server", "msg", msg)
	}
	return len(p), nil
}
