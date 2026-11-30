package amt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jmiller0/amt-kvm-console/internal/fb"
)

// KVM is the one upstream RFB client for a host. It decodes AMT's frames into
// a framebuffer that any number of viewers read from.
type KVM struct {
	Dialer   *Dialer
	Username string
	Password string

	mu     sync.Mutex
	stream *Stream
	w, h   int

	// noRLE is set after an RLE decode error, so later sessions use raw only.
	noRLE atomic.Bool
}

var (
	lut5 [32]byte
	lut6 [64]byte
)

func init() {
	for i := range lut5 {
		lut5[i] = byte(i * 255 / 31)
	}
	for i := range lut6 {
		lut6[i] = byte(i * 255 / 63)
	}
}

// Name identifies the backend.
func (k *KVM) Name() string { return "amt" }

// Run holds one KVM session until ctx ends or AMT drops it.
func (k *KVM) Run(ctx context.Context, f *fb.Framebuffer) error {
	s, err := OpenKVM(ctx, k.Dialer, k.Username, k.Password)
	if err != nil {
		return err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, func() { s.conn.Close() })
	defer stop()
	defer func() {
		k.mu.Lock()
		k.stream = nil
		k.mu.Unlock()
		f.SetNotReady()
	}()

	r := s.Reader()
	buf := make([]byte, 64)
	if _, err := io.ReadFull(r, buf[:12]); err != nil {
		return fmt.Errorf("RFB version: %w", err)
	}
	if err := s.Write([]byte("RFB 003.008\n")); err != nil {
		return err
	}
	if _, err := io.ReadFull(r, buf[:1]); err != nil {
		return err
	}
	if n := int(buf[0]); n == 0 {
		return errors.New("AMT refused RFB session")
	} else if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
		return err
	}
	if err := s.Write([]byte{1}); err != nil { // security None: AMT already authenticated
		return err
	}
	if _, err := io.ReadFull(r, buf[:4]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(buf) != 0 {
		return errors.New("AMT rejected RFB security")
	}
	if err := s.Write([]byte{1}); err != nil { // ClientInit, shared
		return err
	}
	if _, err := io.ReadFull(r, buf[:24]); err != nil {
		return err
	}
	w, h := int(binary.BigEndian.Uint16(buf[0:])), int(binary.BigEndian.Uint16(buf[2:]))
	if _, err := io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint32(buf[20:]))); err != nil {
		return err
	}
	// AMT KVM drops 32 bpp requests: RGB565 little endian, raw encoding.
	pf := []byte{0, 0, 0, 0, 16, 16, 0, 1, 0, 31, 0, 63, 0, 31, 11, 5, 0, 0, 0, 0}
	if err := s.Write(pf); err != nil {
		return err
	}
	// SetEncodings: RLE (16) when allowed, raw (AMT needs it listed), DesktopSize.
	encs := []int32{0, -223}
	if !k.noRLE.Load() {
		encs = append([]int32{encRLE}, encs...)
	}
	m := binary.BigEndian.AppendUint16([]byte{2, 0}, uint16(len(encs)))
	for _, e := range encs {
		m = binary.BigEndian.AppendUint32(m, uint32(e))
	}
	if err := s.Write(m); err != nil {
		return err
	}
	var rle rleDecoder
	defer rle.Close()
	var zbuf []byte
	f.Resize(w, h)
	k.mu.Lock()
	k.stream, k.w, k.h = s, w, h
	k.mu.Unlock()
	if err := k.request(s, false, w, h); err != nil {
		return err
	}

	var px []byte
	var tile []uint16
	// Monitor chooser: watched for the first minutes of a session only, where AMT shows it.
	sessStart := time.Now()
	var lastLook, lastPress time.Time
	presses := 0
	for {
		if _, err := io.ReadFull(r, buf[:1]); err != nil {
			return fmt.Errorf("session ended: %w", err)
		}
		switch buf[0] {
		case 0: // FramebufferUpdate
			if _, err := io.ReadFull(r, buf[:3]); err != nil {
				return err
			}
			rects := int(binary.BigEndian.Uint16(buf[1:]))
			start := time.Now()
			// Viewers hear about this update once it is complete, not tile by tile.
			f.BeginBatch()
			sized := false
			for i := 0; i < rects; i++ {
				if _, err := io.ReadFull(r, buf[:12]); err != nil {
					f.EndBatch()
					return err
				}
				x, y := int(binary.BigEndian.Uint16(buf[0:])), int(binary.BigEndian.Uint16(buf[2:]))
				rw, rh := int(binary.BigEndian.Uint16(buf[4:])), int(binary.BigEndian.Uint16(buf[6:]))
				enc := int32(binary.BigEndian.Uint32(buf[8:]))
				switch enc {
				case 0:
					n := rw * rh * 2
					if cap(px) < n {
						px = make([]byte, n)
					}
					px = px[:n]
					if _, err := io.ReadFull(r, px); err != nil {
						f.EndBatch()
						return err
					}
					if cap(tile) < rw*rh {
						tile = make([]uint16, rw*rh)
					}
					tile = tile[:rw*rh]
					for i := range tile {
						tile[i] = binary.LittleEndian.Uint16(px[2*i:])
					}
					put565(f, x, y, rw, rh, tile)
				case encRLE:
					if _, err := io.ReadFull(r, buf[:4]); err != nil {
						f.EndBatch()
						return err
					}
					n := int(binary.BigEndian.Uint32(buf[:4]))
					if n > 1<<20 {
						f.EndBatch()
						return fmt.Errorf("RLE rectangle of %d bytes", n)
					}
					if cap(zbuf) < n {
						zbuf = make([]byte, n)
					}
					zbuf = zbuf[:n]
					if _, err := io.ReadFull(r, zbuf); err != nil {
						f.EndBatch()
						return err
					}
					t, err := rle.decode(zbuf, rw, rh)
					if err != nil {
						f.EndBatch()
						k.noRLE.Store(true)
						slog.Warn("AMT RLE decode failed; next session uses raw encoding", "err", err,
							"rect", fmt.Sprintf("%dx%d@%d,%d", rw, rh, x, y), "len", n, "head", fmt.Sprintf("% x", zbuf[:min(n, 16)]))
						return fmt.Errorf("RLE decode: %w", err)
					}
					put565(f, x, y, rw, rh, t)
				case -223: // DesktopSize
					sized = true
					w, h = rw, rh
					f.Resize(w, h)
					k.mu.Lock()
					k.w, k.h = w, h
					k.mu.Unlock()
				default:
					f.EndBatch()
					return fmt.Errorf("unexpected RFB encoding %d", enc)
				}
			}
			f.EndBatch()
			if sized {
				// After DesktopSize AMT sends pixels only for a fresh full request
				// (MeshCommander does the same); the frame is not ready yet.
				if err := k.request(s, false, w, h); err != nil {
					return err
				}
				continue
			}
			f.MarkReady()
			if presses < 3 && time.Since(sessStart) < 3*time.Minute && time.Since(lastLook) >= time.Second {
				lastLook = time.Now()
				hit := false
				f.Read(func(pix []byte, w, h int) { hit = isChooser(pix, w, h) })
				if hit && time.Since(lastPress) >= 3*time.Second {
					lastPress = time.Now()
					presses++
					slog.Info("AMT monitor chooser on screen; sending Enter to finish the session", "press", presses, "amt", k.Dialer.ServerName)
					for _, down := range []bool{true, false} {
						if err := k.Key(keyReturn, down); err != nil {
							return err
						}
					}
				}
			}
			// Pace requests a little so an idle screen does not spin.
			if d := 40*time.Millisecond - time.Since(start); d > 0 {
				select {
				case <-time.After(d):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if err := k.request(s, true, w, h); err != nil {
				return err
			}
		case 1: // SetColourMapEntries
			if _, err := io.ReadFull(r, buf[:5]); err != nil {
				return err
			}
			if _, err := io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint16(buf[3:]))*6); err != nil {
				return err
			}
		case 2: // Bell
		case 3: // ServerCutText
			if _, err := io.ReadFull(r, buf[:7]); err != nil {
				return err
			}
			if _, err := io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint32(buf[3:]))); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected RFB message %d", buf[0])
		}
	}
}

