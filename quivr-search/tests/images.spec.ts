import { expect, test } from "@playwright/test";
import { fakeEngine, type Engine } from "./fake-engine";

// Minimal valid 1x1 PNG bytes for client-side image query upload tests.
const TINY_PNG = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a8b0AAAAASUVORK5CYII=",
  "base64",
);

let engine: Engine;

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    (window as unknown as { __csp: string[] }).__csp = [];
    document.addEventListener("securitypolicyviolation", (event) => {
      (window as unknown as { __csp: string[] }).__csp.push(
        `${event.violatedDirective} ${event.blockedURI}`,
      );
    });
  });
  engine = await fakeEngine(page);
});

test.afterEach(async () => {
  await engine.close();
});

test("l’onglet Images charge la galerie, filtre par corpus, recherche Texte→Image et Similaires", async ({
  page,
}) => {
  await page.goto("/");
  const nav = page.getByRole("navigation", { name: "Sections" });
  const imagesTab = nav.getByRole("link", { name: "Images" });
  await expect(imagesTab).toBeVisible();
  await imagesTab.click();

  await expect(page).toHaveURL(/\?view=images/);
  await expect(imagesTab).toHaveAttribute("aria-current", "page");
  await expect(page.getByRole("heading", { name: "Images", level: 1 })).toBeVisible();
  await expect(page.getByTestId("images-count")).toHaveText("3 images");

  // Lazy thumbnails render with loaded PNG bytes.
  const cards = page.locator(".img-card");
  await expect(cards).toHaveCount(3);
  const firstThumb = cards.first().locator("img");
  await expect(firstThumb).toHaveAttribute("loading", "lazy");
  await expect(firstThumb).toHaveAttribute("decoding", "async");
  await expect(firstThumb).toHaveAttribute(
    "src",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=thumbnail",
  );
  await expect
    .poll(() =>
      firstThumb.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth > 0),
    )
    .toBe(true);

  // Corpus filter pill narrows gallery and syncs URL.
  const corpusGroup = page.getByRole("group", { name: "Filtrer par corpus" });
  await corpusGroup.getByRole("button", { name: "Espace démo" }).click();
  await expect(page).toHaveURL(/corpora=demo/);
  await expect(cards).toHaveCount(1);
  await expect(cards.first()).toContainText("Basketball court at dusk");

  // Back to "Tous".
  await corpusGroup.getByRole("button", { name: "Tous" }).click();
  await expect(cards).toHaveCount(3);

  // Text->Image search updates URL, renders score pill and timing pill.
  const searchInput = page.getByRole("searchbox", {
    name: "Rechercher une image par texte",
  });
  await searchInput.fill("basketball");
  await searchInput.press("Enter");

  await expect(page).toHaveURL(/view=images.*q=basketball/);
  await expect(cards).toHaveCount(1);
  await expect(cards.first()).toContainText("Basketball court at dusk");
  await expect(cards.first().locator(".img-score-badge")).toHaveText("93 %");
  await expect(page.getByTestId("images-timing")).toContainText("Texte → Image");
  expect(engine.imageSearches.at(-1)?.query).toBe("basketball");

  // Clicking "Similaires" triggers Image->Image via query_blob_id with zero upload.
  const uploadsBefore = engine.sent.filter((s) => s.path === "/demo/uploads/image").length;
  await cards.first().getByRole("button", { name: /images similaires/i }).click();

  await expect(page.getByTestId("visual-query-banner")).toBeVisible();
  await expect(page.getByTestId("visual-query-banner")).toContainText(
    "Basketball court at dusk",
  );
  await expect(page.getByTestId("images-timing")).toContainText("Image → Image");
  expect(engine.imageSearches.at(-1)?.query_blob_id).toBe("blob_rec_photo_court");
  expect(
    engine.sent.filter((s) => s.path === "/demo/uploads/image").length,
  ).toBe(uploadsBefore);

  // Clearing visual query returns to full gallery.
  await page.getByRole("button", { name: "Effacer la recherche par image" }).click();
  await expect(page.getByTestId("visual-query-banner")).toHaveCount(0);
  await expect(cards).toHaveCount(3);

  expect(
    await page.evaluate(() => (window as unknown as { __csp: string[] }).__csp),
  ).toEqual([]);
});

