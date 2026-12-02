package plugins_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// Candidate thumbnails are a Plugin API 0.24 opt-in: older ranges are refused,
// the count is bounded by the schema, and an absent field stays absent.
func TestCheckSearchOutputCandidateThumbnailsGate(t *testing.T) {
	req := plugins.SearchRequest{Round: 1, Limit: 10}
	manifest := func(apiRange string) *plugins.Manifest {
		return &plugins.Manifest{
			ID:            "example.retriever",
			Version:       "1.0.0",
			Compatibility: plugins.Compatibility{Engine: ">=0.1.0 <0.3.0", PluginAPI: apiRange},
			Contributions: plugins.Contributions{
				Retrieval: &plugins.Retrieval{
					Profiles: map[string]plugins.RetrievalProfile{"default": {MaxLatencyMS: 500}},
					Limits:   plugins.RetrievalLimits{MaxRounds: 2, MaxRequests: 4, MaxCandidates: 100, MaxResponseBytes: 1 << 20},
				},
			},
		}
	}
	for _, tc := range []struct {
		name, apiRange, body, wantCode string
	}{
		{name: "0.24 accepts thumbnails", apiRange: ">=0.24.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":30}]}`},
		{name: "0.23 without thumbnails is unchanged", apiRange: ">=0.23.0 <0.24.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40}]}`},
		{name: "0.23 rejects thumbnails", apiRange: ">=0.23.0 <0.24.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":5}]}`, wantCode: plugins.CodeIncompatiblePluginAPI},
		{name: "wide range rejects thumbnails", apiRange: ">=0.21.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":5}]}`, wantCode: plugins.CodeIncompatiblePluginAPI},
		{name: "more than 30 fails schema", apiRange: ">=0.24.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":31}]}`, wantCode: plugins.CodeSchema},
		{name: "negative fails schema", apiRange: ">=0.24.0 <0.25.0", body: `{"requests":[{"primitive":"bm25","query_text":"harbour","k":40,"thumbnails":-1}]}`, wantCode: plugins.CodeSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues := plugins.CheckSearchOutput([]byte(tc.body), req, manifest(tc.apiRange))
			if tc.wantCode == "" {
				if len(issues) > 0 {
					t.Fatalf("unexpected issues: %+v", issues)
				}
				return
			}
			if len(issues) == 0 || issues[0].Code != tc.wantCode {
				t.Fatalf("issues = %+v, want code %q", issues, tc.wantCode)
			}
		})
	}
}

// The hand-rolled served transcript encoder stays byte-identical to
// json.Marshal with and without a thumbnail, and omits the field when unset.
func TestServedRequestThumbnailEncodingMatchesJSONMarshal(t *testing.T) {
	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x42, '<', '"'}, 100)...)
	served := plugins.ServedRequest{
		Round:   1,
		Request: plugins.CandidateRequest{Primitive: plugins.PrimitiveBM25, QueryText: "harbour", K: 2, Thumbnails: 1},
		Candidates: []plugins.Candidate{
			{SegmentID: "s1", RecordID: "r1", VersionID: "v1", PartKey: "image", Modality: "image", Score: 0.5,
				Thumbnail: &plugins.CandidateThumbnail{MediaType: "image/jpeg", Data: jpeg}},
			{SegmentID: "s2", RecordID: "r2", VersionID: "v2", PartKey: "body", Text: "text", Score: 0.25},
		},
	}
	got, err := served.MarshalCachedJSON()
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(served)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("encoding differs:\n got %s\nwant %s", got, want)
	}
	var back plugins.ServedRequest
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatal(err)
	}
	if back.Candidates[0].Thumbnail == nil || !bytes.Equal(back.Candidates[0].Thumbnail.Data, jpeg) {
		t.Fatal("thumbnail bytes did not round-trip")
	}
	if back.Candidates[1].Thumbnail != nil || bytes.Contains(got[bytes.Index(got, []byte(`"s2"`)):], []byte("thumbnail")) {
		t.Fatal("a candidate without a thumbnail must not carry the field")
	}
	plain := plugins.ServedRequest{Round: 1, Request: plugins.CandidateRequest{Primitive: plugins.PrimitiveBM25, QueryText: "q", K: 1},
		Candidates: []plugins.Candidate{{SegmentID: "s", RecordID: "r", VersionID: "v", PartKey: "p", Score: 1}}}
	raw, _ := plain.MarshalCachedJSON()
	if bytes.Contains(raw, []byte("thumbnail")) {
		t.Fatalf("an opted-out transcript changed: %s", raw)
	}
}

// The first attachment is shared by content, even across distinct segments
// and cached rounds. A manifest admitting the old schema still gets inline bytes.
func TestRetrievalSessionReferencesRepeatedThumbnails(t *testing.T) {
	thumbnail := &plugins.CandidateThumbnail{MediaType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff, 0xd9}}
	whole := plugins.Candidate{SegmentID: "whole", Thumbnail: thumbnail, Score: 0.9}
	region := plugins.Candidate{SegmentID: "region", Thumbnail: &plugins.CandidateThumbnail{
		MediaType: thumbnail.MediaType, Data: bytes.Clone(thumbnail.Data),
	}, Score: 0.6}
	other := plugins.Candidate{SegmentID: "different", Thumbnail: &plugins.CandidateThumbnail{
		MediaType: thumbnail.MediaType, Data: append(bytes.Clone(thumbnail.Data), 1),
	}}
	without := plugins.Candidate{SegmentID: "without"}

	for _, tc := range []struct {
		apiRange   string
		wantInline int
		wantRef    int
	}{
		{">=0.28.0 <0.29.0", 2, 1},
		{">=0.27.0 <0.29.0", 4, 0},
	} {
		t.Run(tc.apiRange, func(t *testing.T) {
			m := &plugins.Manifest{Compatibility: plugins.Compatibility{PluginAPI: tc.apiRange}}
			session := plugins.NewRetrievalSession(m, plugins.SearchRequest{})
			leg := plugins.CandidateRequest{Primitive: plugins.PrimitiveBM25, QueryText: "harbour", K: 5, Thumbnails: 2}
			session.Serve("round-2", []plugins.CandidateRequest{leg, leg}, [][]plugins.Candidate{{whole}, {region, without}})
			// Warm the round 2 transcript cache before appending round 3.
			for _, served := range session.Request().Served {
				if _, err := served.MarshalCachedJSON(); err != nil {
					t.Fatal(err)
				}
			}
			session.Serve("round-3", []plugins.CandidateRequest{leg}, [][]plugins.Candidate{{region, other}})
			inline := 0
			for _, served := range session.Request().Served {
				got, err := served.MarshalCachedJSON()
				if err != nil {
					t.Fatal(err)
				}
				want, err := json.Marshal(served)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("cached encoding differs: got %s, want %s", got, want)
				}
				inline += bytes.Count(got, []byte(`"thumbnail":`))
			}
			served := session.Request().Served
			earlier, later := served[1].Candidates[0], served[2].Candidates[0]
			if inline != tc.wantInline || earlier.ThumbnailRef != tc.wantRef || later.ThumbnailRef != tc.wantRef {
				t.Fatalf("wire contains %d inline copies and refs %d, %d, want %d copies and refs %d",
					inline, earlier.ThumbnailRef, later.ThumbnailRef, tc.wantInline, tc.wantRef)
			}
			distinct := served[2].Candidates[1]
			if earlier.SegmentID != "region" || earlier.Score != 0.6 ||
				served[1].Candidates[1].ThumbnailRef != 0 ||
				distinct.ThumbnailRef != 0 || distinct.Thumbnail == nil ||
				!bytes.Equal(distinct.Thumbnail.Data, other.Thumbnail.Data) {
				t.Fatalf("candidate transcript changed beyond duplicated thumbnails: %+v", served)
			}
		})
	}
}
