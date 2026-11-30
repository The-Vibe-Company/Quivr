package weaviate

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// modalityDocument is one Version whose segments address text, a labelled
// image crop and a video keyframe, with a vector for each segment.
func modalityDocument(t *testing.T, g content.Generation) retrieval.DocumentProjection {
	t.Helper()
	d := batchDocuments(t, g, 1, 3, 4, 1)[0]
	segments := d.Segmentation.Segments
	segments[1].Derivation.Region = &content.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 0.5, Height: 0.5, Label: "visual_crop_tl"}
	segments[2].Derivation.Modality = content.ModalityVideo
	segments[2].Derivation.Temporal = &content.TemporalAnchor{Unit: content.TemporalUnit, StartMS: 1000, EndMS: 1000}
	return d
}

// A modality-projected generation writes each segment's inferred modality and
// image region label on its object, the sorted distinct modalities on the
// item anchor, and keeps them on the enriched objects either publication path
// leaves. A generation built before modalities writes none, so its objects
// keep their bytes.
func TestModalityProjection(t *testing.T) {
	ctx := context.Background()
	for _, item := range []bool{true, false} {
		g := batchGeneration(item)
		g.ModalityProjected = true
		docs := []retrieval.DocumentProjection{modalityDocument(t, g)}
		reference := newFakeWeaviate()
		if err := publishEach(ctx, reference.store(), g, docs); err != nil {
			t.Fatal(err)
		}
		batched := newFakeWeaviate()
		if err := batched.store().PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
			t.Fatal(err)
		}
		sameSnapshots(t, batched.snapshot(t), reference.snapshot(t))
		got := map[string][]string{}
		regions := map[string]string{}
		for _, object := range batched.objects {
			if label := object.props[regionLabelProperty]; label != nil {
				regions[object.props["segmentId"].GetTextValue()] = label.GetTextValue()
			}
			kind := object.props[itemKind].GetTextValue()
			switch {
			case kind == "item":
				got["item"] = propertyText(object.props[modalitiesProperty])
			case len(object.message.GetVectors()) > 0:
				segment := object.props["segmentId"].GetTextValue()
				got[segment] = propertyText(object.props[modalityProperty])
			case object.props[modalitiesProperty] != nil:
				t.Fatalf("item=%t: %s object carries item modalities", item, kind)
			}
		}
		want := map[string][]string{
			"segment-000-0": {"text"},
			"segment-000-1": {"image"},
			"segment-000-2": {"video"},
		}
		if item {
			want["item"] = []string{"image", "text", "video"}
		}
		for key, values := range want {
			if !slices.Equal(got[key], values) {
				t.Errorf("item=%t: %s modality=%v, want %v (all %v)", item, key, got[key], values, got)
			}
		}
		if len(got) != len(want) {
			t.Errorf("item=%t: modality objects=%v, want %v", item, got, want)
		}
		if want := map[string]string{"segment-000-1": "visual_crop_tl"}; !maps.Equal(regions, want) {
			t.Errorf("item=%t: region labels=%v, want %v", item, regions, want)
		}

		g.ModalityProjected = false
		legacy := newFakeWeaviate()
		if err := legacy.store().PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
			t.Fatal(err)
		}
		for _, object := range legacy.objects {
			if object.props[modalityProperty] != nil || object.props[modalitiesProperty] != nil || object.props[regionLabelProperty] != nil {
				t.Fatalf("item=%t: generation before modalities wrote %v", item, object.props)
			}
		}
	}
}

// A replay over objects a previous binary wrote without modalities in a
// modality-projected generation verifies them in place: their immutable
// anchors keep their bytes instead of failing as a mismatch.
func TestModalityReplayToleratesObjectsWithoutModality(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(true)
	d := modalityDocument(t, g)
	f := newFakeWeaviate()
	s := f.store()
	if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
		t.Fatal(err)
	}
	before := f.snapshot(t)
	g.ModalityProjected = true
	if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
		t.Fatalf("replay over objects without modalities: %v", err)
	}
	sameSnapshots(t, f.snapshot(t), before)
}

// The modality filter reaches every object kind a search ranks, under the
// property that kind carries, in both the GraphQL and gRPC encodings; a route
// whose generation predates modalities refuses it.
func TestModalityFilterWhere(t *testing.T) {
	ctx := context.Background()
	s := newFakeWeaviate().store()
	g := content.Generation{ID: "generation", Collection: "ModalitySearch", ItemKeywordsProjected: true, ModalityProjected: true}
	routes := []retrieval.Route{{CorpusID: "corpus", Generation: g}}
	scope := corpus.Scope{Organization: batchOrg}
	q := retrieval.Request{Modalities: []string{"image", "video"}}
	for kind, property := range map[string]string{"item": modalitiesProperty, "passage": modalityProperty, "vector": modalityProperty} {
		where, err := s.itemWhere(ctx, routes, scope, q, kind)
		if err != nil {
			t.Fatal(err)
		}
		graphql := `{path:["` + property + `"],operator:ContainsAny,valueText:["image","video"]}`
		if text := where.String(); !strings.Contains(text, graphql) {
			t.Errorf("%s GraphQL where lacks %s: %s", kind, graphql, text)
		}
		if !protoHasContainsAny(where.proto(), property, q.Modalities) {
			t.Errorf("%s gRPC where lacks %s ContainsAny %v: %v", kind, property, q.Modalities, where.proto())
		}
		unfiltered, err := s.itemWhere(ctx, routes, scope, retrieval.Request{}, kind)
		if err != nil || strings.Contains(unfiltered.String(), property) {
			t.Errorf("%s where without modalities = %s, %v", kind, unfiltered.String(), err)
		}
		legacy := []retrieval.Route{{CorpusID: "corpus", Generation: content.Generation{ID: "legacy", Collection: "ModalitySearch", ItemKeywordsProjected: true}}}
		if _, err := s.itemWhere(ctx, legacy, scope, q, kind); !errors.Is(err, retrieval.ErrModalityFilterUnavailable) {
			t.Errorf("%s where on a generation before modalities: %v", kind, err)
		}
	}
}

