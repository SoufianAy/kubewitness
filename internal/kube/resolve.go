package kube

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Resource is a resolved resource type.
type Resource struct {
	GVR        schema.GroupVersionResource
	Kind       string
	Namespaced bool
}

// Resolve turns what an agent typed ("pods", "po", "deploy",
// "deployments.apps", "Deployment", "certificates.cert-manager.io") into a
// concrete resource type. Unknown types trigger one discovery refresh, so
// CRDs installed after startup are found.
func (c *Clients) Resolve(arg string) (Resource, error) {
	r, err := c.resolve(arg)
	if err != nil && IsNoMatch(err) && c.resetMapper != nil {
		c.resetMapper()
		r, err = c.resolve(arg)
	}
	if err != nil {
		return Resource{}, fmt.Errorf("unknown resource type %q: %w", arg, err)
	}
	return r, nil
}

func (c *Clients) resolve(arg string) (Resource, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return Resource{}, fmt.Errorf("empty resource type")
	}

	var gvr schema.GroupVersionResource
	fullySpecified, groupResource := schema.ParseResourceArg(strings.ToLower(arg))
	found := false
	if fullySpecified != nil {
		if g, err := c.Mapper.ResourceFor(*fullySpecified); err == nil {
			gvr, found = g, true
		}
	}
	if !found {
		g, err := c.Mapper.ResourceFor(groupResource.WithVersion(""))
		if err != nil {
			// Last resort: the agent passed a Kind such as "Deployment".
			mapping, kerr := c.Mapper.RESTMapping(schema.GroupKind{Kind: arg})
			if kerr != nil {
				return Resource{}, err
			}
			return fromMapping(mapping), nil
		}
		gvr = g
	}

	gvk, err := c.Mapper.KindFor(gvr)
	if err != nil {
		return Resource{}, err
	}
	mapping, err := c.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return Resource{}, err
	}
	return fromMapping(mapping), nil
}

func fromMapping(m *meta.RESTMapping) Resource {
	return Resource{
		GVR:        m.Resource,
		Kind:       m.GroupVersionKind.Kind,
		Namespaced: m.Scope.Name() == meta.RESTScopeNameNamespace,
	}
}
