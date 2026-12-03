package workload_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/cli/experimental"
	"github.com/stretchr/testify/require"
)

func TestWorkloadDiffRenderedFiles(t *testing.T) {
	t.Parallel()

	const (
		before = `apiVersion: v1
kind: Secret
metadata: {name: auth, namespace: mail}
data: {token: OLDSECRET}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: mail, namespace: mail}
spec: {replicas: 1}`
		after = `apiVersion: apps/v1
kind: StatefulSet
metadata: {namespace: mail, name: mail}
spec: {replicas: 2}
---
apiVersion: v1
kind: Secret
metadata: {name: auth, namespace: mail}
data: {token: NEWSECRET}`
	)

	output, err := runWorkloadDiffTest(t, before, after, true)
	require.NoError(t, err)
	require.Contains(t, output, "StatefulSet mail/mail")
	require.Contains(t, output, "Secret mail/auth")
	require.Contains(t, output, "redacted")
	require.Contains(t, output, `"replicas": 2`)
	require.NotContains(t, output, "OLDSECRET")
	require.NotContains(t, output, "NEWSECRET")
}

func TestWorkloadDiffIgnoresDocumentAndFieldOrder(t *testing.T) {
	t.Parallel()

	const (
		one       = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: one, namespace: mail}\ndata: {a: b, c: d}"
		reordered = "apiVersion: v1\nkind: ConfigMap\nmetadata: {namespace: mail, name: one}\ndata: {c: d, a: b}"
		two       = "apiVersion: v1\nkind: Namespace\nmetadata: {name: mail}"
	)

	output, err := runWorkloadDiffTest(t, one+"\n...\n---\n"+two, two+"\n---\n"+reordered, true)
	require.NoError(t, err)
	require.Empty(t, output)
}

func TestWorkloadDiffComparesEveryJSONDocument(t *testing.T) {
	t.Parallel()

	const (
		namespace   = `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"mail"}}`
		statefulSet = `{"apiVersion":"apps/v1","kind":"StatefulSet",
			"metadata":{"name":"mail","namespace":"mail"},"spec":{"replicas":1}}`
	)

	before := "\uFEFF" + namespace + "\n" + statefulSet
	after := namespace + "\n" + strings.Replace(statefulSet, `"replicas":1`, `"replicas":2`, 1)

	output, err := runWorkloadDiffTest(t, before, after, true)
	require.NoError(t, err)
	require.Contains(t, output, "StatefulSet mail/mail [apps] (modified)")
	require.Contains(t, output, `"replicas": 2`)
	require.NotContains(t, output, "Namespace")
}

