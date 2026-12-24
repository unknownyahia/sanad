-- Operation journal. docs/design.md explains the states. Written for PostgreSQL 18.
--
-- `make database` runs every file of this folder that the database does not have yet, in the
-- order of their numbers. Each one is a transaction and adds its number to platform.migrations.
-- A file that has been released is never changed. A later one changes what it did.
--
-- The database enforces these rules whatever the Go code does:
--   one open operation per tenant and app        one_open_operation_per_app
--   one merge at a time per tenant repository    one_merge_per_repository
--   a requester is never the recorded reviewer   reviewer_is_not_requester
--   a withdrawal and a merge cannot both win     start_merge, close_before_merge
--   a lost merge response blocks later merges    merge_claim_matches_state
--   no undocumented state change                 operation_transitions, guard_operation
--   each process makes only its own changes      done_by, and the grants at the end
--   an app name is reserved until it is archived app_name_in_use
--   audit events are append-only                 forbid_change

BEGIN;

CREATE SCHEMA platform;
SET LOCAL search_path = platform;

CREATE TABLE migrations (
    version    integer     PRIMARY KEY,
    applied_at timestamptz NOT NULL DEFAULT now()
);
INSERT INTO migrations (version) VALUES (1);

-- One role per process. Create a login for each process and make it a member of its
-- role alone. The grants are at the end of this file.
DO $$
DECLARE
    process text;
BEGIN
    FOREACH process IN ARRAY ARRAY['api', 'git_worker', 'merge_service', 'observer', 'operator'] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'platform_' || process) THEN
            EXECUTE format('CREATE ROLE %I NOLOGIN', 'platform_' || process);
        END IF;
    END LOOP;
END $$;

-- ---------------------------------------------------------------------------
-- Platform settings. One row, loaded from the recovery ledger at start-up.
-- docs/design.md has the reasons for the four periods.
-- ---------------------------------------------------------------------------
CREATE TABLE platform_state (
    singleton          boolean     PRIMARY KEY DEFAULT true CHECK (singleton),
    recovery_epoch     text        NOT NULL CHECK (recovery_epoch ~ '^[1-9][0-9]*-[0-9a-f]{32}$'),
    ledger_commit      text        NOT NULL,           -- the last ledger position relied on
    write_mode         text        NOT NULL DEFAULT 'restricted'
                                   CHECK (write_mode IN ('open', 'restricted', 'recovery')),
    mode_reason        text,                           -- why the write mode was changed last
    idempotency_window interval    NOT NULL DEFAULT '7 days',
    review_window      interval    NOT NULL DEFAULT '72 hours',
    rollout_window     interval    NOT NULL DEFAULT '15 minutes',
    freshness          interval    NOT NULL DEFAULT '30 seconds'      -- older observations count as Unknown
);

-- ---------------------------------------------------------------------------
-- Identity and tenancy
-- ---------------------------------------------------------------------------
CREATE TABLE principals (
    id      uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    issuer  text NOT NULL,
    subject text NOT NULL,
    name    text,                              -- shown to people, never used for a decision
    UNIQUE (issuer, subject)
);

-- One person may hold several forge accounts. All of them map to one principal,
-- so a second account cannot approve its owner's request.
CREATE TABLE forge_accounts (
    forge_user_id bigint PRIMARY KEY,
    principal_id  uuid   NOT NULL REFERENCES principals
);

CREATE TABLE tenants (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name       text NOT NULL UNIQUE CHECK (name ~ '^[a-z]([-a-z0-9]{0,38}[a-z0-9])?$'),
    namespace  text NOT NULL UNIQUE,
    repository text NOT NULL UNIQUE,
    -- The repository's first commit, which holds only apps/README.md. Every create starts from
    -- it, so without it no proposal can be built or checked.
    first_commit text CHECK (first_commit ~ '^[0-9a-f]{40}$'),
    status     text NOT NULL DEFAULT 'Provisioning' CHECK (status IN ('Provisioning', 'Active', 'Failed')),
    reason     text,
    CONSTRAINT active_tenant_has_first_commit CHECK (status <> 'Active' OR first_commit IS NOT NULL),
    -- The same numbers as the ResourceQuota in tenant.yaml. Previews use them.
    quota_pods             integer NOT NULL DEFAULT 30   CHECK (quota_pods >= 1),
    quota_cpu_millicores   integer NOT NULL DEFAULT 4000 CHECK (quota_cpu_millicores >= 100),
    quota_memory_mebibytes integer NOT NULL DEFAULT 8192 CHECK (quota_memory_mebibytes >= 128)
);

CREATE TABLE memberships (
    tenant_id    uuid NOT NULL REFERENCES tenants,
    principal_id uuid NOT NULL REFERENCES principals,
    role         text NOT NULL CHECK (role IN ('developer', 'maintainer', 'auditor')),
    PRIMARY KEY (tenant_id, principal_id, role)
);

-- ---------------------------------------------------------------------------
-- Applications. One row per lifecycle, so a reused name gets a new row.
-- ---------------------------------------------------------------------------
CREATE TABLE applications (
    lifecycle_id     text PRIMARY KEY,                 -- 'lc-' + ID of the create operation
    tenant_id        uuid NOT NULL REFERENCES tenants,
    name             text NOT NULL CHECK (name ~ '^[a-z]([-a-z0-9]{0,38}[a-z0-9])?$'),
    lifecycle_state  text NOT NULL DEFAULT 'pending'
                     CHECK (lifecycle_state IN ('pending', 'active', 'retired', 'archived')),
    approved_release text,                             -- release now on main
    verified_release text                              -- newest release that reached Ready
);

