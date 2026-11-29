import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type DragEvent,
} from "react";
import {
  Camera,
  Image as ImageIcon,
  MagnifyingGlass,
  Sparkle,
  UploadSimple,
  X,
} from "@phosphor-icons/react";
import {
  countLabel,
  formatTimingDetail,
  partContentUrl,
} from "../../lib/explore";
import {
  fetchImagesFeed,
  formatImageDate,
  formatImageTiming,
  formatScore,
  searchImages,
  type ImageItem,
  type ImageSearchMode,
  type ImageTiming,
} from "../../lib/images";
import type { Corpus } from "../../lib/corpora";
import { APIError } from "../../lib/search";
import {
  MAX_IMAGE_BYTES,
  inferImageType,
  uploadImage,
} from "../../lib/upload";
import { EmptyState, InBar, Notice, type Bar } from "../ui";
import { ImageLightbox } from "./ImageLightbox";
import "../../images.css";

const UploadImage = lazy(() =>
  import("../UploadImage").then((m) => ({ default: m.UploadImage })),
);

const ACCEPT = ".jpg,.jpeg,.png,.webp,image/jpeg,image/png,image/webp";

interface VisualQuery {
  blobId: string;
  label: string;
  previewSrc: string;
  kind: "upload" | "similar";
}

function readAsDataUrl(
  file: File,
  readerRef: { current: FileReader | null },
): Promise<string> {
  return new Promise((resolve) => {
    readerRef.current?.abort();
    const reader = new FileReader();
    readerRef.current = reader;
    reader.onload = () => {
      if (readerRef.current !== reader) return resolve("");
      resolve(
        typeof reader.result === "string" && reader.result.startsWith("data:")
          ? reader.result
          : "",
      );
    };
    reader.onerror = () => resolve("");
    // Strict CSP (img-src 'self' data:): never use URL.createObjectURL / blob:.
    reader.readAsDataURL(file);
  });
}

