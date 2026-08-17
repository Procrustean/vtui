package vtui

import (
	"image"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Sixel output backend: the lowest common denominator of terminal graphics,
// which is what makes images work on Windows Terminal, conhost and the ConPTY
// bridge. There is no server-side image store, so the encoder caches encoded
// bytes keyed on surface, crop and destination size.

const (
	// sixelCacheLimit bounds cached encoded images; a viewer shows one picture.
	sixelCacheLimit = 48

	// sixelFullCacheLimit bounds whole-image rasters; each is up to sixelFullRasterCap.
	sixelFullCacheLimit = 4

	// sixelMaxColors is the colour register count; one is the transparent sentinel.
	sixelMaxColors = 255

	// sixelCellFallbackW/H is the assumed cell geometry when the terminal
	// cannot report one.
	sixelCellFallbackW = 8
	sixelCellFallbackH = 16

	// sixelIndexTransparent marks a zero-alpha pixel, left unencoded for P2=1.
	sixelIndexTransparent = 0xFF
)

// sixelFullRasterCap bounds the whole-image raster kept for pan re-emits;
// beyond it the per-crop path re-quantises every frame.
var sixelFullRasterCap = 5 << 20

// sixelPaletteFixed reports whether the fixed colour cube is selected. Atomic:
// set on the UI thread, read on the render thread.
var sixelPaletteFixed atomic.Bool

// sixelPaletteGen is bumped whenever the palette mode changes, so encoders
// drop caches built for the previous mode.
var sixelPaletteGen atomic.Uint64

// SetSixelPaletteMode sets the live palette mode: "adaptive" (default) or
// "fixed"; anything else, including the retired "tiled", selects adaptive.
func SetSixelPaletteMode(mode string) {
	fixed := strings.ToLower(strings.TrimSpace(mode)) == "fixed"
	if sixelPaletteFixed.Swap(fixed) != fixed {
		sixelPaletteGen.Add(1)
	}
}

// sixelGrid returns the sixel raster size for a cell rectangle: cols*cw by
// rows*ch, with 1x1 default padding.
func sixelGrid(cols, rows, cw, ch int) (dw, dh int) {
	if cw <= 0 || ch <= 0 {
		cw, ch = sixelCellFallbackW, sixelCellFallbackH
	}
	dw = cols * cw
	dh = rows * ch
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	return dw, dh
}

// sixelCellSize resolves the cell geometry. conhost rasterises sixel into a
// fixed 10x20 cell whatever the font is, so WSL and native Windows use that;
// WezTerm and other self-rasterising terminals keep their font cell.
func sixelCellSize(cw, ch int) (int, int) {
	return sixelCellSizeWith(os.Getenv, runtime.GOOS, cw, ch)
}

func sixelCellSizeWith(env func(string) string, goos string, cw, ch int) (int, int) {
	if env("WT_SESSION") != "" || (goos == "windows" && !isWezTermEnv(env)) {
		return 10, 20
	}
	if cw <= 0 || ch <= 0 {
		return sixelCellFallbackW, sixelCellFallbackH
	}
	return cw, ch
}

// sixelPalette is the fixed palette: the 6x6x6 cube plus 39 greys.
var sixelPalette [sixelMaxColors][3]byte

// sixelPalI is the palette as int32, used by the dithering error paths.
var sixelPalI [sixelMaxColors][3]int32

// sixelLUT maps 15-bit RGB (5 bits per channel) to the nearest palette entry.
var sixelLUT [1 << 15]uint8

// sixelPalDef caches the ";2;R;G;B" triple per fixed-palette entry.
var sixelPalDef [sixelMaxColors]string

// sixelPaletteBudget bounds the pixels the median-cut palette is built from;
// larger rasters are box-averaged first.
var sixelPaletteBudget = 1 << 18

// sRGB↔linear-light transfer tables. The palette and the LUT search both run
// in linear light, where saturated colours are not squashed as raw sRGB does.
var srgbToLin8, linToSrgb8, srgbToLin14 = buildSrgbTables()

func buildSrgbTables() (lin8, linToSrgb8 [256]byte, lin14 [256]int32) {
	for i := 0; i < 256; i++ {
		c := float64(i) / 255
		var l float64
		if c <= 0.04045 {
			l = c / 12.92
		} else {
			l = math.Pow((c+0.055)/1.055, 2.4)
		}
		lin8[i] = byte(int32(l*255 + 0.5))
		lin14[i] = int32(l*16384 + 0.5)
	}
	for i := 0; i < 256; i++ {
		c := float64(i) / 255
		var s float64
		if c <= 0.0031308 {
			s = c * 12.92
		} else {
			s = 1.055*math.Pow(c, 1.0/2.4) - 0.055
		}
		linToSrgb8[i] = byte(int32(s*255 + 0.5))
	}
	return lin8, linToSrgb8, lin14
}

// sixelSnap maps a component to the value the terminal paints after the sixel
// 0..100 percent round trip, and the percentage to emit. The palette must be
// snapped to this grid first, or the dithering converges to a colour the
// terminal cannot show.
func sixelSnap(c byte) (disp byte, pct int) {
	pct = (int(c)*100 + 127) / 255
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	disp = byte((pct*255 + 50) / 100)
	return disp, pct
}

func init() {
	i := 0
	for r := 0; r < 6; r++ {
		for g := 0; g < 6; g++ {
			for b := 0; b < 6; b++ {
				sixelPalette[i] = [3]byte{byte(r * 51), byte(g * 51), byte(b * 51)}
				i++
			}
		}
	}
	for g := 0; g < 39; g++ {
		v := byte(g * 255 / 38)
		sixelPalette[i] = [3]byte{v, v, v}
		i++
	}

	// Snap entries to the percent grid so the stored colour, dither target and
	// emitted definition agree.
	for p := 0; p < sixelMaxColors; p++ {
		c := sixelPalette[p]
		dr, pr := sixelSnap(c[0])
		dg, pg := sixelSnap(c[1])
		db, pb := sixelSnap(c[2])
		sixelPalette[p] = [3]byte{dr, dg, db}
		sixelPalI[p] = [3]int32{int32(dr), int32(dg), int32(db)}
		sixelPalDef[p] = ";2;" + strconv.Itoa(pr) +
			";" + strconv.Itoa(pg) +
			";" + strconv.Itoa(pb)
	}

	copy(sixelLUT[:], buildSixelLUT(sixelPalI[:]))
}

// buildSixelLUT maps 15-bit RGB (5 bits per channel) to the nearest palette
// entry in linear light, so saturated colours keep their hue. The 32K keys are
// independent, so they split across the worker pool.
func buildSixelLUT(palI [][3]int32) []uint8 {
	plin := make([][3]int32, len(palI))
	for j := range palI {
		plin[j] = [3]int32{
			srgbToLin14[palI[j][0]],
			srgbToLin14[palI[j][1]],
			srgbToLin14[palI[j][2]],
		}
	}
	// A channel has only 32 distinct LUT keys (5 bits), so its linear-light
	// value is looked up once instead of per key.
	var lvl [32]int32
	for i := range lvl {
		lvl[i] = srgbToLin14[i<<3|4]
	}
	lut := make([]uint8, 1<<15)
	n := scaleWorkers
	if n < 2 {
		buildSixelLUTRange(lut, plin, lvl, 0, 1<<15)
		return lut
	}
	var wg sync.WaitGroup
	chunk := ((1 << 15) + n - 1) / n
	for w := 0; w < n; w++ {
		k0 := w * chunk
		k1 := min(k0+chunk, 1<<15)
		if k0 >= k1 {
			continue
		}
		wg.Add(1)
		go func(k0, k1 int) {
			defer wg.Done()
			buildSixelLUTRange(lut, plin, lvl, k0, k1)
		}(k0, k1)
	}
	wg.Wait()
	return lut
}

// buildSixelLUTRange fills lut[k0:k1] with the nearest palette entry per key.
func buildSixelLUTRange(lut []uint8, plin [][3]int32, lvl [32]int32, k0, k1 int) {
	for k := k0; k < k1; k++ {
		r := lvl[k>>10&31]
		g := lvl[k>>5&31]
		b := lvl[k&31]
		best, bestd := 0, int64(1<<62)
		for j := range plin {
			dr := int64(r) - int64(plin[j][0])
			dg := int64(g) - int64(plin[j][1])
			db := int64(b) - int64(plin[j][2])
			if d := dr*dr + dg*dg + db*db; d < bestd {
				best, bestd = j, d
				if d == 0 {
					break
				}
			}
		}
		lut[k] = uint8(best)
	}
}

// sixelCellRect is one placement in cells, remembered from the previous frame
// so a region that shrank or moved can be erased.
type sixelCellRect struct {
	Col, Row, Cols, Rows int
}

// sixelCacheEntry is one encoded image, ready to be pasted after a cursor move.
type sixelCacheEntry struct {
	data string
}

// sixelEncoder caches encoded images so panning re-sends bytes instead of
// re-quantising the picture.
type sixelEncoder struct {
	cache map[uint64]sixelCacheEntry
	order []uint64

	// cellSize resolves the raster cell geometry; nil means sixelCellSize.
	// Tests pin it so output does not depend on the host terminal.
	cellSize func(cw, ch int) (int, int)

	// envMode forces VTUI_SIXEL_PALETTE at construction ("" follows the live global).
	envMode string

	// modeGen drops both caches when the palette mode changes.
	modeGen uint64

	// fullCache holds whole-image rasters at each zoom, so a pan re-emits a sub-rectangle.
	fullCache map[uint64]sixelFullRaster
	fullOrder []uint64

	// prevCells holds the previous frame's placements for erase. render-thread only.
	prevCells []sixelCellRect

	// Scratch reused across encodes; render-thread only.
	idx      []byte
	emitBits []byte
	emitUsed []bool
}

func (s *sixelEncoder) reuseIdx(n int) []byte {
	if cap(s.idx) < n {
		s.idx = make([]byte, n)
	}
	return s.idx[:n]
}

func (s *sixelEncoder) reuseEmitBits(n int) []byte {
	if cap(s.emitBits) < n {
		s.emitBits = make([]byte, n)
	}
	return s.emitBits[:n]
}

func (s *sixelEncoder) reuseEmitUsed(n int) []bool {
	if cap(s.emitUsed) < n {
		s.emitUsed = make([]bool, n)
	}
	return s.emitUsed[:n]
}

func newSixelEncoder() *sixelEncoder {
	return newSixelEncoderWith(os.Getenv)
}

// newSixelEncoderWith is newSixelEncoder with the environment injected for tests.
func newSixelEncoderWith(env func(string) string) *sixelEncoder {
	mode := strings.ToLower(strings.TrimSpace(env("VTUI_SIXEL_PALETTE")))
	if mode != "" && mode != "fixed" {
		mode = "adaptive" // the retired "tiled" and unknowns behave as adaptive
	}
	return &sixelEncoder{
		cache:     make(map[uint64]sixelCacheEntry),
		fullCache: make(map[uint64]sixelFullRaster),
		envMode:   mode,
		modeGen:   sixelPaletteGen.Load(),
	}
}

// adaptive reports whether this encoder quantises with a median-cut palette.
func (s *sixelEncoder) adaptive() bool {
	if s.envMode != "" {
		return s.envMode != "fixed"
	}
	return !sixelPaletteFixed.Load()
}

// adaptiveSixelPalette builds a median-cut palette, LUT and definitions. The
// palette is built in linear light, then snapped to the sixel percent grid.
func adaptiveSixelPalette(scaled *ImageSurface) ([][3]int32, []string, []uint8) {
	// The histogram cut returns cluster means in sRGB already; snap them to
	// the grid the terminal renders.
	pal := sixelHistCut(sixelSample(scaled), sixelMaxColors)
	palI := make([][3]int32, len(pal))
	palDef := make([]string, len(pal))
	for i, c := range pal {
		dr, pr := sixelSnap(c.R)
		dg, pg := sixelSnap(c.G)
		db, pb := sixelSnap(c.B)
		palI[i] = [3]int32{int32(dr), int32(dg), int32(db)}
		palDef[i] = ";2;" + strconv.Itoa(pr) +
			";" + strconv.Itoa(pg) +
			";" + strconv.Itoa(pb)
	}
	return palI, palDef, buildSixelLUT(palI)
}

// sixelSample views or box-averages the surface down to the median-cut budget
// in sRGB. The histogram buckets are uniform in sRGB; building them from
// linear-light values would collapse dark gradients into a handful of buckets
// and band.
func sixelSample(scaled *ImageSurface) *image.NRGBA {
	w, h := scaled.Width, scaled.Height
	if w <= 0 || h <= 0 {
		return nil
	}
	if w*h <= sixelPaletteBudget {
		// Surface pixels are straight RGBA, i.e. exactly NRGBA, so the
		// histogram reads them without a copy.
		return &image.NRGBA{Pix: scaled.Pix, Stride: scaled.Stride, Rect: image.Rect(0, 0, w, h)}
	}
	step := 2
	for (w/step)*(h/step) > sixelPaletteBudget {
		step++
	}
	sw, sh := w/step, h/step
	out := image.NewNRGBA(image.Rect(0, 0, sw, sh))
	n := step * step
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			var r, g, b int
			for yy := y * step; yy < (y+1)*step; yy++ {
				so := yy*scaled.Stride + x*step*4
				for xx := 0; xx < step; xx++ {
					o := so + xx*4
					r += int(scaled.Pix[o])
					g += int(scaled.Pix[o+1])
					b += int(scaled.Pix[o+2])
				}
			}
			d := (y*sw + x) * 4
			out.Pix[d] = byte(r / n)
			out.Pix[d+1] = byte(g / n)
			out.Pix[d+2] = byte(b / n)
			out.Pix[d+3] = 255
		}
	}
	return out
}

