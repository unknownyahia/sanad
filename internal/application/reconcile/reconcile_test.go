package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"sanad.internal/api/v1alpha1"
)

// The first test of package 1.2.
func TestReconcilingAgainChangesNothing(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	app := n.release("a-first")
	n.register("active")
	n.sync(app)
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.versions()      // waits for Kubernetes' last word about the Deployment
	n.reconcile(loop) // the status follows it
	before := n.versions()
	if len(before) != 4 {
		t.Fatalf("the app and three resources are expected, not %v", before)
	}
	for range 3 {
		n.reconcile(loop)
	}
	restarted := &killed{at: 1000} // only counts
	n.reconcile(n.controller(restarted.funcs()))
	if writes := restarted.writes.Load(); writes != 3 {
		t.Errorf("%d writes, although each of the three resources is applied once and the status stays the same", writes)
	}
	if after := n.versions(); !maps.Equal(before, after) {
		t.Errorf("reconciling again changed something:\n%v\n%v", before, after)
	}
	n.carries(app)
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionTrue, "Applied")
}

// A field that nobody fills looks like an answer and is none. One had been there until M3.
func TestEveryFieldOfTheStatusIsFilled(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	n.sync(n.release("a-first"))
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.versions() // waits for Kubernetes' last word about the Deployment
	n.reconcile(loop)

	file, err := os.ReadFile("../../../deploy/base/application-crd.yaml")
	n.must(err)
	var definition struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct{ Properties map[string]field }
				}
			}
		}
	}
	n.must(yaml.Unmarshal(file, &definition))
	text, err := json.Marshal(n.live().Status)
	n.must(err)
	var status any
	n.must(json.Unmarshal(text, &status))
	if empty := definition.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].empty("status", status); len(empty) > 0 {
		t.Errorf("nobody fills %v in %s", empty, text)
	}
}

type field struct {
	Properties map[string]field
	Items      *field
}

// empty returns the fields of the definition that are missing in a value. In a list, one entry
// with the field is enough, because a Service for example has no generation.
func (f field) empty(path string, values ...any) (missing []string) {
	if f.Items != nil {
		var entries []any
		for _, value := range values {
			list, _ := value.([]any)
			entries = append(entries, list...)
		}
		return f.Items.empty(path+"[]", entries...)
	}
	for name, inner := range f.Properties {
		var found []any
		for _, value := range values {
			if object, _ := value.(map[string]any); object[name] != nil {
				found = append(found, object[name])
			}
		}
		if len(found) == 0 {
			missing = append(missing, path+"."+name)
			continue
		}
		missing = append(missing, inner.empty(path+"."+name, found...)...)
	}
	return missing
}

func TestAForeignServiceIsReportedAndLeftAlone(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: n.app},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}, Selector: map[string]string{"app": "someone-else"}}}
	n.must(n.admin.Create(n.ctx, foreign))
	app := n.release("a-first")
	n.register("active")
	n.sync(app)
	loop := n.controller(interceptor.Funcs{})
	for range 3 {
		n.reconcile(loop)
	}
	if now := n.service(); now == nil || now.GetResourceVersion() != foreign.ResourceVersion {
		t.Errorf("the foreign Service has changed: %v", now)
	}
	if n.deployment() != nil || n.budget() != nil {
		t.Error("the app was started without its Service")
	}
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionFalse, "NameTaken", "Service "+n.app)

	// As soon as the name is free, the app gets it.
	n.must(n.admin.Delete(n.ctx, foreign))
	n.reconcile(loop)
	n.carries(app)
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionTrue, "Applied")
}

// Somebody takes the name between the look at the resources and the write.
func TestANameThatIsTakenInTheMeantimeIsLeftAlone(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	n.sync(n.release("a-first"))
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: n.app},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}}}
	var once sync.Once
	loop := n.controller(interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		once.Do(func() { n.must(n.admin.Create(n.ctx, foreign)) })
		return c.Apply(ctx, obj, opts...)
	}})
	n.reconcile(loop)
	if now := n.service(); now.GetResourceVersion() != foreign.ResourceVersion {
		t.Errorf("the foreign Service has changed: %v", now)
	}
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionFalse, "NameTaken", "Service "+n.app)
}

// killed makes the nth write of a loop fail, as if the process had been killed around it:
// before the server got the request, or after it had done what it was asked for. A write
// that the server refuses does not count.
type killed struct {
	at     int32
	done   bool // whether the server still did it
	writes atomic.Int32
	dead   atomic.Bool
}

