// Package policy says whether an app in its normal form may run. The API asks before it
// accepts a request, and the merge service asks again at the moment of the merge, because
// the rules can have changed in between.
//
// The cluster enforces the same rules, in application-crd.yaml, admission.yaml and
// tenant.yaml. Asking earlier gives a developer an answer at once, instead of a merged
// release that can never sync.
package policy

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sanad.internal/api/v1alpha1"
)

// Violation is one thing that is wrong, and where.
type Violation struct {
	Field   string // in the spec, for example resources.limits.cpu
	Message string
}

// One Pod may use at most this much, as the LimitRange in tenant.yaml says.
const (
	PodMillicores = 2000
	PodMebibytes  = 2048
)

// Quota is what all apps of a tenant can ask for together. Their limits may add up to twice
// the CPU and to the same memory, as in tenant.yaml.
type Quota struct{ Pods, Millicores, Mebibytes int }

// Usage is what an app counts against the quota.
type Usage struct{ Pods, Millicores, Mebibytes, LimitMillicores, LimitMebibytes int }

// Most is the usage of an app at its largest number of replicas, and with one Pod more. A
// rollout starts that Pod before it stops an old one.
func Most(spec v1alpha1.ApplicationSpec) Usage {
	pods := int(max(spec.Scaling.Replicas, spec.Scaling.MaxReplicas)) + 1
	return Usage{pods, pods * number(spec.Resources.Requests.CPU), pods * number(spec.Resources.Requests.Memory),
		pods * number(spec.Resources.Limits.CPU), pods * number(spec.Resources.Limits.Memory)}
}

// Plus adds what another app uses.
func (u Usage) Plus(o Usage) Usage {
	return Usage{u.Pods + o.Pods, u.Millicores + o.Millicores, u.Mebibytes + o.Mebibytes, u.LimitMillicores + o.LimitMillicores, u.LimitMebibytes + o.LimitMebibytes}
}

// Fits reports whether the quota has room for it.
func (u Usage) Fits(q Quota) bool {
	return u.Pods <= q.Pods && u.Millicores <= q.Millicores && u.Mebibytes <= q.Mebibytes && u.LimitMillicores <= 2*q.Millicores && u.LimitMebibytes <= q.Mebibytes
}

func (u Usage) String() string {
	return fmt.Sprintf("%d Pods that request %dm of CPU and %d MiB of memory, and may use up to %dm and %d MiB",
		u.Pods, u.Millicores, u.Mebibytes, u.LimitMillicores, u.LimitMebibytes)
}

var variable = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// Invalid returns what the resource definition refuses because two values do not fit
// together. The schema in openapi.yaml covers the form of each single value.
func Invalid(spec v1alpha1.ApplicationSpec) []Violation {
	var out []Violation
	add := func(field, message string, args ...any) {
		out = append(out, Violation{field, fmt.Sprintf(message, args...)})
	}
	requests, limits, scaling := spec.Resources.Requests, spec.Resources.Limits, spec.Scaling
	if number(requests.CPU) > number(limits.CPU) {
		add("resources.requests.cpu", "%s is more than the limit of %s", requests.CPU, limits.CPU)
	}
	if number(requests.Memory) > number(limits.Memory) {
		add("resources.requests.memory", "%s is more than the limit of %s", requests.Memory, limits.Memory)
	}
	if scaling.Mode == v1alpha1.Auto && scaling.MinReplicas > scaling.MaxReplicas {
		add("scaling.minReplicas", "%d is more than the maximum of %d", scaling.MinReplicas, scaling.MaxReplicas)
	}
	if smallest := max(scaling.Replicas, scaling.MinReplicas); spec.Disruption.MinAvailable >= smallest {
		add("disruption.minAvailable", "it has to be less than the smallest number of replicas, which is %d, so that one replica can be replaced", smallest)
	}
	for _, name := range slices.Sorted(maps.Keys(spec.Config.NonSecret)) {
		if len(name) > 63 || !variable.MatchString(name) {
			add("config.nonSecret", "%.70q is no name for a variable. Use at most 63 capital letters, digits and underscores, with a letter first.", name)
		}
	}
	seen := map[string]bool{}
	for _, ref := range spec.Config.SecretRefs {
		if _, plain := spec.Config.NonSecret[ref.Env]; plain || seen[ref.Env] {
			add("config.secretRefs", "the variable %s is set twice", ref.Env)
		}
		seen[ref.Env] = true
	}
	return out
}

// Denied returns which rules of the platform the app breaks. registry is where approved
// images are. What other apps of the tenant use does not matter here, because they can
// shrink before this one runs.
func Denied(spec v1alpha1.ApplicationSpec, registry string, quota Quota) []Violation {
	var out []Violation
	if !strings.HasPrefix(spec.Image, registry) {
		out = append(out, Violation{"image", "use an image from " + registry})
	}
	if most := number(spec.Resources.Limits.CPU); most > PodMillicores {
		out = append(out, Violation{"resources.limits.cpu", fmt.Sprintf("one Pod may use at most %dm", PodMillicores)})
	}
	if most := number(spec.Resources.Limits.Memory); most > PodMebibytes {
		out = append(out, Violation{"resources.limits.memory", fmt.Sprintf("one Pod may use at most %dMi", PodMebibytes)})
	}
	if most := Most(spec); len(out) == 0 && !most.Fits(quota) {
		out = append(out, Violation{"resources", fmt.Sprintf("the app can need %s. That is more than the whole quota of the tenant: %d Pods, %dm and %d MiB, with limits of up to %dm and %d MiB.",
			most, quota.Pods, quota.Millicores, quota.Mebibytes, 2*quota.Millicores, quota.Mebibytes)})
	}
	return out
}

// number reads an amount in its normal form, such as 250m or 128Mi. The schema allows no
// other form, and at most seven digits.
func number(amount string) int {
	value, _ := strconv.Atoi(strings.TrimRight(amount, "mMi"))
	return value
}
