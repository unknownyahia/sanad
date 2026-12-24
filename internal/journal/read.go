package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/policy"
	"sanad.internal/internal/mergerules"
)

// Settings are the platform's switches and windows. They change only at the operator's hand.
type Settings struct {
	Epoch        string // the recovery epoch
	LedgerCommit string // the last position of the ledger that the platform has relied on
	WriteMode    string // open, restricted or recovery
	Idempotency  time.Duration
	Review       time.Duration
	Rollout      time.Duration
	Freshness    time.Duration
}

func (j *Journal) Settings(ctx context.Context) (s Settings, err error) {
	err = j.db.QueryRow(ctx, `SELECT recovery_epoch, ledger_commit, write_mode, idempotency_window, review_window, rollout_window, freshness
		FROM platform.platform_state`).Scan(&s.Epoch, &s.LedgerCommit, &s.WriteMode, &s.Idempotency, &s.Review, &s.Rollout, &s.Freshness)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errors.New("the journal has not been set up")
	}
	return s, err
}

// Tenant is a tenant whose onboarding is finished.
type Tenant struct {
	ID, Name, Namespace, Repository string
	FirstCommit                     string // of the repository; every create starts from it
	Outside                         string // the commit on main that the platform did not merge, or "" if main is as it should be
	Pods, Millicores, Mebibytes     int    // the quota
}

// Quota is what all apps of the tenant can have together.
func (t Tenant) Quota() policy.Quota {
	return policy.Quota{Pods: t.Pods, Millicores: t.Millicores, Mebibytes: t.Mebibytes}
}

// Hard is the quota as a ResourceQuota in the cluster says it. A Pod may use twice the CPU that it
// has asked for, but never more memory.
func (t Tenant) Hard() map[string]string {
	cpu, memory := strconv.Itoa(t.Millicores)+"m", strconv.Itoa(t.Mebibytes)+"Mi"
	return map[string]string{"pods": strconv.Itoa(t.Pods), "requests.cpu": cpu, "limits.cpu": strconv.Itoa(2*t.Millicores) + "m", "requests.memory": memory, "limits.memory": memory}
}

const tenantColumns = `t.id::text, t.name, t.namespace, t.repository, COALESCE(t.first_commit, ''), COALESCE(t.outside_commit, ''), t.quota_pods, t.quota_cpu_millicores, t.quota_memory_mebibytes`

func (t *Tenant) fields() []any {
	return []any{&t.ID, &t.Name, &t.Namespace, &t.Repository, &t.FirstCommit, &t.Outside, &t.Pods, &t.Millicores, &t.Mebibytes}
}

// Tenants returns every tenant that work can be done for.
func (j *Journal) Tenants(ctx context.Context) ([]Tenant, error) {
	return rows(ctx, j, func(row pgx.CollectableRow) (t Tenant, err error) { return t, row.Scan(t.fields()...) },
		`SELECT `+tenantColumns+` FROM platform.tenants t WHERE t.status = 'Active' ORDER BY t.name`)
}

// Principal returns the ID of a person, and creates it at the first sign-in. Only issuer and
// subject say who somebody is. The name is for people to read.
func (j *Journal) Principal(ctx context.Context, issuer, subject, name string) (string, error) {
	const find = `SELECT id::text FROM platform.principals WHERE issuer = $1 AND subject = $2`
	scan := pgx.RowTo[string]
	id, err := first(rows(ctx, j, scan, find, issuer, subject))
	if !errors.Is(err, ErrNotFound) {
		return id, err
	}
	if _, err := j.db.Exec(ctx, `INSERT INTO platform.principals (issuer, subject, name) VALUES ($1, $2, NULLIF($3, '')) ON CONFLICT DO NOTHING`,
		issuer, subject, name); err != nil {
		return "", err
	}
	return first(rows(ctx, j, scan, find, issuer, subject))
}

// Membership is what a person may do in one tenant.
type Membership struct {
	Tenant Tenant
	Roles  []string
}

