// Package broker owns the one upstream console session per host and decides,
// server-side, whose input reaches it.
//
// Rules:
//   - Viewers (the owner's browser) are view-only until they take control.
//   - An agent gets control of a free host on its first input and keeps it
//     while it keeps sending input (lease); the owner can take it away.
//   - Emergency stop refuses all agent input and agent power actions until the
//     owner clears it. Sequences in flight are abandoned at the next event.
//   - glkvm input is refused until the owner confirms which host it is cabled to.
package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jmiller0/amt-kvm-console/internal/amt"
	"github.com/jmiller0/amt-kvm-console/internal/audit"
	"github.com/jmiller0/amt-kvm-console/internal/config"
	"github.com/jmiller0/amt-kvm-console/internal/glkvm"
	"github.com/jmiller0/amt-kvm-console/internal/keys"
	"github.com/jmiller0/amt-kvm-console/internal/rfb"
)

// Actor is who is acting: the owner (one browser viewer) or an agent.
type Actor struct {
	Kind string `json:"kind"` // "owner" or "agent"
	ID   string `json:"id"`   // owner viewer id, or agent name
}

func (a Actor) String() string { return a.Kind + ":" + a.ID }

// Owner reports whether the actor is the owner.
func (a Actor) Owner() bool { return a.Kind == "owner" }

// Errors callers map to HTTP status codes.
var (
	ErrStopped      = errors.New("emergency stop is active: agent input and power actions are refused")
	ErrNoHost       = errors.New("unknown host")
	ErrNoConsole    = errors.New("no console path to this host (no AMT, and the GL.iNet KVM is not attached here)")
	ErrUnconfirmed  = errors.New("GL.iNet KVM attachment not confirmed by the owner: input refused")
	ErrOwnerControl = errors.New("the owner has control of this host")
	ErrNotControl   = errors.New("this viewer does not have control; take control first")
	ErrOwnerOnly    = errors.New("owner only")
	ErrNoPower      = errors.New("power control needs AMT; this host has none")
)

type controller struct {
	Actor     Actor     `json:"actor"`
	Since     time.Time `json:"since"`
	LastInput time.Time `json:"last_input"`
}

// Host is one machine.
type Host struct {
	Name        string
	Description string
	console     Backend // AMT KVM when the host has AMT
	wsman       *amt.WSMan
	amtSession  *Session

	inputMu  sync.Mutex // one input sequence at a time
	ctl      *controller
	preempt  uint64 // bumps when control is taken away
	rejected int
	views    map[Actor]int // open viewer connections per actor

	powerState int
	powerErr   string
	powerAt    time.Time
}

// Broker is the single authority over console sessions and input.
type Broker struct {
	cfg   *config.Config
	audit *audit.Log

	mu        sync.Mutex
	hosts     map[string]*Host
	order     []string
	stopped   bool
	stopGen   uint64
	stoppedBy string
	stoppedAt time.Time

	glkvm        Backend
	glkvmSession *Session
	glkvmHost    string
	glkvmOK      bool
	glkvmAt      time.Time
	glkvmOKAt    time.Time
}

// New builds a broker from configuration.
func New(cfg *config.Config, log *audit.Log) *Broker {
	b := &Broker{cfg: cfg, audit: log, hosts: map[string]*Host{}}
	idle := time.Duration(cfg.IdleTimeout)
	for _, hc := range cfg.Hosts {
		h := &Host{Name: hc.Name, Description: hc.Description}
		if a := hc.AMT; a != nil {
			d := &amt.Dialer{Address: a.Address, ServerName: a.ServerName, Roots: cfg.CAPool, Legacy: a.LegacyTLS}
			h.console = &amt.KVM{Dialer: d, Username: a.Username, Password: a.Password}
			h.wsman = &amt.WSMan{Dialer: d, Username: a.Username, Password: a.Password}
			h.amtSession = newSession(hc.Name+"/amt", h.console, idle)
		}
		b.hosts[h.Name] = h
		b.order = append(b.order, h.Name)
	}
	if g := cfg.GLKVM; g != nil {
		b.glkvm = &glkvm.Device{URL: g.URL, Username: g.Username, Password: g.Password, PinHex: g.PinSHA256, FPS: g.FPS}
		b.glkvmSession = newSession("glkvm", b.glkvm, idle)
	}
	b.loadState()
	return b
}

