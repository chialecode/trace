package download

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func TestWeiboPartialRetryDoesNotFalseDegradeMissingPageAndResetsPlaceholderProgress(t *testing.T) {
	t.Parallel()
	validJPG := syntheticJPEGMini()
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	validMP4 := buildProgressiveWithoutElst(t, true, false, 0)

	mux := http.NewServeMux()
	mux.HandleFunc("/media/ok.jpg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, validJPG, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/media/expired.jpg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, placeholderGIF, "image/gif", 0, nil)
	})
	mux.HandleFunc("/media/live.mp4", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, validMP4, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/media/missing.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	mgr.SetImageCDNFallbackProviders(nil)
	planner := newFakeGenericWorkPlanner(site.Weibo)
	mgr.RegisterWorkPlanner(planner)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// 1. Static 2-image post: page 1 valid, page 2 expired placeholder GIF.
	const staticTarget = "5910000000000001"
	planner.setPlan(staticTarget, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   staticTarget,
			AuthorUID:  "2700000001",
			AuthorName: "SynthWB",
			Title:      "部分失效图文帖子",
			Desc:       "部分失效图文帖子",
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "synth_pic_01", Width: 800, Height: 600, ImageURLs: []string{srv.URL + "/media/ok.jpg"}},
				{Index: 2, Kind: "image", MediaID: "synth_pic_02", Width: 800, Height: 600, ImageURLs: []string{srv.URL + "/media/expired.jpg"}},
			},
		}, nil
	})

	tk1, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: staticTarget, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	done1 := waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second)
	if done1.Status != "partial" {
		t.Fatalf("initial run status = %q (%q / %q), want partial", done1.Status, done1.ErrorKind, done1.ErrorMessage)
	}

	// Retry the partial task (non-conflict, non-force): page 2 was NEVER cached locally,
	// so it MUST stay partial instead of false-tripping ErrRemoteDegradedRefused!
	if _, err := mgr.ResumeManualProbe(tk1.TaskID); err != nil {
		t.Fatalf("ResumeManualProbe: %v", err)
	}
	retried1 := waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second)
	if retried1.Status != "partial" || retried1.ErrorKind == "degraded" {
		t.Fatalf("partial retry false-degraded: status=%q errKind=%q errMsg=%q", retried1.Status, retried1.ErrorKind, retried1.ErrorMessage)
	}
	// Bytes must reflect the valid reused local page 1 (NOT the 8 KB placeholder GIF!) and progress must be < 0.99.
	if retried1.BytesDownloaded != int64(len(validJPG)) || retried1.TotalBytes != int64(len(validJPG)) {
		t.Fatalf("retried bytes = %d/%d, want %d/%d (validJPG, not placeholder %d)",
			retried1.BytesDownloaded, retried1.TotalBytes, len(validJPG), len(validJPG), len(placeholderGIF))
	}
	if retried1.Progress >= 0.99 {
		t.Fatalf("retried partial progress = %.2f, want < 0.99 (1/2 pages)", retried1.Progress)
	}
	// Files must contain clean logical paths (zero .trace-stage-* or .part rows) and failed file error.
	var sawImg1Done, sawImg2Failed bool
	for _, f := range retried1.Files {
		if isSwapStageDir(f.ItemDir) || strings.Contains(f.Path, library.SwapStageDirPrefix) || strings.HasSuffix(f.Path, ".part") {
			t.Fatalf("stale stage/part row leaked into task.Files: %+v", f)
		}
		if f.Path == "images/01.jpg" && f.Status == "completed" {
			sawImg1Done = true
		}
		if f.Path == "images/02" && f.Status == "failed" && strings.Contains(f.Error, WeiboImageUnavailableReason) {
			sawImg2Failed = true
		}
	}
	if !sawImg1Done || !sawImg2Failed {
		t.Fatalf("expected images/01.jpg completed and images/02 failed with reason, got files=%+v", retried1.Files)
	}
	itemAfter, ok, err := libStore.GetItem("weibo:dynamic:" + staticTarget)
	if err != nil || !ok || itemAfter.Status != "partial" {
		t.Fatalf("itemAfter = ok=%v err=%v status=%q", ok, err, itemAfter.Status)
	}
	gotImg1, err := os.ReadFile(filepath.Join(itemAfter.ItemDir, "images", "01.jpg"))
	if err != nil || !bytes.Equal(gotImg1, validJPG) {
		t.Fatalf("local images/01.jpg damaged after partial retry: err=%v", err)
	}

	// 2. LivePhoto 2-page post: page 1 valid still+motion, page 2 expired still + 404 motion.
	const liveTarget = "5910000000000002"
	planner.setPlan(liveTarget, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   liveTarget,
			AuthorUID:  "2700000001",
			AuthorName: "SynthWB",
			Title:      "部分失效实况帖子",
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{
					Index: 1, Kind: "live_photo", MediaID: "synth_lp_01", Width: 800, Height: 600, DurationSec: 2,
					ImageURLs: []string{srv.URL + "/media/ok.jpg"},
					VideoURLs: []string{srv.URL + "/media/live.mp4"},
				},
				{
					Index: 2, Kind: "live_photo", MediaID: "synth_lp_02", Width: 800, Height: 600, DurationSec: 2,
					ImageURLs: []string{srv.URL + "/media/expired.jpg"},
					VideoURLs: []string{srv.URL + "/media/missing.mp4"},
				},
			},
		}, nil
	})
	tkLP, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: liveTarget, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	doneLP := waitForTaskTerminal(t, mgr, tkLP.TaskID, 10*time.Second)
	if doneLP.Status != "partial" {
		t.Fatalf("livephoto initial status = %q, want partial", doneLP.Status)
	}
	if _, err := mgr.ResumeManualProbe(tkLP.TaskID); err != nil {
		t.Fatal(err)
	}
	retriedLP := waitForTaskTerminal(t, mgr, tkLP.TaskID, 10*time.Second)
	if retriedLP.Status != "partial" || retriedLP.ErrorKind == "degraded" {
		t.Fatalf("livephoto partial retry false-degraded: status=%q errKind=%q errMsg=%q", retriedLP.Status, retriedLP.ErrorKind, retriedLP.ErrorMessage)
	}

	// 3. 0-local-media 1-image expired post: must NOT leave placeholder bytes or 99%/100% progress.
	const zeroTarget = "5910000000000003"
	planner.setPlan(zeroTarget, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   zeroTarget,
			AuthorUID:  "2700000001",
			AuthorName: "SynthWB",
			Title:      "单图已失效",
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "synth_dead_01", Width: 800, Height: 600, ImageURLs: []string{srv.URL + "/media/expired.jpg"}},
			},
		}, nil
	})
	tkZero, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: zeroTarget, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	doneZero := waitForTaskTerminal(t, mgr, tkZero.TaskID, 10*time.Second)
	if doneZero.Status != "partial" {
		t.Fatalf("zero-media expired status = %q, want partial", doneZero.Status)
	}
	if doneZero.BytesDownloaded != 0 || doneZero.TotalBytes != 0 || doneZero.Progress != 0 {
		t.Fatalf("zero-media expired task kept stale placeholder progress: bytes=%d/%d progress=%.2f",
			doneZero.BytesDownloaded, doneZero.TotalBytes, doneZero.Progress)
	}

	// 4. ForceOverwrite on protected local item with placeholder GIF MUST STILL refuse
	// with ErrRemoteDegradedRefused, expose clean failed file diagnostics, and show 0% / 0 B (not 99% 8.6 KB).
	const forceTarget = "5910000000000004"
	var serveExpired atomic.Bool
	planner.setPlan(forceTarget, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		imgURL := srv.URL + "/media/ok.jpg"
		if serveExpired.Load() {
			imgURL = srv.URL + "/media/expired.jpg"
		}
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   forceTarget,
			AuthorUID:  "2700000001",
			AuthorName: "SynthWB",
			Title:      "强制覆盖保护测试",
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "synth_force_01", Width: 800, Height: 600, ImageURLs: []string{imgURL}},
			},
		}, nil
	})
	tkF1, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: forceTarget, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WaitTasks(ctx, tkF1.TaskID); err != nil {
		t.Fatalf("initial force target failed: %v", err)
	}
	serveExpired.Store(true)
	tkF2, err := mgr.EnqueueWeiboWork(WithForceOverwrite(ctx), WeiboWorkEnqueueRequest{TargetID: forceTarget, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if waitErr := mgr.WaitTasks(ctx, tkF2.TaskID); !errors.Is(waitErr, ErrRemoteDegradedRefused) {
		t.Fatalf("ForceOverwrite placeholder waitErr = %v, want ErrRemoteDegradedRefused", waitErr)
	}
	failedDeg, ok, err := mgr.GetTask(tkF2.TaskID)
	if err != nil || !ok {
		t.Fatalf("GetTask(%s): ok=%v err=%v", tkF2.TaskID, ok, err)
	}
	if failedDeg.Status != "failed" || failedDeg.ErrorKind != "degraded" {
		t.Fatalf("failedDeg = %q/%q, want failed/degraded", failedDeg.Status, failedDeg.ErrorKind)
	}
	if failedDeg.BytesDownloaded != 0 || failedDeg.TotalBytes != 0 || failedDeg.Progress != 0 {
		t.Fatalf("degraded failure froze misleading placeholder progress: bytes=%d/%d progress=%.2f",
			failedDeg.BytesDownloaded, failedDeg.TotalBytes, failedDeg.Progress)
	}
	var sawDegFileErr bool
	for _, f := range failedDeg.Files {
		if isSwapStageDir(f.ItemDir) || strings.Contains(f.Path, library.SwapStageDirPrefix) {
			t.Fatalf("degraded task leaked .trace-stage-* path: %+v", f)
		}
		if f.Path == "images/01" && f.Status == "failed" && strings.Contains(f.Error, WeiboImageUnavailableReason) {
			sawDegFileErr = true
		}
	}
	if !sawDegFileErr {
		t.Fatalf("degraded staged failure dropped failed file detail, got files=%+v", failedDeg.Files)
	}

	// 5. Post-level forbidden (e.g. code=20112) on a locally protected partial item MUST STILL return ErrRemoteDegradedRefused.
	planner.setPlan(staticTarget, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindForbidden, Code: 20112, Message: "没有该微博的查看权限"}
	})
	_, forbErr := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: staticTarget, Source: "manual"})
	if !errors.Is(forbErr, ErrRemoteDegradedRefused) {
		t.Fatalf("post-level forbidden on protected partial item = %v, want ErrRemoteDegradedRefused", forbErr)
	}
}

