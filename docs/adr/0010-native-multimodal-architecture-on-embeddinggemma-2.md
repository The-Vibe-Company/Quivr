# Native multimodal image architecture on google/embeddinggemma-2

Date: 2026-11-28

Status: accepted

## Decision

Adopt a native multimodal image architecture built on a single pinned `google/embeddinggemma-2` Cross-modal Vector Space, engine-owned immutable derivatives, composable spatial and temporal segment anchors with decoupled Stage-1/Stage-2 Progressive Enrichment, and Record-scoped ACL-enforced asset delivery.

Four durable decisions govern this architecture and its forward extension to video and audio:

1. **One unified 768-dim Cross-modal Vector Space on `google/embeddinggemma-2`.** One Space Owner ingestion plugin serves a single 768-dimension cosine space (`indexes: ["text", "image"]`, `query_modalities: ["text", "image"]`) backed exclusively by pinned `google/embeddinggemma-2`, paired with a filterable `modality` property in Weaviate. Text queries continue to execute on the local CPU quantized ONNX encoder (<20 ms) while matching GPU-produced image and text vectors in the same geometry.
2. **Engine-owned immutable derivatives.** Normalizers never hold S3 write credentials. They return bounded derivative payloads (thumbnails, EXIF auto-oriented previews, future video keyframes) that the engine validates, persists to content-addressed Organization-scoped S3 storage, and indexes in additive PostgreSQL tables (`version_blob_parts` and `version_derivatives`) joined in the existing bounded hydration query.
3. **Composable spatial and temporal anchors with Stage-1/Stage-2 readiness.** Preserve `ImageRegion` (`normalized_bbox`) unchanged, add additive `TemporalAnchor` (`milliseconds`) and `modality` fields to `SegmentDerivation` and `SegmentID`, and decouple fast Stage-1 lexical/metadata readiness (milliseconds) from asynchronous Stage-2 visual embedding on GPU.
4. **Record-scoped ACL-enforced asset delivery.** Keep `/v0/blobs/{blob_id}` metadata-only. Serve canonical and derivative bytes exclusively through `GET /v0/records/{record_id}/versions/{version_id}/parts/{part_key}/content?variant=original|thumbnail` under full Corpus/Record ACL and Tombstone checks, and mint opt-in short-lived presigned thumbnail URLs in `SearchHit.media` strictly after `RecheckHydration` succeeds.

This record authorizes the architecture and its three implementation slices; it changes no schema, runtime configuration, plugin contract, or API route by itself.

## Context and existing scaffolding

Quivr already carries most of the domain and protocol scaffolding needed for compound multimodal Records (for example, a compound photo asset carrying a sidecar caption and structured metadata text Parts alongside original and web-rendition image Blob Parts):

- **Plugin API `0.20.0` multimodal contract.** [`FeatureMultimodalIngestion`](../../internal/plugins/features.go) enables `blob_parts` with short-lived presigned read references in [`ingestion-segment-and-embed-request.schema.json`](../../contracts/plugins/v0/ingestion-segment-and-embed-request.schema.json), wired by [`internal/adapters/pluginhttp/ingestion.go`](../../internal/adapters/pluginhttp/ingestion.go), and normalized `[0, 1]` bounding-box provenance via [`ImageRegion`](../../internal/content/searchable.go) surfaced on [`SearchHit`](../../internal/transport/httpapi/search.go).
- **Verified upload pipeline.** Clients transfer binary payloads through short-lived Upload Sessions; read-after-write SHA-256 and byte-length verification writes an Organization-scoped immutable entry to `verified_blobs` ([`internal/adapters/postgres/uploads.go`](../../internal/adapters/postgres/uploads.go)).
- **Mixed Record Version Manifests.** [`contracts/shared/v0/manifest.schema.json`](../../contracts/shared/v0/manifest.schema.json) already allows a single Record Version Manifest to combine `kind: "text"` Parts, `kind: "blob"` Parts, hierarchical `parent_key` links, and typed `extensions` without altering Record Version identity rules ([ADR 0002](0002-record-version-identity-from-submitted-input.md)).
- **Pinned `google/embeddinggemma-2` runtime.** Quivr pins `google/embeddinggemma-2` at Apache-2.0 revision `914f7f89142e33e77833254d9c9b90c3cef7303b` (768-dim L2-normalized cosine space). Today [`deploy/cpu/text_encoder.py`](../../deploy/cpu/text_encoder.py) serves low-latency local CPU quantized ONNX text query encoding (`onnx/model_quantized.onnx`), while [`deploy/modal/embeddinggemma.py`](../../deploy/modal/embeddinggemma.py) serves GPU document encoding with `config_kwargs={'vision_config': None, 'audio_config': None}`.

