package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func makeSwapTestJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func writeSwapSessionTestFile(t *testing.T, dir, rel string, data []byte) (int64, string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", full, err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", full, err)
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:])
}

func countSwapTempDirs(t *testing.T, itemDir string) int {
	t.Helper()
	entries, err := os.ReadDir(itemDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", itemDir, err)
	}
	count := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), library.SwapStageDirPrefix) || strings.HasPrefix(e.Name(), library.SwapPrevDirPrefix) {
			count++
		}
	}
	return count
}

func seedProtectedDouyinVideoItem(t *testing.T, lib *library.Store, awemeID string, mp4Bytes []byte) (library.ItemMetadata, string) {
	t.Helper()
	const secUID = "MS4wLjABAAAA_SYNTHETIC_SWAP_TEST"
	itemDir := filepath.Join(lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
	sz, sha := writeSwapSessionTestFile(t, itemDir, "video.mp4", mp4Bytes)
	meta := library.ItemMetadata{
		Version:              1,
		ID:                   "video:" + awemeID,
		Site:                 "douyin",
		Kind:                 "video",
		Status:               "complete",
		Title:                "本地受保护视频标题",
		Desc:                 "本地受保护视频正文",
		URL:                  "https://www.douyin.com/video/" + awemeID,
		PubTs:                1764000000,
		Duration:             10,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		AssetIDs:             []string{"vid_orig_001"},
		Author: library.ItemAuthor{
			Site: "douyin",
			UID:  secUID,
			Name: "合成创作者",
		},
		Media: []library.MediaFile{
			{Role: "video", Path: "video.mp4", Bytes: sz, SHA256: sha, Width: 1080, Height: 1920, Duration: 10},
		},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID:     "vid_orig_001",
			File:        "video.mp4",
			Gear:        "normal_1080_0",
			QualityName: "1080P",
			Codec:       "avc",
			Width:       1080,
			Height:      1920,
			FPS:         30,
			Bitrate:     4_000_000,
		},
		DirectCached: true,
	}
	saved, err := lib.SaveItem(itemDir, meta)
	if err != nil {
		t.Fatalf("SaveItem(%s): %v", awemeID, err)
	}
	return saved, itemDir
}

func TestWorkSwapSessionPreCheckVerdicts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp4Bytes := buildSynthProgressiveMP4Bytes(t)
	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(http.NotFound), 1)

	cfg := mgr.dlSettings
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	const awemeID = "7399000000000000101"
	prev, itemDir := seedProtectedDouyinVideoItem(t, lib, awemeID, mp4Bytes)

	var emittedConflicts []ConflictNotice
	mgr.SetConflictHandler(func(n ConflictNotice) {
		emittedConflicts = append(emittedConflicts, n)
	})

	basePlan := WorkDownloadPlan{
		Site:        site.Douyin,
		ItemKey:     prev.ItemKey,
		Kind:        "video",
		TargetID:    awemeID,
		Title:       prev.Title,
		Desc:        prev.Desc,
		PubTs:       prev.PubTs,
		DurationSec: 10,
		AuthorUID:   prev.Author.UID,
		AuthorName:  prev.Author.Name,
		MediaID:     "vid_orig_001",
		AssetIDs:    []string{"vid_orig_001"},
		VideoURLs:   []string{"https://v26-web.douyinvod.com/video_1080.mp4"},
		VideoGear:   "normal_1080_0",
		QualityName: "1080P",
		Codec:       "avc",
		Width:       1080,
		Height:      1920,
		FPS:         30,
		Bitrate:     4_000_000,
	}

	// 1. Degraded verdict (720P vs local 1080P) rejects immediately without creating a stage dir.
	degradedPlan := basePlan
	degradedPlan.Width = 720
	degradedPlan.Height = 1280
	degradedPlan.QualityName = "720P"
	degradedPlan.VideoGear = "normal_720_0"
	degradedPlan.Bitrate = 1_500_000
	task := Task{Site: "douyin", Kind: "video", Source: "auto", TargetID: awemeID, ItemKey: prev.ItemKey, ItemDir: itemDir}
	sess, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: degradedPlan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if !errors.Is(err, ErrRemoteDegradedRefused) || sess != nil {
		t.Fatalf("degraded pre-check: sess=%v err=%v, want ErrRemoteDegradedRefused", sess, err)
	}
	if len(emittedConflicts) != 0 {
		t.Fatalf("degraded pre-check emitted unexpected conflict: %+v", emittedConflicts)
	}
	if countSwapTempDirs(t, itemDir) != 0 {
		t.Fatalf("degraded pre-check leaked stage dir")
	}

	// 2. Conflict without resolution mode emits conflict notice, returns ErrConflictDetected, creates no stage dir.
	conflictPlan := basePlan
	conflictPlan.MediaID = "vid_replaced_999"
	conflictPlan.AssetIDs = []string{"vid_replaced_999"}
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: conflictPlan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if !errors.Is(err, ErrConflictDetected) || sess != nil {
		t.Fatalf("conflict pre-check: sess=%v err=%v, want ErrConflictDetected", sess, err)
	}
	if len(emittedConflicts) != 1 || emittedConflicts[0].ReasonKind != ConflictReasonMedia {
		t.Fatalf("expected 1 media conflict notice, got %+v", emittedConflicts)
	}
	if countSwapTempDirs(t, itemDir) != 0 {
		t.Fatalf("conflict pre-check leaked stage dir")
	}

	// 3. Conflict with ConflictResolveUseRemote opens protected stage dir and disables monotonic preservation.
	resolveTask := task
	resolveTask.ConflictResolution = ConflictResolveUseRemote
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &resolveTask, Plan: conflictPlan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("use_remote conflict session: %v", err)
	}
	if sess.Verdict() != WorkVerdictConflict || !sess.IsConflict() || sess.Mode() != ConflictResolveUseRemote || sess.ShouldPreserveMonotonic() {
		t.Fatalf("unexpected use_remote state: verdict=%s conflict=%v mode=%q mono=%v",
			sess.Verdict(), sess.IsConflict(), sess.Mode(), sess.ShouldPreserveMonotonic())
	}
	sess.Close(ctx, nil)

	// 4. Manual ForceOverwrite promotes empty mode to ConflictResolveUseRemote.
	forceTask := task
	forceTask.Source = "manual"
	forceTask.ForceOverwrite = true
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &forceTask, Plan: conflictPlan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("forceOverwrite session: %v", err)
	}
	if !sess.ForceOverwrite() || sess.Mode() != ConflictResolveUseRemote || sess.ShouldPreserveMonotonic() {
		t.Fatalf("unexpected forceOverwrite state: force=%v mode=%q mono=%v",
			sess.ForceOverwrite(), sess.Mode(), sess.ShouldPreserveMonotonic())
	}
	sess.Close(ctx, nil)

	// 5. NoOp verdict opens protected session with monotonic & auto-preserve enabled.
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: basePlan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("noop session: %v", err)
	}
	if sess.Verdict() != WorkVerdictNoOp || !sess.ShouldPreserveMonotonic() || !sess.IsAutoPreserve() {
		t.Fatalf("unexpected noop state: verdict=%s mono=%v auto=%v",
			sess.Verdict(), sess.ShouldPreserveMonotonic(), sess.IsAutoPreserve())
	}
	sess.Close(ctx, nil)

	// 6. Tier0MetaOnly verdict (adds structured links without media changes).
	tier0Plan := basePlan
	tier0Plan.Links = []site.TextLink{{Label: "#标签", URL: "https://www.douyin.com/hashtag/123"}}
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: tier0Plan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("tier0 session: %v", err)
	}
	if sess.Verdict() != WorkVerdictTier0MetaOnly || !sess.ShouldPreserveMonotonic() {
		t.Fatalf("unexpected tier0 state: verdict=%s mono=%v", sess.Verdict(), sess.ShouldPreserveMonotonic())
	}
	sess.Close(ctx, nil)

	// 7. SafeUpgrade verdict (higher 4K resolution).
	upgradePlan := basePlan
	upgradePlan.Width = 2160
	upgradePlan.Height = 3840
	upgradePlan.QualityName = "4K"
	upgradePlan.VideoGear = "normal_2160_0"
	upgradePlan.Bitrate = 12_000_000
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: upgradePlan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("safe upgrade session: %v", err)
	}
	if sess.Verdict() != WorkVerdictSafeUpgrade || !sess.ShouldPreserveMonotonic() {
		t.Fatalf("unexpected safe upgrade state: verdict=%s mono=%v", sess.Verdict(), sess.ShouldPreserveMonotonic())
	}
	sess.Close(ctx, nil)

	// 8. SafeSuperset verdict (remote adds a new page while preserving all existing local pages in order).
	const supersetID = "7399000000000000109"
	superDir := filepath.Join(lib.CacheDir(), "douyin", site.DouyinAuthorDir(prev.Author.UID), "works", supersetID)
	imgA := makeSwapTestJPEG(t, 40, 40, color.RGBA{R: 100, G: 100, B: 100, A: 255})
	szA, shaA := writeSwapSessionTestFile(t, superDir, "images/01.jpg", imgA)
	superPrev, err := lib.SaveItem(superDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + supersetID,
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "单图原帖",
		Desc:                 "单图原帖",
		DynamicType:          "draw",
		TypeLabel:            "图文",
		URL:                  "https://www.douyin.com/note/" + supersetID,
		PubTs:                1764000200,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		AssetIDs:             []string{"img_sup_1"},
		Author:               prev.Author,
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: szA, SHA256: shaA, Width: 40, Height: 40}},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "img_sup_1", Image: "images/01.jpg", Width: 40, Height: 40}},
		DirectCached:         true,
	})
	if err != nil {
		t.Fatalf("SaveItem(superset seed): %v", err)
	}
	supersetPlan := WorkDownloadPlan{
		Site:       site.Douyin,
		ItemKey:    superPrev.ItemKey,
		Kind:       "dynamic",
		TargetID:   supersetID,
		Title:      "单图原帖",
		Desc:       "单图原帖",
		PubTs:      1764000200,
		AuthorUID:  prev.Author.UID,
		AuthorName: prev.Author.Name,
		AssetIDs:   []string{"img_sup_1", "img_sup_2"},
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "img_sup_1", Width: 40, Height: 40, ImageURLs: []string{"https://p3-sign.douyinpic.com/sup_1.jpeg"}},
			{Index: 2, Kind: "image", MediaID: "img_sup_2", Width: 40, Height: 40, ImageURLs: []string{"https://p3-sign.douyinpic.com/sup_2.jpeg"}},
		},
	}
	superTask := Task{Site: "douyin", Kind: "dynamic", Source: "auto", TargetID: supersetID, ItemKey: superPrev.ItemKey, ItemDir: superDir}
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &superTask, Plan: supersetPlan, Previous: superPrev, Exists: true, ItemDir: superDir, ItemKey: superPrev.ItemKey, RawID: supersetID,
	})
	if err != nil {
		t.Fatalf("safe superset session: %v", err)
	}
	if sess.Verdict() != WorkVerdictSafeSuperset || !sess.ShouldPreserveMonotonic() {
		t.Fatalf("unexpected safe superset state: verdict=%s mono=%v", sess.Verdict(), sess.ShouldPreserveMonotonic())
	}
	sess.Close(ctx, nil)
	if countSwapTempDirs(t, superDir) != 0 {
		t.Fatalf("superset session leaked stage dir")
	}

	// 9. SkipPreCheck hook (e.g., X/Weibo unavailable-origin monotonic protection) bypasses empty-remote degraded check.
	emptyRemotePlan := basePlan
	emptyRemotePlan.VideoURLs = nil
	emptyRemotePlan.OriginUnavailable = true
	sess, err = mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:     &task,
		Plan:     emptyRemotePlan,
		Previous: prev,
		Exists:   true,
		ItemDir:  itemDir,
		ItemKey:  prev.ItemKey,
		RawID:    awemeID,
		SkipPreCheck: func(_ library.ItemMetadata, p WorkDownloadPlan, mode string, force bool) bool {
			return mode == "" && !force && p.OriginUnavailable
		},
	})
	if err != nil {
		t.Fatalf("SkipPreCheck session: %v", err)
	}
	if !sess.SkippedPreCheck() || !sess.ShouldPreserveMonotonic() {
		t.Fatalf("expected SkippedPreCheck=true and monotonic=true, got skip=%v mono=%v",
			sess.SkippedPreCheck(), sess.ShouldPreserveMonotonic())
	}
	sess.Close(ctx, nil)
	if countSwapTempDirs(t, itemDir) != 0 {
		t.Fatalf("expected all stage dirs cleaned up, found %d", countSwapTempDirs(t, itemDir))
	}
}

