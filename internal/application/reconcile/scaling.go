package reconcile

import (
	"context"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
)

// handoff is the field manager that holds the number of replicas while it changes hands.
const handoff = "platform-replicas-handoff"

// handOver prepares a switch between fixed and automatic scaling, in the order of
// docs/internals.md, Replica count. In fixed mode the number of replicas belongs to the controller, and in
// auto mode to the autoscaler. If it belonged to nobody in between, the server would reset
// the app to one replica.
//
// The app keeps its number after each of the steps, and each can be repeated. So a crash
// between them costs nothing, and neither does another release that turns the switch around.
func (r *Reconciler) handOver(ctx context.Context, app *v1alpha1.Application, have children) error {
	live, scaler := have["Deployment"], have["HorizontalPodAutoscaler"]
	if app.Spec.Scaling.Mode == v1alpha1.Auto {
		if live == nil || !owns(live, render.ManagedBy, "f:replicas") {
			return nil
		}
		// The second manager takes the number as it is. After that the controller can let go
		// of it, and the autoscaler comes last.
		count, _, _ := unstructured.NestedInt64(live.Object, "spec", "replicas")
		held := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": live.GetAPIVersion(), "kind": live.GetKind(),
			"metadata": map[string]any{"name": live.GetName(), "namespace": live.GetNamespace()},
			"spec":     map[string]any{"replicas": count},
		}}
		now, err := r.apply(ctx, app, held, live, handoff)
		if err != nil {
			return err
		}
		have["Deployment"] = now
		return nil
	}
	if scaler == nil || !metav1.IsControlledBy(scaler, app) {
		return nil
	}
	if !hadScaler(app) { // its release was never applied completely
		app.Status.Resources = append(app.Status.Resources, reference(scaler))
	}
	// The autoscaler has to be gone before the controller takes the number back. If it still
	// had a decision on its way, the server would refuse that one, because it names the
	// version of the Deployment that it was made about.
	if scaler.GetDeletionTimestamp() == nil {
		if err := r.remove(ctx, scaler, metav1.DeletePropagationBackground); err != nil {
			return err
		}
	}
	err := r.Kube.Get(ctx, client.ObjectKeyFromObject(scaler), scaler.DeepCopy())
	switch {
	case apierrors.IsNotFound(err):
		delete(have, "HorizontalPodAutoscaler")
		return nil
	case err != nil:
		return fmt.Errorf("reading the HorizontalPodAutoscaler: %w", err)
	}
	return blocked(time.Second, "BeingDeleted", "The autoscaler is being deleted. Release "+app.Spec.Release.ID+" is applied when it is gone.")
}

// hadScaler tells whether the last release that was applied completely had an autoscaler.
func hadScaler(app *v1alpha1.Application) bool {
	return slices.ContainsFunc(app.Status.Resources, func(r v1alpha1.ResourceRef) bool { return r.Kind == "HorizontalPodAutoscaler" })
}