func (m Membership) Has(role string) bool { return slices.Contains(m.Roles, role) }

// Memberships returns the tenants of a person. It is read anew for every request, so a role
// that is taken away counts from the next request on.
func (j *Journal) Memberships(ctx context.Context, principal string) ([]Membership, error) {
	return rows(ctx, j, func(row pgx.CollectableRow) (m Membership, err error) {
		return m, row.Scan(append(m.Tenant.fields(), &m.Roles)...)
	}, `SELECT `+tenantColumns+`, array_agg(m.role ORDER BY m.role) FROM platform.memberships m JOIN platform.tenants t ON t.id = m.tenant_id
		WHERE m.principal_id = $1::uuid AND t.status = 'Active' GROUP BY t.id ORDER BY t.name`, principal)
}

// People returns who owns each account in the forge, and who may review for a tenant.
func (j *Journal) People(ctx context.Context, tenant string) (principalOf map[int64]string, maintainers map[string]bool, err error) {
	principalOf, maintainers = map[int64]string{}, map[string]bool{}
	var account int64
	var person string
	found, err := j.db.Query(ctx, `SELECT forge_user_id, principal_id::text FROM platform.forge_accounts`)
	if err != nil {
		return nil, nil, err
	}
	if _, err := pgx.ForEachRow(found, []any{&account, &person}, func() error { principalOf[account] = person; return nil }); err != nil {
		return nil, nil, err
	}
	reviewers, err := rows(ctx, j, pgx.RowTo[string], `SELECT principal_id::text FROM platform.memberships WHERE tenant_id = $1::uuid AND role = 'maintainer'`, tenant)
	for _, person := range reviewers {
		maintainers[person] = true
	}
	return principalOf, maintainers, err
}

// Person is somebody who asked for a change or approved it, or a process of the platform.
type Person struct {
	ID   string // "" for a process
	Name string // for people to read
}

// Operation is one request and everything that has become of it.
type Operation struct {
	ID          string
	Tenant      Tenant
	App         string
	Lifecycle   string
	Type        string // create, update, rollback, decommission or archive
	State       string
	Reason      string
	Version     int64 // grows with every change, so no two claims have the same
	Requester   Person
	Epoch, Key  string
	Intent      []byte
	Spec        json.RawMessage // the normal form without the generated IDs; empty for an archive
	Fingerprint string
	Base        string // the release that the request was made against; "" for a create
	Start       string // the release whose merge the proposal starts from, which is Base except for a repeated archive
	Number      int64  // of the proposal; 0 before there is one
	Head        string // the recorded head of the proposal
	Reviewer    Person
	Policy      string
	MergeCommit string
	Created     time.Time
	Updated     time.Time // the last entry in its audit trail
	Deadline    time.Time
	Ended       time.Time // zero while the operation is open
	Verified    string    // the revision of Git at which the release was proved Ready, Deleted or Archived
	Observed    time.Time // when the observer last looked at the app of a merged operation that is open
}

// Release is the ID of the release that this operation brings.
func (o Operation) Release() string { return "rel-" + o.ID }

// Closed reports whether the state is final.
func (o Operation) Closed() bool { return !o.Ended.IsZero() }

// Application is the complete spec that this operation brings to main. An archive has none.
func (o Operation) Application() (spec v1alpha1.ApplicationSpec, err error) {
	if err = json.Unmarshal(o.Spec, &spec); err != nil {
		return spec, fmt.Errorf("operation %s: %w", o.ID, err)
	}
	spec.Lifecycle = v1alpha1.Lifecycle{ID: o.Lifecycle, State: v1alpha1.Active}
	if o.Type == "decommission" {
		spec.Lifecycle.State = v1alpha1.Decommissioned
	}
	spec.Release = v1alpha1.Release{ID: o.Release(), Strategy: "rolling"}
	return spec, nil
}

