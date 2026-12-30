package gen_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload/gen"
	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/gkampitakis/go-snaps/snaps"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestGeneratorHelp(t *testing.T) {
	t.Parallel()

	deployment := gen.NewDeploymentCmd()
	secret, _, err := gen.NewSecretCmd().Find([]string{"generic"})
	require.NoError(t, err)

	for _, cmd := range []*cobra.Command{deployment, secret} {
		require.Contains(t, cmd.Example, "ksail workload gen ")
		require.NotContains(t, cmd.Example, "kubectl create ")
		require.Contains(t, cmd.Long, "--dry-run=client and --output=yaml")
	}

	output, _, err := execGen(t, gen.NewDeploymentCmd,
		[]string{"demo", "--image=nginx", "--output=json", "--dry-run=none"})
	require.NoError(t, err)
	require.Contains(t, output, "kind: Deployment")
}

func TestHelmReleaseExportHelp(t *testing.T) {
	t.Parallel()

	require.Contains(t, gen.NewGenCmd().Long, "--export")
	require.Contains(t, gen.NewHelmReleaseCmd().Long, "--export")

	args := []string{"demo", "--source=HelmRepository/demo", "--chart=demo"}
	_, _, err := execGen(t, gen.NewHelmReleaseCmd, args)
	require.ErrorContains(t, err, "--export")

	output, _, err := execGen(t, gen.NewHelmReleaseCmd, append(args, "--export"))
	require.NoError(t, err)
	require.Contains(t, output, "kind: HelmRelease")
}

