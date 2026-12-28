package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

// ToolsetPlatform reads platform add-ons: cert-manager, Ingress, Gateway API
// and NetworkPolicies.
const ToolsetPlatform = "platform"

// certExpiryWarning is how close to expiry a certificate becomes a finding.
const certExpiryWarning = 14 * 24 * time.Hour

var (
	gkCertificate = schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}
	gkCertRequest = schema.GroupKind{Group: "cert-manager.io", Kind: "CertificateRequest"}
	gkIssuer      = schema.GroupKind{Group: "cert-manager.io", Kind: "Issuer"}
	gkClusterIss  = schema.GroupKind{Group: "cert-manager.io", Kind: "ClusterIssuer"}
	gkOrder       = schema.GroupKind{Group: "acme.cert-manager.io", Kind: "Order"}
	gkChallenge   = schema.GroupKind{Group: "acme.cert-manager.io", Kind: "Challenge"}
)

type diagnoseCertificateIn struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace of the Certificate; empty with no name checks all namespaces in scope"`
	Name      string `json:"name,omitempty" jsonschema:"Certificate name; empty lists every Certificate with a readiness, expiry or renewal problem"`
}

func registerDiagnoseCertificate(s *mcp.Server, d *Deps) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "diagnose_certificate",
		Description: "Why is a cert-manager Certificate not issued or renewed? Follows the chain Certificate -> CertificateRequest -> " +
			"Order -> Challenges and the Issuer, and reports where it stops with cert-manager's own reason: issuer missing or " +
			"not ready, request denied or failing, ACME order invalid, HTTP-01 or DNS-01 challenge failing. Also shows expiry " +
			"and renewal time. Without a name it lists the Certificates with readiness, expiry (within 14 days) or overdue renewal problems.",
		Annotations: readOnly("Diagnose certificate"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in diagnoseCertificateIn) (*mcp.CallToolResult, any, error) {
		if in.Namespace != "" {
			if err := d.Policy.CheckNamespace(in.Namespace); err != nil {
				return nil, nil, err
			}
		}
		if in.Name != "" && in.Namespace == "" {
			return nil, nil, fmt.Errorf("namespace is required with a name")
		}
		certs, err := d.listKindInNamespace(ctx, gkCertificate, in.Namespace)
		if errors.Is(err, errNotInstalled) {
			return d.text("cert-manager is not installed (no Certificate CRD).\n"), nil, nil
		}
		if err != nil {
			return nil, nil, explain(err)
		}
		now := d.now()
		if in.Name == "" {
			return d.text(d.certificateOverview(certs, in.Namespace, now)), nil, nil
		}
		for i := range certs {
			if certs[i].GetNamespace() == in.Namespace && certs[i].GetName() == in.Name {
				return d.text(d.certificateChain(ctx, &certs[i], now)), nil, nil
			}
		}
		if len(certs) >= maxKindObjects {
			return nil, nil, fmt.Errorf("cannot determine whether the Certificate exists (list limit %d)", maxKindObjects)
		}
		var names []string
		for i := range certs {
			if certs[i].GetNamespace() == in.Namespace {
				names = append(names, certs[i].GetName())
			}
		}
		msg := fmt.Sprintf("Certificate %s/%s not found", in.Namespace, in.Name)
		if len(names) > 0 {
			msg += "; Certificates in the namespace: " + joinLimited(names, 15)
		}
		return nil, nil, fmt.Errorf("%s", msg)
	})
}

// condition returns status, reason and message of a condition type.
func condition(u *unstructured.Unstructured, typ string) (status, reason, message string) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == typ {
			status, _ = m["status"].(string)
			reason, _ = m["reason"].(string)
			message, _ = m["message"].(string)
			return
		}
	}
	return "", "", ""
}

func timeField(u *unstructured.Unstructured, path ...string) time.Time {
	t, _ := time.Parse(time.RFC3339, str(u, path...))
	return t
}

