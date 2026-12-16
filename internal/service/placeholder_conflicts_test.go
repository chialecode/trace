package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

func TestOfflineReconcileSyntheticPlaceholderAndBilibiliDupVideoConflicts(t *testing.T) {
	t.Parallel()
	clock := newFakeQueueClock(time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC))
	b := newBatchTestBackend(t, clock)

	const origCachedAt = "2026-04-01T08:00:00Z"
	imgBytes := []byte("SYNTH_LOCAL_MEDIA_BYTES_UNTOUCHED")

	// 1. X photo post with legacy Text="X 帖子 <id>", Desc="" and matching empty-text RemoteFingerprint ->
	//    reconciles offline (0 network calls), clears Text -> "", preserves Title/CachedAt/media, removes conflict.
	const xFalseID = "1000000000000009101"
	xFalseDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "posts", xFalseID)
	xMF1 := writeVerifiedLocalFile(t, xFalseDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	xMF2 := writeVerifiedLocalFile(t, xFalseDir, "images/02.jpg", imgBytes, "image", 800, 600, 0)
	if _, err := b.lib.SaveItem(xFalseDir, library.ItemMetadata{
		Version:  1,
		ID:       "dynamic:" + xFalseID,
		Site:     "x",
		Kind:     "dynamic",
		Status:   "complete",
		Title:    "X 帖子 " + xFalseID,
		Desc:     "",
		Text:     "X 帖子 " + xFalseID,
		URL:      "https://x.com/synth_creator/status/" + xFalseID,
		PubTs:    1763801100,
		CachedAt: origCachedAt,
		Author:   library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Media:    []library.MediaFile{xMF1, xMF2},
		AssetIDs: []string{"3_synth_x101_a", "3_synth_x101_b"},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_synth_x101_a", Image: "images/01.jpg", Width: 800, Height: 600},
			{Index: 2, Kind: "image", MediaID: "3_synth_x101_b", Image: "images/02.jpg", Width: 800, Height: 600},
		},
	}); err != nil {
		t.Fatalf("SaveItem(x false): %v", err)
	}
	xFalseFP := download.WorkConflictFingerprint("x", "note", xFalseID, []string{"3_synth_x101_a", "3_synth_x101_b"}, 0, 2, 0, "")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:" + xFalseID,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xFalseID,
		Title:             "X 帖子 " + xFalseID,
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 2 项媒体（2 张图片）",
		RemoteSummary:     "源站帖子正文已编辑",
		RemoteFingerprint: xFalseFP,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Negative safety case: same legacy placeholder local item, but remote genuinely added body text ->
	//    RemoteFingerprint does NOT match focalText="" -> MUST remain pending!
	const xRealID = "1000000000000009102"
	xRealDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "posts", xRealID)
	xRealMF := writeVerifiedLocalFile(t, xRealDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	if _, err := b.lib.SaveItem(xRealDir, library.ItemMetadata{
		Version:  1,
		ID:       "dynamic:" + xRealID,
		Site:     "x",
		Kind:     "dynamic",
		Status:   "complete",
		Title:    "X 帖子 " + xRealID,
		Desc:     "",
		Text:     "X 帖子 " + xRealID,
		URL:      "https://x.com/synth_creator/status/" + xRealID,
		PubTs:    1763801200,
		CachedAt: origCachedAt,
		Author:   library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Media:    []library.MediaFile{xRealMF},
		AssetIDs: []string{"3_synth_x102_a"},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_synth_x102_a", Image: "images/01.jpg", Width: 800, Height: 600},
		},
	}); err != nil {
		t.Fatalf("SaveItem(x real): %v", err)
	}
	xRealFP := download.WorkConflictFingerprint("x", "note", xRealID, []string{"3_synth_x102_a"}, 0, 1, 0, "作者后来补充的真实正文")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:" + xRealID,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xRealID,
		Title:             "X 帖子 " + xRealID,
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站帖子正文已编辑",
		RemoteFingerprint: xRealFP,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Bilibili dynamic with legacy duplicate meta.Videos ["video:BV1SYN9103", "video:BV1SYN9103"] and
	//    pending media_changed conflict whose RemoteFingerprint matches deduplicated ["BV1SYN9103"] ->
	//    reconciles offline, deduplicates meta.Videos, preserves CachedAt, removes conflict.
	const biliFalseID = "9900000009103"
	biliFalseDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20099", "forwards", biliFalseID)
	if _, err := b.lib.SaveItem(biliFalseDir, library.ItemMetadata{
		Version:  1,
		ID:       "dynamic:" + biliFalseID,
		Site:     "bilibili",
		Kind:     "dynamic",
		Status:   "complete",
		Title:    "转发了动态",
		Text:     "转发了动态",
		URL:      "https://t.bilibili.com/" + biliFalseID,
		PubTs:    1763801300,
		CachedAt: origCachedAt,
		Author:   library.ItemAuthor{Site: "bilibili", Mid: 20099, Name: "合成UP主"},
		Videos:   []string{"video:BV1SYN9103", "video:BV1SYN9103"},
	}); err != nil {
		t.Fatalf("SaveItem(bili dup false): %v", err)
	}
	biliFalseFP := download.BilibiliDynamicConflictFingerprint(biliFalseID, nil, []string{"BV1SYN9103"}, "转发了动态", "转发了动态")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "bilibili:dynamic:" + biliFalseID,
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          biliFalseID,
		Title:             "转发了动态",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "已缓存 0 张图、2 个视频",
		RemoteSummary:     "源站当前 0 张图、1 个视频（关联投稿视频列表已变更）",
		RemoteFingerprint: biliFalseFP,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Negative safety case: Bilibili dynamic with duplicate Videos where remote truly changed to a DIFFERENT BVID -> MUST stay pending!
	const biliRealID = "9900000009104"
	biliRealDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20099", "forwards", biliRealID)
	if _, err := b.lib.SaveItem(biliRealDir, library.ItemMetadata{
		Version:  1,
		ID:       "dynamic:" + biliRealID,
		Site:     "bilibili",
		Kind:     "dynamic",
		Status:   "complete",
		Title:    "转发了另一个动态",
		Text:     "转发了另一个动态",
		URL:      "https://t.bilibili.com/" + biliRealID,
		PubTs:    1763801400,
		CachedAt: origCachedAt,
		Author:   library.ItemAuthor{Site: "bilibili", Mid: 20099, Name: "合成UP主"},
		Videos:   []string{"video:BV1SYN9104A", "video:BV1SYN9104A"},
	}); err != nil {
		t.Fatalf("SaveItem(bili dup real): %v", err)
	}
	biliRealFP := download.BilibiliDynamicConflictFingerprint(biliRealID, nil, []string{"BV1SYN9104B"}, "转发了另一个动态", "转发了另一个动态")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "bilibili:dynamic:" + biliRealID,
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          biliRealID,
		Title:             "转发了另一个动态",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "已缓存 0 张图、2 个视频",
		RemoteSummary:     "源站当前 0 张图、1 个视频（关联投稿视频列表已变更）",
		RemoteFingerprint: biliRealFP,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// ListCacheConflicts runs offline reconciliation with 0 network calls.
	list, err := b.ListCacheConflicts()
	if err != nil {
		t.Fatalf("ListCacheConflicts: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 genuine conflicts remaining, got %d: %+v", len(list), list)
	}
	remaining := map[string]bool{}
	for _, rec := range list {
		remaining[rec.ItemKey] = true
	}
	if !remaining["x:dynamic:"+xRealID] || !remaining["bilibili:dynamic:"+biliRealID] {
		t.Fatalf("unexpected remaining conflicts: %+v", list)
	}
	if b.PendingCacheConflictCount() != 2 {
		t.Fatalf("PendingCacheConflictCount = %d, want 2", b.PendingCacheConflictCount())
	}

	// Verify X item cleaned on disk without altering Title, CachedAt, or media bytes.
	gotX, ok, err := b.lib.GetItem("x:dynamic:" + xFalseID)
	if err != nil || !ok {
		t.Fatalf("GetItem(x false): ok=%v err=%v", ok, err)
	}
	if gotX.Text != "" || gotX.Desc != "" || gotX.Title != "X 帖子 "+xFalseID || gotX.CachedAt != origCachedAt {
		t.Fatalf("reconciled X item mismatch: text=%q desc=%q title=%q cachedAt=%q", gotX.Text, gotX.Desc, gotX.Title, gotX.CachedAt)
	}
	if rawImg, err := os.ReadFile(filepath.Join(xFalseDir, "images", "01.jpg")); err != nil || string(rawImg) != string(imgBytes) {
		t.Fatalf("X image touched during offline reconciliation: err=%v", err)
	}

	// Verify Bilibili dynamic meta.Videos deduplicated on disk with preserved CachedAt.
	gotBili, ok, err := b.lib.GetItem("bilibili:dynamic:" + biliFalseID)
	if err != nil || !ok {
		t.Fatalf("GetItem(bili false): ok=%v err=%v", ok, err)
	}
	if len(gotBili.Videos) != 1 || gotBili.Videos[0] != "video:BV1SYN9103" || gotBili.CachedAt != origCachedAt {
		t.Fatalf("reconciled Bilibili item mismatch: videos=%v cachedAt=%q", gotBili.Videos, gotBili.CachedAt)
	}
}