func TestWorkSwapSessionStagingOwnershipAndCleanupOnError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp4Bytes := buildSynthProgressiveMP4Bytes(t)
	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(http.NotFound), 1)

	const awemeID = "7399000000000000102"
	prev, itemDir := seedProtectedDouyinVideoItem(t, lib, awemeID, mp4Bytes)
	origVideoDisk, err := os.ReadFile(filepath.Join(itemDir, "video.mp4"))
	if err != nil {
		t.Fatalf("ReadFile(v1 video): %v", err)
	}

	plan := WorkDownloadPlan{
		Site:        site.Douyin,
		ItemKey:     prev.ItemKey,
		Kind:        "video",
		TargetID:    awemeID,
		Title:       prev.Title,
		Desc:        prev.Desc,
		PubTs:       prev.PubTs,
		DurationSec: 10,
		AuthorUID:   prev.Author.UID,
		AuthorName:  prev.Author.Name,
		MediaID:     "vid_orig_001",
		AssetIDs:    []string{"vid_orig_001"},
		VideoURLs:   []string{"https://v26-web.douyinvod.com/video_4k.mp4"},
		Width:       2160,
		Height:      3840,
		QualityName: "4K",
		Bitrate:     12_000_000,
	}
	ownerTask := Task{
		Site:     "douyin",
		Kind:     "video",
		Source:   "manual",
		TargetID: awemeID,
		ItemKey:  prev.ItemKey,
		ItemDir:  itemDir,
		Attempts: []TaskAttempt{{File: "video.mp4", Attempt: 1, ErrorKind: "network"}},
	}

	sess, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:     &ownerTask,
		Plan:     plan,
		Previous: prev,
		Exists:   true,
		ItemDir:  itemDir,
		ItemKey:  prev.ItemKey,
		RawID:    awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession: %v", err)
	}
	stageDir := sess.WorkDir()
	if !isSwapStageDir(stageDir) {
		t.Fatalf("expected .trace-stage-* workDir, got %q", stageDir)
	}
	if !mgr.IsStageDirOwnedByTask(itemDir, stageDir) {
		t.Fatalf("expected active stage dir %q to be tracked as owned", stageDir)
	}
	workTask := sess.WorkTask()
	if workTask == &ownerTask || workTask.ProgressOwner != &ownerTask || workTask.ItemDir != stageDir {
		t.Fatalf("unexpected stage subtask wiring: owner=%p work=%p progressOwner=%p dir=%q",
			&ownerTask, workTask, workTask.ProgressOwner, workTask.ItemDir)
	}

	// Simulate in-flight download work + attempts + temp file inside stageDir.
	workTask.Attempts = append(workTask.Attempts, TaskAttempt{File: "video.mp4", Attempt: 2, ErrorKind: "network"})
	mgr.setFileProgress(workTask, "video", "video.mp4", "downloading", 128, 1024, 0)
	writeSwapSessionTestFile(t, stageDir, stagedRelPath("video.mp4"), []byte("partial-staged-payload"))

	partialCalled := false
	sess.SetPartialMetaBuilder(func(error) library.ItemMetadata {
		partialCalled = true
		return library.ItemMetadata{}
	})

	var runErr error = &site.Error{Site: site.Douyin, Kind: site.ErrKindNetwork, Message: "simulated mid-stage failure"}
	sess.Close(ctx, &runErr)
	// Calling Close a second time must be a safe no-op.
	sess.Close(ctx, &runErr)

	if partialCalled {
		t.Fatal("protected workSwapSession must never invoke partial-meta save on error")
	}
	if mgr.IsStageDirOwnedByTask(itemDir, stageDir) {
		t.Fatalf("stage dir %q still tracked active after Close", stageDir)
	}
	if _, statErr := os.Stat(stageDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected stage dir %q removed on error, statErr=%v", stageDir, statErr)
	}
	if len(ownerTask.Attempts) != 2 {
		t.Fatalf("len(ownerTask.Attempts) = %d, want 2 synced from stage subtask", len(ownerTask.Attempts))
	}
	foundLogicalVideo := false
	for _, f := range ownerTask.Files {
		if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) || isTempStagingPath(f.Path) {
			t.Fatalf("stage path leaked onto ownerTask.Files: %+v", f)
		}
		if f.Path == "video.mp4" {
			foundLogicalVideo = true
			if f.Status != "failed" || f.Error == "" {
				t.Fatalf("expected failed logical video progress on ownerTask, got %+v", f)
			}
		}
	}
	if !foundLogicalVideo {
		t.Fatalf("expected synced logical video.mp4 entry on ownerTask.Files, got %+v", ownerTask.Files)
	}

	// Verify V1 on disk and in library remains completely intact.
	afterVideoDisk, err := os.ReadFile(filepath.Join(itemDir, "video.mp4"))
	if err != nil {
		t.Fatalf("ReadFile(after error): %v", err)
	}
	if !bytes.Equal(origVideoDisk, afterVideoDisk) {
		t.Fatal("V1 video.mp4 bytes changed after failed staged swap")
	}
	afterMeta, ok, err := lib.GetItem(prev.ItemKey)
	if err != nil || !ok || afterMeta.Status != "complete" {
		t.Fatalf("V1 manifest corrupted after failed staged swap: ok=%v status=%q err=%v", ok, afterMeta.Status, err)
	}
}

func TestWorkSwapSessionUnprotectedPartialFailureSaveAndCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(http.NotFound), 1)

	const secUID = "MS4wLjABAAAA_SYNTHETIC_PARTIAL_TEST"
	const awemeID = "7399000000000000103"
	itemKey := library.CanonicalItemKey("douyin", "dynamic", awemeID)
	itemDir := filepath.Join(lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Seed an unprotected partial item carrying user recheck decisions (no valid media on disk).
	prevPartial, err := lib.SaveItem(itemDir, library.ItemMetadata{
		Version:                1,
		ID:                     "dynamic:" + awemeID,
		Site:                   "douyin",
		Kind:                   "dynamic",
		Status:                 "partial",
		Title:                  "未完成图文",
		URL:                    "https://www.douyin.com/note/" + awemeID,
		Author:                 library.ItemAuthor{Site: "douyin", UID: secUID, Name: "作者"},
		Missing:                []library.MissingRecord{{Item: "page_01", Reason: "网络中断"}},
		IgnoredMissing:         []library.MissingRecord{{Item: "music", Reason: "用户忽略配乐"}},
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: 2,
		QualityRecheckedAt:     "2026-12-01T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("SaveItem(seed partial): %v", err)
	}

	plan := WorkDownloadPlan{
		Site:      site.Douyin,
		ItemKey:   itemKey,
		Kind:      "dynamic",
		TargetID:  awemeID,
		Title:     "未完成图文",
		AuthorUID: secUID,
	}

	// 1. Failure before Commit persists partial manifest and preserves user recheck decisions.
	task := Task{Site: "douyin", Kind: "dynamic", Source: "manual", TargetID: awemeID, ItemDir: itemDir}
	sess, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: plan, Previous: prevPartial, Exists: true, ItemDir: itemDir, ItemKey: itemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(unprotected): %v", err)
	}
	if sess.HasProtectedLocal() || sess.WorkDir() != itemDir || sess.WorkTask() != &task || !sess.ExistsUnprotected() {
		t.Fatalf("unexpected unprotected session state: protected=%v workDir=%q existsUnprot=%v",
			sess.HasProtectedLocal(), sess.WorkDir(), sess.ExistsUnprotected())
	}
	sess.SetPartialMetaBuilder(func(runErr error) library.ItemMetadata {
		return library.ItemMetadata{
			Version: 1,
			ID:      "dynamic:" + awemeID,
			Site:    "douyin",
			Kind:    "dynamic",
			Status:  "partial",
			Title:   "部分保存标题",
			URL:     "https://www.douyin.com/note/" + awemeID,
			Author:  library.ItemAuthor{Site: "douyin", UID: secUID, Name: "作者"},
			Missing: []library.MissingRecord{{Item: "note", Reason: runErr.Error()}},
		}
	})
	var failErr error = &site.Error{Site: site.Douyin, Kind: site.ErrKindNetwork, Message: "网络断开"}
	sess.Close(ctx, &failErr)

	if task.ItemKey != itemKey {
		t.Fatalf("task.ItemKey = %q, want %q", task.ItemKey, itemKey)
	}
	savedPartial, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(partial): ok=%v err=%v", ok, err)
	}
	if savedPartial.Status != "partial" || savedPartial.Title != "部分保存标题" {
		t.Fatalf("unexpected saved partial meta: status=%q title=%q", savedPartial.Status, savedPartial.Title)
	}
	if !savedPartial.SkipAutoRecheck || savedPartial.SkipAutoRecheckVersion != 2 || len(savedPartial.IgnoredMissing) != 1 || savedPartial.QualityRecheckedAt != "2026-12-01T00:00:00Z" {
		t.Fatalf("user recheck decisions lost on partial save: %+v", savedPartial)
	}

	// 2. Commit succeeds before Close: Close must NOT overwrite complete item with partial meta.
	imgBytes := makeSwapTestJPEG(t, 64, 64, color.RGBA{R: 10, G: 120, B: 200, A: 255})
	sz, sha := writeSwapSessionTestFile(t, itemDir, "images/01.jpg", imgBytes)

	sess2, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: plan, Previous: savedPartial, Exists: true, ItemDir: itemDir, ItemKey: itemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(commit): %v", err)
	}
	partialInvoked := false
	sess2.SetPartialMetaBuilder(func(error) library.ItemMetadata {
		partialInvoked = true
		return library.ItemMetadata{Status: "partial"}
	})
	completeMeta := library.ItemMetadata{
		Version:   1,
		ID:        "dynamic:" + awemeID,
		Site:      "douyin",
		Kind:      "dynamic",
		Status:    "complete",
		Title:     "完整提交标题",
		URL:       "https://www.douyin.com/note/" + awemeID,
		Author:    library.ItemAuthor{Site: "douyin", UID: secUID, Name: "作者"},
		Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: sz, SHA256: sha, Width: 64, Height: 64}},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 64, Height: 64}},
	}
	if err := sess2.Commit(completeMeta); err != nil {
		t.Fatalf("Commit(unprotected): %v", err)
	}
	var noErr error
	sess2.Close(ctx, &noErr)
	if partialInvoked {
		t.Fatal("partial builder invoked after successful Commit")
	}
	savedComplete, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok || savedComplete.Status != "complete" || !savedComplete.SkipAutoRecheck {
		t.Fatalf("unexpected complete item after Commit: ok=%v status=%q skip=%v err=%v",
			ok, savedComplete.Status, savedComplete.SkipAutoRecheck, err)
	}
}

