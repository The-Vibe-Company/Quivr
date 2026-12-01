package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestPhotoQueryTranslationStaysInBM25(t *testing.T) {
	const query = "des enfants jouent au basket"
	const english = "children playing basketball"
	for _, scoreSpace := range []string{"logit", "prob"} {
		t.Run(scoreSpace, func(t *testing.T) {
			var calls atomic.Int32
			translator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var input map[string]string
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["query"] != query || input["target_language"] != "en" {
					t.Errorf("translation request = %v, decode error = %v", input, err)
					http.Error(w, "bad query", http.StatusBadRequest)
					return
				}
				fmt.Fprint(w, `{"translation":"children playing basketball"}`)
			}))
			defer translator.Close()
			tei := newTEI(t, func(string, int) float64 { return 0.6 })
			mm := newMMServer(t, func(i int) float64 { return float64(i) })
			extra := fmt.Sprintf(`,"photo_bm25_translation_endpoint":%q,"rerank_score_space":%q,"lexical_coverage_power":1,"clean_lexical_query":true,"bm25_soft_and_ratio":0.66,"bm25_soft_and_min_aspects":2,"lexical_view_mode":"question","dense_view_mode":"question","fusion":"rrf"`, translator.URL, scoreSpace)
			const phrase = `,"photo_phrase_lexical":true`
			req := photoOnlyRequest(tei.srv.URL, mm.srv.URL, extra+phrase, 4)
			photos := req.Served[0].Candidates
			photos[2].Text = "Children wait at a park. They watch basketball practice."
			photos[3].Text = "Children playing basketball indoors."
			req.Round, req.Query.Text, req.Query.Mode = 1, query, "hybrid"
			req.Served = nil
			r := retriever{client: newRerankHTTPClient()}

			first, err := r.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if len(first.Requests) != 3 {
				t.Fatalf("want native visual and BM25 plus English BM25, got %+v", first.Requests)
			}
			for i, want := range []struct {
				primitive, text string
			}{{"near_vector", query}, {"bm25", "enfants jouent basket"}, {"bm25", english}} {
				got := first.Requests[i]
				if got.Primitive != want.primitive || got.QueryText != want.text {
					t.Fatalf("leg %d = %+v, want %s %q", i, got, want.primitive, want.text)
				}
				candidates := photos[i : i+1]
				if want.text == english {
					candidates = photos[i:]
				}
				req.Served = append(req.Served, quivrplugin.ServedRequest{
					Round: 1, RequestIndex: i, Request: got, Candidates: candidates,
				})
			}

			req.Round, req.Profile = 2, "default"
			withoutPhrase := *req
			withoutPhrase.Configuration = photoOnlyRequest(tei.srv.URL, mm.srv.URL, extra, 4).Configuration
			for _, test := range []struct {
				request              *quivrplugin.SearchRequest
				wantFirst, wantLater string
			}{
				{&withoutPhrase, "P002", "P003"},
				{req, "P003", "P002"},
			} {
				stage1, err := r.Search(context.Background(), test.request)
				if err != nil {
					t.Fatal(err)
				}
				ids := rankIDs(stage1)
				first, later := slices.Index(ids, test.wantFirst), slices.Index(ids, test.wantLater)
				if first < 0 || later < 0 || first >= later {
					t.Fatalf("stage-1 order %v: want %s before %s", ids, test.wantFirst, test.wantLater)
				}
			}

			req.Profile = "deep"
			answer, err := r.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			got := rankIDs(answer)
			slices.Sort(got)
			if want := []string{"P000", "P001", "P002", "P003"}; !slices.Equal(got, want) {
				t.Fatalf("ranking must fuse candidates from all legs, got %v, want %v", got, want)
			}
			mm.mu.Lock()
			defer mm.mu.Unlock()
			if len(mm.bodies) != 1 || mm.bodies[0]["query"] != query {
				t.Fatalf("VLM must receive the native query, got %v", mm.bodies)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("translation was called %d times across two rounds", got)
			}
		})
	}
}

// The two search rounds must match the default implementation byte for byte
// for bilingual text searches even when the image-only options are enabled.
func TestPhotoOptionsPreserveBilingualTextSearch(t *testing.T) {
	translator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("non-photo search called the translation service")
		fmt.Fprint(w, `{"translation":"basketball coach near a school"}`)
	}))
	t.Cleanup(translator.Close)

	for _, tc := range []struct {
		name, layout string
		scope        []string
	}{
		{"text", "TTT", []string{"text"}},
		{"mixed", "TPTP", []string{"text", "image"}},
		{"unscoped", "TPTP", nil},
	} {
		for _, scoreSpace := range []string{"logit", "prob"} {
			t.Run(tc.name+"/"+scoreSpace, func(t *testing.T) {
				tei := newTEI(t, func(_ string, i int) float64 { return float64(i) / 4 })
				mm := newMMServer(t, func(i int) float64 { return float64(i) })
				existing := fmt.Sprintf(`,"rerank_multimodal_endpoint":%q,"rerank_score_space":%q,"lexical_coverage_power":1,"bm25_soft_and_ratio":0.66`, mm.srv.URL, scoreSpace)
				r := retriever{client: newRerankHTTPClient()}
				run := func(query, options string) []byte {
					t.Helper()
					req := poolRequest(tei.srv.URL, existing+options, tc.layout, tc.scope, 4)
					req.Query.Text, req.Query.Mode = query, "hybrid"
					pools := req.Served
					lexical := slices.Clone(pools[0].Candidates)
					lexical[0].Text = "basketball coach near a school. Un entraîneur de basket devant une école."
					req.Round, req.Served = 1, nil
					ask, err := r.Search(context.Background(), req)
					if err != nil {
						t.Fatal(err)
					}
					for i, leg := range ask.Requests {
						candidates := pools[0].Candidates
						switch {
						case leg.Primitive == quivrplugin.PrimitiveBM25:
							candidates = lexical
						case requestFiltersOnlyImage(leg) && len(pools) > 1:
							candidates = pools[1].Candidates
						}
						req.Served = append(req.Served, quivrplugin.ServedRequest{
							Round: 1, RequestIndex: i, Request: leg, Candidates: candidates,
						})
					}
					req.Round = 2
					rank, err := r.Search(context.Background(), req)
					if err != nil || len(rank.Ranking) != len(tc.layout) {
						t.Fatalf("round 2 = %+v, err = %v", rank, err)
					}
					wire, err := json.Marshal([]*quivrplugin.SearchAnswer{ask, rank})
					if err != nil {
						t.Fatal(err)
					}
					return wire
				}
				for _, query := range []string{"basketball coach near a school", "entraîneur de basket devant une école"} {
					off := run(query, "")
					on := run(query, fmt.Sprintf(`,"photo_bm25_translation_endpoint":%q,"photo_phrase_lexical":true`, translator.URL))
					if !bytes.Equal(off, on) {
						t.Fatalf("photo options changed %q: got %s, want %s", query, on, off)
					}
				}
			})
		}
	}
}
