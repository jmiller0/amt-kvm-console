package broker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jmiller0/amt-kvm-console/internal/fb"
)

// Backend is one way to see and drive a host's console.
type Backend interface {
	Name() string
	// Run holds one upstream session, keeping f current, until ctx ends or it drops.
	Run(ctx context.Context, f *fb.Framebuffer) error
	Key(sym uint32, down bool) error
	Pointer(x, y int, mask uint8) error
}

// Typer is implemented by backends with a native text-entry path.
type Typer interface {
	TypeText(ctx context.Context, text string) error
}

// Session owns the single upstream connection for one backend. It runs while
// anyone holds a reference, plus an idle grace period.
type Session struct {
	label   string
	backend Backend
	idle    time.Duration

	mu        sync.Mutex
	fb        *fb.Framebuffer
	refs      int
	viewers   int
	cancel    context.CancelFunc
	done      chan struct{} // closed when the running session is killed
	timer     *time.Timer
	lastErr   string
	errAt     time.Time
	connected bool
	starts    int
}

func newSession(label string, b Backend, idle time.Duration) *Session {
	return &Session{label: label, backend: b, idle: idle, fb: fb.New(), done: make(chan struct{})}
}

// Acquire keeps the session running until release is called.
func (s *Session) Acquire(viewer bool) (f *fb.Framebuffer, done <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refs++
	if viewer {
		s.viewers++
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		go s.supervise(ctx, s.fb)
	}
	var once sync.Once
	return s.fb, s.done, func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.refs--
			if viewer {
				s.viewers--
			}
			if s.refs == 0 && s.cancel != nil {
				s.timer = time.AfterFunc(s.idle, s.stopIfIdle)
			}
		})
	}
}

func (s *Session) stopIfIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refs == 0 {
		s.killLocked()
	}
}

// Kill ends the upstream session now and starts any later one on a fresh
// framebuffer. Holders see done close and must reacquire.
func (s *Session) Kill() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killLocked()
}

func (s *Session) killLocked() {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	close(s.done)
	s.done = make(chan struct{})
	s.fb = fb.New()
	s.connected = false
	s.refs, s.viewers = 0, 0
}

func (s *Session) supervise(ctx context.Context, f *fb.Framebuffer) {
	delay := 2 * time.Second
	for {
		s.mu.Lock()
		s.starts++
		s.mu.Unlock()
		started := time.Now()
		ready, readyCh := f.Ready()
		_ = ready
		go func() {
			select {
			case <-readyCh:
				s.mu.Lock()
				s.connected, s.lastErr = true, ""
				s.mu.Unlock()
			case <-ctx.Done():
			}
		}()
		err := s.backend.Run(ctx, f)
		s.mu.Lock()
		s.connected = false
		if ctx.Err() == nil && err != nil {
			s.lastErr, s.errAt = err.Error(), time.Now()
		}
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		slog.Warn("console session ended", "session", s.label, "err", err)
		if time.Since(started) > time.Minute {
			delay = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, 15*time.Second)
	}
}

// WaitReady acquires the session and waits for a full frame.
func (s *Session) WaitReady(ctx context.Context, timeout time.Duration) (*fb.Framebuffer, func(), error) {
	f, done, release := s.Acquire(false)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		ready, ch := f.Ready()
		if ready {
			return f, release, nil
		}
		select {
		case <-ch:
		case <-done:
			release()
			return nil, nil, errors.New("session was restarted")
		case <-ctx.Done():
			release()
			s.mu.Lock()
			last := s.lastErr
			s.mu.Unlock()
			if last != "" {
				return nil, nil, fmt.Errorf("%s console not ready: %s", s.label, last)
			}
			return nil, nil, fmt.Errorf("%s console not ready after %s", s.label, timeout)
		}
	}
}

// SessionStatus is what the UI and API show.
type SessionStatus struct {
	Backend   string    `json:"backend"`
	Active    bool      `json:"active"`
	Connected bool      `json:"connected"`
	Viewers   int       `json:"viewers"`
	Refs      int       `json:"refs"`
	Width     int       `json:"width,omitempty"`
	Height    int       `json:"height,omitempty"`
	LastError string    `json:"last_error,omitempty"`
	ErrorAt   time.Time `json:"error_at,omitempty"`
}

func (s *Session) status() SessionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, h, _ := s.fb.Size()
	return SessionStatus{Backend: s.backend.Name(), Active: s.cancel != nil, Connected: s.connected,
		Viewers: s.viewers, Refs: s.refs, Width: w, Height: h, LastError: s.lastErr, ErrorAt: s.errAt}
}
