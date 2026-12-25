package controller

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	omniprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/omni"
)

// The operator's variables for the place of a cloud cluster, when the resource names no others.
const (
	// DefaultAWSRegionEnvVar holds the EKS region.
	DefaultAWSRegionEnvVar = "AWS_REGION"
	// DefaultAzureSubscriptionIDEnvVar holds the AKS subscription.
	DefaultAzureSubscriptionIDEnvVar = "AZURE_SUBSCRIPTION_ID"
	// DefaultAzureResourceGroupEnvVar holds the AKS resource group.
	DefaultAzureResourceGroupEnvVar = "AZURE_RESOURCE_GROUP"

	defaultAWSProfileEnvVar     = "AWS_PROFILE"
	defaultAWSAccessKeyIDEnvVar = "AWS_ACCESS_KEY_ID"
)

// errOtherCluster is reported when the spec was changed to stand for another cluster than the one
// the operator created or adopted for the resource.
var errOtherCluster = errors.New("the spec now describes a different cluster")

// ResolveProvider returns the provider declared on the cluster, or the API default when unset: the
// only provider of a managed cloud distribution, and Docker for everything else.
func ResolveProvider(cluster *v1alpha1.Cluster) v1alpha1.Provider {
	if cluster.Spec.Cluster.Provider != "" {
		return cluster.Spec.Cluster.Provider
	}

	//nolint:exhaustive // Every other distribution defaults to Docker.
	switch cluster.Spec.Cluster.Distribution {
	case v1alpha1.DistributionEKS:
		return v1alpha1.ProviderAWS
	case v1alpha1.DistributionGKE:
		return v1alpha1.ProviderGCP
	case v1alpha1.DistributionAKS:
		return v1alpha1.ProviderAzure
	default:
		return v1alpha1.ProviderDocker
	}
}

// clusterIdentity names what, next to its name, decides which cluster the resource stands for. It
// must cover every field that can lead to another account or host cluster.
func clusterIdentity(cluster *v1alpha1.Cluster) string {
	parts := []string{earlierIdentity(cluster)}

	//nolint:exhaustive // The resource cannot choose the account for any other provider.
	switch ResolveProvider(cluster) {
	case v1alpha1.ProviderAWS:
		aws := cluster.Spec.Provider.AWS
		parts = append(
			parts,
			cmp.Or(aws.ProfileEnvVar, defaultAWSProfileEnvVar),
			cmp.Or(aws.AccessKeyIDEnvVar, defaultAWSAccessKeyIDEnvVar),
		)
	case v1alpha1.ProviderHetzner:
		parts = append(
			parts,
			cmp.Or(cluster.Spec.Provider.Hetzner.TokenEnvVar, v1alpha1.DefaultHetznerTokenEnvVar),
		)
	case v1alpha1.ProviderOmni:
		// The endpoint decides the account. The key only opens it.
		omni := cluster.Spec.Provider.Omni
		parts = append(parts, cmp.Or(omni.EndpointEnvVar, omniprovider.DefaultEndpointEnvVar))
		parts = appendNamed(parts, "endpoint", omni.Endpoint)
	case v1alpha1.ProviderKubernetes:
		host := cluster.Spec.Provider.Kubernetes
		parts = append(
			parts,
			cmp.Or(host.KubeconfigEnvVar, k8s.HostKubeconfigEnvVar),
			cmp.Or(host.ContextEnvVar, k8s.HostContextEnvVar),
		)
		parts = appendNamed(parts, "kubeconfig", host.Kubeconfig)
		parts = appendNamed(parts, "context", host.Context)
	default:
	}

	return strings.Join(parts, "/")
}

// appendNamed adds a value that the resource holds itself, when it is set.
func appendNamed(parts []string, name, value string) []string {
	if value == "" {
		return parts
	}

	return append(parts, name+"="+value)
}

// standsForOwned reports whether the spec still describes the recorded cluster. It accepts the
// shorter record of an earlier version, which ensureOwned completes.
func standsForOwned(cluster *v1alpha1.Cluster) bool {
	owned := cluster.Status.OwnedCluster

	return owned == clusterIdentity(cluster) || owned == earlierIdentity(cluster)
}

// earlierIdentity is what the first version with an ownership record wrote. Existing resources hold
// it, so it must not change.
func earlierIdentity(cluster *v1alpha1.Cluster) string {
	provider := ResolveProvider(cluster)
	parts := []string{
		string(cmp.Or(cluster.Spec.Cluster.Distribution, v1alpha1.DistributionVanilla)),
		string(provider),
	}

	//nolint:exhaustive // The other providers were not covered.
	switch provider {
	case v1alpha1.ProviderAWS:
		parts = append(
			parts,
			cmp.Or(cluster.Spec.Provider.AWS.RegionEnvVar, DefaultAWSRegionEnvVar),
		)
	case v1alpha1.ProviderAzure:
		azure := cluster.Spec.Provider.Azure
		parts = append(
			parts,
			cmp.Or(azure.SubscriptionIDEnvVar, DefaultAzureSubscriptionIDEnvVar),
			cmp.Or(azure.ResourceGroupEnvVar, DefaultAzureResourceGroupEnvVar),
		)
	default:
	}

	return strings.Join(parts, "/")
}

// checkIdentity returns errOtherCluster when the operator owns a cluster for this resource, but the
// spec now stands for another one. Going on would leave the owned cluster running unnoticed, and
// could take over or delete a cluster of someone else.
func checkIdentity(cluster *v1alpha1.Cluster) error {
	owned := cluster.Status.OwnedCluster
	if owned == "" || !ownedByRecord(cluster) || standsForOwned(cluster) {
		return nil
	}

	return fmt.Errorf(
		"%w: this resource stands for %s, and the spec asks for %s. Nothing was changed. Set the "+
			"distribution, the provider and its settings back. To move to another one, delete this "+
			"resource and create a new one",
		errOtherCluster, owned, clusterIdentity(cluster),
	)
}
