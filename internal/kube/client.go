// Package kube builds the Kubernetes clients kubewitness uses. Every client
// shares one rest.Config that carries the read-only guard.
package kube

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/SoufianAy/kubewitness/internal/version"
)

// Options select the cluster to talk to.
type Options struct {
	// Kubeconfig is an explicit kubeconfig path. Empty means the default
	// loading rules ($KUBECONFIG, ~/.kube/config, then in-cluster).
	Kubeconfig string
	// Context overrides the current context of the kubeconfig.
	Context string
	// QPS and Burst limit how hard kubewitness may hit the API server.
	QPS   float32
	Burst int
}

// Clients bundles the clients the tools need. Tests construct it with fakes.
type Clients struct {
	Typed     kubernetes.Interface
	Dynamic   dynamic.Interface
	Discovery discovery.DiscoveryInterface
	Mapper    meta.RESTMapper

	// ContextName and Server describe the connected cluster for cluster_info.
	ContextName string
	Server      string

	// resetMapper drops cached discovery, e.g. after a CRD was installed.
	resetMapper func()
}

// New connects to the cluster selected by opts.
func New(opts Options) (*Clients, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if opts.Kubeconfig != "" {
		rules.ExplicitPath = opts.Kubeconfig
	}
	overrides := &clientcmd.ConfigOverrides{CurrentContext: opts.Context}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)

	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	contextName := opts.Context
	if contextName == "" {
		if raw, err := cc.RawConfig(); err == nil {
			contextName = raw.CurrentContext
		}
	}
	if contextName == "" {
		contextName = "in-cluster"
	}

	cfg = rest.CopyConfig(cfg)
	cfg.UserAgent = "kubewitness/" + version.Version
	if opts.QPS > 0 {
		cfg.QPS = opts.QPS
	}
	if opts.Burst > 0 {
		cfg.Burst = opts.Burst
	}
	cfg.Wrap(WrapReadOnly)

	typed, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("typed client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("dynamic client: %w", err)
	}
	cached := memory.NewMemCacheClient(typed.Discovery())
	deferred := restmapper.NewDeferredDiscoveryRESTMapper(cached)

	return &Clients{
		Typed:       typed,
		Dynamic:     dyn,
		Discovery:   typed.Discovery(),
		Mapper:      restmapper.NewShortcutExpander(deferred, cached, nil),
		ContextName: contextName,
		Server:      cfg.Host,
		resetMapper: deferred.Reset,
	}, nil
}

// IsNoMatch reports whether err means the resource type is unknown.
func IsNoMatch(err error) bool {
	return meta.IsNoMatchError(err)
}
