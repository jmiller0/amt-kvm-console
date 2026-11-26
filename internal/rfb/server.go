// Package rfb serves a framebuffer to one viewer (noVNC) as an RFB 3.8 server.
//
// Every viewer gets its own negotiation, pixel format and dirty tracking, so a
// viewer that joins late gets a full frame from the broker's framebuffer
// instead of whatever bytes happen to be flowing from the upstream session.
package rfb

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"sync"

	"github.com/jmiller0/amt-kvm-console/internal/fb"
)

// Input receives the viewer's keyboard and pointer events. The receiver
// decides whether the viewer is allowed to control the host.
type Input interface {
	Key(sym uint32, down bool)
	Pointer(x, y int, mask uint8)
}

// PixelFormat is the RFB PIXEL_FORMAT structure.
type PixelFormat struct {
	BPP, Depth             uint8
	BigEndian, TrueColour  bool
	RMax, GMax, BMax       uint16
	RShift, GShift, BShift uint8
}

// Native is RGBX in memory: what fb stores and what noVNC requests.
var Native = PixelFormat{32, 24, false, true, 255, 255, 255, 0, 8, 16}

func (p PixelFormat) bytes() []byte {
	b := make([]byte, 16)
	b[0], b[1] = p.BPP, p.Depth
	if p.BigEndian {
		b[2] = 1
	}
	if p.TrueColour {
		b[3] = 1
	}
	binary.BigEndian.PutUint16(b[4:], p.RMax)
	binary.BigEndian.PutUint16(b[6:], p.GMax)
	binary.BigEndian.PutUint16(b[8:], p.BMax)
	b[10], b[11], b[12] = p.RShift, p.GShift, p.BShift
	return b
}

func parsePF(b []byte) PixelFormat {
	return PixelFormat{
		BPP: b[0], Depth: b[1], BigEndian: b[2] != 0, TrueColour: b[3] != 0,
		RMax: binary.BigEndian.Uint16(b[4:]), GMax: binary.BigEndian.Uint16(b[6:]), BMax: binary.BigEndian.Uint16(b[8:]),
		RShift: b[10], GShift: b[11], BShift: b[12],
	}
}

const (
	encRaw         = 0
	encZRLE        = 16
	encDesktopSize = -223
)

type conn struct {
	rw   io.ReadWriter
	r    *bufio.Reader
	f    *fb.Framebuffer
	in   Input
	name string

	mu        sync.Mutex
	pf        PixelFormat
	encodings map[int32]bool
	reqCh     chan bool // FramebufferUpdateRequest: incremental flag

	zbuf bytes.Buffer
	zw   *zlib.Writer
}

// Serve runs the RFB protocol on rw until ctx ends, the viewer leaves or a
// protocol error occurs. f must already hold a frame (callers wait for Ready).
func Serve(ctx context.Context, rw io.ReadWriter, f *fb.Framebuffer, name string, in Input) error {
	c := &conn{rw: rw, r: bufio.NewReader(rw), f: f, in: in, name: name, pf: Native,
		encodings: map[int32]bool{}, reqCh: make(chan bool, 8)}
	if err := c.handshake(); err != nil {
		return err
	}
	sub := f.Subscribe()
	defer sub.Close()
	errCh := make(chan error, 1)
	go func() { errCh <- c.readLoop() }()
	return c.writeLoop(ctx, sub, errCh)
}

func (c *conn) handshake() error {
	if _, err := c.rw.Write([]byte("RFB 003.008\n")); err != nil {
		return err
	}
	v := make([]byte, 12)
	if _, err := io.ReadFull(c.r, v); err != nil {
		return err
	}
	var minor int
	if _, err := fmt.Sscanf(string(v), "RFB 003.%03d\n", &minor); err != nil {
		return fmt.Errorf("bad client version %q", v)
	}
	if minor >= 7 {
		// Security: None. The viewer was authenticated by the HTTP layer.
		if _, err := c.rw.Write([]byte{1, 1}); err != nil {
			return err
		}
		t := make([]byte, 1)
		if _, err := io.ReadFull(c.r, t); err != nil {
			return err
		}
		if t[0] != 1 {
			return fmt.Errorf("client chose security type %d", t[0])
		}
		if minor >= 8 {
			if _, err := c.rw.Write([]byte{0, 0, 0, 0}); err != nil {
				return err
			}
		}
	} else if _, err := c.rw.Write([]byte{0, 0, 0, 1}); err != nil {
		return err
	}
	shared := make([]byte, 1)
	if _, err := io.ReadFull(c.r, shared); err != nil {
		return err
	}
	w, h, _ := c.f.Size()
	init := make([]byte, 4, 24+len(c.name))
	binary.BigEndian.PutUint16(init[0:], uint16(w))
	binary.BigEndian.PutUint16(init[2:], uint16(h))
	init = append(init, Native.bytes()...)
	init = binary.BigEndian.AppendUint32(init, uint32(len(c.name)))
	init = append(init, c.name...)
	_, err := c.rw.Write(init)
	return err
}

