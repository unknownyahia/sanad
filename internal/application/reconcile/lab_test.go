package reconcile

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
)

// These tests run on the lab's real API server, because the loop relies on Server-Side
// Apply, admission, garbage collection and the rights of its account, and no imitation has
// all of them. `make check-controller` names the cluster in CONTEXT. Without it they are
// skipped.
//
// Each test has a tenant of its own. Its namespace lacks the label of a tenant, so a
// controller that runs in the lab leaves it alone.

const account = "system:serviceaccount:platform-system:application-controller"

var (
	run     = strings.ToLower(rand.Text()[:8])
	spaces  atomic.Int32
	cluster = sync.OnceValues(func() (*rest.Config, error) {
		name := os.Getenv("CONTEXT")
		if !strings.HasPrefix(name, "kind-") {
			return nil, fmt.Errorf("context %q is not a disposable kind cluster", name)
		}
		config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: name}).ClientConfig()
		if err == nil {
			config.QPS = -1 // the tests share one computer with the server, and nobody else
		}
		return config, err
	})
)

// tenant is one tenant's namespace with everything in it that tenant.yaml creates, seen
// through one of its apps.
type tenant struct {
	t      testing.TB
	ctx    context.Context
	name   string
	admin  client.WithWatch
	app    string // the name of the app
	life   string // its lifecycle ID
	events *events.FakeRecorder
}

// other returns the same tenant with another of its apps.
func (n *tenant) other(app string, number int) *tenant {
	same := *n
	same.app, same.life = app, id("lc", number)
	same.events = events.NewFakeRecorder(1000)
	return &same
}

