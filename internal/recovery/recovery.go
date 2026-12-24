// Package recovery puts the platform's stores together again after one of them was lost 
// (docs/internals.md, Restore of the platform). It compares the journal, the tenants' repositories in the forge, their mirrors, the
// ledger and the copies of the images, and gives each of them what the others prove.
//
// It never guesses. What nobody can prove stays as it is. The report names it, and a person decides.
// Everything can be repeated: a second run finds what the first one has done.
package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"sanad.internal/internal/emergency"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/images"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
	"sanad.internal/internal/mergerules"
	"sanad.internal/internal/mergeservice"
	"sanad.internal/internal/onboarding"
	"sanad.internal/internal/remote"
)

// ErrUndecided means that something has to be decided before the recovery can go on. The report
// says what. The platform stays closed until then.
var ErrUndecided = errors.New("the recovery cannot end before a person has decided what the report names")

// Recovery is the way to every store, with the rights of the operator.
type Recovery struct {
	Journal     *journal.Journal
	Forge       *forge.Client // as a site administrator
	Account     string        // the name of that administrator
	Store       string        // the recovery store: FOLDER, or USER@HOST:FOLDER
	Copies      []string      // other copies of the ledger that have survived. One that does not exist does no harm
	Environment string
	Images      images.Keeper
	Policy      string // the commit of the admission rules in force
	Data        string // folder for local copies, which can always be rebuilt

	Reason    string    // why something was lost. Without a reason, Run only looks
	Incident  time.Time // when that was
	ForgeFrom time.Time // when the copy was made from which the forge came back, or zero if it was not lost

	Say       func(format string, args ...any) // gets every line of the report as it is found
	report    Report
	book      *ledger.Ledger
	merges    []ledger.Merged // of all tenants, for the recovery point
	proven    struct{ mirrored, recorded map[string]bool }
	undecided int               // how many things keep the recovery from ending
	wanted    map[string]string // the images of the merges that the journal has lost, by their digest

	// What a run that only looks would have changed until now, by the ID of the operation. Otherwise it
	// would not see what follows from its own steps.
	imagined map[string]journal.Operation
}

// Report is what a recovery has found and done. The journal keeps it.
type Report struct {
	Reason       string    `json:"reason,omitzero"`
	Incident     time.Time `json:"incident"`
	JournalUntil time.Time `json:"journalUntil,omitzero"` // the newest entry of a journal that came back from a copy, or journal.Nothing
	ForgeFrom    time.Time `json:"forgeFrom,omitzero"`
	Epoch        string    `json:"epoch"`
	Point        time.Time `json:"recoveryPoint"` // until then, nothing is missing in any store
	Done         []string  `json:"done"`          // or what would be done
	Lost         []string  `json:"lost"`
	Open         []string  `json:"open"` // what a person has to do
}

func (r *Recovery) looking() bool { return r.Reason == "" }

// do carries a step out, unless this run only looks. what describes it as if it had happened.
func (r *Recovery) do(what string, step func() error) error {
	if r.looking() {
		r.Say("would do: %s", what)
	} else if err := step(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	} else {
		r.Say("done: %s", what)
	}
	r.report.Done = append(r.report.Done, what)
	return nil
}

func (r *Recovery) lost(format string, args ...any) {
	what := fmt.Sprintf(format, args...)
	r.Say("lost: %s", what)
	r.report.Lost = append(r.report.Lost, what)
}

// left notes something that a person has to do. The recovery itself can end before that.
func (r *Recovery) left(format string, args ...any) {
	what := fmt.Sprintf(format, args...)
	r.Say("to do: %s", what)
	r.report.Open = append(r.report.Open, what)
}

// decide notes something that keeps the recovery from ending.
func (r *Recovery) decide(format string, args ...any) {
	r.undecided++
	r.left(format, args...)
}

