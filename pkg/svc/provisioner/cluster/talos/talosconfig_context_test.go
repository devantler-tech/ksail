package talosprovisioner_test

import (
	"path/filepath"
	"testing"

	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savedTalosconfig writes a talosconfig with these contexts and returns its path.
func savedTalosconfig(t *testing.T, current string, contexts []string) string {
	t.Helper()

	saved := &clientconfig.Config{Context: current, Contexts: map[string]*clientconfig.Context{}}

	for _, name := range contexts {
		saved.Contexts[name] = &clientconfig.Context{CA: name}
	}

	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, saved.Save(path))

	return path
}

func TestOpenClusterTalosconfigSelectsfunc TestOpenClusterTalosconfigSelectsTheClustersContext(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		contexts []string
		current  string
		cluster  string
		want     string
	}{
		"another cluster was created last": {
			contexts: []string{
				"one",
				"two",
				"three",
			},
			current: "three",
			cluster: "two",
			want:    "two",
		},
		"the cluster is current": {
			contexts: []string{"one", "two"}, current: "two", cluster: "two", want: "two",
		},
		"a leftover context made Talos rename the current one": {
			contexts: []string{"one", "one-1"}, current: "one-1", cluster: "one", want: "one-1",
		},
		"only renamed contexts are left": {
			contexts: []string{"one-2", "one-9", "one-10", "two"}, current: "two",
			cluster: "one", want: "one-10",
		},
		"a cluster whose name only starts the same": {
			contexts: []string{"one-big", "two"}, current: "two", cluster: "one", want: "two",
		},
		"no context for the cluster": {
			contexts: []string{"admin"}, current: "admin", cluster: "one", want: "admin",
		},
		"no cluster name": {
			contexts: []string{"one", "two"}, current: "two", cluster: "", want: "two",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := savedTalosconfig(t, test.current, test.contexts)

			config, err := talosprovisioner.OpenClusterTalosconfig(path, test.cluster)
			require.NoError(t, err)
			assert.Equal(t, test.want, config.Context)

			reopened, err := clientconfig.Open(path)
			require.NoError(t, err)
			assert.Equal(t, test.current, reopened.Context, "the file keeps the user's choice")
		})
	}
}
