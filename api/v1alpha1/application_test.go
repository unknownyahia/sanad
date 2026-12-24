package v1alpha1

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/randfill"
	"sigs.k8s.io/yaml"
)

type property struct {
	Type                 string
	Required             []string
	Properties           map[string]property
	Items                *property
	AdditionalProperties *property
}

func definition(t *testing.T) property {
	t.Helper()
	text, err := os.ReadFile("../../deploy/base/application-crd.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Name   string
				Schema struct{ OpenAPIV3Schema property }
			}
		}
	}
	if err := yaml.Unmarshal(text, &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) != 1 || crd.Spec.Versions[0].Name != GroupVersion.Version {
		t.Fatalf("the definition has other versions: %d", len(crd.Spec.Versions))
	}
	return crd.Spec.Versions[0].Schema.OpenAPIV3Schema
}

// A field that only the definition has would be missing from the fingerprint, and the API
// server would drop one that only Go has.
func TestTheTypesHaveTheFieldsOfTheDefinition(t *testing.T) {
	fields := 0
	var compare func(path string, p property, of reflect.Type)
	compare = func(path string, p property, of reflect.Type) {
		if of == reflect.TypeFor[metav1.Time]() {
			of = reflect.TypeFor[string]()
		}
		switch p.Type {
		case "string", "integer":
			if kind := map[string][]reflect.Kind{"string": {reflect.String}, "integer": {reflect.Int32, reflect.Int64}}[p.Type]; !slices.Contains(kind, of.Kind()) {
				t.Errorf("%s is a %s in the definition and a %s in Go", path, p.Type, of)
			}
		case "array":
			compare(path+"[]", *p.Items, of.Elem())
		case "object":
			if p.AdditionalProperties != nil {
				compare(path+"{}", *p.AdditionalProperties, of.Elem())
				return
			}
			left := map[string]bool{}
			for name := range p.Properties {
				left[name] = true
			}
			for i := range of.NumField() {
				name, options, _ := strings.Cut(of.Field(i).Tag.Get("json"), ",")
				if of.Field(i).Anonymous || name == "metadata" {
					continue
				}
				if !left[name] {
					t.Errorf("only Go has %s.%s", path, name)
					continue
				}
				delete(left, name)
				fields++
				if required := slices.Contains(p.Required, name); required && options != "" && of != reflect.TypeFor[metav1.Condition]() {
					t.Errorf("%s.%s is required, and Go can leave it out", path, name)
				}
				compare(path+"."+name, p.Properties[name], of.Field(i).Type)
			}
			for name := range left {
				t.Errorf("only the definition has %s.%s", path, name)
			}
		default:
			t.Errorf("%s has the unknown type %q", path, p.Type)
		}
	}
	compare("Application", definition(t), reflect.TypeFor[Application]())
	if fields < 50 {
		t.Errorf("only %d fields were compared", fields)
	}
}

// Fills every field, copies, and changes everything in the copy that can be reached
// through a pointer, a map or a slice. The original has to stay equal to a twin that was
// filled with the same seed and never copied.
func TestACopySharesNothing(t *testing.T) {
	fill := func(object runtime.Object) runtime.Object {
		randfill.NewWithSeed(2026).NilChance(0).NumElements(2, 2).Fill(object)
		return object
	}
	for original, twin := range map[runtime.Object]runtime.Object{
		fill(&Application{}):     fill(&Application{}),
		fill(&ApplicationList{}): fill(&ApplicationList{}),
	} {
		changed := original.DeepCopyObject()
		if !reflect.DeepEqual(original, twin) || !reflect.DeepEqual(original, changed) {
			t.Fatalf("a copy of %T differs", original)
		}
		scribble(reflect.ValueOf(changed))
		if reflect.DeepEqual(original, changed) || !reflect.DeepEqual(original, twin) {
			t.Errorf("a change in a copy of %T reaches the original", original)
		}
	}
}

func scribble(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			scribble(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				scribble(v.Field(i))
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			scribble(v.Index(i))
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			v.SetMapIndex(key, reflect.Zero(v.Type().Elem()))
		}
	case reflect.String:
		v.SetString(v.String() + "changed")
	case reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Uint8:
		v.SetUint(v.Uint() + 1)
	}
}

func TestNilStaysNil(t *testing.T) {
	var app *Application
	var list *ApplicationList
	if app.DeepCopy() != nil || list.DeepCopy() != nil || app.DeepCopyObject() != nil || list.DeepCopyObject() != nil {
		t.Error("a copy of nothing is something")
	}
}
