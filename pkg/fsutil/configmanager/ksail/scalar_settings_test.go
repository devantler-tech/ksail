package configmanager_test

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// scalarField is a setting that holds one value, found by the name that ksail.yaml uses for it.
type scalarField struct {
	path  string
	index []int
	kind  reflect.Kind
}

// yamlScalars walks the JSON names, which are the documented ones. The code under test uses the decoder's.
func yamlScalars(structType reflect.Type, path string, index []int) []scalarField {
	var found []scalarField

	for field := range structType.Fields() {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" || field.Tag.Get("mapstructure") == "-" {
			continue
		}

		fieldPath, fieldIndex := path, append(append([]int{}, index...), field.Index...)
		if !strings.Contains(options, "inline") {
			fieldPath += "." + name
		}

		fieldType := field.Type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}

		switch {
		case fieldType == reflect.TypeFor[metav1.Duration]():
			found = append(found, scalarField{fieldPath, fieldIndex, reflect.Struct})
		case fieldType.Kind() == reflect.Struct:
			found = append(found, yamlScalars(fieldType, fieldPath, fieldIndex)...)
		case fieldType.Kind() != reflect.Slice && fieldType.Kind() != reflect.Map:
			found = append(found, scalarField{fieldPath, fieldIndex, fieldType.Kind()})
		}
	}

	return found
}

// TestEveryScalarSettingFollowsItsVariable reproduces #9508: a variable was dropped without a warning when
// ksail.yaml didn't already have the setting.
//
//nolint:paralleltest // Uses t.Setenv and t.Chdir.
func TestEveryScalarSettingFollowsItsVariable(t *testing.T) {
	t.Chdir(t.TempDir())

	settings := yamlScalars(reflect.TypeFor[v1alpha1.Spec](), "spec", nil)
	require.Greater(t, len(settings), 50)

	values := map[reflect.Kind]string{reflect.String: "from-env", reflect.Bool: "true", reflect.Struct: "1m30s"}

	for _, setting := range settings {
		value, known := values[setting.kind]
		if !known {
			value = "7"
		}

		variable := strings.ToUpper(strings.ReplaceAll(setting.path, ".", "_"))
		t.Setenv("KSAIL_"+variable, value)
	}

	settingsReader, err := configmanager.InitializeViper("")
	require.NoError(t, err)

	var config v1alpha1.Cluster

	require.NoError(t, settingsReader.Unmarshal(
		&config, viper.DecodeHook(configmanager.ClusterDecodeHookForTest),
	))

	for _, setting := range settings {
		loaded, err := reflect.ValueOf(config.Spec).FieldByIndexErr(setting.index)
		if assert.NoError(t, err, setting.path) {
			assert.False(t, loaded.IsZero(), "%s doesn't follow its variable", setting.path)
		}
	}
}

//nolint:paralleltest // Uses t.Setenv and t.Chdir.
func TestLoadAddsAVariableThatTheFileLeavesOut(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("KSAIL_SPEC_CLUSTER_CNI", "Cilium")
	t.Setenv("KSAIL_SPEC_WORKLOAD_TAG", "from-env")

	file := "apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n    distribution: Vanilla\n" +
		"    distributionConfig: kind.yaml\n  workload:\n    tag: from-file\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ksail.yaml"), []byte(file), 0o600))

	config, err := configmanager.NewConfigManager(io.Discard, "").Load(
		configmanagerinterface.LoadOptions{Silent: true, SkipValidation: true},
	)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.CNICilium, config.Spec.Cluster.CNI)
	assert.Equal(t, "from-env", config.Spec.Workload.Tag, "a variable still replaces a value in the file")
	assert.Empty(t, config.Spec.Cluster.Provider, "a setting without a variable stays unset")
}
