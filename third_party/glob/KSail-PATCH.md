# KSail glob compatibility copy

This module is `github.com/gobwas/glob` v1.1.0. The original MIT license is kept, and every
upstream file is unchanged. The upstream `.github` folder is stored as `upstream-github`, so its
workflows are not mistaken for KSail's own.

KSail adds `ksail_compat.go`, which restores the `Glob` interface that v1.0.0 removed. Kyverno 1.19
still embeds that interface, while the Open Policy Agent needs v1 from its version 1.21 on.

A `replace` line in `go.mod` puts this copy in the build. It names v1.1.0, so a later glob version is
not affected by it. Remove the line and this folder once KSail uses a Kyverno version that works with
glob v1.
