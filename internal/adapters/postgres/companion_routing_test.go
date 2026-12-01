package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func TestCompanionIngestionRoutesToImageSpace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := scratchDatabase(t, ctx)
	const (
		docType    = "application/vnd.iptc.g2.newsitem+xml"
		imageSpace = "example.image.primary@1"
		textSpace  = "example.text.primary@1"
	)
	ring, err := plugins.NewSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	signing, err := json.Marshal(map[string]plugins.SigningKeys{"example.document": ring, "example.image": ring, "example.text": ring})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(plugins.EnvSigningKeys, string(signing))
	document, _ := normalizerServer(t, "example.document", "0.25.0", docType, func(in plugins.NormalizerInput) plugins.NormalizerResponse {
		return plugins.NormalizerResponse{Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
			{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "A lighthouse"}},
			{Key: "source", Role: "source", Content: content.Text{Kind: "blob", BlobID: in.BlobID, MediaType: in.MediaType}},
		}}}
	})
	image := companionRouteIngestor(t, "image")
	words := companionRouteIngestor(t, "text")
	pins, err := plugins.NewPinSet([]*plugins.Pin{document, image, words})
	if err != nil {
		t.Fatal(err)
	}
	if err = pins.ConfigureIngestion(plugins.IngestionRouting{
		Default: "example.text", Routes: map[string]string{"image/jpeg": "example.image"},
		Evaluation: map[string][]string{"image/jpeg": {"example.text"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err = app.BootstrapDatabase(ctx, pool, app.Config{}.DeploymentSpaces(pins)); err != nil {
		t.Fatal(err)
	}
	pluginStore := postgres.PluginStore{Pool: pool}
	_, err = pluginStore.ApplyConfiguration(ctx, registry.FromPins(pins))
	if err != nil {
		t.Fatal(err)
	}
	plan, members, err := pluginStore.ActiveMembers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pins, _, err = registry.Resolve(plan.Roles, members)
	if err != nil {
		t.Fatal(err)
	}
	live, err := plugins.NewLive(plan.ID, pins)
	if err != nil {
		t.Fatal(err)
	}
	scope := corpus.Scope{Organization: "companion-routing", Actions: []string{"corpora:write", "content:write", "content:read", "search:query"}, Corpora: []string{"*"}}
	c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "photos", Name: "Photos"})
	if err != nil {
		t.Fatal(err)
	}
	objects := &objectMemory{objects: map[string][]byte{
		"uploads/document": []byte("<newsItem/>"),
		"uploads/photo":    {0xff, 0xd8, 0xff, 0xd9},
	}}
	doc := content.VerifiedBlob{ID: "blob_document", MediaType: docType, Blob: content.Blob{Key: "uploads/document"}}
	photo := content.VerifiedBlob{ID: "blob_photo", MediaType: "image/jpeg", Blob: content.Blob{Key: "uploads/photo"}}
	blobs := verifiedBlobs{}
	for _, b := range []content.VerifiedBlob{doc, photo} {
		raw := objects.objects[b.Blob.Key]
		b.Blob.SHA256, b.Blob.Size = content.Hash(raw), int64(len(raw))
		blobs[b.ID] = b
		if _, err := pool.Exec(ctx, `INSERT INTO verified_blobs(organization,blob_id,object_key,sha256,byte_length,media_type) VALUES($1,$2,$3,$4,$5,$6)`,
			scope.Organization, b.ID, b.Blob.Key, b.Blob.SHA256, b.Blob.Size, b.MediaType); err != nil {
			t.Fatal(err)
		}
	}
	store := contentStores(pool)
	contents := content.Service{Corpora: postgres.Store{Pool: pool}, Submissions: store, Receipts: store, RecordStore: store, Versions: store,
		Materialization: store, Catalog: store, Baseline: store, Embeddings: store, Blobs: objects, BlobSource: blobs,
		Routes: live, Normalizations: store, Relations: store, Parts: store, Streams: objects, Supersession: store}
	normalizer := normalization.Service{Content: contents, Store: store, Signer: staticSigner{}, Plugin: pluginhttp.Normalizer{}, Pin: live}
	publication := &rebuildPublication{}
	index := retrieval.Service{Content: contents, Routing: store, Projection: publication}
	processor := processing.Service{Content: contents, Normalizer: normalizer, Routing: store, Retrieval: index, Enrichment: index,
		Plugin: &processing.PluginDeriver{Content: contents, Plugin: pluginhttp.LiveIngestor{Live: live, BlobSource: blobs, Signer: staticSigner{}}}}

	g, err := store.Generation(ctx, scope.Organization, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	const split = `{"default":"example.text","routes":{"image/jpeg":"example.image"}}`
	setRoute := func(route string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE projection_generations SET ingestion_routing=$2,coverage_routed=true WHERE id=$1`, g.ID, route); err != nil {
			t.Fatal(err)
		}
	}
	setRoute(split)
	pinReceipt := func(id string) context.Context {
		t.Helper()
		pinned, stopped, owner, err := pluginStore.PinWork(ctx, plugins.WorkIngestion, scope.Organization, id, plan.ID)
		if err != nil {
			t.Fatal(err)
		}
		work, err := live.Pin(ctx, plugins.Work{Kind: plugins.WorkIngestion, Organization: scope.Organization, ID: id, Plan: pinned,
			Stopped: stopped, IngestionRegistration: owner, BindIngestion: func(ctx context.Context, owner string) error {
				return pluginStore.BindIngestionWork(ctx, plugins.WorkIngestion, scope.Organization, id, owner)
			}}, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		return work
	}
	companion := content.Part{Key: "media", Role: content.CompanionRole, Content: content.Text{Kind: "blob", BlobID: photo.ID, MediaType: photo.MediaType}}
	accept := func(key string, companions []content.Part) content.Receipt {
		t.Helper()
		r, err := contents.Accept(ctx, scope, content.Command{Key: key,
			Source:  content.Source{CorpusID: c.ID, Namespace: "wire", RecordKey: key},
			Content: content.Text{Kind: "blob", BlobID: doc.ID, MediaType: docType}, Companions: companions})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	var pairedVersion string
	for _, tc := range []struct {
		name, space, part, modality string
		companions                  []content.Part
	}{
		{name: "paired", space: imageSpace, part: "media", modality: "image", companions: []content.Part{companion}},
		{name: "unpaired", space: textSpace, part: "body", modality: "text"},
	} {
		r := accept(tc.name, tc.companions)
		if err = processor.Normalize(pinReceipt(r.ID), scope.Organization, r.ID); err != nil {
			t.Fatalf("%s normalize: %v", tc.name, err)
		}
		if err = processor.Run(pinReceipt(r.ID), scope.Organization, r.ID); err != nil {
			t.Fatalf("%s baseline: %v", tc.name, err)
		}
		if err = processor.Enrich(pinReceipt(r.ID), scope.Organization, r.ID); err != nil {
			t.Fatalf("%s enrich: %v", tc.name, err)
		}
		seg := publication.segmentation
		if len(seg.Segments) != 1 || seg.Segments[0].PartKey != tc.part || seg.Segments[0].Derivation.InferredModality() != tc.modality {
			t.Fatalf("%s: got %+v, want one %s segment on %s", tc.name, seg.Segments, tc.modality, tc.part)
		}
		if tc.name == "paired" {
			pairedVersion = seg.VersionID
		}
		h, err := hydrateOne(ctx, store, scope, content.Candidate{SegmentID: seg.Segments[0].ID, GenerationID: g.ID})
		if err != nil || h.EmbeddingID == "" || h.SpaceID != tc.space {
			t.Fatalf("%s: hydrated %+v (%v), want an embedding in %s", tc.name, h, err, tc.space)
		}
	}
	jobs, err := store.ClaimIngestionEvaluations(ctx, 10)
	if err != nil || len(jobs) != 1 || jobs[0].PluginID != "example.text" || jobs[0].VersionID != pairedVersion {
		t.Fatalf("JPEG route evaluation jobs: %+v (%v), want only the paired Version's text evaluation", jobs, err)
	}

	// Simulate a receipt whose source baseline finished under the previous
	// binary. Its durable owner must drain, and the serving job then takes
	// over with the companion owner. Retain the baseline during the handoff.
	setRoute(`{"default":"example.text"}`)
	previous := processor
	previous.Plugin = &processing.PluginDeriver{Content: contents, Plugin: pluginhttp.Ingestor{Pin: pins.Ingestion()}}
	legacyBaseline := func(key string) (content.Receipt, content.Segmentation) {
		t.Helper()
		r := accept(key, []content.Part{companion})
		pinReceipt(r.ID)
		if err = pluginStore.BindIngestionWork(ctx, plugins.WorkIngestion, scope.Organization, r.ID, pins.Ingestion().Registration); err != nil {
			t.Fatal(err)
		}
		if err = previous.Normalize(pinReceipt(r.ID), scope.Organization, r.ID); err != nil {
			t.Fatal(err)
		}
		if err = previous.Run(pinReceipt(r.ID), scope.Organization, r.ID); err != nil {
			t.Fatal(err)
		}
		seg := publication.segmentation
		if len(seg.Segments) != 1 || seg.Segments[0].PartKey != "body" {
			t.Fatalf("setup: previous binary did not publish text: %+v", seg)
		}
		return r, seg
	}
	old, oldSeg := legacyBaseline("before-upgrade")
	legacy, legacySeg := legacyBaseline("before-upgrade-with-evaluation")
	seedEvaluation := func(receipt string) content.Segmentation {
		t.Helper()
		version, err := contents.ProcessingVersion(ctx, scope.Organization, receipt)
		if err != nil {
			t.Fatal(err)
		}
		seg, data, err := processor.Plugin.FillIndependent(ctx, scope.Organization, c.ID, version, []string{imageSpace})
		if err != nil || len(data) != 1 {
			t.Fatalf("setup: create an evaluation projection for receipt %s: %+v (%v)", receipt, data, err)
		}
		if err = store.CoverEvaluation(ctx, scope.Organization, g, seg, []content.Embedding{data[0].Artifact}); err != nil {
			t.Fatal(err)
		}
		return seg
	}
	seedEvaluation(old.ID)
	evaluationSeg := seedEvaluation(legacy.ID)
	if _, err = pool.Exec(ctx, `UPDATE projection_coverage SET companion_route_projected=false WHERE organization=$1 AND version_id=ANY($2)`,
		scope.Organization, []string{oldSeg.VersionID, legacySeg.VersionID}); err != nil {
		t.Fatal(err)
	}
	setRoute(split)
	if hit, err := hydrateOne(ctx, store, scope, content.Candidate{SegmentID: oldSeg.Segments[0].ID, GenerationID: g.ID}); err != nil || hit.VersionID != oldSeg.VersionID {
		t.Fatalf("prior text coverage disappeared during upgrade: %+v (%v)", hit, err)
	}
	legacyCandidates := []content.Candidate{{SegmentID: legacySeg.Segments[0].ID, GenerationID: g.ID}, {SegmentID: evaluationSeg.Segments[0].ID, GenerationID: g.ID}}
	legacyHits, err := store.Hydrate(ctx, scope, legacyCandidates)
	if err != nil || len(legacyHits) != 1 || legacyHits[0].VersionID != legacySeg.VersionID {
		t.Fatalf("old evaluation coverage hid or replaced the prior text result: %+v (%v)", legacyHits, err)
	}
	if err = processor.Enrich(pinReceipt(old.ID), scope.Organization, old.ID); err != nil {
		t.Fatalf("resume pinned receipt: %v", err)
	}
	serving, err := store.ClaimServingProjections(ctx, 10)
	if err != nil || len(serving) != 1 || serving[0].VersionID != oldSeg.VersionID || serving[0].PluginID != "example.image" {
		t.Fatalf("serving handoff: %+v (%v), want the previous Version's image job", serving, err)
	}
	evaluator := processing.Evaluator{Store: store, Serving: store, Content: contents, Plugin: processor.Plugin, Projection: publication}
	if err = evaluator.RunServing(ctx, scope.Organization, serving[0].ID); err != nil {
		t.Fatal(err)
	}
	newSeg := publication.segmentation
	if len(newSeg.Segments) != 1 || newSeg.Segments[0].Derivation.InferredModality() != "image" {
		t.Fatalf("serving handoff did not publish an image segment: %+v", newSeg)
	}
	candidates := []content.Candidate{{SegmentID: oldSeg.Segments[0].ID, GenerationID: g.ID}, {SegmentID: newSeg.Segments[0].ID, GenerationID: g.ID}}
	hits, err := store.Hydrate(ctx, scope, candidates)
	// Hydrate keys hits by their original candidate index.
	imageHit, found := hits[1]
	if err != nil || len(hits) != 1 || !found || imageHit.SpaceID != imageSpace || imageHit.EmbeddingID == "" {
		t.Fatalf("serving handoff coverage: %+v (%v), want only the image projection", hits, err)
	}
}

func companionRouteIngestor(t *testing.T, modality string) *plugins.Pin {
	t.Helper()
	id := "example." + modality
	space := id + ".primary"
	var pin *plugins.Pin
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/discovery" {
			_ = json.NewEncoder(w).Encode(map[string]any{"plugin_api": "0.20.0", "plugin": map[string]any{"id": id, "version": "1.0.0"}, "manifest_digest": pin.ManifestDigest, "contributions": []string{"ingestion"}})
			return
		}
		var req plugins.SegmentAndEmbedRequest
		if r.URL.Path != plugins.SegmentAndEmbedRoute || json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		segment := plugins.IngestionSegment{PartKey: "body", End: 12, Vectors: map[string][]float32{}}
		if modality == "image" {
			if !slices.ContainsFunc(req.BlobParts, func(p plugins.IngestionBlobPart) bool {
				return p.Key == "media" && p.MediaType == "image/jpeg" && p.BlobID == "blob_photo" && p.Reference.Kind == "signed_url"
			}) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			segment.PartKey, segment.End = "media", 0
			segment.Region = &plugins.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1, ImageWidth: 1, ImageHeight: 1}
		}
		for _, key := range req.Spaces {
			segment.Vectors[key] = []float32{1, 0}
		}
		_ = json.NewEncoder(w).Encode(plugins.IngestionAnswer{Segments: []plugins.IngestionSegment{segment}})
	}))
	t.Cleanup(server.Close)
	manifest := fmt.Sprintf(`id: %s
version: 1.0.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: ">=0.20.0 <0.21.0"
contributions:
  ingestion:
    spaces:
      %s:
        version: "1"
        model: example/fixture
        dimensions: 2
        metric: cosine
        indexes: [%s]
        query_modalities: [text]
`, id, space, modality)
	var err error
	pin, err = plugins.LoadPinManifest([]byte(manifest), id, plugins.PinConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return pin
}
