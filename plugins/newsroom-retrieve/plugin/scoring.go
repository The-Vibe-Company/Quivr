package plugin

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// recordBundle aggregates all evidence retrieved for one Record across
// retrieval legs and ungrouped dense passages.
type recordBundle struct {
	RecordID             string
	Title                string
	CommonMetadata       *quivrplugin.CommonMetadata
	TotalPassages        int
	LeadPassage          string
	LeadPassageFromDense bool
	BestSeg              quivrplugin.Candidate
	HasBestSeg           bool
	LeadSeg              *quivrplugin.Candidate
	LeadFromDense        bool
	DeepBestSeg          *quivrplugin.Candidate
	DeepFromDense        bool
	SecondSeg            *quivrplugin.Candidate
	DenseScore           float64
	HasDense             bool
	DenseRank            int
	LexicalScore         float64
	HasLexical           bool
	LexicalRank          int
	FirstP               float64
	HasFirstP            bool
	MaxP                 float64
	HasUngrouped         bool
	PassageCount         int
	Extra                map[string]legHit
	Modality             string
	DenseByModality      map[string]modDenseHit
	Stage1Score          float64
	FinalScore           float64
	// RerankScore is the cross-encoder score (in rerank_score_space) when the
	// Record was sent to the deep reranker; VisualProtected marks photos whose
	// negative text score was damped by the visual-evidence protection.
	RerankScore     float64
	HasRerankScore  bool
	VisualProtected bool
	// MultimodalScored marks photos whose reranker score came from the
	// multimodal (pixels + caption) reranker.
	MultimodalScored bool
	// RerankNeutral marks a photo whose reranker score is a neutral
	// placeholder because no reranker could score it (see scoreFixedWindow):
	// the abstention gate and the relevance floor never judge it.
	RerankNeutral bool
	// NearDup marks a Record folded as a near-duplicate before reranking.
	NearDup     bool
	LegsMatched int
	Explanation string
	// Thumbnail is the photo's stored thumbnail when a photo leg asked the
	// core for it (multimodal reranking only).
	Thumbnail *quivrplugin.CandidateThumbnail
}

type modDenseHit struct {
	BestSeg quivrplugin.Candidate
	Score   float64
	Rank    int
}

func (b *recordBundle) effectiveModality() string {
	if b.Modality != "" {
		return b.Modality
	}
	if b.HasBestSeg {
		return candidateModality(b.BestSeg, false)
	}
	return "text"
}

func (b *recordBundle) isSinglePassage() bool {
	return b.TotalPassages == 1
}

type legHit struct {
	Score float64
	Rank  int
}

type legStats struct {
	mean float64
	std  float64
	min  float64
	max  float64
	n    int
}

func computeLegStats(cands []quivrplugin.Candidate) legStats {
	n := len(cands)
	if n == 0 {
		return legStats{}
	}
	minV, maxV := cands[0].Score, cands[0].Score
	sum := 0.0
	for _, c := range cands {
		sum += c.Score
		if c.Score < minV {
			minV = c.Score
		}
		if c.Score > maxV {
			maxV = c.Score
		}
	}
	mean := sum / float64(n)
	varSq := 0.0
	for _, c := range cands {
		d := c.Score - mean
		varSq += d * d
	}
	std := math.Sqrt(varSq / float64(n))
	return legStats{mean: mean, std: std, min: minV, max: maxV, n: n}
}

// Stage-1 fusion modes accepted by the "fusion" setting.
const (
	fusionConvex   = "convex"
	fusionDBSF     = "dbsf"
	fusionRRF      = "rrf"
	fusionZScore   = "zscore"
	fusionAsinhRRF = "asinh_rrf"
)

// fusionSpec carries the per-leg normalization parameters. The asinh_rrf rank
// constant and score weight differ for photo legs (see configuration.fusionSpec).
type fusionSpec struct {
	Mode        string
	RRFK        float64
	AsinhScale  float64
	AsinhWeight float64
	AsinhK      float64
}

