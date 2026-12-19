package policy

import (
	"strings"
	"testing"
)

func TestCheckNamespace(t *testing.T) {
	open := Default()
	if err := open.CheckNamespace(""); err != nil {
		t.Errorf("unscoped policy should allow all namespaces: %v", err)
	}

	p := Default()
	p.Namespaces = []string{"app-*", "monitoring"}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for ns, ok := range map[string]bool{
		"app-web": true, "monitoring": true, "kube-system": false, "": false,
	} {
		if err := p.CheckNamespace(ns); (err == nil) != ok {
			t.Errorf("CheckNamespace(%q) = %v, want allowed=%v", ns, err, ok)
		}
	}
}

func TestValidateRejectsBadPattern(t *testing.T) {
	p := Policy{Namespaces: []string{"app-["}}
	if p.Validate() == nil {
		t.Error("want error for malformed pattern")
	}
}

func TestTruncate(t *testing.T) {
	p := Policy{MaxOutputBytes: 100}
	short := "hello"
	if p.Truncate(short) != short {
		t.Error("short output changed")
	}
	long := strings.Repeat("line of output\n", 50)
	got := p.Truncate(long)
	if !strings.Contains(got, "output truncated") {
		t.Error("missing truncation notice")
	}
	if strings.Index(got, "[kubewitness") > 100 {
		t.Error("kept more than the budget")
	}
}