type persisted struct {
	Stopped   bool      `json:"stopped"`
	StoppedBy string    `json:"stopped_by,omitempty"`
	StoppedAt time.Time `json:"stopped_at,omitempty"`
	// The GL.iNet KVM record survives restarts: the cable does not move when
	// the service does.
	GLKVMHost        string    `json:"glkvm_host,omitempty"`
	GLKVMConfirmed   bool      `json:"glkvm_confirmed,omitempty"`
	GLKVMAttachedAt  time.Time `json:"glkvm_attached_at,omitempty"`
	GLKVMConfirmedAt time.Time `json:"glkvm_confirmed_at,omitempty"`
}

func (b *Broker) statePath() string { return filepath.Join(b.cfg.DataDir, "state.json") }

func (b *Broker) loadState() {
	raw, err := os.ReadFile(b.statePath())
	if err != nil {
		return
	}
	var p persisted
	if json.Unmarshal(raw, &p) == nil {
		b.stopped, b.stoppedBy, b.stoppedAt = p.Stopped, p.StoppedBy, p.StoppedAt
		if _, ok := b.hosts[p.GLKVMHost]; ok && b.glkvm != nil {
			b.glkvmHost, b.glkvmOK, b.glkvmAt, b.glkvmOKAt = p.GLKVMHost, p.GLKVMConfirmed, p.GLKVMAttachedAt, p.GLKVMConfirmedAt
		}
	}
}

func (b *Broker) saveStateLocked() {
	raw, _ := json.Marshal(persisted{b.stopped, b.stoppedBy, b.stoppedAt, b.glkvmHost, b.glkvmOK, b.glkvmAt, b.glkvmOKAt})
	tmp := b.statePath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		err = os.Rename(tmp, b.statePath())
		if err != nil {
			slog.Error("save state", "err", err)
		}
	} else {
		slog.Error("save state", "err", err)
	}
}

func (b *Broker) host(name string) (*Host, error) {
	h, ok := b.hosts[name]
	if !ok {
		return nil, ErrNoHost
	}
	return h, nil
}

// session picks the console path for a host: AMT if it has it, else the
// GL.iNet KVM when it is attached there.
func (b *Broker) session(h *Host) (*Session, Backend, bool, error) {
	if h.amtSession != nil {
		return h.amtSession, h.console, false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.glkvm != nil && b.glkvmHost == h.Name {
		return b.glkvmSession, b.glkvm, true, nil
	}
	return nil, nil, false, ErrNoConsole
}

// allow decides whether actor's input may reach host h right now.
func (b *Broker) allow(h *Host, a Actor, viaGLKVM bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !a.Owner() && b.stopped {
		return ErrStopped
	}
	if viaGLKVM && (b.glkvmHost != h.Name || !b.glkvmOK) {
		return ErrUnconfirmed
	}
	now := time.Now()
	if c := h.ctl; c != nil && !c.Actor.Owner() && now.Sub(c.LastInput) > time.Duration(b.cfg.AgentLease) {
		h.ctl = nil
	}
	switch c := h.ctl; {
	case a.Owner():
		if c == nil || c.Actor != a {
			return ErrNotControl
		}
	case c == nil:
		h.ctl = &controller{Actor: a, Since: now}
		b.audit.Add(a.String(), h.Name, "control", "agent took free control", "ok")
	case c.Actor.Owner():
		return ErrOwnerControl
	case c.Actor != a:
		return fmt.Errorf("agent %s has control of this host", c.Actor.ID)
	}
	h.ctl.LastInput = now
	return nil
}

func (b *Broker) gen(h *Host) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopGen<<32 + h.preempt
}

// ---------------------------------------------------------------- viewers

// Viewer is one browser connection's RFB input sink.
type Viewer struct {
	b        *Broker
	h        *Host
	actor    Actor
	backend  Backend
	viaGLKVM bool
	warned   bool
}

// Key forwards a key event if this viewer has control.
func (v *Viewer) Key(sym uint32, down bool) {
	if err := v.b.allow(v.h, v.actor, v.viaGLKVM); err != nil {
		v.reject(err)
		return
	}
	if err := v.backend.Key(sym, down); err != nil {
		slog.Debug("viewer key", "host", v.h.Name, "err", err)
	}
}

