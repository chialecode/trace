package library

import (
	"testing"
	"time"
)

func TestDouyinOriginalShouldRetryRules(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	atStr := base.Format(time.RFC3339)

	// Nil or non-unavailable -> never retry via this helper.
	if DouyinOriginalShouldRetry(nil, base) {
		t.Fatal("nil DouyinVideoInfo must return false")
	}
	if DouyinOriginalShouldRetry(&DouyinVideoInfo{OriginalState: ""}, base) {
		t.Fatal("empty OriginalState must return false")
	}

	// Permanent preflight_not_better -> NEVER retry even after 1 year.
	if DouyinOriginalShouldRetry(&DouyinVideoInfo{
		OriginalState:       "unavailable",
		OriginalStateReason: DouyinOriginalReasonPreflightNotBetter,
		OriginalStateAt:     atStr,
		OriginalRetryCount:  0,
	}, base.Add(365*24*time.Hour)) {
		t.Fatal("preflight_not_better must never retry")
	}

	// Legacy unknown (reason == "") -> release ONCE when retryCount == 0, never when retryCount > 0.
	if !DouyinOriginalShouldRetry(&DouyinVideoInfo{
		OriginalState:      "unavailable",
		OriginalRetryCount: 0,
	}, base) {
		t.Fatal("legacy unknown OriginalState=unavailable (retryCount=0) must release once")
	}
	if DouyinOriginalShouldRetry(&DouyinVideoInfo{
		OriginalState:      "unavailable",
		OriginalRetryCount: 1,
	}, base.Add(365*24*time.Hour)) {
		t.Fatal("legacy unknown OriginalState=unavailable with retryCount>0 must not repeat")
	}

	// Retryable reasons: http_403, http_404, schema -> 7d (retry 1) -> 30d (retry 2) -> cap at 3.
	for _, reason := range []string{
		DouyinOriginalReasonHTTP403,
		DouyinOriginalReasonHTTP404,
		DouyinOriginalReasonSchema,
	} {
		// Retry count 1 -> 7 day backoff.
		info1 := &DouyinVideoInfo{
			OriginalState:       "unavailable",
			OriginalStateReason: reason,
			OriginalStateAt:     atStr,
			OriginalRetryCount:  1,
		}
		if DouyinOriginalShouldRetry(info1, base.Add(6*24*time.Hour+23*time.Hour)) {
			t.Fatalf("%s retryCount=1 must wait full 7d", reason)
		}
		if !DouyinOriginalShouldRetry(info1, base.Add(7*24*time.Hour)) {
			t.Fatalf("%s retryCount=1 must be due at 7d", reason)
		}

		// Retry count 2 -> 30 day backoff.
		info2 := &DouyinVideoInfo{
			OriginalState:       "unavailable",
			OriginalStateReason: reason,
			OriginalStateAt:     atStr,
			OriginalRetryCount:  2,
		}
		if DouyinOriginalShouldRetry(info2, base.Add(29*24*time.Hour+23*time.Hour)) {
			t.Fatalf("%s retryCount=2 must wait full 30d", reason)
		}
		if !DouyinOriginalShouldRetry(info2, base.Add(30*24*time.Hour)) {
			t.Fatalf("%s retryCount=2 must be due at 30d", reason)
		}

		// Retry count 3 -> hard cap reached, stop retrying forever.
		info3 := &DouyinVideoInfo{
			OriginalState:       "unavailable",
			OriginalStateReason: reason,
			OriginalStateAt:     atStr,
			OriginalRetryCount:  RecheckRetryMaxCount,
		}
		if DouyinOriginalShouldRetry(info3, base.Add(365*24*time.Hour)) {
			t.Fatalf("%s retryCount=%d must hit hard cap and stop", reason, RecheckRetryMaxCount)
		}

		// Missing timestamp while under cap -> allowed so next attempt stamps valid time.
		infoNoAt := &DouyinVideoInfo{
			OriginalState:       "unavailable",
			OriginalStateReason: reason,
			OriginalRetryCount:  1,
		}
		if !DouyinOriginalShouldRetry(infoNoAt, base) {
			t.Fatalf("%s missing timestamp under cap should allow retry", reason)
		}
	}

	// Unrecognized non-empty reason -> fail-safe false.
	if DouyinOriginalShouldRetry(&DouyinVideoInfo{
		OriginalState:       "unavailable",
		OriginalStateReason: "future_reason",
		OriginalStateAt:     atStr,
		OriginalRetryCount:  0,
	}, base.Add(365*24*time.Hour)) {
		t.Fatal("unrecognized OriginalStateReason must return false")
	}
}

