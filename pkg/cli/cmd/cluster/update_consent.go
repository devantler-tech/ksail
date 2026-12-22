package cluster

import (
	"errors"
	"fmt"
	"os"
	"slices"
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

	// ErrUpdateDeclined is returned under --output json when the user declines an update.
	ErrUpdateDeclined = errors.New("update cancelled")
)

// describedCluster is the part of ksail.yaml that tells which cluster the file describes.
type describedCluster struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Cluster struct {
			Distribution v1alpha1.Distribution `json:"distribution"`
			Provider     v1alpha1.Provider     `json:"provider"`
			Connection   struct {
				Context string `json:"context"`
			} `json:"connection"`
		} `json:"cluster"`
	} `json:"spec"`
}

func readDescribedCluster(configFile string) (describedCluster, error) {
	var described describedCluster

	//nolint:gosec // The same file that the config manager has already loaded.
	content, err := os.ReadFile(configFile)
	if err != nil {
		return described, fmt.Errorf("read config file: %w", err)
	}

	err = yaml.Unmarshal(content, &described)
	if err != nil {
		return described, fmt.Errorf("parse config file: %w", err)
	}

	cluster := &described.Spec.Cluster
	if cluster.Distribution == "" {
		cluster.Distribution = v1alpha1.DistributionVanilla
	}

	// KSail leaves the default provider out of the files that it writes.
	if cluster.Provider == "" && !isCloudDistribution(cluster.Distribution) {
		cluster.Provider = v1alpha1.ProviderDocker
	}

	return described, nil
}

func isCloudDistribution(distribution v1alpha1.Distribution) bool {
	return slices.ContainsFunc([]v1alpha1.Distribution{
		v1alpha1.DistributionEKS, v1alpha1.DistributionGKE, v1alpha1.DistributionAKS,
	}, func(cloud v1alpha1.Distribution) bool {
		return strings.EqualFold(string(distribution), string(cloud))
	})
}

// context is the kubeconfig context of the described cluster, or empty when it is not known.
func (d describedCluster) context() string {
	cluster := d.Spec.Cluster
	if cluster.Connection.Context != "" || d.Metadata.Name == "" ||
		isCloudDistribution(cluster.Distribution) {
		return cluster.Connection.Context
	}

	return resolveCreatedContextName(cluster.Distribution, cluster.Provider, d.Metadata.Name)
}

// nameOrContext returns what to compare for --name: the field, its value in the file, and the value
// that the option stands for. A file without a name can still tell the cluster by its context.
func (d describedCluster) nameOrContext(name string) (string, string, string) {
	inFile := d.Spec.Cluster

	switch {
	case name == "" || isCloudDistribution(inFile.Distribution):
		// The name of a cloud cluster comes from its own config, and KSail already refuses another
		// one for EKS.
		return "", "", ""
	case d.Metadata.Name != "":
		return "name", d.Metadata.Name, name
	case followsContextConvention(
		v1alpha1.ClusterSpec{Distribution: inFile.Distribution, Provider: inFile.Provider},
		inFile.Connection.Context,
	):
		return "context", inFile.Connection.Context,
			resolveCreatedContextName(inFile.Distribution, inFile.Provider, name)
	default:
		return "", "", ""
	}
}

// differencesFromFile tells how the options of an update point at another cluster than the config file
// describes. An update applies the whole file, so a file for a small local cluster would otherwise
// change any cluster that --name or --provider points at. Environment variables are part of the
// configuration, so only options count.
func differencesFromFile(cmd *cobra.Command, configFile string) ([]string, error) {
	option := func(name string) string {
		flag := cmd.Flags().Lookup(name)
		if flag == nil || !flag.Changed {
			return ""
		}

		return flag.Value.String()
	}

	name, contextName := option("name"), option("context")
	provider, distribution := option("provider"), option("distribution")

	if configFile == "" || name+contextName+provider+distribution == "" {
		return nil, nil
	}

	described, err := readDescribedCluster(configFile)
	if err != nil {
		return nil, err
	}

	var differences []string

	compare := func(field, inFile, targeted string) {
		if inFile != "" && targeted != "" && !strings.EqualFold(inFile, targeted) {
			differences = append(
				differences, fmt.Sprintf("%s is %s, not %s", field, targeted, inFile),
			)
		}
	}

	inFile := described.Spec.Cluster

	compare(described.nameOrContext(name))
	compare("context", described.context(), contextName)
	compare("provider", string(inFile.Provider), provider)
	compare("distribution", string(inFile.Distribution), distribution)

	return differences, nil
}

// confirmOtherCluster asks before an update of another cluster than the config file describes. It
// returns whether the update should proceed.
func confirmOtherCluster(
	cmd *cobra.Command,
	configFile, clusterName string,
	consent bool,
) (bool, error) {
	differences, err := differencesFromFile(cmd, configFile)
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
	removals := diff.NodeRemovals()
	if len(removals) == 0 {
		return true, nil
	}

	counts := make([]string, 0, len(removals))
	for _, change := range removals {
		counts = append(
			counts,
			fmt.Sprintf("%s: %s → %s", change.Field, change.OldValue, change.NewValue),
		)
	}

	return requireConsent(
		cmd, ErrNodeRemovalConsentRequired, consent,
		fmt.Sprintf(
			"the update would remove nodes from cluster %q (%s), with the data that is stored only there",
			clusterName,
			strings.Join(counts, "; "),
		),
	)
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
		o.consent,
	)
	if err != nil || proceed {
		return proceed, err
	}

	// An empty change summary would read as "nothing to change".
	if getOutputFormat(o.cmd) == outputFormatJSON {
		return false, ErrUpdateDeclined
	}

	notify.Infof(o.cmd.OutOrStdout(), "Update cancelled")

	return false, nil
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