// certificateProblem uses the dates reported by cert-manager. An upcoming
// expiry alone says nothing about whether renewal has failed.
func certificateProblem(c *unstructured.Unstructured, now time.Time) *triageProblem {
	ns, name := c.GetNamespace(), c.GetName()
	p := &triageProblem{sev: sevWarning, what: "Certificate " + ns + "/" + name,
		next: fmt.Sprintf("diagnose_certificate namespace=%s name=%s", ns, name)}
	ready, reason, msg := condition(c, "Ready")
	expiry := timeField(c, "status", "notAfter")
	renewal := timeField(c, "status", "renewalTime")
	var reasons []string
	if ready != "True" {
		p.sev = sevError
		reasons = append(reasons, fmt.Sprintf("not ready (%s): %s", orDefault(reason, "no Ready condition"), oneLine(msg, 120)))
	}
	switch {
	case expiry.IsZero():
		if ready == "True" {
			reasons = append(reasons, "expiry unknown (missing or invalid status.notAfter)")
		}
	case !expiry.After(now):
		p.sev = sevError
		reasons = append(reasons, "expired at "+expiry.UTC().Format(time.RFC3339))
	default:
		if expiry.Sub(now) <= certExpiryWarning {
			reasons = append(reasons, fmt.Sprintf("expires in %s (%s)", age(expiry.Sub(now)), expiry.UTC().Format(time.RFC3339)))
		}
		if !renewal.IsZero() {
			if renewal.Before(now.Add(-time.Hour)) {
				reasons = append(reasons, "renewal overdue since "+renewal.UTC().Format(time.RFC3339))
			} else if len(reasons) > 0 {
				reasons = append(reasons, "renewal scheduled for "+renewal.UTC().Format(time.RFC3339))
			}
		}
	}
	if len(reasons) == 0 {
		return nil
	}
	p.text = strings.Join(reasons, ". ")
	return p
}

func (t *triage) certificates(ctx context.Context, ns string) {
	if !t.d.enabled(toolDef{name: "diagnose_certificate", toolset: ToolsetPlatform}) {
		return
	}
	certs, err := t.d.listKindInNamespace(ctx, gkCertificate, ns)
	if errors.Is(err, errNotInstalled) {
		return
	}
	if err != nil {
		t.note("Certificates", err)
		return
	}
	if len(certs) >= maxKindObjects {
		t.notes = append(t.notes, fmt.Sprintf("Certificate list reached the %d object limit", maxKindObjects))
	}
	for i := range certs {
		if p := certificateProblem(&certs[i], t.now); p != nil {
			t.add(p)
		}
	}
}

func (d *Deps) certificateOverview(certs []unstructured.Unstructured, ns string, now time.Time) string {
	var rows []*triageProblem
	total := 0
	for i := range certs {
		c := &certs[i]
		if (ns != "" && c.GetNamespace() != ns) || (d.Policy.Scoped() && d.Policy.CheckNamespace(c.GetNamespace()) != nil) {
			continue
		}
		total++
		if p := certificateProblem(c, now); p != nil {
			rows = append(rows, p)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].sev != rows[j].sev {
			return rows[i].sev > rows[j].sev
		}
		return rows[i].what < rows[j].what
	})
	var b strings.Builder
	fmt.Fprintf(&b, "%d Certificates checked, %d with problems\n", total, len(rows))
	if len(certs) >= maxKindObjects {
		fmt.Fprintf(&b, "Certificate list reached the %d object limit. Narrow by namespace.\n", maxKindObjects)
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "- [%s] %s %s\n", r.sev, r.what, r.text)
	}
	if len(rows) > 0 {
		b.WriteString("next: diagnose_certificate with namespace and name for the chain of one Certificate\n")
	}
	return redact.Text(b.String())
}

