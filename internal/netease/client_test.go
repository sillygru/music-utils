package netease

import "testing"

func TestCleanDropsCreditsAndRepairsStamps(t *testing.T) {
	lrc, n := Clean("[by:someone]\n[00:00.00-1] 作词 : 方文山\n[00:01.00] 作曲：周杰伦\n[00:12.34-1]line one\n[00:15.00]line two\n[00:20.00]\n")
	if n != 2 {
		t.Fatalf("lines = %d, lrc = %q", n, lrc)
	}
	if lrc != "[00:12.34]line one\n[00:15.00]line two\n" {
		t.Errorf("lrc = %q", lrc)
	}
}
