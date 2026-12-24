package journal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"sanad.internal/internal/application/policy"
)

// This file is what the routes under /v1/admin need, and what the merge service needs to carry
// out what they ask for. The database checks for each change that its actor is an administrator.

// IsAdministrator is asked anew for every request, so whoever is taken off the list has no
// access from the next one on.
func (j *Journal) IsAdministrator(ctx context.Context, person string) (is bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM platform.administrators WHERE principal_id = $1::uuid)`, person).Scan(&is)
	return is, err
}

// Onboarding is a tenant with how far it is, also before any work can be done for it.
type Onboarding struct {
	Tenant
	Status, Reason string
	QuotaInForce   bool // the cluster has these numbers
}

const onboardingColumns = tenantColumns + `, t.status, COALESCE(t.reason, ''), t.quota_in_force`

func scanOnboarding(row pgx.CollectableRow) (o Onboarding, err error) {
	return o, row.Scan(append(o.fields(), &o.Status, &o.Reason, &o.QuotaInForce)...)
}

// Onboardings returns every tenant.
func (j *Journal) Onboardings(ctx context.Context) ([]Onboarding, error) {
	return rows(ctx, j, scanOnboarding, `SELECT `+onboardingColumns+` FROM platform.tenants t ORDER BY t.name`)
}

func (j *Journal) Onboarding(ctx context.Context, name string) (Onboarding, error) {
	return first(rows(ctx, j, scanOnboarding, `SELECT `+onboardingColumns+` FROM platform.tenants t WHERE t.name = $1`, name))
}

// NewRepository returns a name for the repository of a new tenant. The forge tells everybody
// with an account whether an owner exists, so the tenant's own name would show who else is
// here. Somebody could also take the name of the next tenant, and would then own its
// repository. Nobody can guess the end of this one, and the journal keeps it.
func NewRepository(tenant string) string {
	const longest = 40 // for the name of an owner in the forge
	end := "-" + strings.ToLower(rand.Text()[:8])
	return strings.TrimRight(tenant[:min(len(tenant), longest-len(end))], "-") + end + "/apps"
}

// ErrReserved says that a tenant cannot have a name, because it is the name of a namespace that
// belongs to the platform or to Kubernetes.
var ErrReserved = errors.New("a namespace with this name belongs to the platform or to Kubernetes")

func reserved(err error) error {
	var problem *pgconn.PgError
	if errors.As(err, &problem) && problem.ConstraintName == "namespace_is_free" {
		return ErrReserved
	}
	return err
}

// RegisterTenant writes down that an administrator wants a tenant. The result is "created",
// "same", or "different" if there is one with another quota.
func (j *Journal) RegisterTenant(ctx context.Context, name string, q policy.Quota, by string) (result string, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.register_tenant($1, $2, $3, $4, $5, $6::uuid)`, name, NewRepository(name), q.Pods, q.Millicores, q.Mebibytes, by).Scan(&result)
	return result, reserved(err)
}

// SetQuota returns false if there is no such tenant.
func (j *Journal) SetQuota(ctx context.Context, tenant string, q policy.Quota, by string) (found bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.set_quota($1, $2, $3, $4, $5::uuid)`, tenant, q.Pods, q.Millicores, q.Mebibytes, by).Scan(&found)
	return found, err
}

// QuotaReached says that the cluster has the numbers of this tenant. It returns false if somebody
// has set others in the meantime.
func (j *Journal) QuotaReached(ctx context.Context, t Tenant) (are bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.quota_reached($1::uuid, $2, $3, $4)`, t.ID, t.Pods, t.Millicores, t.Mebibytes).Scan(&are)
	return are, err
}

// Mode is whether the platform takes new work, and what somebody needs to know who wants to change that.
type Mode struct {
	WriteMode   string // open, restricted or recovery
	Comment, By string // of the last change
	At          time.Time
	Merges      int // whose outcome or whose record is not complete
	Jobs        int // that the Git worker is doing at this moment
	Obstacles   []Obstacle
}

// Obstacle has to be settled before the platform can be opened: an outside_change, or an
// emergency_access.
type Obstacle struct {
	Kind, Tenant, Person string
	Since, Expires       time.Time
}

// whoOf shows the actor of an event as people know them. A process signs in as sanad_merge_service.
const whoOf = `COALESCE(p.name, p.subject, replace(regexp_replace(e.actor, '^sanad_', ''), '_', '-'))`

func (j *Journal) Mode(ctx context.Context) (m Mode, err error) {
	var at *time.Time
	err = j.db.QueryRow(ctx, `SELECT s.write_mode, COALESCE(s.mode_reason, ''), COALESCE(c.who, ''), c.occurred_at,
		(SELECT count(*) FROM platform.operations WHERE state IN ('Merging', 'ReconciliationRequired', 'Approved')),
		(SELECT count(*) FROM platform.outbox WHERE finished_at IS NULL AND lease_expires_at >= now())
		FROM platform.platform_state s LEFT JOIN LATERAL (
			SELECT `+whoOf+` AS who, e.occurred_at FROM platform.operator_events e LEFT JOIN platform.principals p ON p.id::text = e.actor
			WHERE e.kind = 'platform' AND e.after ?| ARRAY['write_mode', 'mode_reason'] ORDER BY e.number DESC LIMIT 1) c ON true`).
		Scan(&m.WriteMode, &m.Comment, &m.By, &at, &m.Merges, &m.Jobs)
	m.At = orZero(at)
	if err != nil {
		return m, err
	}
	m.Obstacles, err = rows(ctx, j, func(row pgx.CollectableRow) (o Obstacle, err error) {
		var expires *time.Time
		err = row.Scan(&o.Kind, &o.Tenant, &o.Person, &o.Since, &expires)
		o.Expires = orZero(expires)
		return o, err
	}, `SELECT kind, tenant, COALESCE(person, ''), since, expires_at FROM platform.open_obstacles ORDER BY since`)
	return m, err
}

