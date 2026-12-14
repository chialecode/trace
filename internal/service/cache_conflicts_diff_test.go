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

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

func newDiffTestBackend(t *testing.T, biliBaseURL string) *Backend {
	t.Helper()
	loc := testLocations(t)
	opts := Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	}
	if biliBaseURL != "" {
		opts.BilibiliOpts = bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliBaseURL, PassportBase: biliBaseURL, WWWBase: biliBaseURL,
				SpaceBase: biliBaseURL, DynamicBase: biliBaseURL, LiveAPIBase: biliBaseURL, LiveWebBase: biliBaseURL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		}
	}
	b, err := NewBackend(opts)
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func TestDiffTextSideBySideReconstructsVerbatimAndHighlightsEdits(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		local       string
		remote      string
		wantChanged bool
	}{
		{
			name:        "identical text",
			local:       "原始标题与正文保持不变",
			remote:      "原始标题与正文保持不变",
			wantChanged: false,
		},
		{
			name:        "chinese and ascii inline edit",
			local:       "第一版发布说明：支持 1080P 清晰度，共 2 张配图。",
			remote:      "第二版修订说明：支持 4K HDR 清晰度，新增 3 张配图。",
			wantChanged: true,
		},
		{
			name:        "multiline insertion and deletion",
			local:       "第一行不变\n旧的第二行\n第三行不变",
			remote:      "第一行不变\n新的第二行\n追加第四行\n第三行不变",
			wantChanged: true,
		},
		{
			name:        "empty local",
			local:       "",
			remote:      "新增正文",
			wantChanged: true,
		},
		{
			name:        "empty remote",
			local:       "旧正文",
			remote:      "",
			wantChanged: true,
		},
	}

	concat := func(segs []ConflictTextSegment) string {
		var sb strings.Builder
		for _, s := range segs {
			sb.WriteString(s.Text)
		}
		return sb.String()
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed, locSegs, remSegs := DiffTextSideBySide(tc.local, tc.remote)
			if changed != tc.wantChanged {
				t.Fatalf("changed = %v, want %v", changed, tc.wantChanged)
			}
			if got := concat(locSegs); got != tc.local {
				t.Fatalf("local reconstruction = %q, want %q", got, tc.local)
			}
			if got := concat(remSegs); got != tc.remote {
				t.Fatalf("remote reconstruction = %q, want %q", got, tc.remote)
			}
			if tc.wantChanged {
				hasHighlight := false
				for _, s := range locSegs {
					if s.Kind == "removed" {
						hasHighlight = true
					}
					if s.Kind == "added" {
						t.Fatalf("local side must not emit added segment: %+v", s)
					}
				}
				for _, s := range remSegs {
					if s.Kind == "added" {
						hasHighlight = true
					}
					if s.Kind == "removed" {
						t.Fatalf("remote side must not emit removed segment: %+v", s)
					}
				}
				if !hasHighlight {
					t.Fatalf("expected removed/added highlight segments, got local=%+v remote=%+v", locSegs, remSegs)
				}
			}
		})
	}
}

func TestAlignConflictMediaPairs(t *testing.T) {
	t.Parallel()
	local := []ConflictMediaSideDTO{
		{Kind: "video", Label: "P01 旧版", CID: 101, DurationSec: 120},
		{Kind: "video", Label: "P02 已保留", CID: 102, DurationSec: 90},
	}
	remote := []ConflictMediaSideDTO{
		{Kind: "video", Label: "P01 重制版", CID: 209, DurationSec: 135},
		{Kind: "video", Label: "P02 已保留", CID: 102, DurationSec: 90},
		{Kind: "video", Label: "P03 新增勘误", CID: 210, DurationSec: 45},
	}

	pairs := alignConflictMediaPairs(local, remote)
	if len(pairs) != 3 {
		t.Fatalf("len(pairs) = %d, want 3: %+v", len(pairs), pairs)
	}
	if pairs[0].Status != ConflictDiffStatusChanged || pairs[0].Local == nil || pairs[0].Remote == nil || pairs[0].Local.CID != 101 || pairs[0].Remote.CID != 209 {
		t.Fatalf("pair[0] = %+v, want changed 101 -> 209", pairs[0])
	}
	if pairs[1].Status != ConflictDiffStatusSame || pairs[1].Local == nil || pairs[1].Remote == nil || pairs[1].Local.CID != 102 {
		t.Fatalf("pair[1] = %+v, want same cid=102", pairs[1])
	}
	if pairs[2].Status != ConflictDiffStatusRemoteOnly || pairs[2].Local != nil || pairs[2].Remote == nil || pairs[2].Remote.CID != 210 {
		t.Fatalf("pair[2] = %+v, want remote_only cid=210", pairs[2])
	}
}

func TestInspectCacheConflictDiffRequiresLoginGracefullyAndPreservesLocalSide(t *testing.T) {
	t.Parallel()
	b := newDiffTestBackend(t, "")
	meta := library.ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "video:BV1DIFFTEST1",
		ItemKey: "bilibili:video:BV1DIFFTEST1",
		RawID:   "BV1DIFFTEST1",
		Title:   "本地缓存标题 V1",
		Desc:    "本地缓存简介 V1",
		Status:  "complete",
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 101, Title: "初版分P", Duration: 120, File: "P01.mp4"},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "P01.mp4"},
		},
	}
	if _, err := b.lib.SaveItem(t.TempDir(), meta); err != nil {
		t.Fatal(err)
	}
	rec, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           meta.ItemKey,
		Site:              "bilibili",
		Kind:              "video",
		TargetID:          "BV1DIFFTEST1",
		Title:             meta.Title,
		ReasonKind:        ConflictReasonParts,
		LocalSummary:      "共 1 P（CID 101）",
		RemoteSummary:     "共 2 P（CID 209）",
		RemoteFingerprint: "fp_diff_test_1",
	})
	if err != nil {
		t.Fatal(err)
	}

	diff, err := b.InspectCacheConflictDiff(context.Background(), rec.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff: %v", err)
	}
	if diff.Local.Title != "本地缓存标题 V1" || diff.Local.Text != "本地缓存简介 V1" {
		t.Fatalf("unexpected local diff text: %+v", diff.Local)
	}
	if len(diff.MediaPairs) != 1 || diff.MediaPairs[0].Local == nil || diff.MediaPairs[0].Local.CID != 101 {
		t.Fatalf("expected 1 local media pair, got %+v", diff.MediaPairs)
	}
	if !strings.Contains(diff.RemoteError, "请先登录哔哩哔哩") {
		t.Fatalf("expected login prompt in RemoteError, got %q", diff.RemoteError)
	}
}

