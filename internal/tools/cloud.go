package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

var (
	gkNodePool  = schema.GroupKind{Group: "karpenter.sh", Kind: "NodePool"}
	gkNodeClaim = schema.GroupKind{Group: "karpenter.sh", Kind: "NodeClaim"}
)

// --- Provider and node pools -------------------------------------------------

// cloudProvider names the managed Kubernetes service or cloud of a node,
// from its providerID, labels and kubelet version.
func cloudProvider(n *corev1.Node) string {
	l, id, v := n.Labels, n.Spec.ProviderID, n.Status.NodeInfo.KubeletVersion
	switch {
	case strings.HasPrefix(id, "aws://"):
		if strings.Contains(v, "-eks-") || l["eks.amazonaws.com/nodegroup"] != "" || l["eks.amazonaws.com/compute-type"] != "" {
			return "Amazon EKS"
		}
		return "AWS"
	case strings.HasPrefix(id, "azure://"):
		if l["kubernetes.azure.com/cluster"] != "" || l["kubernetes.azure.com/agentpool"] != "" {
			return "Azure AKS"
		}
		return "Azure"
	case strings.HasPrefix(id, "gce://"):
		if strings.Contains(v, "-gke.") || l["cloud.google.com/gke-nodepool"] != "" {
			return "Google GKE"
		}
		return "Google Cloud"
	case strings.HasPrefix(id, "kind://"):
		return "kind"
	}
	return ""
}

type nodePoolInfo struct {
	name     string // e.g. "EKS node group general"
	capacity string // on-demand or spot
}

func nodePool(n *corev1.Node) nodePoolInfo {
	l := n.Labels
	var p nodePoolInfo
	switch {
	case l["karpenter.sh/nodepool"] != "":
		p.name = "Karpenter NodePool " + l["karpenter.sh/nodepool"]
	case l["eks.amazonaws.com/nodegroup"] != "":
		p.name = "EKS node group " + l["eks.amazonaws.com/nodegroup"]
	case l["alpha.eksctl.io/nodegroup-name"] != "":
		p.name = "eksctl node group " + l["alpha.eksctl.io/nodegroup-name"]
	case l["eks.amazonaws.com/compute-type"] == "fargate":
		p.name = "EKS Fargate"
	case l["kubernetes.azure.com/agentpool"] != "":
		p.name = "AKS node pool " + l["kubernetes.azure.com/agentpool"]
	case l["agentpool"] != "":
		p.name = "AKS node pool " + l["agentpool"]
	case l["cloud.google.com/gke-nodepool"] != "":
		p.name = "GKE node pool " + l["cloud.google.com/gke-nodepool"]
	}
	switch {
	case strings.EqualFold(l["karpenter.sh/capacity-type"], "spot"), l["eks.amazonaws.com/capacityType"] == "SPOT",
		l["kubernetes.azure.com/scalesetpriority"] == "spot", l["cloud.google.com/gke-spot"] == "true":
		p.capacity = "spot"
	case l["cloud.google.com/gke-preemptible"] == "true":
		p.capacity = "preemptible"
	case l["karpenter.sh/capacity-type"] != "", l["eks.amazonaws.com/capacityType"] != "":
		p.capacity = "on-demand"
	}
	return p
}

