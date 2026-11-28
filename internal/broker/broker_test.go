package broker

import (
	"context"
	"errors"
	"image"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jmiller0/amt-kvm-console/internal/audit"
	"github.com/jmiller0/amt-kvm-console/internal/config"
	"github.com/jmiller0/amt-kvm-console/internal/fb"
	"github.com/jmiller0/amt-kvm-console/internal/rfb"
)

// fake draws a gradient and records input.
type fake struct {
	name string
	mu   sync.Mutex
	keys []uint32
	ptrs int
}

func (f *fake) Name() string { return f.name }

func (f *fake) Run(ctx context.Context, frame *fb.Framebuffer) error {
	frame.Resize(320, 200)
	frame.Update(image.Rect(0, 0, 320, 200), func(pix []byte, stride int) {
		for y := 0; y < 200; y++ {
			for x := 0; x < 320; x++ {
				o := y*stride + x*4
				pix[o], pix[o+1], pix[o+2] = byte(x), byte(y), byte(x^y)
			}
		}
	})
	frame.MarkReady()
	<-ctx.Done()
	return ctx.Err()
}

func (f *fake) Key(sym uint32, down bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if down {
		f.keys = append(f.keys, sym)
	}
	return nil
}

func (f *fake) Pointer(x, y int, mask uint8) error {
	f.mu.Lock()
	f.ptrs++
	f.mu.Unlock()
	return nil
}

func (f *fake) count() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.keys), f.ptrs
}

func testBroker(t *testing.T) (*Broker, *fake, *fake) {
	cfg := &config.Config{DataDir: t.TempDir(), IdleTimeout: config.Duration(time.Second),
		AgentLease: config.Duration(time.Minute)}
	log, _ := audit.Open("")
	b := &Broker{cfg: cfg, audit: log, hosts: map[string]*Host{}}
	a := &fake{name: "amt"}
	h := &Host{Name: "alpha", console: a, amtSession: newSession("alpha/amt", a, time.Second)}
	b.hosts["alpha"], b.order = h, []string{"alpha", "beta"}
	b.hosts["beta"] = &Host{Name: "beta"}
	g := &fake{name: "glkvm"}
	b.glkvm, b.glkvmSession = g, newSession("glkvm", g, time.Second)
	return b, a, g
}

var (
	agent  = Actor{Kind: "agent", ID: "bot"}
	agent2 = Actor{Kind: "agent", ID: "other"}
	owner  = Actor{Kind: "owner", ID: "tab-1"}
)

func TestAgentInputAndStop(t *testing.T) {
	b, a, _ := testBroker(t)
	ctx := context.Background()
	if err := b.Key(ctx, "alpha", agent, "enter", 1); err != nil {
		t.Fatalf("free host: %v", err)
	}
	if n, _ := a.count(); n != 1 {
		t.Fatalf("keys delivered = %d, want 1", n)
	}
	if err := b.Key(ctx, "alpha", agent2, "a", 1); err == nil {
		t.Fatal("second agent got input while first holds control")
	}
	b.Stop(owner)
	if err := b.Key(ctx, "alpha", agent, "a", 1); !errors.Is(err, ErrStopped) {
		t.Fatalf("stopped agent: err=%v", err)
	}
	if err := b.Power(ctx, "alpha", agent, "off"); !errors.Is(err, ErrNoPower) && !errors.Is(err, ErrStopped) {
		t.Fatalf("stopped agent power: %v", err)
	}
	if err := b.ClearStop(agent); !errors.Is(err, ErrOwnerOnly) {
		t.Fatalf("agent cleared stop: %v", err)
	}
	if n, _ := a.count(); n != 1 {
		t.Fatalf("keys after stop = %d, want 1", n)
	}
	if err := b.ClearStop(owner); err != nil {
		t.Fatal(err)
	}
	if err := b.Key(ctx, "alpha", agent, "a", 1); err != nil {
		t.Fatalf("after clear: %v", err)
	}
}

