package observer

import (
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/status"
)

// target is what main asks for: one app as its last approved merge left it.
type target struct {
	App, Lifecycle, Release string
	Kind                    string // the type of the operation, which says what has to happen
	Fingerprint, Image      string // of the spec; empty for an archive
	Pods                    int32  // the least that has to serve
	Open                    bool   // the operation is still open

	// What Git says about the commit that Argo CD has looked at.
	Contained bool   // it is on main, and the app's file is still the one that was merged
	Replaced  string // the commit that has changed the file since then
	Tried     bool   // the same as Contained, but for the commit of the last sync
}

// The states that a look can find. They are the ones of an operation.
const (
	syncing     = "Syncing"
	progressing = "Progressing"
	blocked     = "Blocked"
	unknown     = "ObservationUnknown"
	ready       = "Ready"
	deleted     = "Deleted"
	superseded  = "Superseded"
	failed      = "Failed"
	degraded    = "Degraded"
)

// verdict is what a look says about one target.
type verdict struct {
	State  string
	Reason string // a code of the contract
	Detail string // the words of Argo CD or Kubernetes, for the operator
	// Reached says that the workload has got this release, at least in part. It makes the
	// difference between a failed and a degraded release.
	Reached bool
	// Proven says that both Argo CD and the cluster have answered just now. Nothing can be
	// closed as failed without that.
	Proven bool
}

// judge compares a target with a scene. It is the only place that decides what an app's
// state is, and it reads nothing itself.
func judge(t target, s *scene, now time.Time) verdict {
	release := status.Release{LifecycleID: t.Lifecycle, ID: t.Release, Fingerprint: t.Fingerprint}
	if t.Contained {
		release.Revisions = []string{s.Argo.Status.Sync.Revision}
	}
	app, work := s.app(t.App), s.workload(t.App, t.Lifecycle)
	state, missing := status.Arrival(release, s.Argo, app, now)
	v := verdict{Detail: missing, Reached: reached(t, app, work), Proven: state != status.Unknown}
	own := status.Of(t.App, s.Argo.Status.Resources)
	switch {
	case t.Kind == "decommission" && !t.Open: // its spec arrived long ago, or never will
		v.State, v.Reason, v.Detail = s.removal(t, app)
	case state == status.Unknown:
		v.State, v.Reason = unknown, "observation_stale"
	// Argo CD has looked, and it cannot say whether the cluster holds what main asks for.
	case own.Status == "Unknown" || own.Status == "" && s.argoFails() != "":
		v.State, v.Reason, v.Detail = unknown, "observation_stale", s.argoFails()
	case t.Replaced != "" && own.Status == "Synced":
		v.State, v.Reason, v.Detail = superseded, "replaced_by_admin_change", "commit "+t.Replaced+" has replaced the release on main"
	case t.Kind == "archive":
		v.State, v.Detail = syncing, "Argo CD has not seen that the app is gone from main"
		if t.Contained {
			v.State, v.Detail, v.Reached = progressing, "", true
		}
	case state == status.Syncing:
		v.State = syncing
		if reason, detail := s.refusedSync(t); reason != "" {
			v.State, v.Reason, v.Detail = blocked, reason, detail
		}
	case t.Kind == "decommission":
		v.State, v.Reason, v.Detail = s.removal(t, app)
	default:
		v.State, v.Reason, v.Detail = s.rollout(release, t, app, work, now)
	}
	return v
}

// reached reports whether anything of the workload has the release.
func reached(t target, app *v1alpha1.Application, work status.Workload) bool {
	if t.Kind == "decommission" {
		return app != nil && app.Spec.Lifecycle.ID == t.Lifecycle && app.Spec.Release.ID == t.Release
	}
	return slices.ContainsFunc(work.ReplicaSets, func(set appsv1.ReplicaSet) bool {
		return set.Spec.Template.Annotations[v1alpha1.ReleaseAnnotation] == t.Release
	})
}

// argoFails returns why Argo CD can say nothing about the tenant as a whole.
func (s *scene) argoFails() string {
	var words []string
	for _, c := range s.Argo.Status.Conditions {
		if strings.HasSuffix(c.Type, "Error") && c.Type != "SyncError" { // a sync has its own result for each app
			words = append(words, c.Type+": "+c.Message)
		}
	}
	return strings.Join(words, " ")
}

