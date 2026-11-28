package plugin

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

const maxIPTCDatasets = 4096

// iptcData holds the IPTC IIM Application Record (record 2) datasets this
// plugin reads (IPTC IIM 4.2).
type iptcData struct {
	objectName  string   // 2:05
	keywords    []string // 2:25, repeatable
	dateCreated string   // 2:55, CCYYMMDD
	timeCreated string   // 2:60, HHMMSS±HHMM
	byline      []string // 2:80, repeatable
	city        string   // 2:90
	sublocation string   // 2:92
	state       string   // 2:95
	country     string   // 2:101
	headline    string   // 2:105
	credit      string   // 2:110
	source      string   // 2:115
	copyright   string   // 2:116
	caption     string   // 2:120
}

// parseIPTC reads standard-length IIM datasets. Extended-length datasets end
// the walk; none of the fields read here may use them.
func parseIPTC(b []byte) iptcData {
	var out iptcData
	utf8Declared := false
	pos := 0
	for n := 0; n < maxIPTCDatasets && pos+5 <= len(b); n++ {
		if b[pos] != 0x1c {
			return out
		}
		record, dataset := b[pos+1], b[pos+2]
		size := int(binary.BigEndian.Uint16(b[pos+3:]))
		if size&0x8000 != 0 || pos+5+size > len(b) {
			return out
		}
		raw := b[pos+5 : pos+5+size]
		pos += 5 + size
		if record == 1 && dataset == 90 {
			// Coded Character Set: ESC % G declares UTF-8.
			utf8Declared = string(raw) == "\x1b%G"
			continue
		}
		if record != 2 {
			continue
		}
		var value string
		if utf8Declared && utf8.Valid(raw) {
			value = string(raw)
		} else {
			value = decodeText(raw)
		}
		switch dataset {
		case 5:
			setOnce(&out.objectName, value)
		case 25:
			if len(out.keywords) < maxListValues {
				out.keywords = append(out.keywords, value)
			}
		case 55:
			setOnce(&out.dateCreated, value)
		case 60:
			setOnce(&out.timeCreated, value)
		case 80:
			if len(out.byline) < maxListValues {
				out.byline = append(out.byline, value)
			}
		case 90:
			setOnce(&out.city, value)
		case 92:
			setOnce(&out.sublocation, value)
		case 95:
			setOnce(&out.state, value)
		case 101:
			setOnce(&out.country, value)
		case 105:
			setOnce(&out.headline, value)
		case 110:
			setOnce(&out.credit, value)
		case 115:
			setOnce(&out.source, value)
		case 116:
			setOnce(&out.copyright, value)
		case 120:
			setOnce(&out.caption, value)
		}
	}
	return out
}

// setOnce keeps the first real value of a dataset: emptiness is judged
// after NULs and white space are trimmed, so a blank dataset never blocks a
// later one.
func setOnce(field *string, value string) {
	if value = strings.TrimSpace(strings.Trim(value, "\x00")); *field == "" && value != "" {
		*field = value
	}
}