// Proposed is what the operation's proposal is built from: only values that were recorded
// when the request was accepted, so every process and every retry builds the same.
func (o Operation) Proposed() (mergerules.Operation, error) {
	spec := map[string]any{}
	if len(o.Spec) > 0 {
		if err := json.Unmarshal(o.Spec, &spec); err != nil {
			return mergerules.Operation{}, fmt.Errorf("operation %s: %w", o.ID, err)
		}
	}
	state := "Active"
	if o.Type == "decommission" {
		state = "Decommissioned"
	}
	spec["lifecycle"] = map[string]any{"id": o.Lifecycle, "state": state}
	spec["release"] = map[string]any{"id": o.Release(), "strategy": "rolling"}
	return mergerules.Operation{ID: o.ID, Type: o.Type, App: o.App, BaseRelease: o.Start, CreatedAt: o.Created.Unix(),
		Resource: map[string]any{"apiVersion": "sanad.internal/v1alpha1", "kind": "Application",
			"metadata": map[string]any{"name": o.App, "namespace": o.Tenant.Namespace}, "spec": spec}}, nil
}

// An archive that merged can end before the app is archived, for example at its deadline. The
// app's file is gone then, so the next archive has to start from the merge of that one.
const operationsQuery = `
	SELECT ` + tenantColumns + `, o.id::text, o.app_name, o.lifecycle_id, o.type, o.state, COALESCE(o.reason, ''), o.version,
	       o.requested_by::text, COALESCE(asked.name, asked.subject), o.recovery_epoch, o.idempotency_key::text, o.intent_hash, COALESCE(o.spec::text, ''),
	       COALESCE(o.spec_fingerprint, ''), COALESCE(o.base_release, ''),
	       CASE WHEN o.type = 'archive' THEN (SELECT b.release_id FROM platform.operations b WHERE b.lifecycle_id = o.lifecycle_id AND b.type = 'archive' AND b.merge_commit IS NOT NULL
	           AND b.created_at < o.created_at ORDER BY b.created_at DESC LIMIT 1) END, COALESCE(o.proposal_number, 0), COALESCE(o.proposal_head, ''),
	       COALESCE(o.reviewer::text, ''), COALESCE(approved.name, approved.subject, ''), o.policy_version, COALESCE(o.merge_commit, ''),
	       o.created_at, e.occurred_at, o.deadline_at, o.closed_at, CASE WHEN o.state IN ('Ready', 'Deleted', 'Archived') THEN COALESCE(e.evidence ->> 'argo_revision', '') ELSE '' END,
	       CASE WHEN o.merge_commit IS NOT NULL AND o.closed_at IS NULL THEN seen.observed_at END
	FROM platform.operations o JOIN platform.tenants t ON t.id = o.tenant_id
	CROSS JOIN LATERAL (SELECT * FROM platform.operation_events e WHERE e.operation_id = o.id ORDER BY e.sequence DESC LIMIT 1) e
	LEFT JOIN platform.observations seen ON seen.lifecycle_id = o.lifecycle_id
	JOIN platform.principals asked ON asked.id = o.requested_by LEFT JOIN platform.principals approved ON approved.id = o.reviewer `

func scanOperation(row pgx.CollectableRow) (o Operation, err error) {
	var spec string
	var ended, observed *time.Time
	var before *string
	err = row.Scan(append(o.Tenant.fields(), &o.ID, &o.App, &o.Lifecycle, &o.Type, &o.State, &o.Reason, &o.Version,
		&o.Requester.ID, &o.Requester.Name, &o.Epoch, &o.Key, &o.Intent, &spec, &o.Fingerprint, &o.Base, &before, &o.Number, &o.Head,
		&o.Reviewer.ID, &o.Reviewer.Name, &o.Policy, &o.MergeCommit, &o.Created, &o.Updated, &o.Deadline, &ended, &o.Verified, &observed)...)
	o.Spec, o.Ended, o.Observed = json.RawMessage(spec), orZero(ended), orZero(observed)
	if o.Start = o.Base; before != nil {
		o.Start = *before
	}
	return o, err
}

