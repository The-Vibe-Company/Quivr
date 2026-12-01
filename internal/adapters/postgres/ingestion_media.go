package postgres

// The accepted command retains verified companions in input order, including
// for Versions published before companion routing. History retention only
// clears commands for Versions that cannot serve again (deadVersionSQL).
// Normalized Parts may have different roles and contain other Blobs.
func companionMediaTypesSQL(revision string) string {
	companion := revision + ".command->'companions'"
	return `CASE WHEN jsonb_typeof(` + companion + `)='array' THEN ARRAY(
 SELECT part.value->'content'->>'media_type'
 FROM jsonb_array_elements(` + companion + `) WITH ORDINALITY part
 ORDER BY part.ordinality) END`
}

// routedMediaTypeSQL mirrors content.IngestionRouting.MediaType. Evaluation
// retains the source media key when neither source nor companion has a route.
func routedMediaTypeSQL(revision string, hasRoute func(string) string) string {
	source := `COALESCE(NULLIF(` + revision + `.source_media_type,''),'text/plain')`
	companions := revision + ".command->'companions'"
	media := `(part.value->'content'->>'media_type')`
	return `(CASE WHEN jsonb_typeof(` + companions + `)='array' AND NOT (` + hasRoute(source) + `) THEN
 COALESCE((SELECT ` + media + ` FROM jsonb_array_elements(` + companions + `) WITH ORDINALITY part
 WHERE ` + hasRoute(media) + ` ORDER BY part.ordinality LIMIT 1),` + source + `)
 ELSE ` + source + ` END)`
}

func routedOwnerSQL(routing, revision string) string {
	owner := func(mediaType string) string { return routing + `->'routes'->>` + mediaType }
	key := routedMediaTypeSQL(revision, func(mediaType string) string {
		return owner(mediaType) + " IS NOT NULL"
	})
	return `COALESCE(` + owner(key) + `,` + routing + `->>'default','')`
}

func planMediaTypeSQL(plan, revision string) string {
	return routedMediaTypeSQL(revision, func(mediaType string) string {
		return `EXISTS(SELECT FROM pipeline_plan_roles route_role WHERE route_role.plan_id=` + plan + `
 AND route_role.role='ingestion-route:'||` + mediaType + `)`
	})
}

func sourceOwnerSQL(routing, revision string) string {
	return `COALESCE(` + routing + `->'routes'->>COALESCE(NULLIF(` + revision + `.source_media_type,''),'text/plain'),` + routing + `->>'default','')`
}

// Preserve legacy source coverage until the preferred projection has indexed
// companion media fields. A pre-upgrade evaluation cannot replace that coverage.
func servingCoverageOwnerSQL(routing, revision, coverage, generationID string) string {
	coverageKey := `(` + coverage + `.organization,` + coverage + `.version_id,` + generationID + `)`
	return `(SELECT CASE WHEN selected.owner<>selected.source_owner
 AND NOT EXISTS(SELECT FROM projection_coverage next_owner WHERE
 (next_owner.organization,next_owner.version_id,next_owner.generation_id)=` + coverageKey + `
 AND next_owner.plugin_id=selected.owner AND next_owner.companion_route_projected)
 AND EXISTS(SELECT FROM projection_coverage old_owner WHERE
 (old_owner.organization,old_owner.version_id,old_owner.generation_id)=` + coverageKey + `
 AND old_owner.plugin_id=selected.source_owner AND NOT old_owner.companion_route_projected)
 THEN selected.source_owner ELSE selected.owner END FROM (SELECT ` + routedOwnerSQL(routing, revision) + ` AS owner,
 ` + sourceOwnerSQL(routing, revision) + ` AS source_owner) selected)`
}

// A baseline replay has already published the anchor. Mark only the same
// cut as companion-aware, while preserving either kind of insert conflict.
func publishBaselineCoverageSQL(insert string) string {
	return `WITH inserted AS (` + insert + ` ON CONFLICT DO NOTHING RETURNING 1)
 UPDATE projection_coverage SET companion_route_projected=true
 WHERE organization=$1 AND version_id=$2 AND generation_id=$3 AND segmentation_id=$4
 AND NOT companion_route_projected AND NOT EXISTS(SELECT FROM inserted)`
}
