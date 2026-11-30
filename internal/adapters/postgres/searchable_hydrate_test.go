package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// Owns the single-round-trip SQL merge and corpus scope fencing in Hydrate:
// packed source_ranges resolve inside hydrateSQL without a second statement,
// reuse the primary part's blob when part_key matches, and preserve ErrConflict
// on missing source parts.
func TestHydrateSQLMergesPackedSourcesAndScopeFence(t *testing.T) {
	hydrateSQL := hydrateSQL("")
	for _, fragment := range []string{
		"WHERE $6::boolean OR corpus_id=ANY($7::text[])",
		"AND ($6::boolean OR r.corpus_id=ANY($7::text[]))",
		"jsonb_typeof(c.derivation->'source_ranges')='array'",
		"ORDER BY sr.ordinality",
		"WHERE sr.part_key<>c.part_key AND (vp.organization,vp.version_id,vp.part_key)>=(c.organization,c.version_id,sr.part_key)",
		"WHERE sr.part_key<>c.part_key AND sp.blob_id IS NOT NULL AND (cb.organization,cb.blob_id)>=(c.organization,sp.blob_id)",
		"WHERE (sr.part_key=c.part_key AND b.blob_id IS NOT NULL) OR sb.blob_id IS NOT NULL",
		"'ordinal',coalesce((c.derivation->>'ordinal')::integer,0)",
		"v.extensions->'quivr.metadata'->'data' AS common_metadata",
		"coalesce(c.title,'')",
		"FROM accepted_revisions ar",
		"FROM segmentations s",
		"coalesce(s.segment_count,0)",
	} {
		if !strings.Contains(hydrateSQL, fragment) {
			t.Fatalf("hydrateSQL missing expected clause %q", fragment)
		}
	}

	// One statement serves hits and leads: each hit's accepted revision is
	// sought once, for its title and its serving owner; its rollback gap is
	// one primary-key probe behind the batch's gap check; the served-space
	// scan runs once per generation; leads reuse the hits' fences.
	for fragment, want := range map[string]int{
		"FROM accepted_revisions ar":     1,
		"FROM routing_coverage_gaps gap": 2, // batch check, per-hit probe
		"jsonb_array_elements(":          2, // served spaces, packed source ranges
		"FROM projection_coverage pc":    1,
		"FROM segments sg":               2, // hits, leads
	} {
		if got := strings.Count(hydrateSQL, fragment); got != want {
			t.Fatalf("hydrateSQL has %d of %q, want %d", got, fragment, want)
		}
	}
	if !strings.Contains(hydrateSQL, "(gap.epoch,gap.organization,gap.record_id)=(gaps.epoch,c.organization,v.record_id)") ||
		!strings.Contains(hydrateSQL, "ORDER BY sg.organization,sg.segmentation_id,coalesce((sg.derivation->>'ordinal')::integer,0),sg.id LIMIT 1) lead") ||
		!strings.Contains(hydrateSQL, "FROM hits h WHERE h.include_lead AND coalesce((h.derivation->>'ordinal')::integer,0)>0") ||
		!strings.Contains(hydrateSQL, "ORDER BY h.organization,h.version_id,h.segmentation_id,h.generation_id,h.evaluation_plugin,h.n) h") ||
		!strings.Contains(hydrateSQL, "CROSS JOIN LATERAL (SELECT sg.id,sg.part_key,sg.start_offset,sg.end_offset,sg.text_sha256,sg.derivation FROM segments sg") ||
		!strings.Contains(hydrateSQL, "WHERE NOT c.lead AND so.id IS NOT NULL AND sp.id IS NOT NULL AND (k.organization_id,k.segment_id)>=(so.id,c.segment_id)") ||
		!strings.Contains(hydrateSQL, "WHERE (ce.organization_id,ce.segment_id,ce.space_id)>=(k.organization_id,k.id,sp.id)") ||
		!strings.Contains(hydrateSQL, "WHERE (cc.organization_id,cc.file_id,cc.generation_id)>=(ce.organization_id,ce.file_id,c.generation_id)") {
		t.Fatal("hydrateSQL must probe gaps by primary key, seek leads in segments_lead order from authorized hits and use full-key embedding coverage seeks that skip leads and unembedded spaces")
	}
	// The caller's access predicate fences hits, before leads are derived from
	// them, and binds after the per-candidate lead requests.
	acl, args := hydrationVisibility(visibility.WithPrincipals(context.Background(), []string{"reader"}), corpus.Scope{Organization: "org"}, []content.Candidate{{SegmentID: "s1", GenerationID: "g1", IncludeLead: true}}, true)
	if !strings.Contains(acl, "EXISTS (SELECT 1 FROM records visible_record") || !strings.Contains(acl, "$9::text[]") || len(args) != 9 {
		t.Fatalf("access predicate %q with %d args; want the Record ACL bound as $9 after $8", acl, len(args))
	}
	withACL := hydrateHeadSQL + acl + hydrateTailSQL
	hits, at, leads := strings.Index(withACL, "hits AS MATERIALIZED ("), strings.Index(withACL, acl), strings.Index(withACL, "), leads AS MATERIALIZED (")
	if hits < 0 || at < hits || leads < at+len(acl) {
		t.Fatal("hydrateSQL must apply the access predicate inside hits, before leads")
	}
	if strings.Contains(recheckSQL, "$8") || !strings.Contains(hydrateSQL, "$8::boolean[]") {
		t.Fatal("only hydrateSQL binds per-candidate lead requests")
	}

	// hydrationArgs binds scope wildcard vs explicit corpus allowlist cleanly.
	cs := []content.Candidate{{SegmentID: "s1", GenerationID: "g1"}}
	allArgs := hydrationArgs(corpus.Scope{Organization: "org", Corpora: []string{"*"}}, cs)
	if len(allArgs) != 7 || allArgs[5] != true || len(allArgs[6].([]string)) != 0 {
		t.Fatalf("wildcard args = %#v; want allCorpora=true, empty corpora slice", allArgs)
	}
	scopedArgs := hydrationArgs(corpus.Scope{Organization: "org", Corpora: []string{"c1", "c2"}}, cs)
	if len(scopedArgs) != 7 || scopedArgs[5] != false || len(scopedArgs[6].([]string)) != 2 {
		t.Fatalf("scoped args = %#v; want allCorpora=false, 2 corpora", scopedArgs)
	}
	nilArgs := hydrationArgs(corpus.Scope{Organization: "org"}, cs)
	if nilArgs[5] != false || nilArgs[6].([]string) == nil {
		t.Fatalf("nil corpora args = %#v; want non-nil empty slice", nilArgs)
	}

	// decodeHydratedSources preserves ordering and rejects missing parts.
	if got, err := decodeHydratedSources(0, nil); err != nil || got != nil {
		t.Fatalf("non-packed decode = %v, %v; want nil, nil", got, err)
	}
	raw := []byte(`[{"part_key":"p1","start":0,"end":4,"key":"k1","sha256":"h1","size":10},{"part_key":"p2","start":2,"end":8,"key":"k2","sha256":"h2","size":20}]`)
	got, err := decodeHydratedSources(2, raw)
	if err != nil || len(got) != 2 || got[0].Range.PartKey != "p1" || got[0].Blob.Key != "k1" || got[1].Range.PartKey != "p2" || got[1].Blob.Size != 20 {
		t.Fatalf("packed decode = %+v, %v", got, err)
	}
	if _, err = decodeHydratedSources(3, raw); !errors.Is(err, content.ErrConflict) {
		t.Fatalf("missing source part err = %v; want ErrConflict", err)
	}
	if _, err = decodeHydratedSources(1, nil); !errors.Is(err, content.ErrConflict) {
		t.Fatalf("null sources on packed segment err = %v; want ErrConflict", err)
	}

	// Manifest coalescing runs before primary content_blobs lookup so coalesced
	// legacy multi-part candidates skip the primary blob seek.
	mbPos := strings.Index(hydrateSQL, "FROM content_blobs mb")
	bPos := strings.Index(hydrateSQL, "FROM content_blobs b")
	if mbPos < 0 || bPos < 0 || mbPos >= bPos || !strings.Contains(hydrateSQL, "AND mb.blob_id IS NULL AND p.blob_id IS NOT NULL") {
		t.Fatalf("hydrateSQL must resolve manifest_blob before gating primary content_blobs on mb.blob_id IS NULL")
	}

	// Shard sizing keeps small batches and tiny pools single-statement, gives
	// each shard at least hydrateShardMin (16) candidates, and caps fan-out at
	// hydrateMaxShards (12) shards and a quarter of MaxConns.
	for _, tc := range []struct {
		candidates int
		maxConns   int32
		want       int
	}{
		{candidates: 1, maxConns: 16, want: 1},
		{candidates: 12, maxConns: 16, want: 1},
		{candidates: 31, maxConns: 100, want: 1},
		{candidates: 32, maxConns: 100, want: 2},
		{candidates: 50, maxConns: 16, want: 3},
		{candidates: 63, maxConns: 16, want: 3},
		{candidates: 64, maxConns: 16, want: 4},
		{candidates: 96, maxConns: 16, want: 4},
		{candidates: 200, maxConns: 16, want: 4},
		{candidates: 200, maxConns: 100, want: 12},
		{candidates: 200, maxConns: 1, want: 1},
		{candidates: 200, maxConns: 7, want: 1},
		{candidates: 200, maxConns: 8, want: 2},
		{candidates: 200, maxConns: 12, want: 3},
		{candidates: 200, maxConns: 47, want: 11},
		{candidates: 200, maxConns: 48, want: 12},
		{candidates: 1000, maxConns: 100, want: 12},
	} {
		if got := hydrateShards(tc.candidates, tc.maxConns); got != tc.want {
			t.Fatalf("hydrateShards(%d, %d) = %d, want %d", tc.candidates, tc.maxConns, got, tc.want)
		}
	}
	// Whatever the batch and pool, a search holds at most a quarter of the
	// pool (one connection on a pool under four), at most hydrateMaxShards,
	// and never a shard under hydrateShardMin candidates.
	for candidates := 1; candidates <= 400; candidates++ {
		for maxConns := int32(1); maxConns <= 64; maxConns++ {
			got := hydrateShards(candidates, maxConns)
			if got < 1 || got > hydrateMaxShards || got > max(1, int(maxConns/4)) || got > 1 && candidates/got < hydrateShardMin {
				t.Fatalf("hydrateShards(%d, %d) = %d breaks the pool or shard-size bound", candidates, maxConns, got)
			}
		}
	}
}