func TestWeiboLegacyPlaceholderGIFIsNeverCopiedBackOnStaticOrLivePhoto(t *testing.T) {
	t.Parallel()
	validJPG := syntheticJPEGMini()
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	validMP4 := buildProgressiveWithoutElst(t, true, false, 0)

	mux := http.NewServeMux()
	mux.HandleFunc("/media/ok.jpg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, validJPG, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/media/expired.jpg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, placeholderGIF, "image/gif", 0, nil)
	})
	mux.HandleFunc("/media/live.mp4", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, validMP4, "video/mp4", 0, nil)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	mgr.SetImageCDNFallbackProviders(nil)
	planner := newFakeGenericWorkPlanner(site.Weibo)
	mgr.RegisterWorkPlanner(planner)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	seedLegacyPlaceholderItem := func(targetID, pageKind string) string {
		t.Helper()
		itemDir := filepath.Join(libStore.CacheDir(), "weibo", "2700000002", "posts", targetID)
		if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "images", "01.jpg"), validJPG, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "images", "02.gif"), placeholderGIF, 0o600); err != nil {
			t.Fatal(err)
		}
		meta := library.ItemMetadata{
			Version:  1,
			ID:       "dynamic:" + targetID,
			Site:     "weibo",
			Kind:     "dynamic",
			Status:   "complete",
			Title:    "Legacy placeholder post " + targetID,
			PubTs:    1763800100,
			CachedAt: "2026-11-29T00:00:00Z",
			Author:   library.ItemAuthor{Site: "weibo", UID: "2700000002", Name: "SynthLegacy"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(validJPG))},
				{Role: "image", Path: "images/02.gif", Bytes: int64(len(placeholderGIF))},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "legacy_ok_01", Image: "images/01.jpg"},
				{Index: 2, Kind: pageKind, MediaID: "legacy_ph_02", Image: "images/02.gif"},
			},
		}
		if _, err := libStore.SaveItem(itemDir, meta); err != nil {
			t.Fatal(err)
		}
		return itemDir
	}

	// Static image legacy suspected placeholder GIF: refetch fails (placeholder again) ->
	// task & item MUST be partial with truthful missing reason, AND the original file +
	// manifest registration MUST be preserved on disk (never deleted before replacement succeeds, #293).
	const staticID = "5920000000000001"
	staticDir := seedLegacyPlaceholderItem(staticID, "image")
	planner.setPlan(staticID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   staticID,
			AuthorUID:  "2700000002",
			AuthorName: "SynthLegacy",
			Title:      "Legacy placeholder post " + staticID,
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "legacy_ok_01", Width: 800, Height: 600, ImageURLs: []string{srv.URL + "/media/ok.jpg"}},
				{Index: 2, Kind: "image", MediaID: "legacy_ph_02", Width: 800, Height: 600, ImageURLs: []string{srv.URL + "/media/expired.jpg"}},
			},
		}, nil
	})
	tkStatic, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: staticID, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	doneStatic := waitForTaskTerminal(t, mgr, tkStatic.TaskID, 10*time.Second)
	if doneStatic.Status != "partial" {
		t.Fatalf("static legacy placeholder task status = %q (%q), want partial", doneStatic.Status, doneStatic.ErrorMessage)
	}
	gotStaticPH, err := os.ReadFile(filepath.Join(staticDir, "images", "02.gif"))
	if err != nil || !bytes.Equal(gotStaticPH, placeholderGIF) {
		t.Fatalf("original static file must be preserved when refetch fails (err=%v len=%d)", err, len(gotStaticPH))
	}
	staticMeta, ok, err := libStore.GetItem("weibo:dynamic:" + staticID)
	if err != nil || !ok || staticMeta.Status != "partial" || len(staticMeta.Missing) != 1 || !strings.Contains(staticMeta.Missing[0].Reason, WeiboImageUnavailableReason) {
		t.Fatalf("staticMeta must stay partial with truthful missing reason, got ok=%v err=%v status=%q missing=%+v", ok, err, staticMeta.Status, staticMeta.Missing)
	}
	if len(staticMeta.NotePages) < 2 || staticMeta.NotePages[1].Image != "images/02.gif" || staticMeta.NotePages[1].GIF {
		t.Fatalf("staticMeta must retain original manifest registration without falsely setting GIF=true: pages=%+v", staticMeta.NotePages)
	}

	// LivePhoto still legacy suspected placeholder GIF: refetch fails -> partial + missing reason
	// + motion clip saved + original still preserved on disk and registered (#293).
	const liveID = "5920000000000002"
	liveDir := seedLegacyPlaceholderItem(liveID, "motion")
	planner.setPlan(liveID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   liveID,
			AuthorUID:  "2700000002",
			AuthorName: "SynthLegacy",
			Title:      "Legacy placeholder post " + liveID,
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "legacy_ok_01", Width: 800, Height: 600, ImageURLs: []string{srv.URL + "/media/ok.jpg"}},
				{Index: 2, Kind: "live_photo", MediaID: "legacy_ph_02", Width: 800, Height: 600, DurationSec: 2, ImageURLs: []string{srv.URL + "/media/expired.jpg"}, VideoURLs: []string{srv.URL + "/media/live.mp4"}},
			},
		}, nil
	})
	tkLive, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: liveID, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	doneLive := waitForTaskTerminal(t, mgr, tkLive.TaskID, 10*time.Second)
	if doneLive.Status != "partial" {
		t.Fatalf("live_photo legacy placeholder task status = %q (%q), want partial", doneLive.Status, doneLive.ErrorMessage)
	}
	gotLivePH, err := os.ReadFile(filepath.Join(liveDir, "images", "02.gif"))
	if err != nil || !bytes.Equal(gotLivePH, placeholderGIF) {
		t.Fatalf("original live_photo still must be preserved when refetch fails (err=%v len=%d)", err, len(gotLivePH))
	}
	liveMeta, ok, err := libStore.GetItem("weibo:dynamic:" + liveID)
	if err != nil || !ok || liveMeta.Status != "partial" || len(liveMeta.Missing) != 1 {
		t.Fatalf("liveMeta must stay partial with missing reason, got ok=%v err=%v status=%q missing=%+v", ok, err, liveMeta.Status, liveMeta.Missing)
	}
	if len(liveMeta.NotePages) < 2 || liveMeta.NotePages[1].Image != "images/02.gif" || liveMeta.NotePages[1].Motion != "images/02_live.mp4" {
		t.Fatalf("liveMeta must preserve still registration and motion clip: pages=%+v", liveMeta.NotePages)
	}

	// GIF slot ("gif") with a 480x360 single-frame grayscale GIF and .gif URL:
	// Signal 3 MUST NOT apply to GIF slots (#293), so the file survives untouched.
	mux.HandleFunc("/media/user_gray.gif", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, placeholderGIF, "image/gif", 0, nil)
	})
	const gifID = "5920000000000003"
	gifDir := seedLegacyPlaceholderItem(gifID, "image")
	planner.setPlan(gifID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   gifID,
			AuthorUID:  "2700000002",
			AuthorName: "SynthLegacy",
			Title:      "Legacy placeholder gif post " + gifID,
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "legacy_ok_01", Width: 800, Height: 600, ImageURLs: []string{srv.URL + "/media/ok.jpg"}},
				{Index: 2, Kind: "gif", MediaID: "legacy_ph_02", Width: 480, Height: 360, ImageURLs: []string{srv.URL + "/media/user_gray.gif"}},
			},
		}, nil
	})
	tkGif, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: gifID, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	doneGif := waitForTaskTerminal(t, mgr, tkGif.TaskID, 10*time.Second)
	if doneGif.Status != "completed" {
		t.Fatalf("gif slot task status = %q (%q), want completed (Signal 3 does not apply to GIF slots)", doneGif.Status, doneGif.ErrorMessage)
	}
	gotGifBytes, err := os.ReadFile(filepath.Join(gifDir, "images", "02.gif"))
	if err != nil || !bytes.Equal(gotGifBytes, placeholderGIF) {
		t.Fatalf("GIF slot 480x360 grayscale GIF must survive intact (err=%v len=%d)", err, len(gotGifBytes))
	}
}

