package weaviate_test

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Replay the actual segment_and_embed response for a captioned photo with
// quads_70 and joint vectors enabled, and newsroom-retrieve's visual leg for
// visual_regions ["full","joint"]. Use synthetic vectors to isolate selection
// from model scores and put the unselected segments closest to the query.
func TestVisualRegionsFullAndJointOnMultimodalSegments(t *testing.T) {
	f := newAttachFixture(t)
	f.gen.ModalityProjected = true

	raw, err := os.ReadFile("testdata/multimodal-visual-regions.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		plugins.IngestionAnswer
		VisualRequest plugins.CandidateRequest `json:"visual_request"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}

	seg := content.Segmentation{ID: "seg-photo", VersionID: "version-photo"}
	var embeddings []content.EmbeddingData
	query := unitVector(1)
	for n, segment := range fixture.Segments {
		id := "segment-" + strconv.Itoa(n)
		vector := query
		derivation := content.SegmentDerivation{Modality: segment.Modality}
		if segment.Region != nil {
			region := content.ImageRegion(*segment.Region)
			derivation.Region = &region
			if region.Label == "" || region.Label == "joint" {
				vector = unitVector(n + 2)
			}
		}
		seg.Segments = append(seg.Segments, content.Segment{
			ID: id, PartKey: segment.PartKey, Text: "A lighthouse on a rocky shore.", Derivation: derivation,
		})
		embeddings = append(embeddings, f.embedding(f.gen, id, vector))
	}
	f.publish(f.gen, seg)
	if err := f.store.PublishEmbeddings(f.ctx, f.gen, f.org, embeddings); err != nil {
		t.Fatal(err)
	}

	leg := fixture.VisualRequest
	candidates, err := f.store.Search(f.ctx,
		[]retrieval.Route{{CorpusID: f.corpusID, Generation: f.gen}},
		corpus.Scope{Organization: f.org, Corpora: []string{"*"}},
		retrieval.Request{
			Query: leg.QueryText, Mode: "semantic", Space: f.gen.SpaceID, Vector: query, K: 2,
			Modalities: leg.Filter.Modalities, RegionLabels: leg.Filter.RegionLabels,
		})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		ids = append(ids, candidate.SegmentID)
	}
	slices.Sort(ids)
	if want := []string{"segment-1", "segment-6"}; !slices.Equal(ids, want) {
		t.Fatalf("visual leg returned %v, want %v (whole frame and joint)", ids, want)
	}
}
