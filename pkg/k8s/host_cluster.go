package k8s

import (
	"fmt"
	"os"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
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

// InClusterConfig returns the login of the pod KSail runs in, when nothing chooses a kubeconfig.
// It returns nil when a kubeconfig is chosen or KSail does not run in a pod.
func (o HostOptions) InClusterConfig() *rest.Config {
	return o.inClusterConfig(rest.InClusterConfig)
}


// Describe names the host cluster new nested clusters are created on, or returns an empty string
// when it is not known. It only reads.
func (o HostOptions) Describe() string {
	return o.describe(rest.InClusterConfig)
}

func (o HostOptions) inClusterConfig(podLogin func() (*rest.Config, error)) *rest.Config {
	if o.ConfiguredKubeconfig() != "" {
		return nil
	}

	config, err := podLogin()
	if err != nil {
		return nil
	}

	return config
}

func (o HostOptions) describe(podLogin func() (*rest.Config, error)) string {
	if o.inClusterConfig(podLogin) != nil {
		return "the cluster this pod runs in"
	}

	context := o.ConfiguredContext()
	if context == "" {
		path, err := o.KubeconfigPath()
		if err != nil {
			return ""
		}

		config, err := clientcmd.LoadFromFile(path)
		if err != nil || config.CurrentContext == "" {
			return ""
		}

		context = config.CurrentContext
	}

	return fmt.Sprintf("context '%s'", context)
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
