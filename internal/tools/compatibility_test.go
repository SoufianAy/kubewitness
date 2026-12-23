package tools_test

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/SoufianAy/kubewitness/internal/policy"
	"github.com/SoufianAy/kubewitness/internal/tools"
)

// Capture the wire schema through the MCP client, including optional integrations.
func requiredInputs(t *testing.T) map[string][]string {
	t.Helper()
	tempo, _ := fakeTempo(t)
	loki, _ := fakeLoki(t)
	prom, _ := fakePrometheus(t)
	cs := connectDeps(t, &tools.Deps{Clients: newTestClients(t, nil), Policy: policy.Default(), Now: nowFunc, Metrics: prom, Logs: loki, Traces: tempo})
	got := map[string][]string{}
	for tool, err := range cs.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s missing readOnlyHint", tool.Name)
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		slices.Sort(schema.Required)
		got[tool.Name] = append([]string{}, schema.Required...)
	}
	if len(got) != len(tools.ToolNames()) {
		t.Fatalf("incomplete MCP catalog: got %d tools", len(got))
	}
	return got
}

func TestMCPCompatibility(t *testing.T) {
	got := requiredInputs(t)
	data, err := os.ReadFile("testdata/mcp-v0.4.1.json")
	if err != nil {
		t.Fatal(err)
	}
	var baseline map[string][]string
	if err := json.Unmarshal(data, &baseline); err != nil {
		t.Fatal(err)
	}
	if len(baseline) == 0 {
		t.Fatal("empty MCP baseline")
	}
	for name, previous := range baseline {
		required, ok := got[name]
		if !ok {
			t.Errorf("removed tool %s", name)
			continue
		}
		for _, arg := range required {
			if !slices.Contains(previous, arg) {
				t.Errorf("%s now requires %s", name, arg)
			}
		}
	}
}
