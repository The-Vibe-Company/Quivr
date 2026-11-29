import { test } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { existsSync } from "node:fs";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(HERE, "..");
const SCRIPT = resolve(ROOT, "scripts/demo-tester-army.mjs");
const SERVER = resolve(ROOT, "server.mjs");

// Minimal valid 1x1 PNG (67 bytes) for streaming image content checks.
const TINY_PNG = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a8b0AAAAASUVORK5CYII=",
  "base64",
);

const DAY = 86_400_000;

function readJsonBody(req) {
  return new Promise((resolveBody, reject) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      try {
        resolveBody(chunks.length ? JSON.parse(Buffer.concat(chunks).toString("utf8")) : {});
      } catch (err) {
        reject(err);
      }
    });
    req.on("error", reject);
  });
}

/**
 * In-process mixed-corpus fake core HTTP server:
 * - `demo` (regular text corpus + connectors + alerts + admin docs)
 * - `archive` (large text-only corpus returning 422 modality_filter_unavailable on image search
 *   and 422 filter_too_broad on image source_type metadata listing)
 * - `photos` (multimodal image corpus with streaming thumbnail/preview PNG content and blob search)
 */
function createMixedFakeCore() {
  const now = Date.now();
  const iso = (msAgo) => new Date(now - msAgo).toISOString();
  const state = {
    failConnectors: false,
    failExploreImages: false,
  };

  const corpora = [
    { corpus_id: "demo", name: "Espace démo", effective_retrieval: { fields: [] } },
    { corpus_id: "archive", name: "Archive presse", effective_retrieval: { fields: [] } },
    { corpus_id: "photos", name: "Photothèque exemple", effective_retrieval: { fields: [] } },
  ];

  // Build 28 text records in `demo` (so Tous browse exceeds PAGE=25 and triggers next_cursor pagination),
  // 2 text records in `archive`, and 3 multimodal image records in `photos`.
  const records = [];
  for (let i = 0; i < 28; i++) {
    records.push({
      record_id: `rec_demo_${String(i).padStart(2, "0")}`,
      version_id: `ver_demo_${String(i).padStart(2, "0")}`,
      corpus_id: "demo",
      namespace: i % 2 === 0 ? "Gazette de Valmont" : "Revue technique",
      accepted_at: iso((i + 1) * 3_600_000),
      title: `Orages sur la vallée de Valmont — bulletin ${i + 1}`,
      text: `Bulletin météorologique détaillé numéro ${i + 1} pour la vallée de Valmont et les communes voisines.`,
      source_type: "rss",
      language: "fr",
      subjects: ["meteo"],
      country: ["FR"],
      media: null,
    });
  }
  records.push(
    {
      record_id: "rec_arch_01",
      version_id: "ver_arch_01",
      corpus_id: "archive",
      namespace: "Dépêches exemple",
      accepted_at: iso(2 * DAY),
      title: "Orages d'automne : bilan des récoltes en plaine",
      text: "Analyse complète des précipitations sur la vallée de Valmont durant l'automne.",
      source_type: "news_item",
      language: "fr",
      subjects: ["agriculture"],
      country: ["FR"],
      media: null,
    },
    {
      record_id: "rec_arch_02",
      version_id: "ver_arch_02",
      corpus_id: "archive",
      namespace: "Dépêches exemple",
      accepted_at: iso(3 * DAY),
      title: "Tramway : nouvelle ligne inaugurée à Port-Lumière",
      text: "La ligne nord du tramway entre en service cette semaine.",
      source_type: "news_item",
      language: "fr",
      subjects: ["transport"],
      country: ["FR"],
      media: null,
    },
  );

  const photos = [
    {
      record_id: "rec_img_01",
      version_id: "ver_img_01",
      blob_id: "blob_img_01",
      accepted_at: iso(1_800_000),
      title: "Orages au lever du jour sur le port",
      caption: "Nuages sombres au-dessus du port de Valmont",
    },
    {
      record_id: "rec_img_02",
      version_id: "ver_img_02",
      blob_id: "blob_img_02",
      accepted_at: iso(5_400_000),
      title: "Tramway traversant le pont suspendu",
      caption: "Rame matinale sur le pont de Port-Lumière",
    },
    {
      record_id: "rec_img_03",
      version_id: "ver_img_03",
      blob_id: "blob_img_03",
      accepted_at: iso(9_000_000),
      title: "Marché couvert après les travaux",
      caption: "Façade rénovée du marché central",
    },
  ];
  for (const p of photos) {
    records.push({
      record_id: p.record_id,
      version_id: p.version_id,
      corpus_id: "photos",
      namespace: "Photothèque exemple",
      accepted_at: p.accepted_at,
      title: p.title,
      text: p.caption,
      source_type: "image",
      language: "fr",
      subjects: ["photographie"],
      country: ["FR"],
      media: {
        part_key: "image",
        blob_id: p.blob_id,
        media_type: "image/png",
        width: 800,
        height: 600,
      },
    });
  }

  records.sort((a, b) => b.accepted_at.localeCompare(a.accepted_at) || b.record_id.localeCompare(a.record_id));
  const byId = new Map(records.map((r) => [r.record_id, r]));

  const toRecord = (r) => ({
    record_id: r.record_id,
    source: { corpus_id: r.corpus_id, namespace: r.namespace, source_record_id: r.record_id },
    withdrawn: false,
    current_version_id: r.version_id,
  });

  const toVersion = (r) => ({
    record_id: r.record_id,
    version_id: r.version_id,
    accepted_at: r.accepted_at,
    manifest: {
      parts: r.media
        ? [
            { key: "title", role: "title", content: { kind: "text", text: r.title } },
            { key: "caption", role: "caption", content: { kind: "text", text: r.text } },
            {
              key: r.media.part_key,
              role: "body",
              content: {
                kind: "blob",
                blob_id: r.media.blob_id,
                media_type: r.media.media_type,
                width: r.media.width,
                height: r.media.height,
              },
            },
          ]
        : [
            { key: "title", role: "title", content: { kind: "text", text: r.title } },
            { key: "body", role: "body", content: { kind: "text", text: r.text } },
          ],
    },
    extensions: {
      "quivr.metadata": {
        data: {
          language: r.language,
          published_at: r.accepted_at,
          source_type: r.source_type,
          source: r.namespace,
          subjects: r.subjects,
          country: r.country,
        },
      },
      ...(r.media
        ? {
            "image-metadata.image": {
              data: {
                headline: r.title,
                caption: r.text,
                credit: r.namespace,
                captured_at: r.accepted_at,
                width: r.media.width,
                height: r.media.height,
                camera: "ExampleCam M5",
              },
            },
          }
        : {}),
    },
  });

  const connectors = [
    {
      connector_id: "con_city",
      corpus_id: "demo",
      source_namespace: "Gazette de Valmont",
      kind: "rss",
      config: { url: "https://city.example.org/rss" },
      schedule: { interval_seconds: 900 },
      health_policy: { silent_after_seconds: 86400, credential_warning_seconds: 604800 },
      enabled: true,
      created_at: iso(5 * DAY),
      health: { state: "active", evaluated_at: iso(60_000), last_success_at: iso(60_000), last_item_at: iso(3_600_000) },
    },
  ];

  const json = (res, status, data) => {
    res.writeHead(status, { "Content-Type": "application/json" });
    res.end(JSON.stringify(data));
  };

  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, "http://core");
    const path = url.pathname;

    if (path === "/v0/changes/stream") {
      res.writeHead(200, { "Content-Type": "text/event-stream" });
      res.write(": open\n\n");
      const keep = setInterval(() => res.write(": keepalive\n\n"), 10_000);
      keep.unref();
      req.on("close", () => clearInterval(keep));
      return;
    }

    if (path === "/v0/corpora" && req.method === "POST") {
      return json(res, 201, corpora[0]);
    }
    if (path === "/v0/corpora" && req.method === "GET") {
      return json(res, 200, { items: corpora });
    }
    const corpusMatch = path.match(/^\/v0\/corpora\/([\w-]+)$/);
    if (corpusMatch && req.method === "GET") {
      const found = corpora.find((c) => c.corpus_id === corpusMatch[1]);
      return found ? json(res, 200, found) : json(res, 404, { code: "not_found" });
    }

    if (path === "/v0/changes") {
      return json(res, 200, { items: [], next_cursor: "c1", has_more: false });
    }

    if (path === "/v0/records/count") {
      const cid = url.searchParams.get("corpus_id");
      const after = url.searchParams.get("accepted_after");
      const before = url.searchParams.get("accepted_before");
      const matched = records.filter((r) => {
        if (cid && r.corpus_id !== cid) return false;
        const t = Date.parse(r.accepted_at);
        if (after && t < Date.parse(after)) return false;
        if (before && t >= Date.parse(before)) return false;
        return true;
      });
      return json(res, 200, { count: matched.length });
    }

    if (path === "/v0/records" && req.method === "GET") {
      const rawIds = url.searchParams.get("corpus_ids") || url.searchParams.get("corpus_id") || "";
      const cids = rawIds ? rawIds.split(",").filter(Boolean) : corpora.map((c) => c.corpus_id);
      const rawMeta = url.searchParams.get("metadata_filter") || url.searchParams.get("metadata");
      let predicates = [];
      if (rawMeta) {
        try {
          predicates = JSON.parse(rawMeta);
        } catch {
          predicates = [];
        }
      }
      const wantsImage = predicates.some(
        (p) => p.field === "metadata.source_type" && Array.isArray(p.any_of) && p.any_of.includes("image"),
      );
      if (wantsImage && state.failExploreImages) {
        return json(res, 500, { code: "internal_error", message: "Injected image listing failure" });
      }
      // Mixed-corpus realism: large text-only `archive` rejects broad source_type listing with 422 filter_too_broad.
      if (wantsImage && cids.includes("archive")) {
        return json(res, 422, { code: "filter_too_broad", message: "Filter too broad on large text-only corpus" });
      }

      const after = url.searchParams.get("accepted_after");
      const before = url.searchParams.get("accepted_before");
      const filtered = records.filter((r) => {
        if (!cids.includes(r.corpus_id)) return false;
        const t = Date.parse(r.accepted_at);
        if (after && t < Date.parse(after)) return false;
        if (before && t >= Date.parse(before)) return false;
        for (const p of predicates) {
          if (p.field === "metadata.source_type" && Array.isArray(p.any_of)) {
            if (!p.any_of.includes(r.source_type)) return false;
          } else if (p.field === "metadata.language" && Array.isArray(p.any_of)) {
            if (!p.any_of.includes(r.language)) return false;
          }
        }
        return true;
      });
      const limit = Number(url.searchParams.get("limit") || 100);
      const offset = Number(url.searchParams.get("page_cursor") || 0);
      const slice = filtered.slice(offset, offset + limit);
      const next = offset + limit < filtered.length ? String(offset + limit) : undefined;
      return json(res, 200, {
        items: slice.map(toRecord),
        ...(next ? { next_page_cursor: next } : {}),
      });
    }

    const contentMatch = path.match(/^\/v0\/records\/([\w-]+)\/versions\/([\w-]+)\/parts\/([\w-]+)\/content$/);
    if (contentMatch && req.method === "GET") {
      const r = byId.get(contentMatch[1]);
      if (!r || !r.media || r.version_id !== contentMatch[2] || r.media.part_key !== contentMatch[3]) {
        return json(res, 404, { code: "not_found" });
      }
      res.writeHead(200, {
        "Content-Type": "image/png",
        "Content-Length": String(TINY_PNG.length),
      });
      res.end(TINY_PNG);
      return;
    }

    const recMatch = path.match(/^\/v0\/records\/([\w-]+)(?:\/versions\/([\w-]+))?$/);
    if (recMatch && req.method === "GET") {
      const r = byId.get(recMatch[1]);
      if (!r || (recMatch[2] && r.version_id !== recMatch[2])) {
        return json(res, 404, { code: "not_found" });
      }
      return json(res, 200, recMatch[2] ? toVersion(r) : toRecord(r));
    }

    if (path === "/v0/facets" && req.method === "POST") {
      const body = await readJsonBody(req);
      const cids = Array.isArray(body.corpus_ids) ? body.corpus_ids : corpora.map((c) => c.corpus_id);
      const scoped = records.filter((r) => cids.includes(r.corpus_id));
      const fields = (body.fields || []).map((f) => {
        if (f.field === "metadata.published_at") {
          const buckets = new Map();
          for (const r of scoped) {
            const d = r.accepted_at.slice(0, 10);
            buckets.set(d, (buckets.get(d) || 0) + 1);
          }
          return {
            field: f.field,
            type: "datetime",
            interval: "day",
            values: [...buckets.entries()]
              .sort(([a], [b]) => a.localeCompare(b))
              .map(([value, count]) => ({ value, count })),
          };
        }
        const counts = new Map();
        for (const r of scoped) {
          const vals =
            f.field === "metadata.language"
              ? [r.language]
              : f.field === "metadata.subjects"
                ? r.subjects
                : f.field === "metadata.country"
                  ? r.country
                  : [r.source_type];
          for (const v of vals) counts.set(v, (counts.get(v) || 0) + 1);
        }
        return {
          field: f.field,
          type: "string",
          values: [...counts.entries()].map(([value, count]) => ({ value, count })),
        };
      });
      return json(res, 200, { total: scoped.length, fields });
    }

    if (path === "/v0/search/profiles" && req.method === "GET") {
      return json(res, 200, { items: [] });
    }

    if (path === "/v0/search" && req.method === "POST") {
      const body = await readJsonBody(req);
      const cids = Array.isArray(body.corpus_ids) ? body.corpus_ids : [];
      const modalities = body.filter?.modalities || [];
      const wantsImageModality = modalities.includes("image") || Boolean(body.query_blob_id);

      if (wantsImageModality && state.failExploreImages) {
        return json(res, 500, { code: "internal_error", message: "Injected image search failure" });
      }
      // Mixed-corpus realism: text-only `archive` rejects modality/image-blob search with 422 modality_filter_unavailable.
      if (wantsImageModality && cids.includes("archive")) {
        return json(res, 422, {
          code: "modality_filter_unavailable",
          message: "Modality filter unavailable on text-only corpus",
        });
      }

      const q = String(body.query || "").toLowerCase();
      const metaPreds = body.filter?.metadata || [];
      const matched = records.filter((r) => {
        if (!cids.includes(r.corpus_id)) return false;
        if (wantsImageModality && !r.media) return false;
        for (const p of metaPreds) {
          if (p.field === "metadata.source_type" && Array.isArray(p.any_of)) {
            if (!p.any_of.includes(r.source_type)) return false;
          }
        }
        if (q) {
          return (
            r.title.toLowerCase().includes(q) ||
            r.text.toLowerCase().includes(q) ||
            r.namespace.toLowerCase().includes(q)
          );
        }
        return true;
      });
      const limit = Math.min(Number(body.limit || 25), matched.length);
      const items = matched.slice(0, limit).map((r, idx) => ({
        record_id: r.record_id,
        version_id: r.version_id,
        corpus_id: r.corpus_id,
        rank: idx + 1,
        score: Number((0.95 - idx * 0.03).toFixed(2)),
        modality: r.media ? "image" : "text",
        ...(r.media && body.include_media ? { media: r.media } : {}),
        excerpt: { text: r.text },
      }));
      return json(res, 200, { items, retrieval_profile: { mode: body.mode || "hybrid" } });
    }

    if (path === "/v0/connectors" && req.method === "GET") {
      if (state.failConnectors) {
        return json(res, 500, { code: "internal_error", message: "Injected connectors failure" });
      }
      return json(res, 200, { items: connectors });
    }
    if (path === "/v0/connector-kinds" && req.method === "GET") {
      return json(res, 200, {
        credential_deposits: "available",
        min_interval_seconds: 60,
        items: [
          {
            kind: "rss",
            title: "Flux RSS ou Atom",
            config_schema: { type: "object", properties: { url: { type: "string" } } },
            credential: "none",
            default_interval_seconds: 900,
          },
        ],
      });
    }
    if (path === "/v0/subscriptions" && req.method === "GET") {
      return json(res, 200, { items: [] });
    }
    if (path === "/v0/matches" && req.method === "GET") {
      return json(res, 200, { items: [] });
    }
    if (path === "/v0/admin/documents" && req.method === "GET") {
      return json(res, 200, {
        items: records.slice(0, 5).map((r) => ({
          record_id: r.record_id,
          version_id: r.version_id,
          corpus_id: r.corpus_id,
          namespace: r.namespace,
          state: "retrieval_ready",
          is_current: true,
          steps: {
            accepted_at: r.accepted_at,
            materialized_at: r.accepted_at,
            segmented_at: r.accepted_at,
            retrieval_ready_at: r.accepted_at,
          },
        })),
      });
    }
    if (path === "/v0/admin/active-plugins" && req.method === "GET") {
      return json(res, 200, {
        plan_activated_at: iso(DAY),
        items: [{ plugin_id: "core.retrieve", version: "1.0.0", roles: ["retrieve"] }],
      });
    }
    if (path.startsWith("/v0/admin/stats/") && req.method === "GET") {
      const win = url.searchParams.get("window") || "1h";
      const resolution = win === "7d" ? 7200 : win === "24h" ? 900 : 60;
      const span = win === "7d" ? 7 * DAY : win === "24h" ? DAY : 3_600_000;
      return json(res, 200, {
        window: win,
        resolution_seconds: resolution,
        from: iso(span),
        to: iso(0),
        items: [],
      });
    }

    return json(res, 404, { code: "not_found", message: path });
  });

  return { server, state };
}

