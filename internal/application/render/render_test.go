package render

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"sanad.internal/api/v1alpha1"
)

const fixtures = "../../../contracts/fixtures"

func fixture(t testing.TB, name string) *v1alpha1.Application {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(fixtures, name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	app := new(v1alpha1.Application)
	if err := yaml.UnmarshalStrict(text, app); err != nil {
		t.Fatal(err)
	}
	return app
}

// canonicalOf turns a value into comparable text, whatever types its numbers have.
func canonicalOf(t testing.TB, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := (*jsontext.Value)(&text).Canonicalize(); err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func firstDifference(got, want string) string {
	at := 0
	for at < min(len(got), len(want)) && got[at] == want[at] {
		at++
	}
	part := func(s string) string { return s[max(0, at-60):min(len(s), at+60)] }
	return fmt.Sprintf("at %d:\n got ...%s\nwant ...%s", at, part(got), part(want))
}

// The first test of package 1.1: the four fixtures give exactly the expected resources.
func TestFixturesRenderAsExpected(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(fixtures, "*.yaml"))
	if err != nil || len(files) != 4 {
		t.Fatalf("found %d fixtures, %v", len(files), err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".yaml")
		t.Run(name, func(t *testing.T) {
			text, err := os.ReadFile(filepath.Join(fixtures, "expected", name+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			docs := bytes.Split(text, []byte("\n---\n"))
			app := fixture(t, name)
			app.UID = "SET-FROM-LIVE-OBJECT" // what the expected files have in place of the live UID
			children := Children(app)
			if len(children) != len(docs) {
				t.Fatalf("%d children, and %d are expected", len(children), len(docs))
			}
			for i, doc := range docs {
				var want map[string]any
				if err := yaml.Unmarshal(doc, &want); err != nil {
					t.Fatal(err)
				}
				if got, want := canonicalOf(t, children[i].Object), canonicalOf(t, want); got != want {
					t.Errorf("%s differs %s", children[i].GetKind(), firstDifference(got, want))
				}
			}
			stamped := regexp.MustCompile(`sanad\.internal/spec-fingerprint: (\S+)`).FindSubmatch(text)
			if got := Fingerprint(app.Spec); got != string(stamped[1]) {
				t.Errorf("fingerprint %s, want %s", got, stamped[1])
			}
		})
	}
}

func TestSameIntentHasTheSameFingerprint(t *testing.T) {
	first, second, third := fixture(t, "a-first"), fixture(t, "b"), fixture(t, "a-again")
	if Fingerprint(first.Spec) != Fingerprint(third.Spec) || Fingerprint(first.Spec) == Fingerprint(second.Spec) {
		t.Error("A and A again have to share a fingerprint, and B needs another one")
	}
	prints := map[string]bool{}
	for _, app := range []*v1alpha1.Application{first, second, third} {
		prints[ChildrenFingerprint(Children(app))] = true
	}
	if len(prints) != 3 {
		t.Error("the resources of three releases have to differ, because the release ID is part of them")
	}
}

func TestADecommissionedAppHasNoChildren(t *testing.T) {
	app := fixture(t, "a-first")
	app.Spec.Lifecycle.State = v1alpha1.Decommissioned
	if children := Children(app); len(children) != 0 {
		t.Errorf("%d children", len(children))
	}
}
