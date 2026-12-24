package status_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/status"
)

// What Kubernetes writes into the status of a Deployment.
func says(name appsv1.DeploymentConditionType, value corev1.ConditionStatus, reason, message string) appsv1.DeploymentCondition {
	return appsv1.DeploymentCondition{Type: name, Status: value, Reason: reason, Message: message}
}

var (
	rolling  = says(appsv1.DeploymentProgressing, corev1.ConditionTrue, "ReplicaSetUpdated", "")
	finished = says(appsv1.DeploymentProgressing, corev1.ConditionTrue, "NewReplicaSetAvailable", "")
	late     = says(appsv1.DeploymentProgressing, corev1.ConditionFalse, "ProgressDeadlineExceeded", "")
	noSets   = says(appsv1.DeploymentProgressing, corev1.ConditionFalse, "ReplicaSetCreateError", "no more ReplicaSets")
	noPods   = says(appsv1.DeploymentReplicaFailure, corev1.ConditionTrue, "FailedCreate", "exceeded quota: tenant-quota")
)

const earlier = "rel-00000000-0000-4000-8000-00000000000e"

func TestConditions(t *testing.T) {
	all := read(t)
	counts := func(s *seen, updated, available, total int32, conditions ...appsv1.DeploymentCondition) {
		s.Deployment.Status.UpdatedReplicas, s.Deployment.Status.AvailableReplicas, s.Deployment.Status.Replicas = updated, available, total
		s.Deployment.Status.Conditions = conditions
	}
	// unfinished is the middle of a rollout: one new Pod is not Ready, and three old ones serve.
	unfinished := func(s *seen, conditions ...appsv1.DeploymentCondition) {
		counts(s, 1, 3, 4, conditions...)
		fresh := s.Pods[0].DeepCopy()
		fresh.Status.Conditions[0].Status = corev1.ConditionFalse
		for i := range s.Pods {
			s.Pods[i].Annotations = map[string]string{v1alpha1.ReleaseAnnotation: earlier}
		}
		s.Pods = append(s.Pods, *fresh)
	}
	taken := &status.Problem{Reason: "NameTaken", Message: "The Service payments-demo belongs to somebody else."}
	changed := &status.Problem{Reason: "ChangedDirectly", Message: "kubectl has added something to the Deployment.", Applied: true}
	type want struct {
		status metav1.ConditionStatus
		reason string
		words  string // has to be in the message
	}
	for _, c := range []struct {
		name                         string
		fixture                      string
		change                       func(*seen)
		problem                      *status.Problem
		ready, progressing, degraded want
		rollout                      v1alpha1.Rollout
	}{
		{name: "complete", fixture: "a-first", change: func(s *seen) { counts(s, 3, 3, 3, finished) },
			ready: want{"True", "Serving", "3 Pods"}, progressing: want{"False", "Complete", ""}, degraded: want{"False", "AsApproved", ""},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 3, Available: 3, Total: 3}},
		{name: "on its way", fixture: "a-first", change: func(s *seen) { unfinished(s, rolling) },
			ready: want{"False", "RollingOut", "1 updated, 3 available, 4 total, 3 wanted. Ready Pods now: 3 of release " + earlier}, progressing: want{"True", "RollingOut", ""},
			degraded: want{"False", "AsApproved", ""}, rollout: v1alpha1.Rollout{Desired: 3, Updated: 1, Available: 3, Total: 4}},
		{name: "stuck", fixture: "a-first", change: func(s *seen) { unfinished(s, late) },
			ready: want{"False", "DeadlineExceeded", "3 of release " + earlier}, progressing: want{"False", "DeadlineExceeded", ""},
			degraded: want{"True", "DeadlineExceeded", "300 seconds"}, rollout: v1alpha1.Rollout{Desired: 3, Updated: 1, Available: 3, Total: 4}},
		{name: "refused Pods", fixture: "a-first", change: func(s *seen) { unfinished(s, rolling, noPods) },
			ready: want{"False", "RollingOut", ""}, progressing: want{"True", "RollingOut", ""}, degraded: want{"True", "PodsRefused", "exceeded quota: tenant-quota"},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 1, Available: 3, Total: 4}},
		{name: "refused Pods until the deadline", fixture: "a-first", change: func(s *seen) { unfinished(s, late, noPods) },
			ready: want{"False", "DeadlineExceeded", ""}, progressing: want{"False", "DeadlineExceeded", ""}, degraded: want{"True", "PodsRefused", "300 seconds"},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 1, Available: 3, Total: 4}},
		{name: "refused ReplicaSet", fixture: "a-first", change: func(s *seen) { unfinished(s, noSets) },
			ready: want{"False", "RollingOut", ""}, progressing: want{"True", "RollingOut", ""}, degraded: want{"True", "PodsRefused", "no more ReplicaSets"},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 1, Available: 3, Total: 4}},
		{name: "a lost Pod", fixture: "a-first", change: func(s *seen) { counts(s, 3, 2, 3, finished); s.Pods = s.Pods[:2] },
			ready: want{"False", "PodsMissing", "2 available"}, progressing: want{"True", "PodsMissing", ""}, degraded: want{"True", "PodsMissing", "2 available"},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 3, Available: 2, Total: 3}},
		{name: "more Pods for more load", fixture: "auto-scaling", change: func(s *seen) { s.Deployment.Spec.Replicas = new(int32(5)); counts(s, 5, 2, 5, finished) },
			ready: want{"False", "Scaling", "5 wanted"}, progressing: want{"True", "Scaling", ""}, degraded: want{"False", "AsApproved", ""},
			rollout: v1alpha1.Rollout{Desired: 5, Updated: 5, Available: 2, Total: 5}},
		// The numbers and the conditions of the Deployment are still about the release before.
		{name: "Kubernetes has not looked yet", fixture: "a-first", change: func(s *seen) { counts(s, 3, 2, 3, finished, noPods); s.Deployment.Generation++ },
			ready: want{"False", "RollingOut", "behind"}, progressing: want{"True", "RollingOut", ""}, degraded: want{"False", "AsApproved", ""},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 0, Available: 2, Total: 3}},
		// Kubernetes has scaled the old ReplicaSet and not made the new one, but says finished.
		{name: "between two releases", fixture: "a-first", change: func(s *seen) { counts(s, 0, 2, 2, finished) },
			ready: want{"False", "RollingOut", ""}, progressing: want{"True", "RollingOut", ""}, degraded: want{"False", "AsApproved", ""},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 0, Available: 2, Total: 2}},
		{name: "not applied", fixture: "a-first", change: func(s *seen) { counts(s, 3, 3, 3, finished) }, problem: taken,
			ready: want{"False", "NameTaken", "Ready Pods now: 3 of release"}, progressing: want{"False", "NameTaken", ""}, degraded: want{"True", "NameTaken", "belongs to somebody else"},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 3, Available: 3, Total: 3}},
		{name: "never applied", fixture: "a-first", change: func(s *seen) { s.Deployment, s.ReplicaSets, s.Pods = nil, nil, nil }, problem: taken,
			ready: want{"False", "NameTaken", "No Pod is Ready"}, progressing: want{"False", "NameTaken", ""}, degraded: want{"True", "NameTaken", ""}},
		{name: "changed by hand", fixture: "a-first", change: func(s *seen) { counts(s, 3, 3, 3, finished) }, problem: changed,
			ready: want{"True", "Serving", ""}, progressing: want{"False", "Complete", ""}, degraded: want{"True", "ChangedDirectly", "kubectl"},
			rollout: v1alpha1.Rollout{Desired: 3, Updated: 3, Available: 3, Total: 3}},
	} {
		s := all.example(t, c.fixture)
		c.change(&s)
		s.App.Status.Rollout = v1alpha1.Rollout{Desired: 9} // from the look before
		status.Update(s.App, s.workload(), c.problem, s.Now)
		applied := want{"True", "Applied", ""}
		if c.problem != nil && !c.problem.Applied {
			applied = want{"False", c.problem.Reason, c.problem.Message}
		}
		for name, want := range map[string]want{v1alpha1.ResourcesApplied: applied, v1alpha1.Ready: c.ready, v1alpha1.Progressing: c.progressing, v1alpha1.Degraded: c.degraded} {
			got := meta.FindStatusCondition(s.App.Status.Conditions, name)
			if got == nil || got.Status != want.status || got.Reason != want.reason || !strings.Contains(got.Message, want.words) || got.Message == "" || got.ObservedGeneration != s.App.Generation {
				t.Errorf("%s: %s is %+v, want %v", c.name, name, got, want)
			}
		}
		if s.App.Status.Rollout != c.rollout {
			t.Errorf("%s: rollout %+v, want %+v", c.name, s.App.Status.Rollout, c.rollout)
		}
	}
}

