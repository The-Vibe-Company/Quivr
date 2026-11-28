package plugin

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

// All test images are synthetic: solid blocks or deterministic noise encoded
// in memory, with metadata segments built by hand below.

type byteOrder interface {
	binary.ByteOrder
	binary.AppendByteOrder
}

type tiffEntry struct {
	tag, typ uint16
	count    uint32
	value    []byte
}

func asciiTag(tag uint16, s string) tiffEntry {
	v := append([]byte(s), 0)
	return tiffEntry{tag: tag, typ: 2, count: uint32(len(v)), value: v}
}

func shortTag(o byteOrder, tag, v uint16) tiffEntry {
	return tiffEntry{tag: tag, typ: 3, count: 1, value: o.AppendUint16(nil, v)}
}

func rationalTag(o byteOrder, tag uint16, num, den uint32) tiffEntry {
	return tiffEntry{tag: tag, typ: 5, count: 1, value: o.AppendUint32(o.AppendUint32(nil, num), den)}
}

// ifdBytes lays out one IFD that starts at offset at, with values longer than
// four bytes right after it.
func ifdBytes(o byteOrder, entries []tiffEntry, at uint32) []byte {
	head := o.AppendUint16(nil, uint16(len(entries)))
	dataAt := at + 2 + 12*uint32(len(entries)) + 4
	var data []byte
	for _, e := range entries {
		head = o.AppendUint16(head, e.tag)
		head = o.AppendUint16(head, e.typ)
		head = o.AppendUint32(head, e.count)
		if len(e.value) <= 4 {
			head = append(head, append(append([]byte{}, e.value...), make([]byte, 4-len(e.value))...)...)
			continue
		}
		head = o.AppendUint32(head, dataAt+uint32(len(data)))
		data = append(data, e.value...)
		if len(data)%2 == 1 {
			data = append(data, 0)
		}
	}
	head = o.AppendUint32(head, 0)
	return append(head, data...)
}

// buildTIFF returns a TIFF structure with IFD0 and, when exif is not empty,
// an EXIF sub-IFD.
func buildTIFF(o byteOrder, ifd0, exif []tiffEntry) []byte {
	header := []byte("II*\x00")
	if o == binary.BigEndian {
		header = []byte("MM\x00*")
	}
	header = o.AppendUint32(header, 8)
	if len(exif) == 0 {
		return append(header, ifdBytes(o, ifd0, 8)...)
	}
	withPointer := append(append([]tiffEntry{}, ifd0...), tiffEntry{tag: tagExifIFD, typ: 4, count: 1, value: o.AppendUint32(nil, 0)})
	size := uint32(len(ifdBytes(o, withPointer, 8)))
	withPointer[len(withPointer)-1].value = o.AppendUint32(nil, 8+size)
	out := append(header, ifdBytes(o, withPointer, 8)...)
	return append(out, ifdBytes(o, exif, 8+size)...)
}

type iimDataset struct {
	record, dataset byte
	value           string
}

// photoshopIRB wraps IIM datasets in an APP13 Photoshop resource 0x0404.
func photoshopIRB(datasets ...iimDataset) []byte {
	var iim []byte
	for _, d := range datasets {
		iim = append(iim, 0x1c, d.record, d.dataset)
		iim = binary.BigEndian.AppendUint16(iim, uint16(len(d.value)))
		iim = append(iim, d.value...)
	}
	out := []byte(photoshopPrefix + "8BIM")
	out = binary.BigEndian.AppendUint16(out, 0x0404)
	out = append(out, 0, 0) // empty Pascal name, padded
	out = binary.BigEndian.AppendUint32(out, uint32(len(iim)))
	out = append(out, iim...)
	if len(iim)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

func xmpPacket(description string) []byte {
	return []byte(`<?xpacket begin="` + "\ufeff" + `" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` +
		description + `</rdf:RDF></x:xmpmeta><?xpacket end="w"?>`)
}

type segment struct {
	marker  byte
	payload []byte
}

func exifSegment(tiff []byte) segment  { return segment{0xe1, append([]byte(exifPrefix), tiff...)} }
func xmpSegment(packet []byte) segment { return segment{0xe1, append([]byte(xmpPrefix), packet...)} }
func iptcSegment(irb []byte) segment   { return segment{0xed, irb} }

func fillImage(w, h int, fill func(x, y int) color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, fill(x, y))
		}
	}
	return img
}

func solid(c color.NRGBA) func(x, y int) color.NRGBA {
	return func(int, int) color.NRGBA { return c }
}