// nodePoolLines summarises nodes by pool: count, ready, instance types,
// zones and capacity type. Nodes without a known pool label are left out.
func nodePoolLines(nodes []corev1.Node) []string {
	type agg struct {
		nodes, ready int
		types, zones map[string]bool
		capacity     map[string]bool
		cordoned     int
	}
	pools := map[string]*agg{}
	for i := range nodes {
		n := &nodes[i]
		p := nodePool(n)
		if p.name == "" {
			continue
		}
		a := pools[p.name]
		if a == nil {
			a = &agg{types: map[string]bool{}, zones: map[string]bool{}, capacity: map[string]bool{}}
			pools[p.name] = a
		}
		a.nodes++
		if nodeReady(n) {
			a.ready++
		}
		if n.Spec.Unschedulable {
			a.cordoned++
		}
		if t := n.Labels["node.kubernetes.io/instance-type"]; t != "" {
			a.types[t] = true
		}
		if z := n.Labels["topology.kubernetes.io/zone"]; z != "" {
			a.zones[z] = true
		}
		if p.capacity != "" {
			a.capacity[p.capacity] = true
		}
	}
	var lines []string
	for _, name := range sortedKeys(pools) {
		a := pools[name]
		line := fmt.Sprintf("%s: %d nodes, %d Ready", name, a.nodes, a.ready)
		if a.cordoned > 0 {
			line += fmt.Sprintf(", %d cordoned", a.cordoned)
		}
		if len(a.types) > 0 {
			line += ", " + joinLimited(sortedKeys(a.types), 4)
		}
		if len(a.zones) > 0 {
			line += ", zones " + joinLimited(sortedKeys(a.zones), 4)
		}
		if len(a.capacity) > 0 {
			line += ", " + strings.Join(sortedKeys(a.capacity), "/")
		}
		lines = append(lines, line)
	}
	return lines
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// clusterProvider returns e.g. "Amazon EKS (3 node groups)" from the nodes.
func clusterProvider(nodes []corev1.Node) string {
	counts := map[string]int{}
	pools := map[string]bool{}
	for i := range nodes {
		if p := cloudProvider(&nodes[i]); p != "" {
			counts[p]++
		}
		if p := nodePool(&nodes[i]).name; p != "" {
			pools[p] = true
		}
	}
	if len(counts) == 0 {
		return ""
	}
	names := sortedKeys(counts)
	sort.SliceStable(names, func(i, j int) bool { return counts[names[i]] > counts[names[j]] })
	out := strings.Join(names, ", ")
	if len(pools) > 0 {
		out += fmt.Sprintf(" (%d node pools)", len(pools))
	}
	return out
}

// --- Karpenter and cluster-autoscaler ----------------------------------------

// scaling adds Karpenter and cluster-autoscaler problems to the triage.
func (t *triage) scaling(ctx context.Context) {
	t.karpenter(ctx)
	t.clusterAutoscaler(ctx)
}

func (t *triage) karpenter(ctx context.Context) {
	pools, err := t.d.listKind(ctx, gkNodePool)
	if errors.Is(err, errNotInstalled) {
		return
	}
	if err != nil {
		t.note("Karpenter NodePools", err)
		return
	}
	for i := range pools {
		p := &pools[i]
		what := "Karpenter NodePool " + p.GetName()
		next := "get_resource kind=NodePool name=" + p.GetName()
		if s, reason, msg := condition(p, "Ready"); s == "False" {
			t.add(&triageProblem{sev: sevError, what: what, text: fmt.Sprintf("not ready (%s): %s", reason, oneLine(msg, 200)), next: next})
		}
		limits, _, _ := unstructured.NestedStringMap(p.Object, "spec", "limits")
		used, _, _ := unstructured.NestedStringMap(p.Object, "status", "resources")
		for _, res := range sortedKeys(limits) {
			lim, err1 := resource.ParseQuantity(limits[res])
			cur, err2 := resource.ParseQuantity(used[res])
			if err1 != nil || err2 != nil || lim.IsZero() {
				continue
			}
			if cur.Cmp(lim) >= 0 {
				t.add(&triageProblem{sev: sevWarning, what: what,
					text: fmt.Sprintf("reached its %s limit (%s of %s): Karpenter launches no more nodes for it", res, cur.String(), lim.String()), next: next})
			} else if float64(cur.MilliValue()) >= 0.9*float64(lim.MilliValue()) {
				t.add(&triageProblem{sev: sevInfo, what: what,
					text: fmt.Sprintf("is close to its %s limit (%s of %s)", res, cur.String(), lim.String()), next: next})
			}
		}
	}
	claims, err := t.d.listKind(ctx, gkNodeClaim)
	if err != nil {
		t.note("Karpenter NodeClaims", err)
		return
	}
	for i := range claims {
		c := &claims[i]
		age := t.now.Sub(c.GetCreationTimestamp().Time)
		if age < 5*time.Minute {
			continue // still launching
		}
		for _, typ := range []string{"Launched", "Registered", "Initialized"} {
			s, reason, msg := condition(c, typ)
			if s == "True" {
				continue
			}
			pool := c.GetLabels()["karpenter.sh/nodepool"]
			t.add(&triageProblem{sev: sevError, what: "Karpenter NodeClaim " + c.GetName(),
				text: fmt.Sprintf("not %s after %s (%s, NodePool %s): %s", strings.ToLower(typ), short(age), orDefault(reason, "no reason"),
					orDefault(pool, "?"), oneLine(msg, 200)),
				next: "get_resource kind=NodeClaim name=" + c.GetName()})
			break
		}
	}
}

// clusterAutoscaler reads the status ConfigMap cluster-autoscaler writes.
func (t *triage) clusterAutoscaler(ctx context.Context) {
	cm, err := t.d.Clients.Typed.CoreV1().ConfigMaps("kube-system").Get(ctx, "cluster-autoscaler-status", metav1.GetOptions{})
	if err != nil {
		return // not installed, managed elsewhere (GKE, AKS) or not readable
	}
	status := cm.Data["status"]
	for _, p := range autoscalerProblems(status) {
		t.add(&triageProblem{sev: sevWarning, what: "cluster-autoscaler", text: p,
			next: "get_resource kind=ConfigMap name=cluster-autoscaler-status namespace=kube-system"})
	}
}

// autoscalerProblems reads the YAML status of cluster-autoscaler 1.30+
// and the older plain-text format.
func autoscalerProblems(status string) []string {
	var st struct {
		ClusterWide struct {
			Health struct {
				Status string `json:"status"`
			} `json:"health"`
		} `json:"clusterWide"`
		NodeGroups []struct {
			Name   string `json:"name"`
			Health struct {
				Status string `json:"status"`
			} `json:"health"`
			ScaleUp struct {
				Status      string `json:"status"`
				BackoffInfo struct {
					ErrorCode    string `json:"errorCode"`
					ErrorMessage string `json:"errorMessage"`
				} `json:"backoffInfo"`
			} `json:"scaleUp"`
		} `json:"nodeGroups"`
	}
	var out []string
	if err := yaml.Unmarshal([]byte(status), &st); err == nil && (st.ClusterWide.Health.Status != "" || len(st.NodeGroups) > 0) {
		if h := st.ClusterWide.Health.Status; h != "" && h != "Healthy" {
			out = append(out, "reports the cluster as "+h)
		}
		for _, g := range st.NodeGroups {
			switch {
			case g.ScaleUp.Status == "Backoff":
				msg := fmt.Sprintf("node group %s is in scale-up backoff", g.Name)
				if b := g.ScaleUp.BackoffInfo; b.ErrorCode != "" || b.ErrorMessage != "" {
					msg += fmt.Sprintf(" (%s): %s", b.ErrorCode, oneLine(b.ErrorMessage, 200))
				}
				out = append(out, msg)
			case g.Health.Status != "" && g.Health.Status != "Healthy":
				out = append(out, fmt.Sprintf("node group %s is %s", g.Name, g.Health.Status))
			}
		}
		return out
	}
	for _, line := range strings.Split(status, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "Health:") && !strings.Contains(l, "Healthy") ||
			strings.HasPrefix(l, "ScaleUp:") && strings.Contains(l, "Backoff") {
			out = append(out, oneLine(l, 200))
		}
	}
	return out
}