// refusedSync returns why the last sync of this release failed.
func (s *scene) refusedSync(t target) (reason, detail string) {
	result := status.Of(t.App, s.Argo.Status.OperationState.SyncResult.Resources)
	if result.Status != "SyncFailed" || !t.Tried {
		return "", ""
	}
	switch {
	case strings.Contains(result.Message, "the image digest is revoked"): // the words of admission.yaml
		return "image_revoked", result.Message
	case strings.Contains(result.Message, "denied request"), strings.Contains(result.Message, "is forbidden"):
		return "sync_denied", result.Message
	}
	return "sync_failed", result.Message
}

// waits reports whether Argo CD has begun a new attempt to sync this app. It throws the result
// of the last one away then, although nothing is better yet.
func (s *scene) waits(t target) bool {
	return status.Of(t.App, s.Argo.Status.Resources).Status == "OutOfSync" && status.Of(t.App, s.Argo.Status.OperationState.SyncResult.Resources).Status == ""
}

// removal judges what is left of a retired app.
func (s *scene) removal(t target, app *v1alpha1.Application) (state, reason, detail string) {
	left := s.left(t.App, t.Lifecycle)
	if len(left) == 0 {
		return deleted, "", ""
	}
	detail = fmt.Sprintf("%d still there: %s", len(left), strings.Join(left, ", "))
	if trouble := said(app, v1alpha1.Degraded); trouble != nil && trouble.Status == metav1.ConditionTrue {
		return blocked, "cleanup_incomplete", trouble.Message
	}
	return progressing, "", detail
}

// rollout judges an active release whose approved spec has arrived.
func (s *scene) rollout(release status.Release, t target, app *v1alpha1.Application, work status.Workload, now time.Time) (state, reason, detail string) {
	arrived, missing := status.Readiness(release, s.Argo, app, work, now)
	if arrived == status.Ready {
		return ready, "", ""
	}
	if reason, detail := s.impediment(t, app, work); reason != "" {
		return blocked, reason, detail
	}
	return progressing, "", missing
}

// said returns a condition that the controller has reported about the current spec, or nil.
func said(app *v1alpha1.Application, name string) *metav1.Condition {
	if app == nil {
		return nil
	}
	if c := meta.FindStatusCondition(app.Status.Conditions, name); c != nil && c.ObservedGeneration == app.Generation {
		return c
	}
	return nil
}

// impediment returns what keeps a release from serving, as a code of the contract and in the
// words of Kubernetes. Without one, waiting makes sense. A cause comes before its consequence.
func (s *scene) impediment(t target, app *v1alpha1.Application, work status.Workload) (reason, detail string) {
	if applied := said(app, v1alpha1.ResourcesApplied); applied != nil && applied.Status == metav1.ConditionFalse && applied.Reason != "BeingDeleted" {
		if applied.Reason == status.NotAdmitted {
			return "sync_denied", applied.Message
		}
		if strings.Contains(applied.Message, "exceeded quota") {
			return "quota_exceeded", applied.Message
		}
		return "sync_failed", applied.Message
	}
	if message := refusedPods(work, t.Release); message != "" {
		switch decision := s.Images[digestOf(t.Image)]; {
		case strings.Contains(message, "exceeded quota"):
			return "quota_exceeded", message
		case decision == "revoked":
			return "image_revoked", message
		default:
			return "policy_blocked", message
		}
	}
	found := map[string]string{}
	for _, pod := range work.Pods {
		if pod.Annotations[v1alpha1.ReleaseAnnotation] == t.Release && pod.DeletionTimestamp == nil && !status.Serves(&pod) {
			if reason, detail := trouble(pod); reason != "" && found[reason] == "" {
				found[reason] = "Pod " + pod.Name + ": " + detail
			}
		}
	}
	for _, reason := range []string{"unschedulable", "image_pull_failed", "not_healthy"} {
		if found[reason] != "" {
			return reason, found[reason]
		}
	}
	if d := work.Deployment; d != nil && d.Status.ObservedGeneration >= d.Generation {
		if c := condition(d.Status.Conditions, appsv1.DeploymentProgressing); c.Reason == "ProgressDeadlineExceeded" {
			return "not_healthy", c.Message
		}
	}
	return "", ""
}

