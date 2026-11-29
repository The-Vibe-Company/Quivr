package plugin

import (
	"context"
	"crypto/sha256"
	"errors"
	"strconv"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Text roles a multimodal configuration indexes beside title and body: the
// caption and metadata Parts that describe an image are its lexical and
// semantic text.
var imageTextRoles = map[string]bool{"caption": true, "metadata": true}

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
	region := &quivrplugin.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0, Y: 0, Width: 1, Height: 1}
	if bp.Width > 0 && bp.Height > 0 {
		region.ImageWidth, region.ImageHeight = bp.Width, bp.Height
	}
	return quivrplugin.Segment{PartKey: bp.Key, Modality: "image", Region: region, Vectors: map[string][]float32{}}
}

// imageKey caches an image vector by its verified content and resize edge.
func (i *ingester) imageKey(org string, bp quivrplugin.IngestBlobPart) [32]byte {
	return sha256.Sum256([]byte(org + "\x00image:v1\x00" + bp.SHA256 + "\x00" + bp.MediaType + "\x00" + strconv.Itoa(i.config.ImageMaxEdge)))
}

// embedImages returns one vector per image, reading only those not cached.
// Each provider call carries at most maxImagesPerRequest images and
// maxImageRequestBytes of image bytes.
func (i *ingester) embedImages(ctx context.Context, req *quivrplugin.IngestRequest, images []quivrplugin.IngestBlobPart) ([][]float32, error) {
	vectors := make([][]float32, len(images))
	keys := make([][32]byte, len(images))
	var missing []int
	for n, bp := range images {
		keys[n] = i.imageKey(req.OrganizationID, bp)
		if vectors[n] = i.get(keys[n]); vectors[n] == nil {
			missing = append(missing, n)
		}
	}
	for start := 0; start < len(missing); {
		var batch []imageInput
		end, bytes := start, int64(0)
		for end < len(missing) && end-start < maxImagesPerRequest {
			bp := images[missing[end]]
			if end > start && bytes+bp.SizeBytes > maxImageRequestBytes {
				break
			}
			data, err := bp.ReadBlob(ctx, maxImageBytes)
			if err != nil {
				return nil, err
			}
			bytes += int64(len(data))
			batch = append(batch, imageInput{mediaType: bp.MediaType, data: data})
			end++
		}
		v, err := i.provider.requestImages(ctx, batch, "document", []string{req.InvocationID})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				err = quivrplugin.RetryableIngestError("provider_unavailable", "image embedding cancelled")
			}
			var e *quivrplugin.IngestError
			if errors.As(err, &e) && e.Retryable {
				return nil, quivrplugin.RetryableIngestError("embedding_incomplete", "image embedding is incomplete; completed batches are kept for retry")
			}
			return nil, err
		}
		for n, k := range missing[start:end] {
			vectors[k] = v[n]
			i.put(keys[k], v[n])
		}
		start = end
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
	vectors, err := i.provider.requestImages(ctx, []imageInput{{mediaType: blob.MediaType, data: data}}, "query", []string{req.InvocationID})
	if err != nil {
		return nil, err
	}
	return vectors[0], nil
}
