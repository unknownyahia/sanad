package status

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
)

// NotAdmitted is the reason if the lifecycle register does not allow what the spec asks for.
const NotAdmitted = "NotAdmitted"

// Problem is a reason why the app's resources are not exactly what its spec asks for.
type Problem struct {
	Reason, Message string
	Applied         bool // whether the release was applied in spite of it
}

// Update brings the numbers and the conditions in the app's status in line with what was
// read. The problem is nil if every resource was applied and nobody else has changed one.
//
// Ready speaks only about the release in the spec, also while an earlier one serves. Degraded
// is the condition that calls for a person.
func Update(app *v1alpha1.Application, work Workload, problem *Problem, at time.Time) {
	release, now := "release "+app.Spec.Release.ID, work.serving()
	if problem != nil && problem.Reason == NotAdmitted {
		set(app, v1alpha1.PolicySatisfied, false, problem.Reason, problem.Message)
	} else {
		set(app, v1alpha1.PolicySatisfied, true, "Admitted", "The lifecycle register has admitted "+release+".")
	}
	app.Status.Rollout = v1alpha1.Rollout{}
	if app.Spec.Lifecycle.State == v1alpha1.Decommissioned {
		remove(app, work, problem, at)
		return
	}
	if d := work.Deployment; d != nil {
		app.Status.Rollout = v1alpha1.Rollout{Desired: desired(d), Updated: d.Status.UpdatedReplicas, Available: d.Status.AvailableReplicas, Total: d.Status.Replicas}
		if behind(d) {
			app.Status.Rollout.Updated = 0 // the number is from before the last change, so it proves nothing
		}
	}
	if problem != nil && !problem.Applied {
		set(app, v1alpha1.ResourcesApplied, false, problem.Reason, problem.Message)
		set(app, v1alpha1.Ready, false, problem.Reason, "The resources are not what "+release+" asks for. "+now)
		set(app, v1alpha1.Progressing, false, problem.Reason, "The rollout goes on when this problem is solved.")
		set(app, v1alpha1.Degraded, true, problem.Reason, problem.Message)
		return
	}
	set(app, v1alpha1.ResourcesApplied, true, "Applied", "Every resource of "+release+" is applied.")

	missing, phase := work.Missing(app), ""
	if missing == "" {
		set(app, v1alpha1.Ready, true, "Serving", fmt.Sprintf("All %d Pods run %s and are Ready.", desired(work.Deployment), release))
		set(app, v1alpha1.Progressing, false, "Complete", "The rollout of "+release+" is complete.")
	} else {
		phase = work.phase(app)
		set(app, v1alpha1.Ready, false, phase, fmt.Sprintf("The %s does not serve completely: %s. %s", release, missing, now))
		set(app, v1alpha1.Progressing, phase != deadlineExceeded, phase, "Still missing: "+missing+".")
	}

	// The first one gives the reason, so a cause comes before its consequence.
	var troubles []Problem
	if message := work.refused(); message != "" {
		troubles = append(troubles, Problem{Reason: "PodsRefused", Message: "The cluster refuses new Pods: " + message + "."})
	}
	switch phase {
	case deadlineExceeded:
		troubles = append(troubles, Problem{Reason: phase, Message: fmt.Sprintf("The rollout of %s has made no progress for %d seconds: %s. %s",
			release, *work.Deployment.Spec.ProgressDeadlineSeconds, missing, now)})
	case podsMissing:
		troubles = append(troubles, Problem{Reason: phase, Message: "The rollout was complete, and Pods were lost since then: " + missing + "."})
	}
	if problem != nil {
		troubles = append(troubles, *problem)
	}
	if len(troubles) == 0 {
		set(app, v1alpha1.Degraded, false, "AsApproved", "The resources are exactly what the release asks for.")
		return
	}
	var messages []string
	for _, trouble := range troubles {
		messages = append(messages, trouble.Message)
	}
	set(app, v1alpha1.Degraded, true, troubles[0].Reason, strings.Join(messages, " "))
}

// stuck is how long a removal may take before a person has to look at it. A Pod gets 30
// seconds to stop, so the usual reason is a worker that no longer answers.
const stuck = 2 * time.Minute