test("recherche par image (sélecteur de fichier), aperçu data URL sans violation CSP, et lightbox clavier", async ({
  page,
}) => {
  await page.goto("/?view=images");
  await expect(page.locator(".img-card")).toHaveCount(3);

  // File-picker Image->Image search uploads with mode=query and previews via FileReader data: URL.
  const fileInput = page.locator('input[type="file"][aria-label="Rechercher par image"]');
  await fileInput.setInputFiles({
    name: "query-sample.png",
    mimeType: "image/png",
    buffer: TINY_PNG,
  });

  const banner = page.getByTestId("visual-query-banner");
  await expect(banner).toBeVisible();
  await expect(banner).toContainText("query-sample.png");
  const previewThumb = banner.locator("img.images-query-thumb");
  await expect(previewThumb).toHaveAttribute("src", /^data:image\/png;base64,/);
  await expect(page.getByTestId("images-timing")).toContainText("Image → Image");
  expect(engine.imageSearches.at(-1)?.query_blob_id).toBe("blob_uploaded_query");
  expect(
    engine.sent.some(
      (entry) => entry.path === "/demo/uploads/image" && entry.body?.mode === "query",
    ),
  ).toBe(true);

  await page.getByRole("button", { name: "Effacer la recherche par image" }).click();
  await expect(page.locator(".img-card")).toHaveCount(3);

  // Open lightbox on the first card ("Harbor at dawn").
  await page.locator(".img-card").first().locator(".img-card-trigger").click();
  const lightbox = page.locator("dialog.img-lightbox");
  await expect(lightbox).toBeVisible();
  await expect(lightbox.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  await expect(lightbox.locator(".img-lightbox-stage img")).toHaveAttribute(
    "src",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=preview",
  );
  await expect(lightbox.getByRole("link", { name: /Ouvrir l’original/ })).toHaveAttribute(
    "href",
    "/demo/explore/records/rec_photo/versions/ver_photo/parts/image/content?variant=original",
  );

  // EXIF/IPTC facts loaded from /demo/explore/records/rec_photo.
  const exif = lightbox.getByRole("region", { name: "EXIF / IPTC" });
  await expect(exif).toContainText("ExampleCam M5 · 50mm f/1.8");
  await expect(exif).toContainText("50 mm · f/2,8 · 1/250 s · ISO 400");
  await expect(exif).toContainText("Old Pier, Harborville, Exampleland");
  await expect(exif).toContainText("Alex Photographer");

  // Keyboard ArrowRight navigates to the second image, ArrowLeft returns, Escape closes lightbox.
  await page.keyboard.press("ArrowRight");
  await expect(lightbox.getByRole("heading", { level: 2 })).toHaveText(
    "Basketball court at dusk",
  );
  await expect(lightbox.locator(".img-lightbox-counter")).toContainText("2 / 3");
  await page.keyboard.press("ArrowLeft");
  await expect(lightbox.getByRole("heading", { level: 2 })).toHaveText("Harbor at dawn");
  await page.keyboard.press("Escape");
  await expect(lightbox).toHaveCount(0);

  // Drag-and-drop onto the Images page uploads with mode=query and completes Image->Image search.
  const uploadsBeforeDrop = engine.sent.filter(
    (entry) => entry.path === "/demo/uploads/image" && entry.body?.mode === "query",
  ).length;
  const searchesBeforeDrop = engine.imageSearches.length;
  await page.evaluate((b64) => {
    const bin = atob(b64);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    const file = new File([bytes], "dropped-query.png", { type: "image/png" });
    const dt = new DataTransfer();
    dt.items.add(file);
    const main = document.querySelector(".images-page")!;
    main.dispatchEvent(new DragEvent("dragenter", { bubbles: true, cancelable: true, dataTransfer: dt }));
    main.dispatchEvent(new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer: dt }));
  }, TINY_PNG.toString("base64"));

  await expect(banner).toBeVisible();
  await expect(banner).toContainText("dropped-query.png");
  await expect(banner.locator("img.images-query-thumb")).toHaveAttribute(
    "src",
    /^data:image\/png;base64,/,
  );
  await expect(page.getByTestId("images-timing")).toContainText("Image → Image");
  await expect
    .poll(
      () =>
        engine.sent.filter(
          (entry) => entry.path === "/demo/uploads/image" && entry.body?.mode === "query",
        ).length,
    )
    .toBe(uploadsBeforeDrop + 1);
  await expect
    .poll(() => engine.imageSearches.length)
    .toBe(searchesBeforeDrop + 1);
  expect(engine.imageSearches.at(-1)?.query_blob_id).toBe("blob_uploaded_query");
  await page.getByRole("button", { name: "Effacer la recherche par image" }).click();

  // Quick "Importer une image" opens lazy UploadImage modal.
  await page.getByRole("button", { name: "Importer une image" }).click();
  await expect(page.getByRole("dialog", { name: "Importer une image" })).toBeVisible();
  await page.getByRole("button", { name: "Fermer l’import d’image" }).click();
  await expect(page.getByRole("dialog", { name: "Importer une image" })).toHaveCount(0);

  // "Voir dans l'Explorer" link from Lightbox opens the record in Explorer.
  await page.locator(".img-card").first().locator(".img-card-trigger").click();
  await expect(lightbox).toBeVisible();
  await lightbox.getByRole("link", { name: /Voir dans l’Explorer/ }).click();
  await expect(page).toHaveURL(/view=explorer.*record=rec_photo/);

  expect(
    await page.evaluate(() => (window as unknown as { __csp: string[] }).__csp),
  ).toEqual([]);
});

test("desktop et mobile, mode clair et sombre sans débordement horizontal", async ({
  page,
}) => {
  for (const viewport of [
    { width: 1440, height: 900 },
    { width: 375, height: 812 },
  ]) {
    await page.setViewportSize(viewport);
    await page.goto("/?view=images");
    await expect(page.locator(".img-card")).toHaveCount(3);

    for (const theme of ["light", "dark"] as const) {
      await page.evaluate((t) => {
        document.documentElement.dataset.theme = t;
      }, theme);

      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth <= window.innerWidth,
      );
      expect(overflow, `${viewport.width}x${viewport.height} ${theme}`).toBe(true);
    }
  }

  expect(
    await page.evaluate(() => (window as unknown as { __csp: string[] }).__csp),
  ).toEqual([]);
});
