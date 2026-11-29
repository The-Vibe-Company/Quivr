#!/usr/bin/env node
// Permanent Demo Tester Army: exercises every demo facade endpoint and every
// real-browser UI flow (desktop + mobile) against any live or local Quivr demo
// URL, catching 5xx/422 regressions, broken images, console errors, and layout
// overflows automatically.
//
// Reads DEMO_URL (or --url) and DEMO_PASSWORD strictly from environment
// variables. Never prints DEMO_PASSWORD, session cookies, or tokens.

import { mkdir, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { pathToFileURL } from "node:url";

const DEFAULT_REPORT_DIR = ".scratch/demo-tester-army";
const DEFAULT_TIMEOUT_MS = 20_000;
const DEFAULT_MAX_CORPORA = 16;
const LOOPBACK_HOSTS = new Set(["localhost", "127.0.0.1", "[::1]", "::1"]);
const VIEWPORTS = [
  { name: "desktop", width: 1440, height: 900 },
  { name: "mobile", width: 390, height: 844 },
];

const USAGE = `Quivr Demo Tester Army

Usage:
  node scripts/demo-tester-army.mjs [options]
  npm run test:live-demo -- [options]

Environment variables:
  DEMO_URL             Target demo base URL (e.g. https://demo.example.com)
  DEMO_PASSWORD        Demo password (read strictly from env; never printed)

Options:
  --url <url>          Target demo base URL (overrides DEMO_URL)
  --skip-browser       Run Phase A (HTTP endpoints) only
  --endpoints-only     Alias for --skip-browser
  --report-dir <dir>   Output directory for report.json, report.md & screenshots
                       (default: ${DEFAULT_REPORT_DIR})
  --json               Print JSON report to stdout instead of Markdown summary
  --query <term>       Override search query term (default: auto-discovered)
  --timeout-ms <ms>    Per-request and browser action timeout (default: ${DEFAULT_TIMEOUT_MS})
  --max-corpora <n>    Max corpora to test individually (default: ${DEFAULT_MAX_CORPORA})
  -h, --help           Show this help message and exit
`;

export function parseArgs(argv, env = process.env) {
  const opts = {
    url: env.DEMO_URL || "",
    password: env.DEMO_PASSWORD || "",
    skipBrowser: false,
    reportDir: DEFAULT_REPORT_DIR,
    json: false,
    query: "",
    timeoutMs: DEFAULT_TIMEOUT_MS,
    maxCorpora: DEFAULT_MAX_CORPORA,
    help: false,
  };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "-h" || arg === "--help") {
      opts.help = true;
    } else if (arg === "--skip-browser" || arg === "--endpoints-only") {
      opts.skipBrowser = true;
    } else if (arg === "--json") {
      opts.json = true;
    } else if (arg === "--url") {
      opts.url = argv[++i] || "";
    } else if (arg.startsWith("--url=")) {
      opts.url = arg.slice(6);
    } else if (arg === "--report-dir") {
      opts.reportDir = argv[++i] || "";
    } else if (arg.startsWith("--report-dir=")) {
      opts.reportDir = arg.slice(13);
    } else if (arg === "--query") {
      opts.query = argv[++i] || "";
    } else if (arg.startsWith("--query=")) {
      opts.query = arg.slice(8);
    } else if (arg === "--timeout-ms") {
      opts.timeoutMs = Number(argv[++i]);
    } else if (arg.startsWith("--timeout-ms=")) {
      opts.timeoutMs = Number(arg.slice(13));
    } else if (arg === "--max-corpora") {
      opts.maxCorpora = Number(argv[++i]);
    } else if (arg.startsWith("--max-corpora=")) {
      opts.maxCorpora = Number(arg.slice(14));
    } else {
      throw new Error(`Unknown option: ${arg}`);
    }
  }
  if (!opts.help) {
    if (!opts.url) throw new Error("Missing target URL: set DEMO_URL or pass --url <url>.");
    let parsed;
    try {
      parsed = new URL(opts.url);
    } catch {
      throw new Error(`Invalid target URL: ${opts.url}`);
    }
    if (parsed.protocol !== "https:") {
      const isLoopbackHttp =
        parsed.protocol === "http:" && LOOPBACK_HOSTS.has(parsed.hostname.toLowerCase());
      if (!isLoopbackHttp) {
        throw new Error(
          `Refusing non-HTTPS target URL (${parsed.origin}): remote targets must use https:// (http:// is allowed only for localhost, 127.0.0.1, or [::1]).`,
        );
      }
    }
    opts.url = parsed.origin + parsed.pathname.replace(/\/+$/, "");
    opts.origin = parsed.origin;
    if (!Number.isFinite(opts.timeoutMs) || opts.timeoutMs < 500) {
      throw new Error("Invalid --timeout-ms value (must be >= 500).");
    }
    if (!Number.isInteger(opts.maxCorpora) || opts.maxCorpora < 1) {
      throw new Error("Invalid --max-corpora value (must be an integer >= 1).");
    }
    if (!opts.reportDir) {
      throw new Error("Invalid --report-dir value.");
    }
  }
  return opts;
}