// Reset is a no-op: the next Render erases the previous frame's regions.
func (s *sixelEncoder) Reset(sb kittyBuffer) {}

// Render replaces the currently visible placements with the given list.
func (s *sixelEncoder) Render(sb kittyBuffer, list []ImagePlacement, cw, ch int) {
	// A palette-mode change invalidates every encoded byte: drop the caches
	// so the next frame re-quantises with the new palette.
	if g := sixelPaletteGen.Load(); g != s.modeGen {
		s.modeGen = g
		s.cache = make(map[uint64]sixelCacheEntry)
		s.order = s.order[:0]
		s.fullCache = make(map[uint64]sixelFullRaster)
		s.fullOrder = s.fullOrder[:0]
	}
	if s.cellSize != nil {
		cw, ch = s.cellSize(cw, ch)
	} else {
		cw, ch = sixelCellSize(cw, ch)
	}
	s.eraseStale(sb, list, cw, ch)
	for i := range list {
		p := &list[i]
		if !p.Surface.Valid() || p.Cols <= 0 || p.Rows <= 0 {
			continue
		}
		sx, sy, sw, sh := p.Source()
		if sw <= 0 || sh <= 0 {
			continue
		}
		dw, dh := sixelGrid(p.Cols, p.Rows, cw, ch)
		if dw <= 0 || dh <= 0 {
			continue
		}

		s.writeCursor(sb, p.Row+1, p.Col+1)

		// A whole-image raster at this zoom covers any crop, so a zoomed pan
		// re-emits a sub-rectangle instead of re-quantising.
		zoomed := sx != 0 || sy != 0 || sw != p.Surface.Width || sh != p.Surface.Height
		if zoomed {
			if fr := s.fullRaster(p.Surface, sx, sy, sw, sh, dw, dh); fr != nil {
				s.emitFullRect(sb, fr, sx, sy, sw, sh, dw, dh)
				continue
			}
		}

		key := nativeCacheKey(p.Surface.Hash(), sx, sy, sw, sh, dw, dh)
		entry, ok := s.cache[key]
		if !ok {
			entry = sixelCacheEntry{data: s.encode(p.Surface, sx, sy, sw, sh, dw, dh)}
			s.cache[key] = entry
			s.order = append(s.order, key)
			if len(s.order) > sixelCacheLimit {
				delete(s.cache, s.order[0])
				s.order = s.order[1:]
			}
		}
		sb.WriteString(entry.data)
	}
	s.prevCells = s.cellRects(list)
}

