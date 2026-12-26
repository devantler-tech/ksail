
echo "RESULT go test $SECONDS s, packages=$(jq -Rr 'fromjson?|select(.Test==null and (.Action=="pass" or .Action=="fail"))|.Package' "$sandbox/test.log" | sort -u | wc -l)"
jq -Rr 'fromjson?|select(.Test==null and .Elapsed!=null and (.Action=="pass" or .Action=="fail"))|"RESULT \(.Elapsed)s \(.Action) \(.Package)"' "$sandbox/test.log" | sort -t" " -k2 -rn | head -12
set -euo pipefail

# Preserve Go caches so redirecting $HOME does not trigger a cold
# rebuild and so build/module artifacts land outside the sandbox.
GOCACHE="$(go env GOCACHE)"
GOMODCACHE="$(go env GOMODCACHE)"
GOPATH="$(go env GOPATH)"
export GOCACHE GOMODCACHE GOPATH

sandbox="$(mktemp -d)"
trap 'rm -rf "$sandbox"' EXIT
mkdir -p "$sandbox/.kube" "$sandbox/.ksail"
cat > "$sandbox/.kube/config" <<'EOF'
apiVersion: v1
kind: Config
current-context: admin@home-isolation-guard
clusters:
  - cluster:
      server: https://localhost:6443
    name: home-isolation-guard
contexts:
  - context:
      cluster: home-isolation-guard
      user: admin@home-isolation-guard
    name: admin@home-isolation-guard
users:
  - name: admin@home-isolation-guard
EOF
printf '{"recent":["__home_isolation_guard__"]}' > "$sandbox/.ksail/switch-history.json"

kube_before="$(sha256sum "$sandbox/.kube/config" | cut -d' ' -f1)"
hist_before="$(sha256sum "$sandbox/.ksail/switch-history.json" | cut -d' ' -f1)"
tree_before="$(find "$sandbox/.kube" "$sandbox/.ksail" | sort)"

# Keep the original ./... package set. The hosted profile in #8898
# put cluster, Kubescape and Talos on the same alternating shard.
if ! HOME="$sandbox" go list ./... >"$sandbox/packages" 2>"$sandbox/package-errors.log"; then
  echo "::error::Home isolation was not verified: Go package discovery failed."
  exit 1
fi
LC_ALL=C sort "$sandbox/packages" >"$sandbox/sorted-packages"
index=0
shard_packages=()
while IFS= read -r package; do
  package_shard=$((index % 2))
  case "$package" in
    github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster|github.com/devantler-tech/ksail/v7/pkg/client/helm)
      package_shard=1 ;;
  esac
  if (( package_shard == HOME_ISOLATION_SHARD )); then
    shard_packages+=("$package")
  fi
  index=$((index + 1))
done < "$sandbox/sorted-packages"
if [[ -z "${shard_packages[0]:-}" ]]; then
  echo "::error::Home isolation was not verified: no packages were assigned to the shard."
  exit 1
fi
printf 'Home isolation shard %s checks %s of %s packages\n' \
  "$HOME_ISOLATION_SHARD" "${#shard_packages[@]}" "$index"

# A failed command cannot prove isolation, and cached test verdicts
# cannot prove that this run left the canaries untouched. Retain the
# result so even a failing suite reaches every canary check below.
test_status=0
HOME="$sandbox" go test -count=1 -json "${shard_packages[@]}" >"$sandbox/test.log" 2>&1 || test_status=$?

# Capture the post-run state with errexit disabled: a test that
# deletes the canary files/dirs is itself a violation, and the empty
# captures below will differ from the "before" values and trip the
# actionable ::error:: messages rather than aborting the step.
set +e
kube_after="$(sha256sum "$sandbox/.kube/config" 2>/dev/null | cut -d' ' -f1)"
hist_after="$(sha256sum "$sandbox/.ksail/switch-history.json" 2>/dev/null | cut -d' ' -f1)"
tree_after="$(find "$sandbox/.kube" "$sandbox/.ksail" 2>/dev/null | sort)"
set -e

status=0
if [ "$test_status" -ne 0 ]; then
  echo "::error::Home isolation was not verified: go test exited $test_status."
  status=1