export function ImagesView({
  corpus,
  bar,
  corpora,
  picked,
  onPicked,
  query,
  onQuery,
  live,
  onExploreRecord,
  notify,
  onUnauthorized,
}: {
  corpus: string;
  bar: Bar;
  corpora: Corpus[];
  picked: string[];
  onPicked: (ids: string[]) => void;
  query: string;
  onQuery: (q: string) => void;
  live: boolean;
  onExploreRecord: (recordId: string, corpusId: string) => void;
  notify: (text: string) => void;
  onUnauthorized: () => void;
}) {
  const [input, setInput] = useState(query);
  const [visualQuery, setVisualQuery] = useState<VisualQuery | null>(null);
  const [uploadingQuery, setUploadingQuery] = useState(false);
  const [items, setItems] = useState<ImageItem[]>([]);
  const [total, setTotal] = useState<number>(0);
  const [timing, setTiming] = useState<ImageTiming | undefined>(undefined);
  const [searchMode, setSearchMode] = useState<ImageSearchMode | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [uploadError, setUploadError] = useState("");
  const [dragging, setDragging] = useState(false);
  const [lightboxIndex, setLightboxIndex] = useState<number | null>(null);
  const [showUpload, setShowUpload] = useState(false);
  const [reloadTick, setReloadTick] = useState(0);

  const fileInputRef = useRef<HTMLInputElement>(null);
  const readerRef = useRef<FileReader | null>(null);
  const uploadControllerRef = useRef<AbortController | null>(null);
  const dragDepthRef = useRef(0);

  useEffect(() => {
    setInput(query);
  }, [query]);

  useEffect(() => {
    return () => {
      readerRef.current?.abort();
      uploadControllerRef.current?.abort();
    };
  }, []);

  const corpusNames = useMemo(() => {
    const map = new Map<string, string>();
    for (const c of corpora) map.set(c.corpus_id, c.name || c.corpus_id);
    return map;
  }, [corpora]);

  const corpusName = useCallback(
    (id: string) => corpusNames.get(id) || id,
    [corpusNames],
  );

  const scopeKey = picked.join(",");
  const activeTextQuery = query.trim();
  const activeBlobId = visualQuery?.blobId || "";
  const isSearching = Boolean(activeTextQuery || activeBlobId);

  // Fetch gallery feed or execute Text->Image / Image->Image search.
  useEffect(() => {
    if (uploadingQuery) return;
    const controller = new AbortController();
    setLoading(true);
    setError("");

    const activeCorpora = picked.length ? picked : undefined;
    const run = activeBlobId
      ? searchImages(
          {
            query_blob_id: activeBlobId,
            ...(activeCorpora ? { corpora: activeCorpora } : {}),
            limit: 48,
          },
          controller.signal,
        ).then((res) => {
          setItems(res.items);
          setTotal(res.total);
          setTiming(res.timing);
          setSearchMode(res.mode);
        })
      : activeTextQuery
        ? searchImages(
            {
              query: activeTextQuery,
              ...(activeCorpora ? { corpora: activeCorpora } : {}),
              limit: 48,
            },
            controller.signal,
          ).then((res) => {
            setItems(res.items);
            setTotal(res.total);
            setTiming(res.timing);
            setSearchMode(res.mode);
          })
        : fetchImagesFeed(picked, 60, controller.signal).then((res) => {
            setItems(res.items);
            setTotal(res.total);
            setTiming(res.timing);
            setSearchMode(null);
          });

    run
      .then(() => {
        if (!controller.signal.aborted) setLoading(false);
      })
      .catch((err) => {
        if (controller.signal.aborted) return;
        if (err instanceof APIError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setError(
          err instanceof Error
            ? err.message
            : "Les images sont momentanément indisponibles. Réessayez.",
        );
        setLoading(false);
      });

    return () => controller.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey, activeTextQuery, activeBlobId, uploadingQuery, reloadTick, onUnauthorized]);

  // Close lightbox if items shrink out of range.
  useEffect(() => {
    if (lightboxIndex !== null && lightboxIndex >= items.length) {
      setLightboxIndex(null);
    }
  }, [items.length, lightboxIndex]);

  const handleQueryFile = useCallback(
    async (file: File | null | undefined) => {
      if (!file) return;
      const mediaType = inferImageType(file);
      if (!mediaType) {
        setUploadError(
          "Format non pris en charge. Choisissez une image JPEG, PNG ou WebP.",
        );
        return;
      }
      if (file.size === 0) {
        setUploadError("Ce fichier est vide.");
        return;
      }
      if (file.size > MAX_IMAGE_BYTES) {
        setUploadError("Cette image dépasse la taille maximale de 10 Mo.");
        return;
      }

      uploadControllerRef.current?.abort();
      const controller = new AbortController();
      uploadControllerRef.current = controller;

      setUploadError("");
      setError("");
      setInput("");
      onQuery("");
      setUploadingQuery(true);

      const dataUrl = await readAsDataUrl(file, readerRef);
      if (controller.signal.aborted || uploadControllerRef.current !== controller)
        return;

      setVisualQuery({
        blobId: "",
        label: file.name || "Image importée",
        previewSrc: dataUrl,
        kind: "upload",
      });

      try {
        const uploaded = await uploadImage(file, {
          mode: "query",
          corpusId: picked[0] || corpus,
          signal: controller.signal,
        });
        if (controller.signal.aborted || uploadControllerRef.current !== controller)
          return;
        setVisualQuery({
          blobId: uploaded.blob_id,
          label: file.name || "Image importée",
          previewSrc: dataUrl,
          kind: "upload",
        });
      } catch (err) {
        if (controller.signal.aborted || uploadControllerRef.current !== controller)
          return;
        if (err instanceof APIError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setVisualQuery(null);
        setUploadError(
          err instanceof Error
            ? err.message
            : "L’analyse de l’image a échoué. Réessayez.",
        );
      } finally {
        // Only the active upload owns clearing shared upload state and file input.
        if (uploadControllerRef.current === controller) {
          uploadControllerRef.current = null;
          setUploadingQuery(false);
          if (fileInputRef.current) fileInputRef.current.value = "";
        }
      }
    },
    [corpus, onQuery, onUnauthorized, picked],
  );

  const handleSimilarCard = useCallback(
    (item: ImageItem, blobId: string) => {
      uploadControllerRef.current?.abort();
      uploadControllerRef.current = null;
      setUploadingQuery(false);
      setUploadError("");
      setError("");
      setInput("");
      onQuery("");
      setLightboxIndex(null);
      setVisualQuery({
        blobId,
        label: item.headline,
        previewSrc: partContentUrl(
          item.record_id,
          item.version_id,
          item.media.part_key,
          "thumbnail",
        ),
        kind: "similar",
      });
    },
    [onQuery],
  );

  const clearAllSearch = useCallback(() => {
    uploadControllerRef.current?.abort();
    uploadControllerRef.current = null;
    setUploadingQuery(false);
    setVisualQuery(null);
    setInput("");
    onQuery("");
    setUploadError("");
    setError("");
  }, [onQuery]);

  const toggleCorpus = useCallback(
    (id: string) => {
      if (picked.includes(id)) {
        onPicked(picked.filter((c) => c !== id));
      } else {
        const next = [...picked, id];
        onPicked(corpora.length > 0 && next.length >= corpora.length ? [] : next);
      }
    },
    [corpora.length, onPicked, picked],
  );

  function onDragEnter(event: DragEvent) {
    if (!event.dataTransfer.types.includes("Files")) return;
    event.preventDefault();
    dragDepthRef.current += 1;
    setDragging(true);
  }

  function onDragOver(event: DragEvent) {
    if (!event.dataTransfer.types.includes("Files")) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "copy";
  }

  function onDragLeave(event: DragEvent) {
    if (!event.dataTransfer.types.includes("Files")) return;
    event.preventDefault();
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
    if (dragDepthRef.current === 0) setDragging(false);
  }

  function onDrop(event: DragEvent) {
    event.preventDefault();
    dragDepthRef.current = 0;
    setDragging(false);
    const file = event.dataTransfer.files?.[0];
    if (file) void handleQueryFile(file);
  }

  const countText = isSearching
    ? `${countLabel(total)} résultat${total > 1 ? "s" : ""}`
    : `${countLabel(total)} image${total > 1 ? "s" : ""}`;
  const scopeLabel = !picked.length
    ? "Tous les corpus"
    : picked.length === 1
      ? corpusName(picked[0])
      : `${picked.length} corpus`;
  const timingText =
    searchMode && !loading ? formatImageTiming(timing, searchMode) : "";
  const timingTitle = formatTimingDetail(timing?.phases);

  return (
    <main
      className="images-page"
      data-dragging={dragging || undefined}
      onDragEnter={onDragEnter}
      onDragOver={onDragOver}
      onDragLeave={onDragLeave}
      onDrop={onDrop}
    >
      <InBar to={bar.meta}>
        {!loading && !error && (
          <span className="images-bar-count">{countText}</span>
        )}
      </InBar>
      <InBar to={bar.actions}>
        <button
          type="button"
          className="button primary images-upload-btn"
          onClick={() => setShowUpload(true)}
        >
          <UploadSimple size={16} aria-hidden="true" />
          <span>Importer une image</span>
        </button>
      </InBar>

      {dragging && (
        <div className="images-drop-overlay" aria-live="polite">
          <div className="images-drop-card">
            <Camera size={32} aria-hidden="true" />
            <p>Déposez une image pour rechercher des visuels similaires</p>
            <span>JPEG, PNG ou WebP · 10 Mo max</span>
          </div>
        </div>
      )}

      <div className="images-inner">
      <header className="images-head">
        <div className="images-head-row">
          <div className="images-title-group">
            <h1>Images</h1>
            <span
              className="images-live-pill"
              data-live={live || undefined}
              title={live ? "Index synchronisé en direct" : "Synchronisation en cours"}
            >
              <span className="images-live-dot" aria-hidden="true" />
              <span>{scopeLabel}</span>
            </span>
            {!loading && !error && (
              <span className="images-count-pill" data-testid="images-count">
                {countText}
              </span>
            )}
            {timingText && (
              <span
                className="images-timing-pill"
                data-testid="images-timing"
                title={timingTitle || undefined}
              >
                {timingText}
              </span>
            )}
          </div>
        </div>

        {corpora.length > 0 && (
          <div
            className="images-corpora"
            role="group"
            aria-label="Filtrer par corpus"
          >
            <button
              type="button"
              className="images-pill"
              aria-pressed={picked.length === 0}
              onClick={() => onPicked([])}
            >
              Tous
            </button>
            {corpora.map((c) => (
              <button
                key={c.corpus_id}
                type="button"
                className="images-pill"
                aria-pressed={picked.includes(c.corpus_id)}
                onClick={() => toggleCorpus(c.corpus_id)}
              >
                {c.name || c.corpus_id}
              </button>
            ))}
          </div>
        )}

        <div className="images-search-wrap">
          <form
            role="search"
            className="images-search-bar"
            onSubmit={(event) => {
              event.preventDefault();
              const trimmed = input.trim();
              setUploadError("");
              if (trimmed) {
                uploadControllerRef.current?.abort();
                uploadControllerRef.current = null;
                setUploadingQuery(false);
                setVisualQuery(null);
                onQuery(trimmed);
              } else {
                onQuery("");
              }
            }}
          >
            <span className="images-search-icon" aria-hidden="true">
              <MagnifyingGlass size={18} />
            </span>
            <input
              id="images-search"
              type="search"
              aria-label="Rechercher une image par texte"
              placeholder="Rechercher une image par texte (ex. match de basket, voiture, portrait…)"
              value={input}
              maxLength={500}
              onChange={(event) => {
                const value = event.target.value;
                setInput(value);
                if (!value.trim() && activeTextQuery) onQuery("");
              }}
              onKeyDown={(event) => {
                if (event.key === "Escape" && (input || activeTextQuery)) {
                  event.preventDefault();
                  setInput("");
                  onQuery("");
                }
              }}
            />
            {input && (
              <button
                type="button"
                className="images-search-clear"
                aria-label="Effacer le texte de recherche"
                onClick={() => {
                  setInput("");
                  onQuery("");
                }}
              >
                <X size={15} aria-hidden="true" />
              </button>
            )}
            <button
              type="submit"
              className="button primary images-search-submit"
              disabled={!input.trim()}
            >
              Rechercher
            </button>
            <span className="images-search-sep" aria-hidden="true" />
            <input
              ref={fileInputRef}
              type="file"
              accept={ACCEPT}
              className="visually-hidden"
              aria-label="Rechercher par image"
              onChange={(event) => {
                const chosen = event.target.files?.[0];
                if (chosen) void handleQueryFile(chosen);
              }}
            />
            <button
              type="button"
              className="button images-visual-btn"
              disabled={uploadingQuery}
              onClick={() => fileInputRef.current?.click()}
            >
              <Camera size={16} aria-hidden="true" />
              <span>Rechercher par image</span>
            </button>
          </form>

          {visualQuery && (
            <div
              className="images-query-banner"
              role="status"
              data-testid="visual-query-banner"
            >
              {visualQuery.previewSrc ? (
                <img
                  src={visualQuery.previewSrc}
                  alt={visualQuery.label}
                  className="images-query-thumb"
                />
              ) : (
                <span className="images-query-thumb images-query-thumb-empty">
                  <ImageIcon size={18} aria-hidden="true" />
                </span>
              )}
              <div className="images-query-info">
                <span className="images-query-kind">
                  {uploadingQuery
                    ? "Envoi et analyse de l’image…"
                    : visualQuery.kind === "similar"
                      ? "Images similaires à"
                      : "Recherche par image"}
                </span>
                <strong className="images-query-label">
                  {visualQuery.label}
                </strong>
              </div>
              <button
                type="button"
                className="icon-button images-query-clear"
                aria-label="Effacer la recherche par image"
                onClick={clearAllSearch}
              >
                <X size={16} aria-hidden="true" />
              </button>
            </div>
          )}
          {uploadError && (
            <Notice
              tone="error"
              title="Impossible d’analyser cette image."
              actions={
                <button
                  type="button"
                  className="button"
                  onClick={() => setUploadError("")}
                >
                  Fermer
                </button>
              }
            >
              {uploadError}
            </Notice>
          )}
        </div>
      </header>

      {error ? (
        <Notice
          tone="error"
          title="Impossible de charger les images."
          onRetry={() => setReloadTick((n) => n + 1)}
          actions={
            isSearching ? (
              <button type="button" className="button" onClick={clearAllSearch}>
                Revenir à la galerie
              </button>
            ) : undefined
          }
        >
          {error}
        </Notice>
      ) : loading || uploadingQuery ? (
        <div
          className="images-grid"
          aria-busy="true"
          aria-label="Chargement des images"
        >
          {Array.from({ length: 8 }, (_, i) => (
            <div key={i} className="img-card img-skeleton" aria-hidden="true">
              <div className="img-frame" />
              <div className="img-card-body">
                <span className="img-skel-line" />
                <span className="img-skel-line img-skel-short" />
              </div>
            </div>
          ))}
        </div>
      ) : items.length === 0 ? (
        isSearching ? (
          <EmptyState
            icon={<MagnifyingGlass size={26} aria-hidden="true" />}
            title="Aucune image trouvée."
            actions={
              <button
                type="button"
                className="button primary"
                onClick={clearAllSearch}
              >
                Afficher toutes les images
              </button>
            }
          >
            Essayez d’autres mots-clés, une autre image de référence ou élargissez les corpus sélectionnés.
          </EmptyState>
        ) : (
          <EmptyState
            icon={<ImageIcon size={26} aria-hidden="true" />}
            title="Aucune image dans cette sélection."
            actions={
              <button
                type="button"
                className="button primary"
                onClick={() => setShowUpload(true)}
              >
                <UploadSimple size={16} aria-hidden="true" />
                Importer une image
              </button>
            }
          >
            Importez une image JPEG, PNG ou WebP ou connectez un dossier d’images pour explorer votre photothèque.
          </EmptyState>
        )
      ) : (
        <section
          className="images-grid"
          aria-label={isSearching ? "Résultats images" : "Galerie d’images"}
        >
          {items.map((item, idx) => {
            const thumbUrl = partContentUrl(
              item.record_id,
              item.version_id,
              item.media.part_key,
              "thumbnail",
            );
            const scoreText = formatScore(item.score);
            const dateText = formatImageDate(item.created_at);
            return (
              <article key={item.record_id} className="img-card">
                <button
                  type="button"
                  className="img-card-trigger"
                  onClick={() => setLightboxIndex(idx)}
                  aria-label={`Ouvrir l’image : ${item.headline}`}
                >
                  <div className="img-frame">
                    <img
                      src={thumbUrl}
                      alt={item.headline}
                      width={item.media.width}
                      height={item.media.height}
                      loading="lazy"
                      decoding="async"
                    />
                    {scoreText && (
                      <span className="img-score-badge" title="Score de similarité">
                        {scoreText}
                      </span>
                    )}
                  </div>
                </button>
                <div className="img-card-body">
                  <h2 className="img-card-title" title={item.headline}>
                    {item.headline}
                  </h2>
                  {item.caption && (
                    <p className="img-card-caption">{item.caption}</p>
                  )}
                  <div className="img-card-foot">
                    <span className="img-card-meta">
                      {[item.source || corpusName(item.corpus_id), dateText]
                        .filter(Boolean)
                        .join(" · ")}
                    </span>
                    {item.media.blob_id && (
                      <button
                        type="button"
                        className="img-similar-btn"
                        onClick={() =>
                          handleSimilarCard(item, item.media.blob_id!)
                        }
                        aria-label={`Trouver des images similaires à ${item.headline}`}
                      >
                        <Sparkle size={13} aria-hidden="true" />
                        <span>Similaires</span>
                      </button>
                    )}
                  </div>
                </div>
              </article>
            );
          })}
        </section>
      )}

      {lightboxIndex !== null && items[lightboxIndex] && (
        <ImageLightbox
          items={items}
          index={lightboxIndex}
          corpusName={corpusName}
          onIndex={setLightboxIndex}
          onClose={() => setLightboxIndex(null)}
          onSimilar={handleSimilarCard}
          onExplore={onExploreRecord}
          onUnauthorized={onUnauthorized}
        />
      )}

      {showUpload && (
        <Suspense
          fallback={
            <div className="toast-region" role="status">
              <p className="toast">Chargement…</p>
            </div>
          }
        >
          <UploadImage
            corpus={corpus}
            onClose={() => setShowUpload(false)}
            onAdded={() => {
              notify("Image importée. Mise à jour de la galerie…");
              if (!isSearching) setReloadTick((n) => n + 1);
            }}
            onOpen={(recordId) => {
              setShowUpload(false);
              onExploreRecord(recordId, corpus);
            }}
            onUnauthorized={onUnauthorized}
          />
        </Suspense>
      )}
      </div>
    </main>
  );
}