func TestWeiboCheckedShouldRetryRules(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	atStr := base.Format(time.RFC3339)

	// verified_ceiling -> permanent, never retry.
	if WeiboCheckedShouldRetry(WeiboCheckedReasonVerifiedCeiling, atStr, 0, base.Add(365*24*time.Hour)) {
		t.Fatal("verified_ceiling must never retry")
	}
	if WeiboCheckedShouldRetry(WeiboCheckedReasonVerifiedCeiling, "", 0, base.Add(365*24*time.Hour)) {
		t.Fatal("verified_ceiling without timestamp must still never retry")
	}

	// Legacy unknown (reason == "") -> release ONCE when retryCount == 0.
	if !WeiboCheckedShouldRetry("", "", 0, base) {
		t.Fatal("legacy unknown checked ceiling (retryCount=0) must release once")
	}
	if WeiboCheckedShouldRetry("", "", 1, base.Add(365*24*time.Hour)) {
		t.Fatal("legacy unknown checked ceiling with retryCount>0 must not repeat")
	}

	// fetch_failed -> 7d (retryCount 1) -> 30d (retryCount 2) -> stop at 3.
	if WeiboCheckedShouldRetry(WeiboCheckedReasonFetchFailed, atStr, 1, base.Add(6*24*time.Hour+23*time.Hour)) {
		t.Fatal("fetch_failed retryCount=1 must wait full 7d")
	}
	if !WeiboCheckedShouldRetry(WeiboCheckedReasonFetchFailed, atStr, 1, base.Add(7*24*time.Hour)) {
		t.Fatal("fetch_failed retryCount=1 must be due at 7d")
	}
	if WeiboCheckedShouldRetry(WeiboCheckedReasonFetchFailed, atStr, 2, base.Add(29*24*time.Hour+23*time.Hour)) {
		t.Fatal("fetch_failed retryCount=2 must wait full 30d")
	}
	if !WeiboCheckedShouldRetry(WeiboCheckedReasonFetchFailed, atStr, 2, base.Add(30*24*time.Hour)) {
		t.Fatal("fetch_failed retryCount=2 must be due at 30d")
	}
	if WeiboCheckedShouldRetry(WeiboCheckedReasonFetchFailed, atStr, RecheckRetryMaxCount, base.Add(365*24*time.Hour)) {
		t.Fatalf("fetch_failed retryCount=%d must hit hard cap and stop", RecheckRetryMaxCount)
	}
	if !WeiboCheckedShouldRetry(WeiboCheckedReasonFetchFailed, "", 1, base) {
		t.Fatal("fetch_failed with empty CheckedAt under cap should allow retry")
	}
	if WeiboCheckedShouldRetry("unknown_future_reason", atStr, 0, base.Add(365*24*time.Hour)) {
		t.Fatal("unrecognized CheckedReason must return false")
	}
}