// Pointer forwards a pointer event if this viewer has control.
func (v *Viewer) Pointer(x, y int, mask uint8) {
	if err := v.b.allow(v.h, v.actor, v.viaGLKVM); err != nil {
		if mask != 0 { // plain hover is not worth counting
			v.reject(err)
		}
		return
	}
	if err := v.backend.Pointer(x, y, mask); err != nil {
		slog.Debug("viewer pointer", "host", v.h.Name, "err", err)
	}
}

func (v *Viewer) reject(err error) {
	v.b.mu.Lock()
	v.h.rejected++
	v.b.mu.Unlock()
	if !v.warned {
		v.warned = true
		v.b.audit.Add(v.actor.String(), v.h.Name, "viewer-input", "", "denied: "+err.Error())
	}
}

var _ rfb.Input = (*Viewer)(nil)

// ServeViewer runs one RFB viewer on rw until it leaves or the session restarts.
func (b *Broker) ServeViewer(ctx context.Context, host string, actor Actor, rw interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
}) error {
	h, err := b.host(host)
	if err != nil {
		return err
	}
	s, backend, via, err := b.session(h)
	if err != nil {
		return err
	}
	f, done, release := s.Acquire(true)
	defer release()
	b.viewerJoined(h, actor)
	defer b.viewerLeft(h, actor)
	wait, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for {
		ready, ch := f.Ready()
		if ready {
			break
		}
		select {
		case <-ch:
		case <-done:
			return errors.New("session restarted")
		case <-wait.Done():
			st := s.status()
			return fmt.Errorf("console not ready: %s", st.LastError)
		}
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-done:
			stop()
		case <-ctx.Done():
		}
	}()
	b.audit.Add(actor.String(), host, "view", backend.Name(), "ok")
	v := &Viewer{b: b, h: h, actor: actor, backend: backend, viaGLKVM: via}
	return rfb.Serve(ctx, rw, f, host, v)
}

// ControlGrace is how long a viewer's control outlives its last connection.
// The browser reconnects after an upstream drop (AMT resets, service
// restarts) and keeps control if it is back within this time.
var ControlGrace = 30 * time.Second

func (b *Broker) viewerJoined(h *Host, a Actor) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if h.views == nil {
		h.views = map[Actor]int{}
	}
	h.views[a]++
}

func (b *Broker) viewerLeft(h *Host, a Actor) {
	b.mu.Lock()
	if h.views[a]--; h.views[a] <= 0 {
		delete(h.views, a)
	}
	b.mu.Unlock()
	time.AfterFunc(ControlGrace, func() {
		b.mu.Lock()
		gone := h.views[a] == 0
		b.mu.Unlock()
		if gone {
			b.ReleaseIfHolder(h.Name, a)
		}
	})
}

// ---------------------------------------------------------------- control

// TakeControl gives the owner's viewer control of host, preempting anyone.
func (b *Broker) TakeControl(host string, a Actor) error {
	if !a.Owner() {
		return ErrOwnerOnly
	}
	h, err := b.host(host)
	if err != nil {
		return err
	}
	b.mu.Lock()
	prev := ""
	if h.ctl != nil {
		prev = h.ctl.Actor.String()
	}
	h.ctl = &controller{Actor: a, Since: time.Now(), LastInput: time.Now()}
	h.preempt++
	b.mu.Unlock()
	b.audit.Add(a.String(), host, "take-control", "previous: "+prev, "ok")
	return nil
}

// ReleaseControl frees host if a (or, for the owner, anyone) holds it.
func (b *Broker) ReleaseControl(host string, a Actor) error {
	h, err := b.host(host)
	if err != nil {
		return err
	}
	b.mu.Lock()
	ok := h.ctl != nil && (h.ctl.Actor == a || a.Owner())
	if ok {
		h.ctl = nil
		h.preempt++
	}
	b.mu.Unlock()
	if ok {
		b.audit.Add(a.String(), host, "release-control", "", "ok")
	}
	return nil
}

