package cluster

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/envvar"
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

const providerKey = "spec.cluster.provider"

// loadedConfig is what KSail loaded for an update.
type loadedConfig struct {
	settings *viper.Viper
	// content is the config file, or nil without one.
	content []byte
	// contextOption is --context as typed. The option itself holds the context that KSail settled on.
	contextOption string
}

// clusterIdentity is what tells one cluster from another.
type clusterIdentity struct {
	name, context string
	// writtenContext is the context before KSail expands variables in it or derives one from the name.
	writtenContext string
	// environmentContext is the context from the environment, when it adds or replaces the one in the file.
	environmentContext string
	distribution       v1alpha1.Distribution
	provider           v1alpha1.Provider
}

// identityInFile tells which cluster the config file was written for. The environment adds only what the
// file leaves out, so a variable that is left over in the shell cannot hide another cluster in the file. A file
// that leaves out the provider means the default one, because KSail writes it that way. So a provider from the
// environment is another cluster. It reads the content that KSail loaded: the file itself can have changed since.
func identityInFile(config *viper.Viper, content []byte) (clusterIdentity, error) {
	fileOnly := viper.New()
	fileOnly.SetConfigType("yaml")

	err := fileOnly.ReadConfig(bytes.NewReader(content))
	if err != nil {
		return clusterIdentity{}, fmt.Errorf("parse config file: %w", err)
	}

	inFile := identityFrom(func(key string) string {
		if key == providerKey {
			return fileOnly.GetString(key)
		}

		return cmp.Or(fileOnly.GetString(key), loadedSetting(config, key))
	})

	loadedContext := loadedSetting(config, "spec.cluster.connection.context")
	if loadedContext != fileOnly.GetString("spec.cluster.connection.context") {
		inFile.environmentContext = strings.TrimSpace(envvar.Expand(loadedContext))
	}

	// The context alone also tells which cluster the file was written for. A name from the environment does
	// not replace it.
	recorded := identityFrom(fileOnly.GetString)
	if recorded.name == "" && recorded.context != "" {
		inFile.name = ""
	}

	// KSail derives the context from the name, unless the context is a custom one (see
	// keepsConfiguredContext) or belongs to EKS (see createdContextName).
	spec := v1alpha1.ClusterSpec{Distribution: inFile.distribution, Provider: inFile.provider}
	if inFile.name != "" && inFile.distribution != v1alpha1.DistributionEKS &&
		(inFile.context == "" || followsContextConvention(spec, inFile.context)) {
		inFile.context = resolveCreatedContextName(
			inFile.distribution,
			inFile.provider,
			inFile.name,
		)
	}

	return inFile, nil
}

// loadedSetting is a setting the way KSail loads it. Viper also returns the value of a variable that belongs to
// no setting, and that one never reaches the configuration.
func loadedSetting(config *viper.Viper, key string) string {
	if !slices.Contains(config.AllKeys(), key) {
		return ""
	}

	return config.GetString(key)
}

func identityFrom(setting func(key string) string) clusterIdentity {
	writtenContext := setting("spec.cluster.connection.context")
	// Of these settings, KSail expands variables only in the context.
	identity := clusterIdentity{
		name:           setting("metadata.name"),
		context:        strings.TrimSpace(envvar.Expand(writtenContext)),
		writtenContext: strings.TrimSpace(writtenContext),
		distribution: canonical(
			v1alpha1.Distribution(setting("spec.cluster.distribution")),
			v1alpha1.ValidDistributions(),
		),
		provider: canonical(
			v1alpha1.Provider(setting(providerKey)), v1alpha1.ValidProviders(),
		),
	}

	if identity.distribution == "" {
		identity.distribution = v1alpha1.DistributionVanilla
	}

	// KSail leaves the default provider out of the files that it writes.
	if identity.provider == "" && !isCloudDistribution(identity.distribution) {
		identity.provider = v1alpha1.ProviderDocker
	}

	return identity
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
	return slices.Contains([]v1alpha1.Distribution{
		v1alpha1.DistributionEKS, v1alpha1.DistributionGKE, v1alpha1.DistributionAKS,
	}, distribution)
}

// identityOfTarget tells which cluster the update changes: the configuration after the options, the
// environment and the name are applied to it.
func identityOfTarget(target *v1alpha1.Cluster, nameOption string) clusterIdentity {
	return clusterIdentity{
		name:         cmp.Or(nameOption, target.Name),
		context:      strings.TrimSpace(target.Spec.Cluster.Connection.Context),
		distribution: canonical(target.Spec.Cluster.Distribution, v1alpha1.ValidDistributions()),
		provider:     canonical(target.Spec.Cluster.Provider, v1alpha1.ValidProviders()),
	}
}

// optionValue is the value of an option that stands on the command line. Environment variables are part of
// the configuration.
func optionValue(cmd *cobra.Command, name string) string {
	if !cmd.Flags().Changed(name) {
		return ""
	}

	return cmd.Flags().Lookup(name).Value.String()
}

// pointsAtCluster reports whether the options say which cluster to change. --context "" does as well: it
// sets the context of the file aside.
func pointsAtCluster(cmd *cobra.Command) bool {
	return cmd.Flags().Changed("context") ||
		slices.ContainsFunc([]string{"name", "provider", "distribution"}, func(name string) bool {
			return optionValue(cmd, name) != ""
		})
}

