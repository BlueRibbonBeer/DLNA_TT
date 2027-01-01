package intercom

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const certValidity = 10 * 365 * 24 * time.Hour

// EnsureSelfSignedCert loads the cached self-signed certificate, or generates a
// new one when missing, expired soon, or when it does not cover all given IPs.
// It returns the certificate and whether a new one was generated.
func EnsureSelfSignedCert(certPath, keyPath string, ips []string) (tls.Certificate, bool, error) {
	wantIPs := normalizeIPs(ips)
	if cert, ok := loadCertIfUsable(certPath, keyPath, wantIPs); ok {
		return cert, false, nil
	}
	cert, err := generateSelfSignedCert(certPath, keyPath, wantIPs)
	if err != nil {
		return tls.Certificate{}, false, err
	}
	return cert, true, nil
}

func normalizeIPs(ips []string) []net.IP {
	seen := map[string]bool{}
	var out []net.IP
	add := func(s string) {
		parsed := net.ParseIP(strings.TrimSpace(s))
		if parsed == nil {
			return
		}
		key := parsed.String()
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, parsed)
	}
	add("127.0.0.1")
	add("::1")
	for _, s := range ips {
		add(s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

func loadCertIfUsable(certPath, keyPath string, wantIPs []net.IP) (tls.Certificate, bool) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, false
	}
	if cert.Leaf == nil {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return tls.Certificate{}, false
		}
		cert.Leaf = leaf
	}
	leaf := cert.Leaf
	if time.Now().Add(30 * 24 * time.Hour).After(leaf.NotAfter) {
		return tls.Certificate{}, false
	}
	have := map[string]bool{}
	for _, ip := range leaf.IPAddresses {
		have[ip.String()] = true
	}
	for _, ip := range wantIPs {
		if !have[ip.String()] {
			return tls.Certificate{}, false
		}
	}
	hasLocalhost := false
	for _, name := range leaf.DNSNames {
		if strings.EqualFold(name, "localhost") {
			hasLocalhost = true
			break
		}
	}
	if !hasLocalhost {
		return tls.Certificate{}, false
	}
	return cert, true
}

func generateSelfSignedCert(certPath, keyPath string, ips []net.IP) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("生成证书密钥失败: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("生成证书序列号失败: %w", err)
	}
	hostname, _ := os.Hostname()
	dnsNames := []string{"localhost"}
	if hostname != "" && !strings.EqualFold(hostname, "localhost") {
		dnsNames = append(dnsNames, hostname)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "DLNA_TT 喊话"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(certValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("生成自签名证书失败: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("编码证书私钥失败: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.MkdirAll(filepath.Dir(certPath), 0o755); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return tls.Certificate{}, fmt.Errorf("写入证书文件失败: %w", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, fmt.Errorf("写入证书私钥失败: %w", err)
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert.Leaf = leaf
	return cert, nil
}

// CertIPsFromCert returns the IP SANs of a certificate (used for diagnostics/tests).
func CertIPsFromCert(cert *x509.Certificate) []string {
	if cert == nil {
		return nil
	}
	out := make([]string, 0, len(cert.IPAddresses))
	for _, ip := range cert.IPAddresses {
		out = append(out, ip.String())
	}
	return out
}

// ErrNoCertificate is returned by helpers when no certificate is available.
var ErrNoCertificate = errors.New("no certificate available")
