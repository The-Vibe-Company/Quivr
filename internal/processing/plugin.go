package processing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// IngestionPlugin is the pinned ingestion plugin as the engine calls it. Its
// spaces are named by key ("<space id>@<space version>").
type IngestionPlugin interface {
	Descriptor() IngestionDescriptor
	// SegmentAndEmbed cuts a Version's text Parts and embeds each segment in
	// the given spaces (none: the segments alone, when SegmentsOnly). A
	// terminal refusal or an answer the engine refuses is
	// content.ErrIngestionRefused; any other error is retried.
	SegmentAndEmbed(ctx context.Context, org, corpusID string, v content.Version, spaces []string) ([]PluginSegment, error)
}

// IngestionDescriptor is the metadata of one resolved ingestion owner. Spaces
// lists enabled keys in served-first order; VectorSpaces includes every declared
// space. Treat its maps and slices as read-only and keep it with the plugin
// for the entire logical work step.
type IngestionDescriptor struct {
	PluginID       string
	PluginVersion  string
	RegistrationID string
	Configuration  json.RawMessage
	// InputPrices names every declared space; nil means its price is unknown.
	InputPrices  map[string]*float64
	Recipe       string
	Producer     string
	Provenance   json.RawMessage
	Spaces       []string
	VectorSpaces map[string]content.VectorSpace
	SegmentsOnly bool
	// Paged derives and durably records vectors before publishing negotiated cuts.
	Paged bool
	// Images means the owner receives a Version's image Blob Parts (Plugin
	// API 0.20 with a space indexing images); pages never carry them.
	Images bool
	// MaxResponseBytes bounds one segment_and_embed answer (zero: unbounded).
	MaxResponseBytes int
}

type PluginPage struct {
	Segments []PluginSegment
	Next     json.RawMessage
}

// PagedIngestionPlugin bounds each provider/transport call, never total coverage.
type PagedIngestionPlugin interface {
	SegmentAndEmbedPage(context.Context, string, string, content.Version, []string, json.RawMessage) (PluginPage, error)
}

func (d IngestionDescriptor) Owns(space string) bool {
	_, ok := d.VectorSpaces[space]
	return ok
}

func (d IngestionDescriptor) VectorSpace(space string) (content.VectorSpace, bool) {
	value, ok := d.VectorSpaces[space]
	return value, ok
}

// PluginSegment is one segment a plugin returned, with a vector per space key.
type workBinder interface{ Bind(context.Context) error }

func (d PluginDeriver) bind(ctx context.Context) error {
	if p, ok := d.Plugin.(workBinder); ok {
		return p.Bind(ctx)
	}
	return nil
}

type PluginSegment struct {
	content.SegmentInput
	Vectors map[string][]float32
}

// PluginDeriver derives Versions through the pinned ingestion plugin for
// generations whose served space it owns. It stores the Segmentation and an
// Embedding Artifact per segment and space, so enrichment and rebuilds reuse
// them and call the plugin again only for what is missing.
type PluginDeriver struct {
	Content    content.Service
	Plugin     IngestionPlugin
	descriptor *IngestionDescriptor
}

// Routed resolves ingestion by the Version's accepted source media type,
// and resolves query/backfill work by the vector space's owner.
type Routed interface {
	Ingestor(context.Context, string) IngestionPlugin
	ForSpace(context.Context, string) IngestionPlugin
}

func (d PluginDeriver) forVersion(ctx context.Context, v content.Version) PluginDeriver {
	if r, ok := d.Plugin.(Routed); ok {
		d.Plugin = r.Ingestor(ctx, v.SourceMediaType)
		d.descriptor = nil
		return d.described()
	}
	return d.resolved(ctx)
}
func (d PluginDeriver) forSpace(ctx context.Context, space string) PluginDeriver {
	if r, ok := d.Plugin.(Routed); ok {
		d.Plugin = r.ForSpace(ctx, space)
		d.descriptor = nil
		return d.described()
	}
	return d.resolved(ctx)
}

type ingestionFailure struct {
	plugin IngestionPlugin
	cause  error
}