// shownContexts tells how the question shows a context. A variable can hold a secret, so its value stays out.
func shownContexts(inFile clusterIdentity, writtenValue, contextOption string) map[string]string {
	shown := map[string]string{writtenValue: inFile.writtenContext}

	if inFile.environmentContext != "" {
		shown[inFile.environmentContext] = "one from the environment"
	}

	if contextOption != "" {
		shown[contextOption] = contextOption
	}

	if envvar.Expand(contextOption) != contextOption {
		shown[contextOption] += " (KSail expands variables only in the config file)"
	}

	return shown
}

// differencesFromFile tells how the target of an update differs from the cluster that the config file
// describes. An update applies the whole file, so a file for a small local cluster would otherwise change
// any cluster that --name or --provider points at.
func differencesFromFile(
	cmd *cobra.Command, config loadedConfig, target *v1alpha1.Cluster,
) ([]string, error) {
	inFile, err := identityInFile(config.settings, config.content)
	if err != nil {
		return nil, err
	}

	var differences []string

	contextOption := strings.TrimSpace(config.contextOption)
	writtenValue := strings.TrimSpace(envvar.Expand(inFile.writtenContext))
	shown := shownContexts(inFile, writtenValue, contextOption)

	compare := func(field, inFile, targeted string, shown map[string]string) {
		difference := fmt.Sprintf(
			"%s is %s, not %s",
			field,
			cmp.Or(shown[targeted], targeted),
			cmp.Or(shown[inFile], inFile),
		)
		if inFile != "" && targeted != "" && inFile != targeted &&
			!slices.Contains(differences, difference) {
			differences = append(differences, difference)
		}
	}

	targeted := identityOfTarget(target, optionValue(cmd, "name"))

	// The name of an EKS cluster comes from its own config, and KSail already refuses another one.
	if inFile.distribution != v1alpha1.DistributionEKS {
		compare("name", inFile.name, targeted.name, nil)
	}

	// KSail can replace the context of the option by the one that belongs to the name. An option that asks for
	// another cluster than the file still needs an answer.
	if contextOption != writtenValue {
		compare("context", inFile.context, contextOption, shown)
	}

	compare("context", inFile.context, cmp.Or(targeted.context, "not set"), shown)
	compare("provider", string(inFile.provider), string(targeted.provider), nil)
	compare("distribution", string(inFile.distribution), string(targeted.distribution), nil)

	return differences, nil
}

// confirmOtherCluster asks before an update of another cluster than the config file describes. It
// returns whether the update should proceed.
func confirmOtherCluster(
	cmd *cobra.Command,
	config loadedConfig,
	clusterName string,
	target *v1alpha1.Cluster,
	consent bool,
) (bool, error) {
	if !pointsAtCluster(cmd) {
		return true, nil
	}

	if config.content == nil {
		return confirmDefaults(cmd, clusterName, consent)
	}

	differences, err := differencesFromFile(cmd, config, target)
	if err != nil || len(differences) == 0 {
		return err == nil, err
	}

	return requireConsent(
		cmd, ErrOtherClusterConsentRequired, consent,
		fmt.Sprintf(
			"%s describes another cluster (%s), and the update would change cluster %q to match the file",
			config.settings.ConfigFileUsed(),
			strings.Join(differences, "; "),
			clusterName,
		),
	)
}

// confirmDefaults asks before an update that names a cluster but has no config file. Everything that the
// options leave out then becomes a default, which can remove components from the cluster.
func confirmDefaults(cmd *cobra.Command, clusterName string, consent bool) (bool, error) {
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
		loadedConfig{
			settings:      o.cfgManager.Viper,
			content:       o.cfgManager.ConfigContent(),
			contextOption: o.cfgManager.TypedFlag("context"),
		},
		o.clusterName,
		o.ctx.ClusterCfg,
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

// confirmChanges asks before changes that remove, reboot, wipe or replace nodes. It returns whether
// rolling node replacement is authorized, and whether the update should proceed. A wipe needs
// --force-drain; without it the update is refused before it asks anything. It does not ask again
// about changes that the user agreed to before a version upgrade.
func (o *updateOrchestrator) confirmChanges(diff *clusterupdate.UpdateResult) (bool, bool, error) {
	if diff.HasWipeRequired() && !o.forceDrain {
		return false, false, fmt.Errorf(
			"%w: %d change(s) wipe a disk partition on the nodes; pass --force-drain to allow it, or see "+
				"https://ksail.devantler.tech/guides/talos-disk-encryption/ for the manual steps",
			clusterupdate.ErrWipeRequired,
			len(diff.WipeRequired),
		)
	}

	if o.agreed.covers(diff) {
		return o.agreed.rolling, true, nil
	}

	proceed, err := confirmNodeRemoval(o.cmd, o.clusterName, diff, o.consent)
	if err != nil || !proceed {
		return false, false, err
	}

	allowRolling, proceed, err := confirmDisruptiveChanges(o.cmd, diff, o.consent)
	if err != nil || !proceed {
		return false, false, err
	}

	return allowRolling, true, o.checkServerReplacementAllowed(diff, allowRolling)
}