// put565 writes a w x h block of RGB565 pixels at (x, y).
func put565(f *fb.Framebuffer, x, y, w, h int, px []uint16) {
	f.Update(image.Rect(x, y, x+w, y+h), func(pix []byte, stride int) {
		if x+w > stride/4 || (y+h)*stride > len(pix) {
			return
		}
		for row := 0; row < h; row++ {
			src := px[row*w : (row+1)*w]
			dst := pix[(y+row)*stride+x*4:]
			for c, v := range src {
				d := dst[c*4 : c*4+4]
				d[0], d[1], d[2], d[3] = lut5[v>>11&31], lut6[v>>5&63], lut5[v&31], 0xFF
			}
		}
	})
}

func (k *KVM) request(s *Stream, incremental bool, w, h int) error {
	m := make([]byte, 10)
	m[0] = 3
	if incremental {
		m[1] = 1
	}
	binary.BigEndian.PutUint16(m[6:], uint16(w))
	binary.BigEndian.PutUint16(m[8:], uint16(h))
	return s.Write(m)
}

func (k *KVM) current() (*Stream, int, int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stream == nil {
		return nil, 0, 0, errors.New("KVM session not connected")
	}
	return k.stream, k.w, k.h, nil
}

// Key sends an RFB KeyEvent.
func (k *KVM) Key(sym uint32, down bool) error {
	s, _, _, err := k.current()
	if err != nil {
		return err
	}
	m := []byte{4, 0, 0, 0, 0, 0, 0, 0}
	if down {
		m[1] = 1
	}
	binary.BigEndian.PutUint32(m[4:], sym)
	return s.Write(m)
}

// Pointer sends an RFB PointerEvent.
func (k *KVM) Pointer(x, y int, mask uint8) error {
	s, w, h, err := k.current()
	if err != nil {
		return err
	}
	x, y = clamp(x, 0, w-1), clamp(y, 0, h-1)
	m := []byte{5, mask, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(m[2:], uint16(x))
	binary.BigEndian.PutUint16(m[4:], uint16(y))
	return s.Write(m)
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