func TestGenClusterRoleBinding(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewClusterRoleBindingCmd, []string{
		"test-clusterrolebinding",
		"--clusterrole=test-clusterrole",
		"--user=test-user",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenConfigMap(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewConfigMapCmd, []string{
		"test-config",
		"--from-literal=APP_ENV=production",
		"--from-literal=DEBUG=false",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenCronJob(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewCronJobCmd, []string{
		"test-cronjob",
		"--image=busybox:latest",
		"--schedule=*/5 * * * *",
		"--restart=OnFailure",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenDeployment(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewDeploymentCmd, []string{
		"test-deployment",
		"--image=nginx:1.21",
		"--replicas=3",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

// execGen runs the command returned by cmdFactory with the provided args,
// returning stdout, stderr, and any execution error.
func execGen(
	t *testing.T,
	cmdFactory func() *cobra.Command,
	args []string,
) (string, string, error) {
	t.Helper()

	cmd := cmdFactory()

	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)

	err := cmd.Execute()

	return outBuf.String(), errBuf.String(), err
}

type genValidateCase struct {
	name       string
	cmdFactory func() *cobra.Command
	args       []string
}

func genValidateCases() []genValidateCase {
	return []genValidateCase{
		{"deployment", gen.NewDeploymentCmd, []string{"test-deploy", "--image", "nginx:1.27"}},
		{"service-clusterip", gen.NewServiceCmd, []string{"clusterip", "test-svc", "--tcp=80:80"}},
		{"configmap", gen.NewConfigMapCmd, []string{"test-cm", "--from-literal=key=value"}},
		{
			"secret-generic",
			gen.NewSecretCmd,
			[]string{"generic", "test-secret", "--from-literal=password=test123"},
		},
		{"namespace", gen.NewNamespaceCmd, []string{"test-ns"}},
		{"job", gen.NewJobCmd, []string{"test-job", "--image=busybox:1.37"}},
		{
			"cronjob",
			gen.NewCronJobCmd,
			[]string{"test-cron", "--image=busybox:1.37", "--schedule=*/5 * * * *"},
		},
		{"serviceaccount", gen.NewServiceAccountCmd, []string{"test-sa"}},
		{
			"clusterrolebinding", gen.NewClusterRoleBindingCmd,
			[]string{"test-crb", "--clusterrole=test-cr", "--serviceaccount=default:test-sa"},
		},
		{
			"rolebinding",
			gen.NewRoleBindingCmd,
			[]string{"test-rb", "--role=test-role", "--serviceaccount=default:test-sa"},
		},
		{"ingress", gen.NewIngressCmd, []string{"test-ing", "--rule=host/path=svc:80"}},
		{"quota", gen.NewQuotaCmd, []string{"test-quota", "--hard=cpu=1,memory=1Gi"}},
		{"priorityclass", gen.NewPriorityClassCmd, []string{"test-pc", "--value=1000"}},
		{
			"poddisruptionbudget", gen.NewPodDisruptionBudgetCmd,
			[]string{"test-pdb", "--min-available=1", "--selector=app=test"},
		},
	}
}

// fluxGenValidateCases are the generated Flux custom resources, validated against the
// CRDs-catalog schemas.
func fluxGenValidateCases() []genValidateCase {
	return []genValidateCase{
		{
			"helmrelease", gen.NewHelmReleaseCmd,
			[]string{"test-hr", "--source=HelmRepository/test", "--chart=test", "--export"},
		},
		{
			"helmrelease-health-check-exprs",
			gen.NewHelmReleaseCmd,
			[]string{
				"test-hr",
				"--chart-ref=OCIRepository/test",
				"--health-check-expr=bitnami.com/v1alpha1/SealedSecret=status.conditions.all(e, e.status == 'True')",
				"--health-check-expr=bitnami.com/v1alpha1/SealedSecret:failed=status.conditions.all(e, e.status == 'False')",
				"--export",
			},
		},
		{
			"receiver-generic-oidc", gen.NewReceiverCmd,
			[]string{
				"test-receiver", "--type=generic-oidc",
				"--oidc-issuer=https://token.actions.githubusercontent.com",
				"--oidc-validation=claims.repository_owner == 'my-org'",
				"--resource=GitRepository/webapp=res.metadata.name == 'webapp'",
			},
		},
		{
			"receiver-github", gen.NewReceiverCmd,
			[]string{
				"test-receiver", "--type=github", "--events=push", "--secret-ref=token",
				"--resource=Kustomization/apps.flux-system",
			},
		},
	}
}

func TestGenAndValidate(t *testing.T) {
	t.Parallel()

	client := kubeconform.NewClient()
	ctx := context.Background()

	for _, testCase := range append(genValidateCases(), fluxGenValidateCases()...) {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			output, _, err := execGen(t, testCase.cmdFactory, testCase.args)
			require.NoError(t, err)
			require.NotEmpty(t, output)

			tmpDir := t.TempDir()
			manifestPath := filepath.Join(tmpDir, testCase.name+".yaml")
			require.NoError(t, os.WriteFile(manifestPath, []byte(output), 0o600))

			opts := &kubeconform.ValidationOptions{
				IgnoreMissingSchemas: true,
				SkipKinds:            []string{},
			}
			require.NoError(t, client.ValidateFile(ctx, manifestPath, opts))
		})
	}
}

func TestNewGenCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewGenCmd()

	require.NotNil(t, cmd, "expected gen command to be created")
	require.Equal(t, "gen", cmd.Use, "expected command use to be 'gen'")
	require.NotEmpty(t, cmd.Short, "expected command to have short description")
	require.NotEmpty(t, cmd.Long, "expected command to have long description")
}

func TestNewGenCmd_HasSubcommands(t *testing.T) {
	t.Parallel()

	cmd := gen.NewGenCmd()

	subcommands := cmd.Commands()
	require.NotEmpty(t, subcommands, "expected gen command to have subcommands")

	// Check for some expected subcommands
	subcommandNames := make(map[string]bool)
	for _, subcmd := range subcommands {
		subcommandNames[subcmd.Name()] = true
	}

	expectedSubcommands := []string{
		"namespace",
		"deployment",
		"service",
		"configmap",
		"secret",
		"job",
		"cronjob",
		"ingress",
		"role",
		"rolebinding",
		"clusterrole",
		"clusterrolebinding",
		"serviceaccount",
		"quota",
		"poddisruptionbudget",
		"priorityclass",
		"helmrelease",
		"receiver",
	}

	for _, expected := range expectedSubcommands {
		require.True(t, subcommandNames[expected], "expected subcommand %q to be present", expected)
	}
}

func TestNewNamespaceCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewNamespaceCmd()

	require.NotNil(t, cmd, "expected namespace command to be created")
	require.Equal(t, "namespace", cmd.Name(), "expected command name to be 'namespace'")
}

func TestNewDeploymentCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewDeploymentCmd()

	require.NotNil(t, cmd, "expected deployment command to be created")
	require.Equal(t, "deployment", cmd.Name(), "expected command name to be 'deployment'")
}

func TestNewServiceCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewServiceCmd()

	require.NotNil(t, cmd, "expected service command to be created")
	require.Equal(t, "service", cmd.Name(), "expected command name to be 'service'")
}

func TestNewConfigMapCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewConfigMapCmd()

	require.NotNil(t, cmd, "expected configmap command to be created")
	require.Equal(t, "configmap", cmd.Name(), "expected command name to be 'configmap'")
}

func TestNewSecretCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewSecretCmd()

	require.NotNil(t, cmd, "expected secret command to be created")
	require.Equal(t, "secret", cmd.Name(), "expected command name to be 'secret'")
}

func TestNewJobCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewJobCmd()

	require.NotNil(t, cmd, "expected job command to be created")
	require.Equal(t, "job", cmd.Name(), "expected command name to be 'job'")
}

func TestNewCronJobCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewCronJobCmd()

	require.NotNil(t, cmd, "expected cronjob command to be created")
	require.Equal(t, "cronjob", cmd.Name(), "expected command name to be 'cronjob'")
}

func TestNewIngressCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewIngressCmd()

	require.NotNil(t, cmd, "expected ingress command to be created")
	require.Equal(t, "ingress", cmd.Name(), "expected command name to be 'ingress'")
}

func TestNewRoleCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewRoleCmd()

	require.NotNil(t, cmd, "expected role command to be created")
	require.Equal(t, "role", cmd.Name(), "expected command name to be 'role'")
}

func TestNewRoleBindingCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewRoleBindingCmd()

	require.NotNil(t, cmd, "expected rolebinding command to be created")
	require.Equal(t, "rolebinding", cmd.Name(), "expected command name to be 'rolebinding'")
}

func TestNewClusterRoleCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewClusterRoleCmd()

	require.NotNil(t, cmd, "expected clusterrole command to be created")
	require.Equal(t, "clusterrole", cmd.Name(), "expected command name to be 'clusterrole'")
}

func TestNewClusterRoleBindingCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewClusterRoleBindingCmd()

	require.NotNil(t, cmd, "expected clusterrolebinding command to be created")
	require.Equal(
		t,
		"clusterrolebinding",
		cmd.Name(),
		"expected command name to be 'clusterrolebinding'",
	)
}

func TestNewServiceAccountCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewServiceAccountCmd()

	require.NotNil(t, cmd, "expected serviceaccount command to be created")
	require.Equal(t, "serviceaccount", cmd.Name(), "expected command name to be 'serviceaccount'")
}

func TestNewQuotaCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewQuotaCmd()

	require.NotNil(t, cmd, "expected quota command to be created")
	require.Equal(t, "quota", cmd.Name(), "expected command name to be 'quota'")
}

func TestNewPodDisruptionBudgetCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewPodDisruptionBudgetCmd()

	require.NotNil(t, cmd, "expected poddisruptionbudget command to be created")
	require.Equal(
		t,
		"poddisruptionbudget",
		cmd.Name(),
		"expected command name to be 'poddisruptionbudget'",
	)
}

func TestNewPriorityClassCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewPriorityClassCmd()

	require.NotNil(t, cmd, "expected priorityclass command to be created")
	require.Equal(t, "priorityclass", cmd.Name(), "expected command name to be 'priorityclass'")
}

func TestNewHelmReleaseCmd(t *testing.T) {
	t.Parallel()

	cmd := gen.NewHelmReleaseCmd()

	require.NotNil(t, cmd, "expected helmrelease command to be created")
	require.Equal(t, "helmrelease", cmd.Name(), "expected command name to be 'helmrelease'")
}

