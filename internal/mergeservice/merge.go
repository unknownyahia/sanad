package mergeservice

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"sanad.internal/internal/application/policy"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
	"sanad.internal/internal/mergerules"
)

var mergeTime = promauto.NewHistogramVec(prometheus.HistogramOpts{Name: "sanad_merge_call_seconds",
	Help:    "How long the forge took to answer a merge call. The outcome is merged, refused or unclear.",
	Buckets: []float64{.25, .5, 1, 1.5, 2, 3, 5, 10, 30, 60}}, []string{"outcome"})

func init() {
	for _, outcome := range []string{"merged", "refused", "unclear"} {
		mergeTime.WithLabelValues(outcome) // from 0 on, or nobody sees the first one
	}
}

// consider is steps 3 to 8 for one operation that waits for approval. paused is the reason
// why nothing may merge in this repository now, or "".
func (s *Service) consider(ctx context.Context, r *repository, op journal.Operation, paused string) error {
	log := logger(op)
	verdict, err := s.verdict(ctx, op)
	if err != nil {
		return err
	}
	switch verdict.Result {
	case "approved":
	case "rejected":
		return s.close(ctx, r, op, "Rejected", "rejected_by_reviewer", verdict.Person)
	default:
		s.explain(ctx, r, op, verdict.Result)
		return nil
	}
	if paused != "" {
		s.explain(ctx, r, op, paused)
		return nil
	}
	if time.Now().Before(r.attempts[op.ID].next) {
		return nil
	}

	if deploys(op) {
		if found, err := s.denied(op); err != nil {
			return err
		} else if len(found) > 0 {
			log.Info("the rules in force do not allow it", "field", found[0].Field, "message", found[0].Message)
			s.explain(ctx, r, op, "policy_blocked")
			return nil
		}
		image, err := imageOf(op)
		if err != nil {
			return err
		}
		switch decision, err := s.decide(ctx, image, op.Type == "rollback"); {
		case err != nil:
			// Only this operation waits. Others in the repository may have an approved image.
			log.Warn("no decision about the image yet", "image", image, "error", err.Error())
			s.mind(ctx, err)
			s.explain(ctx, r, op, "image_unverified")
			return nil
		case decision != "approved":
			log.Info("refused the image", "image", image, "reason", decision)
			return s.close(ctx, r, op, "Failed", decision, "")
		}
	}

	main, err := r.clone.Fetch(ctx, op.Number)
	if err != nil {
		return err
	}
	switch result, err := s.Journal.StartMerge(ctx, op.ID, op.Head, main, verdict.Person, s.Policy); {
	case err != nil:
		return err
	case result == "paused":
		s.explain(ctx, r, op, "restricted_mode")
		return nil
	case result != "started":
		log.Info("not merged", "start_merge", result) // the next look sees what has changed
		return nil
	}
	op.State = "Merging"
	// From here on the operation is claimed. Every path below has to give the claim back, so
	// a signal to stop the process has to wait until then.
	return s.merge(context.WithoutCancel(ctx), r, op, verdict.Person, main)
}

