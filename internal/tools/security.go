package tools

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// ToolsetSecurity holds security posture checks.
const ToolsetSecurity = "security"

type securityFindingsIn struct {
	Namespace     string `json:"namespace,omitempty" jsonschema:"namespace to check; empty means all namespaces in scope"`
	IncludeSystem bool   `json:"includeSystem,omitempty" jsonschema:"also check kube-* namespaces, where privileged system pods are expected"`
	MinSeverity   string `json:"minSeverity,omitempty" jsonschema:"error, warning (default) or info"`
}

// securityCheck is one rule with the workloads that break it.
type securityCheck struct {
	sev    severity
	title  string
	advice string
	hits   map[string]bool // "Kind ns/name (container c)"
}

// sensitiveHostPaths give a container control over the node.
var sensitiveHostPaths = []string{"/", "/etc", "/proc", "/sys", "/root", "/home", "/var/lib/kubelet", "/var/run", "/run",
	"/var/run/docker.sock", "/var/run/containerd/containerd.sock", "/run/containerd/containerd.sock", "/var/run/crio/crio.sock"}

// dangerousCapabilities allow escaping or controlling the node.
var dangerousCapabilities = []string{"ALL", "SYS_ADMIN", "NET_ADMIN", "SYS_PTRACE", "SYS_MODULE", "DAC_READ_SEARCH", "BPF", "PERFMON", "NET_RAW", "SYS_RAWIO"}

func registerSecurityFindings(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "security_findings",
		Description: "Check the running workloads of a namespace or the cluster for risky settings and report them grouped by rule, " +
			"most severe first: privileged containers, host namespaces and sensitive hostPath mounts, dangerous capabilities, " +
			"containers running as root, privilege escalation, missing memory limits or requests, mutable image tags (:latest), " +
			"writable root filesystems, and namespaces without Pod Security admission. Findings only; nothing is changed.",
		Annotations: readOnly("Security findings"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in securityFindingsIn) (*mcp.CallToolResult, any, error) {
		namespaces, scope, err := d.triageNamespaces(ctx, in.Namespace)
		if err != nil {
			return nil, nil, err
		}
		minSev := sevWarning
		switch in.MinSeverity {
		case "", "warning":
		case "error":
			minSev = sevError
		case "info":
			minSev = sevInfo
		default:
			return nil, nil, fmt.Errorf("minSeverity %q: want error, warning or info", in.MinSeverity)
		}
		checks := newSecurityChecks()
		podsChecked, skippedSystem := 0, 0
		var notes []string
		owners := map[types.UID]workloadRef{}
		for _, ns := range namespaces {
			d.resolveOwners(ctx, ns, owners)
			pods, err := d.Clients.Typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
			if err != nil {
				notes = append(notes, fmt.Sprintf("pods in %s: %s", orDefault(ns, "all namespaces"), oneLine(explain(err).Error(), 120)))
				continue
			}
			for i := range pods.Items {
				p := &pods.Items[i]
				if !in.IncludeSystem && strings.HasPrefix(p.Namespace, "kube-") {
					skippedSystem++
					continue
				}
				if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
					continue
				}
				podsChecked++
				checkPodSecurity(checks, ownerOf(p, owners), p)
			}
		}
		d.checkPodSecurityAdmission(ctx, checks, namespaces, in.IncludeSystem)

		var b strings.Builder
		fmt.Fprintf(&b, "Security findings for %s: %d pods checked", scope, podsChecked)
		if skippedSystem > 0 {
			fmt.Fprintf(&b, " (%d pods in kube-* namespaces skipped; includeSystem=true checks them)", skippedSystem)
		}
		b.WriteString("\n")
		list := make([]*securityCheck, 0, len(checks))
		for _, c := range checks {
			if len(c.hits) > 0 && c.sev >= minSev {
				list = append(list, c)
			}
		}
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].sev != list[j].sev {
				return list[i].sev > list[j].sev
			}
			return len(list[i].hits) > len(list[j].hits)
		})
		if len(list) == 0 {
			fmt.Fprintf(&b, "\nNo findings at severity %s or above.\n", minSev)
		}
		for _, c := range list {
			hits := sortedKeys(c.hits)
			fmt.Fprintf(&b, "\n[%s] %s (%d):\n", c.sev, c.title, len(hits))
			for i, h := range hits {
				if i == 10 {
					fmt.Fprintf(&b, "  ... and %d more\n", len(hits)-10)
					break
				}
				fmt.Fprintf(&b, "  - %s\n", h)
			}
			fmt.Fprintf(&b, "  fix: %s\n", c.advice)
		}
		for _, n := range notes {
			b.WriteString("note: " + n + "\n")
		}
		return d.text(b.String()), nil, nil
	})
}

