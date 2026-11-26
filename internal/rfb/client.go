package rfb

import (
	"bufio"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Client is a minimal RFB viewer used by tests and the rfbprobe tool. It
// requests the Native pixel format and decodes raw and ZRLE (solid/raw tiles).
type Client struct {
	rw   io.ReadWriter
	r    *bufio.Reader
	W, H int
	Pix  []byte // RGBX
	Name string
	zr   io.ReadCloser
	zsrc *chunkReader
}

type chunkReader struct{ buf []byte }

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// ReadByte keeps flate from wrapping the source in a read-ahead buffer.
func (c *chunkReader) ReadByte() (byte, error) {
	if len(c.buf) == 0 {
		return 0, io.EOF
	}
	b := c.buf[0]
	c.buf = c.buf[1:]
	return b, nil
}

// Dial performs the RFB 3.8 handshake (security None) and asks for encodings.
func Dial(rw io.ReadWriter, encodings []int32) (*Client, error) {
	c := &Client{rw: rw, r: bufio.NewReader(rw)}
	b := make([]byte, 24)
	if _, err := io.ReadFull(c.r, b[:12]); err != nil {
		return nil, err
	}
	if _, err := rw.Write([]byte("RFB 003.008\n")); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(c.r, b[:1]); err != nil {
		return nil, err
	}
	types := make([]byte, b[0])
	if _, err := io.ReadFull(c.r, types); err != nil {
		return nil, err
	}
	if _, err := rw.Write([]byte{1}); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(c.r, b[:4]); err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint32(b) != 0 {
		return nil, errors.New("security failed")
	}
	if _, err := rw.Write([]byte{1}); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(c.r, b[:24]); err != nil {
		return nil, err
	}
	c.W, c.H = int(binary.BigEndian.Uint16(b)), int(binary.BigEndian.Uint16(b[2:]))
	name := make([]byte, binary.BigEndian.Uint32(b[20:]))
	if _, err := io.ReadFull(c.r, name); err != nil {
		return nil, err
	}
	c.Name = string(name)
	c.Pix = make([]byte, c.W*c.H*4)
	pf := append([]byte{0, 0, 0, 0}, Native.bytes()...)
	if _, err := rw.Write(pf); err != nil {
		return nil, err
	}
	m := []byte{2, 0}
	m = binary.BigEndian.AppendUint16(m, uint16(len(encodings)))
	for _, e := range encodings {
		m = binary.BigEndian.AppendUint32(m, uint32(e))
	}
	_, err := rw.Write(m)
	return c, err
}

// Request sends a FramebufferUpdateRequest for the whole screen.
func (c *Client) Request(incremental bool) error {
	m := []byte{3, 0, 0, 0, 0, 0}
	if incremental {
		m[1] = 1
	}
	m = binary.BigEndian.AppendUint16(m, uint16(c.W))
	m = binary.BigEndian.AppendUint16(m, uint16(c.H))
	_, err := c.rw.Write(m)
	return err
}

// Key sends a KeyEvent.
func (c *Client) Key(sym uint32, down bool) error {
	m := []byte{4, 0, 0, 0}
	if down {
		m[1] = 1
	}
	_, err := c.rw.Write(binary.BigEndian.AppendUint32(m, sym))
	return err
}

// Pointer sends a PointerEvent.
func (c *Client) Pointer(x, y int, mask uint8) error {
	m := []byte{5, mask}
	m = binary.BigEndian.AppendUint16(m, uint16(x))
	m = binary.BigEndian.AppendUint16(m, uint16(y))
	_, err := c.rw.Write(m)
	return err
}

// ReadUpdate reads one FramebufferUpdate and returns the pixels it covered.
func (c *Client) ReadUpdate() (covered int, err error) {
	b := make([]byte, 12)
	for {
		if _, err := io.ReadFull(c.r, b[:1]); err != nil {
			return 0, err
		}
		if b[0] == 0 {
			break
		}
		return 0, fmt.Errorf("unexpected server message %d", b[0])
	}
	if _, err := io.ReadFull(c.r, b[:3]); err != nil {
		return 0, err
	}
	n := int(binary.BigEndian.Uint16(b[1:]))
	for i := 0; i < n; i++ {
		if _, err := io.ReadFull(c.r, b[:12]); err != nil {
			return covered, err
		}
		x, y := int(binary.BigEndian.Uint16(b)), int(binary.BigEndian.Uint16(b[2:]))
		w, h := int(binary.BigEndian.Uint16(b[4:])), int(binary.BigEndian.Uint16(b[6:]))
		switch enc := int32(binary.BigEndian.Uint32(b[8:])); enc {
		case encDesktopSize:
			c.W, c.H = w, h
			c.Pix = make([]byte, w*h*4)
		case encRaw:
			row := make([]byte, w*4)
			for yy := y; yy < y+h; yy++ {
				if _, err := io.ReadFull(c.r, row); err != nil {
					return covered, err
				}
				copy(c.Pix[(yy*c.W+x)*4:], row)
			}
			covered += w * h
		case encZRLE:
			if err := c.zrle(x, y, w, h); err != nil {
				return covered, err
			}
			covered += w * h
		default:
			return covered, fmt.Errorf("unsupported encoding %d", enc)
		}
	}
	return covered, nil
}

func (c *Client) zrle(x, y, w, h int) error {
	lb := make([]byte, 4)
	if _, err := io.ReadFull(c.r, lb); err != nil {
		return err
	}
	data := make([]byte, binary.BigEndian.Uint32(lb))
	if _, err := io.ReadFull(c.r, data); err != nil {
		return err
	}
	if c.zr == nil {
		c.zsrc = &chunkReader{buf: data}
		zr, err := zlib.NewReader(c.zsrc)
		if err != nil {
			return err
		}
		c.zr = zr
	} else {
		c.zsrc.buf = data
	}
	px := make([]byte, 3)
	sub := make([]byte, 1)
	for ty := y; ty < y+h; ty += 64 {
		for tx := x; tx < x+w; tx += 64 {
			tw, th := min(64, x+w-tx), min(64, y+h-ty)
			if _, err := io.ReadFull(c.zr, sub); err != nil {
				return err
			}
			switch sub[0] {
			case 1:
				if _, err := io.ReadFull(c.zr, px); err != nil {
					return err
				}
				for yy := ty; yy < ty+th; yy++ {
					for xx := tx; xx < tx+tw; xx++ {
						o := (yy*c.W + xx) * 4
						c.Pix[o], c.Pix[o+1], c.Pix[o+2], c.Pix[o+3] = px[0], px[1], px[2], 0xFF
					}
				}
			case 0:
				for yy := ty; yy < ty+th; yy++ {
					for xx := tx; xx < tx+tw; xx++ {
						if _, err := io.ReadFull(c.zr, px); err != nil {
							return err
						}
						o := (yy*c.W + xx) * 4
						c.Pix[o], c.Pix[o+1], c.Pix[o+2], c.Pix[o+3] = px[0], px[1], px[2], 0xFF
					}
				}
			default:
				return fmt.Errorf("unsupported ZRLE subencoding %d", sub[0])
			}
		}
	}
	return nil
}