Four gaps prevent production multimodal image search on top of this scaffolding:

1. The reference [`crossmodal.image`](../../plugins/crossmodal-image/README.md) plugin targets an isolated 512-dim image-only space (`indexes: [image]`, `query_modalities: [text]`), splitting text and image retrieval across incompatible vector spaces and preventing calibrated unified ranking or image-to-image queries.
2. Normalizers ([`normalizer-response.schema.json`](../../contracts/plugins/v0/normalizer-response.schema.json)) cannot emit engine-managed visual derivatives (thumbnails, EXIF-normalized previews), and `ProjectionStore.Hydrate` ([`internal/adapters/postgres/searchable.go`](../../internal/adapters/postgres/searchable.go)) has no indexed relational view of Blob Part metadata or thumbnails.
3. `SegmentDerivation` and `SegmentID` ([`internal/content/searchable.go`](../../internal/content/searchable.go)) model only text offsets and `ImageRegion`; they lack a temporal anchor and explicit modality tag for clean video/audio extension, and multimodal ingestion does not yet separate fast Stage-1 caption/metadata readiness from async Stage-2 GPU visual embedding.
4. No HTTP route delivers authorized binary Part bytes or thumbnails under Corpus/Record ACL and Tombstone enforcement, and `SearchHit` cannot return post-recheck media handles.

## Decision 1: Unified 768-dim Cross-modal Vector Space on `google/embeddinggemma-2`

### Choice

A single ingestion Space Owner serves one 768-dimension cosine Cross-modal Vector Space pinned strictly to `google/embeddinggemma-2` (`revision: 914f7f89142e33e77833254d9c9b90c3cef7303b`):

- **Declared capabilities:** `dimensions: 768`, `metric: "cosine"`, `indexes: ["text", "image"]`, `query_modalities: ["text", "image"]`. Future video and audio support extends `indexes` and `query_modalities` on a new space version owned by the same model family without replacing the embedder or splitting the geometry.
- **Modality filtering in Weaviate:** Slice 2 will add a filterable keyword property `modality` to every projected segment object in [`internal/adapters/weaviate/projection.go`](../../internal/adapters/weaviate/projection.go) (`dataType: ["text"]`, `tokenization: "field"`, `indexFilterable: true`, `indexSearchable: false`, values `"text"` or `"image"`, later `"video"` or `"audio"`). Search callers can then retrieve across all modalities in one ANN query or narrow to specific modalities via Weaviate `where` filters before hydration.
- **Asymmetric CPU/GPU runtime parity:**
  - Text queries (`query.modality = "text"`) execute locally on the CPU quantized ONNX encoder ([`deploy/cpu/text_encoder.py`](../../deploy/cpu/text_encoder.py)) with <20 ms p95 latency and zero GPU network hop.
  - Image segments (ingestion) and image queries (`query.modality = "image"` via `embed_query`) execute on the GPU `google/embeddinggemma-2` encoder ([`deploy/modal/embeddinggemma.py`](../../deploy/modal/embeddinggemma.py)) with `vision_config` enabled.
  - Because both runtimes derive from the identical pinned checkpoint, text query vectors and GPU visual/text passage vectors live in one shared 768-dim cosine space. Any change to ONNX quantization, processor preprocessing, or GPU precision must pass a golden cross-runtime cosine-similarity parity gate before release.

### Alternatives considered

| Concern | Separate text + vision spaces (two models or two owners) | Unified `google/embeddinggemma-2` Cross-modal Vector Space |
| --- | --- | --- |
| Unified text + image ranking | Requires two ANN queries plus uncalibrated cross-space score fusion | Single ANN query with natively calibrated cosine scores across text and image segments |
| Image-to-image and image-to-text queries | Image-to-text impossible if text space uses a different model | Native `text->text`, `text->image`, `image->image`, and `image->text` in one space |
| Text query latency | Fast on CPU only for text space; cross-modal text queries still need second encoder | Single local CPU ONNX text query call (<20 ms) searches both text and image segments |
| Projection and memory footprint | Two named HNSW vector indexes and double Embedding Artifact bookkeeping | One named 768-dim HNSW vector index (compatible with existing RQ-8 quantization) |
| Operational complexity | Two model lifecycles, two Space Promotions, two Backfills | One Space Owner, one pinned Apache-2.0 checkpoint, one Projection Generation |

