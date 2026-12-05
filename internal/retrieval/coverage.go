package retrieval

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

const (
	coverageEntries      = 4096
	delegatedCoverageTTL = 5 * time.Second
)

// CoverageCache keeps, for a short time, the vector spaces of each Corpus's
// routed generation and how much of the Corpus each covers. Counting that
// coverage reads every current segment of the Corpus: about 90 ms of a
// 270 ms search on a 5,000-document Corpus (THE-779), growing with the
// Corpus, for figures a retrieval plugin reads as an indication. A search
// may therefore see coverage up to TTL old; a change of routed generation or
// of its spaces (a rebuild, a space promotion) is seen at once, because both
// are part of the key.
type CoverageCache struct {
	TTL time.Duration
	// now is the clock; nil is time.Now.
	now     func() time.Time
	mu      sync.Mutex
	entries map[coverageCacheKey]*list.Element
	recent  list.List
}

type coverageCacheKey struct {
	generation string
	principals [sha256.Size]byte
	revision   int64
}

type coverageEntry struct {
	key     coverageCacheKey
	spaces  []content.SpaceCoverage
	total   int64
	expires time.Time
}

func (c *CoverageCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// delegatedCoverage pins coverage reuse to revisions confirmed against the
// canonical store for this request. A missing snapshot bypasses shared reuse.
type delegatedCoverage struct {
	org        string
	principals [sha256.Size]byte
	revisions  map[string]int64
}

type coverageVisibilityKey struct{}

func (p MetadataProjection) VisibilityResolver() visibility.Resolver {
	if source, ok := p.Projection.(VisibilityProjection); ok {
		return source.VisibilityResolver()
	}
	return nil
}

func (s Service) coverageContext(ctx context.Context, org string, routes []Route) context.Context {
	principals, enforced := visibility.Principals(ctx)
	source, ok := s.Projection.(VisibilityProjection)
	if s.Coverage == nil || s.Coverage.TTL <= 0 || !enforced || !ok {
		return ctx
	}
	revisions := make(map[string]int64, len(routes))
	err := guard(ctx, "coverage.visibility_revision", func() error {
		resolver := source.VisibilityResolver()
		if resolver == nil {
			return nil
		}
		observed := make([]int64, len(routes))
		errs := readEach(ctx, len(routes), "coverage.visibility_source", func(ctx context.Context, i int) error {
			sources, err := resolver.Sources(ctx, org, routes[i].CorpusID, nil)
			observed[i] = sources.Revision
			return err
		})
		for i, err := range errs {
			if err != nil {
				return err
			}
			revisions[routes[i].CorpusID] = observed[i]
		}
		// Sources can come from an in-process snapshot. One bulk read
		// confirms all revisions and evicts stale partitions on mismatch.
		current, err := resolver.Current(ctx, org, revisions)
		if !current || err != nil {
			clear(revisions)
		}
		return err
	})
	if err != nil || len(revisions) == 0 {
		return ctx
	}
	sorted := slices.Clone(principals)
	slices.Sort(sorted)
	digest, _ := json.Marshal(sorted)
	return context.WithValue(ctx, coverageVisibilityKey{}, delegatedCoverage{org, sha256.Sum256(digest), revisions})
}

// spaces describes the spaces of a route's generation, from the cache while
// fresh, else from the registry.
func (c *CoverageCache) spaces(ctx context.Context, registry SpaceRegistry, org string, r Route) ([]content.SpaceCoverage, int64, error) {
	_, enforced := visibility.Principals(ctx)
	proof, _ := ctx.Value(coverageVisibilityKey{}).(delegatedCoverage)
	revision, checked := proof.revisions[r.CorpusID]
	if c == nil || enforced && (!checked || proof.org != org) {
		_, spaces, total, err := registry.VectorSpaces(ctx, org, r.CorpusID)
		return spaces, total, err
	}
	key := coverageCacheKey{generation: coverageKey(org, r.CorpusID, r.Generation)}
	ttl := c.TTL
	if enforced {
		key.principals, key.revision = proof.principals, revision
		ttl = min(ttl, delegatedCoverageTTL)
	}
	now := c.clock()
	c.mu.Lock()
	if e := c.entries[key]; e != nil {
		entry := e.Value.(coverageEntry)
		if now.Before(entry.expires) {
			c.recent.MoveToFront(e)
			c.mu.Unlock()
			return entry.spaces, entry.total, nil
		}
		c.recent.Remove(e)
		delete(c.entries, key)
	}
	c.mu.Unlock()
	g, spaces, total, err := registry.VectorSpaces(ctx, org, r.CorpusID)
	if err != nil {
		return nil, 0, err
	}
	// Routing or its served space moved between the two reads: serve this
	// answer, keep nothing.
	if coverageKey(org, r.CorpusID, g) != key.generation {
		return spaces, total, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[coverageCacheKey]*list.Element)
	}
	entry := coverageEntry{key: key, spaces: spaces, total: total, expires: now.Add(ttl)}
	if e := c.entries[key]; e != nil {
		e.Value = entry
		c.recent.MoveToFront(e)
	} else {
		if len(c.entries) >= coverageEntries {
			old := c.recent.Back()
			delete(c.entries, old.Value.(coverageEntry).key)
			c.recent.Remove(old)
		}
		c.entries[key] = c.recent.PushFront(entry)
	}
	return spaces, total, nil
}

// coverageKey identifies a Corpus's routed generation and everything that
// decides its coverage: its served space, its spaces' roles and owners, and
// its ingestion routing. The spaces and the routing are encoded together, in
// one marshal, and each field is separated by a byte no identifier contains.
func coverageKey(org, corpusID string, g content.Generation) string {
	shape, _ := json.Marshal(struct {
		Spaces  []content.GenerationSpace
		Routing *content.IngestionRouting
	}{g.Spaces, g.IngestionRouting})
	return strings.Join(append([]string{org, corpusID, g.ID, g.SpaceID, string(shape)}, g.VectorSpaces()...), "\x00")
}