func TestResumeAndRetryActionablePruneStaleStageFilesAndPreserveOwnedPart(t *testing.T) {
	t.Parallel()
	mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
	now := time.Now().UTC().Format(time.RFC3339)

	// 1. Seed a failed task polluted with .trace-stage-* rows, orphaned .part rows, ghost downloading rows, and stale 99% bytes.
	itemDir1 := filepath.Join(libStore.CacheDir(), "weibo", "2700000003", "posts", "5930000000000001")
	if err := os.MkdirAll(itemDir1, 0o700); err != nil {
		t.Fatal(err)
	}
	pollutedFiles, _ := json.Marshal([]TaskFileProgress{
		{Owned: true, Role: "", Path: "images/01.jpg.part", Status: "waiting", ItemDir: filepath.Join(itemDir1, ".trace-stage-old1")},
		{Owned: true, Role: "image", Path: "images/02.img.part", Status: "downloading", DownloadedBytes: 8844, TotalBytes: 8844},
		{Owned: true, Role: "motion", Path: "images/03_live.mp4", Status: "downloading"},
		{Role: "image", Path: "images/01.jpg", Status: "completed", DownloadedBytes: 12000, TotalBytes: 12000},
	})
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-polluted-resume', 'weibo', 'dynamic', 'manual', '5930000000000001', 0, 1, 'Polluted', '',
			0, '2700000003', 'Auth', '', '', 0,
			'partial', '', 'unavailable', 'missing', '',
			8844, 8844, 0.99, 'weibo:dynamic:5930000000000001', ?,
			?, '[]', ?, ?, '')
	`, itemDir1, string(pollutedFiles), now, now); err != nil {
		t.Fatal(err)
	}

	resumed, err := mgr.ResumeManualProbe("dl-polluted-resume")
	if err != nil {
		t.Fatalf("ResumeManualProbe: %v", err)
	}
	if len(resumed.Files) != 1 || resumed.Files[0].Path != "images/01.jpg" || resumed.Files[0].Status != "completed" {
		t.Fatalf("ResumeManualProbe did not prune stale rows cleanly: %+v", resumed.Files)
	}
	if resumed.BytesDownloaded != 12000 || resumed.TotalBytes != 12000 {
		t.Fatalf("ResumeManualProbe bytes = %d/%d, want 12000/12000", resumed.BytesDownloaded, resumed.TotalBytes)
	}

	// 2. Seed a paused task with an ACTUAL on-disk owned video.mp4.part plus a dead .trace-stage-* row.
	itemDir2 := filepath.Join(libStore.CacheDir(), "bilibili", "20002", "videos", "BV1ownedPart01")
	if err := os.MkdirAll(itemDir2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir2, "P01.mp4.part"), []byte("partial-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	mixedFiles, _ := json.Marshal([]TaskFileProgress{
		{Owned: true, Role: "", Path: "P01.mp4.part", Status: "waiting", ItemDir: filepath.Join(itemDir2, ".trace-stage-dead")},
		{Owned: true, Role: "video", Path: "P01.mp4", Status: "downloading", DownloadedBytes: 12, TotalBytes: 100},
	})
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-paused-owned', 'bilibili', 'video', 'manual', 'BV1ownedPart01', 101, 1, 'OwnedPart', '',
			20002, '20002', 'UP', '', '', 0,
			'paused', 'network', 'network', 'paused', '',
			12, 100, 0.12, 'bilibili:video:BV1ownedPart01', ?,
			?, '[]', ?, ?, '')
	`, itemDir2, string(mixedFiles), now, now); err != nil {
		t.Fatal(err)
	}

	res, err := mgr.RetryActionable(map[string]bool{"bilibili": true})
	if err != nil || res.Retried != 1 {
		t.Fatalf("RetryActionable = %+v err=%v", res, err)
	}
	afterPaused, ok, err := mgr.GetTask("dl-paused-owned")
	if err != nil || !ok {
		t.Fatalf("GetTask: ok=%v err=%v", ok, err)
	}
	if len(afterPaused.Files) != 1 || afterPaused.Files[0].Path != "P01.mp4" || !afterPaused.Files[0].Owned {
		t.Fatalf("RetryActionable must drop dead stage row while preserving owned on-disk checkpoint: %+v", afterPaused.Files)
	}

	// 3. Verify sanitizeTaskFileError scrubs URLs, query params, and credentials.
	scrubbed := sanitizeTaskFileError("下载失败 https://wx1.sinaimg.cn/large/a.jpg?ssig=secret SUB=cookie_tok (unavailable)")
	if strings.Contains(scrubbed, "http") || strings.Contains(scrubbed, "sinaimg") || strings.Contains(scrubbed, "secret") || strings.Contains(scrubbed, "cookie_tok") {
		t.Fatalf("sanitizeTaskFileError leaked sensitive text: %q", scrubbed)
	}
	if !strings.Contains(scrubbed, "下载失败") || !strings.Contains(scrubbed, "(unavailable)") {
		t.Fatalf("sanitizeTaskFileError stripped clean text: %q", scrubbed)
	}
}

