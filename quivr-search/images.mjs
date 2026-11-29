// Dedicated Images BFF facade (OpenBoard #3650): visual gallery feed and
// multimodal search (Text->Image and Image->Image via query_blob_id) over the
// corpora the demo reads, with graceful fallback for pre-0.23 generations.
import { describe } from "./feed.mjs";
import { parseServerTiming } from "./phases.mjs";

const DEFAULT_FEED_LIMIT = 60;
const DEFAULT_SEARCH_LIMIT = 48;
const MAX_LIMIT = 100;
const MAX_FALLBACK_PAGES = 10;
const MAX_CORPORA = 16;
const QUERY_CHARS = 500;
const HYDRATE_CONCURRENCY = 6;
const MAX_VERSIONS = 5000;
const BLOB_ID_RE = /^[A-Za-z0-9:._-]{1,128}$/;
const IMAGE_SOURCE_TYPES = ["image", "photo"];

const failure = (status, message, code) =>
  Object.assign(new Error(message), { status, ...(code ? { code } : {}) });

const nonEmpty = (value) =>
  typeof value === "string" && value.trim() ? value.trim() : "";

const positiveDim = (value) =>
  typeof value === "number" && Number.isFinite(value) && value > 0
    ? Math.round(value)
    : undefined;

const finiteNumber = (value) =>
  typeof value === "number" && Number.isFinite(value) ? value : undefined;

const normalizeMedia = (raw) => {
  if (!raw || typeof raw !== "object") return null;
  const partKey = nonEmpty(raw.part_key);
  if (!partKey) return null;
  const media = {
    part_key: partKey,
    media_type: nonEmpty(raw.media_type),
  };
  const blobId = nonEmpty(raw.blob_id);
  if (blobId) media.blob_id = blobId;
  const width = positiveDim(raw.width);
  const height = positiveDim(raw.height);
  if (width !== undefined) media.width = width;
  if (height !== undefined) media.height = height;
  return media;
};

const isQueryBlobRejected = (response) => {
  if (!response || (response.status !== 400 && response.status !== 422))
    return false;
  const code = String(response.data?.code || "").toLowerCase();
  if (code === "unknown_query_blob" || code === "unsupported_search")
    return true;
  const field = String(response.data?.field || "").toLowerCase();
  if (field.includes("query_blob_id")) return true;
  const msg = String(response.data?.message || "").toLowerCase();
  if (msg.includes("modalit") || msg.includes("include_media")) return false;
  return (
    msg.includes("query_blob_id") ||
    msg.includes("query is required") ||
    msg.includes("missing required property")
  );
};

const shouldFallbackModality = (response) => {
  if (!response || isQueryBlobRejected(response)) return false;
  if (response.status === 400 || response.status === 409) return true;
  if (response.status !== 422) return false;
  const code = String(response.data?.code || "").toLowerCase();
  if (
    code === "modality_filter_unavailable" ||
    code === "invalid_request" ||
    code === "unknown_field" ||
    code === "validation_error"
  )
    return true;
  const field = String(response.data?.field || "").toLowerCase();
  if (field.includes("modalit") || field.includes("include_media")) return true;
  const msg = String(response.data?.message || "").toLowerCase();
  return msg.includes("modalit") || msg.includes("include_media");
};

const newestFirst = (a, b) =>
  (b.created_at || "").localeCompare(a.created_at || "") ||
  a.record_id.localeCompare(b.record_id);

