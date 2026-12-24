-- A fair order for the jobs of the Git worker.
--
-- One tenant can ask for a lot at once. In a plain queue, everybody else would wait until all of
-- that is done. The next job is now one of the tenant that has the fewest jobs running. No
-- tenant has more than three at the same time. The worker has five places, so two stay free for
-- the others, even while the forge is slow with one repository.

BEGIN;

SET LOCAL search_path = platform;
INSERT INTO migrations (version) VALUES (3);

CREATE OR REPLACE FUNCTION claim_outbox(p_worker text, p_lease interval)
RETURNS SETOF outbox LANGUAGE sql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
    WITH running AS (
        SELECT o.tenant_id, count(*) AS jobs FROM outbox r JOIN operations o ON o.id = r.operation_id
        WHERE r.finished_at IS NULL AND r.lease_expires_at >= now() GROUP BY o.tenant_id)
    UPDATE outbox b SET
        claimed_by = p_worker, claim_version = b.claim_version + 1, attempts = b.attempts + 1,
        lease_expires_at = now() + p_lease
    WHERE b.id = (
        SELECT c.id FROM outbox c JOIN operations o ON o.id = c.operation_id LEFT JOIN running r ON r.tenant_id = o.tenant_id
        WHERE c.finished_at IS NULL AND c.next_attempt_at <= now()
          AND (c.lease_expires_at IS NULL OR c.lease_expires_at < now())
          AND COALESCE(r.jobs, 0) < 3
          AND (SELECT s.write_mode FROM platform_state s) = 'open'
        ORDER BY COALESCE(r.jobs, 0), c.next_attempt_at, c.id
        FOR UPDATE OF c SKIP LOCKED LIMIT 1)
    RETURNING b.*
$$;

COMMIT;
