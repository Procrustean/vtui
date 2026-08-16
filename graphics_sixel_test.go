package vtui

import (
	"fmt"
	"strings"
	"testing"
)

// fixedSixel returns an encoder whose cell geometry is pinned to the explicit
// cw x ch the caller passes, so the tests below do not depend on the host
// terminal (Windows Terminal would otherwise force the 10x20 virtual cell).
func fixedSixel() *sixelEncoder {
	// Pin the fixed cube so the byte-shape tests below do not depend on the
	// adaptive default or the host's VTUI_SIXEL_PALETTE.
	e := newSixelEncoderWith(func(string) string { return "fixed" })
	e.cellSize = func(cw, ch int) (int, int) { return cw, ch }
	return e
}

func sixelRender(e *sixelEncoder, list []ImagePlacement, cw, ch int) string {
	var sb strings.Builder
	e.Render(&sb, list, cw, ch)
	return sb.String()
}

func TestSixelErasesRemovedPlacement(t *testing.T) {
	e := fixedSixel()
	surf := NewImageSurface(3, 6)
	fillOpaque(surf, 255, 0, 0)

	sixelRender(e, []ImagePlacement{{Surface: surf, Col: 2, Row: 3, Cols: 4, Rows: 2}}, 8, 16)

	// A frame without the image must erase the old region: a cursor move to
	// its top-left and a transparent DCS of the old raster size, no data.
	out := sixelRender(e, nil, 8, 16)
	if !strings.Contains(out, "\x1b[4;3H\x1bP0;1;8q\"1;1;32;32\x1b\\") {
		t.Errorf("removed placement must be erased with a transparent DCS, got %q", out)
	}
	// The encoder must not keep erasing the same region forever.
	if out := sixelRender(e, nil, 8, 16); out != "" {
		t.Errorf("after the erase, empty frames must emit nothing, got %q", out)
	}
}

func TestSixelErasesShrunkPlacement(t *testing.T) {
	e := fixedSixel()
	surf := NewImageSurface(3, 6)
	fillOpaque(surf, 10, 20, 30)

	sixelRender(e, []ImagePlacement{{Surface: surf, Col: 1, Row: 1, Cols: 4, Rows: 2}}, 8, 16)
	out := sixelRender(e, []ImagePlacement{{Surface: surf, Col: 1, Row: 1, Cols: 2, Rows: 2}}, 8, 16)

	// The exposed right half of the old image (1-based cols 4-5) must be
	// erased before the smaller image is drawn.
	if !strings.Contains(out, "\x1b[2;4H\x1bP0;1;8q\"1;1;16;32\x1b\\") {
		t.Errorf("the exposed region must be erased, got %q", out)
	}
	if !strings.Contains(out, "\x1b[2;2H\x1bP") {
		t.Errorf("the new image must still be drawn at its position, got %q", out)
	}
}

func TestSixelSkipsEraseWhenFullyCovered(t *testing.T) {
	e := fixedSixel()
	surf := NewImageSurface(3, 6)
	fillOpaque(surf, 10, 20, 30)

	sixelRender(e, []ImagePlacement{{Surface: surf, Col: 1, Row: 1, Cols: 4, Rows: 2}}, 8, 16)

	// Two new placements whose union covers the whole old region: nothing
	// to erase, so the frame carries no empty transparent DCS.
	out := sixelRender(e, []ImagePlacement{
		{Surface: surf, Col: 1, Row: 1, Cols: 2, Rows: 2},
		{Surface: surf, Col: 3, Row: 1, Cols: 2, Rows: 2},
	}, 8, 16)
	if strings.Contains(out, "\"1;1;16;32\x1b\\\\") && strings.Count(out, "\x1bP0;1;8q") > 2 {
		t.Errorf("a fully covered region must not be erased: %q", out)
	}
}