// cellRects extracts the drawable placement rectangles of list.
func (s *sixelEncoder) cellRects(list []ImagePlacement) []sixelCellRect {
	out := make([]sixelCellRect, 0, len(list))
	for i := range list {
		p := &list[i]
		if !p.Surface.Valid() || p.Cols <= 0 || p.Rows <= 0 {
			continue
		}
		if _, _, sw, sh := p.Source(); sw <= 0 || sh <= 0 {
			continue
		}
		out = append(out, sixelCellRect{p.Col, p.Row, p.Cols, p.Rows})
	}
	return out
}

// eraseStale paints a transparent DCS image over the previous frame's cells
// that the new placements no longer cover.
func (s *sixelEncoder) eraseStale(sb kittyBuffer, list []ImagePlacement, cw, ch int) {
	if len(s.prevCells) == 0 {
		return
	}
	covered := s.cellRects(list)
	for i := range s.prevCells {
		pieces := []sixelCellRect{s.prevCells[i]}
		for _, nc := range covered {
			var next []sixelCellRect
			for _, pc := range pieces {
				next = append(next, subtractCellRect(pc, nc)...)
			}
			pieces = next
			if len(pieces) == 0 {
				break
			}
		}
		for _, piece := range pieces {
			dw, dh := sixelGrid(piece.Cols, piece.Rows, cw, ch)
			s.writeCursor(sb, piece.Row+1, piece.Col+1)
			sb.WriteString("\x1bP0;1;8q\"1;1;")
			sb.WriteString(strconv.Itoa(dw))
			sb.WriteByte(';')
			sb.WriteString(strconv.Itoa(dh))
			sb.WriteString("\x1b\\")
		}
	}
}