func normalizeLegScore(score float64, rank int, st legStats, spec fusionSpec) float64 {
	switch spec.Mode {
	case fusionRRF:
		rrfK := spec.RRFK
		if rrfK <= 0 {
			rrfK = 60
		}
		return 1.0 / (rrfK + float64(rank))
	case fusionConvex:
		if st.n <= 1 || st.max-st.min < 1e-12 {
			return 1.0
		}
		return clamp01((score - st.min) / (st.max - st.min))
	case fusionZScore:
		// Unclipped per-leg z-score: keeps the separation of strong outliers that
		// dbsf saturates at +-3 sigma. A flat or single-candidate leg is neutral.
		if st.n <= 1 || st.std < 1e-9 {
			return 0
		}
		return (score - st.mean) / st.std
	case fusionAsinhRRF:
		return asinhRRFScore(score, rank, st, spec)
	default: // dbsf: 0.5 + (s - mu) / (6 * sigma), clamped [0, 1]
		if st.n <= 1 || st.std < 1e-9 {
			return 0.5
		}
		return clamp01(0.5 + (score-st.mean)/(6.0*st.std))
	}
}

// asinhRRFScore blends a smooth score term with a reciprocal-rank term:
//
//	alpha*u + (1-alpha)*(k+1)/(k+rank)
//
// where u is asinh((s-mean)/std/scale) min-max normalized over the leg's
// candidates. asinh is strictly increasing, so the leg's min and max map to the
// extremes of u without a second pass; it compresses outliers smoothly instead
// of clipping them. A flat or single-candidate leg gets the neutral u = 0.5.
// A Record missing from the leg contributes nothing (0.0 floor).
func asinhRRFScore(score float64, rank int, st legStats, spec fusionSpec) float64 {
	scale := spec.AsinhScale
	if scale <= 0 {
		scale = 3.0
	}
	k := spec.AsinhK
	if k <= 0 {
		k = 60
	}
	alpha := clamp01(spec.AsinhWeight)
	u := 0.5
	if st.n > 1 && st.std >= 1e-9 {
		asinhOf := func(v float64) float64 { return math.Asinh((v - st.mean) / st.std / scale) }
		lo, hi := asinhOf(st.min), asinhOf(st.max)
		if hi-lo > 1e-12 {
			u = clamp01((asinhOf(score) - lo) / (hi - lo))
		}
	}
	if rank < 1 {
		rank = 1
	}
	return alpha*u + (1-alpha)*(k+1)/(k+float64(rank))
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func candidateBodyText(c quivrplugin.Candidate) string {
	if c.PassageText != "" {
		return c.PassageText
	}
	return c.Text
}

// isLeadSegment reports whether c is the opening/lead segment of its Record.
// Prefers exact Plugin API 0.21 passage_ordinal/total_passages when populated,
// falling back gracefully to PartKey/SourceRanges/Start heuristics when nil/0.
func isLeadSegment(c quivrplugin.Candidate) bool {
	if c.PassageOrdinal != nil {
		return *c.PassageOrdinal == 0
	}
	if c.TotalPassages == 1 {
		return true
	}
	if c.PartKey == "title" {
		return true
	}
	if len(c.SourceRanges) > 0 {
		for _, r := range c.SourceRanges {
			if r.PartKey == "title" || r.Start == 0 {
				return true
			}
		}
		return false
	}
	return c.Start == 0
}

// passageDepthFactor returns normalized relative depth in (0, 1] for a deep
// passage when exact passage_ordinal (> 0) and total_passages (> 1) are known.
func passageDepthFactor(c quivrplugin.Candidate, totalPassages int) (float64, bool) {
	if c.PassageOrdinal == nil || *c.PassageOrdinal <= 0 {
		return 0, false
	}
	total := totalPassages
	if c.TotalPassages > total {
		total = c.TotalPassages
	}
	if total <= 1 {
		return 0, false
	}
	return clamp01(float64(*c.PassageOrdinal) / float64(total-1)), true
}

// stripLeadingTitle removes a duplicated headline line from the start of a
// packed lead passage when explicit Candidate.Title is already emitted in
// [TITLE], avoiding repeated headline text without altering inline prose.
func stripLeadingTitle(title, lead string) string {
	title = strings.TrimSpace(title)
	lead = strings.TrimSpace(lead)
	if title == "" || lead == "" || !strings.HasPrefix(lead, title) {
		return lead
	}
	rest := lead[len(title):]
	if rest == "" {
		return ""
	}
	if rest[0] == '\n' || rest[0] == '\r' {
		return strings.TrimSpace(rest)
	}
	return lead
}

// sliceSourceRanges extracts each SourceRange's exact rune span from PassageText
// using sr.End - sr.Start + separator rune length, so body text containing "\n\n"
// never breaks range splitting.
func sliceSourceRanges(c quivrplugin.Candidate) ([]string, bool) {
	if len(c.SourceRanges) <= 1 || c.PassageText == "" {
		return nil, false
	}
	runes := []rune(c.PassageText)
	sepLen := utf8.RuneCountInString(c.SourceSeparator)
	expected := 0
	for i, sr := range c.SourceRanges {
		w := sr.End - sr.Start
		if w < 0 {
			return nil, false
		}
		expected += w
		if i > 0 {
			expected += sepLen
		}
	}
	if expected != len(runes) {
		return nil, false
	}
	parts := make([]string, len(c.SourceRanges))
	pos := 0
	for i, sr := range c.SourceRanges {
		if i > 0 {
			pos += sepLen
		}
		w := sr.End - sr.Start
		parts[i] = string(runes[pos : pos+w])
		pos += w
	}
	return parts, true
}

// extractTitleAndLead returns the headline (preferring explicit Candidate.Title
// over PartKey=="title"/SourceRanges heuristics) and the opening lead excerpt
// (first leadChars runes of the opening passage or hydrated Candidate.LeadPassage).
func extractTitleAndLead(b *recordBundle, leadChars int) (title, lead string) {
	if leadChars <= 0 {
		leadChars = 250
	}
	title = strings.TrimSpace(b.Title)
	inspect := func(c quivrplugin.Candidate) {
		if title == "" {
			title = strings.TrimSpace(c.Title)
		}
		if parts, ok := sliceSourceRanges(c); ok {
			leadSeg := isLeadSegment(c)
			for i, sr := range c.SourceRanges {
				if sr.PartKey == "title" {
					if title == "" {
						title = strings.TrimSpace(parts[i])
					}
				} else if lead == "" && (sr.Start == 0 || leadSeg) {
					lead = truncateRunes(strings.TrimSpace(parts[i]), leadChars)
				}
			}
			return
		}
		txt := strings.TrimSpace(candidateBodyText(c))
		if txt == "" {
			return
		}
		if c.PartKey == "title" && len(c.SourceRanges) <= 1 {
			if title == "" {
				title = txt
			}
			return
		}
		if isLeadSegment(c) && lead == "" {
			lead = truncateRunes(stripLeadingTitle(title, txt), leadChars)
		}
	}
	if b.LeadSeg != nil {
		inspect(*b.LeadSeg)
	}
	if b.HasBestSeg && (b.LeadSeg == nil || b.BestSeg.SegmentID != b.LeadSeg.SegmentID) {
		inspect(b.BestSeg)
	}
	if lead == "" && b.LeadPassage != "" {
		if leadBody := stripLeadingTitle(title, b.LeadPassage); leadBody != "" {
			lead = truncateRunes(leadBody, leadChars)
		}
	}
	return title, lead
}

// extractOpeningParts separates a lead segment into (title, openingBody) cleanly
// whether the segment is a single body chunk, a title-only chunk, or a packed
// [title, body@0] segment. Prefers explicitTitle / Candidate.Title when present.
func extractOpeningParts(c quivrplugin.Candidate, explicitTitle string) (title, openingBody string) {
	title = strings.TrimSpace(explicitTitle)
	if title == "" {
		title = strings.TrimSpace(c.Title)
	}
	if parts, ok := sliceSourceRanges(c); ok {
		var bodyBuf strings.Builder
		for i, sr := range c.SourceRanges {
			seg := strings.TrimSpace(parts[i])
			if seg == "" {
				continue
			}
			if sr.PartKey == "title" {
				if title == "" {
					title = seg
				}
				continue
			}
			if bodyBuf.Len() > 0 {
				bodyBuf.WriteString("\n\n")
			}
			bodyBuf.WriteString(seg)
		}
		return title, bodyBuf.String()
	}
	txt := strings.TrimSpace(candidateBodyText(c))
	if c.PartKey == "title" && len(c.SourceRanges) <= 1 {
		if title == "" {
			title = txt
		}
		return title, ""
	}
	return title, stripLeadingTitle(title, txt)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// computePoolIDF computes smoothed BM25-style IDF weights for each query aspect
// across the candidate pool so rarer, higher-specificity aspects dominate.
func computePoolIDF(aspects []string, docSets []map[string]bool) []float64 {
	n := float64(len(docSets))
	idfs := make([]float64, len(aspects))
	for i, asp := range aspects {
		df := 0.0
		for _, set := range docSets {
			if set[asp] {
				df++
			}
		}
		idfs[i] = math.Log((n+1.0)/(df+0.5)) + 0.5
	}
	return idfs
}

func scoreAspectCoverage(aspects []string, idfs []float64, docSet map[string]bool) float64 {
	if len(aspects) == 0 || len(docSet) == 0 {
		return 0
	}
	matched, total := 0.0, 0.0
	for i, asp := range aspects {
		total += idfs[i]
		if docSet[asp] {
			matched += idfs[i]
		}
	}
	if total == 0 {
		return 0
	}
	return matched / total
}

type stage1Confidence struct {
	Jaccard10   float64
	ScoreMargin float64
	DenseGap    float64
}

func distShapeQPP(cands []quivrplugin.Candidate) float64 {
	n := len(cands)
	if n < 6 {
		return 0
	}
	st := computeLegStats(cands)
	if st.std < 1e-9 {
		return 0
	}
	topMean := 0.0
	for i := 0; i < 5; i++ {
		topMean += cands[i].Score
	}
	topMean /= 5.0
	lo := min(24, n-1)
	hi := min(50, n)
	midMean := 0.0
	for i := lo; i < hi; i++ {
		midMean += cands[i].Score
	}
	midMean /= float64(max(1, hi-lo))
	return (topMean - midMean) / (st.std + 1e-9)
}

func computeStage1Confidence(dense, lexical []quivrplugin.Candidate, ranked []*recordBundle) stage1Confidence {
	conf := stage1Confidence{
		DenseGap: distShapeQPP(dense),
	}
	dTop := make(map[string]bool, 10)
	for _, c := range dense[:min(10, len(dense))] {
		dTop[recordKey(c)] = true
	}
	lTop := make(map[string]bool, 10)
	for _, c := range lexical[:min(10, len(lexical))] {
		lTop[recordKey(c)] = true
	}
	if len(dTop) > 0 && len(lTop) > 0 {
		inter := 0
		union := len(dTop)
		for k := range lTop {
			if dTop[k] {
				inter++
			} else {
				union++
			}
		}
		if union > 0 {
			conf.Jaccard10 = float64(inter) / float64(union)
		}
	}
	if len(ranked) >= 2 {
		top := ranked[0].FinalScore
		ref := ranked[min(9, len(ranked)-1)].FinalScore
		if top > 0 {
			conf.ScoreMargin = clamp01((top - ref) / top)
		}
	}
	return conf
}

type cascadeTier string

const (
	cascadeTierSkip cascadeTier = "skip"
	cascadeTierFast cascadeTier = "fast"
	cascadeTierFull cascadeTier = "full"
)

type cascadeThresholds struct {
	HighJaccard   float64
	HighMargin    float64
	HighDGap      float64
	MediumEnabled bool
	MediumJaccard float64
	MediumMargin  float64
	MediumDGap    float64
}

type cascadeDecision struct {
	Tier       cascadeTier
	Confidence stage1Confidence
}

// decideCascadeTier maps Stage-1 confidence signals to a 3-tier cascade action:
// high confidence skips reranking ("skip"), medium confidence runs a compact
// fast rerank ("fast") when enabled, and low confidence runs full reranking ("full").
func decideCascadeTier(conf stage1Confidence, th cascadeThresholds) cascadeTier {
	if conf.Jaccard10 >= th.HighJaccard &&
		conf.ScoreMargin >= th.HighMargin &&
		conf.DenseGap >= th.HighDGap {
		return cascadeTierSkip
	}
	if th.MediumEnabled &&
		conf.Jaccard10 >= th.MediumJaccard &&
		conf.ScoreMargin >= th.MediumMargin &&
		conf.DenseGap >= th.MediumDGap {
		return cascadeTierFast
	}
	return cascadeTierFull
}

func recordKey(c quivrplugin.Candidate) string {
	if c.RecordID != "" {
		return c.RecordID
	}
	return c.SegmentID
}

func joinUniqueTrimmed(lists ...[]string) string {
	return joinUniqueTrimmedSep(", ", lists...)
}

// joinUniqueTrimmedSep is joinUniqueTrimmed with a custom separator; [PERSONS]
// uses "; " because a name may itself hold a comma ("Kerry, John").
func joinUniqueTrimmedSep(sep string, lists ...[]string) string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	return strings.Join(out, sep)
}

// looksLikeFilename reports whether s is a bare media filename (for example
// "IMG_0042.JPG" or "dsc-1234.jpeg"). Ingest pipelines often copy the blob name
// into Title or segment text when a photo has no caption; such strings carry
// no semantics and must never count as caption evidence.
func looksLikeFilename(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return false
	}
	dot := strings.LastIndexByte(s, '.')
	if dot <= 0 || dot == len(s)-1 {
		return false
	}
	switch strings.ToLower(s[dot+1:]) {
	case "jpg", "jpeg", "png", "gif", "webp", "tif", "tiff", "heic", "heif", "bmp", "avif", "raw", "dng", "cr2", "nef":
		return true
	}
	return false
}

