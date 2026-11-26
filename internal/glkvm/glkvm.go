// Package glkvm drives a PiKVM-compatible IP-KVM (GL.iNet Comet, kvmd fork)
// through its HTTP and WebSocket API: JPEG snapshots in, HID events out.
//
// API facts (login form, "token" header, /api/ws?auth_token=&stream=1,
// /api/streamer/snapshot needing a live stream client, HID JSON events,
// /api/hid/print) are from kvm-cli (github.com/roboalchemist/kvm-cli).
package glkvm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jmiller0/amt-kvm-console/internal/fb"
	"github.com/jmiller0/amt-kvm-console/internal/keys"
)

// Device is one IP-KVM. It is a console backend for whichever host it is cabled to.
type Device struct {
	URL      string
	Username string
	Password string
	PinHex   string
	FPS      float64

	mu      sync.Mutex
	token   string
	ws      *websocket.Conn
	wmu     sync.Mutex
	w, h    int
	buttons uint8
	lastX   int
	lastY   int
}

// TLSConfig accepts only the device certificate whose SHA-256 matches the pin.
func (d *Device) TLSConfig() *tls.Config {
	pin := strings.ToLower(d.PinHex)
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The device's certificate is self-signed, so chain verification is
		// replaced by an exact pin check in VerifyConnection.
		InsecureSkipVerify: true, //nolint:gosec // pinned below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("glkvm: no certificate")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != pin {
				return fmt.Errorf("glkvm: certificate SHA-256 %x does not match the pin", sum)
			}
			return nil
		},
	}
}

func (d *Device) httpClient() *http.Client {
	return &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: d.TLSConfig(), MaxIdleConns: 4, IdleConnTimeout: 60 * time.Second},
	}
}

// Name identifies the backend.
func (d *Device) Name() string { return "glkvm" }

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
}

func (d *Device) login(ctx context.Context, hc *http.Client) (string, error) {
	form := url.Values{"user": {d.Username}, "passwd": {d.Password}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, d.URL+"/api/auth/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("glkvm login: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("glkvm login: HTTP %d", resp.StatusCode)
	}
	var env envelope
	var res struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(body, &env) != nil || !env.OK || json.Unmarshal(env.Result, &res) != nil || res.Token == "" {
		return "", errors.New("glkvm login: no token in response")
	}
	return res.Token, nil
}

// Run logs in, holds a streaming WebSocket open (the device only produces
// snapshots while one is connected) and polls JPEG snapshots into f.
func (d *Device) Run(ctx context.Context, f *fb.Framebuffer) error {
	hc := d.httpClient()
	token, err := d.login(ctx, hc)
	if err != nil {
		return err
	}
	u, _ := url.Parse(d.URL)
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/ws"
	u.RawQuery = url.Values{"auth_token": {token}, "stream": {"1"}}.Encode()
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second, TLSClientConfig: d.TLSConfig()}
	ws, resp, err := dialer.DialContext(ctx, u.String(), nil)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("glkvm websocket: HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("glkvm websocket: %w", err)
	}
	defer ws.Close()
	d.mu.Lock()
	d.token, d.ws = token, ws
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.ws = nil
		d.mu.Unlock()
		f.SetNotReady()
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wsErr := make(chan error, 1)
	go func() { // drain server events; a read error ends the session
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				wsErr <- err
				cancel()
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := d.send("ping", map[string]any{}); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	interval := time.Duration(float64(time.Second) / math.Max(d.FPS, 0.2))
	var last []byte
	scratch := (*image.RGBA)(nil)
	failures := 0
	for {
		start := time.Now()
		jpg, status, err := d.snapshot(ctx, hc, token)
		switch {
		case err == nil:
			failures = 0
			if !bytes.Equal(jpg, last) {
				last = jpg
				if scratch, err = d.apply(f, jpg, scratch); err != nil {
					return err
				}
			}
			f.MarkReady()
		case ctx.Err() != nil:
			select {
			case e := <-wsErr:
				return fmt.Errorf("glkvm websocket closed: %w", e)
			default:
				return ctx.Err()
			}
		case status == http.StatusServiceUnavailable && failures < 40:
			failures++ // streamer warming up
		default:
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(interval - time.Since(start)):
		}
	}
}

func (d *Device) snapshot(ctx context.Context, hc *http.Client, token string) ([]byte, int, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, d.URL+"/api/streamer/snapshot", nil)
	req.Header.Set("token", token)
	req.Header.Set("Accept", "image/jpeg")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("glkvm snapshot: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("glkvm snapshot: HTTP %d", resp.StatusCode)
	}
	return data, resp.StatusCode, nil
}

const tile = 64

