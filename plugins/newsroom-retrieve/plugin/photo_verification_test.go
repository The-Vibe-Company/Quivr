package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestPhotoConstraintVerificationKeepsTheTextRankingExceptForFailedChecks(t *testing.T) {
	const query = "red bus crossing a bridge"
	for _, space := range []string{"logit", "prob"} {
		for _, pool := range []struct {
			name   string
			photos bool
			text   bool
		}{
			{name: "photo-only", photos: true},
			{name: "mixed", photos: true, text: true},
			{name: "text-only", text: true},
		} {
			t.Run(space+"/"+pool.name, func(t *testing.T) {
				var checks atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					writeScores := func(margins []float64) {
						out := make([]map[string]any, len(margins))
						for i, margin := range margins {
							out[i] = map[string]any{"index": i, "score": sigmoid(margin), "raw_score": margin}
						}
						if err := json.NewEncoder(w).Encode(out); err != nil {
							t.Errorf("write scores: %v", err)
						}
					}
					if req.URL.Path == "/vision" {
						var body multimodalRequest
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							t.Errorf("vision request: %v", err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						check := checks.Add(1)
						if body.Query != query || len(body.Documents) != 8 || body.AspectVerify {
							t.Errorf("vision check %d sent query %q, %d documents, aspect_verify=%v", check, body.Query, len(body.Documents), body.AspectVerify)
						}
						margins := make([]float64, len(body.Documents))
						for i := range margins {
							margins[i] = 8
						}
						if strings.Contains(body.Instruction, "modifiers must apply") && len(margins) > 0 {
							margins[0] = -8
						}
						writeScores(margins)
						return
					}
					var body struct {
						Query string   `json:"query"`
						Texts []string `json:"texts"`
					}
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						t.Errorf("text request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if body.Query != query {
						t.Errorf("text reranker received query %q, want %q", body.Query, query)
					}
					margins := make([]float64, len(body.Texts))
					for i, doc := range body.Texts {
						switch {
						case strings.Contains(doc, "Dispatch"):
							margins[i] = 3
						case strings.Contains(doc, "Photo P000"):
							margins[i] = 0.3
						case strings.Contains(doc, "Photo P001"):
							margins[i] = 0.1
							for _, fragment := range []string{"Photo P001 lead.", "red bus crosses the stone bridge", "[LOCATION] Riverside"} {
								if !strings.Contains(doc, fragment) {
									t.Errorf("long photo caption lost %q", fragment)
								}
							}
						default:
							margins[i] = -0.5
						}
					}
					writeScores(margins)
				}))
				defer server.Close()

				var head []*recordBundle
				if pool.photos {
					for i := range 9 {
						head = append(head, photoBundle(i, true, 1-0.01*float64(i)))
					}
					head[1].BestSeg.Text = "Photo P001 lead. " + strings.Repeat("A neutral sentence. ", 48) + "A red bus crosses the stone bridge."
					head[1].CommonMetadata = &quivrplugin.CommonMetadata{Place: []string{"Riverside"}}
				}
				if pool.text {
					head = append(head, textBundles(1)...)
				}
				cfg := mmConfig(t, server.URL+"/text", server.URL+"/vision", fmt.Sprintf(
					`,"rerank_ranking":"rerank_only","rerank_score_space":%q,"rerank_photo_constraint_verification":true,"rerank_query_snippets":true,"rerank_metadata_header":true,"rerank_multimodal_aspects":true,"rerank_multimodal_weak_caption":true,"rerank_multimodal_skip_4b_margin":0.25,"rerank_multimodal_scale":5`, space))
				r := retriever{client: server.Client()}
				out, meta, _, err := r.applyDeepRerankWithState(context.Background(), deepReq(query), cfg, time.Now(), head, cascadeTierFull, nil)
				if err != nil {
					t.Fatal(err)
				}
				if meta.Fallback || meta.MultimodalFallback != "" {
					t.Fatalf("unexpected rerank fallback: %+v", meta)
				}
				offset := 0
				if pool.text {
					if out[0].RecordID != "rec_T000" {
						t.Fatalf("text result lost its lead to %s", out[0].RecordID)
					}
					offset = 1
				}
				if pool.photos {
					if checks.Load() != 2 || meta.MultimodalDocs != 8 || meta.TextSkipped != 0 {
						t.Fatalf("want two checks on eight photos with all captions scored, got %d checks and %+v", checks.Load(), meta)
					}
					if out[offset].RecordID != "rec_P001" || out[offset+1].RecordID != "rec_P000" {
						t.Fatalf("want passing photo then failed photo, got %s then %s", out[offset].RecordID, out[offset+1].RecordID)
					}
				} else if checks.Load() != 0 {
					t.Fatalf("text-only head issued %d vision checks", checks.Load())
				}
			})
		}
	}
}