func TestWorkSwapSessionAtomicCommitTextOriginAndRecheckDecisions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp4V1 := buildSynthProgressiveMP4Bytes(t)
	mp4V2 := append(append([]byte(nil), mp4V1...), 0, 0, 0, 8, 'f', 'r', 'e', 'e')
	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(http.NotFound), 1)

	cfg := mgr.dlSettings
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	const awemeID = "7399000000000000104"
	prev, itemDir := seedProtectedDouyinVideoItem(t, lib, awemeID, mp4V1)
	// Attach recheck decisions, Links, and a valid Origin snapshot to V1.
	prev.IgnoredMissing = []library.MissingRecord{{Item: "cover", Reason: "用户已忽略封面"}}
	prev.SkipAutoRecheck = true
	prev.SkipAutoRecheckVersion = 3
	prev.QualityRecheckedAt = "2026-12-02T00:00:00Z"
	prev.Links = []library.ItemLink{{Label: "@本地引用", URL: "https://www.douyin.com/user/MS4wLjABAAAA_LOCAL"}}
	prev.Origin = &library.ItemOrigin{
		Site: "x",
		ID:   "90001",
		Text: "原博有效正文",
	}
	var err error
	prev, err = lib.SaveItem(itemDir, prev)
	if err != nil {
		t.Fatalf("SaveItem(enrich V1): %v", err)
	}

	// 1. Auto-mode SafeUpgrade: preserves monotonic text, valid Origin, links, and user recheck decisions across atomic swap.
	upgradePlan := WorkDownloadPlan{
		Site:        site.Douyin,
		ItemKey:     prev.ItemKey,
		Kind:        "video",
		TargetID:    awemeID,
		Title:       "", // empty remote title must preserve local monotonic title
		Desc:        "", // empty remote desc must preserve local monotonic desc
		PubTs:       prev.PubTs,
		DurationSec: 10,
		AuthorUID:   prev.Author.UID,
		AuthorName:  prev.Author.Name,
		MediaID:     "vid_orig_001",
		AssetIDs:    []string{"vid_orig_001"},
		VideoURLs:   []string{"https://v26-web.douyinvod.com/video_4k.mp4"},
		Width:       2160,
		Height:      3840,
		QualityName: "4K",
		Bitrate:     12_000_000,
	}
	task := Task{Site: "douyin", Kind: "video", Source: "auto", TargetID: awemeID, ItemKey: prev.ItemKey, ItemDir: itemDir}
	sess, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: upgradePlan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: prev.ItemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(upgrade): %v", err)
	}
	if got := sess.PreserveText(sess.Previous().Title, "", false); got != prev.Title {
		t.Fatalf("PreserveText = %q, want %q", got, prev.Title)
	}
	if got := sess.PreserveTextStripPlaceholder("douyin", awemeID, "抖音作品 "+awemeID, "", false); got != "" {
		t.Fatalf("PreserveTextStripPlaceholder failed to strip placeholder: got %q", got)
	}
	if orig, preserved := sess.PreserveOrigin(&library.ItemOrigin{Site: "x", ID: "90001", Unavailable: true}, 0); !preserved || orig == nil || orig.Unavailable || orig.Text != "原博有效正文" {
		t.Fatalf("PreserveOrigin failed to keep valid local origin: preserved=%v orig=%+v", preserved, orig)
	}
	if len(sess.PreviousLinks()) != 1 {
		t.Fatalf("expected PreviousLinks preserved in auto mode, got %+v", sess.PreviousLinks())
	}

	sz2, sha2 := writeSwapSessionTestFile(t, sess.WorkDir(), stagedRelPath("video.mp4"), mp4V2)
	v2Meta := prev
	v2Meta.Media = []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: sz2, SHA256: sha2, Width: 2160, Height: 3840, Duration: 10}}
	v2Meta.DouyinVideo = &library.DouyinVideoInfo{
		MediaID: "vid_orig_001", File: "video.mp4", Gear: "normal_2160_0", QualityName: "4K",
		Codec: "avc", Width: 2160, Height: 3840, FPS: 30, Bitrate: 12_000_000,
	}
	// Clear user decisions on the incoming struct to prove Commit restores them via preserveUserRecheckDecisions.
	v2Meta.IgnoredMissing = nil
	v2Meta.SkipAutoRecheck = false
	v2Meta.SkipAutoRecheckVersion = 0
	v2Meta.QualityRecheckedAt = ""

	if err := sess.Commit(v2Meta); err != nil {
		t.Fatalf("Commit(atomic upgrade): %v", err)
	}
	var noErr error
	sess.Close(ctx, &noErr)

	if countSwapTempDirs(t, itemDir) != 0 {
		t.Fatalf("temp dirs remained after atomic commit: %d", countSwapTempDirs(t, itemDir))
	}
	gotMeta, ok, err := lib.GetItem(prev.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(after upgrade): ok=%v err=%v", ok, err)
	}
	if gotMeta.DouyinVideo == nil || gotMeta.DouyinVideo.Width != 2160 {
		t.Fatalf("expected upgraded 4K video after atomic commit, got %+v", gotMeta.DouyinVideo)
	}
	if !gotMeta.SkipAutoRecheck || gotMeta.SkipAutoRecheckVersion != 3 || len(gotMeta.IgnoredMissing) != 1 || gotMeta.QualityRecheckedAt != "2026-12-02T00:00:00Z" {
		t.Fatalf("expected user recheck decisions preserved across atomic swap: %+v", gotMeta)
	}

	// 2. ConflictResolveKeepBoth archives V1 independently, swaps V2 into place, and clears V1 recheck decisions on V2.
	conflictPlan := upgradePlan
	conflictPlan.MediaID = "vid_v2_replaced"
	conflictPlan.AssetIDs = []string{"vid_v2_replaced"}
	conflictPlan.Title = "新版替换标题"
	kbTask := Task{
		Site: "douyin", Kind: "video", Source: "manual", TargetID: awemeID,
		ItemKey: gotMeta.ItemKey, ItemDir: itemDir, ConflictResolution: ConflictResolveKeepBoth,
	}
	sessKB, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &kbTask, Plan: conflictPlan, Previous: gotMeta, Exists: true, ItemDir: itemDir, ItemKey: gotMeta.ItemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(keep_both): %v", err)
	}
	if sessKB.PreviousLinks() != nil {
		t.Fatalf("expected nil PreviousLinks on conflict replacement, got %+v", sessKB.PreviousLinks())
	}
	if got := sessKB.PreserveText(gotMeta.Title, conflictPlan.Title, false); got != conflictPlan.Title {
		t.Fatalf("conflict replacement must adopt remote title, got %q", got)
	}
	szKB, shaKB := writeSwapSessionTestFile(t, sessKB.WorkDir(), stagedRelPath("video.mp4"), mp4V2)
	v2Replace := library.ItemMetadata{
		Version:              1,
		ID:                   "video:" + awemeID,
		Site:                 "douyin",
		Kind:                 "video",
		Status:               "complete",
		Title:                conflictPlan.Title,
		URL:                  gotMeta.URL,
		PubTs:                gotMeta.PubTs,
		Duration:             10,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		AssetIDs:             []string{"vid_v2_replaced"},
		Author:               gotMeta.Author,
		Media:                []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: szKB, SHA256: shaKB, Width: 2160, Height: 3840, Duration: 10}},
		DouyinVideo:          &library.DouyinVideoInfo{MediaID: "vid_v2_replaced", File: "video.mp4", QualityName: "4K", Width: 2160, Height: 3840},
		DirectCached:         true,
	}
	if err := sessKB.Commit(v2Replace); err != nil {
		t.Fatalf("Commit(keep_both): %v", err)
	}
	sessKB.Close(ctx, &noErr)

	replaced, ok, err := lib.GetItem(gotMeta.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(after keep_both): ok=%v err=%v", ok, err)
	}
	if replaced.Title != "新版替换标题" || replaced.SkipAutoRecheck || len(replaced.IgnoredMissing) != 0 {
		t.Fatalf("unexpected V2 after keep_both: title=%q skip=%v ignored=%+v",
			replaced.Title, replaced.SkipAutoRecheck, replaced.IgnoredMissing)
	}
	items, err := lib.ListItems(library.FeedFilter{})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	foundArchive := false
	for _, it := range items {
		if it.ArchivedOf == gotMeta.ItemKey {
			foundArchive = true
			break
		}
	}
	if !foundArchive {
		t.Fatalf("expected archived V1 snapshot with archivedOf=%q", gotMeta.ItemKey)
	}
}

