// Package bootstrapassets locates local release artifacts for a cluster creation.
package bootstrapassets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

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
	MaxGatewayBytes  = 10 << 20
	MaxResourceBytes = 1024
	maxArchiveBytes  = 32 << 20
	verifiedFileMode = 0o400
)

var errInvalidAsset = errors.New("invalid bootstrap asset")

type assetSpec struct {
	name string
	size int64
}

type directoryKey struct{}

// WithDirectory binds the operator's selected asset directory to this creation.
func WithDirectory(ctx context.Context, directory string) (context.Context, error) {
	root, err := resolveDirectory(directory)
	if err != nil {
		return nil, err
	}

	return context.WithValue(ctx, directoryKey{}, root), nil
}

func resolveDirectory(directory string) (string, error) {
	root, err := fsutil.EvalCanonicalPath(directory)
	if err != nil {
		return "", fmt.Errorf("resolve bootstrap asset directory: %w", err)
	}

	info, err := os.Lstat(root)
	if err != nil {
		return "", fmt.Errorf("read bootstrap asset directory: %w", err)
	}

	if !info.IsDir() {
		return "", fmt.Errorf("%w: expected a directory", errInvalidAsset)
	}

	return root, nil
}

// Path returns the selected local path, or an empty string on the online path.
func Path(ctx context.Context, file string) string {
	root, _ := ctx.Value(directoryKey{}).(string)
	if root == "" {
		return ""
	}

	return filepath.Join(root, file)
}

// StageVerified copies exactly the pinned assets to a private per-creation directory.
// The caller must supply digests from its separately authenticated release or recovery plan.
func StageVerified(
	ctx context.Context,
	directory string,
	pins []string,
) (context.Context, func(), error) {
	assets := []assetSpec{
		{CiliumChart, maxArchiveBytes},
		{GatewayCRDs, MaxGatewayBytes},
		{HetznerChart, maxArchiveBytes},
		{HetznerResources, MaxResourceBytes},
	}

	expected, err := parsePins(pins, assets)
	if err != nil {
		return nil, nil, err
	}

	source, err := resolveDirectory(directory)
	if err != nil {
		return nil, nil, err
	}

	root, err := os.OpenRoot(source)
	if err != nil {
		return nil, nil, fmt.Errorf("open bootstrap asset directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	staging, err := os.MkdirTemp("", "ksail-bootstrap-")
	if err != nil {
		return nil, nil, fmt.Errorf("create private bootstrap asset directory: %w", err)
	}

	cleanup := func() { _ = os.RemoveAll(staging) }

	for _, asset := range assets {
		err = stageAsset(root, asset, filepath.Join(staging, asset.name), expected[asset.name])
		if err != nil {
			cleanup()

			return nil, nil, err
		}
	}

	return context.WithValue(ctx, directoryKey{}, staging), cleanup, nil
}

func parsePins(pins []string, assets []assetSpec) (map[string]string, error) {
	expected := make(map[string]string, len(assets))

	for _, pin := range pins {
		name, digest, valid := strings.Cut(pin, "=")

		decoded, err := hex.DecodeString(digest)
		if !valid || err != nil || len(decoded) != sha256.Size ||
			digest != strings.ToLower(digest) ||
			expected[name] != "" {
			return nil, fmt.Errorf("%w: expected one lowercase SHA-256 pin per bootstrap asset",
				errInvalidAsset)
		}

		expected[name] = digest
	}

	if len(expected) != len(assets) {
		return nil, fmt.Errorf("%w: expected exactly %d bootstrap asset pins",
			errInvalidAsset, len(assets))
	}

	for _, asset := range assets {
		if expected[asset.name] == "" {
			return nil, fmt.Errorf("%w: missing SHA-256 pin for %s", errInvalidAsset, asset.name)
		}
	}

	return expected, nil
}

func stageAsset(root *os.Root, asset assetSpec, destination, expected string) error {
	info, err := root.Lstat(asset.name)
	if err != nil {
		return fmt.Errorf("read bootstrap asset %s: %w", asset.name, err)
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s must be a regular file", errInvalidAsset, asset.name)
	}

	data, err := readRegularFile(root, asset)
	if err != nil {
		return err
	}

	sum := sha256.Sum256(data)
	if len(data) == 0 || int64(len(data)) > asset.size || hex.EncodeToString(sum[:]) != expected {
		return fmt.Errorf("%w: SHA-256 or size mismatch for %s", errInvalidAsset, asset.name)
	}

	err = os.WriteFile(destination, data, verifiedFileMode)
	if err != nil {
		return fmt.Errorf("stage bootstrap asset %s: %w", asset.name, err)
	}

	return nil
}

// readRegularFile reads at most one byte past the asset's size limit. Opening must not wait for a
// writer when a named pipe has replaced the checked file, so it checks the opened file again.
func readRegularFile(root *os.Root, asset assetSpec) ([]byte, error) {
	file, err := root.OpenFile(asset.name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open bootstrap asset %s: %w", asset.name, err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("check bootstrap asset %s: %w", asset.name, err)
	}

	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s must be a regular file", errInvalidAsset, asset.name)
	}

	data, err := io.ReadAll(io.LimitReader(file, asset.size+1))
	if err != nil {
		return nil, fmt.Errorf("read bootstrap asset %s: %w", asset.name, err)
	}

	return data, nil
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