// Operation returns one operation, or ErrNotFound.
func (j *Journal) Operation(ctx context.Context, id string) (Operation, error) {
	return first(rows(ctx, j, scanOperation, operationsQuery+`WHERE o.id = $1::uuid`, id))
}

func orZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// ByRelease returns the operation that brought a release of an app, or ErrNotFound.
func (j *Journal) ByRelease(ctx context.Context, tenant, app, release string) (Operation, error) {
	return first(rows(ctx, j, scanOperation, operationsQuery+`WHERE o.tenant_id = $1::uuid AND o.app_name = $2 AND o.release_id = $3`, tenant, app, release))
}

// Prior returns the operation that a person has started with this key, and a hash of what
// they asked for. Its ID is "" if there is none.
func (j *Journal) Prior(ctx context.Context, tenant, principal, kind, key string) (id string, intent []byte, err error) {
	err = j.db.QueryRow(ctx, `SELECT id::text, intent_hash FROM platform.operations
		WHERE tenant_id = $1::uuid AND requested_by = $2::uuid AND type = $3 AND idempotency_key = $4::uuid`, tenant, principal, kind, key).Scan(&id, &intent)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return id, intent, err
}

// App is an application as the platform sees it.
type App struct {
	Name, Lifecycle, State string // the state is pending, active, retired or archived
	Desired, Serving       string // releases
	Status, Reason         string
	LastKnown              string // the last status that was not Unknown
	Replicas, Available    *int   // nil while nobody knows
	Observed               time.Time
	Latest                 string          // the operation with the newest event
	Spec                   json.RawMessage // of the desired release, without the generated IDs. Only App fills it in.
}

const appsQuery = `SELECT s.name, s.lifecycle_id, s.lifecycle_state, COALESCE(s.desired_release, ''), COALESCE(s.serving_release, ''), s.status, COALESCE(s.reason, ''),
	COALESCE(s.last_known, ''), s.replicas_desired, s.replicas_available, s.observed_at, COALESCE(s.latest_operation::text, '') FROM platform.application_status s `

func scanApp(row pgx.CollectableRow) (a App, err error) {
	var observed *time.Time
	err = row.Scan(&a.Name, &a.Lifecycle, &a.State, &a.Desired, &a.Serving, &a.Status, &a.Reason, &a.LastKnown, &a.Replicas, &a.Available, &observed, &a.Latest)
	a.Observed = orZero(observed)
	return a, err
}

// Apps returns the apps of a tenant that are not archived, sorted by name.
func (j *Journal) Apps(ctx context.Context, tenant, after string, limit int) ([]App, error) {
	return rows(ctx, j, scanApp, appsQuery+`WHERE s.tenant_id = $1::uuid AND s.lifecycle_state <> 'archived' AND s.name > $2 ORDER BY s.name LIMIT $3`, tenant, after, limit)
}

// App returns one app, or ErrNotFound. If the name was used several times, this is the
// lifecycle that holds the name, or else the last one.
func (j *Journal) App(ctx context.Context, tenant, name string) (App, error) {
	a, err := first(rows(ctx, j, scanApp, appsQuery+`WHERE s.tenant_id = $1::uuid AND s.name = $2 ORDER BY s.lifecycle_state = 'archived',
		(SELECT max(o.created_at) FROM platform.operations o WHERE o.lifecycle_id = s.lifecycle_id) DESC LIMIT 1`, tenant, name))
	if err != nil || a.Desired == "" {
		return a, err
	}
	spec, err := first(rows(ctx, j, pgx.RowTo[string], `SELECT COALESCE(spec::text, '') FROM platform.operations WHERE release_id = $1`, a.Desired))
	a.Spec = json.RawMessage(spec)
	return a, err
}

