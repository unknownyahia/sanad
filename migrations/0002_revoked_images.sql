-- The revoked images, for those who ask the journal.
--
-- The recovery ledger decides about an image, and this table is a copy, like the list in the
-- cluster. With it, the API refuses a revoked image at once, before anybody reviews a request
-- that cannot succeed. The merge service still asks the ledger itself before every merge, so
-- a missing row costs time and nothing else.
--
-- A revocation is final. That is why nothing here takes one back.

BEGIN;

SET LOCAL search_path = platform;
INSERT INTO migrations (version) VALUES (2);

CREATE TABLE revoked_images (
    digest   text        PRIMARY KEY CHECK (digest ~ '^[0-9a-f]{64}$'),
    noted_at timestamptz NOT NULL DEFAULT now()
);

-- Returns how many of them are new.
CREATE FUNCTION note_revoked(p_digests text[]) RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
    WITH noted AS (INSERT INTO revoked_images (digest) SELECT DISTINCT unnest(p_digests) ON CONFLICT DO NOTHING RETURNING 1)
    SELECT count(*) FROM noted
$$;

-- Releases a developer may restore, newest first. The image of the release must still be allowed.
CREATE OR REPLACE VIEW rollback_targets AS
    SELECT o.tenant_id, o.app_name, o.lifecycle_id, o.release_id, o.spec, o.spec_fingerprint,
           o.merge_commit, o.closed_at AS verified_at
    FROM operations o JOIN applications a USING (lifecycle_id)
    WHERE o.state = 'Ready' AND a.lifecycle_state = 'active'
      AND o.release_id IS DISTINCT FROM a.approved_release
      AND NOT EXISTS (SELECT 1 FROM revoked_images i WHERE i.digest = split_part(o.spec ->> 'image', '@sha256:', 2))
    ORDER BY o.closed_at DESC;

REVOKE EXECUTE ON FUNCTION note_revoked FROM PUBLIC;
GRANT EXECUTE ON FUNCTION note_revoked TO platform_merge_service;
GRANT SELECT ON revoked_images TO
    platform_api, platform_git_worker, platform_merge_service, platform_observer, platform_operator;

COMMIT;