func TestRecordAttemptCapturesPostRedirectHostWithoutQueryOrSecrets(t *testing.T) {
	t.Parallel()
	// Target CDN server returning 404 (we rewrite redirect target to "localhost:<port>"
	// while initial request goes to "127.0.0.1:<port>" so post-redirect hostname differs!).
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer cdnSrv.Close()

	cdnPort := strings.TrimPrefix(cdnSrv.URL, "http://127.0.0.1:")
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/media/play" {
			http.Redirect(w, r, "http://localhost:"+cdnPort+"/clip/dead.mov?ssig=secret_tok&expires=9999", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer redirSrv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
	tmpDir := t.TempDir()
	spec := rangeDownloadSpec{
		site:           site.Weibo,
		role:           "motion",
		doRequest:      (&http.Client{Timeout: 5 * time.Second}).Do,
		checkDisguised: true,
	}

	// 1. 302 redirect from 127.0.0.1 -> localhost 404 must record post-redirect host "localhost" (host only).
	t1 := &Task{TaskID: "dl-redir-attempt", ItemDir: tmpDir}
	_, _, _, err := mgr.downloadRange(context.Background(), spec, []string{redirSrv.URL + "/media/play?fid=1034"}, filepath.Join(tmpDir, "01_live.mp4"), t1)
	if err == nil {
		t.Fatal("expected 404 error on redirected media")
	}
	if len(t1.Attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %+v", t1.Attempts)
	}
	if t1.Attempts[0].Host != "localhost" || t1.Attempts[0].HTTPStatus != http.StatusNotFound {
		t.Fatalf("redirected attempt = %+v, want Host=\"localhost\" HTTPStatus=404", t1.Attempts[0])
	}
	if strings.Contains(t1.Attempts[0].Host, "secret") || strings.Contains(t1.Attempts[0].Host, "/") || strings.Contains(t1.Attempts[0].Host, "?") {
		t.Fatalf("attempt host leaked path/query/secret: %q", t1.Attempts[0].Host)
	}

	// 2. Direct non-redirect 404 on 127.0.0.1 records "127.0.0.1".
	t2 := &Task{TaskID: "dl-direct-attempt", ItemDir: tmpDir}
	_, _, _, err = mgr.downloadRange(context.Background(), spec, []string{redirSrv.URL + "/direct-404?token=secret"}, filepath.Join(tmpDir, "02_live.mp4"), t2)
	if err == nil {
		t.Fatal("expected 404 error on direct media")
	}
	if len(t2.Attempts) != 1 || t2.Attempts[0].Host != "127.0.0.1" || t2.Attempts[0].HTTPStatus != http.StatusNotFound {
		t.Fatalf("direct attempt = %+v, want Host=\"127.0.0.1\" HTTPStatus=404", t2.Attempts)
	}
}

func TestManagerRemoveNonActiveByItemKeys(t *testing.T) {
	t.Parallel()
	mgr, _, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
	now := time.Now().UTC().Format(time.RFC3339)

	insert := func(id, siteID, kind, targetID, status, itemKey string) {
		t.Helper()
		if _, err := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, ?, ?, 'manual', ?, 0, 1, ?, '',
				0, '', '', '', '', 0,
				?, '', '', '', '',
				0, 0, 0, ?, '',
				'[]', '[]', ?, ?, '')
		`, id, siteID, kind, targetID, id, status, itemKey, now, now); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		if _, err := mgr.db.Exec(`
			INSERT INTO task_attempts (task_id, attempt_time, file_path, offset_bytes, host, attempt_num, error_kind, http_status)
			VALUES (?, ?, 'images/01.jpg', 0, 'example.test', 1, 'unavailable', 404)
		`, id, now); err != nil {
			t.Fatalf("insert attempt %s: %v", id, err)
		}
	}

	// Non-active tasks for deleted items (should be removed):
	insert("tk-wb-failed", "weibo", "dynamic", "59400001", "failed", "weibo:dynamic:59400001")
	insert("tk-wb-partial", "weibo", "dynamic", "59400001", "partial", "weibo:dynamic:59400001")
	insert("tk-wb-canceled", "weibo", "dynamic", "59400001", "canceled", "") // empty item_key matched via derived key!
	insert("tk-bili-legacy", "bilibili", "video", "BV1delKey01", "failed", "video:BV1delKey01")

	// Active & completed tasks for the same deleted key (MUST NOT be touched):
	insert("tk-wb-queued", "weibo", "dynamic", "59400001", "queued", "weibo:dynamic:59400001")
	insert("tk-wb-running", "weibo", "dynamic", "59400001", "running", "weibo:dynamic:59400001")
	insert("tk-wb-paused", "weibo", "dynamic", "59400001", "paused", "weibo:dynamic:59400001")
	insert("tk-wb-completed", "weibo", "dynamic", "59400001", "completed", "weibo:dynamic:59400001")

	// Unrelated non-active task (MUST NOT be touched):
	insert("tk-other-failed", "weibo", "dynamic", "59400099", "failed", "weibo:dynamic:59400099")

	removed, err := mgr.RemoveNonActiveByItemKeys([]string{"weibo:dynamic:59400001", "bilibili:video:BV1delKey01"})
	if err != nil {
		t.Fatalf("RemoveNonActiveByItemKeys: %v", err)
	}
	if removed != 4 {
		t.Fatalf("removed = %d, want 4", removed)
	}

	for _, goneID := range []string{"tk-wb-failed", "tk-wb-partial", "tk-wb-canceled", "tk-bili-legacy"} {
		if _, ok, err := mgr.GetTask(goneID); err != nil || ok {
			t.Fatalf("expected %s to be deleted, got ok=%v err=%v", goneID, ok, err)
		}
		var cnt int
		_ = mgr.db.QueryRow(`SELECT COUNT(*) FROM task_attempts WHERE task_id = ?`, goneID).Scan(&cnt)
		if cnt != 0 {
			t.Fatalf("expected task_attempts for %s to be deleted, got %d", goneID, cnt)
		}
	}
	for _, keptID := range []string{"tk-wb-queued", "tk-wb-running", "tk-wb-paused", "tk-wb-completed", "tk-other-failed"} {
		if _, ok, err := mgr.GetTask(keptID); err != nil || !ok {
			t.Fatalf("expected %s to be preserved, got ok=%v err=%v", keptID, ok, err)
		}
	}

	// Single-key wrapper RemoveNonActiveByItemKey works identically.
	n2, err := mgr.RemoveNonActiveByItemKey("weibo:dynamic:59400099")
	if err != nil || n2 != 1 {
		t.Fatalf("RemoveNonActiveByItemKey = (%d, %v), want (1, nil)", n2, err)
	}
	// Idempotent second call returns (0, nil).
	n3, err := mgr.RemoveNonActiveByItemKey("weibo:dynamic:59400099")
	if err != nil || n3 != 0 {
		t.Fatalf("RemoveNonActiveByItemKey second call = (%d, %v), want (0, nil)", n3, err)
	}

	// Douyin video<->dynamic aliasing and Bilibili upgrade/supplement -> video fallback matching.
	insert("tk-dy-alias-note", "douyin", "dynamic", "73990001", "failed", "")
	insert("tk-dy-alias-vid", "douyin", "video", "73990002", "partial", "douyin:video:73990002")
	insert("tk-bili-upgrade", "bilibili", "upgrade", "BV1upKey001", "failed", "")
	insert("tk-bili-supp", "bilibili", "supplement", "BV1supKey02", "partial", "")

	nAlias, err := mgr.RemoveNonActiveByItemKeys([]string{
		"douyin:video:73990001",
		"douyin:dynamic:73990002",
		"bilibili:video:BV1upKey001",
		"bilibili:video:BV1supKey02",
	})
	if err != nil || nAlias != 4 {
		t.Fatalf("RemoveNonActiveByItemKeys alias/upgrade/supplement = (%d, %v), want (4, nil)", nAlias, err)
	}
	for _, id := range []string{"tk-dy-alias-note", "tk-dy-alias-vid", "tk-bili-upgrade", "tk-bili-supp"} {
		if _, ok, err := mgr.GetTask(id); err != nil || ok {
			t.Fatalf("expected aliased task %s to be deleted, got ok=%v err=%v", id, ok, err)
		}
	}
}

func TestRecalculateTaskProgressPreservesInFlightActiveBytesWhenZeroCompleted(t *testing.T) {
	t.Parallel()
	// 0 completed + 1 active (50MB/100MB) + 1 waiting -> must preserve positive in-flight progress (0.25), not clamp to 0.
	tkWaiting := Task{
		Files: []TaskFileProgress{
			{Role: "video", Path: "P01.mp4", Status: "downloading", DownloadedBytes: 50 << 20, TotalBytes: 100 << 20},
			{Role: "video", Path: "P02.mp4", Status: "waiting", DownloadedBytes: 0, TotalBytes: 0},
		},
	}
	recalculateTaskProgress(&tkWaiting)
	if tkWaiting.Progress <= 0.24 || tkWaiting.Progress >= 0.26 {
		t.Fatalf("tkWaiting.Progress = %.4f, want ~0.25", tkWaiting.Progress)
	}

	// 0 completed + 1 active (50MB/100MB) + 1 failed -> must preserve positive in-flight progress (0.25), not clamp to 0.
	tkFailed := Task{
		Files: []TaskFileProgress{
			{Role: "video", Path: "P01.mp4", Status: "downloading", DownloadedBytes: 50 << 20, TotalBytes: 100 << 20},
			{Role: "image", Path: "images/02", Status: "failed", Error: "unavailable"},
		},
	}
	recalculateTaskProgress(&tkFailed)
	if tkFailed.Progress <= 0.24 || tkFailed.Progress >= 0.26 {
		t.Fatalf("tkFailed.Progress = %.4f, want ~0.25", tkFailed.Progress)
	}

	// 0 completed + 1 active (100MB/100MB, single active file) -> capped at 0.99 while still downloading.
	tkCapped := Task{
		Files: []TaskFileProgress{
			{Role: "video", Path: "P01.mp4", Status: "downloading", DownloadedBytes: 100 << 20, TotalBytes: 100 << 20},
		},
	}
	recalculateTaskProgress(&tkCapped)
	if tkCapped.Progress != 0.99 {
		t.Fatalf("tkCapped.Progress = %.4f, want 0.99", tkCapped.Progress)
	}
}
