#!/usr/bin/env bash

set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd -- "${script_dir}/../.." && pwd)"
resolver="${script_dir}/resolve-release-publish-state.sh"
cd_workflow="${repo_root}/.github/workflows/cd.yaml"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT
fake_bin="${tmp_dir}/fake-bin"
assets_dir="${tmp_dir}/dist-assets"
crd_dir="${tmp_dir}/crds"
crd_glob="${crd_dir}/*.yaml"
pass_count=0

mkdir -p "${fake_bin}" "${assets_dir}" "${crd_dir}"
printf 'vsix\n' >"${assets_dir}/ksail-7.175.1.vsix"
printf 'zip\n' >"${assets_dir}/KSail_7.175.1_darwin_arm64.zip"
printf 'kind: CustomResourceDefinition\n' >"${crd_dir}/ksail.io_clusters.yaml"

# The fake serves the release listing for FAKE_GH_SCENARIO (one JSON array per page, as
# `gh api --paginate` prints) and the release's checksums file for FAKE_GH_CHECKSUMS. The checksums
# file is read by asset id, which also works for a draft (tag-based downloads cannot see drafts).
cat >"${fake_bin}/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
listing='api --paginate repos/devantler-tech/ksail/releases?per_page=100'
download='api repos/devantler-tech/ksail/releases/assets/102 -H Accept: application/octet-stream'
if [[ "$*" == "${download}" ]]; then
	case "${FAKE_GH_CHECKSUMS}" in
	complete)
		printf '%s  ksail_7.175.1_darwin_arm64.tar.gz\n' "$(printf 'a%.0s' {1..64})"
		printf '%s  ksail_7.175.1_linux_amd64.tar.gz\n' "$(printf 'b%.0s' {1..64})"
		printf '%s  ksail_7.175.1_windows_amd64.zip\n' "$(printf 'c%.0s' {1..64})"
		;;
	uppercase)
		printf '%s  ksail_7.175.1_darwin_arm64.tar.gz\n' "$(printf 'A%.0s' {1..64})"
		printf '%s  ksail_7.175.1_linux_amd64.tar.gz\n' "$(printf 'B%.0s' {1..64})"
		printf '%s  ksail_7.175.1_windows_amd64.zip\n' "$(printf 'C%.0s' {1..64})"
		;;
	empty) ;;
	malformed) printf 'not a checksum line\n' ;;
	fail)
		printf 'HTTP 404\n' >&2
		exit 1
		;;
	*)
		printf 'unknown checksums scenario\n' >&2
		exit 3
		;;
	esac
	exit 0
