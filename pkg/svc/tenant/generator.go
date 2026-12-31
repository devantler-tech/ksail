package tenant

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	kustomizationgenerator "github.com/devantler-tech/ksail/v7/pkg/fsutil/generator/kustomization"
	yamlgenerator "github.com/devantler-tech/ksail/v7/pkg/fsutil/generator/yaml"
	ktypes "sigs.k8s.io/kustomize/api/types"
)

// Generate renders all manifests before publishing the complete tenant directory.
// With Force, the previous directory stays intact until its replacement is ready.
func Generate(opts Options) error {
	opts.ResolveDefaults()

	err := opts.Validate()
	if err != nil {
		return err
	}

	tenantDir := filepath.Join(opts.OutputDir, opts.Name)

	info, err := os.Lstat(tenantDir)
	switch {
	case err != nil && !os.IsNotExist(err):
		return fmt.Errorf("checking tenant directory: %w", err)
	case err == nil && !info.IsDir():
		return fmt.Errorf("%w: %q exists but is not a directory", ErrTenantAlreadyExists, tenantDir)
	case err == nil && !opts.Force:
		return fmt.Errorf("%w: %q, use --force to overwrite", ErrTenantAlreadyExists, tenantDir)
	}

	files, err := renderManifests(opts)
	if err != nil {
		return err
	}

	return writeManifests(tenantDir, files, info != nil, os.Rename)
}

func renderManifests(opts Options) (map[string]string, error) {
	files, err := GenerateRBACManifests(opts)
	if err != nil {
		return nil, fmt.Errorf("generating RBAC manifests: %w", err)
	}

	syncFiles, err := generateTypeSpecificManifests(opts)
	if err != nil {
		return nil, err
	}

	maps.Copy(files, syncFiles)

	generators := []func(Options) (map[string]string, error){
		GenerateNetworkPolicyManifests,
		GenerateResourceQuotaManifests,
		GenerateLimitRangeManifests,
	}

	for _, generate := range generators {
		extra, err := generate(opts)
		if err != nil {
			return nil, fmt.Errorf("generating production manifests: %w", err)
		}

		maps.Copy(files, extra)
	}

	kustomization := &ktypes.Kustomization{Resources: slices.Sorted(maps.Keys(files))}

	content, err := kustomizationgenerator.NewGenerator().
		Generate(kustomization, yamlgenerator.Options{})
	if err != nil {
		return nil, fmt.Errorf("generating kustomization.yaml: %w", err)
	}

	files["kustomization.yaml"] = content

	return files, nil
}

func generateTypeSpecificManifests(opts Options) (map[string]string, error) {
	switch opts.TenantType {
	case TypeFlux:
		fluxFiles, err := GenerateFluxSyncManifests(opts)
		if err != nil {
			return nil, fmt.Errorf("generating Flux manifests: %w", err)
		}

		return fluxFiles, nil
	case TypeArgoCD:
		argoFiles, err := GenerateArgoCDManifests(opts)
		if err != nil {
			return nil, fmt.Errorf("generating ArgoCD manifests: %w", err)
		}

		return argoFiles, nil
	case TypeKubectl:
		return map[string]string{}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrInvalidType, opts.TenantType)
	}
}

const tenantDirPermissions = 0o750

// Stage beside the destination so publishing and restoring use same-filesystem renames.
func writeManifests(
	dir string, files map[string]string, replace bool, rename func(string, string) error,
) error {
	parent := filepath.Dir(dir)

	err := os.MkdirAll(parent, tenantDirPermissions)
	if err != nil {
		return fmt.Errorf("creating tenant output directory: %w", err)
	}

	stage, err := os.MkdirTemp(parent, ".ksail-tenant-*")
	if err != nil {
		return fmt.Errorf("staging tenant: %w", err)
	}

	next := filepath.Join(stage, "new")
	previous := filepath.Join(stage, "previous")

	// Never remove the backup on a failed restore. Remove only an empty staging directory.
	defer func() {
		_ = os.RemoveAll(next)
		_ = os.Remove(stage)
	}()

	for name, content := range files {
		_, err = fsutil.TryWriteFileWithin(stage, filepath.Join("new", name), content, false)
		if err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
	}

	if replace {
		err = rename(dir, previous)
		if err != nil {
			return fmt.Errorf("backing up tenant: %w", err)
		}
	}

	err = rename(next, dir)
	if err == nil {
		_ = os.RemoveAll(previous)

		return nil
	}

	if replace {
		restoreErr := rename(previous, dir)
		if restoreErr != nil {
			return fmt.Errorf(
				"publishing tenant: %w, restoring from %s: %w",
				err, previous, restoreErr,
			)
		}
	}

	return fmt.Errorf("publishing tenant: %w", err)
}
