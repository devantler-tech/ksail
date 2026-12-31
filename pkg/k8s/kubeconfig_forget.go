package k8s

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ErrExplicitConnectionRequired indicates an attempt to forget an implicit local connection.
var ErrExplicitConnectionRequired = errors.New(
	"an explicit kubeconfig file and exact context name are required",
)

// ErrKubeconfigChanged refuses to replace a connection file changed since it was read.
var ErrKubeconfigChanged = errors.New(
	"kubeconfig changed during recovery; retry after the other writer finishes",
)

// ForgetContext removes exactly one local context and its unreferenced connection records.
// It never loads a REST client, executes credential plugins, or infers resource ownership.
// Missing contexts are a no-op; missing or unreadable files remain errors. The selected file
// is replaced atomically, with private permissions, only after a successful parse.
func ForgetContext(ctx context.Context, path, contextName string) (bool, error) {
	return forgetContextWithWrite(ctx, path, contextName, fsutil.AtomicWriteFile)
}

// KubeconfigContextDigest identifies a context together with its cluster and user entries.
// It ignores the active context and any other entries in the same kubeconfig.
func KubeconfigContextDigest(config *clientcmdapi.Config, name string) (string, error) {
	entry := config.Contexts[name]
	if entry == nil {
		return "", nil
	}

	selected := clientcmdapi.NewConfig()

	selected.Contexts[name] = entry
	if cluster := config.Clusters[entry.Cluster]; cluster != nil {
		selected.Clusters[entry.Cluster] = cluster
	}

	if user := config.AuthInfos[entry.AuthInfo]; user != nil {
		selected.AuthInfos[entry.AuthInfo] = user
	}

	raw, err := clientcmd.Write(*selected)
	if err != nil {
		return "", fmt.Errorf("encode kubeconfig context: %w", err)
	}

	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

// ForgetContextsIfUnchanged removes verified contexts in one write, and only if their connection
// records still match. A context already removed is a no-op on retry.
func ForgetContextsIfUnchanged(ctx context.Context, path string, expected map[string]string) error {
	for _, digest := range expected {
		if digest == "" {
			return ErrExplicitConnectionRequired
		}
	}

	_, err := forgetContextsWithWrite(ctx, path, expected, fsutil.AtomicWriteFile)

	return err
}

func forgetContextWithWrite(
	ctx context.Context,
	path, contextName string,
	write func(string, []byte, os.FileMode) error,
) (bool, error) {
	return forgetContextsWithWrite(ctx, path, map[string]string{contextName: ""}, write)
}

func forgetContextsWithWrite(
	ctx context.Context,
	path string,
	expected map[string]string,
	write func(string, []byte, os.FileMode) error,
) (bool, error) {
	if path == "" || len(expected) == 0 {
		return false, ErrExplicitConnectionRequired
	}

	if _, invalid := expected[""]; invalid {
		return false, ErrExplicitConnectionRequired
	}

	err := ctx.Err()
	if err != nil {
		return false, fmt.Errorf("forget local context: %w", err)
	}

	expanded, err := fsutil.ExpandHomePath(path)
	if err != nil {
		return false, fmt.Errorf("expand kubeconfig path: %w", err)
	}

	canonical, err := fsutil.EvalCanonicalPath(expanded)
	if err != nil {
		return false, fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	// Match client-go's ModifyConfig protocol. Hold the canonical-path lock
	// through reading and replacement; never steal another writer's lock.
	lockPath := canonical + ".lock"
	//nolint:gosec // canonical-path exclusive lock.
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL, kubeconfigFileMode)
	if err != nil {
		return false, fmt.Errorf("lock kubeconfig; wait for the other writer to finish: %w", err)
	}

	defer func() { _ = os.Remove(lockPath) }()

	err = lock.Close()
	if err != nil {
		return false, fmt.Errorf("close kubeconfig lock: %w", err)
	}

	return forgetLockedContexts(ctx, canonical, expected, write)
}

func forgetLockedContexts(
	ctx context.Context,
	canonical string,
	expected map[string]string,
	write func(string, []byte, os.FileMode) error,
) (bool, error) {
	info, err := os.Stat(canonical)
	if err != nil {
		return false, fmt.Errorf("stat kubeconfig: %w", err)
	}

	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("kubeconfig must be a regular file: %w", os.ErrInvalid)
	}

	data, err := os.ReadFile(canonical) //nolint:gosec // explicit user path is canonicalized above.
	if err != nil {
		return false, fmt.Errorf("read kubeconfig: %w", err)
	}

	config, err := clientcmd.Load(data)
	if err != nil {
		return false, fmt.Errorf("parse kubeconfig: %w", err)
	}

	removed, err := removeMatchingKubeconfigContexts(config, expected)
	if err != nil || !removed {
		return false, err
	}

	result, err := clientcmd.Write(*config)
	if err != nil {
		return false, fmt.Errorf("encode kubeconfig: %w", err)
	}

	err = ctx.Err()
	if err != nil {
		return false, fmt.Errorf("forget local context: %w", err)
	}

	err = replaceUnchangedKubeconfig(canonical, info, data, result, write)
	if err != nil {
		return false, fmt.Errorf("save kubeconfig: %w", err)
	}

	return true, nil
}

