package plugin

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
)

// Bounds of the orientation probe: it only walks the leading segments or
// chunks of the file, never the pixel data.
const (
	maxOrientationSegments = 64
	maxIFDEntries          = 512
	tagOrientation         = 0x0112
)

// exifOrientation reads the EXIF Orientation (1-8) of JPEG or WebP bytes; it
// is 1 when absent or malformed. Upright renditions carry no EXIF, so they
// read 1 and are never rotated twice.
func exifOrientation(data []byte) int {
	switch {
	case len(data) > 4 && data[0] == 0xFF && data[1] == 0xD8:
		return jpegOrientation(data)
	case len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return webpOrientation(data)
	}
	return 1
}

func jpegOrientation(data []byte) int {
	p := 2
	for range maxOrientationSegments {
		if p+4 > len(data) || data[p] != 0xFF {
			return 1
		}
		marker := data[p+1]
		if marker == 0xFF { // fill byte
			p++
			continue
		}
		if marker == 0xDA || marker == 0xD9 { // start of scan, end of image
			return 1
		}
		size := int(binary.BigEndian.Uint16(data[p+2:]))
		if size < 2 || p+2+size > len(data) {
			return 1
		}
		if body := data[p+4 : p+2+size]; marker == 0xE1 && bytes.HasPrefix(body, []byte("Exif\x00\x00")) {
			return tiffOrientation(body[6:])
		}
		p += 2 + size
	}
	return 1
}

func webpOrientation(data []byte) int {
	p := 12
	for range maxOrientationSegments {
		if p+8 > len(data) {
			return 1
		}
		size := int(binary.LittleEndian.Uint32(data[p+4:]))
		if size < 0 || size > len(data)-p-8 {
			return 1
		}
		if string(data[p:p+4]) == "EXIF" {
			body := data[p+8 : p+8+size]
			// Some writers keep the JPEG "Exif\0\0" preamble in the chunk.
			return tiffOrientation(bytes.TrimPrefix(body, []byte("Exif\x00\x00")))
		}
		p += 8 + size + size&1
	}
	return 1
}

// tiffOrientation reads tag 0x0112 of IFD0 of a TIFF (EXIF) block.
func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	ifd := int(order.Uint32(t[4:]))
	if ifd < 8 || ifd+2 > len(t) {
		return 1
	}
	n := int(order.Uint16(t[ifd:]))
	for i := range min(n, maxIFDEntries) {
		e := ifd + 2 + 12*i
		if e+12 > len(t) {
			return 1
		}
		if order.Uint16(t[e:]) != tagOrientation {
			continue
		}
		var v int
		switch order.Uint16(t[e+2:]) {
		case 3: // SHORT
			v = int(order.Uint16(t[e+8:]))
		case 4: // LONG
			v = int(order.Uint32(t[e+8:]))
		}
		if v >= 1 && v <= 8 {
			return v
		}
		return 1
	}
	return 1
}

// orientImage applies an EXIF orientation (1-8) so the image displays
// upright: 2 mirrors horizontally, 3 rotates 180°, 4 mirrors vertically, 5
// transposes, 6 rotates 90° clockwise, 7 transverses and 8 rotates 90°
// counter-clockwise. Crops are cut from the upright frame, matching the
// normalized regions the engine and the renditions use.
func orientImage(src image.Image, orientation int) image.Image {
	if src == nil || orientation < 2 || orientation > 8 {
		return src
	}
	b := src.Bounds()
	rgba := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := range dh {
		for x := range dw {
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
			si, di := rgba.PixOffset(sx, sy), dst.PixOffset(x, y)
			copy(dst.Pix[di:di+4], rgba.Pix[si:si+4])
		}
	}
	return dst
}
