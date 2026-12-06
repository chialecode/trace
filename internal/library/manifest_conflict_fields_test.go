package library

import (
	"reflect"
	"testing"
)

func TestManifestConflictFieldsSanitizeMergeAndPortable(t *testing.T) {
	t.Parallel()
	if CurrentCacheStandardVersion != 2 {
		t.Fatalf("CurrentCacheStandardVersion = %d, want 2", CurrentCacheStandardVersion)
	}

	meta := ItemMetadata{
		Version:              1,
		ID:                   "dynamic:7300000000000000001__v1-1763900000",
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "archived v1",
		PubTs:                1763800000,
		CachedAt:             "2026-11-24T10:00:00Z",
		CacheStandardVersion: CurrentCacheStandardVersion,
		RecheckedAt:          "2026-11-24T12:00:00Z",
		QualityRecheckedAt:   "2026-11-25T10:00:00Z",
		EditTs:               1763850000,
		EditCount:            2,
		RemotePartCount:      3,
		Parts: []VideoPartRecord{
			{Page: 1, CID: 1001, File: "P01.mp4", SubtitleState: "saved", SubtitleIncludesAI: true, ChaptersChecked: true},
		},
		AssetIDs: []string{
			"v0200fg10000abcdefghij",
			"1034:5000000000000020",
			"3_1800000000000000001",
			"https://v3-web.douyinvod.com/video.mp4?x-signature=secret",
			"tos-cn-i-0813/with-slash",
			"..\\escape",
			"sessdata=secret_cookie",
			"video.twimg.com",
		},
		ArchivedOf: "douyin:note:7300000000000000001",
		DouyinVideo: &DouyinVideoInfo{
			MediaID:       "v0200fg10000abcdefghij",
			OriginalState: "unavailable",
			File:          "video.mp4",
		},
		NotePages: []NotePageRecord{
			{
				Index:   1,
				Kind:    "motion",
				MediaID: "005Xabc1gy1clean001",
				Image:   "images/01.jpg",
				Motion:  "images/01_live.mp4",
				VideoInfo: &DouyinVideoInfo{
					MediaID:       "https://weibocdn.com/signed.mp4?ssig=abc",
					OriginalState: "https://evil.example/invalid?sig=1",
					File:          "images/01_live.mp4",
				},
			},
			{
				Index:   2,
				Kind:    "image",
				MediaID: "bad/path?a_bogus=1",
				Image:   "images/02.jpg",
			},
		},
	}

	SanitizeItemMetadata(&meta)

	wantAssets := []string{
		"v0200fg10000abcdefghij",
		"1034:5000000000000020",
		"3_1800000000000000001",
	}
	if !reflect.DeepEqual(meta.AssetIDs, wantAssets) {
		t.Fatalf("AssetIDs = %#v, want %#v", meta.AssetIDs, wantAssets)
	}
	if meta.ArchivedOf != "douyin:dynamic:7300000000000000001" || !meta.IsArchivedSnapshot() {
		t.Fatalf("ArchivedOf = %q, want canonical douyin:dynamic:7300000000000000001", meta.ArchivedOf)
	}
	if meta.DouyinVideo.MediaID != "v0200fg10000abcdefghij" || meta.DouyinVideo.OriginalState != "unavailable" {
		t.Fatalf("DouyinVideo = %+v, want clean ID and OriginalState=unavailable", meta.DouyinVideo)
	}
	if meta.NotePages[0].MediaID != "005Xabc1gy1clean001" {
		t.Fatalf("NotePages[0].MediaID = %q, want clean ID", meta.NotePages[0].MediaID)
	}
	if meta.NotePages[0].VideoInfo.MediaID != "" || meta.NotePages[0].VideoInfo.OriginalState != "" {
		t.Fatalf("NotePages[0].VideoInfo = %+v, want MediaID and invalid OriginalState scrubbed empty", meta.NotePages[0].VideoInfo)
	}
	if meta.RemotePartCount != 3 || !meta.Parts[0].SubtitleIncludesAI || !meta.Parts[0].ChaptersChecked {
		t.Fatalf("expected RemotePartCount=3, SubtitleIncludesAI=true, ChaptersChecked=true, got %d / %v / %v",
			meta.RemotePartCount, meta.Parts[0].SubtitleIncludesAI, meta.Parts[0].ChaptersChecked)
	}
	chapNorm := ItemMetadata{
		Version: 1, ID: "video:BV1chapNorm01", Site: "bilibili", Kind: "video", Status: "complete",
		Parts: []VideoPartRecord{{Page: 1, CID: 1, File: "P01.mp4", Chapters: []VideoChapter{{FromSec: 0, ToSec: 10, Title: "Ch1"}}}},
	}
	SanitizeItemMetadata(&chapNorm)
	if !chapNorm.Parts[0].ChaptersChecked {
		t.Fatal("SanitizeItemMetadata should normalize ChaptersChecked=true when Chapters is non-empty")
	}
	negCheck := meta
	negCheck.RemotePartCount = -5
	SanitizeItemMetadata(&negCheck)
	if negCheck.RemotePartCount != 0 {
		t.Fatalf("negative RemotePartCount not clamped to 0: %d", negCheck.RemotePartCount)
	}
	if meta.NotePages[1].MediaID != "" {
		t.Fatalf("NotePages[1].MediaID = %q, want scrubbed empty", meta.NotePages[1].MediaID)
	}

	// Reject invalid or self-referential ArchivedOf and signed RecheckedAt.
	for _, badArchive := range []string{
		"https://www.bilibili.com/video/BV1xx411c7mD",
		"bilibili:video:../escape",
		"unknown:video:BV1xx411c7mD",
		"not-canonical",
		"douyin:dynamic:7300000000000000001__v1-1763900000", // self reference
	} {
		check := meta
		check.ArchivedOf = badArchive
		check.RecheckedAt = "https://example.com/?sessdata=bad"
		check.QualityRecheckedAt = "https://example.com/?a_bogus=bad"
		SanitizeItemMetadata(&check)
		if check.ArchivedOf != "" {
			t.Fatalf("ArchivedOf(%q) = %q, want empty", badArchive, check.ArchivedOf)
		}
		if check.RecheckedAt != "" {
			t.Fatalf("RecheckedAt with URL was not scrubbed: %q", check.RecheckedAt)
		}
		if check.QualityRecheckedAt != "" {
			t.Fatalf("QualityRecheckedAt with URL was not scrubbed: %q", check.QualityRecheckedAt)
		}
	}

	// MergeKeepLocal supplements missing fields from imported and PortableManifest round-trips cleanly.
	bare := ItemMetadata{
		Version: 1,
		ID:      meta.ID,
		Site:    "douyin",
		Kind:    "dynamic",
		Status:  "complete",
		Parts: []VideoPartRecord{
			{Page: 1, CID: 1001, File: "P01.mp4", SubtitleState: "saved"},
		},
		DouyinVideo: &DouyinVideoInfo{
			File: "video.mp4",
		},
		NotePages: []NotePageRecord{
			{
				Index:     1,
				Kind:      "motion",
				Image:     "images/01.jpg",
				Motion:    "images/01_live.mp4",
				VideoInfo: &DouyinVideoInfo{File: "images/01_live.mp4"},
			},
		},
	}
	meta.NotePages[0].VideoInfo.MediaID = "live_clip_01"
	meta.NotePages[0].VideoInfo.OriginalState = "unavailable"
	merged, _ := MergeItemMetadata(bare, meta, MergeKeepLocal, nil)
	if merged.CacheStandardVersion != CurrentCacheStandardVersion ||
		merged.RecheckedAt != "2026-11-24T12:00:00Z" ||
		merged.QualityRecheckedAt != "2026-11-25T10:00:00Z" ||
		merged.EditTs != 1763850000 ||
		merged.EditCount != 2 ||
		merged.RemotePartCount != 3 ||
		len(merged.Parts) != 1 || !merged.Parts[0].SubtitleIncludesAI || !merged.Parts[0].ChaptersChecked ||
		merged.ArchivedOf != "douyin:dynamic:7300000000000000001" ||
		!reflect.DeepEqual(merged.AssetIDs, wantAssets) ||
		merged.DouyinVideo.MediaID != "v0200fg10000abcdefghij" ||
		merged.DouyinVideo.OriginalState != "unavailable" ||
		merged.NotePages[0].MediaID != "005Xabc1gy1clean001" ||
		merged.NotePages[0].VideoInfo.MediaID != "live_clip_01" ||
		merged.NotePages[0].VideoInfo.OriginalState != "unavailable" {
		t.Fatalf("MergeItemMetadata did not supplement conflict/manifest fields: %+v", merged)
	}

	raw, err := PortableManifest(merged)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	reparsed, err := ParseItemMetadata(raw)
	if err != nil {
		t.Fatalf("ParseItemMetadata(PortableManifest): %v", err)
	}
	if reparsed.CacheStandardVersion != CurrentCacheStandardVersion ||
		reparsed.RecheckedAt != "2026-11-24T12:00:00Z" ||
		reparsed.QualityRecheckedAt != "2026-11-25T10:00:00Z" ||
		reparsed.EditTs != 1763850000 ||
		reparsed.EditCount != 2 ||
		reparsed.RemotePartCount != 3 ||
		len(reparsed.Parts) != 1 || !reparsed.Parts[0].SubtitleIncludesAI || !reparsed.Parts[0].ChaptersChecked ||
		reparsed.ArchivedOf != "douyin:dynamic:7300000000000000001" ||
		!reflect.DeepEqual(reparsed.AssetIDs, wantAssets) ||
		reparsed.DouyinVideo.MediaID != "v0200fg10000abcdefghij" ||
		reparsed.DouyinVideo.OriginalState != "unavailable" ||
		reparsed.NotePages[0].MediaID != "005Xabc1gy1clean001" ||
		reparsed.NotePages[0].VideoInfo.MediaID != "live_clip_01" ||
		reparsed.NotePages[0].VideoInfo.OriginalState != "unavailable" {
		t.Fatalf("PortableManifest round-trip lost fields: %+v", reparsed)
	}

	// Merge keeps the newer QualityRecheckedAt timestamp when both sides carry one.
	older := reparsed
	older.QualityRecheckedAt = "2026-11-25T08:00:00Z"
	newer := reparsed
	newer.QualityRecheckedAt = "2026-11-26T09:00:00Z"
	mergedNewer, _ := MergeItemMetadata(older, newer, MergeKeepLocal, nil)
	if mergedNewer.QualityRecheckedAt != "2026-11-26T09:00:00Z" {
		t.Fatalf("MergeItemMetadata QualityRecheckedAt = %q, want newer 2026-11-26T09:00:00Z", mergedNewer.QualityRecheckedAt)
	}
	clonedArchive := cloneArchiveMetadata(newer)
	if clonedArchive.QualityRecheckedAt != "2026-11-26T09:00:00Z" {
		t.Fatalf("cloneArchiveMetadata lost QualityRecheckedAt: %q", clonedArchive.QualityRecheckedAt)
	}
}

