// Package fb holds one host's decoded screen and tells subscribers which parts changed.
//
// Pixels are stored as RGBX (4 bytes, X = 0xFF), which is both image.RGBA's
// layout and the pixel format noVNC asks for, so neither PNG encoding nor the
// common viewer path needs a conversion.
package fb

import (
	"image"
	"sync"
)

const maxDirty = 32

// Framebuffer is safe for concurrent use.
type Framebuffer struct {
	mu    sync.Mutex
	w, h  int
	pix   []byte
	ready bool
	gen   uint64 // bumps on every resize
	subs  map[*Sub]struct{}
	wait  chan struct{} // closed when ready becomes true
	batch bool          // between BeginBatch and EndBatch: collect dirty areas, notify once
}

// New returns an empty, not-ready framebuffer.
func New() *Framebuffer {
	return &Framebuffer{subs: map[*Sub]struct{}{}, wait: make(chan struct{})}
}

// Sub is one consumer's view of what changed since it last looked.
type Sub struct {
	f       *Framebuffer
	dirty   []image.Rectangle
	resized bool
	C       chan struct{} // receives a token whenever there is something new
}

// Resize discards the screen and starts a new one of w x h (not ready).
func (f *Framebuffer) Resize(w, h int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w == f.w && h == f.h && f.pix != nil {
		return
	}
	f.w, f.h = w, h
	f.pix = make([]byte, w*h*4)
	for i := 3; i < len(f.pix); i += 4 {
		f.pix[i] = 0xFF
	}
	f.gen++
	f.setNotReadyLocked()
	for s := range f.subs {
		s.resized = true
		s.dirty = []image.Rectangle{image.Rect(0, 0, w, h)}
		s.poke()
	}
}

func (f *Framebuffer) setNotReadyLocked() {
	if f.ready {
		f.ready = false
		f.wait = make(chan struct{})
	}
}

// SetNotReady marks the screen stale (upstream dropped); size is kept.
func (f *Framebuffer) SetNotReady() {
	f.mu.Lock()
	f.setNotReadyLocked()
	f.mu.Unlock()
}

// MarkReady records that a complete frame has arrived.
func (f *Framebuffer) MarkReady() {
	f.mu.Lock()
	if !f.ready && f.pix != nil {
		f.ready = true
		close(f.wait)
	}
	f.mu.Unlock()
}

// Ready returns whether a full frame is present and a channel closed once it is.
func (f *Framebuffer) Ready() (bool, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready, f.wait
}

// Size returns the current dimensions and resize generation.
func (f *Framebuffer) Size() (w, h int, gen uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.w, f.h, f.gen
}

// Update lets write fill r (clipped to the screen) under the lock, then marks r dirty.
// write receives the whole pixel slice and its stride.
func (f *Framebuffer) Update(r image.Rectangle, write func(pix []byte, stride int)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r = r.Intersect(image.Rect(0, 0, f.w, f.h))
	if r.Empty() {
		return
	}
	write(f.pix, f.w*4)
	for s := range f.subs {
		s.addDirty(r)
		if !f.batch {
			s.poke()
		}
	}
}

// BeginBatch holds back change notifications until EndBatch, so viewers get
// one whole upstream frame at a time instead of painting it tile by tile.
func (f *Framebuffer) BeginBatch() {
	f.mu.Lock()
	f.batch = true
	f.mu.Unlock()
}

// EndBatch notifies every subscriber that has pending changes.
func (f *Framebuffer) EndBatch() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batch = false
	for s := range f.subs {
		if len(s.dirty) > 0 || s.resized {
			s.poke()
		}
	}
}

// Read calls fn with the pixels under the lock (no copy). fn must not keep them.
func (f *Framebuffer) Read(fn func(pix []byte, w, h int)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.pix, f.w, f.h)
}

// Image returns a copy of the screen as an RGBA image.
func (f *Framebuffer) Image() *image.RGBA {
	f.mu.Lock()
	defer f.mu.Unlock()
	img := image.NewRGBA(image.Rect(0, 0, f.w, f.h))
	copy(img.Pix, f.pix)
	return img
}

// Subscribe starts tracking changes; the first look returns the whole screen.
func (f *Framebuffer) Subscribe() *Sub {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &Sub{f: f, C: make(chan struct{}, 1)}
	if f.w > 0 {
		s.dirty = []image.Rectangle{image.Rect(0, 0, f.w, f.h)}
	}
	f.subs[s] = struct{}{}
	return s
}

// Close stops tracking.
func (s *Sub) Close() {
	s.f.mu.Lock()
	delete(s.f.subs, s)
	s.f.mu.Unlock()
}

// Take returns and clears the pending changes.
func (s *Sub) Take() (dirty []image.Rectangle, resized bool) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	dirty, resized = s.dirty, s.resized
	s.dirty, s.resized = nil, false
	return
}

// Pending reports whether Take would return anything.
func (s *Sub) Pending() bool {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	return len(s.dirty) > 0 || s.resized
}

// MarkAll queues the whole screen (a non-incremental request).
func (s *Sub) MarkAll() {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.w > 0 {
		s.dirty = []image.Rectangle{image.Rect(0, 0, s.f.w, s.f.h)}
	}
}

func (s *Sub) addDirty(r image.Rectangle) {
	for i, d := range s.dirty {
		if r.In(d) {
			return
		}
		if d.In(r) {
			s.dirty[i] = r
			return
		}
	}
	s.dirty = append(s.dirty, r)
	if len(s.dirty) > maxDirty {
		u := s.dirty[0]
		for _, d := range s.dirty[1:] {
			u = u.Union(d)
		}
		s.dirty = []image.Rectangle{u}
	}
}

func (s *Sub) poke() {
	select {
	case s.C <- struct{}{}:
	default:
	}
}
