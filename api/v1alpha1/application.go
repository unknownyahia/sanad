// Package v1alpha1 holds the Application resource as Go types.
//
// The contract is application-crd.yaml, and a test compares every field with it. There are
// no defaults here: the spec that is reviewed in Git already has every value written out.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Group is the API group of the platform.
const Group = "sanad.internal"

// GroupVersion is what an Application has as its apiVersion.
var GroupVersion = schema.GroupVersion{Group: Group, Version: "v1alpha1"}

// AddToScheme makes the types known to a Kubernetes client.
func AddToScheme(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, &Application{}, &ApplicationList{})
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

// Every Pod carries the release that it runs, and is found by its app and lifecycle.
const (
	ReleaseAnnotation     = Group + "/release-id"
	FingerprintAnnotation = Group + "/spec-fingerprint"
	AppLabel              = Group + "/app"
	LifecycleLabel        = Group + "/lifecycle"
	TenantLabel           = Group + "/tenant" // on a tenant's namespace
)

// Application is one stateless HTTP service of a tenant.
type Application struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ApplicationSpec   `json:"spec"`
	Status ApplicationStatus `json:"status,omitzero"`
}

// ApplicationList is what the API server answers to a list request.
type ApplicationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Application `json:"items"`
}

// ApplicationSpec is one release in its normal form.
type ApplicationSpec struct {
	Lifecycle  Lifecycle  `json:"lifecycle"`
	Release    Release    `json:"release"`
	Image      string     `json:"image"`
	Port       int32      `json:"port"`
	Resources  Resources  `json:"resources"`
	Scaling    Scaling    `json:"scaling"`
	Health     Health     `json:"health"`
	Disruption Disruption `json:"disruption"`
	Config     Config     `json:"config"`
	Exposure   string     `json:"exposure"`
}

// The two states that an approved spec can ask for.
const (
	Active         = "Active"
	Decommissioned = "Decommissioned"
)

// Lifecycle is the life of an app from its create to its archive. A reused name gets a new one.
type Lifecycle struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

type Release struct {
	ID       string `json:"id"`
	Strategy string `json:"strategy"`
}

type Resources struct {
	Requests Amounts `json:"requests"`
	Limits   Amounts `json:"limits"`
}

// Amounts are texts such as "250m" and "128Mi". Kubernetes' own type would rewrite "1000m"
// as "1", and the fingerprint covers the text.
type Amounts struct {
	CPU    string `json:"cpu"`
	Memory string `json:"memory"`
}

const (
	Fixed = "fixed"
	Auto  = "auto"
)

// Scaling takes Replicas in fixed mode and the other three in auto mode. All of them are at
// least 1, so 0 means that the field is absent.
type Scaling struct {
	Mode                 string `json:"mode"`
	Replicas             int32  `json:"replicas,omitzero"`
	MinReplicas          int32  `json:"minReplicas,omitzero"`
	MaxReplicas          int32  `json:"maxReplicas,omitzero"`
	TargetCPUUtilization int32  `json:"targetCPUUtilization,omitzero"`
}

type Health struct {
	ReadinessPath string `json:"readinessPath"`
	LivenessPath  string `json:"livenessPath"`
	StartupPath   string `json:"startupPath"`
}

type Disruption struct {
	MinAvailable int32 `json:"minAvailable"`
}

type Config struct {
	NonSecret  map[string]string `json:"nonSecret"`
	SecretRefs []SecretRef       `json:"secretRefs"`
}

// SecretRef puts one key of a Secret of the tenant into an environment variable.
type SecretRef struct {
	Env    string `json:"env"`
	Secret string `json:"secret"`
	Key    string `json:"key"`
}

// ApplicationStatus is what the controller has seen and done. It is no second spec.
type ApplicationStatus struct {
	// ObservedGeneration is the last generation that the controller has dealt with, also
	// when it could not apply it. Release says what it has applied.
	ObservedGeneration int64              `json:"observedGeneration,omitzero"`
	Release            AppliedRelease     `json:"release,omitzero"`
	Rollout            Rollout            `json:"rollout,omitzero"`
	Resources          []ResourceRef      `json:"resources,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// AppliedRelease is the last release whose resources were all applied.
type AppliedRelease struct {
	ID                  string `json:"id,omitempty"`
	SpecFingerprint     string `json:"specFingerprint,omitempty"`
	RenderedFingerprint string `json:"renderedFingerprint,omitempty"`
}

// Rollout counts Pods as the Deployment does. Total includes those of earlier releases.
type Rollout struct {
	Desired   int32 `json:"desired"`
	Updated   int32 `json:"updated"`
	Available int32 `json:"available"`
	Total     int32 `json:"total"`
}

// ResourceRef is one resource that belongs to the app.
type ResourceRef struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Generation int64  `json:"generation,omitzero"`
}

// The conditions in the status. Each one says for which generation it holds.
const (
	PolicySatisfied  = "PolicySatisfied"
	ResourcesApplied = "ResourcesApplied"
	Progressing      = "Progressing"
	Ready            = "Ready"
	Degraded         = "Degraded"
	Deleting         = "Deleting"
)