func TestSixelEraseAll(t *testing.T) {
	e := fixedSixel()
	surf := NewImageSurface(3, 6)
	fillOpaque(surf, 10, 20, 30)

	sixelRender(e, []ImagePlacement{
		{Surface: surf, Col: 1, Row: 1, Cols: 4, Rows: 2},
		{Surface: surf, Col: 10, Row: 5, Cols: 2, Rows: 1},
	}, 8, 16)

	var sb strings.Builder
	e.EraseAll(&sb, 8, 16)
	out := sb.String()
	if !strings.Contains(out, "\x1b[2;2H\x1bP0;1;8q\"1;1;32;32\x1b\\") ||
		!strings.Contains(out, "\x1b[6;11H\x1bP0;1;8q\"1;1;16;16\x1b\\") {
		t.Errorf("EraseAll must erase every previous placement, got %q", out)
	}
	if out := sixelRender(e, nil, 8, 16); out != "" {
		t.Errorf("after EraseAll the encoder must forget the placements, got %q", out)
	}
}

func TestSixelGrid(t *testing.T) {
	cases := []struct {
		cols, rows, cw, ch int
		dw, dh             int
	}{
		// One cell rasterises to one cell's worth of device pixels.
		{10, 4, 8, 16, 80, 64},
		{10, 4, 10, 20, 100, 80},
		{1, 1, 8, 16, 8, 16},
		{1, 1, 0, 0, 8, 16}, // unknown cell falls back to 8x16
		{0, 0, 8, 16, 1, 1}, // degenerate input clamps to one pixel
		{1, 1, 6, 16, 6, 16},
	}
	for _, tc := range cases {
		dw, dh := sixelGrid(tc.cols, tc.rows, tc.cw, tc.ch)
		if dw != tc.dw || dh != tc.dh {
			t.Errorf("sixelGrid(%d,%d,%d,%d) = %d,%d, want %d,%d",
				tc.cols, tc.rows, tc.cw, tc.ch, dw, dh, tc.dw, tc.dh)
		}
	}
}

func TestSixelCellSize(t *testing.T) {
	cases := []struct {
		name         string
		env          map[string]string
		goos         string
		cw, ch       int
		wantW, wantH int
	}{
		{"native windows", map[string]string{}, "windows", 0, 0, 10, 20},
		{"wsl in windows terminal", map[string]string{"WT_SESSION": "x"}, "linux", 0, 0, 10, 20},
		{"unknown unix falls back", map[string]string{}, "linux", 0, 0, 8, 16},
		{"reported unix cell wins", map[string]string{}, "linux", 9, 18, 9, 18},
		{"windows overrides reported cell", map[string]string{}, "windows", 9, 18, 10, 20},
		{"wezterm on windows keeps reported cell", map[string]string{"WEZTERM_PANE": "0"}, "windows", 9, 18, 9, 18},
		{"wezterm on windows falls back", map[string]string{"WEZTERM_PANE": "0"}, "windows", 0, 0, 8, 16},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := func(k string) string { return tc.env[k] }
			w, h := sixelCellSizeWith(env, tc.goos, tc.cw, tc.ch)
			if w != tc.wantW || h != tc.wantH {
				t.Errorf("sixelCellSizeWith(...) = %d,%d, want %d,%d", w, h, tc.wantW, tc.wantH)
			}
		})
	}
}

func fillOpaque(s *ImageSurface, r, g, b byte) {
	for y := 0; y < s.Height; y++ {
		for x := 0; x < s.Width; x++ {
			s.SetPixel(x, y, r, g, b, 255)
		}
	}
}

func TestSixelEncodeSolidColour(t *testing.T) {
	surf := NewImageSurface(3, 6)
	fillOpaque(surf, 255, 0, 0)

	out := sixelRender(fixedSixel(), []ImagePlacement{{Surface: surf, Cols: 1, Rows: 1}}, 8, 16)
	if !strings.HasPrefix(out, "\x1b[1;1H\x1bP0;1;8q\"1;1;8;16") {
		t.Fatalf("unexpected header: %q", out)
	}
	if !strings.HasSuffix(out, "\x1b\\") {
		t.Fatal("every sixel image must end with ST")
	}
	// Pure red lands in the colour cube and is the only register; colour 0
	// stays reserved for the transparency convention, so red is register 1.
	if !strings.Contains(out, "#1;2;100;0;0") {
		t.Errorf("missing red register definition: %q", out)
	}

	w, h, grid, pal, _ := sixelDecode(t, out)
	if w != 8 || h != 16 {
		t.Fatalf("decoded size = %dx%d, want 8x16", w, h)
	}
	for i := 0; i < w*h; i++ {
		if grid[i] != 1 {
			t.Fatalf("pixel %d = register %d, want 1", i, grid[i])
		}
	}
	if pal[1] != 0xFF0000 {
		t.Errorf("palette[1] = %#06x, want red", pal[1])
	}
}