Replacing `google/embeddinggemma-2` with a separate vision-only embedder is explicitly rejected: it would break single-pass cross-modal scoring, duplicate HNSW memory, and add a second query-time encoder hop on every text search.

## Decision 2: Engine-owned immutable derivatives

### Choice

The engine—never a plugin—owns all writes to object storage and canonical derivative metadata.

- **Credential boundary:** Normalizers continue to receive only short-lived presigned GET references to verified input Blobs. They never hold S3 write credentials, bucket names, or direct database access.
- **Bounded derivative emission:** Extend the Normalizer response contract ([`normalizer-response.schema.json`](../../contracts/plugins/v0/normalizer-response.schema.json), Plugin API `0.21`) with an optional `derivatives` array. Each entry binds to a manifest `part_key`, names a `kind` and `variant` (such as `kind: "image_rendition"`, `variant: "thumbnail"` or `"preview"`), declares `media_type`, `width`, `height`, and `sha256`, and carries bounded inline bytes (base64-encoded, strictly capped per derivative—for example 512 KiB for thumbnails and 2 MiB for normalized previews—and bounded per invocation to protect memory and RPC budgets).
- **Engine verification and content-addressed persistence:** Before committing a normalized Record Version, the engine decodes and re-verifies every derivative's SHA-256, byte length, allowed media type (`image/webp`, `image/jpeg`, `image/png`), and pixel/aspect bounds, then writes the immutable bytes under an Organization-scoped content-addressed object key (`orgs/{org}/derivatives/{sha256}`). Identical derivative bytes deduplicate safely within the Organization; divergent bytes for the same `(version_id, part_key, kind, variant)` are rejected as a conflict following `Derivation` semantics ([`CONTEXT.md`](../../CONTEXT.md)).
- **Additive PostgreSQL tables:** Following [the migration policy](../agents/migrations.md) (permanent additive tables without foreign keys into existing tables, no procedural SQL or triggers, compatible with previous binaries during rolling upgrades), introduce two tables:
  - `version_blob_parts`: keyed by `(organization, version_id, part_key)`, recording `blob_id`, `role`, `media_type`, `byte_length`, `sha256`, intrinsic dimensions (`width`, `height`), optional EXIF orientation/normalized flag, and `parent_key`. Populated atomically at Record Version publication for both direct Manifest submissions and normalized Blobs.
  - `version_derivatives`: keyed by `(organization, version_id, part_key, kind, variant)`, recording `object_key`, `media_type`, `byte_length`, `sha256`, `width`, `height`, and `producer` provenance.
- **Search hydration:** Slice 3 will extend each bounded [`ProjectionStore.Hydrate`](../../internal/adapters/postgres/searchable.go) SQL batch (atomic on a single connection for small batches up to `hydrateShardMin`, sharded concurrently across bounded pool connections for larger batches) to join `version_blob_parts` and the preferred thumbnail row of `version_derivatives` using the same composite-key `LEFT JOIN LATERAL (... ORDER BY ... LIMIT 1)` pattern already used for `version_parts` and `content_blobs`. The content hydration path ([`Service.excerpts`](../../internal/content/searchable.go)) will explicitly bypass canonical byte reads for image-only hits, surfacing image metadata and derivative locators with no additional SQL round-trips per batch and zero S3 reads for image hits.
- **Lifecycle inheritance:** Derivatives have no independent visibility or retention outside their owning Record Version. Tombstone, Retention Policy, Legal Hold, and Purge Candidate sweeps treat `version_derivatives` identically to canonical Part Blobs and retain shared content-addressed objects while any live reference or Legal Hold exists.

### Why not plugin-side S3 uploads or on-the-fly thumbnailing

Giving normalizers S3 write access would expand the plugin trust boundary, require per-plugin IAM scoping, and leak unverified or orphaned objects on retries and conflicts. Generating thumbnails on the fly during `GET /content` or `POST /v0/search` would put unbounded image decoding on the latency-sensitive API path and expose the API tier to decompression bombs. Engine-owned ingestion-time derivatives keep image decoding isolated inside the normalizer worker while keeping storage writes and integrity checks strictly inside the engine.

