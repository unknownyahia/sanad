// Package mergeservice is the only process that changes main in a tenant's repository.
//
// docs/internals.md lists its steps, and the comments here use the same numbers.
// Every step can be repeated, so a crash at any moment costs time and nothing else. What the
// process remembers between two looks only saves work. It can read all of it again from the
// journal, the forge, the recovery ledger and the cluster.
package mergeservice

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"sanad.internal/internal/cluster"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/images"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
	"sanad.internal/internal/mergerules"
	"sanad.internal/internal/metrics"
	"sanad.internal/internal/reason"
)

// Config is what the process needs. Only the last field can be left out.
type Config struct {
	Journal *journal.Journal
	Forge   *forge.Client
	Ledger  *ledger.Ledger
	Cluster *cluster.Client

	Data     string // folder for local clones, which can always be rebuilt
	Mirrors  string // folder on the recovery store that holds a copy of every tenant's repository
	Policy   string // commit that the running admission rules came from
	Registry string // the path that holds approved images
	Images   images.Keeper

	Interval     time.Duration // between two looks at a repository
	MergeTimeout time.Duration // how long an unanswered merge may still appear on main
	Drain        time.Duration // how long a request to the API server can take, and so still arrive
	Only         []string      // names of the tenants to look after, or none for all of them
}

// Service looks after the repositories of all tenants.
type Service struct {
	Config
	bell     chan string // the forge's name of a repository in which something has happened
	compared time.Time   // when the image list was last compared with the ledger

	turn         sync.Mutex
	repositories map[string]*repository // by the ID of the tenant
	copies       map[wanted]*job
	background   sync.WaitGroup
	copying      sync.Mutex // held while missing copies are made up for
	ordering     sync.Mutex // held while the orders of an administrator are carried out
}

// New prepares the service. Nothing happens before Run or Once.
func New(c Config) *Service {
	return &Service{Config: c, bell: make(chan string, 16), repositories: map[string]*repository{}, copies: map[wanted]*job{}}
}

// repository is what the process remembers about one tenant.
type repository struct {
	busy, again bool // a look is running, and another one has to follow

	// Only the look that is running uses the rest.
	clone     *forge.Clone
	failing   time.Time            // when the looks began to fail, or zero
	compared  time.Time            // when the lifecycle register was last compared with the ledger
	unsettled map[string]time.Time // a claim, and when this process first saw it without an answer
	attempts  map[string]attempt   // by operation
	shown     map[string]string    // by operation, the text beside its proposal in the forge
	drains    map[string]*drain    // by operation, for archives
	alarmed   string               // the merge that the operator was last called for
}

// attempt slows down the merges of an operation that keeps failing. Every attempt adds two
// events to the audit trail, and the cause rarely goes away within seconds.
type attempt struct {
	next  time.Time
	delay time.Duration
}

const (
	longestDelay = 5 * time.Minute
	// The people who wait for an answer hear of an outage only when it lasts.
	outage = 15 * time.Second
	// The lists in the cluster are copies of the ledger. Somebody can damage one, and a new
	// cluster begins without them.
	compareEvery = 5 * time.Minute
)

// Run looks at every repository again and again until the context ends. Looks that are
// running then come to their end first, so that no merge claim stays behind.
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(s.Interval)
	defer tick.Stop()
	defer s.background.Wait()
	var looks sync.WaitGroup
	defer looks.Wait()
	var tenants []journal.Tenant
	metrics.Expect("tenants", "")
	metrics.Expect("images", "")
	metrics.Expect("copies", "")
	metrics.Expect("orders", "")
	for {
		found, err := s.tenants(ctx)
		if err == nil {
			tenants = found
			var names []string
			for _, t := range tenants {
				names = append(names, t.Name)
			}
			metrics.Expect("repository", names...)
			metrics.Expect("lifecycles", names...)
			metrics.Finished("tenants", "")
		} else if ctx.Err() == nil {
			slog.Warn("cannot read the tenants", "error", err.Error())
		}
		s.carryOut(ctx)
		s.compareImages(ctx)
		for _, t := range tenants {
			s.visit(ctx, &looks, t, false)
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				waiting = false
			case name := <-s.bell:
				for _, t := range tenants {
					if strings.EqualFold(t.Repository, name) {
						s.visit(ctx, &looks, t, true)
					}
				}
			}
		}
	}
}

// Once looks at every repository once.
func (s *Service) Once(ctx context.Context) error {
	tenants, err := s.tenants(ctx)
	if err != nil {
		return err
	}
	s.carryOut(ctx)
	s.compareImages(ctx)
	var looks sync.WaitGroup
	for _, t := range tenants {
		s.visit(ctx, &looks, t, false)
	}
	looks.Wait()
	s.background.Wait()
	return nil
}