// merge is steps 6 to 8. The process holds the claim.
func (s *Service) merge(ctx context.Context, r *repository, op journal.Operation, reviewer, main string) error {
	log, looked := logger(op), time.Now()
	why, tree, err := s.lastLook(ctx, r, op, reviewer, main)
	if err != nil {
		log.Warn("the last look failed", "error", err.Error())
		why = "forge_unavailable"
	}
	switch {
	case why == "base_changed":
		log.Info("conflict")
		if err := s.move(ctx, op, "Conflict", why, nil); err != nil {
			return err
		}
		s.show(ctx, r, op, why, "failure")
		return nil
	case why == "ok" && time.Since(looked) > s.MergeTimeout/2:
		// The process stood still. Another one may have given the claim back meanwhile, and
		// this merge must not arrive after the operation was withdrawn.
		why = "repository_busy"
		fallthrough
	case why != "ok":
		return s.back(ctx, r, op, why)
	}

	called := time.Now()
	err = s.Forge.Merge(ctx, op.Tenant.Repository, op.Number, op.Head, fmt.Sprintf("Merge %s of %s (%s)", op.Type, op.App, op.Release()))
	took, outcome := time.Since(called), "merged"
	if refused, clear := err.(*forge.StatusError); clear {
		mergeTime.WithLabelValues("refused").Observe(took.Seconds())
		log.Info("the forge refused the merge", "status", refused.Status, "message", refused.Message)
		return s.back(ctx, r, op, refusal(refused))
	}
	if err != nil {
		outcome = "unclear"
	}
	mergeTime.WithLabelValues(outcome).Observe(took.Seconds())
	var merged string
	if err == nil {
		merged, err = r.clone.Fetch(ctx, op.Number)
	}
	if err != nil {
		log.Warn("the merge has no clear answer", "error", err.Error())
		return s.move(ctx, op, "ReconciliationRequired", "merge_unresolved", nil)
	}
	if valid, err := mergerules.CheckAfterMerge(ctx, r.clone.Repository, merged, op.Head, main, tree); err != nil {
		return err
	} else if !valid {
		s.protectionFailed(ctx, r, op, merged)
		return s.move(ctx, op, "ReconciliationRequired", "outside_change", nil)
	}
	log.Info("merged", "head", op.Head, "commit", merged, "reviewer", reviewer,
		"last_look_to_answer_ms", time.Since(looked).Milliseconds(), "call_ms", took.Milliseconds())
	return s.approved(ctx, r, op, merged, tree)
}

// lastLook is step 6: read everything again while holding the claim.
func (s *Service) lastLook(ctx context.Context, r *repository, op journal.Operation, reviewer, main string) (why, tree string, err error) {
	proposal, err := s.Forge.Proposal(ctx, op.Tenant.Repository, op.Number)
	if err != nil {
		return "", "", err
	}
	if proposal.State != "open" || proposal.Head.SHA != op.Head {
		return "proposal_changed", "", nil
	}
	now, err := r.clone.Fetch(ctx, op.Number)
	if err != nil {
		return "", "", err
	}
	// Nobody else may move main while this process holds the claim, and what this one merged
	// last has to be there.
	last, err := s.Journal.LastMerge(ctx, op.Tenant.ID)
	if err != nil {
		return "", "", err
	}
	if outside, err := changedOutside(ctx, r.clone, op.Tenant, now, last); err != nil {
		return "", "", err
	} else if outside || now != main {
		return "outside_change", "", nil
	}
	why, tree, err = s.check(ctx, r, op, main)
	if err != nil || why != "ok" {
		return why, "", err
	}
	if deploys(op) {
		if found, err := s.denied(op); err != nil {
			return "", "", err
		} else if len(found) > 0 {
			return "policy_blocked", "", nil
		}
		image, err := imageOf(op)
		if err != nil {
			return "", "", err
		}
		if approved, err := s.stillApproved(ctx, image); err != nil {
			slog.Warn("the ledger cannot be read", "operation", op.ID, "error", err.Error())
			s.mind(ctx, err)
			return "image_unverified", "", nil
		} else if !approved {
			return "image_revoked", "", nil
		}
	}
	// The reviews last, because a person can still change them.
	verdict, err := s.verdict(ctx, op)
	switch {
	case err != nil:
		return "", "", err
	case verdict.Result == "approval_not_independent":
		return verdict.Result, "", nil
	case verdict.Result != "approved" || verdict.Person != reviewer:
		return "awaiting_review", "", nil
	}
	return "ok", tree, nil
}

// check compares the proposal with the request, and returns the tree that its merge has to have.
func (s *Service) check(ctx context.Context, r *repository, op journal.Operation, main string) (why, tree string, err error) {
	proposed, err := op.Proposed()
	if err != nil {
		return "", "", err
	}
	history, err := s.Journal.MergeCommits(ctx, op.Tenant.ID)
	if err != nil {
		return "", "", err
	}
	return mergerules.CheckBeforeMerge(ctx, r.clone.Repository, proposed, op.Head, main, history, op.Tenant.FirstCommit)
}