func TestWorkSwapSessionPureDeletionSlotMappingAndFinalizeNotePages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(http.NotFound), 1)

	cfg := mgr.dlSettings
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	const secUID = "MS4wLjABAAAA_SYNTHETIC_PUREDEL_TEST"
	const awemeID = "7399000000000000105"
	itemKey := library.CanonicalItemKey("douyin", "dynamic", awemeID)
	itemDir := filepath.Join(lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)

	img1 := makeSwapTestJPEG(t, 40, 40, color.RGBA{R: 220, G: 20, B: 20, A: 255})
	img2 := makeSwapTestJPEG(t, 40, 40, color.RGBA{R: 20, G: 220, B: 20, A: 255})
	img3 := makeSwapTestJPEG(t, 40, 40, color.RGBA{R: 20, G: 20, B: 220, A: 255})
	sz1, sha1 := writeSwapSessionTestFile(t, itemDir, "images/01.jpg", img1)
	sz2, sha2 := writeSwapSessionTestFile(t, itemDir, "images/02.jpg", img2)
	sz3, sha3 := writeSwapSessionTestFile(t, itemDir, "images/03.jpg", img3)

	prev, err := lib.SaveItem(itemDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + awemeID,
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "三图原帖",
		Desc:                 "三图原帖正文",
		DynamicType:          "draw",
		TypeLabel:            "图文",
		URL:                  "https://www.douyin.com/note/" + awemeID,
		PubTs:                1764000100,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		AssetIDs:             []string{"img_id_1", "img_id_2", "img_id_3"},
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "作者"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: sz1, SHA256: sha1, Width: 40, Height: 40},
			{Role: "image", Path: "images/02.jpg", Bytes: sz2, SHA256: sha2, Width: 40, Height: 40},
			{Role: "image", Path: "images/03.jpg", Bytes: sz3, SHA256: sha3, Width: 40, Height: 40},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "img_id_1", Image: "images/01.jpg", Width: 40, Height: 40},
			{Index: 2, Kind: "image", MediaID: "img_id_2", Image: "images/02.jpg", Width: 40, Height: 40},
			{Index: 3, Kind: "image", MediaID: "img_id_3", Image: "images/03.jpg", Width: 40, Height: 40},
		},
		DirectCached: true,
	})
	if err != nil {
		t.Fatalf("SaveItem(3-page V1): %v", err)
	}

	// Author deleted page 2 (img_id_2), leaving img_id_1 and img_id_3 in order.
	plan := WorkDownloadPlan{
		Site:       site.Douyin,
		ItemKey:    itemKey,
		Kind:       "dynamic",
		TargetID:   awemeID,
		Title:      "三图原帖",
		Desc:       "三图原帖正文",
		PubTs:      1764000100,
		AuthorUID:  secUID,
		AuthorName: "作者",
		AssetIDs:   []string{"img_id_1", "img_id_3"},
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "img_id_1", Width: 40, Height: 40, ImageURLs: []string{"https://p3-sign.douyinpic.com/img_id_1.jpeg"}},
			{Index: 2, Kind: "image", MediaID: "img_id_3", Width: 40, Height: 40, ImageURLs: []string{"https://p3-sign.douyinpic.com/img_id_3.jpeg"}},
		},
	}

	task := Task{Site: "douyin", Kind: "dynamic", Source: "auto", TargetID: awemeID, ItemKey: itemKey, ItemDir: itemDir}
	sess, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &task, Plan: plan, Previous: prev, Exists: true, ItemDir: itemDir, ItemKey: itemKey, RawID: awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(pure deletion): %v", err)
	}
	var runErr error
	defer sess.Close(ctx, &runErr)

	if sess.Verdict() != WorkVerdictSafePureDeletion || !sess.IsPureDeletion() {
		t.Fatalf("expected WorkVerdictSafePureDeletion, got verdict=%s isPureDel=%v", sess.Verdict(), sess.IsPureDeletion())
	}

	slot0 := sess.ResolvePageSlot(0, plan.Pages[0])
	slot1 := sess.ResolvePageSlot(1, plan.Pages[1])
	if slot0.PageIdx != 1 || slot0.Prefix != "images/01" || !slot0.CanReuseLocal || slot0.ReusableLocal.MediaID != "img_id_1" {
		t.Fatalf("unexpected slot0 mapping: %+v", slot0)
	}
	if slot1.PageIdx != 3 || slot1.Prefix != "images/03" || !slot1.CanReuseLocal || slot1.ReusableLocal.MediaID != "img_id_3" {
		t.Fatalf("unexpected slot1 mapping (must pin to original local slot 3): %+v", slot1)
	}

	// Stage matched slots 1 & 3, then finalize note pages so unmatched author-deleted slot 2 is preserved.
	var mediaFiles []library.MediaFile
	var notePages []library.NotePageRecord
	for _, st := range []workPageSlot{slot0, slot1} {
		copied, cErr := copyLocalMediaToStageAs(sess.Previous(), st.ReusableLocal.Image, st.Prefix, "image", sess.WorkDir())
		if cErr != nil {
			t.Fatalf("copyLocalMediaToStageAs(%s): %v", st.Prefix, cErr)
		}
		mediaFiles = append(mediaFiles, *copied)
		notePages = append(notePages, library.NotePageRecord{
			Index: st.PageIdx, Kind: "image", MediaID: st.CleanMediaID, Image: copied.Path, Width: 40, Height: 40,
		})
	}

	mediaFiles, notePages = sess.FinalizeNotePages(mediaFiles, notePages, nil)
	if len(notePages) != 3 {
		t.Fatalf("expected 3 preserved NotePages after FinalizeNotePages, got %d: %+v", len(notePages), notePages)
	}
	if notePages[0].Index != 1 || notePages[1].Index != 2 || notePages[2].Index != 3 ||
		notePages[1].MediaID != "img_id_2" || notePages[1].Image != "images/02.jpg" {
		t.Fatalf("pure deletion failed to preserve deleted middle slot in order: %+v", notePages)
	}

	meta := prev
	meta.Media = mediaFiles
	meta.NotePages = notePages
	stampCacheStandardAndAssets(&meta, 0, 0, buildMergedAssetIDsFromPages(plan, notePages))
	if err := sess.Commit(meta); err != nil {
		t.Fatalf("Commit(pure deletion): %v", err)
	}

	saved, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(after pure deletion): ok=%v err=%v", ok, err)
	}
	if len(saved.NotePages) != 3 {
		t.Fatalf("expected 3 NotePages persisted, got %d", len(saved.NotePages))
	}
	got2, err := os.ReadFile(filepath.Join(itemDir, "images", "02.jpg"))
	if err != nil || !bytes.Equal(got2, img2) {
		t.Fatalf("author-deleted slot 02.jpg not preserved losslessly: err=%v len=%d", err, len(got2))
	}
}

func TestSharedEnqueueConsumePrepareAndResolveWorkItemDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mp4Bytes := buildSynthProgressiveMP4Bytes(t)
	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(http.NotFound), 1)
	// Stop the background dispatchLoop so direct helper calls (enqueueWorkPlan /
	// prepareWorkTaskPlan / consumeOrFetchWorkPlan) execute deterministically
	// without racing against live workers consuming m.initialPlans.
	mgr.Stop()

	planner := newFakeDouyinWorkPlanner()
	mgr.RegisterWorkPlanner(planner)

	const secUID = "MS4wLjABAAAA_SYNTHETIC_ENQUEUE_TEST"
	const awemeID = "7399000000000000106"
	itemKey := library.CanonicalItemKey("douyin", "video", awemeID)
	expectedDir := filepath.Join(lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)

	prePlan := WorkDownloadPlan{
		Site:           site.Douyin,
		Kind:           "video",
		TargetID:       awemeID,
		Title:          "预规划抖音视频",
		AuthorUID:      secUID,
		AuthorName:     "合成作者",
		VideoURLs:      []string{"https://v26-web.douyinvod.com/initial.mp4"},
		ForceOverwrite: true,
	}

	// 1. enqueueWorkPlan with pre-supplied Plan skips PlanWorkDownload, persists mode/force flags,
	//    and stores the initial plan for single consumption.
	enqCtx := WithConflictResolution(WithForceOverwrite(ctx), ConflictResolveUseRemote)
	task, err := mgr.enqueueWorkPlan(enqCtx, workEnqueueSpec{
		Site:             site.Douyin,
		AuthAction:       "download:douyin",
		RawTarget:        awemeID,
		Source:           "manual",
		Plan:             &prePlan,
		NoPlannerMessage: "抖音下载规划器尚未初始化",
		PrepareTask: func(_ context.Context, plan *WorkDownloadPlan, _ string, _ bool, source string) (Task, error) {
			return Task{
				Site:      string(site.Douyin),
				Kind:      "video",
				Source:    source,
				TargetID:  plan.TargetID,
				Title:     plan.Title,
				AuthorUID: plan.AuthorUID,
				ItemKey:   itemKey,
				ItemDir:   expectedDir,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("enqueueWorkPlan: %v", err)
	}
	if task.ConflictResolution != ConflictResolveUseRemote || !task.ForceOverwrite {
		t.Fatalf("expected mode=use_remote & forceOverwrite=true on enqueued task, got mode=%q force=%v",
			task.ConflictResolution, task.ForceOverwrite)
	}

	// 2. prepareWorkTaskPlan consumes the stored initial plan once and injects WithForceOverwrite onto ctx.
	var fetchCalls atomic.Int64
	planner.setPlan(awemeID, func(call int) (WorkDownloadPlan, error) {
		fetchCalls.Store(int64(call))
		return WorkDownloadPlan{
			Site:       site.Douyin,
			Kind:       "video",
			TargetID:   awemeID,
			Title:      "重新拉取的规划",
			AuthorUID:  secUID,
			AuthorName: "合成作者",
			VideoURLs:  []string{"https://v26-web.douyinvod.com/refetched.mp4"},
		}, nil
	})
	execTask := Task{TaskID: task.TaskID, Site: "douyin", Kind: "video", Source: "manual", TargetID: awemeID, ItemKey: itemKey}
	runCtx, consumed, _, err := mgr.prepareWorkTaskPlan(
		ctx,
		&execTask,
		douyinWorkPlanFetchSpec(execTask.TaskID, execTask.TargetID, execTask.Source),
		itemKey,
	)
	if err != nil {
		t.Fatalf("prepareWorkTaskPlan(first): %v", err)
	}
	if fetchCalls.Load() != 0 || consumed.Title != "预规划抖音视频" {
		t.Fatalf("expected consumed initial plan with 0 fetches, got calls=%d title=%q", fetchCalls.Load(), consumed.Title)
	}
	if execTask.ConflictResolution != ConflictResolveUseRemote || !execTask.ForceOverwrite || !ForceOverwriteFromContext(runCtx) {
		t.Fatalf("expected reconciled mode/force on task & ctx, got mode=%q force=%v ctxForce=%v",
			execTask.ConflictResolution, execTask.ForceOverwrite, ForceOverwriteFromContext(runCtx))
	}

	// 3. Second consumeOrFetchWorkPlan fetches fresh from planner because initial plan was deleted on first consume.
	refetched, _, err := mgr.consumeOrFetchWorkPlan(ctx, douyinWorkPlanFetchSpec(execTask.TaskID, execTask.TargetID, execTask.Source))
	if err != nil {
		t.Fatalf("consumeOrFetchWorkPlan(second): %v", err)
	}
	if fetchCalls.Load() != 1 || refetched.Title != "重新拉取的规划" || len(refetched.Transport.AllowedDomains) == 0 {
		t.Fatalf("expected 1 fresh fetch with default Douyin transport, got calls=%d title=%q domains=%d",
			fetchCalls.Load(), refetched.Title, len(refetched.Transport.AllowedDomains))
	}

	// 4. enqueueWorkPlan wraps planner unavailable error as ErrRemoteDegradedRefused when protected local cache exists.
	const protectedID = "7399000000000000107"
	protectedMeta, protectedDir := seedProtectedDouyinVideoItem(t, lib, protectedID, mp4Bytes)
	planner.setPlan(protectedID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "作品已删除"}
	})
	_, err = mgr.enqueueWorkPlan(ctx, workEnqueueSpec{
		Site:             site.Douyin,
		AuthAction:       "download:douyin",
		RawTarget:        protectedID,
		Source:           "auto",
		NoPlannerMessage: "抖音下载规划器尚未初始化",
		FallbackDegradedItemKey: func(rawTarget string) string {
			return "douyin:video:" + rawTarget
		},
		PrepareTask: func(_ context.Context, _ *WorkDownloadPlan, _ string, _ bool, _ string) (Task, error) {
			t.Fatal("PrepareTask must not be called when planner fails")
			return Task{}, nil
		},
	})
	if !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused when planner fails for protected local item, got %v", err)
	}

	// 5. resolveWorkItemDir keeps an already-cached item's directory in place even if defaultDir points elsewhere.
	altDefaultDir := filepath.Join(lib.CacheDir(), "douyin", "other_author", "works", protectedID)
	resolveTask := Task{Site: "douyin", Kind: "video", TargetID: protectedID}
	gotPrev, gotExists, gotDir, err := mgr.resolveWorkItemDir(&resolveTask, protectedMeta.ItemKey, altDefaultDir)
	if err != nil {
		t.Fatalf("resolveWorkItemDir: %v", err)
	}
	if !gotExists || gotPrev.ItemKey != protectedMeta.ItemKey || !strings.EqualFold(filepath.Clean(gotDir), filepath.Clean(protectedDir)) {
		t.Fatalf("resolveWorkItemDir moved existing item: exists=%v dir=%q want=%q", gotExists, gotDir, protectedDir)
	}
	if resolveTask.ItemKey != protectedMeta.ItemKey || !strings.EqualFold(filepath.Clean(resolveTask.ItemDir), filepath.Clean(protectedDir)) {
		t.Fatalf("resolveWorkItemDir did not stamp task: key=%q dir=%q", resolveTask.ItemKey, resolveTask.ItemDir)
	}
}