func removeMatchingKubeconfigContexts(
	config *clientcmdapi.Config,
	expected map[string]string,
) (bool, error) {
	for contextName, recordedDigest := range expected {
		if recordedDigest == "" {
			continue
		}

		digest, err := KubeconfigContextDigest(config, contextName)
		if err != nil {
			return false, err
		}

		if digest != "" && digest != recordedDigest {
			return false, ErrKubeconfigChanged
		}
	}

	removed := false

	for contextName := range expected {
		selected, exists := config.Contexts[contextName]
		if !exists {
			continue
		}

		delete(config.Contexts, contextName)
		removeUnreferencedConnection(config, selected)

		removed = true

		if config.CurrentContext == contextName {
			config.CurrentContext = ""
		}
	}

	return removed, nil
}

// replaceUnchangedKubeconfig supplements the cooperative lock with a drift check.
// Writers ignoring that protocol cannot be serialized by this check alone.
func replaceUnchangedKubeconfig(
	path string,
	previousInfo os.FileInfo,
	previous, replacement []byte,
	write func(string, []byte, os.FileMode) error,
) error {
	currentInfo, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("recheck kubeconfig: %w", err)
	}

	if currentInfo.Mode().Perm()&0o222 == 0 {
		return fmt.Errorf("refuse read-only kubeconfig: %w", os.ErrPermission)
	}

	if !os.SameFile(previousInfo, currentInfo) || previousInfo.Mode() != currentInfo.Mode() ||
		!previousInfo.ModTime().Equal(currentInfo.ModTime()) {
		return ErrKubeconfigChanged
	}

	current, err := os.ReadFile(path) //nolint:gosec // caller holds the canonical-path lock.
	if err != nil {
		return fmt.Errorf("recheck kubeconfig content: %w", err)
	}

	if !bytes.Equal(previous, current) {
		return ErrKubeconfigChanged
	}

	// A writable directory permits rename over a file whose ACL denies writes.
	// Check access without truncation before using atomic replacement.
	file, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // canonical path, no truncation.
	if err != nil {
		return fmt.Errorf("check kubeconfig write access: %w", err)
	}

	err = file.Close()
	if err != nil {
		return fmt.Errorf("close kubeconfig write check: %w", err)
	}

	return write(path, replacement, kubeconfigFileMode)
}

func removeUnreferencedConnection(config *clientcmdapi.Config, selected *clientcmdapi.Context) {
	if selected == nil {
		return
	}

	clusterUsed, authUsed := false, false

	for _, remaining := range config.Contexts {
		if remaining != nil {
			clusterUsed = clusterUsed || remaining.Cluster == selected.Cluster
			authUsed = authUsed || remaining.AuthInfo == selected.AuthInfo
		}
	}

	if !clusterUsed && selected.Cluster != "" {
		delete(config.Clusters, selected.Cluster)
	}

	if !authUsed && selected.AuthInfo != "" {
		delete(config.AuthInfos, selected.AuthInfo)
	}
}
