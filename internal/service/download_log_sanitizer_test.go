package service

import (
	"strings"
	"testing"
)

func TestDownloadFailureLogPassesBackendSanitizerAndRedactsQuery(t *testing.T) {
	t.Parallel()
	b := &Backend{}

	// Standard download failure diagnostic line must survive Backend.sanitizeLogLine
	// intact (no accidental secretKeyNamesPattern hits that would turn it into [REDACTED_LOG_LINE]).
	line := "download segment fail: site=bilibili task=dl-001 file=.trace-P01.video-120-7.m4s host=blocked-edge.example.net origin_host=upos-sz-mirrorhw.bilivideo.com offset=0 attempt=1 kind=blocked http=302 cause=bilibili [blocked]: 媒体域名不在允许列表中: blocked-edge.example.net"
	got := b.sanitizeLogLine(line)
	if got != line {
		t.Fatalf("sanitizeLogLine unexpectedly modified/redacted safe download diagnostic:\ngot:  %q\nwant: %q", got, line)
	}

	// Codec fallback info line must also pass untouched.
	fbLine := "download codec fallback: site=bilibili task=dl-001 page=P01 qn=120 from_codec=7 to_codec=13"
	if gotFB := b.sanitizeLogLine(fbLine); gotFB != fbLine {
		t.Fatalf("sanitizeLogLine unexpectedly modified safe codec fallback log: %q", gotFB)
	}

	// Any line accidentally containing a signed URL query must still be redacted.
	leaked := "download segment fail: site=bilibili cause=https://upos-sz-mirrorhw.bilivideo.com/v.m4s?upsig=secret123"
	if gotLeaked := b.sanitizeLogLine(leaked); !strings.Contains(gotLeaked, "REDACTED_LOG_LINE") {
		t.Fatalf("expected leaked signed URL line redacted, got: %q", gotLeaked)
	}
}