func newSecurityChecks() map[string]*securityCheck {
	c := func(sev severity, title, advice string) *securityCheck {
		return &securityCheck{sev: sev, title: title, advice: advice, hits: map[string]bool{}}
	}
	return map[string]*securityCheck{
		"privileged":     c(sevError, "Privileged containers", "drop privileged: true; grant only the capabilities the process needs"),
		"hostns":         c(sevError, "Host PID or IPC namespace", "remove hostPID and hostIPC: they expose every process of the node"),
		"hostpath":       c(sevError, "Sensitive hostPath mounts (node filesystem, container runtime socket)", "use a volume type other than hostPath; a runtime socket is root on the node"),
		"caps":           c(sevError, "Dangerous added capabilities", "drop the capability or replace it with a narrower one; never add ALL or SYS_ADMIN"),
		"hostnet":        c(sevWarning, "Host network", "remove hostNetwork unless the pod is a node agent; it bypasses NetworkPolicies"),
		"root":           c(sevWarning, "Containers running as root (runAsUser 0)", "set runAsNonRoot: true and a non-zero runAsUser"),
		"nolimit":        c(sevWarning, "No memory limit", "set resources.limits.memory: without it one container can exhaust the node"),
		"latest":         c(sevWarning, "Mutable image tags (:latest or no tag)", "pin a version tag or a digest so rollouts are reproducible"),
		"otherhost":      c(sevWarning, "Other hostPath mounts", "prefer emptyDir, a PVC or a projected volume"),
		"maybe-root":     c(sevInfo, "Containers that may run as root (no runAsNonRoot, no runAsUser)", "set runAsNonRoot: true; the image decides today"),
		"escalation":     c(sevInfo, "Privilege escalation not disabled", "set allowPrivilegeEscalation: false"),
		"noreq":          c(sevInfo, "No CPU or memory requests", "set requests so the scheduler can place the pod and evictions are fair"),
		"rwroot":         c(sevInfo, "Writable root filesystem", "set readOnlyRootFilesystem: true and mount emptyDir for paths that need writes"),
		"pss-missing":    c(sevInfo, "Namespaces without Pod Security admission (no pod-security.kubernetes.io/enforce label)", "label the namespace with enforce: restricted or baseline"),
		"pss-privileged": c(sevWarning, "Namespaces that enforce the privileged Pod Security level", "use baseline or restricted unless the namespace hosts node agents"),
	}
}

// resolveOwners maps ReplicaSets to Deployments and Jobs to CronJobs.
func (d *Deps) resolveOwners(ctx context.Context, ns string, owners map[types.UID]workloadRef) {
	if rs, err := d.Clients.Typed.AppsV1().ReplicaSets(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range rs.Items {
			r := &rs.Items[i]
			owners[r.UID] = controllerOf(r.Namespace, r.OwnerReferences, workloadRef{"ReplicaSet", r.Namespace, r.Name})
		}
	}
	if jobs, err := d.Clients.Typed.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range jobs.Items {
			j := &jobs.Items[i]
			owners[j.UID] = controllerOf(j.Namespace, j.OwnerReferences, workloadRef{"Job", j.Namespace, j.Name})
		}
	}
}

func ownerOf(p *corev1.Pod, owners map[types.UID]workloadRef) workloadRef {
	for _, o := range p.OwnerReferences {
		if o.Controller == nil || !*o.Controller {
			continue
		}
		if ref, ok := owners[o.UID]; ok {
			return ref
		}
		return workloadRef{o.Kind, p.Namespace, o.Name}
	}
	return workloadRef{"Pod", p.Namespace, p.Name}
}