func TestInspectCacheConflictDiffBilibiliVideoSideBySideAndZeroURLPersistence(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试登录用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     "BV1DIFFLIVE2",
					"aid":      2002,
					"title":    "测试视频：V2 重制高清版",
					"desc":     "新版简介：修正字幕并补充第二分P。",
					"pic":      "https://i0.hdslb.com/bfs/archive/v2cover.jpg",
					"duration": 210,
					"pubdate":  1700000100,
					"owner":    map[string]any{"mid": 20001, "name": "UP_Diff"},
					"pages": []map[string]any{
						{"cid": 209, "page": 1, "part": "重制第一集", "duration": 150, "dimension": map[string]any{"width": 3840, "height": 2160}},
						{"cid": 210, "page": 2, "part": "勘误补充", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := newDiffTestBackend(t, srv.URL)
	if _, err := b.ImportCookie(context.Background(), "SESSDATA=synth_diff; bili_jct=csrf_diff; DedeUserID=778899", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	meta := library.ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "video:BV1DIFFLIVE2",
		ItemKey: "bilibili:video:BV1DIFFLIVE2",
		RawID:   "BV1DIFFLIVE2",
		Title:   "测试视频：V1 初版",
		Desc:    "旧版简介：初版上传内容。",
		Status:  "complete",
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 101, Title: "初版第一集", Duration: 120, File: "P01.mp4", Video: library.PartVideoInfo{QualityName: "1080P", Codecs: "avc1"}},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "P01.mp4"},
		},
	}
	if _, err := b.lib.SaveItem(t.TempDir(), meta); err != nil {
		t.Fatal(err)
	}
	rec, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           meta.ItemKey,
		Site:              "bilibili",
		Kind:              "video",
		TargetID:          "BV1DIFFLIVE2",
		Title:             meta.Title,
		ReasonKind:        ConflictReasonParts,
		LocalSummary:      "共 1 P（CID 101）",
		RemoteSummary:     "共 2 P（CID 209、210）",
		RemoteFingerprint: "fp_diff_live_2",
	})
	if err != nil {
		t.Fatal(err)
	}

	diff, err := b.InspectCacheConflictDiff(context.Background(), rec.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff: %v", err)
	}
	if diff.RemoteError != "" {
		t.Fatalf("unexpected RemoteError: %q", diff.RemoteError)
	}
	if !diff.TitleChanged || !diff.TextChanged {
		t.Fatalf("expected title & text changes, got titleChanged=%v textChanged=%v", diff.TitleChanged, diff.TextChanged)
	}
	if len(diff.MediaPairs) != 2 {
		t.Fatalf("len(MediaPairs) = %d, want 2: %+v", len(diff.MediaPairs), diff.MediaPairs)
	}
	if diff.MediaPairs[0].Status != ConflictDiffStatusChanged || diff.MediaPairs[0].Local.CID != 101 || diff.MediaPairs[0].Remote.CID != 209 {
		t.Fatalf("pair[0] = %+v", diff.MediaPairs[0])
	}
	if diff.MediaPairs[1].Status != ConflictDiffStatusRemoteOnly || diff.MediaPairs[1].Remote.CID != 210 {
		t.Fatalf("pair[1] = %+v", diff.MediaPairs[1])
	}
	if diff.MediaPairs[0].Remote.RemoteURL != "https://i0.hdslb.com/bfs/archive/v2cover.jpg" {
		t.Fatalf("expected transient remote cover URL, got %q", diff.MediaPairs[0].Remote.RemoteURL)
	}

	raw, err := os.ReadFile(filepath.Join(b.loc.DataDir, "cache-conflicts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "hdslb.com") || strings.Contains(string(raw), "http://") || strings.Contains(string(raw), "https://") {
		t.Fatalf("cache-conflicts.json must never persist URLs: %s", string(raw))
	}
}

func TestExtractLocalDiffTextAndMediaSiteParity(t *testing.T) {
	t.Parallel()
	// 1. X thread text must not duplicate meta.Text and must suppress synthetic meta.Title.
	xMeta := library.ItemMetadata{
		Site:    "x",
		Kind:    "dynamic",
		ItemKey: "x:dynamic:1002",
		Title:   "合成摘要标题（截断自正文）",
		Text:    "Anc text\n\nFocal text\n\nReply text",
		Thread: []library.ItemThreadPart{
			{ID: "1001", Text: "Anc text"},
			{ID: "1002", Text: "Focal text"},
			{ID: "1003", Text: "Reply text"},
		},
	}
	xTitle, xBody := extractLocalDiffText(xMeta)
	if xTitle != "" {
		t.Fatalf("expected empty title for X post, got %q", xTitle)
	}
	if xBody != "Anc text\n\nFocal text\n\nReply text" {
		t.Fatalf("unexpected X thread body (must not duplicate): %q", xBody)
	}

	// 2. Weibo non-video post suppresses synthetic title, while standalone video keeps real title.
	wbPostTitle, wbPostBody := extractLocalDiffText(library.ItemMetadata{
		Site:  "weibo",
		Kind:  "dynamic",
		Title: "微博截断标题",
		Text:  "微博正文内容",
	})
	if wbPostTitle != "" || wbPostBody != "微博正文内容" {
		t.Fatalf("weibo non-video = (%q, %q), want (\"\", \"微博正文内容\")", wbPostTitle, wbPostBody)
	}
	wbVidTitle, _ := extractLocalDiffText(library.ItemMetadata{
		Site:  "weibo",
		Kind:  "video",
		Title: "独立微博视频标题",
		Text:  "宿主正文",
	})
	if wbVidTitle != "独立微博视频标题" {
		t.Fatalf("weibo video title = %q, want 独立微博视频标题", wbVidTitle)
	}

	// 3. Mixed retweet holding both NotePages and DouyinVideo must extract both.
	mixedMedia := extractLocalDiffMedia(library.ItemMetadata{
		Site:    "weibo",
		Kind:    "dynamic",
		ItemKey: "weibo:dynamic:555",
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "page_01.jpg", MediaID: "pic_outer_1", Width: 1080, Height: 1080},
		},
		DouyinVideo: &library.DouyinVideoInfo{
			File:    "video.mp4",
			MediaID: "1034_origin_vid",
			Width:   1920,
			Height:  1080,
		},
	})
	if len(mixedMedia) != 2 || mixedMedia[0].MediaID != "pic_outer_1" || mixedMedia[1].MediaID != "1034_origin_vid" {
		t.Fatalf("expected both NotePages and DouyinVideo extracted, got %+v", mixedMedia)
	}

	// 4. Bilibili dynamic linked videos in meta.Videos must align with remote v.BVID.
	dynLocal := extractLocalDiffMedia(library.ItemMetadata{
		Site:    "bilibili",
		Kind:    "dynamic",
		ItemKey: "bilibili:dynamic:9001",
		Media:   []library.MediaFile{{Role: "cover", Path: "cover.jpg"}},
		Videos:  []string{"video:BV1LINKED123"},
	})
	dynRemote := []ConflictMediaSideDTO{{
		Kind:    "video",
		Label:   "关联视频标题",
		MediaID: "BV1LINKED123",
	}}
	dynPairs := alignConflictMediaPairs(dynLocal, dynRemote)
	if len(dynPairs) != 1 || dynPairs[0].Status != ConflictDiffStatusSame || dynPairs[0].Local == nil || dynPairs[0].Remote == nil {
		t.Fatalf("expected linked video pair to align as same, got %+v", dynPairs)
	}

	// 5. Portrait height-only upgrade must classify as upgradeable.
	portraitStatus := classifyMediaPairStatus(
		ConflictMediaSideDTO{Kind: "video", Width: 720, Height: 960, MediaID: "m1"},
		ConflictMediaSideDTO{Kind: "video", Width: 720, Height: 1280, MediaID: "m1"},
	)
	if portraitStatus != ConflictDiffStatusUpgradeable {
		t.Fatalf("portrait height upgrade status = %q, want %q", portraitStatus, ConflictDiffStatusUpgradeable)
	}
}

