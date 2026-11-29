package talosprovisioner

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
)

const (
	// nestedLogHeadLines is how many lines of a node's startup are kept.
	nestedLogHeadLines = 300
	// nestedLogTailLines is how many of the most recent lines are kept.
	nestedLogTailLines = 100
	// nestedLogRepeats is how often a line that differs only in its timestamp is kept.
	nestedLogRepeats = 2
	// nestedLogMaxLine bounds one line, so a malformed stream cannot exhaust memory.
	nestedLogMaxLine = 1 << 20
)

var machinedTimestamp = regexp.MustCompile(`\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}`)

// copyNodeLog copies a nested node's log, keeping its startup and its end. A node whose
// bootstrap is retried logs the same lines for minutes, which would push the startup out
// of any tail, so a line is kept only the first nestedLogRepeats times it appears. Every
// line left out is counted in the output, so an incomplete log never looks complete.
func copyNodeLog(writer io.Writer, reader io.Reader) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(nil, nestedLogMaxLine)

	seen := map[string]int{}
	tail := make([]string, 0, nestedLogTailLines)
	head, repeated, dropped := 0, 0, 0

	for scanner.Scan() {
		line := scanner.Text()
		key := machinedTimestamp.ReplaceAllString(line, "")

		// Past the cap new lines are still printed, they are just not tracked as repeats.
		if _, known := seen[key]; known || len(seen) < nestedLogHeadLines*10 {
			seen[key]++
		}

		switch {
		case seen[key] > nestedLogRepeats:
			repeated++
		case head < nestedLogHeadLines:
			head++

			_, _ = fmt.Fprintln(writer, line)
		default:
			if len(tail) == nestedLogTailLines {
				tail = tail[1:]
				dropped++
			}

			tail = append(tail, line)
		}
	}

	writeLogTail(writer, tail, dropped, repeated)

	err := scanner.Err()
	if err != nil {
		return fmt.Errorf("read node log: %w", err)
	}

	return nil
}

// writeLogTail writes the end of a node log and how many lines were left out.
func writeLogTail(writer io.Writer, tail []string, dropped, repeated int) {
	if dropped > 0 {
		_, _ = fmt.Fprintf(writer, "... %d lines left out ...\n", dropped)
	}

	for _, line := range tail {
		_, _ = fmt.Fprintln(writer, line)
	}

	if repeated > 0 {
		_, _ = fmt.Fprintf(writer, "... %d repeated lines left out ...\n", repeated)
	}
}
