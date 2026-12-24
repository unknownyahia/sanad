-- What the operator changes, and a record of it that nobody can edit.
--
-- The routes under /v1/admin call the functions of this file, and each function checks that the
-- person is an administrator. A command of the operator, or a process, can change some of the same
-- tables without them. So it is the tables that write the record, whoever changes them.

BEGIN;

SET LOCAL search_path = platform;
INSERT INTO migrations (version) VALUES (6);

-- The people who may use the routes under /v1/admin. A role in a tenant gives nobody these
-- rights, and these rights open no tenant. Only a command of the operator changes this list.
CREATE TABLE administrators (
    principal_id uuid PRIMARY KEY REFERENCES principals
);

-- ---------------------------------------------------------------------------
-- The record
-- ---------------------------------------------------------------------------
CREATE TABLE operator_events (
    number      bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind        text        NOT NULL,
    change      text        NOT NULL CHECK (change IN ('added', 'changed', 'removed')),
    tenant_id   uuid,
    person      uuid,                                       -- whom the change is about
    before      jsonb       NOT NULL,                       -- only what is different now
    after       jsonb       NOT NULL,
    actor       text        NOT NULL,                       -- a person's ID, or the login of a process or of the operator's commands
    comment     text,
    recorded_by text        NOT NULL DEFAULT session_user,
    occurred_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TRIGGER operator_events_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON operator_events
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- The values of one version of a row that the other version does not have. The columns that
-- operator_events has itself, and those that only repeat something, are left out.
CREATE FUNCTION only_in(p_row jsonb, p_other jsonb) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
    SELECT COALESCE(jsonb_object_agg(e.key, e.value), '{}') FROM jsonb_each(p_row) e
    WHERE e.value <> 'null' AND e.value IS DISTINCT FROM p_other -> e.key
      AND e.key <> ALL ('{id,tenant_id,principal_id,singleton,ledger_commit,namespace,outside_since,noted_at,requested_by}')
$$;

CREATE FUNCTION record_change() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    old_row jsonb := '{}';
    new_row jsonb := '{}';
    either  jsonb;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        old_row := to_jsonb(OLD);
    END IF;
    IF TG_OP <> 'DELETE' THEN
        new_row := to_jsonb(NEW);
    END IF;
    either := old_row || new_row;
    INSERT INTO operator_events (kind, change, tenant_id, person, before, after, actor, comment) VALUES (
        TG_ARGV[0], CASE TG_OP WHEN 'INSERT' THEN 'added' WHEN 'UPDATE' THEN 'changed' ELSE 'removed' END,
        (either ->> CASE WHEN TG_TABLE_NAME = 'tenants' THEN 'id' ELSE 'tenant_id' END)::uuid, (either ->> 'principal_id')::uuid,
        only_in(old_row, new_row), only_in(new_row, old_row),
        COALESCE(NULLIF(current_setting('sanad.actor', true), ''), session_user), NULLIF(current_setting('sanad.comment', true), ''));
    RETURN NULL;
END $$;

-- Says for the rest of the transaction who is acting, and why. Only the functions below call it.
CREATE FUNCTION act_as(p_actor uuid, p_comment text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM administrators a WHERE a.principal_id = p_actor) THEN
        RAISE EXCEPTION '% is no administrator', p_actor USING ERRCODE = 'insufficient_privilege';
    END IF;
    PERFORM set_config('sanad.actor', p_actor::text, true), set_config('sanad.comment', COALESCE(p_comment, ''), true);
END $$;

-- ---------------------------------------------------------------------------
-- Stopping and reopening
-- ---------------------------------------------------------------------------
-- Somebody who may change main of one tenant for a while, past the merge service. The forge knows
-- no right with an end, so a command gives it and takes it back (docs/internals.md).
CREATE TABLE emergency_access (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    uuid        NOT NULL REFERENCES tenants,
    principal_id uuid        NOT NULL REFERENCES principals,
    reason       text        NOT NULL CHECK (reason <> ''),
    given_at     timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    ended_at     timestamptz,
    CHECK (expires_at > given_at AND expires_at <= given_at + interval '4 hours')
);

CREATE UNIQUE INDEX one_emergency_access_per_tenant ON emergency_access (tenant_id) WHERE ended_at IS NULL;

-- What has to be settled before new work may begin. While main of a tenant holds something that
-- the platform did not merge, a new release would undo it without anybody noticing.
CREATE VIEW open_obstacles AS
    SELECT 'outside_change' AS kind, t.name AS tenant, t.outside_since AS since, NULL::text AS person, NULL::timestamptz AS expires_at
        FROM tenants t WHERE t.outside_commit IS NOT NULL
    UNION ALL
    SELECT 'emergency_access', t.name, a.given_at, COALESCE(p.name, p.id::text), a.expires_at
        FROM emergency_access a JOIN tenants t ON t.id = a.tenant_id JOIN principals p ON p.id = a.principal_id WHERE a.ended_at IS NULL;

-- Returns 'done', 'recovery' or 'obstacles'. Only the recovery runbook leaves the mode recovery.
CREATE FUNCTION set_write_mode(p_mode text, p_actor uuid, p_comment text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    before text;
BEGIN
    PERFORM act_as(p_actor, p_comment);
    IF p_mode NOT IN ('open', 'restricted') THEN
        RAISE EXCEPTION 'nobody can ask for the mode %', p_mode USING ERRCODE = 'check_violation';
    END IF;
    SELECT write_mode INTO STRICT before FROM platform_state FOR UPDATE;
    IF before = 'recovery' THEN
        RETURN 'recovery';
    END IF;
    IF p_mode = 'open' AND EXISTS (SELECT 1 FROM open_obstacles) THEN
        RETURN 'obstacles';
    END IF;
    UPDATE platform_state SET write_mode = p_mode, mode_reason = p_comment
        WHERE (write_mode, mode_reason) IS DISTINCT FROM (p_mode, p_comment);
    RETURN 'done';
END $$;

-- Returns 'given', 'not_restricted' or 'given_before'.
CREATE FUNCTION give_emergency_access(p_tenant uuid, p_person uuid, p_reason text, p_lasts interval) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    -- With the lock, nobody can open the platform between this look and the new row.
    IF (SELECT write_mode FROM platform_state FOR UPDATE) <> 'restricted' THEN
        RETURN 'not_restricted';
    END IF;
    INSERT INTO emergency_access (tenant_id, principal_id, reason, expires_at) VALUES (p_tenant, p_person, p_reason, now() + p_lasts);
    RETURN 'given';
EXCEPTION WHEN unique_violation THEN
    RETURN 'given_before';
END $$;

-- Call it when the forge has taken the right back. Returns false if there is none.
CREATE FUNCTION end_emergency_access(p_tenant uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE emergency_access SET ended_at = now() WHERE tenant_id = p_tenant AND ended_at IS NULL;
    RETURN FOUND;
END $$;

-- ---------------------------------------------------------------------------
-- Tenants and quotas
-- ---------------------------------------------------------------------------
-- A tenant's name is also the name of its namespace, and these belong to somebody else.
ALTER TABLE tenants
    ADD CONSTRAINT namespace_is_free CHECK (namespace !~ '^(default|argocd|platform-system|local-path-storage|kube-.*)$'),
    -- False while the cluster still has the quota from before.
    ADD COLUMN quota_in_force boolean NOT NULL DEFAULT true;

-- Writes down that somebody wants this tenant. Only the operator's command `make tenant` can set it
-- up, because no process holds the rights for that. Returns 'created', 'same' or 'different'.
CREATE FUNCTION register_tenant(p_name text, p_repository text, p_pods integer, p_millicores integer, p_mebibytes integer, p_actor uuid)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    PERFORM act_as(p_actor, NULL);
    INSERT INTO tenants (name, namespace, repository, reason, quota_pods, quota_cpu_millicores, quota_memory_mebibytes)
        VALUES (p_name, p_name, p_repository, 'It waits for the command make tenant, with a file that names its people.', p_pods, p_millicores, p_mebibytes)
        ON CONFLICT (name) DO NOTHING;
    IF FOUND THEN
        RETURN 'created';
    END IF;
    RETURN CASE WHEN EXISTS (SELECT 1 FROM tenants WHERE name = p_name
        AND (quota_pods, quota_cpu_millicores, quota_memory_mebibytes) = (p_pods, p_millicores, p_mebibytes)) THEN 'same' ELSE 'different' END;
END $$;

-- New requests are compared with the numbers in the journal at once. The merge service brings them
-- into the cluster and then calls quota_reached. Returns false if there is no such tenant.
CREATE FUNCTION set_quota(p_tenant text, p_pods integer, p_millicores integer, p_mebibytes integer, p_actor uuid)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    PERFORM act_as(p_actor, NULL);
    UPDATE tenants SET quota_pods = p_pods, quota_cpu_millicores = p_millicores, quota_memory_mebibytes = p_mebibytes, quota_in_force = false
        WHERE name = p_tenant AND (quota_pods, quota_cpu_millicores, quota_memory_mebibytes) IS DISTINCT FROM (p_pods, p_millicores, p_mebibytes);
    RETURN FOUND OR EXISTS (SELECT 1 FROM tenants WHERE name = p_tenant);
END $$;

-- Returns false if somebody has set other numbers in the meantime. Those are not in the cluster yet.
CREATE FUNCTION quota_reached(p_tenant uuid, p_pods integer, p_millicores integer, p_mebibytes integer)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE tenants SET quota_in_force = true WHERE id = p_tenant AND NOT quota_in_force
        AND (quota_pods, quota_cpu_millicores, quota_memory_mebibytes) = (p_pods, p_millicores, p_mebibytes);
    RETURN FOUND;
END $$;

-- ---------------------------------------------------------------------------
-- Revocations
--
-- An administrator only asks for one. From then on the API refuses the image. The merge service
-- writes it into the ledger and then into the cluster's list, and only then is it in force for
-- the Pods. A row that comes from the ledger is in force already.
-- ---------------------------------------------------------------------------
ALTER TABLE revoked_images
    ADD COLUMN reason       text,
    ADD COLUMN requested_by uuid REFERENCES principals,
    ADD COLUMN in_force_at  timestamptz;
UPDATE revoked_images SET in_force_at = noted_at;

-- Returns false if the image is revoked already, or somebody has asked for it before.
CREATE FUNCTION request_revocation(p_digest text, p_actor uuid, p_comment text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    PERFORM act_as(p_actor, p_comment);
    INSERT INTO revoked_images (digest, reason, requested_by) VALUES (p_digest, p_comment, p_actor) ON CONFLICT DO NOTHING;
    RETURN FOUND;
END $$;

-- Takes revocations that are in force. Returns how many of them the journal did not know as such.
CREATE OR REPLACE FUNCTION note_revoked(p_digests text[]) RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
    WITH noted AS (
        INSERT INTO revoked_images AS i (digest, in_force_at) SELECT DISTINCT unnest(p_digests), now()
        ON CONFLICT (digest) DO UPDATE SET in_force_at = EXCLUDED.in_force_at WHERE i.in_force_at IS NULL
        RETURNING 1)
    SELECT count(*) FROM noted
$$;

-- ---------------------------------------------------------------------------
-- What leaves a record
-- ---------------------------------------------------------------------------
CREATE TRIGGER recorded AFTER INSERT ON platform_state FOR EACH ROW EXECUTE FUNCTION record_change('platform');
-- The ledger's position changes with every merge, and operation_events has that already.
CREATE TRIGGER recorded_change AFTER UPDATE ON platform_state FOR EACH ROW
    WHEN ((OLD.write_mode, OLD.mode_reason, OLD.recovery_epoch, OLD.idempotency_window, OLD.review_window, OLD.rollout_window, OLD.freshness)
          IS DISTINCT FROM (NEW.write_mode, NEW.mode_reason, NEW.recovery_epoch, NEW.idempotency_window, NEW.review_window, NEW.rollout_window, NEW.freshness))
    EXECUTE FUNCTION record_change('platform');
CREATE TRIGGER recorded AFTER INSERT OR DELETE ON tenants FOR EACH ROW EXECUTE FUNCTION record_change('tenant');
CREATE TRIGGER recorded_change AFTER UPDATE ON tenants FOR EACH ROW WHEN (OLD.* IS DISTINCT FROM NEW.*) EXECUTE FUNCTION record_change('tenant');
CREATE TRIGGER recorded AFTER INSERT OR UPDATE OR DELETE ON memberships FOR EACH ROW EXECUTE FUNCTION record_change('role');
CREATE TRIGGER recorded AFTER INSERT OR UPDATE OR DELETE ON forge_accounts FOR EACH ROW EXECUTE FUNCTION record_change('forge_account');
CREATE TRIGGER recorded AFTER INSERT OR UPDATE OR DELETE ON administrators FOR EACH ROW EXECUTE FUNCTION record_change('administrator');
CREATE TRIGGER recorded AFTER INSERT OR UPDATE OR DELETE ON revoked_images FOR EACH ROW EXECUTE FUNCTION record_change('image');
CREATE TRIGGER recorded AFTER INSERT OR UPDATE OR DELETE ON emergency_access FOR EACH ROW EXECUTE FUNCTION record_change('emergency_access');

REVOKE EXECUTE ON FUNCTION only_in, record_change, act_as, set_write_mode, give_emergency_access, end_emergency_access, register_tenant,
    set_quota, quota_reached, request_revocation FROM PUBLIC;
GRANT EXECUTE ON FUNCTION set_write_mode, register_tenant, set_quota, request_revocation TO platform_api;
GRANT EXECUTE ON FUNCTION quota_reached TO platform_merge_service;
GRANT EXECUTE ON FUNCTION give_emergency_access, end_emergency_access TO platform_operator;
GRANT SELECT ON administrators, operator_events, emergency_access, open_obstacles TO platform_api, platform_observer, platform_operator;
GRANT INSERT, DELETE ON administrators TO platform_operator;

COMMIT;
