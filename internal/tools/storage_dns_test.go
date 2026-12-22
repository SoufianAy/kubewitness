package tools_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/SoufianAy/kubewitness/internal/policy"
)

func TestStorageEvidence(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		pvName := "test-volume"
		for _, o := range objs {
			if pod, ok := o.(*corev1.Pod); ok && pod.Name == "web-1" {
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
					Name: "test-data",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "test-data"},
					},
				})
			}
		}
		return append(objs,
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "test-data", Namespace: "app-shop"},
				Spec: corev1.PersistentVolumeClaimSpec{VolumeName: pvName}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}},
			&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName},
				Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Namespace: "app-shop", Name: "test-data"},
					PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "example.test"}}}},
			&storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "example-attach"},
				Spec:   storagev1.VolumeAttachmentSpec{NodeName: "node-1", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pvName}},
				Status: storagev1.VolumeAttachmentStatus{AttachError: &storagev1.VolumeError{Message: "test attach failed"}}},
		)
	})
	out, failed := call(t, cs, "diagnose_workload", map[string]any{"kind": "pod", "name": "web-1", "namespace": "app-shop"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "PV test-volume", "CSI driver: example.test", "CSI attachment of PV test-volume to node node-1 failed")
}

func TestServiceDNSSourceAndScope(t *testing.T) {
	pol := policy.Default()
	pol.Namespaces = []string{"app-shop"}
	cs := connectWith(t, pol, func(objs []runtime.Object) []runtime.Object {
		for _, o := range objs {
			if pod, ok := o.(*corev1.Pod); ok && pod.Name == "web-1" {
				pod.Spec.DNSPolicy = corev1.DNSNone
			}
		}
		return objs
	})
	args := map[string]any{"name": "web.app-shop.svc", "namespace": "app-shop", "sourcePod": "web-1"}
	out, failed := call(t, cs, "diagnose_service", args)
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "dnsPolicy=None", "may bypass cluster DNS", "kube-system is outside the configured scope")
	args["sourceNamespace"] = "private"
	out, failed = call(t, cs, "diagnose_service", args)
	if !failed {
		t.Fatal(out)
	}
	mustContain(t, out, "outside the configured scope")
}
