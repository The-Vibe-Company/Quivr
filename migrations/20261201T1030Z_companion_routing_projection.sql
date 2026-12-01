-- companion_routing_projection
-- Expand only: keep the previous binary compatible. See docs/agents/migrations.md.

-- Older search anchors have no companion media fields. Keep using their
-- source-selected coverage until a companion-aware projection is published.
ALTER TABLE projection_coverage ADD COLUMN companion_route_projected boolean NOT NULL DEFAULT false;
