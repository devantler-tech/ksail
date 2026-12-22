// Package clidocs checks that every KSail command that the documentation and the VS Code extension use
// exists. A renamed command broke the extension's AI server for half a year without anyone noticing.
package clidocs_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

const repositoryRoot = "../.."

var (
	documentedCommand = regexp.MustCompile("(?m)(?:^|[`$|&;(] *)ksail ([a-z][^\n`]*)")
	// commandEnd starts a comment, another command or a sentence behind the command.
	commandEnd     = regexp.MustCompile(`\s+(#|\||&&|>|\\).*|[;)].*|\s{2}.*`)
	subcommandName = regexp.MustCompile(`^[a-z][a-z-]*$`)
	stringArray    = regexp.MustCompile(`\[("[^\]]*)\]`)
	quoted         = regexp.MustCompile(`"([^"]*)"`)
	namedVerb      = regexp.MustCompile(`runNamedClusterCommand\("([^"]+)"`)
)

func TestDocumentedCommandsExist(t *testing.T) {
	t.Parallel()

	files := []string{"README.md", "vsce/README.md", "CONTRIBUTING.md"}
	root := os.DirFS(repositoryRoot)

	err := fs.WalkDir(root, "docs/src/content", func(path string, _ fs.DirEntry, err error) error {
		if extension := filepath.Ext(path); extension == ".md" || extension == ".mdx" {
			files = append(files, path)
		}

		return err
	})
	require.NoError(t, err)

	checked := 0

	for _, file := range files {
		text := strings.ReplaceAll(read(t, file), "\\\n", " ")
		for _, match := range documentedCommand.FindAllStringSubmatch(text, -1) {
			checked++

			requireCommand(t, file, strings.Fields(commandEnd.ReplaceAllString(match[1], "")))
		}
	}

	require.Greater(t, checked, 400, "the search no longer finds the documented commands")
}

func TestExtensionCommandsExist(t *testing.T) {
	t.Parallel()

	const (
		server   = "vsce/src/mcp/serverProvider.ts"
		clusters = "vsce/src/ksail/clusters.ts"
	)

	serverCommands := stringArray.FindAllStringSubmatch(read(t, server), -1)
	require.Len(t, serverCommands, 1, "the command that starts the AI server")
	requireCommand(t, server, literals(serverCommands[0][1]))

	source := read(t, clusters)
	checked := 0

	for _, match := range stringArray.FindAllStringSubmatch(source, -1) {
		if args := literals(match[1]); args[0] == "cluster" && len(args) > 1 {
			checked++

			requireCommand(t, clusters, args)
		}
	}

	for _, match := range namedVerb.FindAllStringSubmatch(source, -1) {
		checked++

		requireCommand(t, clusters, []string{"cluster", match[1], "--name"})
	}

	require.GreaterOrEqual(t, checked, 11, "the search no longer finds the extension's commands")
}

// requireCommand fails the test unless args name a command with current options.
func requireCommand(t *testing.T, file string, args []string) {
	t.Helper()

	line := "ksail " + strings.Join(args, " ")
	root := cmd.NewRootCmd("1.0.0", "", "")

	command, rest, err := root.Find(args)
	if err != nil || command == root {
		t.Errorf("%s: %q is not a command", file, line)

		return
	}

	if command.HasSubCommands() && !command.Runnable() && len(rest) > 0 &&
		subcommandName.MatchString(rest[0]) {
		t.Errorf("%s: %q: there is no %q", file, line, rest[0])
	}

	requireOptions(t, file+": "+strconv.Quote(line), command, rest)
}

func requireOptions(t *testing.T, where string, command *cobra.Command, args []string) {
	t.Helper()

	if command.DisableFlagParsing {
		return
	}

	for _, arg := range args {
		if arg == "--" {
			return
		}

		name, _, _ := strings.Cut(arg, "=")
		if len(name) < 2 || name[0] != '-' || name == "--help" || name == "-h" {
			continue
		}

		if flag := option(command, name); flag == nil {
			t.Errorf("%s: there is no option %s", where, name)
		} else if flag.Deprecated != "" {
			t.Errorf("%s: %s is outdated: %s", where, name, flag.Deprecated)
		}
	}
}

func option(command *cobra.Command, name string) *pflag.Flag {
	for _, flags := range []*pflag.FlagSet{command.Flags(), command.InheritedFlags()} {
		flag := flags.Lookup(strings.TrimPrefix(name, "--"))
		if !strings.HasPrefix(name, "--") {
			flag = flags.ShorthandLookup(name[1:2])
		}

		if flag != nil {
			return flag
		}
	}

	return nil
}

func literals(array string) []string {
	matches := quoted.FindAllStringSubmatch(array, -1)
	values := make([]string, 0, len(matches))

	for _, match := range matches {
		values = append(values, match[1])
	}

	return values
}

func read(t *testing.T, path string) string {
	t.Helper()

	contents, err := fs.ReadFile(os.DirFS(repositoryRoot), path)
	require.NoError(t, err)

	return string(contents)
}
