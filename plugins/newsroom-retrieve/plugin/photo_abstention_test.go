package plugin

import (
	"fmt"
	"math"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestPhotoGateMatchesCalibrationFeatures(t *testing.T) {
	dense := make([]quivrplugin.Candidate, 32)
	for i := range dense {
		dense[i] = quivrplugin.Candidate{RecordID: fmt.Sprintf("D%02d", i), Score: .95 - float64(i)*.01}
	}
	served := []quivrplugin.ServedRequest{
		{Round: 1, Request: quivrplugin.CandidateRequest{Primitive: "near_vector"}, Candidates: dense},
		{Round: 1, Request: quivrplugin.CandidateRequest{Primitive: "near_vector"},
			Candidates: []quivrplugin.Candidate{{RecordID: "D01", Score: .97}}},
		{Round: 1, Request: quivrplugin.CandidateRequest{Primitive: "bm25", QueryText: "the river bridge"},
			Candidates: []quivrplugin.Candidate{
				{RecordID: "D01", Score: 6, Title: "the river", Text: "crosses", LeadPassage: "bridge"},
				{RecordID: "D10", Score: 4, Title: "rail", LeadPassage: "not"},
			}},
		{Round: 1, Request: quivrplugin.CandidateRequest{Primitive: "bm25", QueryText: "crosses"},
			Candidates: []quivrplugin.Candidate{{RecordID: "D03", Score: 3, Title: "river", Text: "bridge"}}},
	}
	weights := make([]float64, 17)
	for i := range weights {
		weights[i] = float64(i+1) * .01
	}
	calibrated := photoAbstentionCascade{Weights: weights, Bias: -.1}
	// Expected probabilities from the reference calibration on this pool.
	for _, tc := range []struct {
		page []*recordBundle
		want float64
	}{
		{[]*recordBundle{{RecordID: "D03"}}, .7849576732894731},
		{[]*recordBundle{{RecordID: "D03"}, {RecordID: "D01"}, {RecordID: "D99"}}, .8376714994051779},
	} {
		if got := calibrated.confidence(served, tc.page); math.Abs(got-tc.want) > 1e-12 {
			t.Errorf("photo confidence = %.16f, want %.16f", got, tc.want)
		}
	}
}
