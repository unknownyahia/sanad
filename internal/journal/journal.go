// Package journal is the operation journal, as the platform's processes see it.
//
// The rules are in the database, in migrations/0001_journal.sql. A process changes the
// journal only by calling the functions there, with a login of its own, and the database
// refuses a step that belongs to another process. So this package holds no rules.
package journal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound means that the journal has no such row.
var ErrNotFound = errors.New("the journal does not know it")

// Journal is the way of one process to the database. It can be used by many goroutines.
type Journal struct {
	db    *pgxpool.Pool
	actor string // the process, as the audit trail names it
}

// Open connects a process. The address holds no password, because everybody on the computer
// can read a program's arguments. It does not wait for the database, which may come later.
func Open(ctx context.Context, address, passwordFile, actor string) (*Journal, error) {
	config, err := pgxpool.ParseConfig(address)
	if err != nil {
		return nil, err
	}
	password, err := os.ReadFile(passwordFile)
	if err != nil {
		return nil, err
	}
	config.ConnConfig.Password = strings.TrimSpace(string(password))
	config.ConnConfig.ConnectTimeout = 5 * time.Second
	db, err := pgxpool.NewWithConfig(ctx, config)
	return &Journal{db, actor}, err
}

func (j *Journal) Close() { j.db.Close() }

// Ping asks whether the database answers.
func (j *Journal) Ping(ctx context.Context) error { return j.db.Ping(ctx) }

// IsRefused reports whether the database refused a step because of its rules. Such a step
// is a mistake in the program, and a retry cannot help.
func IsRefused(err error) bool {
	var problem *pgconn.PgError
	return errors.As(err, &problem) && (problem.Code == "42501" || problem.Code == "23514") // insufficient_privilege, check_violation
}

// IsAway reports whether the database could not be asked, so the same call can work later. An
// answer from the database is something else, unless the server says that it is not well.
func IsAway(err error) bool {
	if err == nil || errors.Is(err, ErrNotFound) {
		return false
	}
	var problem *pgconn.PgError
	if errors.As(err, &problem) {
		// connection_exception, insufficient_resources, operator_intervention and system_error
		return slices.Contains([]string{"08", "53", "57", "58"}, problem.Code[:2])
	}
	return true
}

// Evidence is what a change of state has to prove. The table operation_transitions names
// the keys that each one needs.
type Evidence map[string]any

func (e Evidence) text() (string, error) {
	if e == nil {
		return "{}", nil
	}
	text, err := json.Marshal(e)
	return string(text), err
}

// Request is a request that the API has checked: who asks, for what, and in normal form.
type Request struct {
	Tenant, App, Type string
	Principal         string
	Epoch, Key        string
	Intent            []byte          // a hash of everything that was asked for
	Spec              json.RawMessage // the normal form without the generated IDs, or nil for an archive
	Fingerprint       string
	Base              string // the release that the requester has seen, or "" for a create
	Target            string // the release to restore, for a rollback
	Policy            string
}

// Accept stores a request once, however often it is sent. The result is "created",
// "replayed", or the code of an API error, and then there is no ID.
func (j *Journal) Accept(ctx context.Context, r Request) (id, result string, err error) {
	var spec *string
	if r.Spec != nil {
		spec = new(string(r.Spec))
	}
	err = j.db.QueryRow(ctx, `SELECT COALESCE(operation_id::text, ''), result FROM platform.accept_operation(
		$1::uuid, $2, $3, $4::uuid, $5, $6::uuid, $7, $8::jsonb, NULLIF($9, ''), NULLIF($10, ''), $11, NULLIF($12, ''))`,
		r.Tenant, r.App, r.Type, r.Principal, r.Epoch, r.Key, r.Intent, spec, r.Fingerprint, r.Base, r.Policy, r.Target).Scan(&id, &result)
	return id, result, err
}

// Move changes the state of an operation that is still in from. It returns false if
// somebody else has moved it in the meantime.
func (j *Journal) Move(ctx context.Context, operation, from, to, reason string, evidence Evidence) (moved bool, err error) {
	text, err := evidence.text()
	if err != nil {
		return false, err
	}
	err = j.db.QueryRow(ctx, `SELECT platform.move_operation($1::uuid, $2, $3, NULLIF($4, ''), $5, $6::jsonb)`,
		operation, from, to, reason, j.actor, text).Scan(&moved)
	return moved, err
}

// Explain records why an operation stays in its state. An empty reason says that nothing is
// in the way any more. It returns false if the reason is not new, or if the operation is no
// longer in that state.
func (j *Journal) Explain(ctx context.Context, operation, state, reason string, evidence Evidence) (changed bool, err error) {
	text, err := evidence.text()
	if err != nil {
		return false, err
	}
	err = j.db.QueryRow(ctx, `SELECT platform.explain_operation($1::uuid, $2, NULLIF($3, ''), $4, $5::jsonb)`,
		operation, state, reason, j.actor, text).Scan(&changed)
	return changed, err
}

