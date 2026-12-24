package metadata

import (
	"errors"
	"testing"

	"github.com/sillygru/music-utils/internal/upstream"
)

func TestAlbumMatch(t *testing.T) {
	exact := albumMatch("OK Computer", "Radiohead", "radiohead", "ok computer")
	edition := albumMatch("OK Computer (Collector's Edition)", "Radiohead", "Radiohead", "OK Computer")
	if exact <= edition || edition == 0 {
		t.Errorf("exact %d should beat edition %d, which should still match", exact, edition)
	}
	for name, score := range map[string]int{
		"other artist":           albumMatch("OK Computer", "Tribute Band", "Radiohead", "OK Computer"),
		"longer title":           albumMatch("Love Songs", "Band", "Band", "Love"),
		"edition without artist": albumMatch("Love (Live)", "Band", "", "Love"),
		"same title":             albumMatch("Love", "Band", "Band", "Love (Live)"),
	} {
		if score != 0 {
			t.Errorf("%s scored %d, want 0", name, score)
		}
	}
}

func TestNormalizeISRC(t *testing.T) {
	if got, ok := NormalizeISRC("gb-aye-92-00070"); !ok || got != "GBAYE9200070" {
		t.Errorf("got %q %v", got, ok)
	}
	for _, bad := range []string{"", "GBAYE920007", "1BAYE9200070", "GBAYE92000700"} {
		if _, ok := NormalizeISRC(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Deezer reports failures with HTTP 200; a spent quota must not be remembered
// as a missing song.
func TestDeezerError(t *testing.T) {
	if err := deezerError([]byte(`{"error":{"type":"Exception","message":"Quota limit exceeded","code":4}}`)); !upstream.IsRateLimited(err) {
		t.Errorf("quota = %v", err)
	}
	if err := deezerError([]byte(`{"error":{"type":"DataException","message":"no data","code":800}}`)); !errors.Is(err, ErrNotFound) {
		t.Errorf("no data = %v", err)
	}
	if err := deezerError([]byte(`{"data":[]}`)); err != nil {
		t.Errorf("success = %v", err)
	}
}
