package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

func setupConflictStageTestManager(t *testing.T, biliClient site.VideoDownloadClient) (*Manager, *library.Store, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "library.db")
	cacheDir := filepath.Join(tmp, "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, _, _, err := storage.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	libStore, err := library.OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatal(err)
	}
	dlCfg := settings.Default(cacheDir).Download
	dlCfg.SaveCover = true
	dlCfg.SaveDanmaku = false
	dlCfg.SaveSubtitles = false
	mgr, err := NewManager(db, libStore, biliClient, dlCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetBackoffScale(time.Millisecond)
	return mgr, libStore, cacheDir
}

func writeSeedMediaFile(t *testing.T, itemDir, rel string, data []byte) (int64, string) {
	t.Helper()
	full := filepath.Join(itemDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:])
}

func TestConflictStageWeibo6Valid3PlaceholderNonRegressionAndOfflineCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mgr, libStore, cacheDir := setupConflictStageTestManager(t, nil)

	validJPG := makeSyntheticJPEG(t, 64, 48, color.RGBA{R: 40, G: 120, B: 200, A: 255})
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)

	var validSlotHits atomic.Int32
	var placeholderSlotHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/valid/"):
			validSlotHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(validJPG)))
			_, _ = w.Write(validJPG)
		case strings.HasPrefix(r.URL.Path, "/expired/"):
			placeholderSlotHits.Add(1)
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	itemDir, err := library.WeiboPostDir(cacheDir, "1000001", "5001000000000001", false)
	if err != nil {
		t.Fatal(err)
	}
	var seedMedia []library.MediaFile
	var seedPages []library.NotePageRecord
	var seedAssets []string
	var planPages []PlannedNotePage

	for i := 1; i <= 9; i++ {
		mid := fmt.Sprintf("pic%02dvalidtoken", i)
		seedAssets = append(seedAssets, mid)
		if i <= 6 {
			rel := fmt.Sprintf("images/%02d.jpg", i)
			sz, sha := writeSeedMediaFile(t, itemDir, rel, validJPG)
			seedMedia = append(seedMedia, library.MediaFile{
				Role: "image", Path: rel, Bytes: sz, SHA256: sha, Width: 64, Height: 48,
			})
			seedPages = append(seedPages, library.NotePageRecord{
				Index: i, Kind: "image", MediaID: mid, Image: rel, Width: 64, Height: 48,
			})
			planPages = append(planPages, PlannedNotePage{
				Index: i, Kind: "image", MediaID: mid, Width: 64, Height: 48,
				ImageURLs: []string{fmt.Sprintf("%s/valid/%02d.jpg", srv.URL, i)},
			})
		} else {
			rel := fmt.Sprintf("images/%02d.gif", i)
			sz, sha := writeSeedMediaFile(t, itemDir, rel, placeholderGIF)
			seedMedia = append(seedMedia, library.MediaFile{
				Role: "image", Path: rel, Bytes: sz, SHA256: sha, Width: 64, Height: 48,
			})
			seedPages = append(seedPages, library.NotePageRecord{
				Index: i, Kind: "image", MediaID: mid, Image: rel, Width: 64, Height: 48,
			})
			planPages = append(planPages, PlannedNotePage{
				Index: i, Kind: "image", MediaID: mid, Width: 64, Height: 48,
				ImageURLs: []string{fmt.Sprintf("%s/expired/%02d.jpg", srv.URL, i)},
			})
		}
	}

	v1Meta := library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:5001000000000001",
		Site:                 "weibo",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "旧版微博文案",
		Text:                 "旧版微博文案",
		URL:                  "https://weibo.com/1000001/5001000000000001",
		PubTs:                1700000000,
		Author:               library.ItemAuthor{Site: "weibo", UID: "1000001", Name: "WeiboAuthorA"},
		Media:                seedMedia,
		NotePages:            seedPages,
		AssetIDs:             seedAssets,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
	}
	savedV1, err := libStore.SaveItem(itemDir, v1Meta)
	if err != nil {
		t.Fatal(err)
	}

	v2Plan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      savedV1.ItemKey,
		Kind:         "dynamic",
		TargetID:     "5001000000000001",
		AuthorUID:    "1000001",
		AuthorName:   "WeiboAuthorA",
		Title:        "新版微博文案已编辑",
		Desc:         "新版微博文案已编辑",
		CanonicalURL: "https://weibo.com/1000001/5001000000000001",
		PubTs:        1700000000,
		Pages:        planPages,
		Transport:    localhostTransport(site.Weibo),
	}

	res, err := mgr.StageConflictSnapshot(ctx, ConflictStageRequest{
		ConflictID:        "cf_weibo9img",
		ItemKey:           savedV1.ItemKey,
		Site:              site.Weibo,
		Kind:              "dynamic",
		TargetID:          "5001000000000001",
		RemoteFingerprint: "fp_v2_9img_1234",
		WorkPlan:          &v2Plan,
	})
	if err != nil {
		t.Fatalf("StageConflictSnapshot failed on 6-valid+3-placeholder post: %v", err)
	}
	if validSlotHits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for 6 unchanged valid V1 images, got %d", validSlotHits.Load())
	}
	if placeholderSlotHits.Load() < 3 {
		t.Fatalf("expected >=3 probes on expired placeholder slots, got %d", placeholderSlotHits.Load())
	}
	if res.Status != ConflictStageStatusPartial {
		t.Fatalf("Stage Status = %q, want %q", res.Status, ConflictStageStatusPartial)
	}
	if res.Degraded {
		t.Fatalf("expected Degraded=false (0->0 legacy placeholder non-regression), got true (%s)", res.DegradedReason)
	}
	if res.MissingCount != 3 {
		t.Fatalf("MissingCount = %d, want 3", res.MissingCount)
	}

	// Stage dir must contain stage-manifest.json + *.part, NEVER item.json.
	stageDir, err := library.ResolveConflictStageDir(itemDir, res.StageDirName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stageDir, "item.json")); !os.IsNotExist(err) {
		t.Fatalf("stage dir MUST NEVER contain item.json, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(stageDir, ConflictStageManifestFile)); err != nil {
		t.Fatalf("stage-manifest.json missing: %v", err)
	}

	// V1 item.json and download_tasks must remain untouched during staging.
	curV1, ok, err := libStore.GetItem(savedV1.ItemKey)
	if err != nil || !ok || curV1.Text != "旧版微博文案" {
		t.Fatalf("V1 mutated during StageConflictSnapshot: ok=%v err=%v text=%q", ok, err, curV1.Text)
	}
	tasks, err := mgr.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("StageConflictSnapshot must not write download_tasks, got %d", len(tasks))
	}

	// Whitelist path resolution accepts registered media and rejects manifest/traversal/unknown.
	gotImgPath, err := ResolveConflictStageMediaPath(itemDir, res.StageDirName, "images/01.jpg")
	if err != nil || !strings.HasSuffix(gotImgPath, ".part") {
		t.Fatalf("ResolveConflictStageMediaPath valid: path=%q err=%v", gotImgPath, err)
	}
	for _, bad := range []string{ConflictStageManifestFile, "../item.json", "images/99.jpg", "images/07.gif"} {
		if _, rErr := ResolveConflictStageMediaPath(itemDir, res.StageDirName, bad); rErr == nil {
			t.Fatalf("ResolveConflictStageMediaPath(%q) must fail", bad)
		}
	}

	// Shut down remote server completely: commit MUST work 100% offline!
	srv.Close()
	committed, err := mgr.CommitStagedConflictSwap(ctx, savedV1.ItemKey, res.StageDirName, "fp_v2_9img_1234", ConflictResolveUseRemote)
	if err != nil {
		t.Fatalf("CommitStagedConflictSwap(use_remote) on non-degraded partial failed: %v", err)
	}
	if committed.Text != "新版微博文案已编辑" {
		t.Fatalf("committed text = %q, want 新版微博文案已编辑", committed.Text)
	}
	if len(committed.Missing) != 3 {
		t.Fatalf("committed missing count = %d, want 3", len(committed.Missing))
	}
	// Persistent stage dir stays intact until caller cleans it up.
	if _, _, _, err := VerifyConflictStage(itemDir, res.StageDirName, "fp_v2_9img_1234"); err != nil {
		t.Fatalf("persistent stage dir should remain verifiable until caller removes it: %v", err)
	}
}