// cloudEventHints explains why no node is added for unschedulable pods,
// from the events cluster-autoscaler and Karpenter write on them, and
// cloud volume attach and mount errors.
func (d *Deps) cloudEventHints(ctx context.Context, r *report, ns string, pods []corev1.Pod) {
	pending, all := map[string]bool{}, map[string]bool{}
	for i := range pods {
		all[pods[i].Name] = true
		if pods[i].Spec.NodeName == "" && pods[i].Status.Phase == corev1.PodPending {
			pending[pods[i].Name] = true
		}
	}
	if len(all) == 0 {
		return
	}
	list, err := d.Clients.Typed.CoreV1().Events(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, e := range list.Items {
		if e.InvolvedObject.Kind != "Pod" || !all[e.InvolvedObject.Name] {
			continue
		}
		var text string
		switch {
		case e.Reason == "FailedAttachVolume" || e.Reason == "FailedMount":
			hint := volumeHint(e.Message)
			if hint == "" {
				continue
			}
			text = fmt.Sprintf("Volume of pod %s cannot be attached or mounted: %s", e.InvolvedObject.Name, hint)
		case !pending[e.InvolvedObject.Name]:
			continue
		case e.Reason == "NotTriggerScaleUp":
			text = "cluster-autoscaler will not add a node: " + oneLine(e.Message, 300)
		case e.Reason == "TriggeredScaleUp":
			text = "cluster-autoscaler is adding a node: " + oneLine(e.Message, 200)
		case e.Source.Component == "karpenter" || strings.Contains(e.Message, "nodepool"):
			if e.Type != corev1.EventTypeWarning {
				continue
			}
			text = "Karpenter cannot provision a node: " + oneLine(e.Message, 300)
		default:
			continue
		}
		if seen[text] {
			continue
		}
		seen[text] = true
		sev := sevError
		if e.Reason == "TriggeredScaleUp" {
			sev = sevInfo
		}
		r.add(sev, "%s", text)
	}
}

// --- Scheduling messages ---------------------------------------------------

// schedulingHint adds cloud-specific advice to a FailedScheduling message.
func schedulingHint(msg string) string {
	switch {
	case strings.Contains(msg, "volume node affinity conflict"):
		return " The pod's PersistentVolume lives in another zone than the nodes with room: zonal disks (EBS, Azure Disk, " +
			"Persistent Disk) cannot move. Add capacity in that zone, or use a StorageClass with volumeBindingMode WaitForFirstConsumer for new volumes."
	case strings.Contains(msg, "max volume count") || strings.Contains(msg, "exceed max volume count"):
		return " The nodes reached their limit of attached volumes (it depends on the instance type); larger instances or fewer volumes per node help."
	}
	return ""
}

// volumeHint explains cloud volume errors from FailedAttachVolume and
// FailedMount events.
func volumeHint(msg string) string {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "unauthorizedoperation") || strings.Contains(m, "accessdenied") || strings.Contains(m, "authorizationfailed"):
		return "the CSI driver's cloud identity may not attach the disk (IAM role or managed identity of the driver)"
	case strings.Contains(m, "already attached") || strings.Contains(m, "multi-attach") || strings.Contains(m, "volumeinuse"):
		return "the disk is still attached to another node; it detaches after that node's pod is gone (minutes after a node failure)"
	case strings.Contains(m, "not found") && (strings.Contains(m, "vol-") || strings.Contains(m, "disk")):
		return "the cloud disk does not exist any more; the PersistentVolume points to a deleted disk"
	case strings.Contains(m, "zone") && strings.Contains(m, "attach"):
		return "the disk and the node are in different zones"
	}
	return ""
}

