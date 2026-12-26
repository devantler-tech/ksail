package workload_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/assert"
)

func newClusterWithRules(rules string) *v1alpha1.Cluster {
	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Workload.Validation.Rules = rules

	return cfg
}

func TestResolveCELRulesPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		cfg         *v1alpha1.Cluster
		configFound bool
		rulesFlag   string
		want        string
	}{
		{
			name:        "flag overrides config",
			cfg:         newClusterWithRules("config-rules.yaml"),
			configFound: true,
			rulesFlag:   "flag-rules.yaml",
			want:        "flag-rules.yaml",
		},
		{
			name:        "empty flag falls back to config",
			cfg:         newClusterWithRules("config-rules.yaml"),
			configFound: true,
			rulesFlag:   "",
			want:        "config-rules.yaml",
		},
		{
			name:        "empty flag and no config yields empty",
			cfg:         &v1alpha1.Cluster{},
			configFound: false,
			rulesFlag:   "",
			want:        "",
		},
		{
			name:        "empty flag and unset config field yields empty",
			cfg:         newClusterWithRules(""),
			configFound: true,
			rulesFlag:   "",
			want:        "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := workload.ExportResolveCELRulesPath(
				testCase.cfg, testCase.configFound, testCase.rulesFlag,
			)
			assert.Equal(t, testCase.want, got)
		})
	}
}