func TestConflictDiffMediaIDParityForDouyinWeiboAndX(t *testing.T) {
	t.Parallel()
	// 1. Douyin live photo note (even if Kind != WorkKindNote when Pages populated) uses douyinPageMediaID(pg),
	// and single video falls back to Video.URI via douyinDetailMediaID(detail).
	dyDetail := &douyin.WorkDetail{
		Kind: douyin.WorkKindVideo,
		Pages: []douyin.NotePage{
			{
				Index:       1,
				Kind:        douyin.NotePageLivePhoto,
				URI:         "img_uri_1",
				ImageURLs:   []string{"https://example.invalid/live.jpg"},
				VideoStream: &douyin.SelectedVODStream{URI: "vid_uri_1"},
			},
		},
	}
	dyRemote := extractDouyinRemoteDiffMedia(dyDetail)
	if len(dyRemote) != 1 || dyRemote[0].MediaID != douyinPageMediaID(dyDetail.Pages[0]) || !dyRemote[0].LivePhoto {
		t.Fatalf("unexpected Douyin note remote media: %+v", dyRemote)
	}
	dyVidDetail := &douyin.WorkDetail{
		Kind:  douyin.WorkKindVideo,
		Video: &douyin.SelectedVODStream{URI: "video_uri_fallback", Width: 1080, Height: 1920},
	}
	dyVidRemote := extractDouyinRemoteDiffMedia(dyVidDetail)
	if len(dyVidRemote) != 1 || dyVidRemote[0].MediaID != library.SanitizeMediaToken("video_uri_fallback") {
		t.Fatalf("unexpected Douyin video remote media: %+v", dyVidRemote)
	}

	// 2. Weibo mixed post uses weiboImageMediaID (ObjectID priority for MediaKindVideo) + video.
	wbPost := &weibo.Post{
		Mid:  "501",
		Text: "混排微博",
		Images: []weibo.ImageAsset{
			{Kind: weibo.MediaKindVideo, PicID: "pic_ignored", ObjectID: "1034:999", URL: "https://example.invalid/v.jpg", Width: 720, Height: 1280},
		},
		Video: &weibo.VideoAsset{
			ObjectID: "1034:888",
			CoverURL: "https://example.invalid/c.jpg",
			Selected: &weibo.VideoStream{QualityLabel: "1080P", Width: 1920, Height: 1080},
		},
	}
	wbRemote := extractWeiboPostRemoteDiffMedia(wbPost)
	if len(wbRemote) != 2 || wbRemote[0].MediaID != library.SanitizeMediaToken("1034:999") || wbRemote[1].MediaID != library.SanitizeMediaToken("1034:888") {
		t.Fatalf("unexpected Weibo remote media: %+v", wbRemote)
	}

	// 3. X thread text (ancestors + focal + replies) & retweet/quote/thread remote media via EffectiveMediaWithOrigin.
	xPost := &x.Post{
		ID:        "2002",
		Text:      "Focal tweet",
		IsRetweet: true,
		Retweeted: &x.Post{
			ID:   "2000",
			Text: "Origin retweet",
			Media: []x.MediaItem{
				{Kind: x.MediaKindPhoto, MediaKey: "3_origin_photo", ImageURL: "https://pbs.twimg.com/media/origin.jpg", Width: 1200, Height: 800},
			},
		},
		ThreadAncestors: []x.Post{
			{
				ID:   "2001",
				Text: "Ancestor tweet",
				Media: []x.MediaItem{
					{Kind: x.MediaKindPhoto, MediaKey: "3_anc_photo", ImageURL: "https://pbs.twimg.com/media/anc.jpg", Width: 800, Height: 600},
				},
			},
		},
		Thread: []x.Post{
			{
				ID:   "2003",
				Text: "Reply tweet",
				Media: []x.MediaItem{
					{Kind: x.MediaKindVideo, MediaKey: "7_reply_vid", ImageURL: "https://pbs.twimg.com/media/vid.jpg", DurationSec: 15, Width: 1280, Height: 720},
				},
			},
		},
	}
	xText, xMedia := extractXRemoteDiffTextAndMedia(xPost)
	if xText != "Ancestor tweet\n\nFocal tweet\n\nReply tweet" {
		t.Fatalf("unexpected X remote thread text: %q", xText)
	}
	if len(xMedia) != 3 || xMedia[0].MediaID != "3_anc_photo" || xMedia[1].MediaID != "3_origin_photo" || xMedia[2].MediaID != "7_reply_vid" {
		t.Fatalf("unexpected X remote media: %+v", xMedia)
	}
}