func (e *ingestionFailure) Error() string { return e.cause.Error() }
func (e *ingestionFailure) Unwrap() error { return e.cause }
func (d PluginDeriver) failure(err error) error {
	if err == nil {
		return nil
	}
	return &ingestionFailure{plugin: d.Plugin, cause: err}
}

// Bound resolves one source route (or a backfill target owner) for an entire step.
func (d PluginDeriver) Bound(ctx context.Context, mediaType string, spaces []string) DerivationDriver {
	if len(spaces) > 0 {
		return d.forSpace(ctx, spaces[0])
	}
	return d.forVersion(ctx, content.Version{SourceMediaType: mediaType})
}
func (d PluginDeriver) ServedSpace(g content.Generation) string {
	if d.Plugin == nil {
		return ""
	}
	return g.ServedFor(content.PluginOfRecipe(d.described().descriptor.Recipe))
}

// Serves checks the routed owner's served space of a generation.
func (d PluginDeriver) Serves(ctx context.Context, v content.Version, g content.Generation) error {
	d = d.forVersion(ctx, v)
	if d.Plugin == nil || !d.owns(g.ServedFor(content.PluginOfRecipe(d.descriptor.Recipe))) {
		return d.failure(ErrSpaceUnowned)
	}
	return nil
}

// Pinned is an ingestion plugin that decides whether work pinned to its plan
// stops after a call failed with cause: a diagnostic when the plugin stayed
// unreachable, or can no longer serve the work, after it left the active
// plan (plugins.Unreachable); nil to keep retrying.
type Pinned interface {
	Gone(ctx context.Context, cause error) (*content.Diagnostic, error)
}

func (d PluginDeriver) resolved(ctx context.Context) PluginDeriver {
	if r, ok := d.Plugin.(Routed); ok {
		d.Plugin = r.Ingestor(ctx, "")
		d.descriptor = nil
	}
	return d.described()
}

func (d PluginDeriver) described() PluginDeriver {
	if d.Plugin != nil && d.descriptor == nil {
		descriptor := d.Plugin.Descriptor()
		d.descriptor = &descriptor
	}
	return d
}

// Gone is the diagnostic that stops work pinned to a plan after cause
// (Pinned), or nil to keep retrying.
func (d PluginDeriver) Gone(ctx context.Context, cause error) (*content.Diagnostic, error) {
	var failure *ingestionFailure
	if errors.As(cause, &failure) {
		d.Plugin = failure.plugin
	} else {
		d = d.resolved(ctx)
	}
	if p, ok := d.Plugin.(Pinned); ok {
		return p.Gone(ctx, cause)
	}
	return nil, nil
}

// Owns reports whether the plugin the plan names for ctx owns a space.
func (d PluginDeriver) Owns(ctx context.Context, space string) bool {
	return d.Plugin != nil && d.forSpace(ctx, space).owns(space)
}

// PrefetchDerivation bulk-loads immutable stored segmentations, embedding
// group descriptors, and pending page-0 flags for a batch of Versions,
// returning a context decorator that exposes the batch snapshot to Derive and
// Segment calls. It returns nil when the underlying stores do not support
// batch prefetch or when nothing was prefetched.
func (d PluginDeriver) PrefetchDerivation(ctx context.Context, org string, versions []content.Version, g content.Generation) func(context.Context) context.Context {
	if d.Plugin == nil || len(versions) == 0 {
		return nil
	}
	byRecipe := map[string]int{}
	var batches []content.DerivationPrefetchBatch
	for _, v := range versions {
		owner := d.forVersion(ctx, v)
		if owner.Plugin == nil || owner.descriptor == nil || owner.descriptor.Recipe == "" {
			continue
		}
		recipe := owner.descriptor.Recipe
		idx, ok := byRecipe[recipe]
		if !ok {
			idx = len(batches)
			byRecipe[recipe] = idx
			batches = append(batches, content.DerivationPrefetchBatch{
				Recipe: recipe,
				Spaces: owner.owned(g),
				Paged:  owner.descriptor.Paged,
			})
		}
		batches[idx].VersionIDs = append(batches[idx].VersionIDs, v.ID)
	}
	prefetch := d.Content.PrefetchDerivation(ctx, org, batches)
	if prefetch == nil {
		return nil
	}
	return func(c context.Context) context.Context {
		return content.WithDerivationPrefetch(c, prefetch)
	}
}