func (d *Deps) certificateChain(ctx context.Context, c *unstructured.Unstructured, now time.Time) string {
	r := newReport()
	ns := c.GetNamespace()
	ready, reason, msg := condition(c, "Ready")
	dns, _, _ := unstructured.NestedStringSlice(c.Object, "spec", "dnsNames")
	issuerName := str(c, "spec", "issuerRef", "name")
	issuerKind := orDefault(str(c, "spec", "issuerRef", "kind"), "Issuer")
	issuerGroup := orDefault(str(c, "spec", "issuerRef", "group"), "cert-manager.io")
	r.header = fmt.Sprintf("Certificate %s/%s: Ready %s", ns, c.GetName(), orDefault(ready, "Unknown"))
	if reason != "" {
		r.header += " (" + reason + ")"
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("secret %s, issuer %s %s, DNS names %s", str(c, "spec", "secretName"), issuerKind, issuerName,
		joinLimited(dns, 5)))
	if ready != "True" && msg != "" {
		lines = append(lines, "message: "+oneLine(msg, 300))
	}
	notAfter, renewal := timeField(c, "status", "notAfter"), timeField(c, "status", "renewalTime")
	switch {
	case notAfter.IsZero():
		if ready == "True" {
			r.add(sevWarning, "Certificate expiry unknown (missing or invalid status.notAfter)")
		} else {
			lines = append(lines, "no certificate issued yet")
		}
	case !notAfter.After(now):
		r.add(sevError, "The certificate expired %s ago (%s)", age(now.Sub(notAfter)), notAfter.UTC().Format(time.RFC3339))
	default:
		line := fmt.Sprintf("valid until %s (in %s)", notAfter.UTC().Format(time.RFC3339), age(notAfter.Sub(now)))
		if !renewal.IsZero() {
			line += fmt.Sprintf(", renewal %s", relTime(now, renewal))
			if renewal.Before(now.Add(-time.Hour)) {
				r.add(sevWarning, "Renewal was due %s ago but the certificate was not renewed", age(now.Sub(renewal)))
			}
		}
		lines = append(lines, line)
		if notAfter.Sub(now) <= certExpiryWarning {
			r.add(sevWarning, "The certificate expires in %s", age(notAfter.Sub(now)))
		}
	}
	if s, _, m := condition(c, "Issuing"); s == "True" {
		lines = append(lines, "issuing: "+oneLine(m, 200))
	}
	if n, ok, _ := unstructured.NestedInt64(c.Object, "status", "failedIssuanceAttempts"); ok && n > 0 {
		last := timeField(c, "status", "lastFailureTime")
		r.add(sevError, "%d failed issuance attempts, last %s ago; cert-manager retries with backoff", n, age(now.Sub(last)))
	}
	r.section("Certificate", lines...)

	// Issuer
	if issuerGroup != "cert-manager.io" {
		r.section("Issuer", fmt.Sprintf("external issuer %s %s (group %s): its controller reports in the CertificateRequest", issuerKind, issuerName, issuerGroup))
	} else {
		gk := gkIssuer
		issuerNS := ns
		if issuerKind == "ClusterIssuer" {
			gk, issuerNS = gkClusterIss, ""
		}
		issuers, err := d.listKindInNamespace(ctx, gk, issuerNS)
		var found *unstructured.Unstructured
		for i := range issuers {
			if issuers[i].GetName() == issuerName && issuers[i].GetNamespace() == issuerNS {
				found = &issuers[i]
			}
		}
		switch {
		case err != nil && !errors.Is(err, errNotInstalled):
			r.section("Issuer", "not readable: "+oneLine(explain(err).Error(), 160))
		case found == nil:
			where := "namespace " + ns
			if issuerNS == "" {
				where = "the cluster"
			}
			r.add(sevError, "%s %s does not exist in %s: no CertificateRequest can be signed", issuerKind, issuerName, where)
		default:
			s, rsn, m := condition(found, "Ready")
			typ := "unknown type"
			for _, t := range []string{"acme", "ca", "selfSigned", "vault", "venafi"} {
				if _, ok, _ := unstructured.NestedFieldNoCopy(found.Object, "spec", t); ok {
					typ = t
				}
			}
			line := fmt.Sprintf("%s %s (%s): Ready %s", issuerKind, issuerName, typ, orDefault(s, "Unknown"))
			if s != "True" {
				r.add(sevError, "%s %s is not ready (%s): %s", issuerKind, issuerName, rsn, oneLine(m, 200))
			}
			if typ == "acme" {
				line += ", ACME server " + str(found, "spec", "acme", "server")
			}
			r.section("Issuer", line)
		}
	}

	// CertificateRequest of the latest revision.
	reqs, _ := d.listKindInNamespace(ctx, gkCertRequest, ns)
	var latest *unstructured.Unstructured
	latestRev := ""
	for i := range reqs {
		q := &reqs[i]
		if q.GetNamespace() != ns || !ownedByName(q, "Certificate", c.GetName()) {
			continue
		}
		rev := q.GetAnnotations()["cert-manager.io/certificate-revision"]
		if latest == nil || len(rev) > len(latestRev) || (len(rev) == len(latestRev) && rev > latestRev) {
			latest, latestRev = q, rev
		}
	}
	if latest == nil {
		if ready != "True" {
			r.section("CertificateRequest", "none: cert-manager has not started issuing; check the Issuing condition and the cert-manager controller logs")
		}
		return r.String()
	}
	var qlines []string
	qs, qr, qm := condition(latest, "Ready")
	qline := fmt.Sprintf("%s (revision %s): Ready %s %s", latest.GetName(), latestRev, orDefault(qs, "Unknown"), qr)
	if created := latest.GetCreationTimestamp(); !created.IsZero() {
		qline += fmt.Sprintf(", created %s ago", age(now.Sub(created.Time)))
	}
	qlines = append(qlines, qline)
	if s, rsn, m := condition(latest, "Denied"); s == "True" {
		r.add(sevError, "CertificateRequest %s was denied (%s): %s", latest.GetName(), rsn, oneLine(m, 200))
	}
	if s, _, _ := condition(latest, "Approved"); s == "" {
		qlines = append(qlines, "not approved yet: an approver (cert-manager's own or a policy approver) has to approve it")
	}
	if s, rsn, m := condition(latest, "InvalidRequest"); s == "True" {
		r.add(sevError, "CertificateRequest %s is invalid (%s): %s", latest.GetName(), rsn, oneLine(m, 200))
	}
	if qs == "False" && qm != "" {
		sev := sevWarning
		if qr == "Failed" {
			sev = sevError
		}
		r.add(sev, "CertificateRequest %s: %s", latest.GetName(), oneLine(qm, 300))
	}
	r.section("CertificateRequest", qlines...)

	// ACME: Order and Challenges.
	orders, err := d.listKindInNamespace(ctx, gkOrder, ns)
	if errors.Is(err, errNotInstalled) {
		return r.String()
	}
	for i := range orders {
		o := &orders[i]
		if o.GetNamespace() != ns || !ownedByName(o, "CertificateRequest", latest.GetName()) {
			continue
		}
		state, rsn := str(o, "status", "state"), str(o, "status", "reason")
		var olines []string
		oline := fmt.Sprintf("%s: state %s", o.GetName(), orDefault(state, "pending"))
		if rsn != "" {
			oline += ": " + oneLine(rsn, 200)
		}
		olines = append(olines, oline)
		if state == "invalid" || state == "errored" {
			r.add(sevError, "ACME order %s is %s: %s", o.GetName(), state, oneLine(rsn, 200))
		}
		challenges, _ := d.listKindInNamespace(ctx, gkChallenge, ns)
		for j := range challenges {
			ch := &challenges[j]
			if ch.GetNamespace() != ns || !ownedByName(ch, "Order", o.GetName()) {
				continue
			}
			cs, creason := str(ch, "status", "state"), str(ch, "status", "reason")
			presented, _, _ := unstructured.NestedBool(ch.Object, "status", "presented")
			olines = append(olines, fmt.Sprintf("challenge %s %s for %s: state %s, presented %t: %s", ch.GetName(), str(ch, "spec", "type"),
				str(ch, "spec", "dnsName"), orDefault(cs, "pending"), presented, oneLine(creason, 240)))
			if cs == "invalid" || cs == "errored" || (creason != "" && cs != "valid") {
				hint := ""
				switch str(ch, "spec", "type") {
				case "HTTP-01":
					hint = ": the ACME server must reach http://" + str(ch, "spec", "dnsName") + "/.well-known/acme-challenge/ through your Ingress; check DNS and the solver Ingress"
				case "DNS-01":
					hint = ": the TXT record _acme-challenge." + str(ch, "spec", "dnsName") + " must be visible; check the DNS provider credentials and propagation"
				}
				r.add(sevError, "Challenge for %s is failing%s", str(ch, "spec", "dnsName"), hint)
			}
		}
		r.section("ACME Order", olines...)
	}
	return r.String()
}

func ownedByName(u *unstructured.Unstructured, kind, name string) bool {
	for _, o := range u.GetOwnerReferences() {
		if o.Kind == kind && o.Name == name {
			return true
		}
	}
	return false
}

func relTime(now, t time.Time) string {
	if t.Before(now) {
		return age(now.Sub(t)) + " ago"
	}
	return "in " + age(t.Sub(now))
}
