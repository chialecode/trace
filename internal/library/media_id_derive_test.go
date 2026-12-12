package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/storage"
)

func TestDeriveMediaIDFromSourceAllSites(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		site   string
		source string
		want   string
	}{
		// Weibo: public sinaimg.cn image paths.
		{
			name:   "weibo large jpg",
			site:   "weibo",
			source: "https://wx1.sinaimg.cn/large/006abc12ly1hxyz987654j31hc0u0.jpg",
			want:   "006abc12ly1hxyz987654j31hc0u0",
		},
		{
			name:   "weibo oslarge png",
			site:   "weibo",
			source: "https://wx4.sinaimg.cn/oslarge/007xyz99ly1foo12345.png",
			want:   "007xyz99ly1foo12345",
		},
		{
			name:   "weibo mw2000 gif",
			site:   "weibo",
			source: "https://wx2.sinaimg.cn/mw2000/abc12345def.gif",
			want:   "abc12345def",
		},
		{
			name:   "weibo crop path",
			site:   "weibo",
			source: "https://wx3.sinaimg.cn/crop.0.0.1000.1000/008pic99ly1bar.webp",
			want:   "008pic99ly1bar",
		},
		{
			name:   "weibo skip tva avatar host",
			site:   "weibo",
			source: "https://tva1.sinaimg.cn/crop.0.0.180.180/006avatar123.jpg",
			want:   "",
		},
		{
			name:   "weibo skip tvax avatar host",
			site:   "weibo",
			source: "https://tvax2.sinaimg.cn/large/006avatar123.jpg",
			want:   "",
		},
		{
			name:   "weibo skip eva avatar host",
			site:   "weibo",
			source: "https://eva1.sinaimg.cn/large/006avatar123.jpg",
			want:   "",
		},
		{
			name:   "weibo skip us.sinaimg.cn video host",
			site:   "weibo",
			source: "https://f.us.sinaimg.cn/00123456lx07abc.mp4",
			want:   "",
		},
		{
			name:   "weibo skip signed query url",
			site:   "weibo",
			source: "https://wx1.sinaimg.cn/large/006abc12ly1foo.jpg?Expires=1700000000&ssig=secret",
			want:   "",
		},
		{
			name:   "weibo skip avatar path segment",
			site:   "weibo",
			source: "https://wx1.sinaimg.cn/avatar/006abc12ly1foo.jpg",
			want:   "",
		},
		{
			name:   "weibo skip generic cover stem",
			site:   "weibo",
			source: "https://wx1.sinaimg.cn/large/cover.jpg",
			want:   "",
		},
		{
			name:   "weibo skip unrelated host",
			site:   "weibo",
			source: "https://example.com/large/006abc12ly1foo.jpg",
			want:   "",
		},

		// X: pbs.twimg.com & video.twimg.com media URLs.
		{
			name:   "x photo query format orig",
			site:   "x",
			source: "https://pbs.twimg.com/media/AbCdEf123456?format=jpg&name=orig",
			want:   XDerivedMediaIDPrefix + "AbCdEf123456",
		},
		{
			name:   "x photo colon size suffix",
			site:   "x",
			source: "https://pbs.twimg.com/media/AbCdEf123456.jpg:large",
			want:   XDerivedMediaIDPrefix + "AbCdEf123456",
		},
		{
			name:   "x photo plain png",
			site:   "x",
			source: "https://pbs.twimg.com/media/GhIjKl987654.png",
			want:   XDerivedMediaIDPrefix + "GhIjKl987654",
		},
		{
			name:   "x tweet_video_thumb gif",
			site:   "x",
			source: "https://pbs.twimg.com/tweet_video_thumb/GiF987654321.jpg",
			want:   XDerivedMediaIDPrefix + "GiF987654321",
		},
		{
			name:   "x tweet_video gif mp4",
			site:   "x",
			source: "https://video.twimg.com/tweet_video/GiF987654321.mp4",
			want:   XDerivedMediaIDPrefix + "GiF987654321",
		},
		{
			name:   "x ext_tw_video mp4 derives 7_id",
			site:   "x",
			source: "https://video.twimg.com/ext_tw_video/1901234567890123456/pu/vid/avc1/1280x720/abc.mp4?tag=12",
			want:   "7_1901234567890123456",
		},
		{
			name:   "x ext_tw_video_thumb derives 7_id",
			site:   "x",
			source: "https://pbs.twimg.com/ext_tw_video_thumb/1901234567890123456/pu/img/xyz.jpg",
			want:   "7_1901234567890123456",
		},
		{
			name:   "x amplify_video mp4 derives 13_id",
			site:   "x",
			source: "https://video.twimg.com/amplify_video/1909876543210987654/vid/720x1280/foo.mp4",
			want:   "13_1909876543210987654",
		},
		{
			name:   "x amplify_video_thumb derives 13_id",
			site:   "x",
			source: "https://pbs.twimg.com/amplify_video_thumb/1909876543210987654/img/bar.jpg",
			want:   "13_1909876543210987654",
		},
		{
			name:   "x skip profile_images",
			site:   "x",
			source: "https://pbs.twimg.com/profile_images/12345678/avatar_400x400.jpg",
			want:   "",
		},
		{
			name:   "x skip profile_banners",
			site:   "x",
			source: "https://pbs.twimg.com/profile_banners/12345678/1700000000",
			want:   "",
		},
		{
			name:   "x skip card_img",
			site:   "x",
			source: "https://pbs.twimg.com/card_img/1900000000/abc123?format=jpg&name=orig",
			want:   "",
		},
		{
			name:   "x skip signed query",
			site:   "x",
			source: "https://pbs.twimg.com/media/AbCdEf123456?format=jpg&token=secret",
			want:   "",
		},
		{
			name:   "x skip ton.x.com",
			site:   "x",
			source: "https://ton.x.com/media/AbCdEf123456.jpg",
			want:   "",
		},

		// Douyin: query video_id/uri and image TOS buckets.
		{
			name:   "douyin play video_id query",
			site:   "douyin",
			source: "https://aweme.snssdk.com/aweme/v1/play/?video_id=v0200fg10000abc123456&ratio=1080p&line=0",
			want:   "v0200fg10000abc123456",
		},
		{
			name:   "douyin uri query param",
			site:   "douyin",
			source: "https://v26-web.douyinvod.com/play?uri=v0300fg10000xyz789012&x-expires=1700000000",
			want:   "v0300fg10000xyz789012",
		},
		{
			name:   "douyin note image tos bucket with template",
			site:   "douyin",
			source: "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/oQ1234567890abcdef~tplv-dy-aweme-images:q75.jpeg?x-expires=1700000000&x-signature=sig",
			want:   "tos-cn-i-0813_oQ1234567890abcdef",
		},
		{
			name:   "douyin note image obj prefix tos bucket",
			site:   "douyin",
			source: "https://p9-sign.douyinpic.com/obj/tos-cn-i-0813c001/abc987654321~noop.image",
			want:   "tos-cn-i-0813c001_abc987654321",
		},
		{
			name:   "douyin skip douyinvod transcode gear path",
			site:   "douyin",
			source: "https://v26-web.douyinvod.com/abcdef123456/1700000000/video/tos/cn/tos-cn-ve-15/oA1234567890/?a=6383",
			want:   "",
		},
		{
			name:   "douyin skip avatar path",
			site:   "douyin",
			source: "https://p3-pc.douyinpic.com/aweme/100x100/tos-cn-i-0813/avatar123456.jpeg",
			want:   "",
		},
		{
			name:   "douyin skip non-douyin host",
			site:   "douyin",
			source: "https://example.com/tos-cn-i-0813/abc123def456.jpeg",
			want:   "",
		},

		// Unsupported site.
		{
			name:   "bilibili ignored",
			site:   "bilibili",
			source: "https://i0.hdslb.com/bfs/new_dyn/abcdef123456.jpg",
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveMediaIDFromSource(tc.site, tc.source)
			if got != tc.want {
				t.Fatalf("DeriveMediaIDFromSource(%q, %q) = %q, want %q", tc.site, tc.source, got, tc.want)
			}
		})
	}
}

