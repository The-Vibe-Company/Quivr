package pluginhttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

const imageQueryManifest = `id: example.vision
version: 1.0.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: ">=0.23.0 <0.24.0"
contributions:
  ingestion:
    spaces:
      example.vision.image:
        version: "1"
        model: example/vision-2
        dimensions: 2
        metric: cosine
        indexes: [image]
        query_modalities: [text, image]
`

// imageQueryPin serves embed_query, recording each request it receives.
func imageQueryPin(t *testing.T, manifest string, calls *atomic.Int32, received *plugins.EmbedQueryRequest) *plugins.Pin {
	t.Helper()
	var pin *plugins.Pin
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveDiscovery(w, r, pin) {
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != plugins.EmbedQueryRoute {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		calls.Add(1)
		if err := json.NewDecoder(r.Body).Decode(received); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"vector": []float64{0.6, 0.8}})
	}))
	t.Cleanup(server.Close)
	var err error
	pin, err = plugins.LoadPinManifest([]byte(manifest), "vision", plugins.PinConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return pin
}

// An image query sends the owner of an image-query space a verified image
// Blob of the Organization by a short-lived signed reference, never its
// bytes; a Blob or space that cannot make one is refused before any call.
func TestEncodeImageQuerySignsVerifiedImageBlob(t *testing.T) {
	ring, err := plugins.NewSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	signing, _ := json.Marshal(map[string]plugins.SigningKeys{"example.vision": ring})
	t.Setenv(plugins.EnvSigningKeys, string(signing))
	sha := strings.Repeat("b", 64)
	blobs := stubBlobSource{blobs: map[string]content.VerifiedBlob{
		"blob-photo": {ID: "blob-photo", MediaType: "image/jpeg", Blob: content.Blob{Key: "orgs/o1/blobs/blob-photo", SHA256: sha, Size: 2048}},
		"blob-pdf":   {ID: "blob-pdf", MediaType: "application/pdf", Blob: content.Blob{Key: "orgs/o1/blobs/blob-pdf", SHA256: sha, Size: 2048}},
	}}
	space := plugins.SpaceKey("example.vision.image", "1")
	var calls atomic.Int32
	var received plugins.EmbedQueryRequest
	pin := imageQueryPin(t, imageQueryManifest, &calls, &received)
	signer := &stubSigner{}

	vector, err := pluginhttp.Ingestor{Pin: pin, BlobSource: blobs, Signer: signer}.EncodeImageQuery(context.Background(), "org-1", space, "blob-photo")
	if err != nil || !slices.Equal(vector, []float32{0.6, 0.8}) {
		t.Fatalf("EncodeImageQuery = %v, %v", vector, err)
	}
	q := received.Query
	if q.Modality != plugins.QueryModalityImage || q.Text != "" || q.Blob == nil || q.Blob.BlobID != "blob-photo" || q.Blob.MediaType != "image/jpeg" ||
		q.Blob.SHA256 != sha || q.Blob.SizeBytes != 2048 || q.Blob.Reference.Kind != "signed_url" ||
		q.Blob.Reference.URL != "https://storage.example/signed/orgs/o1/blobs/blob-photo" || q.Blob.Reference.ExpiresAt == "" {
		t.Fatalf("embed_query query = %+v (blob %+v)", q, q.Blob)
	}
	if received.OrganizationID != "org-1" || received.Space != "example.vision.image" || signer.signedKey != "orgs/o1/blobs/blob-photo" {
		t.Fatalf("embed_query request = %+v, signed %q", received, signer.signedKey)
	}

	textOnly := imageQueryPin(t, strings.Replace(imageQueryManifest, "[text, image]", "[text]", 1), &calls, &received)
	before := calls.Load()
	for _, tc := range []struct {
		name   string
		pin    *plugins.Pin
		source content.BlobSource
		blob   string
		want   error
	}{
		{"unknown blob", pin, blobs, "blob-missing", content.ErrUnverifiedBlob},
		{"not an image", pin, blobs, "blob-pdf", content.ErrInvalid},
		{"text-only space", textOnly, blobs, "blob-photo", content.ErrInvalid},
		{"storage unavailable", pin, stubBlobSource{err: errors.New("database down")}, "blob-photo", pluginhttp.ErrUnavailable},
		{"no storage", pin, nil, "blob-photo", pluginhttp.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ingestor := pluginhttp.Ingestor{Pin: tc.pin, BlobSource: tc.source, Signer: signer}
			if tc.source == nil {
				ingestor.BlobSource = nil
			}
			if _, err := ingestor.EncodeImageQuery(context.Background(), "org-1", space, tc.blob); !errors.Is(err, tc.want) {
				t.Fatalf("EncodeImageQuery = %v, want %v", err, tc.want)
			}
		})
	}
	if calls.Load() != before {
		t.Fatal("a refused image query reached the plugin")
	}

	// The live encoder, and the encoder it resolves for the query-vector
	// cache, sign with the deployment's storage too.
	set, err := plugins.NewPinSet([]*plugins.Pin{pin})
	if err != nil {
		t.Fatal(err)
	}
	live, err := plugins.NewLive("plan-image", set)
	if err != nil {
		t.Fatal(err)
	}
	liveIngestor := pluginhttp.LiveIngestor{Live: live, BlobSource: blobs, Signer: signer}
	if vector, err = liveIngestor.EncodeImageQuery(context.Background(), "org-1", space, "blob-photo"); err != nil || len(vector) != 2 {
		t.Fatalf("live EncodeImageQuery = %v, %v", vector, err)
	}
	resolved, _, err := liveIngestor.ResolveQueryEncoder(context.Background(), space)
	if err != nil || resolved == nil {
		t.Fatalf("ResolveQueryEncoder = %v, %v", resolved, err)
	}
	if vector, err = resolved.EncodeImageQuery(context.Background(), "org-1", space, "blob-photo"); err != nil || len(vector) != 2 {
		t.Fatalf("resolved EncodeImageQuery = %v, %v", vector, err)
	}
}
