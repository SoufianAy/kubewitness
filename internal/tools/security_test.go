package tools_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/SoufianAy/kubewitness/internal/policy"
)

func risky(objs []runtime.Object) []runtime.Object {
	yes, zero := true, int64(0)
	agent := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-x1", Namespace: "app-shop",
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "agent", UID: "ds-uid", Controller: &yes}}},
		Spec: corev1.PodSpec{
			HostPID: true,
			Volumes: []corev1.Volume{
				{Name: "sock", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/run/containerd/containerd.sock"}}},
				{Name: "logs", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/log/app"}}},
			},
			Containers: []corev1.Container{{Name: "agent", Image: "vendor/agent",
				SecurityContext: &corev1.SecurityContext{Privileged: &yes, RunAsUser: &zero,
					Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN", "CHOWN"}}}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	system := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "kube-system"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "p", Image: "proxy:latest", SecurityContext: &corev1.SecurityContext{Privileged: &yes}}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-shop", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"}}}
	return append(objs, agent, system, ns)
}

func TestSecurityFindings(t *testing.T) {
	cs := connectWith(t, policy.Default(), risky)
	out, isErr := call(t, cs, "security_findings", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		"pods checked (1 pods in kube-* namespaces skipped",
		"[error] Privileged containers (1):\n  - DaemonSet app-shop/agent (container agent)",
		"[error] Sensitive hostPath mounts (node filesystem, container runtime socket) (1):\n  - DaemonSet app-shop/agent (/var/run/containerd/containerd.sock)",
		"[error] Dangerous added capabilities (1):\n  - DaemonSet app-shop/agent (container agent: SYS_ADMIN)",
		"[error] Host PID or IPC namespace (1)",
		"[warning] Containers running as root (runAsUser 0) (1)",
		"[warning] Mutable image tags (:latest or no tag) (1):\n  - DaemonSet app-shop/agent (container agent: vendor/agent)",
		"[warning] Namespaces that enforce the privileged Pod Security level (1):\n  - app-shop",
		"[warning] Other hostPath mounts (1)",
		"fix: ",
	)
	if strings.Contains(out, "[info]") || strings.Contains(out, "proxy") {
		t.Errorf("info findings or system pods shown by default:\n%s", out)
	}

	out, _ = call(t, cs, "security_findings", map[string]any{"includeSystem": true, "minSeverity": "info"})
	mustContain(t, out, "Pod kube-system/proxy (container p)", "[info] Writable root filesystem")

	if out, isErr := call(t, cs, "security_findings", map[string]any{"minSeverity": "high"}); !isErr {
		t.Errorf("bad severity accepted: %s", out)
	}
	scoped := connectWith(t, policy.Policy{Namespaces: []string{"other"}, MaxOutputBytes: 64 << 10, MaxLogLines: 100}, risky)
	if out, isErr := call(t, scoped, "security_findings", map[string]any{"namespace": "app-shop"}); !isErr {
		t.Errorf("namespace outside the scope checked: %s", out)
	}
}