fi
[[ "$*" == "${listing}" ]] || {
	printf 'unexpected gh call: %s\n' "$*" >&2
	exit 3
}
hex() { printf "$1%.0s" {1..64}; }
# goreleaser is what GoReleaser uploads to the draft itself: its checksums file, the installer, the Scoop
# file and the Cluster CRD it attaches as extra files, and the archives, each with the SHA-256 digest GitHub records
# for an uploaded asset.
goreleaser="[
  {\"id\":101,\"name\":\"install.sh\",\"size\":10,\"digest\":\"sha256:$(hex f)\"},
  {\"id\":109,\"name\":\"ksail.json\",\"size\":10,\"digest\":\"sha256:$(hex f)\"},
  {\"id\":102,\"name\":\"ksail_7.175.1_checksums.txt\",\"size\":10,\"digest\":\"sha256:$(hex d)\"},
  {\"id\":105,\"name\":\"ksail.io_clusters.yaml\",\"size\":10,\"digest\":\"sha256:$(hex e)\"},
  {\"id\":106,\"name\":\"ksail_7.175.1_darwin_arm64.tar.gz\",\"size\":10,\"digest\":\"sha256:$(hex a)\"},
  {\"id\":107,\"name\":\"ksail_7.175.1_linux_amd64.tar.gz\",\"size\":10,\"digest\":\"sha256:$(hex b)\"},
  {\"id\":108,\"name\":\"ksail_7.175.1_windows_amd64.zip\",\"size\":10,\"digest\":\"sha256:$(hex c)\"}
]"
# complete adds what the publish job attaches before publishing.
complete="$(jq -c --arg digest "sha256:$(hex f)" '. + [
  {"id":103,"name":"ksail-7.175.1.vsix","size":10,"digest":$digest},
  {"id":104,"name":"KSail_7.175.1_darwin_arm64.zip","size":10,"digest":$digest}
]' <<<"${goreleaser}")"
# without prints the given asset list minus the named asset.
without() { jq -c --arg name "$2" 'map(select(.name != $name))' <<<"$1"; }
# emptied prints the complete asset list with the named asset's size set to zero.
emptied() { jq -c --arg name "$1" 'map(if .name == $name then .size = 0 else . end)' <<<"${complete}"; }
# redigested prints the given asset list with the named asset's digest replaced (null removes it).
redigested() { jq -c --arg name "$2" --argjson digest "$3" 'map(if .name == $name then .digest = $digest else . end)' <<<"$1"; }
# published and drafted print one listing page holding the release with the given assets.
published() { printf '[{"id":2,"tag_name":"v7.175.1","draft":false,"assets":%s}]\n' "$1"; }
drafted() { printf '[{"id":%s,"tag_name":"v7.175.1","draft":true,"assets":%s}]\n' "${2:-2}" "$1"; }
other='{"id":1,"tag_name":"v7.175.0","draft":false,"assets":[]}'
linux=ksail_7.175.1_linux_amd64.tar.gz
case "${FAKE_GH_SCENARIO}" in
draft) printf '[%s]\n' "${other}" && drafted "${goreleaser}" ;;
published) published "${complete}" ;;
second-page) printf '[%s]\n' "${other}" && published "${complete}" ;;
draft-second-page) printf '[%s]\n' "${other}" && drafted "${goreleaser}" 42 ;;
incomplete-second-page) printf '[%s]\n' "${other}" && published "$(without "${complete}" "${linux}")" ;;
missing) printf '[%s]\n' "${other}" ;;
duplicate)
	printf '[{"id":2,"tag_name":"v7.175.1","draft":false,"assets":%s},{"id":3,"tag_name":"v7.175.1","draft":true,"assets":[]}]\n' "${complete}"
	;;
draft-without-id) drafted "${goreleaser}" | jq 'map(del(.id))' ;;
draft-with-string-id) drafted "${goreleaser}" '"2"' ;;
draft-without-checksums) drafted "$(without "${goreleaser}" ksail_7.175.1_checksums.txt)" ;;
draft-without-crd) drafted "$(without "${goreleaser}" ksail.io_clusters.yaml)" ;;
draft-without-installer) drafted "$(without "${goreleaser}" install.sh)" ;;
draft-without-scoop-file) drafted "$(without "${goreleaser}" ksail.json)" ;;
draft-without-archive) drafted "$(without "${goreleaser}" "${linux}")" ;;
draft-digest-mismatch) drafted "$(redigested "${goreleaser}" "${linux}" "\"sha256:$(hex 0)\"")" ;;
published-without-checksums) published "$(without "${complete}" ksail_7.175.1_checksums.txt)" ;;
published-without-artifact) published "$(without "${complete}" KSail_7.175.1_darwin_arm64.zip)" ;;
published-empty-checksums) published "$(emptied ksail_7.175.1_checksums.txt)" ;;
published-without-crd) published "$(without "${complete}" ksail.io_clusters.yaml)" ;;
published-without-archive) published "$(without "${complete}" "${linux}")" ;;
published-digest-mismatch) published "$(redigested "${complete}" "${linux}" "\"sha256:$(hex 0)\"")" ;;
published-archive-without-digest) published "$(redigested "${complete}" "${linux}" null)" ;;
list-failure)
	printf 'HTTP 502\n' >&2
	exit 1
	;;
*)
	printf 'unknown scenario\n' >&2
	exit 3
	;;
esac
EOF
chmod +x "${fake_bin}/gh"