// semanticPhotoText trims raw and drops non-semantic filename strings.
func semanticPhotoText(raw string) string {
	s := strings.TrimSpace(raw)
	if looksLikeFilename(s) {
		return ""
	}
	return s
}

// photoTitleAndCaption extracts the semantic title and caption of a photo
// Record, ignoring bare filenames. The caption falls back from the best
// segment to the lead segment, lead passage and second segment.
func photoTitleAndCaption(b *recordBundle) (title, caption string) {
	title = semanticPhotoText(b.Title)
	if title == "" {
		title = semanticPhotoText(b.BestSeg.Title)
	}
	if title == "" && b.LeadSeg != nil {
		title = semanticPhotoText(b.LeadSeg.Title)
	}

	caption = semanticPhotoText(candidateBodyText(b.BestSeg))
	if caption == "" && b.LeadSeg != nil {
		_, leadBody := extractOpeningParts(*b.LeadSeg, title)
		caption = semanticPhotoText(leadBody)
		if caption == "" {
			caption = semanticPhotoText(candidateBodyText(*b.LeadSeg))
		}
	}
	if caption == "" && strings.TrimSpace(b.LeadPassage) != "" {
		caption = semanticPhotoText(stripLeadingTitle(title, b.LeadPassage))
	}
	if caption == "" && b.SecondSeg != nil {
		caption = semanticPhotoText(candidateBodyText(*b.SecondSeg))
	}
	caption = strings.TrimSpace(stripLeadingTitle(title, caption))
	return title, caption
}

