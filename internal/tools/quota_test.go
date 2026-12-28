package tools_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

func rejectedPod() *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "rs.rejected", Namespace: "app-shop"},
		InvolvedObject: corev1.ObjectReference{Kind: "ReplicaSet", Name: "web-abc", UID: "rs-uid"},
		Type:           corev1.EventTypeWarning, Reason: "FailedCreate", LastTimestamp: metav1.NewTime(now.Add(-time.Minute)),
		Message: "Error creating: pods is forbidden: exceeded quota: compute, requested: requests.cpu=500m,requests.memory=512Mi, used: requests.cpu=1,requests.memory=1Gi, limited: requests.cpu=1,requests.memory=1Gi",
	}
}

func computeQuota() *corev1.ResourceQuota {
	hard := corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse("1"), corev1.ResourceRequestsMemory: resource.MustParse("1Gi")}
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "compute", Namespace: "app-shop"},
		Spec:       corev1.ResourceQuotaSpec{Hard: hard},
		Status: corev1.ResourceQuotaStatus{Hard: hard.DeepCopy(), Used: corev1.ResourceList{
			corev1.ResourceRequestsCPU: resource.MustParse("800m"), corev1.ResourceRequestsMemory: resource.MustParse("512Mi"),
		}},
	}
}

func TestQuotaRejection(t *testing.T) {
	for _, tool := range []string{"diagnose_workload", "investigate"} {
		t.Run(tool, func(t *testing.T) {
			clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
				older := rejectedPod()
				older.Name, older.Message, older.LastTimestamp = "a.older", "different rejection", metav1.NewTime(now.Add(-2*time.Minute))
				return append(objs, computeQuota(), older, rejectedPod())
			})
			cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
			out, failed := call(t, cs, tool, map[string]any{"kind": "Deployment", "name": "web", "namespace": "app-shop"})
			if failed {
				t.Fatal(out)
			}
			mustContain(t, out, "Creation was rejected by ResourceQuota compute (Event rs.rejected)",
				"requests.cpu: used 800m, hard 1, rejected request 500m (would exceed the current limit by 300m)",
				"requests.memory: used 512Mi, hard 1Gi, rejected request 512Mi (now fits this limit)")
			events, quotas := 0, 0
			for _, a := range clients.Typed.(*fake.Clientset).Actions() {
				switch {
				case a.Matches("list", "events"):
					events++
				case a.GetResource().Resource == "resourcequotas":
					quotas++
					if !a.Matches("get", "resourcequotas") || a.GetNamespace() != "app-shop" || a.(k8stesting.GetAction).GetName() != "compute" {
						t.Errorf("unexpected quota read: %v", a)
					}
				}
			}
			if events != 1 || quotas != 1 {
				t.Fatalf("events=%d quota reads=%d", events, quotas)
			}
		})
	}
}

func TestQuotaNeedsEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Event)
	}{
		{"unrelated controller", func(e *corev1.Event) { e.InvolvedObject.UID = "previous-rs" }},
		{"unknown controller", func(e *corev1.Event) { e.InvolvedObject.UID = "" }},
		{"outside window", func(e *corev1.Event) { e.LastTimestamp = metav1.NewTime(now.Add(-6 * time.Minute)) }},
		{"future event", func(e *corev1.Event) { e.LastTimestamp = metav1.NewTime(now.Add(time.Minute)) }},
		{"other reason", func(e *corev1.Event) { e.Reason = "FailedDelete" }},
		{"invalid name", func(e *corev1.Event) { e.Message = strings.Replace(e.Message, "compute", "../outside", 1) }},
		{"invalid quantity", func(e *corev1.Event) { e.Message = strings.Replace(e.Message, "500m", "nope", 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := rejectedPod()
			tc.change(e)
			clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object { return append(objs, e, computeQuota()) })
			cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
			out, failed := call(t, cs, "investigate", map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop", "since": "5m"})
			if failed || strings.Contains(out, "rejected by ResourceQuota") {
				t.Fatal(out)
			}
			for _, a := range clients.Typed.(*fake.Clientset).Actions() {
				if a.GetResource().Resource == "resourcequotas" {
					t.Errorf("unexpected quota action %v", a)
				}
			}
		})
	}
}

func TestQuotaConditionWithIncompleteEvidence(t *testing.T) {
	for _, deny := range []bool{false, true} {
		clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
			for _, obj := range objs {
				if d, ok := obj.(*appsv1.Deployment); ok {
					d.Status.Conditions = append(d.Status.Conditions, appsv1.DeploymentCondition{
						Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: rejectedPod().Message,
					})
				}
			}
			q := computeQuota()
			q.Spec.Hard[corev1.ResourceRequestsCPU] = resource.MustParse("2")
			delete(q.Status.Used, corev1.ResourceRequestsMemory)
			return append(objs, q)
		})
		typed := clients.Typed.(*fake.Clientset)
		typed.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("unavailable") })
		if deny {
			typed.PrependReactor("get", "resourcequotas", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "resourcequotas"}, "compute", errors.New("denied"))
			})
		}
		cs := connectDeps(t, &tools.Deps{Clients: clients, Policy: policy.Default(), Now: nowFunc})
		out, failed := call(t, cs, "investigate", map[string]any{"kind": "deploy", "name": "web", "namespace": "app-shop"})
		if failed || strings.Contains(out, "would exceed") || strings.Contains(out, "now fits") {
			t.Fatal(out)
		}
		mustContain(t, out, "Not checked:", "events: unavailable", "Replica failure (FailedCreate): Error creating: pods is forbidden: exceeded quota: compute")
		if deny {
			mustContain(t, out, "current ResourceQuota compute: forbidden by RBAC")
		} else {
			mustContain(t, out, "missing or outdated status for requests.cpu", "missing or outdated status for requests.memory")
		}
	}
}