# run_case runs the resolver against one fake release listing and checks its exit status, output and
# GITHUB_OUTPUT. Arguments: name scenario expected_status expected_output [checksums] [extra_glob].
# Set expected_release_id when the listing carries a valid ID other than 2.
# Set resolver_under_test to run a modified copy of the resolver instead of the real one.
run_case() {
	local name="$1" scenario="$2" expected_status="$3" expected_output="$4"
	local checksums="${5:-complete}" glob="${6:-${crd_glob}}"
	local output status github_output="${tmp_dir}/${name}.output"

	: >"${github_output}"
	set +e
	output="$(PATH="${fake_bin}:${PATH}" FAKE_GH_SCENARIO="${scenario}" FAKE_GH_CHECKSUMS="${checksums}" \
		GITHUB_OUTPUT="${github_output}" GH_REPO=devantler-tech/ksail \
		"${resolver_under_test:-${resolver}}" --tag v7.175.1 --assets-dir "${assets_dir}" --extra-assets-glob "${glob}" 2>&1)"
	status=$?
	set -e

	if [[ "${status}" -ne "${expected_status}" ]]; then
		printf 'FAIL: %s: expected status %s, got %s\n%s\n' "${name}" "${expected_status}" "${status}" "${output}" >&2
		exit 1
	fi
	if [[ "${output}" != *"${expected_output}"* ]]; then
		printf 'FAIL: %s: expected output containing %q, got:\n%s\n' "${name}" "${expected_output}" "${output}" >&2
		exit 1
	fi
	if [[ "${expected_status}" -eq 0 ]]; then
		local expected_outputs="${expected_output}"$'\n'"release_id=${expected_release_id:-2}"
		if [[ "${output}" != "${expected_outputs}" || "$(<"${github_output}")" != "${expected_outputs}" ]]; then
			printf 'FAIL: %s: expected %q in stdout and GITHUB_OUTPUT, got %q and %q\n' \
				"${name}" "${expected_outputs}" "${output}" "$(<"${github_output}")" >&2
			exit 1
		fi
	elif [[ -s "${github_output}" ]]; then
		printf 'FAIL: %s: a blocked resolution must not write release outputs\n' "${name}" >&2
		exit 1
	fi

	pass_count=$((pass_count + 1))
	printf 'PASS: %s\n' "${name}"
}

run_case draft-release draft 0 'state=draft'
# The publish job attaches only its downloaded artifacts, so a draft must already carry everything
# GoReleaser uploaded, with digests matching the checksums file, before it can be published.
run_case draft-checksums-unreadable draft 1 'could not read ksail_7.175.1_checksums.txt' fail
run_case draft-without-checksums-asset draft-without-checksums 1 'missing or empty assets: ksail_7.175.1_checksums.txt'
run_case draft-without-crd draft-without-crd 1 'missing or empty assets: ksail.io_clusters.yaml'
# install.sh is a GoReleaser extra file: a draft without it must block before anything is uploaded.
run_case draft-without-installer draft-without-installer 1 'missing or empty assets: install.sh'
run_case draft-without-scoop-file draft-without-scoop-file 1 'missing or empty assets: ksail.json'
run_case draft-without-goreleaser-archive draft-without-archive 1 'missing or empty assets: ksail_7.175.1_linux_amd64.tar.gz'
run_case draft-archive-digest-mismatch draft-digest-mismatch 1 'ksail_7.175.1_linux_amd64.tar.gz does not match its checksum'
run_case published-release published 0 'state=published'
run_case published-release-with-uppercase-checksums published 0 'state=published' uppercase
run_case published-archive-digest-mismatch published-digest-mismatch 1 'ksail_7.175.1_linux_amd64.tar.gz does not match its checksum'
run_case published-archive-without-digest published-archive-without-digest 1 'ksail_7.175.1_linux_amd64.tar.gz does not match its checksum'
run_case published-release-on-a-later-page second-page 0 'state=published'
run_case missing-release missing 1 'no release exists for tag v7.175.1'
run_case duplicate-releases duplicate 1 'found 2 releases for tag v7.175.1'
run_case draft-release-without-id draft-without-id 1 'release identity is invalid'
run_case draft-release-with-string-id draft-with-string-id 1 'release identity is invalid'
run_case published-without-checksums-asset published-without-checksums 1 'missing or empty assets: ksail_7.175.1_checksums.txt'
run_case published-without-downloaded-artifact published-without-artifact 1 'missing or empty assets: KSail_7.175.1_darwin_arm64.zip'
run_case published-with-empty-asset published-empty-checksums 1 'missing or empty assets: ksail_7.175.1_checksums.txt'
run_case published-without-crd published-without-crd 1 'missing or empty assets: ksail.io_clusters.yaml'
run_case published-without-goreleaser-archive published-without-archive 1 'missing or empty assets: ksail_7.175.1_linux_amd64.tar.gz'
run_case published-checksums-unreadable published 1 'could not read ksail_7.175.1_checksums.txt' fail
run_case published-checksums-empty published 1 'lists no assets' empty
run_case published-checksums-malformed published 1 'has a malformed line' malformed
run_case extra-assets-glob-matches-nothing published 1 'extra assets glob matched no files' complete "${tmp_dir}/absent/*.yaml"
run_case release-listing-failure list-failure 1 'could not list releases'
expected_release_id=42 run_case draft-release-on-a-later-page draft-second-page 0 'state=draft'
run_case incomplete-published-release-on-a-later-page incomplete-second-page 1 'missing or empty assets: ksail_7.175.1_linux_amd64.tar.gz'

