package mergeservice

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strconv"
	"time"

	"sanad.internal/internal/cluster"
	"sanad.internal/internal/git"
	"sanad.internal/internal/images"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/ledger"
	"sanad.internal/internal/metrics"
)

// decisions is the list of images that admission reads. Only this process writes it.
var decisions = cluster.List{Namespace: "platform-system", Name: "image-decisions"}

// register is a tenant's list of lifecycles, which admission and the controller read.
func register(t journal.Tenant) cluster.List {
	return cluster.List{Namespace: t.Namespace, Name: "app-lifecycles"}
}

// record is step 10 for a merged operation: its evidence reaches the recovery store, and
// admission learns of its lifecycle. It returns false if that has to be tried again.
func (s *Service) record(ctx context.Context, r *repository, op journal.Operation) bool {
	position, err := s.keep(ctx, r, op)
	if err == nil {
		err = s.move(ctx, op, "Syncing", "", journal.Evidence{"ledger_commit": position})
	}
	if err == nil {
		logger(op).Info("recorded", "ledger_commit", position)
		return true
	}
	logger(op).Warn("the record of a merge is not complete", "error", err.Error())
	s.mind(ctx, err)
	if _, err := s.Journal.Explain(ctx, op.ID, "Approved", "evidence_pending", nil); err != nil {
		slog.Warn("cannot record the reason", "operation", op.ID, "error", err.Error())
	}
	return false
}

// keep returns a position of the ledger that holds everything about the operation. A retry
// writes the same values, so nothing is there twice.
func (s *Service) keep(ctx context.Context, r *repository, op journal.Operation) (string, error) {
	// Only what the platform has merged goes into the mirror. That is not always main itself,
	// because somebody can have changed main outside the platform.
	last, err := s.Journal.LastMerge(ctx, op.Tenant.ID)
	if err != nil {
		return "", err
	}
	if err := ledger.Mirror(ctx, r.clone.Repository, last, s.Mirrors+"/"+op.Tenant.Name+".git"); err != nil {
		return "", fmt.Errorf("the mirror: %w", err)
	}
	entry, err := Evidence(ctx, r.clone.Repository, op)
	if err != nil {
		return "", err
	}
	position, err := s.Ledger.RecordMerge(ctx, op.Tenant.Name, entry)
	if err != nil {
		return "", fmt.Errorf("the merge record: %w", err)
	}
	// An archive changes the lifecycle only later, once Argo CD has seen that the app is gone from main.
	later, err := s.admit(ctx, op, map[string]string{"create": "active", "decommission": "retired"}[op.Type])
	if err != nil {
		return "", fmt.Errorf("the lifecycle: %w", err)
	}
	if later != "" {
		position = later
	}
	return position, nil
}

// Evidence is the merge record of an operation that is on main. Everybody who builds it for the same
// operation gets the same values.
func Evidence(ctx context.Context, repo git.Repository, op journal.Operation) (entry ledger.Merge, err error) {
	tree, err := repo.Tree(ctx, op.MergeCommit)
	if err != nil {
		return entry, err
	}
	// From the commit and not from the clock, so that every retry finds the same time.
	merged, err := repo.Git(ctx, "log", "-1", "--format=%ct", op.MergeCommit)
	if err != nil {
		return entry, err
	}
	seconds, err := strconv.ParseInt(merged, 10, 64)
	if err != nil {
		return entry, err
	}
	entry = ledger.Merge{Operation: op.ID, Type: op.Type, App: op.App, Lifecycle: op.Lifecycle, Requester: op.Requester.ID, Reviewer: op.Reviewer.ID,
		RecoveryEpoch: op.Epoch, IdempotencyKey: op.Key, IntentHash: hex.EncodeToString(op.Intent), ReviewedHead: op.Head, MergeCommit: op.MergeCommit,
		MergeTree: tree, PolicyVersion: op.Policy, AcceptedAt: op.Created.UTC(), MergedAt: time.Unix(seconds, 0).UTC()}
	if op.Base != "" {
		entry.BaseRelease = &op.Base
	}
	if op.Fingerprint != "" {
		entry.SpecFingerprint = &op.Fingerprint
	}
	if deploys(op) {
		image, err := imageOf(op)
		if err != nil {
			return entry, err
		}
		digest, err := images.Digest(image)
		if err != nil {
			return entry, err
		}
		entry.ImageDigests = []string{digest}
	}
	return entry, nil
}

