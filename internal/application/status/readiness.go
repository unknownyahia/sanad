// Package status judges from what was read whether a release serves, and puts that into
// words. It reads and changes nothing itself.
//
// contracts/tests/reference.py defines the rule, its order and its words. It has two halves.
// The first one asks whether Argo CD has brought the approved spec into the cluster, which
// only the status observer needs to know. The second one asks whether the workload runs that
// spec. The controller reports it in the conditions of the app.
package status

import (
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
)

// State is the answer for one release.
type State string

const (
	Unknown     State = "unknown"     // nobody has looked recently enough
	Syncing     State = "syncing"     // the approved spec has not reached the cluster
	Progressing State = "progressing" // it has, and something is still missing
	Ready       State = "ready"
)

// fresh is how old Argo CD's last look may be.
const fresh = 30 * time.Second

// Release is what was approved and merged.
type Release struct {
	LifecycleID string
	ID          string
	Fingerprint string
	Revisions   []string // the merge commit, and the protected commits after it that still contain the release
}

// Argo is the part of an Argo CD Application that says what has reached the cluster.
type Argo struct {
	Status struct {
		ReconciledAt time.Time `json:"reconciledAt"`
		Sync         struct {
			Revision string `json:"revision"`
		} `json:"sync"`
		Resources []ArgoResource `json:"resources"`
		// The last sync, which can be one of a newer commit than the one above.
		OperationState struct {
			Phase      string `json:"phase"`
			Message    string `json:"message"`
			SyncResult struct {
				Revision  string         `json:"revision"`
				Resources []ArgoResource `json:"resources"`
			} `json:"syncResult"`
		} `json:"operationState"`
		Conditions []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

// ArgoResource is what Argo CD says about one object.
type ArgoResource struct {
	Group   string `json:"group"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"` // only in the result of a sync
}

// Of returns the entry of an app, or an empty one. The overall state also covers the tenant's
// other apps, so it says nothing about this one.
func Of(app string, entries []ArgoResource) ArgoResource {
	for _, entry := range entries {
		if entry.Group == v1alpha1.Group && entry.Kind == "Application" && entry.Name == app {
			return entry
		}
	}
	return ArgoResource{}
}

// Workload is what runs of an app. The Deployment has to be read first and the Pods last.
type Workload struct {
	Deployment  *appsv1.Deployment // nil if there is none
	ReplicaSets []appsv1.ReplicaSet
	Pods        []corev1.Pod
}

// Readiness returns the state of a release, and what is missing if it is not Ready.
func Readiness(release Release, argo Argo, app *v1alpha1.Application, work Workload, now time.Time) (State, string) {
	if state, missing := Arrival(release, argo, app, now); state != Progressing {
		return state, missing
	}
	if app.Status.ObservedGeneration != app.Generation || app.Status.Release.ID != release.ID {
		return Progressing, "the controller has not applied this generation"
	}
	if missing := work.Missing(app); missing != "" {
		return Progressing, missing
	}
	return Ready, ""
}

// Arrival is the first half of the rule. It returns Progressing once the approved spec is in
// the cluster, or else Unknown or Syncing and the reason. The app is nil if there is none.
func Arrival(release Release, argo Argo, app *v1alpha1.Application, now time.Time) (State, string) {
	if now.Sub(argo.Status.ReconciledAt) > fresh {
		return Unknown, "the Argo CD observation is too old"
	}
	if app == nil || Of(app.Name, argo.Status.Resources).Status != "Synced" || !slices.Contains(release.Revisions, argo.Status.Sync.Revision) {
		return Syncing, "this app is not synced at an approved revision"
	}
	if app.Spec.Lifecycle.ID != release.LifecycleID || app.Spec.Release.ID != release.ID || render.Fingerprint(app.Spec) != release.Fingerprint {
		return Syncing, "the live spec is another release"
	}
	return Progressing, ""
}

// Missing says what keeps the release in the app's spec from serving completely. The answer
// is empty if nothing does.
func (w Workload) Missing(app *v1alpha1.Application) string {
	fingerprint := render.Fingerprint(app.Spec)
	carries := func(notes map[string]string) bool {
		return notes[v1alpha1.ReleaseAnnotation] == app.Spec.Release.ID && notes[v1alpha1.FingerprintAnnotation] == fingerprint
	}
	d := w.Deployment
	if d == nil || !metav1.IsControlledBy(d, app) || !carries(d.Spec.Template.Annotations) {
		return "the Deployment does not carry this release"
	}
	want, counts := desired(d), d.Status
	// A new Deployment without a count starts with one replica, until the autoscaler has seen it.
	least := app.Spec.Scaling.MinReplicas
	switch {
	case counts.ObservedGeneration < d.Generation:
		return "the Deployment controller is behind"
	case want < least:
		return fmt.Sprintf("the autoscaler has not reached the minimum, %d of %d wanted", want, least)
	case counts.UpdatedReplicas != want || counts.AvailableReplicas != want || counts.Replicas != want:
		// Kubernetes calls the opposite a complete Deployment: all updated, all available, no old replica left.
		return fmt.Sprintf("%d updated, %d available, %d total, %d wanted", counts.UpdatedReplicas, counts.AvailableReplicas, counts.Replicas, want)
	}
	set := w.Current(app)
	if set == nil {
		return "no single ReplicaSet runs this release"
	}
	var proven int32
	for _, pod := range w.Pods {
		if metav1.IsControlledBy(&pod, set) && carries(pod.Annotations) && Serves(&pod) {
			proven++
		}
	}
	if proven < want {
		return fmt.Sprintf("%d of %d Pods prove this release", proven, want)
	}
	return ""
}

// Current returns the only ReplicaSet of the Deployment that runs the release in the app's
// spec, or nil.
func (w Workload) Current(app *v1alpha1.Application) *appsv1.ReplicaSet {
	if w.Deployment == nil {
		return nil
	}
	var current []*appsv1.ReplicaSet
	fingerprint := render.Fingerprint(app.Spec)
	for i, set := range w.ReplicaSets {
		notes := set.Spec.Template.Annotations
		if metav1.IsControlledBy(&set, w.Deployment) && notes[v1alpha1.ReleaseAnnotation] == app.Spec.Release.ID && notes[v1alpha1.FingerprintAnnotation] == fingerprint &&
			set.Spec.Replicas != nil && *set.Spec.Replicas > 0 {
			current = append(current, &w.ReplicaSets[i])
		}
	}
	if len(current) != 1 {
		return nil
	}
	return current[0]
}

// desired is the number of replicas that a Deployment aims at. The server fills in 1 if it is absent.
func desired(d *appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

// Serves reports whether the Service sends requests to a Pod.
func Serves(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}
