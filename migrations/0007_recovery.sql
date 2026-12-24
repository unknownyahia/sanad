-- What the way back after a loss needs (docs/internals.md). cmd/platform-recover uses all of it.

BEGIN;

SET LOCAL search_path = platform;
INSERT INTO migrations (version) VALUES (7);

-- ---------------------------------------------------------------------------
-- A journal that came back from a copy
-- ---------------------------------------------------------------------------
-- A server that was restored from a copy goes on in a new timeline. Nothing else begins one here.
CREATE FUNCTION current_timeline() RETURNS integer LANGUAGE sql SET search_path = pg_catalog, pg_temp AS $$
    SELECT ('x' || left(pg_walfile_name(pg_current_wal_lsn()), 8))::bit(32)::integer
$$;

-- The newest time in the journal. The observer writes one whenever it has looked at an app, so in a copy
-- this tells how far the copy reaches. After a restore, the server knows it even better until it stops.
CREATE FUNCTION newest_entry() RETURNS timestamptz LANGUAGE sql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
    SELECT greatest(pg_last_xact_replay_timestamp(), (SELECT max(occurred_at) FROM operation_events), (SELECT max(occurred_at) FROM operator_events),
                    (SELECT max(observed_at) FROM observations))
$$;

ALTER TABLE platform_state
    ADD COLUMN timeline       integer NOT NULL DEFAULT current_timeline(), -- the one in which this journal was last opened
    ADD COLUMN restored_until timestamptz;                                 -- its newest entry, if it came back from a copy and no recovery has begun. 1970 for a
                                                                           -- new journal that has taken the place of a lost one

-- Such a journal lacks what happened after the copy, so nobody may work with it before a recovery. It
-- closes itself at the first login, whoever that is. A process that was still running when somebody
-- restored the database cannot be faster than that.
CREATE FUNCTION close_restored() RETURNS event_trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    -- While the server still reads its log, nobody can write. A session that only reads does no harm, and
    -- an UPDATE in it would fail, also one without a row, and with it the login.
    IF NOT pg_is_in_recovery() AND current_setting('transaction_read_only') = 'off' THEN
        UPDATE platform_state SET write_mode = 'recovery', mode_reason = 'the journal came back from a copy', restored_until = newest_entry(),
            timeline = current_timeline() WHERE timeline <> current_timeline();
    END IF;
END $$;
CREATE EVENT TRIGGER close_restored ON login EXECUTE FUNCTION close_restored();
ALTER EVENT TRIGGER close_restored ENABLE ALWAYS;

-- `make platform` asks this before any process starts. The other stores can also show that a recovery is
-- missing. Returns true if the journal has just been closed for that reason.
CREATE FUNCTION distrust(p_epoch text, p_forge_restored boolean) RETURNS boolean
LANGUAGE plpgsql SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE platform_state SET write_mode = 'recovery', mode_reason = CASE WHEN p_forge_restored
            THEN 'the forge came back from a copy' ELSE 'the recovery ledger has begun another epoch than the one in the journal' END
        WHERE write_mode <> 'recovery' AND (p_forge_restored OR recovery_epoch <> p_epoch);
    RETURN FOUND;
END $$;

-- One row for each recovery. The report names what was put back, and what is lost.
CREATE TABLE recoveries (
    epoch          text        PRIMARY KEY,
    reason         text        NOT NULL CHECK (reason <> ''),
    incident_at    timestamptz NOT NULL,             -- when something was lost
    journal_until  timestamptz,                      -- the same as restored_until above; null if the journal was not lost
    began_at       timestamptz NOT NULL DEFAULT now(),
    finished_at    timestamptz,
    recovery_point timestamptz,                      -- until then, nothing is missing in any store; null if another recovery took over
    report         jsonb,
    CHECK ((finished_at IS NULL) = (report IS NULL))
);
CREATE UNIQUE INDEX one_recovery_at_a_time ON recoveries ((true)) WHERE finished_at IS NULL;