CREATE UNIQUE INDEX app_name_in_use ON applications (tenant_id, name)
    WHERE lifecycle_state <> 'archived';

CREATE FUNCTION guard_lifecycle() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    steps constant text[] := ARRAY['pending', 'active', 'retired', 'archived'];
BEGIN
    IF array_position(steps, NEW.lifecycle_state) < array_position(steps, OLD.lifecycle_state) THEN
        RAISE EXCEPTION 'lifecycle % cannot go back from % to %',
            OLD.lifecycle_id, OLD.lifecycle_state, NEW.lifecycle_state
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER lifecycle_moves_forward BEFORE UPDATE OF lifecycle_state ON applications
    FOR EACH ROW EXECUTE FUNCTION guard_lifecycle();

-- The newest observation of each app. It is only a cache of what the cluster shows, so
-- losing it costs nothing. Read it through the view application_status.
CREATE TABLE observations (
    lifecycle_id       text        PRIMARY KEY REFERENCES applications,
    status             text        NOT NULL
                       CHECK (status IN ('Ready', 'Progressing', 'Degraded', 'Blocked', 'Unknown', 'Deleted')),
    last_known         text        CHECK (last_known <> 'Unknown'),
    reason             text,
    serving_release    text,
    argo_revision      text,
    replicas_desired   integer,
    replicas_available integer,
    observed_at        timestamptz NOT NULL
);

-- ---------------------------------------------------------------------------
-- States and transitions. docs/design.md, this table and the API enum must agree;
-- tests/check_contracts.py compares them.
-- ---------------------------------------------------------------------------
CREATE TABLE operation_states (
    name  text PRIMARY KEY,
    phase text NOT NULL CHECK (phase IN ('before_merge', 'merging', 'after_merge', 'closed'))
);

INSERT INTO operation_states (name, phase) VALUES
    ('Accepted',               'before_merge'),
    ('PreparingChange',        'before_merge'),
    ('AwaitingApproval',       'before_merge'),
    ('Merging',                'merging'),
    ('ReconciliationRequired', 'merging'),
    ('Approved',               'after_merge'),
    ('Syncing',                'after_merge'),
    ('Progressing',            'after_merge'),
    ('Blocked',                'after_merge'),
    ('ObservationUnknown',     'after_merge'),
    ('Ready',                  'closed'),
    ('Deleted',                'closed'),
    ('Archived',               'closed'),
    ('Rejected',               'closed'),
    ('Cancelled',              'closed'),
    ('Conflict',               'closed'),
    ('Failed',                 'closed'),
    ('Degraded',               'closed'),
    ('Superseded',             'closed');

-- done_by names the processes that may make the change. evidence lists the keys that
-- the caller must supply with it.
CREATE TABLE operation_transitions (
    from_state text   NOT NULL REFERENCES operation_states,
    to_state   text   NOT NULL REFERENCES operation_states,
    done_by    text[] NOT NULL,
    evidence   text[] NOT NULL,
    PRIMARY KEY (from_state, to_state)
);