// remove is Update for an app that has come to its end. The status already lists which of the
// app's own resources are still there.
func remove(app *v1alpha1.Application, work Workload, problem *Problem, at time.Time) {
	set(app, v1alpha1.Ready, false, "Decommissioned", "The app is retired. "+work.serving())
	if problem != nil {
		set(app, v1alpha1.ResourcesApplied, false, problem.Reason, problem.Message)
		set(app, v1alpha1.Deleting, false, problem.Reason, "The removal goes on when this problem is solved.")
		set(app, v1alpha1.Progressing, false, problem.Reason, "The removal goes on when this problem is solved.")
		set(app, v1alpha1.Degraded, true, problem.Reason, problem.Message)
		return
	}
	var left []string
	for _, resource := range app.Status.Resources {
		left = append(left, resource.Kind+" "+resource.Name)
	}
	for _, set := range work.ReplicaSets {
		left = append(left, "ReplicaSet "+set.Name)
	}
	for _, pod := range work.Pods {
		left = append(left, "Pod "+pod.Name)
	}
	if len(left) == 0 {
		app.Status.Release = v1alpha1.AppliedRelease{
			ID: app.Spec.Release.ID, SpecFingerprint: render.Fingerprint(app.Spec), RenderedFingerprint: render.ChildrenFingerprint(nil)}
		const message = "Nothing of the app is left."
		set(app, v1alpha1.ResourcesApplied, true, "Removed", message)
		set(app, v1alpha1.Deleting, false, "Removed", message)
		set(app, v1alpha1.Progressing, false, "Complete", message)
		set(app, v1alpha1.Degraded, false, "AsApproved", message)
		return
	}
	message := fmt.Sprintf("%d still there: %s.", len(left), strings.Join(left, ", "))
	set(app, v1alpha1.ResourcesApplied, false, "Removing", message)
	set(app, v1alpha1.Deleting, true, "Removing", message)
	set(app, v1alpha1.Progressing, true, "Removing", message)
	if since := meta.FindStatusCondition(app.Status.Conditions, v1alpha1.Deleting).LastTransitionTime; at.Sub(since.Time) > stuck {
		set(app, v1alpha1.Degraded, true, "CleanupIncomplete", fmt.Sprintf("The removal began at %s and does not end. %s", since.UTC().Format(time.RFC3339), message))
	} else {
		set(app, v1alpha1.Degraded, false, "AsApproved", "The app is being removed, as approved.")
	}
}

// The reasons for a release that does not serve completely.
const (
	rollingOut       = "RollingOut"
	deadlineExceeded = "DeadlineExceeded" // no progress for so long that waiting makes no sense
	podsMissing      = "PodsMissing"      // it was complete once, and lost Pods since then
	scaling          = "Scaling"          // the autoscaler wants more Pods, and the minimum serves
)

func (w Workload) phase(app *v1alpha1.Application) string {
	d := w.Deployment
	if d == nil || behind(d) {
		return rollingOut // what the Deployment says is about the time before the last change
	}
	progress := condition(d, appsv1.DeploymentProgressing)
	switch least := max(app.Spec.Scaling.MinReplicas, app.Spec.Scaling.Replicas); {
	case progress.Reason == "ProgressDeadlineExceeded" && d.Spec.ProgressDeadlineSeconds != nil:
		return deadlineExceeded
	// Kubernetes says "available" for the release before, until it has made the new Pods.
	case progress.Reason != "NewReplicaSetAvailable" || d.Status.UpdatedReplicas == 0:
		return rollingOut
	case d.Status.AvailableReplicas < least:
		return podsMissing
	}
	return scaling
}

// refused returns what the cluster has answered to the Deployment's last request for Pods,
// if it was no. A quota or a revoked image does that.
func (w Workload) refused() string {
	if w.Deployment == nil || behind(w.Deployment) {
		return ""
	}
	if failure := condition(w.Deployment, appsv1.DeploymentReplicaFailure); failure.Status == corev1.ConditionTrue {
		return failure.Message
	}
	if progress := condition(w.Deployment, appsv1.DeploymentProgressing); progress.Reason == "ReplicaSetCreateError" {
		return progress.Message
	}
	return ""
}

// serving says which releases answer requests. The Service sends them to every Ready Pod of
// the app, whatever its release is.
func (w Workload) serving() string {
	count := map[string]int{}
	for _, pod := range w.Pods {
		if Serves(&pod) {
			count[pod.Annotations[v1alpha1.ReleaseAnnotation]]++
		}
	}
	if len(count) == 0 {
		return "No Pod is Ready."
	}
	var parts []string
	for _, release := range slices.Sorted(maps.Keys(count)) {
		parts = append(parts, fmt.Sprintf("%d of release %s", count[release], release))
	}
	return "Ready Pods now: " + strings.Join(parts, ", ") + "."
}

func behind(d *appsv1.Deployment) bool { return d.Status.ObservedGeneration < d.Generation }

func condition(d *appsv1.Deployment, name appsv1.DeploymentConditionType) appsv1.DeploymentCondition {
	for _, c := range d.Status.Conditions {
		if c.Type == name {
			return c
		}
	}
	return appsv1.DeploymentCondition{}
}

func set(app *v1alpha1.Application, name string, value bool, reason, message string) {
	status := metav1.ConditionFalse
	if value {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type: name, Status: status, Reason: reason, Message: Shorten(message), ObservedGeneration: app.Generation})
}

// Shorten keeps a text within the 512 characters that a condition may have.
func Shorten(text string) string {
	if letters := []rune(text); len(letters) > 512 {
		return string(letters[:509]) + "..."
	}
	return text
}
