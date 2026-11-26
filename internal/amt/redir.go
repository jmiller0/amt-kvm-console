package amt

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/client"
)

// AMT redirection protocol (port 16995), shared by SOL and KVM. Ported from
// amt-tools amt/client/redirection.py and kvm.py; the same exchange is in
// Intel DMT Console internal/usecase/devices/interceptor.go.
const (
	startRedirection      = 0x10
	startRedirectionReply = 0x11
	endRedirection        = 0x12
	authenticate          = 0x13
	authenticateReply     = 0x14

	authSuccess = 0x00
	authFail    = 0x01

	authMethods = 0x00
	authRFC2069 = 0x03
	authRFC2617 = 0x04

	startKVM      = 0x40
	startKVMReply = 0x41

	redirURI    = "/RedirectionService"
	redirMethod = "POST"
	redirNC     = "00000002"
	redirQOP    = "auth"
)

// ErrBusy means AMT already has a session of this type open elsewhere.
var ErrBusy = errors.New("AMT refused redirection session: session busy")

var startFailures = map[byte]string{2: "session busy", 3: "unsupported", 0xFF: "error"}

// Stream is an authenticated redirection connection. Bytes go through the
// go-wsman-messages TCP target, which is handed our already-verified TLS conn.
type Stream struct {
	t    *client.Target
	conn net.Conn
	r    *bufio.Reader
	wmu  sync.Mutex
}

type targetReader struct {
	t   *client.Target
	buf []byte
}

func (tr *targetReader) Read(p []byte) (int, error) {
	if len(tr.buf) == 0 {
		b, err := tr.t.Receive()
		if err != nil {
			return 0, err
		}
		if len(b) == 0 {
			return 0, io.EOF
		}
		tr.buf = b
	}
	n := copy(p, tr.buf)
	tr.buf = tr.buf[n:]
	return n, nil
}

// OpenKVM dials 16995, authenticates the redirection session and starts KVM.
// After it returns, the stream carries plain RFB.
func OpenKVM(ctx context.Context, d *Dialer, user, password string) (*Stream, error) {
	conn, err := d.Dial(ctx, PortRedirection)
	if err != nil {
		return nil, err
	}
	t := client.NewWsmanTCP(client.Parameters{
		Target:        d.Address,
		Username:      user,
		Password:      password,
		UseTLS:        true,
		IsRedirection: true,
		Connection:    conn,
	})
	if err := t.Connect(); err != nil { // no-op: the connection is already given
		conn.Close()
		return nil, err
	}
	s := &Stream{t: t, conn: conn, r: bufio.NewReaderSize(&targetReader{t: t}, 256*1024)}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := s.start([]byte("KVMR"), 1, user, password); err != nil {
		conn.Close()
		return nil, err
	}
	if err := s.Write([]byte{startKVM, 0, 0, 0, 0, 0, 0, 0}); err != nil {
		conn.Close()
		return nil, err
	}
	reply := make([]byte, 8)
	if _, err := io.ReadFull(s.r, reply); err != nil {
		conn.Close()
		return nil, fmt.Errorf("KVM start reply: %w", err)
	}
	if reply[0] != startKVMReply {
		conn.Close()
		return nil, errors.New("AMT did not reply to KVM start request")
	}
	if reply[1] != 0 {
		conn.Close()
		return nil, fmt.Errorf("AMT refused KVM session (status %#02x)", reply[1])
	}
	return s, nil
}

// Reader returns the buffered RFB byte stream.
func (s *Stream) Reader() *bufio.Reader { return s.r }

// Write sends bytes; safe for concurrent callers.
func (s *Stream) Write(b []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.t.Send(b)
}

// Close ends the redirection session and the connection.
func (s *Stream) Close() error {
	_ = s.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = s.Write([]byte{endRedirection, 0, 0, 0})
	return s.conn.Close()
}

func (s *Stream) start(kind []byte, version byte, user, password string) error {
	if err := s.Write(append([]byte{startRedirection, version, 0, 0}, kind...)); err != nil {
		return err
	}
	reply := make([]byte, 13)
	if _, err := io.ReadFull(s.r, reply); err != nil {
		return fmt.Errorf("redirection start reply: %w", err)
	}
	if reply[0] != startRedirectionReply || reply[1] != authSuccess {
		if reply[1] == 2 {
			return ErrBusy
		}
		reason, ok := startFailures[reply[1]]
		if !ok {
			reason = fmt.Sprintf("status %#02x", reply[1])
		}
		return fmt.Errorf("AMT refused redirection session: %s", reason)
	}
	if oem := int(reply[12]); oem > 0 {
		if _, err := io.CopyN(io.Discard, s.r, int64(oem)); err != nil {
			return err
		}
	}
	return s.authenticate(user, password)
}