// Run goes through all stores once. With a reason it also changes them, and then the platform is
// restricted: what had begun goes on, and an administrator opens it for new work.
func (r *Recovery) Run(ctx context.Context) (Report, error) {
	r.report = Report{Reason: r.Reason, Incident: r.Incident.UTC(), ForgeFrom: r.ForgeFrom, Done: []string{}, Lost: []string{}, Open: []string{}}
	r.proven.mirrored, r.proven.recorded = map[string]bool{}, map[string]bool{}
	r.wanted, r.imagined = map[string]string{}, map[string]journal.Operation{}
	unlock, err := r.Journal.Lock(ctx)
	if err != nil {
		return r.report, err
	}
	defer unlock()
	if err := r.openLedger(ctx); err != nil {
		return r.report, fmt.Errorf("the ledger: %w", err)
	}
	if err := r.begin(ctx); err != nil {
		return r.report, err
	}
	tenants, err := r.Journal.Tenants(ctx)
	if err != nil {
		return r.report, err
	}
	known, err := r.book.Tenants(ctx)
	if err != nil {
		return r.report, err
	}
	for _, name := range known {
		if !slices.ContainsFunc(tenants, func(t journal.Tenant) bool { return t.Name == name }) {
			r.decide("the journal does not know the tenant %s, and the ledger does. Set it up again with make tenant and its file, and then repeat this", name)
		}
	}
	if err := r.accounts(ctx); err != nil {
		return r.report, err
	}
	for _, t := range tenants {
		if err := r.tenant(ctx, t); err != nil {
			return r.report, fmt.Errorf("%s: %w", t.Name, err)
		}
	}
	copied, err := r.images(ctx)
	if err != nil {
		return r.report, fmt.Errorf("the images: %w", err)
	}
	until := r.report.JournalUntil
	if until.IsZero() {
		until = r.report.Incident
	}
	r.report.Point = ledger.RecoveryPoint(r.report.Incident, until, r.merges, r.proven.mirrored, r.proven.recorded, copied)
	if r.undecided > 0 {
		return r.report, ErrUndecided
	}
	if r.looking() {
		return r.report, nil
	}
	return r.report, r.Journal.FinishRecovery(ctx, r.report, r.report.Point)
}

// openLedger takes the copy of the ledger that contains the others, and brings the recovery store up
// to it. It refuses a ledger that lacks the last position that the journal has relied on.
func (r *Recovery) openLedger(ctx context.Context) error {
	store, err := remote.Parse(r.Store)
	if err != nil {
		return err
	}
	main := r.Store + "/ledger.git"
	there, err := store.Run(ctx, nil, `if [ -d "$folder/ledger.git" ]; then echo yes; fi`)
	if err != nil {
		return err // the store does not answer, which is no loss of it
	}
	var copies []string
	if there != "" {
		copies = append(copies, main)
	}
	for _, copy := range r.Copies {
		if folder, err := remote.Parse(copy); err != nil {
			return err
		} else if found, err := folder.Run(ctx, nil, `if [ -d "$folder" ]; then echo yes; fi`); err != nil {
			return err
		} else if found != "" {
			copies = append(copies, copy)
		}
	}
	if len(copies) == 0 {
		return errors.New("no copy of it has survived. Nobody can prove a merge, a removed app or a revoked image without it, so call the recovery approver")
	}
	newest, err := ledger.Newest(ctx, copies)
	if err != nil {
		return fmt.Errorf("%w. Call the recovery approver", err)
	}
	if newest != main {
		if err := r.do("the recovery store has the whole ledger again, from "+newest, func() error {
			if err := ledger.CreateStore(ctx, main); err != nil {
				return err
			}
			return ledger.Forward(ctx, newest, main)
		}); err != nil {
			return err
		}
	}
	if !r.looking() {
		newest = main
	}
	if r.book, err = ledger.Open(ctx, filepath.Join(r.Data, "ledger.git"), newest, r.Environment); err != nil {
		return err
	}
	r.book.As("operator")
	settings, err := r.Journal.Settings(ctx)
	if err != nil {
		return err
	}
	if err := r.book.Require(ctx, settings.LedgerCommit); err != nil {
		return fmt.Errorf("no surviving copy holds the last position that the platform has relied on (%s). Call the recovery approver: %w", settings.LedgerCommit, err)
	}
	return nil
}

// begin starts the recovery in an epoch of its own, or goes on with one that has begun.
func (r *Recovery) begin(ctx context.Context) error {
	epoch, err := r.book.Epoch(ctx)
	if err != nil {
		return err
	}
	begun, going, err := r.Journal.Recovering(ctx)
	if err != nil {
		return err
	}
	r.report.Epoch = epoch
	if going && begun.Epoch == epoch {
		r.report.Incident, r.report.JournalUntil = begun.Incident.UTC(), begun.Until.UTC()
		r.Say("the recovery that began in the epoch %s goes on", epoch)
	} else {
		if r.report.JournalUntil, err = r.Journal.RestoredUntil(ctx); err != nil {
			return err
		}
		r.report.JournalUntil = r.report.JournalUntil.UTC()
		if err := r.do("a new recovery epoch began, so every request from before is known as such", func() error {
			next, err := r.book.AdvanceEpoch(ctx, epoch, r.Reason)
			if err != nil {
				return err
			}
			head, err := r.book.Head(ctx)
			if err != nil {
				return err
			}
			r.report.Epoch = next
			return r.Journal.BeginRecovery(ctx, next, head, r.Reason, r.Incident)
		}); err != nil {
			return err
		}
	}
	const rest = "that nothing below brings back. A client that asks for it again is told so"
	switch until := r.report.JournalUntil; {
	case until.Equal(journal.Nothing):
		r.lost("every entry of the journal from before the loss at %s "+rest, stamp(r.report.Incident))
	case !until.IsZero() && until.Before(r.report.Incident):
		r.lost("every entry of the journal between %s and the loss at %s "+rest, stamp(until), stamp(r.report.Incident))
	}
	return nil
}

