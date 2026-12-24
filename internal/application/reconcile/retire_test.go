package reconcile

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/status"
)

// decommission returns the approved spec that ends the app.
func (n *tenant) decommission(number int) *v1alpha1.Application {
	n.t.Helper()
	app := n.release("a-again")
	app.Spec.Release.ID = id("rel", number)
	app.Spec.Lifecycle.State = v1alpha1.Decommissioned
	return app
}

// left lists everything in the namespace that has the labels of the app or belongs to it.
func (n *tenant) left() []string {
	n.t.Helper()
	uid := n.live().UID
	var all []string
	for _, kind := range []string{"apps/v1 Deployment", "apps/v1 ReplicaSet", "v1 Pod", "v1 Service", "policy/v1 PodDisruptionBudget", "autoscaling/v2 HorizontalPodAutoscaler"} {
		version, name, _ := strings.Cut(kind, " ")
		list := &unstructured.UnstructuredList{}
		list.SetAPIVersion(version)
		list.SetKind(name + "List")
		n.must(n.admin.List(n.ctx, list, client.InNamespace(n.name)))
		for _, object := range list.Items {
			owner := metav1.GetControllerOf(&object)
			if object.GetLabels()[v1alpha1.LifecycleLabel] == n.life || owner != nil && owner.UID == uid {
				all = append(all, name+" "+object.GetName())
			}
		}
	}
	return all
}

// foreign creates an autoscaler with the name of the app that belongs to nobody. An app in
// fixed mode has none, so the name is free.
func (n *tenant) foreign() *autoscalingv2.HorizontalPodAutoscaler {
	n.t.Helper()
	object := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: n.app},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{MaxReplicas: 3, ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "somebody-elses"}}}
	n.must(n.admin.Create(n.ctx, object))
	return object
}

func (n *tenant) stillThere(object client.Object) {
	n.t.Helper()
	now := &metav1.PartialObjectMetadata{}
	gvk, err := n.admin.GroupVersionKindFor(object)
	n.must(err)
	now.SetGroupVersionKind(gvk)
	if err := n.admin.Get(n.ctx, client.ObjectKeyFromObject(object), now); err != nil || now.UID != object.GetUID() || now.DeletionTimestamp != nil {
		n.t.Errorf("the foreign %s has been touched: %v, %v", gvk.Kind, now.ObjectMeta, err)
	}
}

// untilRemoved lets the loop work until it reports that nothing is left. Then that has to be true.
func (n *tenant) untilRemoved(loop *Reconciler, app *v1alpha1.Application) {
	n.t.Helper()
	n.until("the app to be removed", func() error {
		_, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		n.must(err)
		deleting := n.condition(v1alpha1.Deleting)
		if deleting.Reason != "Removed" {
			return errors.New(deleting.Message)
		}
		return nil
	})
	// Kubernetes must not be about to start another Pod either.
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if left := n.left(); len(left) > 0 {
			n.t.Fatalf("reported as removed, but there is still %v", left)
		}
	}
	n.expect(v1alpha1.Deleting, metav1.ConditionFalse, "Removed")
	n.expect(v1alpha1.Ready, metav1.ConditionFalse, "Decommissioned")
	n.expect(v1alpha1.Progressing, metav1.ConditionFalse, "Complete")
	n.expect(v1alpha1.Degraded, metav1.ConditionFalse, "AsApproved")
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionTrue, "Removed")
	if s := n.live().Status; s.Release.ID != app.Spec.Release.ID || s.ObservedGeneration != n.live().Generation || len(s.Resources) != 0 || s.Rollout != (v1alpha1.Rollout{}) {
		n.t.Errorf("the status after the removal is %+v", s)
	}
}