const toImageItem = (record, version) => {
  const described = describe(record, version, version.accepted_at);
  const media = normalizeMedia(described.media);
  if (!media) return null;

  const metaA = version.extensions?.["image-metadata.image"]?.data;
  const metaB = version.extensions?.["crossmodal.image.metadata"]?.data;
  const meta =
    metaA && typeof metaA === "object"
      ? metaA
      : metaB && typeof metaB === "object"
        ? metaB
        : null;

  const captionPart = (version.manifest?.parts || []).find(
    (p) => p.content?.kind === "text" && p.role === "caption" && nonEmpty(p.content.text),
  );

  const headline =
    nonEmpty(meta?.headline) ||
    nonEmpty(meta?.title) ||
    nonEmpty(described.title) ||
    record.record_id;
  const rawCaption =
    nonEmpty(meta?.caption) ||
    nonEmpty(captionPart?.content?.text) ||
    nonEmpty(described.excerpt);
  const caption = rawCaption && rawCaption !== headline ? rawCaption : "";
  const source =
    nonEmpty(meta?.credit) ||
    nonEmpty(meta?.source) ||
    nonEmpty(record.source?.namespace) ||
    nonEmpty(described.namespace);
  const createdAt =
    nonEmpty(meta?.captured_at) ||
    nonEmpty(described.published_at) ||
    nonEmpty(version.accepted_at) ||
    nonEmpty(described.received_at) ||
    null;

  return {
    record_id: record.record_id,
    version_id: version.version_id,
    corpus_id: record.source?.corpus_id || described.corpus_id || "",
    headline,
    caption,
    source,
    created_at: createdAt,
    media,
  };
};

const parseLimit = (raw, fallback) => {
  if (raw === undefined || raw === null || raw === "") return fallback;
  const n = typeof raw === "number" ? raw : Number(raw);
  if (!Number.isInteger(n) || n < 1) throw failure(400, "Limite invalide.");
  return Math.min(n, MAX_LIMIT);
};