## Decision 3: Composable spatial and temporal anchors with Stage-1/Stage-2 readiness

### Composable anchors on `SegmentDerivation` and `SegmentID`

Multimodal segments must address text spans, whole images, image crops, video keyframes or clips, and audio windows without breaking existing persisted segmentations or Plugin API `0.20` plugins.

1. **Preserve `ImageRegion` verbatim:** Keep `SegmentDerivation.Region` (`coordinate_system: "normalized_bbox"`, `x`, `y`, `width`, `height` in `[0, 1]` with `x + width <= 1` and `y + height <= 1`, optional `image_width`, `image_height`, `label`) unchanged in [`internal/content/searchable.go`](../../internal/content/searchable.go), [`internal/content/plugin.go`](../../internal/content/plugin.go), and the public OpenAPI `SearchHit.region`.
2. **Add optional `TemporalAnchor`:** Add an additive `Temporal *TemporalAnchor` (`json:"temporal,omitempty"`) to `SegmentDerivation`:
   - `unit`: `"milliseconds"` (fixed canonical integer unit; avoids floating-point drift in digests and `SegmentID`).
   - `start_ms`: non-negative integer (`>= 0`).
   - `end_ms`: integer (`>= start_ms`; `end_ms == start_ms` addresses an exact keyframe instant, `end_ms > start_ms` addresses a clip or audio window).
   - `frame_index` (optional non-negative integer) and `derivative_variant` (optional string linking a video keyframe segment to its engine-owned row in `version_derivatives`).
3. **Add explicit `Modality`:** Add `Modality string` (`json:"modality,omitempty"`) to `SegmentDerivation` (`"text"`, `"image"`, `"video"`, `"audio"`). When omitted on legacy rows, the engine infers `"image"` if `Region != nil` and `"text"` otherwise.
4. **Backward-compatible `SegmentID` derivation:** In [`SegmentID`](../../internal/content/searchable.go), existing text segments (`base`), `region-segment` IDs (when only `Region != nil` and `Temporal == nil`), and `packed-segment` IDs keep their exact existing hash inputs so zero persisted IDs change. When `Temporal != nil` (alone for audio, or combined with `Region != nil` for localized video keyframes), `SegmentID` hashes through a distinct domain-separated `StableID("multimodal-segment", base, modality, regionJSON, temporalJSON)` branch.
5. **Compound multi-rendition assets:** A compound Record Version (for example, a photo Record with a `caption` text Part, a `metadata` text Part, a `master` high-resolution image Blob Part, and a `preview` rendition Blob Part connected via `parent_key`) emits text segments anchored on the text Parts (`modality: "text"`) and visual segments anchored on the designated image Blob Part (`modality: "image"`, `Region` covering full frame or crops). All segments belong to one Segmentation and one Record Version.

### Decoupled Stage-1 and Stage-2 Progressive Enrichment

Consistent with [`CONTEXT.md`](../../CONTEXT.md) Progressive Enrichment and the existing baseline/enrichment split in [`internal/processing/processing.go`](../../internal/processing/processing.go) and [`internal/processing/enrichment.go`](../../internal/processing/enrichment.go):

- **Stage 1 (fast readiness, milliseconds):**
  - Normalization validates image headers (rejecting corrupt files and pixel-count/decompression bombs before full pixel decode), normalizes EXIF orientation, extracts safe structured metadata (dimensions, capture timestamp, camera/EXIF fields, embedded caption/alt-text), and emits bounded thumbnail/preview derivatives.
  - The engine persists canonical Parts, `version_blob_parts`, and `version_derivatives`, runs `SegmentsOnly` segmentation over text Parts (title, caption, sidecar text, normalized metadata text), indexes lexical BM25 fields in Weaviate, sets `baseline_ready = true`, updates `records.current_version_id`, and emits `record.retrieval_ready`.
  - Compound image + text Records become lexically searchable within milliseconds without waiting on GPU queues.
  - Pure-image Records with zero text Parts still commit their canonical Blob Parts, `version_blob_parts`, and thumbnails in Stage 1 and produce region-only baseline segment stubs (with empty canonical text and optional extracted EXIF/alt-text `lexical_text`) so `Version` progression, Tombstones, and content delivery work immediately while visual vectors are pending.