func TestSixelKeepsTransparentPixels(t *testing.T) {
	// One cell at the fixed 8x16 geometry, so no resampling is involved.
	surf := NewImageSurface(8, 16) // fully transparent
	surf.SetPixel(3, 3, 255, 0, 0, 255)

	out := sixelRender(fixedSixel(), []ImagePlacement{{Surface: surf, Cols: 1, Rows: 1}}, 8, 16)
	if !strings.Contains(out, "\x1bP0;1;8q") {
		t.Fatal("P2=1 must keep the background behind zero pixels")
	}

	_, _, grid, _, _ := sixelDecode(t, out)
	for y := 0; y < 16; y++ {
		for x := 0; x < 8; x++ {
			got := grid[y*8+x]
			if x == 3 && y == 3 {
				if got < 0 {
					t.Fatalf("the opaque pixel at 3,3 was dropped")
				}
				continue
			}
			if got != -1 {
				t.Fatalf("pixel (%d,%d) = register %d, want transparent", x, y, got)
			}
		}
	}
}

// TestSixelRoundTrip feeds a two-colour image with interleaved columns through
// the encoder and decodes the result back to pixels. The old encoder skipped
// blank columns without advancing the cursor, shifting every colour's pixels
// left so the colours overlapped; this test pins the fixed behaviour.
func TestSixelRoundTrip(t *testing.T) {
	surf := NewImageSurface(6, 6)
	for y := 0; y < 6; y++ {
		for x := 0; x < 6; x++ {
			if x%2 == 0 {
				surf.SetPixel(x, y, 255, 0, 0, 255)
			} else {
				surf.SetPixel(x, y, 0, 0, 255, 255)
			}
		}
	}

	// Encode at 6x6 with no resampling: one cell, cw=6 ch=6.
	out := sixelRender(fixedSixel(), []ImagePlacement{{Surface: surf, Cols: 1, Rows: 1}}, 6, 6)
	w, h, grid, pal, _ := sixelDecode(t, out)
	if w != 6 || h != 6 {
		t.Fatalf("decoded size = %dx%d, want 6x6", w, h)
	}

	blueReg, redReg := -1, -1
	for r, c := range pal {
		switch c {
		case 0x0000FF:
			blueReg = r
		case 0xFF0000:
			redReg = r
		}
	}
	if blueReg < 0 || redReg < 0 {
		t.Fatalf("decoded palette lost blue or red: %#v", pal)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			want := blueReg
			if x%2 == 0 {
				want = redReg
			}
			if got := grid[y*w+x]; got != want {
				t.Fatalf("pixel (%d,%d) = register %d, want %d", x, y, got, want)
			}
		}
	}
}

func TestSixelEmitParallelMatchesSerial(t *testing.T) {
	dw, dh := 100, 240
	surf := NewImageSurface(dw, dh)
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			surf.SetPixel(x, y, byte(x), byte(y), byte((x+y)/2), 255)
		}
	}
	idx := make([]byte, dw*dh)
	sixelQuantize(surf, idx)
	remap, regs := sixelRegisters(idx)
	nreg, nbands := len(regs), (dh+5)/6

	var serial, parallel strings.Builder
	sixelEmitBands(&serial, idx, remap, nreg, dw, dh, 0, nbands, make([]byte, dw*(nreg+1)), make([]bool, nreg+1))
	newSixelEncoder().sixelEmitData(&parallel, idx, remap, nreg, dw, dh)
	if serial.String() != parallel.String() {
		t.Fatalf("parallel emit diverges from serial (%d vs %d bytes)", len(serial.String()), len(parallel.String()))
	}
}

