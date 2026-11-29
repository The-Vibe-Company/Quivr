package retrieval

import (
	"context"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// MetadataProjection publishes search and catalog projections from the same
// pinned mapping. A retry can repeat either write before coverage is committed.
type MetadataProjection struct {
	Projection
	Metadata content.MetadataWriter
}

func (p MetadataProjection) Publish(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	if err := p.Projection.Publish(ctx, g, org, corpusID, namespace, v, seg); err != nil {
		return err
	}
	if !g.MetadataProjected {
		return nil
	}
	return p.Metadata.SaveProjectionMetadata(ctx, org, v.ID, g.ID, content.ProjectionMetadata(v, g.Fields))
}

// VersionMetadata is the catalog metadata of one Version in a generation.
type VersionMetadata struct {
	VersionID string
	Values    map[string]any
}

// BatchMetadataWriter is an optional content.MetadataWriter capability that
// saves the catalog metadata of several Versions of one generation together.
// Its result equals SaveProjectionMetadata for each Version, in order.
type BatchMetadataWriter interface {
	SaveProjectionMetadataBatch(ctx context.Context, org, generationID string, items []VersionMetadata) error
}

// saveMetadata records the catalog metadata of published documents, through
// the writer's batch capability when it has one.
func (p MetadataProjection) saveMetadata(ctx context.Context, g content.Generation, org string, docs []DocumentProjection) error {
	if !g.MetadataProjected || len(docs) == 0 {
		return nil
	}
	if batch, ok := p.Metadata.(BatchMetadataWriter); ok {
		items := make([]VersionMetadata, len(docs))
		for i, d := range docs {
			items[i] = VersionMetadata{VersionID: d.Version.ID, Values: content.ProjectionMetadata(d.Version, g.Fields)}
		}
		return batch.SaveProjectionMetadataBatch(ctx, org, g.ID, items)
	}
	for _, d := range docs {
		if err := p.Metadata.SaveProjectionMetadata(ctx, org, d.Version.ID, g.ID, content.ProjectionMetadata(d.Version, g.Fields)); err != nil {
			return err
		}
	}
	return nil
}

func (p MetadataProjection) UpdateLexicalText(ctx context.Context, g content.Generation, org, corpusID string, updates []content.SegmentLexicalUpdate) error {
	updater, ok := p.Projection.(LexicalProjection)
	if !ok {
		return errors.New("projection does not support lexical text updates")
	}
	return updater.UpdateLexicalText(ctx, g, org, corpusID, updates)
}

func (p MetadataProjection) UsesRouteRankFusion(routes []Route) bool {
	fusion, ok := p.Projection.(RouteRankFusion)
	return ok && fusion.UsesRouteRankFusion(routes)
}

func (p MetadataProjection) AcceptsPendingVector() bool {
	pending, ok := p.Projection.(PendingVectorProjection)
	return ok && pending.AcceptsPendingVector()
}
