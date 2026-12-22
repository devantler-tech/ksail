package cluster

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

var (
	// ErrOtherClusterConsentRequired is returned when an update names another cluster than the config
	// file describes, without --yes and without a terminal to ask on (#8970).
	ErrOtherClusterConsentRequired = errors.New(
		"updating another cluster than the config file describes requires --yes",
	)

	// ErrNodeRemovalConsentRequired is returned when an update would remove nodes without --yes and
	// without a terminal to ask on (#8970).
	ErrNodeRemovalConsentRequired = errors.New("removing nodes requires --yes")
)

// describedCluster is the part of ksail.yaml that tells which cluster the file describes.
type describedCluster struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Cluster struct {
			Distribution string `json:"distribution"`
			Provider     string `json:"provider"`
		} `json:"cluster"`
	} `json:"spec"`
}

// differencesFromFile tells how the target of an update differs from the cluster that the config file
// describes. An update applies the whole file, so a file for a small local cluster would otherwise
// change any cluster that --name or --provider points at.
func differencesFromFile(
	configFile, clusterName string,
	target v1alpha1.ClusterSpec,
) ([]string, error) {
	if configFile == "" {
		return nil, nil
	}

	//nolint:gosec // The same file that the config manager has already loaded.
	content, err := os.ReadFile(configFile)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	var described describedCluster

	err = yaml.Unmarshal(content, &described)
	if err != nil {
		return nil, fmt.Errorf("parse config file: %w", err)
	}

	var differences []string

	compare := func(field, inFile, targeted string) {
		if inFile != "" && targeted != "" && !strings.EqualFold(inFile, targeted) {
			differences = append(
				differences, fmt.Sprintf("%s is %s, not %s", field, targeted, inFile),
			)
		}
	}

	distribution := described.Spec.Cluster.Distribution

	provider := described.Spec.Cluster.Provider
	if provider == "" && !isCloudDistribution(distribution) {
		// KSail leaves the default provider out of the files that it writes.
		provider = string(v1alpha1.ProviderDocker)
	}

	compare("name", described.Metadata.Name, clusterName)
	compare("distribution", distribution, string(target.Distribution))
	compare("provider", provider, string(target.Provider))

	return differences, nil
}

func isCloudDistribution(distribution string) bool {
	for _, cloud := range []v1alpha1.Distribution{
		v1alpha1.DistributionEKS, v1alpha1.DistributionGKE, v1alpha1.DistributionAKS,
	} {
		if strings.EqualFold(distribution, string(cloud)) {
			return true
		}
	}

	return false
}

// confirmOtherCluster asks before an update of another cluster than the config file describes. It
// returns whether the update should proceed.
func confirmOtherCluster(
	cmd *cobra.Command,
	configFile, clusterName string,
	target v1alpha1.ClusterSpec,
	consent bool,
) (bool, error) {
	differences, err := differencesFromFile(configFile, clusterName, target)
	if err != nil || len(differences) == 0 {
		return err == nil, err
	}

	return requireConsent(
		cmd, ErrOtherClusterConsentRequired, consent,
		fmt.Sprintf(
			"%s describes another cluster (%s), and the update would change cluster %q to match the file",
			configFile,
			strings.Join(differences, "; "),
			clusterName,
		),
	)
}

// confirmNodeRemoval asks before an update that removes nodes. It returns whether the update should
// proceed.
func confirmNodeRemoval(
	cmd *cobra.Command,
	clusterName string,
	diff *clusterupdate.UpdateResult,
	consent bool,
) (bool, error) {
	removals := nodeRemovals(diff)
	if len(removals) == 0 {
		return true, nil
	}

	return requireConsent(
		cmd, ErrNodeRemovalConsentRequired, consent,
		fmt.Sprintf(
			"the update would remove nodes from cluster %q (%s), with the data that is stored only there",
			clusterName,
			strings.Join(removals, "; "),
		),
	)
}

const (
	controlPlaneNodes = "control planes"
	workerNodes       = "workers"
)

// nodeRemovals lists the node counts that the update lowers. The names are those of the diff engine and
// of the Talos and K3d provisioners.
func nodeRemovals(diff *clusterupdate.UpdateResult) []string {
	kinds := map[string]string{
		"cluster.controlPlanes": controlPlaneNodes,
		"controlPlanes":         controlPlaneNodes,
		"cluster.workers":       workerNodes,
		workerNodes:             workerNodes,
		"k3d.agents":            workerNodes,
	}
	seen := map[string]bool{}

	var removals []string

	for _, change := range diff.InPlaceChanges {
		kind, counted := kinds[change.Field]
		if !counted || seen[kind] {
			continue
		}

		before, beforeErr := strconv.Atoi(change.OldValue)
		after, afterErr := strconv.Atoi(change.NewValue)

		if beforeErr == nil && afterErr == nil && after < before {
			seen[kind] = true

			removals = append(removals, fmt.Sprintf("%s: %d → %d", kind, before, after))
		}
	}

	return removals
}

// requireConsent lets a consented change through, asks on a terminal, and refuses without one.
func requireConsent(cmd *cobra.Command, refusal error, consent bool, warning string) (bool, error) {
	if consent {
		return true, nil
	}

	if !confirm.IsTTY() {
		return false, fmt.Errorf(
			"%w: %s; no terminal is attached to confirm, so pass --yes to proceed",
			refusal,
			warning,
		)
	}

	notify.Warningf(cmd.OutOrStderr(), "%s", strings.ToUpper(warning[:1])+warning[1:]+".")

	_, _ = fmt.Fprint(cmd.OutOrStdout(), "Type \"yes\" to proceed: ")

	return confirm.PromptForConfirmation(cmd.OutOrStdout()), nil
}

// confirmTarget asks before an update of another cluster than the config file describes. A dry run
// changes nothing, so it may compare the file with any cluster.
func (o *updateOrchestrator) confirmTarget() (bool, error) {
	if o.dryRun || o.cfgManager == nil {
		return true, nil
	}

	proceed, err := confirmOtherCluster(
		o.cmd,
		o.cfgManager.Viper.ConfigFileUsed(),
		o.clusterName,
		o.ctx.ClusterCfg.Spec.Cluster,
		o.consent,
	)
	if err == nil && !proceed {
		notify.Infof(o.cmd.OutOrStdout(), "Update cancelled")
	}

	return proceed, err
}

// confirmChanges asks before changes that remove, reboot or replace nodes. It returns whether rolling
// node replacement is authorized, and whether the update should proceed.
func (o *updateOrchestrator) confirmChanges(diff *clusterupdate.UpdateResult) (bool, bool, error) {
	proceed, err := confirmNodeRemoval(o.cmd, o.clusterName, diff, o.consent)
	if err != nil || !proceed {
		return false, false, err
	}

	allowRolling, proceed := confirmDisruptiveChanges(o.cmd, diff, o.consent)

	return allowRolling, proceed, nil
}
