package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/clusteridentity"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	kwokprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kwok"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var errNestedDeleteTargetChanged = errors.New(
	"nested delete receipt does not match the host, namespace, or kubeconfig",
)

type nestedDeleteConnection struct {
	namespace, secret, key, context string
}

func nestedDeleteConnectionFor(
	name string,
	distribution v1alpha1.Distribution,
) nestedDeleteConnection {
	const key = "kubeconfig.yaml"

	switch distribution {
	case v1alpha1.DistributionVanilla:
		conn := kindprovisioner.ConnectionFor(name)

		return nestedDeleteConnection{conn.Namespace, conn.SecretName, key, conn.ContextName}
	case v1alpha1.DistributionK3s:
		conn := k3dprovisioner.ConnectionFor(name)

		// K3k uses the same name for the child namespace and kubeconfig context.
		return nestedDeleteConnection{conn.Namespace, conn.SecretName, key, conn.Namespace}
	case v1alpha1.DistributionKWOK:
		conn := kwokprovisioner.ConnectionFor(name)

		return nestedDeleteConnection{conn.Namespace, conn.SecretName, key, conn.ContextName}
	case v1alpha1.DistributionTalos:
		conn := talosprovisioner.ConnectionFor(name)

		return nestedDeleteConnection{
			conn.Namespace,
			conn.SecretName,
			key,
			distribution.ContextName(name),
		}
	case v1alpha1.DistributionVCluster:
		conn := vclusterprovisioner.ConnectionFor(name)

		return nestedDeleteConnection{
			conn.Namespace, conn.SecretName, vclusterprovisioner.KubeconfigSecretKey,
			vclusterprovisioner.KubernetesContextName(name),
		}
	case v1alpha1.DistributionEKS,
		v1alpha1.DistributionGKE,
		v1alpha1.DistributionAKS:
		return nestedDeleteConnection{}
	}

	return nestedDeleteConnection{}
}

// recordNestedDeleteReceipt is best-effort so an old or customized kubeconfig can still be
// deleted normally. A receipt requires both saved state and a child connection corroborated by the host.
func (p *kubernetesCleanupProvisioner) recordNestedDeleteReceipt(
	ctx context.Context,
	namespace, uid string,
) {
	ctx, cancel := context.WithTimeout(ctx, podStopRequestTimeout)
	defer cancel()

	err := p.saveNestedDeleteReceipt(ctx, namespace, uid)
	if err != nil {
		slog.Debug("could not verify or record nested delete recovery")
	}
}

func (p *kubernetesCleanupProvisioner) saveNestedDeleteReceipt(
	ctx context.Context,
	namespace, uid string,
) error {
	spec, err := state.LoadClusterSpec(p.clusterName)
	if err != nil {
		return fmt.Errorf("load saved nested spec: %w", err)
	}

	conn := nestedDeleteConnectionFor(p.clusterName, spec.Distribution)
	if spec.Provider != v1alpha1.ProviderKubernetes || conn.namespace != namespace {
		return errNestedDeleteTargetChanged
	}

	path, err := nestedDeleteKubeconfigPath(p.nestedKubeconfigPath, conn.context, spec.Connection)
	if err != nil {
		return err
	}

	contexts, err := p.verifyNestedKubeconfig(ctx, path, conn, spec)
	if err != nil {
		return err
	}

	hostUID, err := p.nestedDeleteHostUID(ctx)
	if err != nil {
		return err
	}

	err = ctx.Err()
	if err != nil {
		return fmt.Errorf("record nested delete receipt: %w", err)
	}

	receipt := &state.NestedDeleteReceipt{
		HostUID: hostUID, Namespace: namespace, NamespaceUID: uid,
		KubeconfigPath: path, Contexts: contexts,
	}

	err = state.SaveNestedDeleteReceipt(ctx, p.clusterName, spec, receipt)
	if err != nil {
		return fmt.Errorf("record nested delete receipt: %w", err)
	}

	p.nestedDeleteReceipt = receipt

	return nil
}

func nestedDeleteKubeconfigPath(
	path, contextName string,
	saved v1alpha1.Connection,
) (string, error) {
	if saved.Kubeconfig == "" || (saved.Context != "" && saved.Context != contextName) {
		return "", errNestedDeleteTargetChanged
	}

	canonicalPath, err := canonicalNestedKubeconfig(path)
	if err != nil {
		return "", err
	}

	savedPath, err := canonicalNestedKubeconfig(saved.Kubeconfig)
	if err != nil {
		return "", err
	}

	if canonicalPath != savedPath {
		return "", errNestedDeleteTargetChanged
	}

	return canonicalPath, nil
}

