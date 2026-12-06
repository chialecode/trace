package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/subscription"
)

func localImportTestBackend(t *testing.T, optsOverride func(*Options)) (*Backend, *atomic.Int32) {
	t.Helper()
	var httpCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	root := t.TempDir()
	loc := appdirs.Locations{
		Channel:         "dev",
		Mode:            "dev",
		AppName:         "trace-dev",
		DisplayName:     "TRACE Dev",
		DataDir:         filepath.Join(root, "data"),
		DefaultCacheDir: filepath.Join(root, "cache"),
		CredentialsDir:  filepath.Join(root, "data", "credentials"),
		LogsDir:         filepath.Join(root, "data", "logs"),
		LockFile:        filepath.Join(root, "data", "app.lock"),
	}
	opts := Options{
		Locations: loc,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:      srv.URL,
				PassportBase: srv.URL,
				WWWBase:      srv.URL,
				SpaceBase:    srv.URL,
				DynamicBase:  srv.URL,
				LiveAPIBase:  srv.URL,
				LiveWebBase:  srv.URL,
			},
			AllowLocalhost: true,
			PacingInterval: time.Millisecond,
		},
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	}
	if optsOverride != nil {
		optsOverride(&opts)
	}
	b, err := NewBackend(opts)
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, &httpCalls
}

func buildSyntheticLocalMP4(t *testing.T, frames int, withAudio bool, mdatBeforeMoov bool) []byte {
	t.Helper()
	dir := t.TempDir()
	vBytes, err := download.BuildSyntheticVideoM4S(frames, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	vPath := filepath.Join(dir, "v.m4s")
	if err := os.WriteFile(vPath, vBytes, 0o600); err != nil {
		t.Fatalf("write v.m4s: %v", err)
	}
	aPath := ""
	if withAudio {
		audioFrames := int(float64(frames)/30.0*48000.0/1024.0) + 1
		if audioFrames < 10 {
			audioFrames = 10
		}
		aBytes, err := download.BuildSyntheticAudioM4S(audioFrames)
		if err != nil {
			t.Fatalf("BuildSyntheticAudioM4S: %v", err)
		}
		aPath = filepath.Join(dir, "a.m4s")
		if err := os.WriteFile(aPath, aBytes, 0o600); err != nil {
			t.Fatalf("write a.m4s: %v", err)
		}
	}
	muxOut := filepath.Join(dir, "prog.mp4")
	if _, err := download.MuxDASHFiles(vPath, aPath, muxOut); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	raw, err := os.ReadFile(muxOut)
	if err != nil {
		t.Fatalf("read prog.mp4: %v", err)
	}
	if !mdatBeforeMoov {
		return raw
	}

	parsed, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile prog.mp4: %v", err)
	}
	origMoovSize := parsed.Moov.Size()
	for _, trak := range parsed.Moov.Traks {
		stbl := trak.Mdia.Minf.Stbl
		if stbl.Co64 != nil {
			stco := &mp4.StcoBox{
				Version:     stbl.Co64.Version,
				Flags:       stbl.Co64.Flags,
				ChunkOffset: make([]uint32, len(stbl.Co64.ChunkOffset)),
			}
			for i, off := range stbl.Co64.ChunkOffset {
				stco.ChunkOffset[i] = uint32(off)
			}
			for i, ch := range stbl.Children {
				if ch == stbl.Co64 {
					stbl.Children[i] = stco
				}
			}
			stbl.Co64 = nil
			stbl.Stco = stco
		}
	}
	freeBox := mp4.NewFreeBox(make([]byte, 56))
	oldMdatPayloadStart := int64(parsed.Ftyp.Size() + origMoovSize + parsed.Mdat.HeaderSize())
	newMdatPayloadStart := int64(parsed.Ftyp.Size() + freeBox.Size() + parsed.Mdat.HeaderSize())
	delta := newMdatPayloadStart - oldMdatPayloadStart
	for _, trak := range parsed.Moov.Traks {
		stco := trak.Mdia.Minf.Stbl.Stco
		for i := range stco.ChunkOffset {
			stco.ChunkOffset[i] = uint32(int64(stco.ChunkOffset[i]) + delta)
		}
	}
	var out bytes.Buffer
	for _, box := range []mp4.Box{parsed.Ftyp, freeBox, parsed.Mdat, parsed.Moov} {
		if err := box.Encode(&out); err != nil {
			t.Fatalf("encode box %s: %v", box.Type(), err)
		}
	}
	return out.Bytes()
}

func buildSyntheticJPEG(t *testing.T, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: byte((x*3 + int(seed)*17) & 0xff),
				G: byte((y*5 + int(seed)*31) & 0xff),
				B: byte(((x + y) + int(seed)*47) & 0xff),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func findMediaByRole(media []library.MediaFile, role string) (library.MediaFile, bool) {
	for _, m := range media {
		if m.Role == role {
			return m, true
		}
	}
	return library.MediaFile{}, false
}

func joinIgnoredMissing(records []library.MissingRecord) string {
	parts := make([]string, 0, len(records))
	for _, r := range records {
		parts = append(parts, r.Item+":"+r.Reason)
	}
	return strings.Join(parts, ";")
}

func seedLibraryVideo(t *testing.T, b *Backend, mid int64, authorName, rawID, title string, pubTs int64, duration int, mp4Bytes, coverBytes []byte) string {
	t.Helper()
	authorDir := "unknown"
	if mid > 0 {
		authorDir = strconv.FormatInt(mid, 10)
	}
	dir := filepath.Join(b.lib.CacheDir(), "bilibili", authorDir, "video", rawID)
	writeTestFile(t, filepath.Join(dir, "P01.mp4"), mp4Bytes)
	media := []library.MediaFile{
		{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes)), SHA256: sha256HexBytes(mp4Bytes), Duration: duration},
	}
	if len(coverBytes) > 0 {
		writeTestFile(t, filepath.Join(dir, "cover.jpg"), coverBytes)
		media = append(media, library.MediaFile{
			Role:   "cover",
			Path:   "cover.jpg",
			Bytes:  int64(len(coverBytes)),
			SHA256: sha256HexBytes(coverBytes),
		})
	}
	meta := library.ItemMetadata{
		Version:                1,
		ID:                     "video:" + rawID,
		Site:                   "bilibili",
		Kind:                   "video",
		Title:                  title,
		Status:                 "complete",
		PubTs:                  pubTs,
		CachedAt:               time.Now().UTC().Format(time.RFC3339),
		Duration:               duration,
		DirectCached:           true,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "video"),
		ExpectedPages:          []int{1},
		Author:                 library.ItemAuthor{Mid: mid, Name: authorName},
		Parts: []library.VideoPartRecord{
			{Page: 1, Title: title, Duration: duration, File: "P01.mp4"},
		},
		Media: media,
	}
	if _, err := b.lib.SaveItem(dir, meta); err != nil {
		t.Fatalf("SaveItem(%s): %v", rawID, err)
	}
	return "bilibili:video:" + rawID
}

