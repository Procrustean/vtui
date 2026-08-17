package vtui

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

// bandingSkySurface is a banding-prone synthetic picture: three smooth
// gradients in narrow hue ranges (sky, foliage, skin), where a fixed colour
// cube has only a few entries and an adaptive palette can concentrate all of
// its colours.
func bandingSkySurface() *ImageSurface {
	const w, h = 512, 256
	s := NewImageSurface(w, h)
	bands := []struct {
		y0, y1 int
		c0, c1 [3]float64
	}{
		{0, 85, [3]float64{95, 135, 175}, [3]float64{150, 190, 230}},
		{85, 170, [3]float64{18, 55, 28}, [3]float64{70, 110, 60}},
		{170, 256, [3]float64{175, 135, 95}, [3]float64{230, 190, 150}},
	}
	for _, b := range bands {
		for y := b.y0; y < b.y1; y++ {
			for x := 0; x < w; x++ {
				u := float64(x) / float64(w-1)
				r := b.c0[0] + (b.c1[0]-b.c0[0])*u
				g := b.c0[1] + (b.c1[1]-b.c0[1])*u
				bl := b.c0[2] + (b.c1[2]-b.c0[2])*u
				s.SetPixel(x, y,
					byte(clamp255(int32(r+0.5))),
					byte(clamp255(int32(g+0.5))),
					byte(clamp255(int32(bl+0.5))),
					255)
			}
		}
	}
	s.Opaque = true
	return s
}

// quantizeFixed reconstructs the RGB the fixed-palette ditherer would paint.
func quantizeFixed(surf *ImageSurface) (rgb []byte, nColors int) {
	idx := make([]byte, surf.Width*surf.Height)
	sixelQuantize(surf, idx)
	rgb = make([]byte, 0, surf.Width*surf.Height*3)
	used := make([]bool, 256)
	for _, p := range idx {
		c := sixelPalette[p]
		rgb = append(rgb, c[0], c[1], c[2])
		if !used[p] {
			used[p] = true
			nColors++
		}
	}
	return rgb, nColors
}

// quantizeAdaptive reconstructs the RGB of the production adaptive path.
func quantizeAdaptive(surf *ImageSurface) (rgb []byte, nColors int) {
	palI, _, lut := adaptiveSixelPalette(surf)
	idx := make([]byte, surf.Width*surf.Height)
	sixelQuantizePal(surf, idx, lut, palI)

	rgb = make([]byte, 0, surf.Width*surf.Height*3)
	used := make([]bool, len(palI))
	for _, p := range idx {
		c := palI[p]
		rgb = append(rgb, byte(c[0]), byte(c[1]), byte(c[2]))
		if !used[p] {
			used[p] = true
			nColors++
		}
	}
	return rgb, nColors
}

// psnrRGB reports the peak signal-to-noise ratio of the reconstruction
// against the source surface. Higher is better; 30 dB is already a visible
// dither, 40 dB and above looks smooth.
func psnrRGB(surf *ImageSurface, got []byte) float64 {
	var sum float64
	for y := 0; y < surf.Height; y++ {
		for x := 0; x < surf.Width; x++ {
			r, g, b, _ := surf.PixelAt(x, y)
			o := (y*surf.Width + x) * 3
			dr := float64(int(r) - int(got[o]))
			dg := float64(int(g) - int(got[o+1]))
			db := float64(int(b) - int(got[o+2]))
			sum += dr*dr + dg*dg + db*db
		}
	}
	mse := sum / float64(surf.Width*surf.Height*3)
	return 10 * math.Log10(255*255/mse)
}

func TestSixelAdaptivePaletteQuality(t *testing.T) {
	surf := bandingSkySurface()

	fixedRGB, fixedColors := quantizeFixed(surf)
	adaptRGB, adaptColors := quantizeAdaptive(surf)
	fixedPSNR := psnrRGB(surf, fixedRGB)
	adaptPSNR := psnrRGB(surf, adaptRGB)

	// The fixed cube has ~1 colour per narrow gamut, so it bands; the
	// adaptive palette must clear that by a wide margin.
	if adaptPSNR <= fixedPSNR+10 {
		t.Errorf("adaptive palette should beat the fixed cube on banding content: %.2f dB vs %.2f dB (%d vs %d colours)",
			adaptPSNR, fixedPSNR, adaptColors, fixedColors)
	}
}

func TestSixelAdaptivePaletteMode(t *testing.T) {
	if e := newSixelEncoderWith(func(string) string { return "" }); !e.adaptive() {
		t.Error("adaptive must be the default")
	}
	if e := newSixelEncoderWith(func(string) string { return "fixed" }); e.adaptive() {
		t.Error("VTUI_SIXEL_PALETTE=fixed must select the colour cube")
	}
	if e := newSixelEncoderWith(func(string) string { return "adaptive" }); !e.adaptive() {
		t.Error("VTUI_SIXEL_PALETTE=adaptive must select the median-cut palette")
	}
	// The retired tiled mode falls back to adaptive, so old configs keep working.
	if e := newSixelEncoderWith(func(string) string { return " TILED " }); !e.adaptive() {
		t.Error("a retired mode must select adaptive, case and space insensitively")
	}
}