// photoCaptionRunes returns the caption length (in runes) of a photo Record;
// 0 for captionless photos and for non-photo Records.
func photoCaptionRunes(b *recordBundle) int {
	if b == nil || !b.HasBestSeg || b.effectiveModality() != "image" {
		return 0
	}
	_, caption := photoTitleAndCaption(b)
	return utf8.RuneCountInString(caption)
}

// photoPersonsCap bounds the [PERSONS] line, label included: a fifth of the
// surrogate, at least 40 runes (two typical names fit at maxChars 200) and at
// most 300 like the title.
func photoPersonsCap(maxChars int) int {
	return min(300, max(40, maxChars/5))
}

// photoNoCaptionMarker is the reranker document of a photo Record without any
// caption, title or structured metadata. It keeps the photo out of the text
// surrogate path (which would label it a deep body excerpt) and gives the
// cross-encoder an explicit "nothing to judge" document.
const photoNoCaptionMarker = "[PHOTO] (no caption)"

// buildPhotoSurrogate formats a compact photo-aware surrogate for image Records:
//
//	[TITLE] ...
//	[PERSONS] a; b
//	[CAPTION] ...
//	[LOCATION] ...
//	[DATE] ...
//	[TOPICS] ...
//	[AUTHOR] ...
//
// Empty sections are omitted and the result is strictly capped at maxChars
// runes. The structured metadata lines get a guaranteed budget (each capped at
// maxChars/8 runes) and only the caption is truncated to fit, so a long caption
// never wipes [LOCATION] / [DATE] / [TOPICS] / [AUTHOR]. Photos without any
// caption, title or metadata return photoNoCaptionMarker so they never fall
// through to the text surrogate. Returns ("", false) only for non-photo
// Records.
//
// [PERSONS] lists CommonMetadata.Persons, the people the photo shows (IPTC
// PersonInImage, Plugin API 0.25), so the rerankers can tell who is shown from
// who the caption only mentions. It is capped at photoPersonsCap runes and
// counted before the caption budget, so caption truncation never removes it.
// Without persons the surrogate is byte-identical to the one before 0.25.
func buildPhotoSurrogate(b *recordBundle, maxChars int) (string, bool) {
	return buildPhotoSurrogateWithContext(b, maxChars, nil)
}

