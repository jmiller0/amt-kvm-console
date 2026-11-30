package amt

import (
	"image"
	"image/draw"
	"image/png"
	"os"
	"testing"
)

func loadRGBA(t *testing.T, path string) *image.RGBA {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	src, err := png.Decode(fh)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(src.Bounds())
	draw.Draw(img, img.Bounds(), src, image.Point{}, draw.Src)
	return img
}

// Real frames captured from proxmoxtp (ME 11, 1920x1080) and x1c6 (2560x1440), 2026-11-30.
func TestIsChooserRealFrames(t *testing.T) {
	for _, f := range []string{"testdata/chooser-1920.png", "testdata/chooser-2560.png"} {
		img := loadRGBA(t, f)
		b := img.Bounds()
		if !isChooser(img.Pix, b.Dx(), b.Dy()) {
			t.Errorf("%s: chooser not detected", f)
		}
	}
}

func TestIsChooserRejects(t *testing.T) {
	base := loadRGBA(t, "testdata/chooser-1920.png")
	w, h := base.Bounds().Dx(), base.Bounds().Dy()
	clone := func() *image.RGBA {
		c := image.NewRGBA(base.Bounds())
		copy(c.Pix, base.Pix)
		return c
	}
	cases := map[string]func(*image.RGBA){
		"black screen": func(c *image.RGBA) {
			for i := range c.Pix {
				c.Pix[i] = 0
			}
		},
		"text in the bottom third": func(c *image.RGBA) {
			draw.Draw(c, image.Rect(0, h-20, w, h-4), image.White, image.Point{}, draw.Src)
		},
		"bar a different colour": func(c *image.RGBA) {
			draw.Draw(c, image.Rect(0, 0, w*8/10, chooserBarH), image.White, image.Point{}, draw.Src)
		},
		"no monitor icons": func(c *image.RGBA) {
			draw.Draw(c, image.Rect(60, chooserBarH, 260, chooserBarH+64), image.Black, image.Point{}, draw.Src)
		},
	}
	for name, mut := range cases {
		c := clone()
		mut(c)
		if isChooser(c.Pix, w, h) {
			t.Errorf("%s: detected as chooser", name)
		}
	}
	if isChooser(make([]byte, 800*600*4), 800, 600) {
		t.Error("800x600 no-signal frame detected as chooser")
	}
}
