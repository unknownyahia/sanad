package journal

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// This file is the operator's side of tenants and people. Only the login of the operator may
// do any of it.

// Role is one role of one person in a tenant.
type Role struct{ Person, Role string }

// Lock keeps a second operator out until the returned function is called.
func (j *Journal) Lock(ctx context.Context) (func(), error) {
	link, err := j.db.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var free bool
	if err := link.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, setupLock).Scan(&free); err != nil || !free {
		link.Release()
		return nil, errors.Join(err, errors.New("somebody else is changing the setup at this moment"))
	}
	return func() {
		_, _ = link.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, setupLock)
		link.Release()
	}, nil
}

// StartTenant returns a tenant and its status, and creates it if the journal does not know it.
// Only a new tenant gets this repository, because every other one has its own already. No work
// can be done for a tenant before FinishTenant.
func (j *Journal) StartTenant(ctx context.Context, name, repository string) (t Tenant, status string, created bool, err error) {
	done, err := j.db.Exec(ctx, `INSERT INTO platform.tenants (name, namespace, repository) VALUES ($1, $1, $2) ON CONFLICT (name) DO NOTHING`, name, repository)
	if err != nil {
		return t, "", false, reserved(err)
	}
	err = j.db.QueryRow(ctx, `SELECT `+tenantColumns+`, t.status FROM platform.tenants t WHERE t.name = $1`, name).Scan(append(t.fields(), &status)...)
	return t, status, done.RowsAffected() == 1, err
}

// ChangeQuota writes the quota that the operator's file names. The cluster does not have it yet.
func (j *Journal) ChangeQuota(ctx context.Context, t Tenant) (changed bool, err error) {
	done, err := j.db.Exec(ctx, `UPDATE platform.tenants SET quota_pods = $2, quota_cpu_millicores = $3, quota_memory_mebibytes = $4, quota_in_force = false
		WHERE id = $1::uuid AND (quota_pods, quota_cpu_millicores, quota_memory_mebibytes) IS DISTINCT FROM ($2, $3, $4)`, t.ID, t.Pods, t.Millicores, t.Mebibytes)
	return done.RowsAffected() == 1, err
}

// FinishTenant opens a tenant for work, once the cluster has its objects with this quota. If
// somebody has set another quota in the meantime, that one still has to get there.
func (j *Journal) FinishTenant(ctx context.Context, t Tenant) (changed bool, err error) {
	done, err := j.db.Exec(ctx, `UPDATE platform.tenants SET first_commit = $2, status = 'Active', reason = NULL, quota_in_force = quota_in_force OR (quota_pods, quota_cpu_millicores, quota_memory_mebibytes) = ($3, $4, $5)
		WHERE id = $1::uuid AND ((first_commit, status) IS DISTINCT FROM ($2, 'Active') OR NOT quota_in_force AND (quota_pods, quota_cpu_millicores, quota_memory_mebibytes) = ($3, $4, $5))`,
		t.ID, t.FirstCommit, t.Pods, t.Millicores, t.Mebibytes)
	return done.RowsAffected() == 1, err
}

// FailTenant says why a tenant cannot be used yet. One that is in use stays in use.
func (j *Journal) FailTenant(ctx context.Context, id, why string) error {
	_, err := j.db.Exec(ctx, `UPDATE platform.tenants SET status = 'Failed', reason = $2 WHERE id = $1::uuid AND status <> 'Active'`, id, why)
	return err
}