func buildPhotoSurrogateWithContext(b *recordBundle, maxChars int, aspects []string) (string, bool) {
	if b == nil || !b.HasBestSeg || maxChars <= 0 || b.effectiveModality() != "image" {
		return "", false
	}
	title, caption := photoTitleAndCaption(b)

	var location, dateStr, topics, author, persons string
	if m := b.CommonMetadata; m != nil {
		persons = joinUniqueTrimmedSep("; ", m.Persons)
		location = joinUniqueTrimmed(m.Place, m.Country)
		if t, ok := parsePublishedAt(m); ok {
			dateStr = t.UTC().Format("2006-01-02")
		} else if raw := strings.TrimSpace(m.PublishedAt); raw != "" {
			dateStr = raw
		}
		topics = joinUniqueTrimmed(m.Subjects, m.Tags)
		author = joinUniqueTrimmed(m.Author)
	}

	if title == "" && caption == "" && persons == "" && location == "" && dateStr == "" && topics == "" && author == "" {
		return truncateRunes(photoNoCaptionMarker, maxChars), true
	}

	var sections []string
	if title != "" {
		sections = append(sections, "[TITLE] "+truncateRunes(title, min(300, max(1, maxChars/4))))
	}
	if persons != "" {
		sections = append(sections, truncateRunes("[PERSONS] "+persons, photoPersonsCap(maxChars)))
	}
	lineCap := max(24, maxChars/8)
	var tailSections []string
	for _, kv := range [][2]string{{"[LOCATION] ", location}, {"[DATE] ", dateStr}, {"[TOPICS] ", topics}, {"[AUTHOR] ", author}} {
		if kv[1] != "" {
			tailSections = append(tailSections, truncateRunes(kv[0]+kv[1], lineCap))
		}
	}
	if caption != "" {
		const captionPrefix = "[CAPTION] "
		used := 0
		for _, sec := range sections {
			used += utf8.RuneCountInString(sec) + 1
		}
		for _, sec := range tailSections {
			used += utf8.RuneCountInString(sec) + 1
		}
		budget := maxChars - used - utf8.RuneCountInString(captionPrefix)
		if budget > 0 {
			if len(aspects) > 0 {
				caption = focusSnippet(caption, budget, aspects)
			} else {
				caption = truncateRunes(caption, budget)
			}
			sections = append(sections, captionPrefix+caption)
		}
	}
	sections = append(sections, tailSections...)
	res := strings.Join(sections, "\n")
	if utf8.RuneCountInString(res) > maxChars {
		return truncateRunes(res, maxChars), true
	}
	return res, true
}

