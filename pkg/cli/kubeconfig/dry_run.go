package kubeconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	dryRunKubeconfigName = "config"
	dryRunKubeconfigMode = 0o600
)

// NewDryRunCopy prepares a private kubeconfig path that callers can refresh during a dry run.
// The returned cleanup removes the temporary directory and any files the refresh wrote there.
// If the original is absent, the returned path has no file until the caller refreshes it.
func NewDryRunCopy(clusterCfg *v1alpha1.Cluster) (string, func() error, error) {
	source, err := GetKubeconfigPathFromConfig(clusterCfg)
	if err != nil {
		return "", nil, err
	}

	dir, err := os.MkdirTemp("", "ksail-update-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temporary kubeconfig directory: %w", err)
	}

	cleanup := func() error {
		removeErr := os.RemoveAll(dir)
		if removeErr != nil {
			return fmt.Errorf("remove temporary kubeconfig: %w", removeErr)
		}

		return nil
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", nil, errors.Join(
			fmt.Errorf("open temporary kubeconfig directory: %w", err),
			cleanup(),
		)
	}

	copyErr := copyForDryRun(source, root)

	closeErr := root.Close()
	if closeErr != nil {
		copyErr = errors.Join(
			copyErr,
			fmt.Errorf("close temporary kubeconfig directory: %w", closeErr),
		)
	}

	if copyErr != nil {
		return "", nil, errors.Join(copyErr, cleanup())
	}

	return filepath.Join(dir, dryRunKubeconfigName), cleanup, nil
}

func copyForDryRun(source string, destination *os.Root) error {
	canonical, err := fsutil.EvalCanonicalPath(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("canonicalize kubeconfig path: %w", err)
	}

	data, err := os.ReadFile(canonical) //nolint:gosec // canonicalized kubeconfig path
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("read kubeconfig for dry run: %w", err)
	}

	// Preserve malformed files for the normal refresh error handling. For valid files,
	// client-go resolves relative references against the path used to load the original.
	config, parseErr := clientcmd.Load(data)
	if parseErr == nil {
		err = clientcmd.ResolveConfigPaths(config, filepath.Dir(source))
		if err != nil {
			return fmt.Errorf("resolve kubeconfig file references: %w", err)
		}

		data, err = clientcmd.Write(*config)
		if err != nil {
			return fmt.Errorf("serialize kubeconfig for dry run: %w", err)
		}
	}

	err = destination.WriteFile(dryRunKubeconfigName, data, dryRunKubeconfigMode)
	if err != nil {
		return fmt.Errorf("write temporary kubeconfig: %w", err)
	}

	return nil
}