func (k *killed) funcs() interceptor.Funcs {
	write := func(send func() error) error {
		if k.dead.Load() || k.writes.Load() == k.at-1 && !k.done {
			k.dead.Store(true)
			return errors.New("killed")
		}
		if err := send(); err != nil {
			return err
		}
		if k.writes.Add(1) == k.at {
			k.dead.Store(true)
			return errors.New("killed")
		}
		return nil
	}
	return interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			return write(func() error { return c.Apply(ctx, obj, opts...) })
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return write(func() error { return c.Patch(ctx, obj, patch, opts...) })
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			return write(func() error { return c.Delete(ctx, obj, opts...) })
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			return write(func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) })
		},
	}
}

// interrupt runs the loop until it is killed.
func (n *tenant) interrupt(k *killed) {
	n.t.Helper()
	loop := n.controller(k.funcs())
	n.until("the crash", func() error {
		_, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		if err != nil && k.dead.Load() {
			return nil
		}
		return fmt.Errorf("still alive after %d writes: %v", k.writes.Load(), err)
	})
}

// A create and an update are interrupted at each of their writes, before and after the
// server has done it. The next loop always finishes them, and nothing exists twice.
func TestAnInterruptedReconcileIsFinished(t *testing.T) {
	t.Parallel()
	space := newTenant(t)
	t.Run("apps", func(t *testing.T) {
		for i := range 8 {
			at, done := int32(i/2+1), i%2 == 1
			t.Run(fmt.Sprintf("write %d, done %t", at, done), func(t *testing.T) {
				t.Parallel()
				n := space.other(fmt.Sprintf("app-%d", i), 10+i)
				n.t = t
				n.register("active")
				first := n.release("a-first")
				n.sync(first)
				n.interrupt(&killed{at: at, done: done})
				n.reconcile(n.controller(interceptor.Funcs{}))
				n.carries(first)
				uid := n.deployment().GetUID()

				second := n.release("b")
				n.sync(second)
				n.interrupt(&killed{at: at, done: done})
				n.reconcile(n.controller(interceptor.Funcs{}))
				n.carries(second)
				if n.deployment().GetUID() != uid {
					t.Error("the Deployment was replaced instead of changed")
				}
			})
		}
	})
	list := &unstructured.UnstructuredList{}
	for _, kind := range kinds[:3] {
		list.SetGroupVersionKind(kind)
		space.must(space.admin.List(space.ctx, list, client.InNamespace(space.name)))
		if len(list.Items) != 8 {
			t.Errorf("%d objects of the kind %s for 8 apps", len(list.Items), kind.Kind)
		}
	}
}

// A leader is paused right after it has read the app, or right before it writes. Meanwhile,
// its successor applies the next release. When the old leader wakes up, its write must have
// no effect.
func TestAPausedLeaderCannotBringBackAnOldRelease(t *testing.T) {
	t.Parallel()
	for _, moment := range []string{"after reading the app", "before writing"} {
		t.Run(moment, func(t *testing.T) {
			t.Parallel()
			n := newTenant(t)
			n.register("active")
			n.sync(n.release("a-first"))
			n.reconcile(n.controller(interceptor.Funcs{}))
			n.sync(n.release("b"))

			asleep, wake := make(chan bool), make(chan bool)
			var once sync.Once
			pause := func() {
				once.Do(func() {
					asleep <- true
					<-wake
				})
			}
			var answers []error
			old := n.controller(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					err := c.Get(ctx, key, obj, opts...)
					if _, app := obj.(*v1alpha1.Application); app && moment == "after reading the app" {
						pause()
					}
					return err
				},
				Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
					pause()
					err := c.Apply(ctx, obj, opts...)
					answers = append(answers, err)
					return err
				},
			})
			result := make(chan error)
			go func() {
				_, err := old.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
				result <- err
			}()
			<-asleep // it knows release B and nothing newer

			again := n.release("a-again")
			n.sync(again)
			n.reconcile(n.controller(interceptor.Funcs{}))
			before := n.written()
			time.Sleep(1100 * time.Millisecond) // the server notes the time of a write in whole seconds
			wake <- true
			if err := <-result; err != nil {
				t.Errorf("the old leader reports %v instead of looking again", err)
			}
			if len(answers) != 1 || answers[0] == nil {
				t.Errorf("the server should have refused the old leader's first write: %v", answers)
			}
			if after := n.written(); before != after {
				t.Errorf("the old leader has changed something:\n%s\n%s", before, after)
			}
			n.carries(again)
		})
	}
}

