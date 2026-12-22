package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBundleRoundTrip(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "investigate"}, func(_ context.Context, _ *mcp.CallToolRequest, _ bundleTarget) (*mcp.CallToolResult, any, error) {
		report := "Findings:\n- readiness failed (token=abcdef01234567)\n\nNot checked:\n  traces: no trace backend\n"
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: report}}}, nil, nil
	})
	end := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)
	var bundle, report bytes.Buffer
	input := bundleTarget{Kind: "Deployment", Namespace: "shop", Name: "checkout", Since: "30m"}
	if err := collectBundle(t.Context(), srv, input, end, &bundle); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bundle.String(), "abcdef01234567") {
		t.Fatal("bundle retained token")
	}
	if err := inspectBundle(&bundle, &report); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Deployment shop/checkout", "2026-12-22T15:30:00Z", "readiness failed", "traces: no trace backend"} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("missing %q in %s", want, report.String())
		}
	}
}

func TestInspectBundleRejectsInvalidInput(t *testing.T) {
	for _, raw := range []string{"{}", "{} {}", strings.Repeat(" ", maxBundleBytes+1)} {
		if err := inspectBundle(strings.NewReader(raw), &bytes.Buffer{}); err == nil {
			t.Fatal("invalid bundle accepted")
		}
	}
}
