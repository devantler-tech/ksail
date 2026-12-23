# Mirror archives for system tests

The Docker CI matrix consumes a validated mirror artifact from its warm job.
Each artifact contains five registry-volume archives, their exact producer key,
and a checksum manifest. Missing identity, incomplete archives, invalid tar data,
or changed checksums stop the restore before cluster creation.

The producer publishes an artifact even when its shared cache already contains
valid archives. Artifacts have one-day retention and a unique name per producer
attempt. Consumers receive the artifact ID through job outputs, so retrying only
a consumer reuses its successful producer's artifact. Rerun the producer as well
if the artifact has expired or was deleted.

The shared mirror cache remains a warm-up optimization. Only default-branch
pushes or dispatches save the large mirror-volume cache; PRs and other refs
still restore reusable entries, then publish their validated run artifact.
A cold PR warms its mirrors once for the whole matrix without retaining a
second multi-gigabyte copy in the repository cache budget. The warm job currently
runs for PRs and opt-in dispatches, so dispatching the full CI suite on the default
branch also refreshes the reusable warming cache.

Optional KWOK and distribution-node image caches are independent. The standalone k3k sentinel
supplies no artifact ID and retains its cache restore and live-pull fallback.

For a Docker Hub credential retirement trial, dispatch CI with `dockerhub_anonymous` and
`run_system_tests` enabled. The mirror producer pulls without a Docker Hub login, skips shared
image caches and fails when it cannot prepare a node image. The Docker matrix imports that run's verified mirror artifact, skips reusable node
image caches, and gives nested clusters empty Docker Hub credentials. The aggregate check requires
the producer and full matrix to succeed.

The standalone k3k sentinel accepts the same input and skips mirror-cache restore. A Hetzner dispatch
with that input skips the runner's Docker Hub login while exercising its selected system test.

Importing and exporting a mirror volume runs a small helper container. Both
actions pull that helper image first through `pull-helper-image.sh`, with three
attempts. If those are refused, it tries three more times to pull a copy pinned
by digest from Amazon's public registry, and gives it the same image name. If
neither source serves it, the step fails and names the helper image; no mirror
volume or archive has been changed at that point.