func TestWeiboV6VideoDynamicRangeAndCheckedCeilingSanitizeMergeRoundTrip(t *testing.T) {
	t.Parallel()
	meta := ItemMetadata{
		Version:              1,
		ID:                   "dynamic:5099800000000001",
		Site:                 "weibo",
		Kind:                 "dynamic",
		Status:               "complete",
		CacheStandardVersion: WeiboCacheStandardVersion,
		DouyinVideo: &DouyinVideoInfo{
			MediaID:             "1034:5099800000000001",
			File:                "video.mp4",
			Width:               1920,
			Height:              1080,
			FPS:                 30,
			Bitrate:             2400000,
			DynamicRange:        "hdr10",
			CheckedWidth:        2560,
			CheckedHeight:       1440,
			CheckedTier:         1440,
			CheckedFPS:          60,
			CheckedBitrate:      8000000,
			CheckedDynamicRange: "dolby_vision",
		},
		NotePages: []NotePageRecord{
			{
				Index:         1,
				Kind:          "image",
				Image:         "images/01.jpg",
				Width:         720,
				Height:        1280,
				CheckedWidth:  2048,
				CheckedHeight: 3640,
			},
		},
	}
	// Poisoned values (negative numbers, URLs in DynamicRange) must be scrubbed.
	poisoned := meta
	dvBad := *meta.DouyinVideo
	dvBad.DynamicRange = "https://evil.example/?ssig=leak"
	dvBad.CheckedWidth = -5
	dvBad.CheckedBitrate = -100
	dvBad.CheckedDynamicRange = "unknown-secret"
	poisoned.DouyinVideo = &dvBad
	poisoned.NotePages = []NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", CheckedWidth: -1, CheckedHeight: -2}}
	SanitizeItemMetadata(&poisoned)
	if poisoned.DouyinVideo.DynamicRange != "" || poisoned.DouyinVideo.CheckedDynamicRange != "" ||
		poisoned.DouyinVideo.CheckedWidth != 0 || poisoned.DouyinVideo.CheckedBitrate != 0 ||
		poisoned.NotePages[0].CheckedWidth != 0 || poisoned.NotePages[0].CheckedHeight != 0 {
		t.Fatalf("poisoned v6 fields were not sanitized: dv=%+v np=%+v", poisoned.DouyinVideo, poisoned.NotePages[0])
	}

	SanitizeItemMetadata(&meta)
	if meta.DouyinVideo.DynamicRange != "HDR10" || meta.DouyinVideo.CheckedDynamicRange != "DOLBY_VISION" {
		t.Fatalf("expected canonical dynamicRange values, got %+v", meta.DouyinVideo)
	}

	bare := ItemMetadata{
		Version:     1,
		ID:          meta.ID,
		Site:        "weibo",
		Kind:        "dynamic",
		Status:      "complete",
		DouyinVideo: &DouyinVideoInfo{File: "video.mp4", Width: 1920, Height: 1080},
		NotePages:   []NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 720, Height: 1280}},
	}
	merged, _ := MergeItemMetadata(bare, meta, MergeKeepLocal, nil)
	if merged.DouyinVideo.DynamicRange != "HDR10" ||
		merged.DouyinVideo.CheckedWidth != 2560 || merged.DouyinVideo.CheckedHeight != 1440 ||
		merged.DouyinVideo.CheckedTier != 1440 || merged.DouyinVideo.CheckedFPS != 60 ||
		merged.DouyinVideo.CheckedBitrate != 8000000 || merged.DouyinVideo.CheckedDynamicRange != "DOLBY_VISION" ||
		merged.NotePages[0].CheckedWidth != 2048 || merged.NotePages[0].CheckedHeight != 3640 {
		t.Fatalf("MergeItemMetadata dropped v6 fields: dv=%+v np=%+v", merged.DouyinVideo, merged.NotePages[0])
	}

	raw, err := PortableManifest(merged)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	reparsed, err := ParseItemMetadata(raw)
	if err != nil {
		t.Fatalf("ParseItemMetadata: %v", err)
	}
	if reparsed.DouyinVideo.DynamicRange != "HDR10" ||
		reparsed.DouyinVideo.CheckedWidth != 2560 || reparsed.DouyinVideo.CheckedHeight != 1440 ||
		reparsed.DouyinVideo.CheckedTier != 1440 || reparsed.DouyinVideo.CheckedFPS != 60 ||
		reparsed.DouyinVideo.CheckedBitrate != 8000000 || reparsed.DouyinVideo.CheckedDynamicRange != "DOLBY_VISION" ||
		reparsed.NotePages[0].CheckedWidth != 2048 || reparsed.NotePages[0].CheckedHeight != 3640 {
		t.Fatalf("PortableManifest round-trip lost v6 fields: dv=%+v np=%+v", reparsed.DouyinVideo, reparsed.NotePages[0])
	}
}