func TestWorkSwapSessionCloseErrorPropagation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(http.NotFound), 1)

	const awemeID = "7399000000000000108"
	// Point itemDir to a non-existent path inside a file so lib.SaveItem fails deterministically.
	if err := os.MkdirAll(lib.CacheDir(), 0o700); err != nil {
		t.Fatalf("MkdirAll(cache): %v", err)
	}
	blockerFile := filepath.Join(lib.CacheDir(), "blocker-file")
	if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(blocker): %v", err)
	}
	badItemDir := filepath.Join(blockerFile, "sub")

	sess, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:    &Task{Site: "douyin", Kind: "dynamic", TargetID: awemeID},
		Plan:    WorkDownloadPlan{Site: site.Douyin, Kind: "dynamic", TargetID: awemeID},
		Exists:  false,
		ItemDir: badItemDir,
		RawID:   awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession: %v", err)
	}
	sess.SetPartialMetaBuilder(func(error) library.ItemMetadata {
		return library.ItemMetadata{
			Version: 1,
			ID:      "dynamic:" + awemeID,
			Site:    "douyin",
			Kind:    "dynamic",
			Status:  "partial",
			Title:   "test",
			Author:  library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_SYNTH"},
		}
	})

	// Site-stop errors must NOT be overwritten by a secondary SaveItem failure.
	stopErr := error(&site.Error{Site: site.Douyin, Kind: site.ErrKindRateLimited, Message: "限流"})
	sess.Close(ctx, &stopErr)
	if !isSiteStopError(stopErr) {
		t.Fatalf("Close overwrote site-stop error with %v", stopErr)
	}

	// Verify canceled context also preserves the original error.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	sess2, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:    &Task{Site: "douyin", Kind: "dynamic", TargetID: awemeID},
		Plan:    WorkDownloadPlan{Site: site.Douyin, Kind: "dynamic", TargetID: awemeID},
		Exists:  false,
		ItemDir: badItemDir,
		RawID:   awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(2): %v", err)
	}
	sess2.SetPartialMetaBuilder(func(error) library.ItemMetadata {
		return library.ItemMetadata{Version: 1, ID: "dynamic:" + awemeID, Site: "douyin", Kind: "dynamic", Status: "partial"}
	})
	origNetErr := error(&site.Error{Site: site.Douyin, Kind: site.ErrKindNetwork, Message: "timeout"})
	netErr := origNetErr
	sess2.Close(canceledCtx, &netErr)
	if !errors.Is(netErr, origNetErr) || !site.IsKind(netErr, site.ErrKindNetwork) {
		t.Fatalf("Close with canceled ctx overwrote error: %v", netErr)
	}

	// Non-stop error with active ctx propagates the secondary SaveItem error.
	sess3, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:    &Task{Site: "douyin", Kind: "dynamic", TargetID: awemeID},
		Plan:    WorkDownloadPlan{Site: site.Douyin, Kind: "dynamic", TargetID: awemeID},
		Exists:  false,
		ItemDir: badItemDir,
		RawID:   awemeID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(3): %v", err)
	}
	sess3.SetPartialMetaBuilder(func(error) library.ItemMetadata {
		return library.ItemMetadata{Version: 1, ID: "dynamic:" + awemeID, Site: "douyin", Kind: "dynamic", Status: "partial"}
	})
	nonStopErr := error(&site.Error{Site: site.Douyin, Kind: site.ErrKindNetwork, Message: "transient"})
	sess3.Close(ctx, &nonStopErr)
	if site.IsKind(nonStopErr, site.ErrKindNetwork) {
		t.Fatalf("expected non-stop error with active ctx to surface SaveItem error, still got %v", nonStopErr)
	}

	// Sanity-check CheckProtectedPartialErrors helper.
	if err := (&workSwapSession{hasProtectedLocal: true, isConflict: true}).CheckProtectedPartialErrors([]string{"page 1 failed"}, "新版部分媒体下载失败"); !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("CheckProtectedPartialErrors = %v, want ErrRemoteDegradedRefused", err)
	}
	if err := (&workSwapSession{hasProtectedLocal: true, isConflict: false, forceOverwrite: false}).CheckProtectedPartialErrors([]string{"page 1 failed"}, "新版部分媒体下载失败"); err != nil {
		t.Fatalf("CheckProtectedPartialErrors in non-conflict auto mode = %v, want nil", err)
	}
}

