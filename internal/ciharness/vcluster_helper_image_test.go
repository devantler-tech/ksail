package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const vclusterHelperImageScript = ".github/actions/ksail-cluster/pull-vcluster-helper-image.sh"

// fakeDockerPull records every call and pulls only from the source named in SERVES.
const fakeDockerPull = `#!/bin/sh
if [ "$1" = image ]; then [ "$SERVES" = local ]; exit; fi
echo "$*" >>"$CALLS_FILE"
if [ "$1" = tag ]; then exit 0; fi
case "$3" in "$SERVES"/*) exit 0 ;; *) exit 1 ;; esac
`

// vCluster starts a plain "alpine" container, which Docker pulls from Docker Hub when it is
// missing. Docker Hub refuses shared runners, so the image must come from another source first.
func TestVClusterHelperImage_ComesFromAnotherSourceThanDockerHub(t *testing.T) {
	t.Parallel()

	const (
		google = "pull --quiet mirror.gcr.io/library/alpine:latest\n"
		amazon = "pull --quiet public.ecr.aws/docker/library/alpine:latest\n"
		hub    = "pull --quiet docker.io/library/alpine:latest\n"
	)

	for _, test := range []struct {
		name    string
		serves  string
		want    string
		wantErr bool
	}{
		{name: "already present", serves: "local"},
		{
			name: "Google", serves: "mirror.gcr.io",
			want: google + "tag mirror.gcr.io/library/alpine:latest alpine:latest\n",
		},
		{
			name: "Amazon when Google refuses", serves: "public.ecr.aws",
			want: google + google + amazon +
				"tag public.ecr.aws/docker/library/alpine:latest alpine:latest\n",
		},
		{
			name: "nothing serves it", serves: "none",
			want: google + google + amazon + amazon + hub + hub, wantErr: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			directory := t.TempDir()
			calls := filepath.Join(directory, "calls")
			require.NoError(t, os.WriteFile(calls, nil, 0o600))
			writeExecutableStub(t, filepath.Join(directory, "sleep"), "#!/bin/sh\n")
			writeExecutableStub(t, filepath.Join(directory, "docker"), fakeDockerPull)

			command := exec.CommandContext(t.Context(), "bash", vclusterHelperImageScript)
			command.Dir = "../.."

			command.Env = append(os.Environ(),
				"PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
				"CALLS_FILE="+calls, "SERVES="+test.serves)
			output, err := command.CombinedOutput()

			if test.wantErr {
				require.Error(t, err, "%s", output)
				assert.Contains(t, string(output), "Failed to obtain alpine:latest")
			} else {
				require.NoError(t, err, "%s", output)
			}

			got, err := os.ReadFile(
				calls,
			) //nolint:gosec // The path is inside this test's directory.
			require.NoError(t, err)
			assert.Equal(t, test.want, string(got))
		})
	}
}

// The image has to be there before the cluster is created.
func TestVClusterHelperImage_IsPulledBeforeTheClusterIsCreated(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/ksail-cluster/action.yml")
	pull, create := -1, -1

	for index, step := range action.Runs.Steps {
		switch step.Name {
		case "📥 Pre-pull vCluster helper image":
			pull = index

			assert.Equal(t,
				"inputs.provider == 'Docker' && inputs.distribution == 'VCluster'", step.If)
			assert.Contains(t, step.Run, filepath.Base(vclusterHelperImageScript))
		case "🚀 Create Cluster":
			create = index
		}
	}

	require.NotEqual(t, -1, pull)
	require.NotEqual(t, -1, create)
	assert.Less(t, pull, create)
}
