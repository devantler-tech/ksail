// Package clidocs checks that every KSail command that the documentation, the VS Code extension and the
// published GitHub Action use exists. A renamed command broke the extension's AI server for half a year
// without anyone noticing.
package clidocs_test

import (
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/docs"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

const (
	repositoryRoot = "../.."
	// skill teaches AI assistants how to use KSail.
	skill = "copilot-plugin/skills/ksail/SKILL.md"
	// publishedAction is the GitHub Action that other repositories use.
	publishedAction = ".github/actions/ksail-cluster/action.yml"
)

var (
	// Match only the start so the next command in a shell pipeline or list is also checked.
	documentedCommand = regexp.MustCompile(
		"(?m)(?:^[ \\t]*(?:-? *run:[ \\t]+)?|[`$|&;(][ \\t]*)" +
			`(?:[a-zA-Z_][a-zA-Z_0-9]*=(?:"[^"\n]*"|'[^'\n]*'|\S*)[ \t]+)*` +
			`(?:\./)?ksail[ \t]+(-{0,2}[a-zA-Z])`,
	)
	// Field descriptions quote examples with apostrophes. A workflow may quote an entire run step.
	singleQuotedCommand = regexp.MustCompile(`'((?:\./)?ksail[ \t]+[^'\n]+)'`)
	quotedRunStep       = regexp.MustCompile(
		`(?m)^([ \t-]*run:[ \t]+)"((?:\./)?ksail[ \t]+[^"\n]+)"`,
	)
	// quotedValue holds words that belong to another program, such as --editor "code --wait".
	quotedValue = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	// continuedLine is one command written on two lines.
	continuedLine = regexp.MustCompile(`[ \t]*\\\r?\n[ \t]*`)
	// commandEnd starts a comment, another command or a sentence behind the command.
	commandEnd     = regexp.MustCompile(`\s+(#|\||&&|>|\\).*|[;)].*`)
	subcommandName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]*$`)
	stringArray    = regexp.MustCompile(`\[("[^\]]*)\]`)
	quoted         = regexp.MustCompile(`"([^"]*)"`)
	namedVerb      = regexp.MustCompile(`clusterTargetArgs\("([^"]+)"`)
	appended       = regexp.MustCompile(`"(--[a-z][a-z-]*)"`)
	// skillGroup is one entry of the skill's command list, with the lines that belong to it.
	skillGroup = regexp.MustCompile("(?m)^- `ksail ([a-z]+)`:(.*(?:\n  .*)*)")
	skillName  = regexp.MustCompile("`([a-z]+)`")
	// optionalConfig is how the published action passes --config, before the command's name.
	optionalConfig = regexp.MustCompile(`\$\{CONFIG:\+--config "\$CONFIG"\} `)
)

func TestDocumentedCommandsExist(t *testing.T) {
	t.Parallel()

	files := []string{"README.md", "vsce/README.md", "CONTRIBUTING.md", skill}
	repository := os.DirFS(repositoryRoot)

	err := fs.WalkDir(
		repository,
		"docs/src",
		func(path string, _ fs.DirEntry, err error) error {
			// Include the MCP partial and the YAML workflow imported by the CI guide.
			switch filepath.Ext(path) {
			case ".md", ".mdx", ".yaml", ".yml":
				files = append(files, path)
			}

			return err
		},
	)
	require.NoError(t, err)

	root := newRootCommand()
	checked := 0

	for _, file := range files {
		text := read(t, file)
		if strings.HasPrefix(file, "docs/src/content/docs/cli-flags/") {
			requireCurrentHelp(t, root, file, text)
		}

		for _, args := range examples(text) {
			checked++

			requireCommand(t, root, file, args)
		}
	}

	require.Greater(t, checked, 400, "the search no longer finds the documented commands")
}

// Flag tables also contain options that no example uses. Compare the entire
// help block with the same renderer as go generate, without running a command.
func requireCurrentHelp(t *testing.T, root *cobra.Command, file, text string) {
	t.Helper()

	if filepath.Base(file) == "index.mdx" {
		// Generation starts with a fresh root, before any lookups or test-only flag setup.
		index := docs.RenderCLIIndexPage(cmd.NewRootCmd("dev", "", ""))
		require.Equal(t, index, text, "%s: run go generate ./docs/...", file)

		return
	}

	_, title, found := strings.Cut(text, "title: \"ksail ")
	require.True(t, found, "%s: missing command title", file)

	path, _, _ := strings.Cut(title, "\"")
	command, rest, err := root.Find(strings.Fields(path))
	require.NoError(t, err, "%s: %s", file, path)
	require.Empty(t, rest, "%s: unknown command %s", file, path)

	help := docs.SanitizeHelpText(docs.CaptureHelp(command))
	require.Contains(t, text, "```text\n"+help+"\n```", "%s: run go generate ./docs/...", file)
}

func examples(text string) [][]string {
	text = continuedLine.ReplaceAllString(text, " ")
	text = singleQuotedCommand.ReplaceAllString(text, "`$1`")
	text = quotedRunStep.ReplaceAllString(text, "$1$2")

	matches := documentedCommand.FindAllStringSubmatchIndex(text, -1)
	commands := make([][]string, 0, len(matches))

	for _, match := range matches {
		line, _, _ := strings.Cut(text[match[2]:], "\n")
		command, _, _ := strings.Cut(line, "`")
		commands = append(commands, words(command))
	}

	return commands
}

func TestExamples(t *testing.T) {
	t.Parallel()

	const text = "ksail cluster list && ksail cluster bad-command --oops\n" +
		"  run: ksail   project init  --bad-flag=foo | ksail workload get pods\n" +
		"KEY='two words' ENV=local ksail open chat --model test\n" +
		"Use 'ksail workload validate' to check manifests.\n" +
		"  - run: \"ksail cluster list --provider Docker\"\n" +
		"$ ./ksail workload edit --editor \"code --wait\" \\\n  deployment/example\n" +
		"See `ksail --config ksail.yaml cluster info` and `ksail --version`.\n"

	require.Equal(t, [][]string{
		{"cluster", "list"},
		{"cluster", "bad-command", "--oops"},
		{"project", "init", "--bad-flag=foo"},
		{"workload", "get", "pods"},
		{"open", "chat", "--model", "test"},
		{"workload", "validate"},
		{"cluster", "list", "--provider", "Docker"},
		{"workload", "edit", "--editor", "value", "deployment/example"},
		{"--config", "ksail.yaml", "cluster", "info"},
		{"--version"},
	}, examples(text))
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

// The action called an old command name, so it failed for everybody who gave it a SOPS key.
func TestPublishedActionCommandsExist(t *testing.T) {
	t.Parallel()

	root := newRootCommand()
	commands := examples(optionalConfig.ReplaceAllString(read(t, publishedAction), ""))

	for _, args := range commands {
		requireCommand(t, root, publishedAction, args)
	}

	require.GreaterOrEqual(t, len(commands), 10, "the search no longer finds the action's commands")
}

// newRootCommand builds every command of KSail. That is slow, so each test does it once.
func newRootCommand() *cobra.Command {
	root := cmd.NewRootCmd("1.0.0", "", "")
	root.InitDefaultVersionFlag()

	return root
}

// A small reporter lets the regression tests check the same diagnostics as a real page.
type reporter interface {
	Helper()
	Errorf(format string, args ...any)
}

type diagnostics struct{ messages []string }

func (*diagnostics) Helper() {}

func (d *diagnostics) Errorf(format string, args ...any) {
	d.messages = append(d.messages, fmt.Sprintf(format, args...))
}

func TestInvalidExamples(t *testing.T) {
	t.Parallel()

	root := newRootCommand()

	const page = "ksail cluster list && ksail workload gen wrong-command\n" +
		"  run: ksail cluster create  --wrong-flag=foo\n" +
		"ksail workload exec pod -- echo --not-a-ksail-flag"

	var failures diagnostics
	for _, args := range examples(page) {
		requireCommand(&failures, root, "guide.md", args)
	}

	require.Len(t, failures.messages, 2)
	require.Contains(t, failures.messages[0], "wrong-command")
	require.Contains(t, failures.messages[1], "there is no option --wrong-flag")
}

// requireCommand fails the test unless args name a command with current options.
func requireCommand(tester reporter, root *cobra.Command, file string, args []string) {
	tester.Helper()

	line := "ksail " + strings.Join(args, " ")

	command, rest, err := root.Find(args)
	if err != nil || (command == root && !isFlagOnly(args)) {
		tester.Errorf("%s: %q is not a command", file, line)

		return
	}

	operand := requireOptions(tester, file+": "+strconv.Quote(line), command, rest)
	// KSail's groups take subcommands, even when RunE prints help and
	// Cobra's default argument validator would accept an arbitrary word.
	if command.HasSubCommands() && subcommandName.MatchString(operand) {
		tester.Errorf("%s: %q: there is no %q", file, line, operand)
	}
}

// isFlagOnly tells whether the root command is called with one option and nothing else, as in ksail --version.
func isFlagOnly(args []string) bool {
	return len(args) == 1 && strings.HasPrefix(args[0], "-")
}

// requireOptions fails the test for an unknown or outdated option. It returns the first word that is
// neither an option nor the value of one.
func requireOptions(
	tester reporter,
	where string,
	command *cobra.Command,
	args []string,
) string {
	tester.Helper()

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
			tester.Errorf("%s: there is no option %s", where, name)

			continue
		}

		if outdated := deprecation(flag, name); outdated != "" {
			tester.Errorf("%s: %s is outdated: %s", where, name, outdated)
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
