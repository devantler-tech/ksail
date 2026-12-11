package workload_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const configMapTeamMutation = `apiVersion: kyverno.io/v1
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
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              team: platform
`

func TestValidateKyvernoMutatesConfigMapBeforeValidation(t *testing.T) {
	t.Parallel()

	policies := requireTeamLabelPolicy("Enforce") + "---\n" +
		requireTeamLabelValidatingPolicy("Deny") + "---\n" + configMapTeamMutation
	dir := writeKyvernoKustomization(t, policies, false)

	out, err := runValidate(t, dir, "--kyverno-policies")
	require.NoError(t, err)
	assert.NotContains(t, out, "not evaluable offline")
}

const podTeamPolicies = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: require-team-label
spec:
  rules:
    - name: check-team
      match:
        any:
          - resources:
              kinds: [Pod]
      validate:
        failureAction: Enforce
        message: Pods must carry a team label
        pattern:
          metadata:
            labels:
              team: platform
---
apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-team-to-pod
  annotations:
    pod-policies.kyverno.io/autogen-controllers: none
spec:
  rules:
    - name: add-team
      match:
        any:
          - resources:
              kinds: [Pod]
      mutate:
        patchStrategicMerge:
          metadata:
            labels:
              team: platform
`

const podAndDeployment = `apiVersion: v1
kind: Pod
metadata:
  name: standalone
  namespace: default
spec:
  containers:
    - name: app
      image: nginx:stable
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: controller
  namespace: default
spec:
  selector:
    matchLabels:
      app: example
  template:
    metadata:
      labels:
        app: example
    spec:
      containers:
        - name: app
          image: nginx:stable
`

func TestValidateKyvernoKeepsPodMutationOffController(t *testing.T) {
	t.Parallel()

	dir := writeKyvernoKustomization(t, podTeamPolicies, false)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "configmap.yaml"), []byte(podAndDeployment), 0o600,
	))

	_, err := runValidate(t, dir, "--kyverno-policies")
	require.ErrorContains(
		t, err, `rule "autogen-check-team" failed for Deployment/default/controller`,
	)
	assert.NotContains(t, err.Error(), "Pod/default/standalone")
}

func TestValidateKyvernoNamesUnsupportedExistingObjectMutation(t *testing.T) {
	t.Parallel()

	const mutation = `apiVersion: kyverno.io/v1
kind: ClusterPolicy
metadata:
  name: add-team-to-other-object
spec:
  rules:
    - name: add-team-to-target
      match:
        any:
          - resources:
              kinds: [ConfigMap]
      mutate:
        targets:
          - apiVersion: v1
            kind: ConfigMap
            namespace: default
            name: another-config
        patchStrategicMerge:
          metadata:
            labels:
              team: platform
`

	dir := writeKyvernoKustomization(t, mutation, false)

	out, err := runValidate(t, dir, "--kyverno-policies")
	require.NoError(t, err)
	assert.Contains(
		t, out, `policy "add-team-to-other-object" rule "add-team-to-target" not evaluable offline`,
	)
}
