# Companion Blobs are published beside the normalized Manifest

Date: 2026-12-01

Status: accepted

A source may deliver one item as two objects: the media file, and a metadata document that describes it, such as a NewsML-G2 picture item or an XMP sidecar. The normalizer routed for the document produces the description (title, caption, subjects, common metadata persons), but it never sees the pixels. The normalizer routed for the media produces the pixels' facts (dimensions, orientation, thumbnail and preview), but rarely a description.

Since Plugin API 0.26.0, a connector's raw input item may carry up to four `companion` attachments after its single `source` attachment. The engine stores each one as a verified Blob, through the same grants and connector credential as the source. The Blob command then carries them as Companions.

1. **Identity.** Companions are submitted input. The Version identity is computed from the source Blob, the Companions, the media type and the extensions, as [ADR 0002](0002-record-version-identity-from-submitted-input.md) requires. A changed media file is therefore a new Version, and re-delivering the same pair converges.
2. **Publication.** This refines ADR 0002's "the normalizer's Manifest is published once". The published Manifest is the source normalizer's Manifest, followed by one Blob Part per Companion under the Companion's key. The Companion's own routed normalizer is invoked only for media facts: the Blob Part facts and the derivatives of its Blob Part, re-keyed to the Companion. Its text Parts and extensions are dropped, because the document is the authority on the description. The Part takes the role that normalizer gives its Blob Part, `companion` otherwise.
3. **Failures.** A Companion that is no longer the verified accepted input fails the Version like its source would. If the Companion's normalizer is unavailable, the work retries. A retryable error or a timeout counts against the Version's retry budget. When the Companion is unrouted, refused or invalid, its budget is spent, or its normalizer left the plan, the Companion is published without media facts. In these cases the source normalizer's output is not lost.
4. **Boundaries.** Plugins never receive storage credentials or arbitrary URLs. A connector attaches only objects it is authorized to read. A normalizer receives engine-signed references to verified Blobs only.

## Considered Options

- **A normalizer declares references and the engine fetches them.** An engine that fetched plugin-chosen URLs would be an SSRF surface. It would also need a reverse index to re-normalize a document whose media file arrives later.
- **A pre-normalized Manifest with several Blob Parts.** It would skip the source normalizer, so the Version would lose its description.
- **Two Records linked by a Relation.** Retrieval, embeddings and the visual reranker would see the pixels and the description on different Records.

## Consequences

- Arrival order is solved where the objects are listed. The first-party `object_storage_prefix` connector pairs a document with the media file it names. It places the paired item in a higher Source Position band than a lone media file, so a lone media file never replaces its pair. A document that arrives first is paired only while it waits for its media file: the wait and the number of waiting documents are bounded, and beyond them the document is ingested alone.
- Re-normalizing a paired Version with a newer plugin version remains a Backfill, not a new Version.
