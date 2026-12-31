package kindprovisioner

import (
	"errors"
	"slices"
	"strings"

	kindexec "sigs.k8s.io/kind/pkg/exec"
)

const maxKindBootstrapDiagnosticBytes = 64 << 10

// Several messages mean the same for the reader, so they share a label.
const (
	dockerUnreachableLabel = "docker-unreachable"
	connectionLostLabel    = "connection-lost"
)

// kubeadmStages returns the stages of "kubeadm init" and "kubeadm join". kubeadm names the one
// it stopped in.
func kubeadmStages() []string {
	return []string{
		"preflight", "certs", "kubeconfig", "etcd", "control-plane", "kubelet-start",
		"wait-control-plane", "upload-config", "upload-certs", "mark-control-plane",
		"bootstrap-token", "kubelet-finalize", "addon", "show-join-command",
		"control-plane-prepare", "check-etcd", "etcd-join", "kubelet-wait-bootstrap",
		"control-plane-join",
	}
}

// kubeadmLabels names the stage that kubeadm stopped in and the control-plane components
// that did not become healthy.
func kubeadmLabels(text string) []string {
	var labels []string

	for _, stage := range kubeadmStages() {
		failed := "error execution phase " + stage
		if strings.Contains(text, failed+":") || strings.Contains(text, failed+"/") {
			labels = append(labels, stage+"-stage")
		}
	}

	for _, component := range []string{
		"kube-apiserver", "kube-controller-manager", "kube-scheduler",
	} {
		if strings.Contains(text, "[control-plane-check] "+component+" is not healthy") {
			labels = append(labels, component+"-unhealthy")
		}
	}

	return labels
}

// Kind captures bootstrap output in RunError but its Error method omits it.
// Emit only fixed diagnostic labels: kubeadm output can contain bootstrap
// credentials, private endpoints and configuration that must not reach CI logs.
// Kind also asks Docker about its nodes, and those labels tell a node that is gone
// from a Docker that cannot be reached.
func kindBootstrapDiagnostic(err error) string {
	var commandError *kindexec.RunError
	if !errors.As(err, &commandError) {
		return ""
	}

	output := commandError.Output
	if len(output) > maxKindBootstrapDiagnosticBytes {
		output = output[len(output)-maxKindBootstrapDiagnosticBytes:]
	}

	text := strings.ToLower(string(output))

	var labels []string

	for _, signal := range []struct{ needle, label string }{
		{"x509:", "tls-verification"},
		{"no such host", "dns-resolution"},
		{"connection refused", "connection-refused"},
		{"i/o timeout", "network-timeout"},
		{"tls handshake timeout", "tls-handshake-timeout"},
		{"context deadline exceeded", "deadline"},
		{"could not find a jws signature", "bootstrap-signature"},
		{"kubelet is not healthy", "kubelet-health"},
		{"port 10250 is in use", "kubelet-port-conflict"},
		{"cri v1 runtime api is not implemented", "container-runtime"},
		{"unauthorized", "authentication"},
		{"timed out waiting for the condition", "condition-timeout"},
		{"no such object", "node-missing"},
		{"no such container", "node-missing"},
		{"is not running", "node-stopped"},
		{"cannot connect to the docker daemon", dockerUnreachableLabel},
		{"failed to connect to the docker api", dockerUnreachableLabel},
		{"error during connect", dockerUnreachableLabel},
		{"connection reset by peer", connectionLostLabel},
		{"broken pipe", connectionLostLabel},
		{"unexpected eof", connectionLostLabel},
		{"failed while waiting for tls bootstrap", "kubelet-tls-bootstrap"},
	} {
		if strings.Contains(text, signal.needle) && !slices.Contains(labels, signal.label) {
			labels = append(labels, signal.label)
		}
	}

	labels = append(labels, kubeadmLabels(text)...)

	if len(labels) == 0 {
		labels = append(labels, "unclassified")
	}

	return " (bootstrap diagnostics: " + strings.Join(labels, ", ") + ")"
}