// accounts forgets the owner of every account that the forge does not have any more, or whose number
// belongs to another account now. Otherwise the approvals of the new one would count for the old owner.
func (r *Recovery) accounts(ctx context.Context) error {
	known, err := r.Journal.EveryAccount(ctx)
	if err != nil {
		return err
	}
	missing := false
	for _, account := range known {
		name, err := r.Forge.AccountName(ctx, account.Number)
		if err != nil {
			return fmt.Errorf("the forge: %w", err)
		}
		if name != "" && name == account.Name {
			continue
		}
		missing = true
		if err := r.do(fmt.Sprintf("the journal no longer says that the account %d in the forge belongs to %s, because the forge has %s", account.Number, account.Owner,
			map[bool]string{true: "no such account", false: "another one with that number"}[name == ""]),
			func() error { return r.Journal.Unlink(ctx, account.Number) }); err != nil {
			return err
		}
	}
	if missing {
		r.left("run make tenant for every tenant, so that everybody gets an account in the forge again")
	}
	return nil
}

// tenant compares everything that concerns one tenant.
func (r *Recovery) tenant(ctx context.Context, t journal.Tenant) error {
	desk := emergency.Desk{Forge: r.Forge, Account: r.Account, Journal: r.Journal, Say: func(string, ...any) {}}
	clone, main, mirror, err := r.history(ctx, desk, t)
	if err != nil || main == "" {
		return err
	}
	undecided := r.undecided
	last, err := r.compareMerges(ctx, t, clone, main)
	if err != nil || r.undecided > undecided {
		return err
	}
	if err := r.compareProposals(ctx, t, clone, main); err != nil {
		return err
	}
	if last != "" && last != mirror {
		if behind, err := clone.Contains(ctx, last, orFirst(mirror, t)); err != nil {
			return err
		} else if behind {
			if err := r.do("the mirror of "+t.Name+" holds every merge", func() error { return r.mirror(ctx, clone, last, t) }); err != nil {
				return err
			}
			if err := r.note(ctx, clone, last, r.proven.mirrored); err != nil {
				return err
			}
		}
	}
	if r.looking() {
		return nil
	}
	// Somebody may have had emergency access when the journal was lost, or the rule on main is the one
	// from an old copy.
	if _, err := desk.End(ctx, t.Name); err != nil {
		r.left("the rule on main of %s cannot be brought into force yet (%s). Run make tenant with its file", t.Name, err)
	}
	return nil
}

func orFirst(commit string, t journal.Tenant) string {
	if commit == "" {
		return t.FirstCommit
	}
	return commit
}

func (r *Recovery) address(t journal.Tenant) string { return r.Store + "/mirrors/" + t.Name + ".git" }

func (r *Recovery) mirror(ctx context.Context, clone *forge.Clone, commit string, t journal.Tenant) error {
	if err := ledger.CreateStore(ctx, r.address(t)); err != nil {
		return err
	}
	return ledger.Mirror(ctx, clone.Repository, commit, r.address(t))
}