func TestSixelReusesCachedBytes(t *testing.T) {
	surf := NewImageSurface(3, 6)
	fillOpaque(surf, 10, 20, 30)

	e := fixedSixel()
	first := sixelRender(e, []ImagePlacement{{Surface: surf, Cols: 1, Rows: 1}}, 8, 16)
	second := sixelRender(e, []ImagePlacement{{Surface: surf, Col: 5, Cols: 1, Rows: 1}}, 8, 16)

	if !strings.Contains(second, "\x1b[1;6H") {
		t.Errorf("a moved image must re-position the cursor: %q", second)
	}
	first = first[strings.Index(first, "\x1bP"):]
	// The repositioned image is preceded by the erase of the old location,
	// so compare the last DCS of the second frame with the whole first.
	second = second[strings.LastIndex(second, "\x1bP"):]
	if first != second {
		t.Error("the same crop at the same size must reuse cached sixel bytes")
	}
}

func TestSixelDifferentSizeReEncodes(t *testing.T) {
	surf := NewImageSurface(4, 8)
	fillOpaque(surf, 40, 90, 200)

	e := fixedSixel()
	small := sixelRender(e, []ImagePlacement{{Surface: surf, Cols: 1, Rows: 1}}, 8, 16)
	wide := sixelRender(e, []ImagePlacement{{Surface: surf, Cols: 3, Rows: 2}}, 8, 16)

	if small == wide {
		t.Fatal("different destination sizes must not share a cache entry")
	}
	if !strings.Contains(wide, fmt.Sprintf("\"1;1;%d;%d", 3*8, 2*16)) {
		t.Errorf("3x2 cells must raster to 24x32 sixel pixels: %q", wide)
	}
}

func TestSixelSkipsInvalidPlacements(t *testing.T) {
	out := sixelRender(fixedSixel(), []ImagePlacement{
		{Surface: nil, Cols: 2, Rows: 2},
		{Surface: NewImageSurface(4, 4), Cols: 0, Rows: 2},
		{Surface: NewImageSurface(0, 0), Cols: 2, Rows: 2},
	}, 8, 16)
	if out != "" {
		t.Errorf("nothing drawable must produce no output, got %q", out)
	}
}

func TestSixelEvictsOldEntries(t *testing.T) {
	// Force the per-crop path: tiny surfaces would otherwise build whole-image
	// rasters and never touch the string cache this test is about.
	old := sixelFullRasterCap
	sixelFullRasterCap = 1
	defer func() { sixelFullRasterCap = old }()

	e := fixedSixel()
	for i := 0; i < sixelCacheLimit+3; i++ {
		surf := NewImageSurface(3, 6)
		fillOpaque(surf, byte(i), byte(i>>8), 0)
		e.Render(&strings.Builder{}, []ImagePlacement{{Surface: surf, Cols: 1, Rows: 1}}, 8, 16)
	}
	if len(e.cache) > sixelCacheLimit {
		t.Errorf("cache grew to %d entries", len(e.cache))
	}
}

func TestScreenBufFlushEmitsSixel(t *testing.T) {
	scr, out := newGraphicsTestScreen(t)
	scr.Graphics().SetProtocol(GraphicsSixel)
	surf := NewImageSurface(3, 6)
	fillOpaque(surf, 255, 0, 0)
	scr.Graphics().Add(ImagePlacement{Surface: surf, Col: 1, Row: 1, Cols: 1, Rows: 1})

	scr.Flush()
	if !strings.Contains(out.String(), "\x1bP0;1;8q") {
		t.Fatalf("first flush must emit sixel data: %q", out.String())
	}

	out.Reset()
	scr.Flush()
	if strings.Contains(out.String(), "\x1bP") {
		t.Errorf("an unchanged frame must not re-send sixel data: %q", out.String())
	}
}

