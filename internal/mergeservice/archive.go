package mergeservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/cluster"
	"sanad.internal/internal/journal"
)

// drain is how far this process is with an archive. Another process, or this one after a
// restart, begins again. That costs a minute and nothing else.
type drain struct {
	refused time.Time // when admission first refused the old spec
	uid     string    // of the app that this process has deleted
}

// finishArchives is the part Archive and drain of docs/internals.md, for every archive whose removal from main Argo CD
// has seen. It needs the ledger and the cluster, but not the forge.
func (s *Service) finishArchives(ctx context.Context, t journal.Tenant, r *repository) error {
	settings, err := s.Journal.Settings(ctx)
	if err != nil || settings.WriteMode == "recovery" {
		return err
	}
	open, err := s.Journal.InState(ctx, t.ID, "Progressing")
	if err != nil {
		return err
	}
	for _, op := range open {
		if op.Type != "archive" {
			continue
		}
		why := ""
		if err := s.finishArchive(ctx, r, op); ctx.Err() != nil {
			return nil
		} else if err != nil {
			logger(op).Warn("the archive is not complete", "error", err.Error())
			s.mind(ctx, err)
			why = "evidence_pending"
		}
		if _, err := s.Journal.Explain(ctx, op.ID, op.State, why, nil); err != nil { // does nothing after the end
			return err
		}
	}
	return nil
}

func (s *Service) finishArchive(ctx context.Context, r *repository, op journal.Operation) error {
	position, err := s.admit(ctx, op, "archived")
	if err != nil {
		return fmt.Errorf("the lifecycle: %w", err)
	}
	refused, err := s.probe(ctx, op)
	if err != nil {
		return fmt.Errorf("the probe: %w", err)
	}
	progress := r.drains[op.ID]
	if !refused {
		delete(r.drains, op.ID) // admission has not read the register again yet
		return nil
	}
	if progress == nil {
		progress = &drain{refused: time.Now()}
		r.drains[op.ID] = progress
		logger(op).Info("admission refuses the old spec, so the drain begins", "seconds", int(s.Drain.Seconds()))
	}
	// Admission refuses what comes now. A create that it has let through before can still arrive
	// until its request ends, and then it would bring back what was just deleted.
	if time.Since(progress.refused) < s.Drain {
		return nil
	}
	uid, err := s.deleteApp(ctx, op)
	if err != nil {
		return fmt.Errorf("the app: %w", err)
	}
	if uid != "" {
		progress.uid = uid
		logger(op).Info("deleted the archived app", "uid", uid)
		return nil // the next look sees whether it stays away
	}
	revision, recorded, err := s.Journal.Removal(ctx, op)
	if err != nil {
		return err
	}
	if progress.uid == "" { // an earlier process has deleted it, or somebody else
		progress.uid = recorded
	}
	if err := s.move(ctx, op, "Archived", "", journal.Evidence{"argo_revision": revision, "app_uid": progress.uid, "ledger_commit": position}); err != nil {
		return err
	}
	delete(r.drains, op.ID)
	logger(op).Info("archived", "lifecycle", op.Lifecycle)
	return nil
}

func appPath(op journal.Operation) string {
	return "/apis/" + v1alpha1.Group + "/v1alpha1/namespaces/" + url.PathEscape(op.Tenant.Namespace) + "/applications/" + url.PathEscape(op.App)
}

// probe sends the old spec as Argo CD does, but only as a trial. It reports whether admission
// refuses it because the lifecycle is archived. Admission lets a spec pass that has not
// changed, so the probe has a release of its own.
func (s *Service) probe(ctx context.Context, op journal.Operation) (refused bool, err error) {
	last, err := s.Journal.ByRelease(ctx, op.Tenant.ID, op.App, op.Base)
	if err != nil {
		return false, err
	}
	old, err := last.Proposed()
	if err != nil {
		return false, err
	}
	old.Resource["spec"].(map[string]any)["release"].(map[string]any)["id"] = op.Release()
	err = s.Cluster.Call(ctx, http.MethodPatch, appPath(op)+"?fieldManager=argocd-controller&force=true&dryRun=All", map[string]string{
		"Content-Type":     "application/apply-patch+yaml",
		"Impersonate-User": "system:serviceaccount:" + op.Tenant.Namespace + ":tenant-sync",
	}, old.Resource, nil)
	var answer *cluster.StatusError
	if errors.As(err, &answer) && strings.Contains(answer.Message, fmt.Sprintf("lifecycle %s is %s:archived", op.Lifecycle, op.App)) {
		return true, nil
	}
	return false, err
}

// deleteApp deletes the app of this lifecycle and returns its UID, or "" if there is none. An
// app with the same name and another lifecycle is never touched.
func (s *Service) deleteApp(ctx context.Context, op journal.Operation) (uid string, err error) {
	var found v1alpha1.Application
	if err := s.Cluster.Get(ctx, appPath(op), &found); cluster.IsNotFound(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if found.Spec.Lifecycle.ID != op.Lifecycle {
		return "", fmt.Errorf("the name belongs to %s and not to %s", found.Spec.Lifecycle.ID, op.Lifecycle)
	}
	uid = string(found.UID)
	err = s.Cluster.Call(ctx, http.MethodDelete, appPath(op), nil,
		json.RawMessage(fmt.Sprintf(`{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Background", "preconditions": {"uid": %q}}`, uid)), nil)
	if cluster.IsNotFound(err) {
		err = nil
	}
	return uid, err
}