// Deployed returns the approved spec of every active app of a tenant.
func (j *Journal) Deployed(ctx context.Context, tenant string) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	var name, spec string
	found, err := j.db.Query(ctx, `SELECT a.name, o.spec::text FROM platform.applications a JOIN platform.operations o ON o.release_id = a.approved_release
		WHERE a.tenant_id = $1::uuid AND a.lifecycle_state = 'active'`, tenant)
	if err != nil {
		return nil, err
	}
	_, err = pgx.ForEachRow(found, []any{&name, &spec}, func() error { out[name] = json.RawMessage(spec); return nil })
	return out, err
}

// Release is an entry in the history of an app: something that was on main.
type Release struct {
	ID, Operation, State, Fingerprint, Image, MergeCommit string
	Created, Verified                                     time.Time
	Eligible                                              bool // a rollback can restore it
}

// Releases returns the history of an app, newest first.
func (j *Journal) Releases(ctx context.Context, tenant, app string, after *Position, limit int) ([]Release, error) {
	from := after.orEnd()
	return rows(ctx, j, func(row pgx.CollectableRow) (r Release, err error) {
		var verified *time.Time
		err = row.Scan(&r.ID, &r.Operation, &r.State, &r.Fingerprint, &r.Image, &r.MergeCommit, &r.Created, &verified, &r.Eligible)
		r.Verified = orZero(verified)
		return r, err
	}, `SELECT o.release_id, o.id::text, o.state, o.spec_fingerprint, COALESCE(o.spec ->> 'image', ''), o.merge_commit, o.created_at, CASE WHEN o.state = 'Ready' THEN o.closed_at END,
		EXISTS (SELECT 1 FROM platform.rollback_targets t WHERE t.release_id = o.release_id)
		FROM platform.operations o WHERE o.tenant_id = $1::uuid AND o.app_name = $2 AND o.merge_commit IS NOT NULL AND o.type <> 'archive' AND (o.created_at, o.id) < ($3, $4::uuid)
		ORDER BY o.created_at DESC, o.id DESC LIMIT $5`, tenant, app, from.Created, from.ID, limit)
}

// Filter chooses operations of one tenant, newest first.
type Filter struct {
	Tenant string
	App    string // "" for every app
	Open   bool   // only the ones that are not final
	Limit  int
	// The last operation of the page before, or nil for the first page.
	After *Position
}

// Position is a place in a list that is sorted by time.
type Position struct {
	Created time.Time `json:"t"`
	ID      string    `json:"i"`
}

// orEnd is the position itself, or one behind every row.
func (p *Position) orEnd() Position {
	if p == nil {
		return Position{Created: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), ID: "ffffffff-ffff-ffff-ffff-ffffffffffff"}
	}
	return *p
}

func (j *Journal) Operations(ctx context.Context, f Filter) ([]Operation, error) {
	after := f.After.orEnd()
	return rows(ctx, j, scanOperation, operationsQuery+`
		WHERE o.tenant_id = $1::uuid AND ($2 = '' OR o.app_name = $2) AND (NOT $3 OR o.closed_at IS NULL) AND (o.created_at, o.id) < ($4, $5::uuid)
		ORDER BY o.created_at DESC, o.id DESC LIMIT $6`, f.Tenant, f.App, f.Open, after.Created, after.ID, f.Limit)
}

// Open counts the operations of a tenant that are not final.
func (j *Journal) Open(ctx context.Context, tenant string) (count int, err error) {
	err = j.db.QueryRow(ctx, `SELECT count(*) FROM platform.operations WHERE tenant_id = $1::uuid AND closed_at IS NULL`, tenant).Scan(&count)
	return count, err
}

// InState returns the operations of a tenant in one of these states, oldest first. An empty
// tenant means every tenant.
func (j *Journal) InState(ctx context.Context, tenant string, states ...string) ([]Operation, error) {
	return rows(ctx, j, scanOperation, operationsQuery+`
		WHERE ($1 = '' OR o.tenant_id::text = $1) AND o.state = ANY ($2) ORDER BY o.created_at, o.id`, tenant, states)
}

