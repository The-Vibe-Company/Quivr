# One multimodal embedding ingestion plugin

Date: 2026-12-01

Status: accepted

[ADR 0010](0010-native-multimodal-architecture-on-embeddinggemma-2.md)
defines one EmbeddingGemma 2 space for text and images. Publish that Space
Owner as `multimodal.embed` and route whole Versions to it by default in
deployments using EmbeddingGemma 2. Image indexing and image queries are
enabled by default. The private CPU-only endpoint explicitly disables them.
Text keeps its configured prompt templates, tokenizer and packing. Text
queries can continue to use the pinned local ONNX encoder.

The old `text.embed` ID was in its space IDs. Renaming those spaces in place
would strand served generations and could bypass segmentation or coverage
checks. Keep an explicit, unrouted legacy pin available during this release
so the upgrade within the 2.x release line preserves queries on existing
generations. Rebuild each Corpus still using the legacy space. Remove the legacy pin
once those rebuilds and dependent work are complete.

The plugin uses the existing EmbeddingGemma 2 text and image request formats.
Deploy a multimodal inference endpoint before enabling the plugin. Keep the
combined inference deployment within one H100 at steady state.