// subtractCellRect returns the parts of a not covered by b, at most four
// bands around b. Non-overlapping rectangles return a unchanged.
func subtractCellRect(a, b sixelCellRect) []sixelCellRect {
	if b.Col >= a.Col+a.Cols || a.Col >= b.Col+b.Cols ||
		b.Row >= a.Row+a.Rows || a.Row >= b.Row+b.Rows {
		return []sixelCellRect{a}
	}
	out := make([]sixelCellRect, 0, 4)
	// Band above b, and the band below it, span the full width of a.
	if b.Row > a.Row {
		out = append(out, sixelCellRect{a.Col, a.Row, a.Cols, b.Row - a.Row})
	}
	if a.Row+a.Rows > b.Row+b.Rows {
		out = append(out, sixelCellRect{a.Col, b.Row + b.Rows, a.Cols, a.Row + a.Rows - (b.Row + b.Rows)})
	}
	// Left and right of b, restricted to b's row span, so the pieces never
	// overlap the bands above and below.
	top := max(a.Row, b.Row)
	bot := min(a.Row+a.Rows, b.Row+b.Rows)
	if b.Col > a.Col {
		out = append(out, sixelCellRect{a.Col, top, b.Col - a.Col, bot - top})
	}
	if a.Col+a.Cols > b.Col+b.Cols {
		out = append(out, sixelCellRect{b.Col + b.Cols, top, a.Col + a.Cols - (b.Col + b.Cols), bot - top})
	}
	return out
}

