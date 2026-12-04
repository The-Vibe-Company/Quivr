# Object-storage archive connector

`connector.object_storage_archive` provides the `object_storage_archive` pull
kind. It streams `.tar.gz` and `.zip` members under an S3-compatible prefix,
then transfers their exact bytes through the engine's Upload Session grants.
The [archive plugin page](https://docs.quivr.thevibecompany.co/plugins/object-storage-archive)
covers setup. The [import guide](https://docs.quivr.thevibecompany.co/guides/connect-a-source#import-archives)
covers revision identity, progress and restarts.

The source prefix is an append-only sequence of immutable archives in
lexicographic object-key order. A checkpoint pins the current key and ETag,
member offset and cumulative matching-member ordinal. Replacing or deleting an
in-progress archive stops acquisition with a source error. New archive keys
must sort after the completed key; create a separate Connector Instance to
import an earlier range.

A live gzip stream and at most 64 MiB of matching member bytes are cached
in single-stream mode. Version 1.3.0 requires Plugin API 0.28. With
`concurrency` above 1, a single stream can fetch one page ahead while the
engine uploads and verifies the current page's attachments and settles its
items. The two pages share the same byte allowance and read-ahead
requires room for one maximum-size member. The successor's items wait for
the current checkpoint to commit. Bulk ingestion backpressure gates both
read-ahead and successor submission. The per-stream limit is the larger of 25 MiB and
64 MiB divided by `archive_concurrency`. With two, three or four streams the
combined page can cache up to 64 MiB, 75 MiB or 100 MiB, respectively.
A pending member can add at most 25 MiB per stream. Eight stream slots bound the
process cache; idle entries expire after 15 minutes. Restarting discards this
cache and scans the pinned compressed archive to the checkpoint once. A cache
loss between fetch and upload rebuilds a bounded batch from the attachment
reference. No archive is extracted to disk in full. ZIP members use ranged
reads and its directory provides the matching-member count.

Identity patterns use Go regular expressions with exactly one capture group
on the URL-decoded member path. Invalid captures stop the page before it can
be checkpointed. A page can include repeated revisions of the same Record Key.
The engine submits them in source order and runs independent keys concurrently.
The default ordinal Source Position is correct only when archive order is
revision order; capture a numeric source revision when that is not true.

Use `archive_concurrency` (default 1, maximum 4) to open several immutable
archives in one instance. Parallel mode requires `source_position_pattern`
and keeps the existing Record Key, revision and Source Position for each item.
Each archive contributes up to `batch_size` items, with a combined limit of
1,000. At most `concurrency` submissions per active archive and 32 per page
can run at once. The engine still submits a repeated Record Key in page order.
Each archive has its own offset and pinned ETag. The engine commits them
together after the merged page settles. The next archive group starts after
the current one finishes. Keep the parallel-capable sidecar for instances that
have written a parallel checkpoint.

Build and run from this directory (the commands were tested locally):

```sh
go build -o quivr-object-storage-archive .
QUIVR_PLUGIN_PORT=9990 ./quivr-object-storage-archive
```

This version requires Plugin API 0.19; earlier engines can keep their earlier
plugin version. The packaged worker and local stacks pin this plugin automatically. An
external installation [pins this manifest and its HTTP endpoint](https://docs.quivr.thevibecompany.co/operate/manage-plugins#pin-a-plugin).
Ambient cloud credentials are never used: deposit
`access_key_id`, `secret_access_key` and an optional `session_token` through
the Connector Instance credential API.

Tests and certification:

```sh
go test -race ./...
```

`scripts/plugin_sdk_go.sh` certifies the plugin with synthetic S3 HTTP
fixtures; the connectors lane of `make verify` uses real SeaweedFS archives,
a pause and a plugin/worker restart. `make measure-archive` measures accepted
and searchable throughput on a running local stack; it does not run in CI.

For a running local stack, for example (replace its name):

```sh
make measure-archive args='--stack <local-stack-name> --items 1000 --batch-size 100 --concurrency 8'
```

Read the reported rates and JSON evidence path; compare concurrency settings
on isolated quiet stacks with identical `--source-marker` values for a cold
before/after comparison; another Corpus in the same Organization can reuse
verified Blobs. Omitted `--concurrency` uses the plugin default of 1. The measurement creates a separate Corpus and source
bucket, disables its connector when finished, and leaves them for inspection.
Remove the local stack with its usual reset command when finished.
For correction-heavy acquisition, use `--fixture corrections --items 2000`
with `--batch-size 500`. This creates 2,000 members across 31 Record Keys,
including an exact replay and a late older position. The report separates
traversed members from unique accepted commands, records expected final
positions and archive checksums, and treats record-level processing milestones
as informational: an earlier revision's event cannot prove the final revision
is ready. End-to-end processing remains covered by the simple fixture.
Use `--fixture parallel --items 2000 --archive-concurrency 2` to measure two
balanced archives. Omit `--archive-concurrency` for a serial baseline with
the same fixture and source marker. Add `--search-probe` to report lexical
search p95 and errors during acquisition.

To measure NewsML-G2 normalization, start each isolated local stack with
`QUIVR_NORMALIZER=newsml-g2 QUIVR_OBJECT_STORAGE_ARCHIVE=on make dev-fast`.
Run the same command on both stacks with their respective stack names.
The fixture uses the checked-in text and picture news items.

```sh
make measure-archive args='--stack <local-stack-name> --fixture newsml --items 2000 --batch-size 100 --concurrency 8 --source-marker newsml-cpu'
```


### Production-latency comparison

Use the benchmark-only Go overlay to add a 1.8 s delay before successful
nonempty archive fetches return. A 100-item bulk page at concurrency 8 prepares
four groups of 25, with four worker waves per group. Grant, upload and verify
each incur 62.5 ms, 106.25 ms and 212.5 ms per call, respectively. These add
approximately 1.0 s, 1.7 s and 3.4 s along the page's critical path. Each bulk
accept group also incurs 187.5 ms. Local storage, database and processing
costs still apply. Real requests and responses continue through the acquisition
path. The overlay affects only the disposable benchmark binary.

From the harness checkout, create and build the overlay for the revision under
test. Start its isolated local stack with the resulting engine binary and the
archive sidecar from that revision. Use the same pinned EmbeddingGemma 2
configuration in each stack.

```sh
overlay=$(python3 scripts/archive_latency_overlay.py "$revision_tree" "$overlay_dir")
(cd "$revision_tree" && go build -overlay "$overlay" -o "$benchmark_binary" ./cmd/quivr)
make measure-archive args='--stack <local-stack-name> --fixture newsml --work-queue bulk --items 2000 --batch-size 100 --concurrency 8 --source-marker archive-pipeline-latency-18691 --search-probe --timeout 900'
```

Run each pair on fresh, quiet stacks. Alternate revision order and compare
the accepted and searchable rates and lexical p95 for each pair.


The engine adds per-page `acquisition` timing to connector diagnostics and
structured logs: fetch, grant, plugin upload, stored-byte verification and
durable acceptance. Concurrent worker stage times are summed. On concurrent
bulk pages, up to 25 independent first revisions can share one transaction.
Replays, corrections and withdrawals follow the existing acceptance path.
`accept_ms` counts each group once. `page_ms` is elapsed from fetch admission
through page settlement. Pages fetched ahead are marked `prefetched` and can
have overlapping elapsed times. Run limits and
the configured interval distinguish acquisition work from scheduled idle time.
A successful run that reaches its page, time or byte bound continues in a new
leased run immediately when its last page reports more and
advances both the page's input and the run's starting checkpoint. Pages that only traverse filtered entries can continue when their cursor advances.
Unchanged checkpoints, exhaustion,
errors, notices and permanent rejections retain normal interval/retry scheduling.
The `continuation` timing field reports that request; run bounds, durable
acceptance before checkpointing and same-record ordering stay in place. Bulk fetching
also defers at 1,000 waiting ingestion documents (pending receipts or documents
before baseline processing), excluding active ingestion, enrichment and operations.
Missing or stale snapshots defer as well. Snapshot lag and concurrent pages may
overshoot the watermark. A deferral before fetching records
`ingestion_backpressure` or `queue_unavailable` in
`acquisition.continuation_reason`, preserves the last committed page's
checkpoint and timings, and retries after the lesser of the configured
interval and five seconds.
See [import progress](https://docs.quivr.thevibecompany.co/guides/connect-a-source#read-progress-and-resume)
for all fields and diagnostics-size fallback behavior.
For a page from the current archive, `page_cut` names its boundary:
`batch_size` (requested item count), `page_bytes` (the available per-stream
byte allowance),
or `archive_end`. Repeated Record Keys do not cut a page.
`page_items` and `page_bytes` report that page's item count and uncompressed
bytes. The engine's `acquisition.stop_reason: page_limit` instead means ten
pages in one run. The ZIP read window does not impose a 1 MiB page limit.
With the standard HTTP transport, the SDK retains up to 32 idle upload connections per storage host between
pages (128 total), with the default transport's 90-second idle expiry. Active
submissions remain bounded by `concurrency`; upload grants, checksum checks
and redirect refusal retain their existing behavior. The SDK upload client
preserves a custom `http.DefaultTransport` without assuming it is a standard
transport; this does not configure the archive reader's storage client.

ZIP directories are limited to 4 MiB and 100,000 entries before metadata parsing; use tar.gz for larger member sets. A 1 MiB ranged-read window bounds ZIP buffering and avoids a network request for each deflate fragment.

Refs retain the 1,024-byte protocol bound. Escape-heavy object identities use the compact legacy recovery form if page bounds would exceed it; recovering out-of-order uploads of those refs can rescan the gzip prefix more than once.
