package tools

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// dnsEvidence describes the resolution path without sending DNS queries from
// the server or entering a pod. Cluster domains and kubelet defaults vary.
func (d *Deps) dnsEvidence(ctx context.Context, r *report, in diagnoseServiceIn) {
	var lines []string
	host := strings.TrimSuffix(strings.SplitN(in.Name, ":", 2)[0], ".")
	parts := strings.Split(host, ".")
	shortName := len(parts) == 1
	if len(parts) > 1 && (len(parts) == 2 || parts[2] == "svc") && parts[1] != in.Namespace {
		r.add(sevWarning, "DNS name %q points at namespace %s; the Service lookup used namespace %s", host, parts[1], in.Namespace)
	}
	if in.SourcePod != "" {
		ns := orDefault(in.SourceNamespace, in.Namespace)
		p, err := d.Clients.Typed.CoreV1().Pods(ns).Get(ctx, in.SourcePod, metav1.GetOptions{})
		if err != nil {
			lines = append(lines, "Source pod DNS settings: not checked ("+shortErr(err)+")")
		} else {
			lines = append(lines, fmt.Sprintf("Source pod %s/%s: dnsPolicy=%s, hostNetwork=%t", ns, p.Name, p.Spec.DNSPolicy, p.Spec.HostNetwork))
			if conf := p.Spec.DNSConfig; conf != nil {
				lines = append(lines, fmt.Sprintf("Custom DNS config: %d nameservers, %d search suffixes, %d options", len(conf.Nameservers), len(conf.Searches), len(conf.Options)))
			}
			if p.Spec.DNSPolicy == corev1.DNSNone || p.Spec.DNSPolicy == corev1.DNSDefault ||
				(p.Spec.HostNetwork && p.Spec.DNSPolicy == corev1.DNSClusterFirst) {
				r.add(sevWarning, "Source pod DNS policy may bypass cluster DNS; inspect its resolver settings")
			}
			if shortName && ns != in.Namespace {
				r.add(sevWarning, "A short Service name resolves in the caller's namespace %s; use %s.%s.svc with the cluster domain",
					ns, parts[0], in.Namespace)
			}
		}
	}
	if d.Policy.CheckNamespace("kube-system") != nil {
		lines = append(lines, "CoreDNS: not checked (kube-system is outside the configured scope)")
	} else {
		lines = append(lines, d.coreDNSEvidence(ctx, r)...)
	}
	lines = append(lines, "DNS resolution from the source pod was not measured")
	r.section("DNS evidence", lines...)
}

func (d *Deps) coreDNSEvidence(ctx context.Context, r *report) []string {
	const namespace = "kube-system"
	service, err := d.Clients.Typed.CoreV1().Services(namespace).Get(ctx, "kube-dns", metav1.GetOptions{})
	if err != nil {
		return []string{"CoreDNS: kube-system/kube-dns not checked (" + shortErr(err) + "); DNS providers may use a different Service"}
	}
	slices, err := d.Clients.Typed.DiscoveryV1().EndpointSlices(namespace).List(ctx,
		metav1.ListOptions{LabelSelector: "kubernetes.io/service-name=" + service.Name})
	if err != nil {
		return []string{"CoreDNS EndpointSlices: not checked (" + shortErr(err) + ")"}
	}
	ready := 0
	for _, slice := range slices.Items {
		for _, ep := range slice.Endpoints {
			if (ep.Conditions.Ready == nil || *ep.Conditions.Ready) && (ep.Conditions.Terminating == nil || !*ep.Conditions.Terminating) {
				ready++
			}
		}
	}
	if ready == 0 {
		r.add(sevWarning, "kube-system/kube-dns has no ready EndpointSlice endpoints; verify the cluster DNS deployment")
	}
	return []string{fmt.Sprintf("kube-system/kube-dns: %d ready endpoints", ready)}
}