func TestScanLocalBilibiliLayoutsDateAndIDParsing(t *testing.T) {
	t.Parallel()
	b, httpCalls := localImportTestBackend(t, nil)
	mp4A := buildSyntheticLocalMP4(t, 60, true, false)
	mp4B := buildSyntheticLocalMP4(t, 45, true, false)
	mp4C := buildSyntheticLocalMP4(t, 30, true, false)
	mp4D := buildSyntheticLocalMP4(t, 36, true, false)
	mp4E := buildSyntheticLocalMP4(t, 42, true, false)

	// 1. Multi-author root with valid date, out-of-range dates, BV, AV, and empty folders.
	multiRoot := t.TempDir()
	writeTestFile(t, filepath.Join(multiRoot, "测试作者甲", "2024-05-01 含有效日期 BV1xx411c7mD", "1 正片.mp4"), mp4A)
	writeTestFile(t, filepath.Join(multiRoot, "测试作者甲", "2008-01-01 过早日期 av170001", "1-切片.mp4"), mp4B)
	writeTestFile(t, filepath.Join(multiRoot, "测试作者甲", "2099-12-31 未来日期", "无前缀.mp4"), mp4C)
	writeTestFile(t, filepath.Join(multiRoot, "测试作者乙", "无日期标题", "P1 主视频.mp4"), mp4D)
	if err := os.MkdirAll(filepath.Join(multiRoot, "测试作者乙", "2024-06-02 空目录"), 0o700); err != nil {
		t.Fatal(err)
	}
	// 0-byte .mp4 folder should also be classified as empty_dir.
	writeTestFile(t, filepath.Join(multiRoot, "测试作者乙", "2024-06-03 零字节视频", "1 空文件.mp4"), nil)

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), multiRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos(multi): %v", err)
	}
	if plan.Layout != LocalImportLayoutMultiAuthor {
		t.Fatalf("layout = %q, want %q", plan.Layout, LocalImportLayoutMultiAuthor)
	}
	if plan.ReadyCount != 4 || plan.EmptyDirCount != 2 || plan.ErrorCount != 0 {
		t.Fatalf("counts: ready=%d empty=%d error=%d (want 4, 2, 0)", plan.ReadyCount, plan.EmptyDirCount, plan.ErrorCount)
	}
	byTitle := map[string]LocalBilibiliCandidate{}
	for _, c := range plan.Candidates {
		byTitle[c.Title] = c
	}
	wantMay1 := time.Date(2024, 5, 1, 12, 0, 0, 0, localImportShanghaiLoc).Unix()
	cBV, ok := byTitle["含有效日期 BV1xx411c7mD"]
	if !ok {
		t.Fatalf("missing BV candidate; titles=%v", keysOf(byTitle))
	}
	if cBV.PubTs != wantMay1 || cBV.PubDate != "2024-05-01" {
		t.Fatalf("BV PubTs=%d PubDate=%q, want %d / 2024-05-01", cBV.PubTs, cBV.PubDate, wantMay1)
	}
	if cBV.RawID != "BV1xx411c7mD" || cBV.IDKind != "bvid" {
		t.Fatalf("BV RawID=%q IDKind=%q", cBV.RawID, cBV.IDKind)
	}
	wantAVtoBV := bilibili.AvToBv(170001)
	cAV, ok := byTitle["2008-01-01 过早日期 av170001"]
	if !ok {
		t.Fatalf("missing AV candidate; titles=%v", keysOf(byTitle))
	}
	if cAV.PubTs != 0 {
		t.Fatalf("pre-launch date should yield PubTs=0, got %d", cAV.PubTs)
	}
	if cAV.RawID != wantAVtoBV || cAV.IDKind != "av_converted" {
		t.Fatalf("AV RawID=%q IDKind=%q, want %q / av_converted", cAV.RawID, cAV.IDKind, wantAVtoBV)
	}
	cFuture, ok := byTitle["2099-12-31 未来日期"]
	if !ok {
		t.Fatalf("missing future-date candidate; titles=%v", keysOf(byTitle))
	}
	if cFuture.PubTs != 0 {
		t.Fatalf("future date should yield PubTs=0, got %d", cFuture.PubTs)
	}
	cUndated, ok := byTitle["无日期标题"]
	if !ok {
		t.Fatalf("missing undated candidate; titles=%v", keysOf(byTitle))
	}
	if cUndated.PubTs != 0 || !strings.HasPrefix(cUndated.RawID, "legacy_") || cUndated.IDKind != "synthetic_hash" {
		t.Fatalf("undated candidate = %+v", cUndated)
	}

	// 2. Single-author folder layout.
	singleAuthorRoot := filepath.Join(t.TempDir(), "单独作者目录")
	writeTestFile(t, filepath.Join(singleAuthorRoot, "2024-07-01 作品一", "1 标题.mp4"), mp4E)
	planSA, err := b.ScanLocalBilibiliVideos(context.Background(), singleAuthorRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos(single_author): %v", err)
	}
	if planSA.Layout != LocalImportLayoutSingleAuthor || planSA.ReadyCount != 1 {
		t.Fatalf("single_author plan = layout:%q ready:%d", planSA.Layout, planSA.ReadyCount)
	}
	if planSA.Candidates[0].FolderAuthor != "单独作者目录" {
		t.Fatalf("single_author FolderAuthor = %q", planSA.Candidates[0].FolderAuthor)
	}

	// 3. Single-video folder layout.
	singleVideoRoot := filepath.Join(t.TempDir(), "2024-08-09 单个视频目录")
	writeTestFile(t, filepath.Join(singleVideoRoot, "1 片段.mp4"), mp4A)
	planSV, err := b.ScanLocalBilibiliVideos(context.Background(), singleVideoRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos(single_video): %v", err)
	}
	if planSV.Layout != LocalImportLayoutSingleVideo || planSV.ReadyCount != 1 {
		t.Fatalf("single_video plan = layout:%q ready:%d", planSV.Layout, planSV.ReadyCount)
	}
	if planSV.Candidates[0].AuthorUID != "unknown" || planSV.Candidates[0].UIDSource != LocalUIDSourceUnknown {
		t.Fatalf("single_video author = uid:%q src:%q", planSV.Candidates[0].AuthorUID, planSV.Candidates[0].UIDSource)
	}

	if httpCalls.Load() != 0 {
		t.Fatalf("expected zero network requests, got %d", httpCalls.Load())
	}
}

func TestScanLocalBilibiliSymlinkRejection(t *testing.T) {
	t.Parallel()
	b, _ := localImportTestBackend(t, nil)
	mp4A := buildSyntheticLocalMP4(t, 30, true, false)

	realTarget := t.TempDir()
	writeTestFile(t, filepath.Join(realTarget, "2024-05-01 外部视频", "1 正片.mp4"), mp4A)

	linkRoot := filepath.Join(t.TempDir(), "link-root")
	if err := os.Symlink(realTarget, linkRoot); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable without elevation/developer mode: %v", err)
		}
		t.Fatalf("os.Symlink root: %v", err)
	}
	if _, err := b.ScanLocalBilibiliVideos(context.Background(), linkRoot, LocalBilibiliScanOptions{}, nil); err == nil {
		t.Fatal("expected symlinked root to be rejected")
	}

	// Inner symlinked directory and inner symlinked video file should be skipped safely.
	safeRoot := t.TempDir()
	writeTestFile(t, filepath.Join(safeRoot, "正常作者", "2024-05-02 正常视频", "1 正常.mp4"), mp4A)
	if err := os.Symlink(filepath.Join(realTarget, "2024-05-01 外部视频"), filepath.Join(safeRoot, "正常作者", "2024-05-03 链接目录")); err != nil {
		t.Fatalf("os.Symlink inner dir: %v", err)
	}
	if err := os.Symlink(filepath.Join(realTarget, "2024-05-01 外部视频", "1 正片.mp4"), filepath.Join(safeRoot, "正常作者", "2024-05-02 正常视频", "2 链接文件.mp4")); err != nil {
		t.Fatalf("os.Symlink inner file: %v", err)
	}

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), safeRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos(safeRoot): %v", err)
	}
	if plan.ReadyCount != 1 || len(plan.Candidates) != 1 {
		t.Fatalf("expected only 1 non-symlink candidate, got ready=%d total=%d", plan.ReadyCount, len(plan.Candidates))
	}
	if len(plan.Candidates[0].Parts) != 1 {
		t.Fatalf("expected symlinked .mp4 to be skipped, got %d parts", len(plan.Candidates[0].Parts))
	}
}

