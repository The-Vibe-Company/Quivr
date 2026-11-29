# `newsroom.retrieve` — High-Performance Editorial Retrieval Plugin

`newsroom.retrieve` (`0.3.1`) is a standalone, certified Quivr retrieval plugin (Plugin API `>=0.23.0 <0.24.0`) designed for inverted-pyramid newsroom archives and multimodal text+image corpora at million-document scale. **Best-performing settings are enabled by default**—operators only override knobs when opting out for lower latency or GPU cost, or when enabling deeper candidate pools (up to `400` per leg), visual query prefixes, or live-news recency decay. Pure-text corpora (where no served space indexes `"image"`, or when `scope.modalities` is `["text"]`) preserve exact v0.2.0 text-only behaviour.

## Profiles

- **`newsroom.retrieve/default`** (`max_latency_ms: 2000`, `max_cost_cents: 0`; hard search deadline 8 s):
  1. **Multi-View Editorial Hybrid Retrieval (up to `400` candidates per leg, `include_lead: true`):** Issues an ungrouped `near_vector` leg (`dense_k: 100`, max `400`), a stopword/elision-cleaned `bm25` leg (`lexical_k: 60`, max `400`), and boilerplate-stripped question views (`dense_view_mode: "question"`, `lexical_view_mode: "question"`) when the query has a structured clause delimiter or interrogative framing. Stage-1 requests set `include_lead: true` by default so deep-passage hits (`passage_ordinal > 0`) receive `Candidate.LeadPassage` directly from the engine's hydration cache with zero extra rounds (set `include_lead: false` to disable, or `dense_view_mode: "none"` / `lexical_view_mode: "none"` to reduce to 2 legs).
  2. **Multimodal Execution Paths & Per-Modality Min-Max Calibration (Plugin API `0.23.0`):**
     - **Image-to-Image (`query.modality == "image"` + `query.blob_id`):** Targets spaces declaring `"image"` in `query_modalities` (preferring `role == "served"`) using `near_vector` with `query_blob_id` (and `filter.modalities: ["image"]` unless `scope.modalities` restricts otherwise), skipping BM25, text query expansion, and text cross-encoder reranking.
     - **Text-to-Image (`scope.modalities == ["image"]`):** Queries image-indexing spaces with `near_vector` and `filter.modalities: ["image"]` in `semantic` or `hybrid` mode (optionally prepending `visual_query_prefix`, e.g. `"photo of "`, without double-prefixing), and runs `bm25` for captions/EXIF/XMP text in `lexical` or `hybrid` mode when query text is present.
     - **Text-to-Mixed (unconstrained `scope.modalities` with a served space indexing `"image"`):** Adds a dedicated visual `near_vector` leg (`visual_dense_k: 50`, `0` disables) filtered to `modalities: ["image"]` and normalizes dense scores within each modality bucket independently to `[0, 1]` (`modality_calibration: "minmax"`, default; `"none"` disables) before fusion to reduce the cross-modal cosine gap.
  3. **Bruch Min-Max Convex Fusion (`0.65` dense / `0.35` lexical + calibrated view weights):** Score-calibrated convex combination over top-K candidate pools (also supports `dbsf` and `rrf`).
  4. **Editorial Aboutness & Rich Metadata Signals (all default-safe, `0` disables):**
     - **Title + Lead Pool-IDF Coverage (`title_lead_weight: 0.12`, `lead_chars: 250`):** Prefers explicit `Candidate.Title` and hydrated `Candidate.LeadPassage` (with clean fallback to `SourceRanges`/offset extraction) to reward dispatches whose headline and opening lead cover query facets weighted by in-pool IDF.
     - **Multi-Passage Dense Corroboration (`passage_support_weight: 0.12`):** Rewards articles matching >= 2 distinct dense passages without penalizing single-passage dispatches.
     - **Lead-vs-Body Aboutness Ratio (`FirstP / MaxP`, `passage_ratio_weight: 0.10`):** Uses exact `Candidate.PassageOrdinal` and `Candidate.TotalPassages` (with offset fallback when absent) to identify single-passage records and demote buried passing mentions by relative depth.
     - **`CommonMetadata` Facet Overlap (`metadata_overlap_weight: 0.08`):** Pool-IDF query aspect overlap against `subjects`, `tags`, `place`, `country`, `author`, and `source` (zero effect when `common_metadata` is absent).
     - **Temporal Date-Mention Alignment (`date_alignment_weight: 0.06`):** Aligns explicit calendar years and EN/FR month+year or ISO dates in the query against `common_metadata.published_at`.
     - **Optional Pool-Relative Freshness (`recency_weight: 0`, `recency_half_life_days: 30`):** Deterministic exponential freshness decay relative to the newest `published_at` in the candidate pool (disabled by default for archival neutrality; set `> 0` for breaking-news feeds).

