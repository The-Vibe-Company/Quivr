package plugin

import (
	"encoding/binary"
	"math"
)

// Bounds of the TIFF walk: an IFD lists at most maxIFDEntries entries, and a
// value larger than maxEXIFValueBytes is ignored.
const (
	maxIFDEntries     = 512
	maxEXIFValueBytes = 64 << 10
)

// TIFF and EXIF tags this plugin reads (EXIF 2.32 / CIPA DC-008).
const (
	tagImageDescription   = 0x010e
	tagMake               = 0x010f
	tagModel              = 0x0110
	tagOrientation        = 0x0112
	tagDateTime           = 0x0132
	tagArtist             = 0x013b
	tagCopyright          = 0x8298
	tagExifIFD            = 0x8769
	tagExposureTime       = 0x829a
	tagFNumber            = 0x829d
	tagISO                = 0x8827
	tagDateTimeOriginal   = 0x9003
	tagOffsetTimeOriginal = 0x9011
	tagFocalLength        = 0x920a
	tagLensModel          = 0xa434
)

type rational struct{ num, den uint32 }

func (r rational) value() (float64, bool) {
	if r.den == 0 || r.num == 0 {
		return 0, false
	}
	return float64(r.num) / float64(r.den), true
}

type exifData struct {
	orientation        int
	make, model, lens  string
	description        string
	artist, copyright  string
	dateTime           string
	dateTimeOriginal   string
	offsetTimeOriginal string
	exposureTime       rational
	fNumber            rational
	focalLength        rational
	iso                int
}

type tiffReader struct {
	b     []byte
	order binary.ByteOrder
}

// parseEXIF reads IFD0 and the EXIF sub-IFD of a TIFF structure. Malformed
// input yields the fields read before the damage.
func parseEXIF(b []byte) exifData {
	var out exifData
	if len(b) < 8 {
		return out
	}
	t := tiffReader{b: b}
	switch string(b[0:4]) {
	case "II*\x00":
		t.order = binary.LittleEndian
	case "MM\x00*":
		t.order = binary.BigEndian
	default:
		return out
	}
	ifd0 := t.order.Uint32(b[4:])
	var exifIFD uint32
	t.walk(ifd0, func(tag, typ uint16, value []byte) {
		switch tag {
		case tagImageDescription:
			out.description = t.ascii(typ, value)
		case tagMake:
			out.make = t.ascii(typ, value)
		case tagModel:
			out.model = t.ascii(typ, value)
		case tagOrientation:
			if v, ok := t.uint(typ, value); ok && v >= 1 && v <= 8 {
				out.orientation = int(v)
			}
		case tagDateTime:
			out.dateTime = t.ascii(typ, value)
		case tagArtist:
			out.artist = t.ascii(typ, value)
		case tagCopyright:
			out.copyright = t.ascii(typ, value)
		case tagExifIFD:
			if v, ok := t.uint(typ, value); ok {
				exifIFD = uint32(v)
			}
		}
	})
	if exifIFD == 0 || exifIFD == ifd0 {
		return out
	}
	t.walk(exifIFD, func(tag, typ uint16, value []byte) {
		switch tag {
		case tagExposureTime:
			out.exposureTime = t.rational(typ, value)
		case tagFNumber:
			out.fNumber = t.rational(typ, value)
		case tagISO:
			if v, ok := t.uint(typ, value); ok && v > 0 && v <= 1_000_000 {
				out.iso = int(v)
			}
		case tagDateTimeOriginal:
			out.dateTimeOriginal = t.ascii(typ, value)
		case tagOffsetTimeOriginal:
			out.offsetTimeOriginal = t.ascii(typ, value)
		case tagFocalLength:
			out.focalLength = t.rational(typ, value)
		case tagLensModel:
			out.lens = t.ascii(typ, value)
		}
	})
	return out
}

// typeSize is the byte size of one value of a TIFF field type, 0 if unknown.
func typeSize(typ uint16) uint64 {
	switch typ {
	case 1, 2, 6, 7: // BYTE, ASCII, SBYTE, UNDEFINED
		return 1
	case 3, 8: // SHORT, SSHORT
		return 2
	case 4, 9, 11: // LONG, SLONG, FLOAT
		return 4
	case 5, 10, 12: // RATIONAL, SRATIONAL, DOUBLE
		return 8
	}
	return 0
}

// walk visits the entries of the IFD at offset with their value bytes.
func (t tiffReader) walk(offset uint32, visit func(tag, typ uint16, value []byte)) {
	size := uint64(len(t.b))
	if offset < 8 || uint64(offset)+2 > size {
		return
	}
	count := int(t.order.Uint16(t.b[offset:]))
	count = min(count, maxIFDEntries)
	// Only the first entry of a tag is visited: a repeated tag is skipped
	// before its value is read, so duplicates cannot multiply decoding work.
	seen := make(map[uint16]bool, count)
	for i := 0; i < count; i++ {
		entry := uint64(offset) + 2 + uint64(i)*12
		if entry+12 > size {
			return
		}
		e := t.b[entry : entry+12]
		tag, typ := t.order.Uint16(e[0:]), t.order.Uint16(e[2:])
		if seen[tag] {
			continue
		}
		seen[tag] = true
		n := typeSize(typ)
		total := n * uint64(t.order.Uint32(e[4:]))
		if n == 0 || total == 0 || total > maxEXIFValueBytes {
			continue
		}
		var value []byte
		if total <= 4 {
			value = e[8 : 8+total]
		} else {
			at := uint64(t.order.Uint32(e[8:]))
			if at+total > size {
				continue
			}
			value = t.b[at : at+total]
		}
		visit(tag, typ, value)
	}
}

func (t tiffReader) ascii(typ uint16, value []byte) string {
	if typ != 2 && typ != 7 {
		return ""
	}
	return decodeText(value)
}

func (t tiffReader) uint(typ uint16, value []byte) (uint64, bool) {
	switch {
	case typ == 3 && len(value) >= 2:
		return uint64(t.order.Uint16(value)), true
	case typ == 4 && len(value) >= 4:
		return uint64(t.order.Uint32(value)), true
	}
	return 0, false
}

func (t tiffReader) rational(typ uint16, value []byte) rational {
	if typ != 5 || len(value) < 8 {
		return rational{}
	}
	return rational{num: t.order.Uint32(value), den: t.order.Uint32(value[4:])}
}

// positive returns v when it is a finite value in (0, 100000), the range of
// any plausible aperture, exposure time or focal length.
func positive(v float64, ok bool) (float64, bool) {
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v >= 100_000 {
		return 0, false
	}
	return v, true
}
