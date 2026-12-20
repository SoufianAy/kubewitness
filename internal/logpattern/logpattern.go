// Package logpattern groups log lines into patterns: variable parts such as
// numbers, IDs, addresses and timestamps are masked, and lines with the same
// remaining text are counted together. An agent then reads "connection
// refused <ip> x1240 in 3 pods" instead of 1240 lines.
package logpattern

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Level is the severity read from a line.
type Level int

// Levels, ordered by severity.
const (
	LevelOther Level = iota
	LevelWarning
	LevelError
)

func (l Level) String() string {
	switch l {
	case LevelError:
		return "error"
	case LevelWarning:
		return "warning"
	}
	return "other"
}

// Line is one log line with where it came from.
type Line struct {
	Time   time.Time // zero when unknown
	Source string    // e.g. the pod name
	Text   string
}

// Pattern is a group of lines with the same masked text.
type Pattern struct {
	Template    string
	Level       Level
	Count       int
	Sources     map[string]int
	First, Last time.Time
	Example     string // the most recent line
}

// maxTemplate bounds the length of a template; longer lines are grouped by
// their beginning, which is where the message usually is.
const maxTemplate = 200

var masks = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?`), "<time>"},
	{regexp.MustCompile(`\b\d{2}:\d{2}:\d{2}(?:[.,]\d+)?\b`), "<time>"},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`), "<uuid>"},
	{regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`), "<ip>"},
	{regexp.MustCompile(`\[?(?:[0-9a-fA-F]{0,4}:){2,7}[0-9a-fA-F]{0,4}\]?(?::\d+)?`), "<ip>"},
	{regexp.MustCompile(`\b[0-9a-fA-F]*[0-9][0-9a-fA-F]*[a-fA-F][0-9a-fA-F]*\b|\b[0-9a-fA-F]*[a-fA-F][0-9a-fA-F]*[0-9][0-9a-fA-F]*\b`), "<hex>"},
	{regexp.MustCompile(`\b\d+(?:\.\d+)?(?:ns|µs|us|ms|s|m|h|%|[KMGT]i?B|B)?\b`), "<n>"},
	{regexp.MustCompile(`-[a-z0-9]{5}\b`), "-<id>"}, // generated pod name suffixes
}

// hexMin keeps short hex-looking words ("cafe", "added") out of <hex>.
const hexMin = 8

var (
	spaces     = regexp.MustCompile(`\s+`)
	logfmtMsg  = regexp.MustCompile(`(?:^|\s)(?:msg|message)=("(?:[^"\\]|\\.)*"|\S+)`)
	logfmtLvl  = regexp.MustCompile(`(?i)(?:^|\s)(?:level|lvl|severity)=("?)(\w+)`)
	textLevel  = regexp.MustCompile(`(?i)(?:^|[\s\[(|])(panic|fatal|crit(?:ical)?|err(?:or)?|exception|warn(?:ing)?)(?:$|[\s\]):|])`)
	errorWords = regexp.MustCompile(`(?i)\b(?:failed|failure|refused|timeout|timed out|unreachable|denied|traceback|exception|panic)\b`)
	klogLevel  = regexp.MustCompile(`^([EWIF])\d{4} `)
)

// Template masks the variable parts of a line and returns its level.
func Template(text string) (string, Level) {
	msg, level := message(text)
	for _, m := range masks {
		msg = m.re.ReplaceAllStringFunc(msg, func(s string) string {
			if m.with == "<hex>" && len(s) < hexMin {
				return s
			}
			return m.with
		})
	}
	msg = strings.TrimSpace(spaces.ReplaceAllString(msg, " "))
	if len(msg) > maxTemplate {
		msg = strings.ToValidUTF8(msg[:maxTemplate], "") + "..."
	}
	return msg, level
}