func TestInspectCacheConflictDiffWeiboLinksAndLiveLegacyAutoResolve(t *testing.T) {
	t.Parallel()
	const cid = "100808c9a1f5c18abbfc31cecd32f45a14ddc1"
	const oriURL = "sinaweibo://pageinfo?containerid=" + cid + "&extparam=合成超话"
	const postEditedID = "5090000000000301"
	const postLegacyID = "5090000000000302"
	mblogEdited, err := weibo.MidToMblogID(postEditedID)
	if err != nil {
		t.Fatal(err)
	}
	mblogLegacy, err := weibo.MidToMblogID(postLegacyID)
	if err != nil {
		t.Fatal(err)
	}

	wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"uid":"510000001","screen_name":"微博登录号"}}`)
		case "/ajax/profile/info":
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"user":{"id":510000001,"idstr":"510000001","screen_name":"微博登录号"}}}`)
		case "/ajax/statuses/show":
			id := r.URL.Query().Get("id")
			switch id {
			case mblogEdited, postEditedID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":         1,
					"idstr":      postEditedID,
					"mblogid":    mblogEdited,
					"created_at": "Sat Nov 21 15:00:00 +0800 2026",
					"text_raw":   "#合成[超话]# 新版修订正文，详见 http://t.cn/A6DOC99",
					"url_struct": []map[string]any{
						{"short_url": "http://t.cn/A6SUP99", "ori_url": oriURL, "url_title": "合成超话"},
						{"short_url": "http://t.cn/A6DOC99", "long_url": "https://example.com/spec", "url_title": "规范说明"},
						{"short_url": "http://t.cn/A6SIGN9", "long_url": "https://f.video.weibocdn.com/a.mp4?ssig=secret&Expires=1", "url_title": "签名视频"},
					},
					"user": map[string]any{"idstr": "51001", "screen_name": "测试博主"},
				})
			case mblogLegacy, postLegacyID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":         1,
					"idstr":      postLegacyID,
					"mblogid":    mblogLegacy,
					"created_at": "Sat Nov 21 15:00:00 +0800 2026",
					"text_raw":   "#合成[超话]# 正文完全未改",
					"pic_ids":    []string{"005XpicLegacyImg"},
					"pic_infos": map[string]any{
						"005XpicLegacyImg": map[string]any{
							"pic_id": "005XpicLegacyImg",
							"type":   "pic",
							"large":  map[string]any{"url": "https://wx1.sinaimg.cn/large/005XpicLegacyImg.jpg", "width": 800, "height": 600},
						},
					},
					"url_struct": []map[string]any{
						{"short_url": "http://t.cn/A6SUP98", "ori_url": oriURL, "url_title": "合成超话"},
					},
					"user": map[string]any{"idstr": "51001", "screen_name": "测试博主"},
				})
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer wbSrv.Close()

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:  wbSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:  wbSrv.URL + "/ajax/profile/info",
				StatusesShow: wbSrv.URL + "/ajax/statuses/show",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()

	if _, err := b.LoginWithCookie(context.Background(), "weibo", "SUB=synth_wb_diff; SUBP=synth_subp", ""); err != nil {
		t.Fatalf("LoginWithCookie weibo: %v", err)
	}

	// Case 1: Genuine Weibo text edit surfaces both LocalLinks (extracted from legacy text) and RemoteLinks (safe only).
	dirEdited := filepath.Join(b.lib.CacheDir(), "weibo", "51001", "posts", postEditedID)
	if _, err := b.lib.SaveItem(dirEdited, library.ItemMetadata{
		Version:  1,
		ID:       "dynamic:" + postEditedID,
		Site:     "weibo",
		Kind:     "dynamic",
		Status:   "complete",
		Title:    "旧版标题",
		Text:     "合成超话 (" + oriURL + ")\n旧版原始正文",
		Desc:     "合成超话 (" + oriURL + ")\n旧版原始正文",
		URL:      "https://weibo.com/51001/" + postEditedID,
		CachedAt: "2026-03-02T09:00:00Z",
		Author:   library.ItemAuthor{Site: "weibo", UID: "51001", Name: "测试博主"},
	}); err != nil {
		t.Fatal(err)
	}
	recEdited, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "weibo:dynamic:" + postEditedID,
		Site:              "weibo",
		Kind:              "dynamic",
		TargetID:          postEditedID,
		Title:             "旧版标题",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "纯文字微博",
		RemoteSummary:     "源站微博正文内容已修改",
		RemoteFingerprint: "fp_real_weibo_edit_301",
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}

	diffEdited, err := b.InspectCacheConflictDiff(context.Background(), recEdited.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(edited): %v", err)
	}
	if diffEdited.AutoResolved || !diffEdited.TextChanged {
		t.Fatalf("expected real edit to remain unresolved with TextChanged=true, got auto=%v changed=%v", diffEdited.AutoResolved, diffEdited.TextChanged)
	}
	if len(diffEdited.LocalLinks) != 1 || diffEdited.LocalLinks[0] != (TextLinkDTO{Label: "合成超话", URL: "https://weibo.com/p/" + cid}) {
		t.Fatalf("LocalLinks = %+v", diffEdited.LocalLinks)
	}
	if len(diffEdited.RemoteLinks) != 2 ||
		diffEdited.RemoteLinks[0] != (TextLinkDTO{Label: "合成超话", URL: "https://weibo.com/p/" + cid}) ||
		diffEdited.RemoteLinks[1] != (TextLinkDTO{Label: "规范说明", URL: "https://example.com/spec"}) {
		t.Fatalf("RemoteLinks = %+v (must exclude signed media URL)", diffEdited.RemoteLinks)
	}

	// Case 2: Pre-DEC-076 image post without AssetIDs/MediaID auto-resolves during live ConflictDiff review.
	dirLegacy := filepath.Join(b.lib.CacheDir(), "weibo", "51001", "posts", postLegacyID)
	imgMF := writeVerifiedLocalFile(t, dirLegacy, "images/01.jpg", []byte("IMG_V1_SAFE"), "image", 800, 600, 0)
	const origLegacyCachedAt = "2026-03-01T07:00:00Z"
	if _, err := b.lib.SaveItem(dirLegacy, library.ItemMetadata{
		Version:   1,
		ID:        "dynamic:" + postLegacyID,
		Site:      "weibo",
		Kind:      "dynamic",
		Status:    "complete",
		Title:     "合成超话 (" + oriURL + ")",
		Text:      "合成超话 (" + oriURL + ")\n正文完全未改",
		Desc:      "合成超话 (" + oriURL + ")\n正文完全未改",
		URL:       "https://weibo.com/51001/" + postLegacyID,
		CachedAt:  origLegacyCachedAt,
		Author:    library.ItemAuthor{Site: "weibo", UID: "51001", Name: "测试博主"},
		Media:     []library.MediaFile{imgMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 800, Height: 600}}, // no MediaID, no AssetIDs
	}); err != nil {
		t.Fatal(err)
	}
	recLegacy, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "weibo:dynamic:" + postLegacyID,
		Site:              "weibo",
		Kind:              "dynamic",
		TargetID:          postLegacyID,
		Title:             "旧缓存图博误报",
		ReasonKind:        ConflictReasonText,
		LocalSummary:      "共 1 项媒体",
		RemoteSummary:     "源站微博正文内容已修改",
		RemoteFingerprint: "fp_pre_dec076_with_remote_picid",
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}

	diffLegacy, err := b.InspectCacheConflictDiff(context.Background(), recLegacy.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(legacy): %v", err)
	}
	if !diffLegacy.AutoResolved {
		t.Fatalf("expected live review of pre-DEC-076 legacy inline URL conflict to AutoResolved=true")
	}
	migrated, ok, err := b.lib.GetItem("weibo:dynamic:" + postLegacyID)
	if err != nil || !ok || migrated.CachedAt != origLegacyCachedAt || migrated.Text != "合成超话\n正文完全未改" || len(migrated.Links) != 1 || migrated.Links[0].URL != "https://weibo.com/p/"+cid {
		t.Fatalf("migrated pre-DEC-076 item mismatch: ok=%v err=%v meta=%+v", ok, err, migrated)
	}
	rem, _ := b.ListCacheConflicts()
	if len(rem) != 1 || rem[0].ItemKey != "weibo:dynamic:"+postEditedID {
		t.Fatalf("expected only edited conflict to remain, got %+v", rem)
	}
}

