package retrieval

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// MaxQueryBlobIDLength bounds the Blob ID of an image query, as the Plugin
// API bounds query.blob_id.
const MaxQueryBlobIDLength = 200

// ThumbnailURLTTL is how long a signed thumbnail URL of a search hit works.
// It bounds the window in which a URL minted just before a Record is
// withdrawn still serves the thumbnail (ADR 0010).
const ThumbnailURLTTL = 2 * time.Minute

// ThumbnailSigner issues a short-lived signed GET of a stored object.
type ThumbnailSigner interface {
	PresignGet(ctx context.Context, objectKey string, ttl time.Duration) (string, time.Time, error)
}

// ThumbnailReader reads a stored thumbnail derivative by its object key. It
// returns an error, never truncated bytes, when the object is larger than
// maxBytes.
type ThumbnailReader interface {
	ReadThumbnail(ctx context.Context, objectKey string, maxBytes int64) ([]byte, error)
}

// thumbnailReadConcurrency bounds the parallel object reads of one request:
// every thumbnail a request may attach is read in a single wave.
const thumbnailReadConcurrency = plugins.MaxCandidateThumbnails

// attachThumbnails sets the thumbnail of at most limit image candidates of
// out, best first, from the thumbnail derivatives their hydration located.
// Only candidates the core already served (authorized, current) are read.
// The reads run in parallel under thumbnailReadConcurrency, each bounded to
// plugins.MaxCandidateThumbnailBytes, and are best effort: a missing,
// oversized or unreadable thumbnail is skipped, never failing the search.
// Thumbnails are immutable and content addressed: they are read through the
// hydration BlobCache, which admits only bytes matching their key's digest,
// so a repeated search reads no thumbnail object again. It returns the time
// spent.
func (s Service) attachThumbnails(ctx context.Context, out []plugins.Candidate, hydrated []content.Hydrated, limit int) time.Duration {
	if s.ThumbnailBytes == nil || len(out) != len(hydrated) {
		return 0
	}
	limit = min(limit, plugins.MaxCandidateThumbnails)
	var at []int
	for i, h := range hydrated {
		if len(at) >= limit {
			break
		}
		if h.Media != nil && h.Media.ThumbnailObjectKey != "" && h.Segment.Derivation.InferredModality() == "image" {
			at = append(at, i)
		}
	}
	if len(at) == 0 {
		return 0
	}
	start := time.Now()
	thumbs := make([]*plugins.CandidateThumbnail, len(at))
	sem := make(chan struct{}, thumbnailReadConcurrency)
	var wg sync.WaitGroup
	for j, i := range at {
		wg.Add(1)
		go func(j int, key string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			defer func() { _ = recover() }() // a faulty reader must never fail the search
			data, err := s.Content.BlobCache.ReadDerivative(ctx, key, func(ctx context.Context) ([]byte, error) {
				return s.ThumbnailBytes.ReadThumbnail(ctx, key, plugins.MaxCandidateThumbnailBytes)
			})
			if err != nil || len(data) == 0 || len(data) > plugins.MaxCandidateThumbnailBytes {
				return
			}
			if mediaType := thumbnailMediaType(data); mediaType != "" {
				thumbs[j] = &plugins.CandidateThumbnail{MediaType: mediaType, Data: data}
			}
		}(j, hydrated[i].Media.ThumbnailObjectKey)
	}
	wg.Wait()
	for j, i := range at {
		if thumbs[j] != nil {
			out[i].Thumbnail = thumbs[j]
		}
	}
	return time.Since(start)
}

