package tools_test

import (
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/SoufianAy/kubewitness/internal/policy"
)

func TestDriftFindings(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		for _, obj := range objs {
			switch o := obj.(type) {
			case *appsv1.Deployment:
				spec := o.Spec.Template.Spec.DeepCopy()
				spec.ServiceAccountName = "shop"
				spec.InitContainers = []corev1.Container{{Name: "prepare", Image: "setup:v1"}}
				spec.Volumes = []corev1.Volume{{Name: "settings", VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: "desired"},
				}}}
				c := &spec.Containers[0]
				c.Image = "shop/web:3.0"
				c.Command = []string{"command-canary"}
				c.Args = []string{"arg-canary"}
				c.Env[0].Value = "template-canary"
				c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "desired"},
				}}}
				c.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("1")
				c.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}
				c.VolumeMounts = []corev1.VolumeMount{{Name: "settings", MountPath: "/settings"}}
				o.Spec.Template.Spec = *spec
			case *corev1.Pod:
				if o.Name == "web-1" {
					o.Spec.Containers[0].Env[0].Value = "runtime-canary"
					o.Spec.Volumes = []corev1.Volume{{Name: "settings", VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{SecretName: "old-canary"},
					}}}
				}
			}
		}
		return objs
	})
	for _, tool := range []string{"diagnose_workload", "investigate"} {
		t.Run(tool, func(t *testing.T) {
			out, failed := call(t, cs, tool, map[string]any{"kind": "deploy", "namespace": "app-shop", "name": "web"})
			if failed {
				t.Fatal(out)
			}
			mustContain(t, out, "[info] Pod template drift in 1 of 1 live pods", "rollout or admission", "Pod template drift:",
				"container init:prepare: missing (web-1)", "container web: image, command, args, env, envFrom, requests, limits, volume mounts (web-1)",
				"serviceAccountName (web-1)", "volume settings: source (web-1)")
			if strings.Contains(out, "canary") {
				t.Errorf("configuration contents leaked in %s", tool)
			}
		})
	}
}

func TestDriftIgnoresDefaultsAndAdmissionExtras(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		source := func(name string) corev1.EnvFromSource {
			return corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}
		}
		shadowed := corev1.EnvVar{Name: "LOG_LEVEL", Value: "shadowed"}
		for _, obj := range objs {
			if d, ok := obj.(*appsv1.Deployment); ok {
				c := &d.Spec.Template.Spec.Containers[0]
				c.Env = append([]corev1.EnvVar{shadowed}, c.Env...)
				c.EnvFrom = []corev1.EnvFromSource{source("first"), source("last")}
			}
			p, ok := obj.(*corev1.Pod)
			if !ok || p.Name != "web-1" {
				continue
			}
			p.Spec.ServiceAccountName = "default"
			p.Spec.Volumes = []corev1.Volume{{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{}}}}
			c := p.Spec.Containers[0]
			c.Env = []corev1.EnvVar{shadowed, c.Env[1], {Name: "INJECTED", Value: "value"}, c.Env[0]}
			c.EnvFrom = []corev1.EnvFromSource{source("first"), source("added"), source("last")}
			c.VolumeMounts = []corev1.VolumeMount{{Name: "token", MountPath: "/token"}}
			c.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("268435456")
			c.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
			p.Spec.Containers = []corev1.Container{{Name: "sidecar", Image: "proxy"}, c}
		}
		return objs
	})
	out, failed := call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "namespace": "app-shop", "name": "web"})
	if failed || strings.Contains(out, "Pod template drift") {
		t.Fatal(out)
	}
}

func TestDriftGroupsLiveOwnedPods(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		for i := 9; i >= 2; i-- {
			p := crashingPod()
			p.Name = fmt.Sprintf("web-%d", i)
			p.Spec.Containers[0].Env[1].ValueFrom.ConfigMapKeyRef.Key = "old-canary"
			switch i {
			case 6:
				p.DeletionTimestamp = ptr(metav1.NewTime(now))
			case 7:
				p.Status.Phase = corev1.PodFailed
			case 8:
				p.Status.Phase = corev1.PodSucceeded
			case 9:
				p.OwnerReferences[0].UID = "other-uid"
			}
			objs = append(objs, p)
		}
		return objs
	})
	out, failed := call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "namespace": "app-shop", "name": "web"})
	if failed || strings.Contains(out, "old-canary") {
		t.Fatal(out)
	}
	mustContain(t, out, "Pod template drift in 4 of 5 live pods", "container web: env (web-2, web-3, web-4 and 1 more)")
}

func TestDriftBoundsEvidence(t *testing.T) {
	cs := connectWith(t, policy.Default(), func(objs []runtime.Object) []runtime.Object {
		for _, obj := range objs {
			if d, ok := obj.(*appsv1.Deployment); ok {
				spec := &d.Spec.Template.Spec
				for i := range 12 {
					spec.Containers = append(spec.Containers, corev1.Container{Name: fmt.Sprintf("extra-%02d", i), Image: "app"})
				}
			}
		}
		return objs
	})
	out, failed := call(t, cs, "diagnose_workload", map[string]any{"kind": "deploy", "namespace": "app-shop", "name": "web"})
	if failed || strings.Count(out, ": missing (web-1)") != 8 {
		t.Fatal(out)
	}
	mustContain(t, out, "container extra-07: missing (web-1)", "(additional differences omitted)")
}
