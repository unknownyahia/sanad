// Package render turns an Application into the exact resources that run it. It has no state
// and talks to no server.
//
// contracts/tests/reference.py is the reference. The tests here run the same cases.
package render

import (
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"sanad.internal/api/v1alpha1"
)

// ManagedBy is the label of everything that the controller creates, and the name under
// which it owns the fields.
const ManagedBy = "platform-application-controller"

type object = map[string]any

// Children returns the resources of an Active app, in the order in which they are applied.
// A Decommissioned app has none.
//
// They are plain trees and not Kubernetes' Go types. Those would add empty fields, which
// the controller would then own, and would rewrite amounts such as "1000m".
func Children(app *v1alpha1.Application) []*unstructured.Unstructured {
	spec := app.Spec
	if spec.Lifecycle.State != v1alpha1.Active {
		return nil
	}
	// The lifecycle is part of the selector, so a reused name never selects old Pods.
	selector := func() object {
		return object{v1alpha1.AppLabel: app.Name, v1alpha1.LifecycleLabel: spec.Lifecycle.ID}
	}
	labels := func() object {
		all := selector()
		all["app.kubernetes.io/name"] = app.Name
		all["app.kubernetes.io/managed-by"] = ManagedBy
		return all
	}
	child := func(apiVersion, kind string, body object) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: object{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": object{
				"name": app.Name, "namespace": app.Namespace, "labels": labels(),
				"ownerReferences": []any{object{
					"apiVersion": v1alpha1.GroupVersion.String(), "kind": "Application", "name": app.Name,
					"uid": string(app.UID), "controller": true, "blockOwnerDeletion": true,
				}},
			},
			"spec": body,
		}}
	}

	deployment := object{
		"revisionHistoryLimit":    int64(5),
		"progressDeadlineSeconds": int64(300),
		"strategy": object{"type": "RollingUpdate",
			"rollingUpdate": object{"maxSurge": int64(1), "maxUnavailable": int64(0)}},
		"selector": object{"matchLabels": selector()},
		"template": object{
			"metadata": object{
				"labels": labels(),
				"annotations": object{
					v1alpha1.ReleaseAnnotation:     spec.Release.ID,
					v1alpha1.FingerprintAnnotation: Fingerprint(spec),
				},
			},
			"spec": object{
				"automountServiceAccountToken": false,
				"enableServiceLinks":           false,
				"securityContext": object{"runAsNonRoot": true,
					"seccompProfile": object{"type": "RuntimeDefault"}},
				"topologySpreadConstraints": []any{object{
					"maxSkew": int64(1), "topologyKey": "kubernetes.io/hostname", "whenUnsatisfiable": "ScheduleAnyway",
					"labelSelector": object{"matchLabels": selector()},
				}},
				"containers": []any{object{
					"name":            "app",
					"image":           spec.Image,
					"imagePullPolicy": "IfNotPresent",
					"ports":           []any{object{"name": "http", "containerPort": int64(spec.Port), "protocol": "TCP"}},
					"env":             environment(spec.Config),
					"resources":       object{"requests": amounts(spec.Resources.Requests), "limits": amounts(spec.Resources.Limits)},
					"securityContext": object{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
						"capabilities": object{"drop": []any{"ALL"}}},
					"startupProbe":   probe(spec.Health.StartupPath, 2, 30),
					"readinessProbe": probe(spec.Health.ReadinessPath, 5, 3),
					"livenessProbe":  probe(spec.Health.LivenessPath, 10, 3),
				}},
			},
		},
	}
	if spec.Scaling.Mode == v1alpha1.Fixed { // otherwise the autoscaler owns the number
		deployment["replicas"] = int64(spec.Scaling.Replicas)
	}
	children := []*unstructured.Unstructured{
		child("apps/v1", "Deployment", deployment),
		child("v1", "Service", object{"type": "ClusterIP", "selector": selector(),
			"ports": []any{object{"name": "http", "port": int64(80), "targetPort": "http", "protocol": "TCP"}}}),
		child("policy/v1", "PodDisruptionBudget", object{"minAvailable": int64(spec.Disruption.MinAvailable),
			"selector": object{"matchLabels": selector()}}),
	}
	if spec.Scaling.Mode == v1alpha1.Auto {
		children = append(children, child("autoscaling/v2", "HorizontalPodAutoscaler", object{
			"scaleTargetRef": object{"apiVersion": "apps/v1", "kind": "Deployment", "name": app.Name},
			"minReplicas":    int64(spec.Scaling.MinReplicas),
			"maxReplicas":    int64(spec.Scaling.MaxReplicas),
			"metrics": []any{object{"type": "Resource", "resource": object{"name": "cpu",
				"target": object{"type": "Utilization", "averageUtilization": int64(spec.Scaling.TargetCPUUtilization)}}}},
		}))
	}
	return children
}

func amounts(a v1alpha1.Amounts) object { return object{"cpu": a.CPU, "memory": a.Memory} }

func probe(path string, period, failures int64) object {
	return object{"httpGet": object{"path": path, "port": "http"}, "periodSeconds": period,
		"timeoutSeconds": int64(2), "failureThreshold": failures}
}

// environment has a fixed order, because the Pod template must not change with the order of a map.
func environment(config v1alpha1.Config) []any {
	all := []any{}
	for _, name := range slices.Sorted(maps.Keys(config.NonSecret)) {
		all = append(all, object{"name": name, "value": config.NonSecret[name]})
	}
	refs := slices.Clone(config.SecretRefs)
	slices.SortStableFunc(refs, func(a, b v1alpha1.SecretRef) int { return strings.Compare(a.Env, b.Env) })
	for _, ref := range refs {
		all = append(all, object{"name": ref.Env,
			"valueFrom": object{"secretKeyRef": object{"name": ref.Secret, "key": ref.Key}}})
	}
	return all
}