// message extracts the human-readable message and the level from structured
// (JSON, logfmt, klog) or plain lines.
func message(text string) (string, Level) {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(text), &obj) == nil {
			msg := firstString(obj, "msg", "message", "MESSAGE", "log", "error", "err")
			lvl := levelWord(firstString(obj, "level", "lvl", "severity", "LEVEL", "log.level"))
			if e := firstString(obj, "error", "err"); e != "" && e != msg {
				msg += ": " + e
			}
			if msg != "" {
				if !hasAny(obj, "level", "lvl", "severity", "LEVEL", "log.level") {
					lvl = guessLevel(msg)
				}
				return msg, lvl
			}
		}
	}
	if m := logfmtMsg.FindStringSubmatch(text); m != nil {
		msg := strings.Trim(m[1], `"`)
		lvl, explicit := LevelOther, false
		if l := logfmtLvl.FindStringSubmatch(text); l != nil {
			lvl, explicit = levelWord(l[2]), true
		}
		for _, key := range []string{"err=", "error="} {
			if i := strings.Index(text, key); i >= 0 {
				msg += " " + text[i:]
				break
			}
		}
		if !explicit {
			lvl = guessLevel(msg)
		}
		return msg, lvl
	}
	if m := klogLevel.FindStringSubmatch(text); m != nil {
		lvl := map[string]Level{"E": LevelError, "F": LevelError, "W": LevelWarning}[m[1]]
		// klog: "E1219 12:00:00.000000    1 file.go:42] message"
		if i := strings.Index(text, "] "); i > 0 {
			return text[i+2:], lvl
		}
		return text, lvl
	}
	return text, guessLevel(text)
}

func firstString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func hasAny(obj map[string]any, keys ...string) bool {
	for _, k := range keys {
		if _, ok := obj[k]; ok {
			return true
		}
	}
	return false
}

func levelWord(s string) Level {
	s = strings.ToLower(s)
	switch {
	case s == "":
		return LevelOther
	case strings.HasPrefix(s, "err"), strings.HasPrefix(s, "fatal"), strings.HasPrefix(s, "panic"),
		strings.HasPrefix(s, "crit"), strings.HasPrefix(s, "alert"), strings.HasPrefix(s, "emerg"):
		return LevelError
	case strings.HasPrefix(s, "warn"):
		return LevelWarning
	}
	return LevelOther
}

func guessLevel(text string) Level {
	if m := textLevel.FindStringSubmatch(text); m != nil {
		if l := levelWord(m[1]); l != LevelOther {
			return l
		}
		if strings.EqualFold(m[1], "exception") {
			return LevelError
		}
	}
	if errorWords.MatchString(text) {
		return LevelWarning
	}
	return LevelOther
}

// Group clusters lines into patterns.
func Group(lines []Line) []*Pattern {
	byTemplate := map[string]*Pattern{}
	var order []*Pattern
	for _, l := range lines {
		if strings.TrimSpace(l.Text) == "" {
			continue
		}
		tmpl, lvl := Template(l.Text)
		p := byTemplate[tmpl]
		if p == nil {
			p = &Pattern{Template: tmpl, Level: lvl, Sources: map[string]int{}}
			byTemplate[tmpl] = p
			order = append(order, p)
		}
		p.Count++
		p.Sources[l.Source]++
		if lvl > p.Level {
			p.Level = lvl
		}
		if !l.Time.IsZero() {
			if p.First.IsZero() || l.Time.Before(p.First) {
				p.First = l.Time
			}
			if l.Time.After(p.Last) || p.Last.IsZero() {
				p.Last = l.Time
				p.Example = l.Text
			}
		}
		if p.Example == "" || l.Time.IsZero() {
			p.Example = l.Text
		}
	}
	return order
}

// Sort orders patterns for an investigation: errors first, then warnings,
// each by count; the rest by count.
func Sort(ps []*Pattern) {
	sort.SliceStable(ps, func(i, j int) bool {
		if ps[i].Level != ps[j].Level {
			return ps[i].Level > ps[j].Level
		}
		return ps[i].Count > ps[j].Count
	})
}