export function createImages({ upstream, readable, history }) {
  // Immutable Version cache and Record source cache, bounded like explore.mjs.
  const versions = new Map();
  const sources = new Map();

  async function resolveCorpora(requested) {
    const allowed = await readable();
    if (!requested || !requested.length) return allowed.slice(0, MAX_CORPORA);
    const allowedSet = new Set(allowed);
    if (
      !Array.isArray(requested) ||
      requested.length > MAX_CORPORA ||
      new Set(requested).size !== requested.length ||
      requested.some((id) => typeof id !== "string" || !id || !allowedSet.has(id))
    )
      throw failure(403, "Corpus non autorisé.");
    return requested;
  }

  function makeTimedUpstream() {
    let coreMs = 0;
    const call = async (path, method = "GET", body, timeout = 8000, signal) => {
      const t0 = performance.now();
      try {
        return await upstream(path, method, body, timeout, signal);
      } finally {
        coreMs += performance.now() - t0;
      }
    };
    return { call, ms: () => Math.round(coreMs) };
  }

  async function fetchVersion(call, recordId, versionId, signal) {
    if (versions.has(versionId)) return versions.get(versionId);
    const response = await call(
      `/v0/records/${encodeURIComponent(recordId)}/versions/${encodeURIComponent(versionId)}`,
      "GET",
      undefined,
      8000,
      signal,
    );
    if (response.status === 404 || response.status === 403) return null;
    if (response.status !== 200)
      throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");
    versions.set(versionId, response.data);
    if (versions.size > MAX_VERSIONS) versions.delete(versions.keys().next().value);
    history?.note(recordId, versionId, response.data?.accepted_at);
    return response.data;
  }

  async function fetchSource(call, recordId, signal) {
    if (sources.has(recordId)) return sources.get(recordId);
    const response = await call(
      `/v0/records/${encodeURIComponent(recordId)}`,
      "GET",
      undefined,
      8000,
      signal,
    );
    if (response.status === 404 || response.status === 403) return null;
    if (response.status !== 200)
      throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");
    sources.set(recordId, response.data.source);
    if (sources.size > MAX_VERSIONS) sources.delete(sources.keys().next().value);
    return response.data.source;
  }

  async function hydrateRecords(call, records, signal) {
    const seen = new Set();
    const unique = [];
    for (const r of records) {
      if (!r || r.withdrawn || !r.record_id || !r.current_version_id) continue;
      if (seen.has(r.record_id)) continue;
      seen.add(r.record_id);
      unique.push(r);
    }
    const out = new Array(unique.length);
    const queue = unique.map((record, index) => ({ record, index }));
    await Promise.all(
      Array.from({ length: Math.min(HYDRATE_CONCURRENCY, queue.length) }, async () => {
        for (let next; !signal?.aborted && (next = queue.shift()); ) {
          const data = await fetchVersion(
            call,
            next.record.record_id,
            next.record.current_version_id,
            signal,
          );
          if (data) out[next.index] = toImageItem(next.record, data);
        }
      }),
    );
    signal?.throwIfAborted();
    return out.filter(Boolean);
  }

  async function estimateImageTotal(call, ids, signal) {
    const response = await call(
      "/v0/facets",
      "POST",
      {
        corpus_ids: ids,
        fields: [{ field: "metadata.source_type", limit: 20 }],
        filter: {
          metadata: [{ field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES }],
        },
        accuracy: "fast",
      },
      3000,
      signal,
    ).catch(() => null);
    if (response?.status !== 200) return undefined;
    const buckets = response.data?.items?.[0]?.buckets;
    if (!Array.isArray(buckets)) return undefined;
    const sum = buckets.reduce(
      (acc, b) => acc + (typeof b?.count === "number" ? b.count : 0),
      0,
    );
    return Number.isInteger(sum) ? sum : undefined;
  }

  async function scanUnfilteredImages(call, corpusIds, limit, signal) {
    const pageLimit = Math.min(MAX_LIMIT, Math.max(limit * 2, 60));
    const collected = [];
    const seen = new Set();
    let cursor = "";
    for (let page = 0; page < MAX_FALLBACK_PAGES && collected.length < limit; page++) {
      const plainQuery = new URLSearchParams({
        corpus_ids: corpusIds.join(","),
        order: "accepted_at_desc",
        limit: String(pageLimit),
      });
      if (cursor) plainQuery.set("page_cursor", cursor);
      const response = await call(
        `/v0/records?${plainQuery}`,
        "GET",
        undefined,
        8000,
        signal,
      );
      if (response.status !== 200) {
        if (page === 0)
          throw failure(
            503,
            "Les images sont momentanément indisponibles. Réessayez.",
          );
        break;
      }
      const pageRecords = Array.isArray(response.data?.items)
        ? response.data.items
        : [];
      const hydrated = await hydrateRecords(call, pageRecords, signal);
      for (const item of hydrated) {
        if (seen.has(item.record_id)) continue;
        seen.add(item.record_id);
        collected.push(item);
      }
      const next = nonEmpty(response.data?.next_page_cursor);
      if (!next || next === cursor || !pageRecords.length) break;
      cursor = next;
    }
    return collected;
  }

  return {
    /** GET /demo/images/feed?corpora=...&limit=60 */
    async feed(params, signal) {
      const started = performance.now();
      const rawCorpora = params.get("corpora");
      const requested =
        rawCorpora && rawCorpora.trim()
          ? rawCorpora.split(",").map((s) => s.trim())
          : undefined;
      const ids = await resolveCorpora(requested);
      const limit = parseLimit(params.get("limit"), DEFAULT_FEED_LIMIT);

      if (!ids.length) {
        return {
          items: [],
          total: 0,
          corpora: [],
          timing: { total_ms: Math.round(performance.now() - started), core_ms: 0 },
        };
      }

      const timed = makeTimedUpstream();
      const imagePredicate = [
        { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
      ];
      const filteredQuery = new URLSearchParams({
        corpus_ids: ids.join(","),
        order: "accepted_at_desc",
        limit: String(limit),
        metadata: JSON.stringify(imagePredicate),
      });

      const response = await timed.call(
        `/v0/records?${filteredQuery}`,
        "GET",
        undefined,
        8000,
        signal,
      );

      if (
        response.status === 422 &&
        response.data?.code === "metadata_filter_unavailable"
      ) {
        const scanned = await scanUnfilteredImages(timed.call, ids, limit, signal);
        return {
          items: scanned.slice(0, limit),
          total: scanned.length,
          corpora: ids,
          timing: {
            total_ms: Math.round(performance.now() - started),
            core_ms: timed.ms(),
          },
        };
      }

      if (response.status !== 200)
        throw failure(503, "Les images sont momentanément indisponibles. Réessayez.");

      const records = Array.isArray(response.data?.items) ? response.data.items : [];
      const excluded = Array.isArray(response.data?.excluded_corpora)
        ? response.data.excluded_corpora
            .map((e) => e?.corpus_id)
            .filter((id) => typeof id === "string" && ids.includes(id))
        : [];

      const [primaryItems, excludedItems] = await Promise.all([
        hydrateRecords(timed.call, records, signal),
        excluded.length
          ? scanUnfilteredImages(timed.call, excluded, limit, signal).catch(() => [])
          : Promise.resolve([]),
      ]);

      let merged = primaryItems;
      if (excludedItems.length) {
        const byId = new Map();
        for (const item of [...primaryItems, ...excludedItems]) {
          if (!byId.has(item.record_id)) byId.set(item.record_id, item);
        }
        merged = [...byId.values()].sort(newestFirst);
      }

      const items = merged.slice(0, limit);
      let total = merged.length;
      if (response.data?.next_page_cursor) {
        const estimated = await estimateImageTotal(timed.call, ids, signal);
        if (estimated !== undefined) {
          const combined = estimated + excludedItems.length;
          if (combined >= total) total = combined;
        }
      }

      return {
        items,
        total,
        corpora: ids,
        timing: {
          total_ms: Math.round(performance.now() - started),
          core_ms: timed.ms(),
        },
      };
    },

    /** POST /demo/images/search */
    async search(body, signal) {
      const started = performance.now();
      if (!body || typeof body !== "object" || Array.isArray(body))
        throw failure(400, "Requête invalide.");
      if (body.query !== undefined && typeof body.query !== "string")
        throw failure(400, "Requête invalide.");
      if (body.query_blob_id !== undefined && typeof body.query_blob_id !== "string")
        throw failure(400, "Requête invalide.");
      if (body.corpora !== undefined && !Array.isArray(body.corpora))
        throw failure(400, "Requête invalide.");

      const query = typeof body.query === "string" ? body.query.trim() : "";
      const queryBlobId =
        typeof body.query_blob_id === "string" ? body.query_blob_id.trim() : "";

      if (!query && !queryBlobId)
        throw failure(
          400,
          "Saisissez un texte ou choisissez une image pour rechercher.",
        );
      if (query && queryBlobId)
        throw failure(
          400,
          "Indiquez soit un texte, soit une image, mais pas les deux.",
        );
      if (query.length > QUERY_CHARS)
        throw failure(422, "Cette recherche est trop longue.");
      if (queryBlobId && !BLOB_ID_RE.test(queryBlobId))
        throw failure(400, "Identifiant d’image invalide.");

      const ids = await resolveCorpora(body.corpora);
      const limit = parseLimit(body.limit, DEFAULT_SEARCH_LIMIT);
      const mode = query ? "text_to_image" : "image_to_image";

      if (!ids.length) {
        return {
          data: {
            mode,
            items: [],
            total: 0,
            corpora: [],
            timing: { total_ms: Math.round(performance.now() - started), core_ms: 0 },
          },
          serverTiming: null,
        };
      }

      const timed = makeTimedUpstream();
      let response;
      let fallback = "";

      if (query) {
        response = await timed.call(
          "/v0/search",
          "POST",
          {
            query,
            corpus_ids: ids,
            limit,
            include_media: true,
            filter: { modalities: ["image"] },
          },
          10000,
          signal,
        );
        if (shouldFallbackModality(response)) {
          fallback = "source_type_metadata";
          const fallbackBody = {
            query,
            corpus_ids: ids,
            limit,
            filter: {
              metadata: [
                { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
              ],
            },
          };
          response = await timed.call(
            "/v0/search",
            "POST",
            fallbackBody,
            10000,
            signal,
          );
          if (
            response.status === 503 &&
            response.data?.code === "model_unavailable"
          ) {
            response = await timed.call(
              "/v0/search",
              "POST",
              { ...fallbackBody, mode: "lexical" },
              10000,
              signal,
            );
          }
        }
        if (response.status !== 200) {
          const code = response.data?.code;
          if (response.status === 422 && code === "query_too_long")
            throw failure(422, "Cette recherche est trop longue.");
          if (
            response.status === 422 &&
            (code === "metadata_filter_unavailable" ||
              code === "modality_filter_unavailable")
          )
            throw failure(
              422,
              "Un corpus choisi doit être reconstruit avant de filtrer ses images.",
              code,
            );
          if (response.status === 422 && code === "unsupported_search")
            throw failure(
              422,
              "La recherche d’images n’est pas disponible sur ces corpus.",
              "unsupported_search",
            );
          if (response.status === 422)
            throw failure(422, "Cette recherche n’est pas valide.");
          throw failure(
            503,
            "La recherche d’images est momentanément indisponible. Réessayez.",
          );
        }
      } else {
        // ADR 0010 Slice 3 public multimodal search contract (query_blob_id + filter.modalities).
        // Pre-Slice-3 cores rejecting query_blob_id fail fast with a clear 422 instead of retrying.
        response = await timed.call(
          "/v0/search",
          "POST",
          {
            query_blob_id: queryBlobId,
            corpus_ids: ids,
            limit,
            include_media: true,
            filter: { modalities: ["image"] },
          },
          10000,
          signal,
        );
        if (shouldFallbackModality(response)) {
          // Keep an image-capable metadata predicate first so non-image hits do not starve the limit.
          fallback = "source_type_metadata";
          response = await timed.call(
            "/v0/search",
            "POST",
            {
              query_blob_id: queryBlobId,
              corpus_ids: ids,
              limit,
              filter: {
                metadata: [
                  { field: "metadata.source_type", any_of: IMAGE_SOURCE_TYPES },
                ],
              },
            },
            10000,
            signal,
          );
          if (
            !isQueryBlobRejected(response) &&
            (response.status === 400 ||
              response.status === 409 ||
              (response.status === 422 &&
                response.data?.code === "metadata_filter_unavailable"))
          ) {
            // Over-fetch when unfiltered so removing non-image hits after hydration still fills `limit`.
            fallback = "unfiltered_image_query";
            const overfetchLimit = Math.min(MAX_LIMIT, Math.max(limit * 3, 60));
            response = await timed.call(
              "/v0/search",
              "POST",
              {
                query_blob_id: queryBlobId,
                corpus_ids: ids,
                limit: overfetchLimit,
              },
              10000,
              signal,
            );
          }
        }
        if (response.status !== 200) {
          const code = response.data?.code;
          if (
            response.status === 503 ||
            code === "model_unavailable" ||
            code === "vectors_unavailable"
          )
            throw failure(
              503,
              "Aucun espace vectoriel image n’est actif pour la recherche par image. Réessayez plus tard.",
              code || "image_vectors_unavailable",
            );
          if (response.status === 422 || response.status === 400)
            throw failure(
              422,
              "La recherche par image similaire n’est pas prise en charge sur ces corpus (espace vectoriel image inactif).",
              code || "unsupported_image_search",
            );
          throw failure(
            503,
            "La recherche par image est momentanément indisponible. Réessayez.",
          );
        }
      }

      const rawHits = Array.isArray(response.data?.items)
        ? [...response.data.items]
        : [];
      rawHits.sort((a, b) => (a?.rank ?? 0) - (b?.rank ?? 0));
      const seen = new Set();
      const hits = rawHits.filter(
        (hit) => hit?.record_id && !seen.has(hit.record_id) && seen.add(hit.record_id),
      );

      const enriched = new Array(hits.length);
      const queue = hits.map((hit, index) => ({ hit, index }));
      await Promise.all(
        Array.from(
          { length: Math.min(HYDRATE_CONCURRENCY, queue.length) },
          async () => {
            for (let next; !signal?.aborted && (next = queue.shift()); ) {
              const { hit, index } = next;
              const hitMedia = normalizeMedia(hit.media);
              const hitHeadline = nonEmpty(hit.headline) || nonEmpty(hit.title);
              const hitCaption =
                nonEmpty(hit.caption) || nonEmpty(hit.excerpt?.text);
              const hitCorpus = nonEmpty(hit.corpus_id);
              const score = finiteNumber(hit.score);
              const modality = nonEmpty(hit.modality) || "image";
              const rank = finiteNumber(hit.rank) ?? index + 1;
              const explanation = nonEmpty(hit.explanation);

              // Use hydrated hit.media directly when it already carries full metadata.
              if (hitMedia && hitHeadline && hitCorpus) {
                enriched[index] = {
                  record_id: hit.record_id,
                  version_id: hit.version_id,
                  corpus_id: hitCorpus,
                  headline: hitHeadline,
                  caption: hitCaption !== hitHeadline ? hitCaption : "",
                  source: nonEmpty(hit.source) || nonEmpty(hit.namespace),
                  created_at:
                    nonEmpty(hit.created_at) || nonEmpty(hit.published_at) || null,
                  media: hitMedia,
                  modality,
                  rank,
                  ...(score !== undefined ? { score } : {}),
                  ...(explanation ? { explanation } : {}),
                };
                continue;
              }

              // Otherwise hydrate from the cached Record source & immutable Version.
              const [source, versionData] = await Promise.all([
                hitCorpus
                  ? { corpus_id: hitCorpus, namespace: nonEmpty(hit.namespace) }
                  : fetchSource(timed.call, hit.record_id, signal),
                hit.version_id
                  ? fetchVersion(timed.call, hit.record_id, hit.version_id, signal)
                  : null,
              ]);

              if (versionData) {
                const base = toImageItem(
                  {
                    record_id: hit.record_id,
                    source: source || { corpus_id: hitCorpus, namespace: "" },
                    current_version_id: hit.version_id,
                  },
                  versionData,
                );
                const mergedMedia = hitMedia
                  ? { ...(base?.media || {}), ...hitMedia }
                  : base?.media || null;
                if (mergedMedia) {
                  const headline =
                    hitHeadline || base?.headline || hit.record_id;
                  const caption =
                    hitCaption && hitCaption !== headline
                      ? hitCaption
                      : base?.caption || "";
                  enriched[index] = {
                    record_id: hit.record_id,
                    version_id: hit.version_id,
                    corpus_id:
                      base?.corpus_id || hitCorpus || source?.corpus_id || "",
                    headline,
                    caption,
                    source: base?.source || nonEmpty(hit.source),
                    created_at: base?.created_at || null,
                    media: mergedMedia,
                    modality,
                    rank,
                    ...(score !== undefined ? { score } : {}),
                    ...(explanation ? { explanation } : {}),
                  };
                  continue;
                }
              }

              // Last resort: core hydrated hit.media even if the version fetch missed.
              if (hitMedia) {
                const headline = hitHeadline || hitCaption || hit.record_id;
                enriched[index] = {
                  record_id: hit.record_id,
                  version_id: hit.version_id,
                  corpus_id: hitCorpus || source?.corpus_id || "",
                  headline,
                  caption: hitCaption && hitCaption !== headline ? hitCaption : "",
                  source:
                    nonEmpty(hit.source) ||
                    nonEmpty(source?.namespace) ||
                    nonEmpty(hit.namespace),
                  created_at: nonEmpty(hit.created_at) || null,
                  media: hitMedia,
                  modality,
                  rank,
                  ...(score !== undefined ? { score } : {}),
                  ...(explanation ? { explanation } : {}),
                };
              }
            }
          },
        ),
      );
      signal?.throwIfAborted();

      const items = enriched.filter(Boolean).slice(0, limit);
      const phases = parseServerTiming(response.serverTiming);
      const data = {
        mode,
        items,
        total: items.length,
        corpora: ids,
        ...(fallback ? { fallback } : {}),
        ...(response.data?.excluded_corpora?.length
          ? { excluded_corpora: response.data.excluded_corpora }
          : {}),
        ...(response.data?.retrieval_profile
          ? { retrieval_profile: response.data.retrieval_profile }
          : {}),
        timing: {
          total_ms: Math.round(performance.now() - started),
          core_ms: timed.ms(),
          ...(Object.keys(phases).length ? { phases } : {}),
        },
      };

      return { data, serverTiming: response.serverTiming || null };
    },
  };
}