// TestScreenBufFlushSixelGeometry runs the whole ScreenBuf -> AnsiRenderer ->
// sixel path with default cell-size resolution and decodes the emitted stream,
// checking the raster a terminal receives, not just the encoder in isolation.
func TestScreenBufFlushSixelGeometry(t *testing.T) {
	scr, out := newGraphicsTestScreen(t)
	scr.Graphics().SetProtocol(GraphicsSixel)
	surf := NewImageSurface(40, 20)
	fillOpaque(surf, 30, 120, 200)
	scr.Graphics().Add(ImagePlacement{Surface: surf, Col: 2, Row: 3, Cols: 20, Rows: 10})

	scr.Flush()
	raw := out.String()
	start := strings.Index(raw, "\x1bP0;1;8q")
	if start < 0 {
		t.Fatalf("no sixel DCS in flush output: %q", raw)
	}
	w, h, _, _, _ := sixelDecode(t, raw[start:])

	cw, ch := sixelCellSize(0, 0)
	if wantW, wantH := 20*cw, 10*ch; w != wantW || h != wantH {
		t.Fatalf("sixel raster = %dx%d, want %dx%d (cell %dx%d)", w, h, wantW, wantH, cw, ch)
	}
}

func TestSixelReservesRegisterZero(t *testing.T) {
	// Colour 0 is the transparency sentinel in the DEC/libSixel convention
	// under P2=1, so compact registers must start at 1 and #0 must never be
	// defined or referenced.
	surf := NewImageSurface(6, 6)
	fillOpaque(surf, 255, 0, 0)
	out := sixelRender(fixedSixel(), []ImagePlacement{{Surface: surf, Cols: 1, Rows: 1}}, 6, 6)
	if strings.Contains(out, "#0") {
		t.Errorf("register 0 must stay reserved: %q", out)
	}
	if !strings.Contains(out, "#1;2;100;0;0") {
		t.Errorf("the first colour must land in register 1: %q", out)
	}
}

func TestSixelPanReusesFullRaster(t *testing.T) {
	// A zoomed placement shows a crop of the picture; panning to a different
	// crop must reuse the whole-image raster built for the first frame.
	surf := NewImageSurface(40, 20)
	for y := 0; y < 20; y++ {
		for x := 0; x < 40; x++ {
			surf.SetPixel(x, y, byte(x*6), byte(y*12), 100, 255)
		}
	}
	e := fixedSixel()
	pl1 := ImagePlacement{Surface: surf, SrcX: 0, SrcY: 0, SrcW: 20, SrcH: 10, Cols: 10, Rows: 5}
	pl2 := ImagePlacement{Surface: surf, SrcX: 10, SrcY: 5, SrcW: 20, SrcH: 10, Cols: 10, Rows: 5}

	out1 := sixelRender(e, []ImagePlacement{pl1}, 8, 16)
	if len(e.fullCache) != 1 {
		t.Fatalf("a zoomed placement must build one whole-image raster, cache=%d", len(e.fullCache))
	}
	out2 := sixelRender(e, []ImagePlacement{pl2}, 8, 16)
	if len(e.fullCache) != 1 {
		t.Errorf("panning must reuse the whole-image raster, cache=%d", len(e.fullCache))
	}
	if out1 == out2 {
		t.Error("different crops must emit different visible content")
	}
	for _, out := range []string{out1, out2} {
		if w, h, _, _, _ := sixelDecode(t, out); w != 80 || h != 80 {
			t.Errorf("the visible raster must stay the placement size, got %dx%d", w, h)
		}
	}
}

