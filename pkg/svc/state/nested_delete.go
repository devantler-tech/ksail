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
	HostUID        string            `json:"hostUid"`
	Namespace      string            `json:"namespace"`
	NamespaceUID   string            `json:"namespaceUid"`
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
	return withNestedStateRoot(ctx, clusterName, func(root *os.Root) error {
		return saveNestedDeleteReceipt(root, expectedSpec, receipt)
	})
}

func saveNestedDeleteReceipt(
	root *os.Root,
	expectedSpec *v1alpha1.ClusterSpec,
	receipt *NestedDeleteReceipt,
) error {
	specFile, raw, err := readNestedStateFile(root, specFileName)
	if err != nil {
		return err
	}

	current, err := parseClusterSpec(filepath.Join(root.Name(), specFileName), raw)
	if err != nil {
		return err
	}

	if !reflect.DeepEqual(current, expectedSpec) ||
		current.Provider != v1alpha1.ProviderKubernetes {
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

	err = fsutil.AtomicWriteFile(
		filepath.Join(root.Name(), nestedDeleteFileName),
		data,
		filePermissions,
	)
	if err != nil {
		return fmt.Errorf("save nested delete receipt: %w", err)
	}

	return nil
}

// LoadNestedDeleteReceipt returns nil when no confirmed delete was recorded for this name.
func LoadNestedDeleteReceipt(clusterName string) (*NestedDeleteReceipt, error) {
	root, err := openNestedStateRoot(clusterName)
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

	err = json.Unmarshal(data, &receipt)
	if err != nil {
		return nil, fmt.Errorf("decode nested delete receipt: %w", err)
	}

	if receipt.HostUID == "" || receipt.Namespace == "" || receipt.NamespaceUID == "" ||
		receipt.KubeconfigPath == "" || len(receipt.Contexts) == 0 ||
		receipt.Spec.Digest == "" {
		return nil, errIncompleteNestedDelete
	}

	return &receipt, nil
}

// ClearNestedDeleteState removes the recorded spec and TTL while retaining the recovery receipt.
func ClearNestedDeleteState(
	ctx context.Context,
	clusterName string,
	receipt *NestedDeleteReceipt,
) error {
	return withNestedStateRoot(ctx, clusterName, func(root *os.Root) error {
		names, err := verifiedNestedDeleteFiles(root, receipt)
		if err != nil {
			return err
		}

		return removeNestedFiles(root, names)
	})
}

// FinishNestedDelete removes only the recorded state and leaves all other files, including
// region-scoped EKS records, in place. The receipt is kept until all cleanup succeeds.
func FinishNestedDelete(
	ctx context.Context,
	clusterName string,
	receipt *NestedDeleteReceipt,
	cleanupKubeconfig func() error,
) error {
	return withNestedStateRoot(ctx, clusterName, func(root *os.Root) error {
		return finishNestedDelete(root, receipt, cleanupKubeconfig)
	})
}

func finishNestedDelete(
	root *os.Root,
	receipt *NestedDeleteReceipt,
	cleanupKubeconfig func() error,
) error {
	names, err := verifiedNestedDeleteFiles(root, receipt)
	if err != nil {
		return err
	}

	err = cleanupKubeconfig()
	if err != nil {
		return fmt.Errorf("clean up nested kubeconfig: %w", err)
	}

	err = removeNestedFiles(root, append(names, nestedDeleteFileName))
	if err != nil {
		return err
	}

	_ = os.Remove(root.Name())

	return nil
}

func verifiedNestedDeleteFiles(root *os.Root, receipt *NestedDeleteReceipt) ([]string, error) {
	current, err := loadNestedDeleteReceipt(root)
	if err != nil {
		return nil, err
	}

	if current == nil || !reflect.DeepEqual(current, receipt) {
		return nil, errNestedDeleteStateChanged
	}

	names := []string{ttlFileName, specFileName}
	for i, file := range []nestedStateFile{receipt.TTL, receipt.Spec} {
		err = verifyNestedStateFile(root, names[i], file)
		if err != nil {
			return nil, err
		}
	}

	return names, nil
}

func removeNestedFiles(root *os.Root, names []string) error {
	for _, name := range names {
		err := root.Remove(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove nested state file %q: %w", name, err)
		}
	}

	return nil
}

func withNestedStateRoot(
	ctx context.Context,
	clusterName string,
	action func(*os.Root) error,
) error {
	return withNamedLock(
		ctx,
		clusterName,
		clusterStateLockScope,
		clusterStateLockOperation,
		func() error {
			root, err := openNestedStateRoot(clusterName)
			if err != nil {
				return err
			}

			if root == nil {
				return errNestedDeleteStateChanged
			}
			defer func() { _ = root.Close() }()

			return action(root)
		},
	)
}

func openNestedStateRoot(clusterName string) (*os.Root, error) {
	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return nil, err
	}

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
		return nestedStateFile{}, nil, fmt.Errorf(
			"nested cluster state must be a regular file: %w",
			os.ErrInvalid,
		)
	}

	data, err := root.ReadFile(name)
	if err != nil {
		return nestedStateFile{}, nil, fmt.Errorf("read nested cluster state: %w", err)
	}

	return nestedStateFile{
		Digest:   fmt.Sprintf("%x", sha256.Sum256(data)),
		Modified: info.ModTime().UTC(),
	}, data, nil
}
