package ttml

import (
	"encoding/xml"
	"fmt"
	"strings"
)

// Build renders timed lines as a minimal TTML document that Parse (and the
// server's rich-lyrics compaction) reads back. Providers that deliver word
// timing as JSON or enhanced LRC use it so every word-synced answer can be
// stored in one format. Background lines become their own paragraph with
// ttm:role="x-bg".
func Build(lines []Line) string {
	var b strings.Builder
	b.WriteString(`<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttm="http://www.w3.org/ns/ttml#metadata"><body><div>`)
	for _, line := range lines {
		if line.Start < 0 {
			continue
		}
		end := line.End
		if n := len(line.Words); n > 0 && line.Words[n-1].End > end {
			end = line.Words[n-1].End
		}
		b.WriteString(`<p begin="` + seconds(line.Start) + `" end="` + seconds(end) + `"`)
		if line.Agent != "" {
			b.WriteString(` ttm:agent="` + escape(line.Agent) + `"`)
		}
		if line.Background {
			b.WriteString(` ttm:role="x-bg"`)
		}
		b.WriteByte('>')
		if len(line.Words) == 0 {
			b.WriteString(escape(line.Text))
		}
		for i, word := range line.Words {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(`<span begin="` + seconds(word.Start) + `" end="` + seconds(word.End) + `">` + escape(strings.TrimSpace(word.Text)) + `</span>`)
		}
		b.WriteString(`</p>`)
	}
	b.WriteString(`</div></body></tt>`)
	return b.String()
}

func seconds(value float64) string {
	if value < 0 {
		value = 0
	}
	return fmt.Sprintf("%.3f", value)
}

func escape(value string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}