// Passage search over a generation without item keywords filters its
// segment objects on their modality before ranking.
func TestLegacySearchFiltersModality(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(false)
	g.ModalityProjected = true
	f := newFakeWeaviate()
	s := f.store()
	d := modalityDocument(t, g)
	if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
		t.Fatal(err)
	}
	search := func(g content.Generation, modalities ...string) ([]string, error) {
		candidates, err := s.Search(ctx, []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: batchOrg}, retrieval.Request{Query: "passage", Mode: "lexical", Modalities: modalities})
		var ids []string
		for _, c := range candidates {
			ids = append(ids, c.SegmentID)
		}
		slices.Sort(ids)
		return ids, err
	}
	if got, err := search(g, "image", "video"); err != nil || !slices.Equal(got, []string{"segment-000-1", "segment-000-2"}) {
		t.Fatalf("image or video search = %v, %v", got, err)
	}
	if got, err := search(g); err != nil || len(got) != 3 {
		t.Fatalf("unfiltered search = %v, %v", got, err)
	}
	g.ModalityProjected = false
	if _, err := search(g, "image"); !errors.Is(err, retrieval.ErrModalityFilterUnavailable) {
		t.Fatalf("search on a generation before modalities: %v", err)
	}
}

// A region filter applies before ranking: an exclusion drops labelled crops
// and keeps objects without a label (text, or written before labels), an
// inclusion keeps only matching labels, and no labels leave the query as it
// was. Segment and vector objects carry the label; item anchors are never
// filtered on it.
func TestRegionFilterAppliesBeforeRanking(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(false)
	g.ModalityProjected = true
	f := newFakeWeaviate()
	s := f.store()
	d := modalityDocument(t, g)
	if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
		t.Fatal(err)
	}
	routes := []retrieval.Route{{CorpusID: "corpus", Generation: g}}
	scope := corpus.Scope{Organization: batchOrg}
	search := func(include, exclude []string) []string {
		t.Helper()
		candidates, err := s.Search(ctx, routes, scope, retrieval.Request{Query: "passage", Mode: "lexical", RegionLabels: include, ExcludeRegionLabels: exclude})
		if err != nil {
			t.Fatalf("search including %v excluding %v: %v", include, exclude, err)
		}
		var ids []string
		for _, c := range candidates {
			ids = append(ids, c.SegmentID)
		}
		slices.Sort(ids)
		return ids
	}
	crops := []string{"visual_crop_tl", "visual_crop_br"}
	if got := search(nil, crops); !slices.Equal(got, []string{"segment-000-0", "segment-000-2"}) {
		t.Errorf("search excluding crops = %v, want the unlabelled text and video segments", got)
	}
	if got := search(crops[:1], nil); !slices.Equal(got, []string{"segment-000-1"}) {
		t.Errorf("search including visual_crop_tl = %v, want only the crop", got)
	}
	if got := search(nil, nil); len(got) != 3 {
		t.Errorf("search without labels = %v, want every segment", got)
	}

	unified := content.Generation{ID: "generation", Collection: "RegionSearch", ItemKeywordsProjected: true}
	unifiedRoutes := []retrieval.Route{{CorpusID: "corpus", Generation: unified}}
	q := retrieval.Request{RegionLabels: []string{"visual_full"}, ExcludeRegionLabels: crops}
	for _, kind := range []string{"item", "passage", "vector"} {
		where, err := s.itemWhere(ctx, unifiedRoutes, scope, q, kind)
		if err != nil {
			t.Fatalf("%s where on a generation without labels: %v", kind, err)
		}
		text := where.String()
		wants := []string{`{path:["regionLabel"],operator:ContainsAny,valueText:["visual_full"]}`}
		for _, label := range crops {
			wants = append(wants, `{path:["regionLabel"],operator:NotEqual,valueText:"`+label+`"}`)
		}
		for _, want := range wants {
			if has := strings.Contains(text, want); has == (kind == "item") {
				t.Errorf("%s where contains %s = %t: %s", kind, want, has, text)
			}
		}
		unfiltered, err := s.itemWhere(ctx, unifiedRoutes, scope, retrieval.Request{}, kind)
		if err != nil || strings.Contains(unfiltered.String(), regionLabelProperty) {
			t.Errorf("%s where without labels = %s, %v", kind, unfiltered.String(), err)
		}
	}
}

func protoHasContainsAny(f *pb.Filters, property string, values []string) bool {
	if f == nil {
		return false
	}
	if f.GetOperator() == pb.Filters_OPERATOR_CONTAINS_ANY && f.GetTarget().GetProperty() == property && slices.Equal(f.GetValueTextArray().GetValues(), values) {
		return true
	}
	return slices.ContainsFunc(f.GetFilters(), func(child *pb.Filters) bool { return protoHasContainsAny(child, property, values) })
}
