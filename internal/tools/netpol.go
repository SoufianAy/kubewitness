package tools

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type networkPoliciesIn struct {
	Namespace     string `json:"namespace" jsonschema:"namespace of the pod"`
	Pod           string `json:"pod" jsonschema:"pod name; a unique prefix such as a Deployment name works"`
	FromNamespace string `json:"fromNamespace,omitempty" jsonschema:"with fromPod: namespace of the client pod; default the pod's namespace"`
	FromPod       string `json:"fromPod,omitempty" jsonschema:"client pod name or unique prefix: checks whether it may connect to the pod"`
	Port          string `json:"port,omitempty" jsonschema:"with fromPod: destination port number or name, e.g. 8080 or http"`
}

func registerNetworkPolicies(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "network_policies",
		Description: "Which NetworkPolicies select a pod and what they allow in and out, rendered in plain words, with a warning when " +
			"egress is restricted but DNS is not allowed. With fromPod (and port) it answers \"may pod A connect to pod B?\" by " +
			"evaluating the egress policies of A and the ingress policies of B, and names the policy that blocks or allows it. " +
			"Policies are evaluated as written; whether the network plugin enforces them is not visible from the API.",
		Annotations: readOnly("Network policies"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in networkPoliciesIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace == "" || in.Pod == "" {
			return nil, nil, fmt.Errorf("namespace and pod are required")
		}
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		dst, err := d.findPod(ctx, in.Namespace, in.Pod)
		if err != nil {
			return nil, nil, err
		}
		nsLabels := map[string]labels.Set{}
		pols, err := d.Clients.Typed.NetworkingV1().NetworkPolicies(in.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, nil, explain(err)
		}
		in2, eg := selecting(pols.Items, dst)
		var b strings.Builder
		fmt.Fprintf(&b, "Pod %s/%s (labels %s)\n", dst.Namespace, dst.Name, orDefault(labels.Set(dst.Labels).String(), "none"))
		describe := func(dir string, ps []networkingv1.NetworkPolicy) {
			if len(ps) == 0 {
				fmt.Fprintf(&b, "\n%s: not isolated, all traffic allowed (no NetworkPolicy selects the pod for %s)\n", dir, strings.ToLower(dir))
				return
			}
			fmt.Fprintf(&b, "\n%s: isolated by %s; allowed only:\n", dir, policyNames(ps))
			n := 0
			for _, p := range ps {
				var rules []string
				if dir == "Ingress" {
					for _, r := range p.Spec.Ingress {
						rules = append(rules, ruleText("from", r.From, r.Ports))
					}
				} else {
					for _, r := range p.Spec.Egress {
						rules = append(rules, ruleText("to", r.To, r.Ports))
					}
				}
				for _, r := range rules {
					fmt.Fprintf(&b, "  - %s (%s)\n", r, p.Name)
					n++
				}
			}
			if n == 0 {
				b.WriteString("  nothing: all " + strings.ToLower(dir) + " traffic is denied\n")
			}
		}
		describe("Ingress", in2)
		describe("Egress", eg)
		if len(eg) > 0 && !allowsDNS(eg) {
			b.WriteString("\n[warning] Egress is restricted and no rule allows port 53: DNS lookups from this pod fail " +
				"(allow UDP and TCP 53 to the kube-dns pods in kube-system)\n")
		}

		if in.FromPod != "" {
			fromNS := orDefault(in.FromNamespace, in.Namespace)
			if err := d.Policy.CheckNamespace(fromNS); err != nil {
				return nil, nil, err
			}
			src, err := d.findPod(ctx, fromNS, in.FromPod)
			if err != nil {
				return nil, nil, err
			}
			srcPols, err := d.Clients.Typed.NetworkingV1().NetworkPolicies(fromNS).List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, nil, explain(err)
			}
			_, srcEgress := selecting(srcPols.Items, src)
			nsOf := func(name string) labels.Set {
				if l, ok := nsLabels[name]; ok {
					return l
				}
				l := labels.Set{"kubernetes.io/metadata.name": name}
				if ns, err := d.Clients.Typed.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{}); err == nil {
					for k, v := range ns.Labels {
						l[k] = v
					}
				}
				nsLabels[name] = l
				return l
			}
			fmt.Fprintf(&b, "\nConnection %s/%s -> %s/%s", src.Namespace, src.Name, dst.Namespace, dst.Name)
			if in.Port != "" {
				fmt.Fprintf(&b, " port %s", in.Port)
			}
			b.WriteString(":\n")
			egOK, egBy := verdict(srcEgress, false, dst, nsOf(dst.Namespace), in.Port)
			inOK, inBy := verdict(in2, true, src, nsOf(src.Namespace), in.Port, dst)
			fmt.Fprintf(&b, "  egress of %s: %s\n  ingress of %s: %s\n", src.Name, egBy, dst.Name, inBy)
			if egOK && inOK {
				b.WriteString("  result: ALLOWED by the policies\n")
			} else {
				b.WriteString("  result: BLOCKED by the policies\n")
			}
		}
		return d.text(b.String()), nil, nil
	})
}

