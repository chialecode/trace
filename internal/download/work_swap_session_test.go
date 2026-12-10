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