func TestWeiboNoWMStateSanitizeMergeAndPortableRoundTrip(t *testing.T) {
	t.Parallel()
	// 1. SanitizeItemMetadata allows only "", "pending", "checked" on Weibo and wipes non-Weibo or invalid values.
	for _, tc := range []struct {
		name string
		site string
		raw  string
		want string
	}{
		{"weibo-pending", "weibo", " PENDING ", WeiboNoWMStatePending},
		{"weibo-checked", "weibo", "Checked", WeiboNoWMStateChecked},
		{"weibo-empty", "weibo", "", ""},
		{"weibo-invalid-url", "weibo", "https://evil.example/?ssig=leak", ""},
		{"weibo-invalid-token", "weibo", "unknown_state", ""},
		{"bilibili-wiped", "bilibili", WeiboNoWMStatePending, ""},
		{"douyin-wiped", "douyin", WeiboNoWMStateChecked, ""},
		{"x-wiped", "x", WeiboNoWMStatePending, ""},
	} {
		meta := ItemMetadata{
			Version:        1,
			ID:             "dynamic:5099900000000001",
			Site:           tc.site,
			Kind:           "dynamic",
			Status:         "complete",
			WeiboNoWMState: tc.raw,
		}
		SanitizeItemMetadata(&meta)
		if meta.WeiboNoWMState != tc.want {
			t.Fatalf("%s: WeiboNoWMState = %q, want %q", tc.name, meta.WeiboNoWMState, tc.want)
		}
	}

	// 2. MergeItemMetadata precedence: "checked" > "pending" > "".
	base := ItemMetadata{
		Version: 1, ID: "dynamic:5099900000000002", Site: "weibo", Kind: "dynamic", Status: "complete",
	}
	withState := func(st string) ItemMetadata {
		cp := base
		cp.WeiboNoWMState = st
		return cp
	}
	for _, tc := range []struct {
		local, imported, want string
	}{
		{"", WeiboNoWMStatePending, WeiboNoWMStatePending},
		{WeiboNoWMStatePending, "", WeiboNoWMStatePending},
		{WeiboNoWMStatePending, WeiboNoWMStateChecked, WeiboNoWMStateChecked},
		{WeiboNoWMStateChecked, WeiboNoWMStatePending, WeiboNoWMStateChecked},
		{"", WeiboNoWMStateChecked, WeiboNoWMStateChecked},
		{WeiboNoWMStateChecked, "", WeiboNoWMStateChecked},
	} {
		merged, _ := MergeItemMetadata(withState(tc.local), withState(tc.imported), MergeKeepLocal, nil)
		if merged.WeiboNoWMState != tc.want {
			t.Fatalf("MergeKeepLocal(%q, %q) = %q, want %q", tc.local, tc.imported, merged.WeiboNoWMState, tc.want)
		}
	}
	// MergeUseImported carries valid state and scrubs poisoned values.
	useImp, _ := MergeItemMetadata(withState(WeiboNoWMStateChecked), withState(WeiboNoWMStatePending), MergeUseImported, nil)
	if useImp.WeiboNoWMState != WeiboNoWMStatePending {
		t.Fatalf("MergeUseImported WeiboNoWMState = %q, want %q", useImp.WeiboNoWMState, WeiboNoWMStatePending)
	}
	useImpBad, _ := MergeItemMetadata(withState(WeiboNoWMStateChecked), withState("https://evil.example/?sub=bad"), MergeUseImported, nil)
	if useImpBad.WeiboNoWMState != "" {
		t.Fatalf("MergeUseImported did not scrub invalid WeiboNoWMState: %q", useImpBad.WeiboNoWMState)
	}

	// 2b. Legacy v3-v6 (WeiboNoWMState=="") static-image item merged with v6+"pending" preserves "checked" in both directions,
	// while v2+"" or 0-image partial stub merged with v6+"pending" preserves "pending".
	staticPages := []NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 1080, Height: 1440}}
	legacyV5 := ItemMetadata{
		Version: 1, ID: "dynamic:5099900000000003", Site: "weibo", Kind: "dynamic", Status: "complete",
		CacheStandardVersion: 5, WeiboNoWMState: "", NotePages: staticPages,
	}
	v6Pending := ItemMetadata{
		Version: 1, ID: "dynamic:5099900000000003", Site: "weibo", Kind: "dynamic", Status: "complete",
		CacheStandardVersion: WeiboCacheStandardVersion, WeiboNoWMState: WeiboNoWMStatePending, NotePages: staticPages,
	}
	v2Unchecked := ItemMetadata{
		Version: 1, ID: "dynamic:5099900000000003", Site: "weibo", Kind: "dynamic", Status: "complete",
		CacheStandardVersion: 2, WeiboNoWMState: "", NotePages: staticPages,
	}
	partialZeroImg := ItemMetadata{
		Version: 1, ID: "dynamic:5099900000000003", Site: "weibo", Kind: "dynamic", Status: "partial",
		CacheStandardVersion: 0, WeiboNoWMState: "", NotePages: []NotePageRecord{{Index: 1, Kind: "image", Image: ""}},
	}
	for _, mode := range []string{MergeKeepLocal, MergeUnion} {
		m1, _ := MergeItemMetadata(legacyV5, v6Pending, mode, nil)
		if m1.CacheStandardVersion != WeiboCacheStandardVersion || m1.WeiboNoWMState != WeiboNoWMStateChecked {
			t.Fatalf("%s(legacyV5, v6Pending) = std=%d state=%q, want std=%d state=%q",
				mode, m1.CacheStandardVersion, m1.WeiboNoWMState, WeiboCacheStandardVersion, WeiboNoWMStateChecked)
		}
		m2, _ := MergeItemMetadata(v6Pending, legacyV5, mode, nil)
		if m2.CacheStandardVersion != WeiboCacheStandardVersion || m2.WeiboNoWMState != WeiboNoWMStateChecked {
			t.Fatalf("%s(v6Pending, legacyV5) = std=%d state=%q, want std=%d state=%q",
				mode, m2.CacheStandardVersion, m2.WeiboNoWMState, WeiboCacheStandardVersion, WeiboNoWMStateChecked)
		}
		m3, _ := MergeItemMetadata(v2Unchecked, v6Pending, mode, nil)
		if m3.CacheStandardVersion != WeiboCacheStandardVersion || m3.WeiboNoWMState != WeiboNoWMStatePending {
			t.Fatalf("%s(v2Unchecked, v6Pending) = std=%d state=%q, want std=%d state=%q",
				mode, m3.CacheStandardVersion, m3.WeiboNoWMState, WeiboCacheStandardVersion, WeiboNoWMStatePending)
		}
		m4, _ := MergeItemMetadata(partialZeroImg, v6Pending, mode, nil)
		if m4.WeiboNoWMState != WeiboNoWMStatePending {
			t.Fatalf("%s(partialZeroImg, v6Pending) = state=%q, want %q", mode, m4.WeiboNoWMState, WeiboNoWMStatePending)
		}
	}

	// 3. PortableManifest round-trip preserves valid Weibo state and cleans invalid/non-Weibo values.
	for _, st := range []string{WeiboNoWMStatePending, WeiboNoWMStateChecked} {
		src := withState(st)
		src.CacheStandardVersion = WeiboCacheStandardVersion
		raw, err := PortableManifest(src)
		if err != nil {
			t.Fatalf("PortableManifest(%q): %v", st, err)
		}
		reparsed, err := ParseItemMetadata(raw)
		if err != nil {
			t.Fatalf("ParseItemMetadata(%q): %v", st, err)
		}
		if reparsed.WeiboNoWMState != st || reparsed.Version != 1 {
			t.Fatalf("PortableManifest round-trip(%q): got state=%q version=%d", st, reparsed.WeiboNoWMState, reparsed.Version)
		}
	}
	nonWeibo := ItemMetadata{
		Version: 1, ID: "dynamic:1800000000000000009", Site: "x", Kind: "dynamic", Status: "complete",
		WeiboNoWMState: WeiboNoWMStatePending,
	}
	rawNonWeibo, err := PortableManifest(nonWeibo)
	if err != nil {
		t.Fatalf("PortableManifest(x): %v", err)
	}
	reparsedNonWeibo, err := ParseItemMetadata(rawNonWeibo)
	if err != nil {
		t.Fatalf("ParseItemMetadata(x): %v", err)
	}
	if reparsedNonWeibo.WeiboNoWMState != "" {
		t.Fatalf("PortableManifest did not strip WeiboNoWMState on non-Weibo item: %q", reparsedNonWeibo.WeiboNoWMState)
	}
}
