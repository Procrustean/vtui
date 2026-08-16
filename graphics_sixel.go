package vtui

import (
	"image"
	"image/color"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/soniakeys/quant/median"
)

// Sixel output backend: the lowest common denominator of terminal graphics,
// which is what makes images work on Windows Terminal, conhost and the ConPTY
// bridge. Only the modern ConPTY build (Windows Terminal 1.22+) forwards image
// escapes, so detection queries DA1 rather than assuming it.
//
// Sixel has no server-side image store, so the encoder caches the *encoded*
// bytes keyed on surface content, crop and destination size: a still picture
// or a pan inside a cached crop costs a cursor move and a byte copy, like the
// kitty backend's upload cache.

const (
	// sixelCacheLimit bounds the encoded images kept in memory: a viewer
	// shows one picture at a time, a gallery a screenful.
	sixelCacheLimit = 48

	// sixelFullCacheLimit bounds whole-image rasters; each carries an index
	// buffer of up to sixelFullRasterCap bytes, so a few suffice.
	sixelFullCacheLimit = 4

	// sixelMaxColors is the colour register count; one value is the
	// transparent sentinel, so the palette has 255 entries.
	sixelMaxColors = 255

	// sixelCellFallbackW/H is the assumed cell geometry when the terminal
	// cannot report one, matching the viewer's fallback so placement and
	// rendering agree on the aspect ratio.
	sixelCellFallbackW = 8
	sixelCellFallbackH = 16

	// sixelIndexTransparent marks a zero-alpha pixel: left unencoded so P2=1
	// keeps whatever the text layer drew there.
	sixelIndexTransparent = 0xFF
)

// sixelFullRasterCap bounds the whole-image raster kept for pan re-emits;
// beyond it the per-crop path re-quantises every frame as before. A var so
// tests can force the fallback without huge allocations.
var sixelFullRasterCap = 5 << 20

// sixelPaletteMode is the palette mode used when VTUI_SIXEL_PALETTE is unset:
// "tiled" (per-stripe median-cut, the default), "adaptive" (one median-cut
// palette) or "fixed" (the colour cube).
var sixelPaletteMode = "tiled"

// SetSixelPaletteMode sets the palette mode used when the environment does
// not override it. Modes: "tiled" (default), "adaptive", "fixed".
func SetSixelPaletteMode(mode string) { sixelPaletteMode = mode }

// sixelGrid returns the sixel raster size for a cell rectangle: with
// Pan;Pad = 1;1, a cols x rows box rasterises to cols*cw columns and rows*ch
// rows. The last band may be partial; the emit loop leaves rows beyond dh unset.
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

// sixelCellSize resolves the cell geometry to rasterise to. conhost draws
// sixel into a fixed 10x20 virtual cell whatever the font is, so WSL sessions
// (WT_SESSION) and native Windows builds use that too. Terminals that
// rasterise sixel themselves — WezTerm in particular — keep their font cell
// even on Windows; elsewhere the reported cell wins, falling back to 8x16.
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

// sixelPalette is the fixed 255-colour palette every image is quantised to:
// the 6x6x6 cube plus 39 greys. Fixed keeps encoding deterministic and
// allocation-free; the dither below hides the banding it would otherwise show.
var sixelPalette [sixelMaxColors][3]byte

// sixelPalI is the palette as int32, used by the dithering error paths.
var sixelPalI [sixelMaxColors][3]int32

// sixelLUT maps 15-bit RGB (5 bits per channel) to the nearest palette entry,
// making per-pixel quantisation a single lookup.
var sixelLUT [1 << 15]uint8

// sixelPalDef caches the ";2;R;G;B" colour triple per entry so the register
// header emits one string instead of formatting three percentages each.
var sixelPalDef [sixelMaxColors]string

