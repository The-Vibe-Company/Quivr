package processing_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/processing"
)

const photoSpace = "example.photo.multimodal@1"

// imageItemOwner is a paged, segments-only owner that reads image Blob Parts
// when images is set. It answers one segment per text Part and one
// full-frame segment per image Blob Part, and records the spaces of each
// whole-item call.
type imageItemOwner struct {
	images    bool
	stage1    error
	calls     [][]string
	pageCalls int
	// maxResponse is the owner's answer bound; zero is unbounded.
	maxResponse int
}

func (o *imageItemOwner) Descriptor() processing.IngestionDescriptor {
	return processing.IngestionDescriptor{Recipe: "plugin:example.photo@1", Producer: "plugin:example.photo@1", Paged: true, SegmentsOnly: true, Images: o.images, MaxResponseBytes: o.maxResponse,
		Spaces: []string{photoSpace}, VectorSpaces: map[string]content.VectorSpace{
			photoSpace: {ID: photoSpace, Dimensions: 2, Manifest: json.RawMessage(`{"space":"example.photo.multimodal"}`)},
		}}
}

func (o *imageItemOwner) segment(s content.SegmentInput, spaces []string) processing.PluginSegment {
	vectors := map[string][]float32{}
	for _, space := range spaces {
		vectors[space] = []float32{1, 0}
	}
	return processing.PluginSegment{SegmentInput: s, Vectors: vectors}
}

func (o *imageItemOwner) SegmentAndEmbed(_ context.Context, _, _ string, v content.Version, spaces []string) ([]processing.PluginSegment, error) {
	o.calls = append(o.calls, slices.Clone(spaces))
	if len(spaces) == 0 && o.stage1 != nil {
		return nil, o.stage1
	}
	var out []processing.PluginSegment
	for _, part := range v.Manifest.Parts {
		switch {
		case part.Content.Kind == "text":
			out = append(out, o.segment(content.SegmentInput{PartKey: part.Key, End: len([]rune(part.Content.Text)), Modality: "text"}, spaces))
		case o.images:
			out = append(out, o.segment(content.SegmentInput{PartKey: part.Key, Modality: "image",
				Region: &content.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1}}, spaces))
		}
	}
	return out, nil
}

// SegmentAndEmbedPage pages one text Part at a time; pages never carry a
// Blob Part.
func (o *imageItemOwner) SegmentAndEmbedPage(_ context.Context, _, _ string, v content.Version, spaces []string, cursor json.RawMessage) (processing.PluginPage, error) {
	o.pageCalls++
	var texts []content.Part
	for _, part := range v.Manifest.Parts {
		if part.Content.Kind == "text" {
			texts = append(texts, part)
		}
	}
	n := 0
	if len(cursor) > 0 {
		_ = json.Unmarshal(cursor, &n)
	}
	page := processing.PluginPage{Segments: []processing.PluginSegment{o.segment(content.SegmentInput{PartKey: texts[n].Key, End: len([]rune(texts[n].Content.Text))}, spaces)}}
	if n+1 < len(texts) {
		page.Next, _ = json.Marshal(n + 1)
	}
	return page, nil
}

type pagedSegmentationStore struct {
	*lexicalMemoryBaseline
	pages map[int]content.IngestionPage
}

func (s *pagedSegmentationStore) IngestionPage(_ context.Context, _, _, _, _ string, n int) (content.IngestionPage, bool, error) {
	p, ok := s.pages[n]
	return p, ok, nil
}
func (s *pagedSegmentationStore) SaveIngestionPage(_ context.Context, _, _, _, _ string, n int, p content.IngestionPage) (content.IngestionPage, error) {
	s.pages[n] = p
	return p, nil
}
func (s *pagedSegmentationStore) DeleteIngestionPages(context.Context, string, string, string, string) error {
	clear(s.pages)
	return nil
}

