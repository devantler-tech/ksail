package talos

import (
	"bytes"

	"github.com/siderolabs/talos/pkg/machinery/config/types/network"
	yamlv3 "gopkg.in/yaml.v3"
)

const (
	networkDefaultActionKind = "NetworkDefaultActionConfig"
	networkRuleKind          = "NetworkRuleConfig"

	// Kubernetes' default range, which Talos leaves unchanged.
	firstNodePort = 30000
	lastNodePort  = 32767

	nodePortRulePatchYAML = `apiVersion: v1alpha1
kind: NetworkRuleConfig
name: node-ports
portSelector:
  ports:
    - 30000-32767
  protocol: tcp
ingress:
  - subnet: 0.0.0.0/0
  - subnet: ::/0
`
)

// firewallDocument holds the fields of the two Talos firewall documents that decide whether a
// NodePort gets through.
type firewallDocument struct {
	Kind         string      `yaml:"kind"`
	Ingress      yamlv3.Node `yaml:"ingress"`
	PortSelector struct {
		Ports    network.PortRanges `yaml:"ports"`
		Protocol string             `yaml:"protocol"`
	} `yaml:"portSelector"`
}

// withNodePortRule lets TCP NodePorts through a Talos ingress firewall that blocks by default.
// Talos checks new connections to a node's own addresses before kube-proxy forwards them, so a port
// without a rule is dropped without an answer. A project with its own rule for one of these ports
// keeps it: Talos accepts what any rule allows, so a second rule would widen the first. Control
// planes and workers can have different rules, so each role is judged by the patches it gets.
// See: https://docs.siderolabs.com/talos/v1.14/networking/ingress-firewall
func withNodePortRule(patches []Patch) []Patch {
	controlPlanes := blocksNodePorts(patches, PatchScopeControlPlane)
	workers := blocksNodePorts(patches, PatchScopeWorker)

	scope := PatchScopeCluster

	switch {
	case !controlPlanes && !workers:
		return patches
	case !workers:
		scope = PatchScopeControlPlane
	case !controlPlanes:
		scope = PatchScopeWorker
	}

	return append(patches, Patch{
		Path:    "ingress-firewall-node-ports",
		Scope:   scope,
		Content: []byte(nodePortRulePatchYAML),
	})
}

// blocksNodePorts reports whether the firewall of the nodes in one role blocks by default and has
// no rule of the project for a NodePort.
func blocksNodePorts(patches []Patch, role PatchScope) bool {
	blocked := false

	for _, patch := range patches {
		if patch.Scope != PatchScopeCluster && patch.Scope != role {
			continue
		}

		for _, document := range patchDocuments[firewallDocument](patch.Content) {
			switch document.Kind {
			case networkDefaultActionKind:
				blocked = blocked || document.Ingress.Value == "block"
			case networkRuleKind:
				if document.coversNodePort() {
					return false
				}
			}
		}
	}

	return blocked
}

func (d firewallDocument) coversNodePort() bool {
	if d.PortSelector.Protocol != "tcp" {
		return false
	}

	for _, ports := range d.PortSelector.Ports {
		if ports.Lo <= lastNodePort && ports.Hi >= firstNodePort {
			return true
		}
	}

	return false
}

// patchDocuments reads the documents of a patch as T. It leaves out documents of another shape and
// stops at content it cannot read: applying the patches reports whatever is really wrong.
func patchDocuments[T any](content []byte) []T {
	var documents []T

	decoder := yamlv3.NewDecoder(bytes.NewReader(content))

	for {
		var node yamlv3.Node

		if decoder.Decode(&node) != nil {
			return documents
		}

		var document T

		if node.Decode(&document) == nil {
			documents = append(documents, document)
		}
	}
}