INSERT INTO operation_transitions (from_state, to_state, done_by, evidence) VALUES
    -- The api process withdraws, and the observer closes what passed its deadline.
    -- The operator changes a state only in the recovery runbook.
    ('Accepted', 'PreparingChange',        '{git_worker}',    '{}'),
    ('Accepted', 'Cancelled',              '{api,observer}',  '{}'),
    ('Accepted', 'ReconciliationRequired', '{operator}',      '{main_commit}'),

    ('PreparingChange', 'AwaitingApproval',       '{git_worker}',   '{proposal_number,proposal_head}'),
    ('PreparingChange', 'Cancelled',              '{api,observer}', '{}'),
    ('PreparingChange', 'Conflict',               '{git_worker}',   '{}'),
    ('PreparingChange', 'Failed',                 '{git_worker}',   '{}'),
    ('PreparingChange', 'ReconciliationRequired', '{operator}',     '{main_commit}'),

    ('AwaitingApproval', 'Merging',                '{merge_service}', '{reviewer,reviewed_head,merge_base,policy_version}'),
    ('AwaitingApproval', 'Rejected',               '{merge_service}', '{}'),
    ('AwaitingApproval', 'Cancelled',              '{api,observer}',  '{}'),
    ('AwaitingApproval', 'Conflict',               '{merge_service}', '{}'),
    ('AwaitingApproval', 'Failed',                 '{merge_service}', '{}'),
    ('AwaitingApproval', 'ReconciliationRequired', '{operator}',      '{main_commit}'),

    ('Merging', 'Approved',               '{merge_service}', '{merge_commit,merge_tree}'),
    ('Merging', 'AwaitingApproval',       '{merge_service}', '{}'),
    ('Merging', 'Conflict',               '{merge_service}', '{}'),
    ('Merging', 'ReconciliationRequired', '{merge_service,operator}', '{}'),

    -- main_commit is the tip of main read after no merge could still be running.
    ('ReconciliationRequired', 'Approved',         '{merge_service,operator}', '{merge_commit,merge_tree}'),
    ('ReconciliationRequired', 'AwaitingApproval', '{merge_service,operator}', '{main_commit}'),
    ('ReconciliationRequired', 'Cancelled',        '{merge_service,operator}', '{main_commit}'),
    ('ReconciliationRequired', 'Rejected',         '{merge_service,operator}', '{main_commit}'),
    ('ReconciliationRequired', 'Conflict',         '{merge_service,operator}', '{main_commit}'),
    ('ReconciliationRequired', 'Failed',           '{merge_service,operator}', '{main_commit}'),

    ('Approved', 'Syncing', '{merge_service}', '{ledger_commit}'),

    ('Syncing', 'Progressing',        '{observer}', '{argo_revision}'),
    ('Syncing', 'Blocked',            '{observer}', '{}'),
    ('Syncing', 'ObservationUnknown', '{observer}', '{}'),
    ('Syncing', 'Failed',             '{observer}', '{argo_result,workload}'),
    ('Syncing', 'Superseded',         '{observer}', '{replaced_by}'),

    ('Progressing', 'Ready',              '{observer}',      '{argo_revision,app_uid,replica_set_uid,replicas}'),
    ('Progressing', 'Deleted',            '{observer}',      '{argo_revision,app_uid,ledger_commit}'),
    ('Progressing', 'Archived',           '{merge_service}', '{argo_revision,app_uid,ledger_commit}'),
    ('Progressing', 'Degraded',           '{observer}',      '{argo_result,workload}'),
    ('Progressing', 'Blocked',            '{observer}',      '{}'),
    ('Progressing', 'ObservationUnknown', '{observer}',      '{}'),
    ('Progressing', 'Failed',             '{observer}',      '{argo_result,workload}'),
    ('Progressing', 'Superseded',         '{observer}',      '{replaced_by}'),

    ('Blocked', 'Syncing',            '{observer}', '{}'),
    ('Blocked', 'Progressing',        '{observer}', '{argo_revision}'),
    ('Blocked', 'ObservationUnknown', '{observer}', '{}'),
    ('Blocked', 'Failed',             '{observer}', '{argo_result,workload}'),
    ('Blocked', 'Degraded',           '{observer}', '{argo_result,workload}'),
    ('Blocked', 'Superseded',         '{observer}', '{replaced_by}'),

    ('ObservationUnknown', 'Syncing',     '{observer}', '{}'),
    ('ObservationUnknown', 'Progressing', '{observer}', '{argo_revision}'),
    ('ObservationUnknown', 'Blocked',     '{observer}', '{}'),
    ('ObservationUnknown', 'Failed',      '{observer}', '{argo_result,workload}'),
    ('ObservationUnknown', 'Degraded',    '{observer}', '{argo_result,workload}'),
    ('ObservationUnknown', 'Superseded',  '{observer}', '{replaced_by}');

-- ---------------------------------------------------------------------------
-- Operations. The release ID is the operation's own ID with a prefix.
-- ---------------------------------------------------------------------------
CREATE TABLE operations (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    release_id       text        NOT NULL UNIQUE GENERATED ALWAYS AS ('rel-' || id::text) STORED,
    tenant_id        uuid        NOT NULL REFERENCES tenants,
    app_name         text        NOT NULL,
    lifecycle_id     text        NOT NULL REFERENCES applications,
    type             text        NOT NULL
                     CHECK (type IN ('create', 'update', 'rollback', 'decommission', 'archive')),
    state            text        NOT NULL DEFAULT 'Accepted' REFERENCES operation_states,
    reason           text,
    version          bigint      NOT NULL DEFAULT 1,

    requested_by     uuid        NOT NULL REFERENCES principals,
    recovery_epoch   text        NOT NULL,
    idempotency_key  uuid        NOT NULL,
    intent_hash      bytea       NOT NULL,
    spec             jsonb,                            -- normalized; null for archive
    spec_fingerprint text,
    base_release     text,                             -- null for create

    proposal_number  bigint,
    proposal_head    text,
    reviewer         uuid        REFERENCES principals,
    policy_version   text        NOT NULL,
    merge_claim      boolean     NOT NULL DEFAULT false,
    merge_started_at timestamptz,
    merge_base       text,
    merge_commit     text,

    deadline_at      timestamptz NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    closed_at        timestamptz,

    CONSTRAINT reviewer_is_not_requester CHECK (reviewer IS DISTINCT FROM requested_by),
    CONSTRAINT merge_claim_has_reviewer CHECK (NOT merge_claim OR reviewer IS NOT NULL),
    CONSTRAINT merge_claim_matches_state
        CHECK (CASE state WHEN 'Merging' THEN merge_claim
                          WHEN 'ReconciliationRequired' THEN true
                          ELSE NOT merge_claim END)
);

CREATE UNIQUE INDEX one_open_operation_per_app ON operations (tenant_id, app_name) WHERE closed_at IS NULL;
CREATE UNIQUE INDEX one_merge_per_repository ON operations (tenant_id) WHERE merge_claim;
CREATE UNIQUE INDEX idempotency_scope ON operations (tenant_id, requested_by, type, idempotency_key);
CREATE INDEX operations_due ON operations (deadline_at) WHERE closed_at IS NULL;
CREATE INDEX operations_history ON operations (tenant_id, app_name, created_at DESC);