# The published-state guard is what turns a rerun into a no-op. With it removed, the same complete
# published release resolves as a draft, so the workflow would re-attach assets and republish the
# immutable release: the failure #6263 describes.
mutant="${tmp_dir}/resolve-release-publish-state.mutant.sh"
if ! awk 'index($0, ".[0].draft") && index($0, "== \"true\"") { print "if true; then"; mutated++; next }
	{ print }
	END { exit mutated == 1 ? 0 : 1 }' "${resolver}" >"${mutant}"; then
	printf 'FAIL: the published-state guard was not found exactly once in the resolver\n' >&2
	exit 1
fi
chmod +x "${mutant}"
resolver_under_test="${mutant}" run_case published-guard-removed-republishes published 0 'state=draft'

# The workflow must resolve the state BEFORE touching the release and gate both mutations on a draft:
# the upload is what failed on a rerun against the already-published v7.175.1.
publish_block="${tmp_dir}/publish-release.yaml"
awk '/^  publish-release:/ { inside = 1; print; next } inside && /^  [a-z]/ { exit } inside { print }' \
	"${cd_workflow}" >"${publish_block}"
[[ -s "${publish_block}" ]] || {
	printf 'FAIL: publish-release job not found in cd.yaml\n' >&2
	exit 1
}
# line_of prints the first line number of the given text in the publish-release job, or nothing when
# the text is absent, so the ordering checks below report a missing step instead of passing.
line_of() {
	grep -nF -- "$1" "${publish_block}" | head -n 1 | cut -d: -f1 || true
}
checkout_line="$(line_of 'uses: actions/checkout@')"
download_line="$(line_of 'name: 📥 Download release asset artifacts')"
resolve_line="$(line_of 'resolve-release-publish-state.sh --tag')"
attach_line="$(line_of 'name: 📤 Attach assets to draft release')"
publish_line="$(line_of 'name: 📢 Publish draft release')"
# A checkout into a fresh workspace clears it, so it must run before the assets are downloaded.
if [[ -z "${checkout_line}" || -z "${download_line}" || -z "${resolve_line}" ]] ||
	((checkout_line >= download_line || download_line >= resolve_line)); then
	printf 'FAIL: publish-release must check out before downloading the release assets it resolves\n' >&2
	exit 1
fi
if [[ -z "${attach_line}" || -z "${publish_line}" ]] ||
	((resolve_line >= attach_line || attach_line >= publish_line)); then
	printf 'FAIL: publish-release must resolve the release state before attaching and publishing\n' >&2
	exit 1
fi
gated="$(grep -cF -- "if: (steps.release_state.outputs.state == 'draft') && needs.goreleaser.outputs.release-mode == 'build'" "${publish_block}" || true)"
if [[ "${gated}" -ne 2 ]]; then
	printf 'FAIL: attach and publish must require a draft release and normal build admission (found %s gates)\n' "${gated}" >&2
	exit 1
fi
# GoReleaser attaches the Cluster CRD itself, so the resolver must be told to require it.
if ! grep -qF -- "--extra-assets-glob 'charts/ksail-operator/crds/*.yaml'" "${publish_block}"; then
	printf 'FAIL: publish-release must require the attached Cluster CRD when accepting a published release\n' >&2
	exit 1
