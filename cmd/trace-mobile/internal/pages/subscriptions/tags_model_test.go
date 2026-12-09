package subscriptions

import (
	"slices"
	"testing"
)

func TestMobileTrackingPresetsAndAutoCacheDependencyWarning(t *testing.T) {
	t.Parallel()
	full := applyMobilePreset(presetFullArchive)
	if len(full) != 7 || !hasMobileTag(full, tagAutoRecord) {
		t.Fatalf("full_archive must include all 7 atomic tags (incl. auto_record), got %v", full)
	}
	if presetID := matchMobileTrackingPreset(full); presetID != presetFullArchive {
		t.Fatalf("matchMobileTrackingPreset(full) = %q, want %q", presetID, presetFullArchive)
	}
	if hasAutoCacheWithoutScheduledCheck(full) {
		t.Fatal("full_archive has scheduled_check, must not warn")
	}

	// Legacy 6-tag full archive without auto_record classifies as custom.
	noLive := toggleMobileTag(full, tagAutoRecord)
	if presetID := matchMobileTrackingPreset(noLive); presetID != presetCustom {
		t.Fatalf("expected 6-tag without auto_record to match custom, got %q", presetID)
	}

	// Removing scheduled_check while auto-cache tags remain triggers gentle dependency warning.
	noSched := toggleMobileTag(full, tagScheduledCheck)
	if !hasAutoCacheWithoutScheduledCheck(noSched) {
		t.Fatal("expected gentle dependency warning when auto-cache is on without scheduled_check")
	}
	if presetID := matchMobileTrackingPreset(noSched); presetID != presetCustom {
		t.Fatalf("expected custom without scheduled_check, got %q", presetID)
	}

	// Switching to 仅手动 clears all 7 tags (including auto_record) and clears warning.
	manual := applyMobilePreset(presetManual)
	if len(manual) != 0 || hasAutoCacheWithoutScheduledCheck(manual) {
		t.Fatalf("expected empty tags for manual, got %v", manual)
	}
	follow := applyMobilePreset(presetFollowCache)
	wantFollow := []string{tagScheduledCheck, tagCacheVideo, tagCacheDraw}
	if !slices.Equal(follow, wantFollow) {
		t.Fatalf("follow_cache tags = %v, want %v", follow, wantFollow)
	}
	// follow_cache + auto_record is custom.
	followLive := toggleMobileTag(follow, tagAutoRecord)
	if presetID := matchMobileTrackingPreset(followLive); presetID != presetCustom {
		t.Fatalf("follow_cache + auto_record = %q, want custom", presetID)
	}
}
