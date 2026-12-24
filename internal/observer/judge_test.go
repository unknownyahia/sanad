package observer

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/render"
	"sanad.internal/internal/application/status"
	"sanad.internal/migrations"
)

const earlier = "rel-00000000-0000-4000-8000-00000000000e"

// healthy is an app of which every part proves that its release serves.
func healthy(t *testing.T, fixture string) (target, *scene, time.Time) {
	t.Helper()
	text, err := os.ReadFile("../application/testdata/readiness.json")
	if err != nil {
		t.Fatal(err)
	}
	var all struct {
		Healthy map[string]struct {
			Argo        status.Argo
			App         v1alpha1.Application
			Deployment  appsv1.Deployment
			ReplicaSets []appsv1.ReplicaSet `json:"replica_sets"`
			Pods        []corev1.Pod
			Now         time.Time
		}
	}
	if err := json.Unmarshal(text, &all); err != nil {
		t.Fatal(err)
	}
	h := all.Healthy[fixture]
	app := h.App
	s := &scene{At: h.Now, Argo: h.Argo, Apps: []v1alpha1.Application{app}, Deployments: []appsv1.Deployment{h.Deployment},
		ReplicaSets: h.ReplicaSets, Pods: h.Pods, Images: map[string]string{digestOf(app.Spec.Image): "approved"},
		Services: []corev1.Service{{}}, Slices: []discoveryv1.EndpointSlice{{}}}
	labels := map[string]string{v1alpha1.AppLabel: app.Name, v1alpha1.LifecycleLabel: app.Spec.Lifecycle.ID}
	for i := range s.ReplicaSets {
		s.ReplicaSets[i].Labels = labels
	}
	for i := range s.Pods {
		s.Pods[i].Labels = labels
	}
	s.Services[0].Labels, s.Slices[0].Labels = labels, labels
	return target{App: app.Name, Lifecycle: app.Spec.Lifecycle.ID, Release: app.Spec.Release.ID, Kind: "update", Fingerprint: render.Fingerprint(app.Spec),
		Image: app.Spec.Image, Pods: max(app.Spec.Scaling.Replicas, app.Spec.Scaling.MinReplicas), Open: true, Contained: true, Tried: true}, s, h.Now
}

func (s *scene) sync(status string) { s.Argo.Status.Resources[0].Status = status }

func (s *scene) refuse(app, message string) {
	s.sync("OutOfSync")
	s.Argo.Status.OperationState.SyncResult.Resources = []status.ArgoResource{{Group: v1alpha1.Group, Kind: "Application", Name: app, Status: "SyncFailed", Message: message}}
}

func (s *scene) reports(name, reason, message string, value metav1.ConditionStatus) {
	s.Apps[0].Status.Conditions = append(s.Apps[0].Status.Conditions,
		metav1.Condition{Type: name, Status: value, Reason: reason, Message: message, ObservedGeneration: s.Apps[0].Generation})
}

// unfinished takes the last Pod out of traffic and returns it.
func (s *scene) unfinished() *corev1.Pod {
	s.Deployments[0].Status.AvailableReplicas--
	pod := &s.Pods[len(s.Pods)-1]
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	return pod
}

func (s *scene) refusePods(message string) {
	s.unfinished()
	s.ReplicaSets[0].Status.Conditions = []appsv1.ReplicaSetCondition{{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Message: message}}
}

func waiting(pod *corev1.Pod, reason string) {
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "words"}}}}
}

// retire makes the app one whose approved spec asks for its end.
func (s *scene) retire(t *target) {
	s.Apps[0].Spec.Lifecycle.State = v1alpha1.Decommissioned
	t.Kind, t.Fingerprint = "decommission", render.Fingerprint(s.Apps[0].Spec)
}

func (s *scene) empty() {
	s.Deployments, s.ReplicaSets, s.Pods, s.Services, s.Slices = nil, nil, nil, nil, nil
}

const denied = "applications.sanad.internal \"x\" is forbidden: ValidatingAdmissionPolicy 'application-lifecycle' denied request: it is unregistered"

