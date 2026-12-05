-- segmentation_lead_and_fillfactor
-- Expand only: keep the previous binary compatible. See docs/agents/migrations.md.
ALTER TABLE segmentations ADD COLUMN lead_segment_id text;
ALTER TABLE record_versions SET (fillfactor = 75);
ALTER TABLE records SET (fillfactor = 75);
