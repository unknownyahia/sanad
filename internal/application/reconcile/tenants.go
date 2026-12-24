package reconcile

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
)

// Setup adds the loop to a manager. It looks after the apps in every namespace that has the
// label, from the moment it gets it until it loses it or is deleted. ctx ends with the process.
func Setup(ctx context.Context, mgr ctrl.Manager, label string) error {
	kube, err := client.New(mgr.GetConfig(), client.Options{
		HTTPClient: mgr.GetHTTPClient(), Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		return err
	}
	all := &tenants{ctx: ctx, mgr: mgr, kube: kube, label: label, stop: map[string]context.CancelFunc{}}
	all.loop, err = controller.New("application", mgr, controller.Options{
		Reconciler:              &Reconciler{Kube: kube, Events: mgr.GetEventRecorder(render.ManagedBy), Serves: all.serves},
		MaxConcurrentReconciles: 4,
		ReconciliationTimeout:   30 * time.Second,
		RateLimiter:             jitter{workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](100*time.Millisecond, 30*time.Second)},
	})
	if err != nil {
		return err
	}
	// Every replica watches the tenants, and only the leader runs the loop. So a new leader
	// starts with full caches.
	return ctrl.NewControllerManagedBy(mgr).Named("tenant").For(&corev1.Namespace{}, builder.OnlyMetadata).
		WithOptions(controller.Options{NeedLeaderElection: new(false)}).Complete(all)
}

// jitter keeps apps that failed together from trying again together.
type jitter struct {
	workqueue.TypedRateLimiter[ctrl.Request]
}

func (j jitter) When(app ctrl.Request) time.Duration {
	return wait.Jitter(j.TypedRateLimiter.When(app), 0.5)
}

// tenants keeps the watches in the tenants' namespaces.
//
// The controller has rights in those namespaces only, so it cannot watch the whole cluster
// at once. Each tenant has a cache of its own. It holds nothing but names, labels and
// versions, because an event only says when to look.
type tenants struct {
	ctx   context.Context // a tenant's watches outlive the call that starts them
	mgr   ctrl.Manager
	kube  client.Client
	label string
	loop  controller.Controller

	mu   sync.Mutex
	stop map[string]context.CancelFunc
}

// serves tells whether the controller still looks after a namespace. A request can wait in
// the queue while the namespace disappears, and with it the right to read it.
func (t *tenants) serves(namespace string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stop[namespace] != nil
}

// Reconcile starts and stops the watches in one namespace.
func (t *tenants) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	space := &metav1.PartialObjectMetadata{}
	space.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	if err := t.mgr.GetCache().Get(ctx, req.NamespacedName, space); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	_, wanted := space.Labels[t.label] // a missing namespace has no labels
	t.mu.Lock()
	defer t.mu.Unlock()
	stop, watched := t.stop[req.Name]
	log := ctrl.LoggerFrom(ctx)
	switch {
	case wanted && !watched:
		// A new namespace gets its Role a moment after its label. An old one without a Role
		// is a mistake that may last, so the pauses become longer.
		apps := &metav1.PartialObjectMetadataList{}
		apps.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("ApplicationList"))
		if err := t.kube.List(ctx, apps, client.InNamespace(req.Name), client.Limit(1)); apierrors.IsForbidden(err) {
			pause := min(max(time.Since(space.CreationTimestamp.Time)/2, time.Second), time.Minute)
			log.Info("no right to look after the apps of a tenant yet", "nextTry", pause.String())
			return ctrl.Result{RequeueAfter: pause}, nil
		} else if err != nil {
			return ctrl.Result{}, err
		}
		stop, err := t.watch(req.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		t.stop[req.Name] = stop
		log.Info("looking after the apps of a tenant")
	case !wanted && watched:
		stop()
		delete(t.stop, req.Name)
		log.Info("no longer looking after the apps of a tenant")
	}
	return ctrl.Result{}, nil
}

func (t *tenants) watch(namespace string) (context.CancelFunc, error) {
	ctx, stop := context.WithCancel(t.ctx)
	store, err := cache.New(t.mgr.GetConfig(), cache.Options{
		HTTPClient: t.mgr.GetHTTPClient(), Scheme: t.mgr.GetScheme(), Mapper: t.mgr.GetRESTMapper(),
		DefaultNamespaces: map[string]cache.Config{namespace: {}},
		DefaultTransform:  cache.TransformStripManagedFields(),
	})
	if err != nil {
		stop()
		return nil, err
	}
	byName := func(object metav1.Object) string { return object.GetName() } // the app and its resources share a name
	byLabel := func(object metav1.Object) string { return object.GetLabels()[v1alpha1.AppLabel] }
	watched := map[schema.GroupVersionKind]func(metav1.Object) string{
		v1alpha1.GroupVersion.WithKind("Application"):      byName,
		{Group: "apps", Version: "v1", Kind: "ReplicaSet"}: byLabel,
		{Version: "v1", Kind: "Pod"}:                       byLabel,
	}
	for _, kind := range kinds {
		watched[kind] = byName
	}
	for kind, app := range watched {
		object := &metav1.PartialObjectMetadata{}
		object.SetGroupVersionKind(kind)
		informer, err := store.GetInformer(ctx, object, cache.BlockUntilSynced(false))
		if err != nil {
			stop()
			return nil, fmt.Errorf("watching the kind %s: %w", kind.Kind, err)
		}
		// The loop calls this as soon as this replica leads. A tenant that is gone by then
		// must not keep it from starting.
		err = t.loop.Watch(source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[ctrl.Request]) error {
			if ctx.Err() != nil {
				return nil
			}
			_, err := informer.AddEventHandler(look(queue, app))
			return err
		}))
		if err != nil {
			stop()
			return nil, err
		}
	}
	go func() { _ = store.Start(ctx) }() // it only ever ends with ctx
	return stop, nil
}

// look puts the app behind any event into the queue.
func look(queue workqueue.TypedRateLimitingInterface[ctrl.Request], app func(metav1.Object) string) toolscache.ResourceEventHandler {
	add := func(event any) {
		if missed, ok := event.(toolscache.DeletedFinalStateUnknown); ok {
			event = missed.Obj
		}
		if object, ok := event.(metav1.Object); ok && app(object) != "" {
			queue.Add(ctrl.Request{NamespacedName: types.NamespacedName{Namespace: object.GetNamespace(), Name: app(object)}})
		}
	}
	return toolscache.ResourceEventHandlerFuncs{AddFunc: add, UpdateFunc: func(_, now any) { add(now) }, DeleteFunc: add}
}