-- The ledger has the new epoch already. From here on, a request that was made before the loss is known
-- by its epoch, and nothing but the recovery changes anything. If a store was lost again before an older
-- recovery had ended, this one replaces it.
CREATE FUNCTION begin_recovery(p_epoch text, p_ledger_commit text, p_reason text, p_incident timestamptz) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE recoveries SET finished_at = now(), report = jsonb_build_object('replacedBy', p_epoch) WHERE finished_at IS NULL;
    INSERT INTO recoveries (epoch, reason, incident_at, journal_until) SELECT p_epoch, p_reason, p_incident, restored_until FROM platform_state;
    UPDATE platform_state SET recovery_epoch = p_epoch, ledger_commit = p_ledger_commit, write_mode = 'recovery', mode_reason = p_reason,
        restored_until = NULL;
END $$;

-- What had begun before the loss goes on from here. New work waits until an administrator has read the
-- report and opens the platform. Returns false if no recovery has begun.
CREATE FUNCTION finish_recovery(p_report jsonb, p_point timestamptz) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE recoveries SET finished_at = now(), report = p_report, recovery_point = p_point WHERE finished_at IS NULL;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    UPDATE platform_state SET write_mode = 'restricted', mode_reason = 'The recovery has ended. Read its report before you open the platform.';
    RETURN true;
END $$;

-- ---------------------------------------------------------------------------
-- What the operator may change about an operation, and only during a recovery
-- ---------------------------------------------------------------------------
INSERT INTO operation_transitions (from_state, to_state, done_by, evidence) VALUES
    -- The forge came back from a copy without this proposal.
    ('AwaitingApproval', 'PreparingChange', '{operator}', '{main_commit}'),
    -- The journal has lost how this one ended. An app has one open operation at a time, so the merge of
    -- a later one proves that it did end.
    ('Approved', 'Superseded',              '{operator}', '{ledger_commit,replaced_by}');
UPDATE operation_transitions SET done_by = done_by || '{operator}' WHERE to_state = 'Superseded' AND from_state <> 'Approved';

