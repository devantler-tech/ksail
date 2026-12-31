package state

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
)

const nestedDeleteFileName = "nested-delete.json"

var (
	errNestedDeleteStateChanged = errors.New("saved state changed since the nested delete began")
	errIncompleteNestedDelete   = errors.New("incomplete nested delete receipt")
)

// NestedDeleteReceipt binds a confirmed delete to a host and the child connection it owned.
// The receipt authorizes only local cleanup, once the same host reports the namespaces absent.
type NestedDeleteReceipt struct {
	HostUID        string            `json:"hostUID"`
	Namespace      string            `json:"namespace"`
	NamespaceUID   string            `json:"namespaceUID"`
	KubeconfigPath string            `json:"kubeconfigPath"`
	Contexts       map[string]string `json:"contexts"`
	Spec           nestedStateFile   `json:"spec"`
	TTL            nestedStateFile   `json:"ttl"`
}

type nestedStateFile struct {
	Digest   string    `json:"digest"`
	Modified time.Time `json:"modified"`
}

// SaveNestedDeleteReceipt snapshots the exact spec and TTL before the provider deletion.
func SaveNestedDeleteReceipt(
	ctx context.Context,
	clusterName string,
	expectedSpec *v1alpha1.ClusterSpec,
	receipt *NestedDeleteReceipt,
) error {
	return withNamedLock(ctx, clusterName, "state", "cluster state", func() error {
		return saveNestedDeleteReceipt(clusterName, expectedSpec, receipt)
	})
}

func saveNestedDeleteReceipt(
	clusterName string,
	expectedSpec *v1alpha1.ClusterSpec,
	receipt *NestedDeleteReceipt,
) error {
	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return err
	}

	root, err := openNestedStateRoot(dir)
	if err != nil {
		return err
	}
	if root == nil {
		return errNestedDeleteStateChanged
	}
	defer func() { _ = root.Close() }()

	specFile, raw, err := readNestedStateFile(root, specFileName)
	if err != nil {
		return err
	}

	current, err := parseClusterSpec(filepath.Join(dir, specFileName), raw)
	if err != nil {
		return err
	}

	if !reflect.DeepEqual(current, expectedSpec) || current.Provider != v1alpha1.ProviderKubernetes {
		return errNestedDeleteStateChanged
	}

	ttlFile, _, err := readNestedStateFile(root, ttlFileName)
	if err != nil {
		return err
	}

	receipt.Spec, receipt.TTL = specFile, ttlFile
	data, err := json.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("encode nested delete receipt: %w", err)
	}

	err = fsutil.AtomicWriteFile(filepath.Join(dir, nestedDeleteFileName), data, filePermissions)
	if err != nil {
		return fmt.Errorf("save nested delete receipt: %w", err)
	}

	return nil
}

// LoadNestedDeleteReceipt returns nil when no confirmed delete was recorded for this name.
func LoadNestedDeleteReceipt(clusterName string) (*NestedDeleteReceipt, error) {
	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return nil, err
	}
	root, err := openNestedStateRoot(dir)
	if err != nil || root == nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	return loadNestedDeleteReceipt(root)
}

func loadNestedDeleteReceipt(root *os.Root) (*NestedDeleteReceipt, error) {
	_, data, err := readNestedStateFile(root, nestedDeleteFileName)
	if err != nil || data == nil {
		return nil, err
	}

	var receipt NestedDeleteReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, fmt.Errorf("decode nested delete receipt: %w", err)
	}

	if receipt.HostUID == "" || receipt.Namespace == "" || receipt.NamespaceUID == "" ||
		receipt.KubeconfigPath == "" || len(receipt.Contexts) == 0 ||
		receipt.Spec.Digest == "" {
		return nil, errIncompleteNestedDelete
	}

	return &receipt, nil
}

// FinishNestedDelete removes only the recorded state and leaves all other files, including
// region-scoped EKS records, in place. The receipt is kept until all cleanup succeeds.
func FinishNestedDelete(
	ctx context.Context,
	clusterName string,
	receipt *NestedDeleteReceipt,
	cleanupKubeconfig func() error,
) error {
	return withNamedLock(ctx, clusterName, "state", "cluster state", func() error {
		return finishNestedDelete(clusterName, receipt, cleanupKubeconfig)
	})
}

func finishNestedDelete(
	clusterName string,
	receipt *NestedDeleteReceipt,
	cleanupKubeconfig func() error,
) error {
	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return err
	}
	root, err := openNestedStateRoot(dir)
	if err != nil {
		return err
	}
	if root == nil {
		return errNestedDeleteStateChanged
	}
	defer func() { _ = root.Close() }()

	current, err := loadNestedDeleteReceipt(root)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, receipt) {
		return errNestedDeleteStateChanged
	}

	names := []string{ttlFileName, specFileName}
	files := []nestedStateFile{receipt.TTL, receipt.Spec}
	for i, name := range names {
		if err := verifyNestedStateFile(root, name, files[i]); err != nil {
			return err
		}
	}

	if err := cleanupKubeconfig(); err != nil {
		return fmt.Errorf("clean up nested kubeconfig: %w", err)
	}

	for _, name := range names {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove nested cluster state: %w", err)
		}
	}

	if err := root.Remove(nestedDeleteFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove nested delete receipt: %w", err)
	}

	_ = os.Remove(dir)

	return nil
}

func openNestedStateRoot(dir string) (*os.Root, error) {
	exists, err := clusterStateDirExists(dir)
	if err != nil || !exists {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open nested cluster state directory: %w", err)
	}

	return root, nil
}

func verifyNestedStateFile(root *os.Root, name string, expected nestedStateFile) error {
	current, _, err := readNestedStateFile(root, name)
	if err != nil {
		return err
	}

	if current.Digest != "" && (current.Digest != expected.Digest ||
		!current.Modified.Equal(expected.Modified)) {
		return errNestedDeleteStateChanged
	}

	return nil
}

func readNestedStateFile(root *os.Root, name string) (nestedStateFile, []byte, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nestedStateFile{}, nil, nil
	}
	if err != nil {
		return nestedStateFile{}, nil, fmt.Errorf("stat nested cluster state: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nestedStateFile{}, nil, fmt.Errorf("nested cluster state must be a regular file: %w", os.ErrInvalid)
	}

	data, err := root.ReadFile(name)
	if err != nil {
		return nestedStateFile{}, nil, fmt.Errorf("read nested cluster state: %w", err)
	}

	return nestedStateFile{Digest: fmt.Sprintf("%x", sha256.Sum256(data)), Modified: info.ModTime().UTC()}, data, nil
}
