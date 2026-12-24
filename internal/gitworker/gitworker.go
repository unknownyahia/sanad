// Package gitworker brings accepted requests into the forge as proposals, and closes the
// proposals of requests that have ended without a merge. It cannot merge anything.
//
// docs/internals.md lists the steps. Each of them can be repeated: the commit of a
// proposal depends only on what the journal has recorded, and the worker looks for it in
// the forge before it pushes. So a crash at any moment costs time and nothing else.
package gitworker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/mergerules"
	"sanad.internal/internal/metrics"
	"sanad.internal/internal/process"
)

const (
	// The forge needs 54 MB more for each push that runs at the same moment.
	atOnce = 5
	// A job is given up before its lease ends, so that two workers hardly ever have the same one.
	lease  = time.Minute
	enough = 45 * time.Second
	pause  = time.Second // between two looks at an empty list of jobs
)

var ended = promauto.NewCounterVec(prometheus.CounterOpts{Name: "sanad_job_attempts_total", Help: "Attempts at jobs of the Git worker. The outcome is finished or repeat."},
	[]string{"kind", "outcome"})

func init() {
	for _, kind := range []string{"propose", "close_proposal"} {
		for _, outcome := range []string{"finished", "repeat"} {
			ended.WithLabelValues(kind, outcome) // from 0 on, or nobody sees the first one
		}
	}
}

// Worker does the jobs that the journal holds for it.
type Worker struct {
	Journal *journal.Journal
	Forge   *forge.Client
	Data    string // folder for local clones, which can always be rebuilt
	Name    string // in the journal's claims, for people to read

	turn   sync.Mutex
	clones map[string]*forge.Clone // by tenant
}

// Run takes jobs until the context ends. It returns when the last one is finished.
func (w *Worker) Run(ctx context.Context) {
	places := make(chan struct{}, atOnce)
	var running sync.WaitGroup
	defer running.Wait()
	metrics.Expect("jobs", "")
	for {
		select {
		case places <- struct{}{}:
		case <-ctx.Done():
			return
		}
		job, found, err := w.Journal.ClaimJob(ctx, w.Name, lease)
		if err == nil {
			metrics.Finished("jobs", "")
		}
		if err != nil || !found {
			<-places
			if err != nil && ctx.Err() == nil {
				slog.Warn("cannot ask for a job", "error", err.Error())
			}
			if !process.Sleep(ctx, pause) {
				return
			}
			continue
		}
		running.Go(func() {
			defer func() { <-places }()
			// A signal to stop lets the job end. It would have to begin again otherwise.
			w.do(context.WithoutCancel(ctx), job)
		})
	}
}

func (w *Worker) do(ctx context.Context, job journal.Job) {
	limited, cancel := context.WithTimeout(ctx, enough)
	defer cancel()
	log := slog.With("job", job.ID, "kind", job.Kind, "operation", job.Operation, "attempt", job.Attempts)
	op, err := w.Journal.Operation(limited, job.Operation)
	if err == nil {
		log = log.With("tenant", op.Tenant.Name, "app", op.App)
		if job.Kind == "propose" {
			err = w.propose(limited, log, op)
		} else {
			err = w.closeProposals(limited, log, op)
		}
	}
	if err != nil {
		ended.WithLabelValues(job.Kind, "repeat").Inc()
		wait := delay(job.Attempts)
		log.Warn("will try again", "seconds", wait.Seconds(), "error", err.Error())
		if _, err := w.Journal.RetryJob(ctx, job, wait); err != nil {
			log.Warn("cannot give the job back, so its lease has to end first", "error", err.Error())
		}
		return
	}
	finished, err := w.Journal.FinishJob(ctx, job)
	if err != nil {
		log.Warn("cannot report the end of the job, so it is done once more", "error", err.Error())
		return
	}
	ended.WithLabelValues(job.Kind, "finished").Inc()
	log.Info("finished a job", "in_time", finished) // if not, another worker has it, and its result counts
}

// delay doubles from 5 seconds to 5 minutes.
func delay(attempts int) time.Duration {
	return min(5*time.Second<<min(max(attempts-1, 0), 10), 5*time.Minute)
}

