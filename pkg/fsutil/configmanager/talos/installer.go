package talos

import (
	"errors"
	"fmt"
	"strings"

	ksailv1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/bundle"
	taloscontainer "github.com/siderolabs/talos/pkg/machinery/config/container"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
)

var (
	errInstallerVersionRequired = errors.New(
		"set spec.cluster.talos.version to select the Image Factory installer release",
	)
	errMissingInstallerConfig = errors.New(
		"no installer configuration for Talos extensions (set UnattendedInstallConfig or machine.install)",
	)
	errConflictingInstallerImage = errors.New(
		"machine.install.image conflicts with UnattendedInstallConfig.installer.image",
	)
	errLegacyProvisioning = errors.New(
		"move machine.install disk and wipe settings to UnattendedInstallConfig.provisioning",
	)
	errLegacyInstallerSettings = errors.New(
		"machine.install contains legacy install settings incompatible with UnattendedInstallConfig",
	)
	errLegacyKernelCommandLine = errors.New(
		"UnattendedInstallConfig requires the UKI kernel command line; use Image Factory to include custom kernel arguments",
	)
)

// resolveInstallerVersion uses the exact release selected in ksail.yaml when supplied.
// An unpinned project can use a patched image or a known default only when its
// version matches the contract used to generate the configuration.
func resolveInstallerVersion(
	controlPlane talosconfig.Provider,
	version string,
	contract *talosconfig.VersionContract,
) (string, error) {
	version = strings.TrimSpace(version)
	if version != "" {
		return "v" + strings.TrimPrefix(version, "v"), nil
	}

	var tags []string

	if controlPlane != nil {
		if install := controlPlane.UnattendedInstallConfig(); install != nil {
			tags = append(tags, extractImageTag(install.InstallerImage()))
		}
	}

	if legacy := legacyInstaller(controlPlane); legacy != nil {
		tags = append(tags, extractImageTag(legacy.InstallImage))
	}

	tags = append(
		tags,
		extractImageTag(DefaultTalosImage),
		ksailv1alpha1.DefaultHetznerTalosVersion,
	)
	for _, tag := range tags {
		if tag == "" {
			continue
		}

		candidate, err := ParseVersionContract(tag)
		if err == nil && candidate.Major == contract.Major && candidate.Minor == contract.Minor {
			return "v" + strings.TrimPrefix(tag, "v"), nil
		}
	}

	return "", fmt.Errorf("config contract %s: %w", contract, errInstallerVersionRequired)
}

// extractImageTag extracts the tag from an OCI image reference.
// Strips any @digest suffix first, then extracts the tag after the last ":"
// only if it does not contain "/" (which would indicate a port, not a tag).
func extractImageTag(image string) string {
	if digestIdx := strings.Index(image, "@"); digestIdx >= 0 {
		image = image[:digestIdx]
	}

	if colonIdx := strings.LastIndex(image, ":"); colonIdx >= 0 {
		candidate := image[colonIdx+1:]
		if !strings.Contains(candidate, "/") {
			return candidate
		}
	}

	return ""
}

func patchBundleInstallers(configBundle *bundle.Bundle, image string, foldedKernelArgs bool) error {
	controlPlane, err := patchRoleInstaller(configBundle.ControlPlaneCfg, image, foldedKernelArgs)
	if err != nil {
		return fmt.Errorf("control plane installer: %w", err)
	}

	worker, err := patchRoleInstaller(configBundle.WorkerCfg, image, foldedKernelArgs)
	if err != nil {
		return fmt.Errorf("worker installer: %w", err)
	}

	configBundle.ControlPlaneCfg = controlPlane
	configBundle.WorkerCfg = worker

	return nil
}

//nolint:staticcheck // Talos still supports legacy installation for older contracts or explicit opt-outs.
func patchRoleInstaller(
	provider talosconfig.Provider,
	image string,
	foldedKernelArgs bool,
) (talosconfig.Provider, error) {
	if provider != nil {
		if install := provider.UnattendedInstallConfig(); install != nil {
			return patchUnattendedInstaller(
				provider,
				install.InstallerImage(),
				image,
				foldedKernelArgs,
			)
		}
	}

	if provider == nil || image == "" {
		return provider, nil
	}

	patched, err := provider.PatchV1Alpha1(func(cfg *v1alpha1.Config) error {
		if cfg.MachineConfig == nil || cfg.MachineConfig.MachineInstall == nil {
			return errMissingInstallerConfig
		}

		legacy := cfg.MachineConfig.MachineInstall
		legacy.InstallImage = image

		if foldedKernelArgs {
			legacy.InstallExtraKernelArgs = nil
			legacy.InstallGrubUseUKICmdline = new(true)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("patch legacy installer: %w", err)
	}

	return patched, nil
}

func patchUnattendedInstaller(
	provider talosconfig.Provider,
	nativeImage, image string,
	foldedKernelArgs bool,
) (talosconfig.Provider, error) {
	if legacy := legacyInstaller(provider); legacy != nil {
		err := validateLegacyInstallerForUnattended(legacy)
		if err != nil {
			return nil, err
		}

		provider, image, err = reconcileLegacyInstaller(
			provider,
			legacy,
			nativeImage,
			image,
			foldedKernelArgs,
		)
		if err != nil {
			return nil, err
		}
	}

	if image == "" {
		return provider, nil
	}

	patched, err := taloscontainer.PatchDocument(
		provider, func(doc *talosruntime.UnattendedInstallConfigV1Alpha1) error {
			doc.Installer.Image = image

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("patch unattended installer: %w", err)
	}

	return patched, nil
}

//nolint:staticcheck // Legacy patches can temporarily add a second installer representation.
func legacyInstaller(provider talosconfig.Provider) *v1alpha1.InstallConfig {
	if provider == nil {
		return nil
	}

	raw := provider.RawV1Alpha1()
	if raw == nil || raw.MachineConfig == nil {
		return nil
	}

	return raw.MachineConfig.MachineInstall
}

//nolint:staticcheck // Consume only legacy settings with an exact equivalent before removing the conflicting block.
func reconcileLegacyInstaller(
	provider talosconfig.Provider,
	legacy *v1alpha1.InstallConfig,
	nativeImage, image string,
	foldedKernelArgs bool,
) (talosconfig.Provider, string, error) {
	if !foldedKernelArgs && (len(legacy.InstallExtraKernelArgs) > 0 ||
		(legacy.InstallGrubUseUKICmdline != nil && !*legacy.InstallGrubUseUKICmdline)) {
		return nil, "", errLegacyKernelCommandLine
	}

	if image == "" && legacy.InstallImage != "" {
		if nativeImage != "" && nativeImage != legacy.InstallImage {
			return nil, "", errConflictingInstallerImage
		}

		image = legacy.InstallImage
	}

	patched, err := provider.PatchV1Alpha1(func(cfg *v1alpha1.Config) error {
		cfg.MachineConfig.MachineInstall = nil

		return nil
	})
	if err != nil {
		return nil, "", fmt.Errorf("remove legacy installer: %w", err)
	}

	return patched, image, nil
}

//nolint:staticcheck // Detect legacy settings we cannot safely discard or translate.
func validateLegacyInstallerForUnattended(legacy *v1alpha1.InstallConfig) error {
	if legacy.InstallDisk != "" || legacy.InstallDiskSelector != nil || legacy.InstallWipe != nil {
		return errLegacyProvisioning
	}

	if len(legacy.InstallExtensions) > 0 || legacy.InstallBootloader != nil ||
		legacy.InstallLegacyBIOSSupport != nil {
		return errLegacyInstallerSettings
	}

	return nil
}