func (p *kubernetesCleanupProvisioner) verifyNestedKubeconfig(
	ctx context.Context,
	path string,
	conn nestedDeleteConnection,
	spec *v1alpha1.ClusterSpec,
) (map[string]string, error) {
	local, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("read local child kubeconfig: %w", err)
	}

	secret, err := p.clientset.CoreV1().
		Secrets(conn.namespace).
		Get(ctx, conn.secret, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read child kubeconfig from the owned namespace: %w", err)
	}

	remote, err := clientcmd.Load(secret.Data[conn.key])
	if err != nil {
		return nil, fmt.Errorf("parse published child kubeconfig: %w", err)
	}

	if !nestedConnectionsMatch(local, conn.context, remote) {
		return nil, errNestedDeleteTargetChanged
	}

	names := []string{conn.context}
	if oidc := nestedOIDCContext(local, conn.context, spec); oidc != "" {
		names = append(names, oidc)
	}

	digests := make(map[string]string, len(names))
	for _, name := range names {
		digest, err := k8s.KubeconfigContextDigest(local, name)
		if err != nil {
			return nil, fmt.Errorf("record child kubeconfig digest: %w", err)
		}

		digests[name] = digest
	}

	return digests, nil
}

func nestedConnectionsMatch(
	local *clientcmdapi.Config,
	name string,
	remote *clientcmdapi.Config,
) bool {
	localCA, localUser := nestedConnectionCredentials(local, name)

	remoteCA, remoteUser := nestedConnectionCredentials(remote, remote.CurrentContext)
	if len(localCA) == 0 || !bytes.Equal(localCA, remoteCA) || localUser == nil ||
		remoteUser == nil {
		return false
	}

	// The connector may rewrite the endpoint and rename entries. Match the embedded TLS trust
	// and a child credential to distinguish same-named children even if they use the same CA.
	certMatches := len(localUser.ClientCertificateData) != 0 &&
		bytes.Equal(localUser.ClientCertificateData, remoteUser.ClientCertificateData)
	tokenMatches := localUser.Token != "" && localUser.Token == remoteUser.Token

	return certMatches || tokenMatches
}

func nestedOIDCContext(
	config *clientcmdapi.Config,
	name string,
	spec *v1alpha1.ClusterSpec,
) string {
	if !spec.OIDC.Enabled() {
		return ""
	}

	displayName := ExtractClusterNameFromContext(name, spec.Distribution)
	oidcName, userName := "oidc@"+displayName, "oidc-"+displayName

	entry := config.Contexts[oidcName]
	if entry == nil || entry.Cluster != config.Contexts[name].Cluster ||
		entry.AuthInfo != userName {
		return ""
	}

	user := config.AuthInfos[userName]
	if user == nil || user.Exec == nil || user.Exec.Command != "ksail" {
		return ""
	}

	want := []string{
		"cluster",
		"oidc",
		"get-token",
		"--issuer-url=" + spec.OIDC.IssuerURL,
		"--client-id=" + spec.OIDC.ClientID,
	}
	if len(user.Exec.Args) < len(want) || !slices.Equal(user.Exec.Args[:len(want)], want) {
		return ""
	}

	return oidcName
}

func nestedConnectionCredentials(
	config *clientcmdapi.Config,
	name string,
) ([]byte, *clientcmdapi.AuthInfo) {
	if entry := config.Contexts[name]; entry != nil {
		if server := config.Clusters[entry.Cluster]; server != nil &&
			!server.InsecureSkipTLSVerify {
			return server.CertificateAuthorityData, config.AuthInfos[entry.AuthInfo]
		}
	}

	return nil, nil
}

// RecoverKubernetesDelete finishes local cleanup if this host confirms that the recorded child is
// gone. Live targets fall through to ordinary guarded deletion. This path makes no provider writes.
func RecoverKubernetesDelete(
	ctx context.Context,
	resolved *ResolvedClusterInfo,
	confirm func() error,
) (bool, error) {
	receipt, err := state.LoadNestedDeleteReceipt(resolved.ClusterName)
	if err != nil {
		return false, fmt.Errorf("load nested delete receipt: %w", err)
	}

	if receipt == nil {
		return false, nil
	}

	provisioner, err := newKubernetesCleanupProvisioner(
		resolved.ClusterName,
		resolved.KubernetesOpts,
		"",
		false,
	)
	if err != nil {
		return false, err
	}

	live, err := provisioner.nestedDeleteTargetIsLive(ctx)
	if err != nil || live {
		// A live KSail-owned namespace goes through the normal ownership gate and confirmation,
		// even when a receipt for an older incarnation still exists.
		return false, err
	}

	err = provisioner.recoverAbsentNestedDelete(ctx, resolved.KubeconfigPath, receipt, confirm)

	return err == nil, err
}