fi
if [ "$kube_before" != "$kube_after" ]; then
  echo "::error::A test mutated \$HOME/.kube/config. Add a homeenv.Run/Isolate TestMain to the offending package (see internal/testutil/homeenv)."
  status=1
fi
if [ "$hist_before" != "$hist_after" ]; then
  echo "::error::A test mutated \$HOME/.ksail/switch-history.json. Add a homeenv.Run/Isolate TestMain to the offending package."
  status=1
fi
if [ "$tree_before" != "$tree_after" ]; then
  echo "::error::A test created or removed files under \$HOME/.kube or \$HOME/.ksail. Add a homeenv.Run/Isolate TestMain to the offending package."
  diff <(printf '%s\n' "$tree_before") <(printf '%s\n' "$tree_after") || true
  status=1
fi
if [ "$test_status" -ne 0 ] && [ -f "$sandbox/test.log" ]; then
  # Go metadata distinguishes build failures and test functions. Keep
  # only public package identifiers and the root function name: subtest
  # arguments, FailedBuild details and raw Output remain private.
  failures="$(jq -Rnr '
    limit(20; foreach (inputs | fromjson? | objects
      | select(.Action == "fail")
      | select(.Package | strings
          | test("^github\\.com/devantler-tech/ksail/v7(/[[:alnum:]_.-]+)*$"))
      | if (has("Test") | not) then
          if ((.FailedBuild | type) == "string" and .FailedBuild != "") then
            "::error::Failed test build for package: " + .Package
          else
            "::error::Failed test package: " + .Package
          end
        elif (.Test | type) == "string" then
          (.Test | split("/")[0]) as $test
          | select($test | test("^Test[A-Z0-9_][A-Za-z0-9_]{0,127}$"))
          | "::error::Failed test function: " + .Package + "/" + $test
        else empty end) as $failure
      ({seen: {}, emit: null};
        if .seen[$failure] then .emit = null
        else .seen[$failure] = true | .emit = $failure end;
        .emit // empty))
  ' "$sandbox/test.log")"
  if [ -n "$failures" ]; then
    printf '%s\n' "$failures"
  else
    echo "::error::No failed-package summary was emitted; reproduce the guard locally."
  fi
  # A test that failed after a network error may pass on a rerun. Name
  # it, and only it: a network error in a test that passed, or in the
  # one beside it, explains nothing. Output itself stays private.
  # internal/testutil/schemacache sends downloads to 127.0.0.1:1, which
  # refuses them. A test that failed there fails on every rerun too.
  network_failures="$(jq -Rnr '
    limit(5; foreach (inputs | fromjson? | objects
      | select(.Package | strings
          | test("^github\\.com/devantler-tech/ksail/v7(/[[:alnum:]_.-]+)*$"))
      | select((.Test | type) == "string")) as $event
      ({network: {}, seen: {}, emit: null};
        .emit = null
        | ($event.Package + "/" + $event.Test) as $key
        | ($event.Test | split("/")[0]) as $test
        | ($event.Package + "/" + $test) as $name
        | if $event.Action == "output" and ($event.Output | type) == "string"
            and ($event.Output | test("failed downloading schema|giving up after [0-9]+ attempt|TLS handshake timeout|i/o timeout|connection reset by peer|no such host|server misbehaving|network is unreachable"))
          then .network[$key] = (if .network[$key] == "refused" or ($event.Output | test("127\\.0\\.0\\.1:1([^0-9]|$)"))
            then "refused" else "network" end)
          elif $event.Action == "fail" and .network[$key] and (.seen[$name] | not)
            and ($test | test("^Test[A-Z0-9_][A-Za-z0-9_]{0,127}$"))
          then .seen[$name] = true | .emit = .network[$key] + " " + $name
          else . end;
        .emit // empty))
  ' "$sandbox/test.log")"
  while read -r kind name; do
    case "$kind" in
      refused)
        printf "::error::Refused download in a failed test, a rerun will fail too. Store the missing schema, see internal/testutil/schemacache/testdata/README.md: %s\n" "$name" ;;
      network)
        printf "::error::Network error in a failed test, a rerun may pass: %s\n" "$name" ;;
    esac
  done <<< "$network_failures"
  # Say where and how a test failed, so one random failure is enough to
  # find its cause. Only test file names, line numbers and these fixed
  # words are printed. A timeout or a crash outside the test itself fails
  # the package without failing a test, so report those with the package.
  causes="$(jq -Rnr '
    def kind:
      if test("^panic: test timed out after") then "timed out"
      elif test("^panic: ") then "panic"
      elif test("connection refused") then "connection refused"
      elif test("connection reset by peer") then "connection reset"
      elif test("cannot assign requested address|address already in use") then "no free port"
      elif test("too many open files") then "too many open files"
      elif test("context deadline exceeded|Client\\.Timeout exceeded") then "deadline exceeded"
      elif test("\\bEOF\\b") then "connection closed"
      else empty end;
    def place:
      capture("^\\s+(\\S*/)?(?<place>[a-z0-9_]{1,80}_test\\.go:[0-9]{1,6})(:| \\+0x)") | .place;
    def details: ((.kinds | unique) + .places[-3:]) | join(", ");
    limit(10; foreach (inputs | fromjson? | objects
      | select(.Package | strings
          | test("^github\\.com/devantler-tech/ksail/v7(/[[:alnum:]_.-]+)*$"))) as $event
      ({tests: {}, seen: {}, emit: []};
        .emit = []
        | $event.Package as $package
        | if $event.Action == "output" and ($event.Test | type) == "string"
            and ($event.Output | type) == "string"
          then ([$event.Output | kind]) as $kinds
            | ([$event.Output | place]) as $places
            | if $kinds + $places == [] then .
              else (.tests[$package][$event.Test] // {kinds: [], places: []}) as $old
                | .tests[$package][$event.Test] = {
                    kinds: ($old.kinds + $kinds | unique),
                    places: (($old.places - $places) + $places)[-3:]}
              end
          elif ($event.Action | IN("pass", "skip", "fail")) then
            (.tests[$package] // {}) as $tests
            | (if $event.Action != "fail" then []
               elif ($event.Test | type) == "string" then
                 [$tests[$event.Test] | values | {test: $event.Test, details: details}]
               else [$tests | to_entries[] | select(.value.kinds | any(. == "panic" or . == "timed out"))
                 | {test: .key, details: (.value | details)}] end) as $found
            | (if ($event.Test | type) == "string" then del(.tests[$package][$event.Test])
               else del(.tests[$package]) end)
            | reduce ($found[] | (.test | split("/")[0]) as $test
                | select($test | test("^Test[A-Z0-9_][A-Za-z0-9_]{0,127}$"))
                | $package + "/" + $test + ": " + .details) as $line
                (.; if .seen[$line] then . else .seen[$line] = true | .emit += [$line] end)
          else . end;
        .emit[]))
  ' "$sandbox/test.log")"
  while IFS= read -r cause; do
    if [ -n "$cause" ]; then
      printf "::error::Cause of a failed test: %s\n" "$cause"
    fi
  done <<< "$causes"
  # BuildEvent output may identify a runner resource failure, but it
  # can also contain private paths and test data. Emit fixed labels
  # only; ordinary test Output must never become a build diagnosis.
  resource_errors="$(jq -Rnr '
    limit(4; foreach (inputs | fromjson? | objects
      | select(.Action == "build-output")
      | .Output | strings
      | if test("no space left on device|disk quota exceeded"; "i") then "disk-full"
        elif test("out of memory|cannot allocate memory") then "memory-exhausted"
        elif test("(compile|link): signal: killed") then "tool-killed"
        elif test("resource temporarily unavailable|failed to create new OS thread")
          then "process-limit"
        else empty end) as $category
      ({seen: {}, emit: null};
        if .seen[$category] then .emit = null
        else .seen[$category] = true | .emit = $category end;
        .emit // empty))
  ' "$sandbox/test.log")"
  while IFS= read -r category; do
    if [ -n "$category" ]; then
      printf "::error::Go build resource error: %s\n" "$category"
    fi
  done <<< "$resource_errors"
fi
exit "$status"

