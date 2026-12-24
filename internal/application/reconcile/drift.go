package reconcile

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
)

// conflicts tells whether other managers have set fields to something else. It lists those
// that somebody has changed directly, with the manager, in the server's own words.
//
// The number of replicas is not among them while an app goes back to fixed scaling, because
// the autoscaler has set it. The manager for the handover never changes a number.
func conflicts(err error, app *v1alpha1.Application) (found bool, direct []string) {
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil {
		return false, nil
	}
	for _, cause := range status.Status().Details.Causes {
		if cause.Type != metav1.CauseTypeFieldManagerConflict {
			continue
		}
		found = true
		if cause.Field != ".spec.replicas" || !hadScaler(app) && !strings.Contains(cause.Message, `"`+handoff+`"`) {
			direct = append(direct, cause.Message+": "+cause.Field)
		}
	}
	return found, direct
}

// strangers names everybody else who has written a part of the spec that no release asks
// for, such as another container. The controller does not own these fields and leaves them
// alone, but the app is then no longer exactly what was approved.
//
// Kubernetes' own controllers write to the status and to the scale, which are subresources.
func strangers(object *unstructured.Unstructured) []string {
	var names []string
	for _, entry := range object.GetManagedFields() {
		if entry.Manager != render.ManagedBy && entry.Manager != handoff && entry.Subresource == "" && fields(entry)["f:spec"] != nil && !slices.Contains(names, entry.Manager) {
			names = append(names, entry.Manager)
		}
	}
	return names
}

// owns tells whether a manager has set a field of the spec itself.
func owns(object *unstructured.Unstructured, manager, field string) bool {
	for _, entry := range object.GetManagedFields() {
		if spec, ok := fields(entry)["f:spec"].(map[string]any); ok && entry.Manager == manager && spec[field] != nil {
			return true
		}
	}
	return false
}

func fields(entry metav1.ManagedFieldsEntry) map[string]any {
	all := map[string]any{}
	if entry.FieldsV1 != nil {
		_ = json.Unmarshal(entry.FieldsV1.Raw, &all) // the server writes it, and an empty answer is the safe one
	}
	return all
}

// patience keeps the controller out of an endless fight. A person changes a field once. If
// a field comes back at once, another program insists on it, and undoing that at full speed
// would replace Pods all the time. So each undo waits twice as long as the one before.
type patience struct {
	mu   sync.Mutex
	apps map[types.NamespacedName]turn
}

type turn struct {
	next  time.Time // not before
	pause time.Duration
}

const (
	firstPause = time.Second
	longPause  = 5 * time.Minute
	quietTime  = 10 * time.Minute // without another conflict, after which everything is forgotten
)

// left returns 0 if the app's fields may be taken back now, and the time to wait otherwise.
func (p *patience) left(app types.NamespacedName, now time.Time) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(0, p.apps[app].next.Sub(now))
}

// undone notes that the app's fields were taken back now.
func (p *patience) undone(app types.NamespacedName, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	last, pause := p.apps[app], firstPause
	if now.Sub(last.next) < quietTime {
		pause = min(2*last.pause, longPause)
	}
	if p.apps == nil {
		p.apps = map[types.NamespacedName]turn{}
	}
	p.apps[app] = turn{next: now.Add(pause), pause: pause}
}

func (p *patience) forget(app types.NamespacedName) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.apps, app)
}