// The first test of package 1.4: the app is retired in the middle of a rollout, while one of
// its Pods is still stopping.
func TestNothingOfARetiredAppRemains(t *testing.T) {
	t.Parallel()
	n := newTenant(t).withPods()
	n.register("active")
	loop := n.controller(interceptor.Funcs{})
	first := n.release("a-first")
	n.sync(first)
	n.rollOut(loop, first)
	other := n.other("other-app", 2) // the same tenant, and another app
	other.register("active")
	other.sync(other.release("a-first"))
	other.reconcile(loop)
	foreign := n.foreign()

	// This Pod takes its time to stop, like an app that finishes its last requests.
	slow := n.pods()[0]
	slow.Finalizers = []string{"sanad.internal/test"}
	n.must(n.admin.Update(n.ctx, &slow))
	n.must(n.admin.Delete(n.ctx, &slow))
	n.sync(n.release("b"))
	n.reconcile(loop)

	end := n.decommission(9)
	n.register("retired")
	n.sync(end)
	n.until("everything but the slow Pod to be gone", func() error {
		n.reconcile(loop)
		if deleting := n.condition(v1alpha1.Deleting); deleting.Status != metav1.ConditionTrue || !strings.Contains(deleting.Message, slow.Name) {
			t.Fatalf("the Pod %s is still stopping, and the status says %+v", slow.Name, deleting)
		}
		if n.service() != nil || n.budget() != nil || len(n.pods()) > 0 {
			return fmt.Errorf("there is still %v", n.left())
		}
		return nil
	})
	n.expect(v1alpha1.Ready, metav1.ConditionFalse, "Decommissioned")
	n.expect(v1alpha1.Progressing, metav1.ConditionTrue, "Removing")

	n.must(n.admin.Get(n.ctx, client.ObjectKeyFromObject(&slow), &slow))
	slow.Finalizers = nil
	n.must(n.admin.Update(n.ctx, &slow))
	n.untilRemoved(loop, end)
	n.stillThere(foreign)
	other.reconcile(loop)
	other.carries(other.release("a-first"))

	// A former leader wakes up and finishes the create that it had begun long ago.
	late := &unstructured.Unstructured{}
	late.SetAPIVersion("v1")
	late.SetKind("Service")
	late.SetNamespace(n.name)
	late.SetName(n.app)
	late.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(n.live(), v1alpha1.GroupVersion.WithKind("Application"))})
	n.must(unstructured.SetNestedSlice(late.Object, []any{map[string]any{"port": int64(80)}}, "spec", "ports"))
	n.must(n.admin.Create(n.ctx, late))
	n.untilRemoved(loop, end)
}

// The removal is interrupted before and after each of its writes. The next loop finishes it,
// and nobody else loses anything.
func TestAnInterruptedRemovalIsFinished(t *testing.T) {
	t.Parallel()
	space := newTenant(t).withPods()
	space.setQuota("limits.cpu", "100")
	space.setQuota("pods", "100")
	for i := range 12 {
		at, done := int32(i/2+1), i%2 == 1
		t.Run(fmt.Sprintf("write %d, done %t", at, done), func(t *testing.T) {
			t.Parallel()
			n := space.other(fmt.Sprintf("app-%d", i), 10+i)
			n.t = t
			n.register("active")
			n.sync(n.release("a-first"))
			loop := n.controller(interceptor.Funcs{})
			n.reconcile(loop)
			foreign := n.foreign()
			end := n.decommission(9)
			n.register("retired")
			n.sync(end)
			n.interrupt(&killed{at: at, done: done})
			n.untilRemoved(loop, end)
			n.stillThere(foreign)
		})
	}
}

// The register has the last word about new work. Without it, what runs is kept as it is.
func TestTheRegisterDecidesAboutNewWork(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	register := func(value any) {
		t.Helper()
		n.patchData(n.name, "app-lifecycles", map[string]any{n.life: value})
	}
	n.register("active")
	first, second := n.release("a-first"), n.release("b")
	n.sync(first)
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.expect(v1alpha1.PolicySatisfied, metav1.ConditionTrue, "Admitted")

	// Admission lets the next release in, and then the register changes.
	n.sync(second)
	before := n.written()
	for value, words := range map[any]string{nil: "unregistered", n.app + ":retired": "retired", n.app + ":archived": "archived", "another-app:active": "another-app:active"} {
		register(value)
		n.reconcile(loop)
		n.expect(v1alpha1.PolicySatisfied, metav1.ConditionFalse, "NotAdmitted", words, n.life)
		n.expect(v1alpha1.ResourcesApplied, metav1.ConditionFalse, "NotAdmitted")
		if after := n.written(); before != after {
			t.Errorf("something was changed although the register says %v:\n%s\n%s", value, before, after)
		}
	}
	register(n.app + ":active")
	n.reconcile(loop)
	n.carries(second)
	n.expect(v1alpha1.PolicySatisfied, metav1.ConditionTrue, "Admitted")

	// What was applied before is kept up, even without any register.
	n.must(n.admin.Delete(n.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: "app-lifecycles"}}))
	n.must(n.admin.Delete(n.ctx, n.service()))
	n.reconcile(loop)
	n.carries(second)

	// A spec that ends the app is new work too.
	n.must(n.admin.Create(n.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: "app-lifecycles"},
		Data: map[string]string{n.life: n.app + ":retired"}}))
	end := n.decommission(9)
	n.sync(end)
	before = n.written()
	register(n.app + ":active")
	n.reconcile(loop)
	n.expect(v1alpha1.PolicySatisfied, metav1.ConditionFalse, "NotAdmitted", "active")
	if after := n.written(); before != after || n.deployment().GetDeletionTimestamp() != nil {
		t.Errorf("something was removed before the end was recorded:\n%s\n%s", before, after)
	}
	register(n.app + ":archived")
	n.untilRemoved(loop, end)
}