func (d PluginDeriver) owns(space string) bool { return d.Plugin != nil && d.descriptor.Owns(space) }

// Segment returns a Version's plugin segmentation for its baseline: the
// stored one, or else the plugin's segments alone, stored, so the Version is
// searchable by keyword without waiting for any embedding backend. A plugin
// limited to Plugin API 0.6 answers segments and vectors in one call; both
// are stored, the vectors in the generation's spaces it owns or, for a
// generation it does not serve, in the spaces the deployment enables. A
// paged plugin does the same except for a Version with image Blob Parts that
// fits one whole-item call (segmentsFirst).
func (d PluginDeriver) Segment(ctx context.Context, org, corpusID string, v content.Version, g content.Generation) (content.Segmentation, error) {
	seg, _, err := d.segmentBaseline(ctx, org, corpusID, v, g, false)
	return seg, err
}

// segmentBaseline can also return the vectors already needed to establish the
// baseline. A segments-first owner still never calls the embedding provider
// to publish its lexical baseline.
func (d PluginDeriver) segmentBaseline(ctx context.Context, org, corpusID string, v content.Version, g content.Generation, withData bool) (seg content.Segmentation, data []content.EmbeddingData, err error) {
	d = d.forVersion(ctx, v)
	defer func() { err = d.failure(err) }()
	if err = d.bind(ctx); err != nil {
		return
	}
	if d.Plugin == nil {
		return seg, nil, ErrSpaceUnowned
	}
	first := d.segmentsFirst(v)
	spaces := d.owned(g)
	seg, err = d.Content.PluginSegmentationOf(ctx, org, v, d.descriptor.Recipe)
	if !errors.Is(err, corpus.ErrNotFound) && (err != nil || !d.descriptor.Paged || first) {
		if err == nil && withData && len(spaces) > 0 && (!first || d.descriptor.Paged) {
			// A whole-item refusal can also have taken the vectors-first
			// branch. Reuse complete artifacts on a publication retry.
			var complete bool
			data, complete, err = d.stored(ctx, org, corpusID, v, seg, spaces)
			if err == nil && complete {
				err = d.completeStoredPages(ctx, org, v, spaces)
			}
		}
		return
	}
	withVectors := func() (content.Segmentation, []content.EmbeddingData, error) {
		if len(spaces) == 0 {
			spaces = d.descriptor.Spaces
		}
		seg, data, err := d.derive(ctx, org, corpusID, v, spaces)
		if !withData {
			data = nil
		}
		return seg, data, err
	}
	if !first {
		return withVectors()
	}
	var segments []PluginSegment
	if d.descriptor.Paged {
		// One whole-item call with no space: no page is stored, and an item
		// the owner can only page keeps the vectors-first path.
		segments, err = d.Plugin.SegmentAndEmbed(ctx, org, corpusID, v, nil)
		// Stage 2 must embed these exact segments in one whole-item call:
		// pages never carry Blob Parts, so a paged retry would cut the
		// Version differently and its stored segmentation would refuse it.
		// When the answer with vectors may not fit, start with vectors.
		if wholeItemRefused(err) || err == nil && !d.vectorAnswerFits(segments) {
			return withVectors()
		}
	} else {
		segments, _, err = d.segmentAndEmbed(ctx, org, corpusID, v, nil)
	}
	if err != nil {
		return seg, nil, err
	}
	seg, err = d.save(ctx, org, v, segments)
	return seg, nil, err
}

