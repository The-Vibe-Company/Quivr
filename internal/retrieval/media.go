package retrieval

import (
	"context"
	"errors"
	"strings"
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
