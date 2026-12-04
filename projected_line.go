package main

import (
	"fmt"
	"io"
	"math"
	"strings"

	logsv1 "github.com/joshp123/bitter-lesson-agent-logs/gen/bitter_lesson_agent_logs/v1"
)

// writeLine renders one projected line in the text format rg searches. It is
// the only place that format is written. Text holding a newline (a T3 title, a
// folder name) becomes one line per part, each with the full prefix, so every
// physical line stays findable.
func writeLine(w io.Writer, line *logsv1.ProjectedLine) {
	position := fmt.Sprintf("L%d", line.GetRawLine())
	if _, isT3 := line.GetPosition().(*logsv1.ProjectedLine_T3MessageRow); isT3 {
		position = fmt.Sprintf("R%d", line.GetT3MessageRow())
	}
	for _, text := range strings.Split(line.GetText(), "\n") {
		fmt.Fprintf(w, "%s %s %s: %s\n", line.GetTime(), line.GetRole(), position, text)
	}
}

func sessionLine(when, role string, rawLine int, text string) *logsv1.ProjectedLine {
	return &logsv1.ProjectedLine{Time: when, Role: role, Position: &logsv1.ProjectedLine_RawLine{RawLine: lineNumberField(int64(rawLine))}, Text: text}
}

func t3Line(when, role string, rowID int64, text string) *logsv1.ProjectedLine {
	return &logsv1.ProjectedLine{Time: when, Role: role, Position: &logsv1.ProjectedLine_T3MessageRow{T3MessageRow: lineNumberField(rowID)}, Text: text}
}

// lineNumberField checks a line number fits the projection's uint32. No log
// comes near 2^32 lines.
func lineNumberField(number int64) uint32 {
	if number < 0 || number > math.MaxUint32 {
		panic(fmt.Sprintf("line number %d does not fit the projection's uint32", number))
	}
	return uint32(number)
}
