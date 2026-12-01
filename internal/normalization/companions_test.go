package normalization_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// companionPlugin answers per pinned plugin through the engine's invocation
// port: the protocol and output checks have their own owner tests.
type companionPlugin struct {
	mu      sync.Mutex
	inputs  map[string][]string
	answers map[string]func() (plugins.NormalizerResponse, error)
}

func (p *companionPlugin) CheckDiscovery(context.Context, *plugins.Pin) error { return nil }
func (p *companionPlugin) Normalize(_ context.Context, pin *plugins.Pin, request []byte, oc plugins.OutputContext) (plugins.NormalizerResponse, error) {
	var req plugins.NormalizerRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return plugins.NormalizerResponse{}, err
	}
	p.mu.Lock()
	p.inputs[pin.Manifest.ID] = append(p.inputs[pin.Manifest.ID], req.Input.BlobID+"|"+oc.Input.BlobID)
	answer := p.answers[pin.Manifest.ID]
	p.mu.Unlock()
	return answer()
}

type blobsByID map[string]content.VerifiedBlob

func (b blobsByID) VerifiedBlob(_ context.Context, _, id string) (content.VerifiedBlob, error) {
	v, ok := b[id]
	if !ok {
		return content.VerifiedBlob{}, content.ErrUnverifiedBlob
	}
	return v, nil
}

type byMediaType map[string]*plugins.Pin

func (r byMediaType) Normalizer(_ context.Context, mediaType string) (*plugins.Pin, plugins.RouteConfig, bool) {
	pin, ok := r[mediaType]
	return pin, plugins.RouteConfig{MediaType: mediaType}, ok
}

func normalizerPin(id string) *plugins.Pin {
	return &plugins.Pin{Manifest: plugins.Manifest{ID: id, Version: "1.0.0", Compatibility: plugins.Compatibility{PluginAPI: ">=0.26.0 <0.27.0"},
		Contributions: plugins.Contributions{Normalizer: &plugins.Normalizer{TimeoutMS: 1000, Retry: plugins.Retry{MaxAttempts: 2}}}}}
}

func blobPart(key, role, id, mediaType string) content.Part {
	return content.Part{Key: key, Role: role, Content: content.Text{Kind: "blob", BlobID: id, MediaType: mediaType}}
}

