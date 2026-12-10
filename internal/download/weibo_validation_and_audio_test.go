package download

import (
	"bytes"
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

func buildSyntheticAudioOnlyMP4(t *testing.T, audioFrames int, mdatBeforeMoov bool) []byte {
	t.Helper()
	dir := t.TempDir()
	aBytes, err := BuildSyntheticAudioM4S(audioFrames)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	aPath := filepath.Join(dir, "a.m4s")
	if err := os.WriteFile(aPath, aBytes, 0o600); err != nil {
		t.Fatalf("write a.m4s: %v", err)
	}
	outPath := filepath.Join(dir, "audio.m4a")
	if _, err := DefragmentAudioM4SContext(context.Background(), aPath, outPath); err != nil {
		t.Fatalf("DefragmentAudioM4SContext: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile audio.m4a: %v", err)
	}
	if !mdatBeforeMoov {
		return raw
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile audio.m4a: %v", err)
	}
	origMoovSize := parsed.Moov.Size()
	oldMdatPayloadStart := int64(parsed.Ftyp.Size() + origMoovSize + parsed.Mdat.HeaderSize())
	newMdatPayloadStart := int64(parsed.Ftyp.Size() + parsed.Mdat.HeaderSize())
	delta := newMdatPayloadStart - oldMdatPayloadStart
	for _, trak := range parsed.Moov.Traks {
		stbl := trak.Mdia.Minf.Stbl
		if stbl.Stco != nil {
			for i := range stbl.Stco.ChunkOffset {
				stbl.Stco.ChunkOffset[i] = uint32(int64(stbl.Stco.ChunkOffset[i]) + delta)
			}
		}
		if stbl.Co64 != nil {
			for i := range stbl.Co64.ChunkOffset {
				stbl.Co64.ChunkOffset[i] = uint64(int64(stbl.Co64.ChunkOffset[i]) + delta)
			}
		}
	}
	var buf bytes.Buffer
	for _, box := range []mp4.Box{parsed.Ftyp, parsed.Mdat, parsed.Moov} {
		if err := box.Encode(&buf); err != nil {
			t.Fatalf("Encode box %s: %v", box.Type(), err)
		}
	}
	return buf.Bytes()
}

func buildProgressiveWithDurationAndOrder(t *testing.T, videoFrames, fps int, withAudio, mdatBeforeMoov bool) []byte {
	t.Helper()
	raw := buildProgressiveWithDuration(t, videoFrames, fps, withAudio, 0)
	if !mdatBeforeMoov {
		return raw
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	origMoovSize := parsed.Moov.Size()
	oldMdatStart := int64(parsed.Ftyp.Size() + origMoovSize + parsed.Mdat.HeaderSize())
	newMdatStart := int64(parsed.Ftyp.Size() + parsed.Mdat.HeaderSize())
	delta := newMdatStart - oldMdatStart
	for _, trak := range parsed.Moov.Traks {
		stbl := trak.Mdia.Minf.Stbl
		if stbl.Stco != nil {
			for i := range stbl.Stco.ChunkOffset {
				stbl.Stco.ChunkOffset[i] = uint32(int64(stbl.Stco.ChunkOffset[i]) + delta)
			}
		}
		if stbl.Co64 != nil {
			for i := range stbl.Co64.ChunkOffset {
				stbl.Co64.ChunkOffset[i] = uint64(int64(stbl.Co64.ChunkOffset[i]) + delta)
			}
		}
	}
	var buf bytes.Buffer
	for _, box := range []mp4.Box{parsed.Ftyp, parsed.Mdat, parsed.Moov} {
		if err := box.Encode(&buf); err != nil {
			t.Fatalf("Encode box %s: %v", box.Type(), err)
		}
	}
	return buf.Bytes()
}

func TestSingleMP4DurationCorroborationStrictGuards(t *testing.T) {
	t.Parallel()
	// 12.0s intact progressive MP4 (video + aligned audio) vs stale 15.0s site metadata (20% shorter).
	mp4Bytes := buildProgressiveWithDurationAndOrder(t, 360, 30, true, false)
	actualBytes := int64(len(mp4Bytes))
	actualBps := int64(math.Round(float64(actualBytes) * 8.0 / 12.0))

	dir := t.TempDir()
	pStrict := filepath.Join(dir, "strict.mp4")
	if err := os.WriteFile(pStrict, mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Default EnsureSingleMP4Context without corroboration MUST still reject 12.0s vs 15.0s.
	if _, err := EnsureSingleMP4Context(context.Background(), pStrict, 15.0); !IsSingleMP4ValidationError(err) {
		t.Fatalf("strict EnsureSingleMP4Context must still reject 12s vs 15s, got %v", err)
	}

	// 2. Corroborated with exact ExpectedSize + matching ExpectedBitrateBps succeeds (moov-first).
	sum, err := EnsureSingleMP4WithOptionsContext(context.Background(), pStrict, 15.0, SingleMP4Options{
		ExpectedSize:       actualBytes,
		ExpectedBitrateBps: actualBps,
	})
	if err != nil {
		t.Fatalf("corroborated EnsureSingleMP4WithOptionsContext failed: %v", err)
	}
	if math.Abs(sum.DurationSec-12.0) > 0.2 || !sum.MoovBeforeMdat {
		t.Fatalf("unexpected corroborated summary: %+v", sum)
	}

	// 3. Corroborated with mdat-before-moov also succeeds and relocates moov before mdat.
	relocBytes := buildProgressiveWithDurationAndOrder(t, 360, 30, true, true)
	relocSize := int64(len(relocBytes))
	relocBps := int64(math.Round(float64(relocSize) * 8.0 / 12.0))
	pReloc := filepath.Join(dir, "reloc.mp4")
	if err := os.WriteFile(pReloc, relocBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sumReloc, err := EnsureSingleMP4WithOptionsContext(context.Background(), pReloc, 15.0, SingleMP4Options{
		ExpectedSize:       relocSize,
		ExpectedBitrateBps: relocBps,
	})
	if err != nil || !sumReloc.MoovBeforeMdat {
		t.Fatalf("corroborated moov-reloc failed: sum=%+v err=%v", sumReloc, err)
	}

	// 4. Negative guards: ALL must reject!
	negCases := []struct {
		name        string
		expectedDur float64
		opts        SingleMP4Options
	}{
		{
			name:        "SizeOffByOne",
			expectedDur: 15.0,
			opts:        SingleMP4Options{ExpectedSize: actualBytes + 1, ExpectedBitrateBps: actualBps},
		},
		{
			name:        "MissingBitrate",
			expectedDur: 15.0,
			opts:        SingleMP4Options{ExpectedSize: actualBytes, ExpectedBitrateBps: 0},
		},
		{
			name:        "BitrateMatchesExpectedInsteadOfActual",
			expectedDur: 15.0,
			opts:        SingleMP4Options{ExpectedSize: actualBytes, ExpectedBitrateBps: int64(math.Round(float64(actualBytes) * 8.0 / 15.0))},
		},
		{
			name:        "ShortPreviewBelowHalfExpected",
			expectedDur: 30.0, // 12s < 50% of 30s -> trial preview guard MUST reject
			opts:        SingleMP4Options{ExpectedSize: actualBytes, ExpectedBitrateBps: actualBps},
		},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := EnsureSingleMP4WithOptionsContext(context.Background(), pStrict, tc.expectedDur, tc.opts); !IsSingleMP4ValidationError(err) {
				t.Fatalf("%s: expected SingleMP4ValidationError, got %v", tc.name, err)
			}
		})
	}

	// 5. Short stub (< 10s, e.g. 5.0s vs 9.0s: >2s diff, >=50% ratio, yet <10s) MUST be rejected even with exact size+bitrate.
	stubBytes := buildProgressiveWithDurationAndOrder(t, 150, 30, true, false) // 5.0s
	stubPath := filepath.Join(dir, "stub.mp4")
	if err := os.WriteFile(stubPath, stubBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	stubBps := int64(math.Round(float64(len(stubBytes)) * 8.0 / 5.0))
	if _, err := EnsureSingleMP4WithOptionsContext(context.Background(), stubPath, 9.0, SingleMP4Options{
		ExpectedSize:       int64(len(stubBytes)),
		ExpectedBitrateBps: stubBps,
	}); !IsSingleMP4ValidationError(err) {
		t.Fatalf("short 5s stub vs 9s must still be rejected by >=10s guard, got %v", err)
	}
}

func TestEnsureSingleAudioMP4ContextStrictValidationAndRelocation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// ~5.0s audio-only AAC MP4 (235 AAC frames @ 48kHz * 1024 samples/frame = 5.013s).
	audioMoovFirst := buildSyntheticAudioOnlyMP4(t, 235, false)
	audioMdatFirst := buildSyntheticAudioOnlyMP4(t, 235, true)

	pFirst := filepath.Join(dir, "audio_first.m4a")
	pReloc := filepath.Join(dir, "audio_reloc.m4a")
	if err := os.WriteFile(pFirst, audioMoovFirst, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pReloc, audioMdatFirst, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Strict EnsureSingleMP4Context MUST still reject audio-only MP4 ("MP4 缺少有效视频轨").
	if _, err := EnsureSingleMP4Context(context.Background(), pFirst, 5.0); !IsSingleMP4ValidationError(err) || !strings.Contains(err.Error(), "MP4 缺少有效视频轨") {
		t.Fatalf("EnsureSingleMP4Context must still reject audio-only MP4, got %v", err)
	}

	// 2. EnsureSingleAudioMP4Context accepts both moov-first and mdat-before-moov (relocating moov).
	sum1, err := EnsureSingleAudioMP4Context(context.Background(), pFirst, 5.0)
	if err != nil {
		t.Fatalf("EnsureSingleAudioMP4Context(moov-first): %v", err)
	}
	if !sum1.MoovBeforeMdat || sum1.AudioDurSec <= 4.5 || sum1.VideoDurSec != 0 || sum1.SHA256 == "" {
		t.Fatalf("unexpected audio summary: %+v", sum1)
	}

	sum2, err := EnsureSingleAudioMP4Context(context.Background(), pReloc, 5.0)
	if err != nil {
		t.Fatalf("EnsureSingleAudioMP4Context(mdat-first): %v", err)
	}
	if !sum2.MoovBeforeMdat || sum2.AudioDurSec <= 4.5 || sum2.VideoDurSec != 0 || sum2.SHA256 == "" {
		t.Fatalf("unexpected relocated audio summary: %+v", sum2)
	}

	// 3. Rejects an MP4 that contains a video track.
	vidBytes := buildProgressiveWithoutElst(t, true, false, 0)
	pVid := filepath.Join(dir, "has_video.mp4")
	if err := os.WriteFile(pVid, vidBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureSingleAudioMP4Context(context.Background(), pVid, 2.0); !IsSingleMP4ValidationError(err) {
		t.Fatalf("EnsureSingleAudioMP4Context must reject MP4 containing vide track, got %v", err)
	}

	// 4. Rejects bad duration mismatch without corroboration.
	if _, err := EnsureSingleAudioMP4Context(context.Background(), pFirst, 30.0); !IsSingleMP4ValidationError(err) {
		t.Fatalf("EnsureSingleAudioMP4Context must reject duration mismatch, got %v", err)
	}

	// 5. Rejects truncated audio MP4 (declared != fileSize).
	pTrunc := filepath.Join(dir, "trunc.m4a")
	if err := os.WriteFile(pTrunc, audioMoovFirst[:len(audioMoovFirst)-32], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureSingleAudioMP4Context(context.Background(), pTrunc, 5.0); !IsSingleMP4ValidationError(err) {
		t.Fatalf("EnsureSingleAudioMP4Context must reject truncated audio MP4, got %v", err)
	}
}

func TestWeiboDownloadFixesEndToEndManager(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	db, _, _, err := storage.OpenSQLite(filepath.Join(dir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	lib, err := library.Open(db, cacheDir)
	if err != nil {
		t.Fatal(err)
	}

	corroboratedMP4 := buildProgressiveWithDurationAndOrder(t, 360, 30, true, false) // 12.0s real vs 15s stale
	corroboratedSize := int64(len(corroboratedMP4))
	corroboratedBps := int64(math.Round(float64(corroboratedSize) * 8.0 / 12.0))

	audioMP4 := buildSyntheticAudioOnlyMP4(t, 235, false) // ~5.0s
	audioSize := int64(len(audioMP4))
	coverPNG := buildSynthPNG(t, 64, 64)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stale.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "stale.mp4", time.Time{}, bytes.NewReader(corroboratedMP4))
		case "/radio.mp4":
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(w, r, "radio.mp4", time.Time{}, bytes.NewReader(audioMP4))
		case "/cover.png":
			w.Header().Set("Content-Type", "image/png")
			http.ServeContent(w, r, "cover.png", time.Time{}, bytes.NewReader(coverPNG))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, err := NewManager(db, lib, nil, settings.Default(cacheDir).Download, nil)
	if err != nil {
		t.Fatal(err)
	}
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	transport := site.WeiboMediaTransport("", true)
	waitDone := func(taskID string) Task {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			tk, ok, err := mgr.GetTask(taskID)
			if err == nil && ok {
				switch tk.Status {
				case "completed", "partial", "failed", "canceled":
					return tk
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("task %s timed out", taskID)
		return Task{}
	}

	// Case 1: Stale metadata duration (15s) on intact 12s progressive MP4 corroborated by size+bitrate.
	stalePlan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5000000000009101",
		Kind:         "dynamic",
		TargetID:     "5000000000009101",
		Title:        "合成时标偏差视频",
		Desc:         "合成时标偏差视频正文",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		DurationSec:  15,
		Width:        640,
		Height:       360,
		FPS:          30,
		Codec:        "avc",
		QualityName:  "360P",
		Bitrate:      corroboratedBps,
		ExpectedSize: corroboratedSize,
		MediaID:      "2017607:syn_stale_01",
		AssetIDs:     []string{"2017607:syn_stale_01"},
		VideoURLs:    []string{srv.URL + "/stale.mp4"},
		CoverURLs:    []string{srv.URL + "/cover.png"},
		Transport:    transport,
	}
	tk1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: stalePlan.TargetID,
		Source:   "manual",
		Plan:     &stalePlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(stale): %v", err)
	}
	done1 := waitDone(tk1.TaskID)
	if done1.Status != "completed" {
		t.Fatalf("stale corroborated video status=%q err=%q, want completed", done1.Status, done1.ErrorMessage)
	}
	item1, ok, err := lib.GetItem(stalePlan.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(stale): ok=%v err=%v", ok, err)
	}
	if item1.Status != "complete" || item1.Duration != 12 {
		t.Fatalf("expected item1 complete with verified duration=12, got status=%q dur=%d", item1.Status, item1.Duration)
	}
	// Subsequent recheck with the same stale 15s remote metadata MUST be NoOp (no false duration conflict!).
	rep1 := EvaluateWorkPlan(item1, stalePlan, WorkEvalOptions{
		ItemKey:            item1.ItemKey,
		RawID:              item1.RawID,
		TrustManifestMedia: true,
		DownloadSettings:   settings.Default(cacheDir).Download,
	})
	if rep1.IsConflict() || rep1.IsDegraded() {
		t.Fatalf("recheck of corroborated video must not raise conflict/degraded, got verdict=%v conflict=%+v", rep1.Verdict, rep1.Conflict)
	}

	// Case 2: Audio-only 1034: AAC MP4 upgrading a previously-partial item (with stale video.mp4 missing).
	audioKey := "weibo:dynamic:5000000000009102"
	audioDir, err := library.WeiboPostDir(cacheDir, "1000000002", "5000000000009102", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(audioDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.SaveItemMetadataOnly(audioDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:5000000000009102",
		Site:        "weibo",
		Kind:        "dynamic",
		Status:      "partial",
		Title:       "合成电台音频",
		Desc:        "合成电台音频正文",
		DynamicType: "video",
		Duration:    5,
		Author:      library.ItemAuthor{Site: "weibo", UID: "1000000002", Name: "合成电台"},
		Missing:     []library.MissingRecord{{Item: "video.mp4", Reason: "视频尚未完成 (schema_changed)"}},
	}); err != nil {
		t.Fatal(err)
	}

	audioPlan := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      audioKey,
		Kind:         "dynamic",
		TargetID:     "5000000000009102",
		Title:        "合成电台音频",
		Desc:         "合成电台音频正文",
		AuthorUID:    "1000000002",
		AuthorName:   "合成电台",
		DurationSec:  5,
		Codec:        "aac",
		QualityName:  "音频",
		ExpectedSize: audioSize,
		AudioOnly:    true,
		AudioURLs:    []string{srv.URL + "/radio.mp4"},
		CoverURLs:    []string{srv.URL + "/cover.png"},
		MediaID:      "1034:syn_audio_01",
		AssetIDs:     []string{"1034:syn_audio_01"},
		Transport:    transport,
	}
	tk2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: audioPlan.TargetID,
		Source:   "manual",
		Plan:     &audioPlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(audio): %v", err)
	}
	done2 := waitDone(tk2.TaskID)
	if done2.Status != "completed" {
		t.Fatalf("audio-only task status=%q err=%q, want completed", done2.Status, done2.ErrorMessage)
	}
	item2, ok, err := lib.GetItem(audioKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(audio): ok=%v err=%v", ok, err)
	}
	if item2.Status != "complete" || len(item2.Missing) != 0 || item2.DouyinVideo != nil {
		t.Fatalf("unexpected audio item state: status=%q missing=%+v dv=%+v", item2.Status, item2.Missing, item2.DouyinVideo)
	}
	if item2.Music == nil || item2.Music.File != "audio.m4a" || item2.Duration != 5 {
		t.Fatalf("expected Music.File=audio.m4a dur=5, got music=%+v dur=%d", item2.Music, item2.Duration)
	}
	if _, err := os.Stat(filepath.Join(item2.ItemDir, "audio.m4a")); err != nil {
		t.Fatalf("audio.m4a missing on disk: %v", err)
	}
	// Subsequent recheck MUST converge to NoOp (no video quality-upgrade loop!).
	rep2 := EvaluateWorkPlan(item2, audioPlan, WorkEvalOptions{
		ItemKey:            item2.ItemKey,
		RawID:              item2.RawID,
		TrustManifestMedia: true,
		DownloadSettings:   settings.Default(cacheDir).Download,
	})
	if rep2.Verdict != WorkVerdictNoOp {
		t.Fatalf("recheck of audio-only item must be NoOp, got verdict=%v reasons=%v conflict=%+v", rep2.Verdict, rep2.SafeWorkReasons, rep2.Conflict)
	}

	// Case 3: Legacy off-allowlist external video post previously partial with cover.png + blocked video.mp4.
	extKey := "weibo:dynamic:5000000000009103"
	extDir, err := library.WeiboPostDir(cacheDir, "1000000003", "5000000000009103", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "cover.png"), coverPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.SaveItem(extDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:5000000000009103",
		Site:        "weibo",
		Kind:        "dynamic",
		Status:      "partial",
		Title:       "早期外链视频分享",
		Desc:        "早期外链视频分享",
		DynamicType: "video",
		Duration:    135,
		Author:      library.ItemAuthor{Site: "weibo", UID: "1000000003", Name: "合成博主"},
		Media:       []library.MediaFile{{Role: "cover", Path: "cover.png", Source: srv.URL + "/cover.png"}},
		Missing:     []library.MissingRecord{{Item: "video.mp4", Reason: "视频尚未完成 (blocked)"}},
	}); err != nil {
		t.Fatal(err)
	}

	extPlan := WorkDownloadPlan{
		Site:       site.Weibo,
		ItemKey:    extKey,
		Kind:       "dynamic",
		TargetID:   "5000000000009103",
		Title:      "早期外链视频分享",
		Desc:       "早期外链视频分享",
		AuthorUID:  "1000000003",
		AuthorName: "合成博主",
		Card: &site.RichCardSummary{
			Kind:  "webpage",
			Label: "外部视频链接",
			Title: "合成外部视频标题",
			URL:   "http://video.sina.com.cn/v/b/synthetic_legacy.html",
		},
		CoverURLs: []string{srv.URL + "/cover.png"},
		Transport: transport,
	}
	tk3, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: extPlan.TargetID,
		Source:   "queue",
		Plan:     &extPlan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(ext): %v", err)
	}
	done3 := waitDone(tk3.TaskID)
	if done3.Status != "completed" {
		t.Fatalf("legacy external card task status=%q err=%q, want completed", done3.Status, done3.ErrorMessage)
	}
	item3, ok, err := lib.GetItem(extKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(ext): ok=%v err=%v", ok, err)
	}
	if item3.Status != "complete" || len(item3.Missing) != 0 || item3.Duration != 0 || item3.DynamicType != "word" {
		t.Fatalf("unexpected resolved external card item: status=%q missing=%+v dur=%d dyn=%q", item3.Status, item3.Missing, item3.Duration, item3.DynamicType)
	}
	if item3.Card == nil || item3.Card.Kind != "webpage" || item3.Card.Label != "外部视频链接" {
		t.Fatalf("expected honest external video RichCard, got %+v", item3.Card)
	}
	if !mediaIsValid(item3, "cover.png") {
		t.Fatalf("expected allowlisted cover.png preserved on item3, media=%+v", item3.Media)
	}
}

func TestEvaluateWorkPlanStandaloneWeiboAudioOnlyVsVideoKind(t *testing.T) {
	t.Parallel()
	audioPlan := WorkDownloadPlan{
		Site:        site.Weibo,
		Kind:        "video",
		ItemKey:     "weibo:video:1034_syn_audio_eval",
		TargetID:    "1034:syn_audio_eval",
		MediaID:     "1034:syn_audio_eval",
		DurationSec: 70,
		AudioOnly:   true,
		AudioURLs:   []string{"https://us.sinaimg.cn/syn_audio_eval.mp4"},
		Title:       "合成电台纯音频",
		Desc:        "合成电台纯音频",
	}

	// 1. Partial or cover-only standalone weibo:video:1034_* (DouyinVideo=nil, Music=nil)
	// must NOT raise a false "视频与图文互换" conflict against planIsSingleAudio.
	for _, status := range []string{"partial", "complete"} {
		localEmptyVideoKind := library.ItemMetadata{
			Version:  1,
			ID:       "video:1034_syn_audio_eval",
			ItemKey:  audioPlan.ItemKey,
			RawID:    "1034_syn_audio_eval",
			Site:     "weibo",
			Kind:     "video",
			Status:   status,
			Title:    "合成电台纯音频",
			Desc:     "合成电台纯音频",
			Duration: 70,
			AssetIDs: []string{"1034:syn_audio_eval"},
			Media:    []library.MediaFile{{Role: "cover", Path: "cover.jpg", Bytes: 1024}},
			Missing:  []library.MissingRecord{{Item: "video.mp4", Reason: "MP4 缺少有效视频轨"}},
		}
		rep := EvaluateWorkPlan(localEmptyVideoKind, audioPlan, WorkEvalOptions{
			ItemKey:            audioPlan.ItemKey,
			RawID:              audioPlan.TargetID,
			TrustManifestMedia: true,
		})
		if rep.IsConflict() {
			t.Fatalf("status=%q partial/cover-only standalone 1034 audio item must NOT conflict: %+v", status, rep.Conflict)
		}
		if rep.Verdict != WorkVerdictSafeUpgrade && rep.Verdict != WorkVerdictSafeSuperset {
			t.Fatalf("status=%q expected safe upgrade/superset for standalone audio recovery, got %s", status, rep.Verdict)
		}
	}

	// 2. Real cached video (DouyinVideo.File != "" or Role=="video") MUST STILL conflict
	// if remote changes to audio-only, protecting real cached videos from silent replacement.
	localRealVideo := library.ItemMetadata{
		Version:     1,
		ID:          "video:1034_syn_audio_eval",
		ItemKey:     audioPlan.ItemKey,
		RawID:       "1034_syn_audio_eval",
		Site:        "weibo",
		Kind:        "video",
		Status:      "complete",
		Title:       "合成电台纯音频",
		Desc:        "合成电台纯音频",
		Duration:    70,
		AssetIDs:    []string{"1034:syn_audio_eval"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 1280, Height: 720},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: 5000000, Duration: 70}},
	}
	repConflict := EvaluateWorkPlan(localRealVideo, audioPlan, WorkEvalOptions{
		ItemKey:            audioPlan.ItemKey,
		RawID:              audioPlan.TargetID,
		TrustManifestMedia: true,
	})
	if !repConflict.IsConflict() || repConflict.Conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("real cached video vs audio-only plan MUST trigger ConflictReasonMedia, got verdict=%s conflict=%+v", repConflict.Verdict, repConflict.Conflict)
	}
}
