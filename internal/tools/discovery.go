package tools

import "slices"

var integrationGroups = map[string][]string{
	"diagnose_certificate": {gkCertificate.Group},
	"diagnose_mesh":        {gkDestinationRule.Group, gkPeerAuth.Group},
	"gitops_status":        {"argoproj.io", "kustomize.toolkit.fluxcd.io", "helm.toolkit.fluxcd.io", "source.toolkit.fluxcd.io"},
}

// FilterDiscovered narrows an already validated selection. An explicitly
// enabled tool stays visible, and excluded tools cannot be added back.
func FilterDiscovered(selected, explicitlyEnabled []string, groups map[string]bool) []string {
	var visible []string
	for _, name := range selected {
		required := integrationGroups[name]
		if len(required) == 0 || slices.Contains(explicitlyEnabled, name) ||
			slices.ContainsFunc(required, func(group string) bool { return groups[group] }) {
			visible = append(visible, name)
		}
	}
	return visible
}