// admit records the new state of a lifecycle in the ledger and then in the register. An empty
// state changes nothing, and only makes sure that the register is right. It returns a position
// of the ledger that holds the state, or "" for an empty one.
//
// The register's version is read before the ledger. If somebody changes the register
// meanwhile, it has another version, and the API server refuses the older decision.
func (s *Service) admit(ctx context.Context, op journal.Operation, next string) (position string, err error) {
	before := map[string]string{"active": "", "retired": "active", "archived": "retired"}
	for range 5 {
		listed, version, err := s.Cluster.Entries(ctx, register(op.Tenant))
		if err != nil {
			return "", err
		}
		_, state, err := s.Ledger.Lifecycle(ctx, op.Tenant.Name, op.Lifecycle)
		if err != nil {
			return "", err
		}
		switch {
		case next != "" && state == before[next]:
			state = next
			if position, err = s.Ledger.RecordLifecycle(ctx, op.Tenant.Name, op.Lifecycle, op.App, state, op.ID); err != nil {
				return "", err
			}
		case state == "":
			return "", fmt.Errorf("the ledger does not know %s", op.Lifecycle)
		case next == "archived" && state != next:
			return "", fmt.Errorf("the ledger says that %s is %s", op.Lifecycle, state)
		case next == "archived" && position == "": // recorded before a crash, or for an archive that has not come to its end
			if position, err = s.Ledger.Head(ctx); err != nil {
				return "", err
			}
		}
		entry := op.App + ":" + state
		if listed[op.Lifecycle] == entry {
			return position, nil
		}
		err = s.Cluster.SetEntries(ctx, register(op.Tenant), version, map[string]string{op.Lifecycle: entry})
		if !cluster.IsConflict(err) {
			return position, err
		}
	}
	return "", fmt.Errorf("the register keeps changing")
}

// compareRegister brings a tenant's register back to what the ledger says. The two differ
// after a crash between them, after a restore, and when somebody has changed the register.
func (s *Service) compareRegister(ctx context.Context, t journal.Tenant, r *repository) {
	if time.Since(r.compared) < compareEvery {
		return
	}
	if err := s.compare(ctx, register(t), func() (map[string]string, error) { return s.Ledger.Register(ctx, t.Name) }); err != nil {
		slog.Warn("cannot compare the register with the ledger", "tenant", t.Name, "error", err.Error())
		return
	}
	r.compared = time.Now()
	metrics.Finished("lifecycles", t.Name)
}

func (s *Service) compareImages(ctx context.Context) {
	if time.Since(s.compared) < compareEvery {
		return
	}
	if err := s.compare(ctx, decisions, func() (map[string]string, error) { return s.Ledger.ImageDecisions(ctx) }); err != nil {
		if ctx.Err() == nil {
			slog.Warn("cannot compare the image list with the ledger", "error", err.Error())
		}
		return
	}
	if err := s.compareRevoked(ctx); err != nil {
		if ctx.Err() == nil {
			slog.Warn("cannot tell the journal about revoked images", "error", err.Error())
		}
		return
	}
	s.compared = time.Now()
	metrics.Finished("images", "")
	s.background.Go(func() {
		if !s.copying.TryLock() {
			return // the last comparison still copies something large
		}
		defer s.copying.Unlock()
		if err := s.compareCopies(ctx); err == nil {
			metrics.Finished("copies", "")
		} else if ctx.Err() == nil {
			slog.Warn("cannot make up for missing copies of images", "error", err.Error())
		}
	})
}

// compareRevoked gives the journal the revocations that it lacks. After a restore, it can lack
// some that the ledger has.
func (s *Service) compareRevoked(ctx context.Context) error {
	states, err := s.Ledger.ImageDecisions(ctx)
	if err != nil {
		return err
	}
	revoked := []string{}
	for digest, state := range states {
		if state == "revoked" {
			revoked = append(revoked, digest)
		}
	}
	added, err := s.Journal.NoteRevoked(ctx, revoked)
	if added > 0 {
		slog.Info("told the journal about revoked images", "count", added)
	}
	return err
}

// compare corrects the entries of a list that the ledger knows better. An entry that the
// ledger does not know stays, and is reported: this process has not written it.
func (s *Service) compare(ctx context.Context, list cluster.List, truth func() (map[string]string, error)) error {
	listed, version, err := s.Cluster.Entries(ctx, list)
	if err != nil {
		return err
	}
	known, err := truth()
	if err != nil {
		s.mind(ctx, err)
		return err
	}
	wrong := map[string]string{}
	for name, value := range known {
		if listed[name] != value {
			wrong[name] = value
		}
	}
	var foreign []string
	for name := range listed {
		if _, found := known[name]; !found {
			foreign = append(foreign, name)
		}
	}
	where := path.Join(list.Namespace, list.Name)
	if len(foreign) > 0 {
		slices.Sort(foreign)
		slog.Warn("the ledger does not know some entries of a list", "list", where, "count", len(foreign), "first", foreign[0])
	}
	if len(wrong) == 0 {
		return nil
	}
	slog.Warn("corrected a list that differed from the ledger", "list", where, "entries", slices.Sorted(maps.Keys(wrong)))
	return s.Cluster.SetEntries(ctx, list, version, wrong) // after a conflict, the next look begins again
}
