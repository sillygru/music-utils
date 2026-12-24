package ttml

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// lrcWordTag matches the inline word timings of enhanced LRC.
var lrcWordTag = regexp.MustCompile(`<\d+:\d{1,2}(?:[.:]\d{1,3})?>`)

// lastLineSeconds is how long the final LRC line is taken to last, since the
// format gives lines no end.
const lastLineSeconds = 5

// ParseLRC parses LRC text into timed lines in playing order. A line ends where
// the next one starts; an empty timed line ends the one before it and is then
// dropped. Untimed lines and header tags are skipped.
func ParseLRC(content string) []Line {
	var lines []Line
	for raw := range strings.SplitSeq(CleanSyncedLyrics(content), "\n") {
		raw = strings.TrimSpace(raw)
		tags := lrcTagRun.FindString(raw)
		if tags == "" {
			continue
		}
		text := strings.Join(strings.Fields(lrcWordTag.ReplaceAllString(raw[len(tags):], "")), " ")
		// Several tags repeat one line at several times.
		for _, tag := range lrcTag.FindAllStringSubmatch(tags, -1) {
			minutes, _ := strconv.Atoi(tag[1])
			seconds, _ := strconv.Atoi(tag[2])
			fraction, _ := strconv.Atoi(tag[3])
			start := float64(minutes*60+seconds) + float64(fraction)/math.Pow10(len(tag[3]))
			lines = append(lines, Line{Start: start, Text: text})
		}
	}
	slices.SortStableFunc(lines, func(a, b Line) int {
		switch {
		case a.Start < b.Start:
			return -1
		case a.Start > b.Start:
			return 1
		}
		return 0
	})
	next := math.Inf(1)
	for i := len(lines) - 1; i >= 0; i-- {
		if i+1 < len(lines) && lines[i+1].Start > lines[i].Start {
			next = lines[i+1].Start
		}
		lines[i].End = next
		if math.IsInf(next, 1) {
			lines[i].End = lines[i].Start + lastLineSeconds
		}
	}
	return slices.DeleteFunc(lines, func(line Line) bool { return line.Text == "" })
}
