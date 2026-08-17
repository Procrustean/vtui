package vtui

// Histogram median-cut palette: bins the sRGB sample at 6 bits per channel
// and splits boxes at the weighted median. Every split scans the volume of
// one box only, so the whole cut visits each occupied bin once per split
// level — linear in the bins, where a sort-based median cut pays O(n log n)
// per split over the pixel list.

import (
	"image"
	"image/color"
)

const (
	// sixelHistBits is the bits per channel of the histogram buckets.
	sixelHistBits = 6
	// sixelHistSize is the resulting bucket count, 64^3.
	sixelHistSize = 1 << (sixelHistBits * 3)
)

// sixelHistBox is one box of the cut: half-open bucket ranges per channel.
// leaf marks a box whose pixels all share one bucket (nothing left to split);
// its range stays intact so the cluster mean is still computed.
type sixelHistBox struct {
	r0, r1, g0, g1, b0, b1 int
	count                  int
	leaf                   bool
}

func (b *sixelHistBox) volume() int {
	return (b.r1 - b.r0) * (b.g1 - b.g0) * (b.b1 - b.b0)
}

// sixelHistCut runs the median cut on the histogram of src (alpha ignored;
// the pixel channels are sRGB, matching the uniform buckets) and returns the
// palette as sRGB bytes, at most maxColors entries, ordered as the boxes were
// split.
func sixelHistCut(src *image.NRGBA, maxColors int) []color.NRGBA {
	h := make([]uint32, sixelHistSize)
	shift := 8 - sixelHistBits
	for y := 0; y < src.Rect.Dy(); y++ {
		off := y * src.Stride
		for x := 0; x < src.Rect.Dx(); x++ {
			o := off + x*4
			key := (uint32(src.Pix[o])>>shift)<<(2*sixelHistBits) |
				(uint32(src.Pix[o+1])>>shift)<<sixelHistBits |
				uint32(src.Pix[o+2])>>shift
			h[key]++
		}
	}
	var total uint32
	for _, c := range h {
		total += c
	}
	if total == 0 || maxColors <= 0 {
		return nil
	}

	side := 1 << sixelHistBits
	boxes := []sixelHistBox{{0, side, 0, side, 0, side, int(total), false}}
	for len(boxes) < maxColors {
		bi, span := -1, 0
		for i := range boxes {
			b := &boxes[i]
			if b.count <= 0 || b.volume() <= 1 || b.leaf {
				continue
			}
			if s := (b.r1 - b.r0) + (b.g1 - b.g0) + (b.b1 - b.b0); s > span {
				span, bi = s, i
			}
		}
		if bi < 0 {
			break
		}
		lo, hi, ok := splitHistBox(&boxes[bi], h)
		if !ok {
			boxes[bi].leaf = true
			continue
		}
		boxes[bi] = lo
		boxes = append(boxes, hi)
	}

	// Single-bin boxes hold all their pixels in one bucket, so a bin-centre
	// mean would shift a uniform region by up to 2; their exact means come
	// from one pass over the sample, which photos with no such boxes skip.
	var singleAt []int
	var singleSum [][3]uint64
	singleAt = make([]int, len(boxes))
	for i := range singleAt {
		singleAt[i] = -1
	}
	for i := range boxes {
		b := &boxes[i]
		if b.count > 0 && b.volume() == 1 {
			singleAt[i] = len(singleSum)
			singleSum = append(singleSum, [3]uint64{})
		}
	}
	if len(singleSum) > 0 {
		idx := make([]int16, sixelHistSize)
		for i := range idx {
			idx[i] = -1
		}
		for i := range boxes {
			if singleAt[i] >= 0 {
				b := &boxes[i]
				idx[uint32(b.r0)<<(2*sixelHistBits)|uint32(b.g0)<<sixelHistBits|uint32(b.b0)] = int16(singleAt[i])
			}
		}
		for y := 0; y < src.Rect.Dy(); y++ {
			off := y * src.Stride
			for x := 0; x < src.Rect.Dx(); x++ {
				o := off + x*4
				key := (uint32(src.Pix[o])>>shift)<<(2*sixelHistBits) |
					(uint32(src.Pix[o+1])>>shift)<<sixelHistBits |
					uint32(src.Pix[o+2])>>shift
				if si := idx[key]; si >= 0 {
					s := &singleSum[si]
					s[0] += uint64(src.Pix[o])
					s[1] += uint64(src.Pix[o+1])
					s[2] += uint64(src.Pix[o+2])
				}
			}
		}
	}

	pal := make([]color.NRGBA, 0, len(boxes))
	for i := range boxes {
		b := &boxes[i]
		if b.count <= 0 {
			continue
		}
		var sr, sg, sb uint64
		n := b.count
		if si := singleAt[i]; si >= 0 {
			sr, sg, sb = singleSum[si][0], singleSum[si][1], singleSum[si][2]
		} else {
			for ri := b.r0; ri < b.r1; ri++ {
				for gi := b.g0; gi < b.g1; gi++ {
					row := uint32(ri)<<(2*sixelHistBits) | uint32(gi)<<sixelHistBits
					for bi := b.b0; bi < b.b1; bi++ {
						if c := h[row|uint32(bi)]; c > 0 {
							sr += uint64(c) * (uint64(ri)<<shift | 1<<(shift-1))
							sg += uint64(c) * (uint64(gi)<<shift | 1<<(shift-1))
							sb += uint64(c) * (uint64(bi)<<shift | 1<<(shift-1))
						}
					}
				}
			}
		}
		pal = append(pal, color.NRGBA{
			R: uint8(sr / uint64(n)),
			G: uint8(sg / uint64(n)),
			B: uint8(sb / uint64(n)),
			A: 255,
		})
	}
	return pal
}

