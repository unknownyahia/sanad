// Package defaults brings a developer's request into the normal form that is reviewed,
// stored in Git and fingerprinted. It has no state and talks to no server.
//
// contracts/tests/reference.py is the reference. The tests here run the same cases.
package defaults

import (
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"sanad.internal/api/v1alpha1"
)

// Input is what a developer sends, the ApplicationSpecInput of contracts/openapi.yaml. A
// pointer is nil where the request has no value, so that a 0 is not taken for a missing one.
type Input struct {
	Image     string             `json:"image"`
	Port      int32              `json:"port"`
	Resources v1alpha1.Resources `json:"resources"`
	Scaling   struct {
		Mode                 *string `json:"mode"`
		Replicas             *int32  `json:"replicas"`
		MinReplicas          *int32  `json:"minReplicas"`
		MaxReplicas          *int32  `json:"maxReplicas"`
		TargetCPUUtilization *int32  `json:"targetCPUUtilization"`
	} `json:"scaling"`
	Health struct {
		ReadinessPath *string `json:"readinessPath"`
		LivenessPath  *string `json:"livenessPath"`
		StartupPath   *string `json:"startupPath"`
	} `json:"health"`
	Disruption struct {
		MinAvailable *int32 `json:"minAvailable"`
	} `json:"disruption"`
	Config   v1alpha1.Config `json:"config"`
	Exposure *string         `json:"exposure"`
}

// InvalidSpec is the text that the API returns with 422 invalid_spec.
type InvalidSpec string

func (e InvalidSpec) Error() string { return string(e) }

// Normalize writes every default out and gives each value one spelling, so equal intent
// means equal bytes. The caller adds the lifecycle and the release.
//
// It checks only what the normal form itself needs. The API compares the request with the
// schema first, and the cluster compares the result with the resource definition.
func Normalize(in Input) (v1alpha1.ApplicationSpec, error) {
	scaling, smallest, err := normalScaling(in)
	if err != nil {
		return v1alpha1.ApplicationSpec{}, err
	}
	out := v1alpha1.ApplicationSpec{
		Image:   in.Image,
		Port:    in.Port,
		Scaling: scaling,
		Health: v1alpha1.Health{
			ReadinessPath: or(in.Health.ReadinessPath, "/ready"),
			LivenessPath:  or(in.Health.LivenessPath, "/health"),
			StartupPath:   or(in.Health.StartupPath, "/health"),
		},
		Config:   v1alpha1.Config{NonSecret: map[string]string{}, SecretRefs: []v1alpha1.SecretRef{}},
		Exposure: or(in.Exposure, "internal"),
	}
	for _, part := range []struct {
		name string
		from v1alpha1.Amounts
		to   *v1alpha1.Amounts
	}{{"requests", in.Resources.Requests, &out.Resources.Requests}, {"limits", in.Resources.Limits, &out.Resources.Limits}} {
		if part.to.CPU, err = amount("resources."+part.name+".cpu", part.from.CPU, millicores, "m"); err != nil {
			return v1alpha1.ApplicationSpec{}, err
		}
		if part.to.Memory, err = amount("resources."+part.name+".memory", part.from.Memory, mebibytes, "Mi"); err != nil {
			return v1alpha1.ApplicationSpec{}, err
		}
	}
	replaceable := int32(0) // a single replica can only be replaced if none has to stay
	if smallest > 1 {
		replaceable = 1
	}
	out.Disruption.MinAvailable = or(in.Disruption.MinAvailable, replaceable)
	maps.Copy(out.Config.NonSecret, in.Config.NonSecret)
	out.Config.SecretRefs = append(out.Config.SecretRefs, in.Config.SecretRefs...)
	slices.SortStableFunc(out.Config.SecretRefs, func(a, b v1alpha1.SecretRef) int { return strings.Compare(a.Env, b.Env) })
	return out, nil
}

// normalScaling also returns the smallest number of replicas that the app can have.
func normalScaling(in Input) (v1alpha1.Scaling, int32, error) {
	s := in.Scaling
	if or(s.Mode, v1alpha1.Fixed) == v1alpha1.Fixed {
		if s.MinReplicas != nil || s.MaxReplicas != nil || s.TargetCPUUtilization != nil {
			return v1alpha1.Scaling{}, 0, InvalidSpec("scaling: fixed mode takes replicas")
		}
		replicas := or(s.Replicas, 2)
		return v1alpha1.Scaling{Mode: v1alpha1.Fixed, Replicas: replicas}, replicas, nil
	}
	if s.Replicas != nil || s.MinReplicas == nil || s.MaxReplicas == nil {
		return v1alpha1.Scaling{}, 0, InvalidSpec("scaling: auto mode takes maxReplicas, minReplicas, targetCPUUtilization")
	}
	return v1alpha1.Scaling{Mode: v1alpha1.Auto, MinReplicas: *s.MinReplicas, MaxReplicas: *s.MaxReplicas,
		TargetCPUUtilization: or(s.TargetCPUUtilization, 65)}, *s.MinReplicas, nil
}

func or[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

// What one of each unit is worth in the unit of the normal form.
var (
	millicores = map[string]*big.Rat{"": big.NewRat(1000, 1), "m": big.NewRat(1, 1)}
	mebibytes  = map[string]*big.Rat{
		"": big.NewRat(1, 1<<20), "k": big.NewRat(1e3, 1<<20), "M": big.NewRat(1e6, 1<<20), "G": big.NewRat(1e9, 1<<20),
		"Ki": big.NewRat(1, 1<<10), "Mi": big.NewRat(1, 1), "Gi": big.NewRat(1<<10, 1),
	}
	written = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)([A-Za-z]*)$`)
)

// amount calculates with fractions. With floating point, 0.29 cores would not be 290m.
func amount(name, text string, units map[string]*big.Rat, unit string) (string, error) {
	parts := written.FindStringSubmatch(text)
	if parts == nil || units[parts[2]] == nil {
		return "", InvalidSpec(fmt.Sprintf("%s: '%s' is not a valid amount", name, text))
	}
	value, _ := new(big.Rat).SetString(parts[1]) // the pattern allows only what this can read
	if value.Mul(value, units[parts[2]]); !value.IsInt() || value.Sign() < 1 {
		return "", InvalidSpec(fmt.Sprintf("%s: '%s' is not a whole positive number in the normal form", name, text))
	}
	return value.Num().String() + unit, nil
}