fi
pass_count=$((pass_count + 1))
printf 'PASS: workflow-gates-release-mutations\n'

# The resolver reads every page, so both workflow release lookups must too: otherwise a draft beyond the
# first 100 releases reaches publication and is not found, and cleanup misses a published release.
single_page="$(grep -cF -- 'await github.rest.repos.listReleases(' "${cd_workflow}" || true)"
paginated="$(grep -cF -- 'await github.paginate(github.rest.repos.listReleases,' "${cd_workflow}" || true)"
if [[ "${single_page}" -ne 0 || "${paginated}" -lt 2 ]]; then
	printf 'FAIL: cd.yaml release lookups must read every page (single-page=%s paginated=%s)\n' "${single_page}" "${paginated}" >&2
	exit 1
fi
pass_count=$((pass_count + 1))
printf 'PASS: workflow-release-lookups-paginate\n'

# Execute the actual publication script at its GitHub API boundary. Omitting make_latest lets
# GitHub's default promote an older release that finishes after a newer one (#7898).
node - "${publish_block}" "${cd_workflow}" <<'NODE'
const assert = require('node:assert/strict');
const fs = require('node:fs');
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
function productionScript(path, job) {
  const workflow = fs.readFileSync(path, 'utf8');
  const block = job ? workflow.split(new RegExp(`^  ${job}:\\n`, 'm'))[1] : workflow;
  assert.ok(block, 'inspect the actual workflow job');
  const scripts = [...block.matchAll(/^          script: \|\n((?: {12}.*\n|\n)+)/gm)];
  assert.equal(scripts.length, 1, 'extract exactly one production script');
  return new AsyncFunction('github', 'core', 'context', 'process',
    scripts[0][1].replace(/^ {12}/gm, ''));
}
const publish = productionScript(process.argv[2]);

async function runPublication(tag, draft, verifiedId, {others = [], releaseId = 42} = {}) {
  const version = tag.replace(/^v/, '');
  const release = {
    id: releaseId, tag_name: tag, draft,
    assets: [
      {name: 'install.sh', size: 10},
      {name: `ksail_${version}_checksums.txt`, size: 10},
    ],
  };
  const updates = [];
  let listCalls = 0, failure = '';
  const github = {
    paginate: async () => {
      listCalls++;
      return [...others, release];
    },
    rest: {repos: {
      listReleases() {},
      updateRelease: async request => updates.push(request),
    }},
  };
  const env = {RELEASE_TAG: tag};
  if (verifiedId !== undefined) env.VERIFIED_RELEASE_ID = verifiedId;
  await publish(github, {setFailed: message => { failure = message; }},
    {repo: {owner: 'devantler-tech', repo: 'ksail'}}, {env});
  return {updates, listCalls, failure};
}

async function verifyPublication() {
  for (const [tag, others] of [
    ['v7.204.1', [{id: 43, tag_name: 'v7.204.4', draft: false}]],
    ['v7.204.5', [{id: 43, tag_name: 'v7.204.4', draft: false}]],
    ['v7.205.0-rc.1', [{id: 43, tag_name: 'v7.204.4', draft: false}]],
  ]) {
    const {updates, failure} = await runPublication(tag, true, '42', {others});
    assert.equal(failure, '', `${tag}: the verified draft can be published`);
    assert.equal(updates.length, 1, `${tag}: publish exactly the selected draft`);
    assert.deepEqual(updates[0], {
      owner: 'devantler-tech', repo: 'ksail', release_id: 42,
      draft: false, make_latest: 'legacy',
    }, `${tag}: delegate latest selection to GitHub's version-aware policy`);
  }
  const alreadyPublished = await runPublication('v7.204.1', false, '42');
  assert.equal(alreadyPublished.failure, '', 'the verified published release succeeds');
  assert.deepEqual(alreadyPublished.updates, [], 'an already-published immutable release remains a no-op');
  console.log('PASS: workflow-publication-preserves-version-aware-latest-selection');

  for (const draft of [true, false]) {
    const replacement = await runPublication('v7.204.1', draft, '42', {releaseId: 44});
    assert.deepEqual(replacement.updates, [], 'publication must leave a replacement release untouched');
    assert.match(replacement.failure, /changed after verification/);
  }
  for (const verifiedId of [undefined, '', 'invalid', '0', '-42', '9007199254740992']) {
    const rejected = await runPublication('v7.204.1', true, verifiedId);
    assert.equal(rejected.listCalls, 0, `invalid verified ID ${JSON.stringify(verifiedId)} must fail before listing`);
    assert.deepEqual(rejected.updates, []);
    assert.match(rejected.failure, /valid verified release ID/);
  }
  console.log('PASS: workflow-publication-requires-verified-release-id');
}

