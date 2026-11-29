package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

var _ content.FacetReader = RecordStore{}

// CountFacets aggregates current eligible Record Versions in one statement,
// so every field sees the same snapshot. Arrays count documents, not members.
func (s RecordStore) CountFacets(ctx context.Context, org string, q content.FacetQuery) ([]content.Facet, error) {
	counted, err := facetRows(ctx, database(ctx, s.Pool), org, q, "")
	if err != nil {
		return nil, err
	}
	return decodeFacets(q.Fields, counted)
}

// rawBucket keeps PostgreSQL's JSON text of a value: ties order by it.
type rawBucket struct {
	Value json.RawMessage `json:"v"`
	Count int64           `json:"n"`
}

func decodeFacets(fields []content.FacetField, counted [][]rawBucket) ([]content.Facet, error) {
	out := make([]content.Facet, len(fields))
	for i, f := range fields {
		out[i] = content.Facet{Field: f.Field, Buckets: []content.FacetBucket{}}
		for _, raw := range counted[i] {
			b := content.FacetBucket{Count: raw.Count}
			if err := json.Unmarshal(raw.Value, &b.Value); err != nil {
				return nil, err
			}
			out[i].Buckets = append(out[i].Buckets, b)
		}
	}
	return out, nil
}

// facetRows counts each field's buckets; below, when set, keeps only Records
// whose ID sorts under it: a uniform sample, since Record IDs are hashes.
func facetRows(ctx context.Context, db querier, org string, q content.FacetQuery, below string) ([][]rawBucket, error) {
	out := make([][]rawBucket, len(q.Fields))
	if len(q.Records.FilterRoutes) == 0 || len(q.Fields) == 0 {
		return out, nil
	}
	var sql string
	var args []any
	if canUseFilterValuesFacets(q) {
		ready, err := filterValuesReady(ctx, db, org, q.Records.FilterRoutes)
		if err != nil {
			return nil, err
		}
		if ready {
			sql, args = filterValuesFacetRowsSQL(ctx, org, q, below)
		}
	}
	if sql == "" {
		sql, args = facetRowsSQL(ctx, org, q, below)
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var raw []byte
		b := rawBucket{}
		if err = rows.Scan(&i, &raw, &b.Count); err != nil {
			return nil, err
		}
		b.Value = raw
		out[i] = append(out[i], b)
	}
	return out, rows.Err()
}

// canUseFilterValuesFacets reports whether a query can aggregate directly from
// projection_metadata_filter_values instead of detoasting projection_metadata.data.
// Only single string / string_array fields without datetime range predicates use
// the index-only path so timestamp parsing and microsecond bounds keep exact parity.
func canUseFilterValuesFacets(q content.FacetQuery) bool {
	if len(q.Fields) != 1 || len(q.Records.FilterRoutes) == 0 {
		return false
	}
	t := q.Fields[0].Type
	if t != "string" && t != "string_array" {
		return false
	}
	for _, route := range q.Records.FilterRoutes {
		for _, rf := range route.Filters {
			if rf.Gte != "" || rf.Lte != "" || len(rf.AnyOf) == 0 {
				return false
			}
		}
	}
	return true
}

func filterValuesReady(ctx context.Context, db querier, org string, routes []content.CatalogFilterRoute) (bool, error) {
	gens := make([]string, 0, len(routes))
	seen := make(map[string]bool, len(routes))
	for _, r := range routes {
		if !seen[r.GenerationID] {
			seen[r.GenerationID] = true
			gens = append(gens, r.GenerationID)
		}
	}
	var ready bool
	err := db.QueryRow(ctx, `SELECT
 (SELECT count(*)=4 FROM pg_index WHERE indexrelid IN
  (to_regclass('projection_metadata_filter_source'),to_regclass('projection_metadata_filter_values_lookup'),
   to_regclass('projection_metadata_filter_dates_lookup'),to_regclass('projection_metadata_filter_pending')) AND indisvalid)
 AND NOT EXISTS(SELECT FROM projection_metadata WHERE organization=$1 AND generation_id=ANY($2::text[]) AND NOT filter_indexed)`, org, gens).Scan(&ready)
	return ready, err
}

