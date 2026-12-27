package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
)

func TestConflictStageAutoPreCacheOfflineDiffAndCommitAfterSourceDeletedAndLogout(t *testing.T) {
	t.Parallel()

	v2VideoBytes, err := download.BuildSyntheticVideoM4S(60, 30)
	testutil.NoError(t, err)
	v2AudioBytes, err := download.BuildSyntheticAudioM4S(94)
	testutil.NoError(t, err)

	var remoteDeleted atomic.Bool
	var viewCalls atomic.Int32
	var biliSrv *httptest.Server
	biliSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"StageTestUser","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view":
			viewCalls.Add(1)
			if remoteDeleted.Load() {
				_, _ = fmt.Fprint(w, `{"code":-404,"message":"稿件不可见"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV17x411w7PC", "aid": 77001, "title": "V2 预缓存新标题", "desc": "V2 新简介",
					"pubdate": 1700000000, "duration": 2,
					"owner": map[string]any{"mid": 1001, "name": "UPStage"},
					"pages": []map[string]any{{"cid": 2002, "page": 1, "part": "P1-V2", "duration": 2}},
				},
			})
		case "/x/player/wbi/playurl":
			if remoteDeleted.Load() {
				_, _ = fmt.Fprint(w, `{"code":-404,"message":"稿件不可见"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 80, "accept_format": "hdflv2,flv,mp4", "accept_quality": []int{80},
					"dash": map[string]any{
						"duration": 2,
						"video": []map[string]any{
							{"id": 80, "baseUrl": biliSrv.URL + "/m4s/v2_video.m4s", "bandwidth": 1000000, "mimeType": "video/mp4", "codecs": "avc1.64001F", "width": 16, "height": 16, "frameRate": "30", "codecid": 7},
						},
						"audio": []map[string]any{
							{"id": 30280, "baseUrl": biliSrv.URL + "/m4s/v2_audio.m4s", "bandwidth": 192000, "mimeType": "audio/mp4", "codecs": "mp4a.40.2"},
						},
					},
				},
			})
		case "/m4s/v2_video.m4s":
			if remoteDeleted.Load() {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "v2_video.m4s", time.Time{}, bytes.NewReader(v2VideoBytes))
		case "/m4s/v2_audio.m4s":
			if remoteDeleted.Load() {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "audio/mp4")
			http.ServeContent(w, r, "v2_audio.m4s", time.Time{}, bytes.NewReader(v2AudioBytes))
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	clock := newFakeQueueClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: false,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1, AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_stage; bili_jct=csrf_stage; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.SaveCover = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Seed local V1 Bilibili video.
	v1Dir := filepath.Join(b.lib.CacheDir(), "bilibili", "1001", "videos", "BV17x411w7PC")
	v1MF := writeVerifiedLocalFile(t, v1Dir, "P01.mp4", []byte("BILI_V1_MEDIA_BYTES"), "video", 16, 16, 2)
	v1Meta, err := b.lib.SaveItem(v1Dir, library.ItemMetadata{
		Version: 1, ID: "video:BV17x411w7PC", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "V1 旧标题", Desc: "V1 旧简介", PubTs: 1700000000, Duration: 2,
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "UPStage"},
		Media:                []library.MediaFile{v1MF},
		Parts: []library.VideoPartRecord{{
			CID: 1001, Page: 1, Title: "P1-V1", Duration: 2, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "none",
			Video:     library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
			Audio:     library.PartAudioInfo{Quality: 30280, Name: "192K", SavedAs: "P01.mp4"},
			Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280},
		}},
		ExpectedPages: []int{1}, RemotePartCount: 1, DirectCached: true,
	})
	testutil.NoError(t, err)

	// Emit conflict notice carrying prefetched VideoDetail -> background conflictStageScheduler must auto pre-cache!
	readyCh := make(chan struct{}, 1)
	unsub := b.SubscribeEvents(func(ev Event) {
		if ev.Type == EventCacheConflictsChanged {
			list, _ := b.ListCacheConflicts()
			if len(list) == 1 && list[0].StageState == ConflictStageStateReady {
				select {
				case readyCh <- struct{}{}:
				default:
				}
			}
		}
	})
	defer unsub()

	prefetchedV2 := site.VideoDetail{
		BVID: "BV17x411w7PC", AID: 77001, Title: "V2 预缓存新标题", Desc: "V2 新简介",
		CanonicalURL: "https://www.bilibili.com/video/BV17x411w7PC", PubTs: 1700000000, Duration: 2,
		Author: site.AuthorInfo{Mid: 1001, Name: "UPStage"},
		Pages:  []site.VideoPage{{Page: 1, CID: 2002, Title: "P1-V2", Duration: 2, Width: 16, Height: 16}},
	}
	b.recordDownloadConflictNotice(download.ConflictNotice{
		ItemKey:           v1Meta.ItemKey,
		Site:              "bilibili",
		Kind:              "video",
		TargetID:          "BV17x411w7PC",
		AuthorUID:         "1001",
		AuthorName:        "UPStage",
		Title:             "V2 预缓存新标题",
		Origin:            "download",
		ReasonKind:        ConflictReasonParts,
		LocalSummary:      "共 1 P",
		RemoteSummary:     "共 1 P（分 P 变更）",
		RemoteFingerprint: "fp_auto_stage_v2",
		PrefetchedVideo:   &prefetchedV2,
	})

	select {
	case <-readyCh:
	case <-time.After(10 * time.Second):
		list, _ := b.ListCacheConflicts()
		t.Fatalf("timed out waiting for auto conflict pre-cache; conflicts=%+v", list)
	}

	if viewCalls.Load() != 0 {
		t.Fatalf("expected 0 extra /view calls when PrefetchedVideo was supplied, got %d", viewCalls.Load())
	}

	conflicts, err := b.ListCacheConflicts()
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("ListCacheConflicts = %+v, err=%v", conflicts, err)
	}
	cf := conflicts[0]
	if cf.StageState != ConflictStageStateReady || cf.StageDirName == "" || cf.StageFileCount == 0 {
		t.Fatalf("unexpected staged conflict DTO: %+v", cf)
	}

	// Verify cache-conflicts.json stays schema version 1 and contains zero URLs/queries/cookies.
	rawConflicts, err := os.ReadFile(filepath.Join(loc.DataDir, cacheConflictsFileName))
	testutil.NoError(t, err)
	rawStr := string(rawConflicts)
	if !strings.Contains(rawStr, `"version": 1`) {
		t.Fatalf("expected schema version 1 in cache-conflicts.json: %s", rawStr)
	}
	for _, forbidden := range []string{"http://", "https://", "SESSDATA", "127.0.0.1"} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("privacy leak %q found in cache-conflicts.json", forbidden)
		}
	}

	// Simulate remote source deleted (404) AND user logged out!
	remoteDeleted.Store(true)
	expired, err := b.RefreshCacheConflictDiff(ctx, cf.ID)
	if err != nil || !expired.UsingStagedSnapshot || !expired.LiveExpiredFallback {
		t.Fatalf("missing expired fallback: %+v %v", expired, err)
	}
	for b.subs.ConsumeSiteQuotaTokens("bilibili", 1) {
	}
	limited, err := b.RefreshCacheConflictDiff(ctx, cf.ID)
	if err != nil || !limited.UsingStagedSnapshot || limited.LiveExpiredFallback || !strings.Contains(limited.RemoteError, "额度") {
		t.Fatalf("missing quota fallback: %+v %v", limited, err)
	}
	if _, err := b.Logout(); err != nil {
		t.Fatal(err)
	}

	// 1. InspectCacheConflictDiff MUST succeed 100% offline from staged V2!
	diff, err := b.InspectCacheConflictDiff(ctx, cf.ID)
	if err != nil {
		t.Fatalf("offline InspectCacheConflictDiff failed: %v", err)
	}
	if !diff.UsingStagedSnapshot || diff.LiveExpiredFallback {
		t.Fatalf("expected UsingStagedSnapshot=true LiveExpiredFallback=false, got %+v", diff)
	}
	if diff.Remote.Title != "V2 预缓存新标题" {
		t.Fatalf("staged diff Remote.Title = %q, want V2 预缓存新标题", diff.Remote.Title)
	}
	if len(diff.MediaPairs) != 1 || diff.MediaPairs[0].Remote == nil || diff.MediaPairs[0].Remote.StageConflictID != cf.ID || diff.MediaPairs[0].Remote.StagePlayRelPath != "P01.mp4" {
		t.Fatalf("unexpected staged diff MediaPairs: %+v", diff.MediaPairs)
	}

	// ConflictStageMediaPath must resolve whitelisted staged video file offline!
	stagedMP4, err := b.ConflictStageMediaPath(cf.ID, "P01.mp4")
	if err != nil || !strings.HasSuffix(stagedMP4, ".part") {
		t.Fatalf("ConflictStageMediaPath failed: path=%q err=%v", stagedMP4, err)
	}

	// 2. RefreshCacheConflictDiff while logged out / expired MUST fall back cleanly to staged V2!
	refreshed, err := b.RefreshCacheConflictDiff(ctx, cf.ID)
	if err != nil {
		t.Fatalf("RefreshCacheConflictDiff failed: %v", err)
	}
	if !refreshed.UsingStagedSnapshot || refreshed.LiveExpiredFallback || !strings.Contains(refreshed.Remote.Note, "未登录") {
		t.Fatalf("expected logged-out fallback on RefreshCacheConflictDiff, got using=%v fallback=%v", refreshed.UsingStagedSnapshot, refreshed.LiveExpiredFallback)
	}

	// 3. ResolveCacheConflict(keep_both) while STILL logged out and remote deleted MUST succeed 100% offline!
	if err := b.ResolveCacheConflict(ctx, cf.ID, ConflictKeepBoth); err != nil {
		t.Fatalf("offline ResolveCacheConflict(keep_both) failed: %v", err)
	}
	afterMeta, ok, err := b.lib.GetItem(v1Meta.ItemKey)
	if err != nil || !ok || afterMeta.Title != "V2 预缓存新标题" || len(afterMeta.Parts) != 1 || afterMeta.Parts[0].CID != 2002 {
		t.Fatalf("unexpected committed item after offline keep_both: ok=%v err=%v meta=%+v", ok, err, afterMeta)
	}
	// Verify V1 was archived and ".trace-conflict-stage-*" was cleaned up!
	allItems, _ := b.lib.ListItems(library.FeedFilter{Site: "bilibili"})
	foundArch := false
	for _, it := range allItems {
		if it.ArchivedOf == v1Meta.ItemKey {
			foundArch = true
			break
		}
	}
	if !foundArch {
		t.Fatal("expected archived V1 snapshot after offline keep_both")
	}
	entries, _ := os.ReadDir(v1Dir)
	for _, e := range entries {
		if library.IsConflictStageDirName(e.Name()) {
			t.Fatalf("stage dir %q was not cleaned up after successful commit", e.Name())
		}
	}
}