// --- LoadBalancer Services ---------------------------------------------------

func (d *Deps) checkLoadBalancer(r *report, svc *corev1.Service) string {
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return ""
	}
	var addrs []string
	for _, in := range svc.Status.LoadBalancer.Ingress {
		addrs = append(addrs, orDefault(in.Hostname, in.IP))
	}
	class := "default cloud controller"
	if svc.Spec.LoadBalancerClass != nil {
		class = *svc.Spec.LoadBalancerClass
	}
	line := fmt.Sprintf("load balancer (%s): %s", class, orDefault(strings.Join(addrs, ", "), "no address"))
	age := d.now().Sub(svc.CreationTimestamp.Time)
	if len(addrs) == 0 && age > 3*time.Minute {
		r.add(sevError, "LoadBalancer Service has no address after %s: the load balancer controller (%s) could not create it. "+
			"Look for SyncLoadBalancerFailed, FailedBuildModel or FailedDeployModel events: missing subnet tags, quota, "+
			"or annotations the controller rejects. Clusters without a cloud controller (kind, bare metal without MetalLB) never assign one",
			short(age), class)
	}
	for k, v := range svc.Annotations {
		if strings.HasPrefix(k, "service.beta.kubernetes.io/aws-load-balancer-scheme") ||
			strings.HasPrefix(k, "service.beta.kubernetes.io/azure-load-balancer-internal") ||
			k == "networking.gke.io/load-balancer-type" {
			line += fmt.Sprintf(", %s=%s", k[strings.LastIndex(k, "/")+1:], v)
		}
	}
	return line
}

