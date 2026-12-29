package chat

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	cliflags "github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

// errInvalidReasoningEffort is returned when a reasoning-effort value is not
// one of the accepted levels.
var errInvalidReasoningEffort = errors.New(
	"invalid reasoning effort: must be low, medium, or high",
)

// flags holds parsed flags for the chat command.
type flags struct {
	provider        v1alpha1.AIProvider
	model           string
	reasoningEffort string
	baseURL         string
	apiKeyEnvVar    string
	wireAPI         string
	azureAPIVersion string
	streaming       bool
	timeout         time.Duration
	useTUI          bool
}

// parseChatFlags extracts and resolves chat command flags.
func parseChatFlags(cmd *cobra.Command) (flags, error) {
	providerFlag, _ := cmd.Flags().GetString("provider")
	modelFlag, _ := cmd.Flags().GetString("model")
	reasoningEffortFlag, _ := cmd.Flags().GetString("reasoning-effort")
	baseURLFlag, _ := cmd.Flags().GetString("base-url")
	apiKeyEnvVarFlag, _ := cmd.Flags().GetString("api-key-env")
	wireAPIFlag, _ := cmd.Flags().GetString("wire-api")
	azureAPIVersionFlag, _ := cmd.Flags().GetString("azure-api-version")

	// Validate reasoning effort if provided via flag
	err := validateReasoningEffort(reasoningEffortFlag)
	if err != nil {
		return flags{}, err
	}

	streaming, _ := cmd.Flags().GetBool("streaming")
	timeout, _ := cmd.Flags().GetDuration("timeout")
	useTUI, _ := cmd.Flags().GetBool("tui")

	cfg, err := loadChatConfig(cmd)
	if err != nil {
		return flags{}, err
	}

	// Determine model: flag > config > "" (auto)
	model := resolveModel(modelFlag, cfg.Model)

	// Determine reasoning effort: flag > config > ""
	reasoningEffort, err := resolveReasoningEffort(reasoningEffortFlag, cfg.ReasoningEffort)
	if err != nil {
		return flags{}, err
	}

	return flags{
		provider: v1alpha1.AIProvider(resolveString(
			providerFlag,
			string(cfg.Provider),
			cmd.Flags().Changed("provider"),
		)),
		model:           model,
		reasoningEffort: reasoningEffort,
		baseURL:         resolveString(baseURLFlag, cfg.BaseURL, cmd.Flags().Changed("base-url")),
		apiKeyEnvVar: resolveString(
			apiKeyEnvVarFlag,
			cfg.APIKeyEnvVar,
			cmd.Flags().Changed("api-key-env"),
		),
		wireAPI: resolveString(wireAPIFlag, cfg.WireAPI, cmd.Flags().Changed("wire-api")),
		azureAPIVersion: resolveString(
			azureAPIVersionFlag,
			cfg.AzureAPIVersion,
			cmd.Flags().Changed("azure-api-version"),
		),
		streaming: streaming,
		timeout:   timeout,
		useTUI:    useTUI,
	}, nil
}

func (f flags) chatSpec() v1alpha1.ChatSpec {
	return v1alpha1.ChatSpec{
		Provider:        f.provider,
		Model:           f.model,
		ReasoningEffort: f.reasoningEffort,
		BaseURL:         f.baseURL,
		APIKeyEnvVar:    f.apiKeyEnvVar,
		WireAPI:         f.wireAPI,
		AzureAPIVersion: f.azureAPIVersion,
	}
}

func resolveString(flagValue, configValue string, flagChanged bool) string {
	if flagChanged {
		return flagValue
	}

	return configValue
}

func validateReasoningEffort(effort string) error {
	if effort == "" {
		return nil
	}

	switch effort {
	case "low", "medium", "high":
		return nil
	default:
		return fmt.Errorf("%w: %q", errInvalidReasoningEffort, effort)
	}
}

func resolveModel(flagValue, configValue string) string {
	if flagValue != "" {
		return flagValue
	}

	if configValue != "" && configValue != "auto" {
		return configValue
	}

	return ""
}

func resolveReasoningEffort(flagValue, configValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}

	if configValue != "" {
		err := validateReasoningEffort(configValue)
		if err != nil {
			return "", fmt.Errorf("%w: %q (from config)", errInvalidReasoningEffort, configValue)
		}

		return configValue, nil
	}

	return "", nil
}

// chatConfig holds configuration values loaded from the project configuration.
type chatConfig = v1alpha1.ChatSpec

// loadChatConfig requires the explicitly selected config and treats the default file as optional.
func loadChatConfig(cmd *cobra.Command) (chatConfig, error) {
	configPath, err := cliflags.GetConfigPath(cmd)
	if err != nil {
		return chatConfig{}, fmt.Errorf("get config path: %w", err)
	}

	cfg, err := readChatConfig(cmp.Or(configPath, "ksail.yaml"))
	if configPath == "" {
		return cfg, nil
	}

	return cfg, err
}

func readChatConfig(configPath string) (chatConfig, error) {
	canonicalPath, err := fsutil.EvalCanonicalPath(configPath)
	if err != nil {
		return chatConfig{}, fmt.Errorf("resolve chat config %q: %w", configPath, err)
	}

	data, err := os.ReadFile(canonicalPath) //nolint:gosec // canonicalized above
	if err != nil {
		return chatConfig{}, fmt.Errorf("read chat config %q: %w", configPath, err)
	}

	var config v1alpha1.Cluster

	err = yaml.Unmarshal(data, &config)
	if err != nil {
		return chatConfig{}, fmt.Errorf("parse chat config %q: %w", configPath, err)
	}

	return config.Spec.Chat, nil
}
