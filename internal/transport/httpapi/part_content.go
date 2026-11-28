package httpapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

func (a *API) GetVersionPartContent(ctx context.Context, in transport.GetVersionPartContentRequestObject) (transport.GetVersionPartContentResponseObject, error) {
	return transport.GetVersionPartContentResponseFunc(func(w http.ResponseWriter) {
		a.handlePartContent(w, in.HTTPRequest, requestScope(ctx), in.RecordId, in.VersionId, in.PartKey)
	}), nil
}

// inlineMediaTypes are the raster images a browser may render in place. Any
// other recorded type, including SVG and HTML, is offered only as a download.
var inlineMediaTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true}

// handlePartContent serves the verified bytes of a Blob Part or derivative.
// Authorization and every content fence run before storage is read; the
// bytes are ACL-protected, so no shared cache may keep them.
func (a *API) handlePartContent(w http.ResponseWriter, r *http.Request, scope corpus.Scope, recordID, versionID, partKey string) {
	variant := r.URL.Query().Get("variant")
	object, err := a.Content.PartContent(r.Context(), scope, recordID, versionID, partKey, variant)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	etag := `"` + object.Blob.SHA256 + `"`
	if etagMatches(r.Header.Values("If-None-Match"), etag) {
		protectContent(w.Header(), etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body, err := a.Content.OpenPartContent(r.Context(), object)
	if err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	defer body.Close()
	h := w.Header()
	protectContent(h, etag)
	disposition := "attachment"
	if inlineMediaTypes[strings.ToLower(object.MediaType)] {
		disposition = "inline"
	}
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Type", object.MediaType)
	h.Set("Content-Length", strconv.FormatInt(object.Blob.Size, 10))
	w.WriteHeader(http.StatusOK)
	// The reader withholds the final bytes of an object that is not the
	// verified one; the declared length then tells the client it is incomplete.
	if _, err := io.Copy(w, body); err != nil {
		slog.WarnContext(r.Context(), "part content stream ended early", "record_id", recordID, "version_id", versionID, "variant", variant, "error", err)
	}
}

// protectContent sets the headers of every content answer: the strong ETag,
// and no shared caching, sniffing or active content for ACL-protected bytes.
func protectContent(h http.Header, etag string) {
	h.Set("ETag", etag)
	h.Set("Cache-Control", "private, no-store")
	h.Set("Vary", "Authorization")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
}

// etagMatches reports whether any If-None-Match field line, each a
// comma-separated list, names etag (or *). Weak comparison applies, as for GET.
func etagMatches(lines []string, etag string) bool {
	for _, line := range lines {
		for _, candidate := range strings.Split(line, ",") {
			candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
			if candidate == "*" || candidate == etag {
				return true
			}
		}
	}
	return false
}
