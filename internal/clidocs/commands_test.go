// Package clidocs checks that every KSail command that the documentation and the VS Code extension use
// exists. A renamed command broke the extension's AI server for half a year without anyone noticing.
package clidocs_test

import (
	"cmp"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

const (
	repositoryRoot = "../.."
	// skill teaches AI assistants how to use KSail.
	skill = "copilot-plugin/skills/ksail/SKILL.md"
)

var (
	documentedCommand = regexp.MustCompile("(?m)(?:^[ \t]*|[`$|&;(] *)ksail (-{0,2}[a-z][^\n`]*)")
	// commandEnd starts a comment, another command or a sentence behind the command.
	// quotedValue holds words that belong to another program, such as --editor "code --wait".
	quotedValue = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	// continuedLine is one command written on two lines.
	continuedLine  = regexp.MustCompile(`[ \t]*\\\n[ \t]*`)
	commandEnd     = regexp.MustCompile(`\s+(#|\||&&|>|\\).*|[;)].*|\s{2}.*`)
	subcommandName = regexp.MustCompile(`^[a-z][a-z-]*$`)
	stringArray    = regexp.MustCompile(`\[("[^\]]*)\]`)
	quoted         = regexp.MustCompile(`"([^"]*)"`)
	namedVerb      = regexp.MustCompile(`clusterTargetArgs\("([^"]+)"`)
	appended       = regexp.MustCompile(`"(--[a-z][a-z-]*)"`)
	// skillGroup is one entry of the skill's command list, with the lines that belong to it.
	skillGroup = regexp.MustCompile("(?m)^- `ksail ([a-z]+)`:(.*(?:\n  .*)*)")
	skillName  = regexp.MustCompile("`([a-z]+)`")
)

func TestDocumentedCommandsExist(t *testing.T) {
	t.Parallel()

	files := []string{"README.md", "vsce/README.md", "CONTRIBUTING.md", skill}
	repository := os.DirFS(repositoryRoot)

	err := fs.WalkDir(
		repository,
		"docs/src/content",
		func(path string, _ fs.DirEntry, err error) error {
			if extension := filepath.Ext(path); extension == ".md" || extension == ".mdx" {
				files = append(files, path)
			}

			return err
		},
	)
	require.NoError(t, err)

	root := newRootCommand()
	checked := 0

	for _, file := range files {
		text := continuedLine.ReplaceAllString(read(t, file), " ")
		for _, match := range documentedCommand.FindAllStringSubmatch(text, -1) {
			checked++

			requireCommand(t, root, file, words(match[1]))
		}
	}

	require.Greater(t, checked, 400, "the search no longer finds the documented commands")
}

// TestSkillListsEveryCommand compares the skill's command list with the commands that KSail shows.
func TestSkillListsEveryCommand(t *testing.T) {
	t.Parallel()

	_, list, found := strings.Cut(read(t, skill), "\n## Commands\n")
	require.True(t, found, "the skill has no command list")

	list, _, _ = strings.Cut(list, "\n## ")
	listed := map[string][]string{}

	for _, group := range skillGroup.FindAllStringSubmatch(list, -1) {
		for _, name := range skillName.FindAllStringSubmatch(group[2], -1) {
			listed[group[1]] = append(listed[group[1]], name[1])
		}

		slices.Sort(listed[group[1]])
	}

	shown := map[string][]string{}

	for _, group := range newRootCommand().Commands() {
		for _, command := range group.Commands() {
			if group.IsAvailableCommand() && command.IsAvailableCommand() {
				shown[group.Name()] = append(shown[group.Name()], command.Name())
			}
		}

		slices.Sort(shown[group.Name()])
	}

	require.Equal(t, shown, listed)
}

func TestExtensionCommandsExist(t *testing.T) {
	t.Parallel()

	const (
		server   = "vsce/src/mcp/serverProvider.ts"
		clusters = "vsce/src/ksail/clusters.ts"
		target   = "vsce/src/ksail/clusterTarget.ts"
	)

	root := newRootCommand()
	serverCommands := stringArray.FindAllStringSubmatch(read(t, server), -1)
	require.Len(t, serverCommands, 1, "the command that starts the AI server")
	requireCommand(t, root, server, literals(serverCommands[0][1]))

	functions := strings.Split(read(t, clusters)+read(t, target), "\n}\n")
	common := functions[slices.IndexFunc(functions, func(function string) bool {
		return strings.Contains(function, "function addCommonClusterArgs(")
	})]
	checked := 0

	for _, function := range functions {
		if strings.Contains(function, "  addCommonClusterArgs(") {
			function += common
		}

		for _, match := range stringArray.FindAllStringSubmatch(function, -1) {
			args := literals(match[1])
			// An option in second place means that the command is a variable: namedVerb finds its values.
			if !slices.Contains([]string{"cluster", "project"}, args[0]) || len(args) < 2 ||
				strings.HasPrefix(args[1], "-") {
				continue
			}

			checked++

			requireCommand(t, root, clusters, args)

			for _, option := range appended.FindAllStringSubmatch(function, -1) {
				requireCommand(t, root, clusters, []string{args[0], args[1], option[1]})
			}
		}

		for _, match := range namedVerb.FindAllStringSubmatch(function, -1) {
			checked++

			requireCommand(
				t,
				root,
				clusters,
				[]string{"cluster", match[1], "--name", "value", "--provider", "Docker"},
			)

			for _, option := range appended.FindAllStringSubmatch(function, -1) {
				requireCommand(t, root, clusters, []string{"cluster", match[1], option[1]})
			}
		}
	}

	require.GreaterOrEqual(t, checked, 12, "the search no longer finds the extension's commands")
}

// newRootCommand builds every command of KSail. That is slow, so each test does it once.
func newRootCommand() *cobra.Command {
	root := cmd.NewRootCmd("1.0.0", "", "")
	root.InitDefaultVersionFlag()

	return root
}

// requireCommand fails the test unless args name a command with current options.
func requireCommand(t *testing.T, root *cobra.Command, file string, args []string) {
	t.Helper()

	line := "ksail " + strings.Join(args, " ")

	command, rest, err := root.Find(args)
	if err != nil || (command == root && !isFlagOnly(args)) {
		t.Errorf("%s: %q is not a command", file, line)

		return
	}

	operand := requireOptions(t, file+": "+strconv.Quote(line), command, rest)
	if command.HasSubCommands() && subcommandName.MatchString(operand) &&
		(!command.Runnable() || command.ValidateArgs([]string{operand}) != nil) {
		t.Errorf("%s: %q: there is no %q", file, line, operand)
	}
}

// isFlagOnly tells whether the root command is called with one option and nothing else, as in ksail --version.
func isFlagOnly(args []string) bool {
	return len(args) == 1 && strings.HasPrefix(args[0], "-")
}

// requireOptions fails the test for an unknown or outdated option. It returns the first word that is
// neither an option nor the value of one.
func requireOptions(
	t *testing.T,
	where string,
	command *cobra.Command,
	args []string,
) string {
	t.Helper()

	operand := ""

	if command.DisableFlagParsing {
		return operand
	}

	for len(args) > 0 && args[0] != "--" {
		name, _, hasValue := strings.Cut(args[0], "=")
		word := args[0]
		args = args[1:]

		if !isOption(name) {
			operand = cmp.Or(operand, operandOf(word))

			continue
		}

		flag := option(command, name)
		if flag == nil {
			t.Errorf("%s: there is no option %s", where, name)

			continue
		}

		if outdated := deprecation(flag, name); outdated != "" {
			t.Errorf("%s: %s is outdated: %s", where, name, outdated)
		}

		if takesNext(flag, name) && !hasValue && len(args) > 0 {
			args = args[1:]
		}
	}

	return operand
}

// operandOf returns the word, or nothing for -h and --help.
func operandOf(word string) string {
	if strings.HasPrefix(word, "-") {
		return ""
	}

	return word
}

func isOption(word string) bool {
	return len(word) > 1 && word[0] == '-' && word != "--help" && word != "-h"
}

func deprecation(flag *pflag.Flag, name string) string {
	if flag.Deprecated == "" && !strings.HasPrefix(name, "--") {
		return flag.ShorthandDeprecated
	}

	return flag.Deprecated
}

// takesNext tells whether the next word is the option's value. In -n5, the value is in the same word.
func takesNext(flag *pflag.Flag, name string) bool {
	return flag.NoOptDefVal == "" && (strings.HasPrefix(name, "--") || len(name) == 2)
}

// words splits a documented command and leaves out what follows it.
func words(line string) []string {
	line = quotedValue.ReplaceAllString(line, "value")

	return strings.Fields(commandEnd.ReplaceAllString(line, ""))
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