func TestConflictStageMixedDegradedTruthTableAndAllLostAbort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mgr, libStore, cacheDir := setupConflictStageTestManager(t, nil)

	imgA := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 10, G: 200, B: 30, A: 255})
	imgB := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 200, G: 30, B: 10, A: 255})
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/expired_new.jpg":
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	itemDir, err := library.WeiboPostDir(cacheDir, "1000002", "5001000000000002", false)
	if err != nil {
		t.Fatal(err)
	}
	szA, shaA := writeSeedMediaFile(t, itemDir, "images/01.jpg", imgA)
	szB, shaB := writeSeedMediaFile(t, itemDir, "images/02.jpg", imgB)
	v1, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5001000000000002", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "V1", Text: "V1", URL: "https://weibo.com/1000002/5001000000000002", PubTs: 1700000000,
		Author: library.ItemAuthor{Site: "weibo", UID: "1000002", Name: "WeiboAuthorB"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: szA, SHA256: shaA, Width: 48, Height: 48},
			{Role: "image", Path: "images/02.jpg", Bytes: szB, SHA256: shaB, Width: 48, Height: 48},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "pic_keep_a", Image: "images/01.jpg", Width: 48, Height: 48},
			{Index: 2, Kind: "image", MediaID: "pic_old_b", Image: "images/02.jpg", Width: 48, Height: 48},
		},
		AssetIDs:             []string{"pic_keep_a", "pic_old_b"},
		CacheStandardVersion: library.WeiboCacheStandardVersion,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: All remote media lost -> hard-abort ErrRemoteDegradedRefused + clean stage dir.
	allLostPlan := WorkDownloadPlan{
		Site: site.Weibo, ItemKey: v1.ItemKey, Kind: "dynamic", TargetID: "5001000000000002",
		AuthorUID: "1000002", AuthorName: "WeiboAuthorB", Title: "V2 All Lost", Desc: "V2 All Lost",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "pic_new_x", Width: 48, Height: 48, ImageURLs: []string{srv.URL + "/expired_new.jpg"}},
		},
		Transport: localhostTransport(site.Weibo),
	}
	_, err = mgr.StageConflictSnapshot(ctx, ConflictStageRequest{
		ConflictID: "cf_all_lost", ItemKey: v1.ItemKey, Site: site.Weibo, Kind: "dynamic",
		TargetID: "5001000000000002", RemoteFingerprint: "fp_alllost_1", WorkPlan: &allLostPlan,
	})
	if !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("all-media-lost StageConflictSnapshot err = %v, want ErrRemoteDegradedRefused", err)
	}
	entries, _ := os.ReadDir(itemDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), library.ConflictStageDirPrefix) {
			t.Fatalf("failed stage dir %q was not cleaned up", e.Name())
		}
	}

	// Case 2: Mixed edit where pic_keep_a is reused from V1 and NEW pic_new_c degraded.
	mixedPlan := WorkDownloadPlan{
		Site: site.Weibo, ItemKey: v1.ItemKey, Kind: "dynamic", TargetID: "5001000000000002",
		AuthorUID: "1000002", AuthorName: "WeiboAuthorB", Title: "V2 Mixed", Desc: "V2 Mixed",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "pic_keep_a", Width: 48, Height: 48, ImageURLs: []string{srv.URL + "/never_fetched.jpg"}},
			{Index: 2, Kind: "image", MediaID: "pic_new_c", Width: 48, Height: 48, ImageURLs: []string{srv.URL + "/expired_new.jpg"}},
		},
		Transport: localhostTransport(site.Weibo),
	}
	res, err := mgr.StageConflictSnapshot(ctx, ConflictStageRequest{
		ConflictID: "cf_mixed_deg", ItemKey: v1.ItemKey, Site: site.Weibo, Kind: "dynamic",
		TargetID: "5001000000000002", RemoteFingerprint: "fp_mixed_1", WorkPlan: &mixedPlan,
	})
	if err != nil {
		t.Fatalf("mixed degraded StageConflictSnapshot failed: %v", err)
	}
	if res.Status != ConflictStageStatusPartial || !res.Degraded {
		t.Fatalf("expected Status=partial Degraded=true, got status=%q degraded=%v", res.Status, res.Degraded)
	}

	// use_remote MUST be refused on degraded partial stage!
	if _, err := mgr.CommitStagedConflictSwap(ctx, v1.ItemKey, res.StageDirName, "fp_mixed_1", ConflictResolveUseRemote); !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("CommitStagedConflictSwap(use_remote) on degraded partial err = %v, want ErrRemoteDegradedRefused", err)
	}
	// keep_both MUST succeed offline, archiving V1 and keeping V2 partial!
	committed, err := mgr.CommitStagedConflictSwap(ctx, v1.ItemKey, res.StageDirName, "fp_mixed_1", ConflictResolveKeepBoth)
	if err != nil {
		t.Fatalf("CommitStagedConflictSwap(keep_both) on degraded partial failed: %v", err)
	}
	if committed.Text != "V2 Mixed" {
		t.Fatalf("committed text = %q, want V2 Mixed", committed.Text)
	}
	items, err := libStore.ListItems(library.FeedFilter{Site: "weibo"})
	if err != nil {
		t.Fatal(err)
	}
	foundArchive := false
	for _, it := range items {
		if it.ArchivedOf == v1.ItemKey {
			foundArchive = true
			break
		}
	}
	if !foundArchive {
		t.Fatalf("expected archived V1 snapshot after keep_both")
	}
}