// buildSurrogate builds the inverted-pyramid document text passed to the deep
// reranker, strictly capped at maxChars runes including zone labels.
func buildSurrogate(b *recordBundle, maxChars int) string {
	if !b.HasBestSeg || maxChars <= 0 {
		return ""
	}
	if photo, ok := buildPhotoSurrogate(b, maxChars); ok {
		return photo
	}
	var out strings.Builder
	explicitTitle := strings.TrimSpace(b.Title)
	if explicitTitle == "" {
		explicitTitle = strings.TrimSpace(b.BestSeg.Title)
	}
	bestIsLead := isLeadSegment(b.BestSeg)
	if bestIsLead {
		title, body := extractOpeningParts(b.BestSeg, explicitTitle)
		if title != "" {
			out.WriteString("[TITLE]: ")
			out.WriteString(truncateRunes(title, min(300, maxChars)))
		}
		if body != "" {
			if out.Len() > 0 {
				out.WriteString("\n\n")
			}
			out.WriteString("[LEAD]: ")
			out.WriteString(body)
		}
		if b.SecondSeg != nil && b.SecondSeg.SegmentID != b.BestSeg.SegmentID {
			secondText := strings.TrimSpace(candidateBodyText(*b.SecondSeg))
			if secondText != "" {
				out.WriteString("\n\n[SUPPORTING PASSAGE]: ")
				out.WriteString(truncateRunes(secondText, max(400, maxChars/3)))
			}
		}
	} else if b.LeadSeg != nil {
		title, leadBody := extractOpeningParts(*b.LeadSeg, explicitTitle)
		if title != "" {
			out.WriteString("[TITLE]: ")
			out.WriteString(truncateRunes(title, min(300, maxChars/4)))
		}
		if leadBody != "" {
			if out.Len() > 0 {
				out.WriteString("\n\n")
			}
			out.WriteString("[LEAD]: ")
			out.WriteString(truncateRunes(leadBody, min(600, maxChars/2)))
		}
		bestText := strings.TrimSpace(candidateBodyText(b.BestSeg))
		if bestText != "" {
			if out.Len() > 0 {
				out.WriteString("\n\n")
			}
			out.WriteString("[MATCHED DEEP PASSAGE]: ")
			out.WriteString(bestText)
		}
	} else if leadText := strings.TrimSpace(b.LeadPassage); leadText != "" {
		title := explicitTitle
		leadBody := stripLeadingTitle(title, leadText)
		if title != "" {
			out.WriteString("[TITLE]: ")
			out.WriteString(truncateRunes(title, min(300, maxChars/4)))
		}
		if leadBody != "" {
			if out.Len() > 0 {
				out.WriteString("\n\n")
			}
			out.WriteString("[LEAD]: ")
			out.WriteString(truncateRunes(leadBody, min(600, maxChars/2)))
		}
		bestText := strings.TrimSpace(candidateBodyText(b.BestSeg))
		if bestText != "" {
			if out.Len() > 0 {
				out.WriteString("\n\n")
			}
			out.WriteString("[MATCHED DEEP PASSAGE]: ")
			out.WriteString(bestText)
		}
	} else {
		if explicitTitle != "" {
			out.WriteString("[TITLE]: ")
			out.WriteString(truncateRunes(explicitTitle, min(300, maxChars/4)))
			out.WriteString("\n\n")
		}
		bestText := strings.TrimSpace(candidateBodyText(b.BestSeg))
		out.WriteString("[DEEP BODY EXCERPT — NOT IN ARTICLE LEAD]: ")
		out.WriteString(bestText)
	}
	res := out.String()
	if utf8.RuneCountInString(res) > maxChars {
		return truncateRunes(res, maxChars)
	}
	return res
}