func TestConflictStageChoiceCopyStartupRecoveryDeleteAndCacheMigration(t *testing.T) {
	t.Parallel()

	var srvMu sync.Mutex
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvMu.Lock()
		defer srvMu.Unlock()
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":556677,"uname":"StageLifecycleUser","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view":
			_, _ = fmt.Fprint(w, `{"code":-404,"message":"稿件已删除"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	loc := testLocations(t)
	newOpts := func() Options {
		return Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			BilibiliOpts: bilibili.ClientOptions{
				Endpoints: bilibili.Endpoints{
					APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
					SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
				},
				PacingInterval: -1, AllowLocalhost: true,
			},
		}
	}

	b, err := NewBackend(newOpts())
	testutil.NoError(t, err)
	bClosed := false
	t.Cleanup(func() {
		if !bClosed {
			_ = b.Close()
		}
	})
	ctx := context.Background()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_lc; bili_jct=csrf_lc; DedeUserID=556677", ""); err != nil {
		t.Fatal(err)
	}

	// Seed 3 Bilibili videos:
	//   1) BV17x411w7D1 -> degraded remote for choice-specific keep_both error copy check
	//   2) BV17x411w7D2 -> has verified stage dir, then DeleteLibraryItem cleans record + stage dir
	//   3) BV17x411w7D3 -> has verified stage dir + orphan dir, survives cache root migration!
	seedVid := func(bvid string) library.ItemMetadata {
		dir := filepath.Join(b.lib.CacheDir(), "bilibili", "2001", "videos", bvid)
		mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("V1_DATA_"+bvid), "video", 16, 16, 2)
		m, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "V1 " + bvid, Desc: "V1", PubTs: 1700000000, Duration: 2,
			Author: library.ItemAuthor{Site: "bilibili", Mid: 2001, UID: "2001", Name: "UP2"},
			Media:  []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID: 1001, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
				Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return m
	}

	m1 := seedVid("BV17x411w7D1")
	m2 := seedVid("BV17x411w7D2")
	m3 := seedVid("BV17x411w7D3")

	// 1. Choice-specific failure copy on keep_both: must NOT say "已拒绝覆盖本地缓存"!
	rec1, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: m1.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7D1",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 2 P", RemoteFingerprint: "fp_d1",
	})
	testutil.NoError(t, err)
	kbErr := b.ResolveCacheConflict(ctx, rec1.ID, ConflictKeepBoth)
	if !errors.Is(kbErr, ErrRemoteDegradedRefused) {
		t.Fatalf("keep_both on deleted remote err = %v, want ErrRemoteDegradedRefused", kbErr)
	}
	if strings.Contains(kbErr.Error(), "已拒绝覆盖本地缓存") || !strings.Contains(kbErr.Error(), "无法保存新版") {
		t.Fatalf("keep_both error copy must say 无法保存新版 (not 已拒绝覆盖本地缓存), got %q", kbErr.Error())
	}
	if gotRec, ok := b.conflicts.recordByID(rec1.ID); !ok || strings.Contains(gotRec.LastError, "已拒绝覆盖本地缓存") || !strings.Contains(gotRec.LastError, "无法保存新版") {
		t.Fatalf("persisted LastError mismatch: %+v", gotRec)
	}

	// Helper to write a valid verified stage dir on disk for an item.
	writeStage := func(meta library.ItemMetadata, conflictID, fp, newTitle string) string {
		dirName, dErr := download.ConflictStageDirName(conflictID, fp)
		if dErr != nil {
			t.Fatal(dErr)
		}
		stageDir := filepath.Join(meta.ItemDir, dirName)
		testutil.NoError(t, os.MkdirAll(stageDir, 0o700))
		v2Data := []byte("V2_STAGED_" + newTitle)
		partPath := filepath.Join(stageDir, "P01.mp4.part")
		testutil.NoError(t, os.WriteFile(partPath, v2Data, 0o600))
		v2MF := writeVerifiedLocalFile(t, t.TempDir(), "P01.mp4", v2Data, "video", 16, 16, 2)
		manifest := download.ConflictStageManifest{
			Version:           download.ConflictStageManifestVer,
			ConflictID:        conflictID,
			ItemKey:           meta.ItemKey,
			RemoteFingerprint: fp,
			StagedAt:          time.Now().UTC().Format(time.RFC3339),
			Status:            download.ConflictStageStatusReady,
			Meta: library.ItemMetadata{
				Version: 1, ID: meta.ID, Site: "bilibili", Kind: "video", Status: "complete",
				Title: newTitle, Desc: newTitle, PubTs: 1700000000, Duration: 2,
				Author: meta.Author,
				Media:  []library.MediaFile{v2MF},
				Parts: []library.VideoPartRecord{{
					CID: 2002, Page: 1, Title: "P1-V2", Duration: 2, File: "P01.mp4",
					Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
					Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
				}},
			},
		}
		raw, err := json.MarshalIndent(manifest, "", "  ")
		testutil.NoError(t, err)
		testutil.NoError(t, os.WriteFile(filepath.Join(stageDir, download.ConflictStageManifestFile), raw, 0o600))
		return dirName
	}

	// 2. DeleteLibraryItem removes conflict record + ".trace-conflict-stage-*" cleanly.
	rec2, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: m2.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7D2",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 1 P", RemoteFingerprint: "fp_d2",
	})
	testutil.NoError(t, err)
	stage2 := writeStage(m2, rec2.ID, "fp_d2", "V2 Delete Test")
	b.conflicts.mu.Lock()
	for i := range b.conflicts.records {
		if b.conflicts.records[i].ID == rec2.ID {
			b.conflicts.records[i].StageState = ConflictStageStateReady
			b.conflicts.records[i].StageDirName = stage2
			b.conflicts.records[i].StagedFingerprint = "fp_d2"
		}
	}
	_ = b.conflicts.saveLocked()
	b.conflicts.mu.Unlock()

	if err := b.DeleteLibraryItem(m2.ItemKey, true); err != nil {
		t.Fatalf("DeleteLibraryItem with active staged conflict failed: %v", err)
	}
	if _, stillExists := b.conflicts.recordByID(rec2.ID); stillExists {
		t.Fatal("conflict record should be removed by DeleteLibraryItem")
	}
	if _, err := os.Stat(filepath.Join(m2.ItemDir, stage2)); !os.IsNotExist(err) {
		t.Fatalf("stage dir %q should be deleted by DeleteLibraryItem, stat err=%v", stage2, err)
	}

	// 3. Seed active verified stage + orphan stage dir on m3, plus "downloading" state on rec1 ->
	//    close & reopen Backend to verify startup recovery ("downloading"->"pending" & orphan GC).
	rec3, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: m3.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7D3",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 1 P", RemoteFingerprint: "fp_d3",
	})
	testutil.NoError(t, err)
	stage3 := writeStage(m3, rec3.ID, "fp_d3", "V2 Migrated Title")
	orphanStage := filepath.Join(m3.ItemDir, library.ConflictStageDirPrefix+"orphan-12345678")
	testutil.NoError(t, os.MkdirAll(orphanStage, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(orphanStage, "stale.part"), []byte("x"), 0o600))
	b.conflicts.mu.Lock()
	for i := range b.conflicts.records {
		switch b.conflicts.records[i].ID {
		case rec1.ID:
			b.conflicts.records[i].StageState = ConflictStageStateDownloading
		case rec3.ID:
			b.conflicts.records[i].StageState = ConflictStageStateReady
			b.conflicts.records[i].StageDirName = stage3
			b.conflicts.records[i].StagedFingerprint = "fp_d3"
		}
	}
	_ = b.conflicts.saveLocked()
	b.conflicts.mu.Unlock()

	bClosed = true
	testutil.NoError(t, b.Close())

	// Reopen Backend -> startup load resets rec1 "downloading" -> "pending", and Phase 2 sweeps orphanStage!
	b2, err := NewBackend(newOpts())
	testutil.NoError(t, err)
	defer func() { _ = b2.Close() }()

	if r1After, ok := b2.conflicts.recordByID(rec1.ID); !ok || r1After.StageState != ConflictStageStatePending {
		t.Fatalf("expected startup recovery downloading->pending for rec1, got %+v", r1After)
	}
	// Wait for Phase 2 background self-heal to finish sweeping orphanStage.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(orphanStage); os.IsNotExist(statErr) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, statErr := os.Stat(orphanStage); !os.IsNotExist(statErr) {
		t.Fatalf("orphan conflict stage dir was not swept at startup: stat err=%v", statErr)
	}
	// Active verified stage3 MUST survive startup GC!
	if _, statErr := os.Stat(filepath.Join(m3.ItemDir, stage3)); statErr != nil {
		t.Fatalf("active verified stage3 was wrongly deleted at startup: %v", statErr)
	}

	// 4. Cache root migration moves stage3 cleanly into newDir and offline diff/commit still work!
	newCacheDir := filepath.Join(t.TempDir(), "migrated-cache")
	if _, err := b2.StartCacheRootMigration(newCacheDir, true); err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := b2.CacheRootMigrationStatus()
		if !st.Running {
			if st.Status != CacheMigrationCompleted {
				t.Fatalf("migration ended with status=%q err=%q", st.Status, st.LastError)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Offline diff + commit on m3 after migration!
	diff3, err := b2.InspectCacheConflictDiff(ctx, rec3.ID)
	if err != nil || !diff3.UsingStagedSnapshot || diff3.Remote.Title != "V2 Migrated Title" {
		t.Fatalf("post-migration offline diff failed: err=%v diff=%+v", err, diff3)
	}
	if err := b2.ResolveCacheConflict(ctx, rec3.ID, ConflictUseRemote); err != nil {
		t.Fatalf("post-migration offline commit failed: %v", err)
	}
	migratedMeta, ok, err := b2.GetLibraryItem(m3.ItemKey)
	if err != nil || !ok || migratedMeta.Title != "V2 Migrated Title" {
		t.Fatalf("post-migration committed item mismatch: ok=%v err=%v meta=%+v", ok, err, migratedMeta)
	}
}

func TestConflictStageStartupReconcileProtectsInFlightAndFreshStageWhileSweepingOrphan(t *testing.T) {
	t.Parallel()

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	seedItem := func(bvid string) library.ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "70001", "videos", bvid)
		mf := writeVerifiedLocalFile(t, itemDir, "P01.mp4", []byte("V1_LOCK_"+bvid), "video", 16, 16, 2)
		m, sErr := b.lib.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "V1 " + bvid, PubTs: 1700000000, Duration: 2,
			Author: library.ItemAuthor{Mid: 70001, Name: "Synth Author"},
			Media:  []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID: 1001, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
				Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return m
	}

	writeVerifiedStageDir := func(meta library.ItemMetadata, conflictID, fp string) string {
		t.Helper()
		dirName, dErr := download.ConflictStageDirName(conflictID, fp)
		if dErr != nil {
			t.Fatal(dErr)
		}
		stageDir := filepath.Join(meta.ItemDir, dirName)
		testutil.NoError(t, os.MkdirAll(stageDir, 0o700))
		v2Data := []byte("V2_FRESH_" + conflictID)
		testutil.NoError(t, os.WriteFile(filepath.Join(stageDir, "P01.mp4.part"), v2Data, 0o600))
		v2MF := writeVerifiedLocalFile(t, t.TempDir(), "P01.mp4", v2Data, "video", 16, 16, 2)
		manifest := download.ConflictStageManifest{
			Version:           download.ConflictStageManifestVer,
			ConflictID:        conflictID,
			ItemKey:           meta.ItemKey,
			RemoteFingerprint: fp,
			StagedAt:          time.Now().UTC().Format(time.RFC3339),
			Status:            download.ConflictStageStatusReady,
			Meta: library.ItemMetadata{
				Version: 1, ID: meta.ID, Site: "bilibili", Kind: "video", Status: "complete",
				Title: "V2 Fresh", PubTs: 1700000000, Duration: 2,
				Author: meta.Author,
				Media:  []library.MediaFile{v2MF},
				Parts: []library.VideoPartRecord{{
					CID: 2002, Page: 1, Title: "P1-V2", Duration: 2, File: "P01.mp4",
					Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
					Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
				}},
			},
		}
		raw, err := json.MarshalIndent(manifest, "", "  ")
		testutil.NoError(t, err)
		testutil.NoError(t, os.WriteFile(filepath.Join(stageDir, download.ConflictStageManifestFile), raw, 0o600))
		return dirName
	}

	ctx := context.Background()
	mFresh := seedItem("BV17x411w7R1")
	mActive := seedItem("BV17x411w7R2")

	// 1. Seed a genuine orphan stage dir on mFresh, then hold dl.LockItem to simulate
	//    an active stage writing a brand-new stage dir while reconcileConflictStagesStartup runs.
	orphanDir := filepath.Join(mFresh.ItemDir, library.ConflictStageDirPrefix+"orphan-deadbeef")
	testutil.NoError(t, os.MkdirAll(orphanDir, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(orphanDir, "stale.part"), []byte("x"), 0o600))

	// 2. Seed mActive with StageState="downloading" and an uncommitted in-progress stage dir.
	recActive, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: mActive.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7R2",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 2 P", RemoteFingerprint: "fp_active_r2",
	})
	testutil.NoError(t, err)
	if _, marked, mErr := b.conflicts.markStageDownloading(recActive.ID); mErr != nil || !marked {
		t.Fatalf("markStageDownloading: marked=%v err=%v", marked, mErr)
	}
	inProgressStage := filepath.Join(mActive.ItemDir, library.ConflictStageDirPrefix+"active-11223344")
	testutil.NoError(t, os.MkdirAll(inProgressStage, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(inProgressStage, "P01.mp4.part"), []byte("partial"), 0o600))

	unlockFresh, err := b.dl.LockItem(ctx, mFresh.ItemKey)
	if err != nil {
		t.Fatalf("LockItem: %v", err)
	}
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		b.reconcileConflictStagesStartup(ctx, []library.ItemMetadata{mFresh, mActive})
	}()

	// Let reconcileConflictStagesStartup reach LockItem(mFresh.ItemKey), then create
	// a brand-new conflict record + verified stage dir while holding the item lock!
	time.Sleep(40 * time.Millisecond)
	recFresh, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: mFresh.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7R1",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 2 P", RemoteFingerprint: "fp_fresh_r1",
	})
	if err != nil {
		unlockFresh()
		t.Fatal(err)
	}
	freshDirName := writeVerifiedStageDir(mFresh, recFresh.ID, "fp_fresh_r1")
	_, _, _, err = b.conflicts.applyStageSuccess(recFresh.ID, "fp_fresh_r1", download.ConflictStageResult{
		StageDirName: freshDirName,
		Status:       download.ConflictStageStatusReady,
		FileCount:    1,
		TotalBytes:   16,
	})
	if err != nil {
		unlockFresh()
		t.Fatal(err)
	}
	unlockFresh()

	select {
	case <-reconcileDone:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcileConflictStagesStartup did not finish in time")
	}

	// Genuine orphan dir on mFresh MUST be swept.
	if _, statErr := os.Stat(orphanDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected orphan dir to be deleted, stat err=%v", statErr)
	}
	// Freshly staged dir created concurrently under LockItem MUST survive!
	if _, statErr := os.Stat(filepath.Join(mFresh.ItemDir, freshDirName, download.ConflictStageManifestFile)); statErr != nil {
		t.Fatalf("freshly created stage dir was wrongly deleted by startup reconcile: %v", statErr)
	}
	// Uncommitted in-progress stage dir for downloading conflict MUST survive!
	if _, statErr := os.Stat(filepath.Join(inProgressStage, "P01.mp4.part")); statErr != nil {
		t.Fatalf("in-progress downloading stage dir was wrongly deleted by startup reconcile: %v", statErr)
	}
}

func TestConflictStageDeferErrorsKeepPendingZeroAutoRetryAndResume(t *testing.T) {
	t.Parallel()

	// 1. Verify error classification covers all 5 defer kinds for both site and bilibili packages.
	deferErrs := []error{
		&site.Error{Site: site.Bilibili, Kind: site.ErrKindQuota, Message: "quota"},
		&site.Error{Site: site.Douyin, Kind: site.ErrKindBackoff, Message: "backoff"},
		&site.Error{Site: site.Weibo, Kind: site.ErrKindRiskControl, Message: "risk"},
		&site.Error{Site: site.X, Kind: site.ErrKindRateLimited, Message: "rate"},
		&site.Error{Site: site.Bilibili, Kind: site.ErrKindAuthRequired, Message: "auth"},
		&bilibili.SiteError{Kind: bilibili.ErrKindQuota, Message: "bili quota"},
		&bilibili.SiteError{Kind: bilibili.ErrKindBackoff, Message: "bili backoff"},
		&bilibili.SiteError{Kind: bilibili.ErrKindRiskControl, Message: "bili risk"},
		&bilibili.SiteError{Kind: bilibili.ErrKindRateLimited, Message: "bili rate"},
		&bilibili.SiteError{Kind: bilibili.ErrKindAuthRequired, Message: "bili auth"},
	}
	for _, err := range deferErrs {
		if !isConflictStageDeferError(err) {
			t.Fatalf("isConflictStageDeferError(%v) = false, want true", err)
		}
	}
	nonDeferErrs := []error{
		&site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "deleted"},
		&site.Error{Site: site.Douyin, Kind: site.ErrKindNetwork, Message: "reset"},
		fmt.Errorf("%w: deleted", ErrRemoteDegradedRefused),
	}
	for _, err := range nonDeferErrs {
		if isConflictStageDeferError(err) {
			t.Fatalf("isConflictStageDeferError(%v) = true, want false", err)
		}
	}

	// 2. End-to-end scheduler test: two pending Bilibili conflicts under exhausted hourly quota ->
	//    conflict #1 hits ErrKindQuota, stays StageState="pending" (NOT "failed"),
	//    site worker pauses immediately with 0 calls on conflict #2,
	//    and raising hourly quota via UpdateSettings wakes scheduler to stage BOTH to "ready".
	v2VideoBytes, err := download.BuildSyntheticVideoM4S(60, 30)
	testutil.NoError(t, err)
	v2AudioBytes, err := download.BuildSyntheticAudioM4S(94)
	testutil.NoError(t, err)

	var viewCalls atomic.Int32
	var biliSrv *httptest.Server
	biliSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"SynthUser","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case strings.Contains(r.URL.Path, "/x/web-interface/wbi/view"):
			viewCalls.Add(1)
			bvid := r.URL.Query().Get("bvid")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"bvid":%q,"aid":99001,"title":"V2 %s","desc":"V2 Desc","pubdate":1700000000,"duration":2,"owner":{"mid":778899,"name":"SynthUser"},"pages":[{"cid":8001,"page":1,"part":"P1 V2","duration":2}]}}`,
				bvid, bvid)
		case strings.Contains(r.URL.Path, "/x/player/wbi/playurl"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":0,"data":{"quality":80,"accept_format":"hdflv2,flv,mp4","accept_quality":[80],"dash":{"duration":2,"video":[{"id":80,"codecid":7,"baseUrl":%q,"bandwidth":1000000,"mimeType":"video/mp4","codecs":"avc1.64001F","width":16,"height":16,"frameRate":"30"}],"audio":[{"id":30280,"baseUrl":%q,"bandwidth":192000,"mimeType":"audio/mp4","codecs":"mp4a.40.2"}]}}}`,
				biliSrv.URL+"/m4s/v2_v.m4s", biliSrv.URL+"/m4s/v2_a.m4s")
		case strings.Contains(r.URL.Path, "/x/player/wbi/v2"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[]},"view_points":[]}}`))
		case strings.Contains(r.URL.Path, "/x/v1/dm/list.so"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<i></i>`))
		case r.URL.Path == "/m4s/v2_v.m4s":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "v2_v.m4s", time.Unix(1700000000, 0), bytes.NewReader(v2VideoBytes))
		case r.URL.Path == "/m4s/v2_a.m4s":
			w.Header().Set("Content-Type", "audio/mp4")
			http.ServeContent(w, r, "v2_a.m4s", time.Unix(1700000000, 0), bytes.NewReader(v2AudioBytes))
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	clk := newFakeQueueClock(time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: false,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1, AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	ctx := context.Background()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_quota; bili_jct=csrf_quota; DedeUserID=778899", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	// Exhaust Bilibili hourly automatic quota BEFORE recording two pending conflicts.
	biliLimit := subscription.SiteHourlyQuotaLimit("bilibili")
	if !b.subs.ConsumeSiteQuotaTokens("bilibili", biliLimit) {
		t.Fatalf("failed to exhaust bilibili quota (%d)", biliLimit)
	}

	seedVid := func(bvid string) library.ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "778899", "videos", bvid)
		mf := writeVerifiedLocalFile(t, itemDir, "P01.mp4", []byte("V1_QUOTA_"+bvid), "video", 16, 16, 2)
		m, sErr := b.lib.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "V1 " + bvid, PubTs: 1700000000, Duration: 2,
			Author: library.ItemAuthor{Mid: 778899, Name: "SynthUser"},
			Media:  []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID: 1001, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
				Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return m
	}

	m1 := seedVid("BV17x411w7Q1")
	m2 := seedVid("BV17x411w7Q2")

	c1, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: m1.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7Q1",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 1 P", RemoteFingerprint: "fp_q1",
	})
	testutil.NoError(t, err)
	c2, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: m2.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7Q2",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 1 P", RemoteFingerprint: "fp_q2",
	})
	testutil.NoError(t, err)
	b.notifyConflictPreCache("bilibili")

	// Wait until site worker hits ErrKindQuota and sets sitePause[bilibili] = true.
	deadline := time.Now().Add(5 * time.Second)
	paused := false
	for time.Now().Before(deadline) {
		b.conflictStager.mu.Lock()
		paused = b.conflictStager.sitePause[site.Bilibili]
		b.conflictStager.mu.Unlock()
		if paused {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !paused {
		t.Fatal("expected conflictStageScheduler to pause bilibili worker immediately on ErrKindQuota")
	}
	// Advance clock — worker MUST stay paused with 0 auto-retries and 0 HTTP calls!
	clk.Advance(5 * time.Minute)
	time.Sleep(50 * time.Millisecond)
	if calls := viewCalls.Load(); calls != 0 {
		t.Fatalf("expected 0 /view HTTP calls while quota exhausted, got %d", calls)
	}
	for _, cid := range []string{c1.ID, c2.ID} {
		rec, ok := b.conflicts.recordByID(cid)
		if !ok || rec.StageState != ConflictStageStatePending {
			t.Fatalf("conflict %s should stay StageState=pending on ErrKindQuota (not failed), got %+v", cid, rec)
		}
	}

	// Raise Bilibili hourly quota via UpdateSettings -> wakes paused conflictStageScheduler and stages BOTH!
	cfg := b.GetSettings()
	if cfg.SitePolicies == nil {
		cfg.SitePolicies = make(map[string]settings.SiteRequestPolicy)
	}
	bp := cfg.SitePolicy(site.Bilibili)
	bp.Preset = settings.SitePolicyPresetCustom
	bp.HourlyQuota = biliLimit + 50
	cfg.SitePolicies["bilibili"] = bp
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings raise quota: %v", err)
	}

	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		clk.Advance(2 * time.Second)
		r1, ok1 := b.conflicts.recordByID(c1.ID)
		r2, ok2 := b.conflicts.recordByID(c2.ID)
		if ok1 && ok2 && r1.StageState == ConflictStageStateReady && r2.StageState == ConflictStageStateReady {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, cid := range []string{c1.ID, c2.ID} {
		rec, ok := b.conflicts.recordByID(cid)
		if !ok || rec.StageState != ConflictStageStateReady {
			t.Fatalf("conflict %s did not resume to ready after quota recovery: %+v", cid, rec)
		}
	}
}

func TestResolveCacheConflictAwaitsInFlightStageAndCommitsOfflineWithoutTOCTOU(t *testing.T) {
	t.Parallel()

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	// Create a minimal conflictStager with an active in-flight entry (no login needed for offline commit!).
	b.conflictStager = newConflictStageScheduler(b, nil)

	itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "70009", "videos", "BV17x411w7T1")
	v1MF := writeVerifiedLocalFile(t, itemDir, "P01.mp4", []byte("V1_TOCTOU"), "video", 16, 16, 2)
	saved, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Version: 1, ID: "BV17x411w7T1", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "V1 TOCTOU", PubTs: 1700000000, Duration: 2,
		Author: library.ItemAuthor{Mid: 70009, Name: "Synth Author"},
		Media:  []library.MediaFile{v1MF},
		Parts: []library.VideoPartRecord{{
			CID: 1001, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
			Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
			Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
		}},
	})
	testutil.NoError(t, err)

	rec, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: saved.ItemKey, Site: "bilibili", Kind: "video", TargetID: "BV17x411w7T1",
		ReasonKind: ConflictReasonParts, LocalSummary: "共 1 P", RemoteSummary: "共 1 P", RemoteFingerprint: "fp_toctou",
	})
	testutil.NoError(t, err)
	if _, marked, mErr := b.conflicts.markStageDownloading(rec.ID); mErr != nil || !marked {
		t.Fatalf("markStageDownloading: marked=%v err=%v", marked, mErr)
	}
	flight := &conflictStageInFlight{
		conflictID: rec.ID,
		itemKey:    saved.ItemKey,
		site:       site.Bilibili,
		done:       make(chan struct{}),
	}
	b.conflictStager.mu.Lock()
	b.conflictStager.inFlight[rec.ID] = flight
	b.conflictStager.mu.Unlock()

	resolveErrCh := make(chan error, 1)
	go func() {
		resolveErrCh <- b.ResolveCacheConflict(context.Background(), rec.ID, ConflictKeepBoth)
	}()

	// Finish staging asynchronously while ResolveCacheConflict is waiting, with site logged OUT.
	time.Sleep(30 * time.Millisecond)
	dirName, err := download.ConflictStageDirName(rec.ID, "fp_toctou")
	testutil.NoError(t, err)
	stageDir := filepath.Join(saved.ItemDir, dirName)
	testutil.NoError(t, os.MkdirAll(stageDir, 0o700))
	v2Data := []byte("V2_TOCTOU_OFFLINE")
	testutil.NoError(t, os.WriteFile(filepath.Join(stageDir, "P01.mp4.part"), v2Data, 0o600))
	v2MF := writeVerifiedLocalFile(t, t.TempDir(), "P01.mp4", v2Data, "video", 16, 16, 2)
	manifest := download.ConflictStageManifest{
		Version:           download.ConflictStageManifestVer,
		ConflictID:        rec.ID,
		ItemKey:           saved.ItemKey,
		RemoteFingerprint: "fp_toctou",
		StagedAt:          time.Now().UTC().Format(time.RFC3339),
		Status:            download.ConflictStageStatusReady,
		Meta: library.ItemMetadata{
			Version: 1, ID: saved.ID, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "V2 TOCTOU Committed Offline", PubTs: 1700000000, Duration: 2,
			Author: saved.Author,
			Media:  []library.MediaFile{v2MF},
			Parts: []library.VideoPartRecord{{
				CID: 2002, Page: 1, Title: "P1-V2", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P"},
				Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
			}},
		},
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	testutil.NoError(t, err)
	testutil.NoError(t, os.WriteFile(filepath.Join(stageDir, download.ConflictStageManifestFile), raw, 0o600))
	if _, _, _, err := b.conflicts.applyStageSuccess(rec.ID, "fp_toctou", download.ConflictStageResult{
		StageDirName: dirName, Status: download.ConflictStageStatusReady, FileCount: 1, TotalBytes: int64(len(v2Data)),
	}); err != nil {
		t.Fatal(err)
	}
	b.conflictStager.mu.Lock()
	delete(b.conflictStager.inFlight, rec.ID)
	b.conflictStager.mu.Unlock()
	close(flight.done)

	select {
	case rErr := <-resolveErrCh:
		if rErr != nil {
			t.Fatalf("ResolveCacheConflict after awaiting in-flight stage failed: %v", rErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ResolveCacheConflict did not finish after in-flight stage completed")
	}

	got, ok, err := b.lib.GetItem(saved.ItemKey)
	if err != nil || !ok || got.Title != "V2 TOCTOU Committed Offline" {
		t.Fatalf("expected V2 committed offline, got ok=%v err=%v title=%q", ok, err, got.Title)
	}
}