// An administrator changes what belongs to the controller, adds something of their own, and
// deletes a resource. The first and the last are undone, and the addition is reported.
func TestChangesByHand(t *testing.T) {
	t.Parallel()
	n := newTenant(t).withPods()
	n.register("active")
	app := n.release("a-first")
	n.sync(app)
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.told()

	byHand := func(object *unstructured.Unstructured, patch string) {
		t.Helper()
		n.must(n.admin.Patch(n.ctx, object, client.RawPatch(types.StrategicMergePatchType, []byte(patch)), client.FieldOwner("kubectl-edit")))
	}
	byHand(n.deployment(), `{"metadata":{"annotations":{"note":"keep me"}},"spec":{"replicas":7,"template":{"spec":{"containers":[{"name":"app","image":"`+image("b")+`"}]}}}}`)
	n.must(n.admin.Delete(n.ctx, n.budget()))
	n.reconcile(loop)
	n.carries(app)
	if n.deployment().GetAnnotations()["note"] != "keep me" {
		t.Error("a field that does not belong to the controller was removed")
	}
	if told := n.told(); strings.Count(told, "ChangeUndone") != 1 || !strings.Contains(told, `"kubectl-edit"`) || !strings.Contains(told, ".image") {
		t.Errorf("the events do not say what was undone: %s", told)
	}
	n.expect(v1alpha1.Degraded, metav1.ConditionFalse, "AsApproved")

	// The cluster admits this container. So the only thing to say about it is that no release asks for it.
	byHand(n.deployment(), `{"spec":{"template":{"spec":{"containers":[{"name":"extra","image":"`+image("a")+`","resources":{"limits":{"cpu":"1m","memory":"1Mi"}},"securityContext":{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}}}`)
	n.reconcile(loop)
	n.expect(v1alpha1.Degraded, metav1.ConditionTrue, "ChangedDirectly", "kubectl-edit", "Deployment")
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionTrue, "Applied") // the release itself is in place
	byHand(n.deployment(), `{"spec":{"template":{"spec":{"containers":[{"name":"extra","$patch":"delete"}]}}}}`)
	n.reconcile(loop)
	n.expect(v1alpha1.Degraded, metav1.ConditionFalse, "AsApproved")
	n.carries(app)

	// It refuses this one. That is worse, so it comes first, and the message still names who has added something.
	byHand(n.deployment(), `{"spec":{"template":{"spec":{"containers":[{"name":"extra","image":"`+image("b")+`"}]}}}}`)
	n.until("the cluster to refuse the Pods", func() error {
		n.reconcile(loop)
		if now := n.condition(v1alpha1.Degraded); now.Reason != "PodsRefused" {
			return errors.New(now.Reason)
		}
		return nil
	})
	n.expect(v1alpha1.Degraded, metav1.ConditionTrue, "PodsRefused", "kubectl-edit has added something to the Deployment")
}

