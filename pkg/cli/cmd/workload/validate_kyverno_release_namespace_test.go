package workload_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// labelsFluxSystemConfigMaps is a Kyverno mutation that labels the ConfigMaps of
// the flux-system namespace only, so it depends on the namespace of an object.
const labelsFluxSystemConfigMaps = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-team-label
spec:
  rules:
    - name: add-team
      match:
        any:
          - resources:
              kinds: [ConfigMap]
              namespaces: [flux-system]
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              team: platform
`

// A chart that leaves out metadata.namespace is checked in the namespace of its
// release: a mutation that selects on the namespace is applied instead of being
// reported as not evaluable offline (devantler-tech/ksail#9379).
func TestValidateKyvernoChecksChartObjectInItsReleaseNamespace(t *testing.T) {
	t.Parallel()

	dir := writeHelmReleaseKustomization(t, localChartURL(t, "nonamespacechart"))

	for name, content := range map[string]string{
		"policies.yaml": requireTeamLabelPolicy("Enforce") + "---\n" + labelsFluxSystemConfigMaps,
		"kustomization.yaml": `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ocirepository.yaml
  - helmrelease.yaml
  - policies.yaml
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	out, err := validateKyvernoPolicies(t, dir)
	require.NoError(t, err, "the mutation adds the label that the enforcing policy requires")
	assert.NotContains(t, out, "not evaluable offline")
}
