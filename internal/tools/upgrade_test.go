package tools_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/SoufianAy/kubewitness/internal/policy"
)

func TestUpgradeReadiness(t *testing.T) {
	clients := newTestClients(t, nil)
	clients.Dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "apps", Version: "v1", Resource: "deployments"}:                     "DeploymentList",
			{Group: "apps", Version: "v1", Resource: "daemonsets"}:                      "DaemonSetList",
			{Group: "apps", Version: "v1", Resource: "statefulsets"}:                    "StatefulSetList",
			{Group: "batch", Version: "v1", Resource: "cronjobs"}:                       "CronJobList",
			{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}: "HorizontalPodAutoscalerList",
			{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}:          "PodDisruptionBudgetList",
			{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}:          "IngressList",
			{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}:      "EndpointSliceList",
		}, &unstructured.Unstructured{Object: map[string]any{
			"kind": "CronJob", "apiVersion": "batch/v1",
			"metadata": map[string]any{"name": "refresh", "namespace": "app-shop", "annotations": map[string]any{
				"kubectl.kubernetes.io/last-applied-configuration": `{"apiVersion":"batch/v1beta1","kind":"CronJob","spec":{"test":"not-in-output"}}`,
			}},
		}})
	cs := connectClients(t, policy.Default(), nil, clients, nil)
	out, failed := call(t, cs, "cluster_info", map[string]any{"upgradeTarget": "1.37", "namespace": "app-shop"})
	if failed {
		t.Fatal(out)
	}
	mustContain(t, out, "cronjobs app-shop/refresh last recorded a manifest using batch/v1beta1", "1 of 1 reviewed objects")
}
