package plugin

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

var (
	red   = color.NRGBA{R: 230, G: 20, B: 20, A: 255}
	blue  = color.NRGBA{R: 20, G: 20, B: 230, A: 255}
	white = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
)

func decodeThumbnail(t *testing.T, th thumbnail) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(th.data))
	if err != nil {
		t.Fatalf("thumbnail is not a JPEG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != th.width || b.Dy() != th.height {
		t.Fatalf("thumbnail declares %dx%d, decodes as %v", th.width, th.height, b)
	}
	return img
}

func near(c color.Color, want color.NRGBA) bool {
	r, g, b, _ := c.RGBA()
	d := func(a uint32, w uint8) bool { v := int(a>>8) - int(w); return v > -40 && v < 40 }
	return d(r, want.R) && d(g, want.G) && d(b, want.B)
}

// Every EXIF orientation renders upright: the stored top-left red block ends
// in the visual corner the orientation names, and 5-8 swap the edges.
func TestThumbnailOrientation(t *testing.T) {
	// 64x32 stored image, red in its top-left 16x16 block, blue elsewhere.
	stored := fillImage(64, 32, func(x, y int) color.NRGBA {
		if x < 16 && y < 16 {
			return red
		}
		return blue
	})
	for _, tc := range []struct {
		orientation int
		w, h        int
		corner      image.Point // visual position of the stored top-left pixel
	}{
		{1, 64, 32, image.Pt(0, 0)},
		{2, 64, 32, image.Pt(63, 0)},
		{3, 64, 32, image.Pt(63, 31)},
		{4, 64, 32, image.Pt(0, 31)},
		{5, 32, 64, image.Pt(0, 0)},
		{6, 32, 64, image.Pt(31, 0)},
		{7, 32, 64, image.Pt(31, 63)},
		{8, 32, 64, image.Pt(0, 63)},
	} {
		th, err := renderThumbnail(stored, tc.orientation, 512, 256<<10)
		if err != nil {
			t.Fatalf("orientation %d: %v", tc.orientation, err)
		}
		img := decodeThumbnail(t, th)
		if th.width != tc.w || th.height != tc.h {
			t.Fatalf("orientation %d: %dx%d, want %dx%d", tc.orientation, th.width, th.height, tc.w, tc.h)
		}
		// Sample 4 px inside the corner, away from JPEG block edges.
		inset := func(v, size int) int {
			if v == 0 {
				return 4
			}
			return size - 5
		}
		at := image.Pt(inset(tc.corner.X, tc.w), inset(tc.corner.Y, tc.h))
		opposite := image.Pt(tc.w-1-at.X, tc.h-1-at.Y)
		if !near(img.At(at.X, at.Y), red) || !near(img.At(opposite.X, opposite.Y), blue) {
			t.Fatalf("orientation %d: red block not at %v (got %v there, %v opposite)", tc.orientation, at, img.At(at.X, at.Y), img.At(opposite.X, opposite.Y))
		}
	}
}

// A thumbnail stays within its edge and byte caps, never upscales, and
// flattens transparency onto white.
func TestThumbnailBounds(t *testing.T) {
	transparent := fillImage(20, 10, solid(color.NRGBA{}))
	for _, tc := range []struct {
		name           string
		img            image.Image
		edge, maxBytes int
		wantW, wantH   int
		check          func(*testing.T, image.Image)
	}{
		{name: "landscape is downscaled to the edge", img: fillImage(600, 450, noise), edge: 512, maxBytes: 512 << 10, wantW: 512, wantH: 384},
		{name: "portrait long edge", img: fillImage(300, 900, gray), edge: 512, maxBytes: 256 << 10, wantW: 171, wantH: 512},
		{name: "small image is not upscaled", img: fillImage(30, 20, gray), edge: 512, maxBytes: 256 << 10, wantW: 30, wantH: 20},
		{name: "transparent pixels become white", img: transparent, edge: 512, maxBytes: 256 << 10, wantW: 20, wantH: 10,
			check: func(t *testing.T, img image.Image) {
				if !near(img.At(10, 5), white) {
					t.Fatalf("transparent pixel rendered as %v", img.At(10, 5))
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			th, err := renderThumbnail(tc.img, 1, tc.edge, tc.maxBytes)
			if err != nil {
				t.Fatal(err)
			}
			img := decodeThumbnail(t, th)
			if th.width != tc.wantW || th.height != tc.wantH || len(th.data) > tc.maxBytes {
				t.Fatalf("got %dx%d in %d bytes, want %dx%d within %d bytes", th.width, th.height, len(th.data), tc.wantW, tc.wantH, tc.maxBytes)
			}
			if tc.check != nil {
				tc.check(t, img)
			}
		})
	}
	// The byte cap wins over the edge: quality, then the edge, is lowered.
	th, err := renderThumbnail(fillImage(400, 400, noise), 1, 512, 16<<10)
	if err != nil {
		t.Fatal(err)
	}
	decodeThumbnail(t, th)
	if len(th.data) > 16<<10 || th.width >= 400 || th.width != th.height {
		t.Fatalf("got %dx%d in %d bytes, want a smaller square within 16 KiB", th.width, th.height, len(th.data))
	}
}