func (s *Service) tenants(ctx context.Context) ([]journal.Tenant, error) {
	all, err := s.Journal.Tenants(ctx)
	if len(s.Only) == 0 {
		return all, err
	}
	return slices.DeleteFunc(all, func(t journal.Tenant) bool { return !slices.Contains(s.Only, t.Name) }), err
}

// visit starts a look at a repository unless one is running. There is never a second one
// beside it, so a tenant has one merge at a time. After a notification, a look that is
// running is followed by another, because it may already have read what has just changed.
func (s *Service) visit(ctx context.Context, looks *sync.WaitGroup, t journal.Tenant, notified bool) {
	s.turn.Lock()
	defer s.turn.Unlock()
	r := s.repositories[t.ID]
	if r == nil {
		r = &repository{unsettled: map[string]time.Time{}, attempts: map[string]attempt{}, shown: map[string]string{}, drains: map[string]*drain{}}
		s.repositories[t.ID] = r
	}
	if r.busy {
		r.again = r.again || notified
		return
	}
	r.busy = true
	looks.Go(func() {
		for more := true; more; {
			if notified {
				clear(r.attempts) // somebody has done something, so the cause may be gone
			}
			s.lookOnce(ctx, t, r)
			s.turn.Lock()
			more = r.again && ctx.Err() == nil
			r.busy, r.again, notified = more, false, true
			s.turn.Unlock()
		}
	})
}

func (s *Service) lookOnce(ctx context.Context, t journal.Tenant, r *repository) {
	if err := s.finishArchives(ctx, t, r); err != nil && ctx.Err() == nil {
		slog.Warn("cannot look after the archives", "tenant", t.Name, "error", err.Error())
	}
	err := s.look(ctx, t, r)
	switch {
	case err == nil:
		r.failing = time.Time{}
		metrics.Finished("repository", t.Name)
	case ctx.Err() != nil:
	default:
		slog.Warn("will look again", "tenant", t.Name, "error", err.Error())
		if r.failing.IsZero() {
			r.failing = time.Now()
		}
		if forge.IsAway(err) && time.Since(r.failing) > outage {
			if waiting, err := s.Journal.InState(ctx, t.ID, "AwaitingApproval"); err == nil {
				for _, op := range waiting {
					s.explain(ctx, r, op, "forge_unavailable")
				}
			}
		}
	}
}

// look goes through one repository once.
func (s *Service) look(ctx context.Context, t journal.Tenant, r *repository) (err error) {
	if r.clone == nil {
		if r.clone, err = s.Forge.Clone(ctx, filepath.Join(s.Data, t.Name+".git"), t.Repository); err != nil {
			r.clone = nil
			return err
		}
	}
	s.compareRegister(ctx, t, r)
	settings, err := s.Journal.Settings(ctx)
	if err != nil || settings.WriteMode == "recovery" {
		return err // a restored journal can lack operations, and their proposals would look like strays
	}
	before, err := s.Journal.LastMerge(ctx, t.ID)
	if err != nil {
		return err
	}
	main, err := r.clone.Fetch(ctx)
	if err != nil {
		return err
	}
	waiting, err := s.Journal.InState(ctx, t.ID, "AwaitingApproval", "Merging", "ReconciliationRequired", "Approved")
	if err != nil {
		return err
	}

	known := func(operation string) bool {
		return slices.ContainsFunc(waiting, func(op journal.Operation) bool { return op.ID == operation })
	}
	maps.DeleteFunc(r.attempts, func(operation string, _ attempt) bool { return !known(operation) })
	maps.DeleteFunc(r.shown, func(operation, _ string) bool { return !known(operation) })
	nobodyMerges := func(why string) {
		for _, op := range waiting {
			if op.State == "AwaitingApproval" {
				s.explain(ctx, r, op, why)
			}
		}
	}

	// Step 1: settle what an earlier merge left open, then see if somebody else changed main.
	for _, op := range waiting {
		if op.State != "Merging" && op.State != "ReconciliationRequired" {
			continue
		}
		result, err := s.settle(ctx, r, op, before)
		if err != nil {
			return err
		}
		if result == "outside_change" {
			nobodyMerges(result)
			if err := s.noteOutside(ctx, t, main); err != nil {
				return err
			}
		}
		if result != "settled" {
			return nil
		}
	}
	// Step 10 for merges whose record is not complete yet. Until it is, nothing else merges
	// here, so a loss of this computer costs the record of one merge at most.
	recorded := true
	for _, op := range waiting {
		if op.State == "Approved" && recorded {
			recorded = s.record(ctx, r, op)
		}
	}
	last, err := s.Journal.LastMerge(ctx, t.ID)
	if err != nil {
		return err
	}
	if last != before {
		return nil // a merge was recorded since main was read, so the two cannot be compared
	}
	if outside, err := changedOutside(ctx, r.clone, t, main, last); err != nil {
		return err
	} else if outside {
		slog.Error("main was changed outside the platform", "tenant", t.Name, "alert", "outside_change", "main", main, "last_merge", last)
		nobodyMerges("outside_change")
		return s.noteOutside(ctx, t, main)
	}
	if err := s.noteOutside(ctx, t, ""); err != nil {
		return err
	}

	// Step 2: close proposals that belong to no open operation.
	open, err := s.closeStrays(ctx, t, r)
	if err != nil {
		return err
	}
	for _, op := range waiting {
		if op.State != "AwaitingApproval" || ctx.Err() != nil {
			continue
		}
		if open[op.Number] != op.Head {
			// Somebody closed or changed the proposal. Only a person can go on from here.
			s.explain(ctx, r, op, "proposal_changed")
			continue
		}
		paused := ""
		if settings.WriteMode != "open" {
			paused = "restricted_mode"
		} else if !recorded {
			paused = "evidence_pending"
		}
		if err := s.consider(ctx, r, op, paused); err != nil {
			return fmt.Errorf("operation %s: %w", op.ID, err)
		}
	}
	return nil
}

