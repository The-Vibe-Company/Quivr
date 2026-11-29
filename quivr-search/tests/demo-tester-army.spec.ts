import { expect, test } from "@playwright/test";
import { once } from "node:events";
import { existsSync } from "node:fs";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import {
  ROOT,
  createMixedFakeCore,
  runCli,
  startDemoServer,
} from "./demo-tester-army-fixture.mjs";

interface ArmyFailure {
  phase: string;
  name: string;
  detail: string;
  screenshot?: string;
}

interface ArmyViewport {
  viewport: string;
  width: number;
  height: number;
  steps: { name: string; ok: boolean; detail: string; screenshot?: string }[];
}

interface ArmyReport {
  corpora_tested: string[];
  summary: { passed_all: boolean; passed: number; failed: number; skipped: number };
  ui: ArmyViewport[];
  failures: ArmyFailure[];
}

test.describe("demo-tester-army Playwright end-to-end self-test", () => {
  test("passes full desktop and mobile browser sweep against mixed-corpus demo server", async () => {
    test.setTimeout(60_000);
    expect(existsSync(resolve(ROOT, "dist/index.html"))).toBe(true);

    const secretPassword = "synthetic-e2e-pass-never-leak";
    const core = createMixedFakeCore();
    core.server.listen(0, "127.0.0.1");
    await once(core.server, "listening");
    const addr = core.server.address();
    if (!addr || typeof addr === "string") throw new Error("Expected TCP port");
    const demo = await startDemoServer(addr.port, secretPassword);
    const workDir = await mkdtemp(join(tmpdir(), "demo-tester-army-e2e-pass-"));

    try {
      const reportDir = join(workDir, "pass");
      const res = await runCli(["--report-dir", reportDir, "--timeout-ms", "8000"], {
        DEMO_URL: demo.baseUrl,
        DEMO_PASSWORD: secretPassword,
      });
      expect(res.code, `stdout:\n${res.stdout}\nstderr:\n${res.stderr}`).toBe(0);

      const jsonRaw = await readFile(join(reportDir, "report.json"), "utf8");
      const mdRaw = await readFile(join(reportDir, "report.md"), "utf8");
      const report = JSON.parse(jsonRaw) as ArmyReport;

      expect(report.summary.passed_all).toBe(true);
      expect(report.summary.failed).toBe(0);
      expect(report.corpora_tested).toEqual(["demo", "archive", "photos"]);
      expect(report.ui.map((v) => `${v.viewport}:${v.width}x${v.height}`)).toEqual([
        "desktop:1440x900",
        "mobile:390x844",
      ]);

      for (const vp of report.ui) {
        expect(vp.steps).toHaveLength(9);
        for (const step of vp.steps) {
          expect(step.ok, `${vp.viewport}/${step.name}: ${step.detail}`).toBe(true);
        }
      }

      for (const blob of [res.stdout, res.stderr, jsonRaw, mdRaw]) {
        expect(blob).not.toContain(secretPassword);
        expect(blob).not.toContain("quivr_demo=");
      }
      expect(mdRaw).toContain("# Quivr Demo Tester Army Report");
      expect(mdRaw).toContain("Status:** PASS");
    } finally {
      await demo.close();
      core.server.closeAllConnections();
      core.server.close();
      await rm(workDir, { recursive: true, force: true });
    }
  });

  test("detects injected 500s on both desktop and mobile UI sweeps and saves failure screenshots", async () => {
    test.setTimeout(60_000);
    expect(existsSync(resolve(ROOT, "dist/index.html"))).toBe(true);

    const secretPassword = "synthetic-e2e-fail-never-leak";
    const core = createMixedFakeCore();
    core.state.failConnectors = true;
    core.state.failExploreImages = true;
    core.server.listen(0, "127.0.0.1");
    await once(core.server, "listening");
    const addr = core.server.address();
    if (!addr || typeof addr === "string") throw new Error("Expected TCP port");
    const demo = await startDemoServer(addr.port, secretPassword);
    const workDir = await mkdtemp(join(tmpdir(), "demo-tester-army-e2e-fail-"));

    try {
      const reportDir = join(workDir, "fail");
      const res = await runCli(["--report-dir", reportDir, "--timeout-ms", "5000", "--json"], {
        DEMO_URL: demo.baseUrl,
        DEMO_PASSWORD: secretPassword,
      });
      expect(res.code).not.toBe(0);

      // Piped --json stdout must flush completely before exit.
      const jsonRaw = await readFile(join(reportDir, "report.json"), "utf8");
      const mdRaw = await readFile(join(reportDir, "report.md"), "utf8");
      const piped = JSON.parse(res.stdout) as ArmyReport;
      const report = JSON.parse(jsonRaw) as ArmyReport;
      expect(piped.summary.passed_all).toBe(false);
      expect(report.summary.passed_all).toBe(false);
      expect(report.summary.failed).toBeGreaterThan(0);

      for (const blob of [res.stdout, res.stderr, jsonRaw, mdRaw]) {
        expect(blob).not.toContain(secretPassword);
        expect(blob).not.toContain("quivr_demo=");
      }

      const failedNames = report.failures.map((f) => `${f.phase}:${f.name}`);
      expect(failedNames).toContain("endpoints:connectors_list");
      expect(failedNames).toContain("endpoints:explore_tous_image");
      expect(failedNames).toContain("ui:desktop:explorer_images_mode");
      expect(failedNames).toContain("ui:mobile:explorer_images_mode");

      const desktopImgFail = report.failures.find(
        (f) => f.phase === "ui:desktop" && f.name === "explorer_images_mode",
      );
      const mobileImgFail = report.failures.find(
        (f) => f.phase === "ui:mobile" && f.name === "explorer_images_mode",
      );
      expect(desktopImgFail?.screenshot).toBeTruthy();
      expect(mobileImgFail?.screenshot).toBeTruthy();
      expect(existsSync(desktopImgFail!.screenshot!)).toBe(true);
      expect(existsSync(mobileImgFail!.screenshot!)).toBe(true);
    } finally {
      await demo.close();
      core.server.closeAllConnections();
      core.server.close();
      await rm(workDir, { recursive: true, force: true });
    }
  });
});
