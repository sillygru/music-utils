package httpserver

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/sillygru/music-utils/internal/db"
	"github.com/sillygru/music-utils/internal/ttml"
)

const (
	// lyricsFindMaxWords is how much of a long query is used.
	lyricsFindMaxWords = 32
	// lyricsFindTimeout bounds one search; words that are in nearly every song
	// can take long to combine.
	lyricsFindTimeout = 5 * time.Second
	// lyricsIndexTimeout is more than indexing any catalog should take. What is
	// left continues at the next start.
	lyricsIndexTimeout = 24 * time.Hour
)

type lyricsFindResult struct {
	metadataResponse
	// MatchedLyrics is the line, or lines, where the words were found.
	MatchedLyrics string `json:"matchedLyrics"`
	// ExactMatch reports whether the words appear exactly as they were given.
	ExactMatch bool `json:"exactMatch"`
}

// findLyricsHandler finds songs by a line of their lyrics. It only searches the
// local catalog: no provider offers this.
func findLyricsHandler(metadataDB, lyricsDB *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		words := lyricWords(r.URL.Query().Get("q"))
		if len(words) == 0 {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "q is required"})
			return
		}
		words = words[:min(len(words), lyricsFindMaxWords)]
		limit, err := searchLimit(r.URL.Query().Get("limit"))
		if err != nil {
			setOutcome(r, "bad_request")
			writeJSON(w, http.StatusBadRequest, apiError{Code: http.StatusBadRequest, Message: "limit must be an integer between 1 and 50"})
			return
		}

		started := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), lyricsFindTimeout)
		defer cancel()
		results, err := findLyrics(ctx, metadataDB, lyricsDB, words, limit)
		setCacheDuration(r, time.Since(started))
		if err != nil {
			setRequestIssue(r, slog.LevelError, err.Error())
			// Exact matches found before the time ran out are still an answer.
			if len(results) == 0 {
				setOutcome(r, "error")
				if ctx.Err() != nil {
					writeJSON(w, http.StatusServiceUnavailable, apiError{Code: http.StatusServiceUnavailable, Message: "Search took too long, try more distinctive words"})
					return
				}
				writeJSON(w, http.StatusInternalServerError, apiError{Code: http.StatusInternalServerError, Message: "Internal server error"})
				return
			}
		}
		if len(results) == 0 {
			setOutcome(r, "miss")
		} else {
			setOutcome(r, "local_hit")
		}
		writeJSON(w, http.StatusOK, results)
	}
}

// findLyrics lists exact matches first, then close ones from best to worst. On
// an error it returns what it had found by then.
func findLyrics(ctx context.Context, metadataDB, lyricsDB *sql.DB, words []string, limit int) ([]lyricsFindResult, error) {
	results := make([]lyricsFindResult, 0, limit)
	seen := make(map[string]bool)
	add := func(match *db.LyricsTextMatch, lines string, exact bool) {
		// One song can be stored for several albums and from several providers.
		identity := searchLyricsIdentity(match.Track.Name, match.Track.ArtistName)
		if len(results) < limit && !seen[identity] {
			seen[identity] = true
			results = append(results, lyricsFindResult{metadataResponse: toMetadataResponse(&match.Track), MatchedLyrics: lines, ExactMatch: exact})
		}
	}

	// More rows than results, since duplicates drop out.
	matches, err := db.MatchLyricsPhrase(ctx, metadataDB, lyricsDB, words, limit*4)
	if err != nil {
		return results, err
	}
	for i := range matches {
		lines, _ := matchedLines(matches[i].Text, words)
		add(&matches[i], lines, true)
	}
	if len(results) == limit || len(words) < 2 {
		return results, nil
	}

	matches, err = db.MatchLyricsNear(ctx, metadataDB, lyricsDB, words, 200)
	if err != nil {
		return results, err
	}
	type scored struct {
		match *db.LyricsTextMatch
		lines string
		score int
	}
	near := make([]scored, len(matches))
	for i := range matches {
		lines, score := matchedLines(matches[i].Text, words)
		near[i] = scored{&matches[i], lines, score}
	}
	slices.SortStableFunc(near, func(a, b scored) int { return b.score - a.score })
	for _, item := range near {
		add(item.match, item.lines, false)
	}
	return results, nil
}

// latinFold drops the common Latin diacritics, which the index ignores too.
var latinFold = strings.NewReplacer(
	"à", "a", "á", "a", "â", "a", "ã", "a", "ä", "a", "å", "a", "ç", "c",
	"è", "e", "é", "e", "ê", "e", "ë", "e", "ì", "i", "í", "i", "î", "i", "ï", "i",
	"ñ", "n", "ò", "o", "ó", "o", "ô", "o", "õ", "o", "ö", "o",
	"ù", "u", "ú", "u", "û", "u", "ü", "u", "ý", "y", "ÿ", "y",
)

// lyricWords splits text into words the way the index does.
func lyricWords(text string) []string {
	return strings.FieldsFunc(latinFold.Replace(strings.ToLower(text)), func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsNumber(c) && !unicode.IsMark(c)
	})
}

// matchedLines returns the lines of text that words were found in, and a score
// for how well they fit: how many are there, then how many are in order.
func matchedLines(text string, words []string) (string, int) {
	if plain := ttml.ExtractPlainFromLRC(ttml.CleanSyncedLyrics(text)); strings.HasPrefix(strings.TrimSpace(text), "[") && plain != "" {
		text = plain
	}
	lines := strings.Split(text, "\n")
	type word struct {
		text string
		line int
	}
	var all []word
	for i, line := range lines {
		for _, w := range lyricWords(line) {
			all = append(all, word{w, i})
		}
	}
	wanted := make(map[string]int, len(words))
	for _, w := range words {
		wanted[w]++
	}

	best, first, last := 0, 0, 0
	// The words as given, then a little wider to allow for words in between.
	for _, width := range []int{len(words), len(words) + 4} {
		for start := range all {
			if wanted[all[start].text] == 0 {
				continue
			}
			window := all[start:min(start+width, len(all))]
			found, ordered, end := 0, 0, start
			used := make(map[string]int, len(words))
			for i, w := range window {
				if used[w.text] < wanted[w.text] {
					used[w.text]++
					found++
					end = start + i
				}
				if i < len(words) && w.text == words[i] {
					ordered++
				}
			}
			if score := found*2*lyricsFindMaxWords + ordered; score > best {
				best, first, last = score, all[start].line, all[end].line
			}
		}
	}
	if best == 0 {
		return "", 0
	}
	kept := make([]string, 0, last-first+1)
	for _, line := range lines[first : last+1] {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n"), best
}

// indexStoredLyrics makes lyrics from before the text index searchable.
func indexStoredLyrics(ctx context.Context, lyricsDB *sql.DB, logger *slog.Logger) {
	started := time.Now()
	for {
		count, err := db.BackfillLyricsText(ctx, lyricsDB)
		if count > 0 {
			logger.Info("indexed stored lyrics for text search", "rows", count, "duration", time.Since(started).Round(time.Millisecond), "finished", err == nil)
		}
		if err == nil || ctx.Err() != nil {
			return
		}
		// Most likely another process holds the database.
		logger.Warn("index stored lyrics", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}
