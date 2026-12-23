package main

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestInspectBundleMetadata(t *testing.T) {
	end := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)
	valid := supportBundle{Format: bundleFormat, Target: bundleTarget{Kind: "Deployment", Namespace: "shop", Name: "checkout", Since: "1h"}, Start: end.Add(-time.Hour), End: end, Report: "ok"}
	for name, change := range map[string]func(*supportBundle){
		"missing name":      func(b *supportBundle) { b.Target.Name = "" },
		"invalid namespace": func(b *supportBundle) { b.Target.Namespace = "shop\nFindings" },
		"missing kind":      func(b *supportBundle) { b.Target.Kind = "" },
		"missing window":    func(b *supportBundle) { b.Target.Since = "" },
		"mismatch":          func(b *supportBundle) { b.Target.Since = "30m" },
		"too long":          func(b *supportBundle) { b.Target.Since = "169h"; b.Start = end.Add(-169 * time.Hour) },
		"empty report":      func(b *supportBundle) { b.Report = " \n\x1b" },
	} {
		t.Run(name, func(t *testing.T) {
			b := valid
			change(&b)
			raw, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := inspectBundle(bytes.NewReader(raw), &out); err == nil || out.Len() != 0 {
				t.Fatal("invalid report displayed")
			}
		})
	}
}

func TestInspectBundleDoesNotEchoUnknownField(t *testing.T) {
	err := inspectBundle(strings.NewReader(`{"token=abcdef01234567":true}`), &bytes.Buffer{})
	if err == nil || strings.Contains(err.Error(), "abcdef01234567") {
		t.Fatalf("unexpected error: %v", err)
	}
}