async function startDemoServer(t, corePort, password) {
  const child = spawn(process.execPath, [SERVER], {
    cwd: ROOT,
    env: {
      ...process.env,
      HOST: "127.0.0.1",
      PORT: "0",
      QUIVR_API_URL: `http://127.0.0.1:${corePort}`,
      QUIVR_API_KEY: "test-core-key",
      QUIVR_DEMO_CORPORA: "archive,photos",
      DEMO_PASSWORD: password,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });

  let stderr = "";
  child.stderr.on("data", (chunk) => {
    stderr += chunk.toString();
  });

  const baseUrl = await new Promise((resolveUrl, reject) => {
    let stdout = "";
    const timer = setTimeout(() => reject(new Error(`Demo server failed to start.\nstdout: ${stdout}\nstderr: ${stderr}`)), 10_000);
    child.stdout.on("data", (chunk) => {
      stdout += chunk.toString();
      const match = stdout.match(/listening on ([^:\s]+):(\d+)/);
      if (match) {
        clearTimeout(timer);
        resolveUrl(`http://${match[1]}:${match[2]}`);
      }
    });
    child.once("exit", (code) => {
      clearTimeout(timer);
      reject(new Error(`Demo server exited early (${code}).\nstderr: ${stderr}`));
    });
  });

  t.after(async () => {
    child.kill("SIGTERM");
    await Promise.race([once(child, "exit"), new Promise((r) => setTimeout(r, 3000))]);
    if (child.exitCode === null) child.kill("SIGKILL");
  });

  return baseUrl;
}

function runCli(args, env = {}) {
  return new Promise((resolveRun) => {
    const child = spawn(process.execPath, [SCRIPT, ...args], {
      cwd: ROOT,
      env: { ...process.env, ...env },
      stdio: ["ignore", "pipe", "pipe"],
    });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (c) => {
      stdout += c.toString();
    });
    child.stderr.on("data", (c) => {
      stderr += c.toString();
    });
    child.once("exit", (code) => resolveRun({ code, stdout, stderr }));
  });
}