// buildRerankDoc builds the reranker document for b. Photo Records use the
// compact photo surrogate capped at photoMaxChars (never above maxChars); every
// other Record keeps the full inverted-pyramid surrogate (or, when lead is set,
// the compact title+lead view) capped at maxChars.
func buildRerankDoc(b *recordBundle, maxChars, photoMaxChars int, lead bool) string {
	if photoMaxChars <= 0 || photoMaxChars > maxChars {
		photoMaxChars = maxChars
	}
	if photo, ok := buildPhotoSurrogate(b, photoMaxChars); ok {
		return photo
	}
	if lead {
		return buildLeadView(b, maxChars)
	}
	return buildSurrogate(b, maxChars)
}

// buildLeadView builds a compact title+lead view for the Recall Band, strictly
// bounded to maxChars runes.
func buildLeadView(b *recordBundle, maxChars int) string {
	if !b.HasBestSeg || maxChars <= 0 {
		return ""
	}
	if photo, ok := buildPhotoSurrogate(b, maxChars); ok {
		return photo
	}
	explicitTitle := strings.TrimSpace(b.Title)
	if explicitTitle == "" {
		explicitTitle = strings.TrimSpace(b.BestSeg.Title)
	}
	var title, body string
	if b.LeadSeg != nil {
		title, body = extractOpeningParts(*b.LeadSeg, explicitTitle)
	} else if isLeadSegment(b.BestSeg) {
		title, body = extractOpeningParts(b.BestSeg, explicitTitle)
	} else if leadText := strings.TrimSpace(b.LeadPassage); leadText != "" {
		title = explicitTitle
		body = stripLeadingTitle(title, leadText)
	} else {
		return buildSurrogate(b, maxChars)
	}
	var out strings.Builder
	if title != "" {
		out.WriteString("[TITLE]: ")
		out.WriteString(truncateRunes(title, min(300, maxChars)))
	}
	if body != "" {
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString("[LEAD]: ")
		out.WriteString(body)
	}
	res := out.String()
	if utf8.RuneCountInString(res) > maxChars {
		return truncateRunes(res, maxChars)
	}
	return res
}

// zScores standardizes values per query: (v - mean) / std (0 when flat).
func zScores(vals []float64) []float64 {
	out := make([]float64, len(vals))
	if len(vals) == 0 {
		return out
	}
	mean := 0.0
	for _, v := range vals {
		mean += v
	}
	mean /= float64(len(vals))
	varSum := 0.0
	for _, v := range vals {
		d := v - mean
		varSum += d * d
	}
	std := math.Sqrt(varSum / float64(len(vals)))
	if std < 1e-9 {
		return out
	}
	for i, v := range vals {
		out[i] = (v - mean) / std
	}
	return out
}

// confidenceGateWeight scales the reranker blend weight w by the reranker's
// confidence: conf = max(rawLogits) mapped linearly from [lo, hi] onto [0, 1]
// and clamped. A low maximum margin means the cross-encoder found nothing it
// is sure about, so the Stage-1 signal keeps more weight. The gate is disabled
// (returns w) when hi <= lo or there are no logits.
func confidenceGateWeight(rawLogits []float64, w, lo, hi float64) float64 {
	if len(rawLogits) == 0 || !(hi > lo) {
		return w
	}
	conf := slices.Max(rawLogits)
	return w * math.Min(1, math.Max(0, (conf-lo)/(hi-lo)))
}