function redactSecret(text, secret) {
  let out = String(text ?? "");
  if (secret && secret.length > 0) {
    out = out.split(secret).join("[REDACTED]");
  }
  out = out.replace(/quivr_demo=[^;\s"']+/gi, "quivr_demo=[REDACTED]");
  out = out.replace(/Bearer\s+[A-Za-z0-9._~+/-]+=*/gi, "Bearer [REDACTED]");
  return out;
}

function extractSessionCookie(headers) {
  const rawList =
    typeof headers.getSetCookie === "function"
      ? headers.getSetCookie()
      : headers.get("set-cookie")
        ? [headers.get("set-cookie")]
        : [];
  for (const raw of rawList) {
    const first = String(raw || "").split(";", 1)[0].trim();
    if (first.startsWith("quivr_demo=")) return first;
  }
  return "";
}

function pickSearchTerm(items, fallback = "news") {
  const stop = new Set([
    "avec", "dans", "pour", "sans", "sous", "chez", "plus", "tout", "tous",
    "toute", "toutes", "cette", "sont", "mais", "elle", "nous", "vous", "leur",
    "leurs", "from", "with", "that", "this", "have", "will", "into", "over",
    "after", "about", "there", "their", "been", "were", "what", "when", "where",
    "sans", "titre", "image", "photo",
  ]);
  for (const item of items || []) {
    const text = [item?.title, item?.headline, item?.excerpt, item?.caption]
      .filter((v) => typeof v === "string" && v.trim())
      .join(" ");
    const tokens = text.match(/\p{L}{4,}/gu) || [];
    for (const token of tokens) {
      const lower = token.toLowerCase();
      if (!stop.has(lower)) return lower;
    }
  }
  return fallback;
}

function slugify(value) {
  return String(value || "check")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 64) || "check";
}

async function runEndpointPhase(opts) {
  const results = [];
  let cookie = "";
  const origin = opts.origin;
  const base = opts.url;

  async function request({
    name,
    method = "GET",
    path,
    body,
    authenticated = true,
    binary = false,
    validate,
  }) {
    const started = performance.now();
    const headers = {};
    if (authenticated && cookie) headers.Cookie = cookie;
    if (method !== "GET" && method !== "HEAD") {
      headers.Origin = origin;
      if (body !== undefined) headers["Content-Type"] = "application/json";
    }
    let status = 0;
    let data = null;
    let bytes = null;
    let contentType = "";
    let responseHeaders = null;
    let ok = false;
    let skipped = false;
    let detail = "";
    try {
      const response = await fetch(base + path, {
        method,
        headers,
        body: body !== undefined ? JSON.stringify(body) : undefined,
        redirect: "manual",
        signal: AbortSignal.timeout(opts.timeoutMs),
      });
      status = response.status;
      responseHeaders = response.headers;
      contentType = (response.headers.get("content-type") || "").split(";", 1)[0].trim().toLowerCase();
      if (binary) {
        bytes = Buffer.from(await response.arrayBuffer());
      } else if (status !== 204) {
        const text = await response.text();
        if (text) {
          try {
            data = JSON.parse(text);
          } catch {
            data = { _raw: text.slice(0, 240) };
          }
        }
      }
      const verdict = validate({ status, data, bytes, contentType, headers: responseHeaders });
      ok = Boolean(verdict.ok);
      skipped = Boolean(verdict.skipped);
      detail = redactSecret(verdict.detail || "", opts.password);
    } catch (error) {
      ok = false;
      detail = redactSecret(error instanceof Error ? error.message : String(error), opts.password);
    }
    const latency_ms = Math.round(performance.now() - started);
    const entry = {
      name,
      method,
      path,
      status,
      ok,
      ...(skipped ? { skipped: true } : {}),
      latency_ms,
      detail,
    };
    results.push(entry);
    return { entry, status, data, bytes, contentType, headers: responseHeaders };
  }

  // 1. Healthz
  await request({
    name: "healthz",
    method: "GET",
    path: "/healthz",
    authenticated: false,
    validate: ({ status }) =>
      status === 204
        ? { ok: true, detail: "204 No Content" }
        : { ok: false, detail: `Expected 204, got ${status}` },
  });

  // 2. Login
  const loginRes = await request({
    name: "demo_login",
    method: "POST",
    path: "/demo/login",
    authenticated: false,
    body: { password: opts.password },
    validate: ({ status, data, headers }) => {
      if (status !== 200) return { ok: false, detail: `Expected 200, got ${status}: ${data?.message || ""}` };
      if (!data?.authenticated) return { ok: false, detail: "Response missing authenticated: true" };
      const extracted = extractSessionCookie(headers);
      if (!extracted) return { ok: false, detail: "Missing quivr_demo Set-Cookie header" };
      cookie = extracted;
      return { ok: true, detail: "authenticated session cookie acquired" };
    },
  });

  if (!loginRes.entry.ok) {
    return {
      results,
      discovered: {
        corpusIds: [],
        demoCorpusId: "",
        searchTerm: opts.query || "news",
        adminEnabled: false,
        imageCount: 0,
      },
    };
  }

  // 3. Session
  const sessionRes = await request({
    name: "demo_session",
    method: "GET",
    path: "/demo/session",
    validate: ({ status, data }) =>
      status === 200 && typeof data?.corpus_id === "string" && data.corpus_id.length > 0
        ? { ok: true, detail: `demo corpus=${data.corpus_id}` }
        : { ok: false, detail: `Expected 200 with corpus_id, got ${status}` },
  });
  const demoCorpusId = sessionRes.data?.corpus_id || "";

  // 4. Corpora
  const corporaRes = await request({
    name: "demo_corpora",
    method: "GET",
    path: "/demo/corpora",
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items) && data.items.length > 0
        ? { ok: true, detail: `${data.items.length} readable corpora` }
        : { ok: false, detail: `Expected 200 with non-empty items, got ${status}` },
  });
  const allCorpora = Array.isArray(corporaRes.data?.items) ? corporaRes.data.items : [];
  const corpusIds = allCorpora
    .map((c) => c?.corpus_id)
    .filter((id) => typeof id === "string" && id.length > 0)
    .slice(0, opts.maxCorpora);
  if (!corpusIds.length && demoCorpusId) corpusIds.push(demoCorpusId);
  const allCorporaParam = corpusIds.join(",");

  const discoveredItems = [];
  let textRecord = null;
  let imageRecord = null;

  function inspectItems(items) {
    if (!Array.isArray(items)) return;
    for (const item of items) {
      if (!item?.record_id) continue;
      discoveredItems.push(item);
      if (!textRecord && !item.media) {
        textRecord = item;
      }
      if (item.media?.part_key) {
        if (!imageRecord || (!imageRecord.media?.blob_id && item.media.blob_id)) {
          imageRecord = item;
        }
      }
    }
  }

  // 5. Explore browse — Tous (all, image, text) + pagination
  const exploreAll = await request({
    name: "explore_tous_all",
    method: "GET",
    path: `/demo/explore?corpora=${encodeURIComponent(allCorporaParam)}&modality=all`,
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} items${data.next_cursor ? ", has next_cursor" : ""}` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
  });
  inspectItems(exploreAll.data?.items);

  if (exploreAll.data?.next_cursor) {
    const page2 = await request({
      name: "explore_tous_pagination",
      method: "GET",
      path: `/demo/explore?corpora=${encodeURIComponent(allCorporaParam)}&modality=all&cursor=${encodeURIComponent(exploreAll.data.next_cursor)}`,
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.items)
          ? { ok: true, detail: `page 2 returned ${data.items.length} items` }
          : { ok: false, detail: `Expected 200 on pagination cursor, got ${status}: ${data?.code || data?.message || ""}` },
    });
    inspectItems(page2.data?.items);
  }

  const exploreImage = await request({
    name: "explore_tous_image",
    method: "GET",
    path: `/demo/explore?corpora=${encodeURIComponent(allCorporaParam)}&modality=image`,
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} image items` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
  });
  inspectItems(exploreImage.data?.items);

  const exploreText = await request({
    name: "explore_tous_text",
    method: "GET",
    path: `/demo/explore?corpora=${encodeURIComponent(allCorporaParam)}&modality=text`,
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} text items` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
  });
  inspectItems(exploreText.data?.items);

  // Per individual corpus browse
  for (const cid of corpusIds) {
    const perCorpus = await request({
      name: `explore_corpus_${slugify(cid)}`,
      method: "GET",
      path: `/demo/explore?corpora=${encodeURIComponent(cid)}&modality=all`,
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.items)
          ? { ok: true, detail: `${data.items.length} items` }
          : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
    });
    inspectItems(perCorpus.data?.items);
  }

  // 6. Images feed (Tous + per corpus) — also helps discover image records/blobs
  const imagesFeedTous = await request({
    name: "images_feed_tous",
    method: "GET",
    path: `/demo/images/feed?corpora=${encodeURIComponent(allCorporaParam)}`,
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} images` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
  });
  inspectItems(imagesFeedTous.data?.items);

  for (const cid of corpusIds) {
    const feedPerCorpus = await request({
      name: `images_feed_corpus_${slugify(cid)}`,
      method: "GET",
      path: `/demo/images/feed?corpora=${encodeURIComponent(cid)}`,
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.items)
          ? { ok: true, detail: `${data.items.length} images` }
          : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
    });
    inspectItems(feedPerCorpus.data?.items);
  }

  const searchTerm = opts.query || pickSearchTerm(discoveredItems, "news");

  // 7. Explore text search on Tous (all, image, text) + per corpus
  for (const modality of ["all", "image", "text"]) {
    await request({
      name: `explore_search_tous_${modality}`,
      method: "GET",
      path: `/demo/explore?corpora=${encodeURIComponent(allCorporaParam)}&modality=${modality}&q=${encodeURIComponent(searchTerm)}`,
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.items)
          ? { ok: true, detail: `q="${searchTerm}" -> ${data.items.length} items` }
          : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
    });
  }

  for (const cid of corpusIds) {
    await request({
      name: `explore_search_corpus_${slugify(cid)}`,
      method: "GET",
      path: `/demo/explore?corpora=${encodeURIComponent(cid)}&modality=all&q=${encodeURIComponent(searchTerm)}`,
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.items)
          ? { ok: true, detail: `q="${searchTerm}" -> ${data.items.length} items` }
          : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
    });
  }

  // 8. Explore facets (accuracy=fast for common fields + modality=text)
  for (const field of [
    "metadata.published_at",
    "metadata.language",
    "metadata.subjects",
    "metadata.country",
  ]) {
    await request({
      name: `explore_facets_${slugify(field)}`,
      method: "GET",
      path: `/demo/explore/facets?corpora=${encodeURIComponent(allCorporaParam)}&accuracy=fast&field=${encodeURIComponent(field)}`,
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.fields)
          ? { ok: true, detail: `${data.fields.length} facet field(s)` }
          : { ok: false, detail: `Expected 200 with fields[], got ${status}: ${data?.code || data?.message || ""}` },
    });
  }

  await request({
    name: "explore_facets_text_modality",
    method: "GET",
    path: `/demo/explore/facets?corpora=${encodeURIComponent(allCorporaParam)}&accuracy=fast&modality=text&field=metadata.language`,
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.fields)
        ? { ok: true, detail: `${data.fields.length} facet field(s)` }
        : { ok: false, detail: `Expected 200 with fields[], got ${status}: ${data?.code || data?.message || ""}` },
  });

  // 9. Explore record details + streaming image content
  if (!textRecord && discoveredItems.length > 0) textRecord = discoveredItems[0];
  if (textRecord) {
    await request({
      name: "explore_record_text",
      method: "GET",
      path: `/demo/explore/records/${encodeURIComponent(textRecord.record_id)}`,
      validate: ({ status, data }) =>
        status === 200 && data?.record?.record_id === textRecord.record_id
          ? { ok: true, detail: `record=${textRecord.record_id}` }
          : { ok: false, detail: `Expected 200 for record ${textRecord.record_id}, got ${status}` },
    });
  } else {
    results.push({
      name: "explore_record_text",
      method: "GET",
      path: "/demo/explore/records/:id",
      status: 0,
      ok: true,
      skipped: true,
      latency_ms: 0,
      detail: "no text record discovered",
    });
  }

  let discoveredBlobId = imageRecord?.media?.blob_id || "";
  if (imageRecord) {
    const imgDetail = await request({
      name: "explore_record_image",
      method: "GET",
      path: `/demo/explore/records/${encodeURIComponent(imageRecord.record_id)}`,
      validate: ({ status, data }) =>
        status === 200 && data?.record?.record_id === imageRecord.record_id
          ? { ok: true, detail: `record=${imageRecord.record_id}` }
          : { ok: false, detail: `Expected 200 for image record ${imageRecord.record_id}, got ${status}` },
    });
    const manifestParts = imgDetail.data?.version?.manifest?.parts || [];
    const imgPart = manifestParts.find(
      (p) => p?.content?.kind === "blob" && String(p?.content?.media_type || "").startsWith("image/"),
    );
    if (!discoveredBlobId && imgPart?.content?.blob_id) {
      discoveredBlobId = imgPart.content.blob_id;
    }
    const versionId = imageRecord.version_id || imgDetail.data?.version?.version_id;
    const partKey = imageRecord.media?.part_key || imgPart?.key;
    if (versionId && partKey) {
      for (const variant of ["thumbnail", "preview"]) {
        await request({
          name: `explore_image_content_${variant}`,
          method: "GET",
          path: `/demo/explore/records/${encodeURIComponent(imageRecord.record_id)}/versions/${encodeURIComponent(versionId)}/parts/${encodeURIComponent(partKey)}/content?variant=${variant}`,
          binary: true,
          validate: ({ status, contentType, bytes }) => {
            if (status !== 200) return { ok: false, detail: `Expected 200, got ${status}` };
            if (!contentType.startsWith("image/")) {
              return { ok: false, detail: `Expected image/* Content-Type, got "${contentType}"` };
            }
            if (!bytes || bytes.length === 0) {
              return { ok: false, detail: "Expected non-empty image bytes" };
            }
            return { ok: true, detail: `${contentType} (${bytes.length} bytes)` };
          },
        });
      }
    }
  } else {
    results.push({
      name: "explore_record_image",
      method: "GET",
      path: "/demo/explore/records/:id",
      status: 0,
      ok: true,
      skipped: true,
      latency_ms: 0,
      detail: "no image record discovered",
    });
  }

  // 10. Images search (text-to-image + image-to-image query_blob_id)
  await request({
    name: "images_search_text_tous",
    method: "POST",
    path: "/demo/images/search",
    body: { query: searchTerm, corpora: corpusIds, limit: 12 },
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `q="${searchTerm}" -> ${data.items.length} images` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
  });

  if (discoveredBlobId) {
    await request({
      name: "images_search_blob_tous",
      method: "POST",
      path: "/demo/images/search",
      body: { query_blob_id: discoveredBlobId, corpora: corpusIds, limit: 12 },
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.items)
          ? { ok: true, detail: `blob=${discoveredBlobId} -> ${data.items.length} similar images` }
          : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
    });
  } else {
    results.push({
      name: "images_search_blob_tous",
      method: "POST",
      path: "/demo/images/search",
      status: 0,
      ok: true,
      skipped: true,
      latency_ms: 0,
      detail: "no image blob_id discovered",
    });
  }

  // 11. Feed endpoints
  await request({
    name: "demo_feed",
    method: "GET",
    path: "/demo/feed",
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} items` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}` },
  });

  const nowMs = Date.now();
  const dayMs = 86_400_000;
  const bounds = [0, 1, 2, 3].map((d) => new Date(nowMs - d * dayMs).toISOString()).join(",");
  await request({
    name: "demo_feed_days",
    method: "GET",
    path: `/demo/feed/days?bounds=${encodeURIComponent(bounds)}`,
    validate: ({ status, data }) =>
      status === 200 && typeof data?.total === "number"
        ? { ok: true, detail: `total=${data.total}` }
        : { ok: false, detail: `Expected 200 with numeric total, got ${status}` },
  });

  const beforeIso = new Date(nowMs).toISOString();
  const afterIso = new Date(nowMs - 7 * dayMs).toISOString();
  await request({
    name: "demo_feed_page",
    method: "GET",
    path: `/demo/feed/page?after=${encodeURIComponent(afterIso)}&before=${encodeURIComponent(beforeIso)}`,
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} items` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}` },
  });

  await request({
    name: "demo_feed_topics",
    method: "GET",
    path: `/demo/feed/topics?after=${encodeURIComponent(afterIso)}&before=${encodeURIComponent(beforeIso)}`,
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} topics` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}` },
  });

  // 12. Search endpoints (facade relays /v0/search and /v0/search/profiles)
  await request({
    name: "search_profiles",
    method: "GET",
    path: "/v0/search/profiles",
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} profile(s)` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}` },
  });

  const searchCorpora = demoCorpusId ? [demoCorpusId] : corpusIds.slice(0, 1);
  await request({
    name: "search_hybrid",
    method: "POST",
    path: "/v0/search",
    body: { query: searchTerm, corpus_ids: searchCorpora, limit: 10 },
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `q="${searchTerm}" -> ${data.items.length} hits` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
  });

  await request({
    name: "search_lexical",
    method: "POST",
    path: "/v0/search",
    body: { query: searchTerm, corpus_ids: searchCorpora, mode: "lexical", limit: 10 },
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `q="${searchTerm}" -> ${data.items.length} lexical hits` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}: ${data?.code || data?.message || ""}` },
  });

  // 13. Alerts, Connectors/Sources, Admin & Usage stats
  await request({
    name: "demo_alerts",
    method: "GET",
    path: "/demo/alerts",
    validate: ({ status, data }) =>
      status === 200 && typeof data === "object" && data !== null
        ? { ok: true, detail: data.available === false ? "alerts unavailable (200)" : `${(data.items || []).length} alerts` }
        : { ok: false, detail: `Expected 200, got ${status}` },
  });

  await request({
    name: "connectors_list",
    method: "GET",
    path: "/v0/connectors",
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} connectors` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}` },
  });

  await request({
    name: "connector_kinds",
    method: "GET",
    path: "/v0/connector-kinds",
    validate: ({ status, data }) =>
      status === 200 && Array.isArray(data?.items)
        ? { ok: true, detail: `${data.items.length} kinds` }
        : { ok: false, detail: `Expected 200 with items[], got ${status}` },
  });

  await request({
    name: "sources_stats",
    method: "GET",
    path: "/demo/sources/stats",
    validate: ({ status, data }) =>
      status === 200 && typeof data === "object" && data !== null
        ? { ok: true, detail: "sources stats ok" }
        : { ok: false, detail: `Expected 200, got ${status}` },
  });

  let adminEnabled = false;
  await request({
    name: "demo_admin",
    method: "GET",
    path: "/demo/admin",
    validate: ({ status, data }) => {
      if (status === 200 && Array.isArray(data?.documents)) {
        adminEnabled = true;
        return { ok: true, detail: `${data.documents.length} admin documents` };
      }
      if (status === 403) {
        return { ok: true, skipped: true, detail: "admin disabled (403 observability:read)" };
      }
      return { ok: false, detail: `Expected 200 (or 403 when disabled), got ${status}` };
    },
  });

  if (adminEnabled) {
    await request({
      name: "demo_admin_plugins",
      method: "GET",
      path: "/demo/admin/plugins",
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.items)
          ? { ok: true, detail: `${data.items.length} active plugins` }
          : { ok: false, detail: `Expected 200 with items[], got ${status}` },
    });

    await request({
      name: "demo_admin_search_phases",
      method: "GET",
      path: "/demo/admin/search-phases",
      validate: ({ status, data }) =>
        status === 200 && typeof data === "object" && data !== null
          ? { ok: true, detail: "search phases ok" }
          : { ok: false, detail: `Expected 200, got ${status}` },
    });

    await request({
      name: "demo_admin_history",
      method: "GET",
      path: "/demo/admin/history?tz=UTC",
      validate: ({ status, data }) =>
        status === 200 && Array.isArray(data?.days)
          ? { ok: true, detail: `${data.days.length} history day(s)` }
          : { ok: false, detail: `Expected 200 with days[], got ${status}` },
    });

    for (const [kind, win] of [
      ["steps", "1h"],
      ["searches", "24h"],
      ["received", "24h"],
    ]) {
      await request({
        name: `demo_admin_stats_${kind}`,
        method: "GET",
        path: `/demo/admin/stats/${kind}?window=${win}`,
        validate: ({ status }) => {
          if (status === 200) return { ok: true, detail: `stats/${kind} (${win}) ok` };
          if (status === 404) return { ok: true, skipped: true, detail: `stats/${kind} not supported by core (404)` };
          return { ok: false, detail: `Expected 200 (or 404 on older core), got ${status}` };
        },
      });
    }
  }

  return {
    results,
    discovered: {
      corpusIds,
      demoCorpusId,
      searchTerm,
      adminEnabled,
      imageCount: (exploreImage.data?.items || []).length || (imagesFeedTous.data?.items || []).length,
    },
  };
}

const PRE_LOGIN_READ_EARLY_PATHS = new Set([
  "/demo/session",
  "/demo/feed",
  "/demo/alerts",
  "/v0/connectors",
]);

function isExpectedClientResponse(pathname, status, isPreLogin, adminEnabled) {
  if (status < 400 || status >= 500) return false;
  // Initial unauthenticated readEarly() probes issued by main.tsx before UI login completes.
  if (isPreLogin && PRE_LOGIN_READ_EARLY_PATHS.has(pathname) && status === 401) return true;
  // RSS source logos may be absent (404 cached for 1h by server.mjs).
  if (pathname.startsWith("/demo/sources/logo/") && status === 404) return true;
  // Deployments without observability:read return 403 on admin routes.
  if (!adminEnabled && (pathname === "/demo/admin" || pathname.startsWith("/demo/admin/")) && status === 403) {
    return true;
  }
  return false;
}

async function visibleRedErrorBanners(page) {
  return page.evaluate(() => {
    const found = [];
    const seen = new Set();
    for (const el of document.querySelectorAll('[role="alert"], .notice[data-tone="error"]')) {
      if (seen.has(el)) continue;
      seen.add(el);
      const style = window.getComputedStyle(el);
      if (style.display === "none" || style.visibility === "hidden") continue;
      const rect = el.getBoundingClientRect();
      if (rect.width === 0 && rect.height === 0) continue;
      const text = (el.textContent || "").replace(/\s+/g, " ").trim();
      if (text) found.push(text);
    }
    return found;
  });
}

async function checkHorizontalOverflow(page) {
  return page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }));
}

async function waitForPageSettled(page, timeout) {
  await page.waitForFunction(
    () => !document.querySelector(".loading-state, .photo-skeleton, .wire-skeleton"),
    undefined,
    { timeout },
  );
}

async function runBrowserPhase(opts, discovered) {
  const { chromium } = await import("@playwright/test");
  const screenshotDir = join(opts.reportDir, "screenshots");
  const browser = await chromium.launch({ headless: true });
  const viewportReports = [];

  try {
    for (const vp of VIEWPORTS) {
      const context = await browser.newContext({
        viewport: { width: vp.width, height: vp.height },
      });
      const page = await context.newPage();
      page.setDefaultTimeout(opts.timeoutMs);

      const consoleErrors = [];
      const pageErrors = [];
      const serverErrors = [];
      const unexpectedClientErrors = [];
      const preLoginRequests = new WeakSet();
      let loggedIn = false;
      let expectedPreLogin401s = 0;
      let trackingPublishedAt = false;
      let publishedAtFacetCalls = 0;

      page.on("console", (msg) => {
        if (msg.type() === "error") {
          const text = redactSecret(msg.text(), opts.password);
          // Ignore browser's own 401 console log from expected pre-login readEarly() probes
          // (all post-login 401s are strictly caught by the response listener below).
          if (/Failed to load resource.*status of 401/i.test(text) && (!loggedIn || expectedPreLogin401s > 0)) {
            if (expectedPreLogin401s > 0) expectedPreLogin401s--;
            return;
          }
          if (/Failed to load resource.*status of 404/i.test(text)) {
            // Checked via response listener for exact URL filtering.
            return;
          }
          if (!discovered.adminEnabled && /status of 403/i.test(text)) return;
          consoleErrors.push(text);
        }
      });

      page.on("pageerror", (error) => {
        pageErrors.push(redactSecret(error.message || String(error), opts.password));
      });

      page.on("request", (req) => {
        if (!loggedIn) preLoginRequests.add(req);
        if (!trackingPublishedAt) return;
        try {
          const u = new URL(req.url());
          if (u.pathname === "/demo/explore/facets" && u.searchParams.get("field") === "metadata.published_at") {
            publishedAtFacetCalls++;
          }
        } catch {
          // ignore non-HTTP URLs
        }
      });

      page.on("response", (res) => {
        const status = res.status();
        const isPreLogin = preLoginRequests.has(res.request());
        let pathname = res.url();
        try {
          pathname = new URL(res.url()).pathname;
        } catch {
          // keep raw
        }
        if (status >= 500) {
          serverErrors.push(`${status} ${res.request().method()} ${pathname}`);
        } else if (status >= 400) {
          if (isPreLogin && PRE_LOGIN_READ_EARLY_PATHS.has(pathname) && status === 401) {
            expectedPreLogin401s++;
          } else if (!isExpectedClientResponse(pathname, status, isPreLogin, discovered.adminEnabled)) {
            unexpectedClientErrors.push(`${status} ${res.request().method()} ${pathname}`);
          }
        }
      });

      const steps = [];
      async function runStep(name, fn) {
        const started = performance.now();
        let ok = false;
        let detail = "";
        let screenshot;
        try {
          detail = (await fn()) || "ok";
          ok = true;
        } catch (error) {
          ok = false;
          detail = redactSecret(error instanceof Error ? error.message : String(error), opts.password);
          try {
            await mkdir(screenshotDir, { recursive: true });
            screenshot = join(screenshotDir, `${vp.name}-${slugify(name)}.png`);
            await page.screenshot({ path: screenshot, fullPage: true });
          } catch {
            screenshot = undefined;
          }
        }
        steps.push({
          viewport: vp.name,
          name,
          ok,
          duration_ms: Math.round(performance.now() - started),
          detail,
          ...(screenshot ? { screenshot } : {}),
        });
        return ok;
      }

      async function assertCleanLayout(label) {
        const banners = await visibleRedErrorBanners(page);
        if (banners.length > 0) {
          throw new Error(`${label}: visible red error banner(s): ${banners.join(" | ")}`);
        }
        const { scrollWidth, innerWidth } = await checkHorizontalOverflow(page);
        if (scrollWidth > innerWidth) {
          throw new Error(`${label}: horizontal overflow detected (scrollWidth=${scrollWidth} > innerWidth=${innerWidth})`);
        }
      }

      const nav = page.locator('nav[aria-label="Sections"]');

      // Step 1: Login via UI form (or passwordless session)
      const loggedInOk = await runStep("login", async () => {
        await page.goto(`${opts.url}/`, { waitUntil: "domcontentloaded" });
        const loginInput = page.locator("#password");
        await Promise.race([
          nav.waitFor({ state: "visible", timeout: opts.timeoutMs }),
          loginInput.waitFor({ state: "visible", timeout: opts.timeoutMs }),
        ]);
        if (await loginInput.isVisible()) {
          await loginInput.fill(opts.password);
          await page.locator('form button[type="submit"], form button.primary').first().click();
          await nav.waitFor({ state: "visible", timeout: opts.timeoutMs });
        }
        loggedIn = true;
        return "authenticated shell visible";
      });

      if (loggedInOk) {
        // Step 2: Home Fil
        await runStep("home_fil", async () => {
          const filTab = nav.locator('a[data-section="feed"]');
          const current = await filTab.getAttribute("aria-current");
          if (current !== "page") throw new Error(`Expected Fil tab aria-current="page", got "${current}"`);
          await waitForPageSettled(page, opts.timeoutMs);
          await assertCleanLayout("Fil");
          return "Fil rendered cleanly, zero overflow";
        });

        // Step 3: Click Explorer -> Tous selected, Chronologie collapsed, zero published_at facet call
        await runStep("explorer_initial", async () => {
          publishedAtFacetCalls = 0;
          trackingPublishedAt = true;
          const exploreResponse = page.waitForResponse(
            (res) => {
              try {
                const u = new URL(res.url());
                return u.pathname === "/demo/explore" && !u.searchParams.has("cursor");
              } catch {
                return false;
              }
            },
            { timeout: opts.timeoutMs },
          );
          await nav.locator('a[data-section="explorer"]').click();
          await page.locator("main.explorer-board").waitFor({ state: "visible" });
          await page.locator("#explorer-search").waitFor({ state: "visible" });
          await exploreResponse;
          await waitForPageSettled(page, opts.timeoutMs);
          if (discovered.corpusIds.length > 1) {
            const tousBtn = page.locator('.explorer-switch button', { hasText: /^Tous/ }).first();
            const pressed = await tousBtn.getAttribute("aria-pressed");
            if (pressed !== "true") throw new Error(`Expected Tous button aria-pressed="true", got "${pressed}"`);
          }
          const chronoBtn = page.locator("button.explorer-chrono");
          const expanded = await chronoBtn.getAttribute("aria-expanded");
          if (expanded !== "false") throw new Error(`Expected Chronologie aria-expanded="false", got "${expanded}"`);
          const timelineCount = await page.locator("#explorer-timeline").count();
          if (timelineCount !== 0) throw new Error(`Expected Chronologie collapsed, found #explorer-timeline`);
          if (publishedAtFacetCalls > 0) {
            throw new Error(`Expected zero metadata.published_at facet calls on initial load, saw ${publishedAtFacetCalls}`);
          }
          trackingPublishedAt = false;
          await assertCleanLayout("Explorer initial");
          return "Explorer opened on Tous, Chronologie collapsed, 0 published_at facet calls";
        });

        // Step 4: Search in Tout (Images + Textes) -> verify results + desktop preview
        await runStep("explorer_search_all", async () => {
          const searchInput = page.locator("#explorer-search");
          const searchResp = page.waitForResponse(
            (res) => {
              try {
                const u = new URL(res.url());
                return u.pathname === "/demo/explore" && u.searchParams.get("q") === discovered.searchTerm;
              } catch {
                return false;
              }
            },
            { timeout: opts.timeoutMs },
          );
          await searchInput.fill(discovered.searchTerm);
          await searchResp;
          await waitForPageSettled(page, opts.timeoutMs);
          await assertCleanLayout("Explorer search Tout");

          const options = page.locator('[role="listbox"][aria-label="Documents"] [role="option"]');
          const optionCount = await options.count();
          let previewInfo = "no matching rows";
          if (optionCount > 0) {
            if (vp.name === "desktop") {
              await options.first().click();
              const preview = page.locator('aside.explorer-preview');
              await preview.locator("h2, .preview-title, article, a, button").first().waitFor({ state: "visible", timeout: opts.timeoutMs });
              const previewText = (await preview.textContent()) || "";
              if (!previewText.trim() || previewText.includes("Choisissez un document pour le lire ici.")) {
                throw new Error("Desktop preview did not update after clicking a result row");
              }
              previewInfo = `${optionCount} row(s), desktop preview loaded`;
            } else {
              previewInfo = `${optionCount} row(s) rendered on mobile`;
            }
          }
          // Clear search back to unfiltered browse before Images mode check
          const clearResp = page.waitForResponse(
            (res) => {
              try {
                const u = new URL(res.url());
                return u.pathname === "/demo/explore" && !u.searchParams.get("q");
              } catch {
                return false;
              }
            },
            { timeout: opts.timeoutMs },
          ).catch(() => null);
          await searchInput.fill("");
          await clearResp;
          await waitForPageSettled(page, opts.timeoutMs);
          return `q="${discovered.searchTerm}" (${previewInfo})`;
        });

        // Step 5: Images mode on Tous -> photo grid, Lightbox, ArrowRight/Escape, Similaires, Import dialog
        await runStep("explorer_images_mode", async () => {
          const modalityGroup = page.locator('[aria-label="Type de contenu"]');
          const imgResp = page.waitForResponse(
            (res) => {
              try {
                const u = new URL(res.url());
                return u.pathname === "/demo/explore" && u.searchParams.get("modality") === "image";
              } catch {
                return false;
              }
            },
            { timeout: opts.timeoutMs },
          );
          await modalityGroup.getByRole("button", { name: "Images" }).click();
          await imgResp;
          await page.locator('main.explorer-board[data-gallery="true"]').waitFor({ state: "visible" });
          await waitForPageSettled(page, opts.timeoutMs);
          await assertCleanLayout("Explorer Images mode");

          const cards = page.locator(".photo-card");
          const cardCount = await cards.count();
          const notes = [`${cardCount} photo card(s)`];

          if (cardCount > 0) {
            const firstImg = cards.first().locator("img");
            await firstImg.waitFor({ state: "visible" });
            await page.waitForFunction(
              (el) => el instanceof HTMLImageElement && el.complete && el.naturalWidth > 0,
              await firstImg.elementHandle(),
              { timeout: opts.timeoutMs },
            );
            notes.push("thumbnail loaded");

            // Open Lightbox
            await cards.first().locator("button.photo-open").click();
            const lightbox = page.locator("dialog.img-lightbox");
            await lightbox.waitFor({ state: "visible" });
            const stageImg = lightbox.locator(".img-lightbox-stage img");
            await stageImg.waitFor({ state: "visible" });
            await page.waitForFunction(
              (el) => el instanceof HTMLImageElement && el.complete && el.naturalWidth > 0,
              await stageImg.elementHandle(),
              { timeout: opts.timeoutMs },
            );

            if (cardCount > 1) {
              await page.keyboard.press("ArrowRight");
              await page.waitForFunction(
                () => (document.querySelector(".img-lightbox-counter")?.textContent || "").includes("2 /"),
                undefined,
                { timeout: opts.timeoutMs },
              );
              notes.push("ArrowRight navigated");
            }
            await page.keyboard.press("Escape");
            await lightbox.waitFor({ state: "detached", timeout: opts.timeoutMs });
            notes.push("Escape closed Lightbox");

            // Trigger "Similaires" via Lightbox button (accessible on both desktop and mobile)
            await cards.first().locator("button.photo-open").click();
            await lightbox.waitFor({ state: "visible" });
            const similarBtn = lightbox.getByRole("button", { name: "Similaires" });
            if ((await similarBtn.count()) > 0) {
              const simResp = page.waitForResponse(
                (res) => {
                  try {
                    return new URL(res.url()).pathname === "/demo/images/search";
                  } catch {
                    return false;
                  }
                },
                { timeout: opts.timeoutMs },
              );
              await similarBtn.click();
              await simResp;
              await waitForPageSettled(page, opts.timeoutMs);
              await assertCleanLayout("Explorer Similaires");
              const clearVisual = page.getByRole("button", { name: "Effacer la recherche par image" });
              if ((await clearVisual.count()) > 0) {
                await clearVisual.first().click();
                await waitForPageSettled(page, opts.timeoutMs);
              }
              notes.push("Similaires verified");
            } else {
              await page.keyboard.press("Escape");
              await lightbox.waitFor({ state: "detached", timeout: opts.timeoutMs });
            }
          }

          // Test "Importer une image" dialog open/close
          await page.locator("button.explorer-import").click();
          const uploadDialog = page.locator("dialog[open]");
          await uploadDialog.waitFor({ state: "visible" });
          const closeImport = uploadDialog.locator('button[aria-label="Fermer l’import d’image"]');
          if ((await closeImport.count()) > 0) {
            await closeImport.click();
          } else {
            await page.keyboard.press("Escape");
          }
          await uploadDialog.waitFor({ state: "detached", timeout: opts.timeoutMs });
          notes.push("Import dialog open/close ok");
          return notes.join(", ");
        });

        // Step 6: Toggle Chronologie open -> timeline renders
        await runStep("explorer_chronologie", async () => {
          const chronoBtn = page.locator("button.explorer-chrono");
          const facetResp = page.waitForResponse(
            (res) => {
              try {
                const u = new URL(res.url());
                return u.pathname === "/demo/explore/facets" && u.searchParams.get("field") === "metadata.published_at";
              } catch {
                return false;
              }
            },
            { timeout: opts.timeoutMs },
          );
          await chronoBtn.click();
          await facetResp;
          const expanded = await chronoBtn.getAttribute("aria-expanded");
          if (expanded !== "true") throw new Error(`Expected Chronologie aria-expanded="true", got "${expanded}"`);
          await page.locator("#explorer-timeline").waitFor({ state: "visible" });
          await page.locator("#explorer-timeline .timeline, #explorer-timeline [role='region']").first().waitFor({ state: "visible" });
          await assertCleanLayout("Explorer Chronologie");
          return "Chronologie opened and rendered";
        });

        // Step 7: Legacy /?view=images redirect -> lands on Explorer in Images mode
        await runStep("legacy_images_redirect", async () => {
          await page.goto(`${opts.url}/?view=images`, { waitUntil: "domcontentloaded" });
          await page.locator('main.explorer-board[data-gallery="true"]').waitFor({ state: "visible" });
          await waitForPageSettled(page, opts.timeoutMs);
          const currentUrl = new URL(page.url());
          if (currentUrl.searchParams.get("view") !== "explorer" || currentUrl.searchParams.get("modality") !== "image") {
            throw new Error(`Expected URL ?view=explorer&modality=image, got ${currentUrl.search}`);
          }
          const imagesBtn = page.locator('[aria-label="Type de contenu"]').getByRole("button", { name: "Images" });
          if ((await imagesBtn.getAttribute("aria-pressed")) !== "true") {
            throw new Error("Expected Images modality button pressed after /?view=images redirect");
          }
          await assertCleanLayout("Legacy /?view=images");
          return `redirected cleanly to ${currentUrl.search}`;
        });

        // Step 8: Rail tabs sweep (Fil, Explorer, Alertes, Sources, Admin)
        await runStep("rail_tabs_sweep", async () => {
          const tabs = [
            ["feed", "Fil", "main.feed-board"],
            ["explorer", "Explorer", "main.explorer-board"],
            ["alerts", "Alertes", "main.alerts-board, main.board-single:not(.sources-board)"],
            ["sources", "Sources", "main.sources-board"],
            ["admin", "Admin", "main.admin-board"],
          ];
          for (const [section, label, selector] of tabs) {
            const link = nav.locator(`a[data-section="${section}"]`);
            await link.click();
            await page.waitForFunction(
              (sec) => document.querySelector(`nav[aria-label="Sections"] a[data-section="${sec}"]`)?.getAttribute("aria-current") === "page",
              section,
              { timeout: opts.timeoutMs },
            );
            await page.locator(selector).first().waitFor({ state: "visible" });
            await waitForPageSettled(page, opts.timeoutMs);
            await assertCleanLayout(`Tab ${label}`);
          }
          return "Fil, Explorer, Alertes, Sources, Admin rendered cleanly";
        });
      }

      // Step 9: Session-wide console / exception / HTTP status diagnostics
      await runStep("session_diagnostics", async () => {
        const problems = [];
        if (consoleErrors.length) problems.push(`console.error(${consoleErrors.length}): ${consoleErrors.slice(0, 5).join(" | ")}`);
        if (pageErrors.length) problems.push(`pageerror(${pageErrors.length}): ${pageErrors.slice(0, 5).join(" | ")}`);
        if (serverErrors.length) problems.push(`5xx(${serverErrors.length}): ${serverErrors.slice(0, 5).join(" | ")}`);
        if (unexpectedClientErrors.length) {
          problems.push(`unexpected 4xx(${unexpectedClientErrors.length}): ${unexpectedClientErrors.slice(0, 5).join(" | ")}`);
        }
        if (problems.length) throw new Error(problems.join("; "));
        return "0 console errors, 0 page errors, 0 5xx, 0 unexpected 4xx";
      });

      viewportReports.push({
        viewport: vp.name,
        width: vp.width,
        height: vp.height,
        steps,
        diagnostics: {
          console_errors: consoleErrors,
          page_errors: pageErrors,
          server_errors: serverErrors,
          unexpected_client_errors: unexpectedClientErrors,
        },
      });

      await context.close();
    }
  } finally {
    await browser.close();
  }

  return viewportReports;
}