func TestLiveInspectReconcilesLegacyPlaceholderAndBilibiliDupVideos(t *testing.T) {
	t.Parallel()
	clock := newFakeQueueClock(time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC))
	b := newBatchTestBackend(t, clock)
	const origCachedAt = "2026-04-02T09:00:00Z"
	imgBytes := []byte("SYNTH_LIVE_INSPECT_IMAGE")

	// 1. Legacy std=0 X item (no AssetIDs / no NotePages[].MediaID) with placeholder Text + pending conflict ->
	//    live inspectXCachedPost returns inspectSkipNoOp, clears Text -> "" on disk, and dismisses the pending conflict!
	const xStd0ID = "1000000000000009201"
	xStd0Dir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "posts", xStd0ID)
	xStd0MF := writeVerifiedLocalFile(t, xStd0Dir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	savedXStd0, err := b.lib.SaveItem(xStd0Dir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xStd0ID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "X 帖子 " + xStd0ID,
		Desc:                 "",
		Text:                 "X 帖子 " + xStd0ID,
		URL:                  "https://x.com/synth_creator/status/" + xStd0ID,
		PubTs:                1763802100,
		CachedAt:             origCachedAt,
		CacheStandardVersion: 0,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Media:                []library.MediaFile{xStd0MF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 800, Height: 600}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           savedXStd0.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xStd0ID,
		Title:             "X 帖子 " + xStd0ID,
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站帖子正文已编辑",
		RemoteFingerprint: "fp_std0_with_remote_media_key",
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	xRemoteEmpty := x.Post{
		ID:   xStd0ID,
		Text: "",
		Media: []x.MediaItem{
			{Kind: x.MediaKindPhoto, MediaKey: "3_remote_key_only", ImageURL: "https://pbs.twimg.com/media/synth.jpg", Width: 800, Height: 600},
		},
	}
	decX := b.inspectXCachedPost(xRemoteEmpty, savedXStd0, QueueOriginFullCache)
	if decX.action != inspectSkipNoOp {
		t.Fatalf("inspectXCachedPost(std=0 placeholder vs empty) = %+v, want inspectSkipNoOp", decX)
	}
	if b.conflicts.hasPendingTextConflictForItem(savedXStd0.ItemKey) {
		t.Fatal("expected pending std=0 X placeholder conflict to be dismissed after live inspect")
	}
	gotXStd0, ok, err := b.lib.GetItem(savedXStd0.ItemKey)
	if err != nil || !ok || gotXStd0.Text != "" || gotXStd0.Title != "X 帖子 "+xStd0ID || gotXStd0.CachedAt != origCachedAt {
		t.Fatalf("cleaned std=0 X item mismatch: ok=%v err=%v meta=%+v", ok, err, gotXStd0)
	}

	// 2. Unflagged Weibo & Douyin items with legacy placeholder Text -> live inspect silently clears meta.Text -> "".
	const wbID = "5090000000009202"
	wbDir := filepath.Join(b.lib.CacheDir(), "weibo", "51099", "posts", wbID)
	wbMF := writeVerifiedLocalFile(t, wbDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	savedWB, err := b.lib.SaveItem(wbDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + wbID,
		Site:                 "weibo",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "微博 " + wbID,
		Desc:                 "",
		Text:                 "微博 " + wbID,
		URL:                  "https://weibo.com/51099/" + wbID,
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "weibo", UID: "51099", Name: "合成微博作者"},
		Media:                []library.MediaFile{wbMF},
		AssetIDs:             []string{"005Xsynth9202"},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "005Xsynth9202", Image: "images/01.jpg", Width: 800, Height: 600}},
	})
	if err != nil {
		t.Fatal(err)
	}
	decWB := b.inspectWeiboCachedPost(weibo.Post{
		Mid:    wbID,
		Author: weibo.AuthorSummary{UID: "51099", ScreenName: "合成微博作者"},
		Text:   "",
		Images: []weibo.ImageAsset{{Index: 1, PicID: "005Xsynth9202", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/005Xsynth9202.jpg"}},
	}, savedWB, QueueOriginFullCache)
	if decWB.action != inspectSkipNoOp {
		t.Fatalf("inspectWeiboCachedPost(placeholder vs empty) = %+v, want inspectSkipNoOp", decWB)
	}
	if gotWB, ok, _ := b.lib.GetItem(savedWB.ItemKey); !ok || gotWB.Text != "" || gotWB.Title != "微博 "+wbID {
		t.Fatalf("expected Weibo placeholder text cleared on disk, got ok=%v text=%q title=%q", ok, gotWB.Text, gotWB.Title)
	}

	const dyID = "7320000000009203"
	dyDir := filepath.Join(b.lib.CacheDir(), "douyin", "dy_synth_9203", "works", dyID)
	dyMF := writeVerifiedLocalFile(t, dyDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	savedDY, err := b.lib.SaveItem(dyDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + dyID,
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "抖音图文 " + dyID,
		Desc:                 "",
		Text:                 "抖音图文 " + dyID,
		URL:                  "https://www.douyin.com/note/" + dyID,
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: "dy_synth_9203", Name: "合成抖音作者"},
		Media:                []library.MediaFile{dyMF},
		AssetIDs:             []string{"dy_uri_9203"},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "dy_uri_9203", Image: "images/01.jpg", Width: 800, Height: 600}},
	})
	if err != nil {
		t.Fatal(err)
	}
	decDY := b.inspectDouyinCachedWork(douyin.WorkDetail{
		ID:     dyID,
		Kind:   douyin.WorkKindNote,
		Desc:   "",
		Author: douyin.AuthorSummary{SecUID: "dy_synth_9203", Nickname: "合成抖音作者"},
		Pages:  []douyin.NotePage{{Index: 1, Kind: douyin.NotePageImage, URI: "dy_uri_9203", ImageURLs: []string{"https://p3-sign.douyinpic.com/synth9203.jpg"}, Width: 800, Height: 600}},
	}, savedDY, QueueOriginFullCache, "", "")
	if decDY.action != inspectSkipNoOp {
		t.Fatalf("inspectDouyinCachedWork(placeholder vs empty) = %+v, want inspectSkipNoOp", decDY)
	}
	if gotDY, ok, _ := b.lib.GetItem(savedDY.ItemKey); !ok || gotDY.Text != "" || gotDY.Title != "抖音图文 "+dyID {
		t.Fatalf("expected Douyin placeholder text cleared on disk, got ok=%v text=%q title=%q", ok, gotDY.Text, gotDY.Title)
	}

	// 3. Live Bilibili dynamic inspect with duplicate local meta.Videos + pending media_changed conflict ->
	//    inspectSkipNoOp, deduplicates meta.Videos on disk, dismisses pending conflict.
	const biliID = "9900000009204"
	biliDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20099", "forwards", biliID)
	savedBili, err := b.lib.SaveItem(biliDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + biliID,
		Site:                 "bilibili",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "转发了投稿视频",
		Text:                 "转发了投稿视频",
		URL:                  "https://t.bilibili.com/" + biliID,
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 20099, Name: "合成UP主"},
		Videos:               []string{"video:BV1SYN9204", "video:BV1SYN9204"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           savedBili.ItemKey,
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          biliID,
		Title:             "转发了投稿视频",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "已缓存 0 张图、2 个视频",
		RemoteSummary:     "源站当前 0 张图、1 个视频（关联投稿视频列表已变更）",
		RemoteFingerprint: "fp_bili_dup_live_9204",
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}
	decBili := b.inspectBilibiliCachedDynamic(bilibili.DynamicItem{
		ID:     biliID,
		Title:  "转发了投稿视频",
		Text:   "转发了投稿视频",
		Videos: []bilibili.DynamicVideoRef{{BVID: "BV1SYN9204"}},
	}, savedBili, QueueOriginFullCache)
	if decBili.action != inspectSkipNoOp {
		t.Fatalf("inspectBilibiliCachedDynamic(dup local.Videos) = %+v, want inspectSkipNoOp", decBili)
	}
	if b.conflicts.hasPendingBilibiliDupVideoConflictForItem(savedBili.ItemKey) {
		t.Fatal("expected pending Bilibili dup-video conflict dismissed after live inspect")
	}
	gotBili, ok, err := b.lib.GetItem(savedBili.ItemKey)
	if err != nil || !ok || len(gotBili.Videos) != 1 || gotBili.Videos[0] != "video:BV1SYN9204" || gotBili.CachedAt != origCachedAt {
		t.Fatalf("deduplicated Bilibili item mismatch: ok=%v err=%v meta=%+v", ok, err, gotBili)
	}
}

func TestInspectCacheConflictDiffAutoResolvesXPlaceholderAndBilibiliDupVideos(t *testing.T) {
	t.Parallel()
	// Case 1: Legacy std=0 X placeholder conflict auto-resolves during InspectCacheConflictDiff.
	h := newXServiceTestHarness(t, nil)
	h.loginX(t)

	const xID = "1000000000000009301"
	const origCachedAt = "2026-04-03T10:00:00Z"
	tweetJSON := fmt.Sprintf(`{
		"__typename": "Tweet",
		"rest_id": %q,
		"core": {"user_results": {"result": %s}},
		"legacy": {
			"id_str": %q,
			"full_text": "https://t.co/synthMediaOnly",
			"created_at": "Sat Nov 21 15:00:00 +0000 2026",
			"extended_entities": {
				"media": [
					{"id_str": "930101", "media_key": "3_930101", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/synth9301a.jpg", "url": "https://t.co/synthMediaOnly", "original_info": {"width": 800, "height": 600}}
				]
			}
		}
	}`, xID, synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, h.xSrv.URL+"/xcdn/creator_avatar.png", "bio", 10), xID)

	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/"+x.OpTweetDetail) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(synthXTweetDetailEnvelope(synthXTweetEntry("tweet-"+xID, tweetJSON))))
			return true
		}
		return false
	}
	h.mu.Unlock()

	xDir := filepath.Join(h.backend.lib.CacheDir(), "x", synthXCreatorRestID, "posts", xID)
	xMF := writeVerifiedLocalFile(t, xDir, "images/01.jpg", h.pngBytes, "image", 800, 600, 0)
	if _, err := h.backend.lib.SaveItem(xDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "X 帖子 " + xID,
		Desc:                 "",
		Text:                 "X 帖子 " + xID,
		URL:                  "https://x.com/synth_creator/status/" + xID,
		CachedAt:             origCachedAt,
		CacheStandardVersion: 0,
		Author:               library.ItemAuthor{Site: "x", UID: synthXCreatorRestID, Name: synthXCreatorName},
		Media:                []library.MediaFile{xMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 800, Height: 600}},
	}); err != nil {
		t.Fatal(err)
	}
	recX, _, err := h.backend.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:" + xID,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xID,
		Title:             "X 帖子 " + xID,
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站帖子正文已编辑",
		RemoteFingerprint: "fp_std0_x_diff_9301",
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}

	diffX, err := h.backend.InspectCacheConflictDiff(context.Background(), recX.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(X std=0): %v", err)
	}
	if diffX.RemoteError != "" {
		t.Fatalf("unexpected RemoteError: %q", diffX.RemoteError)
	}
	if diffX.Local.Text != "" || diffX.Remote.Text != "" || diffX.TextChanged {
		t.Fatalf("expected normalized empty local & remote text with TextChanged=false, got local=%q remote=%q changed=%v", diffX.Local.Text, diffX.Remote.Text, diffX.TextChanged)
	}
	if !diffX.AutoResolved {
		t.Fatalf("expected X legacy placeholder conflict to AutoResolved=true during live diff review, got %+v", diffX)
	}
	if h.backend.PendingCacheConflictCount() != 0 {
		t.Fatalf("expected 0 pending conflicts after X AutoResolved, got %d", h.backend.PendingCacheConflictCount())
	}
	gotX, ok, err := h.backend.lib.GetItem("x:dynamic:" + xID)
	if err != nil || !ok || gotX.Text != "" || gotX.Title != "X 帖子 "+xID || gotX.CachedAt != origCachedAt {
		t.Fatalf("cleaned X item after diff review mismatch: ok=%v err=%v meta=%+v", ok, err, gotX)
	}

	// Case 2: Bilibili duplicate meta.Videos conflict auto-resolves during InspectCacheConflictDiff.
	const biliID = "9900000009302"
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试登录用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/polymer/web-dynamic/v1/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"item": map[string]any{
						"id_str": biliID,
						"type":   "DYNAMIC_TYPE_FORWARD",
						"modules": map[string]any{
							"module_author": map[string]any{
								"mid":    20099,
								"name":   "合成UP主",
								"pub_ts": 1763802200,
							},
							"module_dynamic": map[string]any{
								"desc": map[string]any{"text": "转发这条视频"},
							},
						},
						"orig": map[string]any{
							"id_str": "9900000009300",
							"type":   "DYNAMIC_TYPE_AV",
							"modules": map[string]any{
								"module_author": map[string]any{"mid": 20088, "name": "原UP主", "pub_ts": 1763800000},
								"module_dynamic": map[string]any{
									"major": map[string]any{
										"type": "MAJOR_TYPE_ARCHIVE",
										"archive": map[string]any{
											"bvid":          "BV1SYN9302",
											"title":         "合成关联投稿",
											"cover":         "https://i0.hdslb.com/bfs/archive/synth9302.jpg",
											"duration_text": "01:30",
										},
									},
								},
							},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	bBili := newDiffTestBackend(t, biliSrv.URL)
	if _, err := bBili.ImportCookie(context.Background(), "SESSDATA=synth_bili_diff; bili_jct=csrf_diff; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}
	biliDir := filepath.Join(bBili.lib.CacheDir(), "bilibili", "20099", "forwards", biliID)
	if _, err := bBili.lib.SaveItem(biliDir, library.ItemMetadata{
		Version:  1,
		ID:       "dynamic:" + biliID,
		Site:     "bilibili",
		Kind:     "dynamic",
		Status:   "complete",
		Title:    "合成关联投稿",
		Text:     "转发这条视频",
		URL:      "https://t.bilibili.com/" + biliID,
		CachedAt: origCachedAt,
		Author:   library.ItemAuthor{Site: "bilibili", Mid: 20099, Name: "合成UP主"},
		Videos:   []string{"video:BV1SYN9302", "video:BV1SYN9302"},
	}); err != nil {
		t.Fatal(err)
	}
	recBili, _, err := bBili.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "bilibili:dynamic:" + biliID,
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          biliID,
		Title:             "转发这条视频",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "已缓存 0 张图、2 个视频",
		RemoteSummary:     "源站当前 0 张图、1 个视频（关联投稿视频列表已变更）",
		RemoteFingerprint: "fp_bili_dup_diff_9302",
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}

	diffBili, err := bBili.InspectCacheConflictDiff(context.Background(), recBili.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(Bilibili dup videos): %v", err)
	}
	if diffBili.RemoteError != "" {
		t.Fatalf("unexpected Bilibili RemoteError: %q", diffBili.RemoteError)
	}
	if len(diffBili.MediaPairs) != 1 || diffBili.MediaPairs[0].Status != ConflictDiffStatusSame {
		t.Fatalf("expected 1 deduplicated [same] video pair, got %+v", diffBili.MediaPairs)
	}
	if !diffBili.AutoResolved {
		t.Fatalf("expected Bilibili dup-video conflict to AutoResolved=true during live diff review, got %+v", diffBili)
	}
	if bBili.PendingCacheConflictCount() != 0 {
		t.Fatalf("expected 0 pending Bilibili conflicts after AutoResolved, got %d", bBili.PendingCacheConflictCount())
	}
	gotBili, ok, err := bBili.lib.GetItem("bilibili:dynamic:" + biliID)
	if err != nil || !ok || len(gotBili.Videos) != 1 || gotBili.Videos[0] != "video:BV1SYN9302" || gotBili.CachedAt != origCachedAt {
		t.Fatalf("cleaned Bilibili item mismatch: ok=%v err=%v meta=%+v", ok, err, gotBili)
	}
}

func writeSyntheticConflictStageManifest(t *testing.T, itemDir, conflictID, fp string, stagedMeta library.ItemMetadata) string {
	t.Helper()
	stageName, err := download.ConflictStageDirName(conflictID, fp)
	if err != nil {
		t.Fatalf("ConflictStageDirName: %v", err)
	}
	stagePath := filepath.Join(itemDir, stageName)
	if err := os.MkdirAll(stagePath, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", stagePath, err)
	}
	for _, mf := range stagedMeta.Media {
		if strings.TrimSpace(mf.Path) == "" {
			continue
		}
		src := filepath.Join(itemDir, filepath.FromSlash(mf.Path))
		dst := filepath.Join(stagePath, filepath.FromSlash(mf.Path)) + ".part"
		rawMedia, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", src, err)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", filepath.Dir(dst), err)
		}
		if err := os.WriteFile(dst, rawMedia, 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", dst, err)
		}
	}
	stagedMeta.ItemDir = ""
	manifest := download.ConflictStageManifest{
		Version:           1,
		ConflictID:        conflictID,
		ItemKey:           stagedMeta.ItemKey,
		RemoteFingerprint: fp,
		StagedAt:          "2026-12-16T14:20:35Z",
		Status:            download.ConflictStageStatusReady,
		Meta:              stagedMeta,
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal stage manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stagePath, download.ConflictStageManifestFile), raw, 0o600); err != nil {
		t.Fatalf("write stage manifest: %v", err)
	}
	if _, _, _, vErr := download.VerifyConflictStage(itemDir, stageName, fp); vErr != nil {
		t.Fatalf("VerifyConflictStage(%s): %v", stageName, vErr)
	}
	return stageName
}

func TestEmptyBodyFallbackTitleXAndWeiboConflictsPreventedAndAutoDismissed(t *testing.T) {
	t.Parallel()
	clock := newFakeQueueClock(time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC))
	b := newBatchTestBackend(t, clock)

	const origCachedAt = "2026-12-09T13:49:52Z"
	imgBytes := []byte("SYNTH_EMPTY_BODY_QUOTE_IMAGE")

	// --- Part A: Prevention in 0-call list inspection (X quote & Weibo forward) ---
	const xPreventID = "1990000000000009401"
	xPreventDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "forwards", xPreventID)
	xAssets := []string{"3_940101", "3_940102", "3_940103", "3_940104", "3_940105"}
	xMedia := make([]library.MediaFile, 0, len(xAssets))
	xPages := make([]library.NotePageRecord, 0, len(xAssets))
	for i, aid := range xAssets {
		rel := fmt.Sprintf("images/%02d.jpg", i+1)
		mf := writeVerifiedLocalFile(t, xPreventDir, rel, imgBytes, "image", 946, 2048, 0)
		mf.FromOrigin = i >= 2
		xMedia = append(xMedia, mf)
		xPages = append(xPages, library.NotePageRecord{
			Index: i + 1, Kind: "image", MediaID: aid, FromOrigin: i >= 2, Image: rel, Width: 946, Height: 2048,
		})
	}
	savedXQuote, err := b.lib.SaveItem(xPreventDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xPreventID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Quoted origin summer note",
		Desc:                 "",
		Text:                 "",
		DynamicType:          "forward",
		TypeLabel:            "引用帖子",
		URL:                  "https://x.com/synth_creator/status/" + xPreventID,
		PubTs:                1687363128,
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", UniqueID: "synth_creator", Name: "合成X作者"},
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1990000000000009400", Text: "Quoted origin summer note",
			Author: library.ItemAuthor{Site: "x", UID: "1000000000000009099", UniqueID: "synth_creator", Name: "合成X作者"},
		},
		Media:     xMedia,
		NotePages: xPages,
		AssetIDs:  xAssets,
	})
	if err != nil {
		t.Fatalf("SaveItem(x quote): %v", err)
	}

	xRemoteQuote := x.Post{
		ID:        xPreventID,
		Author:    x.AuthorSummary{RestID: "1000000000000009099", ScreenName: "synth_creator", Name: "合成X作者"},
		CreatedAt: 1687363128,
		Text:      "",
		IsQuote:   true,
		Media: []x.MediaItem{
			{Index: 1, MediaKey: xAssets[0], Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/S1.jpg?name=orig", Width: 946, Height: 2048},
			{Index: 2, MediaKey: xAssets[1], Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/S2.jpg?name=orig", Width: 946, Height: 2048},
		},
		Quoted: &x.Post{
			ID:        "1990000000000009400",
			Author:    x.AuthorSummary{RestID: "1000000000000009099", ScreenName: "synth_creator", Name: "合成X作者"},
			CreatedAt: 1687085334,
			Text:      "Quoted origin summer note",
			Media: []x.MediaItem{
				{Index: 1, MediaKey: xAssets[2], Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/S3.jpg?name=orig", Width: 946, Height: 2048},
				{Index: 2, MediaKey: xAssets[3], Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/S4.jpg?name=orig", Width: 946, Height: 2048},
				{Index: 3, MediaKey: xAssets[4], Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/S5.jpg?name=orig", Width: 946, Height: 2048},
			},
		},
	}
	if dec := b.inspectXCachedPost(xRemoteQuote, savedXQuote, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectXCachedPost(empty-body quote) = %v conflict=%+v, want inspectSkipNoOp", dec.action, dec.conflict)
	}
	xRemoteEdited := xRemoteQuote
	xRemoteEdited.Text = "Added real author comment"
	if dec := b.inspectXCachedPost(xRemoteEdited, savedXQuote, QueueOriginFullCache); dec.action != inspectConflict || dec.conflict.ReasonKind != ConflictReasonText {
		t.Fatalf("inspectXCachedPost(genuine added text) = %v conflict=%+v, want inspectConflict(text_edited)", dec.action, dec.conflict)
	}

	// Weibo empty-body forward with Title derived from Retweeted.Text -> inspectSkipNoOp.
	const wbPreventID = "5099000000009402"
	wbPreventDir := filepath.Join(b.lib.CacheDir(), "weibo", "510099", "forwards", wbPreventID)
	wbMF := writeVerifiedLocalFile(t, wbPreventDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	wbMF.FromOrigin = true
	savedWBFwd, err := b.lib.SaveItem(wbPreventDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + wbPreventID,
		Site:                 "weibo",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Forwarded weibo origin text",
		Desc:                 "",
		Text:                 "",
		DynamicType:          "forward",
		TypeLabel:            "转发",
		URL:                  "https://weibo.com/510099/" + wbPreventID,
		PubTs:                1763803000,
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "weibo", UID: "510099", Name: "合成微博作者"},
		Origin:               &library.ItemOrigin{Site: "weibo", ID: "5099000000009400", Text: "Forwarded weibo origin text"},
		Media:                []library.MediaFile{wbMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "005Xwb9402", FromOrigin: true, Image: "images/01.jpg", Width: 800, Height: 600}},
		AssetIDs:             []string{"005Xwb9402"},
	})
	if err != nil {
		t.Fatalf("SaveItem(wb fwd): %v", err)
	}
	wbRemoteFwd := weibo.Post{
		Mid:       wbPreventID,
		Author:    weibo.AuthorSummary{UID: "510099", ScreenName: "合成微博作者"},
		CreatedAt: 1763803000,
		Text:      "",
		IsRetweet: true,
		Retweeted: &weibo.Post{
			Mid:    "5099000000009400",
			Author: weibo.AuthorSummary{UID: "510088", ScreenName: "原作者"},
			Text:   "Forwarded weibo origin text",
			Images: []weibo.ImageAsset{{PicID: "005Xwb9402", URL: "https://wx1.sinaimg.cn/large/005Xwb9402.jpg", Width: 800, Height: 600}},
		},
	}
	if dec := b.inspectWeiboCachedPost(wbRemoteFwd, savedWBFwd, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectWeiboCachedPost(empty-body forward) = %v conflict=%+v, want inspectSkipNoOp", dec.action, dec.conflict)
	}

	// --- Part B: Offline exact-SHA-256 auto-dismissal & negative safety cases ---
	// B1: False-positive X empty-body quote conflict WITH ready stage-manifest.json (empty V2 body) ->
	//     dismissed offline, stage dir removed, local item & media untouched.
	fpXFalse := download.WorkConflictFingerprint("x", "dynamic", xPreventID, xAssets, 0, 5, 0, "Quoted origin summer note")
	cID1 := makeConflictID(savedXQuote.ItemKey)
	stageXFalse := writeSyntheticConflictStageManifest(t, xPreventDir, cID1, fpXFalse, savedXQuote)
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ID:                cID1,
		ItemKey:           savedXQuote.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xPreventID,
		Title:             savedXQuote.Title,
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 5 项媒体（5 张图片）",
		RemoteSummary:     "源站当前 5 项媒体（正文内容已编辑）",
		RemoteFingerprint: fpXFalse,
		State:             ConflictStatePending,
		StageState:        ConflictStageStateReady,
		StageDirName:      stageXFalse,
		StagedFingerprint: fpXFalse,
	}); err != nil {
		t.Fatal(err)
	}

	// B2: False-positive X empty-body quote with >60-rune Origin.Text (flattened + truncated "…") & no stage dir -> dismissed offline.
	const xLongID = "1990000000000009403"
	longOrigText := "Line one of a very long quoted origin post text\nthat exceeds sixty runes so buildPostSummaryTitle truncates it cleanly"
	truncTitle := flattenSummaryTitle60(longOrigText)
	xLongDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "forwards", xLongID)
	xLongMF := writeVerifiedLocalFile(t, xLongDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	if _, err := b.lib.SaveItem(xLongDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xLongID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "X 帖子 " + xLongID,
		Desc:                 "",
		Text:                 "",
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Origin:               &library.ItemOrigin{Site: "x", ID: "1990000000000009499", Text: longOrigText},
		Media:                []library.MediaFile{xLongMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_940301", Image: "images/01.jpg", Width: 800, Height: 600}},
		AssetIDs:             []string{"3_940301"},
	}); err != nil {
		t.Fatal(err)
	}
	fpXLong := download.WorkConflictFingerprint("x", "dynamic", xLongID, []string{"3_940301"}, 0, 1, 0, truncTitle)
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:" + xLongID,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xLongID,
		Title:             truncTitle,
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站当前 1 项媒体（正文内容已编辑）",
		RemoteFingerprint: fpXLong,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// B3: False-positive Weibo empty-body forward conflict -> dismissed offline.
	fpWBFalse := download.WorkConflictFingerprint("weibo", "dynamic", wbPreventID, []string{"005Xwb9402"}, 0, 1, 0, "Forwarded weibo origin text")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           savedWBFwd.ItemKey,
		Site:              "weibo",
		Kind:              "dynamic",
		TargetID:          wbPreventID,
		Title:             savedWBFwd.Title,
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站当前 1 项媒体（正文内容已编辑）",
		RemoteFingerprint: fpWBFalse,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// B4 (Safety negative #1): Genuine text addition ("Brand new author text") -> MUST remain pending & keep stage dir!
	const xRealAddID = "1990000000000009404"
	xRealAddDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "forwards", xRealAddID)
	xRealAddMF := writeVerifiedLocalFile(t, xRealAddDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	savedRealAdd, err := b.lib.SaveItem(xRealAddDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xRealAddID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Origin text A",
		Desc:                 "",
		Text:                 "",
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Origin:               &library.ItemOrigin{Site: "x", ID: "1990000000000009494", Text: "Origin text A"},
		Media:                []library.MediaFile{xRealAddMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_940401", Image: "images/01.jpg", Width: 800, Height: 600}},
		AssetIDs:             []string{"3_940401"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fpRealAdd := download.WorkConflictFingerprint("x", "dynamic", xRealAddID, []string{"3_940401"}, 0, 1, 0, "Brand new author text")
	cIDRealAdd := makeConflictID(savedRealAdd.ItemKey)
	stageRealAdd := writeSyntheticConflictStageManifest(t, xRealAddDir, cIDRealAdd, fpRealAdd, savedRealAdd)
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ID:                cIDRealAdd,
		ItemKey:           savedRealAdd.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xRealAddID,
		Title:             "Brand new author text",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站当前 1 项媒体（正文内容已编辑）",
		RemoteFingerprint: fpRealAdd,
		State:             ConflictStatePending,
		StageState:        ConflictStageStateReady,
		StageDirName:      stageRealAdd,
		StagedFingerprint: fpRealAdd,
	}); err != nil {
		t.Fatal(err)
	}

	// B5 (Safety negative #2): Staged V2 manifest ACTUALLY has non-empty body text matching Origin.Text -> MUST remain pending!
	const xCoincideID = "1990000000000009405"
	xCoincideDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "forwards", xCoincideID)
	xCoincideMF := writeVerifiedLocalFile(t, xCoincideDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	savedCoincide, err := b.lib.SaveItem(xCoincideDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xCoincideID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Same as origin",
		Desc:                 "",
		Text:                 "",
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Origin:               &library.ItemOrigin{Site: "x", ID: "1990000000000009495", Text: "Same as origin"},
		Media:                []library.MediaFile{xCoincideMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_940501", Image: "images/01.jpg", Width: 800, Height: 600}},
		AssetIDs:             []string{"3_940501"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fpCoincide := download.WorkConflictFingerprint("x", "dynamic", xCoincideID, []string{"3_940501"}, 0, 1, 0, "Same as origin")
	cIDCoincide := makeConflictID(savedCoincide.ItemKey)
	stagedNonEmpty := savedCoincide
	stagedNonEmpty.Desc = "Same as origin"
	stagedNonEmpty.Text = "Same as origin"
	stageCoincide := writeSyntheticConflictStageManifest(t, xCoincideDir, cIDCoincide, fpCoincide, stagedNonEmpty)
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ID:                cIDCoincide,
		ItemKey:           savedCoincide.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xCoincideID,
		Title:             "Same as origin",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站当前 1 项媒体（正文内容已编辑）",
		RemoteFingerprint: fpCoincide,
		State:             ConflictStatePending,
		StageState:        ConflictStageStateReady,
		StageDirName:      stageCoincide,
		StagedFingerprint: fpCoincide,
	}); err != nil {
		t.Fatal(err)
	}

	// B6 (Safety negative #3): Real edit-revision summary ("已产生新编辑版本") -> MUST remain pending!
	const xEditRevID = "1990000000000009406"
	xEditRevDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "forwards", xEditRevID)
	xEditRevMF := writeVerifiedLocalFile(t, xEditRevDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	if _, err := b.lib.SaveItem(xEditRevDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xEditRevID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Origin rev text",
		Desc:                 "",
		Text:                 "",
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Origin:               &library.ItemOrigin{Site: "x", ID: "1990000000000009496", Text: "Origin rev text"},
		Media:                []library.MediaFile{xEditRevMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_940601", Image: "images/01.jpg", Width: 800, Height: 600}},
		AssetIDs:             []string{"3_940601"},
	}); err != nil {
		t.Fatal(err)
	}
	fpEditRev := download.WorkConflictFingerprint("x", "dynamic", xEditRevID, []string{"3_940601"}, 1, 1, 0, "Origin rev text")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:" + xEditRevID,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xEditRevID,
		Title:             "Origin rev text",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站当前 1 项媒体（源站帖子已产生新编辑版本（共 1 次编辑））",
		RemoteFingerprint: fpEditRev,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// B7 (Safety negative #4): Non-empty local body text -> MUST remain pending!
	const xNonEmptyID = "1990000000000009407"
	xNonEmptyDir := filepath.Join(b.lib.CacheDir(), "x", "1000000000000009099", "forwards", xNonEmptyID)
	xNonEmptyMF := writeVerifiedLocalFile(t, xNonEmptyDir, "images/01.jpg", imgBytes, "image", 800, 600, 0)
	if _, err := b.lib.SaveItem(xNonEmptyDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xNonEmptyID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Origin non-empty",
		Desc:                 "Local original commentary",
		Text:                 "Local original commentary",
		CachedAt:             origCachedAt,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "1000000000000009099", Name: "合成X作者"},
		Origin:               &library.ItemOrigin{Site: "x", ID: "1990000000000009497", Text: "Origin non-empty"},
		Media:                []library.MediaFile{xNonEmptyMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_940701", Image: "images/01.jpg", Width: 800, Height: 600}},
		AssetIDs:             []string{"3_940701"},
	}); err != nil {
		t.Fatal(err)
	}
	fpNonEmpty := download.WorkConflictFingerprint("x", "dynamic", xNonEmptyID, []string{"3_940701"}, 0, 1, 0, "Origin non-empty")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:" + xNonEmptyID,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xNonEmptyID,
		Title:             "Origin non-empty",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体（1 张图片）",
		RemoteSummary:     "源站当前 1 项媒体（正文内容已编辑）",
		RemoteFingerprint: fpNonEmpty,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatal(err)
	}

	// Run offline reconciliation via ListCacheConflicts (0 network calls).
	list, err := b.ListCacheConflicts()
	if err != nil {
		t.Fatalf("ListCacheConflicts: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("expected 4 genuine/safety conflicts remaining (B4-B7), got %d: %+v", len(list), list)
	}
	remaining := make(map[string]bool, len(list))
	for _, r := range list {
		remaining[r.ItemKey] = true
	}
	for _, wantKey := range []string{
		"x:dynamic:" + xRealAddID,
		"x:dynamic:" + xCoincideID,
		"x:dynamic:" + xEditRevID,
		"x:dynamic:" + xNonEmptyID,
	} {
		if !remaining[wantKey] {
			t.Fatalf("safety negative conflict %s was wrongly dismissed! remaining=%v", wantKey, remaining)
		}
	}

	// Verify dismissed stage dir was removed while preserved stage dirs remain intact.
	if _, err := os.Stat(filepath.Join(xPreventDir, stageXFalse)); !os.IsNotExist(err) {
		t.Fatalf("expected dismissed stage dir %s to be deleted, stat err=%v", stageXFalse, err)
	}
	if _, err := os.Stat(filepath.Join(xRealAddDir, stageRealAdd)); err != nil {
		t.Fatalf("expected preserved stage dir %s to remain intact, err=%v", stageRealAdd, err)
	}
	if _, err := os.Stat(filepath.Join(xCoincideDir, stageCoincide)); err != nil {
		t.Fatalf("expected preserved non-empty V2 stage dir %s to remain intact, err=%v", stageCoincide, err)
	}
	// Verify dismissed local item metadata and media bytes were untouched.
	gotAfter, ok, err := b.lib.GetItem(savedXQuote.ItemKey)
	if err != nil || !ok || gotAfter.CachedAt != origCachedAt || gotAfter.Title != "Quoted origin summer note" || gotAfter.Text != "" {
		t.Fatalf("dismissed X item unexpectedly altered: ok=%v err=%v meta=%+v", ok, err, gotAfter)
	}
	if rawImg, err := os.ReadFile(filepath.Join(xPreventDir, "images", "01.jpg")); err != nil || string(rawImg) != string(imgBytes) {
		t.Fatalf("dismissed X image unexpectedly altered: err=%v", err)
	}
}

func TestLiveInspectAndDiffRefreshAutoDismissLegacyEmptyBodyFallbackTitleConflict(t *testing.T) {
	t.Parallel()
	h := newXServiceTestHarness(t, nil)
	h.loginX(t)

	const xLegacyID = "1990000000000009501"
	const xOrigID = "1990000000000009500"
	const origCachedAt = "2026-04-05T10:00:00Z"

	origTweetJSON := fmt.Sprintf(`{
		"__typename": "Tweet",
		"rest_id": %q,
		"core": {"user_results": {"result": %s}},
		"legacy": {
			"id_str": %q,
			"full_text": "Quoted origin caption https://t.co/synthOrigImg",
			"created_at": "Sat Nov 21 14:00:00 +0000 2026",
			"extended_entities": {
				"media": [
					{"id_str": "950001", "media_key": "3_950001", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/synth9500a.jpg", "url": "https://t.co/synthOrigImg", "original_info": {"width": 1, "height": 1}}
				]
			}
		}
	}`, xOrigID, synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, h.xSrv.URL+"/xcdn/creator_avatar.png", "bio", 10), xOrigID)

	quoteTweetJSON := fmt.Sprintf(`{
		"__typename": "Tweet",
		"rest_id": %q,
		"core": {"user_results": {"result": %s}},
		"quoted_status_result": {"result": %s},
		"legacy": {
			"id_str": %q,
			"is_quote_status": true,
			"quoted_status_id_str": %q,
			"full_text": "https://t.co/synthQuoteImg",
			"created_at": "Sat Nov 21 15:00:00 +0000 2026",
			"extended_entities": {
				"media": [
					{"id_str": "950101", "media_key": "3_950101", "type": "photo", "media_url_https": "https://pbs.twimg.com/media/synth9501a.jpg", "url": "https://t.co/synthQuoteImg", "original_info": {"width": 1, "height": 1}}
				]
			}
		}
	}`, xLegacyID, synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, h.xSrv.URL+"/xcdn/creator_avatar.png", "bio", 10), origTweetJSON, xLegacyID, xOrigID)

	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/"+x.OpTweetDetail) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(synthXTweetDetailEnvelope(synthXTweetEntry("tweet-"+xLegacyID, quoteTweetJSON))))
			return true
		}
		return false
	}
	h.mu.Unlock()

	xDir := filepath.Join(h.backend.lib.CacheDir(), "x", synthXCreatorRestID, "forwards", xLegacyID)
	mf1 := writeVerifiedLocalFile(t, xDir, "images/01.jpg", h.pngBytes, "image", 1, 1, 0)
	mf2 := writeVerifiedLocalFile(t, xDir, "images/02.jpg", h.pngBytes, "image", 1, 1, 0)
	mf2.FromOrigin = true
	savedLegacy, err := h.backend.lib.SaveItem(xDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xLegacyID,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Quoted origin caption",
		Desc:                 "",
		Text:                 "",
		DynamicType:          "forward",
		TypeLabel:            "引用帖子",
		URL:                  "https://x.com/synth_creator/status/" + xLegacyID,
		CachedAt:             origCachedAt,
		CacheStandardVersion: 0, // legacy item missing AssetIDs/NotePages[].MediaID
		Author:               library.ItemAuthor{Site: "x", UID: synthXCreatorRestID, Name: synthXCreatorName},
		Origin:               &library.ItemOrigin{Site: "x", ID: xOrigID, Text: "Quoted origin caption"},
		Media:                []library.MediaFile{mf1, mf2},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 1, Height: 1},
			{Index: 2, Kind: "image", FromOrigin: true, Image: "images/02.jpg", Width: 1, Height: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Offline ListCacheConflicts cannot verify SHA-256 without local AssetIDs -> preserves pending conflict.
	const legacyFP = "fp_legacy_no_asset_ids_9501"
	cID := makeConflictID(savedLegacy.ItemKey)
	stageDir := writeSyntheticConflictStageManifest(t, xDir, cID, legacyFP, savedLegacy)
	rec, _, err := h.backend.conflicts.recordOrUpdate(cacheConflictRecord{
		ID:                cID,
		ItemKey:           savedLegacy.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xLegacyID,
		Title:             "Quoted origin caption",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 2 项媒体（2 张图片）",
		RemoteSummary:     "源站当前 2 项媒体（正文内容已编辑）",
		RemoteFingerprint: legacyFP,
		State:             ConflictStatePending,
		StageState:        ConflictStageStateReady,
		StageDirName:      stageDir,
		StagedFingerprint: legacyFP,
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.backend.PendingCacheConflictCount() != 1 {
		t.Fatalf("expected offline check to preserve legacy std=0 conflict, got count=%d", h.backend.PendingCacheConflictCount())
	}

	// 2. RefreshCacheConflictDiff (live probe) proves empty text + identical media -> AutoResolved=true & stage dir removed!
	diff, err := h.backend.RefreshCacheConflictDiff(context.Background(), rec.ID)
	if err != nil {
		t.Fatalf("RefreshCacheConflictDiff: %v", err)
	}
	if diff.RemoteError != "" || !diff.AutoResolved {
		t.Fatalf("expected live RefreshCacheConflictDiff AutoResolved=true, got err=%q auto=%v diff=%+v", diff.RemoteError, diff.AutoResolved, diff)
	}
	if h.backend.PendingCacheConflictCount() != 0 {
		t.Fatalf("expected 0 pending conflicts after RefreshCacheConflictDiff, got %d", h.backend.PendingCacheConflictCount())
	}
	if _, err := os.Stat(filepath.Join(xDir, stageDir)); !os.IsNotExist(err) {
		t.Fatalf("expected stage dir %s deleted after live auto-resolve, stat err=%v", stageDir, err)
	}

	// 3. Re-seed the same legacy conflict and verify live inspectXCachedPost also auto-dismisses it cleanly.
	stageDir2 := writeSyntheticConflictStageManifest(t, xDir, cID, legacyFP, savedLegacy)
	if _, _, err := h.backend.conflicts.recordOrUpdate(cacheConflictRecord{
		ID:                cID,
		ItemKey:           savedLegacy.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          xLegacyID,
		Title:             "Quoted origin caption",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 2 项媒体（2 张图片）",
		RemoteSummary:     "源站当前 2 项媒体（正文内容已编辑）",
		RemoteFingerprint: legacyFP,
		State:             ConflictStatePending,
		StageState:        ConflictStageStateReady,
		StageDirName:      stageDir2,
		StagedFingerprint: legacyFP,
	}); err != nil {
		t.Fatal(err)
	}
	livePost := x.Post{
		ID:      xLegacyID,
		Author:  x.AuthorSummary{RestID: synthXCreatorRestID, ScreenName: synthXCreatorHandle, Name: synthXCreatorName},
		Text:    "",
		IsQuote: true,
		Media: []x.MediaItem{
			{Index: 1, MediaKey: "3_950101", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/synth9501a.jpg", Width: 1, Height: 1},
		},
		Quoted: &x.Post{
			ID:     xOrigID,
			Author: x.AuthorSummary{RestID: synthXCreatorRestID, ScreenName: synthXCreatorHandle, Name: synthXCreatorName},
			Text:   "Quoted origin caption",
			Media: []x.MediaItem{
				{Index: 1, MediaKey: "3_950001", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/synth9500a.jpg", Width: 1, Height: 1},
			},
		},
	}
	dec := h.backend.inspectXCachedPost(livePost, savedLegacy, QueueOriginFullCache)
	if dec.action != inspectSkipNoOp {
		t.Fatalf("inspectXCachedPost(legacy empty-body quote) = %v conflict=%+v, want inspectSkipNoOp", dec.action, dec.conflict)
	}
	if h.backend.PendingCacheConflictCount() != 0 {
		t.Fatalf("expected live inspectXCachedPost to dismiss legacy empty-body conflict, got count=%d", h.backend.PendingCacheConflictCount())
	}
	if _, err := os.Stat(filepath.Join(xDir, stageDir2)); !os.IsNotExist(err) {
		t.Fatalf("expected stage dir %s deleted after live inspect dismiss, stat err=%v", stageDir2, err)
	}
}
