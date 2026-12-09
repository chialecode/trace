package subscription

import "testing"

func TestNormalizeDynamicTypeAndAutoCacheExclusionForLiveRcmd(t *testing.T) {
	t.Parallel()
	if got := normalizeDynamicType("DYNAMIC_TYPE_LIVE_RCMD"); got != "live_rcmd" {
		t.Fatalf("normalizeDynamicType(DYNAMIC_TYPE_LIVE_RCMD) = %q, want live_rcmd", got)
	}
	if got := normalizeDynamicType(" dynamic_type_live_rcmd "); got != "live_rcmd" {
		t.Fatalf("normalizeDynamicType(padded live_rcmd) = %q, want live_rcmd", got)
	}
	if got := normalizeDynamicType("DYNAMIC_TYPE_LIVE"); got != "live" {
		t.Fatalf("normalizeDynamicType(DYNAMIC_TYPE_LIVE) = %q, want live", got)
	}

	// Even with full_archive (all content auto-cache tags enabled), LIVE_RCMD stays excluded.
	allContentTypes := map[string]bool{
		"video":   true,
		"draw":    true,
		"word":    true,
		"forward": true,
	}
	if matchesAutoCacheRule("bilibili", normalizeDynamicType("DYNAMIC_TYPE_LIVE_RCMD"), `{"type":"DYNAMIC_TYPE_LIVE_RCMD"}`, allContentTypes) {
		t.Fatal("DYNAMIC_TYPE_LIVE_RCMD must stay excluded from auto-cache rules")
	}
	if matchesAutoCacheRule("bilibili", normalizeDynamicType("DYNAMIC_TYPE_LIVE"), `{"type":"DYNAMIC_TYPE_LIVE"}`, allContentTypes) {
		t.Fatal("DYNAMIC_TYPE_LIVE must stay excluded from auto-cache content tags")
	}
}
