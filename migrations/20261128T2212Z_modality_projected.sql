-- modality_projected
-- Expand only: keep the previous binary compatible. See docs/agents/migrations.md.
--
-- Slice 2 of ADR 0010. Generations created from now on project each
-- segment's modality and each item's distinct segment modalities, so search
-- can filter on them; existing generations keep their objects and default to
-- false until rebuilt. Previous binaries omit the column and create
-- generations that are not modality projected.
ALTER TABLE projection_generations ADD COLUMN IF NOT EXISTS modality_projected boolean NOT NULL DEFAULT false;
