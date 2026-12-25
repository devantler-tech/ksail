package controller

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
)

// The operator's variables for the place of a cloud cluster, when the resource names no others.
const (
	// DefaultAWSRegionEnvVar holds the EKS region.
	DefaultAWSRegionEnvVar = "AWS_REGION"
	// DefaultAzureSubscriptionIDEnvVar holds the AKS subscription.
	DefaultAzureSubscriptionIDEnvVar = "AZURE_SUBSCRIPTION_ID"
	// DefaultAzureResourceGroupEnvVar holds the AKS resource group.
	DefaultAzureResourceGroupEnvVar = "AZURE_RESOURCE_GROUP"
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

// clusterIdentity names what, next to its name, decides which cluster the resource stands for.
func clusterIdentity(cluster *v1alpha1.Cluster) string {
	provider := ResolveProvider(cluster)
	parts := []string{
		string(cmp.Or(cluster.Spec.Cluster.Distribution, v1alpha1.DistributionVanilla)),
		string(provider),
	}

	//nolint:exhaustive // The resource cannot choose the place for any other provider.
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
	if owned == "" || !ownedByRecord(cluster) || owned == clusterIdentity(cluster) {
		return nil
	}

	return fmt.Errorf(
		"%w: this resource stands for %s, and the spec asks for %s. Nothing was changed. Set the "+
			"distribution and provider back. To move to another one, delete this resource and create "+
			"a new one",
		errOtherCluster, owned, clusterIdentity(cluster),
	)
}
