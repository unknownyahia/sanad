// Package application_test compares the pure functions with the answers of the Python
// reference, which testdata/generate.py has written down.
package application_test

import (
	"encoding/json/v2"
	"os"
	"reflect"
	"testing"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/defaults"
	"sanad.internal/internal/application/render"
)

type answer struct {
	Input               defaults.Input
	Refused             string
	App                 v1alpha1.Application
	Fingerprint         string
	ChildrenFingerprint string `json:"childrenFingerprint"`
	Kinds               []string
}

func answers(t *testing.T) []answer {
	t.Helper()
	text, err := os.ReadFile("testdata/reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var all []answer
	// An unknown field here would be one that the Go types have lost.
	if err := json.Unmarshal(text, &all, json.RejectUnknownMembers(true), json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	return all
}

func TestGoAnswersLikeTheReference(t *testing.T) {
	accepted, refused := 0, 0
	for i, want := range answers(t) {
		spec, err := defaults.Normalize(want.Input)
		if want.Refused != "" {
			refused++
			if err == nil || err.Error() != want.Refused {
				t.Errorf("request %d: %v, want the refusal %q", i, err, want.Refused)
			}
			continue
		}
		accepted++
		if err != nil {
			t.Errorf("request %d: %v", i, err)
			continue
		}
		spec.Lifecycle, spec.Release = want.App.Spec.Lifecycle, want.App.Spec.Release // the API adds them
		if !reflect.DeepEqual(spec, want.App.Spec) {
			t.Errorf("request %d: normal form\n got %+v\nwant %+v", i, spec, want.App.Spec)
		}
		if got := render.Fingerprint(spec); got != want.Fingerprint {
			t.Errorf("request %d: fingerprint %s, want %s", i, got, want.Fingerprint)
		}
		children := render.Children(&want.App)
		var kinds []string
		for _, child := range children {
			kinds = append(kinds, child.GetKind())
		}
		if got := render.ChildrenFingerprint(children); got != want.ChildrenFingerprint || !reflect.DeepEqual(kinds, want.Kinds) {
			t.Errorf("request %d: resources %v %s, want %v %s", i, kinds, got, want.Kinds, want.ChildrenFingerprint)
		}
	}
	if accepted < 100 || refused < 30 {
		t.Errorf("only %d accepted and %d refused requests", accepted, refused)
	}
}

// What is already in the normal form stays as it is.
func TestTheNormalFormIsStable(t *testing.T) {
	for i, want := range answers(t) {
		if want.Refused != "" {
			continue
		}
		text, err := json.Marshal(want.App.Spec)
		if err != nil {
			t.Fatal(err)
		}
		var again defaults.Input
		if err := json.Unmarshal(text, &again); err != nil {
			t.Fatal(err)
		}
		spec, err := defaults.Normalize(again)
		spec.Lifecycle, spec.Release = want.App.Spec.Lifecycle, want.App.Spec.Release
		if err != nil || !reflect.DeepEqual(spec, want.App.Spec) {
			t.Errorf("request %d changed: %v\n got %+v\nwant %+v", i, err, spec, want.App.Spec)
		}
	}
}

// Go walks through a map in another order every time. The resources must not depend on it,
// because another order of the environment would be another Pod template.
func TestRenderingIsDeterministic(t *testing.T) {
	for i, want := range answers(t)[:60] {
		if want.Refused != "" {
			continue
		}
		first := render.Children(&want.App)
		for range 20 {
			if !reflect.DeepEqual(first, render.Children(&want.App)) {
				t.Fatalf("request %d gives other resources when it is rendered again", i)
			}
		}
	}
}
