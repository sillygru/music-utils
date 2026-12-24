package metadata

import (
	"regexp"
	"strings"
)

var isrcPattern = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{3}[0-9]{7}$`)

// NormalizeISRC returns the canonical form of an ISRC, accepting lower case and
// the hyphens it is often printed with. ok is false when value is not one.
func NormalizeISRC(value string) (isrc string, ok bool) {
	isrc = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(value))
	return isrc, isrcPattern.MatchString(isrc)
}
