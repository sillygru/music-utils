package httpserver

import (
	"strings"
)

const lyricsCachePolicyVersion = "v2"

func canonicalPart(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(value)), " "))
}
func cacheBoolString(value bool) string {
	if value {
		return "1"
	}
	return "0"
}
