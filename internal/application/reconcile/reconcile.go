// Package reconcile turns approved Applications into the resources that run them.
//
// Watches only say when to look. Every decision uses what the API server answers now, and
// every write names the object that the decision was made about. So it does no harm if an
// event is lost or repeated, if two controllers work at the same time, or if one of them
// stops between any two requests.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
	"sanad.internal/internal/application/status"
)

// Reconciler brings one app at a time in line with its spec.
type Reconciler struct {
	Kube   client.Client // has to read from the API server and not from a cache
	Events events.EventRecorder
	Serves func(namespace string) bool // nil for every namespace

	patience patience
}

// kinds are the resources that an app can have. All of them have the name of the app.
var kinds = []schema.GroupVersionKind{
	{Group: "apps", Version: "v1", Kind: "Deployment"},
	{Version: "v1", Kind: "Service"},
	{Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"},
	{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"},
}

type children map[string]*unstructured.Unstructured

// errStale means that something changed after it was read. Looking again solves it.
var errStale = errors.New("the object has changed since it was read")

// problem is something that a person has to know about an app. It goes into the status.
type problem struct {
	status.Problem
	again time.Duration // when to look again without an event
}

func (p *problem) Error() string { return p.Reason + ": " + p.Message }

func blocked(again time.Duration, reason, message string) error {
	return &problem{status.Problem{Reason: reason, Message: message}, again}
}

// Reconcile looks at one app and does what is missing.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Serves != nil && !r.Serves(req.Namespace) {
		return ctrl.Result{}, nil
	}
	// The resources are read before the app, and every write names the version that was read
	// here. If a newer release has been applied since then, that version is gone and the
	// write is refused. If one was applied before, the app that is read next is at least as
	// new. So nobody can put an old release over a newer one, not even a former leader that
	// was paused in the middle of this function.
	have, err := r.read(ctx, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, err
	}
	app := &v1alpha1.Application{}
	if err := r.Kube.Get(ctx, req.NamespacedName, app); apierrors.IsNotFound(err) {
		r.patience.forget(req.NamespacedName)
		return ctrl.Result{}, nil
	} else if err != nil {
		return ctrl.Result{}, fmt.Errorf("reading the app: %w", err)
	}
	if !app.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // garbage collection removes the resources together with their owner
	}
	next := app.DeepCopy()
	next.Status.ObservedGeneration = app.Generation
	found := &problem{again: wait.Jitter(safetyNet, 0.5)}
	if app.Spec.Lifecycle.State == v1alpha1.Decommissioned {
		found.again = 15 * time.Second // what stops may take long, and its last step may cause no event
		err = r.retire(ctx, next, have)
	} else {
		err = r.converge(ctx, next, have)
	}
	var trouble *status.Problem
	if errors.As(err, &found) {
		trouble, err = &found.Problem, nil
	}
	var work status.Workload
	if err == nil {
		work, err = r.workload(ctx, app, have["Deployment"])
	}
	if err == nil {
		status.Update(next, work, trouble, time.Now())
		err = r.report(ctx, app, next)
	}
	if errors.Is(err, errStale) {
		return ctrl.Result{RequeueAfter: wait.Jitter(100*time.Millisecond, 1)}, nil
	}
	if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: found.again}, nil
}

// safetyNet is how long an app may stay unwatched if an event gets lost.
const safetyNet = 5 * time.Minute

func (r *Reconciler) read(ctx context.Context, app types.NamespacedName) (children, error) {
	found := children{}
	for _, kind := range kinds {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(kind)
		if err := r.Kube.Get(ctx, app, object); err == nil {
			found[kind.Kind] = object
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("reading the %s: %w", kind.Kind, err)
		}
	}
	return found, nil
}

