# Rebuild the docs site around plugins and journeys

Date: 2026-12-01

Status: accepted

On 2026-12-01, the owner asked for a clean rebuild of the public documentation site. The site needs to help people understand Quivr before they learn the API and give the owner a visual product tour they can present.

## Decision

Organise the site around journeys a reader can follow and a plugin catalog with one page per plugin. Show where each plugin fits and what it lets a reader do. Explain the engine in plain words on narrative pages. Put contract details in Build a plugin and Reference.

Use Excalidraw in place of the [writing guide’s Mermaid-only rule](../../.agents/skills/writing-docs/STYLE.md) on Overview, Get started, Guides and Plugins. Version the editable diagrams and their generators alongside light and dark exports for the site. Build a plugin and Reference may use Mermaid for small sequence and state diagrams.

This decision supersedes the [one-time rewrite allowance for 2.0](0007-rewrite-the-documentation-for-the-2-0-release.md) for this rebuild. The public site starts from a clean slate. Pages may be rewritten, moved or removed, with no redirects required for old URLs. Pull requests in the rebuild cite this ADR as their documentation signal.

## Consequences

- The same diagrams can explain Quivr on the site and in a live presentation.
- In-repository links must follow the new page paths. Generated pages, runnable examples, the configuration reference and link checks still follow their existing guards.
- Accepted ADRs and dated documents stay frozen. After the rebuild, edits need their own documentation signal.