func TestSixelTiledPanReusesFullRaster(t *testing.T) {
	// Tiled mode still caches the whole-image raster: a pan to another crop
	// re-emits the visible sub-rectangle, crossing a stripe boundary and
	// redefining its palette mid-stream, instead of re-quantising.
	surf := NewImageSurface(60, 600)
	for y := 0; y < 600; y++ {
		for x := 0; x < 60; x++ {
			surf.SetPixel(x, y, byte(x*4), byte(y/3), byte((x+y)/5), 255)
		}
	}
	e := newSixelEncoderWith(func(string) string { return "tiled" })
	e.cellSize = func(cw, ch int) (int, int) { return cw, ch }
	pl1 := ImagePlacement{Surface: surf, SrcX: 0, SrcY: 0, SrcW: 30, SrcH: 120, Cols: 10, Rows: 5}
	pl2 := ImagePlacement{Surface: surf, SrcX: 30, SrcY: 300, SrcW: 30, SrcH: 120, Cols: 10, Rows: 5}

	out1 := sixelRender(e, []ImagePlacement{pl1}, 8, 16)
	if len(e.fullCache) != 1 {
		t.Fatalf("a zoomed tiled placement must build one whole-image raster, cache=%d", len(e.fullCache))
	}
	out2 := sixelRender(e, []ImagePlacement{pl2}, 8, 16)
	if len(e.fullCache) != 1 {
		t.Errorf("panning must reuse the whole-image raster, cache=%d", len(e.fullCache))
	}
	if out1 == out2 {
		t.Error("different crops must emit different visible content")
	}
	for _, out := range []string{out1, out2} {
		w, h, grid, _, _ := sixelDecode(t, out)
		if w != 80 || h != 80 {
			t.Fatalf("the visible raster must stay the placement size, got %dx%d", w, h)
		}
		painted := 0
		for _, r := range grid {
			if r >= 0 {
				painted++
			}
		}
		if painted == 0 {
			t.Error("the tiled sub-rectangle must contain painted pixels")
		}
	}

	// Exact ground truth: the visible sub-rectangle is rows 200..280, columns
	// 80..160 of the cached whole-image raster (160x400). The first band of
	// the sub-rect starts at row 200, which is not a sixel band boundary, so
	// this also proves the emitted bands are aligned to the visible raster
	// rather than the whole-image one.
	var fr *sixelFullRaster
	for _, v := range e.fullCache {
		fr = &v
	}
	if fr == nil {
		t.Fatal("the whole-image raster must be cached")
	}
	if fr.dw != 160 || fr.dh != 400 {
		t.Fatalf("whole-image raster = %dx%d, want 160x400", fr.dw, fr.dh)
	}
	w, h, grid, _, _ := sixelDecode(t, out2)
	for r := 0; r < h; r++ {
		yy := 200 + r
		// The band [f0, f0+6) is painted with the palette of the stripe that
		// contains f0, so the expected register follows the same rule.
		f0 := 200 + (r/6)*6
		si := 0
		for si < len(fr.stripes) && fr.stripes[si].band1*6 <= f0 {
			si++
		}
		if si >= len(fr.stripes) {
			t.Fatalf("no stripe covers band row %d", f0)
		}
		for x := 0; x < w; x++ {
			exp := fr.stripes[si].remap[fr.idx[yy*fr.dw+80+x]]
			if got := grid[r*w+x]; got != exp {
				t.Fatalf("sub-rect pixel (%d,%d) = reg %d, want %d (raster row %d)", r, x, got, exp, yy)
			}
		}
	}
}

func TestSixelFullRasterCapFallback(t *testing.T) {
	// A zoom whose whole-image raster would exceed the cap must fall back to
	// the per-crop path and still produce a correct, painted raster.
	old := sixelFullRasterCap
	sixelFullRasterCap = 1
	defer func() { sixelFullRasterCap = old }()

	surf := NewImageSurface(400, 200)
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			surf.SetPixel(x, y, byte(x/2), byte(y), byte((x+y)/4), 255)
		}
	}
	e := fixedSixel()
	out := sixelRender(e, []ImagePlacement{{Surface: surf, SrcX: 0, SrcY: 0, SrcW: 100, SrcH: 50, Cols: 125, Rows: 62}}, 8, 16)
	if len(e.fullCache) != 0 {
		t.Errorf("beyond the cap the crop path must run, fullCache=%d", len(e.fullCache))
	}
	w, h, grid, _, _ := sixelDecode(t, out)
	if w != 1000 || h != 992 {
		t.Fatalf("decoded size = %dx%d, want 1000x992", w, h)
	}
	painted := 0
	for _, r := range grid {
		if r >= 0 {
			painted++
		}
	}
	if painted == 0 {
		t.Error("the fallback raster must contain painted pixels")
	}
}

