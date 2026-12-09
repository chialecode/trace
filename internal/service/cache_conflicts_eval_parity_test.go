package service

import (
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
)

// TestServiceConflictInspectionEvaluateWorkPlanParity verifies that 0-call
// service conflict inspection across Douyin, Weibo, and X agrees identically
// with download.EvaluateWorkPlan across NoOp, Tier0MetaOnly, SafeUpgrade,
// SafeSuperset, SafePureDeletion (no-op and upgrade), Degraded (including
// Case B preflight downgrade, LivePhoto->image, and X HLS-only), and Conflict
// (media swap, text edit, X EditTweetIDs, and missing-ID guard).
func TestServiceConflictInspectionEvaluateWorkPlanParity(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	b := newDiffTestBackend(t, "")
	b.queue.clock = newFakeQueueClock(fixedNow)

	expectedAction := func(rep download.WorkDiffReport) cachedInspectAction {
		switch rep.Verdict {
		case download.WorkVerdictConflict:
			return inspectConflict
		case download.WorkVerdictSafeSuperset, download.WorkVerdictSafeUpgrade:
			return inspectEnqueue
		case download.WorkVerdictSafePureDeletion:
			if rep.HasSafeWork() {
				return inspectEnqueue
			}
			return inspectSkipNoOp
		default:
			return inspectSkipNoOp
		}
	}

	assertParity := func(t *testing.T, name string, dec cachedInspectDecision, rep download.WorkDiffReport, wantVerdict download.WorkDiffVerdict) {
		t.Helper()
		if rep.Verdict != wantVerdict {
			t.Fatalf("%s: EvaluateWorkPlan Verdict = %q, want %q (report=%+v)", name, rep.Verdict, wantVerdict, rep)
		}
		wantAct := expectedAction(rep)
		if dec.action != wantAct {
			t.Fatalf("%s: service action = %v, want %v for verdict %q (hasSafeWork=%v reasons=%v conflict=%+v)",
				name, dec.action, wantAct, rep.Verdict, rep.HasSafeWork(), rep.SafeWorkReasons, dec.conflict)
		}
		if rep.IsConflict() {
			if dec.conflict.ReasonKind != rep.Conflict.ReasonKind {
				t.Fatalf("%s: conflict ReasonKind = %q, want %q", name, dec.conflict.ReasonKind, rep.Conflict.ReasonKind)
			}
			if dec.conflict.RemoteFingerprint != rep.RemoteFingerprint {
				t.Fatalf("%s: conflict RemoteFingerprint = %q, want %q", name, dec.conflict.RemoteFingerprint, rep.RemoteFingerprint)
			}
		}
	}

	dlCfg := b.settings.Get().Download

	t.Run("douyin", func(t *testing.T) {
		baseVidLocal := library.ItemMetadata{
			ItemKey: "douyin:video:7600101", RawID: "7600101", Site: "douyin", Kind: "video",
			Status: "complete", Desc: "抖音原视频", Duration: 15,
			CacheStandardVersion: library.DouyinCacheStandardVersion,
			AssetIDs:             []string{"v_dy_101"},
			Media:                []library.MediaFile{{Role: "video", Path: "video.mp4", Width: 1080, Height: 1920}},
			DouyinVideo: &library.DouyinVideoInfo{
				File: "video.mp4", MediaID: "v_dy_101", Width: 1080, Height: 1920,
				FPS: 30, Bitrate: 3_000_000, Gear: "normal_1080_0", QualityName: "1080P",
			},
		}
		baseVidDetail := douyin.WorkDetail{
			ID: "7600101", Kind: douyin.WorkKindVideo, Desc: "抖音原视频", DurationSec: 15,
			Author: douyin.AuthorSummary{SecUID: "MS4w_dy101", Nickname: "抖音作者"},
			Video: &douyin.SelectedVODStream{
				URI: "v_dy_101", Width: 1080, Height: 1920, Tier: 1080, FPS: 30, BitRate: 3_000_000,
				GearName: "normal_1080_0", QualityLabel: "1080P",
				URLs: []string{"https://v26-web.douyinvod.com/synth/101.mp4"},
			},
		}

		// 1. NoOp
		planNoOp := b.buildDouyinWorkPlanForEval(baseVidDetail, b.currentWorkPlanOptions())
		repNoOp := download.EvaluateWorkPlan(baseVidLocal, planNoOp, download.WorkEvalOptions{
			ItemKey: baseVidLocal.ItemKey, RawID: baseVidDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_noop", b.inspectDouyinCachedWorkDeferred(baseVidDetail, baseVidLocal, QueueOriginFullCache, "", ""), repNoOp, download.WorkVerdictNoOp)

		// 2. SafeUpgrade (higher resolution)
		upgDetail := baseVidDetail
		upgStream := *baseVidDetail.Video
		upgStream.Width, upgStream.Height, upgStream.Tier, upgStream.GearName, upgStream.QualityLabel = 2160, 3840, 2160, "normal_2160_0", "4K"
		upgDetail.Video = &upgStream
		planUpg := b.buildDouyinWorkPlanForEval(upgDetail, b.currentWorkPlanOptions())
		repUpg := download.EvaluateWorkPlan(baseVidLocal, planUpg, download.WorkEvalOptions{
			ItemKey: baseVidLocal.ItemKey, RawID: upgDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_upgrade", b.inspectDouyinCachedWorkDeferred(upgDetail, baseVidLocal, QueueOriginFullCache, "", ""), repUpg, download.WorkVerdictSafeUpgrade)

		// 3. Degraded (lower resolution without OriginalURLs)
		degDetail := baseVidDetail
		degStream := *baseVidDetail.Video
		degStream.Width, degStream.Height, degStream.Tier, degStream.GearName, degStream.QualityLabel = 720, 1280, 720, "normal_720_0", "720P"
		degDetail.Video = &degStream
		planDeg := b.buildDouyinWorkPlanForEval(degDetail, b.currentWorkPlanOptions())
		repDeg := download.EvaluateWorkPlan(baseVidLocal, planDeg, download.WorkEvalOptions{
			ItemKey: baseVidLocal.ItemKey, RawID: degDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_degraded", b.inspectDouyinCachedWorkDeferred(degDetail, baseVidLocal, QueueOriginFullCache, "", ""), repDeg, download.WorkVerdictDegraded)

		// 4. Conflict (media swap)
		swapDetail := baseVidDetail
		swapStream := *baseVidDetail.Video
		swapStream.URI = "v_dy_swapped"
		swapDetail.Video = &swapStream
		planSwap := b.buildDouyinWorkPlanForEval(swapDetail, b.currentWorkPlanOptions())
		repSwap := download.EvaluateWorkPlan(baseVidLocal, planSwap, download.WorkEvalOptions{
			ItemKey: baseVidLocal.ItemKey, RawID: swapDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_media_conflict", b.inspectDouyinCachedWorkDeferred(swapDetail, baseVidLocal, QueueOriginFullCache, "", ""), repSwap, download.WorkVerdictConflict)

		// 5. Missing-ID guard -> Conflict when unverified local video dimensions differ
		unverLocal := baseVidLocal
		unverLocal.AssetIDs = nil
		dvUnver := *baseVidLocal.DouyinVideo
		dvUnver.MediaID = ""
		unverLocal.DouyinVideo = &dvUnver
		repUnver := download.EvaluateWorkPlan(unverLocal, planUpg, download.WorkEvalOptions{
			ItemKey: unverLocal.ItemKey, RawID: upgDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_missing_id_guard", b.inspectDouyinCachedWorkDeferred(upgDetail, unverLocal, QueueOriginFullCache, "", ""), repUnver, download.WorkVerdictConflict)

		// 6. Douyin LivePhoto -> static image degradation (not conflict)
		lpLocal := library.ItemMetadata{
			ItemKey: "douyin:dynamic:7600102", RawID: "7600102", Site: "douyin", Kind: "dynamic",
			Status: "complete", Desc: "实况图文", CacheStandardVersion: library.DouyinCacheStandardVersion,
			AssetIDs: []string{"uri_lp_1"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440},
				{Role: "motion", Path: "images/01.mp4"},
			},
			NotePages: []library.NotePageRecord{{Index: 1, Kind: "live_photo", MediaID: "uri_lp_1", Image: "images/01.jpg", Motion: "images/01.mp4", Width: 1080, Height: 1440}},
		}
		lpDegDetail := douyin.WorkDetail{
			ID: "7600102", Kind: douyin.WorkKindNote, Desc: "实况图文",
			Pages: []douyin.NotePage{{Index: 1, Kind: douyin.NotePageImage, URI: "uri_lp_1", ImageURLs: []string{"https://p3.douyinpic.com/uri_lp_1.jpeg"}, Width: 1080, Height: 1440}},
		}
		planLPDeg := b.buildDouyinWorkPlanForEval(lpDegDetail, b.currentWorkPlanOptions())
		repLPDeg := download.EvaluateWorkPlan(lpLocal, planLPDeg, download.WorkEvalOptions{
			ItemKey: lpLocal.ItemKey, RawID: lpDegDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_livephoto_degraded", b.inspectDouyinCachedWorkDeferred(lpDegDetail, lpLocal, QueueOriginFullCache, "", ""), repLPDeg, download.WorkVerdictDegraded)

		// 7. Superset enrichment & PureDeletion
		noteLocal := library.ItemMetadata{
			ItemKey: "douyin:dynamic:7600103", RawID: "7600103", Site: "douyin", Kind: "dynamic",
			Status: "complete", Desc: "多图", CacheStandardVersion: library.DouyinCacheStandardVersion,
			AssetIDs: []string{"uri_1", "uri_2"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440},
				{Role: "image", Path: "images/02.jpg", Width: 1080, Height: 1440},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "uri_1", Image: "images/01.jpg", Width: 1080, Height: 1440},
				{Index: 2, Kind: "image", MediaID: "uri_2", Image: "images/02.jpg", Width: 1080, Height: 1440},
			},
		}
		supDetail := douyin.WorkDetail{
			ID: "7600103", Kind: douyin.WorkKindNote, Desc: "多图",
			Pages: []douyin.NotePage{
				{Index: 1, Kind: douyin.NotePageImage, URI: "uri_1", ImageURLs: []string{"https://p3.douyinpic.com/1.jpeg"}, Width: 1080, Height: 1440},
				{Index: 2, Kind: douyin.NotePageImage, URI: "uri_2", ImageURLs: []string{"https://p3.douyinpic.com/2.jpeg"}, Width: 1080, Height: 1440},
				{Index: 3, Kind: douyin.NotePageImage, URI: "uri_3", ImageURLs: []string{"https://p3.douyinpic.com/3.jpeg"}, Width: 1080, Height: 1440},
			},
		}
		planSup := b.buildDouyinWorkPlanForEval(supDetail, b.currentWorkPlanOptions())
		repSup := download.EvaluateWorkPlan(noteLocal, planSup, download.WorkEvalOptions{
			ItemKey: noteLocal.ItemKey, RawID: supDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_superset", b.inspectDouyinCachedWorkDeferred(supDetail, noteLocal, QueueOriginFullCache, "", ""), repSup, download.WorkVerdictSafeSuperset)

		delDetail := supDetail
		delDetail.Pages = supDetail.Pages[:1]
		planDel := b.buildDouyinWorkPlanForEval(delDetail, b.currentWorkPlanOptions())
		repDel := download.EvaluateWorkPlan(noteLocal, planDel, download.WorkEvalOptions{
			ItemKey: noteLocal.ItemKey, RawID: delDetail.ID, Origin: QueueOriginFullCache,
			DownloadSettings: dlCfg, TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "dy_pure_deletion", b.inspectDouyinCachedWorkDeferred(delDetail, noteLocal, QueueOriginFullCache, "", ""), repDel, download.WorkVerdictSafePureDeletion)
	})

	t.Run("weibo", func(t *testing.T) {
		wbMixLocal := library.ItemMetadata{
			ItemKey: "weibo:dynamic:5090201", RawID: "5090201", Site: "weibo", Kind: "dynamic",
			Status: "complete", Text: "微博混排", CacheStandardVersion: library.WeiboCacheStandardVersion,
			WeiboNoWMState: library.WeiboNoWMStateChecked,
			AssetIDs:       []string{"005Xpic1", "1034:500201"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440},
				{Role: "video", Path: "images/02.mp4", Width: 1920, Height: 1080, Duration: 20},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "005Xpic1", Image: "images/01.jpg", Width: 1080, Height: 1440},
				{
					Index: 2, Kind: "video", MediaID: "1034:500201", Video: "images/02.mp4",
					Width: 1920, Height: 1080, Duration: 20,
					VideoInfo: &library.DouyinVideoInfo{File: "images/02.mp4", MediaID: "1034:500201", Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000},
				},
			},
		}

		// 1. Case B pure-deletion preflight downgrade -> Degraded (both service & EvaluateWorkPlan)
		wbCaseBDeg := weibo.Post{
			Mid: "5090201", Text: "微博混排",
			Author: weibo.AuthorSummary{UID: "5201", ScreenName: "微博作者"},
			Video: &weibo.VideoAsset{
				ObjectID: "1034:500201", DurationSec: 20, TVComponentChecked: true,
				Selected: &weibo.VideoStream{URL: "https://f.video.weibocdn.com/synth/720.mp4", Width: 1280, Height: 720, FPS: 30, Bitrate: 1_500_000},
			},
		}
		planCaseBDeg := b.buildWeiboWorkPlanForEval(wbCaseBDeg, wbMixLocal.RawID)
		repCaseBDeg := download.EvaluateWorkPlan(wbMixLocal, planCaseBDeg, download.WorkEvalOptions{
			ItemKey: wbMixLocal.ItemKey, RawID: wbCaseBDeg.Mid, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, DisableWeiboNoWM: true, Now: fixedNow,
		})
		assertParity(t, "wb_caseb_degraded", b.inspectWeiboCachedPostDeferred(wbCaseBDeg, wbMixLocal, QueueOriginFullCache), repCaseBDeg, download.WorkVerdictDegraded)

		// 2. Case B pure-deletion with higher resolution -> SafePureDeletion + HasSafeWork -> inspectEnqueue
		wbCaseBUpg := wbCaseBDeg
		vidUpg := *wbCaseBDeg.Video
		selUpg := *wbCaseBDeg.Video.Selected
		selUpg.Width, selUpg.Height, selUpg.Bitrate = 3840, 2160, 12_000_000
		vidUpg.Selected = &selUpg
		wbCaseBUpg.Video = &vidUpg
		planCaseBUpg := b.buildWeiboWorkPlanForEval(wbCaseBUpg, wbMixLocal.RawID)
		repCaseBUpg := download.EvaluateWorkPlan(wbMixLocal, planCaseBUpg, download.WorkEvalOptions{
			ItemKey: wbMixLocal.ItemKey, RawID: wbCaseBUpg.Mid, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, DisableWeiboNoWM: true, Now: fixedNow,
		})
		assertParity(t, "wb_caseb_upgrade", b.inspectWeiboCachedPostDeferred(wbCaseBUpg, wbMixLocal, QueueOriginFullCache), repCaseBUpg, download.WorkVerdictSafePureDeletion)
		if !repCaseBUpg.HasSafeWork() {
			t.Fatalf("wb_caseb_upgrade: expected HasSafeWork=true")
		}

		// 3. Tier0MetaOnly (links/editCount backfill without media download)
		wbV5Local := library.ItemMetadata{
			ItemKey: "weibo:dynamic:5090202", RawID: "5090202", Site: "weibo", Kind: "dynamic",
			Status: "complete", Text: "微博静态图", CacheStandardVersion: library.WeiboCacheStandardVersion,
			WeiboNoWMState: library.WeiboNoWMStateChecked,
			AssetIDs:       []string{"005Xpic2"},
			Media:          []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440}},
			NotePages:      []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "005Xpic2", Image: "images/01.jpg", Width: 1080, Height: 1440}},
		}
		wbLinksPost := weibo.Post{
			Mid: "5090202", Text: "微博静态图",
			Author: weibo.AuthorSummary{UID: "5201", ScreenName: "微博作者"},
			Links:  []site.TextLink{{Label: "示例链接", URL: "https://example.com/wb"}},
			Images: []weibo.ImageAsset{{Index: 1, PicID: "005Xpic2", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/005Xpic2.jpg", Width: 1080, Height: 1440}},
		}
		planLinks := b.buildWeiboWorkPlanForEval(wbLinksPost, wbV5Local.RawID)
		repLinks := download.EvaluateWorkPlan(wbV5Local, planLinks, download.WorkEvalOptions{
			ItemKey: wbV5Local.ItemKey, RawID: wbLinksPost.Mid, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, DisableWeiboNoWM: true, Now: fixedNow,
		})
		assertParity(t, "wb_tier0", b.inspectWeiboCachedPostDeferred(wbLinksPost, wbV5Local, QueueOriginFullCache), repLinks, download.WorkVerdictTier0MetaOnly)

		// 4. Text edit conflict
		wbEdited := wbLinksPost
		wbEdited.Text = "微博正文已被作者彻底改写"
		planWbEdited := b.buildWeiboWorkPlanForEval(wbEdited, wbV5Local.RawID)
		repWbEdited := download.EvaluateWorkPlan(wbV5Local, planWbEdited, download.WorkEvalOptions{
			ItemKey: wbV5Local.ItemKey, RawID: wbEdited.Mid, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, DisableWeiboNoWM: true, Now: fixedNow,
		})
		assertParity(t, "wb_text_conflict", b.inspectWeiboCachedPostDeferred(wbEdited, wbV5Local, QueueOriginFullCache), repWbEdited, download.WorkVerdictConflict)
	})

	t.Run("x", func(t *testing.T) {
		xMixLocal := library.ItemMetadata{
			ItemKey: "x:dynamic:1900301", RawID: "1900301", Site: "x", Kind: "dynamic",
			Status: "complete", Text: "X mixed post", CacheStandardVersion: library.XCacheStandardVersion,
			AssetIDs: []string{"3_ximg1", "7_xvid2"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 900},
				{Role: "video", Path: "images/02.mp4", Width: 1920, Height: 1080, Duration: 18},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "3_ximg1", Image: "images/01.jpg", Width: 1200, Height: 900},
				{
					Index: 2, Kind: "video", MediaID: "7_xvid2", Video: "images/02.mp4",
					Width: 1920, Height: 1080, Duration: 18,
					VideoInfo: &library.DouyinVideoInfo{File: "images/02.mp4", MediaID: "7_xvid2", Width: 1920, Height: 1080, Bitrate: 2_500_000},
				},
			},
		}

		// 1. Case B pure-deletion preflight downgrade (X mixed -> lower-res single video)
		xCaseBDeg := x.Post{
			ID: "1900301", Text: "X mixed post",
			Author: x.AuthorSummary{RestID: "9301", ScreenName: "xauthor"},
			Media: []x.MediaItem{{
				Index: 1, Kind: x.MediaKindVideo, MediaKey: "7_xvid2",
				Width: 1280, Height: 720, DurationSec: 18, VideoBitrate: 832_000,
				VideoURL: "https://video.twimg.com/ext_tw_video/1900301/pu/vid/720.mp4",
			}},
		}
		planXCaseBDeg := b.buildXWorkPlanForEval(xCaseBDeg, xMixLocal.RawID, false, false)
		repXCaseBDeg := download.EvaluateWorkPlan(xMixLocal, planXCaseBDeg, download.WorkEvalOptions{
			ItemKey: xMixLocal.ItemKey, RawID: xCaseBDeg.ID, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "x_caseb_degraded", b.inspectXCachedPostDeferred(xCaseBDeg, xMixLocal, QueueOriginFullCache), repXCaseBDeg, download.WorkVerdictDegraded)

		// 2. X single-video HLS-only degradation
		xVidLocal := library.ItemMetadata{
			ItemKey: "x:dynamic:1900302", RawID: "1900302", Site: "x", Kind: "dynamic",
			Status: "complete", Text: "X video post", CacheStandardVersion: library.XCacheStandardVersion,
			AssetIDs: []string{"7_xsingle"},
			Media:    []library.MediaFile{{Role: "video", Path: "video.mp4", Width: 1280, Height: 720}},
			DouyinVideo: &library.DouyinVideoInfo{
				File: "video.mp4", MediaID: "7_xsingle", Width: 1280, Height: 720, Bitrate: 832_000,
			},
		}
		xHLSPost := x.Post{
			ID: "1900302", Text: "X video post",
			Author: x.AuthorSummary{RestID: "9301", ScreenName: "xauthor"},
			Media:  []x.MediaItem{{Index: 1, Kind: x.MediaKindVideo, MediaKey: "7_xsingle", HLSOnly: true}},
		}
		planXHLS := b.buildXWorkPlanForEval(xHLSPost, xVidLocal.RawID, true, false)
		repXHLS := download.EvaluateWorkPlan(xVidLocal, planXHLS, download.WorkEvalOptions{
			ItemKey: xVidLocal.ItemKey, RawID: xHLSPost.ID, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "x_hls_degraded", b.inspectXCachedPostDeferred(xHLSPost, xVidLocal, QueueOriginFullCache), repXHLS, download.WorkVerdictDegraded)

		// 3. X EditTweetIDs with non-snowflake test revision ID -> Conflict
		xEditedPost := x.Post{
			ID: "1900302", Text: "X video post edited",
			Author:       x.AuthorSummary{RestID: "9301", ScreenName: "xauthor"},
			EditTweetIDs: []string{"1900302", "1900399"},
			Media: []x.MediaItem{{
				Index: 1, Kind: x.MediaKindVideo, MediaKey: "7_xsingle",
				Width: 1280, Height: 720, VideoBitrate: 832_000,
				VideoURL: "https://video.twimg.com/ext_tw_video/1900302/pu/vid/720.mp4",
			}},
		}
		planXEdited := b.buildXWorkPlanForEval(xEditedPost, xVidLocal.RawID, true, false)
		repXEdited := download.EvaluateWorkPlan(xVidLocal, planXEdited, download.WorkEvalOptions{
			ItemKey: xVidLocal.ItemKey, RawID: xEditedPost.ID, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, RemoteHasNewerEditRevision: true, Now: fixedNow,
		})
		assertParity(t, "x_edit_tweet_ids_conflict", b.inspectXCachedPostDeferred(xEditedPost, xVidLocal, QueueOriginFullCache), repXEdited, download.WorkVerdictConflict)

		// 4. X superset enrichment -> SafeSuperset -> inspectEnqueue
		xSupPost := x.Post{
			ID: "1900301", Text: "X mixed post",
			Author: x.AuthorSummary{RestID: "9301", ScreenName: "xauthor"},
			Media: []x.MediaItem{
				{Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_ximg1", ImageURL: "https://pbs.twimg.com/media/x1.jpg", Width: 1200, Height: 900},
				{Index: 2, Kind: x.MediaKindVideo, MediaKey: "7_xvid2", VideoURL: "https://video.twimg.com/ext_tw_video/1900301/pu/vid/1080.mp4", Width: 1920, Height: 1080, DurationSec: 18, VideoBitrate: 2_500_000},
				{Index: 3, Kind: x.MediaKindPhoto, MediaKey: "3_ximg3", ImageURL: "https://pbs.twimg.com/media/x3.jpg", Width: 1200, Height: 900},
			},
		}
		planXSup := b.buildXWorkPlanForEval(xSupPost, xMixLocal.RawID, false, false)
		repXSup := download.EvaluateWorkPlan(xMixLocal, planXSup, download.WorkEvalOptions{
			ItemKey: xMixLocal.ItemKey, RawID: xSupPost.ID, Origin: QueueOriginFullCache,
			DownloadSettings:   settings.DownloadSettings{SaveCover: dlCfg.SaveCover},
			TrustManifestMedia: true, Now: fixedNow,
		})
		assertParity(t, "x_superset", b.inspectXCachedPostDeferred(xSupPost, xMixLocal, QueueOriginFullCache), repXSup, download.WorkVerdictSafeSuperset)
	})
}

func TestServiceConflictInspectionReviewEdgeCaseRegressions(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	b := newDiffTestBackend(t, "")
	b.queue.clock = newFakeQueueClock(fixedNow)

	// 1. P2 #3: Douyin unavailable video (Video == nil) carrying OriginalURLs must
	//    remain WorkVerdictDegraded -> inspectSkipNoOp instead of endlessly enqueuing.
	dyLocal := library.ItemMetadata{
		ItemKey: "douyin:video:7600901", RawID: "7600901", Site: "douyin", Kind: "video",
		Status: "complete", Desc: "无可用VOD流的抖音视频", Duration: 12,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		AssetIDs:             []string{"v_dy_901"},
		Media:                []library.MediaFile{{Role: "video", Path: "video.mp4", Width: 1080, Height: 1920}},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", MediaID: "v_dy_901", Width: 1080, Height: 1920,
			Gear: "normal_1080_0", QualityName: "1080P",
		},
	}
	dyNoVODWithOrig := douyin.WorkDetail{
		ID: "7600901", Kind: douyin.WorkKindVideo, Desc: "无可用VOD流的抖音视频", DurationSec: 12,
		MediaID:      "v_dy_901",
		OriginalURLs: []string{"https://aweme.snssdk.com/aweme/v1/play/?video_id=v_dy_901"},
		Video:        nil,
	}
	fallbackPlan := b.buildDouyinWorkPlanForEval(dyNoVODWithOrig, b.currentWorkPlanOptions())
	if len(fallbackPlan.OriginalURLs) != 0 {
		t.Fatalf("buildDouyinWorkPlanForEval error fallback must omit OriginalURLs, got %v", fallbackPlan.OriginalURLs)
	}
	if dec := b.inspectDouyinCachedWorkDeferred(dyNoVODWithOrig, dyLocal, QueueOriginFullCache, "", ""); dec.action != inspectSkipNoOp {
		t.Fatalf("Douyin nil Video + OriginalURLs = %+v, want inspectSkipNoOp", dec)
	}

	// 2. P2 #2a: X unstitchedThreadOnList when SelfThreadID != "" but post.ID is not
	//    present in meta.Thread must keep local NotePages/Media intact (no false conflict/degraded).
	xUnmatchedThreadLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:1900902", RawID: "1900902", Site: "x", Kind: "dynamic",
		Status: "complete", Text: "Thread root", CacheStandardVersion: library.XCacheStandardVersion,
		AssetIDs: []string{"3_thr_1"},
		Media:    []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 900}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_thr_1", Image: "images/01.jpg", Width: 1200, Height: 900},
		},
		Thread: []library.ItemThreadPart{
			{ID: "1900900", Text: "Ancestor"},
			{ID: "1900901", Text: "Other segment"},
		},
	}
	xUnmatchedThreadRemote := x.Post{
		ID: "1900902", Text: "Thread root", SelfThreadID: "1900900",
		Author: x.AuthorSummary{RestID: "9401", ScreenName: "xthr"},
		Media: []x.MediaItem{
			{Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_thr_1", ImageURL: "https://pbs.twimg.com/media/thr1.jpg", Width: 1200, Height: 900},
		},
	}
	if dec := b.inspectXCachedPostDeferred(xUnmatchedThreadRemote, xUnmatchedThreadLocal, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("X unstitched thread without matching tp.ID = %+v, want inspectSkipNoOp", dec)
	}

	// 3. P2 #2b: X unstitchedThreadOnList with sparse MediaIDs (page 1 empty, page 2 only in AssetIDs)
	//    must preserve page 2's MediaID during focal slicing and detect swaps on page 2.
	xSparseThreadLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:1900903", RawID: "1900903", Site: "x", Kind: "dynamic",
		Status: "complete", Text: "Focal tweet\nReply tweet", CacheStandardVersion: library.XCacheStandardVersion,
		AssetIDs: []string{"", "3_focal_2", "3_reply_3"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 900},
			{Role: "image", Path: "images/02.jpg", Width: 1200, Height: 900},
			{Role: "image", Path: "images/03.jpg", Width: 1200, Height: 900},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 1200, Height: 900},
			{Index: 2, Kind: "image", Image: "images/02.jpg", Width: 1200, Height: 900},
			{Index: 3, Kind: "image", MediaID: "3_reply_3", Image: "images/03.jpg", Width: 1200, Height: 900},
		},
		Thread: []library.ItemThreadPart{
			{ID: "1900903", Text: "Focal tweet", MediaIndexes: []int{1, 2}},
			{ID: "1900904", Text: "Reply tweet", MediaIndexes: []int{3}},
		},
	}
	xSparseSame := x.Post{
		ID: "1900903", Text: "Focal tweet",
		Author: x.AuthorSummary{RestID: "9401", ScreenName: "xthr"},
		Media: []x.MediaItem{
			{Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_focal_1", ImageURL: "https://pbs.twimg.com/media/f1.jpg", Width: 1200, Height: 900},
			{Index: 2, Kind: x.MediaKindPhoto, MediaKey: "3_focal_2", ImageURL: "https://pbs.twimg.com/media/f2.jpg", Width: 1200, Height: 900},
		},
	}
	if dec := b.inspectXCachedPostDeferred(xSparseSame, xSparseThreadLocal, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("X sparse focal thread unchanged = %+v, want inspectSkipNoOp", dec)
	}
	xSparseSwappedPage2 := xSparseSame
	xSparseSwappedPage2.Media = []x.MediaItem{
		{Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_focal_1", ImageURL: "https://pbs.twimg.com/media/f1.jpg", Width: 1200, Height: 900},
		{Index: 2, Kind: x.MediaKindPhoto, MediaKey: "3_focal_2_SWAPPED", ImageURL: "https://pbs.twimg.com/media/f2swap.jpg", Width: 1200, Height: 900},
	}
	if dec := b.inspectXCachedPostDeferred(xSparseSwappedPage2, xSparseThreadLocal, QueueOriginFullCache); dec.action != inspectConflict || dec.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("X sparse focal thread swapped page 2 = %+v, want media conflict", dec)
	}

	// 4. P2 #4a: Weibo Status=="partial" with 0 valid media and unavailable-only Missing
	//    must still report isSafeWeiboSupersetEnrichment == true when remote gains new media.
	wbPartialUnavailable := library.ItemMetadata{
		ItemKey: "weibo:dynamic:5090904", RawID: "5090904", Site: "weibo", Kind: "dynamic",
		Status: "partial", Text: "原图已挂的微博", CacheStandardVersion: library.WeiboCacheStandardVersion,
		Missing: []library.MissingRecord{{Item: "page_01", Reason: download.WeiboImageUnavailableReason}},
	}
	wbRecovered := weibo.Post{
		Mid: "5090904", Text: "原图已挂的微博",
		Author: weibo.AuthorSummary{UID: "5401", ScreenName: "微博作者"},
		Images: []weibo.ImageAsset{
			{Index: 1, PicID: "005Xnew1", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/005Xnew1.jpg", Width: 1080, Height: 1440},
		},
	}
	imgsRec, vidRec := wbRecovered.EffectiveMedia()
	if !isSafeWeiboSupersetEnrichment(wbPartialUnavailable, wbRecovered, imgsRec, vidRec, false) {
		t.Fatal("expected isSafeWeiboSupersetEnrichment=true for partial unavailable-only Weibo item gaining media")
	}

	// 5. P2 #4b: weiboInspectNeedsQualityUpgrade must return (false, false) when
	//    multi-page report is Degraded or Conflict even if another page could upgrade.
	wbMixedDegLocal := library.ItemMetadata{
		ItemKey: "weibo:dynamic:5090905", RawID: "5090905", Site: "weibo", Kind: "dynamic",
		Status: "complete", Text: "混排测试", CacheStandardVersion: library.WeiboCacheStandardVersion,
		AssetIDs: []string{"1034:500905", "005Xpic905"},
		Media: []library.MediaFile{
			{Role: "video", Path: "images/01.mp4", Width: 1920, Height: 1080, Duration: 15},
			{Role: "image", Path: "images/02.jpg", Width: 600, Height: 800},
		},
		NotePages: []library.NotePageRecord{
			{
				Index: 1, Kind: "video", MediaID: "1034:500905", Video: "images/01.mp4", Width: 1920, Height: 1080, Duration: 15,
				VideoInfo: &library.DouyinVideoInfo{File: "images/01.mp4", MediaID: "1034:500905", Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000},
			},
			{Index: 2, Kind: "image", MediaID: "005Xpic905", Image: "images/02.jpg", Width: 600, Height: 800},
		},
	}
	wbMixedDegPost := weibo.Post{
		Mid: "5090905", Text: "混排测试",
		Author: weibo.AuthorSummary{UID: "5401", ScreenName: "微博作者"},
		Images: []weibo.ImageAsset{
			{
				Index: 1, ObjectID: "1034:500905", Kind: weibo.MediaKindVideo,
				VideoStream: &weibo.VideoStream{URL: "https://f.video.weibocdn.com/synth/720.mp4", Width: 1280, Height: 720, FPS: 30, Bitrate: 1_200_000, DurationSec: 15},
			},
			{Index: 2, PicID: "005Xpic905", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/005Xpic905.jpg", Width: 1080, Height: 1440},
		},
	}
	imgsDeg, vidDeg := wbMixedDegPost.EffectiveMedia()
	if up, gifT0 := weiboInspectNeedsQualityUpgrade(wbMixedDegLocal, wbMixedDegPost, imgsDeg, vidDeg, false, true); up || gifT0 {
		t.Fatalf("weiboInspectNeedsQualityUpgrade on degraded multi-page = (%v, %v), want (false, false)", up, gifT0)
	}
	wbMixedConflictPost := wbMixedDegPost
	wbMixedConflictPost.Images = []weibo.ImageAsset{
		{
			Index: 1, ObjectID: "1034:500905_SWAPPED", Kind: weibo.MediaKindVideo,
			VideoStream: &weibo.VideoStream{URL: "https://f.video.weibocdn.com/synth/1080.mp4", Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000, DurationSec: 15},
		},
		{Index: 2, PicID: "005Xpic905", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/005Xpic905.jpg", Width: 1080, Height: 1440},
	}
	imgsConf, vidConf := wbMixedConflictPost.EffectiveMedia()
	if up, gifT0 := weiboInspectNeedsQualityUpgrade(wbMixedDegLocal, wbMixedConflictPost, imgsConf, vidConf, false, true); up || gifT0 {
		t.Fatalf("weiboInspectNeedsQualityUpgrade on conflicted multi-page = (%v, %v), want (false, false)", up, gifT0)
	}
}
