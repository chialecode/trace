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

	// Legacy 6-tag full archive without auto_record matches works archive.
	noLive := toggleMobileTag(full, tagAutoRecord)
	if presetID := matchMobileTrackingPreset(noLive); presetID != presetWorksArchive {
		t.Fatalf("expected 6-tag without auto_record to match works archive, got %q", presetID)
	}

	// Removing scheduled_check while auto-cache tags remain triggers gentle dependency warning.
	noSched := toggleMobileTag(full, tagScheduledCheck)
	if !hasAutoCacheWithoutScheduledCheck(noSched) {
		t.Fatal("expected gentle dependency warning when auto-cache is on without scheduled_check")
	}
	if presetID := matchMobileTrackingPreset(noSched); presetID != presetCustom {
		t.Fatalf("expected custom without scheduled_check, got %q", presetID)
	}

	if !slices.Equal(applyMobilePreset(presetLiveOnly), []string{tagScheduledCheck, tagAutoRecord}) || !slices.Equal(applyMobilePreset(presetRecordOnly), []string{tagScheduledCheck}) {
		t.Fatal("incorrect scheduling defaults")
	}
}
