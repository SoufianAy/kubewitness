package kube

import (
	"context"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// APIGroups lists served API groups using the shared read-only client.
// The legacy group list includes all group names without fetching individual
// resources or relying on the freshness of aggregated resource discovery.
func (c *Clients) APIGroups(ctx context.Context) (map[string]bool, error) {
	var list metav1.APIGroupList
	err := c.Discovery.RESTClient().Get().AbsPath("/apis").
		SetHeader("Accept", "application/json").Do(ctx).Into(&list)
	if err != nil {
		return nil, err
	}
	if list.Groups == nil {
		return nil, errors.New("incomplete Kubernetes API group list")
	}
	groups := make(map[string]bool, len(list.Groups))
	for _, group := range list.Groups {
		groups[group.Name] = true
	}
	return groups, nil
}
