package limusic

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBackgroundWordsBecomeTheirOwnLine(t *testing.T) {
	var payload response
	if err := json.Unmarshal([]byte(`{"video_id":"dQw4w9WgXcQ","lines":[{"time_ms":128012,"end_time_ms":132005,"text":"Never gonna give (Ooh)","agent":"v1","words":[{"text":"Never ","start_ms":128785,"end_ms":129007},{"text":"gonna ","start_ms":129007,"end_ms":129281},{"text":"give ","start_ms":129281,"end_ms":129507},{"text":"(Ooh)","start_ms":128012,"end_ms":128653,"bg":true}]}]}`), &payload); err != nil {
		t.Fatal(err)
	}
	result, err := convert(payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(result.SyncedLyrics) != "[02:08.01]Never gonna give" {
		t.Errorf("synced = %q", result.SyncedLyrics)
	}
	if !result.WordSynced || !strings.Contains(result.TTML, `ttm:role="x-bg"`) {
		t.Errorf("ttml = %q", result.TTML)
	}
}