// workload reads what runs of the app. The Pods come last, so a rollout that the Deployment
// calls complete is judged by the Pods that were there after that.
func (r *Reconciler) workload(ctx context.Context, app *v1alpha1.Application, deployment *unstructured.Unstructured) (status.Workload, error) {
	var work status.Workload
	if deployment != nil && metav1.IsControlledBy(deployment, app) {
		work.Deployment = &appsv1.Deployment{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(deployment.Object, work.Deployment); err != nil {
			return work, fmt.Errorf("reading the Deployment: %w", err)
		}
	}
	mine := []client.ListOption{client.InNamespace(app.Namespace),
		client.MatchingLabels{v1alpha1.AppLabel: app.Name, v1alpha1.LifecycleLabel: app.Spec.Lifecycle.ID}}
	var sets appsv1.ReplicaSetList
	if err := r.Kube.List(ctx, &sets, mine...); err != nil {
		return work, fmt.Errorf("reading the ReplicaSets: %w", err)
	}
	var pods corev1.PodList
	if err := r.Kube.List(ctx, &pods, mine...); err != nil {
		return work, fmt.Errorf("reading the Pods: %w", err)
	}
	work.ReplicaSets, work.Pods = sets.Items, pods.Items
	return work, nil
}

func reference(object *unstructured.Unstructured) v1alpha1.ResourceRef {
	return v1alpha1.ResourceRef{Kind: object.GetKind(), Name: object.GetName(), UID: string(object.GetUID()), Generation: object.GetGeneration()}
}

// converge applies what the spec renders to. It notes in the status what was applied, and
// keeps the server's answers for the next steps.
func (r *Reconciler) converge(ctx context.Context, app *v1alpha1.Application, have children) error {
	fingerprint := render.Fingerprint(app.Spec)
	if app.Status.Release.ID != app.Spec.Release.ID || app.Status.Release.SpecFingerprint != fingerprint {
		// This is new work. What was applied before is kept up without asking again, so a
		// damaged register does not stop a running app.
		if err := r.admitted(ctx, app, "active"); err != nil {
			return err
		}
	}
	want := render.Children(app)
	for _, child := range want {
		object := have[child.GetKind()]
		if object == nil {
			continue
		}
		if !metav1.IsControlledBy(object, app) {
			return blocked(time.Minute, "NameTaken", fmt.Sprintf("The %s %s belongs to %s. It is left alone, and nothing of release %s is applied until the name is free.",
				object.GetKind(), object.GetName(), owner(object), app.Spec.Release.ID))
		}
		if object.GetDeletionTimestamp() != nil {
			return blocked(5*time.Second, "BeingDeleted", fmt.Sprintf("The %s %s is being deleted. It is applied again when it is gone.",
				object.GetKind(), object.GetName()))
		}
	}
	if err := r.handOver(ctx, app, have); err != nil {
		return err
	}
	var applied []v1alpha1.ResourceRef
	var changed []string
	for _, child := range want {
		now, err := r.apply(ctx, app, child, have[child.GetKind()], render.ManagedBy)
		if err != nil {
			return err
		}
		have[now.GetKind()] = now
		applied = append(applied, reference(now))
		for _, name := range strangers(now) {
			changed = append(changed, fmt.Sprintf("%s has added something to the %s", name, now.GetKind()))
		}
	}
	app.Status.Resources = applied
	app.Status.Release = v1alpha1.AppliedRelease{
		ID:                  app.Spec.Release.ID,
		SpecFingerprint:     fingerprint,
		RenderedFingerprint: render.ChildrenFingerprint(want),
	}
	if changed != nil {
		return &problem{status.Problem{Reason: "ChangedDirectly", Applied: true, Message: strings.Join(changed, ", and ") +
			" that no release asks for. The controller leaves it alone. Remove it, or request it as a release."}, safetyNet}
	}
	return nil
}

func owner(object client.Object) string {
	if ref := metav1.GetControllerOf(object); ref != nil {
		return fmt.Sprintf("the %s %s with the UID %s", ref.Kind, ref.Name, ref.UID)
	}
	return "nobody that the platform knows"
}

// apply sets the fields that a manager owns, and only on the object that was read.
func (r *Reconciler) apply(ctx context.Context, app *v1alpha1.Application, want, have *unstructured.Unstructured, manager string) (*unstructured.Unstructured, error) {
	now := want.DeepCopy()
	if have == nil {
		// No object has the version 1. With it, the server creates a missing object, and
		// refuses the request if somebody else has taken the name in the meantime.
		now.SetResourceVersion("1")
	} else {
		now.SetUID(have.GetUID())
		now.SetResourceVersion(have.GetResourceVersion())
	}
	send := func(options ...client.ApplyOption) error {
		return r.Kube.Apply(ctx, client.ApplyConfigurationFromUnstructured(now), append(options, client.FieldOwner(manager))...)
	}
	err := send()
	if found, direct := conflicts(err, app); found {
		// Somebody has changed fields that only an approved spec may set.
		key, what := client.ObjectKeyFromObject(app), fmt.Sprintf("The %s was changed directly: %s.", want.GetKind(), strings.Join(direct, "; "))
		if pause := r.patience.left(key, time.Now()); len(direct) > 0 && pause > 0 {
			return nil, blocked(pause, "Contested", what+" This has happened again and again, so the controller waits before it undoes it.")
		}
		// The object may have changed since it was read, for example because Kubernetes has written its status. Then
		// nothing is undone yet, and the next look tries it again at once.
		if err = send(client.ForceOwnership); err == nil && len(direct) > 0 {
			r.patience.undone(key, time.Now())
			r.Events.Eventf(app, nil, corev1.EventTypeWarning, "ChangeUndone", "Apply", "%s", status.Shorten(what))
		}
	}
	switch {
	case err == nil:
		return now, nil
	case apierrors.IsConflict(err):
		return nil, errStale
	case refused(err):
		return nil, blocked(15*time.Second, "Refused", fmt.Sprintf("The cluster refuses the %s: %s", want.GetKind(), err))
	}
	return nil, fmt.Errorf("applying the %s: %w", want.GetKind(), err)
}

// refused tells an answer that stays the same until something changes from a passing fault.
func refused(err error) bool {
	return (apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)) &&
		!apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause)
}

// report writes the status, if it has changed and nobody else has changed the app.
func (r *Reconciler) report(ctx context.Context, before, after *v1alpha1.Application) error {
	if equality.Semantic.DeepEqual(before.Status, after.Status) {
		return nil
	}
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	err := r.Kube.Status().Patch(ctx, after.DeepCopy(), patch, client.FieldOwner(render.ManagedBy))
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return errStale
	}
	if err != nil {
		return fmt.Errorf("writing the status: %w", err)
	}
	// These conditions tell the whole story. A release on its way is nothing to warn about.
	for _, name := range []string{v1alpha1.Ready, v1alpha1.Degraded, v1alpha1.Deleting} {
		was, now := meta.FindStatusCondition(before.Status.Conditions, name), meta.FindStatusCondition(after.Status.Conditions, name)
		if now == nil || was != nil && was.Status == now.Status && was.Reason == now.Reason {
			continue
		}
		kind := corev1.EventTypeNormal
		if name == v1alpha1.Degraded {
			if now.Status == metav1.ConditionTrue {
				kind = corev1.EventTypeWarning
			} else if was == nil {
				continue // it has never been otherwise
			}
		}
		r.Events.Eventf(after, nil, kind, now.Reason, name, "%s", now.Message)
	}
	return nil
}