- **Stage 2 (async visual embedding):**
  - The enrichment worker invokes the `google/embeddinggemma-2` ingestion plugin asynchronously with the Record Version's text Parts and presigned read references for its image Blob Parts (or engine-owned EXIF-oriented preview derivatives when present, avoiding redundant decoding of huge raw masters on GPU).
  - The plugin returns 768-dim vectors for every text and image segment. The engine persists durable Embedding Artifacts, updates the Weaviate objects' named vector and `modality` property, and emits `record.enrichment_available`.
  - GPU unavailability or deadline exhaustion retries and eventually transitions only the enrichment phase to `blocked` (`enrichment_unavailable` / `enrichment_timeout`), leaving Stage-1 lexical searchability, Record Version identity, and content delivery intact.

## Decision 4: Record-scoped ACL-enforced asset delivery

### Problem with Blob-scoped byte delivery

Blobs in `verified_blobs` are content-addressed and deduplicated at the **Organization** boundary (`CONTEXT.md`). Two Records in different Corpora—or with different Record ACLs, or where one Record has been withdrawn by a Tombstone—may legitimately reference the same `blob_id`. Serving raw or derivative bytes from `/v0/blobs/{blob_id}` would bypass Corpus visibility grants, Record ACLs, and Tombstone withdrawal checks whenever an Organization member knows or guesses a `blob_id`.

### Choice

1. **`/v0/blobs/{blob_id}` stays metadata-only.** The existing [`getBlob`](../../contracts/http/v0/openapi.yaml) endpoint continues to return only `Blob` metadata under `blobs:read` and never streams bytes or returns download URLs.
2. **Record-scoped content endpoint:** Add a canonical byte-delivery route:
   ```text
   GET /v0/records/{record_id}/versions/{version_id}/parts/{part_key}/content?variant=original|thumbnail
   ```
   (with future additive variants such as `preview` or `keyframe:<id>`). Every request must pass the full serving fence in PostgreSQL before touching object storage:
   - Caller's Organization matches the Record's Organization.
   - Caller holds `records:read` (or content read permission) and a Corpus visibility grant for `record.corpus_id`.
   - Record ACL predicates (`visibilityPredicate`) authorize the caller.
   - The Record is not withdrawn (`NOT withdrawn`, enforcing Tombstones immediately), the Version belongs to `record_id`, is not quarantined, and `part_key` exists in `version_blob_parts` for `(organization, version_id, part_key)` (and `variant`, when not `original`, exists in `version_derivatives`).
   - Any missing, unauthorized, cross-corpus, or tombstoned lookup returns `404` so unauthorized callers cannot probe existence.
   - Responses set `X-Content-Type-Options: nosniff`, `Cache-Control: private, no-store`, an explicit verified `Content-Type`, and safe `Content-Disposition` (never serving active HTML/SVG inline).
3. **Opt-in post-recheck presigned thumbnail URLs in `SearchHit.media`:**
   - Extend `SearchRequest` with an opt-in boolean (default `false`) requesting thumbnail delivery metadata on image/multimodal hits.
   - Extend `SearchHit` with an optional `media` object carrying `modality`, `media_type`, `width`, `height`, `part_key`, the canonical Record-scoped `content_path`, and—only when opted in and a thumbnail exists in `version_derivatives`—a short-lived presigned GET `thumbnail_url` with `thumbnail_expires_at` (short TTL, default 60–300 s, strictly capped).
   - **Post-recheck signing invariant:** `thumbnail_url` is minted **strictly after** `Service.Hydrate` completes its final [`RecheckHydration`](../../internal/content/searchable.go) fence (which re-verifies Corpus grants, Record ACL, `current_version_id`, and `NOT withdrawn`), never during initial SQL lookup and never stored in `HydrationBlobCache` or shared across callers.
   - Original full-resolution Blobs are **never** presigned inline in `SearchResponse`; clients fetch full originals exclusively through the Record-scoped content endpoint so every full-asset download re-evaluates live ACLs and Tombstones.

## Implementation roadmap

Implementation proceeds across three vertical slices, each shipping with additive migrations, contract tests, and rollback safety per [`docs/agents/migrations.md`](../agents/migrations.md):