// refusal gives the reason code for a merge that the forge has clearly refused.
func refusal(answer *forge.StatusError) string {
	switch {
	case strings.Contains(answer.Message, "Does not have enough approvals"):
		return "awaiting_review" // the forge's own rule needs an approval as well, until the merge is on main
	case strings.HasPrefix(answer.Message, "Please try again later"):
		return "repository_busy" // main has just moved, and the forge checks this proposal again
	case answer.Status == http.StatusConflict:
		return "proposal_changed"
	}
	return "forge_unavailable" // it does not merge although nothing is wrong with the proposal, so an operator has to look
}

func (s *Service) verdict(ctx context.Context, op journal.Operation) (v mergerules.Verdict, err error) {
	return Verdict(ctx, s.Journal, s.Forge, op)
}

// Verdict judges what the forge holds about the review of an operation's proposal.
func Verdict(ctx context.Context, book *journal.Journal, f *forge.Client, op journal.Operation) (v mergerules.Verdict, err error) {
	principalOf, maintainers, err := book.People(ctx, op.Tenant.ID)
	if err != nil {
		return v, err
	}
	found, err := f.Reviews(ctx, op.Tenant.Repository, op.Number)
	if err != nil {
		return v, err
	}
	reviews := make([]mergerules.Review, len(found))
	for i, r := range found {
		reviews[i] = mergerules.Review{Account: r.User.ID, State: r.State, Commit: r.Commit, Dismissed: r.Dismissed}
	}
	return mergerules.ReviewResult(reviews, op.Head, op.Requester.ID, principalOf, maintainers), nil
}

// deploys reports whether an operation brings a release that runs. An app whose image was
// revoked, or that today's rules no longer allow, can still be retired and archived.
func deploys(op journal.Operation) bool { return op.Type != "decommission" && op.Type != "archive" }

// denied checks the release against the rules in force now. They can be stricter than when
// the request was accepted.
func (s *Service) denied(op journal.Operation) ([]policy.Violation, error) {
	spec, err := op.Application()
	if err != nil {
		return nil, err
	}
	return append(policy.Invalid(spec), policy.Denied(spec, s.Registry, op.Tenant.Quota())...), nil
}

// settle is step 9: find out whether a merge without a clear answer reached main. It
// returns "settled", "waiting" while that can still change, or "outside_change" if main
// holds a merge that nobody has validated. Then only the operator can go on.
//
// The merge timeout counts only while the forge answers. A forge that was frozen, for
// example because the computer slept, still finishes old calls after it wakes up. It also
// starts anew with every claim that this process sees. So even a second instance that was
// started by mistake cannot end the claim of a merge that is still running.
func (s *Service) settle(ctx context.Context, r *repository, op journal.Operation, last string) (string, error) {
	log, claim := logger(op), fmt.Sprint(op.ID, " ", op.Version)
	seen, known := r.unsettled[claim]
	if !known {
		clear(r.unsettled) // a repository has one claim at a time
		seen = time.Now()
		r.unsettled[claim] = seen
	}
	quiet := min(time.Since(seen), s.Forge.Steady())
	if quiet < s.MergeTimeout {
		if !known {
			log.Info("waiting for an old merge call", "seconds_left", (s.MergeTimeout - quiet).Round(time.Second).Seconds())
		}
		return "waiting", nil
	}
	main, err := r.clone.Fetch(ctx, op.Number)
	if err != nil {
		return "", err
	}
	merges, err := r.clone.Git(ctx, "log", "--first-parent", "--format=%H %P", main)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(merges, "\n") {
		commit := strings.Fields(line) // the merge, its first parent, its second parent
		if len(commit) != 3 || commit[2] != op.Head {
			continue
		}
		why, tree, err := s.check(ctx, r, op, commit[1])
		if err != nil {
			return "", err
		}
		valid, err := mergerules.CheckAfterMerge(ctx, r.clone.Repository, commit[0], op.Head, commit[1], tree)
		if err != nil {
			return "", err
		}
		// The commit before it has to be one that the last look could have seen. Otherwise the
		// merge has brought in a change that nobody has reviewed.
		outside, err := changedOutside(ctx, r.clone, op.Tenant, commit[1], last)
		if err != nil {
			return "", err
		}
		if why != "ok" || !valid || outside {
			s.protectionFailed(ctx, r, op, commit[0])
			_, err := s.Journal.Explain(ctx, op.ID, op.State, "outside_change", nil)
			return "outside_change", err
		}
		log.Info("found the merge on main", "commit", commit[0])
		return "settled", s.approved(context.WithoutCancel(ctx), r, op, commit[0], tree)
	}
	log.Info("the merge never reached main", "main", main)
	return "settled", s.move(ctx, op, "AwaitingApproval", "", journal.Evidence{"main_commit": main})
}

