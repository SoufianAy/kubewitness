package tools

import (
	"strings"
	"testing"
	"time"

	"github.com/SoufianAy/kubewitness/internal/logpattern"
)

func TestParseAndRenderLogPatterns(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	raw := []byte("2026-12-19T10:00:00Z too old\n" +
		"2026-12-19T11:50:00.5Z dial tcp 10.0.0.1:5432: connect: connection refused\n" +
		"2026-12-19T11:58:00Z dial tcp 10.0.0.2:5432: connect: connection refused\n" +
		"no timestamp here\n\n")
	lines := parseLogLines(raw, "web-1", now.Add(-time.Hour), false)
	if len(lines) != 3 {
		t.Fatalf("want 3 lines in the window, got %+v", lines)
	}
	if old := parseLogLines(raw, "web-1 (previous)", now.Add(-time.Hour), true); len(old) != 4 {
		t.Errorf("previous instances keep old lines, got %d", len(old))
	}
	lines = append(lines, logpattern.Line{Time: now.Add(-time.Minute), Source: "web-2", Text: "dial tcp 10.0.0.3:5432: connect: connection refused"})
	ps := logpattern.Group(lines)
	logpattern.Sort(ps)
	out := renderPatterns(ps, 1, now)
	for _, want := range []string{
		"[warning] x3 in 2 pods (web-1, web-2), first 9m ago, last 1m ago: dial tcp <ip>: connect: connection refused",
		"  e.g. dial tcp 10.0.0.3:5432: connect: connection refused",
		"(1 more patterns with 1 lines",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
