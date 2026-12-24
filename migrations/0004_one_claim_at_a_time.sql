-- A tenant never gets a fourth job.
--
-- Two workers can ask for a job at the same moment. Each of them counted the running jobs
-- before the other one had committed its own, so together they could exceed the three that
-- 0003 allows. Now they count and claim one after the other.

BEGIN;

SET LOCAL search_path = platform;
INSERT INTO migrations (version) VALUES (4);

CREATE OR REPLACE FUNCTION claim_outbox(p_worker text, p_lease interval)
RETURNS SETOF outbox LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    -- Held until the claim is committed. The next statement begins after that, so it sees every
    -- claim before its own.
    PERFORM pg_advisory_xact_lock(hashtextextended('claim_outbox', 0));
    RETURN QUERY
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
    RETURNING b.*;
END $$;

COMMIT;