// Current returns the operations that main shows the result of: for every app that is not
// archived the one that merged last, and an archive that the cluster has not finished yet.
func (j *Journal) Current(ctx context.Context, tenant string) ([]Operation, error) {
	return rows(ctx, j, scanOperation, operationsQuery+`
		WHERE o.tenant_id = $1::uuid AND (o.type = 'archive' AND o.state IN ('Syncing', 'Progressing', 'Blocked', 'ObservationUnknown') OR o.release_id IN
			(SELECT a.approved_release FROM platform.applications a WHERE a.tenant_id = $1::uuid AND a.lifecycle_state IN ('active', 'retired')))
		ORDER BY o.app_name, o.created_at`, tenant)
}

// Images returns the name of every image that a request has ever asked for, by its digest.
func (j *Journal) Images(ctx context.Context) (map[string]string, error) {
	found, err := rows(ctx, j, pgx.RowTo[string], `SELECT DISTINCT spec->>'image' FROM platform.operations WHERE spec IS NOT NULL`)
	names := map[string]string{}
	for _, image := range found {
		if _, digest, pinned := strings.Cut(image, "@sha256:"); pinned {
			names[digest] = image
		}
	}
	return names, err
}

// Revoked reports whether an image was revoked. The recovery ledger knows it a moment earlier.
func (j *Journal) Revoked(ctx context.Context, digest string) (revoked bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM platform.revoked_images WHERE digest = $1)`, digest).Scan(&revoked)
	return revoked, err
}

// Recorded returns the position of the ledger that holds the merge of an operation, and
// whether a maintainer has stopped waiting for it since then.
func (j *Journal) Recorded(ctx context.Context, operation string) (position string, givenUp bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT COALESCE(max(evidence ->> 'ledger_commit') FILTER (WHERE from_state = 'Approved' AND to_state = 'Syncing'), ''),
		COALESCE(bool_or(reason = 'closed_by_maintainer'), false) FROM platform.operation_events WHERE operation_id = $1::uuid`, operation).Scan(&position, &givenUp)
	return position, givenUp, err
}

// Removal returns what an archive relies on: the revision at which Argo CD saw that the app is
// gone from main, and the UID of the app whose workload was proved to be removed.
func (j *Journal) Removal(ctx context.Context, archive Operation) (revision, uid string, err error) {
	err = j.db.QueryRow(ctx, `SELECT
		COALESCE((SELECT e.evidence ->> 'argo_revision' FROM platform.operation_events e WHERE e.operation_id = $1::uuid AND e.evidence ? 'argo_revision' ORDER BY e.sequence DESC LIMIT 1), ''),
		COALESCE((SELECT e.evidence ->> 'app_uid' FROM platform.operation_events e JOIN platform.operations o ON o.id = e.operation_id
			WHERE o.lifecycle_id = $2 AND e.to_state = 'Deleted' LIMIT 1), '')`, archive.ID, archive.Lifecycle).Scan(&revision, &uid)
	return revision, uid, err
}

// Overdue returns every open operation whose deadline has passed.
func (j *Journal) Overdue(ctx context.Context) ([]Operation, error) {
	return rows(ctx, j, scanOperation, operationsQuery+`WHERE o.closed_at IS NULL AND o.deadline_at < now() ORDER BY o.deadline_at`)
}

// Proposals returns the proposals of a tenant that may be open: the recorded ones as number
// and head, and the operations whose proposal the Git worker has not recorded yet. One query
// reads both, because an operation can move from one group to the other at any moment.
func (j *Journal) Proposals(ctx context.Context, tenant string) (recorded map[int64]string, preparing map[string]bool, err error) {
	recorded, preparing = map[int64]string{}, map[string]bool{}
	var operation, head string
	var number int64
	found, err := j.db.Query(ctx, `SELECT id::text, COALESCE(proposal_number, 0), COALESCE(proposal_head, '')
		FROM platform.operations WHERE tenant_id = $1::uuid AND closed_at IS NULL`, tenant)
	if err != nil {
		return nil, nil, err
	}
	_, err = pgx.ForEachRow(found, []any{&operation, &number, &head}, func() error {
		if number == 0 {
			preparing[operation] = true
		} else {
			recorded[number] = head
		}
		return nil
	})
	return recorded, preparing, err
}