// EraseAll paints a transparent image over every previous placement and
// forgets them; called when the protocol is about to change.
func (s *sixelEncoder) EraseAll(sb kittyBuffer, cw, ch int) {
	if len(s.prevCells) == 0 {
		return
	}
	if s.cellSize != nil {
		cw, ch = s.cellSize(cw, ch)
	} else {
		cw, ch = sixelCellSize(cw, ch)
	}
	for _, pc := range s.prevCells {
		dw, dh := sixelGrid(pc.Cols, pc.Rows, cw, ch)
		s.writeCursor(sb, pc.Row+1, pc.Col+1)
		sb.WriteString("\x1bP0;1;8q\"1;1;")
		sb.WriteString(strconv.Itoa(dw))
		sb.WriteByte(';')
		sb.WriteString(strconv.Itoa(dh))
		sb.WriteString("\x1b\\")
	}
	s.prevCells = nil
}

func (s *sixelEncoder) writeCursor(sb kittyBuffer, row, col int) {
	sb.WriteString("\x1b[")
	sixelWriteCoord(sb, row)
	sb.WriteByte(';')
	sixelWriteCoord(sb, col)
	sb.WriteByte('H')
}

// sixelWriteCoord appends a coordinate digit by digit through WriteByte so
// the cache-hit path stays allocation-free through the kittyBuffer interface.
func sixelWriteCoord(sb kittyBuffer, n int) {
	if n >= 10 {
		sixelWriteCoord(sb, n/10)
	}
	sb.WriteByte(byte('0' + n%10))
}

// sixelWriteInt appends a non-negative integer in decimal without allocating.
func sixelWriteInt(sb *strings.Builder, scratch *[16]byte, v int) {
	sb.Write(strconv.AppendInt(scratch[:0], int64(v), 10))
}

// encode scales the crop to the destination size, quantises it and returns one
// complete DCS string, using the fixed cube or one median-cut palette.
func (s *sixelEncoder) encode(surf *ImageSurface, sx, sy, sw, sh, dw, dh int) string {
	src := surf
	if sx != 0 || sy != 0 || sw != surf.Width || sh != surf.Height {
		src = surf.Crop(sx, sy, sw, sh)
	}
	scaled := ScaleSurface(src, dw, dh)
	if scaled == nil {
		return ""
	}

	var sb strings.Builder
	var scratch [16]byte
	// Pre-size; a wrong guess costs one growth instead of many.
	sb.Grow(dw*dh/2 + 255*(dh/6/8+16) + 64)
	// P2=1 keeps content behind transparent pixels; "1;1;W;H declares square pixels.
	sb.WriteString("\x1bP0;1;8q\"1;1;")
	sixelWriteInt(&sb, &scratch, dw)
	sb.WriteByte(';')
	sixelWriteInt(&sb, &scratch, dh)

	idx := s.reuseIdx(dw * dh)
	palDef := s.quantizeScaled(scaled, idx)
	remap, regs := sixelRegisters(idx)
	if len(regs) == 0 {
		return ""
	}
	for _, p := range regs {
		sb.WriteByte('#')
		sixelWriteInt(&sb, &scratch, remap[p])
		sb.WriteString(palDef[p])
	}
	s.sixelEmitData(&sb, idx, remap, len(regs), dw, dh)
	sb.WriteString("\x1b\\")
	return sb.String()
}

// fullRaster returns the whole-image raster for the placement's zoom, encoding
// it when absent; nil when it would exceed sixelFullRasterCap.
func (s *sixelEncoder) fullRaster(surf *ImageSurface, sx, sy, sw, sh, dw, dh int) *sixelFullRaster {
	if sw <= 0 || sh <= 0 {
		return nil
	}
	// The cell grid scales each axis independently, so the raster follows the
	// same per-axis mapping.
	fullDw := int(float64(surf.Width)*float64(dw)/float64(sw) + 0.5)
	fullDh := int(float64(surf.Height)*float64(dh)/float64(sh) + 0.5)
	if fullDw < dw || fullDh < dh || fullDw*fullDh > sixelFullRasterCap {
		return nil
	}
	key := nativeCacheKey(surf.Hash(), fullDw, fullDh)
	if fr, ok := s.fullCache[key]; ok {
		return &fr
	}
	fr := s.encodeFull(surf, fullDw, fullDh)
	if fr == nil {
		return nil
	}
	s.fullCache[key] = *fr
	s.fullOrder = append(s.fullOrder, key)
	if len(s.fullOrder) > sixelFullCacheLimit {
		delete(s.fullCache, s.fullOrder[0])
		s.fullOrder = s.fullOrder[1:]
	}
	return fr
}

