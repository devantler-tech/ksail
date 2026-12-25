package chat

import (
	"encoding/csv"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
)

const (
	// argsKey holds the words of a command line: plain arguments and flags.
	argsKey = "args"
	// workloadCommandKey holds the command that a workload tool runs.
	workloadCommandKey = "workload_command"
	// pathShortFlags are the one-letter forms of --filename, --kustomize, --output and --input. Some
	// commands use a letter for something else; likelyPaths passes over such values.
	pathShortFlags = "fkoi"
)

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
		"distribution-config", "schema-location", "kyverno-api-call-responses", "oidc-ca-file":
		return likelyPaths
	default:
		return nil
	}
}

func wholeText(text string) []string {
	if text == "" {
		return nil
	}

	return localPaths(text)
}

// localPaths returns every path that a command can open for text. "~" can stand for the home
// directory, and "file:" can start the address of a local file. Both can also be part of an ordinary
// name, so the text as written always counts as well.
func localPaths(text string) []string {
	const scheme = "file:"

	var paths []string

	for start := range len(text) {
		end := start + len(scheme)
		if end <= len(text) && strings.EqualFold(text[start:end], scheme) {
			paths = append(paths, addressPath(text[end:]))
		}
	}

	paths = append(paths, text)

	for _, path := range paths {
		if path == "~" || strings.HasPrefix(path, "~/") {
			paths = append([]string{homePath(path)}, paths...)
		}
	}

	return paths
}

// addressPath returns the path in the address of a local file, given without its "file:".
func addressPath(address string) string {
	decoded, err := url.PathUnescape(address)
	if err == nil {
		address = decoded
	}

	// The address of an absolute path starts with three slashes.
	if strings.HasPrefix(address, "/") {
		return "/" + strings.TrimLeft(address, "/")
	}

	return address
}

// homePath replaces the "~" that path starts with.
func homePath(path string) string {
	expanded, err := fsutil.ExpandHomePath("~/" + strings.TrimLeft(path[1:], "/"))
	if err != nil {
		// Without a known home directory, name a path that is outside every project.
		return string(filepath.Separator)
	}

	return expanded
}

// likelyPaths returns what can lead out of the project in a value that need not be a path, such as
// an address or an output format. The value can hold several paths separated by commas, and a path
// can follow a name, as in name=path.
func likelyPaths(text string) []string {
	// Flags for lists read their value as CSV, where a part can stand in quotes.
	parts, err := csv.NewReader(strings.NewReader(text)).Read()
	if err != nil {
		parts = nil
	}

	// A file name can itself hold a comma. The whole text comes last, so that a refusal names the
	// single path where there is one.
	parts = append(parts, strings.Split(text, ",")...)
	parts = append(parts, text)

	candidates := make([]string, 0, len(parts)+len(parts))

	for _, part := range parts {
		_, value, _ := strings.Cut(part, "=")
		candidates = append(candidates, localPaths(part)...)
		candidates = append(candidates, localPaths(value)...)
	}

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

// toolPaths returns every path in the arguments of a tool call.
func toolPaths(toolName string, args map[string]any) []string {
	words, isList := args[argsKey].([]any)

	// Only these tools run the command that workloadCommandKey names. Other tools ignore the key, so
	// it must not change what is read for them.
	if isList && (toolName == "workload_read" || toolName == "workload_write") {
		args = maps.Clone(args)
		args[argsKey] = withoutContainerCommand(args[workloadCommandKey], words)
	}

	return collectPaths(nil, nil, args)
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
			if words, isList := nested.([]any); isList && key == argsKey {
				paths = append(paths, plainPaths(words)...)
			}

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

// withoutContainerCommand leaves out the words after "--" for a command that runs them in a container,
// because their paths are in that container.
func withoutContainerCommand(command any, words []any) []any {
	switch command {
	case "exec", "debug", "create_job", "create_cronjob", "create_deployment",
		"gen_job", "gen_cronjob", "gen_deployment":
	default:
		return words
	}

	for index, word := range words {
		if word != "--" {
			continue
		}

		if index > 0 {
			switch words[index-1] {
			// These take no value here.
			case "-i", "-t", "-it", "-ti", "-q", "--stdin", "--tty", "--quiet":
				return words[:index]
			}
		}

		if !mayTakeNextWord(words[:index]) {
			return words[:index]
		}
	}

	return words
}

// mayTakeNextWord reports whether the last of these words can be a flag that takes the word after it
// as its value.
func mayTakeNextWord(words []any) bool {
	if len(words) == 0 {
		return false
	}

	word, _ := words[len(words)-1].(string)

	return strings.HasPrefix(word, "-") && !strings.Contains(word, "=")
}

// plainPaths returns the paths in the words that are not flags. A plain word after a flag can be its
// value or an argument of the command, so it is read in both cases.
func plainPaths(words []any) []string {
	var paths []string

	for index, item := range words {
		word, _ := item.(string)
		if strings.HasPrefix(word, "-") || followsOutsideFlag(words[:index]) {
			continue
		}

		paths = append(paths, likelyPaths(word)...)
	}

	return paths
}

// followsOutsideFlag reports whether the last of these words is a flag whose value may lie outside the
// project or is no local path. That word must not itself be the value of the flag before it.
func followsOutsideFlag(words []any) bool {
	if len(words) == 0 {
		return false
	}

	// After "--" every word is an argument.
	if slices.Contains(words, any("--")) {
		return false
	}

	switch words[len(words)-1] {
	case "--kubeconfig", "--talosconfig", "--raw":
		return !mayTakeNextWord(words[:len(words)-1])
	default:
		return false
	}
}

// collectFlagPaths appends the paths in the value of the first word when that is a flag. The word
// "--" does not end the search in collectPaths, because it can also be the value of the flag before
// it.
func collectFlagPaths(paths []string, words []any) []string {
	word, _ := words[0].(string)

	if flag, isLong := strings.CutPrefix(word, "--"); isLong {
		name, inline, hasInline := strings.Cut(flag, "=")
		find := pathFinderFor(name)

		// Only a flag has this meaning: other tools use the name for any text.
		if name == "input" {
			find = likelyPaths
		}

		return collectPaths(paths, find, flagValue(inline, hasInline, words))
	}

	letters, isShort := strings.CutPrefix(word, "-")
	if !isShort {
		return paths
	}

	// Letters can be joined, as in "-Rf value", and the value can follow at once: "-fvalue" or
	// "-f=value". Which letters take a value depends on the command, so each one is read as if it did.
	// The first other character belongs to a value.
	for index, letter := range letters {
		if !unicode.IsLetter(letter) {
			break
		}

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
