package amt

import (
	"context"
	"crypto/x509"
	"os"
	"testing"
	"time"
)

// TestLiveTLS runs only when AMT_LIVE_ADDR is set. It checks the production
// dialer against a real AMT host: the right CA and name connect on 16993 and
// 16995, a different name or a foreign CA is refused.
//
//	AMT_LIVE_ADDR=10.0.0.5 AMT_LIVE_NAME=host-amt AMT_LIVE_WRONG_NAME=other-amt \
//	AMT_LIVE_CA=/path/ca.crt AMT_LIVE_LEGACY=1 go test -run Live ./internal/amt/
func TestLiveTLS(t *testing.T) {
	addr := os.Getenv("AMT_LIVE_ADDR")
	if addr == "" {
		t.Skip("AMT_LIVE_ADDR not set")
	}
	pem, err := os.ReadFile(os.Getenv("AMT_LIVE_CA"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	foreign := newCA(t, "Foreign CA").pool
	legacy := os.Getenv("AMT_LIVE_LEGACY") == "1"
	name, wrong := os.Getenv("AMT_LIVE_NAME"), os.Getenv("AMT_LIVE_WRONG_NAME")

	for _, port := range []int{PortWSMan, PortRedirection} {
		for _, c := range []struct {
			label string
			name  string
			roots *x509.CertPool
			ok    bool
		}{
			{"right CA and name", name, pool, true},
			{"mismatched name", wrong, pool, false},
			{"foreign CA", name, foreign, false},
		} {
			d := &Dialer{Address: addr, ServerName: c.name, Roots: c.roots, Legacy: legacy, Timeout: 15 * time.Second}
			conn, err := d.Dial(context.Background(), port)
			if conn != nil {
				st := conn.ConnectionState()
				t.Logf("port %d %s: connected, TLS %#x suite %s", port, c.label, st.Version, tlsSuiteName(st.CipherSuite))
				conn.Close()
			} else {
				t.Logf("port %d %s: refused: %v", port, c.label, err)
			}
			if (err == nil) != c.ok {
				t.Errorf("port %d %s: err=%v want ok=%v", port, c.label, err, c.ok)
			}
		}
	}
}
