package policy_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"sanad.internal/api/v1alpha1"
	"sanad.internal/internal/application/policy"
)

const registry = "localhost:5001/approved/"

var quota = policy.Quota{Pods: 30, Millicores: 4000, Mebibytes: 8192}

func good() v1alpha1.ApplicationSpec {
	return v1alpha1.ApplicationSpec{
		Lifecycle: v1alpha1.Lifecycle{ID: "lc-11111111-1111-4111-8111-111111111111", State: v1alpha1.Active},
		Release:   v1alpha1.Release{ID: "rel-11111111-1111-4111-8111-111111111111", Strategy: "rolling"},
		Image:     registry + "fixture@sha256:" + strings.Repeat("1", 64), Port: 8080,
		Resources:  v1alpha1.Resources{Requests: v1alpha1.Amounts{CPU: "100m", Memory: "64Mi"}, Limits: v1alpha1.Amounts{CPU: "500m", Memory: "128Mi"}},
		Scaling:    v1alpha1.Scaling{Mode: v1alpha1.Fixed, Replicas: 3},
		Health:     v1alpha1.Health{ReadinessPath: "/ready", LivenessPath: "/health", StartupPath: "/health"},
		Disruption: v1alpha1.Disruption{MinAvailable: 1},
		Config:     v1alpha1.Config{NonSecret: map[string]string{"A": "1"}, SecretRefs: []v1alpha1.SecretRef{{Env: "B", Secret: "s", Key: "k"}}},
		Exposure:   "internal",
	}
}

var cases = []struct {
	name    string
	change  func(*v1alpha1.ApplicationSpec)
	invalid []string // the fields that the resource definition refuses
	denied  []string // the fields that break a rule of the platform
}{
	{name: "nothing is wrong", change: func(*v1alpha1.ApplicationSpec) {}},
	{"requests above limits", func(s *v1alpha1.ApplicationSpec) {
		s.Resources.Requests = v1alpha1.Amounts{CPU: "501m", Memory: "129Mi"}
	},
		[]string{"resources.requests.cpu", "resources.requests.memory"}, nil},
	{"requests as large as limits", func(s *v1alpha1.ApplicationSpec) { s.Resources.Requests = s.Resources.Limits }, nil, nil},
	{"no replica can be replaced", func(s *v1alpha1.ApplicationSpec) { s.Disruption.MinAvailable = 3 }, []string{"disruption.minAvailable"}, nil},
	{"one replica can", func(s *v1alpha1.ApplicationSpec) { s.Disruption.MinAvailable = 2 }, nil, nil},
	{"the smallest number counts", func(s *v1alpha1.ApplicationSpec) {
		s.Scaling = v1alpha1.Scaling{Mode: v1alpha1.Auto, MinReplicas: 2, MaxReplicas: 5, TargetCPUUtilization: 60}
		s.Disruption.MinAvailable = 2
	}, []string{"disruption.minAvailable"}, nil},
	{"the minimum is above the maximum", func(s *v1alpha1.ApplicationSpec) {
		s.Scaling = v1alpha1.Scaling{Mode: v1alpha1.Auto, MinReplicas: 4, MaxReplicas: 3, TargetCPUUtilization: 60}
	}, []string{"scaling.minReplicas"}, nil},
	{"a variable in small letters", func(s *v1alpha1.ApplicationSpec) { s.Config.NonSecret["small"] = "1" }, []string{"config.nonSecret"}, nil},
	{"a variable with a long name", func(s *v1alpha1.ApplicationSpec) { s.Config.NonSecret[strings.Repeat("A", 64)] = "1" }, []string{"config.nonSecret"}, nil},
	{"a secret variable twice", func(s *v1alpha1.ApplicationSpec) {
		s.Config.SecretRefs = append(s.Config.SecretRefs, s.Config.SecretRefs[0])
	},
		[]string{"config.secretRefs"}, nil},
	{"an image from elsewhere", func(s *v1alpha1.ApplicationSpec) {
		s.Image = "docker.io/library/nginx@sha256:" + strings.Repeat("1", 64)
	}, nil, []string{"image"}},
	{"an image beside the approved ones", func(s *v1alpha1.ApplicationSpec) {
		s.Image = "localhost:5001/approvedx/a@sha256:" + strings.Repeat("1", 64)
	}, nil, []string{"image"}},
	{"a Pod that is too large", func(s *v1alpha1.ApplicationSpec) {
		s.Resources.Limits = v1alpha1.Amounts{CPU: "2001m", Memory: "2049Mi"}
	},
		nil, []string{"resources.limits.cpu", "resources.limits.memory"}},
	{"more than the quota has", func(s *v1alpha1.ApplicationSpec) {
		s.Scaling.Replicas, s.Resources.Requests.CPU = 8, "500m" // with the extra Pod of a rollout, nine times 500m
	}, nil, []string{"resources"}},
	{"exactly the quota", func(s *v1alpha1.ApplicationSpec) { s.Scaling.Replicas, s.Resources.Requests.CPU = 7, "500m" }, nil, nil},
	{"limits above the quota", func(s *v1alpha1.ApplicationSpec) { s.Scaling.Replicas, s.Resources.Limits.Memory = 4, "2048Mi" }, nil, []string{"resources"}},
}

