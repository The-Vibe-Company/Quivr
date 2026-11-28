package plugin

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"io"
)

// Bounds of the container walks. Every length read from the file is checked
// against the bytes that remain, so truncated or hostile input stops a walk
// instead of reading out of range.
const (
	maxContainerSegments = 4096
	maxXMPBytes          = 1 << 20
	maxPNGTextBytes      = 64 << 10
)

const (
	exifPrefix      = "Exif\x00\x00"
	xmpPrefix       = "http://ns.adobe.com/xap/1.0/\x00"
	photoshopPrefix = "Photoshop 3.0\x00"
	pngSignature    = "\x89PNG\r\n\x1a\n"
)

// pngTextKeys are the PNG text keywords this plugin reads (PNG 3rd edition,
// section 11.3.4.2).
var pngTextKeys = map[string]bool{"Title": true, "Description": true, "Author": true, "Copyright": true, "Creation Time": true}

// rawMetadata holds the metadata blocks found in an image file, still encoded.
type rawMetadata struct {
	exif    []byte // TIFF structure
	iptc    []byte // IPTC IIM datasets
	xmp     []byte // XMP packet
	pngText map[string]string
}

func collectRaw(data []byte, format string) rawMetadata {
	switch format {
	case "jpeg":
		return jpegMetadata(data)
	case "png":
		return pngMetadata(data)
	case "webp":
		return webpMetadata(data)
	}
	return rawMetadata{}
}

// jpegMetadata walks the marker segments before the first scan and keeps the
// first EXIF, XMP and IPTC (Photoshop IRB 0x0404) blocks.
func jpegMetadata(data []byte) rawMetadata {
	var raw rawMetadata
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return raw
	}
	pos := 2
	for n := 0; n < maxContainerSegments && pos+4 <= len(data); n++ {
		if data[pos] != 0xff {
			return raw
		}
		marker := data[pos+1]
		if marker == 0xff { // fill byte
			pos++
			continue
		}
		if marker == 0xd9 || marker == 0xda { // EOI or start of scan: no metadata follows
			return raw
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) { // standalone markers
			pos += 2
			continue
		}
		length := int(binary.BigEndian.Uint16(data[pos+2:]))
		if length < 2 || pos+2+length > len(data) {
			return raw
		}
		payload := data[pos+4 : pos+2+length]
		pos += 2 + length
		switch {
		case marker == 0xe1 && raw.exif == nil && bytes.HasPrefix(payload, []byte(exifPrefix)):
			raw.exif = payload[len(exifPrefix):]
		case marker == 0xe1 && raw.xmp == nil && bytes.HasPrefix(payload, []byte(xmpPrefix)):
			raw.xmp = payload[len(xmpPrefix):]
		case marker == 0xed && raw.iptc == nil && bytes.HasPrefix(payload, []byte(photoshopPrefix)):
			raw.iptc = photoshopIPTC(payload[len(photoshopPrefix):])
		}
	}
	return raw
}

// photoshopIPTC returns the IPTC-NAA record (resource 0x0404) of a sequence
// of Photoshop image resource blocks.
func photoshopIPTC(b []byte) []byte {
	pos := 0
	for n := 0; n < maxContainerSegments && pos+7 <= len(b); n++ {
		if string(b[pos:pos+4]) != "8BIM" {
			return nil
		}
		id := binary.BigEndian.Uint16(b[pos+4:])
		name := 1 + int(b[pos+6]) // Pascal string, padded to an even length
		name += name % 2
		pos += 6 + name
		if pos+4 > len(b) {
			return nil
		}
		size := int64(binary.BigEndian.Uint32(b[pos:]))
		pos += 4
		if size > int64(len(b)-pos) {
			return nil
		}
		if id == 0x0404 {
			return b[pos : pos+int(size)]
		}
		pos += int(size + size%2)
	}
	return nil
}

