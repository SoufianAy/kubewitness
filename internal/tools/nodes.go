package tools

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type nodeCapacityIn struct {
	Name       string `json:"name,omitempty" jsonschema:"only this node; empty shows every node"`
	CheckDrain bool   `json:"checkDrain,omitempty" jsonschema:"assess blockers for draining the named node, without eviction"`
	Namespace  string `json:"namespace,omitempty" jsonschema:"namespace to assess for checkDrain; required under a configured scope"`
}

var nodeMetricsGVR = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"}

// usage is CPU in millicores and memory in bytes.
type usage struct{ cpu, mem int64 }

func registerNodeCapacity(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "node_capacity",
		Description: "Show for each node how much CPU, memory and pod capacity is allocatable, how much running pods request, " +
			"what is left for new pods, live usage from metrics-server when installed, plus taints, pressure conditions and " +
			"cordoning, grouped into node pools (EKS node groups, AKS and GKE node pools, Karpenter NodePools) with instance types, " +
			"zones and spot capacity. Also lists pods that cannot be scheduled with what they request. Use it for Pending pods " +
			"(Insufficient cpu/memory, taints) and for capacity questions.",
		Annotations: readOnly("Node capacity"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in nodeCapacityIn) (*mcp.CallToolResult, any, error) {
		if in.CheckDrain {
			r, err := d.drainEvidence(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			return d.text(r.String()), nil, nil
		}
		core := d.Clients.Typed.CoreV1()
		var nodes []corev1.Node
		if in.Name != "" {
			n, err := core.Nodes().Get(ctx, in.Name, metav1.GetOptions{})
			if err != nil {
				return nil, nil, explain(err)
			}
			nodes = []corev1.Node{*n}
		} else {
			list, err := core.Nodes().List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, nil, explain(err)
			}
			nodes = list.Items
		}
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })

		var b strings.Builder
		requested, pending, podNote := d.podRequestsByNode(ctx)
		used, usageNote := d.nodeUsage(ctx)

		tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		header := "NODE\tSTATUS\tCPU REQ/ALLOC\tCPU FREE\tMEM REQ/ALLOC\tMEM FREE\tPODS"
		if used != nil {
			header += "\tCPU USED\tMEM USED"
		}
		fmt.Fprintln(tw, header)
		var notes []string
		for i := range nodes {
			n := &nodes[i]
			alloc := n.Status.Allocatable
			acpu, amem := alloc.Cpu().MilliValue(), alloc.Memory().Value()
			req := requested[n.Name]
			row := fmt.Sprintf("%s\t%s", n.Name, nodeStatus(n))
			if requested != nil {
				row += fmt.Sprintf("\t%s/%s (%s)\t%s\t%s/%s (%s)\t%s\t%d/%d",
					cpuString(req.cpu), cpuString(acpu), percent(req.cpu, acpu), cpuString(acpu-req.cpu),
					memString(req.mem), memString(amem), percent(req.mem, amem), memString(amem-req.mem),
					req.pods, alloc.Pods().Value())
			} else {
				row += fmt.Sprintf("\t?/%s\t?\t?/%s\t?\t?/%d", cpuString(acpu), memString(amem), alloc.Pods().Value())
			}
			if used != nil {
				if u, ok := used[n.Name]; ok {
					row += fmt.Sprintf("\t%s (%s)\t%s (%s)", cpuString(u.cpu), percent(u.cpu, acpu), memString(u.mem), percent(u.mem, amem))
				} else {
					row += "\t-\t-"
				}
			}
			fmt.Fprintln(tw, row)
			notes = append(notes, nodeNotes(n)...)
		}
		_ = tw.Flush()

		if pools := nodePoolLines(nodes); len(pools) > 0 {
			b.WriteString("\nNode pools:\n")
			for _, l := range pools {
				b.WriteString("  " + l + "\n")
			}
		}
		if len(notes) > 0 {
			b.WriteString("\nTaints and conditions:\n")
			for _, l := range notes {
				b.WriteString("  " + l + "\n")
			}
		}
		if len(pending) > 0 {
			b.WriteString("\nPods that cannot be scheduled:\n")
			for i, l := range pending {
				if i == 15 {
					fmt.Fprintf(&b, "  (%d more)\n", len(pending)-15)
					break
				}
				b.WriteString("  " + l + "\n")
			}
		}
		for _, note := range []string{podNote, usageNote} {
			if note != "" {
				b.WriteString("\n" + note + "\n")
			}
		}
		b.WriteString("\nRequests count all pods that are not finished. A pod fits on a node only if its requests fit into FREE " +
			"and it tolerates the node's NoSchedule taints.\n")
		return d.text(b.String()), nil, nil
	})
}

type nodeRequests struct {
	cpu, mem int64
	pods     int
}

