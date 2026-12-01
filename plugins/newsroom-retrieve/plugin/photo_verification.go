package plugin

import (
	"context"
	"regexp"
	"strings"
	"unicode"
)

const photoVerificationTopK = 8

// The verifier requires a subject plus an explicit appearance or scene cue,
// or a subject linked to another visual element by an action or spatial phrase.
// Noun compounds alone provide no evidence of independent constraints.
var (
	photoAppearance = regexp.MustCompile(`\b(black and white|noir et blanc|monochrome|grayscale|sepia|young|jeunes?|red|rouges?|blue|bleu[e]?s?|green|vert[e]?s?|yellow|jaunes?|black|noir[e]?s?|white|blancs?|blanches?|orange|pink|roses?|purple|violet(te)?s?|brown|brun[e]?s?|striped|raye[e]?s?)\b`)
	photoRelation   = regexp.MustCompile(`\b(in front of|next to|on top of|in (a|an|the)|on (a|an|the)|devant|a cote de|dans (un|une|le|la|les)|sur (un|une|le|la|les)|playing|holding|wearing|riding|jouant|tenant|portant|chevauchant)\b`)
)

func hasExplicitPhotoConstraints(query string) bool {
	words := strings.FieldsFunc(truncateUTF8Bytes(query, maxMultimodalQueryBytes), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
	for i, word := range words {
		words[i] = foldWord(word)
	}
	text := strings.Join(words, " ")
	// Check the relation before removing appearance words so compounds like
	// "black and white" cannot leave a fragment that looks like a subject.
	for _, loc := range photoRelation.FindAllStringIndex(text, -1) {
		if hasPhotoSubject(text[:loc[0]]) && hasPhotoSubject(text[loc[1]:]) {
			return true
		}
	}
	return photoAppearance.MatchString(text) && hasPhotoSubject(text)
}

func hasPhotoSubject(text string) bool {
	for _, word := range strings.Fields(photoAppearance.ReplaceAllString(text, " ")) {
		switch word {
		case "of", "in", "an", "to", "is", "be", "photo", "photos", "picture", "pictures",
			"image", "images", "photograph", "photographs", "photographie", "photographies",
			"show", "showing", "find", "looking", "want", "see", "need":
			continue
		}
		if len(word) > 1 && !stopwords[word] && !isAllDigits(word) {
			return true
		}
	}
	return false
}

// Each check receives the full query to preserve compounds and bind modifiers
// to the subject or action they describe.
var photoConstraintInstructions = [...]string{
	"Given a photo search query, answer yes only if the photo shows the requested main subject and its required action. Preserve multi-word concepts. Judge this subject and action check independently of scene, appearance, and style modifiers.",
	"Given a photo search query, answer yes only if the photo supports the specified appearance, objects, setting, and visual style. The modifiers must apply to the subject or action the query describes. If no such modifiers are specified, answer yes. Distinguish subject colour from monochrome photography.",
}

func (r retriever) verifyPhotoConstraints(ctx context.Context, cfg configuration, query string, photos []*recordBundle) (map[*recordBundle]float64, int, error) {
	var captioned []*recordBundle
	for _, photo := range photos {
		if photoCaptionRunes(photo) > 0 {
			captioned = append(captioned, photo)
			if len(captioned) == photoVerificationTopK {
				break
			}
		}
	}
	if len(captioned) == 0 {
		return nil, 0, nil
	}
	var verdicts [len(photoConstraintInstructions)][]float64
	for i, instruction := range photoConstraintInstructions {
		cfg.RerankMultimodalInstruction = instruction
		margins, _, err := r.callMultimodalReranker(ctx, cfg, query, captioned, nil)
		if err != nil {
			return nil, i + 1, err
		}
		verdicts[i] = margins
	}
	penalties := make(map[*recordBundle]float64, len(captioned))
	for i, photo := range captioned {
		subject, modifiers := sigmoid(verdicts[0][i]), sigmoid(verdicts[1][i])
		strength := (min(subject, modifiers) + (subject+modifiers)/2) / 2
		// Subtract at most one logit from the original VLM margin.
		penalties[photo] = max(0, 1-2*strength)
	}
	return penalties, len(photoConstraintInstructions), nil
}