// noteOutside tells the journal what main holds instead of the last merge, or with "" that it is
// as it should be. The tenant comes from the journal, so it says what the journal knows already.
func (s *Service) noteOutside(ctx context.Context, t journal.Tenant, main string) error {
	if t.Outside == main {
		return nil
	}
	noted, err := s.Journal.NoteOutsideChange(ctx, t.ID, main)
	if noted && main == "" {
		slog.Info("main holds the last merge again", "tenant", t.Name)
	}
	return err
}

// changedOutside compares main with the last merge that the journal knows.
func changedOutside(ctx context.Context, clone *forge.Clone, t journal.Tenant, main, last string) (bool, error) {
	if last == "" {
		last = t.FirstCommit
	}
	if !clone.Has(ctx, last) {
		return true, ctx.Err() // main was rewritten, and the merge is no longer part of it
	}
	return mergerules.ChangedOutside(ctx, clone.Repository, main, last)
}

// closeStrays returns the proposals that stay open, as number and head.
func (s *Service) closeStrays(ctx context.Context, t journal.Tenant, r *repository) (map[int64]string, error) {
	// The forge first. An operation is accepted before its proposal exists, so the journal
	// then knows every proposal in the list that is not a stray.
	open, err := s.Forge.OpenProposals(ctx, t.Repository)
	if err != nil {
		return nil, err
	}
	recorded, preparing, err := s.Journal.Proposals(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	stay, strays := map[int64]string{}, []forge.Proposal{}
	var numbers []int64
	for _, p := range open {
		if head, found := recorded[p.Number]; found && head == p.Head.SHA {
			stay[p.Number] = head
			continue
		}
		strays, numbers = append(strays, p), append(numbers, p.Number)
	}
	if len(strays) == 0 {
		return stay, nil
	}
	if _, err := r.clone.Fetch(ctx, numbers...); err != nil {
		return nil, err
	}
	for _, p := range strays {
		operation, err := mergerules.OperationOf(ctx, r.clone.Repository, p.Head.SHA)
		if err != nil {
			return nil, err
		}
		if preparing[operation] {
			continue // the Git worker is about to record it, or crashed and will try again
		}
		if err := s.Forge.Close(ctx, t.Repository, p.Number); err != nil {
			return nil, err
		}
		slog.Info("closed a stray proposal", "tenant", t.Name, "proposal", p.Number, "names_operation", operation, "head", p.Head.SHA,
			"recorded_head", recorded[p.Number])
	}
	return stay, nil
}

// explain records why an operation waits, and shows it in the forge.
func (s *Service) explain(ctx context.Context, r *repository, op journal.Operation, why string) {
	changed, err := s.Journal.Explain(ctx, op.ID, op.State, why, nil)
	if err != nil {
		slog.Warn("cannot record the reason", "operation", op.ID, "reason", why, "error", err.Error())
	}
	if s.show(ctx, r, op, why, "pending") || changed {
		logger(op).Info("not merged", "reason", why)
	}
}

// show tells the people in the forge what the platform thinks of a proposal. It returns
// false if they can read that already. Nothing depends on it, so a failure is only logged.
func (s *Service) show(ctx context.Context, r *repository, op journal.Operation, why, state string) bool {
	message, _ := reason.Explain(op.Type, op.State, why)
	text := fmt.Sprintf("%s: %s (%s requested by %s)", op.App, message, op.Type, op.Requester.Name)
	if r.shown[op.ID] == text {
		return false
	}
	r.shown[op.ID] = text
	if why == "forge_unavailable" {
		return true // nobody can read it there, and it is over once they can
	}
	if err := s.Forge.SetStatus(ctx, op.Tenant.Repository, op.Head, state, text); err != nil {
		slog.Warn("cannot show the state in the forge", "operation", op.ID, "error", err.Error())
	}
	return true
}

func logger(op journal.Operation) *slog.Logger {
	return slog.With("tenant", op.Tenant.Name, "operation", op.ID, "app", op.App, "proposal", op.Number)
}