// pngMetadata walks the chunks and keeps eXIf, the XMP iTXt chunk and the
// standard text keywords from tEXt, zTXt and iTXt.
func pngMetadata(data []byte) rawMetadata {
	raw := rawMetadata{pngText: map[string]string{}}
	if !bytes.HasPrefix(data, []byte(pngSignature)) {
		return raw
	}
	pos := len(pngSignature)
	for n := 0; n < maxContainerSegments && pos+12 <= len(data); n++ {
		length := int64(binary.BigEndian.Uint32(data[pos:]))
		kind := string(data[pos+4 : pos+8])
		if length > int64(len(data)-pos-12) {
			return raw
		}
		payload := data[pos+8 : pos+8+int(length)]
		pos += 12 + int(length)
		switch kind {
		case "IEND":
			return raw
		case "eXIf":
			if raw.exif == nil {
				raw.exif = bytes.TrimPrefix(payload, []byte(exifPrefix))
			}
		case "tEXt":
			if key, value, ok := bytes.Cut(payload, []byte{0}); ok {
				raw.addPNGText(string(key), value)
			}
		case "zTXt":
			if key, rest, ok := bytes.Cut(payload, []byte{0}); ok && len(rest) > 0 && rest[0] == 0 && raw.wantsPNGText(string(key)) {
				if value, ok := inflate(rest[1:], maxPNGTextBytes); ok {
					raw.addPNGText(string(key), value)
				}
			}
		case "iTXt":
			raw.addITXt(payload)
		}
	}
	return raw
}

// wantsPNGText reports whether a text chunk of key would be kept: a known
// key not seen yet. Checked before any decompression.
func (raw *rawMetadata) wantsPNGText(key string) bool {
	_, seen := raw.pngText[key]
	return pngTextKeys[key] && !seen
}

func (raw *rawMetadata) addPNGText(key string, value []byte) {
	if _, seen := raw.pngText[key]; !seen && pngTextKeys[key] && len(value) <= maxPNGTextBytes {
		raw.pngText[key] = decodeText(value)
	}
}

// addITXt reads keyword, compression flag and method, language tag,
// translated keyword, then UTF-8 text.
func (raw *rawMetadata) addITXt(payload []byte) {
	key, rest, ok := bytes.Cut(payload, []byte{0})
	if !ok || len(rest) < 2 {
		return
	}
	compressed, method := rest[0], rest[1]
	_, rest, ok = bytes.Cut(rest[2:], []byte{0}) // language tag
	if !ok {
		return
	}
	_, text, ok := bytes.Cut(rest, []byte{0}) // translated keyword
	if !ok {
		return
	}
	// Only the first chunk of each key is kept: decide before inflating, so
	// repeated compressed chunks cannot each cost a full decompression.
	isXMP := string(key) == "XML:com.adobe.xmp"
	if isXMP && raw.xmp != nil || !isXMP && !raw.wantsPNGText(string(key)) {
		return
	}
	limit := int64(maxPNGTextBytes)
	if isXMP {
		limit = maxXMPBytes
	}
	if compressed == 1 {
		if method != 0 {
			return
		}
		if text, ok = inflate(text, limit); !ok {
			return
		}
	}
	if isXMP {
		if raw.xmp == nil && int64(len(text)) <= limit {
			raw.xmp = text
		}
		return
	}
	raw.addPNGText(string(key), text)
}

// inflate decompresses zlib data, refusing output beyond limit bytes.
func inflate(b []byte, limit int64) ([]byte, bool) {
	r, err := zlib.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, false
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(out)) > limit {
		return nil, false
	}
	return out, true
}

// webpMetadata walks the RIFF chunks of an extended WebP file for its EXIF
// and XMP chunks.
func webpMetadata(data []byte) rawMetadata {
	var raw rawMetadata
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return raw
	}
	pos := 12
	for n := 0; n < maxContainerSegments && pos+8 <= len(data); n++ {
		kind := string(data[pos : pos+4])
		size := int64(binary.LittleEndian.Uint32(data[pos+4:]))
		if size > int64(len(data)-pos-8) {
			return raw
		}
		payload := data[pos+8 : pos+8+int(size)]
		pos += 8 + int(size+size%2)
		switch {
		case kind == "EXIF" && raw.exif == nil:
			raw.exif = bytes.TrimPrefix(payload, []byte(exifPrefix))
		case kind == "XMP " && raw.xmp == nil && size <= maxXMPBytes:
			raw.xmp = payload
		}
	}
	return raw
}
