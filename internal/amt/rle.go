package amt

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Intel AMT's RLE encoding (16) is ZRLE without the zlib header: every
// rectangle is one tile of at most 64x64, its payload is a chunk of one raw
// deflate stream that lasts the whole session, and a CPIXEL is the 2-byte
// RGB565 pixel. Sub-encodings follow ZRLE: 0 raw, 1 solid, 2-16 packed
// palette, 128 plain RLE, 130-255 palette RLE. Reference: MeshCommander
// amt-desktop-0.0.2.js (_decodeLRE), the client Intel AMT is tested with.
const encRLE = 16

type rleDecoder struct {
	src  *chunkSource
	zr   io.ReadCloser
	tile []uint16
	b    [4]byte
}

// chunkSource feeds the deflate stream one rectangle at a time. Unread bytes
// are kept: the tail of a sync flush is consumed when the next rectangle is.
type chunkSource struct{ buf []byte }

func (c *chunkSource) Read(p []byte) (int, error) {
	if len(c.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// ReadByte stops flate from wrapping the source in a read-ahead buffer.
func (c *chunkSource) ReadByte() (byte, error) {
	if len(c.buf) == 0 {
		return 0, io.EOF
	}
	b := c.buf[0]
	c.buf = c.buf[1:]
	return b, nil
}

func (d *rleDecoder) Close() {
	if d.zr != nil {
		d.zr.Close()
	}
}

// decode turns one rectangle's payload into w*h RGB565 pixels.
func (d *rleDecoder) decode(data []byte, w, h int) ([]uint16, error) {
	if w < 1 || h < 1 || w > 64 || h > 64 {
		return nil, fmt.Errorf("RLE tile %dx%d out of range", w, h)
	}
	var r io.Reader
	if len(data) > 5 && data[0] == 0 && int(binary.LittleEndian.Uint16(data[1:])) == len(data)-5 {
		// A stored deflate block sent outside the stream (MeshCommander decodes it directly too).
		r = bytes.NewReader(data[5:])
	} else {
		if d.src == nil {
			d.src = &chunkSource{}
			d.zr = flate.NewReader(d.src)
			// The stream may open with a 2-byte zlib header; flate wants raw deflate.
			if len(data) >= 2 && data[0]&0x0F == 8 && (uint16(data[0])<<8|uint16(data[1]))%31 == 0 {
				data = data[2:]
			}
		}
		d.src.buf = append(d.src.buf, data...)
		r = d.zr
	}
	s := w * h
	if cap(d.tile) < s {
		d.tile = make([]uint16, 64*64)
	}
	t := d.tile[:s]
	b := d.b[:]

	byte1 := func() (int, error) {
		if _, err := io.ReadFull(r, b[:1]); err != nil {
			return 0, err
		}
		return int(b[0]), nil
	}
	pixel := func() (uint16, error) {
		if _, err := io.ReadFull(r, b[:2]); err != nil {
			return 0, err
		}
		return binary.LittleEndian.Uint16(b), nil
	}
	runLen := func() (int, error) {
		n := 1
		for {
			v, err := byte1()
			if err != nil {
				return 0, err
			}
			n += v
			if v != 255 {
				return n, nil
			}
		}
	}
	palette := func(n int) ([]uint16, error) {
		p := make([]uint16, n)
		for i := range p {
			v, err := pixel()
			if err != nil {
				return nil, err
			}
			p[i] = v
		}
		return p, nil
	}
	fill := func(at, n int, v uint16) error {
		if at+n > s {
			return errors.New("RLE run past end of tile")
		}
		for i := at; i < at+n; i++ {
			t[i] = v
		}
		return nil
	}

	sub, err := byte1()
	if err != nil {
		return nil, err
	}
	switch {
	case sub == 0:
		raw := make([]byte, s*2)
		if _, err := io.ReadFull(r, raw); err != nil {
			return nil, err
		}
		for i := range t {
			t[i] = binary.LittleEndian.Uint16(raw[2*i:])
		}
	case sub == 1:
		v, err := pixel()
		if err != nil {
			return nil, err
		}
		fill(0, s, v)
	case sub >= 2 && sub <= 16:
		p, err := palette(sub)
		if err != nil {
			return nil, err
		}
		bits, mask := 4, 15
		if sub == 2 {
			bits, mask = 1, 1
		} else if sub <= 4 {
			bits, mask = 2, 3
		}
		// Bits run on across rows, as MeshCommander reads them. Identical to
		// per-row padding for 64-wide tiles, which is every tile at the
		// resolutions in use (800, 1920, 2560 wide).
		packed := make([]byte, (s*bits+7)/8)
		if _, err := io.ReadFull(r, packed); err != nil {
			return nil, err
		}
		i := 0
		for _, v := range packed {
			for sh := 8 - bits; sh >= 0 && i < s; sh -= bits {
				t[i] = p[int(v>>sh)&mask]
				i++
			}
		}
	case sub == 128:
		for i := 0; i < s; {
			v, err := pixel()
			if err != nil {
				return nil, err
			}
			n, err := runLen()
			if err != nil {
				return nil, err
			}
			if err := fill(i, n, v); err != nil {
				return nil, err
			}
			i += n
		}
	case sub >= 130:
		p, err := palette(sub - 128)
		if err != nil {
			return nil, err
		}
		for i := 0; i < s; {
			idx, err := byte1()
			if err != nil {
				return nil, err
			}
			n := 1
			if idx > 127 {
				if n, err = runLen(); err != nil {
					return nil, err
				}
			}
			if idx%128 >= len(p) {
				return nil, errors.New("RLE palette index out of range")
			}
			if err := fill(i, n, p[idx%128]); err != nil {
				return nil, err
			}
			i += n
		}
	default:
		return nil, fmt.Errorf("unsupported RLE sub-encoding %d", sub)
	}
	return t, nil
}
