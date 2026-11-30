package retrieval

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// coverageEntries bounds the Corpora a CoverageCache holds; past it the
// cache starts over.
const coverageEntries = 4096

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
	entries map[string]coverageEntry
}

type coverageEntry struct {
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

// spaces describes the spaces of a route's generation, from the cache while
// fresh, else from the registry. Delegated descriptions depend on principals
// and bypass the shared cache.
func (c *CoverageCache) spaces(ctx context.Context, registry SpaceRegistry, org string, r Route) ([]content.SpaceCoverage, int64, error) {
	if _, enforced := visibility.Principals(ctx); c == nil || enforced {
		_, spaces, total, err := registry.VectorSpaces(ctx, org, r.CorpusID)
		return spaces, total, err
	}
	key := coverageKey(org, r.CorpusID, r.Generation)
	c.mu.Lock()
	e, ok := c.entries[key]
	c.mu.Unlock()
	if ok && c.clock().Before(e.expires) {
		return e.spaces, e.total, nil
	}
	g, spaces, total, err := registry.VectorSpaces(ctx, org, r.CorpusID)
	if err != nil {
		return nil, 0, err
	}
	// Routing or its served space moved between the two reads: serve this
	// answer, keep nothing.
	if coverageKey(org, r.CorpusID, g) != key {
		return spaces, total, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= coverageEntries {
		c.entries = map[string]coverageEntry{}
	}
	c.entries[key] = coverageEntry{spaces: spaces, total: total, expires: c.clock().Add(c.TTL)}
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