// ReleaseIfHolder frees host when actor holds it (a viewer disconnecting).
func (b *Broker) ReleaseIfHolder(host string, a Actor) {
	h, err := b.host(host)
	if err != nil {
		return
	}
	b.mu.Lock()
	ok := h.ctl != nil && h.ctl.Actor == a
	if ok {
		h.ctl = nil
		h.preempt++
	}
	b.mu.Unlock()
	if ok {
		b.audit.Add(a.String(), host, "release-control", "viewer disconnected", "ok")
	}
}

// Stop engages the emergency stop. Anyone authenticated may engage it.
func (b *Broker) Stop(a Actor) {
	b.mu.Lock()
	b.stopped, b.stoppedBy, b.stoppedAt = true, a.String(), time.Now().UTC()
	b.stopGen++
	for _, h := range b.hosts {
		if h.ctl != nil && !h.ctl.Actor.Owner() {
			h.ctl = nil
		}
	}
	b.saveStateLocked()
	b.mu.Unlock()
	b.audit.Add(a.String(), "", "emergency-stop", "agent input and power refused", "ok")
}

// ClearStop lifts the emergency stop (owner only).
func (b *Broker) ClearStop(a Actor) error {
	if !a.Owner() {
		b.audit.Add(a.String(), "", "clear-stop", "", "denied")
		return ErrOwnerOnly
	}
	b.mu.Lock()
	b.stopped, b.stoppedBy, b.stoppedAt = false, "", time.Time{}
	b.saveStateLocked()
	b.mu.Unlock()
	b.audit.Add(a.String(), "", "clear-stop", "", "ok")
	return nil
}

// ---------------------------------------------------------------- glkvm

// AttachGLKVM records that the GL.iNet KVM is now cabled to host (unconfirmed)
// and restarts its session so no old frame is shown under the new name.
func (b *Broker) AttachGLKVM(host string, a Actor) error {
	if !a.Owner() {
		b.audit.Add(a.String(), host, "glkvm-attach", "", "denied")
		return ErrOwnerOnly
	}
	if _, err := b.host(host); err != nil {
		return err
	}
	if b.glkvm == nil {
		return errors.New("no GL.iNet KVM configured")
	}
	b.mu.Lock()
	b.glkvmHost, b.glkvmOK, b.glkvmAt, b.glkvmOKAt = host, false, time.Now().UTC(), time.Time{}
	for _, h := range b.hosts {
		if h.amtSession == nil && h.ctl != nil {
			h.ctl = nil
			h.preempt++
		}
	}
	b.saveStateLocked()
	b.mu.Unlock()
	b.glkvmSession.Kill()
	b.audit.Add(a.String(), host, "glkvm-attach", "unconfirmed", "ok")
	return nil
}

// ConfirmGLKVM unlocks glkvm input for host after the owner checked the frame.
func (b *Broker) ConfirmGLKVM(host string, a Actor) error {
	if !a.Owner() {
		b.audit.Add(a.String(), host, "glkvm-confirm", "", "denied")
		return ErrOwnerOnly
	}
	b.mu.Lock()
	if b.glkvmHost != host {
		cur := b.glkvmHost
		b.mu.Unlock()
		return fmt.Errorf("GL.iNet KVM is recorded on %q, not %q: attach first", cur, host)
	}
	b.glkvmOK, b.glkvmOKAt = true, time.Now().UTC()
	b.saveStateLocked()
	b.mu.Unlock()
	b.audit.Add(a.String(), host, "glkvm-confirm", "", "ok")
	return nil
}

// ---------------------------------------------------------------- agent verbs

const readyTimeout = 45 * time.Second

func (b *Broker) prepare(ctx context.Context, host string, a Actor) (*Host, Backend, bool, func(), error) {
	h, err := b.host(host)
	if err != nil {
		return nil, nil, false, nil, err
	}
	s, backend, via, err := b.session(h)
	if err != nil {
		return nil, nil, false, nil, err
	}
	if err := b.allow(h, a, via); err != nil { // fail fast before waiting for a session
		return nil, nil, false, nil, err
	}
	_, release, err := s.WaitReady(ctx, readyTimeout)
	if err != nil {
		return nil, nil, false, nil, err
	}
	return h, backend, via, release, nil
}