func filterValuesFacetRowsSQL(ctx context.Context, org string, q content.FacetQuery, below string) (string, []any) {
	args := []any{org, q.Records.CorpusIDs}
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	rangeQuery := q.Records
	rangeQuery.Metadata = nil
	where := catalogRange(rangeQuery, &args)
	where += visibilityPredicate(ctx, &args, "records")

	f := q.Fields[0]
	where += " AND fv.organization=$1 AND fv.field=" + bind(f.Field) + "::text"

	branches := make([]string, 0, len(q.Records.FilterRoutes))
	for _, route := range q.Records.FilterRoutes {
		conds := []string{
			"fv.corpus_id=" + bind(route.CorpusID),
			"fv.generation_id=" + bind(route.GenerationID),
		}
		for _, rf := range route.Filters {
			rawVals := make([]string, 0, len(rf.AnyOf))
			for _, v := range rf.AnyOf {
				raw, _ := json.Marshal(v)
				rawVals = append(rawVals, string(raw))
			}
			conds = append(conds, "EXISTS(SELECT 1 FROM projection_metadata_filter_values mf WHERE mf.organization=fv.organization AND mf.corpus_id=fv.corpus_id AND mf.generation_id=fv.generation_id AND mf.version_id=fv.version_id AND mf.field="+bind(rf.Field)+"::text AND mf.value=ANY("+bind(rawVals)+"::text[]::jsonb[]))")
		}
		branches = append(branches, "("+strings.Join(conds, " AND ")+")")
	}
	where += " AND (" + strings.Join(branches, " OR ") + ")"
	if len(q.SourceNamespaces) > 0 {
		where += " AND records.namespace=ANY(" + bind(q.SourceNamespaces) + "::text[])"
	}
	if below != "" {
		where += ` AND records.id COLLATE "C" >= ` + bind(recordIDPrefix) + ` AND records.id COLLATE "C" < ` + bind(below)
	}
	where += " AND " + strings.ReplaceAll(eligibleVersionSQL, "r.", "records.")

	sql := `SELECT ` + bind(0) + `::int AS idx,fv.value AS value,count(*)::bigint AS count` +
		` FROM projection_metadata_filter_values fv` +
		` JOIN records ON records.organization=fv.organization AND records.corpus_id=fv.corpus_id AND records.current_version_id=fv.version_id` +
		` JOIN record_versions v ON v.organization=records.organization AND v.id=records.current_version_id` +
		` WHERE ` + where +
		` GROUP BY fv.value ORDER BY count DESC,fv.value::text COLLATE "C" LIMIT ` + bind(f.Limit)
	return sql, args
}

