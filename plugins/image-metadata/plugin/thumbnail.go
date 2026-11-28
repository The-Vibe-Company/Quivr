package plugin

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"

	xdraw "golang.org/x/image/draw"
)

// JPEG qualities tried in order until a thumbnail fits its byte cap; when
// even the lowest does not fit, the edge shrinks by a quarter and the
// qualities are tried again.
var thumbnailQualities = []int{85, 75, 65, 55, 45, 35}

const minThumbnailEdge = 16

type thumbnail struct {
	data          []byte
	width, height int
}

// renderThumbnail returns an upright JPEG of img whose long edge is at most
// maxEdge (never upscaled) and whose size is at most maxBytes. Transparent
// pixels are flattened onto white.
func renderThumbnail(img image.Image, orientation, maxEdge, maxBytes int) (thumbnail, error) {
	b := img.Bounds()
	src := img
	w, h := fit(b.Dx(), b.Dy(), maxEdge)
	for {
		scaled := flatten(src, w, h)
		upright := orient(scaled, orientation)
		for _, q := range thumbnailQualities {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, upright, &jpeg.Options{Quality: q}); err != nil {
				return thumbnail{}, fmt.Errorf("the thumbnail cannot be encoded: %v", err)
			}
			if buf.Len() <= maxBytes {
				ub := upright.Bounds()
				return thumbnail{data: buf.Bytes(), width: ub.Dx(), height: ub.Dy()}, nil
			}
		}
		edge := max(w, h) * 3 / 4
		if edge < minThumbnailEdge {
			return thumbnail{}, fmt.Errorf("no thumbnail fits in %d bytes", maxBytes)
		}
		// Later rounds shrink the previous rendition, not the full image.
		src = scaled
		w, h = fit(w, h, edge)
	}
}

// fit scales w x h down so its long edge is at most edge, keeping the aspect
// ratio; it never scales up.
func fit(w, h, edge int) (int, int) {
	if w <= edge && h <= edge {
		return w, h
	}
	if w >= h {
		return edge, max(1, (h*edge+w/2)/w)
	}
	return max(1, (w*edge+h/2)/h), edge
}

// flatten draws img onto an opaque white w x h canvas, resampling with
// Catmull-Rom when the size changes.
func flatten(img image.Image, w, h int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, xdraw.Src)
	b := img.Bounds()
	if b.Dx() == w && b.Dy() == h {
		xdraw.Draw(dst, dst.Bounds(), img, b.Min, xdraw.Over)
	} else {
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, b, xdraw.Over, nil)
	}
	return dst
}

// orient applies an EXIF orientation (1-8) so the result displays upright:
// 2 mirrors horizontally, 3 rotates 180°, 4 mirrors vertically, 5 transposes,
// 6 rotates 90° clockwise, 7 transverses and 8 rotates 90° counter-clockwise.
func orient(src *image.RGBA, orientation int) *image.RGBA {
	if orientation < 2 || orientation > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var sx, sy int
			switch orientation {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			si, di := src.PixOffset(sx, sy), dst.PixOffset(x, y)
			copy(dst.Pix[di:di+4], src.Pix[si:si+4])
		}
	}
	return dst
}