func TestMediaIDsMatchAndConflictSiteAware(t *testing.T) {
	t.Parallel()
	// X: offline derived "xmedia:<token>" compared against GraphQL MediaKey "3_<id>" + remote URL.
	if !MediaIDsMatch("x", "xmedia:AbCdEf123456", "3_190111222333", "https://pbs.twimg.com/media/AbCdEf123456?format=jpg&name=orig") {
		t.Fatal("expected X derived xmedia token to match GraphQL MediaKey with matching remote URL")
	}
	if MediaIDsConflict("x", "xmedia:AbCdEf123456", "3_190111222333", "https://pbs.twimg.com/media/AbCdEf123456?format=jpg&name=orig") {
		t.Fatal("expected no conflict when X derived xmedia token matches remote URL")
	}
	// X: swapped image (different remote URL token) MUST conflict!
	if MediaIDsMatch("x", "xmedia:AbCdEf123456", "3_190111222333", "https://pbs.twimg.com/media/SwApPeD99999?format=jpg&name=orig") {
		t.Fatal("expected X derived xmedia token NOT to match swapped remote URL")
	}
	if !MediaIDsConflict("x", "xmedia:AbCdEf123456", "3_190111222333", "https://pbs.twimg.com/media/SwApPeD99999?format=jpg&name=orig") {
		t.Fatal("expected X derived xmedia token to conflict with swapped remote URL")
	}
	// X: omitted remote MediaKey (remoteID == "") & right-hand xmedia: regression checks (P2 #1).
	if MediaIDsMatch("x", "xmedia:AbCdEf123456", "xmedia:SwApPeD99999", "https://pbs.twimg.com/media/SwApPeD99999.jpg") {
		t.Fatal("expected MediaIDsMatch NOT to self-compare remoteURLs against r")
	}
	if !MediaIDsConflict("x", "xmedia:AbCdEf123456", "xmedia:SwApPeD99999", "https://pbs.twimg.com/media/SwApPeD99999.jpg") {
		t.Fatal("expected differing xmedia: tokens to conflict")
	}
	if !MediaIDsConflict("x", "xmedia:AbCdEf123456", "", "https://pbs.twimg.com/media/SwApPeD99999?format=jpg&name=orig") {
		t.Fatal("expected X derived xmedia token to conflict when remote omits MediaKey and swaps URL")
	}
	if MediaIDsConflict("x", "xmedia:AbCdEf123456", "", "https://pbs.twimg.com/media/AbCdEf123456?format=jpg&name=orig") {
		t.Fatal("expected no conflict when remote omits MediaKey and URL matches derived xmedia token")
	}
	if MediaIDsConflict("x", "3_190111222333", "", "https://pbs.twimg.com/media/AnyPhotoToken?format=jpg&name=orig") {
		t.Fatal("expected no false conflict when local has GraphQL 3_ key and remote omits MediaKey")
	}
	if MediaIDsConflict("x", "16_190111222333", "", "https://pbs.twimg.com/tweet_video_thumb/AnyGifToken.jpg") {
		t.Fatal("expected no false conflict when local has GraphQL 16_ key and remote omits MediaKey")
	}
	if !MediaIDsConflict("x", "7_1901234567890", "", "https://video.twimg.com/ext_tw_video/1909999999999/pu/vid/720x1280/a.mp4") {
		t.Fatal("expected X numeric video key swap to conflict when remote omits MediaKey")
	}
	if MediaIDsConflict("x", "7_1901234567890", "", "https://video.twimg.com/ext_tw_video/1901234567890/pu/vid/720x1280/a.mp4") {
		t.Fatal("expected no conflict when X numeric video key matches remote URL with omitted MediaKey")
	}
	// X: derived video ID "7_<id>" matches GraphQL MediaKey "7_<id>" directly and conflicts with different ID.
	if !MediaIDsMatch("x", "7_1901234567890", "7_1901234567890") {
		t.Fatal("expected exact X video MediaKey match")
	}
	if !MediaIDsConflict("x", "7_1901234567890", "7_1909999999999") {
		t.Fatal("expected X video MediaKey mismatch conflict")
	}

	// Douyin: composite LivePhoto "imgURI:vidURI" matches offline-derived single-half "imgURI",
	// and conflicts with swapped "otherImgURI:otherVidURI".
	if !MediaIDsMatch("douyin", "tos-cn-i-0813_imgAAA", "tos-cn-i-0813_imgAAA:v0200fg_vidBBB") {
		t.Fatal("expected Douyin derived image URI to match LivePhoto composite URI")
	}
	if MediaIDsConflict("douyin", "tos-cn-i-0813_imgAAA", "tos-cn-i-0813_imgAAA:v0200fg_vidBBB") {
		t.Fatal("expected no conflict between Douyin image half and LivePhoto composite URI")
	}
	if !MediaIDsConflict("douyin", "tos-cn-i-0813_imgAAA", "tos-cn-i-0813_imgZZZ:v0200fg_vidBBB") {
		t.Fatal("expected Douyin swapped image URI to conflict even if video half differs/matches")
	}

	// Weibo: exact pic_id match and swap detection.
	if !MediaIDsMatch("weibo", "006abc12ly1aaa", "006abc12ly1aaa") {
		t.Fatal("expected exact Weibo pic_id match")
	}
	if !MediaIDsConflict("weibo", "006abc12ly1aaa", "006abc12ly1bbb") {
		t.Fatal("expected Weibo pic_id swap conflict")
	}
}