// Kubernetes writes the status of the Deployment between the controller's look at it and the write that undoes a
// change by hand. That write is refused, and the next one follows at once. The change counts as undone once.
func TestAChangeIsUndoneOnceAlthoughTheDeploymentMovesOn(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	app := n.release("a-first")
	n.sync(app)
	n.reconcile(n.controller(interceptor.Funcs{}))
	n.told()
	n.must(n.admin.Patch(n.ctx, n.deployment(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":7}}`)), client.FieldOwner("kubectl-edit")))

	refused := 0
	loop := n.controller(interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		if slices.Contains(opts, client.ApplyOption(client.ForceOwnership)) && refused < 3 {
			refused++
			n.must(n.admin.Patch(n.ctx, n.deployment(), client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"annotations":{"seen":"%d"}}}`, refused)), client.FieldOwner("kubernetes")))
		}
		return c.Apply(ctx, obj, opts...)
	}})
	began := time.Now()
	for range 3 {
		result, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		n.must(err)
		if result.RequeueAfter == 0 || result.RequeueAfter > 250*time.Millisecond {
			t.Errorf("after a refused write, the controller wants to look again in %s", result.RequeueAfter)
		}
	}
	if said := n.told(); strings.Contains(said, "ChangeUndone") || strings.Contains(said, "Contested") {
		t.Errorf("nothing was undone yet, and the controller says: %s", said)
	}
	n.reconcile(loop)
	n.carries(app)
	if said := n.told(); strings.Count(said, "ChangeUndone") != 1 || strings.Contains(said, "Contested") {
		t.Errorf("the change was undone once, and the controller says: %s", said)
	}
	if took := time.Since(began); refused != 3 || took > 5*time.Second {
		t.Errorf("%d writes were refused, and it took %s", refused, took)
	}
}

// Another program insists on another value. The controller must not fight it at full speed.
func TestAContestedFieldIsNotFoughtOver(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	app := n.release("a-first")
	n.sync(app)
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	n.told()
	for range 20 {
		n.must(n.admin.Patch(n.ctx, n.deployment(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":9}}`)), client.FieldOwner("other-scaler")))
		_, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		n.must(err)
	}
	if undone := strings.Count(n.told(), "ChangeUndone"); undone < 1 || undone > 3 {
		t.Errorf("the change was undone %d times within a few seconds", undone)
	}
	n.until("the last word to be the other program's", func() error {
		n.must(n.admin.Patch(n.ctx, n.deployment(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":9}}`)), client.FieldOwner("other-scaler")))
		_, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		if n.condition(v1alpha1.ResourcesApplied).Reason != "Contested" {
			return errors.New("not yet")
		}
		return err
	})
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionFalse, "Contested", "other-scaler", ".spec.replicas")
	n.until("the controller's next turn", func() error {
		_, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		if now := n.condition(v1alpha1.ResourcesApplied); now.Reason != "Applied" {
			return errors.New(now.Message)
		}
		return err
	})
	n.carries(app)
}

// The app is deleted and created again under the same name, while the first one's resources
// are still there. They belong to another object, so they are not taken over.
func TestAReusedNameGetsItsOwnResources(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.register("active")
	n.sync(n.release("a-first"))
	loop := n.controller(interceptor.Funcs{})
	n.reconcile(loop)
	old := func() []*unstructured.Unstructured {
		return []*unstructured.Unstructured{n.deployment(), n.service(), n.budget()}
	}
	uids := map[string]types.UID{}
	for _, object := range old() {
		uids[object.GetKind()] = object.GetUID()
		// This holds the object back like a garbage collector that is slow.
		n.must(n.admin.Patch(n.ctx, object, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":["sanad.internal/test"]}}`))))
	}
	n.must(n.admin.Delete(n.ctx, n.live()))
	n.until("the old app to be gone", func() error {
		err := n.admin.Get(n.ctx, n.key(), &v1alpha1.Application{})
		if err == nil {
			return errors.New("it is still there")
		}
		return client.IgnoreNotFound(err)
	})

	again := n.other(n.app, 2)
	again.register("active")
	app := again.release("a-first")
	again.sync(app)
	again.reconcile(loop)
	again.expect(v1alpha1.ResourcesApplied, metav1.ConditionFalse, "NameTaken", "the Application "+n.app)
	for _, object := range old() {
		if object.GetUID() != uids[object.GetKind()] || object.GetLabels()[v1alpha1.LifecycleLabel] != n.life {
			t.Errorf("the old %s was taken over", object.GetKind())
		}
	}
	for _, object := range old() {
		n.must(client.IgnoreNotFound(n.admin.Patch(n.ctx, object, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))))
	}
	again.until("the names to be free", func() error {
		for _, object := range old() {
			if object != nil {
				return fmt.Errorf("there is still a %s", object.GetKind())
			}
		}
		return nil
	})
	again.reconcile(loop)
	again.carries(app)
}

// The quota has no room for another Service. The app says so, and goes on when there is.
func TestARefusalByTheClusterIsReported(t *testing.T) {
	t.Parallel()
	n := newTenant(t)
	n.setQuota("services", "0")
	n.register("active")
	app := n.release("a-first")
	n.sync(app)
	loop := n.controller(interceptor.Funcs{})
	result, err := loop.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
	if err != nil || result.RequeueAfter < 5*time.Second {
		t.Errorf("a refusal must not lead to a tight loop: %v, %v", result, err)
	}
	n.expect(v1alpha1.ResourcesApplied, metav1.ConditionFalse, "Refused", "Service", "exceeded quota")
	if release := n.live().Status.Release.ID; release != "" {
		t.Errorf("release %s counts as applied without its Service", release)
	}
	n.setQuota("services", "5")
	n.reconcile(loop)
	n.carries(app)
}
