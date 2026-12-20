package tools

import (
	"slices"
	"strings"
	"testing"
	"time"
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
		{name: "default is everything with a backend", want: all},
		{name: "default leaves out unconfigured backends", sel: Selection{Unavailable: map[string]string{"metrics": "backends.prometheus.url", "logs": "backends.loki.url", "traces": "backends.tempo.url"}},
			want: slices.DeleteFunc(slices.Clone(all), func(n string) bool {
				return slices.Contains([]string{"list_alerts", "workload_metrics", "query_metrics", "search_logs", "find_traces", "get_trace"}, n)
			})},
		{name: "scope leaves out free PromQL", sel: Selection{Scoped: true}, want: slices.DeleteFunc(slices.Clone(all), func(n string) bool { return n == "query_metrics" || n == "find_traces" || n == "get_trace" })},
		{name: "free PromQL named under a scope", sel: Selection{Scoped: true, Toolsets: []string{"metrics"}, Enable: []string{"query_metrics"}},
			want: []string{"list_alerts", "workload_metrics", "query_metrics"}},
		{name: "unconfigured toolset named", sel: Selection{Toolsets: []string{"metrics"}, Unavailable: map[string]string{"metrics": "backends.prometheus.url"}},
			err: `toolset "metrics" needs backends.prometheus.url`},
		{name: "unconfigured tool named", sel: Selection{Enable: []string{"query_metrics"}, Unavailable: map[string]string{"metrics": "backends.prometheus.url"}},
			err: `tool "query_metrics" needs backends.prometheus.url`},
		{name: "core only", sel: Selection{Toolsets: []string{"core"}},
			want: []string{"cluster_info", "check_access", "list_resources", "get_resource", "list_events", "get_pod_logs"}},
		{name: "diagnose plus one tool", sel: Selection{Toolsets: []string{"diagnose"}, Enable: []string{"cluster_info"}},
			want: []string{"cluster_info", "cluster_triage", "diagnose_workload", "diagnose_service", "node_capacity", "get_rollout_history", "log_patterns", "investigate"}},
		{name: "disable wins over toolset and enable", sel: Selection{Toolsets: []string{"core"}, Enable: []string{"get_pod_logs"}, Disable: []string{"get_pod_logs"}},
			want: []string{"cluster_info", "check_access", "list_resources", "get_resource", "list_events"}},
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

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Second: "30s", time.Minute: "1m", 90 * time.Second: "1m30s", time.Hour: "1h",
		90 * time.Minute: "1h30m", 24 * time.Hour: "1d", 7 * 24 * time.Hour: "7d", 25 * time.Hour: "25h",
	} {
		if got := short(d); got != want {
			t.Errorf("short(%s) = %q, want %q", d, got, want)
		}
	}
}