// One rule is only here. The definition cannot compare the two lists of variables, and the
// API server would refuse the Deployment that the controller builds from them.
var onlyHere = "a variable that is also a secret"

func TestTheRules(t *testing.T) {
	fields := func(found []policy.Violation) (out []string) {
		for _, v := range found {
			out = append(out, v.Field)
			if v.Message == "" {
				t.Errorf("%s has no message", v.Field)
			}
		}
		slices.Sort(out)
		return out
	}
	for _, c := range cases {
		spec := good()
		c.change(&spec)
		if got := fields(policy.Invalid(spec)); !slices.Equal(got, c.invalid) {
			t.Errorf("%s: invalid in %v, want %v", c.name, got, c.invalid)
		}
		if got := fields(policy.Denied(spec, registry, quota)); len(c.invalid) == 0 && !slices.Equal(got, c.denied) {
			t.Errorf("%s: denied in %v, want %v", c.name, got, c.denied)
		}
	}
	spec := good()
	spec.Config.NonSecret["B"] = "1"
	if got := fields(policy.Invalid(spec)); !slices.Equal(got, []string{"config.secretRefs"}) {
		t.Errorf("%s: invalid in %v", onlyHere, got)
	}
}

func TestTheNumbersAreThoseOfTheTenantObjects(t *testing.T) {
	text, err := os.ReadFile("../../../deploy/base/tenant.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var most corev1.LimitRange
	var hard corev1.ResourceQuota
	for _, part := range strings.Split(string(text), "\n---\n") {
		var kind struct{ Kind string }
		if err := yaml.Unmarshal([]byte(part), &kind); err != nil {
			t.Fatal(err)
		}
		if into := map[string]any{"LimitRange": &most, "ResourceQuota": &hard}[kind.Kind]; into != nil {
			if err := yaml.Unmarshal([]byte(part), into); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := map[string]int64{"cpu": policy.PodMillicores, "memory": policy.PodMebibytes << 20}
	want := map[string]int64{"cpu": most.Spec.Limits[0].Max.Cpu().MilliValue(), "memory": most.Spec.Limits[0].Max.Memory().Value()}
	if !maps.Equal(got, want) {
		t.Errorf("one Pod may use %v here and %v in tenant.yaml", got, want)
	}
	all := hard.Spec.Hard
	limits := policy.Usage{Pods: 1, Millicores: 1, Mebibytes: 1, LimitMillicores: int(all.Name("limits.cpu", "").MilliValue()),
		LimitMebibytes: int(all.Name("limits.memory", "").Value() >> 20)}
	if !limits.Fits(quota) {
		t.Error("the quota in tenant.yaml allows higher limits than the rule here")
	}
	limits.LimitMillicores++
	if limits.Fits(quota) {
		t.Error("the quota in tenant.yaml allows lower CPU limits than the rule here")
	}
	limits.LimitMillicores--
	limits.LimitMebibytes++
	if limits.Fits(quota) {
		t.Error("the quota in tenant.yaml allows lower memory limits than the rule here")
	}
}

// The API server is asked with a dry run. It compares the spec with the definition before
// admission looks at it. So a valid spec gets as far as admission, which knows no such
// lifecycle, and an invalid one does not.
func TestTheClusterRefusesTheSame(t *testing.T) {
	name := os.Getenv("CONTEXT")
	if name == "" {
		t.Skip("make check-controller runs this test on the lab cluster")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: name}).ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		spec := good()
		c.change(&spec)
		app := v1alpha1.Application{TypeMeta: metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Application"},
			ObjectMeta: metav1.ObjectMeta{Name: "policy-test", Namespace: "default"}, Spec: spec}
		text, err := json.Marshal(app)
		if err != nil {
			t.Fatal(err)
		}
		object := &unstructured.Unstructured{}
		if err := json.Unmarshal(text, &object.Object); err != nil {
			t.Fatal(err)
		}
		_, err = client.Resource(v1alpha1.GroupVersion.WithResource("applications")).Namespace("default").
			Create(context.Background(), object, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if err == nil || !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
			t.Fatalf("%s: the API server answered %v", c.name, err)
		}
		reachedAdmission := strings.Contains(err.Error(), "ValidatingAdmissionPolicy")
		if invalid := len(policy.Invalid(spec)) > 0; invalid == reachedAdmission {
			t.Errorf("%s: invalid here is %v, and the API server answered %v", c.name, invalid, err)
		}
	}
}
