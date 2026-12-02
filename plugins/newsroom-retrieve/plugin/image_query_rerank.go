package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const imageQueryRerankDepth = 10

const imageQueryRerankInstruction = "Retrieve photos from the same story or event as the query image. Prefer the same photograph, including crops and near duplicates, then adjacent burst frames and other shots of the same event."

func imageQueryRerankActive(req *quivrplugin.SearchRequest, cfg configuration) bool {
	return req.Profile == "deep" && req.Query.Mode != "lexical" && scopeAllowsImage(req.Scope.Modalities) && cfg.multimodalEnabled() &&
		(cfg.RerankImageQuery == "image" || cfg.RerankImageQuery == "image_caption")
}

func (r retriever) rerankImageQuery(ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, bundles []*recordBundle) {
	head := bundles[:min(len(bundles), imageQueryRerankDepth)]
	if len(head) < 2 {
		return
	}
	if len(req.Query.ImageBase64) == 0 {
		appendExplanationTag(head[0], "i2i_fallback=missing_query_image")
		return
	}
	request := multimodalRequest{
		Instruction:      imageQueryRerankInstruction,
		QueryImageBase64: req.Query.ImageBase64,
		RawScore:         true,
	}
	var positions []int
	var stageOne []float64
	for i, b := range head {
		thumb := b.BestSeg.Thumbnail
		if thumb == nil || len(thumb.Data) == 0 {
			continue
		}
		doc := multimodalDocument{ImageBase64: base64.StdEncoding.EncodeToString(thumb.Data)}
		if cfg.RerankImageQuery == "image_caption" {
			_, caption := photoTitleAndCaption(b)
			doc.Text = truncateUTF8Bytes(truncateRunes(caption, cfg.RerankPhotoMaxChars), maxMultimodalDocBytes)
		}
		request.Documents = append(request.Documents, doc)
		positions = append(positions, i)
		stageOne = append(stageOne, b.FinalScore)
	}
	if len(positions) < 2 {
		appendExplanationTag(head[0], "i2i_fallback=missing_candidate_thumbnails")
		return
	}
	body, err := json.Marshal(request)
	if err != nil {
		appendExplanationTag(head[0], "i2i_fallback=encode")
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.RerankMultimodalTimeoutMS)*time.Millisecond)
	defer cancel()
	margins, _, err := r.postMultimodal(callCtx, cfg, body, len(positions), true)
	if err != nil {
		appendExplanationTag(head[0], "i2i_fallback=reranker")
		return
	}
	type scoredImage struct {
		bundle *recordBundle
		margin float64
	}
	scored := make([]scoredImage, len(margins))
	for i, margin := range margins {
		scored[i] = scoredImage{head[positions[i]], margin}
	}
	slices.SortStableFunc(scored, func(a, b scoredImage) int {
		if a.margin > b.margin {
			return -1
		}
		if a.margin < b.margin {
			return 1
		}
		return 0
	})
	// Keep the score range and positions of unscored candidates and the tail.
	for i, item := range scored {
		head[positions[i]] = item.bundle
		item.bundle.FinalScore = stageOne[i]
		appendExplanationTag(item.bundle, "i2i_vl")
	}
}

func requireImageQueryScores(raw []byte, n int) error {
	var ranks []struct {
		QueryMode string   `json:"query_mode"`
		RawScore  *float64 `json:"raw_score"`
	}
	if err := json.Unmarshal(raw, &ranks); err != nil || len(ranks) != n {
		return errors.New("invalid image query reranker scores")
	}
	for _, rank := range ranks {
		if rank.QueryMode != "image" || rank.RawScore == nil {
			return errors.New("reranker did not confirm image query scoring")
		}
	}
	return nil
}
