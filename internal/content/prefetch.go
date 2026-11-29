package content

import (
	"context"
)

// DerivationPrefetchBatch names one recipe's Versions and spaces whose
// immutable stored derivation metadata should be loaded in bulk.
type DerivationPrefetchBatch struct {
	Recipe     string
	VersionIDs []string
	Spaces     []string
	Paged      bool
}

type segPrefetchKey struct {
	org, recipe, versionID string
}

type embPrefetchKey struct {
	org, spaceID, segmentationID string
}

type pagePrefetchKey struct {
	org, recipe, versionID string
}

// DerivationPrefetch is an immutable, batch-scoped snapshot of stored
// segmentations, embedding group descriptors, and pending-page flags. It is
// read-only once constructed and safe for concurrent access across derive
// workers. Unprefetched keys always fall back to the underlying store.
type DerivationPrefetch struct {
	queriedSegs  map[segPrefetchKey]struct{}
	segs         map[segPrefetchKey]StoredSegmentation
	queriedEmbs  map[embPrefetchKey]struct{}
	embs         map[embPrefetchKey]StoredEmbeddingGroup
	queriedPages map[pagePrefetchKey]struct{}
	hasPages     map[pagePrefetchKey]bool
}

type derivationPrefetchKey struct{}

// WithDerivationPrefetch attaches a read-only derivation prefetch snapshot to ctx.
func WithDerivationPrefetch(ctx context.Context, p *DerivationPrefetch) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, derivationPrefetchKey{}, p)
}

func derivationPrefetchFrom(ctx context.Context) *DerivationPrefetch {
	p, _ := ctx.Value(derivationPrefetchKey{}).(*DerivationPrefetch)
	return p
}

func prefetchedSegmentation(ctx context.Context, org, versionID, recipe string) (StoredSegmentation, bool, bool) {
	p := derivationPrefetchFrom(ctx)
	if p == nil {
		return StoredSegmentation{}, false, false
	}
	key := segPrefetchKey{org: org, recipe: recipe, versionID: versionID}
	if _, ok := p.queriedSegs[key]; !ok {
		return StoredSegmentation{}, false, false
	}
	seg, found := p.segs[key]
	return seg, found, true
}

func prefetchedEmbeddingGroup(ctx context.Context, org, segmentationID, spaceID string) (StoredEmbeddingGroup, bool, bool) {
	p := derivationPrefetchFrom(ctx)
	if p == nil {
		return StoredEmbeddingGroup{}, false, false
	}
	key := embPrefetchKey{org: org, spaceID: spaceID, segmentationID: segmentationID}
	if _, ok := p.queriedEmbs[key]; !ok {
		return StoredEmbeddingGroup{}, false, false
	}
	group, found := p.embs[key]
	return group, found, true
}

// PrefetchedNoIngestionPages reports whether ctx carries a batch prefetch that
// confirmed no page 0 exists for (org, versionID, recipe).
func PrefetchedNoIngestionPages(ctx context.Context, org, versionID, recipe string) bool {
	p := derivationPrefetchFrom(ctx)
	if p == nil {
		return false
	}
	key := pagePrefetchKey{org: org, recipe: recipe, versionID: versionID}
	if _, ok := p.queriedPages[key]; !ok {
		return false
	}
	return !p.hasPages[key]
}

// PrefetchDerivation bulk-loads stored segmentations, embedding group
// descriptors, and pending ingestion page-0 flags for the requested batches.
// Any batch read error is ignored so per-Version fallback preserves exact
// error classification.
func (s Service) PrefetchDerivation(ctx context.Context, org string, batches []DerivationPrefetchBatch) *DerivationPrefetch {
	if len(batches) == 0 || ctx.Err() != nil {
		return nil
	}
	segStore, hasSegBatch := s.Baseline.(BatchSegmentationStore)
	if !hasSegBatch {
		return nil
	}
	embStore, hasEmbBatch := s.Embeddings.(BatchEmbeddingFileRepository)
	pageStore, hasPageBatch := s.Baseline.(BatchIngestionPageStore)

	p := &DerivationPrefetch{
		queriedSegs:  map[segPrefetchKey]struct{}{},
		segs:         map[segPrefetchKey]StoredSegmentation{},
		queriedEmbs:  map[embPrefetchKey]struct{}{},
		embs:         map[embPrefetchKey]StoredEmbeddingGroup{},
		queriedPages: map[pagePrefetchKey]struct{}{},
		hasPages:     map[pagePrefetchKey]bool{},
	}

	for _, b := range batches {
		if len(b.VersionIDs) == 0 || b.Recipe == "" {
			continue
		}
		storedSegs, err := segStore.StoredSegmentations(ctx, org, b.VersionIDs, b.Recipe)
		if err != nil {
			continue
		}
		foundSegIDs := make([]string, 0, len(storedSegs))
		foundVersionIDs := make([]string, 0, len(storedSegs))
		for _, vid := range b.VersionIDs {
			key := segPrefetchKey{org: org, recipe: b.Recipe, versionID: vid}
			p.queriedSegs[key] = struct{}{}
			if seg, ok := storedSegs[vid]; ok {
				p.segs[key] = seg
				foundSegIDs = append(foundSegIDs, seg.ID)
				foundVersionIDs = append(foundVersionIDs, vid)
			}
		}
		if len(foundSegIDs) == 0 {
			continue
		}
		if hasEmbBatch {
			for _, space := range b.Spaces {
				if space == "" {
					continue
				}
				groups, err := embStore.EmbeddingGroups(ctx, org, foundSegIDs, space)
				if err != nil {
					continue
				}
				for _, sid := range foundSegIDs {
					key := embPrefetchKey{org: org, spaceID: space, segmentationID: sid}
					p.queriedEmbs[key] = struct{}{}
					if group, ok := groups[sid]; ok {
						p.embs[key] = group
					}
				}
			}
		}
		if b.Paged && hasPageBatch {
			pages, err := pageStore.HasIngestionPages(ctx, org, foundVersionIDs, b.Recipe)
			if err != nil {
				continue
			}
			for _, vid := range foundVersionIDs {
				key := pagePrefetchKey{org: org, recipe: b.Recipe, versionID: vid}
				p.queriedPages[key] = struct{}{}
				if pages[vid] {
					p.hasPages[key] = true
				}
			}
		}
	}
	if len(p.queriedSegs) == 0 {
		return nil
	}
	return p
}
