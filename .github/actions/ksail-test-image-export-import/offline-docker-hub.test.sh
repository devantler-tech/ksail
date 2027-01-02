#!/usr/bin/env bash
# Exercise the offline mirror fixture without Docker or network access.
set -euo pipefail

action_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir "$fixture/bin"

export FIXTURE_UPSTREAM='http://172.17.0.1:5505'
export FIXTURE_CONTAINER=ksail-docker-hub-offline-17-2
export FIXTURE_STATE="$fixture/state"
export FIXTURE_CALLS="$fixture/calls"
export FIXTURE_CASE=success
export GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted GITHUB_RUN_ID=17 GITHUB_RUN_ATTEMPT=2

cat >"$fixture/bin/docker" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
printf 'docker %s\n' "$*" >>"$FIXTURE_CALLS"
case "$1" in
inspect)
	[[ $# == 6 && "$2 $3 $4" == '--type container --format' ]]
	case "$6" in
	warm-mirror-export-control-plane) echo 'warm-mirror-export control-plane' ;;
	warm-mirror-export-docker.io) echo '172.18.0.4' ;;
	*) exit 99 ;;
	esac
	;;
exec)
	[[ "$2" == warm-mirror-export-control-plane ]]
	case "$3" in
	containerd)
		[[ $# == 5 && "$4 $5" == 'config dump' ]]
		path=/etc/containerd/certs.d
		if [[ $FIXTURE_CASE == inactive ]]; then
			path=/opt/unrelated-certs
		fi
		printf '[plugins."io.containerd.cri.v1.images".registry]\n  config_path = %s\n' "'$path'"
		;;
	cat)
		[[ $# == 4 && "$4" == /etc/containerd/certs.d/docker.io/hosts.toml ]]
		server=$FIXTURE_UPSTREAM
		if [[ $FIXTURE_CASE == remote ]]; then
			server='https://registry-1.docker.io'
		fi
		printf 'server = "%s"\n\n' "$server"
		if [[ $FIXTURE_CASE != missing ]]; then
			printf '[host."http://warm-mirror-export-docker.io:5000"]\n  capabilities = ["pull", "resolve"]\n'
		fi
		;;
	*) exit 99 ;;
	esac
	;;
port)
	[[ $# == 3 && "$2 $3" == "$FIXTURE_CONTAINER 5000/tcp" && $(<"$FIXTURE_STATE") == running ]]
	echo "${FIXTURE_UPSTREAM#http://}"
	;;
stop)
	[[ $# == 2 && "$2" == "$FIXTURE_CONTAINER" && $(<"$FIXTURE_STATE") == running ]]
	echo stopped >"$FIXTURE_STATE"
	;;
start)
	[[ $# == 2 && "$2" == "$FIXTURE_CONTAINER" && $FIXTURE_CASE != restart-failure ]]
	echo running >"$FIXTURE_STATE"
	;;
*) exit 99 ;;
esac
SH

cat >"$fixture/bin/curl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
printf 'curl %s\n' "$*" >>"$FIXTURE_CALLS"
for arg in --disable --noproxy '*' --silent --show-error --connect-timeout 2 --max-time 5 --output /dev/null --write-out '%{http_code}'; do
	[[ "$1" == "$arg" ]] || exit 99
	shift
done

if [[ $# == 1 ]]; then
	[[ "$1" == "$FIXTURE_UPSTREAM/v2/" && $(<"$FIXTURE_STATE") == running ]] || exit 99
	echo 200
	exit
fi

[[ $(<"$FIXTURE_STATE") == stopped && "$1" == --header &&
	"$2" == 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' ]] || exit 99
shift 2
manifest=/v2/traefik/whoami/manifests/v1.10

if [[ $# == 1 && "$1" == "$FIXTURE_UPSTREAM$manifest" ]]; then
	case "$FIXTURE_CASE" in
	reachable) echo 404 ;;
	timeout) exit 28 ;;
	*) exit 7 ;;
	esac
else
	[[ $# == 3 && "$*" == "--resolve warm-mirror-export-docker.io:5000:172.18.0.4 http://warm-mirror-export-docker.io:5000$manifest" ]] || exit 99
	case "$FIXTURE_CASE" in
	uncached) echo 404 ;;
	*) echo 200 ;;
	esac
fi
SH
chmod +x "$fixture/bin/docker" "$fixture/bin/curl"

run() {
	: >"$FIXTURE_CALLS"
	PATH="$fixture/bin:$PATH" bash "$action_dir/offline-docker-hub.sh" "$@" >"$fixture/output" 2>&1
}

reject() {
	local message=$1
	shift
	if run "$@"; then
		echo "FAIL: The script accepted $FIXTURE_CASE $*." >&2
		exit 1
	fi
	grep -Fq "$message" "$fixture/output"
}

echo running >"$FIXTURE_STATE"
run deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
[[ $(<"$FIXTURE_STATE") == stopped ]]
grep -Fq 'refused /v2/traefik/whoami/manifests/v1.10; Kind mirror' "$fixture/output"

run restore "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
[[ $(<"$FIXTURE_STATE") == running ]]
grep -Fxq "docker start $FIXTURE_CONTAINER" "$FIXTURE_CALLS"
grep -Fq 'Restored the Docker Hub fixture upstream' "$fixture/output"

RUNNER_ENVIRONMENT=self-hosted reject 'only runs on a GitHub-hosted CI runner' deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
test ! -s "$FIXTURE_CALLS"
reject 'fixture container for this run attempt' deny "$FIXTURE_UPSTREAM" ksail-docker-hub-offline-17-1
test ! -s "$FIXTURE_CALLS"

FIXTURE_CASE=inactive reject 'does not use the fixture hosts directory' deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
FIXTURE_CASE=remote reject 'fallback in Kind hosts.toml must match' deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
FIXTURE_CASE=missing reject 'Expected one Docker Hub mirror table' deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
[[ $(<"$FIXTURE_STATE") == running ]]

FIXTURE_CASE=reachable reject 'curl status 0' deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
[[ $(<"$FIXTURE_STATE") == stopped ]]
run restore "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"

FIXTURE_CASE='timeout' reject 'curl status 28' deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
run restore "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"

FIXTURE_CASE=uncached reject 'returned HTTP 404' deny "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
FIXTURE_CASE=restart-failure reject 'Could not restart' restore "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
[[ $(<"$FIXTURE_STATE") == stopped ]]
run restore "$FIXTURE_UPSTREAM" "$FIXTURE_CONTAINER"
[[ $(<"$FIXTURE_STATE") == running ]]

echo 'PASS: offline Docker Hub fixture verifies routing, distinguishes refusal from HTTP errors, and restores the upstream'