func TestStopAbandonsSequence(t *testing.T) {
	b, a, _ := testBroker(t)
	ctx := context.Background()
	done := make(chan error, 1)
	go func() { done <- b.Type(ctx, "alpha", agent, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") }()
	time.Sleep(300 * time.Millisecond)
	b.Stop(owner)
	err := <-done
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("type during stop: %v", err)
	}
	if n, _ := a.count(); n >= 40 {
		t.Fatalf("all %d keys went out despite stop", n)
	}
}

func TestOwnerTakeControl(t *testing.T) {
	b, _, _ := testBroker(t)
	ctx := context.Background()
	if err := b.Key(ctx, "alpha", agent, "a", 1); err != nil {
		t.Fatal(err)
	}
	if err := b.TakeControl("alpha", agent); !errors.Is(err, ErrOwnerOnly) {
		t.Fatalf("agent take: %v", err)
	}
	if err := b.TakeControl("alpha", owner); err != nil {
		t.Fatal(err)
	}
	if err := b.Key(ctx, "alpha", agent, "a", 1); !errors.Is(err, ErrOwnerControl) {
		t.Fatalf("agent while owner holds: %v", err)
	}
}

// pipe gives rfb.Serve one end and the test client the other.
func viewer(t *testing.T, b *Broker, host string, a Actor) (*rfb.Client, func()) {
	srv, cli := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	go b.ServeViewer(ctx, host, a, srv)
	c, err := rfb.Dial(cli, []int32{16, 0, -223})
	if err != nil {
		t.Fatal(err)
	}
	return c, func() { cancel(); cli.Close(); srv.Close() }
}

func TestLateViewerFullFrameAndViewOnly(t *testing.T) {
	b, a, _ := testBroker(t)
	ctx := context.Background()
	// An agent holds the session first.
	if err := b.Key(ctx, "alpha", agent, "a", 1); err != nil {
		t.Fatal(err)
	}
	c, closeFn := viewer(t, b, "alpha", Actor{Kind: "owner", ID: "late"})
	defer closeFn()
	if err := c.Request(false); err != nil {
		t.Fatal(err)
	}
	covered, err := c.ReadUpdate()
	if err != nil {
		t.Fatal(err)
	}
	if covered != 320*200 || c.W != 320 || c.H != 200 {
		t.Fatalf("late viewer got %d px of %dx%d", covered, c.W, c.H)
	}
	if p := c.Pix[(10*320+20)*4:]; p[0] != 20 || p[1] != 10 || p[2] != 20^10 {
		t.Fatalf("pixel mismatch: %v", p[:3])
	}
	// View-only: the viewer's input must not reach the backend.
	keys, ptrs := a.count()
	c.Key('x', true)
	c.Key('x', false)
	c.Pointer(5, 5, 1)
	c.Request(true) // round trip so the server has read the events
	time.Sleep(100 * time.Millisecond)
	if k, p := a.count(); k != keys || p != ptrs {
		t.Fatalf("view-only input reached the host: keys %d->%d ptrs %d->%d", keys, k, ptrs, p)
	}
	// After taking control (agent preempted) the same viewer's input goes through.
	if err := b.TakeControl("alpha", Actor{Kind: "owner", ID: "late"}); err != nil {
		t.Fatal(err)
	}
	c.Key('y', true)
	c.Key('y', false)
	time.Sleep(100 * time.Millisecond)
	if k, _ := a.count(); k != keys+1 {
		t.Fatalf("controlling viewer key not delivered: %d", k-keys)
	}
}

func TestGLKVMGuard(t *testing.T) {
	b, _, g := testBroker(t)
	ctx := context.Background()
	if err := b.Key(ctx, "beta", agent, "a", 1); !errors.Is(err, ErrNoConsole) {
		t.Fatalf("unattached: %v", err)
	}
	if err := b.AttachGLKVM("beta", agent); !errors.Is(err, ErrOwnerOnly) {
		t.Fatalf("agent attach: %v", err)
	}
	if err := b.AttachGLKVM("beta", owner); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := b.Screenshot(ctx, "beta", agent); err != nil {
		t.Fatalf("unconfirmed screenshot should work: %v", err)
	}
	if err := b.Key(ctx, "beta", agent, "a", 1); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("unconfirmed input: %v", err)
	}
	if err := b.ConfirmGLKVM("beta", agent); !errors.Is(err, ErrOwnerOnly) {
		t.Fatalf("agent confirm: %v", err)
	}
	if err := b.ConfirmGLKVM("beta", owner); err != nil {
		t.Fatal(err)
	}
	if err := b.Key(ctx, "beta", agent, "a", 1); err != nil {
		t.Fatalf("confirmed input: %v", err)
	}
	if n, _ := g.count(); n != 1 {
		t.Fatalf("glkvm keys = %d", n)
	}
}

func TestGLKVMRecordSurvivesRestart(t *testing.T) {
	b, _, _ := testBroker(t)
	if err := b.AttachGLKVM("beta", owner); err != nil {
		t.Fatal(err)
	}
	if err := b.ConfirmGLKVM("beta", owner); err != nil {
		t.Fatal(err)
	}
	b2, _, _ := testBroker(t)
	b2.cfg = b.cfg // same data dir
	b2.loadState()
	if b2.glkvmHost != "beta" || !b2.glkvmOK {
		t.Fatalf("after restart: host=%q confirmed=%v", b2.glkvmHost, b2.glkvmOK)
	}
}