func TestJudge(t *testing.T) {
	type want struct{ state, reason, health, why string }
	for _, c := range []struct {
		name   string
		change func(*target, *scene)
		want
		lost bool // the workload has nothing of the release
	}{
		{"everything agrees", func(*target, *scene) {}, want{ready, "", "Ready", ""}, false},
		{"the image of a running release was revoked", func(t *target, s *scene) { s.Images[digestOf(t.Image)] = "revoked" }, want{ready, "", "Ready", "image_revoked"}, false},

		{"Argo CD has not looked for too long", func(_ *target, s *scene) { s.Argo.Status.ReconciledAt = s.At.Add(-31 * time.Second) },
			want{unknown, "observation_stale", "Unknown", "observation_stale"}, false},
		{"Argo CD cannot compare", func(_ *target, s *scene) { s.sync("Unknown") }, want{unknown, "observation_stale", "Unknown", "observation_stale"}, false},
		{"Argo CD does not know the app and has an error", func(_ *target, s *scene) {
			s.Argo.Status.Resources = nil
			s.Argo.Status.Conditions = append(s.Argo.Status.Conditions, struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			}{"ComparisonError", "the forge is away"})
		}, want{unknown, "observation_stale", "Unknown", "observation_stale"}, false},
		{"Argo CD does not know the app yet", func(_ *target, s *scene) { s.Argo.Status.Resources = nil }, want{syncing, "", "Progressing", ""}, false},

		{"Argo CD has not seen the merge", func(t *target, _ *scene) { t.Contained = false }, want{syncing, "", "Progressing", ""}, false},
		{"it has, and has not synced", func(_ *target, s *scene) { s.sync("OutOfSync") }, want{syncing, "", "Progressing", ""}, false},
		{"admission has refused the sync", func(t *target, s *scene) { s.refuse(t.App, denied) }, want{blocked, "sync_denied", "Blocked", "sync_denied"}, false},
		{"admission has refused a revoked image", func(t *target, s *scene) {
			s.refuse(t.App, "denied request: the image digest is revoked; request a release with an approved digest")
		},
			want{blocked, "image_revoked", "Blocked", "image_revoked"}, false},
		{"it has refused the release before", func(t *target, s *scene) { s.refuse(t.App, denied); t.Tried = false }, want{syncing, "", "Progressing", ""}, false},
		{"it has refused another app", func(_ *target, s *scene) { s.refuse("other", denied) }, want{syncing, "", "Progressing", ""}, false},
		{"the sync has failed for another reason", func(t *target, s *scene) { s.refuse(t.App, "connection refused") }, want{blocked, "sync_failed", "Blocked", "sync_failed"}, false},
		{"somebody has edited the live spec", func(_ *target, s *scene) { s.Apps[0].Spec.Release.ID = earlier }, want{syncing, "", "Progressing", ""}, false},
		{"the app does not exist", func(_ *target, s *scene) { s.Apps = nil; s.empty(); s.sync("OutOfSync") }, want{syncing, "", "Progressing", ""}, true},

		{"an administrator has replaced the release", func(t *target, _ *scene) { t.Contained, t.Replaced = false, "c0ffee" },
			want{superseded, "replaced_by_admin_change", "Degraded", "outside_change"}, false},
		{"that change did not reach the cluster", func(t *target, s *scene) { t.Contained, t.Replaced = false, "c0ffee"; s.sync("OutOfSync") },
			want{syncing, "", "Progressing", ""}, false},

		{"the controller has not applied it", func(_ *target, s *scene) { s.Apps[0].Generation++ }, want{progressing, "", "Progressing", ""}, false},
		{"a name is taken", func(_ *target, s *scene) {
			s.Apps[0].Status.Release.ID = earlier
			s.reports(v1alpha1.ResourcesApplied, "NameTaken", "it belongs to somebody else", metav1.ConditionFalse)
		}, want{blocked, "sync_failed", "Blocked", "sync_failed"}, false},
		{"the controller has read that the lifecycle is over", func(_ *target, s *scene) {
			s.Apps[0].Status.Release.ID = earlier
			s.reports(v1alpha1.ResourcesApplied, status.NotAdmitted, "it is retired", metav1.ConditionFalse)
		}, want{blocked, "sync_denied", "Blocked", "sync_denied"}, false},
		{"there is no room for another Deployment", func(_ *target, s *scene) {
			s.Apps[0].Status.Release.ID = earlier
			s.reports(v1alpha1.ResourcesApplied, "Refused", "exceeded quota: tenant-quota", metav1.ConditionFalse)
		}, want{blocked, "quota_exceeded", "Blocked", "quota_exceeded"}, false},
		{"an old resource is still being deleted", func(_ *target, s *scene) {
			s.Apps[0].Status.Release.ID = earlier
			s.reports(v1alpha1.ResourcesApplied, "BeingDeleted", "wait", metav1.ConditionFalse)
		}, want{progressing, "", "Progressing", ""}, false},
		{"the controller speaks about the spec before", func(_ *target, s *scene) {
			s.reports(v1alpha1.ResourcesApplied, "NameTaken", "it belongs to somebody else", metav1.ConditionFalse)
			s.Apps[0].Generation++
		}, want{progressing, "", "Progressing", ""}, false},

		{"a Pod is starting", func(_ *target, s *scene) { s.unfinished() }, want{progressing, "", "Progressing", ""}, false},
		{"no Pod fits into the quota", func(_ *target, s *scene) { s.refusePods("exceeded quota: tenant-quota") }, want{blocked, "quota_exceeded", "Blocked", "quota_exceeded"}, false},
		{"the image was revoked in the middle of the rollout", func(t *target, s *scene) {
			s.Images[digestOf(t.Image)] = "revoked"
			s.refusePods("denied request: the image is not approved")
		}, want{blocked, "image_revoked", "Blocked", "image_revoked"}, false},
		{"another rule refuses the Pods", func(_ *target, s *scene) { s.refusePods("violates PodSecurity") }, want{blocked, "policy_blocked", "Blocked", "policy_blocked"}, false},
		{"the Pods of the release before are refused", func(_ *target, s *scene) {
			s.refusePods("exceeded quota: tenant-quota")
			old := s.ReplicaSets[0].DeepCopy()
			old.Spec.Template.Annotations = map[string]string{v1alpha1.ReleaseAnnotation: earlier}
			s.ReplicaSets[0].Status.Conditions = nil
			s.ReplicaSets = append(s.ReplicaSets, *old)
		}, want{progressing, "", "Progressing", ""}, false},
		{"no worker has room", func(_ *target, s *scene) {
			s.unfinished().Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable}}
		}, want{blocked, "unschedulable", "Blocked", "unschedulable"}, false},
		{"the image cannot be pulled", func(_ *target, s *scene) { waiting(s.unfinished(), "ImagePullBackOff") }, want{blocked, "image_pull_failed", "Blocked", "image_pull_failed"}, false},
		{"the app crashes", func(_ *target, s *scene) { waiting(s.unfinished(), "CrashLoopBackOff") }, want{blocked, "not_healthy", "Blocked", "not_healthy"}, false},
		{"it has crashed and runs again", func(_ *target, s *scene) {
			s.unfinished().Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", RestartCount: 1}}
		},
			want{blocked, "not_healthy", "Blocked", "not_healthy"}, false},
		{"it is being created", func(_ *target, s *scene) { waiting(s.unfinished(), "ContainerCreating") }, want{progressing, "", "Progressing", ""}, false},
		{"one Pod crashes and another finds no room", func(_ *target, s *scene) {
			waiting(s.unfinished(), "CrashLoopBackOff")
			s.Pods[0].Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable}}
		}, want{blocked, "unschedulable", "Blocked", "unschedulable"}, false},
		{"a Pod of the release before crashes", func(_ *target, s *scene) {
			pod := s.unfinished()
			waiting(pod, "CrashLoopBackOff")
			pod.Annotations = map[string]string{v1alpha1.ReleaseAnnotation: earlier}
		}, want{progressing, "", "Progressing", ""}, false},
		{"the rollout makes no progress", func(_ *target, s *scene) {
			s.unfinished()
			s.Deployments[0].Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}
		}, want{blocked, "not_healthy", "Blocked", "not_healthy"}, false},

		{"a lost Pod after the operation ended", func(t *target, s *scene) { s.unfinished(); t.Open = false }, want{progressing, "", "Degraded", ""}, false},
		{"a crash after the operation ended", func(t *target, s *scene) { waiting(s.unfinished(), "CrashLoopBackOff"); t.Open = false },
			want{blocked, "not_healthy", "Degraded", "not_healthy"}, false},
		{"more Pods than the least are on their way", func(t *target, s *scene) { s.unfinished(); t.Open, t.Pods = false, 2 }, want{progressing, "", "Progressing", ""}, false},

		{"a retired app still has Pods", func(t *target, s *scene) { s.retire(t); s.Deployments = nil }, want{progressing, "", "Progressing", ""}, false},
		{"only an endpoint is left", func(t *target, s *scene) { s.retire(t); left := s.Slices; s.empty(); s.Slices = left }, want{progressing, "", "Progressing", ""}, false},
		{"nothing of it is left", func(t *target, s *scene) { s.retire(t); s.empty() }, want{deleted, "", "Deleted", ""}, false},
		{"a Pod of it does not end", func(t *target, s *scene) {
			s.retire(t)
			s.reports(v1alpha1.Degraded, "CleanupIncomplete", "it does not end", metav1.ConditionTrue)
		}, want{blocked, "cleanup_incomplete", "Blocked", "cleanup_incomplete"}, false},
		{"its end has not reached the cluster", func(t *target, s *scene) {
			t.Kind = "decommission"
			t.Fingerprint = "v1:another"
			s.Apps[0].Spec.Release.ID = earlier
		},
			want{syncing, "", "Progressing", ""}, true},
		{"long after its end, and Argo CD is away", func(t *target, s *scene) {
			s.retire(t)
			s.empty()
			t.Open, t.Contained, s.Argo.Status.ReconciledAt = false, false, s.At.Add(-time.Hour)
		}, want{deleted, "", "Deleted", ""}, false},
		{"its end was given up with something left", func(t *target, s *scene) { s.retire(t); t.Open = false }, want{progressing, "", "Degraded", "cleanup_incomplete"}, false},
		{"a new app has the name of a removed one", func(t *target, s *scene) {
			s.retire(t)
			t.Open, t.Lifecycle = false, "lc-another"
		}, want{deleted, "", "Deleted", ""}, true},

		{"an archive that Argo CD has not seen", func(t *target, s *scene) { t.Kind, t.Contained = "archive", false; s.empty() }, want{state: syncing}, true},
		{"an archive that it has seen", func(t *target, s *scene) { t.Kind = "archive"; s.empty(); s.sync("OutOfSync") }, want{state: progressing}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			target, s, now := healthy(t, "a-first")
			c.change(&target, s)
			v := judge(target, s, now)
			if v.State != c.state || v.Reason != c.reason || v.Reached == c.lost {
				t.Errorf("%+v, want %+v and reached to be %v", v, c.want, !c.lost)
			}
			if target.Kind == "archive" {
				return // it has no health of its own
			}
			if health, why := live(target, v, s.workload(target.App, target.Lifecycle), s.Images); health != c.health || why != c.why {
				t.Errorf("health %s %q, want %s %q", health, why, c.health, c.why)
			}
		})
	}
}

