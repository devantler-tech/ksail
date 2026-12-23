package cluster

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/envvar"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	// ErrOtherClusterConsentRequired is returned when an update names another cluster than the config
	// file describes, without --yes and without a terminal to ask on (#8970).
	ErrOtherClusterConsentRequired = errors.New(
		"updating another cluster than the config file describes requires --yes",
	)

	// ErrNoConfigFileConsentRequired is returned when an update names a cluster but there is no config file
	// to apply, without --yes and without a terminal to ask on (#8970).
	ErrNoConfigFileConsentRequired = errors.New(
		"updating a cluster without a config file requires --yes",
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
		Name string
	}
	Spec struct {
		Cluster struct {
			Distribution v1alpha1.Distribution
			Provider     v1alpha1.Provider
			Connection   struct {
				Context string
			}
		}
	}
}

// descriptions are the ways to read which cluster a config file describes.
type descriptions struct {
	// fileOnly is the file by itself.
	fileOnly describedCluster
	// recorded keeps every value of the file. The environment adds only what the file leaves out.
	recorded describedCluster
	// effective is what KSail uses. The environment replaces values of the file.
	effective describedCluster
}

func readDescriptions(configFile string) (descriptions, error) {
	config, err := ksailconfigmanager.InitializeViper(configFile)
	if err != nil {
		return descriptions{}, fmt.Errorf("find config file: %w", err)
	}

	fileOnly := viper.New()
	fileOnly.SetConfigFile(config.ConfigFileUsed())
	fileOnly.SetConfigType("yaml")

	err = errors.Join(config.ReadInConfig(), fileOnly.ReadInConfig())
	if err != nil {
		return descriptions{}, fmt.Errorf("read config file: %w", err)
	}

	recorded := func(key string) string {
		return cmp.Or(fileOnly.GetString(key), config.GetString(key))
	}

	return descriptions{
		fileOnly:  describeCluster(fileOnly.GetString),
		recorded:  describeCluster(recorded),
		effective: describeCluster(config.GetString),
	}, nil
}

func describeCluster(setting func(key string) string) describedCluster {
	var described describedCluster

	cluster := &described.Spec.Cluster

	// Of these settings, KSail expands variables only in the context.
	described.Metadata.Name = setting("metadata.name")
	cluster.Distribution = canonical(
		v1alpha1.Distribution(
			setting("spec.cluster.distribution"),
		),
		v1alpha1.ValidDistributions(),
	)
	cluster.Provider = canonical(
		v1alpha1.Provider(setting("spec.cluster.provider")), v1alpha1.ValidProviders(),
	)
	cluster.Connection.Context = strings.TrimSpace(
		envvar.Expand(setting("spec.cluster.connection.context")),
	)

	if cluster.Distribution == "" {
		cluster.Distribution = v1alpha1.DistributionVanilla
	}

	// KSail leaves the default provider out of the files that it writes.
	if cluster.Provider == "" && !isCloudDistribution(cluster.Distribution) {
		cluster.Provider = v1alpha1.ProviderDocker
	}

	return described
}

