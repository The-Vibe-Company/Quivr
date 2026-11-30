package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Text roles a multimodal configuration indexes beside title and body: the
// caption and metadata Parts that describe an image are its lexical and
// semantic text.
var imageTextRoles = map[string]bool{"caption": true, "metadata": true}

const (
	maxJointEditorialWords = 120
	maxJointTitleRunes     = 300
	maxJointEditorialRunes = 2048
)

// reLeadingWireTag matches generic leading ALL-CAPS wire/slug prefixes such as
// "FILES - ", "ARCHIVE - ", "HANDOUT — ", or "FILE PHOTO - " purely by shape
// (no source or agency names).
var reLeadingWireTag = regexp.MustCompile(`^[\p{Lu}][\p{Lu}0-9/ ]{1,38}[\p{Lu}0-9]\s+[-–—]{1,2}\s+`)

type imageCropSpec struct {
	label               string
	x, y, width, height float64
}

// quads70Crops are the four 70%x70% overlapping corner crops emitted when
// image_crop_mode is "quads_70" for cropped Image-to-Image retrieval.
var quads70Crops = []imageCropSpec{
	{label: "visual_crop_tl", x: 0.0, y: 0.0, width: 0.70, height: 0.70},
	{label: "visual_crop_tr", x: 0.30, y: 0.0, width: 0.70, height: 0.70},
	{label: "visual_crop_bl", x: 0.0, y: 0.30, width: 0.70, height: 0.70},
	{label: "visual_crop_br", x: 0.30, y: 0.30, width: 0.70, height: 0.70},
}

type imageSegmentSpec struct {
	bp      quivrplugin.IngestBlobPart
	segment quivrplugin.Segment
	crop    *imageCropSpec
	text    string
}

// indexableParts returns the Parts packing reads. With images enabled, the
// caption and metadata Parts are indexed as body text; keys and offsets are
// unchanged, so segments still address the original Parts.
func (c configuration) indexableParts(parts []quivrplugin.IngestPart) []quivrplugin.IngestPart {
	if !c.EnableImages {
		return parts
	}
	out := make([]quivrplugin.IngestPart, len(parts))
	for n, part := range parts {
		if imageTextRoles[part.Role] {
			part.Role = "body"
		}
		out[n] = part
	}
	return out
}

// imageParts lists the Blob Parts the model embeds, in request order. The
// choice depends only on what the request declares (media type and size),
// never on the bytes, so a segments-only call and an embedding call cut the
// Version into the same segments.
func (c configuration) imageParts(blobs []quivrplugin.IngestBlobPart) []quivrplugin.IngestBlobPart {
	if !c.EnableImages {
		return nil
	}
	var out []quivrplugin.IngestBlobPart
	for _, bp := range blobs {
		if imageMediaTypes[bp.MediaType] && bp.SizeBytes > 0 && bp.SizeBytes <= maxImageBytes {
			out = append(out, bp)
		}
	}
	return out
}

// imageSegment is the full-frame visual segment of one image Blob Part, with
// the Part's intrinsic size when the engine sends it. The engine reads that
// size from the published Version, and both stages of this paged plugin run
// after publication, so they answer the same segment.
func imageSegment(bp quivrplugin.IngestBlobPart) quivrplugin.Segment {
	return imageRegionSegment(bp, 0, 0, 1, 1, "")
}

func imageRegionSegment(bp quivrplugin.IngestBlobPart, x, y, width, height float64, label string) quivrplugin.Segment {
	region := &quivrplugin.ImageRegion{
		CoordinateSystem: "normalized_bbox",
		X:                x,
		Y:                y,
		Width:            width,
		Height:           height,
		Label:            label,
	}
	if bp.Width > 0 && bp.Height > 0 {
		region.ImageWidth, region.ImageHeight = bp.Width, bp.Height
	}
	return quivrplugin.Segment{PartKey: bp.Key, Modality: "image", Region: region, Vectors: map[string][]float32{}}
}