func TestConflictStageBilibiliVideoRollbackPreservesStageAndDynamicLinkedVideo(t *testing.T) {
	// Not parallel because testSwapHook is package-global.
	ctx := context.Background()

	v1Bytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	v2Bytes, err := BuildSyntheticVideoM4S(90, 30)
	if err != nil {
		t.Fatal(err)
	}
	a1Bytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}
	a2Bytes, err := BuildSyntheticAudioM4S(141)
	if err != nil {
		t.Fatal(err)
	}
	coverJPG := makeSyntheticJPEG(t, 64, 36, color.RGBA{R: 20, G: 80, B: 180, A: 255})
	dynImg1 := makeSyntheticJPEG(t, 64, 64, color.RGBA{R: 180, G: 80, B: 20, A: 255})
	dynImg2 := makeSyntheticJPEG(t, 64, 64, color.RGBA{R: 80, G: 180, B: 20, A: 255})

	var playURLHitsCID1001 atomic.Int32
	var playURLHitsCID2002 atomic.Int32
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		if bvid == "BV19x411w7LV" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV19x411w7LV", "aid": 190002, "title": "Linked Video V2", "desc": "Linked Desc",
					"pic": srvURL + "/media/cover.jpg", "pubdate": 1700000100, "duration": 2,
					"owner": map[string]any{"mid": 700, "name": "BiliAuthor", "face": srvURL + "/media/cover.jpg"},
					"pages": []map[string]any{
						{"cid": 3001, "page": 1, "part": "L1", "duration": 2, "dimension": map[string]any{"width": 16, "height": 16}},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		cid := r.URL.Query().Get("cid")
		vPath, aPath, dSec := "/media/v1.m4s", "/media/a1.m4s", 2
		switch cid {
		case "1001":
			playURLHitsCID1001.Add(1)
		case "2002":
			playURLHitsCID2002.Add(1)
			vPath, aPath, dSec = "/media/v2.m4s", "/media/a2.m4s", 3
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality": 80, "accept_format": "dash", "accept_quality": []int{80},
				"dash": map[string]any{
					"duration": dSec,
					"video": []map[string]any{
						{"id": 80, "baseUrl": srvURL + vPath, "codecid": 7, "codecs": "avc1.42c00a", "width": 16, "height": 16, "frameRate": "30.0", "bandwidth": 500000},
					},
					"audio": []map[string]any{
						{"id": 30280, "baseUrl": srvURL + aPath, "codecs": "mp4a.40.2", "bandwidth": 192000},
					},
				},
			},
		})
	})
	mux.HandleFunc("/media/v1.m4s", func(w http.ResponseWriter, r *http.Request) { serveRangeBytes(w, r, v1Bytes, "video/mp4", 0, nil) })
	mux.HandleFunc("/media/v2.m4s", func(w http.ResponseWriter, r *http.Request) { serveRangeBytes(w, r, v2Bytes, "video/mp4", 0, nil) })
	mux.HandleFunc("/media/a1.m4s", func(w http.ResponseWriter, r *http.Request) { serveRangeBytes(w, r, a1Bytes, "audio/mp4", 0, nil) })
	mux.HandleFunc("/media/a2.m4s", func(w http.ResponseWriter, r *http.Request) { serveRangeBytes(w, r, a2Bytes, "audio/mp4", 0, nil) })
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) { serveRangeBytes(w, r, coverJPG, "image/jpeg", 0, nil) })
	mux.HandleFunc("/media/dyn1.jpg", func(w http.ResponseWriter, r *http.Request) { serveRangeBytes(w, r, dynImg1, "image/jpeg", 0, nil) })
	mux.HandleFunc("/media/dyn2.jpg", func(w http.ResponseWriter, r *http.Request) { serveRangeBytes(w, r, dynImg2, "image/jpeg", 0, nil) })

	mgr, libStore, srv := setupDownloadEnv(t, mux, 2)
	srvURL = srv.URL
	cacheDir := libStore.CacheDir()

	// 1. Seed Bilibili 2P video V1 (CID 1001 + CID 1002), both at max quality qn=80.
	vidDir := filepath.Join(cacheDir, "bilibili", "700", "videos", "BV19x411w7ST")
	mp4Bytes := buildProgressiveWithoutElst(t, true, false, 0)
	p1Sz, p1SHA := writeSeedMediaFile(t, vidDir, "P01.mp4", mp4Bytes)
	p2Sz, p2SHA := writeSeedMediaFile(t, vidDir, "P02.mp4", mp4Bytes)
	covSz, covSHA := writeSeedMediaFile(t, vidDir, "cover.jpg", coverJPG)
	v1Vid, err := libStore.SaveItem(vidDir, library.ItemMetadata{
		Version: 1, ID: "video:BV19x411w7ST", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "Video V1", Desc: "V1", URL: "https://www.bilibili.com/video/BV19x411w7ST", PubTs: 1700000000, Duration: 4,
		Author: library.ItemAuthor{Mid: 700, Name: "BiliAuthor"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Bytes: covSz, SHA256: covSHA},
			{Role: "video", Path: "P01.mp4", Bytes: p1Sz, SHA256: p1SHA, Duration: 2},
			{Role: "video", Path: "P02.mp4", Bytes: p2Sz, SHA256: p2SHA, Duration: 2},
		},
		Parts: []library.VideoPartRecord{
			{
				Page: 1, CID: 1001, Title: "P1", Duration: 2, File: "P01.mp4",
				Video:     library.PartVideoInfo{Quality: 80, QualityName: "1080P", Codecs: "avc1"},
				Audio:     library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
				Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280},
			},
			{
				Page: 2, CID: 1002, Title: "P2", Duration: 2, File: "P02.mp4",
				Video:     library.PartVideoInfo{Quality: 80, QualityName: "1080P", Codecs: "avc1"},
				Audio:     library.PartAudioInfo{Quality: 30280, SavedAs: "P02.mp4"},
				Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280},
			},
		},
		ExpectedPages: []int{1, 2}, RemotePartCount: 2, DirectCached: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stage V2: P1 unchanged CID 1001 (must be reused with 0 PlayURL!), P2 changed to CID 2002.
	prefetchedV2 := site.VideoDetail{
		BVID: "BV19x411w7ST", AID: 190001, Title: "Video V2", Desc: "V2",
		Cover: srv.URL + "/media/cover.jpg", CanonicalURL: "https://www.bilibili.com/video/BV19x411w7ST",
		PubTs: 1700000000, Duration: 5, Author: site.AuthorInfo{Mid: 700, Name: "BiliAuthor"},
		Pages: []site.VideoPage{
			{Page: 1, CID: 1001, Title: "P1", Duration: 2, Width: 16, Height: 16},
			{Page: 2, CID: 2002, Title: "P2-New", Duration: 3, Width: 16, Height: 16},
		},
	}
	resVid, err := mgr.StageConflictSnapshot(ctx, ConflictStageRequest{
		ConflictID: "cf_bili_vid", ItemKey: v1Vid.ItemKey, Site: site.Bilibili, Kind: "video",
		TargetID: "BV19x411w7ST", RemoteFingerprint: "fp_bili_v2_1", Video: &prefetchedV2,
	})
	if err != nil {
		t.Fatalf("StageConflictSnapshot bilibili video: %v", err)
	}
	if playURLHitsCID1001.Load() != 0 {
		t.Fatalf("unchanged CID 1001 should reuse V1 with 0 PlayURL calls, got %d", playURLHitsCID1001.Load())
	}
	if playURLHitsCID2002.Load() != 1 {
		t.Fatalf("changed CID 2002 should call PlayURL once, got %d", playURLHitsCID2002.Load())
	}

	// Simulate Windows file-lock / swap failure at place_v2: V1 MUST roll back AND persistent stage MUST remain intact!
	testSwapHook = func(step, _, _ string) error {
		if step == "place_v2" {
			return fmt.Errorf("injected windows sharing violation")
		}
		return nil
	}
	_, failErr := mgr.CommitStagedConflictSwap(ctx, v1Vid.ItemKey, resVid.StageDirName, "fp_bili_v2_1", ConflictResolveKeepBoth)
	testSwapHook = nil
	if failErr == nil {
		t.Fatal("expected injected place_v2 swap error")
	}
	// Verify persistent stage dir is STILL 100% intact and verifiable after rollback!
	if _, _, _, vErr := VerifyConflictStage(vidDir, resVid.StageDirName, "fp_bili_v2_1"); vErr != nil {
		t.Fatalf("persistent stage damaged after transient swap rollback: %v", vErr)
	}
	// Retry offline commit after releasing lock: MUST succeed!
	committedVid, err := mgr.CommitStagedConflictSwap(ctx, v1Vid.ItemKey, resVid.StageDirName, "fp_bili_v2_1", ConflictResolveKeepBoth)
	if err != nil {
		t.Fatalf("retry CommitStagedConflictSwap failed: %v", err)
	}
	if committedVid.Title != "Video V2" || len(committedVid.Parts) != 2 || committedVid.Parts[1].CID != 2002 {
		t.Fatalf("unexpected committed bilibili video meta: %+v", committedVid)
	}

	// 2. Bilibili Dynamic with linked video staged under <stageDir>/linked/<bvid>/
	dynDir := filepath.Join(cacheDir, "bilibili", "700", "dynamics", "99001122")
	d1Sz, d1SHA := writeSeedMediaFile(t, dynDir, "images/01.jpg", dynImg1)
	v1Dyn, err := libStore.SaveItem(dynDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:99001122", Site: "bilibili", Kind: "dynamic", Status: "complete",
		Title: "Dyn V1", Text: "Dyn V1", URL: "https://t.bilibili.com/99001122", PubTs: 1700000000,
		Author: library.ItemAuthor{Mid: 700, Name: "BiliAuthor"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: d1Sz, SHA256: d1SHA, Source: srv.URL + "/media/dyn1.jpg", Width: 64, Height: 64},
		},
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
	})
	if err != nil {
		t.Fatal(err)
	}

	prefetchedDyn := site.DynamicItem{
		ID: "99001122", Type: "DYNAMIC_TYPE_DRAW", Title: "Dyn V2", Text: "Dyn V2 with linked video",
		CanonicalURL: "https://t.bilibili.com/99001122", PubTs: 1700000000,
		Author: site.AuthorInfo{Mid: 700, Name: "BiliAuthor"},
		Images: []site.DynamicMedia{
			{URL: srv.URL + "/media/dyn2.jpg", Width: 64, Height: 64},
		},
		Videos: []site.DynamicVideoRef{
			{BVID: "BV19x411w7LV", Title: "Linked Video V2"},
		},
	}
	resDyn, err := mgr.StageConflictSnapshot(ctx, ConflictStageRequest{
		ConflictID: "cf_bili_dyn", ItemKey: v1Dyn.ItemKey, Site: site.Bilibili, Kind: "dynamic",
		TargetID: "99001122", RemoteFingerprint: "fp_dyn_v2_1", Dynamic: &prefetchedDyn,
	})
	if err != nil {
		t.Fatalf("StageConflictSnapshot bilibili dynamic: %v", err)
	}
	if len(resDyn.Manifest.LinkedVideos) != 1 || resDyn.Manifest.LinkedVideos[0].BVID != "BV19x411w7LV" || resDyn.Manifest.LinkedVideos[0].AlreadyIn {
		t.Fatalf("expected 1 staged linked video, got %+v", resDyn.Manifest.LinkedVideos)
	}
	// Linked video MUST NOT be in library.db yet before commit!
	if _, existsYet, _ := libStore.GetItem("BV19x411w7LV"); existsYet {
		t.Fatal("linked video must NOT be saved into library.db during StageConflictSnapshot")
	}
	// ResolveConflictStageMediaPath must allow whitelisted linked video media!
	lvPath, err := ResolveConflictStageMediaPath(dynDir, resDyn.StageDirName, "linked/BV19x411w7LV/P01.mp4")
	if err != nil || !strings.HasSuffix(lvPath, ".part") {
		t.Fatalf("ResolveConflictStageMediaPath linked video failed: path=%q err=%v", lvPath, err)
	}

	// Commit dynamic offline (even after server closed!): both dynamic AND linked video must appear in library!
	srv.Close()
	committedDyn, err := mgr.CommitStagedConflictSwap(ctx, v1Dyn.ItemKey, resDyn.StageDirName, "fp_dyn_v2_1", ConflictResolveUseRemote)
	if err != nil {
		t.Fatalf("CommitStagedConflictSwap bilibili dynamic: %v", err)
	}
	if committedDyn.Text != "Dyn V2 with linked video" {
		t.Fatalf("committed dynamic text = %q", committedDyn.Text)
	}
	if lvItem, ok, err := libStore.GetItem("BV19x411w7LV"); err != nil || !ok || len(lvItem.Parts) != 1 {
		t.Fatalf("expected linked video committed into library, ok=%v err=%v parts=%d", ok, err, len(lvItem.Parts))
	}
}