func packElements(items ...string) ([]byte, error) {
	var out []byte
	for _, it := range items {
		if len(it) > 255 {
			return nil, errors.New("authentication element exceeds 255 bytes")
		}
		out = append(out, byte(len(it)))
		out = append(out, it...)
	}
	return out, nil
}

func parseElements(b []byte) ([]string, error) {
	var items []string
	for off := 0; off < len(b); {
		n := int(b[off])
		off++
		if off+n > len(b) {
			return nil, errors.New("truncated authentication element")
		}
		items = append(items, string(b[off:off+n]))
		off += n
	}
	return items, nil
}

func authMessage(kind byte, payload []byte) []byte {
	m := []byte{authenticate, authSuccess, 0, 0, kind}
	n := len(payload)
	m = append(m, byte(n), byte(n>>8), byte(n>>16), byte(n>>24))
	return append(m, payload...)
}

func (s *Stream) readAuthReply(expected byte) (byte, []byte, error) {
	h := make([]byte, 9)
	if _, err := io.ReadFull(s.r, h); err != nil {
		return 0, nil, err
	}
	if h[0] != authenticateReply || h[4] != expected {
		return 0, nil, errors.New("unexpected authentication reply")
	}
	n := int(h[5]) | int(h[6])<<8 | int(h[7])<<16 | int(h[8])<<24
	if n > 1<<16 {
		return 0, nil, errors.New("authentication reply too large")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(s.r, body); err != nil {
		return 0, nil, err
	}
	return h[1], body, nil
}

func md5hex(parts ...string) string {
	h := md5.New()
	for _, p := range parts {
		io.WriteString(h, p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Stream) authenticate(user, password string) error {
	if err := s.Write(authMessage(authMethods, nil)); err != nil {
		return err
	}
	status, body, err := s.readAuthReply(authMethods)
	if err != nil {
		return err
	}
	if status != authSuccess {
		return errors.New("AMT refused to list authentication methods")
	}
	var kind byte
	for _, k := range []byte{authRFC2617, authRFC2069} {
		for _, o := range body {
			if o == k && kind == 0 {
				kind = k
			}
		}
	}
	if kind == 0 {
		return errors.New("AMT offered no supported authentication method")
	}
	// First request carries only user and URI; AMT answers with a failure
	// holding the realm and nonce.
	a, _ := packElements(user, "", "")
	b, _ := packElements(redirURI, "", "", "", "")
	if err := s.Write(authMessage(kind, append(a, b...))); err != nil {
		return err
	}
	status, body, err = s.readAuthReply(kind)
	if err != nil {
		return err
	}
	if status != authFail {
		return errors.New("AMT did not issue a digest challenge")
	}
	items, err := parseElements(body)
	if err != nil {
		return err
	}
	if len(items) < 2 {
		return errors.New("digest challenge is missing the realm or nonce")
	}
	realm, nonce := items[0], items[1]
	qop := ""
	if len(items) > 2 {
		qop = items[2]
	}
	if kind == authRFC2617 && qop != redirQOP {
		return fmt.Errorf("unsupported digest qop %q", qop)
	}
	if kind == authRFC2069 && qop != "" {
		return errors.New("RFC2069 challenge carried a qop")
	}
	rnd := make([]byte, 16)
	if _, err := rand.Read(rnd); err != nil {
		return err
	}
	cnonce := md5hex(string(rnd))
	ha1 := md5hex(user, ":", realm, ":", password)
	ha2 := md5hex(redirMethod, ":", redirURI)
	var response string
	if kind == authRFC2617 {
		response = md5hex(ha1, ":", nonce, ":", redirNC, ":", cnonce, ":", qop, ":", ha2)
	} else {
		response = md5hex(ha1, ":", nonce, ":", ha2)
	}
	payload, err := packElements(user, realm, nonce, redirURI, cnonce, redirNC, response, qop)
	if err != nil {
		return err
	}
	if err := s.Write(authMessage(kind, payload)); err != nil {
		return err
	}
	status, _, err = s.readAuthReply(kind)
	if err != nil {
		return err
	}
	if status != authSuccess {
		return errors.New("AMT rejected the password")
	}
	return nil
}
