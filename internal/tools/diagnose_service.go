package tools

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

type diagnoseServiceIn struct {
	Name            string `json:"name" jsonschema:"Service name, e.g. the host part of db.shop.svc or db:5432"`
	Namespace       string `json:"namespace" jsonschema:"namespace of the Service"`
	SourcePod       string `json:"sourcePod,omitempty" jsonschema:"pod to check for DNS configuration"`
	SourceNamespace string `json:"sourceNamespace,omitempty" jsonschema:"namespace of sourcePod, defaults to the Service namespace"`
}

func registerDiagnoseService(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "diagnose_service",
		Description: "Answer \"why can't anything connect to this Service?\" in one call: checks that the Service exists (and lists the " +
			"existing ones if not), which pods its selector matches and whether they are ready, its EndpointSlices, and whether its " +
			"targetPorts match the ports the pods declare. Maps potential impact on workloads, Services and routes in this namespace. " +
			"Use it when logs show connection refused, timeouts or DNS errors for an " +
			"in-cluster host name.",
		Annotations: readOnly("Diagnose service"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in diagnoseServiceIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace == "" || in.Name == "" {
			return nil, nil, fmt.Errorf("namespace and name are required")
		}
		if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
		if in.SourcePod != "" {
			if err := d.Policy.CheckNamespace(orDefault(in.SourceNamespace, in.Namespace)); err != nil {
				return nil, nil, err
			}
		}
		// Accept what an agent copies out of a connection string: db, db:5432, db.shop.svc.cluster.local.
		name := strings.SplitN(strings.SplitN(in.Name, ":", 2)[0], ".", 2)[0]
		if len(validation.IsDNS1123Label(name)) != 0 || len(validation.IsDNS1123Label(in.Namespace)) != 0 {
			return nil, nil, fmt.Errorf("invalid Service name or namespace")
		}
		r, err := d.serviceReport(ctx, in.Namespace, name, true)
		if err != nil {
			return nil, nil, explain(err)
		}
		d.dnsEvidence(ctx, r, in)
		return d.text(redact.Text(r.String())), nil, nil
	})
}

func (d *Deps) diagnoseService(ctx context.Context, ns, name string) (*report, error) {
	// diagnose_route checks each backend. Avoid a namespace scan per path.
	return d.serviceReport(ctx, ns, name, false)
}

func (d *Deps) serviceReport(ctx context.Context, ns, name string, includeImpact bool) (*report, error) {
	core := d.Clients.Typed.CoreV1()
	r := newReport()
	svc, err := core.Services(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		r.header = fmt.Sprintf("Service %s/%s: NOT FOUND", ns, name)
		existing := "none"
		if list, err := core.Services(ns).List(ctx, metav1.ListOptions{}); err != nil {
			r.notChecked = append(r.notChecked, "existing Services: "+shortErr(err))
			existing = "unknown"
		} else if len(list.Items) > 0 {
			var names []string
			for _, s := range list.Items {
				names = append(names, s.Name)
			}
			sort.Strings(names)
			existing = strings.Join(names, ", ")
		}
		r.add(sevError, "Service %s does not exist in namespace %s, so the name %s.%s.svc does not resolve. Existing Services: %s",
			name, ns, name, ns, existing)
		if includeImpact {
			d.reportImpact(ctx, r, ns, name, map[string]bool{})
		}
		return r, nil
	}
	if err != nil {
		return nil, err
	}

	state := "OK"
	spec := []string{fmt.Sprintf("type %s, clusterIP %s, ports %s, selector %s",
		svc.Spec.Type, orDefault(svc.Spec.ClusterIP, "none"), servicePorts(svc), orDefault(labels.Set(svc.Spec.Selector).String(), "none"))}
	if lb := d.checkLoadBalancer(r, svc); lb != "" {
		spec = append(spec, lb)
	}
	r.section("Spec", spec...)

	var pods []corev1.Pod
	switch {
	case svc.Spec.Type == corev1.ServiceTypeExternalName:
		r.add(sevInfo, "ExternalName Service: DNS returns a CNAME to %s; no pods or endpoints are involved", svc.Spec.ExternalName)
	case len(svc.Spec.Selector) == 0:
		r.add(sevInfo, "Service has no selector: its endpoints are managed by hand or by a controller, not by matching pods")
	default:
		list, err := core.Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: labels.Set(svc.Spec.Selector).String()})
		if err != nil {
			if !includeImpact {
				return nil, err
			}
			r.notChecked = append(r.notChecked, "matching pods: "+shortErr(err))
			state = "PARTIAL"
			break
		}
		pods = list.Items
		var lines []string
		readyPods := 0
		owners := map[string]bool{}
		for i := range pods {
			p := &pods[i]
			if podHealthy(p) {
				readyPods++
			}
			lines = append(lines, fmt.Sprintf("%s: %s", p.Name, podSummaryTyped(p)))
			for _, o := range p.OwnerReferences {
				if o.Controller != nil && *o.Controller {
					owners[o.Kind+" "+o.Name] = true
				}
			}
		}
		switch {
		case len(pods) == 0:
			state = "NO BACKENDS"
			r.add(sevError, "No pod matches the selector %s: check the labels of the pods that should serve this Service",
				labels.Set(svc.Spec.Selector).String())
		case readyPods == 0:
			state = "NO READY BACKENDS"
			r.add(sevError, "%d pods match the selector but none is ready (owned by %s): run diagnose_workload on the owner",
				len(pods), strings.Join(sortedKeys(owners), ", "))
		}
		r.section(fmt.Sprintf("Pods matching the selector (%d, %d ready)", len(pods), readyPods), lines...)
	}

	r.section("Endpoints", d.serviceEvidence(ctx, r, svc, pods)...)
	if includeImpact {
		d.reportImpact(ctx, r, ns, name, d.workloadImpact(ctx, r, ns, name, pods))
	}
	if lines, err := d.eventLines(ctx, ns, map[string]bool{"Service/" + name: true, "Endpoints/" + name: true}, 10); err == nil {
		r.section("Recent events", lines...)
	}
	if state == "OK" && r.hasErrors() {
		state = "PROBLEMS"
	}
	r.header = fmt.Sprintf("Service %s/%s: %s", ns, name, state)
	return r, nil
}
