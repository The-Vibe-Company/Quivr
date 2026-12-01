#!/usr/bin/env node
/**
 * render_scene.mjs — render an .excalidraw file to PNG locally, with headless Chromium and the official
 * Excalidraw export (exportToSvg from @excalidraw/excalidraw, pinned version, loaded from tools/diagrams/node_modules).
 * Library and fonts are served to Chromium from disk. External requests are blocked.
 *
 *   node render_scene.mjs --in diagram.excalidraw --out diagram.png [--scale 2] [--dark]
 *   node render_scene.mjs --in diagram.excalidraw --out zoom.png --crop 400,120,600,300 --scale 2
 *
 * Options
 *   --in <file>        scene to render (required)
 *   --out <file.png>   output PNG (default: <in>.png)
 *   --scale <n>        pixel density, 1 = 100 % (default 1; use 2 for zoomed checks)
 *   --dark             dark-mode export (Excalidraw's own inversion filter)
 *   --crop x,y,w,h     render only this region, in SCENE coordinates (the x/y you see in the generator)
 *   --padding <px>     margin around the scene (default 20)
 *   --remeasure        re-measure text widths with the real fonts before rendering (what a fresh paste into
 *                      Excalidraw would do); by default the widths stored in the file are kept, like opening it
 *   --text-report      list texts whose real width differs from the width stored in the file by > 4 px
 *   --timeout <s>      overall timeout (default 90)
 *
 * One-time setup from the repository root:
 *   npm ci --prefix tools/diagrams
 *   npm exec --prefix tools/diagrams -- playwright install chromium
 *
 * Exit codes: 0 rendered, 1 render failed, 2 bad arguments, 3 Playwright or Chromium missing.
 */
import { createRequire } from "node:module";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const EXCALIDRAW_VERSION = "0.18.1";
const TOOLS = new URL("../../../../tools/diagrams/", import.meta.url);
const require = createRequire(new URL("package.json", TOOLS));
const ORIGIN = "https://render.local/";

function usage(msg) {
  if (msg) console.error("error:", msg);
  console.error("usage: node render_scene.mjs --in scene.excalidraw [--out scene.png] [--scale 2] [--dark] " +
    "[--crop x,y,w,h] [--padding 20] [--remeasure] [--text-report]");
  process.exit(2);
}

function parseArgs(argv) {
  const o = { scale: 1, dark: false, padding: 20, remeasure: false, textReport: false, timeout: 90 };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    const next = () => { if (i + 1 >= argv.length) usage(`${a} needs a value`); return argv[++i]; };
    if (a === "--in") o.in = next();
    else if (a === "--out") o.out = next();
    else if (a === "--scale") o.scale = parseFloat(next());
    else if (a === "--dark") o.dark = true;
    else if (a === "--padding") o.padding = parseFloat(next());
    else if (a === "--remeasure") o.remeasure = true;
    else if (a === "--text-report") o.textReport = true;
    else if (a === "--timeout") o.timeout = parseFloat(next());
    else if (a === "--crop") {
      const v = next().split(",").map(Number);
      if (v.length !== 4 || v.some(Number.isNaN) || v[2] <= 0 || v[3] <= 0) usage("--crop expects x,y,w,h");
      o.crop = v;
    } else if (a === "-h" || a === "--help") usage();
    else if (!o.in && !a.startsWith("-")) o.in = a;
    else usage(`unknown argument ${a}`);
  }
  if (!o.in) usage("--in is required");
  if (!(o.scale > 0 && o.scale <= 8)) usage("--scale must be in (0, 8]");
  if (!Number.isFinite(o.padding) || o.padding < 0) usage("--padding must be a non-negative number");
  if (!Number.isFinite(o.timeout) || o.timeout <= 0) usage("--timeout must be a positive number of seconds");
  o.out = o.out || o.in.replace(/\.excalidraw(\.json)?$/, "") + ".png";
  return o;
}

