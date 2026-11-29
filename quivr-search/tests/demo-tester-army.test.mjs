import { test } from "node:test";
import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { parseArgs } from "../scripts/demo-tester-army.mjs";
import { createMixedFakeCore, runCli, startDemoServer } from "./demo-tester-army-fixture.mjs";

test("demo-tester-army --help prints clean usage and exits 0", async () => {
  const res = await runCli(["--help"]);
  assert.equal(res.code, 0, res.stderr);
  assert.match(res.stdout, /DEMO_URL/);
  assert.match(res.stdout, /DEMO_PASSWORD/);
  assert.match(res.stdout, /--skip-browser/);
  assert.match(res.stdout, /--report-dir/);
});

test("demo-tester-army rejects remote http:// targets immediately and allows https:// and loopback http://", async () => {
  // CLI process rejects http://example.com immediately without making any network call.
  const rejected = await runCli(["--url", "http://example.com", "--skip-browser"], {
    DEMO_PASSWORD: "never-sent-in-cleartext",
  });
  assert.equal(rejected.code, 2, `Expected exit code 2 for remote http://, got ${rejected.code}`);
  assert.match(rejected.stderr, /Refusing non-HTTPS target URL/i);
  assert.equal(rejected.stderr.includes("never-sent-in-cleartext"), false);

  // parseArgs accepts https:// for remote targets and http:// only for loopback hosts.
  assert.equal(parseArgs(["--url", "https://demo.example.com/"], {}).url, "https://demo.example.com");
  for (const loopback of ["http://localhost:5183", "http://127.0.0.1:5183", "http://[::1]:5183"]) {
    assert.equal(parseArgs(["--url", loopback], {}).url, loopback);
  }
  assert.throws(() => parseArgs(["--url", "http://demo.example.com"], {}), /Refusing non-HTTPS/i);
  assert.throws(() => parseArgs(["--url", "http://192.168.1.10:5183"], {}), /Refusing non-HTTPS/i);
});

test("demo-tester-army Phase A (--skip-browser) passes on mixed corpora, redacts secrets, and detects injected 500s", async (t) => {
  const secretPassword = "synthetic-local-pass-never-leak";
  const core = createMixedFakeCore();
  core.server.listen(0, "127.0.0.1");
  await once(core.server, "listening");
  t.after(() => {
    core.server.closeAllConnections();
    core.server.close();
  });

  const demo = await startDemoServer(core.server.address().port, secretPassword);
  t.after(() => demo.close());

  const workDir = await mkdtemp(join(tmpdir(), "demo-tester-army-unit-"));
  t.after(() => rm(workDir, { recursive: true, force: true }));

  // 1. Pass path: full Phase A HTTP sweep against mixed corpora (zero Chromium, zero dist/ dependency)
  const passDir = join(workDir, "pass");
  const passRun = await runCli(["--skip-browser", "--report-dir", passDir, "--timeout-ms", "5000"], {
    DEMO_URL: demo.baseUrl,
    DEMO_PASSWORD: secretPassword,
  });
  assert.equal(
    passRun.code,
    0,
    `Expected pass exit 0, got ${passRun.code}\nstdout:\n${passRun.stdout}\nstderr:\n${passRun.stderr}`,
  );

  const passJsonRaw = await readFile(join(passDir, "report.json"), "utf8");
  const passMdRaw = await readFile(join(passDir, "report.md"), "utf8");
  const passReport = JSON.parse(passJsonRaw);

  assert.equal(passReport.summary.passed_all, true);
  assert.equal(passReport.summary.failed, 0);
  assert.deepEqual(passReport.corpora_tested, ["demo", "archive", "photos"]);
  assert.deepEqual(passReport.ui, []);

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
    "demo_feed_topics",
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

  for (const blob of [passRun.stdout, passRun.stderr, passJsonRaw, passMdRaw]) {
    assert.equal(blob.includes(secretPassword), false, "Secret password leaked in output/report");
    assert.equal(blob.includes("quivr_demo="), false, "Session cookie leaked in output/report");
  }
  assert.match(passMdRaw, /# Quivr Demo Tester Army Report/);
  assert.match(passMdRaw, /Status:\*\* PASS/);

  // 2. Fail-detection path: inject 500s on connectors + image explore, verify non-zero exit & named failures
  core.state.failConnectors = true;
  core.state.failExploreImages = true;

  const failDir = join(workDir, "fail");
  const failRun = await runCli(["--skip-browser", "--report-dir", failDir, "--timeout-ms", "5000", "--json"], {
    DEMO_URL: demo.baseUrl,
    DEMO_PASSWORD: secretPassword,
  });
  assert.notEqual(failRun.code, 0, "Expected non-zero exit code when endpoints fail");

  // Verify piped --json stdout flushed completely and parses cleanly.
  const pipedJson = JSON.parse(failRun.stdout);
  const failReport = JSON.parse(await readFile(join(failDir, "report.json"), "utf8"));
  assert.equal(pipedJson.summary.passed_all, false);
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
});
