package redact

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestText(t *testing.T) {
	tests := []struct {
		name, in   string
		mustNotSee string
		mustSee    string
	}{
		{"jwt", "token eyJhbGciOiJSUzI1NiIs.eyJpc3MiOiJrdWJlcm5ldGVz.c2lnbmF0dXJlLXZhbHVl ok", "eyJhbGci", "ok"},
		{"bearer", "Authorization: Bearer abcdefghijklmnop123", "abcdefghijklmnop123", "Bearer"},
		{"aws", "key AKIAABCDEFGHIJKLMNOP used", "AKIAABCDEFGHIJKLMNOP", "used"},
		{"url credentials", "connecting to postgres://app:s3cr3t@db:5432/app", "s3cr3t", "postgres://app:"},
		{"key=value", "DB_PASSWORD=hunter2 PORT=5432", "hunter2", "PORT=5432"},
		{"json pair", `{"api_key": "abc123", "region": "eu"}`, "abc123", `"api_key": "[REDACTED]", "region": "eu"`},
		{"yaml pair", "clientSecret: 'abc123'", "abc123", "clientSecret: '[REDACTED]'"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEow\n-----END RSA PRIVATE KEY-----", "MIIEow", Placeholder},
		{"harmless", "Back-off restarting failed container web in pod web-1", "", "Back-off restarting"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Text(tt.in)
			if tt.mustNotSee != "" && strings.Contains(got, tt.mustNotSee) {
				t.Errorf("leaked %q: %s", tt.mustNotSee, got)
			}
			if !strings.Contains(got, tt.mustSee) {
				t.Errorf("lost %q: %s", tt.mustSee, got)
			}
		})
	}
}

func TestObjectPod(t *testing.T) {
	pod := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":          "web-1",
			"managedFields": []any{map[string]any{"manager": "kubectl"}},
			"annotations": map[string]any{
				"kubectl.kubernetes.io/last-applied-configuration": `{"secret":"x"}`,
				"team": "payments",
			},
		},
		"spec": map[string]any{
			"containers": []any{map[string]any{
				"name": "web",
				"env": []any{
					map[string]any{"name": "DB_PASSWORD", "value": "hunter2"},
					map[string]any{"name": "LOG_LEVEL", "value": "debug"},
					map[string]any{"name": "API_TOKEN", "valueFrom": map[string]any{
						"secretKeyRef": map[string]any{"name": "api", "key": "token"},
					}},
				},
			}},
		},
	}}

	Object(pod)

	if _, ok := pod.Object["metadata"].(map[string]any)["managedFields"]; ok {
		t.Error("managedFields not removed")
	}
	ann := pod.GetAnnotations()
	if _, ok := ann["kubectl.kubernetes.io/last-applied-configuration"]; ok {
		t.Error("last-applied-configuration not removed")
	}
	if ann["team"] != "payments" {
		t.Error("harmless annotation lost")
	}

	env := pod.Object["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)["env"].([]any)
	if v := env[0].(map[string]any)["value"]; v != Placeholder {
		t.Errorf("DB_PASSWORD not redacted: %v", v)
	}
	if v := env[1].(map[string]any)["value"]; v != "debug" {
		t.Errorf("LOG_LEVEL changed: %v", v)
	}
	if _, ok := env[2].(map[string]any)["valueFrom"]; !ok {
		t.Error("secretKeyRef reference should stay visible")
	}
}

func TestObjectSecretAndConfigMap(t *testing.T) {
	secret := &unstructured.Unstructured{Object: map[string]any{
		"kind": "Secret",
		"data": map[string]any{"password": "aHVudGVyMg=="},
	}}
	Object(secret)
	if v := secret.Object["data"].(map[string]any)["password"].(string); strings.Contains(v, "aHVudGVyMg") {
		t.Errorf("secret data leaked: %s", v)
	}

	cm := &unstructured.Unstructured{Object: map[string]any{
		"kind": "ConfigMap",
		"data": map[string]any{"smtp_password": "x", "log_level": "info"},
	}}
	Object(cm)
	data := cm.Object["data"].(map[string]any)
	if data["smtp_password"] != Placeholder || data["log_level"] != "info" {
		t.Errorf("unexpected configmap data: %v", data)
	}
}

func TestTextIsIdempotent(t *testing.T) {
	for _, s := range []string{
		"password=hunter2", "api_key: abc123", `"token": "abc"`, "secret='x'", "postgres://app:pw@db:5432/shop",
		"Authorization: Bearer abcdef0123456789abcdef", "DB_PASSWORD=[abc] next", "token=[REDACTED]",
	} {
		once := Text(s)
		if twice := Text(once); twice != once {
			t.Errorf("Text(Text(%q)) = %q, want %q", s, twice, once)
		}
	}
	if got := Text("DB_PASSWORD=[abc] next"); strings.Contains(got, "abc") {
		t.Errorf("value starting with [ not redacted: %q", got)
	}
}