test("demo-tester-army --help prints clean usage and exits 0", async () => {
  const res = await runCli(["--help"]);
  assert.equal(res.code, 0, res.stderr);
  assert.match(res.stdout, /DEMO_URL/);
  assert.match(res.stdout, /DEMO_PASSWORD/);
  assert.match(res.stdout, /--skip-browser/);
  assert.match(res.stdout, /--report-dir/);
});

test("demo-tester-army passes full endpoint + desktop/mobile Playwright sweep on mixed corpora and detects injected failures", async (t) => {
  assert.equal(
    existsSync(resolve(ROOT, "dist/index.html")),
    true,
    "dist/index.html missing — run `npm run build` before running demo-tester-army.test.mjs",
  );

  const secretPassword = "synthetic-local-pass-never-leak";
  const core = createMixedFakeCore();
  core.server.listen(0, "127.0.0.1");
  await once(core.server, "listening");
  t.after(() => {
    core.server.closeAllConnections();
    core.server.close();
  });

  const demoUrl = await startDemoServer(t, core.server.address().port, secretPassword);
  const workDir = await mkdtemp(join(tmpdir(), "demo-tester-army-"));
  t.after(() => rm(workDir, { recursive: true, force: true }));

  // 1. Pass path: full Phase A + Phase B (Desktop 1440x900 + Mobile 390x844)
  const passDir = join(workDir, "pass");
  const passRun = await runCli(["--report-dir", passDir, "--timeout-ms", "5000"], {
    DEMO_URL: demoUrl,
    DEMO_PASSWORD: secretPassword,
  });
  assert.equal(passRun.code, 0, `Expected pass exit 0, got ${passRun.code}\nstdout:\n${passRun.stdout}\nstderr:\n${passRun.stderr}`);

  const passJsonRaw = await readFile(join(passDir, "report.json"), "utf8");
  const passMdRaw = await readFile(join(passDir, "report.md"), "utf8");
  const passReport = JSON.parse(passJsonRaw);

  assert.equal(passReport.summary.passed_all, true);
  assert.equal(passReport.summary.failed, 0);
  assert.deepEqual(passReport.corpora_tested, ["demo", "archive", "photos"]);

  // Verify key Phase A checks ran and passed (including pagination, mixed-corpus image browse, image streaming, blob search)
  const epByName = new Map(passReport.endpoints.map((e) => [e.name, e]));
  for (const required of [
    "healthz",
    "demo_login",
    "demo_session",
    "demo_corpora",
    "explore_tous_all",
    "explore_tous_pagination",
    "explore_tous_image",
    "explore_tous_text",
    "explore_search_tous_all",
    "explore_search_tous_image",
    "explore_search_tous_text",
    "explore_facets_metadata-published-at",
    "explore_facets_metadata-language",
    "explore_facets_text_modality",
    "explore_record_text",
    "explore_record_image",
    "explore_image_content_thumbnail",
    "explore_image_content_preview",
    "images_feed_tous",
    "images_search_text_tous",
    "images_search_blob_tous",
    "demo_feed",
    "demo_feed_days",
    "demo_feed_page",
    "search_hybrid",
    "search_lexical",
    "demo_alerts",
    "connectors_list",
    "demo_admin",
  ]) {
    const check = epByName.get(required);
    assert.ok(check, `Expected endpoint check "${required}" to be present`);
    assert.equal(check.ok, true, `Endpoint check "${required}" failed: ${check.detail}`);
    assert.equal(check.skipped, undefined, `Endpoint check "${required}" should not be skipped`);
  }

  // Verify Phase B ran BOTH desktop and mobile viewports with all steps passing
  assert.deepEqual(
    passReport.ui.map((v) => `${v.viewport}:${v.width}x${v.height}`),
    ["desktop:1440x900", "mobile:390x844"],
  );
  for (const vp of passReport.ui) {
    assert.equal(vp.steps.length, 9, `Expected 9 UI steps on ${vp.viewport}`);
    for (const step of vp.steps) {
      assert.equal(step.ok, true, `UI step ${vp.viewport}/${step.name} failed: ${step.detail}`);
    }
  }

  // Secret hygiene: password & cookie must never appear in stdout, stderr, report.json, or report.md
  for (const blob of [passRun.stdout, passRun.stderr, passJsonRaw, passMdRaw]) {
    assert.equal(blob.includes(secretPassword), false, "Secret password leaked in output/report");
    assert.equal(blob.includes("quivr_demo="), false, "Session cookie leaked in output/report");
  }
  assert.match(passMdRaw, /# Quivr Demo Tester Army Report/);
  assert.match(passMdRaw, /Status:\*\* PASS/);

  // 2. Fail-detection path: inject 500 on connectors + image explore, assert non-zero exit & named failures
  core.state.failConnectors = true;
  core.state.failExploreImages = true;

  const failDir = join(workDir, "fail");
  const failRun = await runCli(["--report-dir", failDir, "--timeout-ms", "5000", "--json"], {
    DEMO_URL: demoUrl,
    DEMO_PASSWORD: secretPassword,
  });
  assert.notEqual(failRun.code, 0, "Expected non-zero exit code when endpoints/UI fail");

  const failReport = JSON.parse(await readFile(join(failDir, "report.json"), "utf8"));
  assert.equal(failReport.summary.passed_all, false);
  assert.ok(failReport.summary.failed > 0);

  const failedNames = failReport.failures.map((f) => `${f.phase}:${f.name}`);
  assert.ok(
    failedNames.includes("endpoints:connectors_list"),
    `Expected endpoints:connectors_list in failures, got ${JSON.stringify(failedNames)}`,
  );
  assert.ok(
    failedNames.includes("endpoints:explore_tous_image"),
    `Expected endpoints:explore_tous_image in failures, got ${JSON.stringify(failedNames)}`,
  );
  assert.ok(
    failedNames.some((n) => n === "ui:desktop:explorer_images_mode" || n === "ui:desktop:session_diagnostics"),
    `Expected browser UI failure in failures, got ${JSON.stringify(failedNames)}`,
  );

  // Verify failure screenshots were captured for failed browser steps
  const uiFailureWithShot = failReport.failures.find((f) => f.phase.startsWith("ui:") && f.screenshot);
  assert.ok(uiFailureWithShot, "Expected at least one failed UI check to save a failure screenshot");
  assert.equal(existsSync(uiFailureWithShot.screenshot), true, `Screenshot missing at ${uiFailureWithShot.screenshot}`);
});
