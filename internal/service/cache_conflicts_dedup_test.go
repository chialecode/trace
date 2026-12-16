package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/weibo"
)

func TestBilibiliDynamicInspectURLKeyReconciliation(t *testing.T) {
	t.Parallel()
	b := &Backend{}

	// 1. Bilibili CDN shard rotation (http://i0.hdslb.com -> https://i2.hdslb.com)
	//    stays parity-aligned with internal/download across same-count, superset, and pure deletion.
	localShard := library.ItemMetadata{
		ItemKey:              "bilibili:dynamic:770101",
		Site:                 "bilibili",
		Kind:                 "dynamic",
		ID:                   "dynamic:770101",
		Status:               "complete",
		Title:                "B站分片图",
		Text:                 "正文",
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: "http://i0.hdslb.com/bfs/new_dyn/picA.jpg@640w.webp"},
			{Role: "image", Path: "images/02.jpg", Source: "https://i1.hdslb.com/bfs/new_dyn/picB.jpg"},
		},
	}

	sameRotated := bilibili.DynamicItem{
		ID: "770101", Title: "B站分片图", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i2.hdslb.com/bfs/new_dyn/picA.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/picB.jpg@1000w.webp"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(sameRotated, localShard, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("Bilibili CDN shard rotation same-count = %+v, want inspectSkipNoOp", dec)
	}

	supersetRotated := bilibili.DynamicItem{
		ID: "770101", Title: "B站分片图", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i2.hdslb.com/bfs/new_dyn/picA.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/picB.jpg"},
			{URL: "https://i1.hdslb.com/bfs/new_dyn/picC.jpg"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(supersetRotated, localShard, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("Bilibili CDN shard rotation superset = %+v, want inspectEnqueue", dec)
	}

	pureDelRotated := bilibili.DynamicItem{
		ID: "770101", Title: "B站分片图", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i2.hdslb.com/bfs/new_dyn/picB.jpg"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(pureDelRotated, localShard, QueueOriginFullCache); dec.action == inspectConflict {
		t.Fatalf("Bilibili CDN shard rotation pure deletion emitted conflict: %+v", dec.conflict)
	}

	// 2. Distinct third-party hosts sharing the same path MUST conflict across same-count,
	//    superset attempt, and pure-deletion attempt (closing urlCleanPath false-match gap).
	localThirdParty := localShard
	localThirdParty.Media = []library.MediaFile{
		{Role: "image", Path: "images/01.jpg", Source: "https://cdn-a.example/img/01.jpg"},
		{Role: "image", Path: "images/02.jpg", Source: "https://cdn-a.example/img/02.jpg"},
	}

	thirdPartySameCount := bilibili.DynamicItem{
		ID: "770101", Title: "B站分片图", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://cdn-b.example/img/01.jpg"},
			{URL: "https://cdn-a.example/img/02.jpg"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(thirdPartySameCount, localThirdParty, QueueOriginFullCache); dec.action != inspectConflict || dec.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("distinct host same-path same-count = %+v, want ConflictReasonMedia", dec)
	}

	thirdPartySupersetAttempt := bilibili.DynamicItem{
		ID: "770101", Title: "B站分片图", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://cdn-b.example/img/01.jpg"},
			{URL: "https://cdn-a.example/img/02.jpg"},
			{URL: "https://cdn-a.example/img/03.jpg"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(thirdPartySupersetAttempt, localThirdParty, QueueOriginFullCache); dec.action != inspectConflict || dec.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("distinct host same-path superset attempt = %+v, want ConflictReasonMedia", dec)
	}

	thirdPartyPureDelAttempt := bilibili.DynamicItem{
		ID: "770101", Title: "B站分片图", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://cdn-b.example/img/01.jpg"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(thirdPartyPureDelAttempt, localThirdParty, QueueOriginFullCache); dec.action != inspectConflict || dec.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("distinct host same-path pure-del attempt = %+v, want ConflictReasonMedia", dec)
	}
}

func TestEffectiveBiliDynamicMediaAndLivePhotoKeyReconciliation(t *testing.T) {
	t.Parallel()
	b := &Backend{}

	// 1. effectiveBiliDynamicMedia folds hdslb.com shards (preserving LiveURL/dims)
	//    while keeping distinct third-party hosts with identical path separate.
	effShards, _ := effectiveBiliDynamicMedia(bilibili.DynamicItem{
		ID: "770102",
		Images: []bilibili.DynamicMedia{
			{URL: "http://i0.hdslb.com/bfs/new_dyn/picA.jpg@640w.webp"},
		},
		Origin: &bilibili.DynamicItem{
			ID: "770100",
			Images: []bilibili.DynamicMedia{
				{URL: "https://i2.hdslb.com/bfs/new_dyn/picA.jpg", LiveURL: "https://upos-sz-mirrorcos.bilivideo.com/liveA.mp4", Width: 1080, Height: 1440},
			},
		},
	})
	if len(effShards) != 1 || effShards[0].LiveURL == "" || effShards[0].Width != 1080 {
		t.Fatalf("effectiveBiliDynamicMedia(hdslb shards) = %+v, want 1 merged image with LiveURL/dims", effShards)
	}

	effDistinctHosts, _ := effectiveBiliDynamicMedia(bilibili.DynamicItem{
		ID: "770103",
		Images: []bilibili.DynamicMedia{
			{URL: "https://cdn-a.example/img/01.jpg"},
		},
		Origin: &bilibili.DynamicItem{
			ID: "770100",
			Images: []bilibili.DynamicMedia{
				{URL: "https://cdn-b.example/img/01.jpg"},
			},
		},
	})
	if len(effDistinctHosts) != 2 {
		t.Fatalf("effectiveBiliDynamicMedia(distinct third-party hosts) = %d images, want 2", len(effDistinctHosts))
	}

	// 2. LivePhoto lookup map stays host-distinct for third-party URLs (so slot 1 missing
	//    Motion is not masked by slot 2 sharing the same path on another host) and folds
	//    hdslb.com shards (so already-cached Motion does not re-enqueue on shard rotation).
	localDistinctLive := library.ItemMetadata{
		ItemKey:              "bilibili:dynamic:770104",
		Site:                 "bilibili",
		Kind:                 "dynamic",
		ID:                   "dynamic:770104",
		Status:               "complete",
		Title:                "实况分主机",
		Text:                 "正文",
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: "https://cdn-a.example/img/01.jpg", Motion: ""},
			{Role: "image", Path: "images/02.jpg", Source: "https://cdn-b.example/img/01.jpg", Motion: "images/02_live.mp4"},
		},
	}
	remoteDistinctLive := bilibili.DynamicItem{
		ID: "770104", Title: "实况分主机", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://cdn-a.example/img/01.jpg", LiveURL: "https://upos-sz-mirrorcos.bilivideo.com/live01.mp4"},
			{URL: "https://cdn-b.example/img/01.jpg"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(remoteDistinctLive, localDistinctLive, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("missing LivePhoto on cdn-a must not be masked by cdn-b same-path Motion: got %+v, want inspectEnqueue", dec)
	}

	localShardLive := library.ItemMetadata{
		ItemKey:              "bilibili:dynamic:770105",
		Site:                 "bilibili",
		Kind:                 "dynamic",
		ID:                   "dynamic:770105",
		Status:               "complete",
		Title:                "实况分片",
		Text:                 "正文",
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: "http://i0.hdslb.com/bfs/new_dyn/live01.jpg", Motion: "images/01_live.mp4"},
		},
	}
	remoteShardLive := bilibili.DynamicItem{
		ID: "770105", Title: "实况分片", Text: "正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i2.hdslb.com/bfs/new_dyn/live01.jpg", LiveURL: "https://upos-sz-mirrorcos.bilivideo.com/live01.mp4"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(remoteShardLive, localShardLive, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("cached LivePhoto across hdslb shard rotation = %+v, want inspectSkipNoOp", dec)
	}
}

func TestWeiboPureHelpersParityWithoutSyntheticShims(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// 1. compareWeiboVideoQualityInDirAt delegates cleanly to download.CompareWeiboVideoQuality
	//    including ShortEdge fallback when Label/QualityLabel are empty.
	local720 := &library.DouyinVideoInfo{
		File:        "video.mp4",
		QualityName: "720P",
		Gear:        "720P",
	}
	if up, down := compareWeiboVideoQualityInDirAt("", local720, &weibo.VideoStream{ShortEdge: 1080}, now); !up || down {
		t.Fatalf("ShortEdge 1080 vs local 720P = (%v, %v), want (true, false)", up, down)
	}
	if up, down := compareWeiboVideoQualityInDirAt("", local720, &weibo.VideoStream{ShortEdge: 480}, now); up || !down {
		t.Fatalf("ShortEdge 480 vs local 720P = (%v, %v), want (false, true)", up, down)
	}

	// 2. weiboHasPlaceholderGIFOnDiskWithDir preserves lazy verifiedItemDirCache behavior.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	phGIF := makeServiceGrayPlaceholderGIF(t, 480, 360, 1)
	if err := os.WriteFile(filepath.Join(dir, "images", "01.gif"), phGIF, 0o600); err != nil {
		t.Fatal(err)
	}
	nonGIFMeta := library.ItemMetadata{
		ItemDir: dir,
		Media:   []library.MediaFile{{Role: "image", Path: "images/02.jpg"}},
	}
	dirCache := verifiedItemDirCache{rawDir: dir}
	if weiboHasPlaceholderGIFOnDiskWithDir(nonGIFMeta, &dirCache) {
		t.Fatal("non-GIF item must return false")
	}
	if dirCache.checked {
		t.Fatal("non-GIF item must keep verifiedItemDirCache lazy (checked=false)")
	}
	phMeta := library.ItemMetadata{
		ItemDir: dir,
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.gif", Source: "https://wx1.sinaimg.cn/large/001dead.jpg"}},
	}
	if !weiboHasPlaceholderGIFOnDiskWithDir(phMeta, &dirCache) {
		t.Fatal("placeholder GIF item must return true")
	}
	if !dirCache.checked {
		t.Fatal("expected dirCache.checked=true after verifying placeholder GIF")
	}
	phMetaUnavailable := phMeta
	phMetaUnavailable.Missing = []library.MissingRecord{{Item: "page_01", Reason: download.WeiboImageUnavailableReason}}
	if weiboHasPlaceholderGIFOnDisk(phMetaUnavailable) {
		t.Fatal("unavailable-marked placeholder GIF must return false")
	}

	// 3. nil *Backend buildWeiboWorkPlanForEval / buildXWorkPlanForEval work cleanly without dummy Backend allocations.
	var nilBackend *Backend
	wbPlan := nilBackend.buildWeiboWorkPlanForEval(weibo.Post{
		Mid:  "50991234",
		Text: "纯评估计划",
		Images: []weibo.ImageAsset{
			{Index: 1, PicID: "005Xtest1", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/005Xtest1.jpg"},
		},
	}, "")
	if len(wbPlan.Pages) != 1 || wbPlan.Pages[0].MediaID != "005Xtest1" {
		t.Fatalf("nil-backend buildWeiboWorkPlanForEval pages = %+v, want 1 page with MediaID 005Xtest1", wbPlan.Pages)
	}
}