// history makes sure that the forge holds at least what the mirror does, and returns main. It is
// "" if nobody can go on with this tenant.
func (r *Recovery) history(ctx context.Context, desk emergency.Desk, t journal.Tenant) (clone *forge.Clone, main, mirror string, err error) {
	store, err := remote.Parse(r.address(t))
	if err != nil {
		return nil, "", "", err
	}
	there, err := store.Run(ctx, nil, `if [ -d "$folder" ]; then echo yes; fi`)
	if err != nil {
		return nil, "", "", err
	}
	// Whether the forge has the repository at all.
	found, err := r.Forge.CanRead(ctx, t.Repository)
	if err != nil {
		return nil, "", "", err
	}
	if !found {
		if there == "" {
			r.decide("the forge has lost the repository of %s, and there is no mirror of it", t.Name)
			return nil, "", "", nil
		}
		if err := r.do("the forge has the repository of "+t.Name+" again, from its mirror", func() error {
			first, err := onboarding.Repository(ctx, r.Forge, t.Repository, r.address(t), func(string, ...any) {})
			if err == nil && first != t.FirstCommit {
				err = fmt.Errorf("it begins with %s, and the journal knows %s", first, t.FirstCommit)
			}
			return err
		}); err != nil {
			return nil, "", "", err
		}
		r.left("run make tenant for %s, which gives everybody their rights in the new repository", t.Name)
	}
	if clone, err = r.Forge.Clone(ctx, filepath.Join(r.Data, t.Name+".git"), t.Repository); err != nil {
		return nil, "", "", err
	}
	if found || !r.looking() {
		if main, err = clone.Fetch(ctx); err != nil {
			return nil, "", "", err
		}
	}
	if there != "" {
		if mirror, err = ledger.Mirrored(ctx, clone.Repository, r.address(t)); err != nil {
			return nil, "", "", err
		}
	}
	if mirror != "" {
		if err := r.note(ctx, clone, mirror, r.proven.mirrored); err != nil {
			return nil, "", "", err
		}
	}
	if main == "" {
		main = mirror // the forge would have the same after the step above
	}
	if mirror == "" || mirror == main {
		return clone, main, mirror, nil
	}
	if ahead, err := clone.Contains(ctx, main, mirror); err != nil || ahead {
		return clone, main, mirror, err // the last merge has not reached the mirror, or main was changed from outside
	}
	if behind, err := clone.Contains(ctx, mirror, main); err != nil {
		return nil, "", "", err
	} else if !behind {
		r.decide("main of %s and its mirror have diverged: the forge holds %s and the mirror holds %s. Call the recovery approver", t.Name, main, mirror)
		return nil, "", "", nil
	}
	count, err := clone.Git(ctx, "rev-list", "--count", "--first-parent", main+".."+mirror)
	if err != nil {
		return nil, "", "", err
	}
	err = r.do(fmt.Sprintf("main of %s has %s merges again that the forge had lost, from the mirror", t.Name, count), func() error {
		return desk.Forward(ctx, t.Name, clone, mirror)
	})
	return clone, mirror, mirror, err
}

// note marks every commit on the way to this one.
func (r *Recovery) note(ctx context.Context, clone *forge.Clone, commit string, into map[string]bool) error {
	all, err := clone.Git(ctx, "rev-list", "--first-parent", commit)
	for _, one := range strings.Fields(all) {
		into[one] = true
	}
	return err
}

// step is one commit on main, from the oldest to the newest.
type step struct {
	commit, parent, head string // head is the commit that was merged, or "" for a commit without a proposal
	at                   time.Time
	release              string        // that the journal knows for it
	record               *ledger.Merge // that the ledger has for it
}