// step sends one event after re-checking permission and that nothing changed.
func (b *Broker) step(h *Host, a Actor, via bool, gen uint64, send func() error) error {
	if b.gen(h) != gen {
		b.mu.Lock()
		stopped := b.stopped
		b.mu.Unlock()
		if stopped && !a.Owner() {
			return ErrStopped
		}
		return errors.New("input sequence abandoned: control changed")
	}
	if err := b.allow(h, a, via); err != nil {
		return err
	}
	return send()
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (b *Broker) run(ctx context.Context, host string, a Actor, action, detail string, fn func(h *Host, be Backend, via bool, gen uint64) error) error {
	h, be, via, release, err := b.prepare(ctx, host, a)
	if err != nil {
		b.audit.Add(a.String(), host, action, detail, "denied: "+err.Error())
		return err
	}
	defer release()
	h.inputMu.Lock()
	defer h.inputMu.Unlock()
	err = fn(h, be, via, b.gen(h))
	res := "ok"
	if err != nil {
		res = err.Error()
	}
	b.audit.Add(a.String(), host, action, detail, res)
	return err
}

func (b *Broker) tap(ctx context.Context, h *Host, be Backend, a Actor, via bool, gen uint64, syms []uint32) error {
	for _, s := range syms {
		s := s
		if err := b.step(h, a, via, gen, func() error { return be.Key(s, true) }); err != nil {
			return err
		}
		if err := sleep(ctx, 60*time.Millisecond); err != nil {
			return err
		}
	}
	for i := len(syms) - 1; i >= 0; i-- {
		s := syms[i]
		// Releases always go out, even if stopped, so no key is left held down.
		if err := be.Key(s, false); err != nil {
			return err
		}
		if err := sleep(ctx, 40*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

// Key presses one named key count times.
func (b *Broker) Key(ctx context.Context, host string, a Actor, name string, count int) error {
	sym, err := keys.Keysym(name)
	if err != nil {
		return err
	}
	count = max(1, min(count, 50))
	return b.run(ctx, host, a, "key", fmt.Sprintf("%s x%d", name, count), func(h *Host, be Backend, via bool, gen uint64) error {
		for i := 0; i < count; i++ {
			if err := b.tap(ctx, h, be, a, via, gen, []uint32{sym}); err != nil {
				return err
			}
			if i < count-1 {
				if err := sleep(ctx, 250*time.Millisecond); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Combo holds keys down together in order, then releases them.
func (b *Broker) Combo(ctx context.Context, host string, a Actor, names []string) error {
	if len(names) == 0 || len(names) > 6 {
		return errors.New("combo needs 1-6 keys")
	}
	syms := make([]uint32, len(names))
	for i, n := range names {
		s, err := keys.Keysym(n)
		if err != nil {
			return err
		}
		syms[i] = s
	}
	return b.run(ctx, host, a, "combo", fmt.Sprint(names), func(h *Host, be Backend, via bool, gen uint64) error {
		return b.tap(ctx, h, be, a, via, gen, syms)
	})
}

// Type types printable ASCII text (newline = Enter). The audit log records
// only the length, since this is how passphrases get entered.
func (b *Broker) Type(ctx context.Context, host string, a Actor, text string) error {
	if len(text) > 4096 {
		return errors.New("text longer than 4096 characters")
	}
	for _, c := range text {
		if c != '\n' && (c < 0x20 || c > 0x7E) {
			return fmt.Errorf("only printable ASCII and newline can be typed (got %q)", c)
		}
	}
	return b.run(ctx, host, a, "type", fmt.Sprintf("%d chars", len(text)), func(h *Host, be Backend, via bool, gen uint64) error {
		if t, ok := be.(Typer); ok {
			return b.step(h, a, via, gen, func() error { return t.TypeText(ctx, text) })
		}
		for _, c := range text {
			var syms []uint32
			switch {
			case c == '\n':
				syms = []uint32{0xFF0D}
			case keys.NeedsShift(c):
				syms = []uint32{keys.Shift, uint32(c)}
			default:
				syms = []uint32{uint32(c)}
			}
			if err := b.tap(ctx, h, be, a, via, gen, syms); err != nil {
				return err
			}
			if err := sleep(ctx, 30*time.Millisecond); err != nil {
				return err
			}
		}
		return nil
	})
}

// Click moves to x,y and clicks button (1 left, 2 middle, 3 right).
func (b *Broker) Click(ctx context.Context, host string, a Actor, x, y, button int) error {
	if button < 1 || button > 3 {
		return errors.New("button must be 1, 2 or 3")
	}
	mask := uint8(1) << (button - 1)
	return b.run(ctx, host, a, "click", fmt.Sprintf("%d,%d button %d", x, y, button), func(h *Host, be Backend, via bool, gen uint64) error {
		if err := b.step(h, a, via, gen, func() error { return be.Pointer(x, y, 0) }); err != nil {
			return err
		}
		if err := sleep(ctx, 150*time.Millisecond); err != nil {
			return err
		}
		if err := b.step(h, a, via, gen, func() error { return be.Pointer(x, y, mask) }); err != nil {
			return err
		}
		if err := sleep(ctx, 80*time.Millisecond); err != nil {
			return err
		}
		return be.Pointer(x, y, 0)
	})
}

// Move moves the pointer without clicking.
func (b *Broker) Move(ctx context.Context, host string, a Actor, x, y int) error {
	return b.run(ctx, host, a, "move", fmt.Sprintf("%d,%d", x, y), func(h *Host, be Backend, via bool, gen uint64) error {
		return b.step(h, a, via, gen, func() error { return be.Pointer(x, y, 0) })
	})
}

// Screenshot returns the current frame as PNG. Viewing needs no control and
// works during an emergency stop.
func (b *Broker) Screenshot(ctx context.Context, host string, a Actor) ([]byte, int, int, error) {
	h, err := b.host(host)
	if err != nil {
		return nil, 0, 0, err
	}
	s, backend, _, err := b.session(h)
	if err != nil {
		return nil, 0, 0, err
	}
	f, release, err := s.WaitReady(ctx, readyTimeout)
	if err != nil {
		b.audit.Add(a.String(), host, "screenshot", "", err.Error())
		return nil, 0, 0, err
	}
	defer release()
	img := f.Image()
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, 0, 0, err
	}
	if !a.Owner() {
		b.audit.Add(a.String(), host, "screenshot", backend.Name(), "ok")
	}
	return buf.Bytes(), img.Rect.Dx(), img.Rect.Dy(), nil
}

// ---------------------------------------------------------------- power

// Power runs an AMT power action. Agents are refused during an emergency stop.
func (b *Broker) Power(ctx context.Context, host string, a Actor, action string) error {
	h, err := b.host(host)
	if err != nil {
		return err
	}
	if h.wsman == nil {
		return ErrNoPower
	}
	if _, ok := amt.PowerActions[action]; !ok {
		return fmt.Errorf("unknown power action %q (on, off, cycle, reset)", action)
	}
	b.mu.Lock()
	stopped := b.stopped
	b.mu.Unlock()
	if stopped && !a.Owner() {
		b.audit.Add(a.String(), host, "power-"+action, "", "denied: emergency stop")
		return ErrStopped
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	err = h.wsman.Power(ctx, action)
	res := "ok"
	if err != nil {
		res = err.Error()
	}
	b.audit.Add(a.String(), host, "power-"+action, "", res)
	go func() {
		time.Sleep(4 * time.Second)
		b.refreshPower(context.Background(), h)
	}()
	return err
}

func (b *Broker) refreshPower(ctx context.Context, h *Host) {
	if h.wsman == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	st, err := h.wsman.PowerState(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	h.powerAt = time.Now().UTC()
	if err != nil {
		h.powerErr = err.Error()
		return
	}
	h.powerState, h.powerErr = st, ""
}

// PowerStatus refreshes and returns one host's power state.
func (b *Broker) PowerStatus(ctx context.Context, host string) (int, string, error) {
	h, err := b.host(host)
	if err != nil {
		return 0, "", err
	}
	if h.wsman == nil {
		return 0, "", ErrNoPower
	}
	b.refreshPower(ctx, h)
	b.mu.Lock()
	defer b.mu.Unlock()
	if h.powerErr != "" {
		return 0, "", errors.New(h.powerErr)
	}
	return h.powerState, amt.PowerStates[h.powerState], nil
}

// Hostname does an authenticated WS-Man read (connectivity probe).
func (b *Broker) Hostname(ctx context.Context, host string) (string, error) {
	h, err := b.host(host)
	if err != nil {
		return "", err
	}
	if h.wsman == nil {
		return "", ErrNoPower
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return h.wsman.Hostname(ctx)
}

// PollPower refreshes AMT power state for every host until ctx ends.
func (b *Broker) PollPower(ctx context.Context) {
	for {
		for _, name := range b.order {
			if ctx.Err() != nil {
				return
			}
			b.refreshPower(ctx, b.hosts[name])
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(b.cfg.PowerPoll)):
		}
	}
}

// ---------------------------------------------------------------- status

// HostStatus is one host's row in the UI and API.
type HostStatus struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Path        string         `json:"path"` // amt, glkvm, none
	HasAMT      bool           `json:"has_amt"`
	GLKVM       string         `json:"glkvm,omitempty"` // unconfirmed, confirmed
	Power       string         `json:"power,omitempty"`
	PowerState  int            `json:"power_state,omitempty"`
	PowerError  string         `json:"power_error,omitempty"`
	PowerAt     time.Time      `json:"power_at,omitempty"`
	Session     *SessionStatus `json:"session,omitempty"`
	Controller  *controller    `json:"controller,omitempty"`
	Rejected    int            `json:"rejected_input"`
}

// State is the whole broker state.
type State struct {
	Stopped   bool         `json:"stopped"`
	StoppedBy string       `json:"stopped_by,omitempty"`
	StoppedAt time.Time    `json:"stopped_at,omitempty"`
	GLKVM     *GLKVMState  `json:"glkvm,omitempty"`
	Hosts     []HostStatus `json:"hosts"`
	KeyNames  []string     `json:"key_names"`
}

// GLKVMState describes the movable KVM.
type GLKVMState struct {
	Host        string         `json:"host,omitempty"`
	Confirmed   bool           `json:"confirmed"`
	AttachedAt  time.Time      `json:"attached_at,omitempty"`
	ConfirmedAt time.Time      `json:"confirmed_at,omitempty"`
	Session     *SessionStatus `json:"session,omitempty"`
}

// State snapshots everything for display.
func (b *Broker) State() State {
	var glk *SessionStatus
	if b.glkvmSession != nil {
		s := b.glkvmSession.status()
		glk = &s
	}
	amtStatus := map[string]SessionStatus{}
	for name, h := range b.hosts {
		if h.amtSession != nil {
			amtStatus[name] = h.amtSession.status()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st := State{Stopped: b.stopped, StoppedBy: b.stoppedBy, StoppedAt: b.stoppedAt, KeyNames: keys.Names()}
	if b.glkvm != nil {
		st.GLKVM = &GLKVMState{Host: b.glkvmHost, Confirmed: b.glkvmOK, AttachedAt: b.glkvmAt, ConfirmedAt: b.glkvmOKAt, Session: glk}
	}
	now := time.Now()
	for _, name := range b.order {
		h := b.hosts[name]
		if c := h.ctl; c != nil && !c.Actor.Owner() && now.Sub(c.LastInput) > time.Duration(b.cfg.AgentLease) {
			h.ctl = nil
		}
		hs := HostStatus{Name: name, Description: h.Description, HasAMT: h.wsman != nil, Rejected: h.rejected, Path: "none"}
		if h.ctl != nil {
			c := *h.ctl
			hs.Controller = &c
		}
		if h.wsman != nil {
			hs.Path = "amt"
			s := amtStatus[name]
			hs.Session = &s
			hs.PowerState, hs.PowerError, hs.PowerAt = h.powerState, h.powerErr, h.powerAt
			hs.Power = amt.PowerStates[h.powerState]
		}
		if b.glkvm != nil && b.glkvmHost == name {
			hs.GLKVM = "unconfirmed"
			if b.glkvmOK {
				hs.GLKVM = "confirmed"
			}
			if h.wsman == nil {
				hs.Path = "glkvm"
				hs.Session = glk
			}
		}
		st.Hosts = append(st.Hosts, hs)
	}
	return st
}

// Audit exposes the audit log.
func (b *Broker) Audit() *audit.Log { return b.audit }