function buildMarkdownReport(report) {
  const lines = [
    "# Quivr Demo Tester Army Report",
    "",
    `- **Target:** \`${report.target_origin}\``,
    `- **Started:** ${report.started_at}`,
    `- **Duration:** ${report.duration_ms} ms`,
    `- **Status:** ${report.summary.passed_all ? "PASS" : "FAIL"} (${report.summary.passed} passed, ${report.summary.failed} failed, ${report.summary.skipped} skipped)`,
    "",
    "## Phase A — Authenticated Endpoint Sweep",
    "",
    "| Check | Method | Path | Status | Latency (ms) | Result | Detail |",
    "| --- | --- | --- | ---: | ---: | --- | --- |",
  ];

  for (const ep of report.endpoints) {
    const state = ep.skipped ? "SKIP" : ep.ok ? "PASS" : "FAIL";
    const safeDetail = String(ep.detail || "").replace(/\|/g, "\\|");
    const safePath = String(ep.path || "").replace(/\|/g, "\\|");
    lines.push(`| ${ep.name} | ${ep.method} | \`${safePath}\` | ${ep.status || "-"} | ${ep.latency_ms} | ${state} | ${safeDetail} |`);
  }

  if (report.ui.length > 0) {
    lines.push("", "## Phase B — Browser UI Sweep (Playwright Chromium)", "");
    for (const vp of report.ui) {
      lines.push(`### ${vp.viewport} (${vp.width}x${vp.height})`, "");
      lines.push("| Step | Duration (ms) | Result | Detail |", "| --- | ---: | --- | --- |");
      for (const step of vp.steps) {
        const state = step.ok ? "PASS" : "FAIL";
        const safeDetail = String(step.detail || "").replace(/\|/g, "\\|");
        const shot = step.screenshot ? ` (screenshot: \`${step.screenshot}\`)` : "";
        lines.push(`| ${step.name} | ${step.duration_ms} | ${state} | ${safeDetail}${shot} |`);
      }
      lines.push("");
    }
  } else {
    lines.push("", "## Phase B — Browser UI Sweep", "", "_Skipped (`--skip-browser`)._", "");
  }

  if (report.failures.length > 0) {
    lines.push("## Failures", "");
    for (const f of report.failures) {
      const shot = f.screenshot ? ` — screenshot: \`${f.screenshot}\`` : "";
      lines.push(`- **${f.phase} / ${f.name}**: ${f.detail}${shot}`);
    }
    lines.push("");
  }

  return lines.join("\n");
}