-- Gives the journal back what a merge record proves. p_record comes from the recovery ledger, and
-- p_spec is the spec in Git at the merge commit. Call it in merge order, and move each operation to
-- Approved before the next. Returns
--   'restored'   if the journal had lost the operation,
--   'completed'  if it knew the operation, but not that somebody had approved it and that it was merged,
--   'known'      if nothing was missing,
--   'closed'     if the journal says that it ended without a merge. Then a person has to look.
DROP FUNCTION restore_operation(uuid, jsonb, jsonb, text);
CREATE FUNCTION restore_operation(p_tenant uuid, p_record jsonb, p_spec jsonb, p_actor text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    v_id uuid := (p_record ->> 'operation')::uuid;
    op   operations;
BEGIN
    IF (SELECT write_mode FROM platform_state) IS DISTINCT FROM 'recovery' THEN
        RAISE EXCEPTION 'operations can be rebuilt only in recovery mode'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
    SELECT * INTO op FROM operations o WHERE o.id = v_id FOR UPDATE;
    IF op.merge_commit IS NOT NULL THEN
        RETURN 'known';
    ELSIF op.closed_at IS NOT NULL THEN
        RETURN 'closed';
    END IF;
    -- A record knows people only by their number in the journal. For somebody whom the journal has
    -- lost as well, a row without a name keeps the number.
    INSERT INTO principals (id, issuer, subject, name)
        SELECT DISTINCT p::uuid, 'lost', p, 'somebody whom the journal has lost' FROM unnest(ARRAY[p_record ->> 'requester', p_record ->> 'reviewer']) p
        ON CONFLICT DO NOTHING;
    IF op.id IS NOT NULL THEN
        UPDATE operations o SET state = 'ReconciliationRequired', reason = 'merge_unresolved', version = o.version + 1, merge_claim = true,
                proposal_head = p_record ->> 'reviewed_head', reviewer = (p_record ->> 'reviewer')::uuid, policy_version = p_record ->> 'policy_version'
            WHERE o.id = v_id RETURNING o.version INTO op.version;
        INSERT INTO operation_events (operation_id, sequence, from_state, to_state, reason, actor, evidence)
            VALUES (v_id, op.version, op.state, 'ReconciliationRequired', 'merge_unresolved', p_actor, p_record);
        RETURN 'completed';
    END IF;
    -- A name goes to a new app only after the old one was archived. The journal can have lost that too.
    UPDATE applications a SET lifecycle_state = 'archived' WHERE a.tenant_id = p_tenant AND a.name = p_record ->> 'app'
        AND a.lifecycle_id <> p_record ->> 'lifecycle' AND a.lifecycle_state <> 'archived';
    INSERT INTO applications (lifecycle_id, tenant_id, name)
        SELECT p_record ->> 'lifecycle', p_tenant, p_record ->> 'app'
        WHERE NOT EXISTS (SELECT 1 FROM applications a WHERE a.lifecycle_id = p_record ->> 'lifecycle');
    INSERT INTO operations (id, tenant_id, app_name, lifecycle_id, type, state, reason, requested_by,
                            recovery_epoch, idempotency_key, intent_hash, spec, spec_fingerprint, base_release,
                            proposal_head, reviewer, policy_version, merge_claim, deadline_at, created_at)
        VALUES (v_id, p_tenant, p_record ->> 'app', p_record ->> 'lifecycle', p_record ->> 'type',
                'ReconciliationRequired', 'merge_unresolved', (p_record ->> 'requester')::uuid,
                p_record ->> 'recovery_epoch', (p_record ->> 'idempotency_key')::uuid,
                decode(p_record ->> 'intent_hash', 'hex'), p_spec, p_record ->> 'spec_fingerprint',
                p_record ->> 'base_release', p_record ->> 'reviewed_head', (p_record ->> 'reviewer')::uuid,
                p_record ->> 'policy_version', true, now(), (p_record ->> 'accepted_at')::timestamptz);
    INSERT INTO operation_events (operation_id, sequence, to_state, reason, actor, evidence)
        VALUES (v_id, 1, 'ReconciliationRequired', 'merge_unresolved', p_actor, p_record);
    RETURN 'restored';
END $$;

-- For a proposal that the restored forge does not have. The Git worker makes the same commit again once
-- the platform is open, the proposal gets a new number, and somebody has to approve it again. Returns
-- false if the operation no longer waits for an approval.
CREATE FUNCTION propose_again(p_operation uuid, p_main text, p_actor text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    IF (SELECT write_mode FROM platform_state) IS DISTINCT FROM 'recovery' THEN
        RAISE EXCEPTION 'a proposal can be made again only in recovery mode'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
    IF NOT move_operation(p_operation, 'AwaitingApproval', 'PreparingChange', NULL, p_actor, jsonb_build_object('main_commit', p_main)) THEN
        RETURN false;
    END IF;
    UPDATE operations SET proposal_number = NULL, proposal_head = NULL WHERE id = p_operation;
    UPDATE outbox SET finished_at = NULL, claimed_by = NULL, lease_expires_at = NULL, next_attempt_at = now()
        WHERE operation_id = p_operation AND kind = 'propose';
    RETURN true;
END $$;

-- ---------------------------------------------------------------------------
-- A forge that came back from a copy
-- ---------------------------------------------------------------------------
-- It gives the number of an account that it has lost to the next new one. Only number and name together
-- show whose account it is. The name is missing for an account that was linked before this migration.
ALTER TABLE forge_accounts ADD COLUMN name text;

REVOKE EXECUTE ON FUNCTION current_timeline, newest_entry, close_restored, distrust, begin_recovery, finish_recovery, restore_operation, propose_again FROM PUBLIC;
GRANT EXECUTE ON FUNCTION current_timeline, begin_recovery, finish_recovery, restore_operation, propose_again, note_outside_change TO platform_operator;
GRANT SELECT ON recoveries TO platform_api, platform_git_worker, platform_merge_service, platform_observer, platform_operator;

COMMIT;