// LinkAccount says that an account in the forge belongs to a person. An account never moves
// to somebody else, because the approvals that were given with it stay in the forge.
func (j *Journal) LinkAccount(ctx context.Context, account int64, name, person string) (changed bool, err error) {
	done, err := j.db.Exec(ctx, `INSERT INTO platform.forge_accounts AS a (forge_user_id, principal_id, name) VALUES ($1, $2::uuid, $3)
		ON CONFLICT (forge_user_id) DO UPDATE SET name = excluded.name WHERE a.principal_id = excluded.principal_id AND a.name IS DISTINCT FROM excluded.name`, account, person, name)
	if err != nil {
		return false, err
	}
	var owner string
	err = j.db.QueryRow(ctx, `SELECT principal_id::text FROM platform.forge_accounts WHERE forge_user_id = $1`, account).Scan(&owner)
	if err == nil && owner != person {
		err = errors.New("the account belongs to somebody else")
	}
	return done.RowsAffected() == 1, err
}

// Accounts returns every account of these people in the forge.
func (j *Journal) Accounts(ctx context.Context, people []string) ([]int64, error) {
	return rows(ctx, j, pgx.RowTo[int64], `SELECT forge_user_id FROM platform.forge_accounts WHERE principal_id = ANY ($1::uuid[]) ORDER BY 1`, people)
}

// Roles returns who has which role in a tenant.
func (j *Journal) Roles(ctx context.Context, tenant string) (map[Role]bool, error) {
	found, err := rows(ctx, j, pgx.RowToStructByPos[Role], `SELECT principal_id::text, role FROM platform.memberships WHERE tenant_id = $1::uuid`, tenant)
	roles := map[Role]bool{}
	for _, role := range found {
		roles[role] = true
	}
	return roles, err
}

func (j *Journal) AddRole(ctx context.Context, tenant string, r Role) error {
	_, err := j.db.Exec(ctx, `INSERT INTO platform.memberships VALUES ($1::uuid, $2::uuid, $3) ON CONFLICT DO NOTHING`, tenant, r.Person, r.Role)
	return err
}

func (j *Journal) RemoveRole(ctx context.Context, tenant string, r Role) error {
	_, err := j.db.Exec(ctx, `DELETE FROM platform.memberships WHERE tenant_id = $1::uuid AND principal_id = $2::uuid AND role = $3`, tenant, r.Person, r.Role)
	return err
}

// Owner returns the person that an account in the forge belongs to.
func (j *Journal) Owner(ctx context.Context, account int64) (person string, err error) {
	return first(rows(ctx, j, pgx.RowTo[string], `SELECT principal_id::text FROM platform.forge_accounts WHERE forge_user_id = $1`, account))
}

// GiveEmergencyAccess notes that somebody may change main of a tenant for a while. The result is
// "given", "not_restricted" while the platform takes new work, or "given_before".
func (j *Journal) GiveEmergencyAccess(ctx context.Context, tenant, person, reason string, lasts time.Duration) (result string, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.give_emergency_access($1::uuid, $2::uuid, $3, $4)`, tenant, person, reason, lasts).Scan(&result)
	return result, err
}

// ExpiredAccess names the tenants in which somebody still has emergency access, although its time
// is over.
func (j *Journal) ExpiredAccess(ctx context.Context) ([]string, error) {
	return rows(ctx, j, pgx.RowTo[string], `SELECT tenant FROM platform.open_obstacles WHERE kind = 'emergency_access' AND expires_at <= now() ORDER BY tenant`)
}

// EndEmergencyAccess notes that the forge has taken that right back. It returns false if nobody had it.
func (j *Journal) EndEmergencyAccess(ctx context.Context, tenant string) (ended bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.end_emergency_access($1::uuid)`, tenant).Scan(&ended)
	return ended, err
}

// SetAdministrators makes exactly these people administrators of the platform.
func (j *Journal) SetAdministrators(ctx context.Context, people []string) (added, removed int64, err error) {
	less, err := j.db.Exec(ctx, `DELETE FROM platform.administrators WHERE NOT principal_id = ANY ($1::uuid[])`, people)
	if err != nil {
		return 0, 0, err
	}
	more, err := j.db.Exec(ctx, `INSERT INTO platform.administrators SELECT unnest($1::uuid[]) ON CONFLICT DO NOTHING`, people)
	return more.RowsAffected(), less.RowsAffected(), err
}
