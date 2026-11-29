package plugins

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"
)

// segmentFieldMask tracks optional wire fields that require Plugin API feature
// admission checks without reparsing the JSON payload into generic maps.
type segmentFieldMask uint8

const (
	fieldSourceRanges segmentFieldMask = 1 << iota
	fieldSourceSeparator
	fieldRegion
	fieldModality
	fieldTemporal
)

// decodeSegmentAndEmbedStrict parses a segment_and_embed response in a single
// pass directly into []float32 vectors while enforcing the exact constraints of
// ingestion-segment-and-embed-response.schema.json. On any schema or syntax
// discrepancy it returns ok=false so CheckSegmentAndEmbedOutput can fall back
// to ValidateDocument for canonical jsonschema error reporting.
func decodeSegmentAndEmbedStrict(raw []byte, m *Manifest) (IngestionAnswer, []segmentFieldMask, bool) {
	s := segJSONScanner{b: raw}
	s.skipWS()
	if !s.consume('{') {
		return IngestionAnswer{}, nil, false
	}

	var answer IngestionAnswer
	var masks []segmentFieldMask
	var hasSegments, hasNextStart bool

	s.skipWS()
	if s.consume('}') {
		// "segments" is required.
		return IngestionAnswer{}, nil, false
	}
	for {
		key, ok := s.parseString()
		if !ok {
			return IngestionAnswer{}, nil, false
		}
		s.skipWS()
		if !s.consume(':') {
			return IngestionAnswer{}, nil, false
		}
		s.skipWS()
		switch key {
		case "segments":
			if hasSegments {
				return IngestionAnswer{}, nil, false
			}
			hasSegments = true
			segs, segMasks, ok := s.parseSegments(m)
			if !ok {
				return IngestionAnswer{}, nil, false
			}
			answer.Segments = segs
			masks = segMasks
		case "next_start":
			if hasNextStart {
				return IngestionAnswer{}, nil, false
			}
			hasNextStart = true
			v, ok := s.parseNonNegInt()
			if !ok || v < 1 {
				return IngestionAnswer{}, nil, false
			}
			answer.NextStart = &v
		default:
			// additionalProperties: false
			return IngestionAnswer{}, nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume('}') {
			break
		}
		return IngestionAnswer{}, nil, false
	}
	s.skipWS()
	if s.i != len(s.b) || !hasSegments {
		return IngestionAnswer{}, nil, false
	}
	return answer, masks, true
}

type segJSONScanner struct {
	b []byte
	i int
}

func (s *segJSONScanner) skipWS() {
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case ' ', '\t', '\n', '\r':
			s.i++
		default:
			return
		}
	}
}