func TestScanAndApplyMultiPGapsDedupStrayCoverFastStartAndSidecars(t *testing.T) {
	t.Parallel()
	b, httpCalls := localImportTestBackend(t, nil)

	// Build P1 and P3 with moov AFTER mdat.
	p1Raw := buildSyntheticLocalMP4(t, 60, true, true)
	p3Raw := buildSyntheticLocalMP4(t, 90, true, true)
	m4sLeftover, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}

	// Verify test fixture really has mdat before moov.
	tmpCheck := filepath.Join(t.TempDir(), "check.mp4")
	writeTestFile(t, tmpCheck, p1Raw)
	preInspect, err := download.InspectMP4StructureContext(context.Background(), tmpCheck)
	if err != nil || preInspect.MoovBeforeMdat {
		t.Fatalf("fixture should have mdat before moov; inspect=%+v err=%v", preInspect, err)
	}

	goodCover := buildSyntheticJPEG(t, 320, 180, 11)
	strayCover := buildSyntheticJPEG(t, 320, 180, 99)
	srtData := []byte("1\r\n00:00:00,500 --> 00:00:01,500\r\n第一句字幕\r\n\r\n2\r\n00:00:01,600 --> 00:00:02,000\r\n第二句字幕\r\n")
	danmakuData := []byte(`<?xml version="1.0" encoding="UTF-8"?><i><d p="1.0,1,25,16777215,1700000000,0,abcd,1">合成弹幕</d></i>`)

	srcRoot := t.TempDir()
	videoDir := filepath.Join(srcRoot, "本地UP主", "2024-09-10 多P测试合集")
	p1Path := filepath.Join(videoDir, "1 第一部分.mp4")
	p1DupPath := filepath.Join(videoDir, "1 第一部分 (1).mp4")
	p3Path := filepath.Join(videoDir, "3-第三部分.mp4")
	writeTestFile(t, p1Path, p1Raw)
	writeTestFile(t, p1DupPath, p1Raw) // byte-identical duplicate inside folder
	writeTestFile(t, p3Path, p3Raw)
	writeTestFile(t, filepath.Join(videoDir, "1 第一部分.m4s"), m4sLeftover)   // leftover .m4s ignored
	writeTestFile(t, filepath.Join(videoDir, "1 第一部分.jpg"), goodCover)     // exact stem match
	writeTestFile(t, filepath.Join(videoDir, "1 第一部分.1.jpg"), strayCover)  // stray .1.jpg trap
	writeTestFile(t, filepath.Join(videoDir, "1 第一部分.zh-CN.srt"), srtData) // SRT subtitle
	writeTestFile(t, filepath.Join(videoDir, "1 第一部分.xml"), danmakuData)   // XML danmaku

	// Record source invariants before scan/apply.
	origP1SHA := sha256HexBytes(p1Raw)
	origStat, err := os.Stat(p1Path)
	if err != nil {
		t.Fatal(err)
	}

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), srcRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}
	if plan.ReadyCount != 1 || plan.SilentM4SCount != 0 {
		t.Fatalf("scan counts: ready=%d silent=%d", plan.ReadyCount, plan.SilentM4SCount)
	}
	cand := plan.Candidates[0]
	if len(cand.Parts) != 2 {
		t.Fatalf("expected 2 deduplicated parts (P1, P3), got %d: %+v", len(cand.Parts), cand.Parts)
	}
	if cand.Parts[0].Page != 1 || cand.Parts[1].Page != 3 {
		t.Fatalf("pages = [%d, %d], want [1, 3]", cand.Parts[0].Page, cand.Parts[1].Page)
	}
	if !cand.NeedsFastStart {
		t.Fatal("expected NeedsFastStart == true")
	}
	if filepath.Base(cand.CoverSourcePath) != "1 第一部分.jpg" {
		t.Fatalf("cover selected = %q, want exact stem 1 第一部分.jpg", filepath.Base(cand.CoverSourcePath))
	}
	if cand.SubtitleCount != 1 || cand.DanmakuCount != 1 {
		t.Fatalf("sidecars: subs=%d dm=%d, want 1/1", cand.SubtitleCount, cand.DanmakuCount)
	}

	sum, err := b.ApplyLocalBilibiliImport(context.Background(), plan, LocalBilibiliImportOptions{}, nil)
	if err != nil {
		t.Fatalf("ApplyLocalBilibiliImport: %v", err)
	}
	if sum.Imported != 1 || sum.FastStartRelocated != 2 || sum.SubtitlesConverted != 1 || len(sum.Errors) != 0 {
		t.Fatalf("summary = %+v", sum)
	}

	// Verify source file completely untouched (bytes + mtime).
	afterRaw, err := os.ReadFile(p1Path)
	if err != nil {
		t.Fatal(err)
	}
	afterStat, err := os.Stat(p1Path)
	if err != nil {
		t.Fatal(err)
	}
	if sha256HexBytes(afterRaw) != origP1SHA || !afterStat.ModTime().Equal(origStat.ModTime()) {
		t.Fatal("source file was modified during local import")
	}

	// Inspect imported library item metadata & files.
	meta, ok, err := b.lib.GetItem(cand.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(%s): ok=%v err=%v", cand.ItemKey, ok, err)
	}
	if meta.Version != 1 || meta.Status != "complete" || !meta.DirectCached || !meta.SkipAutoRecheck || meta.SkipAutoRecheckVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("meta flags = version:%d status:%q direct:%v skipRecheck:%v skipVer:%d", meta.Version, meta.Status, meta.DirectCached, meta.SkipAutoRecheck, meta.SkipAutoRecheckVersion)
	}
	if meta.URL != "" || !strings.HasPrefix(meta.ID, "video:legacy_") {
		t.Fatalf("meta id/url = %q / %q", meta.ID, meta.URL)
	}
	if len(meta.ExpectedPages) != 2 || meta.ExpectedPages[0] != 1 || meta.ExpectedPages[1] != 3 || len(meta.Parts) != 2 || meta.Parts[0].Page != 1 || meta.Parts[1].Page != 3 {
		t.Fatalf("meta parts = expected:%v parts:%+v", meta.ExpectedPages, meta.Parts)
	}
	if dot := library.ComputeDotState(meta); dot.Dot != "green" {
		t.Fatalf("ComputeDotState = %+v, want green", dot)
	}
	if meta.Parts[0].DanmakuState != "saved" || meta.Parts[0].Danmaku == "" {
		t.Fatalf("part0 danmaku = state:%q file:%q", meta.Parts[0].DanmakuState, meta.Parts[0].Danmaku)
	}

	// Both imported MP4s must have moov before mdat.
	for _, rel := range []string{"P01.mp4", "P03.mp4"} {
		ins, err := download.InspectMP4StructureContext(context.Background(), filepath.Join(meta.ItemDir, rel))
		if err != nil || !ins.MoovBeforeMdat {
			t.Fatalf("%s fast-start check failed: ins=%+v err=%v", rel, ins, err)
		}
	}

	// Cover must match exact stem JPEG, NOT stray .1.jpg.
	coverMedia, hasCover := findMediaByRole(meta.Media, "cover")
	if !hasCover {
		t.Fatalf("expected cover media entry, got %+v", meta.Media)
	}
	gotCover, err := os.ReadFile(filepath.Join(meta.ItemDir, coverMedia.Path))
	if err != nil {
		t.Fatalf("read imported cover: %v", err)
	}
	if sha256HexBytes(gotCover) != sha256HexBytes(goodCover) {
		t.Fatal("imported cover did not match exact-stem cover")
	}

	// Subtitle .vtt must exist & be valid WebVTT, and original .srt preserved.
	if len(meta.Parts[0].SubtitleTracks) != 1 {
		t.Fatalf("expected 1 subtitle track on P01, got %+v", meta.Parts[0].SubtitleTracks)
	}
	vttPath := filepath.Join(meta.ItemDir, meta.Parts[0].SubtitleTracks[0].VTT)
	vttBytes, err := os.ReadFile(vttPath)
	if err != nil {
		t.Fatalf("read converted vtt: %v", err)
	}
	if !strings.HasPrefix(string(vttBytes), "WEBVTT") || !strings.Contains(string(vttBytes), "00:00:00.500 --> 00:00:01.500") {
		t.Fatalf("unexpected WebVTT content:\n%s", string(vttBytes))
	}
	srtPath := filepath.Join(meta.ItemDir, meta.Parts[0].SubtitleTracks[0].SRT)
	if _, err := os.Stat(srtPath); err != nil {
		t.Fatalf("expected original .srt preserved at %s: %v", srtPath, err)
	}

	// UpgradeCandidates must skip imported items because SkipAutoRecheck == true.
	upgrades, err := b.lib.UpgradeCandidates(50)
	if err != nil {
		t.Fatalf("b.lib.UpgradeCandidates: %v", err)
	}
	if len(upgrades) != 0 {
		t.Fatalf("expected 0 upgrade candidates for skipAutoRecheck item, got %d", len(upgrades))
	}

	// Re-scanning the exact same source dir must classify as already_cached (idempotent).
	rescan, err := b.ScanLocalBilibiliVideos(context.Background(), srcRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if rescan.ReadyCount != 0 || rescan.AlreadyCachedCount != 1 {
		t.Fatalf("rescan counts: ready=%d cached=%d, want 0/1", rescan.ReadyCount, rescan.AlreadyCachedCount)
	}
	if rescan.Candidates[0].MatchedLibraryKey != cand.ItemKey {
		t.Fatalf("rescan matched key = %q, want %q", rescan.Candidates[0].MatchedLibraryKey, cand.ItemKey)
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("expected zero network requests, got %d", httpCalls.Load())
	}
}

func TestScanAndApplySilentM4SAndFrameExtraction(t *testing.T) {
	t.Parallel()
	extractedCover := buildSyntheticJPEG(t, 640, 360, 42)
	var extractCalls atomic.Int32
	b, httpCalls := localImportTestBackend(t, func(opts *Options) {
		opts.FrameExtractor = func(ctx context.Context, videoPath, outJPEGPath string, atSec float64) error {
			extractCalls.Add(1)
			return os.WriteFile(outJPEGPath, extractedCover, 0o600)
		}
	})

	m4sA, err := download.BuildSyntheticVideoM4S(90, 30) // 3.0s video-only DASH segment
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S A: %v", err)
	}
	m4sB, err := download.BuildSyntheticVideoM4S(60, 30) // 2.0s video-only DASH segment
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S B: %v", err)
	}

	srcRoot := t.TempDir()
	m4sAPath := filepath.Join(srcRoot, "静音作者", "2024-10-01 仅视频流条目A", "1 仅视频.m4s")
	writeTestFile(t, m4sAPath, m4sA)
	origM4SSHA := sha256HexBytes(m4sA)

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), srcRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}
	if plan.ReadyCount != 1 || plan.SilentM4SCount != 1 {
		t.Fatalf("counts: ready=%d silent=%d, want 1/1", plan.ReadyCount, plan.SilentM4SCount)
	}
	cand := plan.Candidates[0]
	if !cand.SilentM4S || !cand.NeedsFrameExtract || cand.Duration <= 0 {
		t.Fatalf("silent m4s candidate = silent:%v needFrame:%v dur:%d", cand.SilentM4S, cand.NeedsFrameExtract, cand.Duration)
	}

	sum, err := b.ApplyLocalBilibiliImport(context.Background(), plan, LocalBilibiliImportOptions{}, nil)
	if err != nil {
		t.Fatalf("ApplyLocalBilibiliImport: %v", err)
	}
	if sum.Imported != 1 || sum.SilentM4SConverted != 1 || sum.CoversExtracted != 1 || extractCalls.Load() != 1 {
		t.Fatalf("summary=%+v extractCalls=%d", sum, extractCalls.Load())
	}

	// Verify source .m4s is completely untouched.
	afterM4S, err := os.ReadFile(m4sAPath)
	if err != nil || sha256HexBytes(afterM4S) != origM4SSHA {
		t.Fatalf("source .m4s was altered or unreadable: err=%v", err)
	}

	meta, ok, err := b.lib.GetItem(cand.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Parts[0].Audio.Name != "无音轨" {
		t.Fatalf("audio name = %q, want 无音轨", meta.Parts[0].Audio.Name)
	}
	coverMedia, hasCover := findMediaByRole(meta.Media, "cover")
	if !hasCover || coverMedia.Path != "cover.jpg" {
		t.Fatalf("expected extracted cover.jpg in meta.Media, got %+v", meta.Media)
	}
	if ignoredStr := joinIgnoredMissing(meta.IgnoredMissing); !strings.Contains(ignoredStr, "无音频") && !strings.Contains(ignoredStr, "视频流") {
		t.Fatalf("expected silent m4s note in IgnoredMissing, got %+v", meta.IgnoredMissing)
	}
	ins, err := inspectLocalMediaFile(context.Background(), filepath.Join(meta.ItemDir, "P01.mp4"))
	if err != nil || !ins.MoovBeforeMdat || ins.IsFragmented || !ins.HasVideo || ins.HasAudio {
		t.Fatalf("remuxed silent MP4 inspect = %+v err=%v", ins, err)
	}
	if dot := library.ComputeDotState(meta); dot.Dot != "green" {
		t.Fatalf("ComputeDotState = %+v, want green", dot)
	}

	// Also verify nil FrameExtractor fallback gracefully succeeds and notes missing cover.
	bNil, _ := localImportTestBackend(t, nil)
	srcNil := t.TempDir()
	writeTestFile(t, filepath.Join(srcNil, "无抽帧作者", "2024-10-02 无封面条目B", "1 片段.m4s"), m4sB)
	planNil, err := bNil.ScanLocalBilibiliVideos(context.Background(), srcNil, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("scan nil extractor: %v", err)
	}
	sumNil, err := bNil.ApplyLocalBilibiliImport(context.Background(), planNil, LocalBilibiliImportOptions{}, nil)
	if err != nil || sumNil.Imported != 1 || sumNil.CoversExtracted != 0 {
		t.Fatalf("apply nil extractor: sum=%+v err=%v", sumNil, err)
	}
	metaNil, ok, err := bNil.lib.GetItem(planNil.Candidates[0].ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem nil extractor: ok=%v err=%v", ok, err)
	}
	if _, hasCoverNil := findMediaByRole(metaNil.Media, "cover"); hasCoverNil {
		t.Fatalf("expected no cover when FrameExtractor is nil, got %+v", metaNil.Media)
	}
	if ignoredStr := joinIgnoredMissing(metaNil.IgnoredMissing); !strings.Contains(ignoredStr, "封面") {
		t.Fatalf("expected missing-cover note in IgnoredMissing, got %+v", metaNil.IgnoredMissing)
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("expected zero network requests, got %d", httpCalls.Load())
	}
}

