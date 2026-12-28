package tools_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	autoscaling "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func webHPA() *autoscaling.HorizontalPodAutoscaler {
	return &autoscaling.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: "web-scale", Namespace: "app-shop", Generation: 2},
		Spec: autoscaling.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscaling.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"},
			MaxReplicas:    5,
			Metrics: []autoscaling.MetricSpec{{Type: autoscaling.ResourceMetricSourceType, Resource: &autoscaling.ResourceMetricSource{
				Name: corev1.ResourceCPU, Target: autoscaling.MetricTarget{Type: autoscaling.UtilizationMetricType, AverageUtilization: ptr(int32(70))},
			}}},
		},
		Status: autoscaling.HorizontalPodAutoscalerStatus{
			CurrentReplicas: 5, DesiredReplicas: 5, LastScaleTime: ptr(metav1.NewTime(now.Add(-10 * time.Minute))),
			CurrentMetrics: []autoscaling.MetricStatus{{Type: autoscaling.ResourceMetricSourceType, Resource: &autoscaling.ResourceMetricStatus{
				Name: corev1.ResourceCPU, Current: autoscaling.MetricValueStatus{AverageUtilization: ptr(int32(95))},
			}}},
			Conditions: []autoscaling.HorizontalPodAutoscalerCondition{{Type: autoscaling.ScalingLimited, Status: corev1.ConditionTrue, Reason: "TooManyReplicas"}},
		},
	}
}

func TestHorizontalScaling(t *testing.T) {
	h := webHPA()
	foreign := h.DeepCopy()
	foreign.Name = "other-group"
	foreign.Spec.ScaleTargetRef.APIVersion = "custom.example/v1"
	other := h.DeepCopy()
	other.Namespace = "other-namespace"
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object { return append(objs, h, foreign, other) })
	args := map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop"}
	for _, tool := range []string{"diagnose_workload", "investigate"} {
		out, failed := call(t, cs, tool, args)
		if failed || strings.Contains(out, "other-group") || strings.Contains(out, "compete") {
			t.Fatal(out)
		}
		mustContain(t, out, "HPA web-scale: min 1, max 5, current 5, desired 5, cpu utilization 95% (target 70%)",
			"[warning] HPA web-scale: ScalingLimited=True (TooManyReplicas) at maxReplicas=5")
		if tool == "investigate" {
			mustContain(t, out, "T11:50:00Z scale   HPA web-scale last changed the replica count")
		}
	}
	args["since"] = "5m"
	if out, failed := call(t, cs, "investigate", args); failed || strings.Contains(out, "last changed the replica count") {
		t.Fatal(out)
	}
}

func TestAutoscalerFailures(t *testing.T) {
	h := webHPA()
	h.Status.DesiredReplicas = 0
	h.Status.Conditions = append(h.Status.Conditions, autoscaling.HorizontalPodAutoscalerCondition{
		Type: autoscaling.ScalingActive, Status: corev1.ConditionFalse, Reason: "FailedGetResourceMetric", Message: "missing cpu request token=abcdef01234567",
	})
	second := webHPA()
	second.Name = "also-web"
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object { return append(objs, h, second) })
	out, failed := call(t, cs, "cluster_triage", map[string]any{"namespace": "app-shop"})
	if failed || strings.Contains(out, "abcdef01234567") {
		t.Fatal(out)
	}
	mustContain(t, out, "HPA app-shop/web-scale: Deployment/web: ScalingActive=False (FailedGetResourceMetric)", "next: diagnose_workload kind=Deployment name=web namespace=app-shop")
	out, failed = call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop"})
	if failed || strings.Contains(out, "abcdef01234567") {
		t.Fatal(out)
	}
	if strings.Contains(out, "HPA web-scale: ScalingLimited") {
		t.Fatal("reused a previous scale limit after metric failure")
	}
	mustContain(t, out, "2 HPAs target this workload", "desired unknown, cpu utilization unknown (target 70%)", "missing cpu request")
}

func TestAutoscalerNoFalseAlarm(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*autoscaling.HorizontalPodAutoscaler)
	}{
		{"minimum", "TooFewReplicas", func(h *autoscaling.HorizontalPodAutoscaler) { h.Status.Conditions[0].Reason = "TooFewReplicas" }},
		{"stale", "status covers generation 1 of 2", func(h *autoscaling.HorizontalPodAutoscaler) { h.Status.ObservedGeneration = ptr(int64(1)) }},
		{"stale condition", "stale ScalingLimited", func(h *autoscaling.HorizontalPodAutoscaler) {
			h.Status.Conditions[0].ObservedGeneration = ptr(int64(1))
		}},
		{"inactive", "scaling disabled at zero", func(h *autoscaling.HorizontalPodAutoscaler) {
			h.Status.CurrentReplicas = 0
			h.Status.Conditions[0] = autoscaling.HorizontalPodAutoscalerCondition{Type: autoscaling.ScalingActive, Status: corev1.ConditionFalse, Reason: "ScalingDisabled"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := webHPA()
			tc.change(h)
			cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object { return append(objs, h) })
			out, failed := call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop"})
			if failed || strings.Contains(out, "[warning] HPA") {
				t.Fatal(out)
			}
			mustContain(t, out, tc.want)
			out, failed = call(t, cs, "cluster_triage", nil)
			if failed || strings.Contains(out, "HPA app-shop/web-scale") {
				t.Fatal(out)
			}
		})
	}
}

func TestAutoscalerScopeAndDenial(t *testing.T) {
	clients := newTestClients(t, nil)
	clients.Typed.(*fake.Clientset).PrependReactor("list", "horizontalpodautoscalers", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != "app-shop" {
			t.Errorf("unexpected namespace %q", a.GetNamespace())
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "autoscaling", Resource: "horizontalpodautoscalers"}, "", errors.New("denied"))
	})
	p := policy.Default()
	p.Namespaces = []string{"app-shop"}
	cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: p, Now: nowFunc})
	for _, tool := range []string{"diagnose_workload", "investigate", "cluster_triage"} {
		args := map[string]any{"namespace": "app-shop"}
		if tool != "cluster_triage" {
			args["kind"] = "deploy"
			args["name"] = "web"
		}
		out, failed := call(t, cs, tool, args)
		if failed {
			t.Fatal(out)
		}
		mustContain(t, out, "Not checked", "forbidden by RBAC", "crash-looping")
		args["namespace"] = "elsewhere"
		if out, failed = call(t, cs, tool, args); !failed {
			t.Fatal(out)
		}
	}
}