func (s *segJSONScanner) consume(c byte) bool {
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

// parseString parses a JSON string literal. Fast path slices plain strings with
// no escapes; escaped or non-ASCII strings with escapes fall back to json.Unmarshal.
func (s *segJSONScanner) parseString() (string, bool) {
	if s.i >= len(s.b) || s.b[s.i] != '"' {
		return "", false
	}
	quoteStart := s.i
	s.i++
	start := s.i
	hasEscape := false
	nonASCII := false
	for s.i < len(s.b) {
		c := s.b[s.i]
		if c == '"' {
			raw := s.b[start:s.i]
			s.i++
			if !hasEscape {
				if nonASCII && !utf8.Valid(raw) {
					return "", false
				}
				return string(raw), true
			}
			var out string
			if err := json.Unmarshal(s.b[quoteStart:s.i], &out); err != nil {
				return "", false
			}
			return out, true
		}
		if c == '\\' {
			hasEscape = true
			s.i += 2
			if s.i > len(s.b) {
				return "", false
			}
			continue
		}
		if c < 0x20 {
			return "", false
		}
		if c >= 0x80 {
			nonASCII = true
		}
		s.i++
	}
	return "", false
}

func (s *segJSONScanner) parseNonNegInt64() (int64, bool) {
	if s.i >= len(s.b) {
		return 0, false
	}
	start := s.i
	c := s.b[s.i]
	if c == '0' {
		s.i++
		if s.i < len(s.b) {
			next := s.b[s.i]
			if (next >= '0' && next <= '9') || next == '.' || next == 'e' || next == 'E' {
				return 0, false
			}
		}
		return 0, true
	}
	if c < '1' || c > '9' {
		return 0, false
	}
	var val int64
	for s.i < len(s.b) {
		d := s.b[s.i]
		if d < '0' || d > '9' {
			break
		}
		digit := int64(d - '0')
		if val > (math.MaxInt64-digit)/10 {
			return 0, false
		}
		val = val*10 + digit
		s.i++
	}
	if s.i == start {
		return 0, false
	}
	if s.i < len(s.b) {
		next := s.b[s.i]
		if next == '.' || next == 'e' || next == 'E' {
			return 0, false
		}
	}
	return val, true
}

func (s *segJSONScanner) parseNonNegInt() (int, bool) {
	v, ok := s.parseNonNegInt64()
	if !ok || v > int64(math.MaxInt) {
		return 0, false
	}
	return int(v), true
}

// scanNumber scans a strict RFC 8259 JSON number token and returns its byte slice.
func (s *segJSONScanner) scanNumber() ([]byte, bool) {
	start := s.i
	if s.i >= len(s.b) {
		return nil, false
	}
	if s.b[s.i] == '-' {
		s.i++
		if s.i >= len(s.b) {
			return nil, false
		}
	}
	if s.b[s.i] == '0' {
		s.i++
	} else if s.b[s.i] >= '1' && s.b[s.i] <= '9' {
		s.i++
		for s.i < len(s.b) && s.b[s.i] >= '0' && s.b[s.i] <= '9' {
			s.i++
		}
	} else {
		return nil, false
	}
	if s.i < len(s.b) && s.b[s.i] == '.' {
		s.i++
		if s.i >= len(s.b) || s.b[s.i] < '0' || s.b[s.i] > '9' {
			return nil, false
		}
		for s.i < len(s.b) && s.b[s.i] >= '0' && s.b[s.i] <= '9' {
			s.i++
		}
	}
	if s.i < len(s.b) && (s.b[s.i] == 'e' || s.b[s.i] == 'E') {
		s.i++
		if s.i < len(s.b) && (s.b[s.i] == '+' || s.b[s.i] == '-') {
			s.i++
		}
		if s.i >= len(s.b) || s.b[s.i] < '0' || s.b[s.i] > '9' {
			return nil, false
		}
		for s.i < len(s.b) && s.b[s.i] >= '0' && s.b[s.i] <= '9' {
			s.i++
		}
	}
	return s.b[start:s.i], true
}

func bytesAsString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func (s *segJSONScanner) parseFloat64() (float64, bool) {
	tok, ok := s.scanNumber()
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(bytesAsString(tok), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (s *segJSONScanner) parseFloat32Array(expectedDims int) ([]float32, bool) {
	if !s.consume('[') {
		return nil, false
	}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] == ']' {
		// minItems: 1
		return nil, false
	}
	capHint := expectedDims
	if capHint <= 0 || capHint > 4096 {
		capHint = 64
	}
	vec := make([]float32, 0, capHint)
	for {
		tok, ok := s.scanNumber()
		if !ok {
			return nil, false
		}
		v, err := strconv.ParseFloat(bytesAsString(tok), 32)
		if err != nil {
			if !errors.Is(err, strconv.ErrRange) {
				return nil, false
			}
			// Preserve ±Inf on float32 overflow (e.g. 1e+39) so checkVector
			// reports CodeInvalidVector rather than a schema error.
			if math.IsInf(v, 0) {
				// Reject numbers that even overflow float64 if any, or keep ±Inf.
				vec = append(vec, float32(v))
			} else {
				// Underflow to 0.
				vec = append(vec, 0)
			}
		} else {
			vec = append(vec, float32(v))
		}
		if len(vec) > 4096 {
			// maxItems: 4096
			return nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume(']') {
			break
		}
		return nil, false
	}
	return vec, true
}

func (s *segJSONScanner) parseSegments(m *Manifest) ([]IngestionSegment, []segmentFieldMask, bool) {
	if !s.consume('[') {
		return nil, nil, false
	}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] == ']' {
		// minItems: 1
		return nil, nil, false
	}
	segs := make([]IngestionSegment, 0, 16)
	masks := make([]segmentFieldMask, 0, 16)
	for {
		seg, mask, ok := s.parseSegment(m)
		if !ok {
			return nil, nil, false
		}
		segs = append(segs, seg)
		masks = append(masks, mask)
		if len(segs) > 1024 {
			// maxItems: 1024
			return nil, nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume(']') {
			break
		}
		return nil, nil, false
	}
	return segs, masks, true
}

func (s *segJSONScanner) parseSegment(m *Manifest) (IngestionSegment, segmentFieldMask, bool) {
	if !s.consume('{') {
		return IngestionSegment{}, 0, false
	}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] == '}' {
		return IngestionSegment{}, 0, false
	}

	var seg IngestionSegment
	var mask segmentFieldMask
	var seen uint16
	const (
		seenPartKey uint16 = 1 << iota
		seenStart
		seenEnd
		seenVectors
		seenSourceRanges
		seenSourceSeparator
		seenLexicalText
		seenRegion
		seenModality
		seenTemporal
		seenProvenance
	)
	const requiredMask = seenPartKey | seenStart | seenEnd | seenVectors

	for {
		key, ok := s.parseString()
		if !ok {
			return IngestionSegment{}, 0, false
		}
		s.skipWS()
		if !s.consume(':') {
			return IngestionSegment{}, 0, false
		}
		s.skipWS()
		switch key {
		case "part_key":
			if seen&seenPartKey != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenPartKey
			v, ok := s.parseString()
			if !ok || len(v) == 0 {
				return IngestionSegment{}, 0, false
			}
			seg.PartKey = v
		case "start":
			if seen&seenStart != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenStart
			v, ok := s.parseNonNegInt()
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.Start = v
		case "end":
			if seen&seenEnd != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenEnd
			v, ok := s.parseNonNegInt()
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.End = v
		case "vectors":
			if seen&seenVectors != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenVectors
			vecs, ok := s.parseVectors(m)
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.Vectors = vecs
		case "source_ranges":
			if seen&seenSourceRanges != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenSourceRanges
			mask |= fieldSourceRanges
			ranges, ok := s.parseSourceRanges()
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.SourceRanges = ranges
		case "source_separator":
			if seen&seenSourceSeparator != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenSourceSeparator
			mask |= fieldSourceSeparator
			v, ok := s.parseString()
			if !ok || strings.ContainsRune(v, 0) || utf8.RuneCountInString(v) > MaxSourceSeparatorRunes {
				return IngestionSegment{}, 0, false
			}
			seg.SourceSeparator = v
		case "lexical_text":
			if seen&seenLexicalText != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenLexicalText
			v, ok := s.parseString()
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.LexicalText = v
		case "region":
			if seen&seenRegion != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenRegion
			mask |= fieldRegion
			r, ok := s.parseRegion()
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.Region = r
		case "modality":
			if seen&seenModality != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenModality
			mask |= fieldModality
			v, ok := s.parseString()
			if !ok || (v != "text" && v != "image" && v != "video" && v != "audio") {
				return IngestionSegment{}, 0, false
			}
			seg.Modality = v
		case "temporal":
			if seen&seenTemporal != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenTemporal
			mask |= fieldTemporal
			t, ok := s.parseTemporal()
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.Temporal = t
		case "provenance":
			if seen&seenProvenance != 0 {
				return IngestionSegment{}, 0, false
			}
			seen |= seenProvenance
			rawObj, ok := s.captureJSONObject()
			if !ok {
				return IngestionSegment{}, 0, false
			}
			seg.Provenance = rawObj
		default:
			// additionalProperties: false
			return IngestionSegment{}, 0, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume('}') {
			break
		}
		return IngestionSegment{}, 0, false
	}
	if seen&requiredMask != requiredMask {
		return IngestionSegment{}, 0, false
	}
	return seg, mask, true
}

func (s *segJSONScanner) parseVectors(m *Manifest) (map[string][]float32, bool) {
	if !s.consume('{') {
		return nil, false
	}
	s.skipWS()
	if s.consume('}') {
		return map[string][]float32{}, true
	}
	vectors := make(map[string][]float32, 2)
	for {
		spaceID, ok := s.parseString()
		if !ok || !isValidSpaceID(spaceID) {
			return nil, false
		}
		if _, dup := vectors[spaceID]; dup {
			return nil, false
		}
		s.skipWS()
		if !s.consume(':') {
			return nil, false
		}
		s.skipWS()
		expectedDims := 0
		if declared, ok := DeclaredSpace(m, spaceID); ok {
			expectedDims = declared.Dimensions
		}
		vec, ok := s.parseFloat32Array(expectedDims)
		if !ok {
			return nil, false
		}
		vectors[spaceID] = vec
		if len(vectors) > 8 {
			// maxProperties: 8
			return nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume('}') {
			break
		}
		return nil, false
	}
	return vectors, true
}

func (s *segJSONScanner) parseSourceRanges() ([]SourceRange, bool) {
	if !s.consume('[') {
		return nil, false
	}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] == ']' {
		// minItems: 1
		return nil, false
	}
	var out []SourceRange
	for {
		if !s.consume('{') {
			return nil, false
		}
		s.skipWS()
		var sr SourceRange
		var seen uint8
		for {
			key, ok := s.parseString()
			if !ok {
				return nil, false
			}
			s.skipWS()
			if !s.consume(':') {
				return nil, false
			}
			s.skipWS()
			switch key {
			case "part_key":
				if seen&1 != 0 {
					return nil, false
				}
				seen |= 1
				v, ok := s.parseString()
				if !ok || len(v) == 0 {
					return nil, false
				}
				sr.PartKey = v
			case "start":
				if seen&2 != 0 {
					return nil, false
				}
				seen |= 2
				v, ok := s.parseNonNegInt()
				if !ok {
					return nil, false
				}
				sr.Start = v
			case "end":
				if seen&4 != 0 {
					return nil, false
				}
				seen |= 4
				v, ok := s.parseNonNegInt()
				if !ok {
					return nil, false
				}
				sr.End = v
			default:
				return nil, false
			}
			s.skipWS()
			if s.consume(',') {
				s.skipWS()
				continue
			}
			if s.consume('}') {
				break
			}
			return nil, false
		}
		if seen != 7 {
			return nil, false
		}
		out = append(out, sr)
		if len(out) > MaxSourceRanges {
			return nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume(']') {
			break
		}
		return nil, false
	}
	return out, true
}

func (s *segJSONScanner) parseRegion() (*ImageRegion, bool) {
	if !s.consume('{') {
		return nil, false
	}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] == '}' {
		return nil, false
	}
	r := &ImageRegion{}
	var seen uint8
	const (
		seenCoord uint8 = 1 << iota
		seenX
		seenY
		seenW
		seenH
		seenImgW
		seenImgH
		seenLabel
	)
	const req = seenCoord | seenX | seenY | seenW | seenH
	for {
		key, ok := s.parseString()
		if !ok {
			return nil, false
		}
		s.skipWS()
		if !s.consume(':') {
			return nil, false
		}
		s.skipWS()
		switch key {
		case "coordinate_system":
			if seen&seenCoord != 0 {
				return nil, false
			}
			seen |= seenCoord
			v, ok := s.parseString()
			if !ok || v != "normalized_bbox" {
				return nil, false
			}
			r.CoordinateSystem = v
		case "x":
			if seen&seenX != 0 {
				return nil, false
			}
			seen |= seenX
			v, ok := s.parseFloat64()
			if !ok || v < 0 || v > 1 {
				return nil, false
			}
			r.X = v
		case "y":
			if seen&seenY != 0 {
				return nil, false
			}
			seen |= seenY
			v, ok := s.parseFloat64()
			if !ok || v < 0 || v > 1 {
				return nil, false
			}
			r.Y = v
		case "width":
			if seen&seenW != 0 {
				return nil, false
			}
			seen |= seenW
			v, ok := s.parseFloat64()
			if !ok || v <= 0 || v > 1 {
				return nil, false
			}
			r.Width = v
		case "height":
			if seen&seenH != 0 {
				return nil, false
			}
			seen |= seenH
			v, ok := s.parseFloat64()
			if !ok || v <= 0 || v > 1 {
				return nil, false
			}
			r.Height = v
		case "image_width":
			if seen&seenImgW != 0 {
				return nil, false
			}
			seen |= seenImgW
			v, ok := s.parseNonNegInt()
			if !ok || v < 1 {
				return nil, false
			}
			r.ImageWidth = v
		case "image_height":
			if seen&seenImgH != 0 {
				return nil, false
			}
			seen |= seenImgH
			v, ok := s.parseNonNegInt()
			if !ok || v < 1 {
				return nil, false
			}
			r.ImageHeight = v
		case "label":
			if seen&seenLabel != 0 {
				return nil, false
			}
			seen |= seenLabel
			v, ok := s.parseString()
			if !ok || len(v) == 0 || strings.ContainsRune(v, 0) || utf8.RuneCountInString(v) > 128 {
				return nil, false
			}
			r.Label = v
		default:
			return nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume('}') {
			break
		}
		return nil, false
	}
	if seen&req != req {
		return nil, false
	}
	return r, true
}

func (s *segJSONScanner) parseTemporal() (*TemporalAnchor, bool) {
	if !s.consume('{') {
		return nil, false
	}
	s.skipWS()
	if s.i >= len(s.b) || s.b[s.i] == '}' {
		return nil, false
	}
	t := &TemporalAnchor{}
	var seen uint8
	const (
		seenUnit uint8 = 1 << iota
		seenStartMS
		seenEndMS
		seenFrameIndex
		seenVariant
	)
	const req = seenUnit | seenStartMS | seenEndMS
	for {
		key, ok := s.parseString()
		if !ok {
			return nil, false
		}
		s.skipWS()
		if !s.consume(':') {
			return nil, false
		}
		s.skipWS()
		switch key {
		case "unit":
			if seen&seenUnit != 0 {
				return nil, false
			}
			seen |= seenUnit
			v, ok := s.parseString()
			if !ok || v != "milliseconds" {
				return nil, false
			}
			t.Unit = v
		case "start_ms":
			if seen&seenStartMS != 0 {
				return nil, false
			}
			seen |= seenStartMS
			v, ok := s.parseNonNegInt64()
			if !ok {
				return nil, false
			}
			t.StartMS = v
		case "end_ms":
			if seen&seenEndMS != 0 {
				return nil, false
			}
			seen |= seenEndMS
			v, ok := s.parseNonNegInt64()
			if !ok {
				return nil, false
			}
			t.EndMS = v
		case "frame_index":
			if seen&seenFrameIndex != 0 {
				return nil, false
			}
			seen |= seenFrameIndex
			v, ok := s.parseNonNegInt64()
			if !ok {
				return nil, false
			}
			t.FrameIndex = &v
		case "derivative_variant":
			if seen&seenVariant != 0 {
				return nil, false
			}
			seen |= seenVariant
			v, ok := s.parseString()
			if !ok || !isValidDerivativeVariant(v) {
				return nil, false
			}
			t.DerivativeVariant = v
		default:
			return nil, false
		}
		s.skipWS()
		if s.consume(',') {
			s.skipWS()
			continue
		}
		if s.consume('}') {
			break
		}
		return nil, false
	}
	if seen&req != req {
		return nil, false
	}
	return t, true
}

// captureJSONObject captures one balanced JSON object slice and verifies it is valid JSON.
func (s *segJSONScanner) captureJSONObject() (json.RawMessage, bool) {
	if s.i >= len(s.b) || s.b[s.i] != '{' {
		return nil, false
	}
	start := s.i
	depth := 0
	inString := false
	for s.i < len(s.b) {
		c := s.b[s.i]
		if inString {
			if c == '\\' {
				s.i += 2
				continue
			}
			if c == '"' {
				inString = false
			}
			s.i++
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				s.i++
				raw := s.b[start:s.i]
				if !json.Valid(raw) {
					return nil, false
				}
				return json.RawMessage(raw), true
			}
		}
		s.i++
	}
	return nil, false
}

// isValidSpaceID enforces plugin-manifest.schema.json#/$defs/SpaceId:
// maxLength 64, pattern ^[a-z][a-z0-9_-]*(?:\.[a-z][a-z0-9_-]*)*$
func isValidSpaceID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	segStart := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if segStart {
			if c < 'a' || c > 'z' {
				return false
			}
			segStart = false
			continue
		}
		if c == '.' {
			segStart = true
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return !segStart
}

// isValidDerivativeVariant enforces ^[a-z][a-z0-9_]{0,31}$
func isValidDerivativeVariant(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			continue
		}
		return false
	}
	return true
}
