package reconcile

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
	"sanad.internal/internal/application/status"
)

// admitted asks the lifecycle register whether the app's spec may be carried out. Admission
// asked the same when the spec was written, but the decision may have changed since then.
func (r *Reconciler) admitted(ctx context.Context, app *v1alpha1.Application, states ...string) error {
	register := &corev1.ConfigMap{}
	err := r.Kube.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: "app-lifecycles"}, register)
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("reading the lifecycle register: %w", err)
	}
	decision, listed := register.Data[app.Spec.Lifecycle.ID]
	if !listed {
		decision = "unregistered"
	}
	for _, state := range states {
		if decision == app.Name+":"+state {
			return nil
		}
	}
	return blocked(5*time.Second, status.NotAdmitted, fmt.Sprintf("Lifecycle %s is %s and does not admit a spec that is %s, so release %s is not carried out.",
		app.Spec.Lifecycle.ID, decision, app.Spec.Lifecycle.State, app.Spec.Release.ID))
}

// retire deletes what belongs to the app and leaves everything else alone. It notes in the
// status what was there.
//
// It takes several looks. The Deployment first gets the order to want no Pods, and it is
// deleted when Kubernetes has seen that. In the middle of a rollout, Kubernetes could
// otherwise start another Pod after the app was reported as removed.
func (r *Reconciler) retire(ctx context.Context, app *v1alpha1.Application, have children) error {
	if err := r.admitted(ctx, app, "retired", "archived"); err != nil {
		return err
	}
	wait, err := r.unsettled(ctx, app, have["Deployment"])
	if err != nil {
		return err
	}
	app.Status.Resources = nil
	// Backward, the autoscaler goes first, so nothing asks for more Pods. The Service goes
	// before the Pods, so no request meets a Pod that is stopping.
	for _, kind := range slices.Backward(kinds) {
		object := have[kind.Kind]
		if object == nil || !metav1.IsControlledBy(object, app) {
			continue
		}
		// It counts as there until a look does not find it.
		app.Status.Resources = append(app.Status.Resources, reference(object))
		if object.GetDeletionTimestamp() != nil {
			continue
		}
		if kind.Kind == "Deployment" && wait {
			if replicas, _, _ := unstructured.NestedInt64(object.Object, "spec", "replicas"); replicas == 0 {
				continue
			}
			none := fmt.Appendf(nil, `{"metadata":{"uid":%q,"resourceVersion":%q},"spec":{"replicas":0}}`, object.GetUID(), object.GetResourceVersion())
			err = removed(kind.Kind, r.Kube.Patch(ctx, object.DeepCopy(), client.RawPatch(types.MergePatchType, none), client.FieldOwner(render.ManagedBy)))
		} else {
			// In the foreground, a Deployment stays until its last Pod is gone, and a Service
			// until its endpoints are. So their absence proves more.
			err = r.remove(ctx, object, metav1.DeletePropagationForeground)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// remove deletes exactly the object that was read.
func (r *Reconciler) remove(ctx context.Context, object *unstructured.Unstructured, how metav1.DeletionPropagation) error {
	uid, version := object.GetUID(), object.GetResourceVersion()
	return removed(object.GetKind(), r.Kube.Delete(ctx, object, client.Preconditions{UID: &uid, ResourceVersion: &version}, client.PropagationPolicy(how)))
}

// removed says what the server's answer to a step of the removal means.
func removed(kind string, err error) error {
	switch {
	case err == nil, apierrors.IsNotFound(err):
		return nil
	case apierrors.IsConflict(err):
		return errStale
	case refused(err):
		return blocked(15*time.Second, "Refused", fmt.Sprintf("The cluster refuses to remove the %s: %s", kind, err))
	}
	return fmt.Errorf("removing the %s: %w", kind, err)
}

// unsettled tells whether Kubernetes may still start a Pod for this Deployment. Its two
// controllers confirm that they have seen the order to stop by the generation in the status.
//
// After 30 seconds the removal goes on without them. An administrator may have paused the
// Deployment, and the garbage collector would still find a late Pod.
func (r *Reconciler) unsettled(ctx context.Context, app *v1alpha1.Application, deployment *unstructured.Unstructured) (bool, error) {
	if deployment == nil || !metav1.IsControlledBy(deployment, app) || deployment.GetDeletionTimestamp() != nil {
		return false, nil
	}
	began := meta.FindStatusCondition(app.Status.Conditions, v1alpha1.Deleting)
	if began != nil && began.Status == metav1.ConditionTrue && time.Since(began.LastTransitionTime.Time) > 30*time.Second {
		return false, nil
	}
	work, err := r.workload(ctx, app, deployment)
	return err == nil && !settled(work), err
}

func settled(work status.Workload) bool {
	d := work.Deployment
	if d.Status.ObservedGeneration < d.Generation || d.Spec.Replicas == nil || *d.Spec.Replicas != 0 {
		return false
	}
	last := false // whether the ReplicaSet of the last release exists, because it would still be to come otherwise
	for _, set := range work.ReplicaSets {
		if set.Status.ObservedGeneration < set.Generation || set.Spec.Replicas == nil || *set.Spec.Replicas != 0 || set.Status.Replicas != 0 {
			return false
		}
		last = last || set.Spec.Template.Annotations[v1alpha1.ReleaseAnnotation] == d.Spec.Template.Annotations[v1alpha1.ReleaseAnnotation]
	}
	return last
}
