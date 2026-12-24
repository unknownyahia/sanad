package observer

import (
	"context"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/status"
	"sanad.internal/internal/cluster"
	"sanad.internal/internal/journal"
)

// scene is one look at everything that a tenant has in the cluster.
type scene struct {
	At   time.Time // before the first read, so nothing in it is older
	Argo status.Argo

	Apps        []v1alpha1.Application
	Deployments []appsv1.Deployment
	ReplicaSets []appsv1.ReplicaSet
	Services    []corev1.Service
	Slices      []discoveryv1.EndpointSlice
	Pods        []corev1.Pod
	Autoscalers []autoscalingv2.HorizontalPodAutoscaler
	Images      map[string]string // the decision about each digest
}

// The list that admission reads before it lets a Pod in.
var imageList = cluster.List{Namespace: "platform-system", Name: "image-decisions"}

// read looks at a tenant. The order matters. What Argo CD says comes first, because nothing
// that it reports as applied can be missing afterwards. The Deployments come before their
// ReplicaSets and Pods, so whoever sees no Deployment and then no Pod knows that none follows.
func (s *Service) read(ctx context.Context, t journal.Tenant) (*scene, error) {
	seen := &scene{At: time.Now()}
	var apps v1alpha1.ApplicationList
	var deployments appsv1.DeploymentList
	var sets appsv1.ReplicaSetList
	var services corev1.ServiceList
	var slices discoveryv1.EndpointSliceList
	var pods corev1.PodList
	var autoscalers autoscalingv2.HorizontalPodAutoscalerList
	within := "/namespaces/" + t.Namespace
	for _, part := range []struct {
		path string
		into any
	}{
		{"/apis/argoproj.io/v1alpha1/namespaces/argocd/applications/tenant-" + t.Name, &seen.Argo},
		{"/apis/" + v1alpha1.GroupVersion.String() + within + "/applications", &apps},
		{"/apis/apps/v1" + within + "/deployments", &deployments},
		{"/apis/apps/v1" + within + "/replicasets", &sets},
		{"/api/v1" + within + "/services", &services},
		{"/apis/discovery.k8s.io/v1" + within + "/endpointslices", &slices},
		{"/api/v1" + within + "/pods", &pods},
		{"/apis/autoscaling/v2" + within + "/horizontalpodautoscalers", &autoscalers},
	} {
		if err := s.Cluster.Get(ctx, part.path, part.into); err != nil {
			return nil, err
		}
	}
	var err error
	seen.Images, _, err = s.Cluster.Entries(ctx, imageList)
	seen.Apps, seen.Deployments, seen.ReplicaSets = apps.Items, deployments.Items, sets.Items
	seen.Services, seen.Slices, seen.Pods, seen.Autoscalers = services.Items, slices.Items, pods.Items, autoscalers.Items
	return seen, err
}

// app returns the live Application with this name, or nil.
func (s *scene) app(name string) *v1alpha1.Application {
	for i := range s.Apps {
		if s.Apps[i].Name == name {
			return &s.Apps[i]
		}
	}
	return nil
}

// belongs reports whether an object is part of an app. A name can be used again, so the
// lifecycle has to be the same too.
func belongs(object metav1.Object, app, lifecycle string) bool {
	labels := object.GetLabels()
	return labels[v1alpha1.AppLabel] == app && labels[v1alpha1.LifecycleLabel] == lifecycle
}

// workload returns what runs of an app.
func (s *scene) workload(app, lifecycle string) (work status.Workload) {
	for i := range s.Deployments {
		if d := &s.Deployments[i]; d.Name == app && belongs(d, app, lifecycle) {
			work.Deployment = d
		}
	}
	for _, set := range s.ReplicaSets {
		if belongs(&set, app, lifecycle) {
			work.ReplicaSets = append(work.ReplicaSets, set)
		}
	}
	for _, pod := range s.Pods {
		if belongs(&pod, app, lifecycle) {
			work.Pods = append(work.Pods, pod)
		}
	}
	return work
}

// unmeasured reports whether the autoscaler of an app has had no load figures for a while. The
// number of Pods then stays as it is, whatever the load does. New Pods have none for their first
// half minute either, and that is no reason to worry.
func (s *scene) unmeasured(app, lifecycle string) bool {
	for i := range s.Autoscalers {
		if h := &s.Autoscalers[i]; h.Name == app && belongs(h, app, lifecycle) {
			for _, c := range h.Status.Conditions {
				if c.Type == autoscalingv2.ScalingActive && c.Status == corev1.ConditionFalse && strings.HasPrefix(c.Reason, "FailedGet") {
					return s.At.Sub(c.LastTransitionTime.Time) > time.Minute
				}
			}
		}
	}
	return false
}

// left lists what a removed app still has in the cluster.
func (s *scene) left(app, lifecycle string) (names []string) {
	work := s.workload(app, lifecycle)
	if work.Deployment != nil {
		names = append(names, "Deployment "+app)
	}
	for _, set := range work.ReplicaSets {
		names = append(names, "ReplicaSet "+set.Name)
	}
	for _, pod := range work.Pods {
		names = append(names, "Pod "+pod.Name)
	}
	for _, service := range s.Services {
		if belongs(&service, app, lifecycle) {
			names = append(names, "Service "+service.Name)
		}
	}
	for _, slice := range s.Slices { // Kubernetes copies the labels of the Service
		if belongs(&slice, app, lifecycle) {
			names = append(names, "EndpointSlice "+slice.Name)
		}
	}
	return names
}

// serving returns the release that most of the Pods with traffic belong to. In the middle of
// a rollout, that is the release before until the new one has more Pods.
func serving(work status.Workload, wanted string) (release string) {
	count := map[string]int{}
	for i := range work.Pods {
		if status.Serves(&work.Pods[i]) {
			count[work.Pods[i].Annotations[v1alpha1.ReleaseAnnotation]]++
		}
	}
	for name, n := range count {
		if release == "" || n > count[release] || n == count[release] && (release == wanted || name != wanted && name < release) {
			release = name
		}
	}
	return release
}

// digestOf returns the hex digits of the digest in an image reference.
func digestOf(image string) string {
	_, digest, _ := strings.Cut(image, "@sha256:")
	return digest
}