// thumbnailMediaType is the sniffed media type of thumbnail bytes when it is
// an image type a reranker accepts, else empty.
func thumbnailMediaType(data []byte) string {
	switch mediaType := http.DetectContentType(data); {
	case mediaType == "image/jpeg", mediaType == "image/png", mediaType == "image/webp":
		return mediaType
	case bytes.HasPrefix(data, []byte("RIFF")) && len(data) >= 12 && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// ErrUnverifiedQueryBlob reports an image query whose Blob is not a verified
// Blob of the Organization.
var ErrUnverifiedQueryBlob = publicerr.UnverifiedBlob

// ErrQueryBlobNotImage reports an image query whose Blob is not an image.
var ErrQueryBlobNotImage = publicerr.WithDetail(publicerr.InvalidQuery, "query_blob_id must name an image Blob")

// verifyQueryBlob requires the Blob of an image query to be a verified image
// of the Organization before anything is ranked. The encoder verifies it
// again when it signs its reference.
func (s Service) verifyQueryBlob(ctx context.Context, org, blobID string) error {
	if s.Content.BlobSource == nil {
		return ErrUnsupported
	}
	blob, err := s.Content.BlobSource.VerifiedBlob(ctx, org, blobID)
	switch {
	case errors.Is(err, content.ErrUnverifiedBlob), errors.Is(err, corpus.ErrNotFound):
		return ErrUnverifiedQueryBlob
	case err != nil:
		return unavailable(err)
	case !isImageMediaType(blob.MediaType):
		return ErrQueryBlobNotImage
	}
	return nil
}

// loadQueryImage returns only the verified, organization-scoped query Blob.
// Oversize or unavailable bytes leave the image ranking on the Stage-1 path.
func (s Service) loadQueryImage(ctx context.Context, org, blobID string) []byte {
	if s.Content.BlobSource == nil || s.Content.Blobs == nil || blobID == "" {
		return nil
	}
	verified, err := s.Content.BlobSource.VerifiedBlob(ctx, org, blobID)
	if err != nil || !isImageMediaType(verified.MediaType) ||
		verified.Blob.Size <= 0 || verified.Blob.Size > plugins.MaxCandidateThumbnailBytes {
		return nil
	}
	data, err := s.Content.Blobs.Read(ctx, verified.Blob)
	if err != nil || len(data) > plugins.MaxCandidateThumbnailBytes || thumbnailMediaType(data) == "" {
		return nil
	}
	return data
}

func isImageMediaType(mediaType string) bool {
	return strings.HasPrefix(strings.ToLower(mediaType), "image/")
}

// mintThumbnails signs the thumbnail of each hit that has one. It runs after
// the search's final recheck, and signs only hits that pass a recheck of
// their own here, so a URL is never minted for a Record the caller can no
// longer read or that is no longer current: such a hit is dropped. Each URL is
// set on a copy of the hit's media, never on hydration a cache could share.
func (s Service) mintThumbnails(ctx context.Context, scope corpus.Scope, q Request, result *Result) error {
	if s.Thumbnails == nil {
		return nil
	}
	var at []int
	var candidates []content.Candidate
	for i, h := range result.Hits {
		if h.Media != nil && h.Media.ThumbnailObjectKey != "" {
			at = append(at, i)
			candidates = append(candidates, visibilityCandidate(h.Hydrated, q))
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	start := time.Now()
	allowed, err := s.Content.RecheckHydration(ctx, scope, candidates)
	if err != nil {
		return err
	}
	revoked := map[int]bool{}
	for j, i := range at {
		if !allowed[j] {
			revoked[i] = true
			continue
		}
		media := *result.Hits[i].Media
		url, expires, err := s.Thumbnails.PresignGet(ctx, media.ThumbnailObjectKey, ThumbnailURLTTL)
		if err != nil {
			return err
		}
		media.ThumbnailURL, media.ThumbnailExpiresAt = url, expires
		result.Hits[i].Media = &media
	}
	if len(revoked) > 0 {
		kept := result.Hits[:0]
		for i, h := range result.Hits {
			if !revoked[i] {
				kept = append(kept, h)
			}
		}
		result.Hits = kept
	}
	if result.Usage != nil {
		elapsed := time.Since(start)
		result.Usage.Elapsed += elapsed
		result.Usage.Phases.Hydration += elapsed
		result.Usage.OverObjective = result.Usage.Elapsed > result.Usage.Objective
	}
	return nil
}

// imageQueryKey keys an image query vector apart from every text query: a
// Blob ID never collides with a query text of the same space.
func imageQueryKey(parts ...string) string {
	return queryVectorKey(append([]string{"image"}, parts...)...)
}

// encodeImage encodes the search's query Blob with the owner of a space, as
// encode does a query text.
func (sv *server) encodeImage(ctx context.Context, space, blobID string) ([]float32, time.Duration, error) {
	_, pinAware := sv.s.Spaces.(pinnedQueryEncoder)
	var key string
	if !pinAware {
		key = imageQueryKey(space, blobID)
		sv.mu.Lock()
		v, ok := sv.vectors[key]
		sv.mu.Unlock()
		if ok {
			return v, 0, nil
		}
	}
	started := time.Now()
	var vector []float32
	err := guard(ctx, "query.encode_image", func() (err error) {
		vector, err = sv.s.encodeImageQuery(ctx, sv.scope.Organization, space, blobID)
		return err
	})
	elapsed := time.Since(started)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			return nil, elapsed, ErrModelUnavailable
		}
		return nil, elapsed, err
	}
	if !pinAware {
		sv.mu.Lock()
		sv.vectors[key] = vector
		sv.mu.Unlock()
	}
	return vector, elapsed, nil
}

// encodeImageQuery encodes an image query with the plugin that owns space.
// The engine's legacy encoder is text only. A vector is cached per
// Organization, space, serving pin and Blob: a verified Blob is immutable.
func (s Service) encodeImageQuery(ctx context.Context, org, space, blobID string) ([]float32, error) {
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	if s.Spaces == nil || s.Embedder != nil && space == s.Embedder.Space().ID {
		return nil, ErrUnsupported
	}
	_, pinnedWork := plugins.WorkOf(ctx)
	if resolver, ok := s.Spaces.(pinnedQueryEncoder); ok && s.QueryVectors != nil && !pinnedWork {
		encoder, pin, err := resolver.ResolveQueryEncoder(ctx, space)
		if err != nil {
			return nil, ErrUnavailable
		}
		if encoder == nil {
			return nil, ErrUnsupported
		}
		key := imageQueryKey("plugin", org, space, pin, blobID)
		if vector, ok := s.QueryVectors.lookup(key); ok {
			return vector, nil
		}
		return s.QueryVectors.encode(ctx, key, func(ctx context.Context) ([]float32, error) {
			return encodePluginImageQuery(ctx, encoder, org, space, blobID)
		})
	}
	if s.Spaces.Owns(space) {
		return encodePluginImageQuery(ctx, s.Spaces, org, space, blobID)
	}
	return nil, ErrUnsupported
}

func encodePluginImageQuery(ctx context.Context, encoder QueryEncoder, org, space, blobID string) ([]float32, error) {
	vector, err := encoder.EncodeImageQuery(ctx, org, space, blobID)
	switch {
	case errors.Is(err, content.ErrUnverifiedBlob):
		return nil, ErrUnverifiedQueryBlob
	case errors.Is(err, content.ErrInvalid):
		return nil, ErrUnsupported
	case err != nil:
		return nil, ErrUnavailable
	default:
		return vector, nil
	}
}
