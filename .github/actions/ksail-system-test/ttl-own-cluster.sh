#!/usr/bin/env bash
# Run the real `ksail cluster create --ttl` on KWOK clusters, which start in a few seconds:
# it deletes the cluster it created, and never a cluster that replaced it under the same name.
set -euo pipefail

own=ttl-own
replaced=ttl-replaced

work=$(mktemp -d)
# A directory without ksail.yaml, so that only the flags below describe the clusters.
cd "$work"
waiting=""

fail() {
	echo "::error::$1" >&2
	exit 1
}

# api_server prints the container ID of the cluster's API server, or nothing when there is none.
api_server() {
	docker ps --all --no-trunc --quiet --filter "name=^/?kwok-$1-kube-apiserver$"
}

create() {
	timeout --kill-after=10s 5m \
		ksail cluster create --distribution KWOK --provider Docker --name "$@" 2>&1
}

delete() {
	timeout --kill-after=10s 2m ksail cluster delete --provider Docker --name "$1" --force 2>&1
}

cleanup() {
	if [ -n "$waiting" ]; then
		kill "$waiting" 2>/dev/null || true
	fi
	for name in "$own" "$replaced"; do
		if [ -n "$(api_server "$name")" ]; then
			delete "$name" || true
		fi
	done
	rm -rf "$work"
}
trap cleanup EXIT

echo "== A cluster is deleted when its time is up =="
create "$own" --ttl 5s | tee own.log
grep -Fq "cluster will auto-destroy in 5s" own.log || fail "The command did not wait for the time limit"
grep -Fq "auto-destroyed after TTL expiry" own.log || fail "The command did not report the deletion"
[ -z "$(api_server "$own")" ] || fail "The cluster still exists after its time limit"

echo "== A cluster that replaced it is kept =="
timeout --kill-after=10s 10m \
	ksail cluster create --distribution KWOK --provider Docker --name "$replaced" --ttl 90s \
	>replaced.log 2>&1 &
waiting=$!
until grep -Fq "cluster will auto-destroy in 1m30s" replaced.log; do
	kill -0 "$waiting" 2>/dev/null || {
		cat replaced.log
		fail "The command ended before it waited for the time limit"
	}
	sleep 1
done
first=$(api_server "$replaced")
[ -n "$first" ] || fail "The first cluster is not running"

delete "$replaced"
[ -z "$(api_server "$replaced")" ] || fail "The first cluster was not deleted"
create "$replaced"
second=$(api_server "$replaced")
[ -n "$second" ] || fail "The second cluster is not running"
[ "$second" != "$first" ] || fail "The second cluster is not a new one"
kill -0 "$waiting" 2>/dev/null || fail "The time limit ended before the second cluster was ready"

status=0
wait "$waiting" || status=$?
waiting=""
cat replaced.log
[ "$status" -eq 0 ] || fail "The waiting command failed with exit code $status"
grep -Fq "nothing was deleted" replaced.log || fail "The command did not say that it kept the cluster"
[ "$(api_server "$replaced")" = "$second" ] || fail "The command deleted the cluster that replaced its own"

echo "--ttl deleted its own cluster and kept the one that replaced it"