func TestScanLocalBilibiliAuthorUIDResolutionFiveLevels(t *testing.T) {
	t.Parallel()
	b, httpCalls := localImportTestBackend(t, nil)

	mp4Sib1 := buildSyntheticLocalMP4(t, 60, true, false)
	mp4Sib2 := buildSyntheticLocalMP4(t, 75, true, false)
	mp4Sub := buildSyntheticLocalMP4(t, 45, true, false)
	mp4LibSeed := buildSyntheticLocalMP4(t, 50, true, false)
	mp4LibNew := buildSyntheticLocalMP4(t, 52, true, false)
	mp4Over := buildSyntheticLocalMP4(t, 40, true, false)
	mp4Side := buildSyntheticLocalMP4(t, 55, true, false)
	mp4Syn := buildSyntheticLocalMP4(t, 35, true, false)
	mp4Conflict1 := buildSyntheticLocalMP4(t, 62, true, false)
	mp4Conflict2 := buildSyntheticLocalMP4(t, 64, true, false)
	mp4ConflictNew := buildSyntheticLocalMP4(t, 66, true, false)

	coverSib := buildSyntheticJPEG(t, 320, 180, 7)
	coverConf1 := buildSyntheticJPEG(t, 320, 180, 21)
	coverConf2 := buildSyntheticJPEG(t, 320, 180, 22)

	may10 := time.Date(2024, 5, 10, 12, 0, 0, 0, localImportShanghaiLoc).Unix()
	// Seed library items for Level 3 (renamed UP sibling) & Level 5 (unique library author name) & conflicting sibling test.
	seedLibraryVideo(t, b, 90003, "现用昵称UP", "BV1ab411c7mD", "兄弟视频一", may10, 2, mp4Sib1, coverSib)
	seedLibraryVideo(t, b, 90005, "仅库内作者", "BV1cd411c7mD", "库内已有作品", may10, 2, mp4LibSeed, nil)
	seedLibraryVideo(t, b, 90011, "冲突作者甲", "BV1ef411c7mD", "冲突作品一", may10, 2, mp4Conflict1, coverConf1)
	seedLibraryVideo(t, b, 90012, "冲突作者乙", "BV1gh411c7mD", "冲突作品二", may10, 2, mp4Conflict2, coverConf2)

	// Seed subscription for Level 4 (mark completed fullCache sweep so it classifies as ready).
	if _, err := b.subs.Create("测试订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "90004", Name: "已订阅作者"},
	}, subscription.DefaultSubRules()); err != nil {
		t.Fatalf("subs.Create: %v", err)
	}
	if err := b.subs.MarkFullCacheSweep("bilibili", "90004", time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatalf("MarkFullCacheSweep: %v", err)
	}
	if err := b.subs.RecordAccountWorks("bilibili", "90004", 5); err != nil {
		t.Fatalf("RecordAccountWorks: %v", err)
	}

	root := t.TempDir()
	// Level 1: override
	writeTestFile(t, filepath.Join(root, "手工指定作者", "2024-05-10 覆盖测试", "1 正片.mp4"), mp4Over)
	// Level 2: sidecar .info.json
	writeTestFile(t, filepath.Join(root, "侧车作者", "2024-05-10 侧车测试", "1 正片.mp4"), mp4Side)
	writeTestFile(t, filepath.Join(root, "侧车作者", "2024-05-10 侧车测试", "1 正片.info.json"),
		[]byte(`{"uploader_id":"90002","uploader":"侧车作者真名","title":"侧车标题"}`))
	// Level 3: renamed UP sibling co-occurrence (folder still uses old name "曾用昵称UP")
	writeTestFile(t, filepath.Join(root, "曾用昵称UP", "2024-05-10 兄弟视频一", "1 兄弟视频一.mp4"), mp4Sib1)
	writeTestFile(t, filepath.Join(root, "曾用昵称UP", "2024-05-10 兄弟视频一", "1 兄弟视频一.jpg"), coverSib)
	writeTestFile(t, filepath.Join(root, "曾用昵称UP", "2024-05-11 兄弟新视频二", "1 新视频.mp4"), mp4Sib2)
	// Level 3 negative guard: conflicting sibling UIDs must fall through to synthetic local_* rather than guessing!
	writeTestFile(t, filepath.Join(root, "混杂合集目录", "2024-05-10 冲突作品一", "1 作品.mp4"), mp4Conflict1)
	writeTestFile(t, filepath.Join(root, "混杂合集目录", "2024-05-10 冲突作品一", "1 作品.jpg"), coverConf1)
	writeTestFile(t, filepath.Join(root, "混杂合集目录", "2024-05-10 冲突作品二", "1 作品.mp4"), mp4Conflict2)
	writeTestFile(t, filepath.Join(root, "混杂合集目录", "2024-05-10 冲突作品二", "1 作品.jpg"), coverConf2)
	writeTestFile(t, filepath.Join(root, "混杂合集目录", "2024-05-12 未命中新作品", "1 新作品.mp4"), mp4ConflictNew)
	// Level 4: subscription exact match
	writeTestFile(t, filepath.Join(root, "已订阅作者", "2024-05-10 订阅作品", "1 正片.mp4"), mp4Sub)
	// Level 5: unique library author name (distinct video bytes so sibling vote does not trigger)
	writeTestFile(t, filepath.Join(root, "仅库内作者", "2024-05-12 库内作者新作品", "1 正片.mp4"), mp4LibNew)
	// Level 6: synthetic local_<8hex>
	writeTestFile(t, filepath.Join(root, "纯本地作者", "2024-05-10 本地作品", "1 正片.mp4"), mp4Syn)

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), root, LocalBilibiliScanOptions{
		AuthorUIDOverrides: map[string]string{"手工指定作者": "90001"},
	}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}

	byFolder := map[string][]LocalBilibiliCandidate{}
	for _, c := range plan.Candidates {
		byFolder[c.FolderAuthor] = append(byFolder[c.FolderAuthor], c)
	}

	checkAuthor := func(folder, wantUID string, wantMid int64, wantSrc string) {
		t.Helper()
		list := byFolder[folder]
		if len(list) == 0 {
			t.Fatalf("no candidates for folder %q", folder)
		}
		for _, c := range list {
			if c.AuthorUID != wantUID || c.AuthorMid != wantMid || c.UIDSource != wantSrc {
				t.Fatalf("folder %q item %q: uid=%q mid=%d src=%q, want uid=%q mid=%d src=%q",
					folder, c.Title, c.AuthorUID, c.AuthorMid, c.UIDSource, wantUID, wantMid, wantSrc)
			}
		}
	}

	checkAuthor("手工指定作者", "90001", 90001, LocalUIDSourceOverride)
	checkAuthor("侧车作者", "90002", 90002, LocalUIDSourceSidecar)
	checkAuthor("曾用昵称UP", "90003", 90003, LocalUIDSourceLibrarySibling)
	for _, c := range byFolder["曾用昵称UP"] {
		if c.AuthorName != "现用昵称UP" {
			t.Fatalf("renamed sibling AuthorName = %q, want 现用昵称UP", c.AuthorName)
		}
	}
	checkAuthor("已订阅作者", "90004", 90004, LocalUIDSourceSubscription)
	if byFolder["已订阅作者"][0].Status != LocalImportStatusReady || !byFolder["已订阅作者"][0].Selected {
		t.Fatalf("completed fullCache subscription should stay ready/selected, got %+v", byFolder["已订阅作者"][0])
	}
	checkAuthor("仅库内作者", "90005", 90005, LocalUIDSourceLibraryName)

	// Synthetic local_<8hex> must be deterministic and non-numeric.
	synList := byFolder["纯本地作者"]
	if len(synList) != 1 || !strings.HasPrefix(synList[0].AuthorUID, "local_") || synList[0].AuthorMid != 0 || synList[0].UIDSource != LocalUIDSourceSynthetic {
		t.Fatalf("synthetic author = %+v", synList)
	}
	// Conflicting sibling folder must NOT pick either 90011 or 90012 for the unmatched item.
	for _, c := range byFolder["混杂合集目录"] {
		if c.Title == "未命中新作品" {
			if !strings.HasPrefix(c.AuthorUID, "local_") || c.AuthorMid != 0 {
				t.Fatalf("conflicting siblings should fall back to synthetic local_*, got uid=%q mid=%d src=%q", c.AuthorUID, c.AuthorMid, c.UIDSource)
			}
		}
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("expected zero network requests, got %d", httpCalls.Load())
	}
}

