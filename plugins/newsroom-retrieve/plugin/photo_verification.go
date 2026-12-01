package plugin

import (
	"context"
	"math"
)

const photoVerificationTopK = 8

// Each check sees the full query so the model can keep compound phrases
// together and bind a modifier to the subject it describes.
var photoConstraintInstructions = [...]string{
	"Given a photo search query, answer yes only if the photo shows the requested main subject and its required action. Preserve multi-word concepts. Judge this subject and action check independently of scene, appearance, and style modifiers.",
	"Given a photo search query, answer yes only if the photo supports the specified appearance, objects, setting, and visual style. The modifiers must apply to the subject or action the query describes. If no such modifiers are specified, answer yes. Distinguish subject colour from monochrome photography.",
}

func (r retriever) verifyPhotoConstraints(ctx context.Context, cfg configuration, query string, photos []*recordBundle) multimodalResult {
	var verdicts [len(photoConstraintInstructions)][]float64
	for i, instruction := range photoConstraintInstructions {
		cfg.RerankMultimodalInstruction = instruction
		margins, _, err := r.callMultimodalReranker(ctx, cfg, query, photos, nil)
		if err != nil {
			return multimodalResult{err: err}
		}
		verdicts[i] = margins
	}
	penalties := make(map[*recordBundle]float64, len(photos))
	for i, photo := range photos {
		subject, constraints := sigmoid(verdicts[0][i]), sigmoid(verdicts[1][i])
		strength := (min(subject, constraints) + (subject+constraints)/2) / 2
		// A yes leaves the text score intact. A no can cost at most one logit.
		penalties[photo] = max(0, 1-2*strength)
	}
	return multimodalResult{constraintPenalties: penalties}
}

func subtractPhotoConstraintPenalty(score, penalty float64, space string) float64 {
	if penalty == 0 {
		return score
	}
	if space == "logit" || score < 0 || score > 1 {
		return score - penalty
	}
	// Shift log odds by the same amount while retaining the probability scale
	// and its endpoints, including exact zero and one.
	return score / (score + (1-score)*math.Exp(penalty))
}