func TestInspectCacheConflictDiffBilibiliDynamicLinkedVideosResolution(t *testing.T) {
	t.Parallel()
	const (
		dynForwardID = "9900000009401"
		dynMixedID   = "9900000009402"
		dynDupID     = "9900000009403"
		bvSingle     = "BV1SYN9401A"
		bvMultiP     = "BV1SYN9402B"
		bvUncached   = "BV1SYN9403C"
		bvPartial    = "BV1SYN9404D"
		bvDup        = "BV1SYN9405E"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试登录用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/polymer/web-dynamic/v1/detail":
			id := r.URL.Query().Get("id")
			switch id {
			case dynForwardID:
				// Remote forward dynamic now has 0 linked videos (original video removed/unavailable).
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"item": map[string]any{
							"id_str": dynForwardID,
							"type":   "DYNAMIC_TYPE_FORWARD",
							"modules": map[string]any{
								"module_author":  map[string]any{"mid": 20091, "name": "转发作者", "pub_ts": 1763802200},
								"module_dynamic": map[string]any{"desc": map[string]any{"text": "转发这条关联视频"}},
							},
						},
					},
				})
			case dynMixedID:
				// Remote dynamic removed linked videos while keeping its first photo.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"item": map[string]any{
							"id_str": dynMixedID,
							"type":   "DYNAMIC_TYPE_DRAW",
							"modules": map[string]any{
								"module_author": map[string]any{"mid": 20092, "name": "图文作者", "pub_ts": 1763802300},
								"module_dynamic": map[string]any{
									"desc": map[string]any{"text": "图文与多关联视频动态"},
									"major": map[string]any{
										"type": "MAJOR_TYPE_DRAW",
										"draw": map[string]any{
											"items": []map[string]any{
												{"src": "https://i0.hdslb.com/bfs/new_dyn/mixed_pic_01.jpg", "width": 1200, "height": 800},
											},
										},
									},
								},
							},
						},
					},
				})
			case dynDupID:
				// Remote dynamic points to bvDup with duration 01:30 (90s), while cached linked video has 600s.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"item": map[string]any{
							"id_str": dynDupID,
							"type":   "DYNAMIC_TYPE_FORWARD",
							"modules": map[string]any{
								"module_author":  map[string]any{"mid": 20093, "name": "去重作者", "pub_ts": 1763802400},
								"module_dynamic": map[string]any{"desc": map[string]any{"text": "转发重复引用视频"}},
							},
							"orig": map[string]any{
								"id_str": "9900000009400",
								"type":   "DYNAMIC_TYPE_AV",
								"modules": map[string]any{
									"module_author": map[string]any{"mid": 20088, "name": "原UP主", "pub_ts": 1763800000},
									"module_dynamic": map[string]any{
										"major": map[string]any{
											"type": "MAJOR_TYPE_ARCHIVE",
											"archive": map[string]any{
												"bvid":          bvDup,
												"title":         "重复引用测试视频",
												"cover":         "https://i0.hdslb.com/bfs/archive/dup9405.jpg",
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
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := newDiffTestBackend(t, srv.URL)
	if _, err := b.ImportCookie(context.Background(), "SESSDATA=synth_bili_link; bili_jct=csrf_link; DedeUserID=778899", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	// Seed cached linked videos: single-part, multi-part, partial (no mp4), and dup-video with differing duration.
	singleDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20088", "videos", bvSingle)
	if _, err := b.lib.SaveItem(singleDir, library.ItemMetadata{
		Version:  1,
		ID:       "video:" + bvSingle,
		RawID:    bvSingle,
		Site:     "bilibili",
		Kind:     "video",
		Status:   "complete",
		Title:    "关联单P测试视频",
		Duration: 1401,
		Author:   library.ItemAuthor{Site: "bilibili", Mid: 20088, Name: "原UP主"},
		Via:      &library.ItemVia{Reason: "forward", UID: "20091", Name: "转发作者"},
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 5101, Title: "正片", Duration: 1401, File: "P01.mp4", Video: library.PartVideoInfo{QualityName: "1080P 60fps", Codecs: "avc1"}},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "P01.mp4", Duration: 1401},
		},
	}); err != nil {
		t.Fatal(err)
	}

	multiDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20088", "videos", bvMultiP)
	if _, err := b.lib.SaveItem(multiDir, library.ItemMetadata{
		Version: 1,
		ID:      "video:" + bvMultiP,
		RawID:   bvMultiP,
		Site:    "bilibili",
		Kind:    "video",
		Status:  "complete",
		Title:   "关联多P合集视频",
		Author:  library.ItemAuthor{Site: "bilibili", Mid: 20088, Name: "原UP主"},
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 5201, Title: "上篇", Duration: 120, File: "P01.mp4", Video: library.PartVideoInfo{QualityName: "4K", Codecs: "hevc"}},
			{Page: 2, CID: 5202, Title: "下篇", Duration: 180, File: "P02.mp4", Video: library.PartVideoInfo{QualityName: "4K", Codecs: "hevc"}},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "P01.mp4", Duration: 120},
			{Role: "video", Path: "P02.mp4", Duration: 180},
		},
	}); err != nil {
		t.Fatal(err)
	}

	partialDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20088", "videos", bvPartial)
	if _, err := b.lib.SaveItem(partialDir, library.ItemMetadata{
		Version:  1,
		ID:       "video:" + bvPartial,
		RawID:    bvPartial,
		Site:     "bilibili",
		Kind:     "video",
		Status:   "partial",
		Title:    "关联部分缓存视频",
		Duration: 45,
		Author:   library.ItemAuthor{Site: "bilibili", Mid: 20088, Name: "原UP主"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	dupVidDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20088", "videos", bvDup)
	if _, err := b.lib.SaveItem(dupVidDir, library.ItemMetadata{
		Version:  1,
		ID:       "video:" + bvDup,
		RawID:    bvDup,
		Site:     "bilibili",
		Kind:     "video",
		Status:   "complete",
		Title:    "重复引用测试视频",
		Duration: 600, // intentionally differs significantly from remote dynamic card's 90s
		Author:   library.ItemAuthor{Site: "bilibili", Mid: 20088, Name: "原UP主"},
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 5501, Title: "完整版", Duration: 600, File: "P01.mp4", Video: library.PartVideoInfo{QualityName: "1080P", Codecs: "avc1"}},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "P01.mp4", Duration: 600},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Case 1: Forward dynamic with 0 images + 1 cached linked video (via=forward).
	fwdDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20091", "forwards", dynForwardID)
	if _, err := b.lib.SaveItem(fwdDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + dynForwardID,
		Site:        "bilibili",
		Kind:        "dynamic",
		DynamicType: "DYNAMIC_TYPE_FORWARD",
		Status:      "complete",
		Title:       "转发这条关联视频",
		Text:        "转发这条关联视频",
		Author:      library.ItemAuthor{Site: "bilibili", Mid: 20091, Name: "转发作者"},
		Media:       []library.MediaFile{{Role: "snapshot", Path: "orig.json"}},
		Videos:      []string{"video:" + bvSingle},
	}); err != nil {
		t.Fatal(err)
	}
	recFwd, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "bilibili:dynamic:" + dynForwardID,
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          dynForwardID,
		Title:             "转发这条关联视频",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "动态附件（0 张图片、1 个关联视频）",
		RemoteSummary:     "源站动态关联视频变更为 0 个",
		RemoteFingerprint: "fp_bili_fwd_9401",
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}

	diffFwd, err := b.InspectCacheConflictDiff(context.Background(), recFwd.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(forward): %v", err)
	}
	if diffFwd.RemoteError != "" {
		t.Fatalf("unexpected RemoteError: %q", diffFwd.RemoteError)
	}
	if len(diffFwd.MediaPairs) != 1 || diffFwd.MediaPairs[0].Status != ConflictDiffStatusLocalOnly || diffFwd.MediaPairs[0].Local == nil {
		t.Fatalf("expected 1 local_only linked video pair, got %+v", diffFwd.MediaPairs)
	}
	locFwd := diffFwd.MediaPairs[0].Local
	if locFwd.LocalItemKey != "bilibili:video:"+bvSingle ||
		locFwd.LocalRelPath != "cover.jpg" ||
		locFwd.PlayRelPath != "P01.mp4" ||
		locFwd.DurationSec != 1401 ||
		locFwd.Label != "关联单P测试视频" ||
		locFwd.MediaID != bvSingle {
		t.Fatalf("resolved linked video mismatch: %+v", locFwd)
	}
	for _, wantTok := range []string{"1080P 60fps", "avc1", "23:21", bvSingle} {
		if !strings.Contains(locFwd.Sublabel, wantTok) {
			t.Fatalf("expected Sublabel %q to contain %q", locFwd.Sublabel, wantTok)
		}
	}

	// Case 2: Dynamic with image + multi-part video + uncached video + partial video.
	mixedDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20092", "dynamics", dynMixedID)
	if _, err := b.lib.SaveItem(mixedDir, library.ItemMetadata{
		Version: 1,
		ID:      "dynamic:" + dynMixedID,
		Site:    "bilibili",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "图文与多关联视频动态",
		Text:    "图文与多关联视频动态",
		Author:  library.ItemAuthor{Site: "bilibili", Mid: 20092, Name: "图文作者"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 800, Source: "https://i0.hdslb.com/bfs/new_dyn/mixed_pic_01.jpg"},
		},
		Videos: []string{"video:" + bvMultiP, "video:" + bvUncached, "video:" + bvPartial},
	}); err != nil {
		t.Fatal(err)
	}
	recMixed, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "bilibili:dynamic:" + dynMixedID,
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          dynMixedID,
		Title:             "图文与多关联视频动态",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "动态附件（1 张图片、3 个关联视频）",
		RemoteSummary:     "源站动态关联视频变更为 0 个",
		RemoteFingerprint: "fp_bili_mixed_9402",
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}

	diffMixed, err := b.InspectCacheConflictDiff(context.Background(), recMixed.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(mixed): %v", err)
	}
	if len(diffMixed.MediaPairs) != 4 {
		t.Fatalf("expected 4 media pairs (1 image + 3 linked videos), got %d: %+v", len(diffMixed.MediaPairs), diffMixed.MediaPairs)
	}
	// Pair 0: image stays intact.
	if diffMixed.MediaPairs[0].Local == nil || diffMixed.MediaPairs[0].Local.LocalRelPath != "images/01.jpg" {
		t.Fatalf("pair[0] image mismatch: %+v", diffMixed.MediaPairs[0])
	}
	// Pair 1: multi-part linked video resolves cover, first playable file, total duration sum (120+180=300), and 共 2 P.
	locMulti := diffMixed.MediaPairs[1].Local
	if locMulti == nil || locMulti.LocalItemKey != "bilibili:video:"+bvMultiP ||
		locMulti.LocalRelPath != "cover.jpg" || locMulti.PlayRelPath != "P01.mp4" ||
		locMulti.DurationSec != 300 || locMulti.Label != "关联多P合集视频" ||
		!strings.Contains(locMulti.Sublabel, "共 2 P") || !strings.Contains(locMulti.Sublabel, "05:00") {
		t.Fatalf("pair[1] multi-part linked video mismatch: %+v", locMulti)
	}
	// Pair 2: uncached linked video MUST NOT steal slot 1's images/01.jpg and marks 本地未缓存.
	locUncached := diffMixed.MediaPairs[2].Local
	if locUncached == nil || locUncached.LocalItemKey != "bilibili:dynamic:"+dynMixedID ||
		locUncached.LocalRelPath != "" || locUncached.PlayRelPath != "" ||
		!strings.Contains(locUncached.Sublabel, "本地未缓存") {
		t.Fatalf("pair[2] uncached linked video mismatch (must not steal photo): %+v", locUncached)
	}
	// Pair 3: partial linked video without mp4 resolves item cover/title, empty PlayRelPath, and marks 未缓存视频文件.
	locPartial := diffMixed.MediaPairs[3].Local
	if locPartial == nil || locPartial.LocalItemKey != "bilibili:video:"+bvPartial ||
		locPartial.LocalRelPath != "cover.jpg" || locPartial.PlayRelPath != "" ||
		locPartial.DurationSec != 45 || locPartial.Label != "关联部分缓存视频" ||
		!strings.Contains(locPartial.Sublabel, "未缓存视频文件") {
		t.Fatalf("pair[3] partial linked video mismatch: %+v", locPartial)
	}

	// Case 3: Duplicate meta.Videos auto-resolve MUST NOT regress when linked video duration differs from remote card.
	dupDynDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20093", "forwards", dynDupID)
	if _, err := b.lib.SaveItem(dupDynDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + dynDupID,
		Site:        "bilibili",
		Kind:        "dynamic",
		DynamicType: "DYNAMIC_TYPE_FORWARD",
		Status:      "complete",
		Title:       "重复引用测试视频",
		Text:        "转发重复引用视频",
		Author:      library.ItemAuthor{Site: "bilibili", Mid: 20093, Name: "去重作者"},
		Videos:      []string{"video:" + bvDup, "video:" + bvDup},
	}); err != nil {
		t.Fatal(err)
	}
	recDup, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "bilibili:dynamic:" + dynDupID,
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          dynDupID,
		Title:             "转发重复引用视频",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "已缓存 0 张图、2 个视频",
		RemoteSummary:     "源站当前 0 张图、1 个视频",
		RemoteFingerprint: "fp_bili_dup_9403",
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}

	diffDup, err := b.InspectCacheConflictDiff(context.Background(), recDup.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(dup): %v", err)
	}
	if !diffDup.AutoResolved {
		t.Fatalf("expected dup-video conflict with differing linked duration to AutoResolved=true, got %+v", diffDup)
	}
	if len(diffDup.MediaPairs) != 1 || diffDup.MediaPairs[0].Status != ConflictDiffStatusSame || diffDup.MediaPairs[0].Local == nil || diffDup.MediaPairs[0].Local.PlayRelPath != "P01.mp4" {
		t.Fatalf("expected resolved same pair with PlayRelPath after dup auto-resolve, got %+v", diffDup.MediaPairs)
	}
}