// encodeFull scales the whole surface to the zoom raster and quantises it
// once with a single palette. The index buffer is owned by the cache entry,
// so it is not reused.
func (s *sixelEncoder) encodeFull(surf *ImageSurface, fullDw, fullDh int) *sixelFullRaster {
	scaled := ScaleSurface(surf, fullDw, fullDh)
	if scaled == nil {
		return nil
	}
	idx := make([]byte, fullDw*fullDh)
	st, ok := s.encodeStripe(scaled, idx)
	if !ok {
		return nil
	}
	return &sixelFullRaster{idx: idx, stripe: st, dw: fullDw, dh: fullDh}
}

// encodeStripe quantises scaled into idx with one palette spanning the raster.
func (s *sixelEncoder) encodeStripe(scaled *ImageSurface, idx []byte) (sixelStripe, bool) {
	palDef := s.quantizeScaled(scaled, idx)
	remap, regs := sixelRegisters(idx)
	if len(regs) == 0 {
		return sixelStripe{}, false
	}
	return sixelStripe{regs: regs, remap: remap, palDef: palDef}, true
}

// sixelQuantize maps the surface to the fixed-palette indices with
// Floyd-Steinberg dithering.
func sixelQuantize(surf *ImageSurface, idx []byte) {
	sixelQuantizePal(surf, idx, sixelLUT[:], sixelPalI[:])
}

// quantizeScaled dithers scaled into idx for the live palette mode, returning
// the palette definitions for the register header.
func (s *sixelEncoder) quantizeScaled(scaled *ImageSurface, idx []byte) []string {
	if s.adaptive() {
		palI, palDef, lut := adaptiveSixelPalette(scaled)
		sixelQuantizePal(scaled, idx, lut, palI)
		return palDef
	}
	sixelQuantize(scaled, idx)
	return sixelPalDef[:]
}

// sixelQuantizePal dithers with the given LUT and palette. Transparent pixels
// become the sentinel and neither receive nor diffuse error. Rows are scanned
// serpentine, which cancels the diagonal streaks a one-directional scan leaves.
func sixelQuantizePal(surf *ImageSurface, idx []byte, lut []uint8, palI [][3]int32) {
	w, h := surf.Width, surf.Height
	pix, stride, opaque := surf.Pix, surf.Stride, surf.Opaque

	cur := make([][3]int32, w+2)
	next := make([][3]int32, w+2)
	for y := 0; y < h; y++ {
		so := y * stride
		do := y * w
		if y&1 == 0 {
			// Left to right: 7/16 to the right, 3/16 down, 5/16 down-right,
			// 1/16 down-right-right. cur[x+1] is the error pending for column x.
			for x := 0; x < w; x++ {
				if er, eg, eb, skip := sixelQuantizePixel(pix, stride, idx, lut, palI, cur, so, do, x, opaque); !skip {
					cur[x+2][0] += er * 7
					cur[x+2][1] += eg * 7
					cur[x+2][2] += eb * 7
					next[x][0] += er * 3
					next[x][1] += eg * 3
					next[x][2] += eb * 3
					next[x+1][0] += er * 5
					next[x+1][1] += eg * 5
					next[x+1][2] += eb * 5
					next[x+2][0] += er
					next[x+2][1] += eg
					next[x+2][2] += eb
				}
			}
		} else {
			// Right to left, mirrored weights; the left edge has no neighbours
			// to diffuse into, so the same-row and down-left terms are skipped.
			for x := w - 1; x >= 0; x-- {
				if er, eg, eb, skip := sixelQuantizePixel(pix, stride, idx, lut, palI, cur, so, do, x, opaque); !skip {
					if x > 0 {
						cur[x][0] += er * 7
						cur[x][1] += eg * 7
						cur[x][2] += eb * 7
					}
					next[x][0] += er * 3
					next[x][1] += eg * 3
					next[x][2] += eb * 3
					if x > 0 {
						next[x-1][0] += er * 5
						next[x-1][1] += eg * 5
						next[x-1][2] += eb * 5
					}
					if x > 1 {
						next[x-2][0] += er
						next[x-2][1] += eg
						next[x-2][2] += eb
					}
				}
			}
		}
		cur, next = next, cur
		clear(next)
	}
}

// sixelQuantizePixel maps one pixel to the palette's LUT entry, returning the
// quantisation error (zero when the pixel is transparent and must be skipped).
func sixelQuantizePixel(pix []byte, stride int, idx []byte, lut []uint8, palI [][3]int32, cur [][3]int32, so, do, x int, opaque bool) (er, eg, eb int32, skip bool) {
	o := so + x*4
	if !opaque {
		if pix[o+3] == 0 {
			idx[do+x] = sixelIndexTransparent
			return 0, 0, 0, true
		}
		// Half-transparent pixels draw as their own colour: sixel is opaque
		// or untouched only, and blending with unknown text below is not
		// expressible.
	}
	r := clamp255(int32(pix[o]) + cur[x+1][0]/16)
	g := clamp255(int32(pix[o+1]) + cur[x+1][1]/16)
	b := clamp255(int32(pix[o+2]) + cur[x+1][2]/16)
	pi := int(lut[lutIndex(uint8(r), uint8(g), uint8(b))])
	idx[do+x] = byte(pi)
	return int32(r) - palI[pi][0], int32(g) - palI[pi][1], int32(b) - palI[pi][2], false
}

