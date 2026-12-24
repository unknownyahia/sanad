package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// This file is what a recovery does to the journal (docs/internals.md). Only the login of the
// operator may do any of it, and the database allows most of it only in the mode recovery.

// Distrust closes the journal if it does not know the epoch of the ledger, or if the forge came back
// from a copy. Until a recovery has ended, it can then only be read. A journal that itself came back
// from a copy does the same without being asked. db is the database's owner.
func Distrust(ctx context.Context, db *pgx.Conn, epoch string, forgeRestored bool) (closed bool, err error) {
	err = db.QueryRow(ctx, `SELECT platform.distrust($1, $2)`, epoch, forgeRestored).Scan(&closed)
	return closed, err
}

// Closed reports whether the journal waits for a recovery, and why. db is the database's owner.
func Closed(ctx context.Context, db *pgx.Conn) (why string, closed bool, err error) {
	err = db.QueryRow(ctx, `SELECT COALESCE(mode_reason, ''), write_mode = 'recovery' FROM platform.platform_state`).Scan(&why, &closed)
	return why, closed, err
}

// Recovery is one that has begun and not ended.
type Recovery struct {
	Epoch    string
	Reason   string
	Incident time.Time // when something was lost
	Until    time.Time // the newest entry of a journal that came back from a copy, Nothing, or zero if it was not lost
}

// Nothing stands for the newest entry of a new journal that has taken the place of a lost one.
var Nothing = time.Unix(0, 0).UTC()

// Recovering returns the recovery that has begun and not ended, or false. One that had begun before
// the journal came back from a copy counts as ended.
func (j *Journal) Recovering(ctx context.Context) (r Recovery, begun bool, err error) {
	var until *time.Time
	err = j.db.QueryRow(ctx, `SELECT r.epoch, r.reason, r.incident_at, r.journal_until FROM platform.recoveries r, platform.platform_state s
		WHERE r.finished_at IS NULL AND s.restored_until IS NULL`).Scan(&r.Epoch, &r.Reason, &r.Incident, &until)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	r.Until = orZero(until)
	return r, err == nil, err
}

// RestoredUntil returns the newest entry of a journal that came back from a copy, or zero if it did
// not. After the recovery has begun, Recovering says it.
func (j *Journal) RestoredUntil(ctx context.Context) (time.Time, error) {
	var until *time.Time
	err := j.db.QueryRow(ctx, `SELECT restored_until FROM platform.platform_state`).Scan(&until)
	return orZero(until), err
}

// BeginRecovery puts the journal into the epoch that the ledger has just begun, and closes the
// platform for everybody but the operator.
func (j *Journal) BeginRecovery(ctx context.Context, epoch, ledgerCommit, reason string, incident time.Time) error {
	_, err := j.db.Exec(ctx, `SELECT platform.begin_recovery($1, $2, $3, $4)`, epoch, ledgerCommit, reason, incident)
	return err
}

// FinishRecovery keeps the report. The platform is restricted from then on.
func (j *Journal) FinishRecovery(ctx context.Context, report any, point time.Time) error {
	text, err := json.Marshal(report)
	if err != nil {
		return err
	}
	var finished bool
	if err := j.db.QueryRow(ctx, `SELECT platform.finish_recovery($1::jsonb, $2)`, string(text), point).Scan(&finished); err != nil {
		return err
	}
	if !finished {
		return errors.New("no recovery has begun")
	}
	return nil
}

// RestoreOperation gives the journal back what a merge record of the ledger proves. The result is
// "restored" for an operation that the journal had lost, "completed" for one that it did not know as
// merged, "known", or "closed" if the journal says that it ended without a merge.
func (j *Journal) RestoreOperation(ctx context.Context, tenant string, record any, spec json.RawMessage) (result string, err error) {
	text, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	var given *string // an archive brings no spec
	if len(spec) > 0 {
		given = new(string(spec))
	}
	err = j.db.QueryRow(ctx, `SELECT platform.restore_operation($1::uuid, $2::jsonb, $3::jsonb, $4)`, tenant, string(text), given, j.actor).Scan(&result)
	return result, err
}

// ProposeAgain gives an operation back to the Git worker, because the restored forge does not have
// its proposal. main is what the forge holds now. It returns false if the operation does not wait
// for an approval.
func (j *Journal) ProposeAgain(ctx context.Context, operation, main string) (again bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.propose_again($1::uuid, $2, $3)`, operation, main, j.actor).Scan(&again)
	return again, err
}

// Account is an account in the forge, and the person it belongs to.
type Account struct {
	Number int64
	Name   string // "" if it was linked before the journal kept the name
	Owner  string
}

// EveryAccount returns every account in the forge that belongs to somebody.
func (j *Journal) EveryAccount(ctx context.Context) ([]Account, error) {
	return rows(ctx, j, pgx.RowToStructByPos[Account], `SELECT a.forge_user_id, COALESCE(a.name, ''), COALESCE(p.name, p.subject)
		FROM platform.forge_accounts a JOIN platform.principals p ON p.id = a.principal_id ORDER BY a.forge_user_id`)
}

// Unlink forgets who an account belongs to. A restored forge gives the number of an account that it
// has lost to the next new one, and that can be somebody else's.
func (j *Journal) Unlink(ctx context.Context, account int64) error {
	done, err := j.db.Exec(ctx, `DELETE FROM platform.forge_accounts WHERE forge_user_id = $1`, account)
	if err == nil && done.RowsAffected() != 1 {
		err = fmt.Errorf("nobody has the account %d", account)
	}
	return err
}