func TestConflictStageDouyinXAndTamperDetectionAndForceOverwrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mgr, libStore, cacheDir := setupConflictStageTestManager(t, nil)

	imgV1 := makeSyntheticJPEG(t, 64, 64, color.RGBA{R: 50, G: 50, B: 200, A: 255})
	imgV2 := makeSyntheticJPEG(t, 64, 64, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	var xRemoteHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dy_v2.jpg":
			serveRangeBytes(w, r, imgV2, "image/jpeg", 0, nil)
		case "/x_img.jpg":
			xRemoteHits.Add(1)
			serveRangeBytes(w, r, imgV2, "image/jpeg", 0, nil)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Douyin note conflict stage + tamper detection + offline commit
	dyDir := filepath.Join(cacheDir, "douyin", site.DouyinAuthorDir("MS4wLjABAAAA_stage_dy_001"), "works", "7390000000000000001")
	sz1, sha1 := writeSeedMediaFile(t, dyDir, "images/01.jpg", imgV1)
	dyV1, err := libStore.SaveItem(dyDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:7390000000000000001", Site: "douyin", Kind: "dynamic", Status: "complete",
		Title: "DY V1", Desc: "DY V1", Text: "DY V1", URL: "https://www.douyin.com/note/7390000000000000001", PubTs: 1700000000,
		Author: library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_stage_dy_001", Name: "DYAuthor"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: sz1, SHA256: sha1, Width: 64, Height: 64}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "dy_uri_v1", Image: "images/01.jpg", Width: 64, Height: 64},
		},
		AssetIDs: []string{"dy_uri_v1"}, CacheStandardVersion: library.DouyinCacheStandardVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	dyPlanV2 := WorkDownloadPlan{
		Site: site.Douyin, Kind: "dynamic", TargetID: "7390000000000000001",
		AuthorUID: "MS4wLjABAAAA_stage_dy_001", AuthorName: "DYAuthor", Title: "DY V2", Desc: "DY V2",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "dy_uri_v2", Width: 64, Height: 64, ImageURLs: []string{srv.URL + "/dy_v2.jpg"}},
		},
		Transport: localhostTransport(site.Douyin),
	}
	dyRes, err := mgr.StageConflictSnapshot(ctx, ConflictStageRequest{
		ConflictID: "cf_dy_1", ItemKey: dyV1.ItemKey, Site: site.Douyin, Kind: "dynamic",
		TargetID: "7390000000000000001", RemoteFingerprint: "fp_dy_v2", WorkPlan: &dyPlanV2,
	})
	if err != nil {
		t.Fatalf("StageConflictSnapshot douyin: %v", err)
	}
	// Verify SHA-256 tamper detection!
	stagedImg, err := ResolveConflictStageMediaPath(dyDir, dyRes.StageDirName, "images/01.jpg")
	if err != nil {
		t.Fatal(err)
	}
	origBytes, err := os.ReadFile(stagedImg)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Clone(origBytes)
	tampered[len(tampered)/2] ^= 0xFF
	if err := os.WriteFile(stagedImg, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := VerifyConflictStage(dyDir, dyRes.StageDirName, "fp_dy_v2"); err == nil {
		t.Fatal("VerifyConflictStage must detect tampered byte in staged file")
	}
	// Restore and commit offline.
	if err := os.WriteFile(stagedImg, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	dyCommitted, err := mgr.CommitStagedConflictSwap(ctx, dyV1.ItemKey, dyRes.StageDirName, "fp_dy_v2", ConflictResolveUseRemote)
	if err != nil {
		t.Fatalf("CommitStagedConflictSwap douyin: %v", err)
	}
	if dyCommitted.Title != "DY V2" {
		t.Fatalf("douyin committed title = %q, want DY V2", dyCommitted.Title)
	}

	// 2. X post: unchanged MediaID reused during StageConflictSnapshot (0 HTTP),
	//    while manual ForceOverwrite (DEC-079) still fetches fresh bytes from remote!
	xDir, err := library.XPostDir(cacheDir, "9000001", "1800000000000000001", false)
	if err != nil {
		t.Fatal(err)
	}
	xSz, xSHA := writeSeedMediaFile(t, xDir, "images/01.jpg", imgV1)
	xV1, err := libStore.SaveItem(xDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:1800000000000000001", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "X V1", Text: "X V1", URL: "https://x.com/i/status/1800000000000000001", PubTs: 1700000000,
		Author: library.ItemAuthor{Site: "x", UID: "9000001", Name: "XAuthor"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: xSz, SHA256: xSHA, Width: 64, Height: 64}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "x_media_same", Image: "images/01.jpg", Width: 64, Height: 64},
		},
		AssetIDs: []string{"x_media_same"}, CacheStandardVersion: library.XCacheStandardVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	xPlanV2 := WorkDownloadPlan{
		Site: site.X, ItemKey: xV1.ItemKey, Kind: "dynamic", TargetID: "1800000000000000001",
		AuthorUID: "9000001", AuthorName: "XAuthor", Title: "X V2 Edited", Desc: "X V2 Edited",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "x_media_same", Width: 64, Height: 64, ImageURLs: []string{srv.URL + "/x_img.jpg"}},
		},
		Transport: localhostTransport(site.X),
	}
	xRes, err := mgr.StageConflictSnapshot(ctx, ConflictStageRequest{
		ConflictID: "cf_x_1", ItemKey: xV1.ItemKey, Site: site.X, Kind: "dynamic",
		TargetID: "1800000000000000001", RemoteFingerprint: "fp_x_v2", WorkPlan: &xPlanV2,
	})
	if err != nil {
		t.Fatalf("StageConflictSnapshot X: %v", err)
	}
	if xRemoteHits.Load() != 0 {
		t.Fatalf("expected 0 remote HTTP fetches for unchanged X MediaID during staging, got %d", xRemoteHits.Load())
	}
	if _, err := mgr.CommitStagedConflictSwap(ctx, xV1.ItemKey, xRes.StageDirName, "fp_x_v2", ConflictResolveUseRemote); err != nil {
		t.Fatalf("CommitStagedConflictSwap X: %v", err)
	}

	// Now verify DEC-079 manual ForceOverwrite still bypasses local reuse and hits remote!
	xPlanner := newFakeGenericWorkPlanner(site.X)
	xPlanner.setPlan("1800000000000000001", func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return xPlanV2, nil
	})
	mgr.RegisterWorkPlanner(xPlanner)
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Stop() })

	ft, err := mgr.EnqueueXWork(WithForceOverwrite(ctx), XWorkEnqueueRequest{
		TargetID: "1800000000000000001", Source: "manual",
	})
	if err != nil {
		t.Fatalf("EnqueueXWork ForceOverwrite: %v", err)
	}
	if err := mgr.WaitTasks(ctx, ft.TaskID); err != nil {
		t.Fatalf("WaitTasks ForceOverwrite: %v", err)
	}
	if xRemoteHits.Load() == 0 {
		t.Fatal("DEC-079 manual ForceOverwrite MUST skip local reuse and fetch remote bytes")
	}
}