CREATE FUNCTION guard_operation() RETURNS trigger LANGUAGE plpgsql SET search_path = platform, pg_temp AS $$
BEGIN
    IF (NEW.tenant_id, NEW.app_name, NEW.lifecycle_id, NEW.type, NEW.requested_by, NEW.recovery_epoch,
        NEW.idempotency_key, NEW.intent_hash, NEW.spec, NEW.spec_fingerprint, NEW.base_release)
       IS DISTINCT FROM
       (OLD.tenant_id, OLD.app_name, OLD.lifecycle_id, OLD.type, OLD.requested_by, OLD.recovery_epoch,
        OLD.idempotency_key, OLD.intent_hash, OLD.spec, OLD.spec_fingerprint, OLD.base_release) THEN
        RAISE EXCEPTION 'the accepted request of operation % cannot change', OLD.id
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state <> OLD.state AND NOT EXISTS (
        SELECT 1 FROM operation_transitions t WHERE t.from_state = OLD.state AND t.to_state = NEW.state) THEN
        RAISE EXCEPTION 'operation % cannot go from % to %', OLD.id, OLD.state, NEW.state
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER operation_changes_are_legal BEFORE UPDATE ON operations
    FOR EACH ROW EXECUTE FUNCTION guard_operation();

-- Audit trail. sequence equals operations.version after the change. actor is the person
-- or process that the caller names, and recorded_by is the login that really wrote it.
CREATE TABLE operation_events (
    operation_id uuid        NOT NULL REFERENCES operations,
    sequence     bigint      NOT NULL,
    from_state   text,
    to_state     text        NOT NULL,
    reason       text,
    actor        text        NOT NULL,
    recorded_by  text        NOT NULL DEFAULT session_user,
    evidence     jsonb       NOT NULL DEFAULT '{}',
    occurred_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    -- The order across operations. A clock can be set back, so occurred_at does not tell it.
    number       bigint      GENERATED ALWAYS AS IDENTITY UNIQUE,
    transaction  xid8        NOT NULL DEFAULT pg_current_xact_id(),   -- see audit_trail
    PRIMARY KEY (operation_id, sequence)
);

CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME USING ERRCODE = 'insufficient_privilege';
END $$;

CREATE TRIGGER operation_events_append_only BEFORE UPDATE OR DELETE OR TRUNCATE ON operation_events
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- Work for the Git worker. claim_version fences a worker that outlived its lease.
CREATE TABLE outbox (
    id               bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    operation_id     uuid        NOT NULL REFERENCES operations,
    kind             text        NOT NULL CHECK (kind IN ('propose', 'close_proposal')),
    attempts         integer     NOT NULL DEFAULT 0,
    next_attempt_at  timestamptz NOT NULL DEFAULT now(),
    claim_version    bigint      NOT NULL DEFAULT 0,
    claimed_by       text,
    lease_expires_at timestamptz,
    finished_at      timestamptz,
    UNIQUE (operation_id, kind)
);

CREATE INDEX outbox_due ON outbox (next_attempt_at) WHERE finished_at IS NULL;

-- ---------------------------------------------------------------------------
-- move_operation: the only way to change a state. One transaction writes the
-- outcome, the audit event and every side effect. Closing an operation releases
-- the app reservation, because the reservation is the partial unique index.
-- Returns false when the operation is no longer in p_from.
--
-- This function and the ones below run with the owner's rights, so no process needs to
-- write a table itself. session_user is still the caller's own login.
-- ---------------------------------------------------------------------------
CREATE FUNCTION move_operation(
    p_operation uuid, p_from text, p_to text, p_reason text, p_actor text, p_evidence jsonb DEFAULT '{}'
) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    needed  text[];
    owners  text[];
    used    jsonb;
    closing boolean;
    op      operations;
BEGIN
    SELECT t.evidence, t.done_by INTO needed, owners FROM operation_transitions t
        WHERE t.from_state = p_from AND t.to_state = p_to;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % cannot go from % to %', p_operation, p_from, p_to
            USING ERRCODE = 'check_violation';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM unnest(owners) o WHERE pg_has_role(session_user, 'platform_' || o, 'MEMBER')) THEN
        RAISE EXCEPTION '% to % is done by %, not by %', p_from, p_to, owners, session_user
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF NOT p_evidence ?& needed THEN
        RAISE EXCEPTION '% to % needs evidence %', p_from, p_to, needed USING ERRCODE = 'check_violation';
    END IF;
    SELECT s.phase = 'closed' INTO closing FROM operation_states s WHERE s.name = p_to;

    -- Drop keys this transition does not use, so stray evidence cannot set a column.
    SELECT COALESCE(jsonb_object_agg(e.key, e.value), '{}') INTO used
        FROM jsonb_each(p_evidence) e WHERE e.key = ANY (needed);

    UPDATE operations o SET
        state            = p_to,
        reason           = p_reason,
        version          = o.version + 1,
        closed_at        = CASE WHEN closing THEN now() END,
        proposal_number  = COALESCE((used ->> 'proposal_number')::bigint, o.proposal_number),
        proposal_head    = COALESCE(used ->> 'proposal_head', o.proposal_head),
        reviewer         = COALESCE((used ->> 'reviewer')::uuid, o.reviewer),
        policy_version   = COALESCE(used ->> 'policy_version', o.policy_version),
        merge_base       = COALESCE(used ->> 'merge_base', o.merge_base),
        merge_commit     = COALESCE(used ->> 'merge_commit', o.merge_commit),
        merge_started_at = CASE WHEN p_to = 'Merging' THEN now() ELSE o.merge_started_at END,
        -- A lost merge response keeps the claim. Every other exit gives it back.
        merge_claim      = p_to = 'Merging' OR (p_from = 'Merging' AND p_to = 'ReconciliationRequired'),
        deadline_at      = CASE WHEN p_to = 'Approved'
                                THEN now() + (SELECT rollout_window FROM platform_state)
                                ELSE o.deadline_at END
    WHERE o.id = p_operation AND o.state = p_from
    RETURNING o.* INTO op;
    IF NOT FOUND THEN
        RETURN false;
    END IF;

    INSERT INTO operation_events (operation_id, sequence, from_state, to_state, reason, actor, evidence)
        VALUES (op.id, op.version, p_from, p_to, p_reason, p_actor, p_evidence);

    IF p_to = 'Approved' THEN
        UPDATE applications a SET
            approved_release = CASE WHEN op.type = 'archive' THEN a.approved_release ELSE op.release_id END,
            lifecycle_state  = CASE op.type WHEN 'create' THEN 'active'
                                            WHEN 'decommission' THEN 'retired'
                                            ELSE a.lifecycle_state END
        WHERE a.lifecycle_id = op.lifecycle_id;
    ELSIF p_from = 'Approved' THEN
        -- The merge service has just appended this merge to the recovery ledger.
        UPDATE platform_state SET ledger_commit = used ->> 'ledger_commit';
    ELSIF p_to = 'Ready' THEN
        UPDATE applications a SET verified_release = op.release_id WHERE a.lifecycle_id = op.lifecycle_id;
    ELSIF p_to = 'Archived' THEN
        UPDATE applications a SET lifecycle_state = 'archived' WHERE a.lifecycle_id = op.lifecycle_id;
    ELSIF closing AND op.merge_commit IS NULL THEN
        -- Nothing merged. A create that never landed frees its name.
        UPDATE applications a SET lifecycle_state = 'archived'
            WHERE a.lifecycle_id = op.lifecycle_id AND a.lifecycle_state = 'pending';
        INSERT INTO outbox (operation_id, kind) VALUES (op.id, 'close_proposal') ON CONFLICT DO NOTHING;
        UPDATE outbox b SET finished_at = now()
            WHERE b.operation_id = op.id AND b.kind = 'propose' AND b.finished_at IS NULL;
    END IF;
    RETURN true;