- **`newsroom.retrieve/deep`** (`max_latency_ms: 5000`, `max_cost_cents: 1`, hard search deadline 20 s, requires `rerank_endpoint`—otherwise returns the Stage-1 ranking):
  - **Pure-Visual Rerank Protection (`rerank_visual_mode: "preserve_rank"`):** Holds pure-visual image candidates (`modality == "image"` with empty/short text) at their pre-rerank rank slots while cross-encoder reranking text candidates around them (`"rerank_all"` reranks visual candidates within the configured rerank window; `"skip_rerank"` skips reranking when `scope.modalities` is `["image"]`, while Image-to-Image queries always skip text reranking).
  - **Inverted-Pyramid Multi-Passage Surrogates (`rerank_top_k: 50`, max `400`, `rerank_max_doc_chars: 2000`):** Pairs `[TITLE]` + `[LEAD]` + `[MATCHED DEEP PASSAGE]` / `[SUPPORTING PASSAGE]`—populating `[TITLE]` and `[LEAD]` on deep-passage hits directly from `Candidate.Title` and hydrated `Candidate.LeadPassage`—for an open-source HTTP cross-encoder (TEI or Cohere protocol, e.g. `Qwen3-Reranker-4B` Apache-2.0).
  - **Unsaturated Logit Calibration (`rerank_score_space: "logit"`, `rerank_ranking: "zscore"`, `rerank_weight: 0.90`):** Uses raw relevance margins (`raw_score`) or log-odds fallback standardized per query to prevent probability saturation near `1.0`.
  - **Limit-Gated Recall Band (`rerank_band_start: 30`, `rerank_band_end: 80`, max `400`, `rerank_band_max_chars: 900`):** During full-tier reranking, scores Stage-1 ranks `51–80` with compact title+lead views (using hydrated `LeadPassage` for deep hits) in the same rerank call when `limit` exceeds the effective band start (`rerank_band_start` when positive, otherwise `rerank_top_k`), automatically skipping band scoring when a positive `limit` is at or below that start for zero Recall Band-induced top-30 delta. Set `rerank_band_end: 0` to disable.
  - **Interleaved Sharding (`rerank_parallel_requests: 2`):** Splits rerank batches across 2 concurrent HTTP requests over a pooled transport (set `1` for single-container endpoints).
  - **Optional 3-Tier Adaptive Cascade (`adaptive_cascade: true`, `cascade_medium_*`) & Bounded Fallback (`fallback_on_error: true`):** Routes high-confidence queries to Stage-1 early-exit (`tier=skip`, `$0` GPU), medium-confidence queries to compact reranking (`tier=fast`, default `20` docs @ `1000` chars), and hard queries to full reranking (`tier=full`); enforces a `300ms` deadline safety margin so Stage-1 fallback completes cleanly before the engine's hard timeout.

## Local verification

```sh
cd plugins/newsroom-retrieve
go vet ./...
go test -race ./...
quivr plugin inspect .
quivr plugin test .
```
