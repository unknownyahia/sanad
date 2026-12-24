-- What the monitoring has to know.

BEGIN;

SET LOCAL search_path = platform;
INSERT INTO migrations (version) VALUES (5);

-- How long somebody has been holding the audit trail back: the age in seconds of the oldest open
-- transaction that has written something, or 0.
--
-- The view audit_trail shows an event once every transaction that began before it has ended.
-- That counts for all databases of the server. So a session that has written something
-- anywhere and never ends its transaction hides every newer event from everybody, and nothing
-- says so. The server ends such a session after a minute (idle_in_transaction_session_timeout
-- in compose.yaml). But a session can switch that off for itself, and a statement that runs on
-- and on is not idle. An alert watches this number instead.
--
-- A transaction that only reads has no number, and nobody waits for it. The function runs with
-- its owner's rights, because a process cannot see the sessions of others.
CREATE FUNCTION oldest_write_transaction() RETURNS double precision
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
    SELECT COALESCE(max(extract(epoch FROM clock_timestamp() - xact_start)), 0)::double precision
    FROM pg_stat_activity WHERE backend_xid IS NOT NULL AND pid <> pg_backend_pid()
$$;

-- What main holds while it is not what the platform merged last, and since when. Only the merge
-- service looks at that, and nothing merges in this repository meanwhile. The operator has to
-- see it without a request that waits, and before opening the platform again.
ALTER TABLE tenants
    ADD COLUMN outside_commit text CHECK (outside_commit ~ '^[0-9a-f]{40}$'),
    ADD COLUMN outside_since  timestamptz,
    ADD CONSTRAINT outside_change_has_a_time CHECK ((outside_commit IS NULL) = (outside_since IS NULL));

-- Without a commit, main is as it should be again. Returns false if the journal knows that already.
CREATE FUNCTION note_outside_change(p_tenant uuid, p_commit text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE tenants SET outside_commit = p_commit, outside_since = CASE WHEN p_commit IS NOT NULL THEN COALESCE(outside_since, now()) END
        WHERE id = p_tenant AND outside_commit IS DISTINCT FROM p_commit;
    RETURN FOUND;
END $$;

REVOKE EXECUTE ON FUNCTION oldest_write_transaction, note_outside_change FROM PUBLIC;
GRANT EXECUTE ON FUNCTION oldest_write_transaction TO platform_observer, platform_operator;
GRANT EXECUTE ON FUNCTION note_outside_change TO platform_merge_service;

COMMIT;