END $$;

-- ---------------------------------------------------------------------------
-- accept_operation: result is 'created', 'replayed' or an API error code.
-- p_target is the release to restore and applies to rollback only.
-- ---------------------------------------------------------------------------
CREATE FUNCTION uuid7_time(p_key uuid) RETURNS timestamptz LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT CASE WHEN substr(p_key::text, 15, 1) = '7' THEN
        to_timestamp(('x' || lpad(replace(left(p_key::text, 13), '-', ''), 16, '0'))::bit(64)::bigint / 1000.0)
    END
$$;

CREATE FUNCTION accept_operation(
    p_tenant uuid, p_app text, p_type text, p_principal uuid, p_epoch text, p_key uuid,
    p_intent_hash bytea, p_spec jsonb, p_fingerprint text, p_base_release text, p_policy text,
    p_target text DEFAULT NULL
) RETURNS TABLE (operation_id uuid, result text)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
#variable_conflict use_column
DECLARE
    settings platform_state;
    prior    operations;
    app      applications;
    new_id   uuid := gen_random_uuid();
    life     text;
    gone     boolean;   -- the workload of this lifecycle was verifiably removed
BEGIN
    -- One request per app at a time. Without this, a retry that overlaps its
    -- original could be told the app is busy instead of getting its operation.
    PERFORM pg_advisory_xact_lock(hashtextextended(p_tenant::text || '/' || p_app, 0));
    SELECT * INTO STRICT settings FROM platform_state FOR SHARE;

    -- A retained key returns its original operation, in every mode and epoch.
    SELECT * INTO prior FROM operations o
        WHERE o.tenant_id = p_tenant AND o.requested_by = p_principal
          AND o.type = p_type AND o.idempotency_key = p_key;
    IF FOUND THEN
        IF prior.intent_hash = p_intent_hash THEN
            RETURN QUERY SELECT prior.id, 'replayed'::text;
        ELSE
            RETURN QUERY SELECT NULL::uuid, 'idempotency_conflict'::text;
        END IF;
        RETURN;
    END IF;

    -- An unknown key from another epoch may belong to work lost in a restore.
    IF p_epoch IS DISTINCT FROM settings.recovery_epoch THEN
        RETURN QUERY SELECT NULL::uuid, 'recovery_reconciliation_required'::text; RETURN;
    END IF;
    IF uuid7_time(p_key) IS NULL OR uuid7_time(p_key) > now() + interval '5 minutes' THEN
        RETURN QUERY SELECT NULL::uuid, 'invalid_request'::text; RETURN;
    END IF;
    IF uuid7_time(p_key) < now() - settings.idempotency_window THEN
        RETURN QUERY SELECT NULL::uuid, 'idempotency_expired'::text; RETURN;
    END IF;
    IF settings.write_mode <> 'open' THEN
        RETURN QUERY SELECT NULL::uuid, 'restricted_mode'::text; RETURN;
    END IF;

    SELECT * INTO app FROM applications a
        WHERE a.tenant_id = p_tenant AND a.name = p_app AND a.lifecycle_state <> 'archived'
        FOR UPDATE;
    IF app.lifecycle_id IS NOT NULL AND EXISTS (
        SELECT 1 FROM operations o
        WHERE o.tenant_id = p_tenant AND o.app_name = p_app AND o.closed_at IS NULL) THEN
        RETURN QUERY SELECT NULL::uuid, 'app_operation_in_progress'::text; RETURN;
    END IF;

    IF p_type = 'create' THEN
        IF app.lifecycle_id IS NOT NULL THEN
            RETURN QUERY SELECT NULL::uuid, 'lifecycle_conflict'::text; RETURN;
        END IF;
        life := 'lc-' || new_id::text;
        INSERT INTO applications (lifecycle_id, tenant_id, name) VALUES (life, p_tenant, p_app);
    ELSE
        IF app.lifecycle_id IS NULL THEN
            RETURN QUERY SELECT NULL::uuid, 'not_found'::text; RETURN;
        END IF;
        life := app.lifecycle_id;
        gone := EXISTS (SELECT 1 FROM operations o
                        WHERE o.lifecycle_id = life AND o.type = 'decommission' AND o.state = 'Deleted');
        IF NOT (CASE p_type
            WHEN 'archive'      THEN app.lifecycle_state = 'retired' AND gone
            -- A decommission that failed part-way can be requested again.
            WHEN 'decommission' THEN app.lifecycle_state IN ('active', 'retired') AND NOT gone
            ELSE app.lifecycle_state = 'active' END) THEN
            RETURN QUERY SELECT NULL::uuid, 'lifecycle_conflict'::text; RETURN;
        END IF;
        IF p_base_release IS DISTINCT FROM app.approved_release THEN
            RETURN QUERY SELECT NULL::uuid, 'base_revision_conflict'::text; RETURN;
        END IF;
        -- Only a release of this lifecycle that reached Ready can be restored, unchanged.
        IF p_type = 'rollback' AND NOT EXISTS (
            SELECT 1 FROM operations o
            WHERE o.lifecycle_id = life AND o.release_id = p_target AND o.state = 'Ready'
              AND o.spec_fingerprint = p_fingerprint) THEN
            RETURN QUERY SELECT NULL::uuid, 'rollback_ineligible'::text; RETURN;
        END IF;
    END IF;

    INSERT INTO operations (id, tenant_id, app_name, lifecycle_id, type, requested_by, recovery_epoch,
                            idempotency_key, intent_hash, spec, spec_fingerprint, base_release,
                            policy_version, deadline_at)
        VALUES (new_id, p_tenant, p_app, life, p_type, p_principal, p_epoch, p_key, p_intent_hash,
                p_spec, p_fingerprint, p_base_release, p_policy, now() + settings.review_window);
    INSERT INTO operation_events (operation_id, sequence, to_state, actor)
        VALUES (new_id, 1, 'Accepted', p_principal::text);
    INSERT INTO outbox (operation_id, kind) VALUES (new_id, 'propose');
    RETURN QUERY SELECT new_id, 'created'::text;

