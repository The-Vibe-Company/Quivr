package retrieval

import (
	"context"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// countingRegistry routes the Corpus to generation and counts its reads.
type countingRegistry struct {
	generation, space string
	reads             int
	routing           *content.IngestionRouting
}

func (r *countingRegistry) VectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.reads++
	return content.Generation{ID: r.generation, SpaceID: r.space, IngestionRouting: r.routing}, []content.SpaceCoverage{{GenerationRole: content.SpaceServed, Segments: int64(r.reads)}}, 10, nil
}

// Coverage is counted once per TTL and routed generation and space, not per
// search.
func TestCoverageIsReadOncePerTTLAndGeneration(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: 10 * time.Second, now: func() time.Time { return now }}
	registry := &countingRegistry{generation: "gen-a", space: "small@1"}
	route := Route{CorpusID: "corpus", Generation: content.Generation{ID: "gen-a", SpaceID: "small@1"}}
	read := func() int64 {
		t.Helper()
		spaces, _, err := cache.spaces(context.Background(), registry, "org", route)
		if err != nil {
			t.Fatal(err)
		}
		return spaces[0].Segments
	}
	read()
	now = now.Add(9 * time.Second)
	if read(); registry.reads != 1 {
		t.Fatalf("%d registry reads within the TTL, want 1", registry.reads)
	}
	now = now.Add(2 * time.Second)
	if read(); registry.reads != 2 {
		t.Fatalf("%d registry reads after the TTL, want 2", registry.reads)
	}
	registry.generation, route.Generation.ID = "gen-b", "gen-b"
	if got := read(); registry.reads != 3 || got != 3 {
		t.Fatalf("after a rebuild: %d reads, coverage %d; want the new generation read at once", registry.reads, got)
	}
	registry.space, route.Generation.SpaceID = "large@1", "large@1"
	if got := read(); registry.reads != 4 || got != 4 {
		t.Fatalf("after a space promotion: %d reads, coverage %d; want the promoted space read at once", registry.reads, got)
	}
	registry.routing = &content.IngestionRouting{Default: "example.first", Routes: map[string]string{"text/plain": "example.second"}}
	route.Generation.IngestionRouting = registry.routing
	if got := read(); registry.reads != 5 || got != 5 {
		t.Fatalf("after a source-route promotion: %d reads, coverage %d; want new serving-owner coverage at once", registry.reads, got)
	}

}

