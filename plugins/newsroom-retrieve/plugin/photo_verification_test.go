package plugin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestExplicitPhotoConstraints(t *testing.T) {
	for query, want := range map[string]bool{
		"red delivery truck":                        true,
		"joueur de basket noir":                     true,
		"portrait en noir et blanc":                 true,
		"show me a cyclist wearing a helmet":        true,
		"un chat à côté de la fenêtre":              true,
		"basketball trainer":                        false,
		"double-decker bus":                         false,
		"black-and-white photograph":                false,
		"can you find photographs of buses for me?": false,
	} {
		if got := hasExplicitPhotoConstraints(query); got != want {
			t.Errorf("hasExplicitPhotoConstraints(%q) = %t, want %t", query, got, want)
		}
	}
}

func TestPhotoVerificationLeavesOutOfScopeVLMRequestUnchanged(t *testing.T) {
	for name, tc := range map[string]struct{ query, caption string }{
		"captionless":    {"red truck", ""},
		"single-concept": {"delivery truck", "An orange delivery truck."},
	} {
		t.Run(name, func(t *testing.T) {
			mm := newMMServer(t, func(int) float64 { return 2 })
			cfg := mmConfig(t, "", mm.srv.URL, "")
			r := retriever{client: mm.srv.Client()}
			photo := capPhoto(1, tc.caption, 1)
			if tc.caption == "" {
				photo.BestSeg.Title = "A semantic title without a caption"
			}
			base := <-r.startMultimodalRerank(context.Background(), cfg, tc.query, []*recordBundle{photo}, nil)
			cfg.RerankPhotoConstraintVerification = true
			got := <-r.startMultimodalRerank(context.Background(), cfg, tc.query, []*recordBundle{photo}, nil)
			if base.err != nil || !reflect.DeepEqual(base, got) || mm.calls() != 2 || !reflect.DeepEqual(mm.bodies[0], mm.bodies[1]) {
				t.Fatalf("out-of-scope verdict or request changed, calls=%d, baseline=%+v, opt-in=%+v", mm.calls(), base, got)
			}
		})
	}
}

func TestPhotoVerificationFailureRetainsOriginalMargin(t *testing.T) {
	mm := newMMServer(t, func(int) float64 { return 2 })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		mm.srv.Config.Handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	cfg := mmConfig(t, "", server.URL, `,"rerank_photo_constraint_verification":true`)
	r := retriever{client: server.Client()}
	b := capPhoto(1, "An orange delivery truck.", 1)
	got := <-r.startMultimodalRerank(context.Background(), cfg, "red truck", []*recordBundle{b}, nil)
	if got.err != nil || got.verificationErr == nil || got.verificationRequests != 2 ||
		got.constraintPenalties != nil || got.margins[b] != 2 {
		t.Fatalf("a failed check must discard the partial penalty and retain the VLM margin: %+v", got)
	}
}

func TestPhotoVerificationScoreSpaces(t *testing.T) {
	for _, space := range []string{"logit", "prob"} {
		for _, pool := range []string{"mixed", "photo-only", "text-only"} {
			for _, bridge := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/bridge=%t", space, pool, bridge), func(t *testing.T) {
					captioned := capPhoto(0, "A red truck.", 1)
					captionless := capPhoto(1, "", 0.8)
					var bundles []*recordBundle
					var scores []float64
					var result multimodalResult
					if pool != "text-only" {
						bundles = append(bundles, captioned, captionless)
						scores = append(scores, 0.8, 0.1)
						result.margins = map[*recordBundle]float64{captioned: 2, captionless: 1}
						result.imageOnly = map[*recordBundle]bool{captionless: true}
					}
					if pool != "photo-only" {
						bundles = append(bundles, textBundles(1)[0])
						scores = append(scores, 0.7)
					}
					cfg := configuration{RerankScoreSpace: space, RerankMultimodalAlpha: 1}
					if bridge {
						cfg.RerankMultimodalScale = 5
						cfg.RerankMultimodalIOScale = 8
						cfg.RerankMultimodalAlpha = 0.75
					}
					base := append([]float64(nil), scores...)
					applyMultimodalResult(cfg, bundles, base, result)
					if pool != "text-only" {
						result.constraintPenalties = map[*recordBundle]float64{captioned: 0.5}
					}
					applyMultimodalResult(cfg, bundles, scores, result)
					for i, b := range bundles {
						if b != captioned && scores[i] != base[i] {
							t.Fatalf("unverified score changed: %v vs %v", scores, base)
						}
						if b == captioned && !(scores[i] > 0 && scores[i] < base[i]) {
							t.Fatalf("expected an adjustment preserving positive VLM evidence: %v vs %v", scores, base)
						}
					}
				})
			}
		}
	}
}
