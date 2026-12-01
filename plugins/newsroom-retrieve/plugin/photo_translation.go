package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const legLexTranslated = "lex_translated"

func photoTranslationEnabled(req *quivrplugin.SearchRequest, cfg configuration) bool {
	return cfg.PhotoBM25TranslationEndpoint != "" && cfg.LexicalWeight > 0 && isImageOnlyScope(req.Scope.Modalities) && !isImageQuery(req)
}

func lastRequest(requests []quivrplugin.CandidateRequest) quivrplugin.CandidateRequest {
	if len(requests) == 0 {
		return quivrplugin.CandidateRequest{}
	}
	return requests[len(requests)-1]
}

// The English request is the last optional leg. Round two can identify it
// from the served request position without making another translation call.
func photoTranslationLeg(req *quivrplugin.SearchRequest, cfg configuration, count int, native quivrplugin.CandidateRequest) (quivrplugin.CandidateRequest, bool) {
	return native, photoTranslationEnabled(req, cfg) && count < maxRequests && native.Primitive == quivrplugin.PrimitiveBM25
}

func (r retriever) translatePhotoQuery(ctx context.Context, req *quivrplugin.SearchRequest, cfg configuration, native string) string {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	body, err := json.Marshal(struct {
		Query          string `json:"query"`
		TargetLanguage string `json:"target_language"`
	}{req.Query.Text, "en"})
	if err != nil {
		return ""
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.PhotoBM25TranslationEndpoint, bytes.NewReader(body))
	if err != nil {
		return ""
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ""
	}
	var answer struct {
		Translation string `json:"translation"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&answer); err != nil {
		return ""
	}
	translated := strings.TrimSpace(answer.Translation)
	if cfg.CleanLexicalQuery {
		translated = cleanLexicalQuery(translated)
	}
	if strings.EqualFold(translated, strings.TrimSpace(native)) {
		return ""
	}
	return translated
}
