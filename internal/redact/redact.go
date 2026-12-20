// Package redact removes credentials and token-wasting noise from everything
// kubewitness hands to an agent. Redaction is best effort and documented as
// such (docs/adr/0005-redaction-and-output-budget.md); the hard guarantees
// live in the read-only guard and in Kubernetes RBAC.
package redact

import (
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Placeholder replaces every redacted value.
const Placeholder = "[REDACTED]"

// sensitiveKey matches names of keys and env vars that usually hold secrets.
var sensitiveKey = regexp.MustCompile(`(?i)(passw(or)?d|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|auth|cookie|session[_-]?key|dsn|connection[_-]?string)`)

// sensitiveKeyPart matches a key such as DB_PASSWORD, apiKey or client-secret.
const sensitiveKeyPart = `[A-Za-z0-9_.-]*(?:passw(?:or)?d|secret|token|api[_-]?key|access[_-]?key)[A-Za-z0-9_.-]*`

// valuePatterns match secrets inside free text such as logs or annotations.
// repl may reference capture groups to keep the non-secret part.
var valuePatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// PEM private keys, including multi-line blocks.
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), Placeholder},
	// JSON Web Tokens (service account tokens, OIDC tokens).
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), Placeholder},
	// Authorization headers.
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{12,}`), "${1} " + Placeholder},
	// AWS access key IDs.
	{regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{16}\b`), Placeholder},
	// GitHub tokens.
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`), Placeholder},
	// Credentials embedded in URLs: scheme://user:password@host
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@]+:)[^\s@/]+@`), "${1}" + Placeholder + "@"},
	// key=value / key: value / "key": "value" pairs whose key looks sensitive.
	// The key stays; quoted values keep their quotes so JSON stays valid.
	{regexp.MustCompile(`(?i)\b(` + sensitiveKeyPart + `)("?\s*[=:]\s*)"[^"]*"`), `${1}${2}"` + Placeholder + `"`},
	{regexp.MustCompile(`(?i)\b(` + sensitiveKeyPart + `)("?\s*[=:]\s*)'[^']*'`), `${1}${2}'` + Placeholder + `'`},
	// The placeholder alternative comes first so that redacting twice
	// changes nothing.
	{regexp.MustCompile(`(?i)\b(` + sensitiveKeyPart + `)("?\s*[=:]\s*)(?:\[REDACTED\]|[^\s,;&"'}\]]+)`), "${1}${2}" + Placeholder},
}

// Text redacts secrets that appear in free text.
func Text(s string) string {
	for _, p := range valuePatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// noisyAnnotations are dropped: they duplicate the object and can carry
// secrets (last-applied-configuration of a Secret contains its data).
var noisyAnnotations = []string{
	"kubectl.kubernetes.io/last-applied-configuration",
	"deployment.kubernetes.io/revision-history",
}

// Object redacts a Kubernetes object in place and strips fields that cost
// tokens without helping a diagnosis.
func Object(obj *unstructured.Unstructured) {
	unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	if ann := obj.GetAnnotations(); ann != nil {
		for _, k := range noisyAnnotations {
			delete(ann, k)
		}
		if len(ann) == 0 {
			ann = nil
		}
		obj.SetAnnotations(ann)
	}

	switch obj.GetKind() {
	case "Secret":
		// The guard never fetches Secrets; this is a second line of defense
		// for objects that embed one (e.g. a List from an aggregated API).
		redactMapValues(obj.Object, "data")
		redactMapValues(obj.Object, "stringData")
	case "ConfigMap":
		redactSensitiveKeys(obj.Object, "data")
		redactSensitiveKeys(obj.Object, "binaryData")
	}

	obj.Object = walk(obj.Object).(map[string]any)
}

func redactMapValues(o map[string]any, field string) {
	m, ok, _ := unstructured.NestedMap(o, field)
	if !ok {
		return
	}
	for k, v := range m {
		m[k] = fmt.Sprintf("%s (%d bytes)", Placeholder, len(fmt.Sprint(v)))
	}
	_ = unstructured.SetNestedMap(o, m, field)
}

func redactSensitiveKeys(o map[string]any, field string) {
	m, ok, _ := unstructured.NestedMap(o, field)
	if !ok {
		return
	}
	for k := range m {
		if sensitiveKey.MatchString(k) {
			m[k] = Placeholder
		}
	}
	_ = unstructured.SetNestedMap(o, m, field)
}

// walk redacts recursively: env entries with sensitive names lose their
// value, and every string is scanned for secret-looking text.
func walk(v any) any {
	switch t := v.(type) {
	case map[string]any:
		if isSensitiveEnvVar(t) {
			t["value"] = Placeholder
		}
		for k, val := range t {
			t[k] = walk(val)
		}
		return t
	case []any:
		for i, val := range t {
			t[i] = walk(val)
		}
		return t
	case string:
		return Text(t)
	default:
		return v
	}
}

// IsSensitiveName reports whether an env var or key name usually holds a
// credential, e.g. DB_PASSWORD or api_key. Names about paths are excluded.
func IsSensitiveName(name string) bool {
	return sensitiveKey.MatchString(name) && !strings.Contains(strings.ToLower(name), "path")
}

// isSensitiveEnvVar matches {name: FOO_PASSWORD, value: ...}. Entries using
// valueFrom only reference a Secret and are left as they are.
func isSensitiveEnvVar(m map[string]any) bool {
	name, ok := m["name"].(string)
	if !ok {
		return false
	}
	if _, ok := m["value"].(string); !ok {
		return false
	}
	return IsSensitiveName(name)
}