// vectorAnswerFits estimates whether a whole-item answer with segments and a
// vector in every declared space of the owner stays within its response bound. The
// estimate is generous: 16 bytes per float and 1 KiB per segment beside its
// lexical text (escaped at most six bytes per byte) and provenance.
func (d PluginDeriver) vectorAnswerFits(segments []PluginSegment) bool {
	limit := d.descriptor.MaxResponseBytes
	if limit <= 0 {
		return true
	}
	floats := 0
	for _, space := range d.descriptor.VectorSpaces {
		floats += space.Dimensions
	}
	total := 0
	for _, s := range segments {
		total += floats*16 + 1024 + 6*len(s.LexicalText) + len(s.Provenance)
		if total > limit {
			return false
		}
	}
	return true
}

// segmentsFirst reports whether the baseline stores segments alone (Stage 1,
// no space) and leaves every vector to enrichment (Stage 2). A segments-only
// owner always does, unless it pages: a paged owner may negotiate finer cuts
// with its embedding provider, so a text Version waits for its vectors. A
// Version with image Blob Parts that fits one whole-item call is cut the same
// way with or without a space, so its caption and metadata are searchable by
// keyword while the visual embedding runs.
func (d PluginDeriver) segmentsFirst(v content.Version) bool {
	if !d.descriptor.SegmentsOnly {
		return false
	}
	return !d.descriptor.Paged || d.wholeImageItem(v)
}

// PreparesSegments reports whether the owner routed for a source media type
// is segments-only and unpaged, the owners PrepareSegments supports.
func (d PluginDeriver) PreparesSegments(ctx context.Context, sourceMediaType string) bool {
	return d.forVersion(ctx, content.Version{SourceMediaType: sourceMediaType}).preparesSegments()
}

func (d PluginDeriver) preparesSegments() bool {
	return d.Plugin != nil && d.descriptor.SegmentsOnly && !d.descriptor.Paged
}

// PrepareSegments invokes a segments-only owner without persisting facts for
// a Version which has not been published yet. Paged and combined providers
// retain their existing materialize-first path.
func (d PluginDeriver) PrepareSegments(ctx context.Context, org, corpusID string, v content.Version) (seg content.Segmentation, supported bool, err error) {
	d = d.forVersion(ctx, v)
	if !d.preparesSegments() {
		return seg, false, nil
	}
	if err = d.bind(ctx); err != nil {
		return seg, true, d.failure(err)
	}
	segments, _, err := d.segmentAndEmbed(ctx, org, corpusID, v, nil)
	if err != nil {
		return seg, true, d.failure(err)
	}
	inputs := make([]content.SegmentInput, len(segments))
	for i, s := range segments {
		inputs[i] = s.SegmentInput
	}
	seg, err = content.PluginSegmentation(org, v, d.descriptor.Recipe, d.descriptor.Provenance, inputs)
	if err != nil {
		return seg, true, content.Refused("the ingestion plugin answered segments outside the Version's text Parts")
	}
	return seg, true, nil
}

// owned lists the generation's spaces the pinned plugin owns.
func (d PluginDeriver) owned(g content.Generation) []string {
	var spaces []string
	for _, key := range g.VectorSpaces() {
		if d.descriptor.Owns(key) {
			spaces = append(spaces, key)
		}
	}
	return spaces
}

// Derive returns a Version's plugin segmentation and its vectors in every
// space of the generation the plugin owns, the served one included.
func (d PluginDeriver) Derive(ctx context.Context, org, corpusID string, v content.Version, g content.Generation) (seg content.Segmentation, data []content.EmbeddingData, err error) {
	d = d.forVersion(ctx, v)
	defer func() { err = d.failure(err) }()
	if err = d.bind(ctx); err != nil {
		return
	}
	if d.Plugin == nil {
		return seg, nil, ErrSpaceUnowned
	}
	spaces := d.owned(g)
	if !d.owns(g.ServedFor(content.PluginOfRecipe(d.descriptor.Recipe))) || len(spaces) == 0 {
		return content.Segmentation{}, nil, fmt.Errorf("%w: the pinned ingestion plugin does not own space %s", ErrSpaceUnowned, g.SpaceID)
	}
	return d.derive(ctx, org, corpusID, v, spaces)
}