// approved records a merge that is on main and valid, and goes on with step 10 at once.
func (s *Service) approved(ctx context.Context, r *repository, op journal.Operation, merge, tree string) error {
	if err := s.move(ctx, op, "Approved", "", journal.Evidence{"merge_commit": merge, "merge_tree": tree}); err != nil {
		return err
	}
	delete(r.attempts, op.ID)
	merged, err := s.Journal.Operation(ctx, op.ID) // now with its reviewer, policy version and merge commit
	if err != nil {
		return err
	}
	s.show(ctx, r, merged, "", "success")
	s.record(ctx, r, merged)
	return nil
}

// protectionFailed stops all new work, because main holds a merge that nobody has validated.
// Only an administrator who has changed the rule on main can have caused that. The journal
// hears first what main holds, so nobody can open the platform again before main is put right.
func (s *Service) protectionFailed(ctx context.Context, r *repository, op journal.Operation, merge string) {
	if r.alarmed != merge {
		r.alarmed = merge
		logger(op).Error("main holds a merge that was not validated", "alert", "outside_change", "commit", merge)
	}
	if err := s.noteOutside(ctx, op.Tenant, merge); err != nil {
		slog.Error("cannot tell the journal about an outside change", "tenant", op.Tenant.Name, "error", err.Error())
	}
	s.restrict(ctx, "main of "+op.Tenant.Name+" holds the merge "+merge+", which was not validated")
}

func (s *Service) restrict(ctx context.Context, why string) {
	if stopped, err := s.Journal.RestrictWrites(ctx, why); err != nil {
		slog.Error("cannot switch to restricted mode", "error", err.Error())
	} else if stopped {
		slog.Error("switched to restricted mode", "alert", "restricted_mode", "reason", why)
	}
}

// mind stops all new work if an error says that the ledger cannot be trusted.
func (s *Service) mind(ctx context.Context, err error) {
	if errors.Is(err, ledger.ErrBehind) {
		s.restrict(ctx, "the recovery ledger was replaced by an old copy")
	}
}

// move changes the state. An operation that is no longer in the expected state is an
// error here, because this process holds the merge claim.
func (s *Service) move(ctx context.Context, op journal.Operation, to, why string, evidence journal.Evidence) error {
	moved, err := s.Journal.Move(ctx, op.ID, op.State, to, why, evidence)
	if err == nil && !moved {
		err = fmt.Errorf("operation %s is no longer in %s", op.ID, op.State)
	}
	return err
}

// back gives the claim back. The next attempt waits, and longer every time.
func (s *Service) back(ctx context.Context, r *repository, op journal.Operation, why string) error {
	logger(op).Info("not merged", "reason", why, "after_claim", true)
	delay := min(max(2*r.attempts[op.ID].delay, s.Interval), longestDelay)
	r.attempts[op.ID] = attempt{time.Now().Add(delay), delay}
	if err := s.move(ctx, op, "AwaitingApproval", why, nil); err != nil {
		return err
	}
	op.State = "AwaitingApproval"
	s.show(ctx, r, op, why, "pending")
	return nil
}

// close ends an operation that has not begun to merge. by is the reviewer who rejected it, or
// "" for the process itself.
func (s *Service) close(ctx context.Context, r *repository, op journal.Operation, to, why, by string) error {
	result, err := s.Journal.CloseBeforeMerge(ctx, op.ID, to, why, by, nil)
	if err != nil {
		return err
	}
	logger(op).Info("closed", "state", to, "reason", why, "journal", result)
	if result == "closed" {
		op.State = to
		s.show(ctx, r, op, why, "failure")
	}
	return nil
}