EXCEPTION WHEN unique_violation THEN
    -- A concurrent request committed first. Report what it did.
    SELECT * INTO prior FROM operations o
        WHERE o.tenant_id = p_tenant AND o.requested_by = p_principal
          AND o.type = p_type AND o.idempotency_key = p_key;
    IF NOT FOUND THEN
        RETURN QUERY SELECT NULL::uuid, 'app_operation_in_progress'::text;
    ELSIF prior.intent_hash = p_intent_hash THEN
        RETURN QUERY SELECT prior.id, 'replayed'::text;
    ELSE
        RETURN QUERY SELECT NULL::uuid, 'idempotency_conflict'::text;
    END IF;
END $$;

-- ---------------------------------------------------------------------------
-- The two rivals for an AwaitingApproval operation. Both need the same row, so
-- exactly one can win.
-- ---------------------------------------------------------------------------
-- Returns 'started', 'paused', 'not_ready', 'repository_busy' or 'reviewer_not_eligible'.
CREATE FUNCTION start_merge(
    p_operation uuid, p_head text, p_base text, p_reviewer uuid, p_policy text, p_actor text
) RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    op operations;
BEGIN
    IF (SELECT write_mode FROM platform_state) <> 'open' THEN
        RETURN 'paused';
    END IF;
    SELECT * INTO op FROM operations o WHERE o.id = p_operation FOR UPDATE;
    IF NOT FOUND OR op.state <> 'AwaitingApproval' OR op.proposal_head IS DISTINCT FROM p_head THEN
        RETURN 'not_ready';
    END IF;
    IF p_reviewer = op.requested_by OR NOT EXISTS (
        SELECT 1 FROM memberships m
        WHERE m.tenant_id = op.tenant_id AND m.principal_id = p_reviewer AND m.role = 'maintainer') THEN
        RETURN 'reviewer_not_eligible';
    END IF;
    PERFORM move_operation(p_operation, 'AwaitingApproval', 'Merging', NULL, p_actor, jsonb_build_object(
        'reviewer', p_reviewer, 'reviewed_head', p_head, 'merge_base', p_base, 'policy_version', p_policy));
    RETURN 'started';
EXCEPTION WHEN unique_violation THEN
    RETURN 'repository_busy';
END $$;

-- Withdrawal, rejection, conflict and review expiry. p_evidence can hold a person's comment or
-- the reviewer who rejected. Returns 'closed', 'merge_started', 'already_merged',
-- 'operation_closed' or 'not_found'.
CREATE FUNCTION close_before_merge(p_operation uuid, p_to text, p_reason text, p_actor text, p_evidence jsonb DEFAULT '{}')
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    op operations;
    phase text;
BEGIN
    SELECT * INTO op FROM operations o WHERE o.id = p_operation FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'not_found';
    END IF;
    SELECT s.phase INTO phase FROM operation_states s WHERE s.name = op.state;
    IF phase <> 'before_merge' THEN
        RETURN CASE phase WHEN 'merging' THEN 'merge_started'
                          WHEN 'after_merge' THEN 'already_merged'
                          ELSE 'operation_closed' END;
    END IF;
    PERFORM move_operation(p_operation, op.state, p_to, p_reason, p_actor, p_evidence);
    RETURN 'closed';
