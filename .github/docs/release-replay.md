# Replay a KSail release

A completed release can need another delivery attempt when a downstream service
was unavailable. CD can reuse its verified immutable publication instead of
rebuilding the CLI and desktop binaries and trying to upload them again.

## Supported recovery

Use a **full rerun of the original CD run**, for a tag whose CD workflow contains
the replay preflight and admission guard. The first attempt must have successfully
published all GitHub release assets, both signed container images and the signed
operator chart. MCP or documentation deployment may still need to finish. CD does
not update the Homebrew casks: the tap bumps them itself from the published release.

1. Open the original **CD** run in GitHub Actions. Confirm its tag and source are
   the release you intend to recover.
2. Select **Re-run all jobs**. With the GitHub CLI, use:

   ```bash
   gh run rerun RUN_ID --repo devantler-tech/ksail
   ```

3. Check **Validate release ref**. It must bind the original run, tag and source,
   verify the complete GitHub release attestation and asset set, and verify each
   OCI publication's signature against the original workflow and source commit.
   A conflict, missing publication or failed read stops the attempt here.
4. The CLI, desktop, VS Code package and chart jobs report reuse of the verified
   publication. Documentation is rebuilt, and MCP uses its existing
   identical-version verification.
5. **Publish Release** independently repeats the publication verification and
   compares the GitHub asset IDs/digests and OCI manifest digests with preflight.
   Documentation is redeployed only when the replayed tag is still the latest
   published release, so an older replay leaves the newer documentation intact.
6. Wait for the complete CD run, then check the intended downstream delivery.
   An immutable GitHub release by itself does not prove MCP or documentation
   delivery succeeded.

Use **all jobs**, rather than only failed jobs or an individual producer. Every
consumer checks that its admission belongs to the current attempt. A partial
rerun carrying an earlier attempt's decision stops before building or changing a
publication; rerun the complete workflow to obtain a fresh decision.

## What stays protected

Replay never deletes or unlocks an immutable release, moves its tag, replaces its
assets, rebuilds its published Go executables or overwrites its OCI publications.
Missing or conflicting immutable content needs a separate reviewed recovery.
VS Code Marketplace publication is attempted only during normal first publication, in its
own job that nothing else waits for; this replay path does not recover a missing one.
It reuses the verified VSIX release asset without rebuilding or uploading it.
Normal first publication retains the complete build, signing, asset-completeness
and publication gates. CD keeps its existing serialized release queue.

## Historical runs

GitHub reruns use the original event's commit and ref. An older tag whose workflow
lacks these guards will therefore continue using its original release behavior;
rerunning it does not load this repair from `main`. Publish a new reviewed source
version, or prepare a separate version-specific recovery. Do not change a
published tag or delete a release to make an old run pass.

References: [GitHub rerun behavior](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs),
[immutable releases](https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases)
and [release verification](https://docs.github.com/en/code-security/how-tos/secure-your-supply-chain/secure-your-dependencies/verify-release-integrity).