func TestRecheckRetryFieldsSanitizeMergePortableAndArchiveRoundTrip(t *testing.T) {
	t.Parallel()
	t1 := "2026-11-01T10:00:00Z"
	t2 := "2026-11-10T10:00:00Z"

	// 1. Poisoned inputs are strictly scrubbed and keep item.json v1.
	poisoned := ItemMetadata{
		Version: 1,
		ID:      "dynamic:5099900000000299",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		DouyinVideo: &DouyinVideoInfo{
			File:                "video.mp4",
			OriginalState:       "unavailable",
			OriginalStateReason: "https://evil.example/?a_bogus=leak",
			OriginalStateAt:     "https://evil.example/?sessdata=bad",
			OriginalRetryCount:  -3,
			CheckedWidth:        1920,
			CheckedHeight:       1080,
			CheckedReason:       "bad_reason?token=secret",
			CheckedAt:           "not-a-timestamp",
			CheckedRetryCount:   -2,
		},
		NotePages: []NotePageRecord{
			{
				Index:             1,
				Kind:              "image",
				Image:             "images/01.jpg",
				CheckedWidth:      0, // No ceiling -> reason/at/count must be cleared!
				CheckedHeight:     0,
				CheckedReason:     WeiboCheckedReasonFetchFailed,
				CheckedAt:         t1,
				CheckedRetryCount: 2,
			},
			{
				Index:             2,
				Kind:              "image",
				Image:             "images/02.jpg",
				CheckedWidth:      1080,
				CheckedHeight:     1920,
				CheckedReason:     " VERIFIED_CEILING ",
				CheckedAt:         t1,
				CheckedRetryCount: 4, // verified_ceiling clamps retryCount to 0!
			},
		},
	}
	SanitizeItemMetadata(&poisoned)
	if poisoned.DouyinVideo.OriginalStateReason != "" || poisoned.DouyinVideo.OriginalStateAt != "" || poisoned.DouyinVideo.OriginalRetryCount != 0 {
		t.Fatalf("poisoned Douyin OriginalState fields not scrubbed: %+v", poisoned.DouyinVideo)
	}
	if poisoned.DouyinVideo.CheckedReason != "" || poisoned.DouyinVideo.CheckedAt != "" || poisoned.DouyinVideo.CheckedRetryCount != 0 {
		t.Fatalf("poisoned DouyinVideo Checked* fields not scrubbed: %+v", poisoned.DouyinVideo)
	}
	if poisoned.NotePages[0].CheckedReason != "" || poisoned.NotePages[0].CheckedAt != "" || poisoned.NotePages[0].CheckedRetryCount != 0 {
		t.Fatalf("orphan NotePages[0] Checked* meta should be cleared when no ceiling dims: %+v", poisoned.NotePages[0])
	}
	if poisoned.NotePages[1].CheckedReason != WeiboCheckedReasonVerifiedCeiling || poisoned.NotePages[1].CheckedAt != t1 || poisoned.NotePages[1].CheckedRetryCount != 0 {
		t.Fatalf("NotePages[1] verified_ceiling normalization mismatch: %+v", poisoned.NotePages[1])
	}

	// 2. MergeItemMetadata + PortableManifest + cloneArchiveMetadata preserve and dominate permanent reasons.
	local := ItemMetadata{
		Version: 1,
		ID:      "dynamic:7699900000000299",
		Site:    "douyin",
		Kind:    "dynamic",
		Status:  "complete",
		DouyinVideo: &DouyinVideoInfo{
			File:                "video.mp4",
			OriginalState:       "unavailable",
			OriginalStateReason: DouyinOriginalReasonHTTP403,
			OriginalStateAt:     t1,
			OriginalRetryCount:  1,
			CheckedBitrate:      8000000,
			CheckedReason:       WeiboCheckedReasonFetchFailed,
			CheckedAt:           t1,
			CheckedRetryCount:   1,
		},
		NotePages: []NotePageRecord{{
			Index:             1,
			Kind:              "image",
			Image:             "images/01.jpg",
			CheckedWidth:      1080,
			CheckedHeight:     1920,
			CheckedReason:     WeiboCheckedReasonFetchFailed,
			CheckedAt:         t1,
			CheckedRetryCount: 1,
			VideoInfo: &DouyinVideoInfo{
				File:                "images/01_live.mp4",
				OriginalState:       "unavailable",
				OriginalStateReason: DouyinOriginalReasonHTTP404,
				OriginalStateAt:     t1,
				OriginalRetryCount:  1,
			},
		}},
	}
	imported := ItemMetadata{
		Version: 1,
		ID:      local.ID,
		Site:    "douyin",
		Kind:    "dynamic",
		Status:  "complete",
		DouyinVideo: &DouyinVideoInfo{
			File:                "video.mp4",
			OriginalState:       "unavailable",
			OriginalStateReason: DouyinOriginalReasonPreflightNotBetter,
			OriginalStateAt:     t2,
			CheckedBitrate:      8000000,
			CheckedReason:       WeiboCheckedReasonVerifiedCeiling,
			CheckedAt:           t2,
		},
		NotePages: []NotePageRecord{{
			Index:             1,
			Kind:              "image",
			Image:             "images/01.jpg",
			CheckedWidth:      1080,
			CheckedHeight:     1920,
			CheckedReason:     WeiboCheckedReasonFetchFailed,
			CheckedAt:         t2,
			CheckedRetryCount: 2,
			VideoInfo: &DouyinVideoInfo{
				File:                "images/01_live.mp4",
				OriginalState:       "unavailable",
				OriginalStateReason: DouyinOriginalReasonSchema,
				OriginalStateAt:     t2,
				OriginalRetryCount:  2,
			},
		}},
	}

	merged, _ := MergeItemMetadata(local, imported, MergeKeepLocal, nil)
	if merged.DouyinVideo.OriginalStateReason != DouyinOriginalReasonPreflightNotBetter ||
		merged.DouyinVideo.OriginalStateAt != t2 ||
		merged.DouyinVideo.OriginalRetryCount != 0 {
		t.Fatalf("preflight_not_better must dominate retryable original reason on merge: %+v", merged.DouyinVideo)
	}
	if merged.DouyinVideo.CheckedReason != WeiboCheckedReasonVerifiedCeiling ||
		merged.DouyinVideo.CheckedAt != t2 ||
		merged.DouyinVideo.CheckedRetryCount != 0 {
		t.Fatalf("verified_ceiling must dominate fetch_failed on merge: %+v", merged.DouyinVideo)
	}
	if merged.NotePages[0].CheckedReason != WeiboCheckedReasonFetchFailed ||
		merged.NotePages[0].CheckedAt != t2 ||
		merged.NotePages[0].CheckedRetryCount != 2 {
		t.Fatalf("NotePages[0] fetch_failed merge mismatch: %+v", merged.NotePages[0])
	}
	if merged.NotePages[0].VideoInfo.OriginalStateReason != DouyinOriginalReasonSchema ||
		merged.NotePages[0].VideoInfo.OriginalStateAt != t2 ||
		merged.NotePages[0].VideoInfo.OriginalRetryCount != 2 {
		t.Fatalf("NotePages[0].VideoInfo retryable merge mismatch: %+v", merged.NotePages[0].VideoInfo)
	}

	raw, err := PortableManifest(merged)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	reparsed, err := ParseItemMetadata(raw)
	if err != nil {
		t.Fatalf("ParseItemMetadata: %v", err)
	}
	if reparsed.Version != 1 ||
		reparsed.DouyinVideo.OriginalStateReason != DouyinOriginalReasonPreflightNotBetter ||
		reparsed.DouyinVideo.OriginalStateAt != t2 ||
		reparsed.DouyinVideo.CheckedReason != WeiboCheckedReasonVerifiedCeiling ||
		reparsed.DouyinVideo.CheckedAt != t2 ||
		reparsed.NotePages[0].CheckedReason != WeiboCheckedReasonFetchFailed ||
		reparsed.NotePages[0].CheckedRetryCount != 2 ||
		reparsed.NotePages[0].VideoInfo.OriginalStateReason != DouyinOriginalReasonSchema ||
		reparsed.NotePages[0].VideoInfo.OriginalRetryCount != 2 {
		t.Fatalf("PortableManifest round-trip lost retry fields: dv=%+v np=%+v vi=%+v",
			reparsed.DouyinVideo, reparsed.NotePages[0], reparsed.NotePages[0].VideoInfo)
	}

	archived := cloneArchiveMetadata(reparsed)
	if archived.DouyinVideo.OriginalStateReason != DouyinOriginalReasonPreflightNotBetter ||
		archived.NotePages[0].CheckedReason != WeiboCheckedReasonFetchFailed ||
		archived.NotePages[0].CheckedRetryCount != 2 ||
		archived.NotePages[0].VideoInfo.OriginalStateReason != DouyinOriginalReasonSchema {
		t.Fatalf("cloneArchiveMetadata lost retry fields: dv=%+v np=%+v", archived.DouyinVideo, archived.NotePages[0])
	}
}