// TestMain removes at the end what all tests of this run share: the decisions about its
// images, and the policy that keeps its Pods off the nodes.
func TestMain(m *testing.M) {
	ctrl.SetLogger(funcr.New(func(_, line string) {
		if strings.Contains(line, `"error"=`) { // a message without this key is no error
			logged.Store(line, true)
		}
	}, funcr.Options{}))
	code := m.Run()
	if os.Getenv("CONTEXT") != "" {
		if err := cleanUp(); err != nil {
			fmt.Println("cleaning up:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// logged holds every error that anything in this process has logged.
var logged sync.Map

func cleanUp() error {
	config, err := cluster()
	if err != nil {
		return err
	}
	kube, err := client.New(config, client.Options{})
	if err != nil {
		return err
	}
	for _, object := range noNodes() {
		if err := client.IgnoreNotFound(kube.Delete(context.Background(), object)); err != nil {
			return err
		}
	}
	data := map[string]any{}
	for _, letter := range []string{"a", "b"} {
		data[digest(image(letter))] = nil
	}
	patch, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return err
	}
	return kube.Patch(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "platform-system", Name: "image-decisions"}},
		client.RawPatch(types.MergePatchType, patch))
}

// noNodes is a policy for every namespace that carries the label of this run. The cluster has
// no scheduler with that name, so the Pods there never start, and a test can decide when
// each of them becomes Ready.
func noNodes() []*unstructured.Unstructured {
	name := "no-nodes-" + run
	meta := map[string]any{"name": name}
	return []*unstructured.Unstructured{
		{Object: map[string]any{"apiVersion": "admissionregistration.k8s.io/v1", "kind": "MutatingAdmissionPolicy", "metadata": meta,
			"spec": map[string]any{"failurePolicy": "Fail", "reinvocationPolicy": "Never",
				"matchConstraints": map[string]any{
					"namespaceSelector": map[string]any{"matchLabels": map[string]any{"sanad.internal/no-nodes": run}},
					"resourceRules":     []any{map[string]any{"apiGroups": []any{""}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE"}, "resources": []any{"pods"}}}},
				"mutations": []any{map[string]any{"patchType": "ApplyConfiguration",
					"applyConfiguration": map[string]any{"expression": `Object{spec: Object.spec{schedulerName: "nobody"}}`}}}}}},
		{Object: map[string]any{"apiVersion": "admissionregistration.k8s.io/v1", "kind": "MutatingAdmissionPolicyBinding", "metadata": meta,
			"spec": map[string]any{"policyName": name}}},
	}
}

func digest(image string) string { return image[strings.LastIndex(image, ":")+1:] }

func newScheme(t testing.TB) *runtime.Scheme {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

// as connects to the lab with the rights of one account. The empty name is the cluster's administrator.
func as(t testing.TB, user string) client.WithWatch {
	t.Helper()
	config, err := cluster()
	if err != nil {
		t.Fatal(err)
	}
	config = rest.CopyConfig(config)
	config.Impersonate = rest.ImpersonationConfig{UserName: user}
	kube, err := client.NewWithWatch(config, client.Options{Scheme: newScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

// newTenant creates a namespace that is deleted after the test. No Pod starts in it unless
// the test raises the quota.
func newTenant(t testing.TB) *tenant {
	t.Helper()
	if os.Getenv("CONTEXT") == "" {
		t.Skip("needs the lab: make check-controller")
	}
	n := &tenant{t: t, ctx: context.Background(), name: fmt.Sprintf("controller-%s-%d", run, spaces.Add(1)), admin: as(t, ""),
		app: "payments-demo", life: id("lc", 1), events: events.NewFakeRecorder(1000)}
	text, err := os.ReadFile("../../../deploy/base/tenant.yaml")
	n.must(err)
	t.Cleanup(func() {
		n.must(client.IgnoreNotFound(n.admin.Delete(n.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n.name}})))
	})
	for _, doc := range strings.Split(strings.ReplaceAll(string(text), "TENANT", n.name), "\n---\n") {
		object := &unstructured.Unstructured{}
		n.must(yaml.Unmarshal([]byte(doc), &object.Object))
		switch {
		case strings.HasPrefix(object.GetAPIVersion(), "argoproj.io/"):
			continue // the lab's Argo CD would start to sync it
		case object.GetKind() == "Namespace":
			unstructured.RemoveNestedField(object.Object, "metadata", "labels", v1alpha1.TenantLabel)
		case object.GetKind() == "ResourceQuota":
			n.must(unstructured.SetNestedField(object.Object, "0", "spec", "hard", "pods"))
		}
		n.must(n.admin.Create(n.ctx, object))
	}
	// The quota refuses everything until the cluster has counted for the first time.
	n.until("the quota", func() error {
		quota := &corev1.ResourceQuota{}
		if err := n.admin.Get(n.ctx, types.NamespacedName{Namespace: n.name, Name: "tenant-quota"}, quota); err != nil {
			return err
		}
		if len(quota.Status.Hard) == 0 {
			return fmt.Errorf("not counted yet")
		}
		return nil
	})
	return n
}

var policy sync.Once

// withPods lets the app have Pods. They stay off the nodes, and markReady stands in for the kubelet.
func (n *tenant) withPods() *tenant {
	n.t.Helper()
	policy.Do(func() {
		for _, object := range noNodes() {
			n.must(n.admin.Create(n.ctx, object))
		}
	})
	n.label("sanad.internal/no-nodes", `"`+run+`"`)
	n.patchData("platform-system", "image-decisions", map[string]any{digest(image("a")): "approved"})
	n.setQuota("pods", "30")
	n.until("the policy that keeps Pods off the nodes", func() error {
		trial := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: "trial"}, Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{Name: "app", Image: image("a"), Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"cpu": resource.MustParse("1m"), "memory": resource.MustParse("1Mi")}},
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}}}}}
		if err := n.admin.Create(n.ctx, trial, client.DryRunAll); err != nil {
			return err
		}
		if trial.Spec.SchedulerName != "nobody" {
			return fmt.Errorf("the scheduler would be %s", trial.Spec.SchedulerName)
		}
		return nil
	})
	return n
}