// splitHistBox splits b at the weighted median along its widest splittable
// channel (falling back to narrower axes when the widest holds all its
// pixels in one plane) and returns the two halves with exact pixel counts.
func splitHistBox(b *sixelHistBox, h []uint32) (lo, hi sixelHistBox, ok bool) {
	lo, hi = *b, *b
	half := uint32((b.count + 1) / 2)

	// Axes in descending span order (stable, so ties keep R,G,B order).
	axes := [3]int{0, 1, 2}
	spans := [3]int{b.r1 - b.r0, b.g1 - b.g0, b.b1 - b.b0}
	for i := 1; i < 3; i++ {
		for j := i; j > 0 && spans[axes[j]] > spans[axes[j-1]]; j-- {
			axes[j], axes[j-1] = axes[j-1], axes[j]
		}
	}

	for _, axis := range axes {
		// Split position p = first plane of the upper box: the lower box holds
		// the planes before it, whose weight is the running sum. A cut that
		// lands on the box's last plane (p == r1) would leave the lower box
		// with the whole range, so the box narrows to that plane instead; a
		// span-1 axis cannot narrow and is skipped.
		var cum uint32
		switch axis {
		case 0:
			for p := b.r0 + 1; p <= b.r1; p++ {
				var c uint32
				for gi := b.g0; gi < b.g1; gi++ {
					row := uint32(p-1)<<(2*sixelHistBits) | uint32(gi)<<sixelHistBits
					for bi := b.b0; bi < b.b1; bi++ {
						c += h[row|uint32(bi)]
					}
				}
				cum += c
				if cum >= half {
					if p == b.r1 {
						if b.r1-b.r0 <= 1 {
							break
						}
						lo.r0, hi.r1 = b.r1-1, b.r1-1
						lo.count, hi.count = int(c), b.count-int(c)
						return lo, hi, true
					}
					lo.r1, hi.r0 = p, p
					lo.count, hi.count = int(cum), b.count-int(cum)
					return lo, hi, true
				}
			}
		case 1:
			for p := b.g0 + 1; p <= b.g1; p++ {
				var c uint32
				for ri := b.r0; ri < b.r1; ri++ {
					row := uint32(ri)<<(2*sixelHistBits) | uint32(p-1)<<sixelHistBits
					for bi := b.b0; bi < b.b1; bi++ {
						c += h[row|uint32(bi)]
					}
				}
				cum += c
				if cum >= half {
					if p == b.g1 {
						if b.g1-b.g0 <= 1 {
							break
						}
						lo.g0, hi.g1 = b.g1-1, b.g1-1
						lo.count, hi.count = int(c), b.count-int(c)
						return lo, hi, true
					}
					lo.g1, hi.g0 = p, p
					lo.count, hi.count = int(cum), b.count-int(cum)
					return lo, hi, true
				}
			}
		default:
			for p := b.b0 + 1; p <= b.b1; p++ {
				var c uint32
				for ri := b.r0; ri < b.r1; ri++ {
					row := uint32(ri) << (2 * sixelHistBits)
					for gi := b.g0; gi < b.g1; gi++ {
						c += h[row|uint32(gi)<<sixelHistBits|uint32(p-1)]
					}
				}
				cum += c
				if cum >= half {
					if p == b.b1 {
						if b.b1-b.b0 <= 1 {
							break
						}
						lo.b0, hi.b1 = b.b1-1, b.b1-1
						lo.count, hi.count = int(c), b.count-int(c)
						return lo, hi, true
					}
					lo.b1, hi.b0 = p, p
					lo.count, hi.count = int(cum), b.count-int(cum)
					return lo, hi, true
				}
			}
		}
	}
	return sixelHistBox{}, sixelHistBox{}, false
}