func TestWorkSwapSessionXSharedEnqueueForwardDirAndLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	smallImg := makeSwapTestJPEG(t, 40, 40, color.RGBA{R: 180, G: 60, B: 60, A: 255})
	smallerImg := makeSwapTestJPEG(t, 20, 20, color.RGBA{R: 80, G: 80, B: 80, A: 255})
	largeImg := makeSwapTestJPEG(t, 120, 90, color.RGBA{R: 40, G: 160, B: 220, A: 255})

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/media/x_downgrade":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(smallerImg)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          ioNopCloserBytes(smallerImg),
			}, nil
		case "/media/x_upgrade":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(largeImg)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          ioNopCloserBytes(largeImg),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       ioNopCloserBytes([]byte("404")),
			}, nil
		}
	})

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.Stop()
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })

	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	const (
		authorUID    = "1000000000000000011"
		forwarderUID = "1000000000000000022"
		statusID     = "1899000000000000201"
	)
	itemKey := library.CanonicalItemKey(string(site.X), "dynamic", statusID)

	// Seed an existing forwarded X post with valid Origin + fromOrigin image.
	origDir, err := library.XPostDir(lib.CacheDir(), forwarderUID, statusID, true)
	if err != nil {
		t.Fatalf("XPostDir: %v", err)
	}
	szOrig, shaOrig := writeSwapSessionTestFile(t, origDir, "images/01.jpg", smallImg)
	seeded, err := lib.SaveItem(origDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + statusID,
		Site:                 string(site.X),
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "本地转发原帖",
		Desc:                 "本地转发原帖",
		Text:                 "本地转发原帖",
		DynamicType:          "forward",
		TypeLabel:            "引用帖子",
		URL:                  "https://x.com/i/web/status/" + statusID,
		PubTs:                1764100000,
		CacheStandardVersion: 2,
		AssetIDs:             []string{"x_img_1"},
		Author:               library.ItemAuthor{Site: string(site.X), UID: authorUID, Name: "原作者"},
		Via:                  &library.ItemVia{Reason: library.ViaForward, Site: string(site.X), UID: forwarderUID, Name: "转发者", DynamicID: statusID},
		Origin: &library.ItemOrigin{
			Site:   string(site.X),
			ID:     "1899000000000000100",
			Text:   "被引用原帖完整正文",
			Author: library.ItemAuthor{Site: string(site.X), UID: authorUID, Name: "原作者"},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", FromOrigin: true, Bytes: szOrig, SHA256: shaOrig, Width: 0, Height: 0},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "x_img_1", FromOrigin: true, Image: "images/01.jpg", Width: 0, Height: 0},
		},
		DirectCached: true,
	})
	if err != nil {
		t.Fatalf("SaveItem(X seed): %v", err)
	}

	// 1. EnqueueXWork with pre-supplied plan preserves existing forward dir & Via and consumes initial plan once.
	prePlan := WorkDownloadPlan{
		Site:       site.X,
		TargetID:   statusID,
		AuthorUID:  authorUID,
		AuthorName: "原作者",
		Title:      "本地转发原帖",
		Desc:       "本地转发原帖",
		PubTs:      1764100000,
	}
	enqTask, err := mgr.EnqueueXWork(ctx, XWorkEnqueueRequest{
		TargetID: statusID,
		Source:   "manual",
		Plan:     &prePlan,
	})
	if err != nil {
		t.Fatalf("EnqueueXWork: %v", err)
	}
	if !strings.EqualFold(filepath.Clean(enqTask.ItemDir), filepath.Clean(origDir)) {
		t.Fatalf("EnqueueXWork moved existing item dir: got %q want %q", enqTask.ItemDir, origDir)
	}
	if enqTask.Via == nil || enqTask.Via.UID != forwarderUID || enqTask.Via.Reason != library.ViaForward {
		t.Fatalf("EnqueueXWork lost existing forward Via: %+v", enqTask.Via)
	}

	// prepareWorkTaskPlan consumes initial plan with 0 planner calls, and resolveWorkItemDirWithForward preserves forward placement.
	planner.setWorkPlan(statusID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:       site.X,
			TargetID:   statusID,
			AuthorUID:  authorUID,
			AuthorName: "原作者",
			Title:      "刷新规划",
		}, nil
	})
	_, consumed, _, err := mgr.prepareWorkTaskPlan(ctx, &enqTask, xWorkPlanFetchSpec(enqTask.TaskID, enqTask.TargetID, enqTask.Source), itemKey)
	if err != nil {
		t.Fatalf("prepareWorkTaskPlan(X): %v", err)
	}
	if planner.callCount(statusID) != 0 || consumed.Title != "本地转发原帖" {
		t.Fatalf("expected consumed initial X plan with 0 fetches, calls=%d title=%q", planner.callCount(statusID), consumed.Title)
	}
	altDir, _ := library.XPostDir(lib.CacheDir(), authorUID, statusID, false)
	_, gotExists, gotDir, gotFwd, gotVia, err := mgr.resolveWorkItemDirWithForward(&enqTask, itemKey, altDir, false, nil)
	if err != nil || !gotExists || !gotFwd || gotVia == nil || gotVia.UID != forwarderUID || !strings.EqualFold(filepath.Clean(gotDir), filepath.Clean(origDir)) {
		t.Fatalf("resolveWorkItemDirWithForward(X) failed: exists=%v fwd=%v via=%+v dir=%q err=%v", gotExists, gotFwd, gotVia, gotDir, err)
	}

	// 2. Planner unavailable error wraps as ErrRemoteDegradedRefused for protected local X item.
	planner.setWorkPlan(statusID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{}, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "帖子已删除"}
	})
	if _, err := mgr.EnqueueXWork(ctx, XWorkEnqueueRequest{TargetID: statusID, Source: "auto"}); !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("EnqueueXWork(unavailable on protected) = %v, want ErrRemoteDegradedRefused", err)
	}

	// 3. Monotonic Origin protection through executeXPostTask + workSwapSession SkipPreCheck:
	//    remote Origin became Unavailable with 0 pages -> keeps local Origin + fromOrigin image + cleans stage dir.
	unavailOriginPlan := WorkDownloadPlan{
		Site:                    site.X,
		ItemKey:                 itemKey,
		Kind:                    "dynamic",
		TargetID:                statusID,
		AuthorUID:               authorUID,
		AuthorName:              "原作者",
		Title:                   "本地转发原帖",
		Desc:                    "本地转发原帖",
		PubTs:                   1764100000,
		IsQuote:                 true,
		OriginID:                "1899000000000000100",
		OriginUnavailable:       true,
		OriginUnavailableReason: "原帖已被删除",
		Transport:               site.XMediaTransport("Mozilla/5.0 Test", false),
	}
	execTask := Task{TaskID: "x-mono-origin", Site: string(site.X), Kind: "dynamic", Source: "auto", TargetID: statusID, ItemKey: itemKey, ItemDir: origDir}
	if err := mgr.executeXPostTask(ctx, &execTask, unavailOriginPlan, planner, statusID, seeded, true, origDir, true, seeded.Via); err != nil {
		t.Fatalf("executeXPostTask(origin unavailable): %v", err)
	}
	if countSwapTempDirs(t, origDir) != 0 {
		t.Fatalf("X swap leaked temp dirs: %d", countSwapTempDirs(t, origDir))
	}
	afterOrigin, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(after X origin unavailable): ok=%v err=%v", ok, err)
	}
	if afterOrigin.Origin == nil || afterOrigin.Origin.Unavailable || afterOrigin.Origin.Text != "被引用原帖完整正文" {
		t.Fatalf("X monotonic origin not preserved: %+v", afterOrigin.Origin)
	}
	if len(afterOrigin.NotePages) != 1 || afterOrigin.NotePages[0].Image != "images/01.jpg" {
		t.Fatalf("X fromOrigin page not preserved: %+v", afterOrigin.NotePages)
	}
	if len(afterOrigin.Media) != 1 || afterOrigin.Media[0].Width != 40 || afterOrigin.Media[0].Height != 40 {
		t.Fatalf("expected X DecodeLocalDims real 40x40 on preserved image, got %+v", afterOrigin.Media)
	}

	// 4. StageOrUpgradeImageSlot on X with DecodeLocalDims=true:
	//    (a) downgraded 20x20 remote image is discarded and local 40x40 V1 is kept with decoded dims;
	//    (b) higher-res 120x90 remote image upgrades cleanly.
	downgradePlan := WorkDownloadPlan{
		Site:       site.X,
		ItemKey:    itemKey,
		Kind:       "dynamic",
		TargetID:   statusID,
		AuthorUID:  authorUID,
		AuthorName: "原作者",
		Title:      "本地转发原帖",
		Desc:       "本地转发原帖",
		PubTs:      1764100000,
		AssetIDs:   []string{"x_img_1"},
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "x_img_1", Width: 120, Height: 90, ImageURLs: []string{"https://pbs.twimg.com/media/x_downgrade?format=jpg&name=orig"}},
		},
		Transport: site.XMediaTransport("Mozilla/5.0 Test", false),
	}
	sessDowngrade, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &execTask, Plan: downgradePlan, Previous: seeded, Exists: true, ItemDir: origDir, ItemKey: itemKey, RawID: statusID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(X downgrade guard): %v", err)
	}
	gotDowngraded, err := sessDowngrade.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
		Site:            site.X,
		Role:            "image",
		DstStem:         "images/01",
		CanReuseLocal:   true,
		AllowUpgrade:    true,
		LocalRel:        "images/01.jpg",
		CandidateURLs:   []string{"https://pbs.twimg.com/media/x_downgrade?format=jpg&name=orig"},
		PlannedW:        120,
		PlannedH:        90,
		Transport:       downgradePlan.Transport,
		UpgradeOpts:     XImageSlotUpgradeOptions(seeded.CacheStandardVersion, []string{"https://pbs.twimg.com/media/x_downgrade?format=jpg&name=orig"}, false),
		DecodeLocalDims: true,
	})
	if err != nil || gotDowngraded == nil || gotDowngraded.Width != 40 || gotDowngraded.Height != 40 || gotDowngraded.SHA256 != shaOrig {
		t.Fatalf("X downgrade guard failed to retain 40x40 V1: mf=%+v err=%v", gotDowngraded, err)
	}
	sessDowngrade.Close(ctx, nil)

	upgradePlan := downgradePlan
	upgradePlan.Pages[0].ImageURLs = []string{"https://pbs.twimg.com/media/x_upgrade?format=jpg&name=orig"}
	sessUpgrade, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &execTask, Plan: upgradePlan, Previous: seeded, Exists: true, ItemDir: origDir, ItemKey: itemKey, RawID: statusID,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(X upgrade): %v", err)
	}
	gotUpgraded, err := sessUpgrade.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
		Site:            site.X,
		Role:            "image",
		DstStem:         "images/01",
		CanReuseLocal:   true,
		AllowUpgrade:    true,
		LocalRel:        "images/01.jpg",
		CandidateURLs:   upgradePlan.Pages[0].ImageURLs,
		PlannedW:        120,
		PlannedH:        90,
		Transport:       upgradePlan.Transport,
		UpgradeOpts:     XImageSlotUpgradeOptions(seeded.CacheStandardVersion, upgradePlan.Pages[0].ImageURLs, false),
		DecodeLocalDims: true,
	})
	if err != nil || gotUpgraded == nil || gotUpgraded.Width != 120 || gotUpgraded.Height != 90 {
		t.Fatalf("X upgrade failed to accept 120x90 image: mf=%+v err=%v", gotUpgraded, err)
	}
	sessUpgrade.Close(ctx, nil)
	if countSwapTempDirs(t, origDir) != 0 {
		t.Fatalf("X temp dirs leaked after upgrade sessions: %d", countSwapTempDirs(t, origDir))
	}
}