1. **Slice 1 — Storage, derivatives, image normalizer, and Record-scoped content API.**
   - Add additive PostgreSQL migration for `version_blob_parts` and `version_derivatives` (with `make migration-compatibility` proof).
   - Extend Plugin Protocol (`0.21`) `normalizer-response.schema.json` and engine normalizer validation with bounded `derivatives` emission and content-addressed S3 persistence.
   - Ship the first-party image Normalizer (safe header/pixel-bomb bounds, EXIF orientation normalization, structured EXIF/caption metadata extraction, WebP/JPEG thumbnail + bounded preview emission).
   - Implement `GET /v0/records/{record_id}/versions/{version_id}/parts/{part_key}/content?variant=original|thumbnail` with full Corpus grant, Record ACL, Tombstone, and cross-corpus non-leakage tests.
2. **Slice 2 — Multimodal `google/embeddinggemma-2` runtime and Stage-1/Stage-2 unified indexing.**
   - Enable native vision weights in [`deploy/modal/embeddinggemma.py`](../../deploy/modal/embeddinggemma.py) on pinned `google/embeddinggemma-2` (`914f7f89142e33e77833254d9c9b90c3cef7303b`) and add a golden cross-runtime cosine parity suite against [`deploy/cpu/text_encoder.py`](../../deploy/cpu/text_encoder.py) (`onnx/model_quantized.onnx`).
   - Ship the unified 768-dim `google/embeddinggemma-2` ingestion plugin declaring `indexes: ["text", "image"]` and `query_modalities: ["text", "image"]`.
   - Add additive `TemporalAnchor` and `Modality` fields to `SegmentDerivation` and `SegmentID`, add the filterable `modality` property in Weaviate, and wire decoupled Stage-1 fast lexical readiness and Stage-2 async visual embedding.
3. **Slice 3 — Cross-modal & `query_blob_id` retrieval and media hydration.**
   - Extend Plugin Protocol `embed_query` and HTTP `POST /v0/search` to accept `query_blob_id` (verified Organization Blob reference encoded via `query.modality = "image"` on the Space Owner) and optional `filter.modalities`.
   - Extend each bounded [`ProjectionStore.Hydrate`](../../internal/adapters/postgres/searchable.go) SQL batch to join `version_blob_parts` and `version_derivatives`, explicitly bypass canonical byte reads for image-only hits in [`Service.excerpts`](../../internal/content/searchable.go), and populate opt-in `SearchHit.media` with post-`RecheckHydration` short-lived presigned thumbnail URLs.
   - Add end-to-end conformance and acceptance coverage for `text->image`, `image->image`, unified `text+image` ranking, modality filtering, and post-Tombstone URL non-issuance.

## Consequences and trade-offs

- **Unified cross-modal ranking with fast CPU text queries.** Keeping every text and visual vector in one pinned 768-dim `google/embeddinggemma-2` space eliminates score-calibration heuristics across spaces and preserves <20 ms CPU ONNX text query latency without a GPU round-trip.
- **Strict numeric parity discipline.** Splitting text query encoding (CPU quantized ONNX) from visual/document encoding (GPU bfloat16/fp32) means runtime or quantization upgrades can silently drift cosine alignment unless gated by automated golden vector parity checks in CI.
- **GPU dependency for visual paths.** Visual ingestion (Stage 2) and image-to-image queries (`query_blob_id`) require GPU capacity on the `google/embeddinggemma-2` inference service. Decoupling Stage 1 keeps compound image + text ingestion responsive during GPU cold starts or outages, while pure-image visual searchability waits on Stage 2 recovery.
- **Single-index modality selectivity.** Storing text and image vectors in one HNSW named vector avoids doubling memory, but highly skewed corpora (for example, 99% text and 1% images) require tuning HNSW query `ef` and pre-filter recall checks when filtering to `modality = "image"`.
- **Bounded inline derivative payloads.** Returning thumbnails and previews inline from normalizers keeps S3 write credentials out of plugins and simplifies atomic publication, at the cost of a strict per-response payload cap (low megabytes). Large future video transcodes can later adopt engine-issued single-object upload grants without changing `version_derivatives` or the Record-scoped delivery contract.
- **Residual TTL window on opt-in presigned thumbnails.** Opt-in `SearchHit.media.thumbnail_url` avoids proxying thumbnail bytes through the API server for high-density gallery views, at the cost of a bounded revocation window equal to the short presigned TTL (60–300 s) if a Record is tombstoned immediately after a search response is returned. Callers requiring zero-window revocation omit the opt-in flag and fetch through the Record-scoped content endpoint.
