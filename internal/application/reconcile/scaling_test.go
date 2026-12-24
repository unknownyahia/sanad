package reconcile

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"sanad.internal/api/v1alpha1"
)

// scaling returns a release with this scaling. Each number is another release.
func (n *tenant) scaling(number int, how v1alpha1.Scaling) *v1alpha1.Application {
	app := n.release("a-first")
	app.Spec.Release.ID, app.Spec.Scaling = id("rel", number), how
	return app
}

func (n *tenant) fixed(number int, replicas int32) *v1alpha1.Application {
	return n.scaling(number, v1alpha1.Scaling{Mode: v1alpha1.Fixed, Replicas: replicas})
}

func (n *tenant) auto(number int) *v1alpha1.Application {
	return n.scaling(number, v1alpha1.Scaling{Mode: v1alpha1.Auto, MinReplicas: 2, MaxReplicas: 5, TargetCPUUtilization: 65})
}

func (n *tenant) scaler() client.Object {
	n.t.Helper()
	if found := n.child("autoscaling/v2", "HorizontalPodAutoscaler"); found != nil {
		return found
	}
	return nil
}

// scale sets the number of replicas in the way of the autoscaler. No Pod runs in these
// tests, so the real one never has a reason to change the number.
func (n *tenant) scale(replicas int32, manager string) {
	n.t.Helper()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: n.app}}
	n.must(n.admin.SubResource("scale").Update(n.ctx, deployment, client.WithSubResourceBody(
		&autoscalingv1.Scale{ObjectMeta: deployment.ObjectMeta, Spec: autoscalingv1.ScaleSpec{Replicas: replicas}}), client.FieldOwner(manager)))
}

// numbers returns, when it is called, every number of replicas that the Deployment has asked
// for in the meantime. The server sends one event for each change, so it misses none.
func (n *tenant) numbers() func() []int32 {
	n.t.Helper()
	events, err := n.admin.Watch(n.ctx, &appsv1.DeploymentList{}, client.InNamespace(n.name), client.MatchingFields{"metadata.name": n.app})
	n.must(err)
	var mu sync.Mutex
	var seen []int32
	var version string
	go func() {
		for event := range events.ResultChan() {
			if live, ok := event.Object.(*appsv1.Deployment); ok {
				mu.Lock()
				if number := *live.Spec.Replicas; len(seen) == 0 || seen[len(seen)-1] != number {
					seen = append(seen, number)
				}
				version = live.ResourceVersion
				mu.Unlock()
			}
		}
	}()
	return func() []int32 {
		n.t.Helper()
		n.until("the watch to have seen everything", func() error {
			live := n.deployment()
			mu.Lock()
			defer mu.Unlock()
			if version != live.GetResourceVersion() {
				return fmt.Errorf("it has seen version %s of %s", version, live.GetResourceVersion())
			}
			return nil
		})
		events.Stop()
		return seen
	}
}