// findPod gets a pod by name, or the single running pod whose name starts with it.
func (d *Deps) findPod(ctx context.Context, ns, name string) (*corev1.Pod, error) {
	if p, err := d.Clients.Typed.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
		return p, nil
	}
	list, err := d.Clients.Typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, explain(err)
	}
	// Replicas share labels, so the first match gives the same answer as any.
	for i := range list.Items {
		p := &list.Items[i]
		if strings.HasPrefix(p.Name, name+"-") && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no pod %s in namespace %s", name, ns)
}

// selecting returns the policies that isolate the pod for ingress and egress.
func selecting(pols []networkingv1.NetworkPolicy, p *corev1.Pod) (ingress, egress []networkingv1.NetworkPolicy) {
	for _, np := range pols {
		sel, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil || !sel.Matches(labels.Set(p.Labels)) {
			continue
		}
		types := np.Spec.PolicyTypes
		if len(types) == 0 {
			types = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
			if len(np.Spec.Egress) > 0 {
				types = append(types, networkingv1.PolicyTypeEgress)
			}
		}
		for _, t := range types {
			if t == networkingv1.PolicyTypeIngress {
				ingress = append(ingress, np)
			} else {
				egress = append(egress, np)
			}
		}
	}
	return ingress, egress
}

func policyNames(ps []networkingv1.NetworkPolicy) string {
	var n []string
	for _, p := range ps {
		n = append(n, p.Name)
	}
	return strings.Join(n, ", ")
}

func selectorText(s *metav1.LabelSelector) string {
	sel, err := metav1.LabelSelectorAsSelector(s)
	if err != nil {
		return "invalid selector"
	}
	if sel.Empty() {
		return "all"
	}
	return sel.String()
}

func peerText(p networkingv1.NetworkPolicyPeer) string {
	switch {
	case p.IPBlock != nil:
		t := "IPs " + p.IPBlock.CIDR
		if len(p.IPBlock.Except) > 0 {
			t += " except " + strings.Join(p.IPBlock.Except, ", ")
		}
		return t
	case p.NamespaceSelector != nil && p.PodSelector != nil:
		return fmt.Sprintf("pods %s in namespaces %s", selectorText(p.PodSelector), selectorText(p.NamespaceSelector))
	case p.NamespaceSelector != nil:
		return "all pods in namespaces " + selectorText(p.NamespaceSelector)
	case p.PodSelector != nil:
		return "pods " + selectorText(p.PodSelector) + " in the same namespace"
	}
	return "anything"
}

func portText(ports []networkingv1.NetworkPolicyPort) string {
	if len(ports) == 0 {
		return "all ports"
	}
	var out []string
	for _, p := range ports {
		proto := "TCP"
		if p.Protocol != nil {
			proto = string(*p.Protocol)
		}
		port := "all"
		if p.Port != nil {
			port = p.Port.String()
			if p.EndPort != nil {
				port += fmt.Sprintf("-%d", *p.EndPort)
			}
		}
		out = append(out, proto+" "+port)
	}
	return "ports " + strings.Join(out, ", ")
}

func ruleText(dir string, peers []networkingv1.NetworkPolicyPeer, ports []networkingv1.NetworkPolicyPort) string {
	who := "anywhere"
	if len(peers) > 0 {
		var ps []string
		for _, p := range peers {
			ps = append(ps, peerText(p))
		}
		who = strings.Join(ps, "; ")
	}
	return fmt.Sprintf("%s %s on %s", dir, who, portText(ports))
}