// Stage 1 of a Version with image Blob Parts on a paged owner that reads
// them: the baseline asks for segments only (spaces: []) in one whole-item
// call, its caption and metadata Parts included, and stores no vector, so the
// Version is searchable by keyword at once. Stage 2 embeds the same segments.
// Text Versions, and image Versions on an owner that cannot read images,
// keep the vectors-first baseline.
func TestBaselineSegmentsImageVersionsBeforeTheirVectors(t *testing.T) {
	photo := content.Version{ID: "photo", RecordID: "record", Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
		{Key: "image", Role: "image", Content: content.Text{Kind: "blob", BlobID: "blob-1", MediaType: "image/jpeg", BlobSHA256: strings.Repeat("a", 64)}},
		{Key: "caption", ParentKey: "image", Role: "caption", Content: content.Text{Kind: "text", Text: "Boats moored along the harbour wall."}},
		{Key: "metadata", ParentKey: "image", Role: "metadata", Content: content.Text{Kind: "text", Text: "Keywords: harbour, boats"}},
	}}}
	article := content.Version{ID: "article", RecordID: "record", Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
		{Key: "headline", Role: "title", Content: content.Text{Kind: "text", Text: "Harbour reopens"}},
		{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "The harbour reopened on Monday."}},
	}}}
	stage1Limit := errors.Join(content.Refused("too large"), &plugins.PluginError{Code: "segmentation_limit"})
	for _, tc := range []struct {
		name      string
		v         content.Version
		owner     *imageItemOwner
		calls     [][]string
		pages     int
		segments  int
		vectorFst bool
	}{
		{name: "image Version is searchable before its vectors", v: photo, owner: &imageItemOwner{images: true}, calls: [][]string{{}}, segments: 3},
		{name: "text Version waits for vectors", v: article, owner: &imageItemOwner{images: true}, calls: [][]string{{photoSpace}}, segments: 2, vectorFst: true},
		{name: "owner without images keeps paging", v: photo, owner: &imageItemOwner{}, pages: 2, segments: 2, vectorFst: true},
		// Three segments with 2-dimension vectors are estimated at about 3 KiB.
		{name: "answer with vectors may not fit", v: photo, owner: &imageItemOwner{images: true, maxResponse: 3000}, calls: [][]string{{}, {photoSpace}}, segments: 3, vectorFst: true},
		{name: "answer with vectors fits", v: photo, owner: &imageItemOwner{images: true, maxResponse: 4000}, calls: [][]string{{}}, segments: 3},
		{name: "whole-item refusal keeps vectors first", v: photo, owner: &imageItemOwner{images: true, stage1: stage1Limit}, calls: [][]string{{}, {photoSpace}}, segments: 3, vectorFst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := &pagedSegmentationStore{lexicalMemoryBaseline: &lexicalMemoryBaseline{stored: map[string]content.Segmentation{}}, pages: map[int]content.IngestionPage{}}
			artifacts := &memoryArtifacts{byDerivation: map[string]content.Embedding{}, blobs: map[string][]byte{}}
			d := processing.PluginDeriver{Content: content.Service{Baseline: baseline, Embeddings: artifacts, Blobs: artifacts}, Plugin: tc.owner}
			g := content.Generation{SpaceID: photoSpace}
			seg, err := d.Segment(t.Context(), "org", "corpus", tc.v, g)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.EqualFunc(tc.owner.calls, tc.calls, slices.Equal) || tc.owner.pageCalls != tc.pages {
				t.Fatalf("whole calls %v and %d pages; want %v and %d", tc.owner.calls, tc.owner.pageCalls, tc.calls, tc.pages)
			}
			if len(seg.Segments) != tc.segments || (len(artifacts.byDerivation) > 0) != tc.vectorFst {
				t.Fatalf("%d segments with %d vectors stored", len(seg.Segments), len(artifacts.byDerivation))
			}
			if tc.vectorFst {
				return
			}
			var keys []string
			for _, s := range seg.Segments {
				keys = append(keys, s.PartKey+"/"+s.Derivation.Modality)
			}
			if strings.Join(keys, ",") != "image/image,caption/text,metadata/text" {
				t.Fatalf("stage 1 segments %v", keys)
			}
			// A stored segmentation is the baseline: no further call.
			if again, err := d.Segment(t.Context(), "org", "corpus", tc.v, g); err != nil || again.ID != seg.ID || len(tc.owner.calls) != 1 {
				t.Fatalf("repeat baseline %v made %d calls", err, len(tc.owner.calls))
			}
			// Stage 2 embeds the stored segments in one whole-item call.
			enriched, data, err := d.Derive(t.Context(), "org", "corpus", tc.v, g)
			if err != nil || enriched.ID != seg.ID || len(data) != len(seg.Segments) || tc.owner.pageCalls != 0 ||
				!slices.EqualFunc(tc.owner.calls, [][]string{{}, {photoSpace}}, slices.Equal) {
				t.Fatalf("stage 2 %v: %d vectors, calls %v, %d pages", err, len(data), tc.owner.calls, tc.owner.pageCalls)
			}
		})
	}
}