END $$;

-- A maintainer who gives up on a merged release brings its deadline forward. The
-- deadline job then closes it like any other, as soon as the evidence is complete.
CREATE FUNCTION close_after_merge(p_operation uuid, p_actor text, p_evidence jsonb DEFAULT '{}')
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    op operations;
BEGIN
    UPDATE operations o SET deadline_at = now(), version = o.version + 1
        WHERE o.id = p_operation
          AND o.state IN (SELECT s.name FROM operation_states s WHERE s.phase = 'after_merge')
        RETURNING o.* INTO op;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    INSERT INTO operation_events (operation_id, sequence, from_state, to_state, reason, actor, evidence)
        VALUES (op.id, op.version, op.state, op.state, 'closed_by_maintainer', p_actor, p_evidence);
    RETURN true;
END $$;

-- An operation can wait in one state for several reasons, one after the other. This records a
-- new reason without a new state, so that the API can say who has to act. Only a process that
-- can move the operation on may explain why it does not. Returns false if nothing is new.
CREATE FUNCTION explain_operation(
    p_operation uuid, p_state text, p_reason text, p_actor text, p_evidence jsonb DEFAULT '{}'
) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    op operations;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM operation_transitions t, unnest(t.done_by) o
                   WHERE t.from_state = p_state AND pg_has_role(session_user, 'platform_' || o, 'MEMBER')) THEN
        RAISE EXCEPTION '% cannot explain an operation in %', session_user, p_state USING ERRCODE = 'insufficient_privilege';
    END IF;
    UPDATE operations o SET reason = p_reason, version = o.version + 1
        WHERE o.id = p_operation AND o.state = p_state AND o.reason IS DISTINCT FROM p_reason
        RETURNING o.* INTO op;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    INSERT INTO operation_events (operation_id, sequence, from_state, to_state, reason, actor, evidence)
        VALUES (op.id, op.version, op.state, op.state, p_reason, p_actor, p_evidence);
    RETURN true;
END $$;