// gatedZBlend blends the z-scored pooled reranker logits with the z-scored
// Stage-1 scores using the confidence-gated weight wq (see
// confidenceGateWeight). Logits from every modality are pooled and standardized
// together; there is no per-modality transform. It returns the blended scores
// and the effective weight wq.
func gatedZBlend(rawLogits, base []float64, w, lo, hi float64) ([]float64, float64) {
	wq := confidenceGateWeight(rawLogits, w, lo, hi)
	zr, zb := zScores(rawLogits), zScores(base)
	out := make([]float64, len(rawLogits))
	for i := range out {
		out[i] = wq*zr[i] + (1-wq)*zb[i]
	}
	return out, wq
}

func minMaxNormalize(vals []float64) []float64 {
	out := make([]float64, len(vals))
	if len(vals) == 0 {
		return out
	}
	lo, hi := slices.Min(vals), slices.Max(vals)
	if hi-lo < 1e-12 {
		for i := range out {
			out[i] = 0.5
		}
		return out
	}
	for i, v := range vals {
		out[i] = (v - lo) / (hi - lo)
	}
	return out
}

func dedupByRecord(cands []quivrplugin.Candidate) []quivrplugin.Candidate {
	seen := make(map[string]bool, len(cands))
	out := make([]quivrplugin.Candidate, 0, len(cands))
	sorted := make([]quivrplugin.Candidate, len(cands))
	copy(sorted, cands)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Score > sorted[j].Score })
	for _, c := range sorted {
		k := recordKey(c)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, c)
	}
	return out
}

func sortBundlesDeterministic(bundles []*recordBundle) {
	sort.SliceStable(bundles, func(i, j int) bool {
		if bundles[i].FinalScore != bundles[j].FinalScore {
			return bundles[i].FinalScore > bundles[j].FinalScore
		}
		return bundles[i].BestSeg.SegmentID < bundles[j].BestSeg.SegmentID
	})
}

// bimodalAlignSteepness is the logistic steepness, in logits, of both terms of
// the bimodal probability.
const bimodalAlignSteepness = 0.6

// bimodalProbability is the probability that a query wants both text and photo
// Records: high when the best text and best photo reranker scores are close
// (within gapThresh) and both clear floorThresh.
func bimodalProbability(maxText, maxPhoto, gapThresh, floorThresh float64) float64 {
	return sigmoid((gapThresh-math.Abs(maxText-maxPhoto))/bimodalAlignSteepness) *
		sigmoid((min(maxText, maxPhoto)-floorThresh)/bimodalAlignSteepness)
}

// applyBimodalAlign interleaves the reranked head of a mixed pool. With pBi the
// bimodal probability of the head's reranker scores, each modality's blended
// scores are lifted by pBi * (peakRef - peakM), so both modality peaks align at
// the top, and the r-th Record (0-based) of a modality loses
// lambda * pBi * log1p(r), a submodular decay that favours alternating
// modalities. The caller re-sorts. It does nothing (and returns false) when
// lambda is 0 or the head lacks a text or a photo Record, so the default
// configuration is bit-identical to the plain blend.
func applyBimodalAlign(head []*recordBundle, scores []float64, lambda, gapThresh, floorThresh float64) bool {
	if !(lambda > 0) {
		return false
	}
	byMod := map[bool][]*recordBundle{}
	maxScore := map[bool]float64{}
	for i, b := range head {
		photo := isPhotoBundle(b)
		if prev, ok := maxScore[photo]; !ok || scores[i] > prev {
			maxScore[photo] = scores[i]
		}
		byMod[photo] = append(byMod[photo], b)
	}
	if len(byMod[false]) == 0 || len(byMod[true]) == 0 {
		return false
	}
	pBi := bimodalProbability(maxScore[false], maxScore[true], gapThresh, floorThresh)
	peak := map[bool]float64{}
	for photo, bs := range byMod {
		sortBundlesDeterministic(bs)
		peak[photo] = bs[0].FinalScore
	}
	peakRef := max(peak[false], peak[true])
	for photo, bs := range byMod {
		lift := pBi * (peakRef - peak[photo])
		for r, b := range bs {
			b.FinalScore += lift - lambda*pBi*math.Log1p(float64(r))
		}
	}
	return true
}