// MergeCommits returns the merge commit of every release that has ever been on main.
func (j *Journal) MergeCommits(ctx context.Context, tenant string) (map[string]string, error) {
	out := map[string]string{}
	var release, commit string
	found, err := j.db.Query(ctx, `SELECT release_id, merge_commit FROM platform.operations WHERE tenant_id = $1::uuid AND merge_commit IS NOT NULL`, tenant)
	if err != nil {
		return nil, err
	}
	_, err = pgx.ForEachRow(found, []any{&release, &commit}, func() error { out[release] = commit; return nil })
	return out, err
}

// LastMerge returns the last merge commit of a repository, or "" before the first one.
func (j *Journal) LastMerge(ctx context.Context, tenant string) (string, error) {
	commit, err := first(rows(ctx, j, pgx.RowTo[string], `SELECT merge_commit FROM platform.last_merge WHERE tenant_id = $1::uuid`, tenant))
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return commit, err
}

// Event is one line of the audit trail.
type Event struct {
	Operation string
	Sequence  int64
	From, To  string
	Reason    string
	Actor     Person
	At        time.Time
	Evidence  json.RawMessage
	Place     AuditPosition // in the audit trail of the tenant
}

const eventColumns = `e.operation_id::text, e.sequence, COALESCE(e.from_state, ''), e.to_state, COALESCE(e.reason, ''),
	COALESCE(p.id::text, ''), COALESCE(p.name, p.subject, e.actor), e.occurred_at, e.evidence::text, e.transaction::text, e.number`

func (e *Event) fields() []any {
	return []any{&e.Operation, &e.Sequence, &e.From, &e.To, &e.Reason, &e.Actor.ID, &e.Actor.Name, &e.At, &e.Evidence, &e.Place.Transaction, &e.Place.Number}
}

func scanEvent(row pgx.CollectableRow) (e Event, err error) { return e, row.Scan(e.fields()...) }

// Events returns the audit trail of one operation, oldest first. If it is longer than 100
// events, the oldest are left out.
func (j *Journal) Events(ctx context.Context, operation string) ([]Event, error) {
	found, err := rows(ctx, j, scanEvent, `SELECT `+eventColumns+` FROM platform.operation_events e LEFT JOIN platform.principals p ON p.id::text = e.actor
		WHERE e.operation_id = $1::uuid ORDER BY e.sequence DESC LIMIT 100`, operation)
	slices.Reverse(found)
	return found, err
}

// AuditPosition is a place in the audit trail of a tenant.
type AuditPosition struct {
	Transaction string `json:"x"`
	Number      int64  `json:"n"`
}

// Audit returns the events of a tenant after a position, oldest first. since and until can
// be zero. The view audit_trail explains why its order needs the transaction.
func (j *Journal) Audit(ctx context.Context, tenant string, after AuditPosition, since, until time.Time, limit int) ([]Event, error) {
	if after.Transaction == "" {
		after.Transaction = "0"
	}
	if until.IsZero() {
		until = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return rows(ctx, j, scanEvent, `SELECT `+eventColumns+` FROM platform.audit_trail e LEFT JOIN platform.principals p ON p.id::text = e.actor
		WHERE e.tenant_id = $1::uuid AND (e.transaction, e.number) > ($2::xid8, $3) AND e.occurred_at >= $4 AND e.occurred_at < $5
		ORDER BY e.transaction, e.number LIMIT $6`, tenant, after.Transaction, after.Number, since, until, limit)
}
