package amt

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strconv"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newCA(t *testing.T, name string) *testCA {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert, key, pool}
}

func (ca *testCA) leaf(t *testing.T, dns string) tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: dns}, DNSNames: []string{dns},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func serveTLS(t *testing.T, cert tls.Certificate) int {
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { c.(*tls.Conn).Handshake(); c.Close() }()
		}
	}()
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(p)
	return port
}

func TestDialerVerifies(t *testing.T) {
	ours := newCA(t, "AMT CA")
	other := newCA(t, "Other CA")
	port := serveTLS(t, ours.leaf(t, "host-a-amt"))

	cases := []struct {
		name   string
		roots  *x509.CertPool
		server string
		ok     bool
	}{
		{"trusted CA, right name", ours.pool, "host-a-amt", true},
		{"trusted CA, wrong name", ours.pool, "host-b-amt", false},
		{"untrusted CA", other.pool, "host-a-amt", false},
		{"no roots configured (system pool)", nil, "host-a-amt", false},
	}
	for _, c := range cases {
		d := &Dialer{Address: "127.0.0.1", ServerName: c.server, Roots: c.roots, Timeout: 5 * time.Second}
		conn, err := d.Dial(context.Background(), port)
		if conn != nil {
			conn.Close()
		}
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestLegacySuites(t *testing.T) {
	d := &Dialer{Legacy: true}
	cfg := d.TLSConfig()
	found := false
	for _, s := range cfg.CipherSuites {
		if s == tls.TLS_RSA_WITH_AES_128_GCM_SHA256 {
			found = true
		}
	}
	if !found || cfg.InsecureSkipVerify {
		t.Fatalf("legacy config: rsa-kex=%v insecure=%v", found, cfg.InsecureSkipVerify)
	}
	if (&Dialer{}).TLSConfig().CipherSuites != nil {
		t.Fatal("modern hosts must use Go's default suites")
	}
}
