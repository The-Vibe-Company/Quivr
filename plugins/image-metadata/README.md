# Image Metadata Normalizer Plugin

[Operator guide](https://docs.quivr.thevibecompany.co/plugins/image-metadata)

First-party Quivr normalizer (`image-metadata`, Plugin API `0.25.0`). It turns a JPEG, PNG or WebP photo into a Record Version that is searchable from its embedded metadata as soon as it is published, before any visual model runs. It also returns an upright thumbnail and, for larger images, an upright preview, which the engine verifies and stores. This is Slice 1 of [ADR 0010](../../docs/adr/0010-native-multimodal-architecture-on-embeddinggemma-2.md).

## What it produces

For one input image, the plugin returns:

- **Parts.**
  - `image` (role `image`) is a Blob Part that references the verified input Blob. The bytes are never copied.
  - `title` comes from the headline or title.
  - `caption` comes from the caption or description.
  - `metadata` holds one labelled line per editorial fact the `title` and `caption` Parts do not already carry: persons shown, keywords, location and capture date, then creator, credit, source and copyright (and the title, when a distinct headline took the `title` Part). Camera, lens, exposure and dimensions describe the file rather than the picture, so they stay in the `image-metadata.image` extension: a photo without editorial metadata has no `metadata` Part and a visual model pairs no camera noise with its pixels.
  - The three text Parts use `parent_key: image`, and each is omitted when it would be empty.
- **Extensions.**
  - `quivr.metadata` carries the common metadata: `author`, `tags`, `source`, `place`, `country`, `persons` (the people shown, from `Iptc4xmpExt:PersonInImage`; never names only the caption mentions), `source_type: image`, and `published_at` from the capture date: a date-time without a time zone is read as UTC, and a calendar day as its midnight UTC.
  - `image-metadata.image` v1 carries structured facts: `width`, `height`, `format`, `exif_orientation`, `camera`, `captured_at`, `exposure`, `title`, `headline`, `caption`, `persons_shown` (from the IPTC Extension XMP property `Iptc4xmpExt:PersonInImage`), `keywords`, `creator`, `credit`, `source`, `copyright` and `location`. Its schema is in `quivr-plugin.yaml`.
- **`part_media`.** The intrinsic size and EXIF orientation of the `image` Part.
- **`derivatives`.** Up to two `image_rendition` JPEGs of the `image` Part:
  - `thumbnail`, always: long edge at most `thumbnail_max_edge` (512 by default), at most `thumbnail_max_bytes`.
  - `preview`, only when the image's long edge exceeds `thumbnail_max_edge`: long edge at most 1024 pixels, at most 1 MiB. A smaller image is fully shown by its thumbnail, so it gets no preview, and neither does any image when `thumbnail_max_edge` is 1024.
  - Both are auto-oriented from EXIF (all eight orientations) and resampled with Catmull-Rom. They are never upscaled. Transparency is flattened onto white.
  - JPEG quality, then the long edge, is lowered until each rendition fits its byte cap.
  - The plugin never writes storage. The engine re-verifies each rendition and serves it at `GET /v0/records/{record_id}/versions/{version_id}/parts/image/content?variant=thumbnail` (or `variant=preview`), under the Record's access checks. Multimodal ingestion (Plugin API 0.23) sends a visual model one rendition of the image: its 1024px preview, or its thumbnail when it has no preview, or else the original.

Metadata sources:

- EXIF, from JPEG APP1 or the PNG `eXIf` chunk.
- IPTC IIM, from the JPEG APP13 Photoshop resource `0x0404`.
- XMP, from JPEG APP1 or the PNG `iTXt XML:com.adobe.xmp` chunk.
- PNG `tEXt` and `iTXt` text.

When a field appears in several sources, XMP wins over IPTC, IPTC over PNG text, and PNG text over EXIF. Keywords are the union of XMP and IPTC, with case-insensitive duplicates removed. A multilingual XMP text (`rdf:Alt`) keeps every language alternative once, `x-default` first: the title reads the `x-default`, and the caption joins the alternatives with ` / `. Every value is cleaned to valid single-line UTF-8 and kept within a length limit. Malformed metadata is skipped and never fails the image.

## Safety

The plugin checks the header before it decodes any pixel:

- Inputs over `max_input_bytes` fail with `image_too_large` before they are read.
- An image larger than `max_pixels`, or with an edge over 65535 pixels, fails with `image_too_large` before any pixel buffer is allocated. This protects against decompression bombs.
- A corrupt image fails with `invalid_image`, and bytes that are not the declared format fail with `media_type_mismatch`. Both are terminal errors.

## Configuration

| Field | Default | Description |
| --- | --- | --- |
| `max_input_bytes` | `33554432` | Largest image read (`1024..104857600`). |
| `max_pixels` | `40000000` | Pixel budget checked from the header (`1024..64000000`). |
| `thumbnail_max_edge` | `512` | Thumbnail long edge in pixels (`64..1024`). |
| `thumbnail_max_bytes` | `262144` | Thumbnail byte cap (`16384..524288`). |

## Compound records

A normalizer receives one input Blob, so this plugin covers the single-image path. A Record that pairs structured text with an image does not need a normalizer. Examples are an article with a photo, or a document page with its scan. Submit it directly as a kind `manifest` command that combines text Parts and Blob Parts with roles and `parent_key`:

```json
{
  "kind": "manifest",
  "parts": [
    {"key": "headline", "role": "title", "content": {"kind": "text", "text": "Harbour at dusk"}},
    {"key": "body", "role": "body", "content": {"kind": "text", "text": "Fishing boats return to a quiet harbour."}},
    {"key": "photo", "role": "image", "content": {"kind": "blob", "blob_id": "blob_...", "media_type": "image/jpeg"}},
    {"key": "photo-caption", "parent_key": "photo", "role": "caption", "content": {"kind": "text", "text": "Boats at the quay."}}
  ]
}
```

Upload the image first through an Upload Session. Publication records every Blob Part in `version_blob_parts`, and the content route serves its `original` variant under the same access checks. Thumbnails exist only for Blob Parts that a normalizer produced.

## Local certification

```bash
quivr plugin inspect plugins/image-metadata
quivr plugin test plugins/image-metadata
cd plugins/image-metadata && go test -race ./...
```

`fixtures/harbour.jpg` is a synthetic 96x64 gradient with an XMP headline, caption, keywords and creator.