func allowsDNS(egress []networkingv1.NetworkPolicy) bool {
	for _, p := range egress {
		for _, r := range p.Spec.Egress {
			if len(r.Ports) == 0 {
				return true
			}
			for _, port := range r.Ports {
				if port.Port == nil || port.Port.IntValue() == 53 || (port.EndPort != nil && port.Port.IntValue() <= 53 && *port.EndPort >= 53) {
					return true
				}
			}
		}
	}
	return false
}

func peerMatches(peer networkingv1.NetworkPolicyPeer, policyNS string, p *corev1.Pod, podNSLabels labels.Set) bool {
	if peer.IPBlock != nil {
		ip, err := netip.ParseAddr(p.Status.PodIP)
		cidr, err2 := netip.ParsePrefix(peer.IPBlock.CIDR)
		if err != nil || err2 != nil || !cidr.Contains(ip) {
			return false
		}
		for _, e := range peer.IPBlock.Except {
			if ex, err := netip.ParsePrefix(e); err == nil && ex.Contains(ip) {
				return false
			}
		}
		return true
	}
	if peer.NamespaceSelector == nil {
		if p.Namespace != policyNS {
			return false
		}
	} else if sel, err := metav1.LabelSelectorAsSelector(peer.NamespaceSelector); err != nil || !sel.Matches(podNSLabels) {
		return false
	}
	if peer.PodSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(peer.PodSelector)
		return err == nil && sel.Matches(labels.Set(p.Labels))
	}
	return true
}

// portMatches checks a requested port (number or name) against a rule;
// named ports resolve on the destination pod.
func portMatches(ports []networkingv1.NetworkPolicyPort, want string, dst *corev1.Pod) bool {
	if len(ports) == 0 || want == "" {
		return true
	}
	num := 0
	if _, err := fmt.Sscanf(want, "%d", &num); err != nil && dst != nil {
		for _, c := range dst.Spec.Containers {
			for _, cp := range c.Ports {
				if cp.Name == want {
					num = int(cp.ContainerPort)
				}
			}
		}
	}
	for _, p := range ports {
		if p.Protocol != nil && *p.Protocol != corev1.ProtocolTCP {
			continue
		}
		if p.Port == nil {
			return true
		}
		if p.Port.String() == want {
			return true
		}
		v := p.Port.IntValue()
		if v == 0 && dst != nil { // named port in the rule
			for _, c := range dst.Spec.Containers {
				for _, cp := range c.Ports {
					if cp.Name == p.Port.String() && int(cp.ContainerPort) == num {
						return true
					}
				}
			}
		}
		if v != 0 && (v == num || (p.EndPort != nil && num >= v && num <= int(*p.EndPort))) {
			return true
		}
	}
	return false
}

// verdict evaluates policies of one side against the other pod. For
// ingress, peer is the client; for egress, peer is the destination.
func verdict(pols []networkingv1.NetworkPolicy, ingress bool, peer *corev1.Pod, peerNS labels.Set, port string, dstOpt ...*corev1.Pod) (bool, string) {
	if len(pols) == 0 {
		return true, "not isolated, allowed"
	}
	dst := peer
	if ingress && len(dstOpt) > 0 {
		dst = dstOpt[0]
	}
	for _, p := range pols {
		if ingress {
			for _, r := range p.Spec.Ingress {
				if anyPeer(r.From, p.Namespace, peer, peerNS) && portMatches(r.Ports, port, dst) {
					return true, "allowed by " + p.Name
				}
			}
		} else {
			for _, r := range p.Spec.Egress {
				if anyPeer(r.To, p.Namespace, peer, peerNS) && portMatches(r.Ports, port, dst) {
					return true, "allowed by " + p.Name
				}
			}
		}
	}
	return false, "BLOCKED: isolated by " + policyNames(pols) + " and no rule matches"
}

func anyPeer(peers []networkingv1.NetworkPolicyPeer, policyNS string, p *corev1.Pod, nsLabels labels.Set) bool {
	if len(peers) == 0 {
		return true
	}
	for _, peer := range peers {
		if peerMatches(peer, policyNS, p, nsLabels) {
			return true
		}
	}
	return false
}