// StartMerge claims an operation and its repository for a merge. The result is "started",
// "paused", "not_ready", "repository_busy" or "reviewer_not_eligible".
func (j *Journal) StartMerge(ctx context.Context, operation, head, main, reviewer, policy string) (result string, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.start_merge($1::uuid, $2, $3, $4::uuid, $5, $6)`,
		operation, head, main, reviewer, policy, j.actor).Scan(&result)
	return result, err
}

// CloseBeforeMerge ends an operation that has not begun to merge. by is the person who
// closes it, or "" for the process itself. The result is "closed", "merge_started",
// "already_merged", "operation_closed" or "not_found".
func (j *Journal) CloseBeforeMerge(ctx context.Context, operation, to, reason, by string, evidence Evidence) (result string, err error) {
	text, err := evidence.text()
	if err != nil {
		return "", err
	}
	if by == "" {
		by = j.actor
	}
	err = j.db.QueryRow(ctx, `SELECT platform.close_before_merge($1::uuid, $2, $3, $4, $5::jsonb)`, operation, to, reason, by, text).Scan(&result)
	return result, err
}

// CloseAfterMerge ends the wait for a merged release. The observer then closes the
// operation as soon as its evidence is complete. It returns false if nothing was waiting.
func (j *Journal) CloseAfterMerge(ctx context.Context, operation, by string, evidence Evidence) (closing bool, err error) {
	text, err := evidence.text()
	if err != nil {
		return false, err
	}
	err = j.db.QueryRow(ctx, `SELECT platform.close_after_merge($1::uuid, $2, $3::jsonb)`, operation, by, text).Scan(&closing)
	return closing, err
}

// NoteRevoked copies revocations from the recovery ledger. It returns how many of them are new.
func (j *Journal) NoteRevoked(ctx context.Context, digests []string) (added int64, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.note_revoked($1)`, digests).Scan(&added)
	return added, err
}

// RestrictWrites stops all new work. Only the operator can open it again. It returns false
// if new work was already stopped.
func (j *Journal) RestrictWrites(ctx context.Context, reason string) (stopped bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.restrict_writes($1)`, reason).Scan(&stopped)
	return stopped, err
}

// NoteOutsideChange says that main of a tenant holds a commit that the platform did not merge, or
// with "" that main is as it should be again. It returns false if that is not new.
func (j *Journal) NoteOutsideChange(ctx context.Context, tenant, commit string) (noted bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.note_outside_change($1::uuid, NULLIF($2, ''))`, tenant, commit).Scan(&noted)
	return noted, err
}

// Job is work for the Git worker: "propose" or "close_proposal".
type Job struct {
	ID        int64
	Operation string
	Kind      string
	Attempts  int // including this one
	claim     int64
}

// ClaimJob takes the next job for as long as the lease. Afterwards another worker may take it.
func (j *Journal) ClaimJob(ctx context.Context, worker string, lease time.Duration) (job Job, found bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT id, operation_id::text, kind, attempts, claim_version FROM platform.claim_outbox($1, $2)`, worker, lease).
		Scan(&job.ID, &job.Operation, &job.Kind, &job.Attempts, &job.claim)
	if errors.Is(err, pgx.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}

// FinishJob returns false if another worker has taken the job. Then its result counts.
func (j *Journal) FinishJob(ctx context.Context, job Job) (finished bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.finish_outbox($1, $2)`, job.ID, job.claim).Scan(&finished)
	return finished, err
}

// RetryJob gives a job back, to be taken again after the delay.
func (j *Journal) RetryJob(ctx context.Context, job Job, delay time.Duration) (given bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.retry_outbox($1, $2, $3)`, job.ID, job.claim, delay).Scan(&given)
	return given, err
}

// Observation is what the status observer saw of one app.
type Observation struct {
	Lifecycle          string
	Status, Reason     string
	Serving            string // the release whose Pods receive traffic
	Revision           string // the commit that Argo CD has synced
	Desired, Available int
	At                 time.Time
}

// Record stores an observation. It returns false if a newer one is already there.
func (j *Journal) Record(ctx context.Context, o Observation) (stored bool, err error) {
	err = j.db.QueryRow(ctx, `SELECT platform.record_observation($1, $2, NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8)`,
		o.Lifecycle, o.Status, o.Reason, o.Serving, o.Revision, o.Desired, o.Available, o.At).Scan(&stored)
	return stored, err
}

func rows[T any](ctx context.Context, j *Journal, scan pgx.RowToFunc[T], sql string, args ...any) ([]T, error) {
	found, err := j.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(found, scan)
}

// first returns the only row, or ErrNotFound.
func first[T any](found []T, err error) (T, error) {
	var none T
	switch {
	case err != nil:
		return none, err
	case len(found) == 0:
		return none, ErrNotFound
	case len(found) > 1:
		return none, fmt.Errorf("%d rows where only one can be", len(found))
	}
	return found[0], nil
}
