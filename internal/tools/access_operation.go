package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type accessOperation struct {
	Verb        string `json:"verb" jsonschema:"Kubernetes verb such as get, list, patch"`
	Group       string `json:"group,omitempty" jsonschema:"API group; omit for core Kubernetes"`
	Resource    string `json:"resource" jsonschema:"plural resource name, such as deployments or pods"`
	Subresource string `json:"subresource,omitempty" jsonschema:"subresource, such as log or scale"`
	Name        string `json:"name,omitempty" jsonschema:"object name for a named operation"`
}

func (d *Deps) operationAccess(ctx context.Context, ns string, operation accessOperation) (*report, error) {
	if operation.Verb == "" || operation.Resource == "" {
		return nil, fmt.Errorf("operation verb and resource are required")
	}
	r := newReport()
	resource := operation.Resource
	if operation.Subresource != "" {
		resource += "/" + operation.Subresource
	}
	r.header = fmt.Sprintf("Access check for this identity: %s %s (group %q, namespace %s):", operation.Verb, resource, operation.Group, ns)
	clients := d.Clients.Typed
	review, err := clients.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authzv1.SelfSubjectAccessReview{
		Spec: authzv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authzv1.ResourceAttributes{
			Namespace: ns, Verb: operation.Verb, Group: operation.Group, Resource: operation.Resource, Subresource: operation.Subresource, Name: operation.Name,
		}},
	}, metav1.CreateOptions{})
	switch {
	case err != nil:
		r.section("Not checked", "authorizer decision: "+shortErr(err))
	case review.Status.Allowed:
		r.add(sevInfo, "The Kubernetes authorizer reports Allowed")
	case review.Status.Denied:
		r.add(sevWarning, "The Kubernetes authorizer reports Denied")
	case review.Status.EvaluationError != "":
		r.section("Not checked", "authorizer evaluation: "+oneLine(review.Status.EvaluationError, 200))
	default:
		r.add(sevWarning, "The Kubernetes authorizer did not allow the operation")
	}
	if err == nil && review.Status.Reason != "" {
		r.section("Authorizer reason", oneLine(review.Status.Reason, 240))
	}
	identity, err := clients.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil || identity.Status.UserInfo.Username == "" {
		r.section("Not checked", "binding evidence: caller identity unavailable")
		return r, nil
	}
	d.operationBindings(ctx, r, ns, operation, identity.Status.UserInfo)
	return r, nil
}

func (d *Deps) operationBindings(ctx context.Context, r *report, ns string, op accessOperation, identity authnv1.UserInfo) {
	rbac := d.Clients.Typed.RbacV1()
	var lines, gaps []string
	var requests int
	check := func(kind, name, bindingNS string, ref rbacv1.RoleRef, subjects []rbacv1.Subject) {
		if !slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool { return bindingSubjectMatches(s, identity, bindingNS) }) {
			return
		}
		if requests == 30 {
			return
		}
		requests++
		var rules []rbacv1.PolicyRule
		var err error
		switch ref.Kind {
		case "Role":
			if role, e := rbac.Roles(bindingNS).Get(ctx, ref.Name, metav1.GetOptions{}); e == nil {
				rules = role.Rules
			} else {
				err = e
			}
		case "ClusterRole":
			if role, e := rbac.ClusterRoles().Get(ctx, ref.Name, metav1.GetOptions{}); e == nil {
				rules = role.Rules
			} else {
				err = e
			}
		default:
			return
		}
		if err != nil {
			gaps = append(gaps, fmt.Sprintf("%s %s via %s %s: %s", kind, name, ref.Kind, ref.Name, shortErr(err)))
		} else if slices.ContainsFunc(rules, func(rule rbacv1.PolicyRule) bool { return operationMatches(rule, op) }) {
			lines = append(lines, fmt.Sprintf("%s %s references %s %s with a matching rule", kind, name, ref.Kind, ref.Name))
		}
	}
	roles, err := rbac.RoleBindings(ns).List(ctx, metav1.ListOptions{Limit: 100})
	if err != nil {
		gaps = append(gaps, "RoleBindings: "+shortErr(err))
	} else {
		for _, b := range roles.Items {
			check("RoleBinding", b.Name, ns, b.RoleRef, b.Subjects)
		}
		if roles.Continue != "" {
			gaps = append(gaps, "RoleBindings after the first 100")
		}
	}
	cluster, err := rbac.ClusterRoleBindings().List(ctx, metav1.ListOptions{Limit: 100})
	if err != nil {
		gaps = append(gaps, "ClusterRoleBindings: "+shortErr(err))
	} else {
		for _, b := range cluster.Items {
			check("ClusterRoleBinding", b.Name, "", b.RoleRef, b.Subjects)
		}
		if cluster.Continue != "" {
			gaps = append(gaps, "ClusterRoleBindings after the first 100")
		}
	}
	if requests == 30 {
		gaps = append(gaps, "referenced role checks beyond the 30-request limit")
	}
	if len(lines) == 0 {
		lines = append(lines, "no matching grant found in the readable bindings checked")
	}
	r.section("Visible RBAC evidence", lines...)
	r.section("Not checked", gaps...)
}

func bindingSubjectMatches(s rbacv1.Subject, identity authnv1.UserInfo, ns string) bool {
	switch s.Kind {
	case "User":
		return s.Name == identity.Username
	case "Group":
		return slices.Contains(identity.Groups, s.Name)
	case "ServiceAccount":
		return identity.Username == "system:serviceaccount:"+orDefault(s.Namespace, ns)+":"+s.Name
	}
	return false
}

func operationMatches(rule rbacv1.PolicyRule, op accessOperation) bool {
	allows := func(options []string, value string) bool {
		return slices.Contains(options, "*") || slices.Contains(options, value)
	}
	if !allows(rule.Verbs, op.Verb) || !allows(rule.APIGroups, op.Group) {
		return false
	}
	if len(rule.ResourceNames) > 0 && !slices.Contains(rule.ResourceNames, op.Name) {
		return false
	}
	resource := op.Resource
	if op.Subresource != "" {
		resource += "/" + op.Subresource
	}
	return allows(rule.Resources, resource) || (strings.Contains(resource, "/") && slices.Contains(rule.Resources, "*/"+op.Subresource))
}