// Exercise cleanup with both tag policies at the same production API boundary.
const cleanup = productionScript(process.argv[3], 'cleanup-failed-release');
const tag = 'v7.202.52';
const source = 'a'.repeat(40);
const draft = {id: 42, tag_name: tag, draft: true, target_commitish: source, assets: []};
const other = {id: 99, tag_name: 'v7.202.53', draft: true, target_commitish: source, assets: []};
const published = {...draft, id: 43, draft: false};
const apiError = status => Object.assign(new Error(`API ${status}`), {status});

async function runCleanup(options = {}) {
  const deleted = [];
  let tagDeletes = 0, tagReads = 0, tagPresent = true, summary = '', failure;
  const github = {
    paginate: async (method, request) => {
      assert.equal(method, github.rest.repos.listReleases);
      assert.deepEqual(request, {owner: 'devantler-tech', repo: 'ksail', per_page: 100});
      if (options.listError) throw apiError(503);
      return options.releases ?? [other, draft];
    },
    rest: {
      repos: {
        listReleases() {},
        getRelease: async request => {
          assert.deepEqual(request, {owner: 'devantler-tech', repo: 'ksail', release_id: 42});
          if (deleted.length && !options.retainedDraft) throw apiError(404);
          return {data: options.publishedBeforeDelete ? {...draft, draft: false} : draft};
        },
        deleteRelease: async request => {
          assert.deepEqual(request, {owner: 'devantler-tech', repo: 'ksail', release_id: 42});
          if (options.deleteError) throw apiError(403);
          deleted.push(request.release_id);
        },
      },
      git: {
        getRef: async request => {
          assert.deepEqual(request, {owner: 'devantler-tech', repo: 'ksail', ref: `tags/${tag}`});
          tagReads++;
          if (!tagPresent || options.missingTag) throw apiError(404);
          if (options.refError || (tagReads > 1 && options.afterRefError)) throw apiError(503);
          return {data: {ref: `refs/tags/${tag}`, object: {
            type: options.annotated ? 'tag' : 'commit',
            sha: options.wrongSource || (tagReads > 1 && options.changedSource) ? 'c'.repeat(40) :
              options.annotated ? 'b'.repeat(40) : source,
          }}};
        },
        getTag: async request => {
          assert.deepEqual(request, {owner: 'devantler-tech', repo: 'ksail', tag_sha: 'b'.repeat(40)});
          return {data: {object: {type: 'commit', sha: source}}};
        },
        deleteRef: async () => {
          tagDeletes++;
          if (!options.removable) throw apiError(422);
          tagPresent = false;
        },
      },
    },
  };
  const core = {warning() {}, setFailed(message) { failure = new Error(message); }, summary: {
    addHeading(value) { summary += value + '\n'; return this; },
    addRaw(value) { summary += value; return this; },
    async write() { if (options.summaryError) throw new Error('summary write failed'); },
  }};
  try {
    await cleanup(github, core, {repo: {owner: 'devantler-tech', repo: 'ksail'}},
      {env: {RELEASE_TAG: tag, GITHUB_SHA: source, VERIFIED_RELEASE_ID: options.verifiedId ?? ''}});
  } catch (caught) { failure = caught; }
  return {deleted, tagDeletes, tagReads, tagPresent, summary, failed: !!failure, message: failure?.message};
}

