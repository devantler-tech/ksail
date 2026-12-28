package render

import (
	"fmt"
	"slices"

	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
)

// newChartDocument builds the document of one object a chart renders. Helm
// installs an object that declares no namespace into the namespace of its
// release, so such an object gets namespace here. An object of a kind that has
// no namespace, or of a kind whose scope is unknown, stays as it is.
func newChartDocument(doc []byte, namespace string, provenance Provenance) Document {
	objMeta := parseObjectMeta(doc)

	if namespace != "" && objMeta.Metadata.Namespace == "" && isBuiltinNamespaced(objMeta) {
		namespaced, err := withNamespace(doc, namespace)
		// A document that cannot be edited is passed on as the chart rendered it.
		if err == nil {
			doc = namespaced
			objMeta.Metadata.Namespace = namespace
		}
	}

	return newDocument(doc, objMeta, provenance)
}

// withNamespace returns doc with its metadata.namespace set to namespace.
func withNamespace(doc []byte, namespace string) ([]byte, error) {
	// The split documents have lost their last newline, which can be part of a block
	// string. Result.Bytes puts it back for a document that is not edited.
	node, err := kyaml.Parse(string(doc) + "\n")
	if err != nil {
		return nil, fmt.Errorf("parse chart object: %w", err)
	}

	err = node.SetMapField(
		// A string node, so that a namespace such as "2027" is written quoted.
		kyaml.NewStringRNode(namespace), kyaml.MetadataField, kyaml.NamespaceField,
	)
	if err != nil {
		return nil, fmt.Errorf("set namespace of chart object: %w", err)
	}

	out, err := node.String()
	if err != nil {
		return nil, fmt.Errorf("encode chart object: %w", err)
	}

	return []byte(out), nil
}

// isBuiltinNamespaced reports whether objMeta is of a built-in kind that lives
// in a namespace. There is no API discovery offline, so nothing tells the scope
// of a custom kind.
func isBuiltinNamespaced(objMeta objectMeta) bool {
	return slices.Contains(
		builtinNamespacedKinds()[groupOf(objMeta.APIVersion)], objMeta.Kind,
	)
}

// builtinNamespacedKinds maps each built-in API group to its kinds that live in
// a namespace.
func builtinNamespacedKinds() map[string][]string {
	return map[string][]string{
		"": {
			"ConfigMap", "Endpoints", "Event", "LimitRange", "PersistentVolumeClaim", "Pod",
			"PodTemplate", "ReplicationController", "ResourceQuota", "Secret", "Service",
			"ServiceAccount",
		},
		"apps": {
			"ControllerRevision", "DaemonSet", "Deployment", "ReplicaSet", "StatefulSet",
		},
		"autoscaling":               {"HorizontalPodAutoscaler"},
		"batch":                     {"CronJob", "Job"},
		"coordination.k8s.io":       {"Lease"},
		"discovery.k8s.io":          {"EndpointSlice"},
		"events.k8s.io":             {"Event"},
		"networking.k8s.io":         {"Ingress", "NetworkPolicy"},
		"policy":                    {"PodDisruptionBudget"},
		"rbac.authorization.k8s.io": {"Role", "RoleBinding"},
		"resource.k8s.io":           {"ResourceClaim", "ResourceClaimTemplate"},
		"storage.k8s.io":            {"CSIStorageCapacity"},
	}
}