// The first test of package 3.2. Each switch is killed at each of its writes, before and
// after the server has done it. The number of replicas only ever changes to the one that the
// release asks for, and nobody reads that somebody has changed the app directly.
func TestASwitchOfTheScalingKeepsTheNumberOfReplicas(t *testing.T) {
	t.Parallel()
	t.Run("apps", func(t *testing.T) {
		scenario := func(name string, writes int, begin func(*tenant), release func(*tenant) *v1alpha1.Application, want ...int32) {
			space := newTenant(t)
			for i := range 2 * writes {
				at, done := int32(i/2+1), i%2 == 1
				t.Run(fmt.Sprintf("%s, write %d, done %t", name, at, done), func(t *testing.T) {
					t.Parallel()
					n := space.other(fmt.Sprintf("app-%d", i), 10+i)
					n.t = t
					n.register("active")
					begin(n)
					n.told()
					numbers := n.numbers()
					app := release(n)
					n.sync(app)
					n.interrupt(&killed{at: at, done: done})
					n.reconcile(n.controller(interceptor.Funcs{}))
					n.carries(app)
					if seen := numbers(); !slices.Equal(seen, want) {
						t.Errorf("the numbers of replicas were %d, want %d", seen, want)
					}
					if hasScaler := n.scaler() != nil; hasScaler != (app.Spec.Scaling.Mode == v1alpha1.Auto) {
						t.Errorf("an app in the mode %s has an autoscaler: %t", app.Spec.Scaling.Mode, hasScaler)
					}
					if said := n.told(); strings.Contains(said, "ChangeUndone") {
						t.Errorf("the switch counts as a direct change: %s", said)
					}
					n.expect(v1alpha1.ResourcesApplied, metav1.ConditionTrue, "Applied")
				})
			}
		}
		apply := func(n *tenant, app *v1alpha1.Application) {
			n.sync(app)
			n.reconcile(n.controller(interceptor.Funcs{}))
		}
		auto := func(n *tenant) *v1alpha1.Application { return n.auto(2) }
		four := func(n *tenant) *v1alpha1.Application { return n.fixed(3, 4) }
		scenario("fixed to automatic", 6, func(n *tenant) { apply(n, n.fixed(1, 3)) }, auto, 3)
		scenario("automatic to fixed", 5, func(n *tenant) {
			apply(n, n.auto(1))
			n.scale(5, "kube-controller-manager")
		}, four, 5, 4)
		// The autoscaler has never changed the number, so it still belongs to the handover.
		scenario("there and back at once", 5, func(n *tenant) {
			apply(n, n.fixed(1, 3))
			apply(n, auto(n))
		}, four, 3, 4)
		// The next release turns a switch around that has not come to its end.
		for at := range int32(6) {
			scenario(fmt.Sprintf("back after %d writes", at), 1, func(n *tenant) {
				apply(n, n.fixed(1, 3))
				n.sync(auto(n))
				n.interrupt(&killed{at: at + 1})
			}, four, 3, 4)
		}
	})
}

// After a switch, everything is as it was: the controller defends the number of replicas in
// fixed mode, and leaves it to the autoscaler in auto mode.
func TestTheNumberOfReplicasHasOneOwner(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	loop := n.controller(interceptor.Funcs{})
	for round := range 2 {
		n.sync(n.auto(20 + round))
		n.reconcile(loop)
		n.scale(4, "kube-controller-manager")
		n.reconcile(loop)
		if now, _, _ := unstructured.NestedInt64(n.deployment().Object, "spec", "replicas"); now != 4 {
			t.Errorf("the controller has changed the autoscaler's number to %d", now)
		}

		app := n.fixed(30+round, 3)
		n.sync(app)
		n.reconcile(loop)
		n.carries(app)
		n.told()
		n.scale(1, "kubectl")
		n.reconcile(loop)
		n.carries(app)
		if said := n.told(); !strings.Contains(said, "ChangeUndone") || !strings.Contains(said, ".spec.replicas") {
			t.Errorf("a direct change in fixed mode was undone without a word: %q", said)
		}
	}
}

// Somebody else's autoscaler has the name that the app's own would get.
func TestAForeignAutoscalerStopsTheSwitch(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	n.sync(n.fixed(1, 3))
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	before := n.written()
	foreign := n.foreign()
	n.sync(n.auto(2))
	n.reconcile(loop)
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionFalse, "NameTaken", "HorizontalPodAutoscaler "+n.app)
	n.stillThere(foreign)
	n.must(n.admin.Delete(n.ctx, foreign))
	if after := n.written(); before != after {
		t.Errorf("something was changed:\n%s\n%s", before, after)
	}
	n.reconcile(loop)
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionTrue, "Applied")
	n.must(n.admin.Delete(n.ctx, n.scaler())) // a lost autoscaler is no switch
	n.reconcile(loop)
	n.carries(n.live())
}

// An app that starts in auto mode has no switch behind it. Its autoscaler can still be missing:
// after a crash between the two, or because somebody has deleted it.
func TestALostAutoscalerIsNoSwitch(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	app := n.release("auto-scaling")
	n.sync(app)
	n.interrupt(&killed{at: 2}) // the Deployment exists, and the autoscaler does not yet
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.reconcile(loop)
	n.carries(app)
	n.must(n.admin.Delete(n.ctx, n.child("autoscaling/v2", "HorizontalPodAutoscaler")))
	n.reconcile(loop)
	n.carries(app)
}
