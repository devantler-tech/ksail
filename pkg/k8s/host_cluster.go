package k8s

import (
	"fmt"
	"os"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
)

const (
	// HostKubeconfigEnvVar names the host cluster's kubeconfig unless the configuration names
	// another variable.
	HostKubeconfigEnvVar = "KSAIL_HOST_KUBECONFIG"
	// HostContextEnvVar names the host cluster's kubeconfig context unless the configuration
	// names another variable.
	HostContextEnvVar = "KSAIL_HOST_CONTEXT"
)

// HostOptions says how to find the host cluster of a nested cluster. A named environment variable
// wins over the configured value.
type HostOptions struct {
	Kubeconfig       string
	KubeconfigEnvVar string
	Context          string
	ContextEnvVar    string
}

// ConfiguredKubeconfig returns the kubeconfig path chosen for the host cluster, or an empty
// string when nothing chooses one.
func (o HostOptions) ConfiguredKubeconfig() string {
	return hostOption(o.Kubeconfig, o.KubeconfigEnvVar, HostKubeconfigEnvVar)
}

// ConfiguredContext returns the kubeconfig context chosen for the host cluster, or an empty
// string for the kubeconfig's current context.
func (o HostOptions) ConfiguredContext() string {
	return hostOption(o.Context, o.ContextEnvVar, HostContextEnvVar)
}

// KubeconfigPath returns the host cluster's kubeconfig path, or the default kubeconfig when
// nothing chooses one, with tilde and relative components expanded.
func (o HostOptions) KubeconfigPath() (string, error) {
	path := o.ConfiguredKubeconfig()
	if path == "" {
		path = DefaultKubeconfigPath()
	}

	expanded, err := fsutil.ExpandHomePath(path)
	if err != nil {
		return "", fmt.Errorf("expand host kubeconfig path: %w", err)
	}

	return expanded, nil
}

// EffectiveContext returns the kubeconfig context KSail uses for the host cluster, reading the
// kubeconfig's current context when nothing chooses one.
func (o HostOptions) EffectiveContext() (string, error) {
	if context := o.ConfiguredContext(); context != "" {
		return context, nil
	}

	path, err := o.KubeconfigPath()
	if err != nil {
		return "", err
	}

	return GetKubeconfigCurrentContext(path)
}

// hostOption reads the environment variable the configuration names, else the configured value.
// With neither it reads defaultEnvVar: the names are filled in only when a ksail.yaml is loaded,
// and the default must hold without one.
func hostOption(value, envVar, defaultEnvVar string) string {
	if envVar == "" && value == "" {
		envVar = defaultEnvVar
	}

	if envVar != "" {
		if envValue := os.Getenv(envVar); envValue != "" {
			return envValue
		}
	}

	return value
}
