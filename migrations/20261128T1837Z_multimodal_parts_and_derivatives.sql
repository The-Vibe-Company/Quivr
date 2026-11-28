-- multimodal_parts_and_derivatives
-- Expand only: keep the previous binary compatible. See docs/agents/migrations.md.
--
-- Slice 1 of ADR 0010. Both tables are immutable facts of a published Record
-- Version, written in its publication transaction. Previous binaries neither
-- read nor write them: a Version they publish simply has no rows, and its
-- Record-scoped content route answers 404.

-- One row per Blob Part of a published Version: the verified Blob it
-- references and the intrinsic image facts a normalizer reported for it.
CREATE TABLE version_blob_parts (
 organization text NOT NULL,
 version_id text NOT NULL,
 part_key text NOT NULL,
 blob_id text NOT NULL,
 role text NOT NULL,
 media_type text NOT NULL,
 byte_length bigint NOT NULL CHECK(byte_length>0),
 sha256 text NOT NULL,
 width integer CHECK(width>0),
 height integer CHECK(height>0),
 exif_orientation smallint CHECK(exif_orientation BETWEEN 1 AND 8),
 orientation_normalized boolean NOT NULL DEFAULT false,
 parent_key text,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(organization,version_id,part_key)
);
-- Lifecycle sweeps find every live reference to a shared Blob.
CREATE INDEX version_blob_parts_blob ON version_blob_parts(organization,blob_id);

-- One row per engine-owned derivative (for example a thumbnail) of a Blob
-- Part. The object is content-addressed in the Organization's storage and
-- verified by the engine before publication; it has no visibility of its own.
CREATE TABLE version_derivatives (
 organization text NOT NULL,
 version_id text NOT NULL,
 part_key text NOT NULL,
 kind text NOT NULL,
 variant text NOT NULL,
 object_key text NOT NULL,
 media_type text NOT NULL,
 byte_length bigint NOT NULL CHECK(byte_length>0),
 sha256 text NOT NULL,
 width integer NOT NULL CHECK(width>0),
 height integer NOT NULL CHECK(height>0),
 producer text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(organization,version_id,part_key,kind,variant),
 -- A derivative never exists without the Blob Part it renders. Both tables
 -- are new here, so the reference reaches no existing table.
 FOREIGN KEY(organization,version_id,part_key) REFERENCES version_blob_parts(organization,version_id,part_key)
);
-- Lifecycle sweeps retain a shared derivative object while any row names it.
CREATE INDEX version_derivatives_object ON version_derivatives(organization,sha256);

-- The verified derivative and image facts a normalization produced, kept with
-- its outcome until publication copies them into the tables above. Previous
-- binaries never write it and ignore it.
ALTER TABLE normalizations ADD COLUMN media jsonb;
