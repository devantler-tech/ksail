package clusterprovisioner_test

import (
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	aksprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/aks"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3shetzner"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kubeadmhetzner"
	kwokprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kwok"
)

// The operator needs these connectors to install components in provisioned clusters.
// Check them here because the factory already imports the provisioners. Importing the
// factory in each connector test would link every distribution into each test binary.
var (
	_ clusterprovisioner.Connector = (*aksprovisioner.Provisioner)(nil)
	_ clusterprovisioner.Connector = (*k3shetzner.Provisioner)(nil)
	_ clusterprovisioner.Connector = (*kindprovisioner.KubernetesProvisioner)(nil)
	_ clusterprovisioner.Connector = (*kubeadmhetzner.Provisioner)(nil)
	_ clusterprovisioner.Connector = (*kwokprovisioner.KubernetesProvisioner)(nil)
)
