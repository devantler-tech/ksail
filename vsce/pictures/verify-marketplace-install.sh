#!/usr/bin/env bash
set -euo pipefail

extension_id=devantler-tech.ksail-vscode

printf 'Microsoft VS Code version\n'
code --version

trial_dir=$(mktemp -d "${RUNNER_TEMP:?RUNNER_TEMP must name the runner temporary directory}/ksail-marketplace.XXXXXXXX")
trap 'rm -r -- "$trial_dir"' EXIT
mkdir "$trial_dir/user-data" "$trial_dir/extensions"
profile_args=(--user-data-dir "$trial_dir/user-data" --extensions-dir "$trial_dir/extensions")

printf 'Installing %s from the Visual Studio Marketplace with empty user-data and extension directories\n' "$extension_id"
code --install-extension "$extension_id" "${profile_args[@]}"

printf 'Reading installed extensions and versions\n'
code --list-extensions --show-versions "${profile_args[@]}" | tee "$trial_dir/installed.txt"

installed=$(awk -F@ -v id="$extension_id" '$1 == id { print }' "$trial_dir/installed.txt")
version=${installed#"$extension_id"@}
number='(0|[1-9][0-9]*)'
marketplace_version="^${number}\\.${number}\\.${number}$"
if [[ ! $version =~ $marketplace_version ]]; then
	printf 'Expected exactly one installed %s with a valid major.minor.patch version\n' "$extension_id" >&2
	exit 1
fi

printf 'Verified Marketplace installation %s@%s\n' "$extension_id" "$version"