func init() {
	i := 0
	for r := 0; r < 6; r++ {
		for g := 0; g < 6; g++ {
			for b := 0; b < 6; b++ {
				c := [3]byte{byte(r * 51), byte(g * 51), byte(b * 51)}
				sixelPalette[i] = c
				sixelPalI[i] = [3]int32{int32(c[0]), int32(c[1]), int32(c[2])}
				i++
			}
		}
	}
	for g := 0; g < 39; g++ {
		v := byte(g * 255 / 38)
		c := [3]byte{v, v, v}
		sixelPalette[i] = c
		sixelPalI[i] = [3]int32{int32(c[0]), int32(c[1]), int32(c[2])}
		i++
	}

	copy(sixelLUT[:], buildSixelLUT(sixelPalI[:]))

	for p := 0; p < sixelMaxColors; p++ {
		c := sixelPalette[p]
		sixelPalDef[p] = ";2;" + strconv.Itoa(int(c[0])*100/255) +
			";" + strconv.Itoa(int(c[1])*100/255) +
			";" + strconv.Itoa(int(c[2])*100/255)
	}
}

// buildSixelLUT maps 15-bit RGB (5 bits per channel) to the nearest palette entry.
func buildSixelLUT(palI [][3]int32) []uint8 {
	lut := make([]uint8, 1<<15)
	for k := range lut {
		r := int32(k>>10&31)<<3 | 4
		g := int32(k>>5&31)<<3 | 4
		b := int32(k&31)<<3 | 4
		best, bestd := 0, int32(1<<31-1)
		for j := 0; j < len(palI); j++ {
			dr := r - palI[j][0]
			dg := g - palI[j][1]
			db := b - palI[j][2]
			if d := dr*dr + dg*dg + db*db; d < bestd {
				best, bestd = j, d
				if d == 0 {
					break
				}
			}
		}
		lut[k] = uint8(best)
	}
	return lut
}

// sixelCellRect is one placed image expressed in cells, remembered from the
// previous frame so a placement that shrank, moved or disappeared can be
// erased. Sixel has no delete command, and terminals composite the pixels
// above the text grid, so the only way to remove them is to paint a
// transparent image over the region.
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

	// adaptive uses a median-cut palette: far less banding on photos than the
	// fixed cube. tiled splits the raster into horizontal stripes, each with
	// its own median-cut palette, so small saturated regions keep their hue
	// instead of being absorbed into a dominant neighbouring colour.
	adaptive bool
	tiled    bool

	// fullCache holds whole-image rasters at each zoom, so a pan re-emits a
	// sub-rectangle of the cached raster instead of re-quantising.
	fullCache map[uint64]sixelFullRaster
	fullOrder []uint64

	// prevCells holds the cell rectangles of the previous frame so regions
	// the new placements no longer cover can be erased. render-thread only.
	prevCells []sixelCellRect

	// Scratch reused across encodes; render-thread only, so never locked.
	idx      []byte
	emitBits []byte
	emitUsed []bool
}

// reuseIdx returns an idx-sized buffer, reusing the encoder's when it fits.
func (s *sixelEncoder) reuseIdx(n int) []byte {
	if cap(s.idx) < n {
		s.idx = make([]byte, n)
	}
	return s.idx[:n]
}

// reuseEmitBits returns an n-byte bit-plane buffer, reusing the encoder's.
func (s *sixelEncoder) reuseEmitBits(n int) []byte {
	if cap(s.emitBits) < n {
		s.emitBits = make([]byte, n)
	}
	return s.emitBits[:n]
}

// reuseEmitUsed returns an n-bool per-register mark, reusing the encoder's.
func (s *sixelEncoder) reuseEmitUsed(n int) []bool {
	if cap(s.emitUsed) < n {
		s.emitUsed = make([]bool, n)
	}
	return s.emitUsed[:n]
}

func newSixelEncoder() *sixelEncoder {
	return newSixelEncoderWith(os.Getenv)
}

// newSixelEncoderWith is newSixelEncoder with the environment injected so the
// palette mode is testable without a terminal: VTUI_SIXEL_PALETTE=tiled
// (default), adaptive or fixed.
func newSixelEncoderWith(env func(string) string) *sixelEncoder {
	mode := strings.ToLower(strings.TrimSpace(env("VTUI_SIXEL_PALETTE")))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(sixelPaletteMode))
	}
	return &sixelEncoder{
		cache:     make(map[uint64]sixelCacheEntry),
		fullCache: make(map[uint64]sixelFullRaster),
		adaptive:  mode != "fixed",
		tiled:     mode == "tiled",
	}
}

