package journal_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"sanad.internal/internal/journal"
	"sanad.internal/internal/journal/journaltest"
)

// The rules of the journal are tested in contracts/tests/test_schema.py. These tests show
// that the Go side calls it correctly, each process with its own login.

func TestFortySimultaneousRetriesGiveOneOperation(t *testing.T) {
	lab := journaltest.New(t)
	alpha := lab.Tenant("alpha")
	request := alpha.Request("web", "create")
	var all sync.WaitGroup
	ids, results := make([]string, 40), make([]string, 40)
	start := make(chan struct{})
	for i := range 40 {
		all.Go(func() {
			<-start
			var err error
			if ids[i], results[i], err = lab.API.Accept(t.Context(), request); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	all.Wait()

	created := 0
	for i := range 40 {
		if ids[i] == "" || ids[i] != ids[0] {
			t.Errorf("caller %d got the ID %q, and the first one got %q", i, ids[i], ids[0])
		}
		switch results[i] {
		case "created":
			created++
		case "replayed":
		default:
			t.Errorf("caller %d got the result %q", i, results[i])
		}
	}
	if created != 1 {
		t.Errorf("%d callers created the operation", created)
	}
	found, err := lab.API.Operations(t.Context(), journal.Filter{Tenant: alpha.ID, Limit: 10})
	if err != nil || len(found) != 1 || found[0].ID != ids[0] {
		t.Errorf("the journal holds %d operations: %v", len(found), err)
	}
}

func TestAnOperationComesBackAsItWasAccepted(t *testing.T) {
	lab := journaltest.New(t)
	alpha := lab.Tenant("alpha")
	request := alpha.Request("web", "create")
	id, result, err := lab.API.Accept(t.Context(), request)
	if err != nil || result != "created" {
		t.Fatal(result, err)
	}
	op, err := lab.GitWorker.Operation(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if op.Tenant.Name != "alpha" || op.Tenant.FirstCommit != alpha.FirstCommit || op.App != "web" || op.Type != "create" || op.State != "Accepted" ||
		op.Lifecycle != "lc-"+id || op.Base != "" || op.Requester.ID != alpha.Developer || op.Requester.Name != "dana" || op.Closed() {
		t.Errorf("got %+v", op)
	}
	if wait := time.Until(op.Deadline); wait < 71*time.Hour || wait > 72*time.Hour {
		t.Errorf("the review ends in %s", wait)
	}
	proposal, err := op.Proposed()
	if err != nil {
		t.Fatal(err)
	}
	spec := proposal.Resource["spec"].(map[string]any)
	if spec["release"].(map[string]any)["id"] != "rel-"+id || spec["lifecycle"].(map[string]any)["state"] != "Active" || proposal.BaseRelease != "" {
		t.Errorf("the proposal would hold %v", proposal.Resource)
	}
	if _, err := lab.API.Operation(t.Context(), "00000000-0000-4000-8000-000000000000"); !errors.Is(err, journal.ErrNotFound) {
		t.Errorf("an unknown operation gives %v", err)
	}
}

func TestEachProcessMakesItsOwnStepsAndNoOther(t *testing.T) {
	lab := journaltest.New(t)
	alpha := lab.Tenant("alpha")
	ctx := t.Context()
	id, _, err := lab.API.Accept(ctx, alpha.Request("web", "create"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lab.MergeService.Move(ctx, id, "Accepted", "PreparingChange", "", nil); !journal.IsRefused(err) {
		t.Errorf("the merge service prepared a proposal: %v", err)
	}
	job, found, err := lab.GitWorker.ClaimJob(ctx, "w1", time.Minute)
	if err != nil || !found || job.Operation != id || job.Kind != "propose" {
		t.Fatalf("the job is %+v, %v", job, err)
	}
	if _, found, _ := lab.GitWorker.ClaimJob(ctx, "w2", time.Minute); found {
		t.Error("two workers got the same job")
	}
	step := func(j *journal.Journal, from, to, reason string, evidence journal.Evidence) {
		t.Helper()
		if moved, err := j.Move(ctx, id, from, to, reason, evidence); err != nil || !moved {
			t.Fatalf("%s to %s: %v, %v", from, to, moved, err)
		}
	}
	step(lab.GitWorker, "Accepted", "PreparingChange", "", nil)
	if moved, err := lab.GitWorker.Move(ctx, id, "Accepted", "PreparingChange", "", nil); err != nil || moved {
		t.Errorf("a repeated step gives %v, %v", moved, err)
	}
	step(lab.GitWorker, "PreparingChange", "AwaitingApproval", "awaiting_review", journal.Evidence{"proposal_number": 7, "proposal_head": "h1"})
	if done, err := lab.GitWorker.FinishJob(ctx, job); err != nil || !done {
		t.Errorf("the job was not finished: %v", err)
	}
	if new, err := lab.MergeService.Explain(ctx, id, "AwaitingApproval", "approval_not_independent", nil); err != nil || !new {
		t.Errorf("the reason was not recorded: %v", err)
	}
	if result, err := lab.MergeService.StartMerge(ctx, id, "h1", "base", alpha.Developer, "p2"); err != nil || result != "reviewer_not_eligible" {
		t.Errorf("the requester as the reviewer gives %q, %v", result, err)
	}
	if result, err := lab.MergeService.StartMerge(ctx, id, "h1", "base", alpha.Maintainer, "p2"); err != nil || result != "started" {
		t.Fatalf("got %q, %v", result, err)
	}
	if result, err := lab.API.CloseBeforeMerge(ctx, id, "Cancelled", "withdrawn", alpha.Developer, nil); err != nil || result != "merge_started" {
		t.Errorf("a withdrawal during the merge gives %q, %v", result, err)
	}
	step(lab.MergeService, "Merging", "Approved", "", journal.Evidence{"merge_commit": "m1", "merge_tree": "t1"})
	step(lab.MergeService, "Approved", "Syncing", "", journal.Evidence{"ledger_commit": "l1"})
	step(lab.Observer, "Syncing", "Progressing", "", journal.Evidence{"argo_revision": "m1"})

	if last, err := lab.MergeService.LastMerge(ctx, alpha.ID); err != nil || last != "m1" {
		t.Errorf("the last merge is %q, %v", last, err)
	}
	if history, err := lab.GitWorker.MergeCommits(ctx, alpha.ID); err != nil || history["rel-"+id] != "m1" {
		t.Errorf("the merge commits are %v, %v", history, err)
	}
	settings, err := lab.Observer.Settings(ctx)
	if err != nil || settings.LedgerCommit != "l1" || settings.WriteMode != "open" || settings.Rollout != 15*time.Minute {
		t.Errorf("the settings are %+v, %v", settings, err)
	}
	if closed, err := lab.API.CloseAfterMerge(ctx, id, alpha.Maintainer, journal.Evidence{"comment": "too slow"}); err != nil || !closed {
		t.Errorf("a maintainer cannot stop waiting: %v", err)
	}
	overdue, err := lab.Observer.Overdue(ctx)
	if err != nil || len(overdue) != 1 || overdue[0].ID != id || overdue[0].Reviewer.Name != "mona" || overdue[0].MergeCommit != "m1" {
		t.Errorf("overdue are %+v, %v", overdue, err)
	}
	events, err := lab.API.Events(ctx, id)
	if err != nil || len(events) != 9 {
		t.Fatalf("%d events, %v", len(events), err)
	}
	if last := events[8]; last.Reason != "closed_by_maintainer" || last.Actor.Name != "mona" || last.From != "Progressing" || last.Sequence != 9 {
		t.Errorf("the last event is %+v", last)
	}
	if events[1].Actor.Name != "git-worker" || events[0].Actor.Name != "dana" {
		t.Errorf("the first actors are %+v and %+v", events[0].Actor, events[1].Actor)
	}
}

func TestTheMergeServiceCanOnlyStopNewWork(t *testing.T) {
	lab := journaltest.New(t)
	alpha := lab.Tenant("alpha")
	for _, want := range []bool{true, false} {
		if stopped, err := lab.MergeService.RestrictWrites(t.Context(), "outside_change"); err != nil || stopped != want {
			t.Errorf("stopped %v, %v", stopped, err)
		}
	}
	if _, result, err := lab.API.Accept(t.Context(), alpha.Request("web", "create")); err != nil || result != "restricted_mode" {
		t.Errorf("got %q, %v", result, err)
	}
	if _, err := lab.Observer.RestrictWrites(t.Context(), "x"); !journal.IsRefused(err) {
		t.Errorf("the observer stopped new work: %v", err)
	}
}

func TestPeopleAreFoundByIssuerAndSubject(t *testing.T) {
	lab := journaltest.New(t)
	alpha, beta := lab.Tenant("alpha"), lab.Tenant("beta")
	ctx := t.Context()
	first, err := lab.API.Principal(ctx, "https://issuer", "s-1", "Dana")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := lab.API.Principal(ctx, "https://issuer", "s-1", "Another name"); err != nil || again != first {
		t.Errorf("the same person got %q and %q, %v", first, again, err)
	}
	if other, err := lab.API.Principal(ctx, "https://other", "s-1", "Dana"); err != nil || other == first {
		t.Errorf("the same subject at another issuer is the same person: %v", err)
	}
	roles, err := lab.API.Memberships(ctx, alpha.Developer)
	if err != nil || len(roles) != 1 || roles[0].Tenant.ID != alpha.ID || !roles[0].Has("developer") || roles[0].Has("maintainer") {
		t.Errorf("the developer has %+v, %v", roles, err)
	}
	accounts, maintainers, err := lab.MergeService.People(ctx, alpha.ID)
	if err != nil || accounts[alpha.MaintainerAccount] != alpha.Maintainer || !maintainers[alpha.Maintainer] || maintainers[beta.Maintainer] || maintainers[alpha.Developer] {
		t.Errorf("accounts %v, maintainers %v, %v", accounts, maintainers, err)
	}
}

func TestRunningTheMigrationsAgainChangesNothing(t *testing.T) {
	lab := journaltest.New(t)
	if done, err := journal.Migrate(t.Context(), lab.Owner); err != nil || len(done) != 0 {
		t.Errorf("ran %v, %v", done, err)
	}
}

// After a failed upgrade, somebody may start the old version again. It must not write into tables
// that have changed without its knowledge.
func TestAnOlderVersionLeavesANewerJournalAlone(t *testing.T) {
	lab := journaltest.New(t)
	if _, err := lab.Owner.Exec(t.Context(), `INSERT INTO platform.migrations (version) VALUES (9999)`); err != nil {
		t.Fatal(err)
	}
	if done, err := journal.Migrate(t.Context(), lab.Owner); err == nil || len(done) != 0 || !strings.Contains(err.Error(), "9999") {
		t.Fatalf("it ran %v and said %v", done, err)
	}
}
