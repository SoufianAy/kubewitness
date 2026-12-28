package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ToolsetGitOps reads Argo CD and Flux objects.
const ToolsetGitOps = "gitops"

type gitopsStatusIn struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"only objects that deploy into this namespace (Argo CD destination, Flux target namespace) or live in it"`
	Name      string `json:"name,omitempty" jsonschema:"only the Application, Kustomization or HelmRelease with this name"`
	All       bool   `json:"all,omitempty" jsonschema:"also list healthy objects; default only problems"`
}

type gitopsItem struct {
	sev      severity
	kind     string
	ns, name string
	headline string
	details  []string
}

func registerGitOpsStatus(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "gitops_status",
		Description: "Sync and health of Argo CD Applications and Flux Kustomizations, HelmReleases and sources, read from their " +
			"Kubernetes resources: what is out of sync, degraded, failing to sync or suspended, with the controller's error " +
			"message, the revision, the out-of-sync or unhealthy resources and the last sync result. Problems only by default.",
		Annotations: readOnly("GitOps status"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in gitopsStatusIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace != "" {
			if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
				return nil, nil, err
			}
		}
		var items []*gitopsItem
		var summary, notes []string
		now := d.now()
		for _, src := range gitopsSources {
			list, err := d.listKind(ctx, src.gk)
			switch {
			case errors.Is(err, errNotInstalled):
				continue
			case err != nil:
				notes = append(notes, fmt.Sprintf("%s: %s", src.gk.Kind, oneLine(explain(err).Error(), 140)))
				continue
			}
			total, problems := 0, 0
			for i := range list {
				u := &list[i]
				if in.Name != "" && u.GetName() != in.Name {
					continue
				}
				item := src.analyze(u, now)
				if !d.gitopsInScope(u, in.Namespace) {
					continue
				}
				total++
				if item.sev > sevInfo {
					problems++
				}
				if item.sev > sevInfo || in.All {
					items = append(items, item)
				}
			}
			summary = append(summary, fmt.Sprintf("%s %s (%d with problems)", plural(total, src.gk.Kind), src.tool, problems))
		}
		var b strings.Builder
		switch {
		case len(summary) == 0 && len(notes) > 0:
			b.WriteString("GitOps objects exist but cannot be read; grant get/list on them (see deploy/rbac/clusterrole.yaml).\n")
		case len(summary) == 0:
			b.WriteString("Neither Argo CD nor Flux is installed (no Application, Kustomization or HelmRelease CRD).\n")
		default:
			b.WriteString("GitOps: " + strings.Join(summary, ", ") + "\n")
		}
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].sev != items[j].sev {
				return items[i].sev > items[j].sev
			}
			return items[i].kind+items[i].ns+items[i].name < items[j].kind+items[j].ns+items[j].name
		})
		if len(items) == 0 && len(summary) > 0 {
			b.WriteString("\nNo problems.\n")
		}
		for _, it := range items {
			fmt.Fprintf(&b, "\n[%s] %s %s/%s: %s\n", it.sev, it.kind, it.ns, it.name, it.headline)
			for _, l := range it.details {
				b.WriteString("  " + l + "\n")
			}
		}
		for _, n := range notes {
			b.WriteString("note: " + n + "\n")
		}
		return d.text(b.String()), nil, nil
	})
}

const maxKindObjects = 2000

var errNotInstalled = fmt.Errorf("not installed")

// listKind lists all objects of a kind, or errNotInstalled when the
// cluster does not serve it.
func (d *Deps) listKind(ctx context.Context, gk schema.GroupKind) ([]unstructured.Unstructured, error) {
	return d.listKindInNamespace(ctx, gk, "")
}

func (d *Deps) listKindInNamespace(ctx context.Context, gk schema.GroupKind, ns string) ([]unstructured.Unstructured, error) {
	m, err := d.Clients.Mapper.RESTMapping(gk)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return nil, errNotInstalled
		}
		return nil, err
	}
	var out []unstructured.Unstructured
	opts := metav1.ListOptions{Limit: 500}
	for {
		list, err := d.Clients.Dynamic.Resource(m.Resource).Namespace(ns).List(ctx, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, list.Items...)
		if list.GetContinue() == "" || len(out) >= maxKindObjects {
			return out, nil
		}
		opts.Continue = list.GetContinue()
	}
}

// gitopsInScope keeps objects that live in or deploy into the requested
// namespace, and under a namespace scope only those that touch it.
func (d *Deps) gitopsInScope(u *unstructured.Unstructured, ns string) bool {
	targets := []string{u.GetNamespace()}
	for _, path := range [][]string{{"spec", "destination", "namespace"}, {"spec", "targetNamespace"}} {
		if v, _, _ := unstructured.NestedString(u.Object, path...); v != "" {
			targets = append(targets, v)
		}
	}
	match := func(ok func(string) bool) bool {
		for _, t := range targets {
			if ok(t) {
				return true
			}
		}
		return false
	}
	if ns != "" && !match(func(t string) bool { return t == ns }) {
		return false
	}
	return !d.Policy.Scoped() || match(func(t string) bool { return d.Policy.CheckNamespace(t) == nil })
}

type gitopsSource struct {
	gk      schema.GroupKind
	tool    string
	analyze func(u *unstructured.Unstructured, now time.Time) *gitopsItem
}

var gitopsSources = []gitopsSource{
	{schema.GroupKind{Group: "argoproj.io", Kind: "Application"}, "(Argo CD)", analyzeArgoApp},
	{schema.GroupKind{Group: "kustomize.toolkit.fluxcd.io", Kind: "Kustomization"}, "(Flux)", analyzeFlux},
	{schema.GroupKind{Group: "helm.toolkit.fluxcd.io", Kind: "HelmRelease"}, "(Flux)", analyzeFlux},
	{schema.GroupKind{Group: "source.toolkit.fluxcd.io", Kind: "GitRepository"}, "(Flux)", analyzeFlux},
	{schema.GroupKind{Group: "source.toolkit.fluxcd.io", Kind: "OCIRepository"}, "(Flux)", analyzeFlux},
	{schema.GroupKind{Group: "source.toolkit.fluxcd.io", Kind: "HelmRepository"}, "(Flux)", analyzeFlux},
}

func str(u *unstructured.Unstructured, path ...string) string {
	v, _, _ := unstructured.NestedString(u.Object, path...)
	return v
}

func analyzeArgoApp(u *unstructured.Unstructured, now time.Time) *gitopsItem {
	it := &gitopsItem{kind: "Application", ns: u.GetNamespace(), name: u.GetName()}
	sync := orDefault(str(u, "status", "sync", "status"), "Unknown")
	health := orDefault(str(u, "status", "health", "status"), "Unknown")
	it.headline = fmt.Sprintf("sync %s, health %s", sync, health)

	repo, rev, path := str(u, "spec", "source", "repoURL"), str(u, "spec", "source", "targetRevision"), str(u, "spec", "source", "path")
	if repo == "" {
		if sources, ok, _ := unstructured.NestedSlice(u.Object, "spec", "sources"); ok && len(sources) > 0 {
			if m, ok := sources[0].(map[string]any); ok {
				repo, _ = m["repoURL"].(string)
				rev, _ = m["targetRevision"].(string)
				path, _ = m["path"].(string)
				if len(sources) > 1 {
					path += fmt.Sprintf(" (+%d more sources)", len(sources)-1)
				}
			}
		}
	}
	src := fmt.Sprintf("source %s @ %s", repo, orDefault(rev, "HEAD"))
	if path != "" {
		src += ", path " + path
	}
	if r := str(u, "status", "sync", "revision"); r != "" {
		src += ", synced revision " + shortRev(r)
	}
	if dest := str(u, "spec", "destination", "namespace"); dest != "" {
		src += ", into namespace " + dest
	}
	if _, auto, _ := unstructured.NestedMap(u.Object, "spec", "syncPolicy", "automated"); auto {
		src += ", auto-sync"
	}
	it.details = append(it.details, src)

	switch health {
	case "Degraded", "Missing":
		it.sev = sevError
	case "Progressing", "Suspended", "Unknown":
		it.sev = sevWarning
	}
	if sync == "OutOfSync" || sync == "Unknown" {
		it.sev = max(it.sev, sevWarning)
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		typ, _ := m["type"].(string)
		msg, _ := m["message"].(string)
		if strings.HasSuffix(typ, "Error") || strings.HasSuffix(typ, "Warning") {
			sev := sevWarning
			if strings.HasSuffix(typ, "Error") {
				sev = sevError
			}
			it.sev = max(it.sev, sev)
			it.details = append(it.details, fmt.Sprintf("%s: %s", typ, oneLine(msg, 300)))
		}
	}
	if phase := str(u, "status", "operationState", "phase"); phase != "" {
		line := "last sync " + phase
		if t, err := time.Parse(time.RFC3339, str(u, "status", "operationState", "finishedAt")); err == nil {
			line += " " + age(now.Sub(t)) + " ago"
		}
		if msg := str(u, "status", "operationState", "message"); msg != "" && phase != "Succeeded" {
			line += ": " + oneLine(msg, 300)
		}
		if phase == "Failed" || phase == "Error" {
			it.sev = sevError
		}
		it.details = append(it.details, line)
	}
	resources, _, _ := unstructured.NestedSlice(u.Object, "status", "resources")
	var outOfSync, unhealthy []string
	for _, r := range resources {
		m, _ := r.(map[string]any)
		ref := fmt.Sprintf("%v %v", m["kind"], m["name"])
		if ns, _ := m["namespace"].(string); ns != "" {
			ref = fmt.Sprintf("%v %s/%v", m["kind"], ns, m["name"])
		}
		if s, _ := m["status"].(string); s == "OutOfSync" {
			outOfSync = append(outOfSync, ref)
		}
		if h, ok := m["health"].(map[string]any); ok {
			if hs, _ := h["status"].(string); hs == "Degraded" || hs == "Missing" {
				msg, _ := h["message"].(string)
				entry := ref + " " + hs
				if msg != "" {
					entry += " (" + oneLine(msg, 120) + ")"
				}
				unhealthy = append(unhealthy, entry)
			}
		}
	}
	if len(outOfSync) > 0 {
		it.details = append(it.details, "out of sync: "+joinLimited(outOfSync, 8))
	}
	if len(unhealthy) > 0 {
		it.details = append(it.details, "unhealthy: "+joinLimited(unhealthy, 5))
	}
	if it.sev > sevInfo && len(unhealthy) > 0 {
		it.details = append(it.details, "next: diagnose_workload for the unhealthy resources")
	}
	return it
}

func analyzeFlux(u *unstructured.Unstructured, now time.Time) *gitopsItem {
	it := &gitopsItem{kind: u.GetKind(), ns: u.GetNamespace(), name: u.GetName()}
	suspended, _, _ := unstructured.NestedBool(u.Object, "spec", "suspend")
	ready, reason, msg, since := "Unknown", "", "", time.Time{}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" {
			ready, _ = m["status"].(string)
			reason, _ = m["reason"].(string)
			msg, _ = m["message"].(string)
			if t, err := time.Parse(time.RFC3339, fmt.Sprint(m["lastTransitionTime"])); err == nil {
				since = t
			}
		}
	}
	it.headline = "Ready " + ready
	if reason != "" {
		it.headline += " (" + reason + ")"
	}
	if !since.IsZero() {
		it.headline += fmt.Sprintf(" for %s", age(now.Sub(since)))
	}
	switch {
	case suspended:
		it.sev = sevWarning
		it.headline += ", suspended: changes are not applied"
	case ready == "False":
		it.sev = sevError
	case ready == "Unknown":
		it.sev = sevWarning
	}
	if msg != "" && ready != "True" {
		it.details = append(it.details, oneLine(msg, 400))
	}
	applied, attempted := str(u, "status", "lastAppliedRevision"), str(u, "status", "lastAttemptedRevision")
	if applied == "" {
		applied = str(u, "status", "artifact", "revision")
	}
	if applied != "" {
		line := "applied revision " + shortRev(applied)
		if attempted != "" && attempted != applied {
			line += ", failing revision " + shortRev(attempted)
			it.sev = max(it.sev, sevWarning)
		}
		it.details = append(it.details, line)
	}
	if ref := str(u, "spec", "sourceRef", "name"); ref != "" {
		it.details = append(it.details, fmt.Sprintf("source %s %s", str(u, "spec", "sourceRef", "kind"), ref))
	}
	if url := str(u, "spec", "url"); url != "" {
		it.details = append(it.details, "url "+url)
	}
	return it
}

// shortRev shortens "main@sha1:0123456789abcdef..." and plain SHAs.
func shortRev(r string) string {
	if i := strings.LastIndex(r, ":"); i >= 0 && len(r)-i > 13 {
		return r[:i+13]
	}
	if len(r) == 40 {
		return r[:12]
	}
	return r
}
