package download

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func buildSyntheticProgressiveAudioMP4(t *testing.T) []byte {
	t.Helper()
	aM4S, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	outPath := filepath.Join(t.TempDir(), "audio.mp4")
	if _, err := DefragmentFMP4Bytes(aM4S, outPath); err != nil {
		t.Fatalf("DefragmentFMP4Bytes: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile audio.mp4: %v", err)
	}
	return raw
}

func TestCacheSingleMP4SlotSiteParityAndHooks(t *testing.T) {
	t.Parallel()
	videoMP4 := buildProgressiveMP4WithSpecs(t, 1280, 720, 30, 4096)
	audioMP4 := buildSyntheticProgressiveAudioMP4(t)

	var videoHits, audioHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/media/video.mp4", func(w http.ResponseWriter, r *http.Request) {
		videoHits.Add(1)
		http.ServeContent(w, r, "video.mp4", time.Unix(0, 0), bytes.NewReader(videoMP4))
	})
	mux.HandleFunc("/media/audio.mp4", func(w http.ResponseWriter, r *http.Request) {
		audioHits.Add(1)
		http.ServeContent(w, r, "audio.mp4", time.Unix(0, 0), bytes.NewReader(audioMP4))
	})
	mux.HandleFunc("/media/corrupt.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-an-mp4-container"))
	})
	mux.HandleFunc("/media/notfound.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	mgr, _, srv := setupDownloadEnv(t, mux, 1)
	ctx := context.Background()
	weiboTransport := site.WeiboMediaTransport("", true)
	xTransport := site.XMediaTransport("", true)
	douyinTransport := site.DouyinVODTransport("", true)

	t.Run("weibo_video_download_reuse_probe_and_error_reporting", func(t *testing.T) {
		videoHits.Store(0)
		itemDir := t.TempDir()
		tk := &Task{Site: string(site.Weibo), Kind: "dynamic", ItemDir: itemDir}
		mf, sum, err := mgr.cacheWeiboSingleMP4WithSummaryCore(
			ctx, tk, itemDir, library.ItemMetadata{}, false,
			"video", "video.mp4", []string{srv.URL + "/media/video.mp4"},
			2, 640, 360, weiboTransport, nil, false, false, SingleMP4Options{},
		)
		if err != nil {
			t.Fatalf("weibo video download: %v", err)
		}
		if mf.Role != "video" || mf.Path != "video.mp4" || mf.Width != 1280 || mf.Height != 720 || mf.Bytes != int64(len(videoMP4)) {
			t.Fatalf("unexpected weibo video MediaFile: %+v", mf)
		}
		if sum.Width != 1280 || sum.Height != 720 || sum.FileBytes <= 0 {
			t.Fatalf("unexpected weibo video summary: %+v", sum)
		}

		// Reuse existing valid local file must hit zero HTTP requests AND probe summary (Weibo hook).
		prev := library.ItemMetadata{ItemDir: itemDir, Media: []library.MediaFile{*mf}}
		reused, reusedSum, err := mgr.cacheWeiboSingleMP4WithSummaryCore(
			ctx, tk, itemDir, prev, true,
			"video", "video.mp4", []string{srv.URL + "/media/video.mp4"},
			2, 640, 360, weiboTransport, nil, false, false, SingleMP4Options{},
		)
		if err != nil {
			t.Fatalf("weibo video reuse: %v", err)
		}
		if videoHits.Load() != 1 {
			t.Fatalf("expected zero extra HTTP hits on reuse, got %d", videoHits.Load())
		}
		if reused.SHA256 != mf.SHA256 || reusedSum.Width != 1280 || reusedSum.Height != 720 {
			t.Fatalf("weibo reuse must probe summary: mf=%+v sum=%+v", reused, reusedSum)
		}

		// Download failure with markInterrupted=false records sanitized error via setFileError.
		errDir := t.TempDir()
		errTask := &Task{Site: string(site.Weibo), Kind: "dynamic", ItemDir: errDir}
		if _, _, err := mgr.cacheWeiboSingleMP4WithSummaryCore(
			ctx, errTask, errDir, library.ItemMetadata{}, false,
			"video", "video.mp4", []string{srv.URL + "/media/notfound.mp4"},
			2, 0, 0, weiboTransport, nil, false, false, SingleMP4Options{},
		); err == nil {
			t.Fatal("expected 404 download error")
		}
		if len(errTask.Files) == 0 || errTask.Files[0].Status != "failed" || errTask.Files[0].Error == "" {
			t.Fatalf("expected Weibo !markInterrupted to record non-empty per-file error, got %+v", errTask.Files)
		}

		// Corrupt MP4 validation failure removes staging file and records validation error.
		corruptDir := t.TempDir()
		corruptTask := &Task{Site: string(site.Weibo), Kind: "dynamic", ItemDir: corruptDir}
		if _, _, err := mgr.cacheWeiboSingleMP4WithSummaryCore(
			ctx, corruptTask, corruptDir, library.ItemMetadata{}, false,
			"video", "video.mp4", []string{srv.URL + "/media/corrupt.mp4"},
			2, 0, 0, weiboTransport, nil, false, false, SingleMP4Options{},
		); err == nil {
			t.Fatal("expected validation error on corrupt payload")
		}
		if _, statErr := os.Stat(filepath.Join(corruptDir, "video.mp4"+stageSuffix)); !os.IsNotExist(statErr) {
			t.Fatalf("corrupt staging file must be cleaned up, stat err=%v", statErr)
		}
		if len(corruptTask.Files) == 0 || corruptTask.Files[0].Status != "failed" || corruptTask.Files[0].Error == "" {
			t.Fatalf("expected Weibo validation failure to record error text, got %+v", corruptTask.Files)
		}
	})

	t.Run("weibo_audio_omits_dimensions_and_probes_on_reuse", func(t *testing.T) {
		audioHits.Store(0)
		itemDir := t.TempDir()
		tk := &Task{Site: string(site.Weibo), Kind: "dynamic", ItemDir: itemDir}
		mf, sum, err := mgr.cacheWeiboSingleAudioMP4(
			ctx, tk, itemDir, library.ItemMetadata{}, false,
			"audio.mp4", []string{srv.URL + "/media/audio.mp4"},
			1, weiboTransport, nil, false, SingleMP4Options{},
		)
		if err != nil {
			t.Fatalf("weibo audio download: %v", err)
		}
		if mf.Role != "audio" || mf.Path != "audio.mp4" || mf.Width != 0 || mf.Height != 0 || mf.Bytes != int64(len(audioMP4)) {
			t.Fatalf("unexpected weibo audio MediaFile: %+v", mf)
		}
		if sum.FileBytes <= 0 {
			t.Fatalf("expected non-empty audio summary: %+v", sum)
		}

		prev := library.ItemMetadata{ItemDir: itemDir, Media: []library.MediaFile{*mf}}
		reused, reusedSum, err := mgr.cacheWeiboSingleAudioMP4(
			ctx, tk, itemDir, prev, true,
			"audio.mp4", []string{srv.URL + "/media/audio.mp4"},
			1, weiboTransport, nil, false, SingleMP4Options{},
		)
		if err != nil {
			t.Fatalf("weibo audio reuse: %v", err)
		}
		if audioHits.Load() != 1 {
			t.Fatalf("expected 0 extra HTTP hits on audio reuse, got %d", audioHits.Load())
		}
		if reused.SHA256 != mf.SHA256 || reusedSum.FileBytes <= 0 {
			t.Fatalf("weibo audio reuse must probe summary: mf=%+v sum=%+v", reused, reusedSum)
		}
	})

	t.Run("x_gif_flag_swap_stage_mkdir_and_no_probe_reuse", func(t *testing.T) {
		videoHits.Store(0)
		itemDir := t.TempDir()
		tk := &Task{Site: string(site.X), Kind: "dynamic", ItemDir: itemDir}
		mf, _, err := mgr.cacheXSingleMP4Core(
			ctx, tk, itemDir, library.ItemMetadata{}, false,
			"video.mp4", []string{srv.URL + "/media/video.mp4"},
			2, 0, 0, true, xTransport, nil, false,
		)
		if err != nil {
			t.Fatalf("x gif mp4 download: %v", err)
		}
		if !mf.GIF || mf.Width != 1280 || mf.Height != 720 {
			t.Fatalf("expected X GIF flag and dimensions, got %+v", mf)
		}

		// Reuse sets GIF=true and skips disk probe (returns zero MuxTrackSummary).
		prevMF := *mf
		prevMF.GIF = false
		prev := library.ItemMetadata{ItemDir: itemDir, Media: []library.MediaFile{prevMF}}
		reused, reusedSum, err := mgr.cacheXSingleMP4Core(
			ctx, tk, itemDir, prev, true,
			"video.mp4", []string{srv.URL + "/media/video.mp4"},
			2, 0, 0, true, xTransport, nil, false,
		)
		if err != nil {
			t.Fatalf("x gif mp4 reuse: %v", err)
		}
		if videoHits.Load() != 1 || !reused.GIF || reusedSum.FileBytes != 0 {
			t.Fatalf("unexpected x reuse behavior: hits=%d mf=%+v sum=%+v", videoHits.Load(), reused, reusedSum)
		}

		// Inside a .trace-stage-* dir, SkipClaimInSwapStage creates nested subdirs without claimTaskFile.
		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"xslot01")
		testutil.NoError(t, os.MkdirAll(stageDir, 0o700))
		stageTask := &Task{Site: string(site.X), Kind: "dynamic", ItemDir: stageDir}
		stagedMF, _, err := mgr.cacheXSingleMP4Core(
			ctx, stageTask, stageDir, library.ItemMetadata{}, false,
			"images/02.mp4", []string{srv.URL + "/media/video.mp4"},
			2, 0, 0, false, xTransport, nil, false,
		)
		if err != nil {
			t.Fatalf("x swap-stage nested relPath download: %v", err)
		}
		if stagedMF.Path != "images/02.mp4" {
			t.Fatalf("expected logical path images/02.mp4, got %+v", stagedMF)
		}
		if _, statErr := os.Stat(filepath.Join(stageDir, stagedRelPath("images/02.mp4"))); statErr != nil {
			t.Fatalf("expected staged file on disk: %v", statErr)
		}

		// Download error with markInterrupted=false leaves Error empty (setFileProgress failed).
		errTask := &Task{Site: string(site.X), Kind: "dynamic", ItemDir: itemDir}
		if _, _, err := mgr.cacheXSingleMP4Core(
			ctx, errTask, itemDir, library.ItemMetadata{}, false,
			"missing.mp4", []string{srv.URL + "/media/notfound.mp4"},
			2, 0, 0, false, xTransport, nil, false,
		); err == nil {
			t.Fatal("expected 404 error")
		}
		var missingRow TaskFileProgress
		for _, f := range errTask.Files {
			if f.Path == "missing.mp4" {
				missingRow = f
			}
		}
		if missingRow.Status != "failed" || missingRow.Error != "" {
			t.Fatalf("expected X !markInterrupted failed row with empty Error, got %+v", missingRow)
		}
	})

	t.Run("douyin_custom_downloader_legacy_adopt_and_reset", func(t *testing.T) {
		videoHits.Store(0)
		itemDir := t.TempDir()
		tk := &Task{
			Site:    string(site.Douyin),
			Kind:    "video",
			ItemDir: itemDir,
			Files: []TaskFileProgress{
				{Role: "video", Path: "video.mp4", Status: "downloading", DownloadedBytes: 999, TotalBytes: 2000, Owned: true},
				{Role: "video", Path: "video.mp4.raw", Status: "waiting", Owned: true},
			},
		}
		// Place a partial legacy .raw.part so adoptLegacyStaging renames it to .stage.part before download.
		// Here we leave it absent to verify ResetIfNoStagingFile clears stale progress before downloading.
		mf, _, err := mgr.cacheDouyinSingleMP4Core(
			ctx, tk, itemDir, library.ItemMetadata{}, false,
			"video", "video.mp4", []string{srv.URL + "/media/video.mp4"},
			false, 2, 0, 0, douyinTransport, nil, nil, true,
		)
		if err != nil {
			t.Fatalf("douyin video download: %v", err)
		}
		if mf.Path != "video.mp4" || mf.Width != 1280 || mf.Height != 720 || mf.Bytes != int64(len(videoMP4)) {
			t.Fatalf("unexpected douyin MediaFile: %+v", mf)
		}

		// Reuse returns empty MuxTrackSummary and avoids network hit.
		prev := library.ItemMetadata{ItemDir: itemDir, Media: []library.MediaFile{*mf}}
		reused, reusedSum, err := mgr.cacheDouyinSingleMP4Core(
			ctx, tk, itemDir, prev, true,
			"video", "video.mp4", []string{srv.URL + "/media/video.mp4"},
			false, 2, 0, 0, douyinTransport, nil, nil, true,
		)
		if err != nil {
			t.Fatalf("douyin reuse: %v", err)
		}
		if videoHits.Load() != 1 || reused.SHA256 != mf.SHA256 || reusedSum.FileBytes != 0 {
			t.Fatalf("unexpected douyin reuse: hits=%d mf=%+v sum=%+v", videoHits.Load(), reused, reusedSum)
		}
	})
}