-- The merge service calls this when main holds a merge that it did not validate. Only the
-- operator can open writes again. Returns false if they were not open.
CREATE FUNCTION restrict_writes(p_reason text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE platform_state SET write_mode = 'restricted', mode_reason = p_reason WHERE write_mode = 'open';
    RETURN FOUND;
END $$;

-- ---------------------------------------------------------------------------
-- Outbox claims. Nothing can be claimed unless the write mode is open, so a restored
-- outbox is never replayed blindly.
-- ---------------------------------------------------------------------------
CREATE FUNCTION claim_outbox(p_worker text, p_lease interval)
RETURNS SETOF outbox LANGUAGE sql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
    UPDATE outbox b SET
        claimed_by = p_worker, claim_version = b.claim_version + 1, attempts = b.attempts + 1,
        lease_expires_at = now() + p_lease
    WHERE b.id = (
        SELECT c.id FROM outbox c
        WHERE c.finished_at IS NULL AND c.next_attempt_at <= now()
          AND (c.lease_expires_at IS NULL OR c.lease_expires_at < now())
          AND (SELECT s.write_mode FROM platform_state s) = 'open'
        ORDER BY c.next_attempt_at, c.id
        FOR UPDATE SKIP LOCKED LIMIT 1)
    RETURNING b.*
$$;

-- Returns false when another worker has taken the job. That worker's result counts.
CREATE FUNCTION finish_outbox(p_job bigint, p_claim_version bigint)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE outbox b SET finished_at = now(), lease_expires_at = NULL
        WHERE b.id = p_job AND b.claim_version = p_claim_version AND b.finished_at IS NULL;
    RETURN FOUND;
END $$;

CREATE FUNCTION retry_outbox(p_job bigint, p_claim_version bigint, p_delay interval)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    UPDATE outbox b SET next_attempt_at = now() + p_delay, lease_expires_at = NULL
        WHERE b.id = p_job AND b.claim_version = p_claim_version AND b.finished_at IS NULL;
    RETURN FOUND;
END $$;

-- ---------------------------------------------------------------------------
-- Live status. The observer reports every app every few seconds. Returns false for a
-- report that is older than the one already stored.
-- ---------------------------------------------------------------------------
CREATE FUNCTION record_observation(
    p_lifecycle text, p_status text, p_reason text, p_serving_release text, p_argo_revision text,
    p_desired integer, p_available integer, p_observed_at timestamptz
) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
BEGIN
    INSERT INTO observations AS o (lifecycle_id, status, reason, serving_release, argo_revision,
                                   replicas_desired, replicas_available, observed_at)
        VALUES (p_lifecycle, p_status, p_reason, p_serving_release, p_argo_revision,
                p_desired, p_available, p_observed_at)
    ON CONFLICT (lifecycle_id) DO UPDATE SET
        status = EXCLUDED.status, reason = EXCLUDED.reason, serving_release = EXCLUDED.serving_release,
        argo_revision = EXCLUDED.argo_revision, replicas_desired = EXCLUDED.replicas_desired,
        replicas_available = EXCLUDED.replicas_available, observed_at = EXCLUDED.observed_at,
        last_known = CASE WHEN EXCLUDED.status = 'Unknown' THEN COALESCE(NULLIF(o.status, 'Unknown'), o.last_known) END
        WHERE o.observed_at < EXCLUDED.observed_at;
    RETURN FOUND;
END $$;

-- What the API returns for an app. An app counts as Unknown when nobody has looked at it
-- recently, whatever the last report said.
CREATE VIEW application_status AS
    SELECT a.tenant_id, a.name, a.lifecycle_id, a.lifecycle_state, a.approved_release AS desired_release,
           CASE WHEN f.fresh THEN o.status ELSE 'Unknown' END AS status,
           CASE WHEN f.fresh THEN o.reason ELSE 'observation_stale' END AS reason,
           CASE WHEN f.fresh THEN o.last_known
                ELSE COALESCE(NULLIF(o.status, 'Unknown'), o.last_known) END AS last_known,
           CASE WHEN f.fresh THEN o.serving_release END AS serving_release,
           CASE WHEN f.fresh THEN o.replicas_desired END AS replicas_desired,
           CASE WHEN f.fresh THEN o.replicas_available END AS replicas_available,
           o.observed_at,
           (SELECT p.id FROM operations p JOIN operation_events e ON e.operation_id = p.id
            WHERE p.lifecycle_id = a.lifecycle_id ORDER BY e.number DESC LIMIT 1) AS latest_operation
    FROM applications a
    LEFT JOIN observations o USING (lifecycle_id)
    CROSS JOIN platform_state s
    CROSS JOIN LATERAL (SELECT COALESCE(o.observed_at > now() - s.freshness, false) AS fresh) f;

-- ---------------------------------------------------------------------------
-- Recovery. Rebuilds the row of a merged operation that a restored journal has lost.
-- p_record is its merge record from the recovery ledger and p_spec is the spec in Git
-- at the merge commit. Call it in merge order, then move each operation to Approved.
-- Returns false when the journal still has the operation.
-- ---------------------------------------------------------------------------
CREATE FUNCTION restore_operation(p_tenant uuid, p_record jsonb, p_spec jsonb, p_actor text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = platform, pg_temp AS $$
DECLARE
    v_id uuid := (p_record ->> 'operation')::uuid;
BEGIN
    IF (SELECT write_mode FROM platform_state) IS DISTINCT FROM 'recovery' THEN
        RAISE EXCEPTION 'operations can be rebuilt only in recovery mode'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
    IF EXISTS (SELECT 1 FROM operations o WHERE o.id = v_id) THEN
        RETURN false;
    END IF;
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
    RETURN true;
END $$;

-- The merge commit whose content each tenant's main should still hold. The merge service
-- compares the two before every merge. A repository has one merge at a time, so the event
-- with the highest number belongs to the last one.
CREATE VIEW last_merge AS
    SELECT DISTINCT ON (o.tenant_id) o.tenant_id, o.merge_commit
    FROM operations o JOIN operation_events e ON e.operation_id = o.id AND e.to_state = 'Approved'
    ORDER BY o.tenant_id, e.number DESC;

-- The audit events in an order that a reader can follow with a cursor of transaction and
-- number. An event with a lower number can appear after one with a higher number, because
-- its transaction ended later. So the view waits: it shows an event once every transaction
-- that began before it has ended. Whatever appears later then comes behind it.
CREATE VIEW audit_trail AS
    SELECT o.tenant_id, e.* FROM operation_events e JOIN operations o ON o.id = e.operation_id
    WHERE e.transaction < pg_snapshot_xmin(pg_current_snapshot());

-- Releases a developer may restore, newest first.
CREATE VIEW rollback_targets AS
    SELECT o.tenant_id, o.app_name, o.lifecycle_id, o.release_id, o.spec, o.spec_fingerprint,
           o.merge_commit, o.closed_at AS verified_at
    FROM operations o JOIN applications a USING (lifecycle_id)
    WHERE o.state = 'Ready' AND a.lifecycle_state = 'active'
      AND o.release_id IS DISTINCT FROM a.approved_release
    ORDER BY o.closed_at DESC;

-- ---------------------------------------------------------------------------
-- Grants. Every process can read. Nobody but the operator can write a table directly,
-- and the operator can write only the settings and the tenant tables.
-- ---------------------------------------------------------------------------
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA platform FROM PUBLIC;
GRANT USAGE ON SCHEMA platform TO
    platform_api, platform_git_worker, platform_merge_service, platform_observer, platform_operator;
GRANT SELECT ON ALL TABLES IN SCHEMA platform TO
    platform_api, platform_git_worker, platform_merge_service, platform_observer, platform_operator;

GRANT EXECUTE ON FUNCTION accept_operation, close_after_merge TO platform_api;
GRANT INSERT ON principals TO platform_api;                      -- first sign-in
GRANT EXECUTE ON FUNCTION claim_outbox, finish_outbox, retry_outbox TO platform_git_worker;
GRANT EXECUTE ON FUNCTION start_merge, restrict_writes TO platform_merge_service;
GRANT EXECUTE ON FUNCTION record_observation TO platform_observer;
GRANT EXECUTE ON FUNCTION close_before_merge TO platform_api, platform_merge_service, platform_observer;
GRANT EXECUTE ON FUNCTION move_operation, explain_operation TO
    platform_git_worker, platform_merge_service, platform_observer, platform_operator;
GRANT EXECUTE ON FUNCTION restore_operation TO platform_operator;
GRANT INSERT, UPDATE, DELETE ON tenants, principals, forge_accounts, memberships TO platform_operator;
GRANT INSERT, UPDATE ON platform_state TO platform_operator;

COMMIT;