// refusedPods returns the API server's answer if it has refused the last Pod of a release.
func refusedPods(work status.Workload, release string) string {
	for _, set := range work.ReplicaSets {
		if set.Spec.Template.Annotations[v1alpha1.ReleaseAnnotation] != release {
			continue
		}
		for _, c := range set.Status.Conditions {
			if c.Type == appsv1.ReplicaSetReplicaFailure && c.Status == corev1.ConditionTrue {
				return c.Message
			}
		}
	}
	if d := work.Deployment; d != nil && d.Status.ObservedGeneration >= d.Generation {
		if c := condition(d.Status.Conditions, appsv1.DeploymentProgressing); c.Reason == "ReplicaSetCreateError" {
			return c.Message
		}
	}
	return ""
}

func condition(all []appsv1.DeploymentCondition, name appsv1.DeploymentConditionType) appsv1.DeploymentCondition {
	for _, c := range all {
		if c.Type == name {
			return c
		}
	}
	return appsv1.DeploymentCondition{}
}

// The reasons of a waiting container that do not go away while one waits.
var (
	noImage = []string{"ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ImageInspectError", "ErrImageNeverPull", "RegistryUnavailable"}
	noStart = []string{"CreateContainerConfigError", "CreateContainerError", "RunContainerError", "CrashLoopBackOff"}
)

// trouble returns why a Pod does not become ready. A Pod that simply is not ready yet has none.
func trouble(pod corev1.Pod) (reason, detail string) {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			return "unschedulable", c.Message
		}
	}
	for _, container := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if waits := container.State.Waiting; waits != nil {
			if slices.Contains(noImage, waits.Reason) {
				return "image_pull_failed", waits.Reason + ": " + waits.Message
			}
			if slices.Contains(noStart, waits.Reason) {
				return "not_healthy", waits.Reason + ": " + waits.Message
			}
		}
		if container.RestartCount > 0 {
			return "not_healthy", fmt.Sprintf("container %s has started %d times and is not ready", container.Name, container.RestartCount+1)
		}
	}
	return "", ""
}

// live turns a verdict into the health of an app. While its operation is open, something can
// still be missing. Afterwards, whatever is missing is a loss.
func live(t target, v verdict, work status.Workload, images map[string]string) (health, reason string) {
	switch v.State {
	case ready:
		if images[digestOf(t.Image)] == "revoked" {
			return "Ready", "image_revoked" // its Pods go on, and no new one can come
		}
		return "Ready", ""
	case deleted:
		return "Deleted", ""
	case unknown:
		return "Unknown", v.Reason
	case superseded:
		return "Degraded", "outside_change"
	case blocked:
		if t.Open {
			return "Blocked", v.Reason
		}
		return "Degraded", v.Reason
	}
	if t.Open {
		return "Progressing", ""
	}
	if t.Kind == "decommission" {
		return "Degraded", "cleanup_incomplete"
	}
	var serve int32
	for i := range work.Pods {
		if status.Serves(&work.Pods[i]) && work.Pods[i].Annotations[v1alpha1.ReleaseAnnotation] == t.Release {
			serve++
		}
	}
	if serve >= t.Pods {
		return "Progressing", "" // the autoscaler has asked for more Pods
	}
	return "Degraded", ""
}

// step is one change of an operation's state.
type step struct{ from, to, reason string }

// steps returns the way from a state to what a look has found. Ready and Deleted come only
// after Progressing, which proves that the approved spec has arrived. late is the reason to
// close an operation whose time is over, or "".
func steps(from string, v verdict, late string) (way []step) {
	to := func(state, reason string) {
		if state != from {
			way = append(way, step{from, state, reason})
			from = state
		}
	}
	switch v.State {
	case ready, deleted:
		to(progressing, "")
		to(v.State, "")
		return way
	case superseded:
		to(superseded, v.Reason)
		return way
	case syncing:
		if from == unknown {
			to(syncing, "")
		} // from any other state there is no way back, and the reason stays until something is new
	default:
		to(v.State, v.Reason)
	}
	if late == "" || !v.Proven {
		return way
	}
	if !v.Reached {
		to(failed, late)
		return way
	}
	if from == syncing {
		to(blocked, v.Reason)
	}
	to(degraded, late)
	return way
}