func TestWorkPlanBuildersAndConversions(t *testing.T) {
	t.Parallel()

	// buildSiteItemLinks: trims, skips blank entries, falls back to cloned prev.
	prevLinks := []library.ItemLink{{Label: "Prev", URL: "https://example.com/prev"}}
	gotFallback := buildSiteItemLinks([]site.TextLink{{Label: " ", URL: "https://example.com/x"}}, prevLinks)
	if !reflect.DeepEqual(gotFallback, prevLinks) {
		t.Fatalf("buildSiteItemLinks fallback = %+v, want %+v", gotFallback, prevLinks)
	}
	gotFallback[0].Label = "mutated"
	if prevLinks[0].Label != "Prev" {
		t.Fatal("buildSiteItemLinks fallback must clone prev slice")
	}
	gotNew := buildSiteItemLinks([]site.TextLink{{Label: " Doc ", URL: " https://example.com/doc "}}, prevLinks)
	wantNew := []library.ItemLink{{Label: "Doc", URL: "https://example.com/doc"}}
	if !reflect.DeepEqual(gotNew, wantNew) {
		t.Fatalf("buildSiteItemLinks = %+v, want %+v", gotNew, wantNew)
	}

	// buildSiteItemRichCard: clones prev on nil, returns nil on all-blank, trims fields.
	prevCard := &library.ItemRichCard{Kind: "article", Title: "Old"}
	clonedCard := buildSiteItemRichCard(nil, prevCard)
	if clonedCard == nil || clonedCard == prevCard || clonedCard.Title != "Old" {
		t.Fatalf("buildSiteItemRichCard nil fallback = %+v", clonedCard)
	}
	if blank := buildSiteItemRichCard(&site.RichCardSummary{Title: "   "}, prevCard); blank != nil {
		t.Fatalf("all-blank rich card must return nil, got %+v", blank)
	}
	trimmedCard := buildSiteItemRichCard(&site.RichCardSummary{Kind: " video ", Title: " Clip "}, nil)
	if trimmedCard == nil || trimmedCard.Kind != "video" || trimmedCard.Title != "Clip" {
		t.Fatalf("trimmed rich card mismatch: %+v", trimmedCard)
	}

	// PlannedNotePage.effectiveVideoDims: prefers VideoWidth/Height; live_photo never falls back to photo dims.
	if w, h := (PlannedNotePage{Kind: "live_photo", Width: 1000, Height: 2000}).effectiveVideoDims(); w != 0 || h != 0 {
		t.Fatalf("live_photo without VideoWidth/Height = (%d,%d), want (0,0)", w, h)
	}
	if w, h := (PlannedNotePage{Kind: "live_photo", Width: 1000, Height: 2000, VideoWidth: 720, VideoHeight: 1280}).effectiveVideoDims(); w != 720 || h != 1280 {
		t.Fatalf("live_photo with VideoWidth/Height = (%d,%d), want (720,1280)", w, h)
	}
	if w, h := (PlannedNotePage{Kind: "video", Width: 1920, Height: 1080}).effectiveVideoDims(); w != 1920 || h != 1080 {
		t.Fatalf("video page fallback dims = (%d,%d), want (1920,1080)", w, h)
	}

	// convertSiteDownloadPlan: preserves HLSOnly, HLSURLs, canonical URLs, and deep-copies nested fields.
	srcPlan := site.DownloadPlan{
		Site:     site.X,
		Kind:     "hls_only",
		TargetID: "1999999999",
		HLSURLs:  []string{"https://video.twimg.com/pl/master.m3u8"},
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "hls_only", HLSURLs: []string{"https://video.twimg.com/pl/p1.m3u8"}},
			{Index: 2, MediaRole: "animated_gif", VideoURLs: []string{"https://video.twimg.com/gif.mp4"}},
		},
		Card: &site.RichCardSummary{Kind: "card", Title: "T"},
	}
	conv := WorkDownloadPlanFromSite(srcPlan)
	if conv.Kind != "dynamic" || !conv.HLSOnly || conv.CanonicalURL != "https://x.com/i/web/status/1999999999" {
		t.Fatalf("unexpected converted X plan: kind=%q hlsOnly=%v url=%q", conv.Kind, conv.HLSOnly, conv.CanonicalURL)
	}
	if len(conv.HLSURLs) != 1 || conv.HLSURLs[0] != srcPlan.HLSURLs[0] {
		t.Fatalf("HLSURLs not preserved: %+v", conv.HLSURLs)
	}
	if len(conv.Pages) != 2 || !conv.Pages[0].HLSOnly || conv.Pages[0].Kind != "video" || conv.Pages[1].Kind != "gif" {
		t.Fatalf("unexpected converted pages: %+v", conv.Pages)
	}
	if conv.Card == srcPlan.Card || conv.Card == nil || conv.Card.Title != "T" {
		t.Fatalf("expected deep-copied Card, got %+v", conv.Card)
	}
}