// derive reuses the stored segmentation and artifacts and calls the plugin
// only when a vector is missing. The plugin's segments must then be the
// stored ones: a plugin that answers other segments is refused.
func (d PluginDeriver) derive(ctx context.Context, org, corpusID string, v content.Version, spaces []string) (content.Segmentation, []content.EmbeddingData, error) {
	seg, err := d.Content.PluginSegmentationOf(ctx, org, v, d.descriptor.Recipe)
	switch {
	case err == nil:
		data, complete, err := d.stored(ctx, org, corpusID, v, seg, spaces)
		if err != nil {
			return seg, data, err
		}
		if complete {
			return seg, data, d.completeStoredPages(ctx, org, v, spaces)
		}
	case !errors.Is(err, corpus.ErrNotFound):
		return seg, nil, err
	}
	segments, usedPages, err := d.segmentAndEmbed(ctx, org, corpusID, v, spaces)
	if err != nil {
		return seg, nil, err
	}
	seg, err = d.save(ctx, org, v, segments)
	if err != nil {
		return seg, nil, err
	}
	data, err := d.saveVectors(ctx, org, corpusID, v, seg, spaces, segments)
	if errors.Is(err, content.ErrConflict) || errors.Is(err, content.ErrInvalid) {
		return seg, nil, content.Refused("the ingestion plugin answered a vector that differs from the stored artifact")
	}
	if err == nil && usedPages {
		err = d.completePages(ctx, org, v, spaces)
	}
	return seg, data, err
}

// saveVectors adopts canonical output and writes each space as one durable file.
func (d PluginDeriver) saveVectors(ctx context.Context, org, corpusID string, v content.Version, seg content.Segmentation, spaces []string, segments []PluginSegment) ([]content.EmbeddingData, error) {
	data := make([]content.EmbeddingData, 0, len(seg.Segments)*len(spaces))
	for _, key := range spaces {
		space, _ := d.descriptor.VectorSpace(key)
		group := make([]content.EmbeddingData, 0, len(seg.Segments))
		for i, p := range seg.Segments {
			group = append(group, content.EmbeddingData{Artifact: content.EmbeddingInput(org, corpusID, v, seg, p, space, d.descriptor.Producer), Vector: segments[i].Vectors[key]})
		}
		stored, err := d.Content.SaveEmbeddingGroup(ctx, seg, space, group)
		if err != nil {
			return nil, err
		}
		data = append(data, stored...)
	}
	return data, nil
}

// ErrSegmentsDiffer reports that the plugin cuts a Version into other
// segments than the segmentation being filled: only a rebuild can move the
// Version to them.
var ErrSegmentsDiffer = errors.New("segments differ")

// Fill returns the vectors of seg's segments in the given spaces, for a
// backfill. seg is the segmentation a generation projects, which an earlier
// version of the plugin may have made. Stored artifacts are reused;
// otherwise the plugin embeds the Version in those spaces only, and its
// segments must have seg's Parts and offsets (ErrSegmentsDiffer). Each
// vector is stored as an Embedding Artifact of seg's segment.
func (d PluginDeriver) Fill(ctx context.Context, org, corpusID string, v content.Version, seg content.Segmentation, spaces []string) (_ []content.EmbeddingData, err error) {
	if len(spaces) > 0 {
		d = d.forSpace(ctx, spaces[0])
	} else {
		d = d.resolved(ctx)
	}
	defer func() { err = d.failure(err) }()
	for _, key := range spaces {
		if !d.owns(key) {
			return nil, fmt.Errorf("%w: the pinned ingestion plugin does not own space %s", ErrSpaceUnowned, key)
		}
	}
	data, complete, err := d.stored(ctx, org, corpusID, v, seg, spaces)
	if err != nil {
		return data, err
	}
	if complete {
		return data, d.completeStoredPages(ctx, org, v, spaces)
	}
	segments, usedPages, err := d.segmentAndEmbed(ctx, org, corpusID, v, spaces)
	if err != nil {
		return nil, err
	}
	if len(segments) != len(seg.Segments) {
		return nil, ErrSegmentsDiffer
	}
	for i, p := range seg.Segments {
		if s := segments[i]; s.PartKey != p.PartKey || s.Start != p.Start || s.End != p.End || !slices.Equal(s.SourceRanges, p.Derivation.SourceRanges) || len(s.SourceRanges) > 0 && s.SourceSeparator != p.Derivation.SourceSeparator {
			return nil, ErrSegmentsDiffer
		}
	}
	data, err = d.saveVectors(ctx, org, corpusID, v, seg, spaces, segments)
	if errors.Is(err, content.ErrConflict) || errors.Is(err, content.ErrInvalid) {
		return nil, fmt.Errorf("%w: a vector differs from the stored artifact", content.ErrIngestionRefused)
	}
	if err == nil && usedPages {
		err = d.completePages(ctx, org, v, spaces)
	}
	return data, err
}