func TestGenHelmReleaseSimple(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"podinfo",
		"--source=HelmRepository/podinfo",
		"--chart=podinfo",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseWithAllFlags(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--namespace=production",
		"--source=HelmRepository/charts.flux-system",
		"--chart=webapp",
		"--chart-version=^1.0.0",
		"--interval=5m",
		"--timeout=10m",
		"--target-namespace=apps",
		"--storage-namespace=flux-system",
		"--create-target-namespace=true",
		"--service-account=webapp-sa",
		"--crds=CreateReplace",
		"--release-name=webapp-prod",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseWithChartRef(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--chart-ref=OCIRepository/webapp.flux-system",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseWithDependencies(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--depends-on=database",
		"--depends-on=production/redis",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseWithValuesFile(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	valuesFile := filepath.Join(tmpDir, "values.yaml")

	err := os.WriteFile(valuesFile, []byte("image:\n  tag: v2.0.0\nreplicaCount: 3\n"), 0o600)
	require.NoError(t, err)

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values=" + valuesFile,
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseWithValuesFrom(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values-from=Secret/my-values",
		"--values-from=ConfigMap/common-config",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseWithValuesFromLiteral(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values-from-literal=ConfigMap/app-config/config.json@app.configJson",
		"--values-from-literal=secret/tls-bundle/ca.pem@tls.caBundle",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseInvalidValuesFromLiteralMissingTargetPath(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values-from-literal=ConfigMap/app-config/config.json",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid format")
}

func TestGenHelmReleaseInvalidValuesFromLiteralKind(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values-from-literal=Deployment/app-config/config.json@app.configJson",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid kind")
}

func TestGenHelmReleaseWithVersion(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--namespace=production",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--chart-version=^1.0.0",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseMissingSourceAndRef(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(),
		"either --source with --chart or --chart-ref must be specified")
}

func TestGenHelmReleaseMissingChart(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(),
		"either --source with --chart or --chart-ref must be specified")
}

func TestGenHelmReleaseConflictingSourceAndChartRef(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--chart-ref=OCIRepository/webapp",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot specify both --source/--chart and --chart-ref")
}

func TestGenHelmReleaseInvalidSourceKind(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=InvalidKind/charts",
		"--chart=webapp",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid kind")
}

func TestGenHelmReleaseInvalidChartRefKind(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--chart-ref=InvalidKind/webapp",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid kind")
}

func TestGenHelmReleaseInvalidCRDsPolicy(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--crds=InvalidPolicy",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid kind")
}

func TestGenHelmReleaseWithPostRenderStrategy(t *testing.T) {
	t.Parallel()

	output, errOutput, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"podinfo",
		"--source=HelmRepository/podinfo",
		"--chart=podinfo",
		"--post-render-strategy=nohooks",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, errOutput, "generated HelmRelease")
	snaps.MatchSnapshot(t, output)
}

func TestGenHelmReleaseInvalidPostRenderStrategy(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--post-render-strategy=bogus",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid kind")
}

func TestGenHelmReleaseWithoutExport(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "not yet implemented")
}

func TestGenHelmReleaseInvalidSourceFormat(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepositoryMissingSlash",
		"--chart=webapp",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid format")
}

func TestGenHelmReleaseInvalidDependencyFormat(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--depends-on=a/b/c",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid depends-on format")
}

func TestGenHelmReleaseNonExistentValuesFile(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values=/nonexistent/path/values.yaml",
		"--export",
	})

	require.Error(t, err)
}

func TestGenHelmReleaseWithGitRepositorySource(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=GitRepository/my-repo",
		"--chart=./charts/webapp",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, output, "GitRepository")
}

func TestGenHelmReleaseWithBucketSource(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=Bucket/my-bucket",
		"--chart=webapp",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, output, "Bucket")
}

func TestGenHelmReleaseWithHelmChartRef(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--chart-ref=HelmChart/webapp.flux-system",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, output, "HelmChart")
}

func TestGenHelmReleaseWithKubeconfigSecretRef(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--kubeconfig-secret-ref=my-kubeconfig",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, output, "my-kubeconfig")
}