// imageSegmentSpecs deterministically builds all visual segments for the
// eligible image Blob Parts from configuration, Parts, and Blob metadata only
// (never reading Blob bytes), guaranteeing Stage-1 / Stage-2 segment parity.
func (c configuration) imageSegmentSpecs(parts []quivrplugin.IngestPart, images []quivrplugin.IngestBlobPart) []imageSegmentSpec {
	if len(images) == 0 {
		return nil
	}
	jointText := ""
	if c.EmitJointImageVector {
		jointText = buildJointImageText(parts)
	}
	perImage := 1
	if c.ImageCropMode == "quads_70" {
		perImage += len(quads70Crops)
	}
	if jointText != "" {
		perImage++
	}
	specs := make([]imageSegmentSpec, 0, len(images)*perImage)
	for _, bp := range images {
		specs = append(specs, imageSegmentSpec{
			bp:      bp,
			segment: imageSegment(bp),
		})
		if c.ImageCropMode == "quads_70" {
			for idx := range quads70Crops {
				crop := quads70Crops[idx]
				specs = append(specs, imageSegmentSpec{
					bp:      bp,
					segment: imageRegionSegment(bp, crop.x, crop.y, crop.width, crop.height, crop.label),
					crop:    &crop,
				})
			}
		}
		if jointText != "" {
			specs = append(specs, imageSegmentSpec{
				bp:      bp,
				segment: imageRegionSegment(bp, 0, 0, 1, 1, "joint"),
				text:    jointText,
			})
		}
	}
	return specs
}

// stripLeadingWireTags removes up to three generic leading ALL-CAPS wire tags
// (e.g. "FILES - ", "ARCHIVE - ", "HANDOUT - ") and generic wire datelines
// using shape-based rules without naming any agency or customer.
func stripLeadingWireTags(raw string) string {
	s := strings.Join(strings.Fields(strings.ReplaceAll(raw, "\x00", "")), " ")
	if s == "" {
		return ""
	}
	for range 3 {
		stripped := reLeadingWireTag.ReplaceAllString(s, "")
		stripped = strings.TrimSpace(stripped)
		if stripped == s || stripped == "" {
			break
		}
		s = stripped
	}
	if stripped := strings.TrimSpace(reWireDateline.ReplaceAllString(s, "")); stripped != "" {
		s = stripped
	}
	return s
}

