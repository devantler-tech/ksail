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
// keeps it: Talos accepts what any rule allows, so a second rule would widen the first.
// See: https://docs.siderolabs.com/talos/v1.14/networking/ingress-firewall
func withNodePortRule(patches []Patch) []Patch {
	blocked := false

	for _, patch := range patches {
		for _, document := range firewallDocuments(patch.Content) {
			switch document.Kind {
			case networkDefaultActionKind:
				blocked = blocked || document.Ingress.Value == "block"
			case networkRuleKind:
				if document.coversNodePort() {
					return patches
				}
			}
		}
	}

	if !blocked {
		return patches
	}

	return append(patches, Patch{
		Path:    "ingress-firewall-node-ports",
		Scope:   PatchScopeCluster,
		Content: []byte(nodePortRulePatchYAML),
	})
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

// firewallDocuments reads the documents of a patch as firewall documents. It stops at content it
// cannot read, such as a JSON patch: applying the patches reports whatever is really wrong.
func firewallDocuments(content []byte) []firewallDocument {
	var documents []firewallDocument

	decoder := yamlv3.NewDecoder(bytes.NewReader(content))

	for {
		var node yamlv3.Node

		if decoder.Decode(&node) != nil {
			return documents
		}

		var document firewallDocument

		if node.Decode(&document) == nil {
			documents = append(documents, document)
		}
	}
}
