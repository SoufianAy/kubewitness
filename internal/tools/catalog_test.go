package tools

import (
	"slices"
	"strings"
	"testing"
)

func TestCatalogMatchesToolNames(t *testing.T) {
	var names []string
	for _, c := range catalog {
		names = append(names, c.name)
		if !slices.Contains(ToolsetNames(), c.toolset) {
			t.Errorf("tool %s has unknown toolset %q", c.name, c.toolset)
		}
		if !strings.Contains(c.hint, c.name) {
			t.Errorf("hint of %s does not name the tool: %q", c.name, c.hint)
		}
	}
	if !slices.Equal(names, ToolNames()) {
		t.Errorf("catalog %v and toolNames %v differ", names, ToolNames())
	}
}

func TestSelectionResolve(t *testing.T) {
	all := ToolNames()
	tests := []struct {
		name string
		sel  Selection
		want []string
		err  string
	}{
		{name: "default is everything", want: all},
		{name: "core only", sel: Selection{Toolsets: []string{"core"}},
			want: []string{"cluster_info", "check_access", "list_resources", "get_resource", "list_events", "get_pod_logs"}},
		{name: "diagnose plus one tool", sel: Selection{Toolsets: []string{"diagnose"}, Enable: []string{"cluster_info"}},
			want: []string{"cluster_info", "cluster_triage", "diagnose_workload", "diagnose_service", "node_capacity", "get_rollout_history"}},
		{name: "disable wins over toolset and enable", sel: Selection{Toolsets: []string{"core"}, Enable: []string{"get_pod_logs"}, Disable: []string{"get_pod_logs"}},
			want: []string{"cluster_info", "check_access", "list_resources", "get_resource", "list_events"}},
		{name: "planned toolset", sel: Selection{Toolsets: []string{"metrics"}}, err: `toolset "metrics" is not available in this version`},
		{name: "unknown toolset", sel: Selection{Toolsets: []string{"cor"}}, err: `unknown toolset "cor"`},
		{name: "unknown tool", sel: Selection{Disable: []string{"get_pod_log"}}, err: `unknown tool "get_pod_log"`},
		{name: "nothing left", sel: Selection{Toolsets: []string{"core"}, Disable: []string{"cluster_info", "check_access", "list_resources", "get_resource", "list_events", "get_pod_logs"}},
			err: "disables every tool"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.sel.Resolve()
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("want error %q, got %v", tt.err, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