async function verifyCleanup() {
  for (const options of [{}, {removable: true}, {annotated: true}, {releases: [other]}]) {
    const result = await runCleanup(options);
    assert.equal(result.failed, false, 'allowed draft cleanup must succeed with its tag retained');
    assert.equal(result.tagDeletes, 0, 'never attempt tag deletion, even when deletion is permitted');
    assert.equal(result.tagPresent, true, 'the original version identity must remain');
    assert.deepEqual(result.deleted, options.releases ? [] : [42], 'delete only this tag\'s orphaned draft');
    assert.ok(result.tagReads >= 2, 'verify retained tag/source before and after cleanup');
    assert.match(result.summary, /v7\.202\.52/);
    assert.match(result.summary, /retained/i);
    assert.match(result.summary, /recovery requires a newer published version/i);
    assert.match(result.summary, /this job does not verify a successor/i);
    console.log(`PASS: cleanup-retains-${options.removable ? 'removable' : options.annotated ? 'annotated' : options.releases ? 'draftless' : 'protected'}-tag`);
  }
  for (const releases of [[published], [draft, published]]) {
    const result = await runCleanup({releases});
    assert.equal(result.failed, false, 'published release guard is a safe no-op');
    assert.deepEqual(result.deleted, []);
    assert.equal(result.tagDeletes, 0);
  }
  for (const options of [
    {listError: true}, {deleteError: true}, {refError: true}, {afterRefError: true},
    {wrongSource: true}, {changedSource: true}, {missingTag: true}, {summaryError: true},
    {retainedDraft: true}, {publishedBeforeDelete: true},
    {releases: [draft, {...draft, id: 44}]}, {releases: [{...draft, draft: null}]},
  ]) {
    const result = await runCleanup(options);
    assert.equal(result.failed, true, `unknown or failed cleanup must fail: ${JSON.stringify(options)}`);
    assert.equal(result.tagDeletes, 0, 'failure cannot authorize a tag deletion');
    if (!options.summaryError) {
      assert.equal(result.summary, '', `failed cleanup must not report a retained tag: ${JSON.stringify(options)}`);
    }
    if (options.wrongSource || options.refError || options.missingTag || options.publishedBeforeDelete || options.releases) {
      assert.deepEqual(result.deleted, [], 'unbound or ambiguous releases must be untouched');
    }
  }
  console.log('PASS: cleanup-published-ambiguous-and-API-failure-controls');

  const sameRelease = await runCleanup({verifiedId: '42'});
  assert.equal(sameRelease.failed, false, 'cleanup can remove the verified draft');
  assert.deepEqual(sameRelease.deleted, [42]);
  const replacement = await runCleanup({verifiedId: '44'});
  assert.deepEqual(replacement.deleted, [], 'cleanup must leave a replacement draft untouched');
  assert.equal(replacement.tagDeletes, 0);
  assert.equal(replacement.failed, true);
  assert.match(replacement.message, /differs from the verified release/);
  console.log('PASS: workflow-cleanup-honors-verified-release-id');
}
(async () => {
  await verifyPublication();
  await verifyCleanup();
})().catch(error => { console.error(error); process.exitCode = 1; });
NODE
pass_count=$((pass_count + 4))

if ! grep -Fxq -- "      release_id: \${{ steps.release_state.outputs.release_id }}" "${publish_block}" ||
	! grep -Fxq -- "          VERIFIED_RELEASE_ID: \${{ steps.release_state.outputs.release_id }}" "${publish_block}" ||
	! grep -Fxq -- "          VERIFIED_RELEASE_ID: \${{ needs.publish-release.outputs.release_id }}" "${cd_workflow}"; then
	printf 'FAIL: cd.yaml must pass the resolved release ID to publication and cleanup\n' >&2
	exit 1
fi
pass_count=$((pass_count + 1))
printf 'PASS: workflow-passes-verified-release-id\n'

# CI must execute this suite, not only lint it: path filter, shellcheck, and the run line.
ci_workflow="${repo_root}/.github/workflows/ci.yaml"
executed="$(grep -cxE '[[:space:]]*\.github/scripts/resolve-release-publish-state\.test\.sh' "${ci_workflow}" || true)"
if [[ "${executed}" -lt 1 ]]; then
	printf 'FAIL: ci.yaml must execute .github/scripts/resolve-release-publish-state.test.sh\n' >&2
	exit 1
fi
pass_count=$((pass_count + 1))
printf 'PASS: ci-executes-release-publish-state-suite\n'

printf 'All %d release publish-state cases passed.\n' "${pass_count}"