// The removal of an app, as seen at four moments and with two problems.
func TestConditionsOfARetiredApp(t *testing.T) {
	all := read(t)
	example := func(resources ...v1alpha1.ResourceRef) seen {
		s := all.example(t, "a-first")
		s.App.Spec.Lifecycle.State = v1alpha1.Decommissioned
		s.App.Spec.Release.ID = "rel-end"
		s.App.Status.Resources = resources
		return s
	}
	check := func(what string, s seen, want map[string]string) {
		t.Helper()
		for name, text := range want {
			got := meta.FindStatusCondition(s.App.Status.Conditions, name)
			if got == nil || fmt.Sprint(got.Status, " ", got.Reason) != text || got.ObservedGeneration != s.App.Generation {
				t.Errorf("%s: %s is %+v, want %s", what, name, got, text)
			}
		}
	}
	message := func(s seen, name string) string {
		return meta.FindStatusCondition(s.App.Status.Conditions, name).Message
	}

	began := time.Now()
	s := example(v1alpha1.ResourceRef{Kind: "Deployment", Name: "payments-demo"})
	s.Pods[0].Name = "payments-demo-slow"
	status.Update(s.App, s.workload(), nil, began)
	on := map[string]string{v1alpha1.Deleting: "True Removing", v1alpha1.Progressing: "True Removing", v1alpha1.ResourcesApplied: "False Removing",
		v1alpha1.Ready: "False Decommissioned", v1alpha1.Degraded: "False AsApproved", v1alpha1.PolicySatisfied: "True Admitted"}
	check("on its way", s, on)
	if text := message(s, v1alpha1.Deleting); !strings.HasPrefix(text, "5 still there: Deployment payments-demo, ReplicaSet ") || !strings.Contains(text, "Pod payments-demo-slow") {
		t.Errorf("the message does not say what is left: %s", text)
	}
	if s.App.Status.Release.ID == "rel-end" {
		t.Error("the end counts as applied before anything is gone")
	}

	s.ReplicaSets, s.Pods, s.App.Status.Resources = nil, s.Pods[:1], nil // only a Pod, which no longer belongs to anything
	status.Update(s.App, s.workload(), nil, began.Add(time.Minute))
	check("one Pod after a minute", s, on)
	status.Update(s.App, s.workload(), nil, began.Add(3*time.Minute))
	on[v1alpha1.Degraded] = "True CleanupIncomplete"
	check("one Pod after three minutes", s, on)
	if text := message(s, v1alpha1.Degraded); !strings.Contains(text, "Pod payments-demo-slow") {
		t.Errorf("the message does not say what is left: %s", text)
	}

	s.Pods = nil
	status.Update(s.App, s.workload(), nil, began.Add(4*time.Minute))
	check("the end", s, map[string]string{v1alpha1.Deleting: "False Removed", v1alpha1.Progressing: "False Complete", v1alpha1.ResourcesApplied: "True Removed",
		v1alpha1.Ready: "False Decommissioned", v1alpha1.Degraded: "False AsApproved"})
	if s.App.Status.Release.ID != "rel-end" || s.App.Status.Rollout != (v1alpha1.Rollout{}) {
		t.Errorf("the status after the end is %+v", s.App.Status)
	}

	for reason, policy := range map[string]string{status.NotAdmitted: "False NotAdmitted", "Refused": "True Admitted"} {
		s = example()
		status.Update(s.App, s.workload(), &status.Problem{Reason: reason, Message: "No."}, began)
		check(reason, s, map[string]string{v1alpha1.Deleting: "False " + reason, v1alpha1.Progressing: "False " + reason, v1alpha1.ResourcesApplied: "False " + reason,
			v1alpha1.Ready: "False Decommissioned", v1alpha1.Degraded: "True " + reason, v1alpha1.PolicySatisfied: policy})
		if text := message(s, v1alpha1.Ready); !strings.Contains(text, "Ready Pods now: 3") {
			t.Errorf("%s: nothing was removed, and the message hides that: %s", reason, text)
		}
	}
}

// The resource definition allows 512 characters. A longer message would make the server
// refuse the whole status.
func TestLongMessagesAreShortened(t *testing.T) {
	s := read(t).example(t, "a-first")
	status.Update(s.App, s.workload(), &status.Problem{Reason: "Refused", Message: strings.Repeat("\u0633\u0646\u062f ", 300)}, s.Now)
	for _, c := range s.App.Status.Conditions {
		if n := len([]rune(c.Message)); n > 512 {
			t.Errorf("the message of %s has %d characters", c.Type, n)
		}
	}
	if got := meta.FindStatusCondition(s.App.Status.Conditions, v1alpha1.ResourcesApplied).Message; !strings.HasSuffix(got, "...") {
		t.Errorf("nothing shows that it was shortened: %s", fmt.Sprint(got))
	}
}