// The source normalizer describes the Record, the companion is one more Blob
// Part, and only the media facts of the companion's own normalizer are kept,
// under the companion's key. Without them the companion is still published.
func TestCompanionsArePublishedAsBlobPartsWithTheirMediaFacts(t *testing.T) {
	doc := []byte("<item/>")
	pixels := []byte("jpeg pixels")
	thumb := []byte("thumbnail bytes")
	source := content.VerifiedBlob{ID: "blob_doc", MediaType: "application/xml", Blob: content.Blob{Key: "org/doc", SHA256: content.Hash(doc), Size: int64(len(doc))}}
	media := content.VerifiedBlob{ID: "blob_jpg", MediaType: "image/jpeg", Blob: content.Blob{Key: "org/jpg", SHA256: content.Hash(pixels), Size: int64(len(pixels))}}
	describe := func() (plugins.NormalizerResponse, error) {
		return plugins.NormalizerResponse{Manifest: content.Manifest{Parts: []content.Part{
			{Key: "caption", Role: "caption", Content: content.Text{Kind: "text", Text: "Boats at dawn"}},
			blobPart("source", "source", source.ID, source.MediaType)}}}, nil
	}
	image := func() (plugins.NormalizerResponse, error) {
		return plugins.NormalizerResponse{
			Manifest: content.Manifest{Parts: []content.Part{blobPart("image", "image", media.ID, media.MediaType),
				{Key: "title", Role: "title", ParentKey: "image", Content: content.Text{Kind: "text", Text: "embedded title"}}}},
			Extensions:  content.Extensions{"image.facts": {SchemaVersion: "1", Data: map[string]any{"width": 640}}},
			PartMedia:   []content.BlobPartFacts{{PartKey: "image", Width: 640, Height: 480}},
			Derivatives: []plugins.NormalizerDerivative{{PartKey: "image", Kind: "thumbnail", Variant: "small", MediaType: "image/jpeg", Width: 64, Height: 48, SHA256: content.Hash(thumb), Data: thumb}},
		}, nil
	}
	refuse := func() (plugins.NormalizerResponse, error) {
		return plugins.NormalizerResponse{}, &plugins.PluginError{Status: 422, Code: "undecodable", Message: "not an image"}
	}
	retryable := func() (plugins.NormalizerResponse, error) {
		return plugins.NormalizerResponse{}, &plugins.PluginError{Status: 503, Code: "busy", Message: "later", Retryable: true}
	}
	collide := func() (plugins.NormalizerResponse, error) {
		r, _ := describe()
		r.Manifest.Parts = append(r.Manifest.Parts, content.Part{Key: "media", Role: "body", Content: content.Text{Kind: "text", Text: "x"}})
		return r, nil
	}
	bare := content.Part{Key: "media", Role: content.CompanionRole, Content: content.Text{Kind: "blob", BlobID: media.ID, MediaType: media.MediaType, BlobSHA256: media.Blob.SHA256}}
	withFacts := bare
	withFacts.Role = "image"
	for _, tc := range []struct {
		name string
		// image answers the companion; nil leaves image/jpeg unrouted.
		image func() (plugins.NormalizerResponse, error)
		// source answers the source; nil uses describe.
		source        func() (plugins.NormalizerResponse, error)
		runs          int
		wantRetries   int
		wantOutcome   string
		wantFailure   string
		wantPart      content.Part
		wantFacts     []content.BlobPartFacts
		wantProducers []string
	}{
		{name: "routed companion", image: image, runs: 1, wantOutcome: content.OutcomeNormalized, wantPart: withFacts,
			wantFacts: []content.BlobPartFacts{{PartKey: "media", Width: 640, Height: 480}}, wantProducers: []string{"media.normalizer@1.0.0"}},
		{name: "unrouted companion", runs: 1, wantOutcome: content.OutcomeNormalized, wantPart: bare},
		{name: "refused companion", image: refuse, runs: 1, wantOutcome: content.OutcomeNormalized, wantPart: bare},
		{name: "retryable companion until the budget", image: retryable, runs: 2, wantRetries: 1, wantOutcome: content.OutcomeNormalized, wantPart: bare},
		{name: "source Part takes the companion key", image: image, source: collide, runs: 1, wantOutcome: content.OutcomeFailed, wantFailure: normalization.CodeInvalidOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, nil)
			sourcePin, imagePin := normalizerPin("document.normalizer"), normalizerPin("media.normalizer")
			routes := byMediaType{source.MediaType: sourcePin}
			answers := map[string]func() (plugins.NormalizerResponse, error){sourcePin.Manifest.ID: describe}
			if tc.source != nil {
				answers[sourcePin.Manifest.ID] = tc.source
			}
			if tc.image != nil {
				routes[media.MediaType] = imagePin
				answers[imagePin.Manifest.ID] = tc.image
			}
			plugin := &companionPlugin{inputs: map[string][]string{}, answers: answers}
			f.service.Pin, f.service.Plugin = routes, plugin
			f.service.Content.BlobSource = blobsByID{source.ID: source, media.ID: media}
			f.repo.work.Command.Content = content.Text{Kind: "blob", BlobID: source.ID, MediaType: source.MediaType, BlobSHA256: source.Blob.SHA256}
			f.repo.work.Command.Companions = []content.Part{{Key: "media", Role: content.CompanionRole, Content: content.Text{Kind: "blob", BlobID: media.ID, MediaType: media.MediaType, BlobSHA256: media.Blob.SHA256}}}
			retries := 0
			for run := 0; run < tc.runs; run++ {
				if err := f.service.Normalize(context.Background(), "org_a", "receipt_1"); err != nil {
					retries++
				}
			}
			if retries != tc.wantRetries {
				t.Fatalf("%d of %d runs asked for a retry, want %d", retries, tc.runs, tc.wantRetries)
			}
			stored, ok := f.store.saved["version_1"]
			if !ok || stored.Outcome != tc.wantOutcome {
				t.Fatalf("outcome %q (recorded %v), want %q", stored.Outcome, ok, tc.wantOutcome)
			}
			if tc.wantFailure != "" {
				if stored.Failure == nil || stored.Failure.Code != tc.wantFailure {
					t.Fatalf("failure %+v, want %s", stored.Failure, tc.wantFailure)
				}
				return
			}
			var m content.Manifest
			if err := json.Unmarshal(f.blobs.objects[stored.Manifest.Key], &m); err != nil {
				t.Fatal(err)
			}
			keys := []string{}
			for _, p := range m.Parts {
				keys = append(keys, p.Key)
			}
			if !slices.Equal(keys, []string{"caption", "source", "media"}) || m.Parts[2].Key != tc.wantPart.Key || m.Parts[2].Role != tc.wantPart.Role || m.Parts[2].Content != tc.wantPart.Content {
				t.Fatalf("published Parts %v, companion %+v; want caption, source and %+v", keys, m.Parts[len(m.Parts)-1], tc.wantPart)
			}
			if _, leaked := stored.Extensions["image.facts"]; leaked {
				t.Fatal("the companion normalizer's extensions were published; only its media facts may be")
			}
			var facts []content.BlobPartFacts
			var producers []string
			if stored.Media != nil {
				facts = stored.Media.Parts
				for _, d := range stored.Media.Derivatives {
					if d.PartKey != "media" || d.Blob.SHA256 != content.Hash(thumb) || string(f.blobs.objects[d.Blob.Key]) != string(thumb) {
						t.Fatalf("derivative %+v is not the companion's stored thumbnail", d)
					}
					producers = append(producers, d.Producer)
				}
			}
			if !slices.Equal(facts, tc.wantFacts) || !slices.Equal(producers, tc.wantProducers) {
				t.Fatalf("media facts %+v producers %v, want %+v %v", facts, producers, tc.wantFacts, tc.wantProducers)
			}
			if tc.image != nil && !slices.Contains(plugin.inputs[imagePin.Manifest.ID], media.ID+"|"+media.ID) {
				t.Fatalf("the companion normalizer was not given the companion Blob: %v", plugin.inputs)
			}
		})
	}
}

