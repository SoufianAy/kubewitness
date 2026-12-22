package tools

import (
	"slices"
	"testing"
)

func TestFilterDiscovered(t *testing.T) {
	selected := []string{"cluster_info", "search_logs", "gitops_status", "diagnose_certificate", "diagnose_mesh"}
	for _, tc := range []struct {
		name  string
		group string
		force []string
		add   []string
	}{
		{name: "no integrations"},
		{name: "Argo CD", group: "argoproj.io", add: []string{"gitops_status"}},
		{name: "Flux only", group: "source.toolkit.fluxcd.io", add: []string{"gitops_status"}},
		{name: "cert-manager", group: "cert-manager.io", add: []string{"diagnose_certificate"}},
		{name: "Istio", group: "security.istio.io", add: []string{"diagnose_mesh"}},
		{name: "explicit enable", force: []string{"diagnose_mesh", "get_trace"}, add: []string{"diagnose_mesh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := map[string]bool{tc.group: true}
			got := FilterDiscovered(selected, tc.force, groups)
			want := append([]string{"cluster_info", "search_logs"}, tc.add...)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
}
