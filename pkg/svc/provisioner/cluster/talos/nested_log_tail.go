package talosprovisioner

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
)

const (
	// nestedLogHeadLines is how many lines of a node's startup are kept.
	nestedLogHeadLines = 300
	// nestedLogTailLines is how many of the most recent lines are kept.
	nestedLogTailLines = 100
	// nestedLogRepeats is how often the startup keeps a line that differs only in its timestamp.
	nestedLogRepeats = 2
	// nestedLogMaxLine bounds one line, so a malformed stream cannot exhaust memory.
	nestedLogMaxLine = 1 << 20
)

var machinedTimestamp = regexp.MustCompile(`\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}`)

type nestedLogLine struct {
	number    int
	key, text string
}

// nestedLog keeps the startup and the end of a node's log. A node whose bootstrap is
// retried logs the same lines for minutes, which would push everything else out, so the
// startup keeps a line its first nestedLogRepeats times and the end only its latest copy.
type nestedLog struct {
	head     []nestedLogLine
	seen     map[string]int
	tail     []nestedLogLine
	lines    int
	repeated int
	dropped  int
}

func (l *nestedLog) add(text string) {
	l.lines++

	key := machinedTimestamp.ReplaceAllString(text, "")
	line := nestedLogLine{number: l.lines, key: key, text: text}

	if len(l.head) < nestedLogHeadLines && l.seen[key] < nestedLogRepeats {
		l.seen[key]++
		l.head = append(l.head, line)

		return
	}

	older := slices.IndexFunc(l.tail, func(kept nestedLogLine) bool { return kept.key == key })

	switch {
	case older >= 0:
		l.tail = slices.Delete(l.tail, older, older+1)
		l.repeated++
	case len(l.tail) == nestedLogTailLines:
		l.tail = slices.Delete(l.tail, 0, 1)
		l.dropped++
	}

	l.tail = append(l.tail, line)
}

// write reports how many lines it left out, so an incomplete log never looks complete.
func (l *nestedLog) write(writer io.Writer) error {
	// A bufio.Writer keeps its first error and returns it from Flush.
	out := bufio.NewWriter(writer)

	// A line first seen late can be in the head, so order by where each line was logged.
	kept := slices.Concat(l.head, l.tail)
	slices.SortFunc(kept, func(a, b nestedLogLine) int { return cmp.Compare(a.number, b.number) })

	for _, line := range kept {
		_, _ = fmt.Fprintln(out, line.text)
	}

	if l.dropped > 0 {
		_, _ = fmt.Fprintf(out, "... %d earlier lines left out ...\n", l.dropped)
	}

	if l.repeated > 0 {
		_, _ = fmt.Fprintf(out, "... %d repeated lines left out ...\n", l.repeated)
	}

	err := out.Flush()
	if err != nil {
		return fmt.Errorf("write node log: %w", err)
	}

	return nil
}

// copyNodeLog copies a nested node's log without its repeats. What was read before a
// read failure is still written.
func copyNodeLog(writer io.Writer, reader io.Reader) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(nil, nestedLogMaxLine)

	log := nestedLog{seen: map[string]int{}}

	for scanner.Scan() {
		log.add(scanner.Text())
	}

	readErr := scanner.Err()
	if readErr != nil {
		readErr = fmt.Errorf("read node log: %w", readErr)
	}

	return errors.Join(readErr, log.write(writer))
}
