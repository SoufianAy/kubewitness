package tools

import (
	"fmt"
	"sort"
	"strings"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

// severity orders findings in a diagnosis.
type severity int

const (
	sevInfo severity = iota
	sevWarning
	sevError
)

func (s severity) String() string {
	switch s {
	case sevError:
		return "error"
	case sevWarning:
		return "warning"
	default:
		return "info"
	}
}

// finding is one conclusion of a diagnosis. Findings with the same text are
// merged, so ten replicas with the same problem produce one line.
type finding struct {
	sev  severity
	text string
	pods []string
}

type section struct {
	title string
	lines []string
}

// report is the output of the diagnose_* tools: a headline, findings ordered
// by severity, then the evidence in sections.
type report struct {
	header     string
	notChecked []string
	findings   []*finding
	index      map[string]*finding
	sections   []section
}

func newReport() *report { return &report{index: map[string]*finding{}} }

func (r *report) add(sev severity, format string, args ...any) *finding {
	text := fmt.Sprintf(format, args...)
	if f, ok := r.index[text]; ok {
		if sev > f.sev {
			f.sev = sev
		}
		return f
	}
	f := &finding{sev: sev, text: text}
	r.index[text] = f
	r.findings = append(r.findings, f)
	return f
}

// addPod records a finding about a pod; the same finding for other pods is
// merged into one line that names the pods.
func (r *report) addPod(pod string, sev severity, format string, args ...any) {
	f := r.add(sev, format, args...)
	for _, p := range f.pods {
		if p == pod {
			return
		}
	}
	f.pods = append(f.pods, pod)
}

func (r *report) hasErrors() bool {
	for _, f := range r.findings {
		if f.sev == sevError {
			return true
		}
	}
	return false
}

func (r *report) section(title string, lines ...string) {
	if len(lines) > 0 {
		r.sections = append(r.sections, section{title: title, lines: lines})
	}
}

func (r *report) String() string {
	var b strings.Builder
	b.WriteString(r.header)
	// Keep gaps visible even if the findings exhaust the output budget.
	if len(r.notChecked) > 0 {
		b.WriteString("\n\nNot checked:\n  " + strings.Join(r.notChecked, "\n  "))
	}
	b.WriteString("\n\nFindings:\n")
	sort.SliceStable(r.findings, func(i, j int) bool { return r.findings[i].sev > r.findings[j].sev })
	if len(r.findings) == 0 {
		b.WriteString("- none: no problems detected\n")
	}
	for _, f := range r.findings {
		fmt.Fprintf(&b, "- [%s] %s", f.sev, f.text)
		if n := len(f.pods); n > 0 {
			shown := f.pods
			if n > 3 {
				shown = shown[:3]
			}
			word := "pod"
			if n > 1 {
				word = "pods"
			}
			fmt.Fprintf(&b, " (%s %s", word, strings.Join(shown, ", "))
			if n > 3 {
				fmt.Fprintf(&b, " and %d more", n-3)
			}
			b.WriteString(")")
		}
		b.WriteString("\n")
	}
	for _, s := range r.sections {
		fmt.Fprintf(&b, "\n%s:\n", s.title)
		for _, l := range s.lines {
			b.WriteString("  " + l + "\n")
		}
	}
	return redact.Text(b.String())
}

// oneLine flattens multi-line messages (termination messages, probe output)
// and caps their length.
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return s
}
