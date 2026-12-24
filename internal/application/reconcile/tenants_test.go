package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// label marks or unmarks the namespace as one that the loops in this test look after. Each
// run has a label of its own, so a controller in the lab stays out of it.
func (n *tenant) label(key string, value any) {
	n.t.Helper()
	space := &unstructured.Unstructured{}
	space.SetAPIVersion("v1")
	space.SetKind("Namespace")
	space.SetName(n.name)
	n.must(n.admin.Patch(n.ctx, space, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"labels":{%q:%s}}}`, key, value))))
}

func (n *tenant) becomes(app string, there bool) {
	n.t.Helper()
	other := n.other(app, 0)
	n.until(fmt.Sprintf("the resources of %s to be there: %t", app, there), func() error {
		if (other.deployment() != nil && other.service() != nil && other.budget() != nil) != there {
			return errors.New("not yet")
		}
		return nil
	})
}

// A namespace gets the label while the controller runs, and its apps are looked after. Then
// one namespace loses the label, another one is deleted, and the rest goes on.
func TestTenantsComeAndGoWithoutARestart(t *testing.T) {
	t.Parallel()
	first, second, third := newTenant(t), newTenant(t), newTenant(t)
	label := "sanad.internal/test-" + run

	config, err := cluster()
	first.must(err)
	config = rest.CopyConfig(config)
	config.Impersonate = rest.ImpersonationConfig{UserName: account}
	mgr, err := ctrl.NewManager(config, ctrl.Options{Scheme: newScheme(t), Metrics: metrics.Options{BindAddress: "0"}})
	first.must(err)
	ctx, stop := context.WithCancel(t.Context())
	first.must(Setup(ctx, mgr, label))
	ended := make(chan error, 1)
	go func() { ended <- mgr.Start(ctx) }()
	defer func() {
		stop()
		if err := <-ended; err != nil {
			t.Errorf("the manager ended with %v", err)
		}
	}()

	start := func(n *tenant, name string, number int) {
		t.Helper()
		app := n.other(name, number)
		app.register("active")
		app.sync(app.release("a-first"))
	}
	start(first, "one", 1)
	first.label(label, `""`)
	first.becomes("one", true) // it was there before the label
	start(first, "two", 2)
	first.becomes("two", true)
	// The label of this namespace comes before the controller's rights in it.
	start(second, "one", 1)
	binding := &rbacv1.RoleBinding{}
	second.must(second.admin.Get(second.ctx, types.NamespacedName{Namespace: second.name, Name: "application-controller"}, binding))
	second.must(second.admin.Delete(second.ctx, binding))
	second.label(label, `""`)
	time.Sleep(500 * time.Millisecond)
	second.becomes("one", false)
	binding.ResourceVersion, binding.UID = "", ""
	second.must(second.admin.Create(second.ctx, binding))
	second.becomes("one", true)

	// A deleted resource comes back by itself, because its app is watched through it.
	old := first.other("one", 1).service()
	first.must(first.admin.Delete(first.ctx, old))
	first.until("another Service", func() error {
		if now := first.other("one", 1).service(); now == nil || now.GetUID() == old.GetUID() {
			return errors.New("not yet")
		}
		return nil
	})

	// Without the label nothing happens any more, and a deleted namespace does no harm.
	first.label(label, "null")
	second.must(second.admin.Delete(second.ctx, &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{Name: second.name}}))
	start(third, "one", 1)
	third.label(label, `""`)
	third.becomes("one", true)
	start(first, "three", 3)
	time.Sleep(2 * time.Second)
	if first.other("three", 3).deployment() != nil {
		t.Error("the controller still works in a namespace that has lost its label")
	}
	select {
	case err := <-ended:
		t.Fatalf("the manager has ended: %v", err)
	default:
	}
	// Every onboarding begins with missing rights, so they are nothing to alarm an operator with.
	logged.Range(func(line, _ any) bool {
		if text := line.(string); strings.Contains(text, "is forbidden: User") {
			t.Errorf("logged as an error: %s", text)
		}
		return true
	})
}