async function loadAssets() {
  const entry = require.resolve("@excalidraw/excalidraw");
  const { build } = require("esbuild");
  const { outputFiles } = await build({
    stdin: {
      contents: 'export { exportToSvg, FONT_FAMILY, getCommonBounds, restoreElements } from "@excalidraw/excalidraw";',
      resolveDir: fileURLToPath(TOOLS),
    },
    bundle: true,
    write: false,
    platform: "browser",
    format: "esm",
    define: { "process.env.NODE_ENV": '"production"' },
  });
  return { bundle: outputFiles[0].text, fontDir: path.join(path.dirname(entry), "fonts") };
}

// Runs inside the page.
async function renderInPage({ scene, opts }) {
  window.EXCALIDRAW_ASSET_PATH = location.origin + "/";
  const lib = await import("/excalidraw.js");
  const files = scene.files || {};
  const appState = {
    ...(scene.appState || {}),
    exportBackground: true,
    exportWithDarkMode: !!opts.dark,
    viewBackgroundColor: (scene.appState && scene.appState.viewBackgroundColor) || "#ffffff",
  };
  const live = (scene.elements || []).filter((e) => !e.isDeleted);
  let elements = lib.restoreElements(live, null);

  const host = document.getElementById("host");
  const exportSvg = async (els) => lib.exportToSvg({ elements: els, appState, files, exportPadding: opts.padding });

  // first pass: the export inlines the @font-face rules it needs; load them before anything is measured or drawn
  let svg = await exportSvg(elements);
  host.replaceChildren(svg);
  const familyName = (id) => Object.keys(lib.FONT_FAMILY).find((key) => lib.FONT_FAMILY[key] === id);
  const textByFamily = new Map();
  for (const element of elements) {
    if (element.type !== "text") continue;
    const family = familyName(element.fontFamily);
    if (!family) throw new Error(`Unknown Excalidraw font ID ${element.fontFamily}`);
    textByFamily.set(family, (textByFamily.get(family) || "") + element.text);
  }
  for (const [family, sample] of textByFamily) {
    const faces = await document.fonts.load(`20px "${family}"`, sample);
    if (!faces.length || faces.some((face) => face.status !== "loaded")) {
      throw new Error(`Excalidraw font did not load: ${family}`);
    }
  }

  const canvas = document.createElement("canvas").getContext("2d");
  const measure = (e) => {
    canvas.font = `${e.fontSize}px "${familyName(e.fontFamily)}"`;
    return Math.max(...String(e.text).split("\n").map((l) => canvas.measureText(l).width));
  };
  const report = [];
  for (const e of elements) {
    if (e.type !== "text" || e.containerId) continue;
    const real = measure(e);
    if (Math.abs(real - e.width) > 4) {
      report.push({ id: e.id, text: String(e.text).split("\n")[0].slice(0, 40), fileWidth: Math.round(e.width),
        realWidth: Math.round(real), x: Math.round(e.x), y: Math.round(e.y) });
    }
  }
  if (opts.remeasure) {
    elements = lib.restoreElements(live, null, { refreshDimensions: true });
  }
  svg = await exportSvg(elements);
  host.replaceChildren(svg);
  await document.fonts.ready;
  const imgs = [...svg.querySelectorAll("image")];
  await Promise.all(imgs.map((i) => (i.decode ? i.decode().catch(() => null) : null)));

  // scale as vector (crisp at any zoom, and independent of the browser's device-pixel handling)
  const w0 = parseFloat(svg.getAttribute("width")), h0 = parseFloat(svg.getAttribute("height"));
  svg.setAttribute("width", String(w0 * opts.scale));
  svg.setAttribute("height", String(h0 * opts.scale));
  const [minX, minY] = lib.getCommonBounds(elements);
  const r = { width: w0, height: h0 };
  return { width: r.width, height: r.height, minX, minY, report, count: elements.length };
}

