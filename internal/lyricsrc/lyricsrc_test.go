package lyricsrc

import (
	"errors"
	"strings"
	"testing"
)

func TestFromTTMLSkipsTranslationSpans(t *testing.T) {
	doc := `<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttm="http://www.w3.org/ns/ttml#metadata"><body><div>` +
		`<p begin="00:18.809" end="00:22.008"><span begin="00:18.809" end="00:19.041">We're</span> <span begin="00:19.041" end="00:22.008">here</span>` +
		`<span ttm:role="x-translation" xml:lang="zh-CN">我们在这里</span></p></div></body></tt>`
	result, err := FromTTML(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(result.SyncedLyrics) != "[00:18.81]We're here" || result.PlainLyrics != "We're here" {
		t.Errorf("synced = %q plain = %q", result.SyncedLyrics, result.PlainLyrics)
	}
	if !result.WordSynced {
		t.Error("want word sync")
	}
}

func TestNotFoundWrapsCommonSentinel(t *testing.T) {
	if !errors.Is(NotFound("x"), ErrNotFound) {
		t.Fatal("provider sentinel must match ErrNotFound")
	}
}

func TestRankPrefersExactTitleThenDuration(t *testing.T) {
	q := Query{Track: "Never Gonna Give You Up", Artist: "Rick Astley", Duration: 213}
	ranked := Rank(q, []Candidate[string]{
		{Title: "Never Gonna Give You Up (2022 Remaster)", Artist: "Rick Astley", Duration: 213, Value: "remaster"},
		{Title: "Never Gonna Give You Up", Artist: "Rick Astley", Duration: 216, Value: "original"},
		{Title: "Never Gonna Give You Up", Artist: "Cover Band", Duration: 213, Value: "cover"},
		{Title: "Never Gonna Give You Up", Artist: "Rick Astley", Duration: 300, Value: "extended"},
	}, 5)
	if len(ranked) != 2 || ranked[0].Value != "original" || ranked[1].Value != "remaster" {
		t.Fatalf("ranked = %+v", ranked)
	}
}