func checkPodSecurity(checks map[string]*securityCheck, ref workloadRef, p *corev1.Pod) {
	w := ref.String()
	spec := &p.Spec
	hit := func(key, container string) {
		if container == "" {
			checks[key].hits[w] = true
			return
		}
		checks[key].hits[w+" (container "+container+")"] = true
	}
	if spec.HostPID || spec.HostIPC {
		hit("hostns", "")
	}
	if spec.HostNetwork {
		hit("hostnet", "")
	}
	for _, v := range spec.Volumes {
		if v.HostPath == nil {
			continue
		}
		path := strings.TrimSuffix(v.HostPath.Path, "/")
		if path == "" {
			path = "/"
		}
		if slices.Contains(sensitiveHostPaths, path) || strings.HasSuffix(path, ".sock") {
			checks["hostpath"].hits[fmt.Sprintf("%s (%s)", w, v.HostPath.Path)] = true
		} else {
			checks["otherhost"].hits[fmt.Sprintf("%s (%s)", w, v.HostPath.Path)] = true
		}
	}
	podSC := spec.SecurityContext
	if podSC == nil {
		podSC = &corev1.PodSecurityContext{}
	}
	containers := append(slices.Clone(spec.InitContainers), spec.Containers...)
	for i := range containers {
		c := &containers[i]
		sc := c.SecurityContext
		if sc == nil {
			sc = &corev1.SecurityContext{}
		}
		if sc.Privileged != nil && *sc.Privileged {
			hit("privileged", c.Name)
		}
		if sc.Capabilities != nil {
			var bad []string
			for _, capability := range sc.Capabilities.Add {
				if slices.Contains(dangerousCapabilities, strings.TrimPrefix(strings.ToUpper(string(capability)), "CAP_")) {
					bad = append(bad, string(capability))
				}
			}
			if len(bad) > 0 {
				checks["caps"].hits[fmt.Sprintf("%s (container %s: %s)", w, c.Name, strings.Join(bad, ", "))] = true
			}
		}
		user := sc.RunAsUser
		if user == nil {
			user = podSC.RunAsUser
		}
		nonRoot := sc.RunAsNonRoot
		if nonRoot == nil {
			nonRoot = podSC.RunAsNonRoot
		}
		switch {
		case user != nil && *user == 0:
			hit("root", c.Name)
		case user == nil && (nonRoot == nil || !*nonRoot):
			hit("maybe-root", c.Name)
		}
		if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
			if sc.Privileged == nil || !*sc.Privileged {
				hit("escalation", c.Name)
			}
		}
		if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
			hit("rwroot", c.Name)
		}
		if _, ok := c.Resources.Limits[corev1.ResourceMemory]; !ok {
			hit("nolimit", c.Name)
		}
		_, cpu := c.Resources.Requests[corev1.ResourceCPU]
		_, mem := c.Resources.Requests[corev1.ResourceMemory]
		if !cpu || !mem {
			hit("noreq", c.Name)
		}
		if mutableTag(c.Image) {
			checks["latest"].hits[fmt.Sprintf("%s (container %s: %s)", w, c.Name, c.Image)] = true
		}
	}
}

// mutableTag reports images without a digest whose tag is missing or latest.
func mutableTag(image string) bool {
	if image == "" || strings.Contains(image, "@sha256:") {
		return false
	}
	name := image[strings.LastIndex(image, "/")+1:]
	tag := ""
	if i := strings.LastIndex(name, ":"); i >= 0 {
		tag = name[i+1:]
	}
	return tag == "" || tag == "latest"
}

func (d *Deps) checkPodSecurityAdmission(ctx context.Context, checks map[string]*securityCheck, namespaces []string, includeSystem bool) {
	var list []corev1.Namespace
	if len(namespaces) == 1 && namespaces[0] == "" {
		all, err := d.Clients.Typed.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
		if err != nil {
			return
		}
		list = all.Items
	} else {
		for _, n := range namespaces {
			ns, err := d.Clients.Typed.CoreV1().Namespaces().Get(ctx, n, metav1.GetOptions{})
			if err == nil {
				list = append(list, *ns)
			}
		}
	}
	for _, ns := range list {
		if !includeSystem && strings.HasPrefix(ns.Name, "kube-") {
			continue
		}
		switch ns.Labels["pod-security.kubernetes.io/enforce"] {
		case "":
			checks["pss-missing"].hits[ns.Name] = true
		case "privileged":
			checks["pss-privileged"].hits[ns.Name] = true
		}
	}
}