func clamp255(v int32) int32 {
	return min(int32(255), max(int32(0), v))
}

// lutIndex packs 8-bit RGB into the 15-bit key of sixelLUT.
func lutIndex(r, g, b byte) int {
	return int(r>>3)<<10 | int(g>>3)<<5 | int(b>>3)
}

// sixelRegisters compacts the palette to the entries the image uses, returning
// each palette index's register number. Register 0 is reserved (colour 0 is
// transparent under P2=1), so real colours start at 1.
func sixelRegisters(idx []byte) (remap []int, regs []int) {
	var used [256]bool
	for _, v := range idx {
		if v != sixelIndexTransparent {
			used[v] = true
		}
	}
	remap = make([]int, 256)
	for i := range remap {
		remap[i] = -1
	}
	regs = make([]int, 0, 256)
	for p := 0; p < 256; p++ {
		if used[p] {
			remap[p] = len(regs) + 1 // register 0 stays reserved
			regs = append(regs, p)
		}
	}
	return remap, regs
}

// sixelEmitData turns quantised pixels into RLE-compressed scanlines, one pass
// per register per band.
func (s *sixelEncoder) sixelEmitData(sb *strings.Builder, idx []byte, remap []int, nreg, dw, dh int) {
	nbands := (dh + 5) / 6
	workers := scaleWorkers
	// Bands are independent apart from the '-' separator; small rasters stay serial.
	if nbands < 2*workers {
		sixelEmitBands(sb, idx, remap, nreg, dw, dh, 0, nbands,
			s.reuseEmitBits(dw*(nreg+1)), s.reuseEmitUsed(nreg+1))
		return
	}

	outs := make([]strings.Builder, workers)
	bitsAll := s.reuseEmitBits(workers * dw * (nreg + 1))
	usedAll := s.reuseEmitUsed(workers * (nreg + 1))
	bandsPer := (nbands + workers - 1) / workers
	// Pre-size per-worker builders so they grow at most once.
	for i := range outs {
		outs[i].Grow(dw*dh/(2*workers) + nreg*(bandsPer*3+16) + 64)
	}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		b0 := w * bandsPer
		b1 := b0 + bandsPer
		if b1 > nbands {
			b1 = nbands
		}
		if b0 >= b1 {
			continue
		}
		wg.Add(1)
		go func(w, b0, b1 int) {
			defer wg.Done()
			sixelEmitBands(&outs[w], idx, remap, nreg, dw, dh, b0, b1,
				bitsAll[w*dw*(nreg+1):(w+1)*dw*(nreg+1)], usedAll[w*(nreg+1):(w+1)*(nreg+1)])
		}(w, b0, b1)
	}
	wg.Wait()
	for i := range outs {
		sb.WriteString(outs[i].String())
	}
}

// sixelEmitBands emits the bands in [b0, b1). The '-' separator precedes every
// band but the global first, so splitting across workers matches the serial
// pass byte for byte.
func sixelEmitBands(sb *strings.Builder, idx []byte, remap []int, nreg, dw, dh, b0, b1 int, bits []byte, bandUsed []bool) {
	for band := b0; band < b1; band++ {
		if band > 0 {
			sb.WriteByte('-')
		}
		clear(bits)
		clear(bandUsed)
		sixelBuildBand(bits, bandUsed, idx, dw, remap, band*6, min(band*6+6, dh), 0, dw, dw)
		sixelEmitBandRLE(sb, bits, bandUsed, nreg, dw)
	}
}

// sixelBuildBand fills the bit planes and used marks for one band: the rows
// [y0,y1) of buf (row width rowW) restricted to columns [x0,x1), packed into
// dw output columns.
func sixelBuildBand(bits []byte, used []bool, buf []byte, rowW int, remap []int, y0, y1, x0, x1, dw int) {
	for p, y := 0, y0; y < y1; p, y = p+1, y+1 {
		mask := byte(1 << uint(p))
		row := buf[y*rowW : y*rowW+rowW]
		for x := x0; x < x1; x++ {
			if c := remap[row[x]]; c >= 0 {
				bits[c*dw+x-x0] |= mask
				used[c] = true
			}
		}
	}
}