export async function runDemoTesterArmy(opts) {
  const startedAt = new Date().toISOString();
  const startedMs = performance.now();
  const reportDir = resolve(opts.reportDir);
  const runOpts = { ...opts, reportDir };

  const { results: endpoints, discovered } = await runEndpointPhase(runOpts);
  const ui = runOpts.skipBrowser ? [] : await runBrowserPhase(runOpts, discovered);

  const failures = [];
  let passed = 0;
  let failed = 0;
  let skipped = 0;

  for (const ep of endpoints) {
    if (ep.skipped) skipped++;
    else if (ep.ok) passed++;
    else {
      failed++;
      failures.push({
        phase: "endpoints",
        name: ep.name,
        path: ep.path,
        status: ep.status,
        detail: ep.detail,
      });
    }
  }
  for (const vp of ui) {
    for (const step of vp.steps) {
      if (step.ok) passed++;
      else {
        failed++;
        failures.push({
          phase: `ui:${vp.viewport}`,
          name: step.name,
          detail: step.detail,
          ...(step.screenshot ? { screenshot: step.screenshot } : {}),
        });
      }
    }
  }

  const report = {
    started_at: startedAt,
    duration_ms: Math.round(performance.now() - startedMs),
    target_origin: runOpts.origin,
    search_term: discovered.searchTerm,
    corpora_tested: discovered.corpusIds,
    summary: {
      passed_all: failed === 0,
      passed,
      failed,
      skipped,
      total: passed + failed + skipped,
    },
    endpoints,
    ui,
    failures,
  };

  const markdown = buildMarkdownReport(report);
  await mkdir(reportDir, { recursive: true });
  await writeFile(join(reportDir, "report.json"), JSON.stringify(report, null, 2) + "\n", "utf8");
  await writeFile(join(reportDir, "report.md"), markdown, "utf8");

  return { report, markdown };
}

async function main() {
  let opts;
  try {
    opts = parseArgs(process.argv.slice(2));
  } catch (error) {
    console.error(error instanceof Error ? error.message : String(error));
    console.error("Run with --help for usage.");
    process.exitCode = 2;
    return;
  }
  if (opts.help) {
    process.stdout.write(USAGE);
    process.exitCode = 0;
    return;
  }

  const { report, markdown } = await runDemoTesterArmy(opts);
  if (opts.json) {
    process.stdout.write(JSON.stringify(report, null, 2) + "\n");
  } else {
    process.stdout.write(markdown);
  }
  process.exitCode = report.summary.passed_all ? 0 : 1;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((error) => {
    console.error(error instanceof Error ? error.message : String(error));
    process.exitCode = 1;
  });
}
