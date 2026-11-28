package httpapi_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// partObjects serves one Blob Part with a thumbnail in corpus "photos", and
// records which variant was asked and whether storage was opened.
type partObjects struct {
	objects map[string]content.PartObject
	data    map[string][]byte
	asked   []string
	opened  int
}

func (p *partObjects) PartObject(_ context.Context, _, recordID, versionID, partKey, variant string) (string, content.PartObject, error) {
	p.asked = append(p.asked, variant)
	o, ok := p.objects[partKey+"/"+variant]
	if !ok || recordID != "record_1" || versionID != "version_1" {
		return "", content.PartObject{}, corpus.ErrNotFound
	}
	return "photos", o, nil
}

func (p *partObjects) OpenVerified(_ context.Context, b content.Blob) (io.ReadCloser, error) {
	p.opened++
	return content.VerifiedReader(io.NopCloser(bytes.NewReader(p.data[b.Key])), b), nil
}

// TestPartContentServesProtectedBytes owns the HTTP shape of the
// Record-scoped content route: the verified bytes with their recorded type,
// length and strong ETag; headers that forbid shared caching, sniffing and
// active content; inline only for raster images; 304 without touching
// storage; and the content read's refusals.
func TestPartContentServesProtectedBytes(t *testing.T) {
	thumb := []byte("\xff\xd8\xff thumbnail bytes")
	svg := []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")
	corrupt := []byte("these are not the verified bytes")
	objects := &partObjects{
		objects: map[string]content.PartObject{
			"image/thumbnail":  {MediaType: "image/jpeg", Blob: content.Blob{Key: "thumb", SHA256: content.Hash(thumb), Size: int64(len(thumb))}, Width: 16, Height: 12},
			"drawing/original": {MediaType: "image/svg+xml", Blob: content.Blob{Key: "svg", SHA256: content.Hash(svg), Size: int64(len(svg))}},
			"broken/original":  {MediaType: "image/png", Blob: content.Blob{Key: "broken", SHA256: content.Hash([]byte("original")), Size: int64(len(corrupt))}},
		},
		data: map[string][]byte{"thumb": thumb, "svg": svg, "broken": corrupt},
	}
	keys := map[string]corpus.Scope{
		"reader": {Organization: "example", Actions: []string{"content:read"}, Corpora: []string{"photos"}},
		"other":  {Organization: "example", Actions: []string{"content:read"}, Corpora: []string{"elsewhere"}},
		"writer": {Organization: "example", Actions: []string{"content:write"}, Corpora: []string{"photos"}},
	}
	handler, err := httpapi.New(nil, content.Service{Parts: objects, Streams: objects}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	get := func(key, path string, header ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+key)
		for i := 0; i+1 < len(header); i += 2 {
			r.Header.Add(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const base = "/v0/records/record_1/versions/version_1/parts/"

	w := get("reader", base+"image/content?variant=thumbnail")
	etag := `"` + content.Hash(thumb) + `"`
	h := w.Header()
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), thumb) || h.Get("Content-Type") != "image/jpeg" || h.Get("Content-Length") != strconv.Itoa(len(thumb)) ||
		h.Get("ETag") != etag || h.Get("Cache-Control") != "private, no-store" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Disposition") != "inline" || h.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatalf("thumbnail: %d %v %q", w.Code, h, w.Body.Bytes())
	}
	if w := get("reader", base+"drawing/content"); w.Code != http.StatusOK || w.Header().Get("Content-Disposition") != "attachment" || w.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("svg original: %d %v", w.Code, w.Header())
	}
	if objects.asked[len(objects.asked)-1] != "original" {
		t.Fatalf("default variant %q", objects.asked)
	}

	opened := objects.opened
	for name, lines := range map[string][]string{"one list": {`W/"other", ` + etag}, "repeated lines": {`"other"`, `W/` + etag}} {
		header := []string{}
		for _, line := range lines {
			header = append(header, "If-None-Match", line)
		}
		if w := get("reader", base+"image/content?variant=thumbnail", header...); w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != etag || objects.opened != opened {
			t.Fatalf("conditional %s: %d %v opened %d", name, w.Code, w.Header(), objects.opened-opened)
		}
	}
	if w := get("reader", base+"image/content?variant=thumbnail", "If-None-Match", `"other"`); w.Code != http.StatusOK || objects.opened != opened+1 {
		t.Fatalf("non-matching conditional: %d", w.Code)
	}

	// A corrupt object never completes: the body stops short of its length.
	if w := get("reader", base+"broken/content"); w.Body.Len() >= len(corrupt) {
		t.Fatalf("corrupt object served %d of %d bytes", w.Body.Len(), len(corrupt))
	}

	for _, tc := range []struct {
		key, path string
		status    int
	}{
		{"reader", base + "image/content?variant=preview", http.StatusNotFound},
		{"reader", base + "image/content?variant=poster", http.StatusNotFound},
		{"reader", base + "missing/content", http.StatusNotFound},
		{"reader", "/v0/records/record_2/versions/version_1/parts/image/content", http.StatusNotFound},
		{"other", base + "image/content?variant=thumbnail", http.StatusNotFound},
		{"writer", base + "image/content?variant=thumbnail", http.StatusForbidden},
	} {
		w := get(tc.key, tc.path)
		if w.Code != tc.status || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("ETag") != "" {
			t.Fatalf("%s %s: %d %v %s", tc.key, tc.path, w.Code, w.Header(), w.Body)
		}
	}
}
