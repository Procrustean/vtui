package vtui

import (
	"math"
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
	if e := newSixelEncoderWith(func(string) string { return "" }); !e.adaptive || !e.tiled {
		t.Error("tiled must be the default")
	}
	if e := newSixelEncoderWith(func(string) string { return "fixed" }); e.adaptive {
		t.Error("VTUI_SIXEL_PALETTE=fixed must select the colour cube")
	}
	if e := newSixelEncoderWith(func(string) string { return "adaptive" }); !e.adaptive || e.tiled {
		t.Error("VTUI_SIXEL_PALETTE=adaptive must select one palette")
	}
	if e := newSixelEncoderWith(func(string) string { return " TILED " }); !e.tiled {
		t.Error("tiled must be case and space insensitive")
	}
}

func TestSixelPaletteModeOverride(t *testing.T) {
	old := sixelPaletteMode
	defer func() { sixelPaletteMode = old }()
	SetSixelPaletteMode("fixed")
	if e := newSixelEncoderWith(func(string) string { return "" }); e.adaptive {
		t.Error("SetSixelPaletteMode(fixed) must apply when the env is unset")
	}
	SetSixelPaletteMode("tiled")
	if e := newSixelEncoderWith(func(string) string { return "" }); !e.tiled {
		t.Error("SetSixelPaletteMode(tiled) must restore the default")
	}
}

// TestSixelTiledPreservesSmallSaturatedRegion models the failure the tiled
// mode fixes: a small vivid patch (lips) among dominant, gamut-spreading
// gradients. A single whole-image median-cut palette absorbs the patch into
// the neighbouring dominant colour; per-stripe palettes concentrate colours
// where they are needed and keep the patch's hue.
func TestSixelTiledPreservesSmallSaturatedRegion(t *testing.T) {
	const w, h = 320, 1280
	surf := NewImageSurface(w, h)
	for y := 0; y < h; y++ {
		u := float64(y) / h
		var r, g, b float64
		switch {
		case u < 0.33: // sky
			r, g, b = 40+40*u, 90, 130+90*u
		case u < 0.66: // foliage
			r, g, b = 30+60*u, 60+80*u, 40
		default: // skin
			r, g, b = 190+50*u, 140+60*u, 100+60*u
		}
		for x := 0; x < w; x++ {
			surf.SetPixel(x, y, byte(r), byte(g), byte(b), 255)
		}
	}
	// Vivid red band across the skin region, rows 1100..1105.
	for y := 1100; y < 1106; y++ {
		for x := 0; x < w; x++ {
			surf.SetPixel(x, y, 200, 30, 40, 255)
		}
	}
	surf.Opaque = true

	single := newSixelEncoderWith(func(string) string { return "adaptive" })
	tiled := newSixelEncoderWith(func(string) string { return "tiled" })

	_, _, _, _, colsTiled := sixelDecode(t, tiled.encode(surf, 0, 0, w, h, w, h))

	// The patch must render red, not blend into the surrounding skin: the
	// interior rows of the red band, decoded with the palette in effect at
	// draw time (per-stripe palettes reuse register numbers).
	var dr, dg, db float64
	for y := 1102; y < 1104; y++ {
		for x := 0; x < w; x++ {
			c := colsTiled[y*w+x]
			dr += math.Abs(float64(c>>16&0xFF) - 200)
			dg += math.Abs(float64(c>>8&0xFF) - 30)
			db += math.Abs(float64(c&0xFF) - 40)
		}
	}
	if (dr+dg+db)/float64(2*w) > 25 {
		t.Errorf("tiled must keep the red patch's hue, mean channel error %.2f", (dr+dg+db)/float64(2*w))
	}

	// Tiled must redefine registers between stripes: a palette definition
	// after the first run of band data proves per-stripe palettes, which a
	// single-palette stream (all definitions up front) can never contain.
	// The header's own 'q' is also a data char, so skip past the raster
	// attributes before looking for band data.
	out := tiled.encode(surf, 0, 0, w, h, w, h)
	rest := out[sixelHeaderEnd(out):]
	firstData := strings.IndexAny(rest, sixelDataChars)
	if firstData < 0 {
		t.Fatal("tiled stream must contain sixel data")
	}
	if !strings.Contains(rest[firstData:], ";2;") {
		t.Error("tiled must redefine registers between stripes")
	}
	out = single.encode(surf, 0, 0, w, h, w, h)
	rest = out[sixelHeaderEnd(out):]
	firstData = strings.IndexAny(rest, sixelDataChars)
	if firstData < 0 {
		t.Fatal("single stream must contain sixel data")
	}
	if strings.Contains(rest[firstData:], ";2;") {
		t.Error("a single palette must not redefine registers after data")
	}
}

// sixelDataChars are the sixel graphics characters 0x3F..0x7E.
const sixelDataChars = "?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~"

// sixelHeaderEnd returns the index just past the raster attributes
// (\x1bP0;1;8q"1;1;W;H) of a DCS string, or -1 when malformed.
func sixelHeaderEnd(s string) int {
	i := strings.Index(s, "\x1bP0;1;8q\"1;1;")
	if i < 0 {
		return -1
	}
	i += len("\x1bP0;1;8q\"1;1;")
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i < len(s) && s[i] == ';' {
		i++
	}
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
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

	adapt := newSixelEncoder()
	adapt.adaptive = true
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
