package amt

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/binary"
	"testing"
)

func pix(v uint16) []byte { return binary.LittleEndian.AppendUint16(nil, v) }

// rleStream compresses each tile payload as one chunk of a single raw
// deflate stream with a sync flush, the way AMT sends rectangles.
func rleStream(t *testing.T, payloads [][]byte) [][]byte {
	var out bytes.Buffer
	zw, err := flate.NewWriter(&out, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	var chunks [][]byte
	for _, p := range payloads {
		out.Reset()
		zw.Write(p)
		zw.Flush()
		chunks = append(chunks, append([]byte(nil), out.Bytes()...))
	}
	return chunks
}

func TestRLEDecode(t *testing.T) {
	const w, h = 64, 2
	s := w * h
	want := map[string][]uint16{}
	var names []string
	var payloads [][]byte

	add := func(name string, p []byte, px []uint16) {
		names = append(names, name)
		payloads = append(payloads, p)
		want[name] = px
	}

	// 0: raw
	raw := []byte{0}
	rawPx := make([]uint16, s)
	for i := range rawPx {
		rawPx[i] = uint16(i * 7)
		raw = append(raw, pix(rawPx[i])...)
	}
	add("raw", raw, rawPx)

	// 1: solid
	solid := make([]uint16, s)
	for i := range solid {
		solid[i] = 0xF800
	}
	add("solid", append([]byte{1}, pix(0xF800)...), solid)

	// 2: packed palette, 1 bit per pixel, alternating
	pp := []byte{2}
	pp = append(pp, pix(0x0000)...)
	pp = append(pp, pix(0xFFFF)...)
	ppPx := make([]uint16, s)
	for i := range ppPx {
		if i%2 == 1 {
			ppPx[i] = 0xFFFF
		}
	}
	for i := 0; i < s/8; i++ {
		pp = append(pp, 0x55)
	}
	add("packed", pp, ppPx)

	// 128: plain RLE, two runs
	plain := []byte{128}
	plain = append(plain, pix(0x1234)...)
	plain = append(plain, 99) // 100 pixels
	plain = append(plain, pix(0x4321)...)
	plain = append(plain, byte(s-100-1)) // rest
	plainPx := make([]uint16, s)
	for i := range plainPx {
		plainPx[i] = 0x1234
		if i >= 100 {
			plainPx[i] = 0x4321
		}
	}
	add("plain-rle", plain, plainPx)

	// 130: palette RLE with two colours: single pixel, then a run
	prle := []byte{130}
	prle = append(prle, pix(0x00AA)...)
	prle = append(prle, pix(0xBB00)...)
	prle = append(prle, 1)              // one pixel of colour 1
	prle = append(prle, 128, byte(s-2)) // run of colour 0, s-1 pixels
	prlePx := make([]uint16, s)
	prlePx[0] = 0xBB00
	for i := 1; i < s; i++ {
		prlePx[i] = 0x00AA
	}
	add("palette-rle", prle, prlePx)

	var d rleDecoder
	defer d.Close()
	for i, c := range rleStream(t, payloads) {
		got, err := d.decode(c, w, h)
		if err != nil {
			t.Fatalf("%s: %v", names[i], err)
		}
		for j, v := range want[names[i]] {
			if got[j] != v {
				t.Fatalf("%s: pixel %d = %#x, want %#x", names[i], j, got[j], v)
			}
		}
	}
}

func TestRLEStoredBlockOutsideStream(t *testing.T) {
	payload := append([]byte{1}, pix(0x07E0)...)
	data := []byte{0}
	data = binary.LittleEndian.AppendUint16(data, uint16(len(payload)))
	data = binary.LittleEndian.AppendUint16(data, ^uint16(len(payload)))
	data = append(data, payload...)
	var d rleDecoder
	got, err := d.decode(data, 8, 8)
	if err != nil {
		t.Fatal(err)
	}
	if got[63] != 0x07E0 {
		t.Fatalf("got %#x", got[63])
	}
}

func TestRLEZlibHeader(t *testing.T) {
	var out bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&out, zlib.BestSpeed)
	zw.Write(append([]byte{1}, pix(0x001F)...))
	zw.Flush()
	var d rleDecoder
	got, err := d.decode(out.Bytes(), 4, 4)
	if err != nil {
		t.Fatal(err)
	}
	if got[15] != 0x001F {
		t.Fatalf("got %#x", got[15])
	}
}