func (c *conn) readLoop() error {
	b := make([]byte, 20)
	for {
		if _, err := io.ReadFull(c.r, b[:1]); err != nil {
			return err
		}
		switch b[0] {
		case 0: // SetPixelFormat
			if _, err := io.ReadFull(c.r, b[:19]); err != nil {
				return err
			}
			pf := parsePF(b[3:19])
			if !pf.TrueColour || (pf.BPP != 8 && pf.BPP != 16 && pf.BPP != 32) {
				return errors.New("viewer asked for an unsupported pixel format")
			}
			c.mu.Lock()
			c.pf = pf
			c.mu.Unlock()
		case 2: // SetEncodings
			if _, err := io.ReadFull(c.r, b[:3]); err != nil {
				return err
			}
			n := int(binary.BigEndian.Uint16(b[1:]))
			encs := map[int32]bool{}
			for i := 0; i < n; i++ {
				if _, err := io.ReadFull(c.r, b[:4]); err != nil {
					return err
				}
				encs[int32(binary.BigEndian.Uint32(b))] = true
			}
			c.mu.Lock()
			c.encodings = encs
			c.mu.Unlock()
		case 3: // FramebufferUpdateRequest
			if _, err := io.ReadFull(c.r, b[:9]); err != nil {
				return err
			}
			select {
			case c.reqCh <- b[0] != 0:
			default: // writer is behind; it will send everything pending anyway
			}
		case 4: // KeyEvent
			if _, err := io.ReadFull(c.r, b[:7]); err != nil {
				return err
			}
			c.in.Key(binary.BigEndian.Uint32(b[3:]), b[0] != 0)
		case 5: // PointerEvent
			if _, err := io.ReadFull(c.r, b[:5]); err != nil {
				return err
			}
			c.in.Pointer(int(binary.BigEndian.Uint16(b[1:])), int(binary.BigEndian.Uint16(b[3:])), b[0])
		case 6: // ClientCutText: ignored
			if _, err := io.ReadFull(c.r, b[:7]); err != nil {
				return err
			}
			n := binary.BigEndian.Uint32(b[3:])
			if n > 1<<20 {
				return errors.New("cut text too large")
			}
			if _, err := io.CopyN(io.Discard, c.r, int64(n)); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported RFB client message %d", b[0])
		}
	}
}

func (c *conn) writeLoop(ctx context.Context, sub *fb.Sub, errCh <-chan error) error {
	pending := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errCh:
			return err
		case inc := <-c.reqCh:
			if !inc {
				sub.MarkAll()
			}
			pending = true
		case <-sub.C:
		}
		if !pending || !sub.Pending() {
			continue
		}
		dirty, resized := sub.Take()
		if resized {
			c.mu.Lock()
			ok := c.encodings[encDesktopSize]
			c.mu.Unlock()
			if !ok {
				return errors.New("screen size changed and the viewer cannot resize")
			}
		}
		if err := c.sendUpdate(dirty, resized); err != nil {
			return err
		}
		pending = false
	}
}