// setQuota changes one limit of the tenant, and waits until the cluster enforces it.
func (n *tenant) setQuota(resource, amount string) {
	n.t.Helper()
	n.must(n.admin.Patch(n.ctx, &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: n.name, Name: "tenant-quota"}},
		client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"hard":{%q:%q}}}`, resource, amount))))
	n.until("the quota", func() error {
		now := &corev1.ResourceQuota{}
		n.must(n.admin.Get(n.ctx, types.NamespacedName{Namespace: n.name, Name: "tenant-quota"}, now))
		if have := now.Status.Hard[corev1.ResourceName(resource)]; have.String() != amount {
			return fmt.Errorf("it is still %s", have.String())
		}
		return nil
	})
}

// pods returns the app's Pods that are not about to go.
func (n *tenant) pods() []corev1.Pod {
	n.t.Helper()
	list := &corev1.PodList{}
	n.must(n.admin.List(n.ctx, list, client.InNamespace(n.name), client.MatchingLabels{v1alpha1.AppLabel: n.app}))
	return slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return p.DeletionTimestamp != nil })
}

func isReady(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// markReady does what the kubelet does when the app in the Pod answers its first health check.
func (n *tenant) markReady(pod corev1.Pod) {
	n.t.Helper()
	next := pod.DeepCopy()
	next.Status.Phase = corev1.PodRunning
	for _, name := range []corev1.PodConditionType{corev1.PodReady, corev1.ContainersReady} {
		next.Status.Conditions = append(next.Status.Conditions, corev1.PodCondition{Type: name, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()})
	}
	n.must(client.IgnoreNotFound(n.admin.Status().Patch(n.ctx, next, client.MergeFrom(&pod))))
}

func (n *tenant) must(err error) {
	n.t.Helper()
	if err != nil {
		n.t.Fatal(err)
	}
}

// until repeats a check. The limit is long, because it only matters if the check never comes true.
func (n *tenant) until(what string, check func() error) {
	n.t.Helper()
	var err error
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if err = check(); err == nil {
			return
		}
	}
	n.t.Fatalf("timed out waiting for %s: %v", what, err)
}

// image returns the reference of an image that nobody has built. The digest is new in every
// run, so no other test shares the decision about it.
func image(letter string) string {
	sum := sha256.Sum256([]byte("controller test " + run + letter))
	return "localhost:5001/approved/demo@sha256:" + hex.EncodeToString(sum[:])
}

func (n *tenant) patchData(namespace, name string, data map[string]any) {
	n.t.Helper()
	patch, err := json.Marshal(map[string]any{"data": data})
	n.must(err)
	n.must(n.admin.Patch(n.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}},
		client.RawPatch(types.MergePatchType, patch)))
}

// register does what the merge service does after it has written a decision about the app's
// lifecycle to the ledger: active, retired or archived.
func (n *tenant) register(decision string) {
	n.t.Helper()
	n.patchData(n.name, "app-lifecycles", map[string]any{n.life: n.app + ":" + decision})
}

func id(prefix string, number int) string {
	return fmt.Sprintf("%s-00000000-0000-4000-8000-%012d", prefix, number)
}

// release reads a fixture for this app. The image becomes one that this run has approved.
func (n *tenant) release(fixture string) *v1alpha1.Application {
	n.t.Helper()
	text, err := os.ReadFile(filepath.Join("../../../contracts/fixtures", fixture+".yaml"))
	n.must(err)
	app := &v1alpha1.Application{}
	n.must(yaml.UnmarshalStrict(text, app))
	app.Namespace, app.Name = n.name, n.app
	app.Spec.Lifecycle.ID = n.life
	app.Spec.Image = image("a")
	return app
}

// sync does what Argo CD does: it applies the approved spec as the tenant's own account.
func (n *tenant) sync(app *v1alpha1.Application) {
	n.t.Helper()
	text, err := json.Marshal(map[string]any{"apiVersion": v1alpha1.GroupVersion.String(), "kind": "Application",
		"metadata": map[string]any{"name": app.Name, "namespace": app.Namespace}, "spec": app.Spec})
	n.must(err)
	n.patchData("platform-system", "image-decisions", map[string]any{digest(app.Spec.Image): "approved"})
	kube := as(n.t, "system:serviceaccount:"+n.name+":tenant-sync")
	n.until("admission to accept the spec", func() error {
		object := &unstructured.Unstructured{}
		n.must(json.Unmarshal(text, &object.Object))
		return kube.Apply(n.ctx, client.ApplyConfigurationFromUnstructured(object), client.FieldOwner("argocd-controller"), client.ForceOwnership)
	})
}

// controller returns a loop that has the rights of the real one. The functions can get in
// the way of its requests.
func (n *tenant) controller(funcs interceptor.Funcs) *Reconciler {
	return &Reconciler{Kube: interceptor.NewClient(as(n.t, account), funcs), Events: n.events}
}

func (n *tenant) key() types.NamespacedName {
	return types.NamespacedName{Namespace: n.name, Name: n.app}
}

// told returns the events since the last call, one in each line.
func (n *tenant) told() string {
	var all []string
	for {
		select {
		case event := <-n.events.Events:
			all = append(all, event)
		default:
			return strings.Join(all, "\n")
		}
	}
}

// reconcile runs the loop until it has nothing more to do at once.
func (n *tenant) reconcile(r *Reconciler) {
	n.t.Helper()
	n.until("the loop", func() error {
		result, err := r.Reconcile(n.ctx, ctrl.Request{NamespacedName: n.key()})
		if err == nil && result.RequeueAfter > 0 && result.RequeueAfter < time.Second {
			err = fmt.Errorf("it wants to look again in %s", result.RequeueAfter)
		}
		return err
	})
}

func (n *tenant) live() *v1alpha1.Application {
	n.t.Helper()
	app := &v1alpha1.Application{}
	n.must(n.admin.Get(n.ctx, n.key(), app))
	return app
}

// child returns one of the app's resources, or nil.
func (n *tenant) child(apiVersion, kind string) *unstructured.Unstructured {
	n.t.Helper()
	object := &unstructured.Unstructured{}
	object.SetAPIVersion(apiVersion)
	object.SetKind(kind)
	if err := n.admin.Get(n.ctx, n.key(), object); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		n.t.Fatal(err)
	}
	return object
}

func (n *tenant) deployment() *unstructured.Unstructured { return n.child("apps/v1", "Deployment") }
func (n *tenant) service() *unstructured.Unstructured    { return n.child("v1", "Service") }
func (n *tenant) budget() *unstructured.Unstructured {
	return n.child("policy/v1", "PodDisruptionBudget")
}

// versions maps the app and each of its resources to the version that the server counts up
// with every change. It first waits for Kubernetes' own controllers to have the last word:
// the quota refuses every Pod, and the status of the Deployment says so in the end.
func (n *tenant) versions() map[string]string {
	n.t.Helper()
	all := map[string]string{}
	n.until("the resources to come to rest", func() error {
		all["Application"] = n.live().ResourceVersion
		for _, object := range []*unstructured.Unstructured{n.deployment(), n.service(), n.budget()} {
			if object == nil {
				continue
			}
			status, _, _ := unstructured.NestedMap(object.Object, "status")
			if kind := object.GetKind(); kind != "Service" && status["observedGeneration"] != object.GetGeneration() ||
				kind == "Deployment" && !strings.Contains(fmt.Sprint(status["conditions"]), "ReplicaFailure") {
				return fmt.Errorf("the status of the %s is %v", kind, status)
			}
			all[object.GetKind()] = object.GetResourceVersion() + " " + string(object.GetUID())
		}
		return nil
	})
	return all
}

// written describes what the controller has written to each resource, and when. Kubernetes'
// own controllers go on changing the status for a while, and that does not show here.
func (n *tenant) written() string {
	n.t.Helper()
	var all []string
	for _, object := range []*unstructured.Unstructured{n.deployment(), n.service(), n.budget(), n.child("autoscaling/v2", "HorizontalPodAutoscaler")} {
		if object == nil {
			continue
		}
		line := fmt.Sprintf("%s %s generation %d", object.GetKind(), object.GetUID(), object.GetGeneration())
		for _, entry := range object.GetManagedFields() {
			if entry.Manager == render.ManagedBy {
				line += fmt.Sprintf(", %s at %s: %s", entry.Operation, entry.Time.Format(time.TimeOnly), entry.FieldsV1.Raw)
			}
		}
		all = append(all, line)
	}
	return strings.Join(all, "\n")
}

func (n *tenant) condition(name string) metav1.Condition {
	n.t.Helper()
	condition := meta.FindStatusCondition(n.live().Status.Conditions, name)
	if condition == nil {
		return metav1.Condition{Type: name, Status: "absent"}
	}
	return *condition
}

func (n *tenant) expect(name string, status metav1.ConditionStatus, reason string, words ...string) {
	n.t.Helper()
	got := n.condition(name)
	if got.Status != status || got.Reason != reason {
		n.t.Errorf("%s is %s with the reason %s (%s), want %s with %s", name, got.Status, got.Reason, got.Message, status, reason)
	}
	for _, word := range words {
		if !strings.Contains(got.Message, word) {
			n.t.Errorf("the message of %s does not mention %q: %s", name, word, got.Message)
		}
	}
}

// carries checks that every resource is there, belongs to the app and is what it renders to.
func (n *tenant) carries(app *v1alpha1.Application) {
	n.t.Helper()
	live := n.live()
	for _, want := range render.Children(live) {
		have := n.child(want.GetAPIVersion(), want.GetKind())
		if have == nil {
			n.t.Errorf("there is no %s", want.GetKind())
			continue
		}
		if owner := metav1.GetControllerOf(have); owner == nil || owner.UID != live.UID {
			n.t.Errorf("the %s belongs to %v", want.GetKind(), owner)
		}
		// Applying it once more as a trial must change nothing.
		trial := want.DeepCopy()
		n.must(as(n.t, account).Apply(n.ctx, client.ApplyConfigurationFromUnstructured(trial), client.FieldOwner(render.ManagedBy), client.DryRunAll))
		if fmt.Sprint(trial.Object["spec"]) != fmt.Sprint(have.Object["spec"]) {
			n.t.Errorf("the %s differs from the rendered one:\n%v\n%v", want.GetKind(), have.Object["spec"], trial.Object["spec"])
		}
	}
	if live.Status.Release.ID != app.Spec.Release.ID || live.Status.ObservedGeneration != live.Generation {
		n.t.Errorf("the status is for release %s and generation %d, want %s and %d", live.Status.Release.ID,
			live.Status.ObservedGeneration, app.Spec.Release.ID, live.Generation)
	}
}
