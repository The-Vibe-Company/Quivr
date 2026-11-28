import { useState } from "react";
import { ArrowSquareOut } from "@phosphor-icons/react";
import { countLabel, partContentUrl } from "../../lib/explore";
import { Dialog } from "../Dialog";

/**
 * Image preview for an Explorer record's image Blob Part: loads `variant=preview`
 * with automatic fallback to `variant=thumbnail`, holds a stable aspect-ratio frame
 * for zero layout shift, and opens `variant=original` in a lightbox dialog (with a
 * link to open in a new tab). Callers key this component on
 * `${recordId}:${versionId}:${partKey}` so stage/modal state resets immediately on
 * record or version change. Never creates `blob:` URLs (strict CSP safe).
 */
export function ImagePreview({
  recordId,
  versionId,
  partKey,
  alt,
  width,
  height,
  format,
  compact = false,
}: {
  recordId: string;
  versionId: string;
  partKey: string;
  alt: string;
  width?: number;
  height?: number;
  format?: string;
  compact?: boolean;
}) {
  const [stage, setStage] = useState<"preview" | "thumbnail" | "failed">("preview");
  const [open, setOpen] = useState(false);

  const originalUrl = partContentUrl(recordId, versionId, partKey, "original");
  const previewUrl =
    stage === "failed" ? undefined : partContentUrl(recordId, versionId, partKey, stage);
  const ratio =
    width && height ? Math.max(0.75, Math.min(2.2, width / height)) : 3 / 2;
  const dims =
    width && height
      ? `${countLabel(width)} × ${countLabel(height)} px${format ? ` · ${format.toUpperCase()}` : ""}`
      : format
        ? format.toUpperCase()
        : "";

  return (
    <div className="explorer-image" data-compact={compact || undefined}>
      {previewUrl ? (
        <button
          type="button"
          className="explorer-image-trigger"
          style={{ aspectRatio: String(ratio) }}
          onClick={() => setOpen(true)}
          aria-label={`Afficher l’image originale : ${alt}`}
        >
          <img
            src={previewUrl}
            alt={alt}
            width={width}
            height={height}
            decoding="async"
            onError={() => setStage((s) => (s === "preview" ? "thumbnail" : "failed"))}
          />
          <span className="explorer-image-zoom" aria-hidden="true">
            Original
          </span>
        </button>
      ) : (
        <div className="explorer-image-fallback" style={{ aspectRatio: String(ratio) }}>
          <span>Aperçu indisponible</span>
          <a
            href={originalUrl}
            target="_blank"
            rel="noopener noreferrer"
            className="link-button"
          >
            Ouvrir l’original <ArrowSquareOut size={13} aria-hidden="true" />
          </a>
        </div>
      )}
      {open && (
        <Dialog
          wide
          title={alt || "Image originale"}
          closeLabel="Fermer l’image"
          onClose={() => setOpen(false)}
        >
          <div className="explorer-lightbox">
            <div className="explorer-lightbox-stage">
              <img
                src={originalUrl}
                alt={alt}
                width={width}
                height={height}
                decoding="async"
              />
            </div>
            <div className="explorer-lightbox-bar">
              {dims && <span className="explorer-lightbox-dims">{dims}</span>}
              <a
                href={originalUrl}
                target="_blank"
                rel="noopener noreferrer"
                className="button explorer-lightbox-link"
              >
                Ouvrir dans un nouvel onglet <ArrowSquareOut size={14} aria-hidden="true" />
              </a>
            </div>
          </div>
        </Dialog>
      )}
    </div>
  );
}
