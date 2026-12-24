// Package observer is the status observer. Every few seconds it compares what was merged
// with what Argo CD and Kubernetes report, stores the health of every app, and moves the
// merged operations on. It also enforces the deadlines.
//
// It changes nothing but the journal, and its accounts elsewhere can only read. Two of them
// can run at once: the journal drops the older of two observations, and a state changes only
// from the one that was read.
package observer

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/status"
	"sanad.internal/internal/cluster"
	"sanad.internal/internal/forge"
	"sanad.internal/internal/journal"
	"sanad.internal/internal/metrics"
)

// Config is what the process needs. Only the last field can be left out.
type Config struct {
	Journal *journal.Journal
	Forge   *forge.Client
	Cluster *cluster.Client

	Data     string        // folder for local clones, which can always be rebuilt
	Interval time.Duration // between two looks at a tenant
	Only     []string      // names of the tenants to look after, or none for all of them
}

// Service looks after all tenants.
type Service struct {
	Config
	turn    sync.Mutex
	tenants map[string]*memory // by the ID of the tenant
}

// New prepares the service. Nothing happens before Run.
func New(c Config) *Service {
	return &Service{Config: c, tenants: map[string]*memory{}}
}

// memory is what the process remembers about one tenant. It can be lost at any time.
type memory struct {
	busy bool // a look is running, and only this one uses the rest

	clone  *forge.Clone
	seen   time.Time // when the cluster answered last, or when this process began to ask
	places map[[3]string]place
	last   map[string]verdict // by release
}