// One Organization's or Corpus's coverage never answers another's, even for
// the same generation id, and a change of a served space's owner is read at
// once.
func TestCoverageCacheIsolatesOrganizationsCorporaAndOwners(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }}
	registry := &countingRegistry{generation: "gen-a", space: "small@1"}
	route := Route{CorpusID: "corpus", Generation: content.Generation{ID: "gen-a", SpaceID: "small@1"}}
	read := func(org string, r Route) int64 {
		t.Helper()
		spaces, _, err := cache.spaces(context.Background(), registry, org, r)
		if err != nil {
			t.Fatal(err)
		}
		return spaces[0].Segments
	}
	if got := read("org-a", route); got != 1 {
		t.Fatalf("first read: coverage %d", got)
	}
	if got := read("org-b", route); registry.reads != 2 || got != 2 {
		t.Fatalf("another Organization: %d reads, coverage %d; want its own read", registry.reads, got)
	}
	other := route
	other.CorpusID = "corpus-2"
	if got := read("org-a", other); registry.reads != 3 || got != 3 {
		t.Fatalf("another Corpus: %d reads, coverage %d; want its own read", registry.reads, got)
	}
	if got := read("org-a", route); registry.reads != 3 || got != 1 {
		t.Fatalf("cached Corpus: %d reads, coverage %d; want the first answer", registry.reads, got)
	}
	owned := route
	owned.Generation.Spaces = []content.GenerationSpace{{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.first"}}
	moved := owned
	moved.Generation.Spaces = []content.GenerationSpace{{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.second"}}
	if coverageKey("org-a", "corpus", owned.Generation) == coverageKey("org-a", "corpus", moved.Generation) {
		t.Fatal("a served space's new owner must change the coverage key")
	}
}

func BenchmarkCoverageCacheHit(b *testing.B) {
	g := content.Generation{ID: "gen-a", SpaceID: "small@1", SpacesProjected: true, Spaces: []content.GenerationSpace{
		{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.text"},
		{ID: "image@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.image", Index: &content.VectorIndex{Quantization: content.QuantizationRQ8}},
	}, IngestionRouting: &content.IngestionRouting{Default: "example.text", Routes: map[string]string{"image/jpeg": "example.image"}}}
	registry := &generationRegistry{g: g}
	cache := &CoverageCache{TTL: time.Hour}
	route := Route{CorpusID: "corpus", Generation: g}
	ctx := context.Background()
	if _, _, err := cache.spaces(ctx, registry, "org", route); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := cache.spaces(ctx, registry, "org", route); err != nil {
			b.Fatal(err)
		}
	}
	if registry.reads != 1 {
		b.Fatalf("%d registry reads, want the first only", registry.reads)
	}
}

// generationRegistry answers with a fixed generation and counts its reads.
type generationRegistry struct {
	g     content.Generation
	reads int
}

func (r *generationRegistry) VectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.reads++
	return r.g, []content.SpaceCoverage{{GenerationRole: content.SpaceServed}}, 1, nil
}

// Grant changes advance the canonical revision. Model the resolver on a
// second process, whose cached Sources can still report the old revision.
type coveragePolicy struct {
	visibility.Resolver
	current, observed int64
}

func (p *coveragePolicy) Sources(context.Context, string, string, []string) (visibility.Sources, error) {
	return visibility.Sources{Revision: p.observed}, nil
}

func (p *coveragePolicy) Current(_ context.Context, _ string, revisions map[string]int64) (bool, error) {
	same := revisions["corpus"] == p.current
	p.observed = p.current
	return same, nil
}

type coverageProjection struct {
	Projection
	policy *coveragePolicy
}

func (p coverageProjection) VisibilityResolver() visibility.Resolver { return p.policy }

type delegatedRegistry struct {
	g     content.Generation
	grant visibility.Grant
	reads int
}

func (r *delegatedRegistry) VectorSpaces(ctx context.Context, _, _ string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.reads++
	principals, _ := visibility.Principals(ctx)
	var count int64
	if r.grant.Allows(principals) {
		count = 1
	}
	return r.g, []content.SpaceCoverage{{Segments: count}}, count, nil
}

func TestDelegatedCoverageInvalidatesImmediatelyOnGrantRevocation(t *testing.T) {
	now := time.Unix(0, 0)
	policy := &coveragePolicy{current: 1, observed: 1}
	g := content.Generation{ID: "generation", SpaceID: "space"}
	registry := &delegatedRegistry{g: g, grant: visibility.Grant{
		Visibility: visibility.Restricted, AllowedPrincipals: []string{"role:reader"},
	}}
	s := Service{
		Registry:   registry,
		Projection: MetadataProjection{Projection: coverageProjection{policy: policy}},
		Coverage:   &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }},
	}
	routes := []Route{{CorpusID: "corpus", Generation: g}}
	read := func(principal string, want int64, reads int) {
		t.Helper()
		ctx := visibility.WithPrincipals(t.Context(), []string{principal})
		covered, err := s.resolveCoverage(ctx, "org", routes)
		if err != nil {
			t.Fatal(err)
		}
		if got := covered[0].total; got != want || registry.reads != reads {
			t.Fatalf("revision %d, principal %s: coverage %d, registry reads %d, want %d and %d", policy.current, principal, got, registry.reads, want, reads)
		}
	}
	read("role:reader", 1, 1)
	read("role:reader", 1, 1)
	read("role:other", 0, 2)
	registry.grant = visibility.Grant{}
	policy.current++
	read("role:reader", 0, 3) // Revoked while the old revision is locally cached.
	read("role:reader", 0, 4) // Cache under the newly observed revision.
	read("role:reader", 0, 4)
	now = now.Add(5 * time.Second)
	read("role:reader", 0, 5)
}
