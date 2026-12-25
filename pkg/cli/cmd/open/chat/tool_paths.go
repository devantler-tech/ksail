package chat

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// pathShortFlags are the one-letter forms of --filename, --kustomize and --output. Some commands use
// a letter for something else; likelyPaths passes over such values.
const pathShortFlags = "fko"

// pathFinder returns the paths that a text argument holds.
type pathFinder func(text string) []string

// pathFinderFor returns how to read the paths in an argument or flag with this name, or nil when the
// name does not stand for a path.
func pathFinderFor(name string) pathFinder {
	switch name {
	// The last one is the host directory that cluster creation reads archived assets from.
	case "path", "filePath", "file", "target", "directory", "bootstrap-assets":
		return wholeText
	// Flags of KSail and of the kubectl and Helm commands in it that read or write a file. Flags for
	// the kubeconfig and the like are left out: those files normally are outside the project.
	case "filename", "kustomize", "output", "template", "from-file", "from-env-file",
		"patch-file", "set-file", "values", "values-from-file", "cert", "key", "custom", "rules",
		"exceptions", "import-images", "kustomization-path", "source-directory",
		"distribution-config", "schema-location", "kyverno-api-call-responses":
		return likelyPaths
	default:
		return nil
	}
}

func wholeText(text string) []string {
	if text == "" {
		return nil
	}

	return []string{text}
}

// likelyPaths returns what can lead out of the project in a value that need not be a path, such as
// an address or an output format. The value can hold several paths separated by commas, and a path
// can follow a name, as in name=path.
func likelyPaths(text string) []string {
	var candidates []string

	for part := range strings.SplitSeq(text, ",") {
		_, value, _ := strings.Cut(part, "=")
		candidates = append(candidates, part, value)
	}

	// A file name can itself hold a comma. The whole text comes last, so that a refusal names the
	// single path where there is one.
	candidates = append(candidates, text)

	return slices.DeleteFunc(candidates, func(path string) bool { return !mayLeaveProject(path) })
}

// mayLeaveProject reports whether path is absolute, climbs up, or starts at something that exists
// and so can be a link. Any other relative path stays below the working directory.
func mayLeaveProject(path string) bool {
	if path == "" {
		return false
	}

	elements := strings.Split(filepath.ToSlash(path), "/")
	if filepath.IsAbs(path) || slices.Contains(elements, "..") {
		return true
	}

	first := slices.IndexFunc(elements, func(element string) bool {
		return element != "" && element != "."
	})
	if first < 0 {
		return false
	}

	_, err := os.Lstat(elements[first])

	return err == nil
}

// collectPaths appends every path found in value. A path is text, also inside a list, under a name
// that has a pathFinder at any depth (find), or the value of such a flag in a list of command-line
// words.
func collectPaths(paths []string, find pathFinder, value any) []string {
	switch typed := value.(type) {
	case string:
		if find != nil {
			paths = append(paths, find(typed)...)
		}
	case map[string]any:
		for key, nested := range typed {
			paths = collectPaths(paths, pathFinderFor(key), nested)
		}
	case []any:
		for index, item := range typed {
			paths = collectPaths(paths, find, item)
			paths = collectFlagPaths(paths, typed[index:])
		}
	}

	return paths
}

// collectFlagPaths appends the paths in the value of the first word when that is a flag. The word
// "--" does not end the search in collectPaths, because it can also be the value of the flag before
// it.
func collectFlagPaths(paths []string, words []any) []string {
	word, _ := words[0].(string)

	if flag, isLong := strings.CutPrefix(word, "--"); isLong {
		name, inline, hasInline := strings.Cut(flag, "=")

		return collectPaths(paths, pathFinderFor(name), flagValue(inline, hasInline, words))
	}

	letters, isShort := strings.CutPrefix(word, "-")
	if !isShort {
		return paths
	}

	// Letters can be joined, as in "-Rf value", and the value can follow at once: "-fvalue" or
	// "-f=value".
	for index, letter := range letters {
		if strings.ContainsRune(pathShortFlags, letter) {
			inline := strings.TrimPrefix(letters[index+1:], "=")
			paths = collectPaths(paths, likelyPaths, flagValue(inline, inline != "", words))
		}
	}

	return paths
}

// flagValue is the value written in the same word as the flag, or else the next word.
func flagValue(inline string, hasInline bool, words []any) any {
	switch {
	case hasInline:
		return inline
	case len(words) > 1:
		return words[1]
	default:
		return nil
	}
}
