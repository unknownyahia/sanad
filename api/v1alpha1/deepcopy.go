package v1alpha1

import (
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/runtime"
)

// Informers share their objects, so whoever wants to change one works on a copy. Only
// fields that hold a map, a slice or a pointer need a line here, and the test fills every
// field to find one that is missing.

// DeepCopy returns a copy that shares nothing with the original.
func (in *Application) DeepCopy() *Application {
	if in == nil {
		return nil
	}
	out := *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec.Config.NonSecret = maps.Clone(in.Spec.Config.NonSecret)
	out.Spec.Config.SecretRefs = slices.Clone(in.Spec.Config.SecretRefs)
	out.Status.Resources = slices.Clone(in.Status.Resources)
	out.Status.Conditions = slices.Clone(in.Status.Conditions)
	return &out
}

// DeepCopyObject makes an Application a Kubernetes object.
func (in *Application) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	return in.DeepCopy()
}

// DeepCopy returns a copy that shares nothing with the original.
func (in *ApplicationList) DeepCopy() *ApplicationList {
	if in == nil {
		return nil
	}
	out := *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = slices.Clone(in.Items)
	for i := range out.Items {
		out.Items[i] = *in.Items[i].DeepCopy()
	}
	return &out
}

// DeepCopyObject makes an ApplicationList a Kubernetes object.
func (in *ApplicationList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	return in.DeepCopy()
}
