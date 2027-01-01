# Cache KSail Binary

Reuse a CI executable only when its compiled inputs and build environment match.
The action computes its own key, so callers do not maintain separate source globs.

## Use

Set up Go and restore dependencies first, then call the action from the repository root:

```yaml
- name: Setup Go
  id: setup-go
  uses: actions/setup-go@v7
  with:
    go-version-file: go.mod

- name: Prepare KSail
  uses: ./.github/actions/cache-ksail-binary
  with:
    go-version: ${{ steps.setup-go.outputs.go-version }}
    output-path: /usr/local/bin/ksail
```

Set `save: "false"` for a consumer that must not save another cache entry. It still
builds on a miss. The CI job that supplies Docker system tests uses `cache-scope: main`
for pull requests and merge groups. Its downstream jobs use the producer's verified,
run-specific artifact through `restore-ksail-binary`.

## What the key covers

Before lookup, the action generates the embedded chat documentation. It asks
`go list -deps -json .` which files the target executable uses and hashes the
selected Go sources, linked object files and embedded files, including local replacement modules.
Module manifests, checksums and vendor metadata bind dependency selection. The active toolchain,
target and architecture settings, build flags, runner image,
release instrumentation (`scripts/go-instrumented.sh`, `otel.instrumentation.go`),
bundled Copilot CLI version and the action's complete build/key recipe also enter
the digest. Checkout paths do not.

Dockerfiles, chart metadata, provisioning assets, generated documentation and
staged web assets therefore invalidate the cache when they are compiled into the
executable. Ordinary test files do not, unless an embed pattern includes them.
CI builds use `-buildvcs=false` so test-only commits can reuse equivalent compiled
content. Release-build identity and run-specific artifact checks remain separate.

The action does not build the web UI: stage real assets before calling it when
that executable needs them. Otherwise the committed placeholder is the input.

Discovery, generation and compilation use `CGO_ENABLED=0`, matching the official
CLI release recipe. Local C/C++/assembly or SWIG inputs are refused: their
transitive native headers need a separately reviewed dependency-discovery recipe.

Workspace builds, local replacements outside the checkout and custom `GOFLAGS`
other than `-tags=…`, `-mod=readonly` or `-mod=vendor` need a separately reviewed
recipe. Incomplete discovery, unreadable inputs or a mismatched toolchain fail
before cache lookup. No fallback key can select a different executable.

## Build and restore

The versioned key selects the Actions cache entry or the main CI artifact, depending
on `cache-scope`. Main compiles the binary and publishes it for one day under the
exact key. A cross-run restore requires an artifact from a same-repository CI push
whose commit is on main, and checks its archive against GitHub's recorded digest
before unpacking it. On a missing or invalid artifact, the action restores the Go
build cache when available and compiles the stripped binary with the selected
Copilot CLI. It copies the prepared binary to `output-path` and makes it executable,
using `sudo` for system paths. CI seals and publishes that binary for the current
run on both paths.

The real-action regressions are in
[`internal/ciharness/binary_cache_key_test.go`](../../../internal/ciharness/binary_cache_key_test.go):

```bash
go test ./internal/ciharness -run '^TestBinaryCacheKey' -count=1
```

## Inputs

| Input                 | Required | Default           | Purpose                                                                                                       |
|-----------------------|----------|-------------------|---------------------------------------------------------------------------------------------------------------|
| `go-version`          | Yes      | —                 | Exact active version from `setup-go`; a mismatch fails.                                                       |
| `output-path`         | No       | `ksail`           | Relative or absolute destination; parent traversal is refused.                                                |
| `cache-scope`         | No       | `actions`         | Restore from the Actions cache (`actions`), verified main CI artifact (`main`), or compile directly (`none`). |
| `save`                | No       | `"true"`          | Save newly built bytes when using the `actions` scope.                                                        |
| `copilot-cli-version` | No       | See `action.yaml` | Copilot CLI version bundled on a miss and included in the key.                                                |

## Outputs

| Output                   | Meaning                                  |
|--------------------------|------------------------------------------|
| `cache-hit`              | Whether the key matched exactly.         |
| `cache-key`              | Exact key for the compiled inputs.       |
| `binary-path`            | Absolute prepared-executable path.       |
| `output-path-normalized` | Destination with a leading `./` removed. |

The key follows Go's documented [build-input fields](https://pkg.go.dev/cmd/go#hdr-List_packages_or_modules)
and [embed matching](https://pkg.go.dev/embed). Cache reuse preserves GitHub's
[branch access restrictions](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching#restrictions-for-accessing-a-cache).
