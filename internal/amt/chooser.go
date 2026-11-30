package amt

// Intel AMT shows a monitor chooser at the start of every KVM session when the
// host has two or more active displays and user consent is off: a 64-pixel
// blue bar with the Intel logo, monitor icons "1 F1 2" below it, an ENTER key
// icon in the middle, everything else black. It waits for Enter (F1 toggles
// the monitor first). AMT consumes the key; the host never sees it.
// Reference: Intel AMT SDK, "Changing Default Screens with the F1 Key".
//
// Laptops with an HDMI dummy plug and an open lid hit this on every new
// upstream session, which would leave agents looking at the chooser.

const (
	chooserBarH = 64
	keyReturn   = 0xff0d
)

func near(p []byte, r, g, b byte) bool {
	d := func(a, b byte) bool { return a >= b && a-b <= 8 || b > a && b-a <= 8 }
	return d(p[0], r) && d(p[1], g) && d(p[2], b)
}

// isChooser reports whether the RGBA frame is AMT's monitor chooser.
func isChooser(pix []byte, w, h int) bool {
	if w < 640 || h < 480 || len(pix) < w*h*4 {
		return false
	}
	at := func(x, y int) []byte { i := (y*w + x) * 4; return pix[i : i+4] }
	// Blue bar across the left 80 % (the logo sits at the right).
	for _, y := range []int{2, 32, chooserBarH - 2} {
		for x := 0; x < w*8/10; x += w / 40 {
			if !near(at(x, y), 0, 97, 131) {
				return false
			}
		}
	}
	// Black directly under the bar, away from the monitor icons.
	for x := 300; x < w; x += w / 40 {
		if !near(at(x, chooserBarH), 0, 0, 0) {
			return false
		}
	}
	// The monitor icons: light green-grey outline (197,226,197) somewhere in their box.
	icons := false
	for y := chooserBarH + 2; y < chooserBarH+62 && !icons; y++ {
		for x := 60; x < 260; x++ {
			if near(at(x, y), 197, 226, 197) {
				icons = true
				break
			}
		}
	}
	if !icons {
		return false
	}
	// Bottom third all black.
	for y := h * 2 / 3; y < h; y += 4 {
		for x := 0; x < w; x += 8 {
			if !near(at(x, y), 0, 0, 0) {
				return false
			}
		}
	}
	return true
}
