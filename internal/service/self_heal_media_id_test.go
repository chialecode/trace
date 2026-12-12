package service

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
	"github.com/chialecode/trace/internal/storage"
)

func TestStartupStockSelfHealMediaIDOfflineBackfillAndInspectFlow(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cacheDir := filepath.Join(tmp, "cache")
	loc := appdirs.Locations{
		AppName:         "trace-test",
		Channel:         "test",
		Mode:            "test",
		DataDir:         dataDir,
		DefaultCacheDir: cacheDir,
		CredentialsDir:  filepath.Join(dataDir, "credentials"),
		LogsDir:         filepath.Join(dataDir, "logs"),
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir); err != nil {
		t.Fatal(err)
	}

	// Pre-seed earlier self-heal markers so only media_id_offline_backfill_v2 runs on startup #1.
	seedSelfHeal := map[string]any{
		"version": 1,
		"markers": map[string]string{
			selfHealMarkerSwapV1:                      "2026-12-04T00:00:00Z",
			selfHealMarkerHashMismatchLocalModifiedV1: "2026-12-04T00:00:00Z",
		},
	}
	seedSHBytes, _ := json.Marshal(seedSelfHeal)
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), seedSHBytes)

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	img := makeSelfHealJPEG(t, 80, 60, color.RGBA{R: 50, G: 120, B: 210, A: 255})
	mp4 := makeSelfHealMP4(t, 60)

	// Helper to save item + overwrite raw item.json when testing legacy signed Media[].Source on disk.
	seedRawLegacyItem := func(itemDir string, meta library.ItemMetadata, rawOverrides map[string]string) library.ItemMetadata {
		t.Helper()
		saved, sErr := libStore.SaveItem(itemDir, meta)
		if sErr != nil {
			db.Close()
			t.Fatalf("SaveItem %s: %v", meta.ID, sErr)
		}
		if len(rawOverrides) > 0 {
			manifestPath := filepath.Join(itemDir, "item.json")
			rawBytes, rErr := os.ReadFile(manifestPath)
			if rErr != nil {
				db.Close()
				t.Fatal(rErr)
			}
			var doc map[string]any
			if err := json.Unmarshal(rawBytes, &doc); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if mediaList, ok := doc["media"].([]any); ok {
				for _, entry := range mediaList {
					mObj, _ := entry.(map[string]any)
					if p, _ := mObj["path"].(string); rawOverrides[p] != "" {
						mObj["source"] = rawOverrides[p]
					}
				}
			}
			patched, err := json.MarshalIndent(doc, "", "  ")
			if err != nil {
				db.Close()
				t.Fatal(err)
			}
			writeTestBytes(t, manifestPath, patched)
		}
		return saved
	}

	// 1. Derivable Douyin note (signed legacy Media[].Source in raw item.json).
	dyNoteDir := filepath.Join(cacheDir, "douyin", "secA", "works", "795101")
	writeTestBytes(t, filepath.Join(dyNoteDir, "images", "01.jpg"), img)
	dyNote := seedRawLegacyItem(dyNoteDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "douyin:dynamic:795101", RawID: "795101",
		Status: "complete", Title: "抖音图文", Desc: "抖音图文正文", PubTs: 1700000101,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: "secA", Name: "抖音作者"},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60},
		},
	}, map[string]string{
		"images/01.jpg": "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/dyOrig111111~tplv-dy-aweme-images:q75.jpeg?x-expires=1700000000&x-signature=sig",
	})

	// 2. Derivable Douyin single video (play?video_id=... in raw item.json).
	dyVidDir := filepath.Join(cacheDir, "douyin", "secA", "works", "795102")
	writeTestBytes(t, filepath.Join(dyVidDir, "video.mp4"), mp4)
	dyVid := seedRawLegacyItem(dyVidDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "douyin:video:795102", RawID: "795102",
		Status: "complete", Title: "抖音视频", Desc: "抖音视频正文", Duration: 2, PubTs: 1700000102,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: "secA", Name: "抖音作者"},
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280, Bitrate: 500000},
		Media: []library.MediaFile{
			{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4)), SHA256: sha256HexSelfHealTest(mp4), Width: 720, Height: 1280},
		},
	}, map[string]string{
		"video.mp4": "https://aweme.snssdk.com/aweme/v1/play/?video_id=v0200fg10000dyVid222&ratio=1080p",
	})

	// 3. Derivable Weibo photo (public sinaimg.cn pic_id).
	wbPhotoDir := filepath.Join(cacheDir, "weibo", "2001", "posts", "595103")
	writeTestBytes(t, filepath.Join(wbPhotoDir, "images", "01.jpg"), img)
	wbPhoto := seedRawLegacyItem(wbPhotoDir, library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:595103", RawID: "595103",
		Status: "complete", Title: "微博图文", Text: "微博图文正文", PubTs: 1700000103,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		WeiboNoWMState:       library.WeiboNoWMStateChecked,
		Author:               library.ItemAuthor{Site: "weibo", UID: "2001", Name: "微博作者"},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60},
		},
	}, map[string]string{
		"images/01.jpg": "https://wx1.sinaimg.cn/large/006wbPic333333.jpg",
	})

	// 4. Derivable X photo (pbs.twimg.com/media/<tok>).
	xPhotoDir := filepath.Join(cacheDir, "x", "3001", "posts", "1995104")
	writeTestBytes(t, filepath.Join(xPhotoDir, "images", "01.jpg"), img)
	xPhoto := seedRawLegacyItem(xPhotoDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "x:dynamic:1995104", RawID: "1995104",
		Status: "complete", Title: "X图文", Text: "X图文正文", PubTs: 1700000104,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "3001", Name: "X作者"},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60},
		},
	}, map[string]string{
		"images/01.jpg": "https://pbs.twimg.com/media/XPhotoTok4444?format=jpg&name=orig",
	})

	// 5. Derivable X single video (ext_tw_video_thumb cover -> 7_<id>).
	xVidDir := filepath.Join(cacheDir, "x", "3001", "posts", "1995105")
	writeTestBytes(t, filepath.Join(xVidDir, "cover.jpg"), img)
	writeTestBytes(t, filepath.Join(xVidDir, "video.mp4"), mp4)
	xVid := seedRawLegacyItem(xVidDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "x:dynamic:1995105", RawID: "1995105",
		Status: "complete", Title: "X视频", Text: "X视频正文", Duration: 2, PubTs: 1700000105,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "3001", Name: "X作者"},
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280, Bitrate: 800000},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60},
			{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4)), SHA256: sha256HexSelfHealTest(mp4), Width: 720, Height: 1280},
		},
	}, map[string]string{
		"cover.jpg": "https://pbs.twimg.com/ext_tw_video_thumb/1905555666777/pu/img/a.jpg",
	})

	// 6. Un-derivable Weibo single video (cover.jpg sinaimg.cn MUST NOT populate ObjectID).
	wbVidDir := filepath.Join(cacheDir, "weibo", "2001", "posts", "595106")
	writeTestBytes(t, filepath.Join(wbVidDir, "cover.jpg"), img)
	writeTestBytes(t, filepath.Join(wbVidDir, "video.mp4"), mp4)
	wbVid := seedRawLegacyItem(wbVidDir, library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:595106", RawID: "595106",
		Status: "complete", Title: "微博视频无ID", Text: "微博视频无ID正文", Duration: 2, PubTs: 1700000106,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		WeiboNoWMState:       library.WeiboNoWMStateChecked,
		Author:               library.ItemAuthor{Site: "weibo", UID: "2001", Name: "微博作者"},
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280, Bitrate: 500000},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60},
			{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4)), SHA256: sha256HexSelfHealTest(mp4), Width: 720, Height: 1280},
		},
	}, map[string]string{
		"cover.jpg": "https://wx1.sinaimg.cn/large/006coverOnly999.jpg",
		"video.mp4": "https://f.us.sinaimg.cn/00123456.mp4",
	})

	// 7. Un-derivable Douyin note (no Media[].Source at all).
	dyNoSrcDir := filepath.Join(cacheDir, "douyin", "secA", "works", "795107")
	writeTestBytes(t, filepath.Join(dyNoSrcDir, "images", "01.jpg"), img)
	dyNoSrc := seedRawLegacyItem(dyNoSrcDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "douyin:dynamic:795107", RawID: "795107",
		Status: "complete", Title: "无源抖音图文", Desc: "无源抖音图文正文", PubTs: 1700000107,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: "secA", Name: "抖音作者"},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60},
		},
	}, nil)

	// 7b. Un-derivable Douyin mixed-note video page (douyinpic.com cover + direct douyinvod.com video).
	//     Must NOT write cover TOS ID into NotePages/AssetIDs; must mark NeedsMediaIDBackfill=true
	//     so subsequent unchanged recheck avoids false conflict and backfills v0200... cleanly (P2 #2).
	dyMixVidDir := filepath.Join(cacheDir, "douyin", "secA", "works", "795110")
	writeTestBytes(t, filepath.Join(dyMixVidDir, "images", "01.jpg"), img)
	writeTestBytes(t, filepath.Join(dyMixVidDir, "images", "01.mp4"), mp4)
	dyMixVid := seedRawLegacyItem(dyMixVidDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "douyin:dynamic:795110", RawID: "795110",
		Status: "complete", Title: "抖音混排视频页", Desc: "抖音混排视频页正文", PubTs: 1700000110,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: "secA", Name: "抖音作者"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", Cover: "images/01.jpg", Video: "images/01.mp4",
			Width: 720, Height: 1280, Duration: 2,
			VideoInfo: &library.DouyinVideoInfo{File: "images/01.mp4", Width: 720, Height: 1280, Bitrate: 500000},
		}},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60},
			{Role: "video", Path: "images/01.mp4", Bytes: int64(len(mp4)), SHA256: sha256HexSelfHealTest(mp4), Width: 720, Height: 1280},
		},
	}, map[string]string{
		"images/01.jpg": "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/vidCov110110~noop.image",
		"images/01.mp4": "https://v26-web.douyinvod.com/abcdef123456/1700000000/video/tos/cn/tos-cn-ve-15/oA1234567890/?a=6383",
	})

	// 8. Already-complete X item & Bilibili item (must stay untouched).
	xDoneDir := filepath.Join(cacheDir, "x", "3001", "posts", "1995108")
	writeTestBytes(t, filepath.Join(xDoneDir, "images", "01.jpg"), img)
	xDone := seedRawLegacyItem(xDoneDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "x:dynamic:1995108", RawID: "1995108",
		Status: "complete", Title: "已有ID", Text: "已有ID正文", PubTs: 1700000108,
		AssetIDs:  []string{"3_888888"},
		Author:    library.ItemAuthor{Site: "x", UID: "3001", Name: "X作者"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "3_888888", Width: 80, Height: 60}},
		Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60}},
	}, nil)
	biliDir := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "995109")
	writeTestBytes(t, filepath.Join(biliDir, "images", "01.jpg"), img)
	biliItem := seedRawLegacyItem(biliDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "995109", RawID: "995109",
		Status: "complete", Title: "B站动态", Text: "B站动态正文", PubTs: 1700000109,
		Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "UP"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60}},
	}, nil)

	_ = db.Close()

	// Boot startup #1 (strictly offline, zero network calls).
	clock := &fixedClock{t: time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)}
	backend, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend startup #1: %v", err)
	}
	backendClosed := false
	defer func() {
		if !backendClosed {
			_ = backend.Close()
		}
	}()
	if err := backend.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal startup #1: %v", err)
	}

	// Verify marker persisted & sanitized in self-heal.json.
	rawSH, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		t.Fatalf("read self-heal.json: %v", err)
	}
	if !strings.Contains(string(rawSH), selfHealMarkerMediaIDOfflineBackfillV2) {
		t.Fatalf("expected marker %q in self-heal.json:\n%s", selfHealMarkerMediaIDOfflineBackfillV2, string(rawSH))
	}
	if strings.Contains(string(rawSH), tmp) || strings.Contains(string(rawSH), "http://") || strings.Contains(string(rawSH), "https://") {
		t.Fatalf("self-heal.json leaked path or URL:\n%s", string(rawSH))
	}

	// Assert all 5 derivable items got offline backfilled, with zero deletions & signed Douyin URLs scrubbed!
	gotDyNote, ok, err := backend.lib.GetItem(dyNote.ItemKey)
	if err != nil || !ok || !slices.Equal(gotDyNote.AssetIDs, []string{"tos-cn-i-0813_dyOrig111111"}) || gotDyNote.NeedsMediaIDBackfill {
		t.Fatalf("Douyin note self-heal mismatch: ok=%v err=%v assets=%v needs=%v", ok, err, gotDyNote.AssetIDs, gotDyNote.NeedsMediaIDBackfill)
	}
	if rawDyManifest, err := os.ReadFile(filepath.Join(dyNoteDir, "item.json")); err != nil || strings.Contains(string(rawDyManifest), "x-signature") || strings.Contains(string(rawDyManifest), "douyinpic.com") {
		t.Fatalf("expected saved Douyin item.json to scrub signed Source URL, err=%v", err)
	}
	if len(gotDyNote.RepairRecords) == 0 || gotDyNote.RepairRecords[len(gotDyNote.RepairRecords)-1].Action != "backfilled_media_id" {
		t.Fatalf("expected backfilled_media_id repair record on Douyin note, got %+v", gotDyNote.RepairRecords)
	}
	if b, err := os.ReadFile(filepath.Join(dyNoteDir, "images", "01.jpg")); err != nil || !bytes.Equal(b, img) {
		t.Fatalf("Douyin note image altered/deleted: err=%v", err)
	}

	gotDyVid, ok, err := backend.lib.GetItem(dyVid.ItemKey)
	if err != nil || !ok || library.SingleVideoMediaID(gotDyVid) != "v0200fg10000dyVid222" || gotDyVid.NeedsMediaIDBackfill {
		t.Fatalf("Douyin video self-heal mismatch: ok=%v err=%v id=%q needs=%v", ok, err, library.SingleVideoMediaID(gotDyVid), gotDyVid.NeedsMediaIDBackfill)
	}

	gotWbPhoto, ok, err := backend.lib.GetItem(wbPhoto.ItemKey)
	if err != nil || !ok || !slices.Equal(gotWbPhoto.AssetIDs, []string{"006wbPic333333"}) || gotWbPhoto.NeedsMediaIDBackfill {
		t.Fatalf("Weibo photo self-heal mismatch: ok=%v err=%v assets=%v needs=%v", ok, err, gotWbPhoto.AssetIDs, gotWbPhoto.NeedsMediaIDBackfill)
	}

	gotXPhoto, ok, err := backend.lib.GetItem(xPhoto.ItemKey)
	if err != nil || !ok || !slices.Equal(gotXPhoto.AssetIDs, []string{library.XDerivedMediaIDPrefix + "XPhotoTok4444"}) || gotXPhoto.NeedsMediaIDBackfill {
		t.Fatalf("X photo self-heal mismatch: ok=%v err=%v assets=%v needs=%v", ok, err, gotXPhoto.AssetIDs, gotXPhoto.NeedsMediaIDBackfill)
	}

	gotXVid, ok, err := backend.lib.GetItem(xVid.ItemKey)
	if err != nil || !ok || library.SingleVideoMediaID(gotXVid) != "7_1905555666777" || gotXVid.NeedsMediaIDBackfill {
		t.Fatalf("X video self-heal mismatch: ok=%v err=%v id=%q needs=%v", ok, err, library.SingleVideoMediaID(gotXVid), gotXVid.NeedsMediaIDBackfill)
	}

	// Assert the 2 un-derivable items got marked NeedsMediaIDBackfill=true, with zero deletions!
	gotWbVid, ok, err := backend.lib.GetItem(wbVid.ItemKey)
	if err != nil || !ok || !gotWbVid.NeedsMediaIDBackfill || library.SingleVideoMediaID(gotWbVid) != "" {
		t.Fatalf("Weibo un-derivable video should be marked NeedsMediaIDBackfill=true: ok=%v err=%v needs=%v id=%q", ok, err, gotWbVid.NeedsMediaIDBackfill, library.SingleVideoMediaID(gotWbVid))
	}
	gotDyNoSrc, ok, err := backend.lib.GetItem(dyNoSrc.ItemKey)
	if err != nil || !ok || !gotDyNoSrc.NeedsMediaIDBackfill || library.NotePageMediaID(gotDyNoSrc, 0) != "" {
		t.Fatalf("Douyin un-derivable note should be marked NeedsMediaIDBackfill=true: ok=%v err=%v needs=%v id=%q", ok, err, gotDyNoSrc.NeedsMediaIDBackfill, library.NotePageMediaID(gotDyNoSrc, 0))
	}
	gotDyMixVid, ok, err := backend.lib.GetItem(dyMixVid.ItemKey)
	if err != nil || !ok || !gotDyMixVid.NeedsMediaIDBackfill || library.NotePageMediaID(gotDyMixVid, 0) != "" || len(gotDyMixVid.AssetIDs) != 0 {
		t.Fatalf("Douyin mixed video with douyinvod.com URL must NOT adopt cover ID and must mark NeedsMediaIDBackfill=true: ok=%v err=%v needs=%v id=%q assets=%v", ok, err, gotDyMixVid.NeedsMediaIDBackfill, library.NotePageMediaID(gotDyMixVid, 0), gotDyMixVid.AssetIDs)
	}

	// Assert already-complete X item & Bilibili item stayed untouched.
	gotXDone, ok, err := backend.lib.GetItem(xDone.ItemKey)
	if err != nil || !ok || gotXDone.NeedsMediaIDBackfill || len(gotXDone.RepairRecords) != 0 {
		t.Fatalf("already-complete X item should be untouched: ok=%v err=%v needs=%v repairs=%+v", ok, err, gotXDone.NeedsMediaIDBackfill, gotXDone.RepairRecords)
	}
	gotBili, ok, err := backend.lib.GetItem(biliItem.ItemKey)
	if err != nil || !ok || gotBili.NeedsMediaIDBackfill || len(gotBili.RepairRecords) != 0 {
		t.Fatalf("Bilibili item should be untouched: ok=%v err=%v needs=%v repairs=%+v", ok, err, gotBili.NeedsMediaIDBackfill, gotBili.RepairRecords)
	}

	// --- Service inspection checks AFTER startup self-heal ---

	// A. Offline-derived Douyin note accurately detects same-count/same-dims swap!
	decDySwap := backend.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID: "795101", Kind: douyin.WorkKindNote, Desc: "抖音图文正文",
		Pages: []douyin.NotePage{{
			Index: 1, Kind: douyin.NotePageImage, URI: "tos-cn-i-0813_dySWAPPED999",
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/dySWAPPED999~noop.image"},
			Width:     80, Height: 60,
		}},
	}, gotDyNote, QueueOriginFullCache, "", "")
	if decDySwap.action != inspectConflict || decDySwap.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("offline-derived Douyin note swap must conflict: got %+v", decDySwap)
	}

	// B. Offline-derived Weibo photo accurately detects same-count/same-dims swap!
	decWbSwap := backend.inspectWeiboCachedPostDeferred(weibo.Post{
		Mid: "595103", Text: "微博图文正文",
		Images: []weibo.ImageAsset{{
			PicID: "006wbSWAPPED99", URL: "https://wx1.sinaimg.cn/large/006wbSWAPPED99.jpg",
			Kind: weibo.MediaKindImage, Width: 80, Height: 60,
		}},
	}, gotWbPhoto, QueueOriginFullCache)
	if decWbSwap.action != inspectConflict || decWbSwap.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("offline-derived Weibo photo swap must conflict: got %+v", decWbSwap)
	}

	// C. Offline-derived X photo (xmedia:XPhotoTok4444):
	//    C1: Swapped remote URL token (same dims) -> MUST conflict!
	decXSwap := backend.inspectXCachedPostDeferred(x.Post{
		ID: "1995104", Text: "X图文正文",
		Media: []x.MediaItem{{
			Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_1995104999",
			ImageURL: "https://pbs.twimg.com/media/XSwappedTok99?format=jpg&name=orig",
			Width:    80, Height: 60,
		}},
	}, gotXPhoto, QueueOriginFullCache)
	if decXSwap.action != inspectConflict || decXSwap.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("offline-derived X photo swap must conflict: got %+v", decXSwap)
	}
	//    C2: Matching remote URL token -> NO false conflict, and Tier 0 upgrades xmedia: -> 3_1995104001!
	decXMatch := backend.inspectXCachedPostDeferred(x.Post{
		ID: "1995104", Text: "X图文正文",
		Media: []x.MediaItem{{
			Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_1995104001",
			ImageURL: "https://pbs.twimg.com/media/XPhotoTok4444?format=jpg&name=orig",
			Width:    80, Height: 60,
		}},
	}, gotXPhoto, QueueOriginFullCache)
	if decXMatch.action != inspectSkipNoOp || decXMatch.postInspect == nil {
		t.Fatalf("offline-derived X photo matching URL must Tier-0 upgrade without conflict, got action=%v postInspect=%v", decXMatch.action, decXMatch.postInspect != nil)
	}
	decXMatch.postInspect()
	gotXUpgraded, ok, err := backend.lib.GetItem(xPhoto.ItemKey)
	if err != nil || !ok || gotXUpgraded.NotePages[0].MediaID != "3_1995104001" || !slices.Equal(gotXUpgraded.AssetIDs, []string{"3_1995104001"}) {
		t.Fatalf("X Tier-0 upgrade did not promote MediaKey: ok=%v err=%v pages=%+v assets=%v", ok, err, gotXUpgraded.NotePages, gotXUpgraded.AssetIDs)
	}

	// D. Un-derivable NeedsMediaIDBackfill=true Douyin note:
	//    D1: Remote higher-res image -> MUST conflict (never enqueue silent replacement)!
	decDyUnverifiedSwap := backend.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID: "795107", Kind: douyin.WorkKindNote, Desc: "无源抖音图文正文",
		Pages: []douyin.NotePage{{
			Index: 1, Kind: douyin.NotePageImage, URI: "tos-cn-i-0813_newBig999",
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/newBig999~noop.image"},
			Width:     160, Height: 120,
		}},
	}, gotDyNoSrc, QueueOriginFullCache, "", "")
	if decDyUnverifiedSwap.action != inspectConflict || decDyUnverifiedSwap.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("unverified NeedsMediaIDBackfill Douyin note dim change/upgrade must conflict, got %+v", decDyUnverifiedSwap)
	}
	//    D2: Clean unchanged detail (same dims) -> Tier 0 backfills MediaID & clears NeedsMediaIDBackfill,
	//        and a subsequent swap accurately returns ConflictReasonMedia!
	decDyBackfill := backend.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID: "795107", Kind: douyin.WorkKindNote, Desc: "无源抖音图文正文",
		Pages: []douyin.NotePage{{
			Index: 1, Kind: douyin.NotePageImage, URI: "tos-cn-i-0813_backfilled107",
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/backfilled107.jpg"},
			Width:     80, Height: 60,
		}},
	}, gotDyNoSrc, QueueOriginFullCache, "", "")
	if decDyBackfill.action != inspectSkipNoOp || decDyBackfill.postInspect == nil {
		t.Fatalf("clean unchanged detail should Tier-0 backfill IDs, got action=%v postInspect=%v", decDyBackfill.action, decDyBackfill.postInspect != nil)
	}
	decDyBackfill.postInspect()
	gotDyAfterBackfill, ok, err := backend.lib.GetItem(dyNoSrc.ItemKey)
	if err != nil || !ok || gotDyAfterBackfill.NeedsMediaIDBackfill || !slices.Equal(gotDyAfterBackfill.AssetIDs, []string{"tos-cn-i-0813_backfilled107"}) {
		t.Fatalf("Tier-0 backfill did not populate IDs and clear flag: ok=%v err=%v needs=%v assets=%v", ok, err, gotDyAfterBackfill.NeedsMediaIDBackfill, gotDyAfterBackfill.AssetIDs)
	}
	decDyAfterSwap := backend.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID: "795107", Kind: douyin.WorkKindNote, Desc: "无源抖音图文正文",
		Pages: []douyin.NotePage{{
			Index: 1, Kind: douyin.NotePageImage, URI: "tos-cn-i-0813_swappedLater",
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/swappedLater.jpg"},
			Width:     80, Height: 60,
		}},
	}, gotDyAfterBackfill, QueueOriginFullCache, "", "")
	if decDyAfterSwap.action != inspectConflict || decDyAfterSwap.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("subsequent swap after Tier-0 ID backfill must conflict, got %+v", decDyAfterSwap)
	}

	// D3: Douyin mixed-note video page (marked NeedsMediaIDBackfill=true after skipping cover TOS ID):
	//     unchanged remote detail with pure video URI "v0200fg10000mix110" -> NO false conflict,
	//     Tier 0 backfills MediaID/AssetIDs and clears NeedsMediaIDBackfill!
	decDyMixVid := backend.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID: "795110", Kind: douyin.WorkKindNote, Desc: "抖音混排视频页正文",
		Pages: []douyin.NotePage{{
			Index: 1, Kind: douyin.NotePageVideo, URI: "v0200fg10000mix110",
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/vidCov110110.jpg"},
			Width:     720, Height: 1280,
			VideoStream: &douyin.SelectedVODStream{
				URI: "v0200fg10000mix110", Width: 720, Height: 1280, BitRate: 500000, DurationSec: 2,
				URLs: []string{"https://v26-web.douyinvod.com/abcdef123456/1700000000/video/tos/cn/tos-cn-ve-15/oA1234567890/?a=6383"},
			},
		}},
	}, gotDyMixVid, QueueOriginFullCache, "", "")
	if decDyMixVid.action != inspectSkipNoOp || decDyMixVid.postInspect == nil {
		t.Fatalf("Douyin mixed video unchanged detail must Tier-0 backfill without false conflict, got action=%v conflict=%+v postInspect=%v", decDyMixVid.action, decDyMixVid.conflict, decDyMixVid.postInspect != nil)
	}
	decDyMixVid.postInspect()
	gotDyMixVidAfter, ok, err := backend.lib.GetItem(dyMixVid.ItemKey)
	if err != nil || !ok || gotDyMixVidAfter.NeedsMediaIDBackfill || !slices.Equal(gotDyMixVidAfter.AssetIDs, []string{"v0200fg10000mix110"}) || gotDyMixVidAfter.NotePages[0].MediaID != "v0200fg10000mix110" {
		t.Fatalf("Douyin mixed video Tier-0 backfill mismatch: ok=%v err=%v needs=%v assets=%v pages=%+v", ok, err, gotDyMixVidAfter.NeedsMediaIDBackfill, gotDyMixVidAfter.AssetIDs, gotDyMixVidAfter.NotePages)
	}

	// E. Un-derivable NeedsMediaIDBackfill=true Weibo single video + EditCount bump -> MUST conflict!
	decWbEdit := backend.inspectWeiboCachedPostDeferred(weibo.Post{
		Mid: "595106", Text: "微博视频无ID正文", EditCount: 1,
		Video: &weibo.VideoAsset{
			ObjectID: "1034:999888777", DurationSec: 2,
			Selected: &weibo.VideoStream{URL: "https://f.us.sinaimg.cn/new.mp4", Width: 720, Height: 1280, Bitrate: 500000},
		},
	}, gotWbVid, QueueOriginFullCache)
	if decWbEdit.action != inspectConflict || decWbEdit.conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("unverified Weibo video with EditCount bump must conflict, got %+v", decWbEdit)
	}

	// F. Restart startup #2: marker prevents re-scanning newly inserted ID-less item.
	lateDir := filepath.Join(cacheDir, "weibo", "2001", "posts", "595199")
	writeTestBytes(t, filepath.Join(lateDir, "images", "01.jpg"), img)
	lateItem, err := backend.lib.SaveItem(lateDir, library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:595199", RawID: "595199",
		Status: "complete", Title: "重启后新增无ID", Text: "重启后新增", PubTs: 1700000199,
		Author:    library.ItemAuthor{Site: "weibo", UID: "2001", Name: "微博作者"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 80, Height: 60}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Close(); err != nil {
		t.Fatalf("backend.Close #1: %v", err)
	}
	backendClosed = true

	backend2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend startup #2: %v", err)
	}
	defer func() { _ = backend2.Close() }()
	if err := backend2.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal startup #2: %v", err)
	}

	gotLate, ok, err := backend2.lib.GetItem(lateItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem lateItem after startup #2: ok=%v err=%v", ok, err)
	}
	if gotLate.NeedsMediaIDBackfill {
		t.Fatal("startup #2 must NOT re-scan after media_id_offline_backfill_v2 marker is persisted")
	}
}
