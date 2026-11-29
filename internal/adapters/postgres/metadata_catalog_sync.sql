-- Epoch values are materialized at publication, not cast in an index expression.
-- PostgreSQL's negative years count BC from -1; RFC3339 uses astronomical year 0.
CREATE OR REPLACE FUNCTION projection_metadata_filter_epoch(input text) RETURNS bigint
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
    parts text[];
    year_number integer;
    offset_seconds integer := 0;
    instant timestamp;
BEGIN
    parts := regexp_match(input, '^(-?[0-9]{4,5})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2}(\.[0-9]{1,9})?)(Z|[+-][0-9]{2}:[0-9]{2})$');
    IF parts IS NULL THEN RETURN NULL; END IF;
    year_number := parts[1]::integer;
    IF year_number <= 0 THEN year_number := year_number - 1; END IF;
    instant := make_timestamp(year_number,parts[2]::integer,parts[3]::integer,
                              parts[4]::integer,parts[5]::integer,parts[6]::double precision);
    IF parts[8] <> 'Z' THEN
        offset_seconds := (substring(parts[8],2,2)::integer*60 + substring(parts[8],5,2)::integer)*60;
        IF left(parts[8],1) = '-' THEN offset_seconds := -offset_seconds; END IF;
    END IF;
    RETURN floor(extract(epoch FROM instant)*1000)::bigint - offset_seconds::bigint*1000;
EXCEPTION WHEN datetime_field_overflow OR invalid_datetime_format OR numeric_value_out_of_range THEN
    RETURN NULL;
END $$;

-- Synchronization is set-based: one statement trigger per event reads that
-- statement's transition table, so a bulk upsert or rebuild pays one corpus
-- resolution, one delete and one insert per statement instead of per row.
-- The marker is decided before the row is stored, so no second tuple is written.
--
-- Readiness (all three lookup indexes valid) is probed once per transaction.
-- While an index build is pending, sources stay on the durable pending marker
-- and no derived entries are written; old binaries rely on the same marker.
CREATE OR REPLACE FUNCTION projection_metadata_filter_mark() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    ready text := current_setting('quivr.projection_metadata_filter_ready', true);
BEGIN
    IF ready IS NULL OR ready NOT IN ('t','f') THEN
        SELECT CASE WHEN count(*)=3 THEN 't' ELSE 'f' END INTO ready FROM pg_index
        WHERE indexrelid IN (to_regclass('projection_metadata_filter_source'),
                            to_regclass('projection_metadata_filter_values_lookup'),
                            to_regclass('projection_metadata_filter_dates_lookup')) AND indisvalid;
        PERFORM set_config('quivr.projection_metadata_filter_ready', ready, true);
    END IF;
    NEW.filter_indexed := ready = 't';
    RETURN NEW;
END $$;

-- The INSERT and UPDATE triggers expose the stored rows as new_rows; DELETE
-- exposes old_rows. Rows left pending by the marker are skipped. Source-row
-- locking serializes repeated publication, bootstrap, replacement and
-- deletion with their derived entries, because this runs after the statement
-- has locked and written every source row.
CREATE OR REPLACE FUNCTION projection_metadata_filter_sync() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM projection_metadata_filter_values v USING old_rows o
        WHERE (v.organization,v.version_id,v.generation_id)=(o.organization,o.version_id,o.generation_id);
        RETURN NULL;
    END IF;
    DELETE FROM projection_metadata_filter_values v USING new_rows n
    WHERE n.filter_indexed AND (v.organization,v.version_id,v.generation_id)=(n.organization,n.version_id,n.generation_id);
    INSERT INTO projection_metadata_filter_values
        (organization,corpus_id,generation_id,version_id,field,value,date_epoch_ms)
    SELECT DISTINCT n.organization,source.corpus_id,n.generation_id,n.version_id,
        entry.key,member.value,
        CASE WHEN jsonb_typeof(member.value)='string'
            THEN projection_metadata_filter_epoch(member.value #>> '{}') END
    FROM new_rows n
    CROSS JOIN LATERAL (
        SELECT corpus_id FROM (
            SELECT r.corpus_id FROM accepted_revisions a JOIN records r
                ON (r.organization,r.id)=(a.organization,a.record_id)
                WHERE a.organization=n.organization AND a.version_id=n.version_id
            UNION ALL
            SELECT r.corpus_id FROM record_versions v JOIN records r
                ON (r.organization,r.id)=(v.organization,v.record_id)
                WHERE v.organization=n.organization AND v.id=n.version_id
        ) candidates LIMIT 1
    ) source
    CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(n.data)='object' THEN n.data ELSE '{}'::jsonb END) entry
    CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(entry.value)='array'
        THEN entry.value ELSE jsonb_build_array(entry.value) END) member
    WHERE n.filter_indexed AND jsonb_typeof(member.value) IN ('string','number','boolean');
    RETURN NULL;
END $$;

-- A statement trigger with transition tables takes one event and no column
-- list. The first keeps the name earlier binaries look for, so they treat the
-- installation as complete. Replacing the previous row triggers is atomic.
DROP TRIGGER IF EXISTS projection_metadata_filter_mark ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync_update ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync_delete ON projection_metadata;
CREATE TRIGGER projection_metadata_filter_mark BEFORE INSERT OR UPDATE OF data
ON projection_metadata FOR EACH ROW EXECUTE FUNCTION projection_metadata_filter_mark();
CREATE TRIGGER projection_metadata_filter_sync AFTER INSERT
ON projection_metadata REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_filter_sync();
CREATE TRIGGER projection_metadata_filter_sync_update AFTER UPDATE
ON projection_metadata REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_filter_sync();
CREATE TRIGGER projection_metadata_filter_sync_delete AFTER DELETE
ON projection_metadata REFERENCING OLD TABLE AS old_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_filter_sync();
