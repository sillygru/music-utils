package httpserver

import (
	"fmt"
	"math"
	"mime"
	"net/http"
	"strings"
	"unicode"

	"github.com/sillygru/music-utils/internal/ttml"
)

// lyricsFormat is what /api/lyrics/get answers with. Everything but lyricsJSON
// is a file download, and its value is the file extension.
type lyricsFormat string

const (
	lyricsJSON lyricsFormat = "json"
	lyricsLRC  lyricsFormat = "lrc"
	lyricsSRT  lyricsFormat = "srt"
	lyricsTTML lyricsFormat = "ttml"
	lyricsTXT  lyricsFormat = "txt"
)

var lyricsContentTypes = map[lyricsFormat]string{
	lyricsLRC:  "text/plain; charset=utf-8",
	lyricsSRT:  "application/x-subrip; charset=utf-8",
	lyricsTTML: "application/ttml+xml; charset=utf-8",
	lyricsTXT:  "text/plain; charset=utf-8",
}

func parseLyricsFormat(value string) (lyricsFormat, bool) {
	format := lyricsFormat(strings.ToLower(strings.TrimSpace(value)))
	if format == "" || format == lyricsJSON {
		return lyricsJSON, true
	}
	_, ok := lyricsContentTypes[format]
	return format, ok
}

// writeLyrics answers with response in the requested format, or with a 404
// when the lyrics that were found cannot be expressed in it.
func writeLyrics(w http.ResponseWriter, r *http.Request, format lyricsFormat, response lyricsResponse) {
	if format == lyricsJSON {
		writeJSON(w, http.StatusOK, response)
		return
	}
	body := renderLyrics(format, response)
	if body == "" {
		message := "Only untimed lyrics found so far, use format=txt or check again in a few minutes"
		if response.Instrumental {
			message = "Track is instrumental"
		}
		setOutcome(r, "miss")
		writeJSON(w, http.StatusNotFound, apiError{Code: http.StatusNotFound, Message: message})
		return
	}
	header := w.Header()
	header.Set("Content-Type", lyricsContentTypes[format])
	header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": lyricsFilename(format, response)}))
	header.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// renderLyrics returns "" when response lacks what format needs.
func renderLyrics(format lyricsFormat, response lyricsResponse) string {
	synced := strings.TrimSpace(ttml.CleanSyncedLyrics(response.SyncedLyrics))
	switch format {
	case lyricsTXT:
		plain := strings.TrimSpace(response.PlainLyrics)
		if plain == "" {
			plain = ttml.ExtractPlainFromLRC(synced)
		}
		if plain == "" {
			return ""
		}
		return plain + "\n"
	case lyricsLRC:
		if synced == "" {
			return ""
		}
		return lrcHeader(response, synced) + synced + "\n"
	}
	lines := timedLines(response, synced)
	if len(lines) == 0 {
		return ""
	}
	if format == lyricsTTML {
		return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + ttml.Build(lines) + "\n"
	}
	return renderSRT(lines)
}

// timedLines prefers the word-timed payload, which also knows when each line
// ends, and otherwise derives lines from LRC.
func timedLines(response lyricsResponse, synced string) []ttml.Line {
	if response.RichSync != nil {
		if rich, ok := response.RichSync.Content.(compactRichSync); ok && len(rich.Lines) > 0 {
			lines := make([]ttml.Line, 0, len(rich.Lines))
			for _, line := range rich.Lines {
				converted := ttml.Line{Start: line.Begin, End: line.End, Text: strings.TrimSpace(line.Text)}
				for _, word := range line.Words {
					converted.Words = append(converted.Words, ttml.Word{Start: word.Begin, End: word.End, Text: word.Text})
				}
				if converted.Text != "" || len(converted.Words) > 0 {
					lines = append(lines, converted)
				}
			}
			return lines
		}
	}
	return ttml.ParseLRC(synced)
}

// lrcHeader names the song, unless the lyrics already start with such tags.
func lrcHeader(response lyricsResponse, synced string) string {
	if strings.Contains(synced, "[ti:") {
		return ""
	}
	var b strings.Builder
	for _, tag := range [][2]string{{"ti", response.TrackName}, {"ar", response.ArtistName}, {"al", response.AlbumName}} {
		if value := strings.Join(strings.Fields(tag[1]), " "); value != "" {
			fmt.Fprintf(&b, "[%s:%s]\n", tag[0], value)
		}
	}
	return b.String()
}

func renderSRT(lines []ttml.Line) string {
	var b strings.Builder
	for i, line := range lines {
		text := line.Text
		if text == "" {
			words := make([]string, len(line.Words))
			for j, word := range line.Words {
				words[j] = strings.TrimSpace(word.Text)
			}
			text = strings.Join(words, " ")
		}
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, srtTime(line.Start), srtTime(max(line.End, line.Start)), text)
	}
	return b.String()
}

func srtTime(seconds float64) string {
	ms := int64(math.Round(max(seconds, 0) * 1000))
	return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

// lyricsFilename is "Artist - Title.ext" without the characters that file
// systems or headers treat specially.
func lyricsFilename(format lyricsFormat, response lyricsResponse) string {
	name := strings.Join(nonEmpty(response.ArtistName, response.TrackName), " - ")
	name = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || strings.ContainsRune(`/\:*?"<>|`, c) {
			return '_'
		}
		return c
	}, name)
	if runes := []rune(name); len(runes) > 150 {
		name = string(runes[:150])
	}
	return firstNonEmpty(strings.Trim(name, " ."), "lyrics") + "." + string(format)
}