func TestScanAndApplyPendingAutoCacheSubscribedAccount(t *testing.T) {
	t.Parallel()
	b, httpCalls := localImportTestBackend(t, nil)

	mp4New := buildSyntheticLocalMP4(t, 60, true, false)
	mp4TodayStarted := buildSyntheticLocalMP4(t, 45, true, false)
	mp4Completed := buildSyntheticLocalMP4(t, 50, true, false)
	mp4NoFullCache := buildSyntheticLocalMP4(t, 40, true, false)
	m4sPendingSilent, err := download.BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}

	// 1. Newly subscribed UP with fullCache enabled, never swept (FullCacheAt == "").
	if _, err := b.subs.Create("新订阅未首扫", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "71001", Name: "未首扫UP"},
	}, subscription.DefaultSubRules()); err != nil {
		t.Fatalf("subs.Create(71001): %v", err)
	}
	// 2. Newly subscribed today with fullCache enabled, FullCacheAt stamped on start, but Total=-1 & 0 cached videos.
	if _, err := b.subs.Create("今日新订阅首扫未完", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "71002", Name: "今日首扫中UP"},
	}, subscription.DefaultSubRules()); err != nil {
		t.Fatalf("subs.Create(71002): %v", err)
	}
	if err := b.subs.MarkFullCacheSweep("bilibili", "71002", time.Now()); err != nil {
		t.Fatalf("MarkFullCacheSweep(71002): %v", err)
	}
	// 3. Subscribed UP with fullCache enabled that HAS completed initial sweep (FullCacheAt + Total >= 0).
	if _, err := b.subs.Create("已首扫订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "71003", Name: "已首扫UP"},
	}, subscription.DefaultSubRules()); err != nil {
		t.Fatalf("subs.Create(71003): %v", err)
	}
	if err := b.subs.MarkFullCacheSweep("bilibili", "71003", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("MarkFullCacheSweep(71003): %v", err)
	}
	if err := b.subs.RecordAccountWorks("bilibili", "71003", 12); err != nil {
		t.Fatalf("RecordAccountWorks(71003): %v", err)
	}
	// 4. Subscribed UP with fullCache DISABLED (check_only) -> local videos should still be default-selected.
	noFullRules := subscription.SubRules{ScheduledCheck: true, FullCache: false}
	if _, err := b.subs.Create("仅检查更新订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "71004", Name: "未开全部缓存UP"},
	}, noFullRules); err != nil {
		t.Fatalf("subs.Create(71004): %v", err)
	}

	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "未首扫UP", "2024-06-01 待自动下载视频一", "1 视频.mp4"), mp4New)
	writeTestFile(t, filepath.Join(root, "未首扫UP", "2024-06-05 待自动下载静音流", "1 仅视频.m4s"), m4sPendingSilent)
	writeTestFile(t, filepath.Join(root, "今日首扫中UP", "2024-06-02 待自动下载视频二", "1 视频.mp4"), mp4TodayStarted)
	writeTestFile(t, filepath.Join(root, "已首扫UP", "2024-06-03 下架残留视频", "1 视频.mp4"), mp4Completed)
	writeTestFile(t, filepath.Join(root, "未开全部缓存UP", "2024-06-04 历史视频", "1 视频.mp4"), mp4NoFullCache)

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), root, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}
	if plan.PendingAutoCacheCount != 3 || plan.ReadyCount != 2 || plan.SilentM4SCount != 1 {
		t.Fatalf("counts: pendingAuto=%d ready=%d silentM4s=%d, want 3/2/1", plan.PendingAutoCacheCount, plan.ReadyCount, plan.SilentM4SCount)
	}

	byFolder := map[string]LocalBilibiliCandidate{}
	for _, c := range plan.Candidates {
		if _, exists := byFolder[c.FolderAuthor]; !exists || !c.SilentM4S {
			byFolder[c.FolderAuthor] = c
		}
	}
	for _, folder := range []string{"未首扫UP", "今日首扫中UP"} {
		c := byFolder[folder]
		if c.Status != LocalImportStatusPendingAutoCache || c.Selected || !c.PendingAutoCache {
			t.Fatalf("%s expected pending_auto_cache & unselected, got %+v", folder, c)
		}
		if !strings.Contains(c.Reason, "待自动缓存") || !strings.Contains(c.Reason, "默认不勾选") {
			t.Fatalf("%s reason = %q, want 待自动缓存 + 默认不勾选", folder, c.Reason)
		}
		if !c.IsImportable() {
			t.Fatalf("%s should still be manually importable", folder)
		}
	}
	for _, folder := range []string{"已首扫UP", "未开全部缓存UP"} {
		c := byFolder[folder]
		if c.Status != LocalImportStatusReady || !c.Selected || c.PendingAutoCache {
			t.Fatalf("%s expected ready & default-selected, got %+v", folder, c)
		}
	}

	// Author summary should reflect PendingAutoCache flag, counts, AND SilentM4SCount alignment.
	authorByFolder := map[string]LocalBilibiliAuthorSummary{}
	for _, au := range plan.Authors {
		authorByFolder[au.FolderName] = au
	}
	if !authorByFolder["未首扫UP"].PendingAutoCache || authorByFolder["未首扫UP"].PendingAutoCacheCount != 2 || authorByFolder["未首扫UP"].SilentM4SCount != 1 {
		t.Fatalf("author summary 未首扫UP = %+v, want pendingAuto=2 silentM4s=1", authorByFolder["未首扫UP"])
	}

	// Default Apply (SelectedIDs == nil) imports ONLY the 2 ready items, skipping all 3 pending_auto_cache items!
	sumDefault, err := b.ApplyLocalBilibiliImport(context.Background(), plan, LocalBilibiliImportOptions{}, nil)
	if err != nil {
		t.Fatalf("ApplyLocalBilibiliImport(default): %v", err)
	}
	if sumDefault.Imported != 2 || sumDefault.Skipped != 3 {
		t.Fatalf("default apply summary = %+v, want imported=2 skipped=3", sumDefault)
	}
	if _, ok, _ := b.lib.GetItem(byFolder["未首扫UP"].ItemKey); ok {
		t.Fatal("pending_auto_cache item must NOT be imported by default")
	}

	// Explicit manual toggle (SelectedIDs includes pending_auto_cache item) MUST allow importing it!
	manualID := byFolder["未首扫UP"].ID
	sumManual, err := b.ApplyLocalBilibiliImport(context.Background(), plan, LocalBilibiliImportOptions{
		SelectedIDs: []string{manualID},
	}, nil)
	if err != nil {
		t.Fatalf("ApplyLocalBilibiliImport(manual): %v", err)
	}
	if sumManual.Imported != 1 {
		t.Fatalf("manual apply summary = %+v, want imported=1", sumManual)
	}
	if _, ok, _ := b.lib.GetItem(byFolder["未首扫UP"].ItemKey); !ok {
		t.Fatal("manually selected pending_auto_cache item should be imported into library")
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("expected zero network requests, got %d", httpCalls.Load())
	}
}

func TestApplyLocalBilibiliImportPartialFailureDoesNotInflateSkipped(t *testing.T) {
	t.Parallel()
	b, _ := localImportTestBackend(t, nil)
	p1Raw := buildSyntheticLocalMP4(t, 45, true, false)
	p2Raw := buildSyntheticLocalMP4(t, 60, true, false)
	goodRaw := buildSyntheticLocalMP4(t, 50, true, false)

	srcRoot := t.TempDir()
	// Candidate 1 has 2 parts; we remove part 2 between Scan and Apply so staging writes P01.mp4
	// into itemDir and then fails before writing item.json.
	failingP2Path := filepath.Join(srcRoot, "批处理作者", "2024-10-01 中途失败条目", "2 第二部分.mp4")
	writeTestFile(t, filepath.Join(srcRoot, "批处理作者", "2024-10-01 中途失败条目", "1 第一部分.mp4"), p1Raw)
	writeTestFile(t, failingP2Path, p2Raw)
	// Candidate 2 succeeds cleanly.
	writeTestFile(t, filepath.Join(srcRoot, "批处理作者", "2024-10-02 正常成功条目", "1 正片.mp4"), goodRaw)

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), srcRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}
	if plan.ReadyCount != 2 {
		t.Fatalf("ReadyCount = %d, want 2", plan.ReadyCount)
	}
	if err := os.Remove(failingP2Path); err != nil {
		t.Fatalf("remove part2 before apply: %v", err)
	}

	sum, err := b.ApplyLocalBilibiliImport(context.Background(), plan, LocalBilibiliImportOptions{}, nil)
	if err != nil {
		t.Fatalf("ApplyLocalBilibiliImport: %v", err)
	}
	if sum.Imported != 1 || len(sum.Errors) != 1 || sum.Skipped != 0 {
		t.Fatalf("partial failure summary = %+v, want imported=1 errors=1 skipped=0", sum)
	}
}

func TestScanLocalBilibiliDeduplicationAndNegativeGuards(t *testing.T) {
	t.Parallel()
	b, _ := localImportTestBackend(t, nil)

	mp4Seed := buildSyntheticLocalMP4(t, 60, true, false)    // 2.0s seeded in library
	mp4Diff2s := buildSyntheticLocalMP4(t, 61, true, false)  // 2.03s distinct video bytes (<= 1.0s diff)
	mp4Same2s := buildSyntheticLocalMP4(t, 62, true, false)  // 2.07s distinct video bytes (<= 1.0s diff)
	mp4Longer := buildSyntheticLocalMP4(t, 150, true, false) // 5.0s (> 1.0s diff)
	coverShared := buildSyntheticJPEG(t, 320, 180, 55)
	coverOther := buildSyntheticJPEG(t, 320, 180, 88)

	june1 := time.Date(2024, 6, 1, 12, 0, 0, 0, localImportShanghaiLoc).Unix()
	seedLibraryVideo(t, b, 80001, "去重作者", "BV1zz411c7mD", "原始视频标题", june1, 2, mp4Seed, coverShared)

	root := t.TempDir()
	// 1. Exact real BVID match -> already_cached.
	writeTestFile(t, filepath.Join(root, "去重作者", "2024-06-01 任意名字 BV1zz411c7mD", "1 正片.mp4"), mp4Longer)
	// 2. Cover SHA-256 + <= 1s duration + <= 1d date + compatible title (different video bytes) -> already_cached.
	writeTestFile(t, filepath.Join(root, "去重作者", "2024-06-01 原始视频标题", "1 原始视频标题.mp4"), mp4Same2s)
	writeTestFile(t, filepath.Join(root, "去重作者", "2024-06-01 原始视频标题", "1 原始视频标题.jpg"), coverShared)
	// 3. Negative guard 1: reused cover & same day & <= 1s duration (different video bytes), but completely different title -> ready!
	writeTestFile(t, filepath.Join(root, "去重作者", "2024-06-01 完全不同的第二集", "1 第二集.mp4"), mp4Diff2s)
	writeTestFile(t, filepath.Join(root, "去重作者", "2024-06-01 完全不同的第二集", "1 第二集.jpg"), coverShared)
	// 4. Negative guard 2: same day & similar title, but different cover & duration differs > 1s -> ready!
	writeTestFile(t, filepath.Join(root, "去重作者", "2024-06-01 原始视频标题 剪辑加长版", "1 加长版.mp4"), mp4Longer)
	writeTestFile(t, filepath.Join(root, "去重作者", "2024-06-01 原始视频标题 剪辑加长版", "1 加长版.jpg"), coverOther)

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), root, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}
	if plan.AlreadyCachedCount != 2 || plan.ReadyCount != 2 {
		t.Fatalf("dedup counts: cached=%d ready=%d, want 2/2", plan.AlreadyCachedCount, plan.ReadyCount)
	}
	byTitle := map[string]LocalBilibiliCandidate{}
	for _, c := range plan.Candidates {
		byTitle[c.Title] = c
	}
	if byTitle["任意名字 BV1zz411c7mD"].Status != LocalImportStatusAlreadyCached {
		t.Fatalf("BVID match should be already_cached, got %q", byTitle["任意名字 BV1zz411c7mD"].Status)
	}
	if byTitle["原始视频标题"].Status != LocalImportStatusAlreadyCached {
		t.Fatalf("cover+dur+date+title match should be already_cached, got %q", byTitle["原始视频标题"].Status)
	}
	if byTitle["完全不同的第二集"].Status != LocalImportStatusReady {
		t.Fatalf("reused cover with distinct title must stay ready, got %q", byTitle["完全不同的第二集"].Status)
	}
	if byTitle["原始视频标题 剪辑加长版"].Status != LocalImportStatusReady {
		t.Fatalf("distinct same-day cut must stay ready, got %q", byTitle["原始视频标题 剪辑加长版"].Status)
	}
}