// sixelDecode is the test oracle for the encoder: a dependency-free decoder
// for the emitted subset (DCS 0;1;8q, "1;1;W;H, #r;2;R;G;B definitions, #r
// selects, $, -, !N runs). It returns the raster size, one register per pixel
// (-1 = transparent), the register palette as packed RGB and the palette
// colour in effect at draw time, so per-stripe palettes that reuse register
// numbers decode to the colours the terminal would have painted.
func sixelDecode(t *testing.T, s string) (w, h int, grid []int, pal, cols []uint32) {
	t.Helper()

	i := strings.Index(s, "\x1bP")
	if i < 0 {
		t.Fatalf("no DCS in %q", s)
	}
	s = s[i:]
	if !strings.HasPrefix(s, "\x1bP0;1;8q") {
		t.Fatalf("unexpected DCS header: %q", s)
	}
	pos := len("\x1bP0;1;8q")
	if !strings.HasPrefix(s[pos:], "\"1;1;") {
		t.Fatalf("unexpected raster attributes: %q", s[pos:])
	}
	pos += len("\"1;1;")
	w = readSixelNum(t, s, &pos)
	if pos >= len(s) || s[pos] != ';' {
		t.Fatalf("expected ';' after raster width in %q", s)
	}
	pos++
	h = readSixelNum(t, s, &pos)

	pal = make([]uint32, 256)
	grid = make([]int, w*((h+5)/6)*6)
	cols = make([]uint32, len(grid))
	for i := range grid {
		grid[i] = -1
	}

	cur := -1
	x, y := 0, 0
	for pos < len(s) {
		c := s[pos]
		switch {
		case c == 0x1b && strings.HasPrefix(s[pos:], "\x1b\\"):
			return w, h, grid, pal, cols
		case c == '#':
			pos++
			reg := readSixelNum(t, s, &pos)
			if pos < len(s) && s[pos] == ';' {
				// Colour definition: #r;2;R;G;B
				pos++
				if model := readSixelNum(t, s, &pos); model != 2 {
					t.Fatalf("only RGB colour definitions are emitted, got model %d", model)
				}
				pos++
				r := readSixelNum(t, s, &pos)
				pos++
				g := readSixelNum(t, s, &pos)
				pos++
				b := readSixelNum(t, s, &pos)
				pal[reg] = uint32(r*255/100)<<16 | uint32(g*255/100)<<8 | uint32(b*255/100)
			}
			cur = reg
		case c == '!':
			pos++
			n := readSixelNum(t, s, &pos)
			if pos >= len(s) {
				t.Fatal("repeat introducer without a sixel char")
			}
			v := int(s[pos]) - 63
			pos++
			for k := 0; k < n; k++ {
				drawSixelPixel(w, grid, cols, pal, x, y, v, cur)
				x++
			}
		case c == '$':
			x = 0
			pos++
		case c == '-':
			y += 6
			x = 0
			pos++
		case c >= '?' && c <= '~':
			drawSixelPixel(w, grid, cols, pal, x, y, int(c)-63, cur)
			x++
			pos++
		default:
			pos++
		}
	}
	t.Fatal("sixel stream ended without ST")
	return w, h, grid, pal, cols
}

func readSixelNum(t *testing.T, s string, pos *int) int {
	t.Helper()
	n := 0
	for *pos < len(s) && s[*pos] >= '0' && s[*pos] <= '9' {
		n = n*10 + int(s[*pos]-'0')
		*pos = *pos + 1
	}
	return n
}

func drawSixelPixel(w int, grid []int, cols, pal []uint32, x, y, v, cur int) {
	for p := 0; p < 6; p++ {
		if v&(1<<p) == 0 {
			continue
		}
		idx := (y+p)*w + x
		if idx >= 0 && idx < len(grid) {
			grid[idx] = cur
			if cur >= 0 {
				cols[idx] = pal[cur]
			}
		}
	}
}