func (c *conn) sendUpdate(dirty []image.Rectangle, resized bool) error {
	c.mu.Lock()
	pf, zrle := c.pf, c.encodings[encZRLE]
	c.mu.Unlock()
	zrle = zrle && pf == Native

	// Copy the changed pixels out under the lock, encode without it.
	type piece struct {
		r   image.Rectangle
		pix []byte
	}
	var pieces []piece
	var fw, fh int
	c.f.Read(func(pix []byte, w, h int) {
		fw, fh = w, h
		if resized {
			dirty = []image.Rectangle{image.Rect(0, 0, w, h)}
		}
		for _, r := range dirty {
			r = r.Intersect(image.Rect(0, 0, w, h))
			if r.Empty() {
				continue
			}
			buf := make([]byte, r.Dx()*r.Dy()*4)
			for y := r.Min.Y; y < r.Max.Y; y++ {
				copy(buf[(y-r.Min.Y)*r.Dx()*4:], pix[y*w*4+r.Min.X*4:y*w*4+r.Max.X*4])
			}
			pieces = append(pieces, piece{r, buf})
		}
	})
	var out bytes.Buffer
	n := len(pieces)
	if resized {
		n++
	}
	out.Write([]byte{0, 0})
	out.Write(binary.BigEndian.AppendUint16(nil, uint16(n)))
	if resized {
		out.Write(rectHeader(0, 0, fw, fh, encDesktopSize))
	}
	for _, p := range pieces {
		local := p.r.Sub(p.r.Min)
		if zrle {
			out.Write(rectHeader(p.r.Min.X, p.r.Min.Y, p.r.Dx(), p.r.Dy(), encZRLE))
			c.encodeZRLE(&out, p.pix, p.r.Dx()*4, local)
		} else {
			out.Write(rectHeader(p.r.Min.X, p.r.Min.Y, p.r.Dx(), p.r.Dy(), encRaw))
			encodeRaw(&out, p.pix, p.r.Dx()*4, local, pf)
		}
	}
	_, err := c.rw.Write(out.Bytes())
	return err
}

func rectHeader(x, y, w, h int, enc int32) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b[0:], uint16(x))
	binary.BigEndian.PutUint16(b[2:], uint16(y))
	binary.BigEndian.PutUint16(b[4:], uint16(w))
	binary.BigEndian.PutUint16(b[6:], uint16(h))
	binary.BigEndian.PutUint32(b[8:], uint32(enc))
	return b
}

func encodeRaw(out *bytes.Buffer, pix []byte, stride int, r image.Rectangle, pf PixelFormat) {
	bpp := int(pf.BPP / 8)
	px := make([]byte, 4)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		row := pix[y*stride:]
		if pf == Native {
			out.Write(row[r.Min.X*4 : r.Max.X*4])
			continue
		}
		for x := r.Min.X; x < r.Max.X; x++ {
			p := row[x*4:]
			v := uint32(p[0])*uint32(pf.RMax)/255<<pf.RShift |
				uint32(p[1])*uint32(pf.GMax)/255<<pf.GShift |
				uint32(p[2])*uint32(pf.BMax)/255<<pf.BShift
			switch bpp {
			case 1:
				px[0] = byte(v)
			case 2:
				if pf.BigEndian {
					binary.BigEndian.PutUint16(px, uint16(v))
				} else {
					binary.LittleEndian.PutUint16(px, uint16(v))
				}
			default:
				if pf.BigEndian {
					binary.BigEndian.PutUint32(px, v)
				} else {
					binary.LittleEndian.PutUint32(px, v)
				}
			}
			out.Write(px[:bpp])
		}
	}
}

// encodeZRLE writes one ZRLE rectangle for the Native pixel format, where a
// CPIXEL is the three colour bytes (R, G, B). Tiles are solid or raw.
func (c *conn) encodeZRLE(out *bytes.Buffer, pix []byte, stride int, r image.Rectangle) {
	if c.zw == nil {
		c.zw, _ = zlib.NewWriterLevel(&c.zbuf, zlib.BestSpeed)
	}
	c.zbuf.Reset()
	var plain bytes.Buffer
	for ty := r.Min.Y; ty < r.Max.Y; ty += 64 {
		for tx := r.Min.X; tx < r.Max.X; tx += 64 {
			t := image.Rect(tx, ty, min(tx+64, r.Max.X), min(ty+64, r.Max.Y))
			first := pix[t.Min.Y*stride+t.Min.X*4:]
			solid := true
			for y := t.Min.Y; y < t.Max.Y && solid; y++ {
				row := pix[y*stride:]
				for x := t.Min.X; x < t.Max.X; x++ {
					p := row[x*4:]
					if p[0] != first[0] || p[1] != first[1] || p[2] != first[2] {
						solid = false
						break
					}
				}
			}
			if solid {
				plain.Write([]byte{1, first[0], first[1], first[2]})
				continue
			}
			plain.WriteByte(0)
			for y := t.Min.Y; y < t.Max.Y; y++ {
				row := pix[y*stride:]
				for x := t.Min.X; x < t.Max.X; x++ {
					p := row[x*4:]
					plain.Write(p[:3])
				}
			}
		}
	}
	c.zw.Write(plain.Bytes())
	c.zw.Flush()
	out.Write(binary.BigEndian.AppendUint32(nil, uint32(c.zbuf.Len())))
	out.Write(c.zbuf.Bytes())
}