func TestAnAutoscalerWithoutLoadFigures(t *testing.T) {
	const words = "unable to fetch metrics from resource metrics API: the server is currently unable to handle the request (get pods.metrics.k8s.io)"
	for _, c := range []struct {
		name   string
		status corev1.ConditionStatus
		reason string
		since  time.Duration
		change func(*autoscalingv2.HorizontalPodAutoscaler)
		want   bool
	}{
		{"it scales", corev1.ConditionTrue, "ValidMetricFound", time.Hour, nil, false},
		{"metrics-server is away", corev1.ConditionFalse, "FailedGetResourceMetric", 2 * time.Minute, nil, true},
		{"the Pods have just started", corev1.ConditionFalse, "FailedGetResourceMetric", 30 * time.Second, nil, false},
		{"somebody has set the number to zero", corev1.ConditionFalse, "ScalingDisabled", time.Hour, nil, false},
		{"it belongs to an earlier app of this name", corev1.ConditionFalse, "FailedGetResourceMetric", time.Hour,
			func(h *autoscalingv2.HorizontalPodAutoscaler) { h.Labels[v1alpha1.LifecycleLabel] = "lc-older" }, false},
		{"it belongs to another app", corev1.ConditionFalse, "FailedGetResourceMetric", time.Hour,
			func(h *autoscalingv2.HorizontalPodAutoscaler) { h.Name = "other" }, false},
	} {
		target, s, _ := healthy(t, "auto-scaling")
		h := autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: target.App,
			Labels: map[string]string{v1alpha1.AppLabel: target.App, v1alpha1.LifecycleLabel: target.Lifecycle}}}
		h.Status.Conditions = []autoscalingv2.HorizontalPodAutoscalerCondition{{Type: autoscalingv2.AbleToScale, Status: corev1.ConditionTrue},
			{Type: autoscalingv2.ScalingActive, Status: c.status, Reason: c.reason, Message: words, LastTransitionTime: metav1.NewTime(s.At.Add(-c.since))}}
		if c.change != nil {
			c.change(&h)
		}
		s.Autoscalers = []autoscalingv2.HorizontalPodAutoscaler{h}
		if got := s.unmeasured(target.App, target.Lifecycle); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if target, s, _ := healthy(t, "a-first"); s.unmeasured(target.App, target.Lifecycle) {
		t.Error("an app without an autoscaler needs no figures")
	}
}

