package retrieval_test

import (
	"context"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// inlineLeadBaseline is a content.LeadHydrator: Hydrate attaches the lead of
// a candidate that asks for it, as PostgreSQL does in its one lookup.
type inlineLeadBaseline struct {
	*richBaseline
	// hydrations counts lookups and their fence rechecks (this baseline has
	// no narrow rechecker); leadHydrated counts leads hydrated as candidates.
	hydrations   int
	leadHydrated int
	leadAsked    int
	noLead       bool
}

func (b *inlineLeadBaseline) HydratesLeads() bool { return true }

func (b *inlineLeadBaseline) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	b.hydrations++
	for _, c := range cs {
		if c.SegmentID == "seg-lead" {
			b.leadHydrated++
		}
	}
	out, err := b.richBaseline.Hydrate(ctx, scope, cs)
	if err != nil {
		return nil, err
	}
	lead, err := b.richBaseline.Hydrate(ctx, scope, []content.Candidate{{SegmentID: "seg-lead", GenerationID: "gen-rich"}})
	if err != nil {
		return nil, err
	}
	shared := lead[0]
	for i, c := range cs {
		l, ok := out[i]
		if !ok || !c.IncludeLead || l.SegmentationID != "segmentation-1" || l.Segment.Derivation.Ordinal == 0 {
			continue
		}
		b.leadAsked++
		if !b.noLead {
			l.Lead = &shared
		}
		out[i] = l
	}
	return out, nil
}

// A LeadHydrator's inline lead reaches the ranker with no LeadSegments lookup
// and no second hydration; a ranker that did not ask for leads, or a composed
// profile whose inner hits were hydrated without them, keeps the located path.
func TestInlineLeadPassagesNeedNoSecondLookup(t *testing.T) {
	gen := content.Generation{ID: "gen-rich", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "core.ingest.e5-small@1"}
	proj := &spaceProjection{bySpace: map[string][]content.Candidate{"": {
		{SegmentID: "seg-deep", GenerationID: gen.ID, Score: 0.9},
		{SegmentID: "seg-legacy", GenerationID: gen.ID, Score: 0.5},
	}}}
	search := func(t *testing.T, base *inlineLeadBaseline, ranker retrieval.Ranker, router retrieval.ProfileRouter) {
		t.Helper()
		svc := retrieval.Service{Routing: spaceRouting{"corpus": gen}, Projection: proj, Ranker: ranker, ProfilesRouter: router, Content: content.Service{Baseline: base, Blobs: richBlobs{}}}
		if _, err := svc.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", CorpusIDs: []string{"corpus"}, Profile: "default", Mode: "lexical", Limit: 5}); err != nil {
			t.Fatalf("Search: %v", err)
		}
	}

	t.Run("inline lead", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}}
		ranker := &richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0", includeLead: true, maxCand: 250, reqK: 200}
		search(t, base, ranker, nil)
		if base.leadCalls != 0 || base.hydrations != 2 || base.leadHydrated != 0 || base.leadAsked != 2 {
			t.Fatalf("LeadSegments calls %d, hydrations %d, lead hydrations %d, leads asked %d; want 0, one lookup and its recheck, 0, 2", base.leadCalls, base.hydrations, base.leadHydrated, base.leadAsked)
		}
		deep, legacy := ranker.served[0].Candidates[0], ranker.served[0].Candidates[1]
		if deep.LeadPassage != richLeadText || legacy.LeadPassage != "" {
			t.Fatalf("lead passages = %q, %q; want %q, none", deep.LeadPassage, legacy.LeadPassage, richLeadText)
		}
	})

	t.Run("no other lead", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}, noLead: true}
		ranker := &richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0", includeLead: true}
		search(t, base, ranker, nil)
		if base.leadCalls != 0 || base.hydrations != 2 || base.leadHydrated != 0 {
			t.Fatalf("LeadSegments calls %d, hydrations %d, lead hydrations %d; want 0, one lookup and its recheck, 0", base.leadCalls, base.hydrations, base.leadHydrated)
		}
		if got := ranker.served[0].Candidates[0].LeadPassage; got != "" {
			t.Fatalf("lead passage %q for a segmentation without another lead", got)
		}
	})

	t.Run("without include_lead", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}}
		ranker := &richRanker{id: "example.rich", apiRange: ">=0.21.0 <0.22.0"}
		search(t, base, ranker, nil)
		if base.leadCalls != 0 || base.leadAsked != 0 || ranker.served[0].Candidates[0].LeadPassage != "" {
			t.Fatalf("leads resolved without include_lead: calls %d, asked %d, %+v", base.leadCalls, base.leadAsked, ranker.served[0].Candidates[0])
		}
	})

	t.Run("composed profile", func(t *testing.T) {
		base := &inlineLeadBaseline{richBaseline: &richBaseline{}}
		inner := &richRanker{id: "inner.retrieve", apiRange: ">=0.20.0 <0.21.0"}
		outer := &richRanker{id: "outer.rerank", apiRange: ">=0.21.0 <0.22.0", primitive: plugins.PrimitiveProfile, includeLead: true,
			requires: []plugins.Requirement{{Plugin: "inner.retrieve", Version: ">=0.1.0 <2.0.0", Profiles: []string{"default"}}}}
		search(t, base, outer, staticRouter{rankers: map[string]retrieval.Ranker{"default": outer, "inner.retrieve/default": inner}})
		if base.leadCalls != 1 || base.leadHydrated == 0 {
			t.Fatalf("LeadSegments calls %d, lead hydrations %d for inner hits hydrated without leads; want 1 and the lead hydrated", base.leadCalls, base.leadHydrated)
		}
		if got := outer.served[0].Candidates[0].LeadPassage; got != richLeadText {
			t.Fatalf("composed lead passage %q, want %q", got, richLeadText)
		}
	})
}
