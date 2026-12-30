package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"path/filepath"
	"strconv"

	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Shared registry constants used across services and CLI layers.
const (
	// LocalRegistryBaseName is the base name for the local registry container.
	// The actual container name includes the cluster name prefix: <cluster>-local-registry.
	LocalRegistryBaseName = "local-registry"
	// DefaultLocalArtifactTag is used when no explicit tag is provided for a workload
	// artifact. The "dev" tag is intended only for local development and will
	// typically point to the most recently built image, which is convenient but
	// not suitable for reproducible or production deployments where explicit
	// immutable version tags (for example, semantic versions or digests) should
	// be used instead.
	DefaultLocalArtifactTag = "dev"
	// DefaultRepoName is used when no repository name can be derived.
	DefaultRepoName = "ksail-workloads"
	// volumeProjectHashBytes is how much of the project folder's hash a volume name holds.
	volumeProjectHashBytes = 6
)

// SanitizeRepoName converts a source directory path into a DNS-compliant repository name.
// This function is used by both the OCI push command and Flux installer to ensure
// the artifact repository name matches what Flux expects.
//
// The function:
//   - Converts to lowercase
//   - Replaces non-alphanumeric characters with hyphens
//   - Collapses consecutive hyphens
//   - Trims leading/trailing hyphens
//   - Truncates to DNS1123LabelMaxLength (63 chars)
//   - Falls back to DefaultRepoName if result is invalid
func SanitizeRepoName(value string) string {
	sanitized := k8s.SanitizeToDNSLabel(value)
	if sanitized == "" {
		return DefaultRepoName
	}

	if len(sanitized) > validation.DNS1123LabelMaxLength {
		sanitized = sanitized[:validation.DNS1123LabelMaxLength]
		sanitized = trimHyphens(sanitized)
	}

	if sanitized == "" {
		return DefaultRepoName
	}

	if len(validation.IsDNS1123Label(sanitized)) == 0 {
		return sanitized
	}

	return DefaultRepoName
}

// trimHyphens removes leading and trailing hyphens.
func trimHyphens(value string) string {
	for len(value) > 0 && value[0] == '-' {
		value = value[1:]
	}

	for len(value) > 0 && value[len(value)-1] == '-' {
		value = value[:len(value)-1]
	}

	return value
}

// BuildLocalRegistryName constructs the local registry container name with cluster prefix.
// The container name follows the pattern: <cluster>-local-registry
// For example: kind-default-local-registry, talos-default-local-registry.
func BuildLocalRegistryName(clusterName string) string {
	return BuildRegistryName(clusterName, LocalRegistryBaseName)
}

// LocalRegistryEndpoint is where the nodes of a cluster reach its local registry container.
func LocalRegistryEndpoint(clusterName string) string {
	return "http://" + net.JoinHostPort(
		BuildLocalRegistryName(clusterName),
		strconv.Itoa(dockerclient.DefaultRegistryPort),
	)
}

// BuildLocalRegistryVolumeName names the volume that holds what one project pushed for one cluster.
// Projects often share the default image name and even the cluster name, so the project folder is
// part of the name: a new cluster would otherwise deploy another project's workloads.
func BuildLocalRegistryVolumeName(clusterName, projectDir string) string {
	name := BuildLocalRegistryName(clusterName)
	if projectDir == "" {
		return name
	}

	// The same folder can be reached through a link, such as /tmp on macOS.
	resolved, err := filepath.EvalSymlinks(projectDir)
	if err == nil {
		projectDir = resolved
	}

	sum := sha256.Sum256([]byte(projectDir))

	return name + "-" + hex.EncodeToString(sum[:volumeProjectHashBytes])
}