func facetRowsSQL(ctx context.Context, org string, q content.FacetQuery, below string) (string, []any) {
	args := []any{org, q.Records.CorpusIDs}
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	rangeQuery := q.Records
	rangeQuery.Metadata = nil
	where := catalogRange(rangeQuery, &args)
	where += visibilityPredicate(ctx, &args, "records")
	where += " AND (" + metadataRouteConditions(q.Records, &args) + ")"
	if len(q.SourceNamespaces) > 0 {
		where += " AND records.namespace=ANY(" + bind(q.SourceNamespaces) + "::text[])"
	}
	if below != "" {
		where += ` AND records.id COLLATE "C" >= ` + bind(recordIDPrefix) + ` AND records.id COLLATE "C" < ` + bind(below)
	}
	where += " AND " + strings.ReplaceAll(eligibleVersionSQL, "r.", "records.")

	columns := make([]string, 0, len(q.Fields))
	dateFields := []int{}
	for i, f := range q.Fields {
		column := fmt.Sprintf("f%d", i)
		raw := "pm.data -> " + bind(f.Field) + "::text"
		expr := "NULLIF(" + raw + ",'null'::jsonb)"
		if f.Type == "datetime" {
			// Truncate timestamps to their UTC calendar bucket before grouping
			// so distinct millisecond instants collapse to days/months/years.
			intervalArg := bind(f.Interval)
			expr = "CASE WHEN " + raw + " IS NOT NULL AND " + raw + " <> 'null'::jsonb THEN to_jsonb(to_char(date_trunc(" + intervalArg + "::text,(" + raw + " #>> '{}')::timestamptz AT TIME ZONE 'UTC'),'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')) END"
			dateFields = append(dateFields, i)
		}
		columns = append(columns, expr+" AS "+column)
	}

	const baseFrom = ` FROM records
 JOIN record_versions v ON v.organization=records.organization AND v.id=records.current_version_id
 JOIN projection_metadata pm ON pm.organization=records.organization AND pm.version_id=v.id
 WHERE `

	var sql string
	if len(q.Fields) == 1 {
		// A single field aggregates directly in a parallel scan without
		// materializing intermediate rows. Build exactly one branch so every
		// bound placeholder is referenced in the SQL.
		f := q.Fields[0]
		var branch string
		if f.Type == "string_array" {
			// Count equal arrays first so repeated arrays deduplicate once.
			branch = "(SELECT " + bind(0) + "::int AS idx,member.value AS value,sum(grouped.documents)::bigint AS count FROM (SELECT m.f0 AS raw_value,count(*) AS documents FROM matched m WHERE m.f0 IS NOT NULL GROUP BY 1) grouped CROSS JOIN LATERAL (SELECT DISTINCT value FROM jsonb_array_elements(grouped.raw_value)) member GROUP BY 2 ORDER BY count DESC,member.value::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
		} else {
			branch = "(SELECT " + bind(0) + "::int AS idx,m.f0 AS value,count(*)::bigint AS count FROM matched m WHERE m.f0 IS NOT NULL GROUP BY 2 ORDER BY count DESC,m.f0::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
		}
		sql = "WITH matched AS NOT MATERIALIZED (SELECT " + columns[0] + baseFrom + where + ") SELECT idx,value,count FROM " + branch + " counted ORDER BY idx,CASE WHEN idx=ANY(" + bind(dateFields) + `::int[]) THEN value::text END COLLATE "C",count DESC,value::text COLLATE "C"`
	} else {
		// Multiple fields share a single scan via GROUPING SETS so each field
		// aggregates independently (O(sum distinct) instead of the Cartesian
		// product of all fields), avoiding wide-tuple temp spills.
		idxCases := make([]string, len(q.Fields))
		valCases := make([]string, len(q.Fields))
		sets := make([]string, len(q.Fields))
		branches := make([]string, len(q.Fields))
		for i, f := range q.Fields {
			col := fmt.Sprintf("s.f%d", i)
			idxCases[i] = fmt.Sprintf("WHEN GROUPING(%s)=0 THEN %d", col, i)
			valCases[i] = fmt.Sprintf("WHEN GROUPING(%s)=0 THEN %s", col, col)
			sets[i] = "(" + col + ")"
			if f.Type == "string_array" {
				branches[i] = "(SELECT " + bind(i) + "::int AS idx,member.value AS value,sum(g.documents)::bigint AS count FROM grouped g CROSS JOIN LATERAL (SELECT DISTINCT value FROM jsonb_array_elements(g.value)) member WHERE g.idx=" + fmt.Sprint(i) + " GROUP BY 2 ORDER BY count DESC,member.value::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
			} else {
				branches[i] = "(SELECT g.idx,g.value,g.documents AS count FROM grouped g WHERE g.idx=" + fmt.Sprint(i) + " ORDER BY count DESC,g.value::text COLLATE \"C\" LIMIT " + bind(f.Limit) + ")"
			}
		}
		valCase := "CASE " + strings.Join(valCases, " ") + " END"
		sql = "WITH grouped AS MATERIALIZED (SELECT CASE " + strings.Join(idxCases, " ") + " END AS idx," + valCase + " AS value,count(*)::bigint AS documents FROM (SELECT " + strings.Join(columns, ",") + baseFrom + where + ") s GROUP BY GROUPING SETS (" + strings.Join(sets, ",") + ") HAVING " + valCase + " IS NOT NULL) SELECT idx,value,count FROM (" + strings.Join(branches, " UNION ALL ") + ") counted ORDER BY idx,CASE WHEN idx=ANY(" + bind(dateFields) + `::int[]) THEN value::text END COLLATE "C",count DESC,value::text COLLATE "C"`
	}
	return sql, args
}
