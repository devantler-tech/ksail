// Package bootstrapassets locates local release artifacts for a cluster creation.
package bootstrapassets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	chartloader "helm.sh/helm/v4/pkg/chart/loader"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
)

// Bootstrap asset filenames agreed by the producer and the installers.
const (
	CiliumChart      = "cilium.tgz"
	GatewayCRDs      = "gateway-api.yaml"
	HetznerChart     = "hcloud-ccm.tgz"
	HetznerResources = "hetzner-bootstrap.json"
	maxArchiveBytes  = 32 << 20
)

var errInvalidAsset = errors.New("invalid bootstrap asset")

type directoryKey struct{}

// WithDirectory binds the operator's selected asset directory to this creation.
func WithDirectory(ctx context.Context, directory string) (context.Context, error) {
	root, err := fsutil.EvalCanonicalPath(directory)
	if err != nil {
		return nil, fmt.Errorf("resolve bootstrap asset directory: %w", err)
	}

	info, err := os.Lstat(root)
	if err != nil {
		return nil, fmt.Errorf("read bootstrap asset directory: %w", err)
	}

	if !info.IsDir() {
		return nil, fmt.Errorf("%w: expected a directory", errInvalidAsset)
	}

	return context.WithValue(ctx, directoryKey{}, root), nil
}

// Path returns the selected local path, or an empty string on the online path.
func Path(ctx context.Context, file string) string {
	root, _ := ctx.Value(directoryKey{}).(string)
	if root == "" {
		return ""
	}

	return filepath.Join(root, file)
}

// ValidateFile checks the fixed asset path before any provider mutation.
func ValidateFile(path string, maxBytes int64) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("read bootstrap asset %s: %w", filepath.Base(path), err)
	}

	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBytes {
		return fmt.Errorf("%w: %s must be a nonempty regular file within the size limit",
			errInvalidAsset, filepath.Base(path))
	}

	return nil
}

// ValidateChart checks the local archive against the installer's release pins.
func ValidateChart(path, expectedName, expectedVersion string) error {
	err := ValidateFile(path, maxArchiveBytes)
	if err != nil {
		return err
	}

	data, err := chartloader.Load(path)
	if err != nil {
		return fmt.Errorf("load bootstrap chart %s: %w", filepath.Base(path), err)
	}

	chart, ok := data.(*chartv2.Chart)
	if !ok || chart.Metadata == nil ||
		chart.Metadata.Name != expectedName || chart.Metadata.Version != expectedVersion {
		return fmt.Errorf("%w: %s must contain %s %s",
			errInvalidAsset, filepath.Base(path), expectedName, expectedVersion)
	}

	return nil
}
