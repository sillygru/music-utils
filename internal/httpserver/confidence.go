package httpserver

import (
	"math"
	"net/url"
	"regexp"
	"strings"

	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/names"
)

// Confidence says how well the song that was found agrees with the one that was
// asked for, from 0 to 1. It is worked out for each response, because the same
// stored song can be a perfect answer to one request and a guess for another.

const (
	// confidenceUnknownArtist stands in for the artist's agreement when one
	// side did not name an artist: neither for nor against.
	confidenceUnknownArtist = 0.5
	// confidenceUnverified caps a metadata row no provider has confirmed. Its
	// names are only what some earlier request called the song.
	confidenceUnverified = 0.5
	// confidenceNearTitle is a title that differs only by a note such as
	// "(feat. X)" or "- 2011 Remaster".
	confidenceNearTitle = 0.95
)

// versionWords mark a different recording of the same song. Name cleanup drops
// most of them from a request to find anything at all, so without this check a
// request for a nightcore edit would call the original a perfect match.
var versionWords = map[string]*regexp.Regexp{
	"live":         wordPattern(`live`),
	"remix":        wordPattern(`remix(ed)?|bootleg|mashup|rework`),
	"acoustic":     wordPattern(`acoustic|unplugged`),
	"instrumental": wordPattern(`instrumental|karaoke`),
	"cover":        wordPattern(`cover`),
	"demo":         wordPattern(`demo`),
	"fast":         wordPattern(`nightcore|sped\s*up|speed\s*up`),
	"slow":         wordPattern(`slowed|daycore`),
	"style":        wordPattern(`hardstyle|phonk|dubstep`),
}

func wordPattern(words string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}])(` + words + `)($|[^\p{L}\p{N}])`)
}

var (
	titleBracket = regexp.MustCompile(`\s*[(\[（【][^)\]）】]*[)\]）】]`)
	titleCredit  = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring)\s.*$`)
	titleEdition = regexp.MustCompile(`(?i)\s+-\s+[^-]*\b(remaster(ed)?|version|edit|mix|mono|stereo|live|ep|single)\b[^-]*$`)
	artistSplit  = regexp.MustCompile(`(?i)\s*(?:,|;|&|/|\+|\s(?:feat\.?|ft\.?|featuring|and|with|x|vs\.?)\s)\s*`)
)

// songMatch is the identity of a song that was found.
type songMatch struct {
	title, artist, album string
	duration             float64
}

// trackConfidence scores a found song against a request's name parameters.
func trackConfidence(query url.Values, found songMatch) *float64 {
	rawTitle := query.Get("track_name")
	duration, _ := optionalDuration(query.Get("duration"))
	best := 0.0
	// A filename can be read as "artist - title" or "title - artist"; the
	// reading that fits is the one that found the song.
	for _, input := range names.Candidates(rawTitle, query.Get("artist_name"), query.Get("album_name")) {
		score := titleAgreement(input.TrackName, rawTitle, found) * artistWeight(input.ArtistName, found.artist)
		if input.ArtistName == "" && duration > 0 && found.duration > 0 && math.Abs(duration-found.duration) <= 2 {
			// The length has to speak for the missing artist.
			score *= 1.2
		}
		if input.AlbumName != "" && found.album != "" && !lyricsrc.ArtistMatches(input.AlbumName, found.album) {
			// Often just another release of the same recording.
			score *= 0.95
		}
		best = max(best, score)
	}
	if duration > 0 && found.duration > 0 {
		switch off := math.Abs(duration - found.duration); {
		case off > 10:
			best *= 0.8
		case off > 3:
			best *= 0.95
		}
	}
	return confidenceValue(best)
}

// albumConfidence scores a found album against the requested names.
func albumConfidence(artist, album string, foundArtist, foundAlbum string) *float64 {
	return confidenceValue(titleAgreement(album, album, songMatch{title: foundAlbum}) * artistWeight(artist, foundArtist))
}

func confidenceValue(score float64) *float64 {
	score = math.Round(min(max(score, 0), 1)*100) / 100
	return &score
}

// titleAgreement compares titles. rawTitle is the title before cleanup, which
// still carries the version words.
func titleAgreement(title, rawTitle string, found songMatch) float64 {
	score := textSimilarity(title, found.title)
	if score < 1 {
		if core := lyricsrc.Fold(titleCore(title)); core != "" && core == lyricsrc.Fold(titleCore(found.title)) {
			score = confidenceNearTitle
		}
	}
	for _, pattern := range versionWords {
		asked, got := pattern.MatchString(rawTitle), pattern.MatchString(found.title)
		if asked && !got {
			// The word may name the artist or a live album instead.
			got = pattern.MatchString(found.album) || pattern.MatchString(found.artist)
		}
		if asked != got {
			return score * 0.6
		}
	}
	return score
}

func titleCore(title string) string {
	title = titleBracket.ReplaceAllString(title, "")
	title = titleCredit.ReplaceAllString(title, "")
	return titleEdition.ReplaceAllString(title, "")
}

// artistWeight turns the artists' agreement into a factor. It never reaches
// zero: an unexpected artist makes a match doubtful, not impossible.
func artistWeight(artist, found string) float64 {
	return 0.3 + 0.7*artistAgreement(artist, found)
}

func artistAgreement(artist, found string) float64 {
	if lyricsrc.Fold(artist) == "" || lyricsrc.Fold(found) == "" {
		return confidenceUnknownArtist
	}
	score := textSimilarity(artist, found)
	if score == 1 {
		return 1
	}
	// "A" against "A feat. B" is the same song credited differently.
	for _, a := range artistSplit.Split(artist, -1) {
		for _, b := range artistSplit.Split(found, -1) {
			if folded := lyricsrc.Fold(a); folded != "" && folded == lyricsrc.Fold(b) {
				return 0.95
			}
		}
	}
	return score
}

// textSimilarity is 1 for names equal but for case, spacing, and punctuation,
// falling with the share of characters that would have to change.
func textSimilarity(a, b string) float64 {
	left, right := []rune(lyricsrc.Fold(a)), []rune(lyricsrc.Fold(b))
	// Titles without a single letter or digit do exist.
	if len(left) == 0 || len(right) == 0 {
		if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) {
			return 1
		}
		return 0
	}
	// Bounds the quadratic work below; no real name is this long.
	const longest = 200
	left, right = left[:min(len(left), longest)], right[:min(len(right), longest)]
	row := make([]int, len(right)+1)
	for j := range row {
		row[j] = j
	}
	for i, l := range left {
		diagonal := row[0]
		row[0] = i + 1
		for j, r := range right {
			change := diagonal
			if l != r {
				change++
			}
			diagonal = row[j+1]
			row[j+1] = min(change, row[j]+1, row[j+1]+1)
		}
	}
	return 1 - float64(row[len(right)])/float64(max(len(left), len(right)))
}
