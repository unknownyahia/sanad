package portal

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/defaults"
	rules "sanad.internal/internal/application/policy"
)

// Developers look the settings up in docs/apps.md. They have the same names there as in the form.
func TestTheDevelopersPageHasEverySetting(t *testing.T) {
	text, err := os.ReadFile("../../docs/apps.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range fields {
		if !strings.Contains(string(text), "| "+one.Label+" | `"+one.Path+"` |") {
			t.Errorf("docs/apps.md has no row for %q, which is %s in a file", one.Label, one.Path)
		}
	}
	_, example, _ := strings.Cut(string(text), "~~~yaml\n")
	example, _, _ = strings.Cut(example, "~~~")
	var app struct {
		Name string         `json:"name"`
		Spec defaults.Input `json:"spec"`
	}
	if err := yaml.UnmarshalStrict([]byte(example), &app); err != nil {
		t.Fatalf("the example cannot be read: %v", err)
	}
	spec, err := defaults.Normalize(app.Spec)
	if err != nil {
		t.Fatalf("the example is not valid: %v", err)
	}
	wrong := append(rules.Invalid(spec), rules.Denied(spec, "localhost:5001/approved/", rules.Quota{Pods: 30, Millicores: 4000, Mebibytes: 8192})...)
	if app.Name == "" || len(wrong) > 0 || spec.Scaling.Mode != v1alpha1.Auto || len(spec.Config.SecretRefs) != 1 {
		t.Errorf("the example %s asks for %+v, which breaks %v", app.Name, spec, wrong)
	}
}