// apply decodes a JPEG and copies only the 64x64 tiles that changed into f.
func (d *Device) apply(f *fb.Framebuffer, jpg []byte, scratch *image.RGBA) (*image.RGBA, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		return scratch, fmt.Errorf("glkvm snapshot decode: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if scratch == nil || scratch.Rect.Dx() != w || scratch.Rect.Dy() != h {
		scratch = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	draw.Draw(scratch, scratch.Rect, img, b.Min, draw.Src)
	if fw, fh, _ := f.Size(); fw != w || fh != h {
		f.Resize(w, h)
		d.mu.Lock()
		d.w, d.h = w, h
		d.mu.Unlock()
	}
	for ty := 0; ty < h; ty += tile {
		for tx := 0; tx < w; tx += tile {
			r := image.Rect(tx, ty, min(tx+tile, w), min(ty+tile, h))
			changed := false
			f.Read(func(pix []byte, fw, _ int) {
				changed = !sameTile(pix, fw*4, scratch.Pix, scratch.Stride, r)
			})
			if changed {
				f.Update(r, func(pix []byte, stride int) {
					for y := r.Min.Y; y < r.Max.Y; y++ {
						copy(pix[y*stride+r.Min.X*4:y*stride+r.Max.X*4], scratch.Pix[y*scratch.Stride+r.Min.X*4:])
					}
				})
			}
		}
	}
	return scratch, nil
}

func sameTile(a []byte, as int, b []byte, bs int, r image.Rectangle) bool {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		if !bytes.Equal(a[y*as+r.Min.X*4:y*as+r.Max.X*4], b[y*bs+r.Min.X*4:y*bs+r.Max.X*4]) {
			return false
		}
	}
	return true
}

func (d *Device) send(eventType string, event any) error {
	d.mu.Lock()
	ws := d.ws
	d.mu.Unlock()
	if ws == nil {
		return errors.New("glkvm session not connected")
	}
	msg, err := json.Marshal(map[string]any{"event_type": eventType, "event": event})
	if err != nil {
		return err
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return ws.WriteMessage(websocket.TextMessage, msg)
}

// Key sends a key press or release, mapping the keysym to a US-layout DOM code.
func (d *Device) Key(sym uint32, down bool) error {
	code := keys.DOMCode(sym)
	if code == "" {
		return fmt.Errorf("glkvm: no key code for keysym %#x", sym)
	}
	return d.send("key", map[string]any{"key": code, "state": down, "finish": false})
}

func toAbs(p, dim int) int {
	if dim <= 0 {
		return 0
	}
	v := int(math.Round(float64(p)/float64(dim)*65535)) - 32768
	return max(-32768, min(32767, v))
}

// Pointer moves the absolute mouse and replays button and wheel changes from an RFB mask.
func (d *Device) Pointer(x, y int, mask uint8) error {
	d.mu.Lock()
	w, h, prev, lx, ly := d.w, d.h, d.buttons, d.lastX, d.lastY
	d.buttons, d.lastX, d.lastY = mask&0x07, x, y
	d.mu.Unlock()
	if x != lx || y != ly {
		if err := d.send("mouse_move", map[string]any{"to": map[string]int{"x": toAbs(x, w), "y": toAbs(y, h)}}); err != nil {
			return err
		}
	}
	for bit, name := range map[uint8]string{1: "left", 2: "middle", 4: "right"} {
		if (mask^prev)&bit != 0 {
			if err := d.send("mouse_button", map[string]any{"button": name, "state": mask&bit != 0}); err != nil {
				return err
			}
		}
	}
	if mask&8 != 0 {
		return d.send("mouse_wheel", map[string]any{"delta": map[string]int{"x": 0, "y": 1}})
	}
	if mask&16 != 0 {
		return d.send("mouse_wheel", map[string]any{"delta": map[string]int{"x": 0, "y": -1}})
	}
	return nil
}

// TypeText types through the device's layout-aware print endpoint; newlines become Enter taps.
func (d *Device) TypeText(ctx context.Context, text string) error {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if line != "" {
			if err := d.print(ctx, line); err != nil {
				return err
			}
		}
		if i < len(lines)-1 {
			if err := d.send("key", map[string]any{"key": "Enter", "state": true, "finish": true}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Device) print(ctx context.Context, text string) error {
	d.mu.Lock()
	token, ws := d.token, d.ws
	d.mu.Unlock()
	if ws == nil {
		return errors.New("glkvm session not connected")
	}
	q := url.Values{"limit": {"0"}, "keymap": {"en-us"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, d.URL+"/api/hid/print?"+q.Encode(), strings.NewReader(text))
	req.Header.Set("token", token)
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := d.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("glkvm print: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var env envelope
	if resp.StatusCode != http.StatusOK || (json.Unmarshal(body, &env) == nil && !env.OK) {
		return fmt.Errorf("glkvm print: HTTP %d", resp.StatusCode)
	}
	return nil
}