// canonical spells a value the way KSail does, so that "talos" also leads to the context of a Talos cluster.
func canonical[T ~string](value T, valid []T) T {
	for _, candidate := range valid {
		if strings.EqualFold(string(value), string(candidate)) {
			return candidate
		}
	}

	return value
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
// that the option stands for. An update with --name connects through the context derived from the name,
// so it can leave the cluster of a custom context even when the name is the same.
func (d describedCluster) nameOrContext(name string) (string, string, string) {
	inFile := v1alpha1.ClusterSpec{
		Distribution: d.Spec.Cluster.Distribution,
		Provider:     d.Spec.Cluster.Provider,
	}
	inFileContext := d.Spec.Cluster.Connection.Context

	switch {
	case name == "" || isCloudDistribution(inFile.Distribution):
		// The name of a cloud cluster comes from its own config, and KSail already refuses another
		// one for EKS.
		return "", "", ""
	case d.Metadata.Name != "" && d.Metadata.Name != name:
		return "name", d.Metadata.Name, name
	case d.Metadata.Name != "" && followsContextConvention(inFile, inFileContext):
		// Without --name, KSail derives this context from the name as well (see keepsConfiguredContext).
		return "", "", ""
	default:
		return "context", inFileContext,
			resolveCreatedContextName(inFile.Distribution, inFile.Provider, name)
	}
}

// targetOptions are the options of an update that say which cluster to change.
type targetOptions struct {
	name, context, provider, distribution string
	// clearsContext is set for --context "", which sets the context of the file aside.
	clearsContext bool
}

// targetOptionsOf reads the options from the command line only. Environment variables are part of the
// configuration.
func targetOptionsOf(cmd *cobra.Command) targetOptions {
	option := func(name string) string {
		if !cmd.Flags().Changed(name) {
			return ""
		}

		return cmd.Flags().Lookup(name).Value.String()
	}

	options := targetOptions{
		name:         option("name"),
		context:      option("context"),
		provider:     option("provider"),
		distribution: option("distribution"),
	}
	options.clearsContext = cmd.Flags().Changed("context") &&
		strings.TrimSpace(options.context) == ""

	return options
}

// targetedContext is the context that the options point at, or empty when they leave it alone.
func (d describedCluster) targetedContext(options targetOptions) string {
	if !options.clearsContext {
		return options.context
	}

	d.Spec.Cluster.Connection.Context = ""

	return cmp.Or(d.context(), "not set")
}

// differencesFromFile tells how the options of an update point at another cluster than the config file
// describes. An update applies the whole file, so a file for a small local cluster would otherwise
// change any cluster that --name or --provider points at.
func differencesFromFile(cmd *cobra.Command, configFile string) ([]string, error) {
	options := targetOptionsOf(cmd)
	if options == (targetOptions{}) {
		return nil, nil
	}

	described, err := readDescriptions(configFile)
	if err != nil {
		return nil, err
	}

	var differences []string

	compare := func(field, inFile, targeted string) {
		difference := fmt.Sprintf("%s is %s, not %s", field, targeted, inFile)
		if inFile != "" && targeted != "" && inFile != targeted &&
			!slices.Contains(differences, difference) {
			differences = append(differences, difference)
		}
	}
	// KSail reads providers and distributions without regard to case. Names and contexts are exact.
	compareAnyCase := func(field, inFile, targeted string) {
		if !strings.EqualFold(inFile, targeted) {
			compare(field, inFile, targeted)
		}
	}

	// A variable that is left over in the shell must not hide that the file was written for another cluster.
	compare(described.fileOnly.nameOrContext(options.name))
	compare(described.effective.nameOrContext(options.name))

	for _, cluster := range []describedCluster{described.recorded, described.effective} {
		compare("context", cluster.context(), cluster.targetedContext(options))
		compareAnyCase("provider", string(cluster.Spec.Cluster.Provider), options.provider)
		compareAnyCase(
			"distribution", string(cluster.Spec.Cluster.Distribution), options.distribution,
		)
	}

	return differences, nil
}

// confirmOtherCluster asks before an update of another cluster than the config file describes. It
// returns whether the update should proceed.
func confirmOtherCluster(
	cmd *cobra.Command,
	configFile, clusterName string,
	consent bool,
) (bool, error) {
	if configFile == "" {
		return confirmDefaults(cmd, clusterName, consent)
	}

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

// confirmDefaults asks before an update that names a cluster but has no config file. Everything that the
// options leave out then becomes a default, which can remove components from the cluster.
func confirmDefaults(cmd *cobra.Command, clusterName string, consent bool) (bool, error) {
	if targetOptionsOf(cmd) == (targetOptions{}) {
		return true, nil
	}

	return requireConsent(
		cmd, ErrNoConfigFileConsentRequired, consent,
		fmt.Sprintf(
			"no ksail.yaml was found, and the update would set everything that the options leave out on "+
				"cluster %q to the defaults of KSail",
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
