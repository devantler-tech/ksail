#!/usr/bin/env bash
# Compare the GoReleaser build phase on one runner and across the five CLI targets.
set -euo pipefail

if (($# != 1)); then
	printf 'usage: summarize-cli-build-benchmark.sh <measurement-directory>\n' >&2
	exit 2
fi

if [[ ! -d $1 ]]; then
	printf 'Benchmark measurement directory does not exist: %s\n' "$1" >&2
	exit 1
fi

shopt -s nullglob dotglob
measurements=("$1"/*.json)
if ((${#measurements[@]} != 6)); then
	printf 'Expected six benchmark measurement files, found %s.\n' "${#measurements[@]}" >&2
	exit 1
fi

read_measurements() {
	local file
	for file in "${measurements[@]}"; do
		if [[ ! -f $file || -L $file ]]; then
			printf 'Benchmark measurement must be a regular file: %s\n' "$file" >&2
			return 1
		fi
		# Check the paths before jq combines object keys. A close event names the parent.
		jq -cs --stream '
			. as $events
			| map(if length == 1 then .[0][:-1] else .[0] end) as $paths
			| if ([$paths[] | select(length == 0)] | length) != 1
			  then error("expected one JSON record per file")
			  elif ($paths | length) != ($paths | unique | length)
			  then error("duplicate JSON field")
			  else fromstream($events[])
			  end
		' <"$file" || {
			printf 'Invalid benchmark measurement file: %s\n' "$file" >&2
			return 1
		}
	done
}

# Normalize unusable evidence to exit 1. Rendering starts after all checks pass.
if ! read_measurements | jq -ers '
	def require(condition; $message):
		if condition then . else error($message) end;
	def hex($length):
		type == "string" and test("\\A[0-9a-fA-F]{\($length)}\\z");
	def metadata_text:
		type == "string" and test("\\S") and (explode | all(. >= 32 and . != 127));
	def unsigned:
		type == "number" and . >= 0 and . <= 9007199254740991;
	def whole:
		unsigned and floor == .;
	def identity:
		[.source | ascii_downcase] + [.tag, .runner, .goreleaser];
	def duration:
		.finished - .started;
	def hook_total($field):
		if all(.[]; .hooks != null) then
			([.[].hooks[$field]] | add | (. * 1000 | round) / 1000)
		else "unknown"
		end;
	def comparison($first; $second):
		if $first == $second then "match" else "different" end;

	# GoOS and GoArch pairs from the release workflow CLI matrix.
	["darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"] as $targets
	| require(length == 6; "expected six benchmark measurement records")
	| require(all(.[]; type == "object" and (.strategy == "serial" or .strategy == "parallel"));
		"invalid benchmark measurement strategy")
	| require(all(.[]; (.source | hex(40)) and all(.tag, .runner, .goreleaser; metadata_text));
		"invalid source, tag, runner, or GoReleaser version")
	| require(all(.[]; (.started | whole) and (.finished | whole) and .started <= .finished);
		"invalid build timestamps")
	| require(all(.[]; has("hooks") and
		(.hooks | . == null or (type == "object" and all(.globalSeconds, .targetSeconds; unsigned))));
		"invalid hook timings")
	| require(all(.[]; .artifacts | type == "object" and
		all(.[]; type == "object" and (.sha256 | hex(64)) and (.bytes | whole and . > 0)));
		"invalid artifact digest or size")
	| require((map(select(.strategy == "serial")) | length) == 1;
		"expected one serial and five parallel measurements")
	| (.[] | select(.strategy == "serial")) as $serial
	| map(select(.strategy == "parallel")) as $parallel
	| require(all(.[]; identity == ($serial | identity));
		"measurements disagree on source, tag, runner, or GoReleaser version")
	| require(($serial.artifacts | keys) == $targets; "serial CLI targets differ from the release matrix")
	| require(all($parallel[]; (.artifacts | length) == 1) and
		([$parallel[].artifacts | keys[]] | sort) == $targets;
		"expected one parallel measurement for each CLI target")
	| ($parallel | map(.artifacts) | add) as $parallel_artifacts
	| ($serial | duration) as $serial_seconds
	| (($parallel | map(.finished) | max) - ($parallel | map(.started) | min)) as $parallel_wall
	| ($parallel | map(duration) | add) as $parallel_sum
	| "## CLI build benchmark",
	  "",
	  "    Source \($serial.source)",
	  "    Tag \($serial.tag)",
	  "    Runner \($serial.runner)",
	  "    GoReleaser \($serial.goreleaser)",
	  "",
	  "These timings cover the GoReleaser build phase. Parallel wall time spans the earliest build start to the latest build finish. Summed build time adds the time spent on each runner.",
	  "",
	  "| Strategy | Build wall time (s) | Summed build time (s) | Global hooks (s) | Target hooks (s) |",
	  "|---|---:|---:|---:|---:|",
	  "| Serial | \($serial_seconds) | \($serial_seconds) | \([$serial] | hook_total("globalSeconds")) | \([$serial] | hook_total("targetSeconds")) |",
	  "| Parallel | \($parallel_wall) | \($parallel_sum) | \($parallel | hook_total("globalSeconds")) | \($parallel | hook_total("targetSeconds")) |",
	  "",
	  "The release embeds the GoReleaser build timestamp in each binary, so equal source and tool versions can produce different digests.",
	  "",
	  "| CLI target | Serial bytes | Parallel bytes | Size | Serial SHA-256 | Parallel SHA-256 | Digest |",
	  "|---|---:|---:|---|---|---|---|",
	  ($targets[] as $target
	   | $serial.artifacts[$target] as $before
	   | $parallel_artifacts[$target] as $after
	   | ($before.sha256 | ascii_downcase) as $before_sha
	   | ($after.sha256 | ascii_downcase) as $after_sha
	   | "| \($target) | \($before.bytes) | \($after.bytes) | \(comparison($before.bytes; $after.bytes)) | \($before_sha) | \($after_sha) | \(comparison($before_sha; $after_sha)) |")
'; then
	exit 1
fi