func (w *Worker) propose(ctx context.Context, log *slog.Logger, op journal.Operation) error {
	switch op.State {
	case "Accepted":
		// Nobody but this process and a withdrawal can move it, and the last step notices both.
		if _, err := w.Journal.Move(ctx, op.ID, "Accepted", "PreparingChange", "", nil); err != nil {
			return err
		}
	case "PreparingChange": // an earlier attempt has begun
	default:
		return nil // an earlier attempt has recorded the proposal, or the request is closed
	}
	number, head, reason, err := w.bring(ctx, op)
	if err != nil {
		if reason != "" {
			// The time for the job may be over, and people still have to know.
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, explained := w.Journal.Explain(last, op.ID, "PreparingChange", reason, nil); explained != nil {
				log.Warn("cannot record the reason", "reason", reason, "error", explained.Error())
			}
		}
		return err
	}
	recorded, err := w.Journal.Move(ctx, op.ID, "PreparingChange", "AwaitingApproval", "awaiting_review",
		journal.Evidence{"proposal_number": number, "proposal_head": head})
	if err != nil {
		return err
	}
	// If the request was withdrawn meanwhile, the merge service closes the proposal as a stray.
	log.Info("proposed", "proposal", number, "head", head, "recorded", recorded)
	return nil
}

// bring makes sure that the forge has the proposal. If it fails, the reason says who has to act.
func (w *Worker) bring(ctx context.Context, op journal.Operation) (number int64, head, reason string, err error) {
	proposed, err := op.Proposed()
	if err != nil {
		return 0, "", "", err
	}
	history, err := w.Journal.MergeCommits(ctx, op.Tenant.ID)
	if err != nil {
		return 0, "", "", err
	}
	base, err := mergerules.BaseCommit(proposed, history, op.Tenant.FirstCommit)
	if err != nil {
		return 0, "", "", err
	}
	clone, err := w.clone(ctx, op.Tenant)
	if err != nil {
		return 0, "", "", err
	}
	if !clone.Has(ctx, base) {
		if _, err := clone.Fetch(ctx); err != nil {
			return 0, "", "forge_unavailable", err
		}
		if !clone.Has(ctx, base) {
			return 0, "", "outside_change", fmt.Errorf("main no longer holds the recorded merge %s", base)
		}
	}
	if head, err = mergerules.ProposalCommit(ctx, clone.Repository, proposed, history, op.Tenant.FirstCommit); err != nil {
		return 0, "", "", err
	}
	if number, err = clone.ProposalOf(ctx, head); err != nil || number > 0 {
		return number, head, "forge_unavailable", err
	}
	// Another worker can have pushed the same commit since that look. The forge then refuses
	// this push, and the second look finds the other one.
	pushed := clone.Propose(ctx, head, "op-"+op.ID)
	if number, err = clone.ProposalOf(ctx, head); err == nil && number == 0 {
		err = errors.Join(errors.New("the forge has no proposal after the push"), pushed)
	}
	return number, head, "forge_unavailable", err
}

// closeProposals closes every open proposal that names an operation. Usually that is the
// recorded one, but a late worker can have made another.
func (w *Worker) closeProposals(ctx context.Context, log *slog.Logger, op journal.Operation) error {
	open, err := w.Forge.OpenProposals(ctx, op.Tenant.Repository)
	if err != nil || len(open) == 0 {
		return err
	}
	clone, err := w.clone(ctx, op.Tenant)
	if err != nil {
		return err
	}
	var numbers []int64
	for _, p := range open {
		numbers = append(numbers, p.Number)
	}
	if _, err := clone.Fetch(ctx, numbers...); err != nil {
		return err
	}
	for _, p := range open {
		named, err := mergerules.OperationOf(ctx, clone.Repository, p.Head.SHA)
		if err != nil {
			return err
		}
		if named != op.ID {
			continue
		}
		if err := w.Forge.Close(ctx, op.Tenant.Repository, p.Number); err != nil {
			return err
		}
		log.Info("closed a proposal", "proposal", p.Number)
	}
	return nil
}

func (w *Worker) clone(ctx context.Context, t journal.Tenant) (*forge.Clone, error) {
	w.turn.Lock()
	defer w.turn.Unlock()
	if found := w.clones[t.ID]; found != nil {
		return found, nil
	}
	made, err := w.Forge.Clone(ctx, filepath.Join(w.Data, t.Name+".git"), t.Repository)
	if err != nil {
		return nil, err
	}
	if w.clones == nil {
		w.clones = map[string]*forge.Clone{}
	}
	w.clones[t.ID] = made
	return made, nil
}
