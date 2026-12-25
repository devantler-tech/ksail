#!/usr/bin/env bash
# Every image goes through the mirror of its registry, several at once, and a failure stays visible
# without stopping the rest.
set -euo pipefail

action_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/bin"

# A download marks itself as running, waits until a second one runs too, and refuses the references
# in "refused".
cat >"$fixture/bin/download" <<'SH'
#!/usr/bin/env bash
printf '%s\n' "$1" >>"$FIXTURE/pulls"
: >"$FIXTURE/running.$$"
for _ in $(seq 1 50); do
	running=("$FIXTURE"/running.*)
	if ((${#running[@]} > 1)); then
		touch "$FIXTURE/together"
	fi
	[[ -e "$FIXTURE/together" ]] && break
	sleep 0.1
done
rm "$FIXTURE/running.$$"
! grep -qxF -- "$1" "$FIXTURE/refused"
SH
cat >"$fixture/bin/docker" <<'SH'
#!/usr/bin/env bash
[[ "$1 $3" == "pull --quiet" && "$2" != localhost:* ]] || exit 99
exec download "$2"
SH
# Only a mirror is filled with skopeo, and what it downloads is thrown away.
cat >"$fixture/bin/skopeo" <<'SH'
#!/usr/bin/env bash
source=${*: -2:1} target=${*: -1}
[[ "$1" == copy && "$source" == docker://localhost:* && "$target" == dir:* ]] || exit 99
printf '%s\n' "${target#dir:}" >>"$FIXTURE/targets"
exec download "${source#docker://}"
SH
chmod +x "$fixture/bin/"*

fail() {
	echo "FAIL: $1" >&2
	printf '%s\n' "$output" >&2
	exit 1
}

cat >"$fixture/images" <<'TXT'
docker.io/library/busybox:1.37
ghcr.io/fluxcd/helm-controller:v1
quay.io/argoproj/argocd:v3
registry.k8s.io/pause:3.10
ecr-public.aws.com/docker/library/redis:8
reg.kyverno.io/kyverno/kyverno:v1
rancher/k3s:v1
library/nginx:1
nginx:latest
ghcr.io/refused/everywhere:v1
quay.io/refused/mirror:v1
quay.io/cilium/cilium:v1@sha256:abc
TXT
printf '%s\n' localhost:5001/refused/everywhere:v1 ghcr.io/refused/everywhere:v1 \
	localhost:5002/refused/mirror:v1 >"$fixture/refused"

export FIXTURE="$fixture" PATH="$fixture/bin:$PATH" GITHUB_OUTPUT="$fixture/output"
: >"$GITHUB_OUTPUT"
output=$(bash "$action_dir/pull-images.sh" "$fixture/images") ||
	fail "a failed image must not stop the rest"

want=$(
	sort <<'TXT'
localhost:5000/library/busybox:1.37
localhost:5001/fluxcd/helm-controller:v1
localhost:5002/argoproj/argocd:v3
localhost:5003/pause:3.10
reg.kyverno.io/kyverno/kyverno:v1
localhost:5000/rancher/k3s:v1
localhost:5000/library/nginx:1
localhost:5000/library/nginx:latest
localhost:5001/refused/everywhere:v1
ghcr.io/refused/everywhere:v1
localhost:5002/refused/mirror:v1
quay.io/refused/mirror:v1
localhost:5002/cilium/cilium@sha256:abc
TXT
)
[[ "$(sort "$fixture/pulls")" == "$want" ]] || fail "unexpected pulls: $(sort "$fixture/pulls")"
[[ -e "$fixture/together" ]] || fail "the images were pulled one at a time"
grep -qxF "FAILED ghcr.io/refused/everywhere:v1" <<<"$output" || fail "the failed image is not named"
grep -qF "Pulled 11/12 images successfully" <<<"$output" || fail "wrong count"

while IFS= read -r target; do
	[[ ! -e "$target" ]] || fail "a downloaded image was left behind: $target"
done <"$fixture/targets"

[[ ! -s "$GITHUB_OUTPUT" ]] || fail "mirrors without every image must not be reused"

# An image that only its own registry could provide is missing from the mirror as well.
grep -v '^ghcr.io/refused/' "$fixture/images" >"$fixture/direct"
output=$(bash "$action_dir/pull-images.sh" "$fixture/direct") || fail "the direct pull failed"
[[ ! -s "$GITHUB_OUTPUT" ]] || fail "a direct pull does not fill the mirror"

grep -v refused "$fixture/images" >"$fixture/mirrored"
output=$(bash "$action_dir/pull-images.sh" "$fixture/mirrored") || fail "the pull failed"
[[ "$(cat "$GITHUB_OUTPUT")" == all-mirrored=true ]] || fail "complete mirrors are not reported"

echo "PASS: pull-images"