func TestGenHelmReleaseWithCaseSensitiveValuesFrom(t *testing.T) {
	t.Parallel()

	// validateKindCaseInsensitive should normalize "secret" to "Secret"
	output, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values-from=secret/my-values",
		"--export",
	})

	require.NoError(t, err)
	require.Contains(t, output, "kind: Secret")
}

func TestGenHelmReleaseInvalidValuesFromKind(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--values-from=Deployment/my-config",
		"--export",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid kind")
}

func TestGenHelmReleaseSrcNamespaceFromDot(t *testing.T) {
	t.Parallel()

	// HelmRepository/charts.custom-ns should split into name=charts, namespace=custom-ns
	output, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"webapp",
		"--source=HelmRepository/charts.custom-ns",
		"--chart=webapp",
		"--export",
	})

	require.NoError(t, err)
	// Verify the sourceRef has name=charts (not charts.custom-ns) and namespace=custom-ns
	require.Contains(t, output, "name: charts\n")
	require.Contains(t, output, "namespace: custom-ns")
}

func TestGenHelmReleaseRequiresName(t *testing.T) {
	t.Parallel()

	_, _, err := execGen(t, gen.NewHelmReleaseCmd, []string{
		"--source=HelmRepository/charts",
		"--chart=webapp",
		"--export",
	})

	require.Error(t, err)
}

func TestGenIngressSimple(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewIngressCmd, []string{
		"test-ingress",
		"--rule=example.com/*=svc:80",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenIngressWithTLS(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewIngressCmd, []string{
		"test-ingress-tls",
		"--rule=secure.example.com/*=svc:443,tls=my-tls-secret",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenIngressMultipleRules(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewIngressCmd, []string{
		"test-ingress-multi",
		"--rule=api.example.com/*=api-svc:8080",
		"--rule=web.example.com/*=web-svc:80",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenJob(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewJobCmd, []string{
		"test-job",
		"--image=busybox:latest",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenNamespace(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewNamespaceCmd, []string{"test-namespace"})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenPodDisruptionBudget(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewPodDisruptionBudgetCmd, []string{
		"test-pdb",
		"--min-available=2",
		"--selector=app=test",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenPriorityClass(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewPriorityClassCmd, []string{
		"test-priority",
		"--value=1000",
		"--description=Test priority class",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenQuota(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewQuotaCmd, []string{
		"test-quota",
		"--hard=cpu=1,memory=1Gi,pods=10",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenRoleBinding(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewRoleBindingCmd, []string{
		"test-rolebinding",
		"--role=test-role",
		"--user=test-user",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenSecretGeneric(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewSecretCmd, []string{
		"generic", "test-secret",
		"--from-literal=key1=value1",
		"--from-literal=key2=value2",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenSecretTLS(t *testing.T) {
	t.Parallel()

	certFile := filepath.Join("testdata", "tls.crt")
	keyFile := filepath.Join("testdata", "tls.key")

	output, _, err := execGen(t, gen.NewSecretCmd, []string{
		"tls", "test-tls-secret",
		"--cert=" + certFile,
		"--key=" + keyFile,
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenSecretDockerRegistry(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewSecretCmd, []string{
		"docker-registry", "test-docker-secret",
		"--docker-server=https://registry.example.com",
		"--docker-username=testuser",
		"--docker-password=testpass123",
		"--docker-email=testuser@example.com",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenServiceClusterIP(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewServiceCmd, []string{
		"clusterip", "test-svc",
		"--tcp=80:8080",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenServiceNodePort(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewServiceCmd, []string{
		"nodeport", "test-svc",
		"--tcp=80:8080",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenServiceLoadBalancer(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewServiceCmd, []string{
		"loadbalancer", "test-svc",
		"--tcp=80:8080",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenServiceExternalName(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewServiceCmd, []string{
		"externalname", "test-svc",
		"--external-name=example.com",
	})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}

func TestGenServiceAccount(t *testing.T) {
	t.Parallel()

	output, _, err := execGen(t, gen.NewServiceAccountCmd, []string{"test-sa"})

	require.NoError(t, err)
	snaps.MatchSnapshot(t, output)
}
