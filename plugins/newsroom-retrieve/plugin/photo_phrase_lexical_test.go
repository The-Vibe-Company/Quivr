package plugin

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestPhotoPhraseLexicalRanking(t *testing.T) {
	const enabled = `{"photo_phrase_lexical":true,"bm25_soft_and_ratio":0.66,"bm25_soft_and_min_aspects":2,"fusion":"asinh_rrf","title_lead_weight":0,"metadata_overlap_weight":0}`
	const omitted = `{"bm25_soft_and_ratio":0.66,"bm25_soft_and_min_aspects":2,"fusion":"asinh_rrf","title_lead_weight":0,"metadata_overlap_weight":0}`
	candidates := []quivrplugin.Candidate{
		{SegmentID: "unigram", RecordID: "1", Modality: "image", Text: "Several people stand beside a bus.", Score: 12},
		{SegmentID: "split", RecordID: "2", Modality: "image", Text: "A city bus reverses.", Score: 10},
		{SegmentID: "scattered", RecordID: "3", Modality: "image", Text: "A bus waits on a bridge. Red paint covers a city wall.", Score: 4},
		{SegmentID: "phrase", RecordID: "4", Modality: "image", Text: "A red vintage city bus sits by a curb.", Score: 1},
	}
	bm25Order := []string{"unigram", "split", "scattered", "phrase"}
	for _, tc := range []struct {
		name, config string
		scope        []string
		want         []string
	}{
		{"image only", enabled, []string{"image"}, []string{"phrase", "scattered", "unigram", "split"}},
		{"omitted", omitted, []string{"image"}, bm25Order},
		{"mixed scope", enabled, []string{"image", "text"}, bm25Order},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &quivrplugin.SearchRequest{
				Round: 2, Limit: 4, Configuration: json.RawMessage(tc.config),
				Served: []quivrplugin.ServedRequest{{
					Round: 1, Request: quivrplugin.CandidateRequest{Primitive: quivrplugin.PrimitiveBM25},
					Candidates: candidates,
				}},
			}
			req.Query.Text = "Show a red city bus driving to work during daylight"
			req.Query.Mode = "lexical"
			req.Scope.Modalities = tc.scope
			answer, err := New().Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, hit := range answer.Ranking {
				got = append(got, hit.SegmentID)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ranking = %v, want %v", got, tc.want)
			}
		})
	}
}