// Run looks at every tenant again and again until the context ends.
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(s.Interval)
	defer tick.Stop()
	var looks sync.WaitGroup
	defer looks.Wait()
	metrics.Expect("tenants", "")
	for {
		if err := s.round(ctx, &looks); err == nil {
			metrics.Finished("tenants", "")
		} else if ctx.Err() == nil {
			slog.Warn("will look again", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// round starts a look at every tenant that has none running.
func (s *Service) round(ctx context.Context, looks *sync.WaitGroup) error {
	settings, err := s.Journal.Settings(ctx)
	if err != nil {
		return err
	}
	if settings.WriteMode == "recovery" {
		metrics.Expect("apps") // of nobody
		return nil             // a restored journal can lack what has merged since, so nothing in it can be compared
	}
	if err := s.closeUnapproved(ctx); err != nil {
		return err
	}
	tenants, err := s.Journal.Tenants(ctx)
	if err != nil {
		return err
	}
	tenants = slices.DeleteFunc(tenants, func(t journal.Tenant) bool { return len(s.Only) > 0 && !slices.Contains(s.Only, t.Name) })
	var names []string
	for _, t := range tenants {
		names = append(names, t.Name)
	}
	metrics.Expect("apps", names...)
	for _, t := range tenants {
		s.turn.Lock()
		m := s.tenants[t.ID]
		if m == nil {
			m = &memory{seen: time.Now(), places: map[[3]string]place{}, last: map[string]verdict{}}
			s.tenants[t.ID] = m
		}
		free := !m.busy
		m.busy = true
		s.turn.Unlock()
		if !free {
			continue
		}
		looks.Go(func() {
			if err := s.look(ctx, t, m, settings.Freshness); err == nil {
				metrics.Finished("apps", t.Name)
			} else if ctx.Err() == nil {
				slog.Warn("will look again", "tenant", t.Name, "error", err.Error())
			}
			s.turn.Lock()
			m.busy = false
			s.turn.Unlock()
		})
	}
	return nil
}

// closeUnapproved ends the operations that nobody has approved in time. A merge that has
// begun is left to the merge service, which finds out how it ended.
func (s *Service) closeUnapproved(ctx context.Context) error {
	overdue, err := s.Journal.Overdue(ctx)
	if err != nil {
		return err
	}
	for _, op := range overdue {
		if op.State != "Accepted" && op.State != "PreparingChange" && op.State != "AwaitingApproval" {
			continue
		}
		result, err := s.Journal.CloseBeforeMerge(ctx, op.ID, "Cancelled", "review_expired", "", nil)
		if err != nil {
			return err
		}
		slog.Info("the time for a review is over", "tenant", op.Tenant.Name, "operation", op.ID, "app", op.App, "journal", result)
	}
	return nil
}

// look compares one tenant once.
func (s *Service) look(ctx context.Context, t journal.Tenant, m *memory, freshness time.Duration) error {
	seen, err := s.read(ctx, t)
	if err != nil {
		return errors.Join(err, s.blind(ctx, t, m, freshness, err))
	}
	m.seen = seen.At
	// The journal comes after the cluster. Then the cluster can only be behind, which looks
	// like a change on its way. The other way round, a new release could look like a change
	// that nobody has asked for.
	current, err := s.Journal.Current(ctx, t.ID)
	if err != nil {
		return err
	}
	last := m.last
	m.last = map[string]verdict{}
	for _, op := range current {
		if time.Since(seen.At) > freshness {
			return nil // this process stood still, and somebody else may have looked since
		}
		v, err := s.compare(ctx, t, m, seen, op, last)
		if err != nil {
			return err
		}
		m.last[op.Release()] = v
	}
	return nil
}

// blind tells the people who wait that nobody can see their app. For the health of an app,
// the journal does the same by itself when the last observation is too old.
func (s *Service) blind(ctx context.Context, t journal.Tenant, m *memory, freshness time.Duration, cause error) error {
	if time.Since(m.seen) < freshness {
		return nil
	}
	waiting, err := s.Journal.InState(ctx, t.ID, syncing, progressing, blocked)
	for _, op := range waiting {
		err = errors.Join(err, s.move(ctx, op, steps(op.State, verdict{State: unknown, Reason: "observation_stale", Detail: cause.Error()}, ""),
			journal.Evidence{"detail": cause.Error(), "last_seen": m.seen.UTC()}))
	}
	return err
}

// compare judges one app, records its health, and moves its operation on.
func (s *Service) compare(ctx context.Context, t journal.Tenant, m *memory, seen *scene, op journal.Operation, last map[string]verdict) (verdict, error) {
	target, err := s.target(ctx, t, m, seen, op)
	var v verdict
	switch {
	case forge.IsAway(err): // Argo CD has seen a commit that this process does not know
		v = verdict{State: unknown, Reason: "forge_unavailable", Detail: err.Error()}
	case err != nil:
		return v, err
	default:
		v = judge(target, seen, time.Now())
		if before := last[op.Release()]; v.State == syncing && before.State == blocked && seen.waits(target) {
			v = before
		}
	}
	work := seen.workload(op.App, op.Lifecycle)
	if op.Type != "archive" {
		o := journal.Observation{Lifecycle: op.Lifecycle, Serving: serving(work, op.Release()), Revision: seen.Argo.Status.Sync.Revision, At: seen.At}
		o.Status, o.Reason = live(target, v, work, seen.Images)
		if o.Status == "Ready" && o.Reason == "" && seen.unmeasured(op.App, op.Lifecycle) {
			o.Reason = "metrics_unavailable"
		}
		if d := work.Deployment; d != nil {
			o.Desired, o.Available = 1, int(d.Status.AvailableReplicas)
			if d.Spec.Replicas != nil {
				o.Desired = int(*d.Spec.Replicas)
			}
		} else if op.Type != "decommission" {
			o.Desired = int(target.Pods)
		}
		if _, err := s.Journal.Record(ctx, o); err != nil {
			return v, err
		}
	}
	if op.Closed() || op.State == "Approved" { // the merge service records the merge first
		return v, nil
	}
	position, givenUp, err := s.Journal.Recorded(ctx, op.ID)
	if err != nil {
		return v, err
	}
	late := ""
	if time.Now().After(op.Deadline) {
		switch {
		case givenUp:
			late = "closed_by_maintainer"
		case op.Type == "decommission" && v.Reached:
			late = "cleanup_incomplete"
		default:
			late = "rollout_deadline"
		}
	}
	way := steps(op.State, v, late)
	if err := s.move(ctx, op, way, evidence(target, v, seen, work, position)); err != nil {
		return v, err
	}
	if len(way) == 0 && op.State == v.State && v.Reason != "" && v.Reason != op.Reason {
		_, err = s.Journal.Explain(ctx, op.ID, op.State, v.Reason, evidence(target, v, seen, work, position))
	}
	return v, err
}

// target says what main asks for, and whether Argo CD has seen that.
func (s *Service) target(ctx context.Context, t journal.Tenant, m *memory, seen *scene, op journal.Operation) (target, error) {
	out := target{App: op.App, Lifecycle: op.Lifecycle, Release: op.Release(), Kind: op.Type, Fingerprint: op.Fingerprint, Open: !op.Closed()}
	if op.Type != "archive" {
		spec, err := op.Application()
		if err != nil {
			return out, err
		}
		out.Image, out.Pods = spec.Image, max(spec.Scaling.Replicas, spec.Scaling.MinReplicas)
	}
	looked, err := s.find(ctx, t, m, op, seen.Argo.Status.Sync.Revision)
	if err != nil {
		return out, err
	}
	tried, err := s.find(ctx, t, m, op, seen.Argo.Status.OperationState.SyncResult.Revision)
	out.Contained, out.Replaced, out.Tried = looked.contained, looked.replaced, tried.contained
	return out, err
}

// place is what a commit of main has to do with an operation.
type place struct {
	contained bool   // it comes after the merge, and the app's file is the same
	replaced  string // the first commit after the merge that has changed the file
}

// find looks at a commit that Argo CD has reported. It asks the forge only about commits
// that are new, so an outage of the forge hides nothing that has arrived before.
func (s *Service) find(ctx context.Context, t journal.Tenant, m *memory, op journal.Operation, commit string) (found place, err error) {
	if commit == "" {
		return found, nil
	}
	key := [3]string{op.MergeCommit, commit, op.App}
	if known, ok := m.places[key]; ok {
		return known, nil
	}
	if m.clone == nil {
		if m.clone, err = s.Forge.Clone(ctx, filepath.Join(s.Data, t.Name+".git"), t.Repository); err != nil {
			m.clone = nil
			return found, err
		}
	}
	r, main := m.clone, "refs/heads/main"
	protected := func() bool {
		onMain, err := r.Contains(ctx, main, commit)
		return err == nil && onMain && r.Has(ctx, op.MergeCommit)
	}
	if !protected() {
		if _, err := r.Fetch(ctx); err != nil {
			return found, err
		}
		if !protected() {
			return found, nil // not on main any more, so it proves nothing
		}
	}
	after, err := r.Contains(ctx, commit, op.MergeCommit)
	if err != nil {
		return found, err
	}
	if after {
		path := "apps/" + op.App + ".yaml"
		merged, err := r.Blob(ctx, op.MergeCommit, path)
		if err != nil {
			return found, err
		}
		now, err := r.Blob(ctx, commit, path)
		if err != nil {
			return found, err
		}
		if found.contained = now == merged; !found.contained {
			changes, err := r.Git(ctx, "rev-list", "--first-parent", "--reverse", op.MergeCommit+".."+commit, "--", path)
			if err != nil {
				return found, err
			}
			found.replaced = firstLine(changes)
		}
	}
	if len(m.places) > 10_000 {
		clear(m.places)
	}
	m.places[key] = found
	return found, nil
}

func firstLine(text string) string {
	for i, c := range text {
		if c == '\n' {
			return text[:i]
		}
	}
	return text
}

// move takes the steps one after the other. It stops where somebody else was faster.
func (s *Service) move(ctx context.Context, op journal.Operation, way []step, proof journal.Evidence) error {
	for _, next := range way {
		moved, err := s.Journal.Move(ctx, op.ID, next.from, next.to, next.reason, proof)
		if err != nil || !moved {
			return err
		}
		slog.Info("moved", "tenant", op.Tenant.Name, "operation", op.ID, "app", op.App, "from", next.from, "to", next.to, "reason", next.reason, "detail", proof["detail"])
	}
	return nil
}

// evidence is what a look has found, in the words of the journal. The table
// operation_transitions says which keys each step needs.
func evidence(t target, v verdict, s *scene, work status.Workload, position string) journal.Evidence {
	argo := s.Argo.Status
	out := journal.Evidence{"observed_at": s.At.UTC(), "argo_revision": argo.Sync.Revision, "argo_reconciled_at": argo.ReconciledAt.UTC()}
	if v.Detail != "" {
		out["detail"] = v.Detail
	}
	app := s.app(t.App)
	if app != nil {
		out["app_uid"] = app.UID
	}
	switch v.State {
	case ready:
		set := work.Current(app)
		out["deployment_uid"], out["replica_set_uid"], out["replicas"] = work.Deployment.UID, set.UID, *set.Spec.Replicas
	case deleted:
		out["ledger_commit"] = position
	case superseded:
		out["replaced_by"] = t.Replaced
	}
	result := status.Of(t.App, argo.OperationState.SyncResult.Resources)
	out["argo_result"] = map[string]any{"phase": argo.OperationState.Phase, "status": status.Of(t.App, argo.Resources).Status,
		"sync_revision": argo.OperationState.SyncResult.Revision, "sync_status": result.Status, "message": result.Message}
	out["workload"] = describe(work)
	return out
}

// describe sums a workload up for the audit trail.
func describe(work status.Workload) map[string]any {
	out := map[string]any{"deployment": nil}
	if d := work.Deployment; d != nil {
		out["deployment"] = map[string]any{"uid": d.UID, "release": d.Spec.Template.Annotations[v1alpha1.ReleaseAnnotation], "wanted": d.Spec.Replicas,
			"updated": d.Status.UpdatedReplicas, "available": d.Status.AvailableReplicas, "total": d.Status.Replicas}
	}
	pods := map[string]map[string]int{}
	for i := range work.Pods {
		release, state := work.Pods[i].Annotations[v1alpha1.ReleaseAnnotation], string(work.Pods[i].Status.Phase)
		if status.Serves(&work.Pods[i]) {
			state = string(corev1.PodReady)
		}
		if pods[release] == nil {
			pods[release] = map[string]int{}
		}
		pods[release][state]++
	}
	out["pods"] = pods
	return out
}