func TestWorkSwapSessionWeiboSharedEnqueueImageGuardAndPureDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	img1V1 := makeSwapTestJPEG(t, 60, 60, color.RGBA{R: 200, G: 50, B: 50, A: 255})
	img2V1 := makeSwapTestJPEG(t, 60, 60, color.RGBA{R: 50, G: 200, B: 50, A: 255})
	img1Downgrade := makeSwapTestJPEG(t, 24, 24, color.RGBA{R: 120, G: 120, B: 120, A: 255})
	img1Upgrade := makeSwapTestJPEG(t, 160, 120, color.RGBA{R: 30, G: 120, B: 230, A: 255})
	img1NoWM := makeSwapTestJPEG(t, 160, 120, color.RGBA{R: 40, G: 140, B: 240, A: 255})
	editHistImg := makeSwapTestJPEG(t, 48, 48, color.RGBA{R: 190, G: 140, B: 30, A: 255})
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/large/wb_downgrade.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(img1Downgrade)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          ioNopCloserBytes(img1Downgrade),
			}, nil
		case "/large/wb_placeholder.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(placeholderGIF)),
				Header:        http.Header{"Content-Type": []string{"image/gif"}},
				Body:          ioNopCloserBytes(placeholderGIF),
			}, nil
		case "/large/wb_upgrade.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(img1Upgrade)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          ioNopCloserBytes(img1Upgrade),
			}, nil
		case "/oslarge/wb_upgrade.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(img1NoWM)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          ioNopCloserBytes(img1NoWM),
			}, nil
		case "/large/wb_edit_v1.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(editHistImg)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          ioNopCloserBytes(editHistImg),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       ioNopCloserBytes([]byte("404")),
			}, nil
		}
	})

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.Stop()
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })

	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	wbWorkPlanner, _ := mgr.getWorkPlanner(site.Weibo)

	const (
		authorUID    = "1000000011"
		forwarderUID = "1000000022"
		mid          = "5099880000000301"
	)
	itemKey := library.CanonicalItemKey(string(site.Weibo), "dynamic", mid)
	origDir, err := library.WeiboPostDir(lib.CacheDir(), forwarderUID, mid, true)
	if err != nil {
		t.Fatalf("WeiboPostDir: %v", err)
	}
	sz1, sha1 := writeSwapSessionTestFile(t, origDir, "images/01.jpg", img1V1)
	sz2, sha2 := writeSwapSessionTestFile(t, origDir, "images/02.jpg", img2V1)
	seeded, err := lib.SaveItem(origDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + mid,
		Site:                 string(site.Weibo),
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "微博转发双图原帖",
		Desc:                 "微博转发双图原帖",
		Text:                 "微博转发双图原帖",
		DynamicType:          "forward",
		TypeLabel:            "转发",
		URL:                  "https://weibo.com/detail/" + mid,
		PubTs:                1764200000,
		CacheStandardVersion: 2,
		AssetIDs:             []string{"wb_pic_1", "wb_pic_2"},
		Author:               library.ItemAuthor{Site: string(site.Weibo), UID: authorUID, Name: "原博主"},
		Via:                  &library.ItemVia{Reason: library.ViaForward, Site: string(site.Weibo), UID: forwarderUID, Name: "转发博主", DynamicID: mid},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: sz1, SHA256: sha1, Source: "https://wx1.sinaimg.cn/orj1080/wb_pic_1.jpg", Width: 60, Height: 60},
			{Role: "image", Path: "images/02.jpg", Bytes: sz2, SHA256: sha2, Source: "https://wx1.sinaimg.cn/large/wb_pic_2.jpg", Width: 60, Height: 60},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "wb_pic_1", Image: "images/01.jpg", Width: 60, Height: 60},
			{Index: 2, Kind: "image", MediaID: "wb_pic_2", Image: "images/02.jpg", Width: 60, Height: 60},
		},
		DirectCached: true,
	})
	if err != nil {
		t.Fatalf("SaveItem(Weibo seed): %v", err)
	}

	// 1. EnqueueWeiboWork + prepareWorkTaskPlan + resolveWorkItemDirWithForward preserve forward dir & Via.
	prePlan := WorkDownloadPlan{
		Site:       site.Weibo,
		TargetID:   mid,
		AuthorUID:  authorUID,
		AuthorName: "原博主",
		Title:      "微博转发双图原帖",
		Desc:       "微博转发双图原帖",
		PubTs:      1764200000,
	}
	enqTask, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{
		TargetID: mid,
		Source:   "manual",
		Plan:     &prePlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork: %v", err)
	}
	if !strings.EqualFold(filepath.Clean(enqTask.ItemDir), filepath.Clean(origDir)) || enqTask.Via == nil || enqTask.Via.UID != forwarderUID {
		t.Fatalf("EnqueueWeiboWork lost forward dir/Via: dir=%q via=%+v", enqTask.ItemDir, enqTask.Via)
	}
	_, consumed, _, err := mgr.prepareWorkTaskPlan(ctx, &enqTask, weiboWorkPlanFetchSpec(enqTask.TaskID, enqTask.TargetID, enqTask.Source), itemKey)
	if err != nil || consumed.Title != "微博转发双图原帖" {
		t.Fatalf("prepareWorkTaskPlan(Weibo): title=%q err=%v", consumed.Title, err)
	}
	altDir, _ := library.WeiboPostDir(lib.CacheDir(), authorUID, mid, false)
	_, gotExists, gotDir, gotFwd, gotVia, err := mgr.resolveWorkItemDirWithForward(&enqTask, itemKey, altDir, false, nil)
	if err != nil || !gotExists || !gotFwd || gotVia == nil || gotVia.UID != forwarderUID || !strings.EqualFold(filepath.Clean(gotDir), filepath.Clean(origDir)) {
		t.Fatalf("resolveWorkItemDirWithForward(Weibo) failed: exists=%v fwd=%v via=%+v dir=%q err=%v", gotExists, gotFwd, gotVia, gotDir, err)
	}

	// 2. StageOrUpgradeImageSlotDetailed via stageOrUpgradeWeiboPageImageSlot:
	//    (a) remote downgrade (24x24 < 60x60) -> retains local V1, FetchedFresh=true, FetchFailed=false (verified_ceiling);
	//    (b) remote placeholder GIF error -> retains local V1, FetchedFresh=true, FetchFailed=true (fetch_failed).
	wbTransport := site.WeiboMediaTransport("Mozilla/5.0 Test", false)
	baseWBPlan := WorkDownloadPlan{
		Site:       site.Weibo,
		ItemKey:    itemKey,
		Kind:       "dynamic",
		TargetID:   mid,
		AuthorUID:  authorUID,
		AuthorName: "原博主",
		Title:      "微博转发双图原帖",
		Desc:       "微博转发双图原帖",
		PubTs:      1764200000,
		AssetIDs:   []string{"wb_pic_1", "wb_pic_2"},
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "wb_pic_1", Width: 160, Height: 120, ImageURLs: []string{"https://wx1.sinaimg.cn/large/wb_downgrade.jpg"}},
			{Index: 2, Kind: "image", MediaID: "wb_pic_2", Width: 60, Height: 60, ImageURLs: []string{"https://wx1.sinaimg.cn/large/wb_pic_2.jpg"}},
		},
		Transport: wbTransport,
	}
	wbTask := Task{TaskID: "wb-guard", Site: string(site.Weibo), Kind: "dynamic", Source: "auto", TargetID: mid, ItemKey: itemKey, ItemDir: origDir}

	sessDeg, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &wbTask, Plan: baseWBPlan, Previous: seeded, Exists: true, ItemDir: origDir, ItemKey: itemKey, RawID: mid,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(Weibo downgrade): %v", err)
	}
	resDeg, err := mgr.stageOrUpgradeWeiboPageImageSlot(ctx, sessDeg, "images/01", seeded.NotePages[0], true, true, baseWBPlan.Pages[0], true, wbTransport, nil)
	if err != nil || resDeg.Media == nil || resDeg.Media.SHA256 != sha1 || !resDeg.FetchedFresh || resDeg.FetchFailed {
		t.Fatalf("Weibo downgrade guard unexpected result: res=%+v err=%v", resDeg, err)
	}
	_, _, reasonDeg, _, _ := resolveWeiboCheckedImageState(resDeg.FetchedFresh, resDeg.FetchFailed, true, 0, 0, "", "", 0, resDeg.Media.Width, resDeg.Media.Height, 160, 120, time.Now().UTC())
	if reasonDeg != library.WeiboCheckedReasonVerifiedCeiling {
		t.Fatalf("expected verified_ceiling after rejected downgrade, got %q", reasonDeg)
	}
	sessDeg.Close(ctx, nil)

	placeholderPlan := baseWBPlan
	placeholderPlan.Pages = []PlannedNotePage{
		{Index: 1, Kind: "image", MediaID: "wb_pic_1", Width: 160, Height: 120, ImageURLs: []string{"https://wx1.sinaimg.cn/large/wb_placeholder.jpg"}},
		baseWBPlan.Pages[1],
	}
	sessPH, err := mgr.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task: &wbTask, Plan: placeholderPlan, Previous: seeded, Exists: true, ItemDir: origDir, ItemKey: itemKey, RawID: mid,
	})
	if err != nil {
		t.Fatalf("beginWorkSwapSession(Weibo placeholder): %v", err)
	}
	resPH, err := mgr.stageOrUpgradeWeiboPageImageSlot(ctx, sessPH, "images/01", seeded.NotePages[0], true, true, placeholderPlan.Pages[0], true, wbTransport, nil)
	if err != nil || resPH.Media == nil || resPH.Media.SHA256 != sha1 || !resPH.FetchedFresh || !resPH.FetchFailed {
		t.Fatalf("Weibo placeholder fallback unexpected result: res=%+v err=%v", resPH, err)
	}
	_, _, reasonPH, _, retryPH := resolveWeiboCheckedImageState(resPH.FetchedFresh, resPH.FetchFailed, true, 0, 0, "", "", 0, resPH.Media.Width, resPH.Media.Height, 160, 120, time.Now().UTC())
	if reasonPH != library.WeiboCheckedReasonFetchFailed || retryPH != 1 {
		t.Fatalf("expected fetch_failed retry=1 after placeholder fallback, got reason=%q retry=%d", reasonPH, retryPH)
	}
	sessPH.Close(ctx, nil)

	// 3. Full executeWeiboPostTask through workSwapSession:
	//    author deleted page 2 (pure deletion) + upgraded page 1 (160x120) + NoWM /oslarge/ companion + EditHistory!
	pureDelUpgradePlan := WorkDownloadPlan{
		Site:       site.Weibo,
		ItemKey:    itemKey,
		Kind:       "dynamic",
		TargetID:   mid,
		AuthorUID:  authorUID,
		AuthorName: "原博主",
		Title:      "微博转发双图原帖",
		Desc:       "微博转发双图原帖",
		PubTs:      1764200000,
		EditCount:  1,
		AssetIDs:   []string{"wb_pic_1"},
		Pages: []PlannedNotePage{
			{
				Index:            1,
				Kind:             "image",
				MediaID:          "wb_pic_1",
				Width:            160,
				Height:           120,
				ImageURLs:        []string{"https://wx1.sinaimg.cn/large/wb_upgrade.jpg"},
				WatermarkFreeURL: "https://wx1.sinaimg.cn/oslarge/wb_upgrade.jpg",
			},
		},
		EditHistory: []PlannedEditRevision{
			{
				Version: 1,
				EditTs:  1764199000,
				Text:    "编辑前旧文案",
				Images: []PlannedEditImage{
					{PicID: "wb_edit_pic_1", Kind: "image", Width: 48, Height: 48, ImageURLs: []string{"https://wx1.sinaimg.cn/large/wb_edit_v1.jpg"}},
				},
			},
		},
		Transport: wbTransport,
	}
	if err := mgr.executeWeiboPostTask(ctx, &wbTask, pureDelUpgradePlan, wbWorkPlanner, "dynamic", mid, seeded, true, origDir, true, seeded.Via); err != nil {
		t.Fatalf("executeWeiboPostTask(pure deletion + upgrade + NoWM + EditHistory): %v", err)
	}
	if countSwapTempDirs(t, origDir) != 0 {
		t.Fatalf("Weibo swap leaked temp dirs: %d", countSwapTempDirs(t, origDir))
	}
	savedWB, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(after Weibo swap): ok=%v err=%v", ok, err)
	}
	if savedWB.Status != "complete" || savedWB.CacheStandardVersion != library.WeiboCacheStandardVersion || savedWB.WeiboNoWMState != library.WeiboNoWMStateChecked {
		t.Fatalf("unexpected Weibo standard/NoWM state: status=%q std=%d nowm=%q", savedWB.Status, savedWB.CacheStandardVersion, savedWB.WeiboNoWMState)
	}
	if len(savedWB.NotePages) != 2 {
		t.Fatalf("expected 2 NotePages (upgraded slot 1 + pure-deleted slot 2 preserved), got %d: %+v", len(savedWB.NotePages), savedWB.NotePages)
	}
	if savedWB.NotePages[0].Width != 160 || savedWB.NotePages[0].Height != 120 || savedWB.NotePages[0].NoWatermark == "" {
		t.Fatalf("page 1 upgrade + NoWM companion missing: %+v", savedWB.NotePages[0])
	}
	if savedWB.NotePages[1].MediaID != "wb_pic_2" || savedWB.NotePages[1].Image != "images/02.jpg" {
		t.Fatalf("pure-deleted page 2 not preserved: %+v", savedWB.NotePages[1])
	}
	if len(savedWB.EditHistory) != 1 || len(savedWB.EditHistory[0].MediaPaths) != 1 {
		t.Fatalf("Weibo EditHistory not materialized: %+v", savedWB.EditHistory)
	}
	gotDisk2, err := os.ReadFile(filepath.Join(origDir, "images", "02.jpg"))
	if err != nil || !bytes.Equal(gotDisk2, img2V1) {
		t.Fatalf("author-deleted Weibo images/02.jpg bytes corrupted: err=%v len=%d", err, len(gotDisk2))
	}
}