// A companion Blob that is no longer the verified accepted input fails the
// Version like its source Blob would; an optional route's fallback leaves it
// out.
func TestUnverifiedCompanionFailsTheVersion(t *testing.T) {
	unverified := content.Part{Key: "media", Role: content.CompanionRole, Content: content.Text{Kind: "blob", BlobID: "blob_md", MediaType: "image/jpeg", BlobSHA256: "other"}}
	f := setup(t, func(int) (int, any) { return 200, textParts("Title") })
	f.repo.work.Command.Companions = []content.Part{unverified}
	if err := f.service.Normalize(context.Background(), "org_a", "receipt_1"); err != nil {
		t.Fatal(err)
	}
	if stored := f.store.saved["version_1"]; stored.Failure == nil || stored.Failure.Code != normalization.CodeInputUnverified {
		t.Fatalf("outcome %+v, want %s", stored, normalization.CodeInputUnverified)
	}
	g := optionalSetup(t, func(int) (int, any) { return 200, textParts("Title") })
	g.repo.work.Command.Companions = []content.Part{unverified}
	if err := g.service.Normalize(context.Background(), "org_a", "receipt_1"); err != nil {
		t.Fatal(err)
	}
	fallback := g.store.saved["version_1"]
	var m content.Manifest
	if err := json.Unmarshal(g.blobs.objects[fallback.Manifest.Key], &m); err != nil || fallback.Outcome != content.OutcomeFallback || fallback.Failure == nil || fallback.Failure.Code != normalization.CodeInputUnverified || len(m.Parts) != 1 || m.Parts[0].Role != "body" {
		t.Fatalf("fallback %+v publishes %+v (%v); want only the body", fallback, m.Parts, err)
	}
}
