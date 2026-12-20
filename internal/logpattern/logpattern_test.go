package logpattern

import (
	"testing"
	"time"
)

func TestTemplate(t *testing.T) {
	for _, tc := range []struct {
		line, want string
		level      Level
	}{
		{"dial tcp 10.96.0.12:5432: connect: connection refused", "dial tcp <ip>: connect: connection refused", LevelWarning},
		{"2026-12-19T12:00:01.123Z ERROR request 3f2b1c9e-8a7d-4e6f-9b0c-1d2e3f4a5b6c took 532ms", "<time> ERROR request <uuid> took <n>", LevelError},
		{`{"level":"error","msg":"payment failed","order":42,"error":"card declined"}`, "payment failed: card declined", LevelError},
		{`level=warn ts=2026-12-19T12:00:00Z msg="slow query" duration=2.5s`, "slow query", LevelWarning},
		{`time=x level=info msg="served" status=200`, "served", LevelOther},
		{`level=info msg="Warning: v1 Endpoints is deprecated"`, "Warning: v1 Endpoints is deprecated", LevelOther},
		{`{"level":"info","msg":"retry failed, giving up"}`, "retry failed, giving up", LevelOther},
		{`{"msg":"retry failed, giving up"}`, "retry failed, giving up", LevelWarning},
		{"E1219 12:00:00.000000       1 reflector.go:42] failed to list *v1.Pod: forbidden", "failed to list *v1.Pod: forbidden", LevelError},
		{"GET /api/orders/12345 200 13ms", "GET /api/orders/<n> <n> <n>", LevelOther},
		{"commit 9fceb02d0ae598e95dc970b74767f19372d61af8 deployed", "commit <hex> deployed", LevelOther},
		{"pod checkout-6b6b9b67c8-xwcgs not ready", "pod checkout-<hex>-<id> not ready", LevelOther},
		{"Traceback (most recent call last):", "Traceback (most recent call last):", LevelWarning},
		{"[WARNING] cache almost full", "[WARNING] cache almost full", LevelWarning},
	} {
		got, lvl := Template(tc.line)
		if got != tc.want || lvl != tc.level {
			t.Errorf("Template(%q) = %q, %s; want %q, %s", tc.line, got, lvl, tc.want, tc.level)
		}
	}
}

func TestGroup(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var lines []Line
	for i := range 30 {
		lines = append(lines, Line{Time: t0.Add(time.Duration(i) * time.Minute), Source: []string{"a", "b"}[i%2],
			Text: "dial tcp 10.0.0." + string(rune('1'+i%9)) + ":5432: connect: connection refused"})
	}
	lines = append(lines,
		Line{Time: t0, Source: "a", Text: "GET /healthz 200"},
		Line{Time: t0.Add(time.Minute), Source: "a", Text: "GET /healthz 200"},
		Line{Time: t0.Add(5 * time.Minute), Source: "b", Text: `{"level":"error","msg":"panic: nil map"}`},
		Line{Source: "a", Text: "   "},
	)
	ps := Group(lines)
	Sort(ps)
	if len(ps) != 3 {
		t.Fatalf("want 3 patterns, got %d: %+v", len(ps), ps)
	}
	if ps[0].Template != "panic: nil map" || ps[0].Level != LevelError {
		t.Errorf("errors must come first: %+v", ps[0])
	}
	p := ps[1]
	if p.Count != 30 || len(p.Sources) != 2 || !p.First.Equal(t0) || !p.Last.Equal(t0.Add(29*time.Minute)) ||
		p.Example != "dial tcp 10.0.0.3:5432: connect: connection refused" {
		t.Errorf("unexpected pattern: %+v", p)
	}
	if ps[2].Count != 2 || ps[2].Level != LevelOther {
		t.Errorf("unexpected pattern: %+v", ps[2])
	}
}

func FuzzTemplate(f *testing.F) {
	f.Add("dial tcp 10.96.0.12:5432: connect: connection refused")
	f.Add(`{"level":"error","msg":"x"}`)
	f.Add("E1219 12:00:00.000000 1 a.go:1] m")
	f.Fuzz(func(t *testing.T, s string) {
		tmpl, _ := Template(s)
		if len(tmpl) > maxTemplate+3 {
			t.Errorf("template longer than the bound: %d", len(tmpl))
		}
	})
}
