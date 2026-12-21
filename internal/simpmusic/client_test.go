package simpmusic

import (
	"strings"
	"testing"
)

func TestEnhancedLRCWinsOverTranslatedSyncedLyrics(t *testing.T) {
	r := row{
		SyncedLyrics:   "[00:18.64] Uns beiden ist die Liebe nicht fremd\n",
		RichSyncLyrics: "[offset:-0.19]\n[00:18.59] <00:18.59> We're <00:18.81>   <00:18.86> no <00:18.95>   <00:19.01> strangers <00:19.73>\n",
	}
	result := convert(r)
	if result == nil || !result.WordSynced {
		t.Fatalf("want word-synced result, got %+v", result)
	}
	if !strings.HasPrefix(result.SyncedLyrics, "[00:18.59]We're no strangers") {
		t.Errorf("synced = %q", result.SyncedLyrics)
	}
	if !strings.Contains(result.TTML, `<span begin="18.860" end="18.950">no</span>`) {
		t.Errorf("ttml = %q", result.TTML)
	}
}

func TestRichJSONMilliseconds(t *testing.T) {
	lines := parseRich(`[{"ts":12000,"te":14000,"l":[{"c":"Hello","o":0},{"c":"world","o":1000}],"x":"Hello world"}]`)
	if len(lines) != 1 || len(lines[0].Words) != 2 {
		t.Fatalf("lines = %+v", lines)
	}
	if lines[0].Start != 12 || lines[0].Words[1].Start != 13 || lines[0].Words[1].End != 14 {
		t.Errorf("timing = %+v", lines[0])
	}
}

func TestSelectRowsByDurationThenVote(t *testing.T) {
	rows := selectRows([]row{
		{SongTitle: "far", DurationSeconds: 260, Vote: 99},
		{SongTitle: "low", DurationSeconds: 214, Vote: 1},
		{SongTitle: "high", DurationSeconds: 214, Vote: 5},
	}, 213)
	if len(rows) != 2 || rows[0].SongTitle != "high" {
		t.Fatalf("rows = %+v", rows)
	}
}