// podRequestsByNode sums the requests of unfinished pods per node and
// collects unschedulable pods. It needs every namespace, so it is skipped
// when kubewitness is scoped to namespaces.
func (d *Deps) podRequestsByNode(ctx context.Context) (map[string]nodeRequests, []string, string) {
	if d.Policy.Scoped() {
		return nil, nil, "Requests per node are not shown: kubewitness is scoped to namespaces and summing requests needs pods from every namespace."
	}
	list, err := d.Clients.Typed.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: "status.phase!=Succeeded,status.phase!=Failed",
	})
	if err != nil {
		return nil, nil, "Requests per node are not shown: listing pods in all namespaces failed (" + shortErr(err) + ")."
	}
	out := map[string]nodeRequests{}
	var pending []string
	for i := range list.Items {
		p := &list.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		cpu, mem := podRequests(&p.Spec)
		if p.Spec.NodeName == "" {
			for _, c := range p.Status.Conditions {
				if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
					pending = append(pending, fmt.Sprintf("%s/%s requests cpu %s, memory %s: %s",
						p.Namespace, p.Name, cpuString(cpu), memString(mem), oneLine(c.Message, 250)))
				}
			}
			continue
		}
		r := out[p.Spec.NodeName]
		r.cpu += cpu
		r.mem += mem
		r.pods++
		out[p.Spec.NodeName] = r
	}
	sort.Strings(pending)
	return out, pending, ""
}

// podRequests follows the scheduler's rule: the larger of the sum of app
// containers (plus restartable sidecar init containers) and the largest
// regular init container, plus pod overhead.
func podRequests(spec *corev1.PodSpec) (cpu, mem int64) {
	for _, c := range spec.Containers {
		cpu += c.Resources.Requests.Cpu().MilliValue()
		mem += c.Resources.Requests.Memory().Value()
	}
	var initCPU, initMem int64
	for _, c := range spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			cpu += c.Resources.Requests.Cpu().MilliValue()
			mem += c.Resources.Requests.Memory().Value()
			continue
		}
		initCPU = max(initCPU, c.Resources.Requests.Cpu().MilliValue())
		initMem = max(initMem, c.Resources.Requests.Memory().Value())
	}
	cpu, mem = max(cpu, initCPU), max(mem, initMem)
	if o := spec.Overhead; o != nil {
		cpu += o.Cpu().MilliValue()
		mem += o.Memory().Value()
	}
	return cpu, mem
}

// nodeUsage reads live usage from metrics-server. Missing metrics are not an
// error: many clusters do not run metrics-server.
func (d *Deps) nodeUsage(ctx context.Context) (map[string]usage, string) {
	list, err := d.Clients.Dynamic.Resource(nodeMetricsGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, "Live usage is not shown: the metrics API is not available (" + shortErr(err) + "); install metrics-server for it."
	}
	out := map[string]usage{}
	for _, item := range list.Items {
		cpuStr, _, _ := unstructured.NestedString(item.Object, "usage", "cpu")
		memStr, _, _ := unstructured.NestedString(item.Object, "usage", "memory")
		cpuQ, err1 := resource.ParseQuantity(cpuStr)
		memQ, err2 := resource.ParseQuantity(memStr)
		if err1 != nil || err2 != nil {
			continue
		}
		out[item.GetName()] = usage{cpu: cpuQ.MilliValue(), mem: memQ.Value()}
	}
	return out, ""
}

func nodeStatus(n *corev1.Node) string {
	s := "NotReady"
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			s = "Ready"
		}
	}
	if n.Spec.Unschedulable {
		s += ",SchedulingDisabled"
	}
	return s
}

func nodeNotes(n *corev1.Node) []string {
	var notes []string
	for _, t := range n.Spec.Taints {
		v := t.Key
		if t.Value != "" {
			v += "=" + t.Value
		}
		notes = append(notes, fmt.Sprintf("%s: taint %s:%s", n.Name, v, t.Effect))
	}
	for _, c := range n.Status.Conditions {
		switch {
		case c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue:
			notes = append(notes, fmt.Sprintf("%s: not Ready (%s) %s", n.Name, c.Reason, oneLine(c.Message, 200)))
		case c.Type != corev1.NodeReady && c.Status == corev1.ConditionTrue:
			notes = append(notes, fmt.Sprintf("%s: %s (%s) %s", n.Name, c.Type, c.Reason, oneLine(c.Message, 200)))
		}
	}
	return notes
}

func cpuString(m int64) string {
	if m < 0 {
		return "-" + cpuString(-m)
	}
	if m < 1000 {
		return fmt.Sprintf("%dm", m)
	}
	return strconv.FormatFloat(float64(m)/1000, 'f', -1, 64)
}

func memString(b int64) string {
	if b < 0 {
		return "-" + memString(-b)
	}
	const mi, gi = 1 << 20, 1 << 30
	switch {
	case b >= 10*gi:
		return fmt.Sprintf("%dGi", b/gi)
	case b >= gi:
		return fmt.Sprintf("%.1fGi", float64(b)/gi)
	default:
		return fmt.Sprintf("%dMi", b/mi)
	}
}

func percent(part, whole int64) string {
	if whole <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d%%", part*100/whole)
}