func (p *kubernetesCleanupProvisioner) recoverAbsentNestedDelete(
	ctx context.Context,
	kubeconfigPath string,
	receipt *state.NestedDeleteReceipt,
	confirm func() error,
) error {
	path, err := canonicalNestedKubeconfig(kubeconfigPath)
	if err != nil {
		return err
	}

	if path != receipt.KubeconfigPath {
		return errNestedDeleteTargetChanged
	}

	err = p.verifyNestedDeleteHost(ctx, receipt)
	if err != nil {
		return err
	}

	if confirm != nil {
		err = confirm()
		if err != nil {
			return err
		}

		err = p.recheckAbsentNestedDelete(ctx, receipt)
		if err != nil {
			return err
		}
	}

	if receipt.Namespace == namespaceK3kPrefix+p.clusterName {
		err = k3dprovisioner.VerifyPrivilegedPodGuardAbsent(ctx, p.clientset, p.clusterName)
		if err != nil {
			return errors.Join(
				fmt.Errorf("verify k3k host cleanup: %w", err),
				p.clearStateAfterGuardFailure(ctx, receipt),
			)
		}
	}

	return finishNestedDelete(ctx, p.clusterName, receipt)
}

func (p *kubernetesCleanupProvisioner) recheckAbsentNestedDelete(
	ctx context.Context,
	receipt *state.NestedDeleteReceipt,
) error {
	live, err := p.nestedDeleteTargetIsLive(ctx)
	if err != nil {
		return err
	}

	if live {
		return errNestedDeleteTargetChanged
	}

	return p.verifyNestedDeleteHost(ctx, receipt)
}

func (p *kubernetesCleanupProvisioner) clearStateAfterGuardFailure(
	ctx context.Context,
	receipt *state.NestedDeleteReceipt,
) error {
	live, err := p.nestedDeleteTargetIsLive(ctx)
	if err != nil || live {
		return err
	}

	err = p.verifyNestedDeleteHost(ctx, receipt)
	if err != nil {
		return err
	}

	// Keep the receipt and context so the user can retry with the same target.
	err = state.ClearNestedDeleteState(ctx, p.clusterName, receipt)
	if err != nil {
		return fmt.Errorf("clear saved nested cluster settings: %w", err)
	}

	return nil
}

func finishNestedDelete(
	ctx context.Context,
	clusterName string,
	receipt *state.NestedDeleteReceipt,
) error {
	err := state.FinishNestedDelete(ctx, clusterName, receipt, func() error {
		err := k8s.ForgetContextsIfUnchanged(ctx, receipt.KubeconfigPath, receipt.Contexts)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("forget recorded kubeconfig contexts: %w", err)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("finish local nested delete: %w", err)
	}

	return nil
}

func (p *kubernetesCleanupProvisioner) nestedDeleteTargetIsLive(ctx context.Context) (bool, error) {
	var absenceErr error

	for _, prefix := range []string{namespaceKsailPrefix, namespaceK3kPrefix, namespaceVClusterPrefix} {
		name := prefix + p.clusterName

		namespace, err := p.clientset.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		switch {
		case isNestedDeleteNamespaceNotFound(name, err):
			continue
		case err != nil:
			absenceErr = errors.Join(
				absenceErr,
				fmt.Errorf("verify namespace %s absence: %w", name, err),
			)
		case namespace.Name == name && namespaceOwnedByCluster(namespace, p.clusterName):
			return true, nil
		default:
			absenceErr = errors.Join(absenceErr, errNestedDeleteTargetChanged)
		}
	}

	return false, absenceErr
}

func isNestedDeleteNamespaceNotFound(name string, err error) bool {
	// A missing API route can also return 404. The status must identify the namespace.
	var status apierrors.APIStatus
	if !apierrors.IsNotFound(err) || apierrors.IsUnexpectedServerError(err) ||
		!errors.As(err, &status) {
		return false
	}

	result := status.Status()
	details := result.Details

	return result.Code == http.StatusNotFound && details != nil &&
		details.Name == name && details.Kind == "namespaces"
}

func (p *kubernetesCleanupProvisioner) verifyNestedDeleteHost(
	ctx context.Context,
	receipt *state.NestedDeleteReceipt,
) error {
	hostUID, err := p.nestedDeleteHostUID(ctx)
	if err != nil {
		return err
	}

	if hostUID != receipt.HostUID || (receipt.Namespace != namespaceKsailPrefix+p.clusterName &&
		receipt.Namespace != namespaceK3kPrefix+p.clusterName &&
		receipt.Namespace != namespaceVClusterPrefix+p.clusterName) {
		return errNestedDeleteTargetChanged
	}

	return nil
}

func canonicalNestedKubeconfig(path string) (string, error) {
	expanded, err := fsutil.ExpandHomePath(path)
	if err != nil {
		return "", fmt.Errorf("expand nested kubeconfig path: %w", err)
	}

	canonical, err := fsutil.EvalCanonicalPath(expanded)
	if err != nil {
		return "", fmt.Errorf("canonicalize nested kubeconfig path: %w", err)
	}

	return canonical, nil
}

func (p *kubernetesCleanupProvisioner) nestedDeleteHostUID(ctx context.Context) (string, error) {
	identity, err := p.clientset.CoreV1().
		Namespaces().
		Get(ctx, metav1.NamespaceSystem, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("verify nested delete host: %w", err)
	}

	if identity.UID == "" {
		return "", clusteridentity.ErrNoKubeSystemUID
	}

	return string(identity.UID), nil
}