// --- Workload identity -------------------------------------------------------

// checkWorkloadIdentity compares the cloud identity a ServiceAccount asks
// for with what the pods actually got from the identity webhooks.
func (d *Deps) checkWorkloadIdentity(ctx context.Context, r *report, sa *corev1.ServiceAccount, tpl *corev1.PodTemplateSpec, pods []corev1.Pod) []string {
	if sa == nil {
		return nil
	}
	hasEnv := func(name string) (all, some bool) {
		all = len(pods) > 0
		for i := range pods {
			found := false
			for _, c := range pods[i].Spec.Containers {
				for _, e := range c.Env {
					found = found || e.Name == name
				}
			}
			all = all && found
			some = some || found
		}
		return all, some
	}
	var lines []string
	if role := sa.Annotations["eks.amazonaws.com/role-arn"]; role != "" {
		lines = append(lines, fmt.Sprintf("AWS IAM role (IRSA) %s", role))
		if all, _ := hasEnv("AWS_ROLE_ARN"); len(pods) > 0 && !all {
			r.add(sevWarning, "ServiceAccount %s has the IAM role annotation, but not every pod got AWS_ROLE_ARN from the EKS pod identity "+
				"webhook: pods created before the annotation keep the node's role; restart them", sa.Name)
		}
	}
	if _, some := hasEnv("AWS_CONTAINER_CREDENTIALS_FULL_URI"); some {
		lines = append(lines, "EKS Pod Identity: credentials from the Pod Identity Agent (the association itself is in the EKS API, not in Kubernetes)")
	}
	if id := sa.Annotations["azure.workload.identity/client-id"]; id != "" {
		lines = append(lines, "Azure workload identity, client ID "+id)
		if tpl != nil && tpl.Labels["azure.workload.identity/use"] != "true" {
			r.add(sevError, "ServiceAccount %s has an Azure workload identity, but the pod template lacks the label "+
				"azure.workload.identity/use: \"true\": the webhook does not inject the token and Azure SDKs fail to authenticate", sa.Name)
		} else if all, _ := hasEnv("AZURE_FEDERATED_TOKEN_FILE"); len(pods) > 0 && !all {
			r.add(sevWarning, "Not every pod got AZURE_FEDERATED_TOKEN_FILE from the Azure workload identity webhook: "+
				"pods created before the label or annotation need a restart, or the webhook is not running")
		}
	}
	if gsa := sa.Annotations["iam.gke.io/gcp-service-account"]; gsa != "" {
		lines = append(lines, "GKE workload identity as "+gsa)
		for i := range pods {
			node := pods[i].Spec.NodeName
			if node == "" {
				continue
			}
			n, err := d.Clients.Typed.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
			if err == nil && n.Labels["iam.gke.io/gke-metadata-server-enabled"] != "true" {
				r.add(sevError, "Pod %s runs on node %s without the GKE metadata server: workload identity is not enabled for that "+
					"node pool, so the pod gets the node's service account", pods[i].Name, node)
				break
			}
		}
	}
	return lines
}