func TestSixelPaletteModeOverride(t *testing.T) {
	defer SetSixelPaletteMode("adaptive")
	SetSixelPaletteMode("fixed")
	if e := newSixelEncoderWith(func(string) string { return "" }); e.adaptive() {
		t.Error("SetSixelPaletteMode(fixed) must apply when the env is unset")
	}
	SetSixelPaletteMode("adaptive")
	if e := newSixelEncoderWith(func(string) string { return "" }); !e.adaptive() {
		t.Error("SetSixelPaletteMode(adaptive) must restore the default")
	}
}

func TestSixelAdaptiveEncoderUsesImagePalette(t *testing.T) {
	surf := NewImageSurface(4, 4)
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			surf.SetPixel(x, y, 128, 128, 128, 255)
		}
	}
	surf.Opaque = true

	// The fixed cube and its greys never contain 128 (nearest greys are 127
	// and 134), so it cannot emit the image's exact colour as 50%.
	fixed := newSixelEncoderWith(func(string) string { return "fixed" })
	fixedOut := fixed.encode(surf, 0, 0, 4, 4, 4, 4)
	if strings.Contains(fixedOut, ";2;50;50;50") {
		t.Errorf("fixed palette must not quantise 128 grey to itself: %q", fixedOut)
	}

	SetSixelPaletteMode("adaptive")
	adapt := newSixelEncoder()
	adaptOut := adapt.encode(surf, 0, 0, 4, 4, 4, 4)
	if !strings.Contains(adaptOut, ";2;50;50;50") {
		t.Errorf("adaptive palette must include the image's exact 128 grey: %q", adaptOut)
	}
	if !strings.HasPrefix(adaptOut, "\x1bP0;1;8q\"1;1;4;4") {
		t.Errorf("adaptive sixel header malformed: %q", adaptOut)
	}
	if !strings.HasSuffix(adaptOut, "\x1b\\") {
		t.Error("adaptive sixel must end with ST")
	}
}

// TestSixelSnapMatchesPercentGrid pins option A: the palette must be snapped
// to the 0..100 percent grid the terminal renders, with a rounded (not
// truncated) definition, so the dithering target and the displayed colour
// agree and no component systematically loses its fractional part.
func TestSixelSnapMatchesPercentGrid(t *testing.T) {
	for c := 0; c <= 255; c++ {
		disp, pct := sixelSnap(byte(c))
		if want := (int(c)*100 + 127) / 255; pct != want {
			t.Fatalf("c=%d: emitted pct %d, want rounded %d", c, pct, want)
		}
		if want := byte((pct*255 + 50) / 100); disp != want {
			t.Fatalf("c=%d: snapped %d, want grid value %d", c, disp, want)
		}
		if d := int(disp) - c; d < -2 || d > 2 {
			t.Fatalf("c=%d: snapped to %d, residual %d out of range", c, disp, d)
		}
	}
}

func TestSixelFixedPaletteDefsMatchSnappedColours(t *testing.T) {
	for p := 0; p < sixelMaxColors; p++ {
		c := sixelPalette[p]
		_, pr := sixelSnap(c[0])
		_, pg := sixelSnap(c[1])
		_, pb := sixelSnap(c[2])
		want := ";2;" + strconv.Itoa(pr) + ";" + strconv.Itoa(pg) + ";" + strconv.Itoa(pb)
		if sixelPalDef[p] != want {
			t.Fatalf("entry %d: def %q does not match snapped colour %v", p, sixelPalDef[p], c)
		}
	}
}

func TestSixelSampleBoxAveragesInSRGB(t *testing.T) {
	old := sixelPaletteBudget
	sixelPaletteBudget = 4
	defer func() { sixelPaletteBudget = old }()

	surf := NewImageSurface(4, 4)
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			if x%2 == 0 {
				surf.SetPixel(x, y, 64, 64, 64, 255)
			} else {
				surf.SetPixel(x, y, 128, 128, 128, 255)
			}
		}
	}
	surf.Opaque = true

	out := sixelSample(surf)
	// Each 2x2 sample block mixes two 64s and two 128s; the sRGB average is
	// 96. The median cut runs on uniform sRGB buckets, so the sample must
	// stay in sRGB too.
	const want = byte((64 + 128) / 2)
	for i := 0; i < 4; i++ {
		if got := out.Pix[i*4]; got != want {
			t.Fatalf("sample block %d = %d, want %d", i, got, want)
		}
	}
}