func TestLocalBilibiliImportJobLifecycleAndCoalescedEvent(t *testing.T) {
	t.Parallel()
	b, _ := localImportTestBackend(t, nil)
	mp4A := buildSyntheticLocalMP4(t, 60, true, false)
	mp4B := buildSyntheticLocalMP4(t, 45, true, false)

	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "任务作者", "2024-11-01 任务条目一", "1 片段.mp4"), mp4A)
	writeTestFile(t, filepath.Join(src, "任务作者", "2024-11-02 任务条目二", "1 片段.mp4"), mp4B)

	var mu sync.Mutex
	libChangedCount := 0
	unsub := b.SubscribeEvents(func(ev Event) {
		if ev.Type == EventLibraryChanged {
			mu.Lock()
			libChangedCount++
			mu.Unlock()
		}
	})
	defer unsub()

	job, err := b.StartLocalBilibiliScan(src, LocalBilibiliScanOptions{})
	if err != nil {
		t.Fatalf("StartLocalBilibiliScan: %v", err)
	}
	if job.Kind != TransferKindLocalImport {
		t.Fatalf("job.Kind = %q, want %q", job.Kind, TransferKindLocalImport)
	}
	ready := waitTransfer(t, b, job.ID, TransferReady)
	if ready.LocalScan == nil || ready.LocalScan.ReadyCount != 2 {
		t.Fatalf("LocalScan = %+v", ready.LocalScan)
	}
	plan, ok := b.LocalBilibiliScanPlan(job.ID)
	if !ok || len(plan.Candidates) != 2 {
		t.Fatalf("LocalBilibiliScanPlan: ok=%v len=%d", ok, len(plan.Candidates))
	}

	// Import only 1 selected item to verify SelectedIDs filtering.
	if _, err := b.StartLocalBilibiliImport(job.ID, LocalBilibiliImportOptions{
		SelectedIDs: []string{plan.Candidates[0].ID},
	}); err != nil {
		t.Fatalf("StartLocalBilibiliImport: %v", err)
	}
	done := waitTransfer(t, b, job.ID, TransferDone)
	if done.LocalSummary == nil || done.LocalSummary.Imported != 1 || done.LocalSummary.Skipped != 1 {
		t.Fatalf("LocalSummary = %+v", done.LocalSummary)
	}

	mu.Lock()
	gotEvents := libChangedCount
	mu.Unlock()
	if gotEvents != 1 {
		t.Fatalf("expected exactly 1 coalesced EventLibraryChanged, got %d", gotEvents)
	}

	// Finished job cannot be started twice.
	if _, err := b.StartLocalBilibiliImport(job.ID, LocalBilibiliImportOptions{}); err == nil {
		t.Fatal("finished local import job should not start twice")
	}

	// Dropping a ready scan clears its plan.
	job2, err := b.StartLocalBilibiliScan(src, LocalBilibiliScanOptions{})
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	waitTransfer(t, b, job2.ID, TransferReady)
	if err := b.CancelTransfer(job2.ID); err != nil {
		t.Fatalf("CancelTransfer: %v", err)
	}
	if _, ok := b.LocalBilibiliScanPlan(job2.ID); ok {
		t.Fatal("canceled local import job should drop its plan")
	}
}