// SetWriteMode opens or pauses the platform. The result is "done", "obstacles", or "recovery"
// while only the recovery runbook can change the mode.
func (j *Journal) SetWriteMode(ctx context.Context, mode, by, comment string) (result string, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.set_write_mode($1, $2::uuid, $3)`, mode, by, comment).Scan(&result)
	return result, err
}

// AppName is an app of a tenant.
type AppName struct {
	Tenant string `json:"tenant"`
	App    string `json:"application"`
}

// Revocation is an image that no new Pod may use.
type Revocation struct {
	Digest, Comment, By string // By is "" if the revocation came from the recovery ledger
	At                  time.Time
	InForce             bool      // the ledger and the cluster have it
	Apps                []AppName // that need the image now
}

// Apps need the image of the release that main holds, and of the one that serves.
const revocationsQuery = `SELECT i.digest, COALESCE(i.reason, ''), COALESCE(p.name, p.subject, ''), i.noted_at, i.in_force_at IS NOT NULL,
	(SELECT COALESCE(jsonb_agg(DISTINCT jsonb_build_object('tenant', t.name, 'application', a.name)), '[]') FROM platform.applications a
		JOIN platform.tenants t ON t.id = a.tenant_id LEFT JOIN platform.observations s USING (lifecycle_id)
		JOIN platform.operations o ON o.lifecycle_id = a.lifecycle_id AND o.release_id IN (a.approved_release, s.serving_release)
		WHERE a.lifecycle_state = 'active' AND split_part(o.spec ->> 'image', '@sha256:', 2) = i.digest)
	FROM platform.revoked_images i LEFT JOIN platform.principals p ON p.id = i.requested_by `

func scanRevocation(row pgx.CollectableRow) (r Revocation, err error) {
	return r, row.Scan(&r.Digest, &r.Comment, &r.By, &r.At, &r.InForce, &r.Apps)
}

// Revocations returns the revoked images, newest first.
func (j *Journal) Revocations(ctx context.Context, after *Position, limit int) ([]Revocation, error) {
	from := after.orEnd()
	return rows(ctx, j, scanRevocation, revocationsQuery+`WHERE (i.noted_at, i.digest) < ($1, $2) ORDER BY i.noted_at DESC, i.digest DESC LIMIT $3`, from.Created, from.ID, limit)
}

// Revocation returns one of them.
func (j *Journal) Revocation(ctx context.Context, digest string) (Revocation, error) {
	return first(rows(ctx, j, scanRevocation, revocationsQuery+`WHERE i.digest = $1`, digest))
}

// RequestRevocation asks the merge service to revoke an image. It returns false if somebody has
// done that before.
func (j *Journal) RequestRevocation(ctx context.Context, digest, by, comment string) (asked bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.request_revocation($1, $2::uuid, $3)`, digest, by, comment).Scan(&asked)
	return asked, err
}

// Order is something that an administrator has asked for and that the merge service has to do.
type Order struct {
	Digest, Reason, By string // By is the person's ID
}

// Orders returns the revocations that are not in force yet, and the tenants whose quota the
// cluster does not have yet.
func (j *Journal) Orders(ctx context.Context) (revoke []Order, quotas []Tenant, err error) {
	revoke, err = rows(ctx, j, pgx.RowToStructByPos[Order], `SELECT digest, COALESCE(reason, ''), COALESCE(requested_by::text, '')
		FROM platform.revoked_images WHERE in_force_at IS NULL ORDER BY noted_at`)
	if err != nil {
		return nil, nil, err
	}
	quotas, err = rows(ctx, j, func(row pgx.CollectableRow) (t Tenant, err error) { return t, row.Scan(t.fields()...) },
		`SELECT `+tenantColumns+` FROM platform.tenants t WHERE t.status = 'Active' AND NOT t.quota_in_force ORDER BY t.name`)
	return revoke, quotas, err
}

// Change is one line of the record of what the operator has changed.
type Change struct {
	Number         int64
	Kind, Change   string
	Tenant, Person string // what it is about, or ""
	Before, After  json.RawMessage
	Actor, Comment string
	At             time.Time
}

// Changes returns that record, newest first, from before a number. since and until can be zero.
func (j *Journal) Changes(ctx context.Context, before int64, since, until time.Time, limit int) ([]Change, error) {
	if before == 0 {
		before = 1 << 62
	}
	if until.IsZero() {
		until = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return rows(ctx, j, pgx.RowToStructByPos[Change], `SELECT e.number, e.kind, e.change, COALESCE(t.name, ''), COALESCE(w.name, w.subject, ''), e.before::text, e.after::text,
		`+whoOf+`, COALESCE(e.comment, ''), e.occurred_at
		FROM platform.operator_events e LEFT JOIN platform.tenants t ON t.id = e.tenant_id LEFT JOIN platform.principals w ON w.id = e.person
		LEFT JOIN platform.principals p ON p.id::text = e.actor
		WHERE e.number < $1 AND e.occurred_at >= $2 AND e.occurred_at < $3 ORDER BY e.number DESC LIMIT $4`, before, since, until, limit)
}