// sixelEmitBandRLE writes one band's register separators and RLE runs from its
// bit planes. Trailing blanks are skipped (the following '$' or '-' returns the
// cursor to the edge); interior gaps must emit a zero-bit run.
func sixelEmitBandRLE(sb kittyBuffer, bits []byte, used []bool, nreg, dw int) {
	first := true
	for r := 1; r <= nreg; r++ {
		if !used[r] {
			continue
		}
		if !first {
			sb.WriteByte('$')
		}
		first = false
		sb.WriteByte('#')
		sixelWriteCoord(sb, r)
		base := r * dw
		end := dw
		for end > 0 && bits[base+end-1] == 0 {
			end--
		}
		var ch byte
		cnt := 0
		for x := 0; x < end; x++ {
			b := bits[base+x]
			if b != ch {
				if cnt > 0 {
					sixelRun(sb, ch, cnt)
				}
				ch = b
				cnt = 0
			}
			cnt++
		}
		if cnt > 0 {
			sixelRun(sb, ch, cnt)
		}
	}
}

// sixelStripe is one palette region of a raster: the registers it uses and
// their compact numbering.
type sixelStripe struct {
	regs   []int
	remap  []int
	palDef []string
}

// sixelFullRaster is the quantised whole image at one zoom level: the visible
// crop of a placement is a sub-rectangle of it, so panning re-emits bytes
// instead of re-quantising.
type sixelFullRaster struct {
	idx    []byte
	stripe sixelStripe
	dw, dh int
}

// emitFullRect emits the sub-rectangle of the whole-image raster that the
// placement's crop covers, as a fresh raster at the placement's size.
func (s *sixelEncoder) emitFullRect(sb kittyBuffer, fr *sixelFullRaster, sx, sy, sw, sh, dw, dh int) {
	x0 := int(float64(sx)*float64(dw)/float64(sw) + 0.5)
	y0 := int(float64(sy)*float64(dh)/float64(sh) + 0.5)
	x1 := min(x0+dw, fr.dw)
	y1 := min(y0+dh, fr.dh)
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1-x0 <= 0 || y1-y0 <= 0 {
		return
	}
	sb.WriteString("\x1bP0;1;8q\"1;1;")
	sixelWriteCoord(sb, x1-x0)
	sb.WriteByte(';')
	sixelWriteCoord(sb, y1-y0)
	s.sixelEmitRectData(sb, fr, x0, y0, x1, y1)
	sb.WriteString("\x1b\\")
}

// sixelEmitRectData emits the bands of fr that intersect [y0,y1), each band's
// data restricted to columns [x0,x1). Bands are numbered from the top of the
// visible rectangle: the first band covers rows [y0, y0+6) and lands on raster
// rows 0..5. The palette is defined once before the first band.
func (s *sixelEncoder) sixelEmitRectData(sb kittyBuffer, fr *sixelFullRaster, x0, y0, x1, y1 int) {
	st := &fr.stripe
	for _, p := range st.regs {
		sb.WriteByte('#')
		sixelWriteCoord(sb, st.remap[p])
		sb.WriteString(st.palDef[p])
	}
	for band := 0; band < (y1-y0+5)/6; band++ {
		f0 := y0 + band*6
		if band > 0 {
			sb.WriteByte('-')
		}
		s.sixelEmitRectBand(sb, fr, st, x0, x1, f0, min(f0+6, y1))
	}
}

// sixelEmitRectBand emits one band of the visible sub-rectangle: the bit
// planes of the stripe's registers restricted to columns [x0,x1) and rows
// [f0,f1) of the whole-image raster.
func (s *sixelEncoder) sixelEmitRectBand(sb kittyBuffer, fr *sixelFullRaster, st *sixelStripe, x0, x1, f0, f1 int) {
	nreg := len(st.regs)
	dw := x1 - x0
	bits := s.reuseEmitBits(dw * (nreg + 1))
	bandUsed := s.reuseEmitUsed(nreg + 1)
	clear(bits)
	clear(bandUsed)
	sixelBuildBand(bits, bandUsed, fr.idx, fr.dw, st.remap, f0, f1, x0, x1, dw)
	sixelEmitBandRLE(sb, bits, bandUsed, nreg, dw)
}

// sixelRun writes one sixel character (or a repeat introducer) for cnt
// consecutive columns of the same bit pattern.
func sixelRun(sb kittyBuffer, ch byte, cnt int) {
	if cnt <= 0 {
		return
	}
	s := byte(63 + ch)
	for ; cnt > 255; cnt -= 255 {
		sb.WriteString("!255")
		sb.WriteByte(s)
	}
	switch cnt {
	case 1:
		sb.WriteByte(s)
	case 2:
		sb.WriteByte(s)
		sb.WriteByte(s)
	case 3:
		sb.WriteByte(s)
		sb.WriteByte(s)
		sb.WriteByte(s)
	default:
		sb.WriteByte('!')
		sixelWriteCoord(sb, cnt)
		sb.WriteByte(s)
	}
}