async function main() {
  const o = parseArgs(process.argv.slice(2));
  let scene;
  try {
    scene = JSON.parse(fs.readFileSync(o.in, "utf8"));
  } catch (e) {
    console.error(`cannot read ${o.in}: ${e.message}`);
    process.exit(2);
  }
  let browser, assets;
  try {
    assets = await loadAssets();
    browser = await require("playwright").chromium.launch();
  } catch (error) {
    console.error(error.message);
    console.error("Set up the renderer with npm ci --prefix tools/diagrams and npm exec --prefix tools/diagrams -- playwright install chromium.");
    process.exitCode = 3;
    return;
  }
  const timer = setTimeout(() => { console.error(`timeout after ${o.timeout}s`); process.exit(1); }, o.timeout * 1000);
  try {
    const ctx = await browser.newContext({ deviceScaleFactor: 1, serviceWorkers: "block", viewport: { width: 1200, height: 800 } });
    const page = await ctx.newPage();
    const errors = [];
    page.on("pageerror", (e) => errors.push(String(e.message)));
    const external = [];
    await page.route("**/*", async (route) => {
      const url = new URL(route.request().url());
      if (url.origin + "/" !== ORIGIN) {
        external.push(url.href);
        return route.abort();
      }
      if (url.pathname === "/") {
        return route.fulfill({
          contentType: "text/html",
          body: "<!doctype html><meta charset='utf-8'><style>html,body{margin:0;padding:0}" +
            "#host{position:absolute;left:0;top:0;line-height:0}</style><div id='host'></div>",
        });
      }
      if (url.pathname === "/excalidraw.js") {
        return route.fulfill({ contentType: "text/javascript", body: assets.bundle });
      }
      if (/^\/fonts\/[\w-]+\/[\w.-]+\.woff2$/.test(url.pathname)) {
        const font = path.join(assets.fontDir, path.basename(path.dirname(url.pathname)), path.basename(url.pathname));
        if (fs.existsSync(font)) return route.fulfill({ contentType: "font/woff2", path: font });
      }
      return route.fulfill({ status: 404 });
    });
    await page.goto(ORIGIN);
    const res = await page.evaluate(renderInPage, {
      scene, opts: { dark: o.dark, padding: o.padding, remeasure: o.remeasure, scale: o.scale },
    });
    if (external.length) throw new Error(`The renderer requested external assets: ${external.join(", ")}`);
    if (errors.length) throw new Error(errors.join("\n"));
    const k = o.scale;
    await page.setViewportSize({ width: Math.ceil(res.width * k) + 2, height: Math.ceil(res.height * k) + 2 });
    let clip = { x: 0, y: 0, width: res.width, height: res.height };
    if (o.crop) {
      const [cx, cy, cw, ch] = o.crop;
      const x = cx - res.minX + o.padding, y = cy - res.minY + o.padding;
      const x0 = Math.max(0, x), y0 = Math.max(0, y);
      const x1 = Math.min(res.width, x + cw), y1 = Math.min(res.height, y + ch);
      if (x1 <= x0 || y1 <= y0) {
        console.error(`--crop ${o.crop.join(",")} is outside the scene (scene starts at ${Math.round(res.minX)},${Math.round(res.minY)})`);
        process.exit(2);
      }
      clip = { x: x0, y: y0, width: x1 - x0, height: y1 - y0 };
    }
    clip = { x: clip.x * k, y: clip.y * k, width: clip.width * k, height: clip.height * k };
    fs.mkdirSync(path.dirname(path.resolve(o.out)), { recursive: true });
    await page.screenshot({ path: o.out, clip, omitBackground: false });
    const px = (v) => Math.round(v);
    console.log(`saved ${o.out} (${px(clip.width)}x${px(clip.height)} px, scale ${o.scale}${o.dark ? ", dark" : ""}, ` +
      `${res.count} elements, Excalidraw ${EXCALIDRAW_VERSION}; scene origin ${Math.round(res.minX)},${Math.round(res.minY)})`);
    if (o.textReport) {
      for (const t of res.report) {
        console.log(`text width: '${t.text}' at ${t.x},${t.y} is ${t.realWidth}px with the real font, ${t.fileWidth}px in the file`);
      }
      console.log(`${res.report.length} text(s) differ from their stored width by more than 4 px`);
    }
  } finally {
    clearTimeout(timer);
    await browser.close();
  }
}

main().catch((e) => { console.error(e && e.stack ? e.stack.split("\n").slice(0, 3).join("\n") : e); process.exit(1); });
