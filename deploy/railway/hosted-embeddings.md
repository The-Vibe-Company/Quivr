# Rebuild Corpora from text.embed to multimodal.embed

`multimodal.embed` serves text and image vectors in one EmbeddingGemma 2
space. Each space ID includes its owner. A Corpus built under `text.embed`
continues to query that owner until you rebuild the Corpus.

## Keep the old encoder reachable

1. Save the active plan from `GET /v0/admin/plugins/plan`, the original
   `text.embed` manifest and its exact engine pin. Save the manifest before
   replacing the old API and worker containers.
2. Deploy a [multimodal EmbeddingGemma 2 endpoint](../modal/README.md).
   Install the new plugin on the API, workers and migration process. Keep
   the original encoder running at its pinned endpoint, with the same
   signing ring and provider settings.
3. Set `ingestion.default` to `multimodal.embed` and put `text.embed` in
   `ingestion.retained`. Remove any configured routes and evaluation entries
   that name `text.embed`. Startup also removes operator-created assignments
   to that owner. Keep its entry in `plugins` for historical queries.

For the Railway entrypoint, set `QUIVR_DEMO_EMBEDDING=gemma`, `EMBED_URL`
and `EMBED_API_KEY` on the API and workers. Put the saved `text.embed` pin
object in a mounted JSON file and set `QUIVR_LEGACY_TEXT_EMBED_PIN` to its
path on each process. Mount the saved manifest at the path in the pin's
`manifest` field on every API, worker and migration container. The pin also
contains the exact endpoint and configuration. Keep secrets in the process
environment.

If the saved endpoint is `http://127.0.0.1:9980`, the entrypoint starts
a compatibility sidecar on that address using the saved manifest. Set
`LEGACY_EMBED_API_KEY` to the old encoder's provider key when it needs one.
The new sidecar uses port 9981. The entrypoint otherwise
uses the old endpoint as supplied and leaves its process under your control.
Keep the prior `QUIVR_ENGINE_PLUGIN_KEYS` entry for `text.embed` if you
supplied one. The entrypoint can derive the packaged ring from the same
cursor key, which the retained encoder must already trust. Remove the retired hosted selection variables after saving the
old pin and its credentials.

Check the active plan after redeploy. It should show `multimodal.embed` as
`ingestion-default` and no ingestion routes or evaluation roles for
`text.embed`. On an affected Corpus, read `vector-spaces` and confirm it lists
the old served text space. Wait for known, current coverage. When that space
has complete coverage, run a semantic search with a known result and confirm
the hits carry its old `vector_space_id`. If the old space has partial coverage,
record the shortfall and proceed to the rebuild.

## Rebuild each Corpus

Follow pagination in `GET /v0/corpora` for each Organization. For every
Corpus still serving the old space, submit a rebuild with a fresh
idempotency key in `REBUILD_KEY`. Reuse the key to replay the same request.
Choose a fresh key after a failed or superseded Operation when you start
another rebuild. This example uses an operator key with
`projections:rebuild` and `operations:read`, and `jq`.

```sh
curl -fsS -X POST "$QUIVR_API_URL/v0/corpora/$CORPUS_ID/rebuilds" \
  -H "Authorization: Bearer $QUIVR_OPERATOR_KEY" \
  -H "Content-Type: application/json" \
  -d "$(jq -nc --arg key "$REBUILD_KEY" '{idempotency_key: $key}')"
```

Poll `GET /v0/operations/{operation_id}` until the rebuild succeeds. Review
failures and quarantined Versions. Read `GET /v0/corpora/{corpus_id}/vector-spaces`
and wait for coverage from the rebuilt generation. Check that
`coverage_unknown` is absent or false, and that `coverage_age_ms` is present
and no greater than the time since you observed the rebuild succeed.
Check that the space owned by `multimodal.embed` has `role: served` and
lists `text` in `query_modalities`. Its `coverage.segments` should equal
`coverage.total_segments`, and `coverage.versions_covered` should include
every eligible current Version. Search in semantic mode and confirm the new
space in the hits. Corpora already serving that space can keep their generation.

## Remove the old pin

[Move meaning alerts](https://docs.quivr.thevibecompany.co/operate/vector-model#move-meaning-alerts)
to the new space. Keep the old encoder reachable until every affected Corpus
has switched and old pinned work has drained. Then remove its plugin pin and retained entry, or
unset `QUIVR_LEGACY_TEXT_EMBED_PIN` on the API, workers and migration process.
Coordinate this removal across processes.

If you need to roll back during the transition, keep both encoders reachable.
Restore the saved routing and remove the old owner from `ingestion.retained`
on each process. The Railway entrypoint automatically marks the legacy pin
as retained, so use a custom engine configuration with both pins for this
rollback. Without that change, a restart will remove the restored routes.
Rebuild any Corpus already moved to the new space before removing the new
encoder. The stored vectors change when the rebuild activates.
