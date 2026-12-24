package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sanad.internal/api/v1alpha1"
)

// of returns the Pods of one release, and how many of them are Ready.
func (n *tenant) of(release string) (all, ready int) {
	n.t.Helper()
	for _, pod := range n.pods() {
		if pod.Annotations[v1alpha1.ReleaseAnnotation] == release {
			all++
			if isReady(pod) {
				ready++
			}
		}
	}
	return all, ready
}

// rollOut makes one Pod of the release Ready at a time, and lets the loop look after every
// step. It fails if the release is reported Ready before all of its Pods are and the Pods of
// the release before are gone. It returns how often only some of the Pods were Ready.
func (n *tenant) rollOut(loop *Reconciler, app *v1alpha1.Application) (partly int) {
	n.t.Helper()
	release, want := app.Spec.Release.ID, int(max(app.Spec.Scaling.Replicas, app.Spec.Scaling.MinReplicas))
	n.until("release "+release+" to be Ready", func() error {
		_, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		n.must(err)
		// The report is read first, so everything that it claims has to be true by now.
		live, says := n.live(), n.condition(v1alpha1.Ready)
		all, ready := n.of(release)
		if says.Status == metav1.ConditionTrue {
			if ready < want || len(n.pods()) != all || live.Status.Release.ID != release || says.ObservedGeneration != live.Generation {
				n.t.Fatalf("release %s is reported Ready early: %d of its %d Pods are Ready, %d Pods in all, %+v", release, ready, all, len(n.pods()), says)
			}
			return nil
		}
		if ready > 0 {
			partly++
		}
		if int(live.Status.Rollout.Desired) != want || strings.Contains(says.Message, "does not carry") {
			n.t.Errorf("the status is about the Deployment before the last write: %+v, %s", live.Status.Rollout, says.Message)
		}
		for _, pod := range n.pods() {
			if pod.Annotations[v1alpha1.ReleaseAnnotation] == release && !isReady(pod) {
				n.markReady(pod)
				break
			}
		}
		return errors.New(says.Message)
	})
	return partly
}

// The same as in test_kubernetes.py, with the loop in this process. A and the second A have
// the same content, so only the release ID tells their Pods apart.
func TestNoReleaseIsReportedReadyEarly(t *testing.T) {
	t.Parallel()
	n := newTenant(t).withPods()
	n.register("active")
	loop := n.controller(interceptor.Funcs{})
	for _, fixture := range []string{"a-first", "b", "a-again"} {
		app := n.release(fixture)
		n.sync(app)
		if partly := n.rollOut(loop, app); partly == 0 {
			t.Errorf("%s was never seen with only some of its Pods Ready", fixture)
		}
		n.expect(v1alpha1.Progressing, metav1.ConditionFalse, "Complete")
		n.expect(v1alpha1.Degraded, metav1.ConditionFalse, "AsApproved")
		if got := n.live().Status.Rollout; got != (v1alpha1.Rollout{Desired: 3, Updated: 3, Available: 3, Total: 3}) {
			t.Errorf("%s: the rollout counts %+v", fixture, got)
		}
	}
}

// The next release never becomes Ready. The status says so and why, and the earlier one
// keeps all of its Pods. When the new Pods get well after all, the rollout goes on.
func TestAnEarlierReleaseKeepsServing(t *testing.T) {
	t.Parallel()
	n := newTenant(t).withPods()
	n.register("active")
	deadline := int64(300)
	loop := n.controller(interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		if u, ok := obj.(interface{ UnstructuredContent() map[string]any }); ok && u.UnstructuredContent()["kind"] == "Deployment" {
			n.must(unstructured.SetNestedField(u.UnstructuredContent(), deadline, "spec", "progressDeadlineSeconds"))
		}
		return c.Apply(ctx, obj, opts...)
	}})
	first, second := n.release("a-first"), n.release("b")
	n.sync(first)
	n.rollOut(loop, first)
	n.told()

	n.sync(second)
	n.until("the first new Pod", func() error {
		n.reconcile(loop)
		if updated := n.live().Status.Rollout.Updated; updated != 1 {
			return fmt.Errorf("%d updated", updated)
		}
		return nil
	})
	n.expect(v1alpha1.Ready, metav1.ConditionFalse, "RollingOut", "3 of release "+first.Spec.Release.ID)
	n.expect(v1alpha1.Degraded, metav1.ConditionFalse, "AsApproved")
	deadline = 1 // nobody wants to wait for the 300 seconds of a real app here
	n.until("the deadline", func() error {
		n.reconcile(loop)
		if now := n.condition(v1alpha1.Ready); now.Reason != "DeadlineExceeded" {
			return errors.New(now.Message)
		}
		return nil
	})
	n.expect(v1alpha1.Ready, metav1.ConditionFalse, "DeadlineExceeded", "3 of release "+first.Spec.Release.ID)
	n.expect(v1alpha1.Progressing, metav1.ConditionFalse, "DeadlineExceeded")
	n.expect(v1alpha1.Degraded, metav1.ConditionTrue, "DeadlineExceeded", "no progress for 1 seconds")
	if got := n.live().Status.Rollout; got != (v1alpha1.Rollout{Desired: 3, Updated: 1, Available: 3, Total: 4}) {
		t.Errorf("the rollout counts %+v", got)
	}
	if told := n.told(); strings.Count(told, "Warning DeadlineExceeded") != 1 || strings.Count(told, "\n") > 3 {
		t.Errorf("the events should name the deadline once and not much else:\n%s", told)
	}
	n.rollOut(loop, second)
	n.expect(v1alpha1.Degraded, metav1.ConditionFalse, "AsApproved")
}

// A complete app loses a Pod, and the cluster refuses another one. The app is then no longer
// Ready, and the status says what the cluster has answered.
func TestALostPodIsReported(t *testing.T) {
	t.Parallel()
	n := newTenant(t).withPods()
	n.register("active")
	loop := n.controller(interceptor.Funcs{})
	app := n.release("a-first")
	n.sync(app)
	n.rollOut(loop, app)

	expect := func(what, reason string, words ...string) {
		t.Helper()
		n.until(what, func() error {
			n.reconcile(loop)
			if now := n.condition(v1alpha1.Degraded); now.Reason != reason {
				return errors.New(now.Message)
			}
			return nil
		})
		n.expect(v1alpha1.Degraded, metav1.ConditionTrue, reason, words...)
		if ready := n.condition(v1alpha1.Ready); ready.Status != metav1.ConditionFalse || !strings.Contains(ready.Message, "Ready Pods now: 2 of release") {
			t.Errorf("Ready is %+v with two of three Pods", ready)
		}
	}
	gone := n.pods()[0]
	n.must(n.admin.Delete(n.ctx, &gone))
	expect("the report about the lost Pod", "PodsMissing", "2 available")
	for _, pod := range n.pods() { // the replacement does not get well, and then there is no room for another
		if !isReady(pod) {
			n.setQuota("pods", "2")
			n.must(n.admin.Delete(n.ctx, &pod))
		}
	}
	expect("the report about the refused Pod", "PodsRefused", "exceeded quota")
}