func TestScanLocalBilibiliSubscriptionGroupingAndMultiAccount(t *testing.T) {
	t.Parallel()
	b, httpCalls := localImportTestBackend(t, nil)

	mp4SibCached := buildSyntheticLocalMP4(t, 60, true, false)
	mp4SibNew := buildSyntheticLocalMP4(t, 45, true, false)
	mp4Sub2 := buildSyntheticLocalMP4(t, 50, true, false)
	mp4Override := buildSyntheticLocalMP4(t, 40, true, false)
	mp4Sidecar := buildSyntheticLocalMP4(t, 42, true, false)
	mp4LibSeed := buildSyntheticLocalMP4(t, 44, true, false)
	mp4LibName := buildSyntheticLocalMP4(t, 46, true, false)
	mp4Pending := buildSyntheticLocalMP4(t, 48, true, false)
	mp4UnsubSyn := buildSyntheticLocalMP4(t, 52, true, false)
	mp4UnsubMid := buildSyntheticLocalMP4(t, 54, true, false)
	m4sSilent, err := download.BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	coverSib := buildSyntheticJPEG(t, 320, 180, 19)

	may10 := time.Date(2024, 5, 10, 12, 0, 0, 0, localImportShanghaiLoc).Unix()
	// Seed library sibling for renamed account (UID 61001) and unique library-name account (UID 61005).
	seedLibraryVideo(t, b, 61001, "现用主号", "BV1ab411c7mD", "已有兄弟视频", may10, 2, mp4SibCached, coverSib)
	seedLibraryVideo(t, b, 61005, "仅库内昵称", "BV1cd411c7mD", "库内已有作品", may10, 2, mp4LibSeed, nil)

	// 1. Multi-account subscription whose subscription name differs from both Bilibili account names.
	subMulti, err := b.subs.Create("双号科技观察", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "61001", Name: "现用主号"},
		{Site: "bilibili", UID: "61002", Name: "科技副号"},
	}, subscription.DefaultSubRules())
	if err != nil {
		t.Fatalf("subs.Create(multi): %v", err)
	}
	// 2. Subscription covering override, sidecar, and library_name UID resolution sources.
	subExtra, err := b.subs.Create("覆盖与侧车订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "61003", Name: "覆盖账号"},
		{Site: "bilibili", UID: "61004", Name: "侧车账号"},
		{Site: "bilibili", UID: "61005", Name: "库名订阅账号"},
	}, subscription.DefaultSubRules())
	if err != nil {
		t.Fatalf("subs.Create(extra): %v", err)
	}
	// Mark completed fullCache sweep on 61001..61005 so they classify as ready.
	for _, uid := range []string{"61001", "61002", "61003", "61004", "61005"} {
		if err := b.subs.MarkFullCacheSweep("bilibili", uid, time.Now().Add(-2*time.Hour)); err != nil {
			t.Fatalf("MarkFullCacheSweep(%s): %v", uid, err)
		}
		if err := b.subs.RecordAccountWorks("bilibili", uid, 10); err != nil {
			t.Fatalf("RecordAccountWorks(%s): %v", uid, err)
		}
	}
	// 3. PendingAutoCache subscription (not swept yet).
	subPending, err := b.subs.Create("待首扫订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "61006", Name: "待首扫账号"},
	}, subscription.DefaultSubRules())
	if err != nil {
		t.Fatalf("subs.Create(pending): %v", err)
	}

	root := t.TempDir()
	// Account 1 (renamed folder "曾用旧名" -> library_sibling UID 61001 -> subMulti): 1 cached, 1 ready, 1 silent ready.
	writeTestFile(t, filepath.Join(root, "曾用旧名", "2024-05-10 已有兄弟视频", "1 正片.mp4"), mp4SibCached)
	writeTestFile(t, filepath.Join(root, "曾用旧名", "2024-05-10 已有兄弟视频", "1 正片.jpg"), coverSib)
	writeTestFile(t, filepath.Join(root, "曾用旧名", "2024-05-11 改名后新视频", "1 正片.mp4"), mp4SibNew)
	writeTestFile(t, filepath.Join(root, "曾用旧名", "2024-05-12 改名静音片段", "1 无音频.m4s"), m4sSilent)
	// Account 2 (folder "科技副号" -> subscription UID 61002 -> subMulti): 1 ready, 1 empty dir.
	writeTestFile(t, filepath.Join(root, "科技副号", "2024-05-13 副号新视频", "1 正片.mp4"), mp4Sub2)
	if err := os.MkdirAll(filepath.Join(root, "科技副号", "2024-05-14 副号空目录"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Extra subscription: override (61003), sidecar (61004), library_name (61005).
	writeTestFile(t, filepath.Join(root, "手工目录", "2024-05-15 覆盖条目", "1 正片.mp4"), mp4Override)
	writeTestFile(t, filepath.Join(root, "侧车目录", "2024-05-16 侧车条目", "1 正片.mp4"), mp4Sidecar)
	writeTestFile(t, filepath.Join(root, "侧车目录", "2024-05-16 侧车条目", "1 正片.info.json"),
		[]byte(`{"uploader_id":"61004","uploader":"侧车账号","title":"侧车条目"}`))
	writeTestFile(t, filepath.Join(root, "仅库内昵称", "2024-05-17 库名条目", "1 正片.mp4"), mp4LibName)
	// Pending subscription: 1 pending_auto_cache.
	writeTestFile(t, filepath.Join(root, "待首扫账号", "2024-05-18 待自动下载", "1 正片.mp4"), mp4Pending)
	// Unsubscribed: 1 synthetic local author + 1 unsubscribed numeric UID via sidecar.
	writeTestFile(t, filepath.Join(root, "纯本地未订阅作者", "2024-05-19 纯本地条目", "1 正片.mp4"), mp4UnsubSyn)
	writeTestFile(t, filepath.Join(root, "未订阅数字作者", "2024-05-20 未订阅数字条目", "1 正片.mp4"), mp4UnsubMid)
	writeTestFile(t, filepath.Join(root, "未订阅数字作者", "2024-05-20 未订阅数字条目", "1 正片.info.json"),
		[]byte(`{"uploader_id":"69999","uploader":"未订阅数字作者","title":"未订阅数字条目"}`))

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), root, LocalBilibiliScanOptions{
		AuthorUIDOverrides: map[string]string{"手工目录": "61003"},
	}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}

	// Verify candidate-level SubscriptionID/SubscriptionName across all 5 resolved UID sources + unsubscribed.
	byFolder := map[string][]LocalBilibiliCandidate{}
	for _, c := range plan.Candidates {
		byFolder[c.FolderAuthor] = append(byFolder[c.FolderAuthor], c)
	}
	expectSub := func(folder, wantSrc, wantSubID, wantSubName string) {
		t.Helper()
		list := byFolder[folder]
		if len(list) == 0 {
			t.Fatalf("missing candidates for folder %q", folder)
		}
		for _, c := range list {
			if c.UIDSource != wantSrc || c.SubscriptionID != wantSubID || c.SubscriptionName != wantSubName {
				t.Fatalf("folder %q (%s): src=%q subID=%q subName=%q, want src=%q subID=%q subName=%q",
					folder, c.Title, c.UIDSource, c.SubscriptionID, c.SubscriptionName, wantSrc, wantSubID, wantSubName)
			}
		}
	}
	expectSub("曾用旧名", LocalUIDSourceLibrarySibling, subMulti.ID, "双号科技观察")
	expectSub("科技副号", LocalUIDSourceSubscription, subMulti.ID, "双号科技观察")
	expectSub("手工目录", LocalUIDSourceOverride, subExtra.ID, "覆盖与侧车订阅")
	expectSub("侧车目录", LocalUIDSourceSidecar, subExtra.ID, "覆盖与侧车订阅")
	expectSub("仅库内昵称", LocalUIDSourceLibraryName, subExtra.ID, "覆盖与侧车订阅")
	expectSub("待首扫账号", LocalUIDSourceSubscription, subPending.ID, "待首扫订阅")
	expectSub("纯本地未订阅作者", LocalUIDSourceSynthetic, "", "")
	expectSub("未订阅数字作者", LocalUIDSourceSidecar, "", "")

	// Verify AuthorSummary carries SubscriptionID and SubscriptionName.
	authorByFolder := map[string]LocalBilibiliAuthorSummary{}
	for _, au := range plan.Authors {
		authorByFolder[au.FolderName] = au
	}
	if au := authorByFolder["曾用旧名"]; au.SubscriptionID != subMulti.ID || au.SubscriptionName != "双号科技观察" {
		t.Fatalf("author 曾用旧名 subscription = %q/%q, want %q/双号科技观察", au.SubscriptionID, au.SubscriptionName, subMulti.ID)
	}

	// Verify deterministic subscription ordering: subscribed by importable desc -> total desc -> name asc, then "未订阅" last.
	if len(plan.Subscriptions) != 4 {
		t.Fatalf("len(Subscriptions) = %d, want 4: %+v", len(plan.Subscriptions), plan.Subscriptions)
	}
	// 1. 双号科技观察: 3 importable (3 ready, 1 silent), 5 total (1 cached, 1 empty), 2 authors.
	s0 := plan.Subscriptions[0]
	if s0.Key != "sub:"+subMulti.ID || s0.SubscriptionID != subMulti.ID || s0.Name != "双号科技观察" ||
		s0.Unsubscribed || s0.PendingAutoCache || s0.AuthorCount != 2 || s0.TotalCount != 5 ||
		s0.ReadyCount != 3 || s0.SilentM4SCount != 1 || s0.AlreadyCachedCount != 1 || s0.EmptyDirCount != 1 {
		t.Fatalf("Subscriptions[0] = %+v", s0)
	}
	// 2. 覆盖与侧车订阅: 3 importable (3 ready), 3 total, 3 authors.
	s1 := plan.Subscriptions[1]
	if s1.Key != "sub:"+subExtra.ID || s1.Name != "覆盖与侧车订阅" ||
		s1.Unsubscribed || s1.AuthorCount != 3 || s1.TotalCount != 3 || s1.ReadyCount != 3 {
		t.Fatalf("Subscriptions[1] = %+v", s1)
	}
	// 3. 待首扫订阅: 1 importable (1 pending_auto_cache), 1 total, PendingAutoCache == true.
	s2 := plan.Subscriptions[2]
	if s2.Key != "sub:"+subPending.ID || s2.Name != "待首扫订阅" ||
		s2.Unsubscribed || !s2.PendingAutoCache || s2.PendingAutoCacheCount != 1 || s2.ReadyCount != 0 || s2.TotalCount != 1 {
		t.Fatalf("Subscriptions[2] = %+v", s2)
	}
	// 4. 未订阅: ALWAYS last even though it has 2 ready items (> s2's 1).
	s3 := plan.Subscriptions[3]
	if s3.Key != LocalImportUnsubscribedFilterKey || s3.SubscriptionID != "" || s3.Name != "未订阅" ||
		!s3.Unsubscribed || s3.AuthorCount != 2 || s3.ReadyCount != 2 || s3.TotalCount != 2 {
		t.Fatalf("Subscriptions[3] = %+v", s3)
	}

	// When every candidate belongs to a subscription, "unsubscribed" MUST be omitted.
	allSubRoot := t.TempDir()
	writeTestFile(t, filepath.Join(allSubRoot, "科技副号", "2024-05-21 仅已订阅", "1 正片.mp4"), mp4Sub2)
	jobAllSub, err := b.StartLocalBilibiliScan(allSubRoot, LocalBilibiliScanOptions{})
	if err != nil {
		t.Fatalf("StartLocalBilibiliScan(allSub): %v", err)
	}
	waitTransfer(t, b, jobAllSub.ID, TransferReady)
	planAllSub, ok := b.LocalBilibiliScanPlan(jobAllSub.ID)
	if !ok {
		t.Fatal("expected ready scan plan for all-subscribed scan")
	}
	if len(planAllSub.Subscriptions) != 1 || planAllSub.Subscriptions[0].Unsubscribed || planAllSub.Subscriptions[0].Key != "sub:"+subMulti.ID {
		t.Fatalf("all-subscribed Subscriptions = %+v, want only sub:%s", planAllSub.Subscriptions, subMulti.ID)
	}
	// Verify cloneLocalBilibiliScanPlan deep-copies Subscriptions slice.
	planAllSub.Subscriptions[0].Name = "mutated"
	planAllSub2, ok := b.LocalBilibiliScanPlan(jobAllSub.ID)
	if !ok || planAllSub2.Subscriptions[0].Name != "双号科技观察" {
		t.Fatalf("plan Subscriptions not deep-copied: got %+v", planAllSub2.Subscriptions)
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("expected zero network requests, got %d", httpCalls.Load())
	}
}

func keysOf(m map[string]LocalBilibiliCandidate) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestLocalImportSyntheticLegacyExcludedFromBackfillResumeAndProbe(t *testing.T) {
	t.Parallel()
	b, httpCalls := localImportTestBackend(t, nil)
	// Seed a mock logged-in Bilibili credential so Resume*AutoRecheck auth gate passes.
	if _, err := b.cred.SaveManual("SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatalf("SaveManual: %v", err)
	}

	// 1. Import a metadata-less local Bilibili video (generates synthetic legacy_<12hex>).
	srcRoot := t.TempDir()
	mp4Bytes := buildSyntheticLocalMP4(t, 60, true, false)
	writeTestFile(t, filepath.Join(srcRoot, "离线存档作者", "2024-06-15 离线合成视频", "1 正片.mp4"), mp4Bytes)

	plan, err := b.ScanLocalBilibiliVideos(context.Background(), srcRoot, LocalBilibiliScanOptions{}, nil)
	if err != nil {
		t.Fatalf("ScanLocalBilibiliVideos: %v", err)
	}
	if len(plan.Candidates) != 1 || !library.IsSyntheticLocalID(plan.Candidates[0].RawID) {
		t.Fatalf("expected 1 synthetic legacy_* candidate, got %+v", plan.Candidates)
	}
	legacyKey := plan.Candidates[0].ItemKey

	sum, err := b.ApplyLocalBilibiliImport(context.Background(), plan, LocalBilibiliImportOptions{}, nil)
	if err != nil || sum.Imported != 1 {
		t.Fatalf("ApplyLocalBilibiliImport: sum=%+v err=%v", sum, err)
	}

	// 2. Seed one real BVID video that is legitimately paused (positive control).
	realKey := seedLibraryVideo(t, b, 9001, "真实作者", "BV17x411w7KC", "真实暂停视频",
		time.Date(2024, 6, 16, 12, 0, 0, 0, localImportShanghaiLoc).Unix(), 2, mp4Bytes, nil)

	// 3. BackfillSummary MUST NOT count synthetic legacy_* items in PausedAutoRecheckItems or BilibiliItems.
	bfSum, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary: %v", err)
	}
	if bfSum.BilibiliItems != 0 || bfSum.PausedAutoRecheckItems != 1 {
		t.Fatalf("BackfillSummary = %+v, want BilibiliItems=0 PausedAutoRecheckItems=1 (excluding legacy_*)", bfSum)
	}

	// 4. ResumeItemAutoRecheck must reject synthetic legacy_* items cleanly.
	if _, err := b.ResumeItemAutoRecheck(legacyKey); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("ResumeItemAutoRecheck(legacy) err=%v, want ErrKindBadRequest", err)
	}

	// 5. ResumeAllAutoRecheck must resume ONLY the real BVID item, never synthetic legacy_*.
	resumed, err := b.ResumeAllAutoRecheck()
	if err != nil || resumed != 1 {
		t.Fatalf("ResumeAllAutoRecheck: resumed=%d err=%v, want resumed=1", resumed, err)
	}
	legacyMeta, ok, err := b.lib.GetItem(legacyKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(legacy): ok=%v err=%v", ok, err)
	}
	if !legacyMeta.SkipAutoRecheck {
		t.Fatal("ResumeAllAutoRecheck must not clear SkipAutoRecheck on synthetic legacy_* item")
	}
	realMeta, ok, err := b.lib.GetItem(realKey)
	if err != nil || !ok || realMeta.SkipAutoRecheck {
		t.Fatalf("expected real BVID item to be resumed, got ok=%v skip=%v err=%v", ok, realMeta.SkipAutoRecheck, err)
	}

	// 6. Simulate a future BilibiliVideoStandardVersion bump (or manually cleared SkipAutoRecheck):
	//    legacy_* item MUST STILL be hard-excluded from backfill scan, execution, and video probing with 0 HTTP calls!
	legacyMeta.SkipAutoRecheck = false
	legacyMeta.SkipAutoRecheckVersion = 0
	legacyMeta.CacheStandardVersion = 0
	if _, err := b.lib.SaveItemMetadataOnly(legacyMeta.ItemDir, legacyMeta); err != nil {
		t.Fatalf("SaveItemMetadataOnly(legacy): %v", err)
	}

	cands, paused, err := b.scanSiteBackfillCandidatesWithPaused(site.Bilibili, nil)
	if err != nil {
		t.Fatalf("scanSiteBackfillCandidatesWithPaused: %v", err)
	}
	for _, c := range cands {
		if c.ItemKey == legacyKey || c.IsSyntheticLocal() {
			t.Fatalf("synthetic legacy_* item leaked into backfill candidates: %+v", c)
		}
	}
	if paused != 0 {
		t.Fatalf("expected paused=0 after real item resumed, got %d", paused)
	}

	enq, postInspect, conflict, err := b.executeOneSiteBackfillItem(context.Background(), site.Bilibili, legacyMeta)
	if err != nil || !enq.probedNoTask || postInspect != nil || conflict != nil {
		t.Fatalf("executeOneSiteBackfillItem(legacy): enq=%+v post=%v conflict=%v err=%v", enq, postInspect != nil, conflict, err)
	}
	enq2, err := b.probeBilibiliCachedVideo(context.Background(), bilibili.UserVideoItem{BVID: legacyMeta.RawID, Title: legacyMeta.Title}, legacyMeta, CacheQueueOriginBackfill, legacyMeta.Author.Mid)
	if err != nil || !enq2.probedNoTask {
		t.Fatalf("probeBilibiliCachedVideo(legacy): enq=%+v err=%v", enq2, err)
	}
	if got := httpCalls.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP calls for synthetic legacy_* backfill/probe, got %d", got)
	}
}