// The same release ID with another content is new work, and not the release that runs.
func TestAReleaseIDIsNotEnoughToSkipTheRegister(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	first := n.release("a-first")
	n.sync(first)
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.sync(n.release("b"))
	again := n.release("b")
	again.Spec.Release.ID = first.Spec.Release.ID
	n.sync(again)
	n.patchData(n.name, "app-lifecycles", map[string]any{n.life: nil})
	before := n.written()
	n.reconcile(loop)
	n.expect(v1alpha1.PolicySatisfied, metav1.ConditionFalse, "NotAdmitted")
	if after := n.written(); before != after {
		t.Errorf("another content was applied under an old ID:\n%s\n%s", before, after)
	}
}

// An administrator has paused the Deployment before the last release. Kubernetes then never
// makes the ReplicaSet of that release, so the removal cannot wait for it.
func TestARemovalDoesNotWaitForever(t *testing.T) {
	t.Parallel()
	n := newTenant(t).withPods()
	n.register("active")
	n.sync(n.release("a-first"))
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.until("the first release to have its Pods", func() error {
		if there := len(n.pods()); there != 3 {
			return fmt.Errorf("%d Pods are there", there)
		}
		return nil
	})
	n.must(n.admin.Patch(n.ctx, n.deployment(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"paused":true}}`)), client.FieldOwner("kubectl-edit")))
	n.sync(n.release("b"))
	n.reconcile(loop)
	end := n.decommission(9)
	n.register("retired")
	n.sync(end)
	n.until("all Pods to be gone", func() error {
		n.reconcile(loop)
		if left := len(n.pods()); left > 0 {
			return fmt.Errorf("%d Pods are left", left)
		}
		return nil
	})
	n.reconcile(loop)
	if live := n.deployment(); live == nil || live.GetDeletionTimestamp() != nil {
		t.Fatal("the Deployment was deleted although Kubernetes has not confirmed anything")
	}
	// Half a minute passes. The paused Deployment never confirms anything, but by then Kubernetes has long seen that
	// the first release wants no Pods any more. Without this wait, it could still start one after the removal.
	n.until("the first release to have come to rest", func() error {
		sets := &appsv1.ReplicaSetList{}
		n.must(n.admin.List(n.ctx, sets, client.InNamespace(n.name)))
		for _, set := range sets.Items {
			if *set.Spec.Replicas != 0 || set.Status.Replicas != 0 || set.Status.ObservedGeneration < set.Generation {
				return fmt.Errorf("%s wants %d Pods and has %d", set.Name, *set.Spec.Replicas, set.Status.Replicas)
			}
		}
		return nil
	})
	app := n.live()
	for i := range app.Status.Conditions {
		app.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-31 * time.Second))
	}
	n.must(n.admin.Status().Update(n.ctx, app))
	n.untilRemoved(loop, end)
}

// Each of these moments passes too quickly to be met on a cluster on purpose.
func TestAStopIsConfirmedByBothControllers(t *testing.T) {
	t.Parallel()
	example := func() status.Workload {
		notes := map[string]string{v1alpha1.ReleaseAnnotation: "rel-b"}
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Spec: appsv1.DeploymentSpec{Replicas: new(int32(0))}, Status: appsv1.DeploymentStatus{ObservedGeneration: 3}}
		d.Spec.Template.Annotations = notes
		old := appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Spec: appsv1.ReplicaSetSpec{Replicas: new(int32(0))}, Status: appsv1.ReplicaSetStatus{ObservedGeneration: 2}}
		last := *old.DeepCopy()
		last.Spec.Template.Annotations = notes
		return status.Workload{Deployment: d, ReplicaSets: []appsv1.ReplicaSet{old, last}}
	}
	if !settled(example()) {
		t.Error("nothing can start another Pod, and it is not settled")
	}
	for what, change := range map[string]func(*status.Workload){
		"the Deployment wants Pods":                         func(w *status.Workload) { w.Deployment.Spec.Replicas = new(int32(1)) },
		"the Deployment's controller has not seen the stop": func(w *status.Workload) { w.Deployment.Status.ObservedGeneration = 2 },
		"a ReplicaSet wants Pods":                           func(w *status.Workload) { w.ReplicaSets[0].Spec.Replicas = new(int32(1)) },
		"a ReplicaSet has Pods":                             func(w *status.Workload) { w.ReplicaSets[0].Status.Replicas = 1 },
		"a ReplicaSet's controller has not seen the stop":   func(w *status.Workload) { w.ReplicaSets[1].Status.ObservedGeneration = 1 },
		"the last ReplicaSet does not exist yet":            func(w *status.Workload) { w.ReplicaSets = w.ReplicaSets[:1] },
	} {
		work := example()
		if change(&work); settled(work) {
			t.Errorf("%s, and it counts as settled", what)
		}
	}
}