// compareMerges gives the journal every merge that it does not know, in the order in which they
// reached main. It returns the last merge that somebody can prove, or "" if there is none.
func (r *Recovery) compareMerges(ctx context.Context, t journal.Tenant, clone *forge.Clone, main string) (last string, err error) {
	undecided := r.undecided
	records, err := r.book.Merges(ctx, t.Name)
	if err != nil {
		return "", err
	}
	known, err := r.Journal.MergeCommits(ctx, t.ID)
	if err != nil {
		return "", err
	}
	releases := map[string]string{}
	for release, commit := range known {
		releases[commit] = release
	}
	lines, err := clone.Git(ctx, "log", "--first-parent", "--reverse", "--format=%H %ct %P", main)
	if err != nil {
		return "", err
	}
	var steps []step
	proven := -1 // the last one that somebody can prove. Whatever came before it was settled at that time
	for line := range strings.Lines(lines) {
		words := strings.Fields(line)
		seconds, err := strconv.ParseInt(words[1], 10, 64)
		if err != nil {
			return "", err
		}
		s := step{commit: words[0], at: time.Unix(seconds, 0).UTC(), release: releases[words[0]]}
		if len(words) > 2 {
			s.parent = words[2]
		}
		if len(words) > 3 {
			s.head = words[3]
		}
		if record, found := records[s.commit]; found {
			s.record = &record
			r.proven.recorded[s.commit] = true
			delete(records, s.commit)
		}
		if s.release != "" || s.record != nil {
			proven = len(steps)
		}
		steps = append(steps, s)
	}
	for _, record := range records {
		// The merge itself is gone from the forge and from the mirror, so nobody can bring it back.
		r.merges = append(r.merges, ledger.Merged{At: record.MergedAt, Commit: record.MergeCommit, Digests: record.ImageDigests})
		r.lost("the merge %s of %s in %s (operation %s). The ledger proves it, and no repository has it", short(record.MergeCommit), record.App, t.Name, record.Operation)
	}
	for release, commit := range known {
		if !slices.ContainsFunc(steps, func(s step) bool { return s.commit == commit }) {
			r.decide("the journal knows the merge %s of %s (%s), and neither the forge nor the mirror has it. Call the recovery approver", short(commit), t.Name, release)
		}
	}
	if r.undecided > undecided {
		return "", nil
	}
	restored := 0
	for i, s := range steps {
		if s.release != "" {
			last = s.commit
			merged := ledger.Merged{At: s.at, Commit: s.commit}
			if s.record != nil {
				merged.Digests = s.record.ImageDigests
			}
			r.merges = append(r.merges, merged)
			r.proven.recorded[s.commit] = true // the journal has the same, until the merge service has written the record
			continue
		}
		if s.record == nil && s.head != "" && i > proven {
			if s.record, err = r.prove(ctx, t, clone, s); err != nil {
				return "", err
			}
		}
		if s.record == nil {
			continue
		}
		if err := r.bringBack(ctx, t, clone, s); err != nil {
			return "", err
		}
		if r.undecided > undecided {
			return "", nil
		}
		last = s.commit
		r.merges = append(r.merges, ledger.Merged{At: s.at, Commit: s.commit, Digests: s.record.ImageDigests})
		restored++
	}
	if restored == 0 {
		r.Say("%s: the journal knows every merge on main that somebody can prove", t.Name)
	}
	if outside, err := mergerules.ChangedOutside(ctx, clone.Repository, main, orFirst(last, t)); err != nil {
		return "", err
	} else if outside {
		waiting, err := r.inState(ctx, t, "Merging", "ReconciliationRequired")
		if err != nil {
			return "", err
		}
		if len(waiting) > 0 && steps[len(steps)-1].head == waiting[0].Head {
			return last, nil // the merge service holds the claim of this very merge, and settles it when it runs again
		}
		r.left("main of %s holds %s, and nobody can prove who asked for that and who approved it. Before the platform can open, run make put-back TENANT=%s. Whoever wanted the change asks for it again", t.Name, short(main), t.Name)
		if !r.looking() {
			if _, err := r.Journal.NoteOutsideChange(ctx, t.ID, main); err != nil {
				return "", err
			}
		}
	}
	return last, nil
}