// sixelStripes returns the number of horizontal palette stripes for a raster
// of dh rows: about one per 160 rows, at most 8, at least 1.
func sixelStripes(dh int) int {
	n := dh / 160
	if n < 1 {
		n = 1
	}
	if n > 8 {
		n = 8
	}
	return n
}

// adaptiveSixelPalette builds a median-cut palette of up to 255 colours with
// its LUT and ";2;R;G;B" definitions. Large rasters are subsampled first:
// palette quality barely depends on pixel count, but median-cut cost does.
func adaptiveSixelPalette(scaled *ImageSurface) ([][3]int32, []string, []uint8) {
	// Surface RGBA is straight (non-premultiplied), i.e. exactly NRGBA, so it
	// wraps as image.NRGBA without copying.
	src := image.Image(&image.NRGBA{Pix: scaled.Pix, Stride: scaled.Stride, Rect: image.Rect(0, 0, scaled.Width, scaled.Height)})
	const budget = 1 << 18
	if scaled.Width*scaled.Height > budget {
		step := 2
		for (scaled.Width/step)*(scaled.Height/step) > budget {
			step++
		}
		sample := image.NewNRGBA(image.Rect(0, 0, scaled.Width/step, scaled.Height/step))
		for y := 0; y < scaled.Height/step; y++ {
			so := y * step * scaled.Stride
			do := y * sample.Stride
			for x := 0; x < scaled.Width/step; x++ {
				copy(sample.Pix[do+x*4:do+x*4+4], scaled.Pix[so+x*step*4:so+x*step*4+4])
			}
		}
		src = sample
	}

	pal := median.Quantizer(sixelMaxColors).Quantize(make(color.Palette, 0, sixelMaxColors), src)
	palI := make([][3]int32, len(pal))
	palDef := make([]string, len(pal))
	for i, c := range pal {
		r, g, b, _ := c.RGBA()
		r8, g8, b8 := int32(r>>8), int32(g>>8), int32(b>>8)
		palI[i] = [3]int32{r8, g8, b8}
		palDef[i] = ";2;" + strconv.Itoa(int(r8)*100/255) +
			";" + strconv.Itoa(int(g8)*100/255) +
			";" + strconv.Itoa(int(b8)*100/255)
	}
	return palI, palDef, buildSixelLUT(palI)
}

// Reset is a no-op: sixel keeps no terminal-side image store, and the stale
// regions of the previous frame are erased by the next Render, which knows
// both the old and the new placement rectangles.
func (s *sixelEncoder) Reset(sb kittyBuffer) {}

// Render replaces the currently visible placements with the given list.
func (s *sixelEncoder) Render(sb kittyBuffer, list []ImagePlacement, cw, ch int) {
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

		// A whole-image raster at the placement's zoom covers any crop, so a
		// zoomed-in pan re-emits a sub-rectangle instead of re-quantising.
		// Fit views keep the string cache: they are one encode per surface.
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

// eraseStale paints a transparent image over every cell of the previous
// frame that the new placements no longer cover, so the terminal does not
// keep the old pixels on screen. The eraser is a DCS header with P2=1
// transparency and no pixel data — terminals replace the old image cells
// with nothing, showing the text grid again.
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

// EraseAll paints a transparent image over every placement of the previous
// frame and forgets them. The renderer calls it when the protocol is about
// to change, so the terminal does not keep the old pixels on screen.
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
// complete DCS string, using the fixed cube, one median-cut palette, or a
// palette per horizontal stripe (tiled).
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
	// Pre-size the builder; a wrong guess costs one growth instead of many.
	sb.Grow(dw*dh/2 + 255*(dh/6/8+16) + 64)
	// P2=1 keeps screen content behind transparent pixels; "1;1;W;H declares
	// square pixels and the image extent.
	sb.WriteString("\x1bP0;1;8q\"1;1;")
	sixelWriteInt(&sb, &scratch, dw)
	sb.WriteByte(';')
	sixelWriteInt(&sb, &scratch, dh)

	if s.tiled {
		s.sixelEmitTiled(&sb, scaled, dw, dh)
	} else {
		idx := s.reuseIdx(dw * dh)
		var palI [][3]int32
		var palDef []string
		if s.adaptive {
			var lut []uint8
			palI, palDef, lut = adaptiveSixelPalette(scaled)
			sixelQuantizePal(scaled, idx, lut, palI)
		} else {
			palI, palDef = sixelPalI[:], sixelPalDef[:]
			sixelQuantize(scaled, idx)
		}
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
	}
	sb.WriteString("\x1b\\")
	return sb.String()
}

