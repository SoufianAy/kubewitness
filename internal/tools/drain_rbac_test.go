package tools_test

import (
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
)

func TestDrainAssessment(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		for _, o := range objs {
			if pod, ok := o.(*corev1.Pod); ok && pod.Name == "web-1" {
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "scratch",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
			}
		}
		return append(objs, &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: "protect-web", Namespace: "app-shop"},
			Spec:       policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{}},
		})
	})
	out, failed := call(t, cs, "node_capacity", map[string]any{"name": "node-1", "checkDrain": true, "namespace": "app-shop"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "allows zero disruptions for pod web-1", "emptyDir volume scratch", "No eviction or scheduling simulation")
}

func TestOperationRBACEvidence(t *testing.T) {
	clients := newTestClients(t, func(objs []runtime.Object) []runtime.Object {
		return append(objs,
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "allow-web", Namespace: "app-shop"},
				RoleRef:  rbacv1.RoleRef{Kind: "Role", Name: "web-reader"},
				Subjects: []rbacv1.Subject{{Kind: "Group", Name: "operators"}}},
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "web-reader", Namespace: "app-shop"},
				Rules: []rbacv1.PolicyRule{{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"pods"}, ResourceNames: []string{"web-1"}}}},
		)
	})
	clients.Typed.(*fake.Clientset).PrependReactor("create", "selfsubjectreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &authnv1.SelfSubjectReview{Status: authnv1.SelfSubjectReviewStatus{
			UserInfo: authnv1.UserInfo{Username: "test-user", Groups: []string{"operators"}},
		}}, nil
	})
	cs := connectClients(t, policy.Default(), nil, clients, nil)
	out, failed := call(t, cs, "check_access", map[string]any{"namespace": "app-shop",
		"operation": map[string]string{"verb": "get", "resource": "pods", "name": "web-1"}})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "authorizer reports Allowed", "RoleBinding allow-web references Role web-reader with a matching rule")
	out, failed = call(t, cs, "check_access", map[string]any{"namespace": "app-shop",
		"operation": map[string]string{"verb": "get", "resource": "pods", "subresource": "log", "name": "web-1"}})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "authorizer did not allow the operation", "no matching grant found")
}
