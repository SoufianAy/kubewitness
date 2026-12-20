package traces

import (
	"sort"
	"time"
)

// Tree is a trace with its spans linked.
type Tree struct {
	Spans    []*Span
	Roots    []*Span
	Children map[string][]*Span
	Start    time.Time
	End      time.Time
}

// Build links spans to their parents. Spans whose parent is missing (not
// yet ingested or dropped) become additional roots.
func Build(spans []*Span) *Tree {
	t := &Tree{Spans: spans, Children: map[string][]*Span{}}
	byID := map[string]*Span{}
	for _, s := range spans {
		byID[s.ID] = s
		if t.Start.IsZero() || s.Start.Before(t.Start) {
			t.Start = s.Start
		}
		if s.End.After(t.End) {
			t.End = s.End
		}
	}
	for _, s := range spans {
		if _, ok := byID[s.ParentID]; s.ParentID == "" || !ok {
			t.Roots = append(t.Roots, s)
			continue
		}
		t.Children[s.ParentID] = append(t.Children[s.ParentID], s)
	}
	for _, c := range t.Children {
		sort.SliceStable(c, func(i, j int) bool { return c[i].Start.Before(c[j].Start) })
	}
	sort.SliceStable(t.Roots, func(i, j int) bool { return t.Roots[i].Start.Before(t.Roots[j].Start) })
	return t
}

// Duration of the whole trace.
func (t *Tree) Duration() time.Duration { return t.End.Sub(t.Start) }

// Root is the earliest root span.
func (t *Tree) Root() *Span {
	if len(t.Roots) == 0 {
		return nil
	}
	return t.Roots[0]
}

// CriticalPath follows, from the root, the child that finishes last: the
// chain of spans that determines when the request completes.
func (t *Tree) CriticalPath() []*Span {
	root := t.Root()
	if root == nil {
		return nil
	}
	path := []*Span{root}
	cur := root
	for {
		var next *Span
		for _, c := range t.Children[cur.ID] {
			if next == nil || c.End.After(next.End) {
				next = c
			}
		}
		if next == nil {
			return path
		}
		path = append(path, next)
		cur = next
	}
}

// SelfTime is the part of a span not covered by its children: where the
// time is actually spent.
func (t *Tree) SelfTime(s *Span) time.Duration {
	type iv struct{ a, b time.Time }
	var ivs []iv
	for _, c := range t.Children[s.ID] {
		a, b := c.Start, c.End
		if a.Before(s.Start) {
			a = s.Start
		}
		if b.After(s.End) {
			b = s.End
		}
		if b.After(a) {
			ivs = append(ivs, iv{a, b})
		}
	}
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].a.Before(ivs[j].a) })
	covered := time.Duration(0)
	var curA, curB time.Time
	for i, v := range ivs {
		if i == 0 || v.a.After(curB) {
			covered += curB.Sub(curA)
			curA, curB = v.a, v.b
			continue
		}
		if v.b.After(curB) {
			curB = v.b
		}
	}
	covered += curB.Sub(curA)
	return max(0, s.Duration()-covered)
}

// ServiceTime sums the self time per service.
func (t *Tree) ServiceTime() map[string]time.Duration {
	out := map[string]time.Duration{}
	for _, s := range t.Spans {
		out[s.Service] += t.SelfTime(s)
	}
	return out
}

// Errors returns the spans with an error status, deepest first: the deepest
// failing span is usually the cause, its ancestors only propagate it.
func (t *Tree) Errors() []*Span {
	depth := map[string]int{}
	var walk func(s *Span, d int)
	walk = func(s *Span, d int) {
		depth[s.ID] = d
		for _, c := range t.Children[s.ID] {
			walk(c, d+1)
		}
	}
	for _, r := range t.Roots {
		walk(r, 0)
	}
	var out []*Span
	for _, s := range t.Spans {
		if s.Error {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return depth[out[i].ID] > depth[out[j].ID] })
	return out
}