func TestWorkSwapSessionXAndWeiboSingleVideoLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	mp4HD := buildProgressiveMP4WithDims(t, 1280, 720)
	mp4SD := buildProgressiveMP4WithDims(t, 640, 360)
	coverImg := makeSwapTestJPEG(t, 80, 60, color.RGBA{R: 60, G: 130, B: 210, A: 255})
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/x_vid_sd.mp4", "/wb_vid_sd.mp4":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(mp4SD)),
				Header:        http.Header{"Content-Type": []string{"video/mp4"}},
				Body:          ioNopCloserBytes(mp4SD),
			}, nil
		case "/x_vid_hd.mp4", "/wb_vid_hd.mp4":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(mp4HD)),
				Header:        http.Header{"Content-Type": []string{"video/mp4"}},
				Body:          ioNopCloserBytes(mp4HD),
			}, nil
		case "/x_cover.jpg", "/large/wb_cover.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(coverImg)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          ioNopCloserBytes(coverImg),
			}, nil
		case "/large/wb_placeholder_cover.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(placeholderGIF)),
				Header:        http.Header{"Content-Type": []string{"image/gif"}},
				Body:          ioNopCloserBytes(placeholderGIF),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       ioNopCloserBytes([]byte("404")),
			}, nil
		}
	})

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.Stop()
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })

	xPlanner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(xPlanner)
	wbSitePlanner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(wbSitePlanner)
	wbPlanner, _ := mgr.getWorkPlanner(site.Weibo)

	// 1. X single video: unprotected HLS-only commits partial cleanly, and protected
	//    1280x720 V1 rejects a downgraded 640x360 stream claiming 1080p via post-download guard.
	const (
		xAuthorUID = "1000000000000000033"
		xHLSID     = "1899000000000000401"
		xVidID     = "1899000000000000402"
	)
	hlsKey := library.CanonicalItemKey(string(site.X), "dynamic", xHLSID)
	hlsDir, err := library.XPostDir(lib.CacheDir(), xAuthorUID, xHLSID, false)
	if err != nil {
		t.Fatalf("XPostDir(hls): %v", err)
	}
	if err := os.MkdirAll(hlsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(hls): %v", err)
	}
	hlsTask := Task{TaskID: "x-hls", Site: string(site.X), Kind: "dynamic", Source: "manual", TargetID: xHLSID, ItemKey: hlsKey, ItemDir: hlsDir}
	hlsPlan := WorkDownloadPlan{
		Site:       site.X,
		ItemKey:    hlsKey,
		Kind:       "dynamic",
		TargetID:   xHLSID,
		AuthorUID:  xAuthorUID,
		AuthorName: "作者",
		Title:      "仅分段流测试",
		Desc:       "仅分段流测试",
		HLSOnly:    true,
		VideoURLs:  []string{"https://video.twimg.com/ext_tw_video/1/pl/master.m3u8"},
		Transport:  site.XMediaTransport("Mozilla/5.0 Test", false),
	}
	if err := mgr.executeXSingleVideoTask(ctx, &hlsTask, hlsPlan, xPlanner, xHLSID, library.ItemMetadata{}, false, hlsDir, false, nil); err != nil {
		t.Fatalf("executeXSingleVideoTask(HLS-only): %v", err)
	}
	savedHLS, ok, err := lib.GetItem(hlsKey)
	if err != nil || !ok || savedHLS.Status != "partial" || len(savedHLS.Missing) == 0 || savedHLS.Missing[0].Reason != XHLSOnlyMissingReason {
		t.Fatalf("unexpected X HLS-only manifest: ok=%v status=%q missing=%+v err=%v", ok, savedHLS.Status, savedHLS.Missing, err)
	}

	xVidKey := library.CanonicalItemKey(string(site.X), "dynamic", xVidID)
	xVidDir, err := library.XPostDir(lib.CacheDir(), xAuthorUID, xVidID, false)
	if err != nil {
		t.Fatalf("XPostDir(vid): %v", err)
	}
	szXHD, shaXHD := writeSwapSessionTestFile(t, xVidDir, "video.mp4", mp4HD)
	szXCov, shaXCov := writeSwapSessionTestFile(t, xVidDir, "cover.jpg", coverImg)
	xSeeded, err := lib.SaveItem(xVidDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + xVidID,
		Site:                 string(site.X),
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "X 720P 视频",
		Desc:                 "X 720P 视频",
		Text:                 "X 720P 视频",
		DynamicType:          "video",
		TypeLabel:            "视频",
		URL:                  xFallbackCanonicalURL(xVidID),
		PubTs:                1764300000,
		Duration:             2,
		CacheStandardVersion: library.XCacheStandardVersion,
		AssetIDs:             []string{"x_vid_1"},
		Author:               library.ItemAuthor{Site: string(site.X), UID: xAuthorUID, Name: "作者"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Bytes: szXCov, SHA256: shaXCov, Width: 80, Height: 60},
			{Role: "video", Path: "video.mp4", Bytes: szXHD, SHA256: shaXHD, Width: 1280, Height: 720, Duration: 2},
		},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "x_vid_1", File: "video.mp4", QualityName: "720P", Codec: "avc", Width: 1280, Height: 720, Bitrate: 2_000_000,
		},
		DirectCached: true,
	})
	if err != nil {
		t.Fatalf("SaveItem(X video seed): %v", err)
	}
	xFake1080Plan := WorkDownloadPlan{
		Site:        site.X,
		ItemKey:     xVidKey,
		Kind:        "dynamic",
		TargetID:    xVidID,
		AuthorUID:   xAuthorUID,
		AuthorName:  "作者",
		Title:       "X 720P 视频",
		Desc:        "X 720P 视频",
		PubTs:       1764300000,
		DurationSec: 2,
		MediaID:     "x_vid_1",
		AssetIDs:    []string{"x_vid_1"},
		CoverURLs:   []string{"https://pbs.twimg.com/x_cover.jpg"},
		VideoURLs:   []string{"https://video.twimg.com/x_vid_sd.mp4"}, // actually 640x360 despite 1080P claim!
		QualityName: "1080P",
		Codec:       "avc",
		Width:       1920,
		Height:      1080,
		Bitrate:     4_000_000,
		Transport:   site.XMediaTransport("Mozilla/5.0 Test", false),
	}
	xVidTask := Task{TaskID: "x-vid-guard", Site: string(site.X), Kind: "dynamic", Source: "auto", TargetID: xVidID, ItemKey: xVidKey, ItemDir: xVidDir}
	if err := mgr.executeXSingleVideoTask(ctx, &xVidTask, xFake1080Plan, xPlanner, xVidID, xSeeded, true, xVidDir, false, nil); err != nil {
		t.Fatalf("executeXSingleVideoTask(downgrade guard): %v", err)
	}
	if countSwapTempDirs(t, xVidDir) != 0 {
		t.Fatalf("X single-video swap leaked temp dirs: %d", countSwapTempDirs(t, xVidDir))
	}
	afterXVid, ok, err := lib.GetItem(xVidKey)
	if err != nil || !ok || afterXVid.DouyinVideo == nil || afterXVid.DouyinVideo.Width != 1280 {
		t.Fatalf("X single-video post-download guard failed to retain 1280x720 V1: ok=%v dv=%+v err=%v", ok, afterXVid.DouyinVideo, err)
	}
	gotXDisk, err := os.ReadFile(filepath.Join(xVidDir, "video.mp4"))
	if err != nil || !bytes.Equal(gotXDisk, mp4HD) {
		t.Fatalf("X single-video V1 bytes replaced on downgrade: err=%v len=%d", err, len(gotXDisk))
	}

	// 2. Weibo single video: protected 1280x720 V1 with suspected placeholder cover +
	//    inflated 1080P claim serving 640x360 retains V1 video, stamps verified_ceiling,
	//    preserves suspected cover file alongside missing record when cover refetch returns placeholder,
	//    and leaves 0 temp dirs.
	const (
		wbAuthorUID = "1000000044"
		wbVidID     = "5099880000000403"
	)
	wbVidKey := library.CanonicalItemKey(string(site.Weibo), "dynamic", wbVidID)
	wbVidDir, err := library.WeiboPostDir(lib.CacheDir(), wbAuthorUID, wbVidID, false)
	if err != nil {
		t.Fatalf("WeiboPostDir(vid): %v", err)
	}
	szWBHD, shaWBHD := writeSwapSessionTestFile(t, wbVidDir, "video.mp4", mp4HD)
	szWBPH, shaWBPH := writeSwapSessionTestFile(t, wbVidDir, "cover.gif", placeholderGIF)
	wbSeeded, err := lib.SaveItem(wbVidDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + wbVidID,
		Site:                 string(site.Weibo),
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "微博 720P 视频",
		Desc:                 "微博 720P 视频",
		Text:                 "微博 720P 视频",
		DynamicType:          "video",
		TypeLabel:            "视频",
		URL:                  weiboFallbackCanonicalURL("dynamic", wbVidID),
		PubTs:                1764300100,
		Duration:             2,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		AssetIDs:             []string{"wb_vid_1"},
		Author:               library.ItemAuthor{Site: string(site.Weibo), UID: wbAuthorUID, Name: "博主"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.gif", Bytes: szWBPH, SHA256: shaWBPH, Source: "https://wx1.sinaimg.cn/large/wb_placeholder_cover.jpg", Width: 480, Height: 360},
			{Role: "video", Path: "video.mp4", Bytes: szWBHD, SHA256: shaWBHD, Width: 1280, Height: 720, Duration: 2},
		},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "wb_vid_1", File: "video.mp4", QualityName: "720P", Codec: "avc", Width: 1280, Height: 720, FPS: 30, Bitrate: 1_500_000,
		},
		DirectCached: true,
	})
	if err != nil {
		t.Fatalf("SaveItem(Weibo video seed): %v", err)
	}
	wbFake1080Plan := WorkDownloadPlan{
		Site:        site.Weibo,
		ItemKey:     wbVidKey,
		Kind:        "dynamic",
		TargetID:    wbVidID,
		AuthorUID:   wbAuthorUID,
		AuthorName:  "博主",
		Title:       "微博 720P 视频",
		Desc:        "微博 720P 视频",
		PubTs:       1764300100,
		DurationSec: 2,
		MediaID:     "wb_vid_1",
		AssetIDs:    []string{"wb_vid_1"},
		CoverURLs:   []string{"https://wx1.sinaimg.cn/large/wb_placeholder_cover.jpg"},
		VideoURLs:   []string{"https://f.video.weibocdn.com/wb_vid_sd.mp4"}, // actually 640x360!
		QualityName: "1080P",
		Codec:       "avc",
		Width:       1920,
		Height:      1080,
		FPS:         30,
		Bitrate:     4_000_000,
		Transport:   site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	}
	wbVidTask := Task{TaskID: "wb-vid-guard", Site: string(site.Weibo), Kind: "dynamic", Source: "auto", TargetID: wbVidID, ItemKey: wbVidKey, ItemDir: wbVidDir}
	if err := mgr.executeWeiboSingleVideoTask(ctx, &wbVidTask, wbFake1080Plan, wbPlanner, "dynamic", wbVidID, wbSeeded, true, wbVidDir, false, nil); err != nil {
		t.Fatalf("executeWeiboSingleVideoTask(downgrade guard): %v", err)
	}
	if countSwapTempDirs(t, wbVidDir) != 0 {
		t.Fatalf("Weibo single-video swap leaked temp dirs: %d", countSwapTempDirs(t, wbVidDir))
	}
	afterWBVid, ok, err := lib.GetItem(wbVidKey)
	if err != nil || !ok || afterWBVid.DouyinVideo == nil {
		t.Fatalf("GetItem(after Weibo video swap): ok=%v dv=%+v err=%v", ok, afterWBVid.DouyinVideo, err)
	}
	if afterWBVid.DouyinVideo.Width != 1280 || afterWBVid.DouyinVideo.CheckedReason != library.WeiboCheckedReasonVerifiedCeiling {
		t.Fatalf("Weibo single-video post-download guard failed: dv=%+v", afterWBVid.DouyinVideo)
	}
	if afterWBVid.Status != "partial" || len(afterWBVid.Missing) == 0 || !strings.Contains(afterWBVid.Missing[0].Reason, WeiboImageUnavailableReason) {
		t.Fatalf("expected suspected placeholder cover missing notice, got status=%q missing=%+v", afterWBVid.Status, afterWBVid.Missing)
	}
	gotWBDisk, err := os.ReadFile(filepath.Join(wbVidDir, "video.mp4"))
	if err != nil || !bytes.Equal(gotWBDisk, mp4HD) {
		t.Fatalf("Weibo single-video V1 bytes replaced on downgrade: err=%v len=%d", err, len(gotWBDisk))
	}
}

func ioNopCloserBytes(b []byte) *bytesReadCloser {
	return &bytesReadCloser{Reader: bytes.NewReader(b)}
}

type bytesReadCloser struct {
	*bytes.Reader
}

func (b *bytesReadCloser) Close() error { return nil }