// Owns the SQL shape of Candidate.SkipEmbeddingCheck: a batch that skips no
// embedding check is the plain statement with no extra parameter, and a
// masked batch binds its mask after the access predicate and gates every
// embedding-coverage relation on it.
func TestHydrateSQLMasksEmbeddingCoverage(t *testing.T) {
	if hydrationSkipMask([]content.Candidate{{SegmentID: "s1"}, {SegmentID: "s2", IncludeLead: true}}) != nil {
		t.Fatal("a batch that skips no embedding check must bind no mask")
	}
	if got := hydrationSkipMask([]content.Candidate{{SegmentID: "s1"}, {SegmentID: "s2", SkipEmbeddingCheck: true}}); len(got) != 2 || got[0] || !got[1] {
		t.Fatalf("mask = %v; want [false true]", got)
	}
	if hydrateTailSQL != hydrateTail("") || strings.Contains(hydrateTailSQL, "::boolean[])[") {
		t.Fatal("the unmasked tail must be the plain statement")
	}
	acl, args := hydrationVisibility(visibility.WithPrincipals(context.Background(), []string{"reader"}), corpus.Scope{Organization: "org"}, []content.Candidate{{SegmentID: "s1", GenerationID: "g1", SkipEmbeddingCheck: true}}, true)
	masked := hydrateHeadSQL + acl + hydrateSkippingTailSQL(len(args)+1)
	if !strings.Contains(acl, "$9::text[]") || strings.Contains(hydrateHeadSQL+acl, "$10") {
		t.Fatal("the mask must bind after the access predicate's parameters")
	}
	for fragment, want := range map[string]int{
		"embedding_space<>'' AND NOT coalesce(($10::boolean[])[n::integer],false))":                                 2, // storage_orgs, storage_space_ids
		"sp.space_id=c.embedding_space AND NOT coalesce(($10::boolean[])[c.n::integer],false)":                      1,
		"WHERE NOT c.lead AND so.id IS NOT NULL AND sp.id IS NOT NULL AND (k.organization_id,k.segment_id)>=(so.id": 1,
	} {
		if got := strings.Count(masked, fragment); got != want {
			t.Fatalf("masked hydrateSQL has %d of %q, want %d", got, fragment, want)
		}
	}
	if strings.Replace(strings.ReplaceAll(masked, " AND NOT coalesce(($10::boolean[])[n::integer],false)", ""), " AND NOT coalesce(($10::boolean[])[c.n::integer],false)", "", 1) != hydrateSQL(acl) {
		t.Fatal("the mask must change nothing but the embedding-coverage gates")
	}
}