// FillIndependent derives an owner's own segmentation and vectors for a
// backfill. Unlike Fill, it does not require the owner to serve the
// generation: an evaluation owner may have no projection yet, so derive
// creates its segmentation and artifacts before the caller publishes them.
// When the owner's segmentation and artifacts already exist, derive reuses
// them and preserves its stored-cut conflict policy.
func (d PluginDeriver) FillIndependent(ctx context.Context, org, corpusID string, v content.Version, spaces []string) (_ content.Segmentation, _ []content.EmbeddingData, err error) {
	if len(spaces) == 0 {
		return content.Segmentation{}, nil, ErrSpaceUnowned
	}
	d = d.forSpace(ctx, spaces[0])
	defer func() {
		err = d.failure(err)
	}()
	if err = d.bind(ctx); err != nil {
		return content.Segmentation{}, nil, err
	}
	if d.Plugin == nil {
		return content.Segmentation{}, nil, ErrSpaceUnowned
	}
	for _, key := range spaces {
		if !d.owns(key) {
			return content.Segmentation{}, nil, fmt.Errorf("%w: the pinned ingestion plugin does not own space %s", ErrSpaceUnowned, key)
		}
	}
	return d.derive(ctx, org, corpusID, v, spaces)
}

// save stores the plugin's segments as the Version's segmentation. Another
// answer already stored for the Version is a refusal: the plugin is not
// deterministic, and search would change under a rebuild.
func (d PluginDeriver) save(ctx context.Context, org string, v content.Version, segments []PluginSegment) (content.Segmentation, error) {
	inputs := make([]content.SegmentInput, len(segments))
	for i, s := range segments {
		inputs[i] = s.SegmentInput
	}
	seg, err := content.PluginSegmentation(org, v, d.descriptor.Recipe, d.descriptor.Provenance, inputs)
	if err != nil {
		return seg, content.Refused("the ingestion plugin answered segments outside the Version's text Parts")
	}
	if err = d.Content.SaveSegmentation(ctx, org, v, seg); err != nil {
		if errors.Is(err, content.ErrConflict) || errors.Is(err, content.ErrInvalid) {
			return seg, content.Refused("the ingestion plugin answered segments that differ from the segmentation stored for this Version")
		}
		return seg, err
	}
	return seg, nil
}

// stored loads the verified artifact of every segment in every space; it is
// incomplete when one is missing.
func (d PluginDeriver) stored(ctx context.Context, org, corpusID string, v content.Version, seg content.Segmentation, spaces []string) ([]content.EmbeddingData, bool, error) {
	data := make([]content.EmbeddingData, 0, len(seg.Segments)*len(spaces))
	for _, key := range spaces {
		space, _ := d.descriptor.VectorSpace(key)
		inputs := make([]content.Embedding, 0, len(seg.Segments))
		for _, p := range seg.Segments {
			inputs = append(inputs, content.EmbeddingInput(org, corpusID, v, seg, p, space, d.descriptor.Producer))
		}
		stored, complete, err := d.Content.LoadEmbeddingGroup(ctx, inputs)
		if err != nil || !complete {
			return nil, false, err
		}
		data = append(data, stored...)
	}
	return data, true, nil
}
