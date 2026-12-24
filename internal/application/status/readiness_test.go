package status_test

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/status"
)

// seen is what the reference looks at, in the form of readiness.json.
type seen struct {
	Release struct {
		LifecycleID string `json:"lifecycle_id"`
		ReleaseID   string `json:"release_id"`
		Fingerprint string
		Revisions   []string
	}
	Argo        status.Argo
	App         *v1alpha1.Application
	Deployment  *appsv1.Deployment
	ReplicaSets []appsv1.ReplicaSet `json:"replica_sets"`
	Pods        []corev1.Pod
	Now         time.Time
}

func (s seen) workload() status.Workload {
	return status.Workload{Deployment: s.Deployment, ReplicaSets: s.ReplicaSets, Pods: s.Pods}
}

type cases struct {
	Healthy map[string]json.RawMessage
	Cases   []struct {
		What, Fixture, State, Missing string
		Changes                       [][2]json.RawMessage // a path, and the value to put there
	}
}

func read(t *testing.T) cases {
	t.Helper()
	text, err := os.ReadFile("../testdata/readiness.json")
	if err != nil {
		t.Fatal(err)
	}
	var all cases
	if err := json.Unmarshal(text, &all); err != nil {
		t.Fatal(err)
	}
	return all
}

// example returns the evidence for a Ready release, after some of it was changed.
func (c cases) example(t *testing.T, fixture string, changes ...[2]json.RawMessage) seen {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	var tree any
	must(json.Unmarshal(c.Healthy[fixture], &tree))
	for _, change := range changes {
		var path []any
		var value any
		must(json.Unmarshal(change[0], &path))
		must(json.Unmarshal(change[1], &value))
		place := tree
		for i, step := range path {
			last := i == len(path)-1
			switch step := step.(type) {
			case string:
				if last {
					place.(map[string]any)[step] = value
				} else {
					place = place.(map[string]any)[step]
				}
			case float64:
				if last {
					place.([]any)[int(step)] = value
				} else {
					place = place.([]any)[int(step)]
				}
			}
		}
	}
	text, err := json.Marshal(tree)
	must(err)
	var s seen
	must(json.Unmarshal(text, &s))
	return s
}

// The first test of package 1.3: the 22 gaps of check_contracts.py, and every two of them
// together. Go has to give the same answer in the same words.
func TestReadinessAnswersLikeTheReference(t *testing.T) {
	all := read(t)
	states := map[string]int{}
	for _, c := range all.Cases {
		s := all.example(t, c.Fixture, c.Changes...)
		release := status.Release{LifecycleID: s.Release.LifecycleID, ID: s.Release.ReleaseID, Fingerprint: s.Release.Fingerprint, Revisions: s.Release.Revisions}
		state, missing := status.Readiness(release, s.Argo, s.App, s.workload(), s.Now)
		if string(state) != c.State || missing != c.Missing {
			t.Errorf("%s: %s, %q, want %s, %q", c.What, state, missing, c.State, c.Missing)
		}
		states[c.State]++
	}
	for _, state := range []status.State{status.Unknown, status.Syncing, status.Progressing, status.Ready} {
		if states[string(state)] == 0 {
			t.Errorf("no case leads to %s", state)
		}
	}
}
