package tools

import (
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubeversion "k8s.io/apimachinery/pkg/util/version"
)

const appliedConfiguration = "kubectl.kubernetes.io/last-applied-configuration"

type upgradeResource struct {
	current schema.GroupVersionResource
	old     map[string]uint
}

// These resources have stable endpoints in supported clusters. Inspect
// recorded manifest versions to avoid confusing API conversion with migration.
var upgradeResources = []upgradeResource{
	{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, map[string]uint{"extensions/v1beta1": 16, "apps/v1beta1": 16, "apps/v1beta2": 16}},
	{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}, map[string]uint{"extensions/v1beta1": 16, "apps/v1beta2": 16}},
	{schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}, map[string]uint{"apps/v1beta1": 16, "apps/v1beta2": 16}},
	{schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}, map[string]uint{"batch/v1beta1": 25}},
	{schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}, map[string]uint{"autoscaling/v2beta1": 25, "autoscaling/v2beta2": 26}},
	{schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}, map[string]uint{"policy/v1beta1": 25}},
	{schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}, map[string]uint{"extensions/v1beta1": 22, "networking.k8s.io/v1beta1": 22}},
	{schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}, map[string]uint{"discovery.k8s.io/v1beta1": 25}},
}

func (d *Deps) upgradeReadiness(ctx context.Context, in clusterInfoIn) (*report, error) {
	target, err := kubeversion.ParseGeneric(in.UpgradeTarget)
	if err != nil || target.Major() != 1 {
		return nil, fmt.Errorf("upgradeTarget must be a Kubernetes 1.x version")
	}
	if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
		return nil, err
	}
	r := newReport()
	r.header = fmt.Sprintf("Upgrade readiness for Kubernetes %s:", target)
	d.upgradeNodes(ctx, r, target)
	d.upgradeManifests(ctx, r, in.Namespace, target.Minor())
	d.upgradeDeprecations(ctx, r, target)
	r.section("Coverage", "Readiness checks cover visible resources, recorded manifest versions and available apiserver telemetry.",
		"Review controller compatibility, current deployment manifests and the platform's upgrade procedure separately.")
	return r, nil
}

func (d *Deps) upgradeNodes(ctx context.Context, r *report, target *kubeversion.Version) {
	if server, err := d.Clients.Discovery.ServerVersion(); err == nil {
		if current, err := kubeversion.ParseGeneric(server.GitVersion); err == nil {
			if target.Minor() > current.Minor()+1 {
				r.add(sevWarning, "The target is more than one minor ahead of the apiserver (%s); plan intermediate upgrades", current)
			}
			if target.Minor() < current.Minor() {
				r.add(sevWarning, "The target is older than the current apiserver (%s)", current)
			}
		}
	} else {
		r.section("Not checked", "current apiserver version: "+shortErr(err))
	}
	nodes, err := d.Clients.Typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{Limit: 200})
	if err != nil {
		r.section("Not checked", "kubelet version skew: "+shortErr(err))
		return
	}
	for _, node := range nodes.Items {
		v, err := kubeversion.ParseGeneric(node.Status.NodeInfo.KubeletVersion)
		if err != nil {
			r.section("Not checked", "kubelet version on "+node.Name)
			continue
		}
		if v.Major() != target.Major() || v.Minor() > target.Minor() || v.Minor()+3 < target.Minor() ||
			(v.Minor() < 25 && v.Minor()+2 < target.Minor()) {
			r.add(sevWarning, "Node %s runs kubelet %s outside target %s version skew", node.Name, v, target)
		}
	}
	if nodes.Continue != "" {
		r.section("Coverage", "kubelet skew checked for the first 200 nodes")
	}
}

func (d *Deps) upgradeManifests(ctx context.Context, r *report, ns string, targetMinor uint) {
	var seen, recorded int
	var gaps []string
	for _, resource := range upgradeResources {
		objects, err := d.Clients.Dynamic.Resource(resource.current).Namespace(ns).List(ctx, metav1.ListOptions{Limit: 100})
		if err != nil {
			gaps = append(gaps, resource.current.Resource+": "+shortErr(err))
			continue
		}
		if objects.GetContinue() != "" {
			gaps = append(gaps, resource.current.Resource+": only the first 100 objects checked")
		}
		for _, o := range objects.Items {
			seen++
			raw := o.GetAnnotations()[appliedConfiguration]
			if raw == "" {
				continue
			}
			var manifest metav1.TypeMeta
			if len(raw) > 256<<10 || json.Unmarshal([]byte(raw), &manifest) != nil || manifest.APIVersion == "" {
				continue
			}
			recorded++
			if removed, ok := resource.old[manifest.APIVersion]; ok && removed <= targetMinor {
				r.add(sevWarning, "%s %s/%s last recorded a manifest using %s (removed in 1.%d); verify or migrate its deployment source",
					resource.current.Resource, o.GetNamespace(), o.GetName(), manifest.APIVersion, removed)
			}
		}
	}
	r.section("Recorded manifest versions", fmt.Sprintf("%d of %d reviewed objects had usable last-applied configuration", recorded, seen))
	r.section("Not checked", gaps...)
}

func (d *Deps) upgradeDeprecations(ctx context.Context, r *report, target *kubeversion.Version) {
	if d.Policy.Scoped() {
		r.section("Not checked", "cluster-wide apiserver deprecation metrics are outside the configured namespace scope")
		return
	}
	if d.Metrics == nil {
		r.section("Not checked", "apiserver deprecated API calls: no metrics backend")
		return
	}
	samples, err := d.Metrics.Query(ctx, "apiserver_requested_deprecated_apis", d.now())
	if err != nil {
		r.section("Not checked", "apiserver deprecated API calls: "+shortErr(err))
		return
	}
	if len(samples) == 0 {
		r.section("Coverage", "the backend returned no apiserver deprecation series; verify collection before treating this as evidence")
	}
	for _, sample := range samples {
		v, err := kubeversion.ParseGeneric(sample.Labels["removed_release"])
		if err == nil && sample.Value > 0 && !target.LessThan(v) {
			r.add(sevWarning, "Apiserver observed requests to %s/%s %s, removed in %s (telemetry does not identify the client)",
				sample.Labels["group"], sample.Labels["version"], sample.Labels["resource"], v)
		}
	}
}
