-- Keep updates and deletes from accumulating at the default scale factors.
-- Insert-triggered vacuum also visits append-heavy versions and journal pages
-- before pruning or later updates produce dead tuples.
ALTER TABLE records SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE record_versions SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01,
 autovacuum_vacuum_insert_threshold = 500,
 autovacuum_vacuum_insert_scale_factor = 0.005
);
ALTER TABLE ingestion_receipts SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE corpus_record_observations SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE ingestion_outbox SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE bulk_ingestion_outbox SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01
);
ALTER TABLE change_events SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01,
 autovacuum_vacuum_insert_threshold = 500,
 autovacuum_vacuum_insert_scale_factor = 0.005
);
