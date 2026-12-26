# Mirror archives for system tests

The Docker CI matrix consumes validated mirror artifacts from its warm job.
Four artifacts, which download at the same time, together contain five registry-volume
archives, their exact producer key, and a checksum manifest. Missing identity, incomplete archives, invalid tar data,
or changed checksums stop the restore before cluster creation.

The producer publishes the artifacts even when its shared cache already contains
valid archives. Artifacts have one-day retention and a unique name per producer
attempt. Consumers receive the artifact IDs through job outputs, so retrying only
a consumer reuses its successful producer's artifacts. Rerun the producer as well
if an artifact has expired or was deleted.

The shared mirror cache remains a warm-up optimization. Only default-branch
pushes or dispatches save the large mirror-volume cache; PRs and other refs
still restore reusable entries, then publish their validated run artifact.
A cold PR warms its mirrors once for the whole matrix without retaining a
second multi-gigabyte copy in the repository cache budget. The warm job currently
runs for PRs, merge queue entries and opt-in dispatches, so dispatching the full CI suite on the default
branch also refreshes the reusable warming cache.

The node images travel as two more artifacts of the same run: one for KWOK and one for the other
distributions. Each test host receives only the one it can use. When the producer could not prepare
them, the tests pull their node images from the registries. The standalone k3k sentinel supplies no
artifact IDs: it restores the shared mirror cache and pulls its node image from the registry.

For a Docker Hub credential retirement trial, dispatch CI with `dockerhub_anonymous` and
`run_system_tests` enabled. The mirror producer pulls without a Docker Hub login, skips shared
image caches and fails when it cannot prepare a node image. The Docker matrix imports that run's verified mirror artifacts, does not load the
prepared node images, and gives nested clusters empty Docker Hub credentials. The aggregate check requires
the producer and full matrix to succeed.

For the warm trial, enable `dockerhub_anonymous_warm` and `run_system_tests` and leave
`dockerhub_anonymous` off. Both trials skip Docker Hub login on the producer, consumers and
nested clusters. The warm trial requires validated mirror and node archives from main for the
current recipe. A recipe change first needs a merge queue run that prepared those images and
reached main. The producer serves the Docker Hub inventory from an isolated registry with no
upstream. Each consumer checks that Docker and the runner agree on the platform and that
each archived config matches it. It verifies the loaded tags against those configs, including
all six KWOK images on KWOK runners. A digest pull may register a missing mapping only if
it resolves to the same platform image config. Ordinary runs keep their fallback.

The standalone k3k sentinel and Hetzner dispatches accept only the cold option,
`dockerhub_anonymous`. The sentinel skips mirror-cache restore. A Hetzner dispatch with
that input skips the runner's Docker Hub login while exercising its selected system test.

Importing and exporting a mirror volume runs a small helper container. Both
actions pull that helper image first through `pull-helper-image.sh`, with three
attempts. If those are refused, it tries three more times to pull a copy pinned
by digest from Amazon's public registry, and gives it the same image name. If
neither source serves it, the step fails and names the helper image; no mirror
volume or archive has been changed at that point.
