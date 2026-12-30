// Package clidocs extracts KSail commands from documentation and workflows.
package clidocs

import (
	"regexp"
	"strings"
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
	commandEnd = regexp.MustCompile(`\s+(#|\||&&|>|\\).*|[;)].*`)
)

// Examples returns the arguments of each KSail invocation in the text.
func Examples(text string) [][]string {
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

// words splits a documented command and leaves out what follows it.
func words(line string) []string {
	line = quotedValue.ReplaceAllString(line, "value")

	return strings.Fields(commandEnd.ReplaceAllString(line, ""))
}
