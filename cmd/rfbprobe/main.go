// Command rfbprobe joins a running console's viewer WebSocket like noVNC does,
// requests a full frame and reports what arrived. It can also send one key to
// check that view-only input is refused. For testing deployments.
package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jmiller0/amt-kvm-console/internal/rfb"
)

type wsRW struct {
	ws  *websocket.Conn
	cur io.Reader
	mu  sync.Mutex
}

func (c *wsRW) Read(p []byte) (int, error) {
	for {
		if c.cur != nil {
			n, err := c.cur.Read(p)
			if err == io.EOF {
				c.cur = nil
				if n > 0 {
					return n, nil
				}
				continue
			}
			return n, err
		}
		_, r, err := c.ws.NextReader()
		if err != nil {
			return 0, err
		}
		c.cur = r
	}
}

func (c *wsRW) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(p), c.ws.WriteMessage(websocket.BinaryMessage, p)
}

func main() {
	base := flag.String("base", "http://127.0.0.1:8080", "console base URL")
	host := flag.String("host", "", "host name")
	viewer := flag.String("viewer", "probe", "viewer id")
	cookieEnv := flag.String("cookie-env", "AKC_COOKIE", "env var holding the akc_session cookie value")
	key := flag.Uint("key", 0, "keysym to press and release after the first frame (0 = none)")
	out := flag.String("png", "", "write the received frame here")
	insecure := flag.Bool("k", false, "skip TLS verification of the console itself")
	flag.Parse()

	u, err := url.Parse(*base)
	if err != nil || *host == "" {
		fmt.Fprintln(os.Stderr, "need -base and -host")
		os.Exit(2)
	}
	origin := u.Scheme + "://" + u.Host
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/ws/vnc/" + url.PathEscape(*host)
	u.RawQuery = url.Values{"viewer": {*viewer}}.Encode()
	h := http.Header{"Origin": {origin}, "Cookie": {"akc_session=" + os.Getenv(*cookieEnv)}}
	d := websocket.Dialer{Subprotocols: []string{"binary"}, HandshakeTimeout: 15 * time.Second,
		TLSClientConfig: &tls.Config{InsecureSkipVerify: *insecure}} //nolint:gosec // test tool flag
	start := time.Now()
	ws, resp, err := d.Dial(u.String(), h)
	if err != nil {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		fmt.Fprintf(os.Stderr, "dial: %v (HTTP %d)\n", err, code)
		os.Exit(1)
	}
	defer ws.Close()
	c, err := rfb.Dial(&wsRW{ws: ws}, []int32{16, 0, -223})
	if err != nil {
		fmt.Fprintln(os.Stderr, "rfb:", err)
		os.Exit(1)
	}
	if err := c.Request(false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	covered, err := c.ReadUpdate()
	if err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		os.Exit(1)
	}
	nonBlack := 0
	for i := 0; i < len(c.Pix); i += 4 {
		if c.Pix[i]|c.Pix[i+1]|c.Pix[i+2] != 0 {
			nonBlack++
		}
	}
	fmt.Printf("name=%s size=%dx%d first-update=%d/%d px non-black=%d in %s\n",
		c.Name, c.W, c.H, covered, c.W*c.H, nonBlack, time.Since(start).Round(time.Millisecond))
	if *out != "" {
		img := &image.RGBA{Pix: c.Pix, Stride: c.W * 4, Rect: image.Rect(0, 0, c.W, c.H)}
		f, err := os.Create(*out)
		if err == nil {
			png.Encode(f, img)
			f.Close()
		}
	}
	if *key != 0 {
		c.Key(uint32(*key), true)
		c.Key(uint32(*key), false)
		c.Request(true)
		time.Sleep(500 * time.Millisecond)
		fmt.Println("sent key", strings.ToUpper(fmt.Sprintf("%#x", *key)))
	}
}