func TestLocalImportFuzzyLibraryDedupCrossFolderOverlapAndLiveOverrides(t *testing.T) {
	t.Parallel()
	b, httpCalls := localImportTestBackend(t, nil)

	// Subscribed author (fullCache=false so items classify as Ready, not PendingAutoCache).
	sub, err := b.subs.Create("测试绑定订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "91001", Name: "新昵称作者"},
	}, subscription.SubRules{ScheduledCheck: true, FullCache: false})
	if err != nil {
		t.Fatalf("subs.Create: %v", err)
	}

	// Seed an existing cached video under mid=91001 with cover A and duration ~2s.
	mp4Lib := buildSyntheticLocalMP4(t, 60, true, false)
	covLib := buildSyntheticJPEG(t, 64, 36, 1)
	pubTs := time.Date(2025, 6, 10, 12, 0, 0, 0, localImportShanghaiLoc).Unix()
	libKey := seedLibraryVideo(t, b, 91001, "新昵称作者", "BV17x411w7KC", "测试高相似度标题", pubTs, 2, mp4Lib, covLib)

	// Build local directory with:
	// 1. Renamed author folder "旧昵称目录" containing:
	//    - same-day extended title + DIFFERENT cover bytes + DIFFERENT MP4 bytes (same duration 60 frames = 2s)
	//    - same-day completely different title (negative control -> must NOT be flagged as duplicate!)
	// 2. Overlapping cross-folder parts in "独立作者":
	//    - 2P folder: P1 (mp4A) + P2 (mp4B)
	//    - 1P folder: P1 (identical bytes to mp4A!) -> strict subset -> PossibleDuplicate!
	//    - Another 2P folder: P1 (mp4C) + P2 (identical bytes to mp4B!) -> partial overlap -> PossibleDuplicate!
	srcRoot := t.TempDir()
	mp4LocalSimilar := buildSyntheticLocalMP4(t, 60, true, true) // moov after mdat => distinct SHA from mp4Lib, same 2s duration
	covLocalDiff := buildSyntheticJPEG(t, 64, 36, 9)             // distinct cover bytes from covLib
	mp4Unrelated := buildSyntheticLocalMP4(t, 63, true, false)   // distinct SHA from mp4Lib (~2.1s, still within 1.5s)
	mp4Part1 := buildSyntheticLocalMP4(t, 45, true, false)
	mp4Part2 := buildSyntheticLocalMP4(t, 75, true, false)
	mp4Part3 := buildSyntheticLocalMP4(t, 90, true, false)

	writeTestFile(t, filepath.Join(srcRoot, "旧昵称目录", "2025-06-10 测试高相似度标题——扩展副标题", "1 正片.mp4"), mp4LocalSimilar)
	writeTestFile(t, filepath.Join(srcRoot, "旧昵称目录", "2025-06-10 测试高相似度标题——扩展副标题", "1 正片.jpg"), covLocalDiff)
	writeTestFile(t, filepath.Join(srcRoot, "旧昵称目录", "2025-06-10 完全不相关的日常记录", "1 正片.mp4"), mp4Unrelated)

	writeTestFile(t, filepath.Join(srcRoot, "独立作者", "2025-06-15 A合集双P", "1 第一段.mp4"), mp4Part1)
	writeTestFile(t, filepath.Join(srcRoot, "独立作者", "2025-06-15 A合集双P", "2 第二段.mp4"), mp4Part2)
	writeTestFile(t, filepath.Join(srcRoot, "独立作者", "2025-06-15 B单P重复切片", "1 第一段.mp4"), mp4Part1)
	writeTestFile(t, filepath.Join(srcRoot, "独立作者", "2025-06-15 C部分重叠双P", "1 第三段.mp4"), mp4Part3)
	writeTestFile(t, filepath.Join(srcRoot, "独立作者", "2025-06-15 C部分重叠双P", "2 第二段.mp4"), mp4Part2)

	// Start scan WITHOUT overrides first.
	job, err := b.StartLocalBilibiliScan(srcRoot, LocalBilibiliScanOptions{})
	if err != nil {
		t.Fatalf("StartLocalBilibiliScan: %v", err)
	}
	waitTransfer(t, b, job.ID, TransferReady)
	plan, ok := b.LocalBilibiliScanPlan(job.ID)
	if !ok {
		t.Fatal("expected ready scan plan")
	}

	byTitle := map[string]LocalBilibiliCandidate{}
	for _, c := range plan.Candidates {
		byTitle[c.Title] = c
	}

	// Before override: "旧昵称目录" is unmatched synthetic local_*, so fuzzy library dedup has no AuthorMid yet.
	simBefore := byTitle["测试高相似度标题——扩展副标题"]
	if simBefore.AuthorMid != 0 || simBefore.UIDSource != LocalUIDSourceSynthetic || simBefore.PossibleDuplicate {
		t.Fatalf("before override: expected synthetic non-dup candidate, got %+v", simBefore)
	}

	// Cross-folder overlap MUST already be detected:
	// A合集双P stays clean & selected; B单P重复切片 (subset) and C部分重叠双P (partial) are flagged & unchecked.
	if c := byTitle["A合集双P"]; c.PossibleDuplicate || !c.Selected {
		t.Fatalf("A合集双P should be clean & selected, got %+v", c)
	}
	if c := byTitle["B单P重复切片"]; !c.PossibleDuplicate || c.Selected || !strings.Contains(c.DuplicateHint, "A合集双P") {
		t.Fatalf("B单P重复切片 should be flagged as subset duplicate of A合集双P, got %+v", c)
	}
	if c := byTitle["C部分重叠双P"]; !c.PossibleDuplicate || c.Selected || !strings.Contains(c.DuplicateHint, "A合集双P") {
		t.Fatalf("C部分重叠双P should be flagged as partial overlap with A合集双P, got %+v", c)
	}
	if plan.PossibleDuplicateCount != 2 {
		t.Fatalf("PossibleDuplicateCount before override = %d, want 2", plan.PossibleDuplicateCount)
	}

	// Now apply live in-memory AuthorUIDOverrides binding "旧昵称目录" -> 91001!
	updated, err := b.UpdateLocalBilibiliScanOverrides(job.ID, map[string]string{"旧昵称目录": "91001"})
	if err != nil {
		t.Fatalf("UpdateLocalBilibiliScanOverrides: %v", err)
	}
	byTitleAfter := map[string]LocalBilibiliCandidate{}
	for _, c := range updated.Candidates {
		byTitleAfter[c.Title] = c
	}

	simAfter := byTitleAfter["测试高相似度标题——扩展副标题"]
	if simAfter.AuthorMid != 91001 || simAfter.UIDSource != LocalUIDSourceOverride || simAfter.SubscriptionID != sub.ID {
		t.Fatalf("after override: expected mid=91001 sub=%s, got %+v", sub.ID, simAfter)
	}
	if !simAfter.PossibleDuplicate || simAfter.Selected || simAfter.MatchedLibraryKey != libKey || !strings.Contains(simAfter.DuplicateHint, "BV17x411w7KC") {
		t.Fatalf("after override: expected fuzzy library PossibleDuplicate matching %s, got %+v", libKey, simAfter)
	}

	// Negative control: same author, same day, same duration, totally different title MUST remain clean & selected.
	unrelAfter := byTitleAfter["完全不相关的日常记录"]
	if unrelAfter.AuthorMid != 91001 || unrelAfter.PossibleDuplicate || !unrelAfter.Selected {
		t.Fatalf("negative control should stay clean & selected after override, got %+v", unrelAfter)
	}
	if updated.PossibleDuplicateCount != 3 {
		t.Fatalf("PossibleDuplicateCount after override = %d, want 3", updated.PossibleDuplicateCount)
	}
	if got := httpCalls.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP requests throughout scan & override re-classification, got %d", got)
	}
}