// noise is deterministic high-entropy content that JPEG compresses poorly.
func noise(x, y int) color.NRGBA {
	v := uint32(x)*2654435761 ^ uint32(y)*2246822519
	v ^= v >> 13
	v *= 3266489917
	return color.NRGBA{R: byte(v), G: byte(v >> 8), B: byte(v >> 16), A: 255}
}

// makeJPEG encodes img and splices the segments right after SOI.
func makeJPEG(t testing.TB, img image.Image, segments ...segment) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	out := append([]byte{}, raw[:2]...)
	for _, s := range segments {
		// A JPEG segment length is 16 bits and counts itself: a larger
		// payload would wrap and test a different file than intended.
		if len(s.payload) > 65533 {
			t.Fatalf("APP%x payload of %d bytes exceeds a JPEG segment", s.marker-0xe0, len(s.payload))
		}
		out = append(out, 0xff, s.marker)
		out = binary.BigEndian.AppendUint16(out, uint16(len(s.payload)+2))
		out = append(out, s.payload...)
	}
	return append(out, raw[2:]...)
}

func pngChunk(kind string, payload []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(payload)))
	out = append(out, kind...)
	out = append(out, payload...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(append([]byte(kind), payload...)))
}

func tEXt(key, value string) []byte { return pngChunk("tEXt", []byte(key+"\x00"+value)) }

func iTXt(key, value string) []byte {
	return pngChunk("iTXt", []byte(key+"\x00\x00\x00\x00\x00"+value))
}

// makePNG encodes img and inserts the chunks before IEND.
func makePNG(t testing.TB, img image.Image, chunks ...[]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	out := append([]byte{}, raw[:len(raw)-12]...)
	for _, c := range chunks {
		out = append(out, c...)
	}
	return append(out, raw[len(raw)-12:]...)
}

// pngHeaderOnly declares a w x h image without pixel data: its header alone
// must be enough to refuse it.
func pngHeaderOnly(w, h uint32) []byte {
	ihdr := binary.BigEndian.AppendUint32(nil, w)
	ihdr = binary.BigEndian.AppendUint32(ihdr, h)
	ihdr = append(ihdr, 8, 2, 0, 0, 0) // 8-bit truecolor
	return append([]byte(pngSignature), pngChunk("IHDR", ihdr)...)
}

type bitWriter struct {
	buf []byte
	acc uint64
	n   uint
}

func (w *bitWriter) put(v uint64, bits uint) {
	w.acc |= v << w.n
	w.n += bits
	for w.n >= 8 {
		w.buf = append(w.buf, byte(w.acc))
		w.acc >>= 8
		w.n -= 8
	}
}

// makeWebP builds an extended (VP8X) lossless WebP of one opaque color, with
// optional EXIF and XMP chunks. Each prefix code has a single symbol, so the
// pixels take no bits.
func makeWebP(w, h int, c color.NRGBA, exif, xmp []byte) []byte {
	bits := &bitWriter{}
	bits.put(0x2f, 8)
	bits.put(uint64(w-1), 14)
	bits.put(uint64(h-1), 14)
	bits.put(0, 4) // no alpha, version 0
	bits.put(0, 3) // no transform, no color cache, no meta prefix codes
	for _, symbol := range []byte{c.G, c.R, c.B, 0xff} {
		bits.put(1, 1) // simple code
		bits.put(0, 1) // one symbol
		bits.put(1, 1) // eight-bit symbol
		bits.put(uint64(symbol), 8)
	}
	bits.put(0b0001, 4) // distance code: simple, one one-bit symbol 0
	if bits.n > 0 {
		bits.buf = append(bits.buf, byte(bits.acc))
	}
	chunk := func(kind string, data []byte) []byte {
		out := append([]byte(kind), binary.LittleEndian.AppendUint32(nil, uint32(len(data)))...)
		out = append(out, data...)
		if len(data)%2 == 1 {
			out = append(out, 0)
		}
		return out
	}
	vp8x := make([]byte, 10)
	if exif != nil {
		vp8x[0] |= 0x08
	}
	if xmp != nil {
		vp8x[0] |= 0x04
	}
	vp8x[4], vp8x[5], vp8x[6] = byte(w-1), byte((w-1)>>8), byte((w-1)>>16)
	vp8x[7], vp8x[8], vp8x[9] = byte(h-1), byte((h-1)>>8), byte((h-1)>>16)
	body := []byte("WEBP")
	body = append(body, chunk("VP8X", vp8x)...)
	body = append(body, chunk("VP8L", bits.buf)...)
	if exif != nil {
		body = append(body, chunk("EXIF", exif)...)
	}
	if xmp != nil {
		body = append(body, chunk("XMP ", xmp)...)
	}
	return append(append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}