func TestExtractLocalDiffMediaMP4GIFLivePhotoAndCoverIsolation(t *testing.T) {
	t.Parallel()

	// 1. Weibo/X NotePages: MP4 GIF keeps Kind="image", GIF=true, and populates PlayRelPath;
	// real .gif keeps PlayRelPath=""; mixed video without own cover must NOT steal slot 1 photo;
	// kind="motion" live photo recognized (with and without still image).
	mixed := extractLocalDiffMedia(library.ItemMetadata{
		Site:    "weibo",
		Kind:    "dynamic",
		ItemKey: "weibo:dynamic:7001",
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1080},
			{Role: "video", Path: "images/02.mp4", GIF: true},
			{Role: "video", Path: "images/04.mp4"},
			{Role: "motion", Path: "images/06_motion.mp4"},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "pic_1", Width: 1080, Height: 1080},
			{Index: 2, Kind: "video", GIF: true, Cover: "images/02.jpg", Video: "images/02.mp4", MediaID: "gif_mp4_2", Width: 640, Height: 360, Duration: 4},
			{Index: 3, Kind: "image", GIF: true, Image: "images/03.gif", MediaID: "gif_img_3", Width: 480, Height: 480},
			{Index: 4, Kind: "video", VideoInfo: &library.DouyinVideoInfo{File: "images/04.mp4", QualityName: "1080P"}, MediaID: "vid_4", Duration: 12},
			{Index: 5, Kind: "motion", Image: "images/05.jpg", MediaID: "live_5", Width: 1080, Height: 1440},
			{Index: 6, Kind: "motion", Motion: "images/06_motion.mp4", MediaID: "live_motion_only_6", Duration: 3},
			{Index: 7, Kind: "video", GIF: true, VideoInfo: &library.DouyinVideoInfo{File: "images/07_gif.mp4"}, MediaID: "gif_vi_7"},
		},
	})
	if len(mixed) != 7 {
		t.Fatalf("len(mixed) = %d, want 7: %+v", len(mixed), mixed)
	}
	// Slot 2: MP4 GIF
	if mixed[1].Kind != "image" || !mixed[1].GIF || mixed[1].LocalRelPath != "images/02.jpg" || mixed[1].PlayRelPath != "images/02.mp4" || mixed[1].Label != "动图 2" {
		t.Fatalf("slot 2 MP4 GIF mismatch: %+v", mixed[1])
	}
	// Slot 3: Real .gif image has empty PlayRelPath
	if mixed[2].Kind != "image" || !mixed[2].GIF || mixed[2].LocalRelPath != "images/03.gif" || mixed[2].PlayRelPath != "" {
		t.Fatalf("slot 3 real .gif mismatch: %+v", mixed[2])
	}
	// Slot 4: Mixed NotePages video without pg.Cover must NOT steal images/01.jpg, and uses VideoInfo.File fallback
	if mixed[3].Kind != "video" || mixed[3].LocalRelPath != "" || mixed[3].PlayRelPath != "images/04.mp4" {
		t.Fatalf("slot 4 mixed video mismatch (must not steal photo): %+v", mixed[3])
	}
	// Slot 5: kind="motion" live photo with empty pg.Motion still recognized as LivePhoto
	if !mixed[4].LivePhoto || mixed[4].LocalRelPath != "images/05.jpg" || mixed[4].PlayRelPath != "" || !strings.Contains(mixed[4].Sublabel, "实况") {
		t.Fatalf("slot 5 motion live photo mismatch: %+v", mixed[4])
	}
	// Slot 6: motion-only live photo (empty pg.Image) populates PlayRelPath=pg.Motion and does NOT steal images/01.jpg
	if !mixed[5].LivePhoto || mixed[5].LocalRelPath != "" || mixed[5].PlayRelPath != "images/06_motion.mp4" {
		t.Fatalf("slot 6 motion-only live photo mismatch: %+v", mixed[5])
	}
	// Slot 7: GIF without pg.Cover/pg.Image does NOT steal images/01.jpg, falls back to VideoInfo.File
	if mixed[6].Kind != "image" || !mixed[6].GIF || mixed[6].LocalRelPath != "" || mixed[6].PlayRelPath != "images/07_gif.mp4" {
		t.Fatalf("slot 7 GIF VideoInfo fallback mismatch: %+v", mixed[6])
	}

	// 2. meta.Media fallback handles mf.GIF on role=="video" without stealing role=="image".
	mediaFallback := extractLocalDiffMedia(library.ItemMetadata{
		Site:    "x",
		Kind:    "dynamic",
		ItemKey: "x:dynamic:8001",
		Media: []library.MediaFile{
			{Role: "image", Path: "media/01.jpg", Width: 800, Height: 600},
			{Role: "video", Path: "media/02.mp4", GIF: true, Width: 640, Height: 360, Duration: 5},
		},
	})
	if len(mediaFallback) != 2 {
		t.Fatalf("len(mediaFallback) = %d, want 2: %+v", len(mediaFallback), mediaFallback)
	}
	if mediaFallback[1].Kind != "image" || !mediaFallback[1].GIF || mediaFallback[1].PlayRelPath != "media/02.mp4" || mediaFallback[1].LocalRelPath != "" || !strings.Contains(mediaFallback[1].Sublabel, "GIF") {
		t.Fatalf("meta.Media GIF video fallback mismatch: %+v", mediaFallback[1])
	}

	// 3. Linked video lookup supports DouyinVideo.File and Media[role=="video"] fallbacks.
	lookup := func(key string) (library.ItemMetadata, bool) {
		switch key {
		case "bilibili:video:BV1DVFALL1":
			return library.ItemMetadata{
				ItemKey:     key,
				Title:       "单文件视频回退",
				Duration:    88,
				DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", QualityName: "1080P", Codec: "avc1"},
				Media:       []library.MediaFile{{Role: "cover", Path: "cover.png"}},
			}, true
		case "bilibili:video:BV1MFFALL2":
			return library.ItemMetadata{
				ItemKey: key,
				Media: []library.MediaFile{
					{Role: "cover", Path: "thumb.jpg"},
					{Role: "video", Path: "clip.mp4", Duration: 42},
				},
			}, true
		default:
			return library.ItemMetadata{}, false
		}
	}
	linked := extractLocalDiffMediaWithLookup(library.ItemMetadata{
		Site:    "bilibili",
		Kind:    "dynamic",
		ItemKey: "bilibili:dynamic:9900",
		Videos:  []string{"video:BV1DVFALL1", "video:BV1MFFALL2"},
	}, lookup)
	if len(linked) != 2 {
		t.Fatalf("len(linked) = %d, want 2: %+v", len(linked), linked)
	}
	if linked[0].PlayRelPath != "video.mp4" || linked[0].LocalRelPath != "cover.png" || linked[0].DurationSec != 88 || linked[0].Label != "单文件视频回退" {
		t.Fatalf("linked[0] DouyinVideo fallback mismatch: %+v", linked[0])
	}
	if linked[1].PlayRelPath != "clip.mp4" || linked[1].LocalRelPath != "thumb.jpg" || linked[1].DurationSec != 42 || linked[1].Label != "关联视频 2" {
		t.Fatalf("linked[1] Media video fallback mismatch: %+v", linked[1])
	}

	// 4. classifyMediaPairStatusForSite guards BVID-matched Bilibili dynamic linked videos against duration drift,
	// while still detecting duration drift on direct Bilibili videos (CID > 0).
	if st := classifyMediaPairStatusForSite("bilibili",
		ConflictMediaSideDTO{Kind: "video", MediaID: "BV1SAMEBVID", DurationSec: 600},
		ConflictMediaSideDTO{Kind: "video", MediaID: "BV1SAMEBVID", DurationSec: 90},
	); st != ConflictDiffStatusSame {
		t.Fatalf("BVID-matched dynamic linked video status = %q, want %q", st, ConflictDiffStatusSame)
	}
	if st := classifyMediaPairStatusForSite("bilibili",
		ConflictMediaSideDTO{Kind: "video", CID: 101, DurationSec: 600},
		ConflictMediaSideDTO{Kind: "video", CID: 101, DurationSec: 90},
	); st != ConflictDiffStatusChanged {
		t.Fatalf("direct Bilibili video duration drift status = %q, want %q", st, ConflictDiffStatusChanged)
	}
}