func TestDeriveMissingMediaIDsWithRawSourcesAndConstraints(t *testing.T) {
	t.Parallel()
	// 1. Weibo single video: cover.jpg sinaimg.cn MUST NOT populate DouyinVideo.MediaID (ObjectID is 1034:xxx).
	wbVidRaw := `{
		"version": 1,
		"site": "weibo",
		"kind": "dynamic",
		"id": "weibo:dynamic:510001",
		"rawId": "510001",
		"status": "complete",
		"douyinVideo": {"file": "video.mp4", "width": 1280, "height": 720},
		"media": [
			{"role": "cover", "path": "cover.jpg", "source": "https://wx1.sinaimg.cn/large/006cover123456.jpg", "bytes": 100},
			{"role": "video", "path": "video.mp4", "source": "https://f.us.sinaimg.cn/00123456.mp4", "bytes": 2000}
		]
	}`
	wbVidMeta, err := ParseItemMetadata([]byte(wbVidRaw))
	if err != nil {
		t.Fatalf("ParseItemMetadata weibo video: %v", err)
	}
	changed, complete := DeriveMissingMediaIDsWithSources(&wbVidMeta, ExtractRawMediaSources([]byte(wbVidRaw)))
	if changed || complete {
		t.Fatalf("Weibo single video cover must not derive ObjectID: changed=%v complete=%v meta=%+v", changed, complete, wbVidMeta)
	}
	if SingleVideoMediaID(wbVidMeta) != "" || !ItemHasMissingMediaIDs(wbVidMeta) {
		t.Fatalf("Weibo video should still report missing media ID: id=%q missing=%v", SingleVideoMediaID(wbVidMeta), ItemHasMissingMediaIDs(wbVidMeta))
	}

	// 2. X single video: cover.jpg ext_tw_video_thumb CAN derive 7_<id>.
	xVidRaw := `{
		"version": 1,
		"site": "x",
		"kind": "dynamic",
		"id": "x:dynamic:190001",
		"rawId": "190001",
		"status": "complete",
		"douyinVideo": {"file": "video.mp4", "width": 1280, "height": 720},
		"media": [
			{"role": "cover", "path": "cover.jpg", "source": "https://pbs.twimg.com/ext_tw_video_thumb/1901234567890123456/pu/img/xyz.jpg", "bytes": 100},
			{"role": "video", "path": "video.mp4", "bytes": 2000}
		]
	}`
	xVidMeta, err := ParseItemMetadata([]byte(xVidRaw))
	if err != nil {
		t.Fatalf("ParseItemMetadata x video: %v", err)
	}
	changed, complete = DeriveMissingMediaIDsWithSources(&xVidMeta, ExtractRawMediaSources([]byte(xVidRaw)))
	if !changed || !complete {
		t.Fatalf("X single video should derive 7_<id> from ext_tw_video_thumb cover: changed=%v complete=%v", changed, complete)
	}
	if SingleVideoMediaID(xVidMeta) != "7_1901234567890123456" || !slices.Equal(xVidMeta.AssetIDs, []string{"7_1901234567890123456"}) {
		t.Fatalf("unexpected derived X video ID: vid=%q assets=%v", SingleVideoMediaID(xVidMeta), xVidMeta.AssetIDs)
	}

	// 3. Douyin note: offline derivation from raw disk item.json populates NotePages[].MediaID and AssetIDs,
	//    and clears NeedsMediaIDBackfill.
	dir := t.TempDir()
	dyRaw := `{
		"version": 1,
		"site": "douyin",
		"kind": "dynamic",
		"id": "douyin:dynamic:730001",
		"rawId": "730001",
		"status": "complete",
		"needsMediaIdBackfill": true,
		"notePages": [
			{"index": 1, "kind": "image", "image": "images/01.jpg", "width": 1080, "height": 1440},
			{"index": 2, "kind": "motion", "image": "images/02.jpg", "motion": "images/02_live.mp4", "width": 1080, "height": 1440}
		],
		"media": [
			{"role": "image", "path": "images/01.jpg", "source": "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/img111111~tplv-dy-aweme-images:q75.jpeg?x-expires=123", "bytes": 500},
			{"role": "image", "path": "images/02.jpg", "source": "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/img222222~noop.image", "bytes": 500},
			{"role": "motion", "path": "images/02_live.mp4", "source": "https://aweme.snssdk.com/aweme/v1/play/?video_id=v0200fg10000mot222", "bytes": 1500}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir, "item.json"), []byte(dyRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	dyMeta, err := ParseItemMetadata([]byte(dyRaw))
	if err != nil {
		t.Fatal(err)
	}
	dyMeta.ItemDir = dir
	// Verify ParseItemMetadata already scrubbed signed Douyin Media[].Source in memory.
	for _, mf := range dyMeta.Media {
		if mf.Source != "" {
			t.Fatalf("expected ParseItemMetadata to scrub Douyin signed Source, got %q", mf.Source)
		}
	}
	changed, complete = DeriveMissingMediaIDsFromDiskIfMissing(&dyMeta)
	if !changed || !complete {
		t.Fatalf("expected disk derivation to backfill Douyin note: changed=%v complete=%v", changed, complete)
	}
	wantAssets := []string{"tos-cn-i-0813_img111111", "tos-cn-i-0813_img222222:v0200fg10000mot222"}
	if !slices.Equal(dyMeta.AssetIDs, wantAssets) {
		t.Fatalf("AssetIDs = %v, want %v", dyMeta.AssetIDs, wantAssets)
	}
	if dyMeta.NeedsMediaIDBackfill {
		t.Fatal("expected NeedsMediaIDBackfill to clear once all pages derived")
	}

	// 4. Douyin mixed-note video page: cover douyinpic.com TOS ID MUST NOT populate
	//    video page MediaID when Video source is a direct douyinvod.com transcode URL (P2 #2).
	dyMixVidRaw := `{
		"version": 1,
		"site": "douyin",
		"kind": "dynamic",
		"id": "douyin:dynamic:730002",
		"rawId": "730002",
		"status": "complete",
		"notePages": [
			{"index": 1, "kind": "video", "cover": "images/01.jpg", "video": "images/01.mp4", "width": 1080, "height": 1920, "duration": 10}
		],
		"media": [
			{"role": "image", "path": "images/01.jpg", "source": "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/vidCov123456~noop.image", "bytes": 400},
			{"role": "video", "path": "images/01.mp4", "source": "https://v26-web.douyinvod.com/abcdef123456/1700000000/video/tos/cn/tos-cn-ve-15/oA1234567890/?a=6383", "bytes": 5000}
		]
	}`
	dyMixVidMeta, err := ParseItemMetadata([]byte(dyMixVidRaw))
	if err != nil {
		t.Fatalf("ParseItemMetadata douyin mixed video: %v", err)
	}
	changed, complete = DeriveMissingMediaIDsWithSources(&dyMixVidMeta, ExtractRawMediaSources([]byte(dyMixVidRaw)))
	if changed || complete {
		t.Fatalf("Douyin mixed video cover must not derive video page MediaID: changed=%v complete=%v meta=%+v", changed, complete, dyMixVidMeta)
	}
	if NotePageMediaID(dyMixVidMeta, 0) != "" || !ItemHasMissingMediaIDs(dyMixVidMeta) {
		t.Fatalf("Douyin mixed video should still report missing media ID: id=%q missing=%v", NotePageMediaID(dyMixVidMeta, 0), ItemHasMissingMediaIDs(dyMixVidMeta))
	}
	// When the video source itself carries ?video_id=..., Douyin mixed video DOES derive the video URI.
	dyMixVidPlayRaw := strings.Replace(dyMixVidRaw,
		"https://v26-web.douyinvod.com/abcdef123456/1700000000/video/tos/cn/tos-cn-ve-15/oA1234567890/?a=6383",
		"https://aweme.snssdk.com/aweme/v1/play/?video_id=v0200fg10000mixvid",
		1,
	)
	dyMixVidPlayMeta, err := ParseItemMetadata([]byte(dyMixVidPlayRaw))
	if err != nil {
		t.Fatal(err)
	}
	changed, complete = DeriveMissingMediaIDsWithSources(&dyMixVidPlayMeta, ExtractRawMediaSources([]byte(dyMixVidPlayRaw)))
	if !changed || !complete || NotePageMediaID(dyMixVidPlayMeta, 0) != "v0200fg10000mixvid" {
		t.Fatalf("Douyin mixed video with ?video_id= should derive v0200...: changed=%v complete=%v id=%q", changed, complete, NotePageMediaID(dyMixVidPlayMeta, 0))
	}

	// 5. X Article item: DeriveMissingMediaIDsWithSources must NOT overwrite/build AssetIDs from NotePages alone.
	xArt := ItemMetadata{
		Site: "x", Kind: "dynamic", ID: "x:dynamic:190002", RawID: "190002", Status: "complete",
		Article: &ItemArticle{Title: "Art", CoverRel: "cover.jpg", Blocks: []ItemArticleBlock{{Type: "image", MediaRel: "images/02.jpg"}}},
		NotePages: []NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "3_111"},
		},
	}
	DeriveMissingMediaIDs(&xArt)
	if len(xArt.AssetIDs) != 0 {
		t.Fatalf("X Article must not auto-populate partial AssetIDs from NotePages alone, got %v", xArt.AssetIDs)
	}
}

func TestDeriveWeiboSingleVideoObjectIDFromOwnVideoLink(t *testing.T) {
	t.Parallel()
	legacy := func(links []ItemLink, origin *ItemOrigin) ItemMetadata {
		return ItemMetadata{
			Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:510002", RawID: "510002", Status: "complete",
			NeedsMediaIDBackfill: true,
			DouyinVideo:          &DouyinVideoInfo{File: "video.mp4", Width: 1080, Height: 1920},
			Media:                []MediaFile{{Role: "video", Path: "video.mp4", Bytes: 2000}},
			Links:                links,
			Origin:               origin,
		}
	}
	videoLink := ItemLink{Label: "作者的微博视频", URL: "https://weibo.com/tv/show/1034:5323617005666392"}

	meta := legacy([]ItemLink{{Label: "话题", URL: "https://s.weibo.com/weibo?q=x"}, videoLink, videoLink}, nil)
	changed, complete := DeriveMissingMediaIDs(&meta)
	if !changed || !complete || meta.NeedsMediaIDBackfill {
		t.Fatalf("own video link should backfill the ObjectID: changed=%v complete=%v needs=%v", changed, complete, meta.NeedsMediaIDBackfill)
	}
	if SingleVideoMediaID(meta) != "1034:5323617005666392" || !slices.Equal(meta.AssetIDs, []string{"1034:5323617005666392"}) {
		t.Fatalf("unexpected derived ID: vid=%q assets=%v", SingleVideoMediaID(meta), meta.AssetIDs)
	}

	originLinks := []ItemLink{{Label: "原博视频", URL: "https://weibo.com/tv/show/1034:7d01c2b3b4731167"}}
	repost := legacy([]ItemLink{{Label: "别的视频", URL: "https://weibo.com/tv/show/1034:1111111111111111"}},
		&ItemOrigin{VideoFromOrigin: true, Links: originLinks})
	if DeriveMissingMediaIDs(&repost); SingleVideoMediaID(repost) != "1034:7d01c2b3b4731167" {
		t.Fatalf("repost of the original's video must use the original post's video link, got %q", SingleVideoMediaID(repost))
	}
	fromOriginFile := legacy(nil, &ItemOrigin{Links: originLinks})
	fromOriginFile.Media[0].FromOrigin = true
	if DeriveMissingMediaIDs(&fromOriginFile); SingleVideoMediaID(fromOriginFile) != "1034:7d01c2b3b4731167" {
		t.Fatalf("video file marked as from the original must use the original's link, got %q", SingleVideoMediaID(fromOriginFile))
	}

	sameVideoOtherForms := legacy([]ItemLink{
		{Label: "x", URL: "https://weibo.com/tv/show/1034:ab_cd-ef12"},
		{Label: "y", URL: "https://m.weibo.cn/s/video/index?object_id=1034%3Aab_cd-ef12"},
		{Label: "z", URL: "https://video.weibo.com/show?fid=1034:ab_cd-ef12"},
	}, nil)
	if DeriveMissingMediaIDs(&sameVideoOtherForms); SingleVideoMediaID(sameVideoOtherForms) != "1034:ab_cd-ef12" {
		t.Fatalf("all link forms naming one video must agree, got %q", SingleVideoMediaID(sameVideoOtherForms))
	}

	for name, m := range map[string]ItemMetadata{
		"two distinct videos":               legacy([]ItemLink{videoLink, {Label: "另一个", URL: "https://weibo.com/tv/show/1034:2222222222222222"}}, nil),
		"second video in another link form": legacy([]ItemLink{videoLink, {Label: "另一个", URL: "https://video.weibo.com/show?fid=1034:2222222222222222"}}, nil),
		"second video on the mobile page":   legacy([]ItemLink{videoLink, {Label: "另一个", URL: "https://m.weibo.cn/s/video/show?object_id=1034:2222222222222222"}}, nil),
		"other host":                        legacy([]ItemLink{{Label: "x", URL: "https://example.com/tv/show/1034:5323617005666392"}}, nil),
		"not an object id":                  legacy([]ItemLink{{Label: "x", URL: "https://weibo.com/tv/show/abc"}}, nil),
		"unreadable second video page":      legacy([]ItemLink{videoLink, {Label: "x", URL: "https://weibo.com/tv/show/1042:5323617005666392"}}, nil),
		"repost without link":               legacy([]ItemLink{videoLink}, &ItemOrigin{VideoFromOrigin: true}),
		"repost whose video is its own":     legacy([]ItemLink{videoLink}, &ItemOrigin{Links: originLinks}),
	} {
		if changed, _ := DeriveMissingMediaIDs(&m); changed || SingleVideoMediaID(m) != "" || !m.NeedsMediaIDBackfill {
			t.Fatalf("%s: must not derive an ObjectID, got changed=%v id=%q", name, changed, SingleVideoMediaID(m))
		}
	}
}

func TestNeedsMediaIDBackfillSchemaMergePortableAndArchive(t *testing.T) {
	t.Parallel()
	// 1. Preserved on incomplete ID Douyin/Weibo/X item, cleared when complete or non-protected site.
	base := ItemMetadata{
		Version:              1,
		Site:                 "weibo",
		Kind:                 "dynamic",
		ID:                   "weibo:dynamic:520001",
		RawID:                "520001",
		Status:               "complete",
		NeedsMediaIDBackfill: true,
		NotePages: []NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 800, Height: 600},
		},
		Media: []MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: 1234},
		},
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"needsMediaIdBackfill":true`) {
		t.Fatalf("expected needsMediaIdBackfill in JSON, got %s", string(raw))
	}
	parsed, err := ParseItemMetadata(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.NeedsMediaIDBackfill {
		t.Fatal("expected NeedsMediaIDBackfill=true to round-trip on ID-less Weibo item")
	}

	// SanitizeItemMetadata clears NeedsMediaIDBackfill on Bilibili, live, archived, and complete-ID items.
	bili := parsed
	bili.Site = "bilibili"
	SanitizeItemMetadata(&bili)
	if bili.NeedsMediaIDBackfill {
		t.Fatal("expected NeedsMediaIDBackfill cleared on bilibili")
	}
	archived := parsed
	archived.ID = "weibo:dynamic:520001__v1-1700000000"
	archived.RawID = "520001__v1-1700000000"
	archived.ItemKey = "weibo:dynamic:520001__v1-1700000000"
	archived.ArchivedOf = "weibo:dynamic:520001"
	SanitizeItemMetadata(&archived)
	if archived.NeedsMediaIDBackfill {
		t.Fatal("expected NeedsMediaIDBackfill cleared on archived snapshot")
	}
	withID := parsed
	withID.NotePages = []NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "006pic123"}}
	withID.AssetIDs = []string{"006pic123"}
	SanitizeItemMetadata(&withID)
	if withID.NeedsMediaIDBackfill {
		t.Fatal("expected NeedsMediaIDBackfill cleared when media IDs are complete")
	}

	// 2. PortableManifest preserves NeedsMediaIDBackfill when still missing IDs.
	portableBytes, err := PortableManifest(parsed)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	portableParsed, err := ParseItemMetadata(portableBytes)
	if err != nil {
		t.Fatalf("ParseItemMetadata(PortableManifest): %v", err)
	}
	if !portableParsed.NeedsMediaIDBackfill {
		t.Fatal("expected PortableManifest to preserve NeedsMediaIDBackfill when IDs are still missing")
	}

	// 3. MergeItemMetadata preserves flag when both lack IDs, clears flag once imported supplies IDs.
	mergedStillMissing, _ := MergeItemMetadata(parsed, parsed, "merge", nil)
	if !mergedStillMissing.NeedsMediaIDBackfill {
		t.Fatal("expected MergeItemMetadata to preserve NeedsMediaIDBackfill while IDs are missing")
	}
	mergedFixed, _ := MergeItemMetadata(parsed, withID, "merge", nil)
	if mergedFixed.NeedsMediaIDBackfill {
		t.Fatal("expected MergeItemMetadata to clear NeedsMediaIDBackfill once imported supplies IDs")
	}

	// 4. ArchiveItemSnapshot clears NeedsMediaIDBackfill on archived V1 copy.
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store, err := Open(db, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	itemDir := filepath.Join(cacheDir, "weibo", "1001", "posts", "520001")
	imgData := []byte("fake-img-bytes")
	imgPath := filepath.Join(itemDir, "images", "01.jpg")
	if err := os.MkdirAll(filepath.Dir(imgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, imgData, 0o600); err != nil {
		t.Fatal(err)
	}
	parsed.Media[0].Bytes = int64(len(imgData))
	saved, err := store.SaveItem(itemDir, parsed)
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	if !saved.NeedsMediaIDBackfill {
		t.Fatal("expected saved item to retain NeedsMediaIDBackfill=true before archive")
	}
	archMeta, err := store.ArchiveItemSnapshot(saved.ItemKey, time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ArchiveItemSnapshot: %v", err)
	}
	if archMeta.NeedsMediaIDBackfill {
		t.Fatalf("expected ArchiveItemSnapshot to clear NeedsMediaIDBackfill on archived snapshot %s", archMeta.ItemKey)
	}
}