func truncateJointWords(s string, maxWords, maxRunes int) string {
	words := strings.Fields(s)
	if len(words) > maxWords {
		words = words[:maxWords]
	}
	out := strings.Join(words, " ")
	if utf8.RuneCountInString(out) <= maxRunes {
		return out
	}
	runes := []rune(out)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

// buildJointImageText builds the paired text payload for a joint image+text
// EmbeddingGemma 2 vector from title, caption, and metadata Parts. Returns ""
// when the Record carries no editorial text.
func buildJointImageText(parts []quivrplugin.IngestPart) string {
	var titleParts, editorialParts []string
	for _, part := range parts {
		switch part.Role {
		case "title":
			if cleaned := stripLeadingWireTags(part.Text); cleaned != "" {
				titleParts = append(titleParts, cleaned)
			}
		case "caption", "metadata":
			if cleaned := stripLeadingWireTags(part.Text); cleaned != "" {
				editorialParts = append(editorialParts, cleaned)
			}
		}
	}
	title := strings.TrimSpace(strings.Join(titleParts, " "))
	editorial := strings.TrimSpace(strings.Join(editorialParts, " "))
	if title == "" && editorial == "" {
		return ""
	}
	if title == "" {
		title = "none"
	} else if utf8.RuneCountInString(title) > maxJointTitleRunes {
		title = strings.TrimSpace(string([]rune(title)[:maxJointTitleRunes]))
	}
	editorial = truncateJointWords(editorial, maxJointEditorialWords, maxJointEditorialRunes)
	if editorial == "" {
		return "title: " + title + " | text: <|image|>"
	}
	return "title: " + title + " | text: " + editorial + " <|image|>"
}

// imageKey caches an image vector by organization, media type, resize edge,
// verified content digest, region label, normalized crop bbox, and paired text
// digest so multi-crop and joint vectors never collide in cache.
func (i *ingester) imageKey(org string, spec imageSegmentSpec) [32]byte {
	regionLabel := ""
	cropBBoxKey := ""
	if r := spec.segment.Region; r != nil {
		regionLabel = r.Label
		cropBBoxKey = fmt.Sprintf("%g,%g,%g,%g", r.X, r.Y, r.Width, r.Height)
	}
	textSHA := ""
	if spec.text != "" {
		sum := sha256.Sum256([]byte(spec.text))
		textSHA = hex.EncodeToString(sum[:])
	}
	return sha256.Sum256([]byte(
		org + "\x00image:v2\x00" +
			spec.bp.MediaType + "\x00" +
			strconv.Itoa(i.config.ImageMaxEdge) + "\x00" +
			spec.bp.SHA256 + "\x00" +
			regionLabel + "\x00" +
			cropBBoxKey + "\x00" +
			textSHA,
	))
}

type subImager interface {
	SubImage(r image.Rectangle) image.Image
}

// cropImageBytes extracts a normalized sub-region from a decoded JPEG/PNG image
// and re-encodes it. If decoding failed (e.g. WebP or unsupported bytes) or the
// crop cannot be encoded within maxImageBytes, it falls back to raw bytes.
func cropImageBytes(decoded image.Image, format string, raw []byte, mediaType string, crop imageCropSpec) ([]byte, string) {
	if decoded == nil {
		return raw, mediaType
	}
	bounds := decoded.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w < 2 || h < 2 {
		return raw, mediaType
	}
	x0 := bounds.Min.X + int(math.Round(crop.x*float64(w)))
	y0 := bounds.Min.Y + int(math.Round(crop.y*float64(h)))
	cw := max(1, int(math.Round(crop.width*float64(w))))
	ch := max(1, int(math.Round(crop.height*float64(h))))
	x1 := min(bounds.Max.X, x0+cw)
	y1 := min(bounds.Max.Y, y0+ch)
	if x0 < bounds.Min.X {
		x0 = bounds.Min.X
	}
	if y0 < bounds.Min.Y {
		y0 = bounds.Min.Y
	}
	if x0 >= x1 || y0 >= y1 {
		return raw, mediaType
	}
	rect := image.Rect(x0, y0, x1, y1)
	var cropped image.Image
	if si, ok := decoded.(subImager); ok {
		cropped = si.SubImage(rect)
	} else {
		dst := image.NewRGBA(image.Rect(0, 0, x1-x0, y1-y0))
		draw.Draw(dst, dst.Bounds(), decoded, rect.Min, draw.Src)
		cropped = dst
	}
	var buf bytes.Buffer
	outMediaType := "image/jpeg"
	var err error
	if mediaType == "image/png" || format == "png" {
		outMediaType = "image/png"
		err = png.Encode(&buf, cropped)
	} else {
		err = jpeg.Encode(&buf, cropped, &jpeg.Options{Quality: 90})
	}
	if err != nil || buf.Len() == 0 || int64(buf.Len()) > maxImageBytes {
		return raw, mediaType
	}
	return buf.Bytes(), outMediaType
}

// embedImageSpecs returns one vector per image segment spec, reading each
// uncached Blob Part at most once. Pure image and joint image+text inputs are
// cut into separate requests of at most maxImagesPerRequest images and
// maxImageRequestBytes of image bytes, which the image batcher combines with
// other Versions of the Organization unless BatchWaitMS is 0.
func (i *ingester) embedImageSpecs(ctx context.Context, req *quivrplugin.IngestRequest, specs []imageSegmentSpec) ([][]float32, error) {
	vectors := make([][]float32, len(specs))
	keys := make([][32]byte, len(specs))
	var missing []int
	for n, spec := range specs {
		keys[n] = i.imageKey(req.OrganizationID, spec)
		if vectors[n] = i.get(keys[n]); vectors[n] == nil {
			missing = append(missing, n)
		}
	}
	type decodedImage struct {
		img    image.Image
		format string
	}
	rawBlobs := map[string][]byte{}
	decodedBlobs := map[string]decodedImage{}
	readRaw := func(bp quivrplugin.IngestBlobPart) ([]byte, error) {
		if data, ok := rawBlobs[bp.Key]; ok {
			return data, nil
		}
		data, err := bp.ReadBlob(ctx, maxImageBytes)
		if err != nil {
			return nil, err
		}
		rawBlobs[bp.Key] = data
		return data, nil
	}
	prepareInput := func(spec imageSegmentSpec) (imageInput, error) {
		raw, err := readRaw(spec.bp)
		if err != nil {
			return imageInput{}, err
		}
		data, mediaType := raw, spec.bp.MediaType
		if spec.crop != nil {
			dec, ok := decodedBlobs[spec.bp.Key]
			if !ok {
				img, format, decErr := image.Decode(bytes.NewReader(raw))
				if decErr == nil {
					dec = decodedImage{img: img, format: format}
				}
				decodedBlobs[spec.bp.Key] = dec
			}
			data, mediaType = cropImageBytes(dec.img, dec.format, raw, spec.bp.MediaType, *spec.crop)
		}
		return imageInput{mediaType: mediaType, data: data, text: spec.text}, nil
	}

	// One open request per kind. A request is sent as soon as it is full, so
	// the provider embeds while later Blob Parts are still being read.
	type imageCall struct {
		indexes []int
		inputs  []imageInput
		bytes   int64
		result  <-chan imageResult // batched; nil when sent directly
		vectors [][]float32        // sent directly
		err     error
	}
	var calls []*imageCall
	open := map[bool]*imageCall{}
	var readErr error
	stop := false
	send := func(joint bool) {
		call := open[joint]
		delete(open, joint)
		calls = append(calls, call)
		if i.config.BatchWaitMS > 0 {
			call.result, call.err = i.images.submit(ctx, req.OrganizationID, joint, call.inputs, req.InvocationID)
		} else {
			// Batching disabled: this Version's requests, one at a time.
			call.vectors, call.err = i.provider.requestImages(ctx, call.inputs, "document", []string{req.InvocationID}, false)
		}
		stop = call.err != nil
	}
	for _, idx := range missing {
		item, err := prepareInput(specs[idx])
		if err != nil {
			readErr, stop = err, true
			break
		}
		joint := item.text != ""
		if call := open[joint]; call != nil && call.bytes+int64(len(item.data)) > maxImageRequestBytes {
			if send(joint); stop {
				break
			}
		}
		call := open[joint]
		if call == nil {
			call = &imageCall{}
			open[joint] = call
		}
		call.indexes = append(call.indexes, idx)
		call.inputs = append(call.inputs, item)
		call.bytes += int64(len(item.data))
		if len(call.inputs) == maxImagesPerRequest {
			if send(joint); stop {
				break
			}
		}
	}
	for _, joint := range []bool{false, true} {
		if open[joint] != nil && !stop {
			send(joint)
		}
	}

	// Keep every completed request for a retry, then report the first failure.
	var firstErr error
	for _, call := range calls {
		err := call.err
		if err == nil && call.result != nil {
			select {
			case out := <-call.result:
				call.vectors, err = out.vectors, out.err
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		if err == nil {
			for n, k := range call.indexes {
				vectors[k] = call.vectors[n]
				i.put(keys[k], call.vectors[n])
			}
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if readErr != nil {
		return nil, readErr
	}
	if firstErr != nil {
		err := firstErr
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			err = quivrplugin.RetryableIngestError("provider_unavailable", "image embedding cancelled")
		}
		var e *quivrplugin.IngestError
		if errors.As(err, &e) && e.Retryable {
			return nil, quivrplugin.RetryableIngestError("embedding_incomplete", "image embedding is incomplete; completed batches are kept for retry")
		}
		return nil, err
	}
	return vectors, nil
}

// embedImageQuery encodes an image query on the configured provider. The
// local query encoder is text-only, so image queries never use it.
func (i *ingester) embedImageQuery(ctx context.Context, req *quivrplugin.QueryRequest) ([]float32, error) {
	blob := req.Query.Blob
	if !i.config.EnableImages || blob == nil || !imageMediaTypes[blob.MediaType] {
		return nil, quivrplugin.TerminalIngestError("invalid_query", "query must be a JPEG, PNG or WebP image")
	}
	data, err := blob.ReadBlob(ctx, maxImageBytes)
	if err != nil {
		return nil, err
	}
	vectors, err := i.provider.requestImages(ctx, []imageInput{{mediaType: blob.MediaType, data: data}}, "query", []string{req.InvocationID}, false)
	if err != nil {
		return nil, err
	}
	return vectors[0], nil
}
