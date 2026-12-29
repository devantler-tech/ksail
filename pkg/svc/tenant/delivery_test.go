package tenant_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/tenant"
	"github.com/stretchr/testify/require"
)

func TestParseRemoteURL_SSH(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		url      string
		expected string
	}{
		{
			name:     "standard SSH",
			url:      "git@github.com:my-org/my-repo.git",
			expected: "my-org/my-repo",
		},
		{
			name:     "SSH without .git suffix",
			url:      "git@github.com:my-org/my-repo",
			expected: "my-org/my-repo",
		},
		{
			name:     "SSH with custom host",
			url:      "git@gitlab.example.com:team/project.git",
			expected: "team/project",
		},
		{
			name:     "ssh:// URL format",
			url:      "ssh://git@github.com/my-org/my-repo.git",
			expected: "my-org/my-repo",
		},
		{
			name:     "ssh:// URL without .git suffix",
			url:      "ssh://git@github.com/my-org/my-repo",
			expected: "my-org/my-repo",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := tenant.ParseRemoteURL(testCase.url)
			require.NoError(t, err)
			require.Equal(t, testCase.expected, got)
		})
	}
}

func TestParseRemoteURL_HTTPS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		url      string
		expected string
	}{
		{
			name:     "standard HTTPS",
			url:      "https://github.com/my-org/my-repo.git",
			expected: "my-org/my-repo",
		},
		{
			name:     "HTTPS without .git suffix",
			url:      "https://github.com/my-org/my-repo",
			expected: "my-org/my-repo",
		},
		{
			name:     "HTTPS with trailing slash",
			url:      "https://github.com/my-org/my-repo/",
			expected: "my-org/my-repo",
		},
		{
			name:     "HTTP scheme",
			url:      "http://github.com/my-org/my-repo.git",
			expected: "my-org/my-repo",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := tenant.ParseRemoteURL(testCase.url)
			require.NoError(t, err)
			require.Equal(t, testCase.expected, got)
		})
	}
}

func TestParseRemoteURL_Invalid(t *testing.T) {
	t.Parallel()

	tests := []string{
		"not-a-url",
		"ftp://example.com/repo",
		"",
	}

	for _, url := range tests {
		_, err := tenant.ParseRemoteURL(url)
		require.Error(t, err, "expected error for input %q", url)
		require.ErrorIs(t, err, tenant.ErrPlatformRepoRequired)
	}
}

func TestCollectDeliveryFiles(t *testing.T) {
	t.Parallel()

	repoRoot := t.TempDir()
	tenantDir := repoRoot + "/tenants"
	require.NoError(t, os.MkdirAll(tenantDir+"/my-tenant", 0o750))
	require.NoError(
		t,
		os.WriteFile(tenantDir+"/my-tenant/namespace.yaml", []byte("kind: Namespace"), 0o600),
	)
	require.NoError(
		t,
		os.WriteFile(tenantDir+"/my-tenant/rbac.yaml", []byte("kind: ClusterRoleBinding"), 0o600),
	)

	kustomizationPath := tenantDir + "/kustomization.yaml"
	require.NoError(t, os.WriteFile(kustomizationPath, []byte("resources:\n- my-tenant"), 0o600))

	files, err := tenant.CollectDeliveryFiles("my-tenant", tenantDir, kustomizationPath, repoRoot)
	require.NoError(t, err)

	// Should have 3 files: 2 tenant files + kustomization.yaml
	require.Len(t, files, 3)
	require.Contains(t, files, "tenants/my-tenant/namespace.yaml")
	require.Contains(t, files, "tenants/my-tenant/rbac.yaml")
	require.Contains(t, files, "tenants/kustomization.yaml")

	// Verify content
	require.Equal(t, []byte("kind: Namespace"), files["tenants/my-tenant/namespace.yaml"])
	require.Equal(t, []byte("resources:\n- my-tenant"), files["tenants/kustomization.yaml"])
}

func TestCollectFiles_RegisteredArgoCD(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), "git", "init", "--quiet")
	cmd.Dir = repoRoot
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)

	const tenantName = "my-tenant"

	platformDir := filepath.Join(repoRoot, "k8s")
	outputDir := filepath.Join(platformDir, "tenants")
	tenantDir := filepath.Join(outputDir, tenantName)
	require.NoError(t, os.MkdirAll(tenantDir, 0o750))

	kustomizationPath := filepath.Join(platformDir, "platform-kustomization.yaml")
	rbacCMPath := filepath.Join(platformDir, "argocd-access.yaml")

	const existingRBAC = `apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-rbac-cm
data:
  policy.csv: |
    p, role:existing-team, projects, get, existing-team, allow
`

	require.NoError(
		t,
		os.WriteFile(filepath.Join(tenantDir, "namespace.yaml"), []byte("kind: Namespace"), 0o600),
	)
	require.NoError(t, os.WriteFile(kustomizationPath, []byte("resources: []\n"), 0o600))
	require.NoError(t, os.WriteFile(rbacCMPath, []byte(existingRBAC), 0o600))
	require.NoError(t, tenant.RegisterTenant(tenantName, outputDir, kustomizationPath))
	require.NoError(t, tenant.MergeArgoCDRBACPolicyFile(rbacCMPath, tenantName))
	require.NoError(t, tenant.RegisterResource(kustomizationPath, filepath.Base(rbacCMPath)))

	files, err := tenant.ExportCollectFiles(t.Context(), tenant.DeliverPROptions{
		TenantName:        tenantName,
		OutputDir:         outputDir,
		Register:          true,
		KustomizationPath: kustomizationPath,
		ArgoCDRBACCMPath:  rbacCMPath,
	})
	require.NoError(t, err)
	require.Len(t, files, 3)
	require.Equal(t, []byte("kind: Namespace"), files["k8s/tenants/my-tenant/namespace.yaml"])
	require.Contains(t, string(files["k8s/platform-kustomization.yaml"]), "tenants/my-tenant")
	require.Contains(t, string(files["k8s/platform-kustomization.yaml"]), "argocd-access.yaml")
	require.Contains(t, string(files["k8s/argocd-access.yaml"]), "role:existing-team")
	require.Contains(t, string(files["k8s/argocd-access.yaml"]), "role:my-tenant")
}
