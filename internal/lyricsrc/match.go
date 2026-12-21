package lyricsrc

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var bracketed = regexp.MustCompile(`\s*[\(\[（【][^\)\]）】]*[\)\]）】]`)

// Fold lowercases a name and keeps only letters and digits, so punctuation,
// spacing and featured-artist separators do not decide a match.
func Fold(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// TitleMatches reports whether a candidate title names the requested song.
// Bracketed qualifiers such as "(2022 Remaster)" are ignored on both sides.
func TitleMatches(want, got string) bool {
	w, g := Fold(want), Fold(got)
	if w == "" || g == "" {
		return false
	}
	if w == g {
		return true
	}
	return Fold(bracketed.ReplaceAllString(want, "")) == Fold(bracketed.ReplaceAllString(got, ""))
}

// ArtistMatches reports whether a candidate artist credit includes the
// requested artist. An empty request matches anything.
func ArtistMatches(want, got string) bool {
	w, g := Fold(want), Fold(got)
	if w == "" {
		return true
	}
	if g == "" {
		return false
	}
	return strings.Contains(g, w) || strings.Contains(w, g)
}

// Candidate is one search hit scored by Rank.
type Candidate[T any] struct {
	Title    string
	Artist   string
	Duration float64 // seconds; 0 when unknown
	Value    T
}

// Rank keeps the candidates that match title and artist and are within
// tolerance seconds of the requested duration (when both are known), ordered
// closest duration first. Exact title matches outrank qualified ones.
func Rank[T any](query Query, candidates []Candidate[T], tolerance float64) []Candidate[T] {
	type scored struct {
		candidate Candidate[T]
		exact     bool
		delta     float64
	}
	kept := make([]scored, 0, len(candidates))
	for _, candidate := range candidates {
		if !TitleMatches(query.Track, candidate.Title) || !ArtistMatches(query.Artist, candidate.Artist) {
			continue
		}
		delta := 0.0
		if query.Duration > 0 && candidate.Duration > 0 {
			delta = math.Abs(candidate.Duration - query.Duration)
			if tolerance > 0 && delta > tolerance {
				continue
			}
		}
		kept = append(kept, scored{candidate: candidate, exact: Fold(query.Track) == Fold(candidate.Title), delta: delta})
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].exact != kept[j].exact {
			return kept[i].exact
		}
		return kept[i].delta < kept[j].delta
	})
	out := make([]Candidate[T], len(kept))
	for i, item := range kept {
		out[i] = item.candidate
	}
	return out
}