func TestWorkloadDiffAcceptsFlowYAMLWithCommentAndEndMarker(t *testing.T) {
	t.Parallel()

	const (
		block = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: sample}"
		flow  = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"sample"}}`
	)

	output, err := runWorkloadDiffTest(t, block, flow+" # comment\n...\n", true)
	require.NoError(t, err)
	require.Empty(t, output)

	output, err = runWorkloadDiffTest(t, block, flow+"\n...\n", true)
	require.NoError(t, err)
	require.Empty(t, output)
}

func TestWorkloadDiffRejectsAmbiguousAndUnreadableInputs(t *testing.T) {
	t.Parallel()

	const (
		valid            = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}"
		validJSON        = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"a"}}`
		duplicateKeyJSON = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"PROTECTED_VALUE","name":"b"}}`
	)

	for name, input := range map[string]string{ //nolint:gosec // Synthetic input for redaction coverage.
		"duplicate object":    valid + "\n---\n" + valid,
		"duplicate field":     valid + "\nmetadata: {name: b}",
		"malformed secret":    "apiVersion: v1\nkind: Secret\nmetadata: {name: a}\ndata: {PROTECTED_VALUE,",
		"bad separator":       valid + "\n--- PROTECTED_VALUE",
		"bare YAML after end": valid + "\n...\napiVersion: v1\nkind: Secret\nmetadata: {name: PROTECTED_VALUE}",
		"bare flow after end": validJSON + "\n...\n" + duplicateKeyJSON,
		"duplicate JSON key":  validJSON + "\n" + duplicateKeyJSON,
		"trailing JSON error": validJSON + "\n" + `{"PROTECTED_VALUE":`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output, err := runWorkloadDiffTest(t, valid, input, true)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "PROTECTED_VALUE")
			require.Empty(t, output)
		})
	}
}

func TestWorkloadDiffReportsChangesWithExitCode(t *testing.T) {
	t.Parallel()

	const resource = "apiVersion: v1\nkind: Namespace\nmetadata: {name: mail}"

	output, err := runWorkloadDiffTest(t, "", resource, true, "--exit-code")

	var status interface{ KSailExitCode() int }
	require.ErrorAs(t, err, &status)
	require.Equal(t, 2, status.KSailExitCode())
	require.Contains(t, output, "Namespace <unset>/mail (added)")
}

func TestWorkloadDiffComparesListItemsAndRedactsEmbeddedSecrets(t *testing.T) {
	t.Parallel()

	const before = `apiVersion: v1
kind: List
items:
  - apiVersion: example.org/v1
    kind: Bundle
    metadata: {name: sample}
    spec:
      template:
        apiVersion: v1
        kind: Secret
        data: {token: BEFORE_PRIVATE_VALUE}`

	after := strings.Replace(before, "BEFORE_PRIVATE_VALUE", "AFTER_PRIVATE_VALUE", 1)
	output, err := runWorkloadDiffTest(t, before, after, true)
	require.NoError(t, err)
	require.Contains(t, output, "Bundle <unset>/sample")
	require.Contains(t, output, "Embedded Secret changes redacted")
	require.NotContains(t, output, "PRIVATE_VALUE")
}

func TestWorkloadDiffSecretListRedaction(t *testing.T) {
	t.Parallel()

	const list = `apiVersion: v1
kind: SecretList
items:
  - metadata: {name: auth, namespace: mail}
    data: {token: SYNTHETIC_OLD}`

	updated := strings.Replace(list, "SYNTHETIC_OLD", "SYNTHETIC_NEW", 1)

	output, err := runWorkloadDiffTest(t, list, updated, true)
	require.NoError(t, err)
	require.Contains(t, output, "Secret mail/auth")
	require.NotContains(t, output, "SYNTHETIC_")

	const bundle = "apiVersion: example.org/v1\nkind: Bundle\nmetadata: {name: data}\nspec:\n"

	embedded := func(value string) string { return bundle + "  " + strings.ReplaceAll(value, "\n", "\n  ") }
	output, err = runWorkloadDiffTest(t, embedded(list), embedded(updated), true)
	require.NoError(t, err)
	require.Contains(t, output, "Embedded Secret changes redacted")
	require.NotContains(t, output, "SYNTHETIC_")
}

func TestWorkloadDiffPreservesSecretReferences(t *testing.T) {
	t.Parallel()

	const before = `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: gateway}
spec:
  listeners:
    - tls:
        certificateRefs:
          - {kind: Secret, name: old-tls}`

	after := strings.Replace(before, "old-tls", "new-tls", 1)
	output, err := runWorkloadDiffTest(t, before, after, true)
	require.NoError(t, err)
	require.Contains(t, output, "old-tls")
	require.Contains(t, output, "new-tls")
}

func TestWorkloadDiffRequiresExperimentalOptIn(t *testing.T) {
	t.Parallel()
	output, err := runWorkloadDiffTest(t, "", "", false)
	require.ErrorIs(t, err, experimental.ErrDisabled)
	require.Empty(t, strings.TrimSpace(output))
}

func runWorkloadDiffTest(
	t *testing.T,
	before, after string,
	enabled bool,
	flags ...string,
) (string, error) {
	t.Helper()
	dir := t.TempDir()
	base := filepath.Join(dir, "previous.yaml")
	head := filepath.Join(dir, "current.yaml")

	require.NoError(t, os.WriteFile(base, []byte(before), 0o600))
	require.NoError(t, os.WriteFile(head, []byte(after), 0o600))

	cmd := workload.NewWorkloadCmd()
	cmd.PersistentFlags().Bool("experimental", false, "")

	args := append([]string{"diff", base, head}, flags...)
	if enabled {
		args = append(args, "--experimental")
	}

	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(args)
	err := cmd.Execute()

	return output.String(), err
}
