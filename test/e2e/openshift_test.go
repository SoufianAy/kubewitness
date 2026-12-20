//go:build e2e

package e2e

import (
	"os"
	"regexp"
	"testing"
)

// These tests run against OpenShift Local (CRC), prepared by
// hack/e2e-crc.sh: real routers, SCC admission, ImageStreams and
// ClusterOperators instead of the CRDs and fixture status used on kind.

func openShiftLocal(t *testing.T) {
	t.Helper()
	if os.Getenv("KUBEWITNESS_E2E_PROFILE") != "openshift" {
		t.Skip("needs OpenShift Local (hack/e2e-crc.sh)")
	}
}

func TestOpenShiftLocalClusterInfo(t *testing.T) {
	openShiftLocal(t)
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, _ := call(t, cs, "cluster_info", nil)
	mustContain(t, out, `distribution: OpenShift \d+\.\d+\.\d+`, `identity: system:serviceaccount:kubewitness:kubewitness`)
	out, isErr := call(t, cs, "cluster_triage", nil)
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `OpenShift \d+\.\d+\.\d+: \d+ ClusterOperators`,
		`\[error\] Deployment kw-ocp/rooty: 0 of 1 replicas available: OpenShift SecurityContextConstraints reject the pods \(restricted-v2: \.containers\[0\]\.runAsUser`,
		`\[error\] DeploymentConfig kw-ocp/legacy: 0 of 1 replicas available: OpenShift SecurityContextConstraints reject the pods`,
		`Deployment kw-ocp/fromstream`)
	mustNotLeak(t, out)
}

func TestOpenShiftLocalSCC(t *testing.T) {
	openShiftLocal(t)
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "Deployment", "namespace": "kw-ocp", "name": "rooty"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		`OpenShift rejects the pods: no SecurityContextConstraint available to ServiceAccount default allows this pod spec`,
		`restricted-v2: \.containers\[0\]\.runAsUser: Invalid value: 0: must be in the ranges: \[\d+, \d+\]`,
		`namespace range \d+/\d+`)
}

func TestOpenShiftLocalImageStream(t *testing.T) {
	openShiftLocal(t)
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "Deployment", "namespace": "kw-ocp", "name": "fromstream"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `ImageStream kw-ocp/app has no tag v1 yet`)
}

func TestOpenShiftLocalRoutes(t *testing.T) {
	openShiftLocal(t)
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "diagnose_route", map[string]any{"host": "web-kw.apps-crc.testing"})
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out,
		`Route kw-ocp/web \(web-kw.apps-crc.testing/\): OK`,
		`router default: admitted`,
		`Route kw-ocp-late/web \(web-kw.apps-crc.testing/\): PROBLEMS`,
		`HostAlreadyClaimed`)
}

func TestOpenShiftLocalDeploymentConfig(t *testing.T) {
	openShiftLocal(t)
	cs, _ := session(t, os.Getenv("KUBEWITNESS_E2E_SA_KUBECONFIG"))
	out, isErr := call(t, cs, "diagnose_workload", map[string]any{"kind": "dc", "namespace": "kw-ocp", "name": "legacy"})
	if isErr && regexpMatch(`not served by this cluster`, out) {
		t.Skip("this OpenShift version no longer serves DeploymentConfig")
	}
	if isErr {
		t.Fatal(out)
	}
	mustContain(t, out, `DeploymentConfig kw-ocp/legacy`, `deprecated since OpenShift 4.14`,
		`OpenShift rejects the pods: no SecurityContextConstraint available to ServiceAccount default`,
		`ReplicationController legacy-1`)
}

func regexpMatch(pattern, s string) bool { return regexp.MustCompile(pattern).MatchString(s) }