// sixelEmitTiled quantises the raster one stripe at a time, each with its own
// median-cut palette, and emits every stripe's register definitions before its
// bands. Stripe palettes concentrate colours where they are needed, so a small
// saturated region keeps its hue instead of blending into the dominant colour.
func (s *sixelEncoder) sixelEmitTiled(sb *strings.Builder, scaled *ImageSurface, dw, dh int) {
	n := sixelStripes(dh)
	nbands := (dh + 5) / 6
	bandH := (nbands + n - 1) / n
	idx := s.reuseIdx(dw * dh)
	var scratch [16]byte
	for st := 0; st < n; st++ {
		b0 := st * bandH
		b1 := min(b0+bandH, nbands)
		if b1 <= b0 {
			continue
		}
		y0, y1 := b0*6, min(b1*6, dh)
		// A zero-copy view of the stripe's rows, so palette and dithering
		// cost only what the stripe needs and the error resets at the seam.
		view := &ImageSurface{Pix: scaled.Pix[y0*scaled.Stride:], Stride: scaled.Stride,
			Width: scaled.Width, Height: y1 - y0, Opaque: scaled.Opaque}
		palI, palDef, lut := adaptiveSixelPalette(view)
		sixelQuantizePal(view, idx[y0*dw:], lut, palI)
		remap, regs := sixelRegisters(idx[y0*dw : y1*dw])
		for _, p := range regs {
			sb.WriteByte('#')
			sixelWriteInt(sb, &scratch, remap[p])
			sb.WriteString(palDef[p])
		}
		sixelEmitBands(sb, idx, remap, len(regs), dw, dh, b0, b1,
			s.reuseEmitBits(dw*(len(regs)+1)), s.reuseEmitUsed(len(regs)+1))
	}
}