func TestServing(t *testing.T) {
	target, s, _ := healthy(t, "a-first")
	of := func(old int) string {
		work := s.workload(target.App, target.Lifecycle)
		for i := range work.Pods[:old] {
			work.Pods[i].Annotations = map[string]string{v1alpha1.ReleaseAnnotation: earlier}
		}
		return serving(work, target.Release)
	}
	if got := of(0); got != target.Release {
		t.Errorf("all Pods have the release, and the answer is %s", got)
	}
	if got := of(1); got != target.Release {
		t.Errorf("two of three Pods have the release, and the answer is %s", got)
	}
	if got := of(2); got != earlier {
		t.Errorf("one of three Pods has the release, and the answer is %s", got)
	}
	s.Pods = s.Pods[1:] // now one of each
	if got := of(1); got != earlier {
		t.Errorf("half of the Pods have the release, and the answer is %s", got)
	}
	s.Pods = nil
	if got := of(0); got != "" {
		t.Errorf("no Pod serves, and the answer is %s", got)
	}
}

// Every step that the observer can take has to be one that the journal lets it take, and the
// evidence for it has to be there.
func TestStepsAreAllowed(t *testing.T) {
	sql, err := migrations.Files.ReadFile("0001_journal.sql")
	if err != nil {
		t.Fatal(err)
	}
	needs := map[[2]string][]string{}
	for _, row := range regexp.MustCompile(`\('(\w+)', '(\w+)',\s*'\{([\w,]+)\}',\s*'\{([\w,]*)\}'\)`).FindAllStringSubmatch(string(sql), -1) {
		if strings.Contains(row[3], "observer") {
			needs[[2]string{row[1], row[2]}] = strings.FieldsFunc(row[4], func(c rune) bool { return c == ',' })
		}
	}
	if len(needs) < 25 {
		t.Fatalf("only %d transitions in the table", len(needs))
	}
	target, s, _ := healthy(t, "a-first")
	target.Replaced = "c0ffee"
	for _, from := range []string{syncing, progressing, blocked, unknown} {
		for _, state := range []string{syncing, progressing, blocked, unknown, ready, deleted, superseded} {
			for _, late := range []string{"", "rollout_deadline"} {
				for _, reached := range []bool{false, true} {
					for _, proven := range []bool{false, true} {
						v := verdict{State: state, Reached: reached, Proven: proven}
						proof := evidence(target, v, s, s.workload(target.App, target.Lifecycle), "a position")
						at := from
						for _, next := range steps(from, v, late) {
							keys, ok := needs[[2]string{next.from, next.to}]
							if !ok || next.from != at {
								t.Errorf("from %s with %+v, late %q: the journal refuses %+v", from, v, late, next)
							}
							for _, key := range keys {
								if value, ok := proof[key]; !ok || value == "" {
									t.Errorf("%s to %s needs %s", next.from, next.to, key)
								}
							}
							at = next.to
						}
						ends := map[string]bool{ready: true, deleted: true, superseded: true, failed: true, degraded: true}[at]
						if want := state == ready || state == deleted || state == superseded || late != "" && proven; ends != want {
							t.Errorf("from %s with %+v, late %q: it ends in %s", from, v, late, at)
						}
						if late != "" && proven && state != ready && state != deleted && state != superseded && (at == degraded) != reached {
							t.Errorf("from %s with %+v: %s, although reached is %v", from, v, at, reached)
						}
					}
				}
			}
		}
	}
}
