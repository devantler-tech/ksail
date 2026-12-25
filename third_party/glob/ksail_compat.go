package glob

// Glob is the interface that glob v0.2.3 returned from Compile and MustCompile.
// Version 1.0.0 replaced it with [Pattern]. Kyverno still embeds it, while the
// Open Policy Agent needs [Pattern], and one build has room for only one version.
// See KSail-PATCH.md for when to remove this file.
type Glob interface {
	Match(input string) bool
}

var _ Glob = (*Pattern)(nil)