// fullRaster returns the whole-image raster for the placement's zoom, encoding
// it when absent; nil when the raster would exceed sixelFullRasterCap, where
// the per-crop path is cheaper. The crop must fit inside the raster.
func (s *sixelEncoder) fullRaster(surf *ImageSurface, sx, sy, sw, sh, dw, dh int) *sixelFullRaster {
	if sw <= 0 || sh <= 0 {
		return nil
	}
	// The cell grid scales each axis independently (dest cells round up), so
	// the whole-image raster follows the same per-axis mapping.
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
// once, stripe by stripe in tiled mode. The index buffer is owned by the
// cache entry, so it is not reused.
func (s *sixelEncoder) encodeFull(surf *ImageSurface, fullDw, fullDh int) *sixelFullRaster {
	scaled := ScaleSurface(surf, fullDw, fullDh)
	if scaled == nil {
		return nil
	}
	idx := make([]byte, fullDw*fullDh)
	stripes := s.encodeStripes(scaled, idx, fullDw, fullDh)
	if len(stripes) == 0 {
		return nil
	}
	return &sixelFullRaster{idx: idx, stripes: stripes, dw: fullDw, dh: fullDh}
}

// encodeStripes quantises scaled into idx, returning one stripe per palette
// region: a single stripe spanning the raster in non-tiled mode, one per
// horizontal tile in tiled mode. The palette, LUT and dithering are per
// stripe, so the error resets at the seams.
func (s *sixelEncoder) encodeStripes(scaled *ImageSurface, idx []byte, dw, dh int) []sixelStripe {
	nbands := (dh + 5) / 6
	if !s.tiled {
		var palI [][3]int32
		var palDef []string
		if s.adaptive {
			var lut []uint8
			palI, palDef, lut = adaptiveSixelPalette(scaled)
			sixelQuantizePal(scaled, idx, lut, palI)
		} else {
			palI, palDef = sixelPalI[:], sixelPalDef[:]
			sixelQuantize(scaled, idx)
		}
		remap, regs := sixelRegisters(idx)
		if len(regs) == 0 {
			return nil
		}
		return []sixelStripe{{regs: regs, remap: remap, palDef: palDef, band0: 0, band1: nbands}}
	}

	n := sixelStripes(dh)
	bandH := (nbands + n - 1) / n
	stripes := make([]sixelStripe, 0, n)
	any := false
	for st := 0; st < n; st++ {
		b0 := st * bandH
		b1 := min(b0+bandH, nbands)
		if b1 <= b0 {
			continue
		}
		y0, y1 := b0*6, min(b1*6, dh)
		view := &ImageSurface{Pix: scaled.Pix[y0*scaled.Stride:], Stride: scaled.Stride,
			Width: scaled.Width, Height: y1 - y0, Opaque: scaled.Opaque}
		palI, palDef, lut := adaptiveSixelPalette(view)
		sixelQuantizePal(view, idx[y0*dw:], lut, palI)
		remap, regs := sixelRegisters(idx[y0*dw : y1*dw])
		stripes = append(stripes, sixelStripe{regs: regs, remap: remap, palDef: palDef, band0: b0, band1: b1})
		if len(regs) > 0 {
			any = true
		}
	}
	if !any {
		return nil
	}
	return stripes
}

// sixelQuantize maps the surface to the fixed-palette indices with
// Floyd-Steinberg dithering.
func sixelQuantize(surf *ImageSurface, idx []byte) {
	sixelQuantizePal(surf, idx, sixelLUT[:], sixelPalI[:])
}

// sixelQuantizePal is sixelQuantize with the palette's LUT and colours
// injected so adaptive palettes reuse the same dithering. Transparent pixels
// become the sentinel and neither receive nor diffuse error.
func sixelQuantizePal(surf *ImageSurface, idx []byte, lut []uint8, palI [][3]int32) {
	w, h := surf.Width, surf.Height
	pix, stride, opaque := surf.Pix, surf.Stride, surf.Opaque

	cur := make([][3]int32, w+2)
	next := make([][3]int32, w+2)
	for y := 0; y < h; y++ {
		so := y * stride
		do := y * w
		for x := 0; x < w; x++ {
			o := so + x*4
			if !opaque {
				a := pix[o+3]
				if a == 0 {
					idx[do+x] = sixelIndexTransparent
					continue
				}
				// Half-transparent pixels draw as their own colour: sixel is
				// opaque or untouched only, and blending with unknown text
				// below is not expressible.
			}
			r := clamp255(int32(pix[o]) + cur[x+1][0]/16)
			g := clamp255(int32(pix[o+1]) + cur[x+1][1]/16)
			b := clamp255(int32(pix[o+2]) + cur[x+1][2]/16)
			pi := int(lut[lutIndex(uint8(r), uint8(g), uint8(b))])
			idx[do+x] = byte(pi)
			er := int32(r) - palI[pi][0]
			eg := int32(g) - palI[pi][1]
			eb := int32(b) - palI[pi][2]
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
		cur, next = next, cur
		for i := range next {
			next[i] = [3]int32{}
		}
	}
}

func clamp255(v int32) int32 {
	return min(int32(255), max(int32(0), v))
}

// lutIndex packs 8-bit RGB into the 15-bit key of sixelLUT.
func lutIndex(r, g, b byte) int {
	return int(r>>3)<<10 | int(g>>3)<<5 | int(b>>3)
}

// sixelRegisters compacts the palette to the entries the image actually uses
// and returns, for each palette index, its compact register number. Register
// 0 is reserved: the DEC/libSixel convention treats colour 0 as transparent
// under P2=1, so real colours start at 1.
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

// sixelEmitData turns quantised pixels into sixel scanlines: one pass per
// colour register per band so each character carries one colour, RLE-compressed.
func (s *sixelEncoder) sixelEmitData(sb *strings.Builder, idx []byte, remap []int, nreg, dw, dh int) {
	nbands := (dh + 5) / 6
	workers := scaleWorkers
	// Bands are independent apart from the '-' separator, so they can run in
	// parallel; small rasters stay serial, where goroutine setup dominates.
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
	var scratch [16]byte
	for band := b0; band < b1; band++ {
		if band > 0 {
			sb.WriteByte('-')
		}
		clear(bits)
		for i := range bandUsed {
			bandUsed[i] = false
		}
		for p := 0; p < 6; p++ {
			y := band*6 + p
			if y >= dh {
				break
			}
			mask := byte(1 << uint(p))
			row := idx[y*dw : (y+1)*dw]
			for x := 0; x < dw; x++ {
				if r := remap[row[x]]; r >= 0 {
					bits[r*dw+x] |= mask
					bandUsed[r] = true
				}
			}
		}

		first := true
		for r := 1; r <= nreg; r++ {
			if !bandUsed[r] {
				continue
			}
			if !first {
				sb.WriteByte('$')
			}
			first = false
			sb.WriteByte('#')
			sixelWriteInt(sb, &scratch, r)
			base := r * dw
			// Blank columns still advance the sixel cursor, so each gap needs a
			// zero-bit character or everything to the right shifts left and the
			// picture tears into diagonal stripes. Trailing blanks can be
			// skipped: the following '$' or '-' returns the cursor to the edge.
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
}

// sixelStripe is one horizontal palette region of a raster: the registers
// used within its bands and their compact numbering. Stripe palettes are
// emitted (re)defined when a band enters the stripe, so each tile of the
// image gets colours concentrated on its own content.
type sixelStripe struct {
	regs   []int
	remap  []int
	palDef []string
	band0  int
	band1  int
}

// sixelFullRaster is the quantised whole image at one zoom level: the visible
// crop of a placement is a sub-rectangle of it, so panning re-emits bytes
// instead of re-quantising.
type sixelFullRaster struct {
	idx     []byte
	stripes []sixelStripe
	dw, dh  int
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
// data restricted to columns [x0,x1) and using its stripe's palette, so the
// raster a terminal receives is exactly the visible rectangle. Bands are
// numbered from the top of the visible rectangle, not of the whole image:
// the first band covers rows [y0, y0+6) and lands on raster rows 0..5.
// Stripe register definitions are emitted when a band enters a new stripe.
func (s *sixelEncoder) sixelEmitRectData(sb kittyBuffer, fr *sixelFullRaster, x0, y0, x1, y1 int) {
	nbands := (y1 - y0 + 5) / 6
	curStripe := -1
	si := 0
	for band := 0; band < nbands; band++ {
		f0 := y0 + band*6
		f1 := min(f0+6, y1)
		for si < len(fr.stripes) && fr.stripes[si].band1*6 <= f0 {
			si++
		}
		if si >= len(fr.stripes) {
			break
		}
		if band > 0 {
			sb.WriteByte('-')
		}
		if si != curStripe {
			for _, p := range fr.stripes[si].regs {
				sb.WriteByte('#')
				sixelWriteCoord(sb, fr.stripes[si].remap[p])
				sb.WriteString(fr.stripes[si].palDef[p])
			}
			curStripe = si
		}
		s.sixelEmitRectBand(sb, fr, &fr.stripes[si], x0, x1, f0, f1)
	}
}

// sixelEmitRectBand emits one band of the visible sub-rectangle: the bit
// planes of the stripe's registers restricted to columns [x0,x1) and rows
// [f0,f1) of the whole-image raster, drawn as rows 0..f1-f0-1 of the band.
func (s *sixelEncoder) sixelEmitRectBand(sb kittyBuffer, fr *sixelFullRaster, st *sixelStripe, x0, x1, f0, f1 int) {
	nreg := len(st.regs)
	dw := x1 - x0
	bits := s.reuseEmitBits(dw * (nreg + 1))
	bandUsed := s.reuseEmitUsed(nreg + 1)
	clear(bits)
	for i := range bandUsed {
		bandUsed[i] = false
	}
	for p := 0; p < 6; p++ {
		yy := f0 + p
		if yy >= f1 {
			break
		}
		mask := byte(1 << uint(p))
		row := fr.idx[yy*fr.dw : yy*fr.dw+fr.dw]
		for x := x0; x < x1; x++ {
			if r := st.remap[row[x]]; r >= 0 {
				bits[r*dw+(x-x0)] |= mask
				bandUsed[r] = true
			}
		}
	}
	first := true
	for r := 1; r <= nreg; r++ {
		if !bandUsed[r] {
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
