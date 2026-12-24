package ttml

import (
	"reflect"
	"testing"
)

func TestParseLRC(t *testing.T) {
	got := ParseLRC("[ti:Song]\n[00:01.5]<00:01.50>one <00:02.00>two\n[00:03.00]\n[00:10.250][00:05.00]{bg}again\nuntimed\n[01:00]end")
	want := []Line{
		{Start: 1.5, End: 3, Text: "one two"},
		{Start: 5, End: 10.25, Text: "again"},
		{Start: 10.25, End: 60, Text: "again"},
		{Start: 60, End: 65, Text: "end"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}
