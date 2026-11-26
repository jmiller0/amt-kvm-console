// Package amt talks to Intel AMT: verified TLS, WS-Man power control and the
// KVM redirection session.
package amt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"strconv"
	"time"
)

const (
	PortWSMan       = 16993
	PortRedirection = 16995
)

// Dialer opens TLS connections to one AMT host and verifies its certificate
// against our CA under the configured name. It never skips verification.
type Dialer struct {
	Address    string
	ServerName string
	Roots      *x509.CertPool
	// Legacy adds RSA key-exchange suites, which ME 11 firmware needs.
	Legacy  bool
	Timeout time.Duration
}

// legacySuites are the RSA key-exchange suites ME 11 negotiates
// (TLS_RSA_WITH_AES_128_GCM_SHA256 was seen in practice).
var legacySuites = []uint16{
	tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_RSA_WITH_AES_128_CBC_SHA,
	tls.TLS_RSA_WITH_AES_256_CBC_SHA,
}

// TLSConfig returns the client configuration used for every AMT connection.
func (d *Dialer) TLSConfig() *tls.Config {
	c := &tls.Config{
		RootCAs:    d.Roots,
		ServerName: d.ServerName,
		MinVersion: tls.VersionTLS12,
	}
	if d.Legacy {
		for _, s := range tls.CipherSuites() {
			c.CipherSuites = append(c.CipherSuites, s.ID)
		}
		c.CipherSuites = append(c.CipherSuites, legacySuites...)
		// ME 11 lacks RFC 5746; amt-tools needed legacy renegotiation for it.
		c.Renegotiation = tls.RenegotiateFreelyAsClient
	}
	return c
}

// Dial connects to port on the host and completes a verified TLS handshake.
func (d *Dialer) Dial(ctx context.Context, port int) (*tls.Conn, error) {
	timeout := d.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addr := net.JoinHostPort(d.Address, strconv.Itoa(port))
	nd := &net.Dialer{KeepAlive: 30 * time.Second}
	raw, err := nd.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %w", addr, err)
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	conn := tls.Client(raw, d.TLSConfig())
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("TLS to %s (%s): %w", addr, d.ServerName, err)
	}
	return conn, nil
}

// DialContext adapts Dial for http.Transport.DialTLSContext; the port comes from addr.
func (d *Dialer) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		return nil, err
	}
	return d.Dial(ctx, port)
}

func tlsSuiteName(id uint16) string { return tls.CipherSuiteName(id) }