// prove finds out about a merge that has no record, because the loss came before the merge service
// could write one. The journal has to know the request, and the forge the approval. Then this writes
// the record. Otherwise it returns nil.
func (r *Recovery) prove(ctx context.Context, t journal.Tenant, clone *forge.Clone, s step) (*ledger.Merge, error) {
	operation, err := mergerules.OperationOf(ctx, clone.Repository, s.head)
	if err != nil || operation == "" {
		return nil, err
	}
	op, err := r.Journal.Operation(ctx, operation)
	if errors.Is(err, journal.ErrNotFound) || err == nil && (op.Tenant.ID != t.ID || op.Closed()) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if op.State == "Merging" || op.State == "ReconciliationRequired" {
		return nil, nil // the journal has everything about it, and the merge service settles it
	}
	if op.Head != s.head {
		op.Head = s.head
		if op.Number, err = clone.ProposalOf(ctx, s.head); err != nil || op.Number == 0 {
			return nil, err
		}
	}
	verdict, err := mergeservice.Verdict(ctx, r.Journal, r.Forge, op)
	if forge.IsMissing(err) {
		return nil, nil // the forge has lost the proposal, and with it the approval
	} else if err != nil {
		return nil, err
	}
	if verdict.Result != "approved" {
		r.Say("%s: the merge %s has no approval that counts (%s)", t.Name, short(s.commit), verdict.Result)
		return nil, nil
	}
	proposed, err := op.Proposed()
	if err != nil {
		return nil, err
	}
	history, err := r.Journal.MergeCommits(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	why, tree, err := mergerules.CheckBeforeMerge(ctx, clone.Repository, proposed, s.head, s.parent, history, t.FirstCommit)
	if err != nil {
		return nil, err
	}
	valid := false
	if why == "ok" {
		if valid, err = mergerules.CheckAfterMerge(ctx, clone.Repository, s.commit, s.head, s.parent, tree); err != nil {
			return nil, err
		}
	}
	if !valid {
		r.Say("%s: the merge %s is not what somebody asked for (%s)", t.Name, short(s.commit), why)
		return nil, nil
	}
	op.Reviewer, op.Policy, op.MergeCommit = journal.Person{ID: verdict.Person}, r.Policy, s.commit
	record, err := mergeservice.Evidence(ctx, clone.Repository, op)
	if err != nil {
		return nil, err
	}
	err = r.do(fmt.Sprintf("the merge %s of %s in %s has a record in the ledger now. The journal has the request, and the forge has the approval", short(s.commit), op.App, t.Name), func() error {
		if err := r.mirror(ctx, clone, s.commit, t); err != nil {
			return err
		}
		_, err := r.book.RecordMerge(ctx, t.Name, record)
		return err
	})
	r.proven.mirrored[s.commit], r.proven.recorded[s.commit] = true, true
	return &record, err
}

// bringBack gives the journal one merge that it has lost. An app has one open operation at a time,
// and a repository has one merge at a time. So everything that the journal still shows as open in
// their way has ended before, and only the journal does not know.
func (r *Recovery) bringBack(ctx context.Context, t journal.Tenant, clone *forge.Clone, s step) error {
	record := *s.record
	tree, err := clone.Tree(ctx, s.commit)
	if err != nil {
		return err
	}
	if tree != record.MergeTree || s.head != record.ReviewedHead {
		r.decide("the merge %s of %s in %s is not the one that its record describes. Call the recovery approver", short(s.commit), record.App, t.Name)
		return nil
	}
	open, err := r.inState(ctx, t, "Accepted", "PreparingChange", "AwaitingApproval", "Merging", "ReconciliationRequired",
		"Approved", "Syncing", "Progressing", "Blocked", "ObservationUnknown")
	if err != nil {
		return err
	}
	before := journal.Evidence{"main_commit": s.parent}
	for _, op := range open {
		claims := op.State == "Merging" || op.State == "ReconciliationRequired"
		if op.ID == record.Operation || op.App != record.App && !claims {
			continue
		}
		var path []move
		switch {
		case op.MergeCommit != "":
			path = []move{{"Superseded", "outcome_lost", journal.Evidence{"replaced_by": "rel-" + record.Operation}}}
			more := ""
			if op.Type != "decommission" && op.Type != "archive" {
				more = ". Its release cannot be the target of a rollback any more"
			}
			r.lost("how the %s of %s in %s ended (operation %s)%s", op.Type, op.App, t.Name, op.ID, more)
		case op.App == record.App:
			path = []move{{"Conflict", "base_changed", before}}
			r.lost("how the request to %s %s in %s ended (operation %s). It never merged", op.Type, op.App, t.Name, op.ID)
		default:
			path = []move{{"AwaitingApproval", "", before}}
		}
		if op.MergeCommit == "" && op.State != "ReconciliationRequired" {
			path = append([]move{{"ReconciliationRequired", op.Reason, before}}, path...)
		}
		if err := r.settle(ctx, op, path, "the operation %s of %s in %s is %s", op.ID, op.App, t.Name, path[len(path)-1].to); err != nil {
			return err
		}
	}
	r.imagined[record.Operation] = journal.Operation{ID: record.Operation, Tenant: t, App: record.App, Type: record.Type, State: "Approved", MergeCommit: s.commit}
	spec, err := specOf(ctx, clone, s.commit, record)
	if err != nil {
		return err
	}
	if spec != nil {
		var app struct {
			Image string `json:"image"`
		}
		if err := json.Unmarshal(spec, &app); err != nil {
			return err
		}
		if digest, err := images.Digest(app.Image); err == nil {
			r.wanted[digest] = app.Image
		}
	}
	result := "restored"
	err = r.do(fmt.Sprintf("the journal knows the merge %s again: %s %s in %s (operation %s)", short(s.commit), record.Type, record.App, t.Name, record.Operation), func() (err error) {
		if result, err = r.Journal.RestoreOperation(ctx, t.ID, record, spec); err != nil || result == "closed" {
			return err
		}
		if result == "known" {
			return errors.New("the journal already knew it, with another merge")
		}
		return r.move(ctx, record.Operation, "ReconciliationRequired", move{"Approved", "", journal.Evidence{"merge_commit": s.commit, "merge_tree": tree}})
	})
	if err == nil && result == "closed" {
		r.decide("the ledger proves the merge of the operation %s in %s, and the journal says that it ended without one. Call the recovery approver", record.Operation, t.Name)
	}
	return err
}

type move struct {
	to, reason string
	evidence   journal.Evidence
}

// inState returns the operations of a tenant in one of these states. For a run that only looks, they
// are as they would be by now.
func (r *Recovery) inState(ctx context.Context, t journal.Tenant, states ...string) ([]journal.Operation, error) {
	found, err := r.Journal.InState(ctx, t.ID, states...)
	if err != nil || !r.looking() {
		return found, err
	}
	found = slices.DeleteFunc(found, func(op journal.Operation) bool { _, changed := r.imagined[op.ID]; return changed })
	for _, id := range slices.Sorted(maps.Keys(r.imagined)) {
		if op := r.imagined[id]; op.Tenant.ID == t.ID && slices.Contains(states, op.State) {
			found = append(found, op)
		}
	}
	return found, nil
}

// settle takes an operation along a path, and says so.
func (r *Recovery) settle(ctx context.Context, op journal.Operation, path []move, format string, args ...any) error {
	err := r.do(fmt.Sprintf(format, args...), func() error { return r.walk(ctx, op, path) })
	op.State = path[len(path)-1].to
	r.imagined[op.ID] = op
	return err
}

func (r *Recovery) walk(ctx context.Context, op journal.Operation, path []move) error {
	from := op.State
	for _, m := range path {
		if m.to == "Superseded" && from == "Approved" {
			// The journal's position in the ledger moves with this step.
			head, err := r.book.Head(ctx)
			if err != nil {
				return err
			}
			m.evidence["ledger_commit"] = head
		}
		if err := r.move(ctx, op.ID, from, m); err != nil {
			return err
		}
		from = m.to
	}
	return nil
}

func (r *Recovery) move(ctx context.Context, operation, from string, m move) error {
	moved, err := r.Journal.Move(ctx, operation, from, m.to, m.reason, m.evidence)
	if err == nil && !moved {
		err = fmt.Errorf("the operation %s is no longer in %s. Stop the platform first", operation, from)
	}
	return err
}

// specOf reads the accepted spec from the app's file at a merge. The journal keeps it without the
// lifecycle and the release, which the platform has added. An archive has none.
func specOf(ctx context.Context, clone *forge.Clone, commit string, record ledger.Merge) (json.RawMessage, error) {
	if record.Type == "archive" {
		return nil, nil
	}
	text, err := clone.Git(ctx, "show", commit+":"+mergerules.Path(record.App))
	if err != nil {
		return nil, err
	}
	var file struct {
		Spec map[string]json.RawMessage `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(text), &file); err != nil {
		return nil, fmt.Errorf("%s at %s: %w", mergerules.Path(record.App), commit, err)
	}
	delete(file.Spec, "lifecycle")
	delete(file.Spec, "release")
	return json.Marshal(file.Spec)
}

// compareProposals makes the open proposals ready for a new approval, if the forge has lost them or
// came back from a copy. An approval in a copy may have been taken back later, and nobody would know.
func (r *Recovery) compareProposals(ctx context.Context, t journal.Tenant, clone *forge.Clone, main string) error {
	restored := !r.ForgeFrom.IsZero()
	open, err := r.Forge.OpenProposals(ctx, t.Repository)
	if err != nil && !forge.IsMissing(err) { // a run that only looks has not made the repository again
		return err
	}
	unsettled, err := r.inState(ctx, t, "Merging", "ReconciliationRequired")
	if err != nil {
		return err
	}
	for _, op := range unsettled {
		if merged, err := clone.Contains(ctx, main, op.Head); err != nil {
			return err
		} else if merged {
			continue // the merge service has claimed this one, and settles it
		}
		if there, err := r.proposed(ctx, t, op); err != nil {
			return err
		} else if there && !restored {
			continue // an old call for it could still be running, and the merge service waits for that
		}
		path := []move{{"AwaitingApproval", "awaiting_review", journal.Evidence{"main_commit": main}}}
		if op.State == "Merging" {
			path = append([]move{{"ReconciliationRequired", "merge_unresolved", nil}}, path...)
		}
		if err := r.settle(ctx, op, path, "the operation %s of %s in %s waits for an approval again, because its merge never reached main", op.ID, op.App, t.Name); err != nil {
			return err
		}
	}
	if restored {
		for _, p := range open {
			if err := r.dismiss(ctx, t, p.Number); err != nil {
				return err
			}
		}
	}
	waiting, err := r.inState(ctx, t, "AwaitingApproval")
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, op := range waiting {
		known[op.Head] = true
		if there, err := r.proposed(ctx, t, op); err != nil {
			return err
		} else if there {
			continue
		}
		if err := r.do(fmt.Sprintf("the proposal for %s %s in %s is made again when the platform opens, and needs a new approval (operation %s)", op.Type, op.App, t.Name, op.ID), func() error {
			again, err := r.Journal.ProposeAgain(ctx, op.ID, main)
			if err == nil && !again {
				err = errors.New("it does not wait for an approval any more. Stop the platform first")
			}
			return err
		}); err != nil {
			return err
		}
	}
	_, preparing, err := r.Journal.Proposals(ctx, t.ID)
	if err != nil {
		return err
	}
	for _, p := range open {
		if known[p.Head.SHA] {
			continue
		}
		if _, err := clone.Fetch(ctx, p.Number); err != nil {
			return err
		}
		operation, err := mergerules.OperationOf(ctx, clone.Repository, p.Head.SHA)
		if err != nil {
			return err
		}
		if preparing[operation] {
			continue // the Git worker finds it
		}
		if _, err := r.Journal.Operation(ctx, operation); operation == "" || err == nil {
			continue // one that has ended, or that never was a request. The merge service closes it
		} else if !errors.Is(err, journal.ErrNotFound) {
			return err
		}
		subject, err := clone.Git(ctx, "log", "-1", "--format=%s", p.Head.SHA) // the request and its release
		if err != nil {
			return err
		}
		wanted, _, _ := strings.Cut(subject, ":")
		r.lost("the request to %s in %s, which the platform had accepted (operation %s). Its proposal %d will be closed, and whoever wanted this asks again", wanted, t.Name, operation, p.Number)
	}
	return nil
}

// proposed reports whether the forge has the proposal of an operation.
func (r *Recovery) proposed(ctx context.Context, t journal.Tenant, op journal.Operation) (bool, error) {
	found, err := r.Forge.Proposal(ctx, t.Repository, op.Number)
	if forge.IsMissing(err) {
		return false, nil
	}
	return err == nil && found.Head.SHA == op.Head, err
}

func (r *Recovery) dismiss(ctx context.Context, t journal.Tenant, number int64) error {
	reviews, err := r.Forge.Reviews(ctx, t.Repository, number)
	if err != nil {
		return err
	}
	for _, review := range reviews {
		if review.State != "APPROVED" || review.Dismissed {
			continue
		}
		if err := r.do(fmt.Sprintf("the approval of %s for proposal %d in %s no longer counts, because the forge came back from a copy", review.User.Name, number, t.Name), func() error {
			return r.Forge.Dismiss(ctx, t.Repository, number, review.ID, "The forge came back from a copy. Please review this proposal again.")
		}); err != nil {
			return err
		}
	}
	return nil
}

// images makes sure that the registry and the recovery store have every approved image that an app
// uses or can go back to. It returns which images have a copy on the store.
func (r *Recovery) images(ctx context.Context) (copied map[string]bool, err error) {
	if copied, err = r.Images.Copied(ctx); err != nil {
		return nil, err
	}
	decided, err := r.book.ImageDecisions(ctx)
	if err != nil {
		return nil, err
	}
	names, err := r.Journal.Images(ctx)
	if err != nil {
		return nil, err
	}
	maps.Copy(names, r.wanted)
	for _, digest := range slices.Sorted(maps.Keys(names)) {
		if decided[digest] != "approved" {
			continue
		}
		name := names[digest]
		wrong, err := r.Images.Whole(ctx, name)
		switch {
		case err != nil:
			return nil, err
		case wrong == "" && !copied[digest]:
			if err := r.do("the recovery store has a copy of the image "+name+" again", func() error { return r.Images.Copy(ctx, name, false) }); err != nil {
				return nil, err
			}
			copied[digest] = true
		case wrong == "":
		case !copied[digest]:
			r.lost("the image %s. Neither the registry nor the recovery store has it, so no new Pod can start with it", name)
		default:
			var why error
			if err := r.do("the registry has the image "+name+" again, with its signature and its provenance", func() error {
				why = r.Images.Restore(ctx, name)
				return why
			}); err != nil {
				r.decide("the image %s cannot come back from its copy (%s). Bring it into the registry yourself, or revoke it with make revoke, and then repeat this", name, why)
			}
		}
	}
	return copied, nil
}

func short(commit string) string { return commit[:min(12, len(commit))] }

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }
