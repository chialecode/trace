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

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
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
