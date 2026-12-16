package companion

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
)

func TestThumbCacheHotMemSingleflightPassthroughAndEviction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tc := newThumbCache(dir)

	// 1. Large PNG resized to 480 & 2560; concurrent requests coalesce via singleflight.
	pngPath := filepath.Join(dir, "big.png")
	img := image.NewRGBA(image.Rect(0, 0, 1200, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1200; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 180, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pngPath, pngBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	const nConc = 6
	var wg sync.WaitGroup
	results := make([][]byte, nConc)
	errs := make([]error, nConc)
	for i := 0; i < nConc; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = tc.GetOrBuildContext(context.Background(), "item-1", "big.png", pngPath, 480)
		}(i)
	}
	wg.Wait()
	for i := 0; i < nConc; i++ {
		if errs[i] != nil || len(results[i]) == 0 {
			t.Fatalf("worker %d err=%v len=%d", i, errs[i], len(results[i]))
		}
		if !bytes.Equal(results[i], results[0]) {
			t.Fatalf("worker %d bytes diverged from coalesced result", i)
		}
	}
	cfg, fmtName, err := image.DecodeConfig(bytes.NewReader(results[0]))
	if err != nil || fmtName != "jpeg" || cfg.Width != 480 || cfg.Height != 320 {
		t.Fatalf("resized thumb = (%dx%d %s, err=%v), want 480x320 jpeg", cfg.Width, cfg.Height, fmtName, err)
	}

	// 2. ?w=2560 viewer resize is cached in hot RAM LRU and invalidated cleanly on InvalidateItem.
	viewBytes, err := tc.GetOrBuildContext(context.Background(), "item-1", "big.png", pngPath, 2560)
	if err != nil || len(viewBytes) == 0 {
		t.Fatalf("2560 build failed: %v", err)
	}
	tc.mu.Lock()
	hotBefore := len(tc.hotMap)
	tc.mu.Unlock()
	if hotBefore < 2 {
		t.Fatalf("expected >=2 hot RAM cache entries, got %d", hotBefore)
	}
	tc.InvalidateItem("item-1")
	tc.mu.Lock()
	hotAfter := len(tc.hotMap)
	tc.mu.Unlock()
	if hotAfter != 0 {
		t.Fatalf("InvalidateItem left %d hot entries", hotAfter)
	}

	// 3. Already-sized JPEG fast-path pass-through returns identical bytes without re-encoding.
	smallJPEG := synthJPEG(320, 200)
	jpgPath := filepath.Join(dir, "small.jpg")
	if err := os.WriteFile(jpgPath, smallJPEG, 0o600); err != nil {
		t.Fatal(err)
	}
	passBytes, err := tc.GetOrBuildContext(context.Background(), "item-2", "small.jpg", jpgPath, 480)
	if err != nil {
		t.Fatalf("small JPEG GetOrBuildContext failed: %v", err)
	}
	if !bytes.Equal(passBytes, smallJPEG) {
		t.Fatalf("expected fast-path JPEG pass-through without re-encode (got %d vs %d bytes)", len(passBytes), len(smallJPEG))
	}

	// 4. Pre-canceled context aborts immediately.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := tc.GetOrBuildContext(cctx, "item-3", "big.png", pngPath, 480); err == nil {
		t.Fatal("expected canceled context error")
	}

	// 5. Tracked disk LRU eviction respects small maxBytes budget.
	tcSmall := newThumbCache(t.TempDir())
	tcSmall.maxBytes = int64(len(smallJPEG)) * 2
	for i := 0; i < 5; i++ {
		if _, err := tcSmall.GetOrBuildContext(context.Background(), fmt.Sprintf("ev-%d", i), "small.jpg", jpgPath, 480); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	tcSmall.mu.Lock()
	finalDiskBytes := tcSmall.diskBytes
	tcSmall.mu.Unlock()
	if finalDiskBytes > tcSmall.maxBytes {
		t.Fatalf("diskBytes = %d exceeded maxBytes = %d", finalDiskBytes, tcSmall.maxBytes)
	}
}

func TestMediaGzipTextAssetsAndETagIfRangePreservesNoStore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	backend := newTestCompanionBackend(t, true)
	defer backend.Close()

	cacheDir := backend.Locations().DefaultCacheDir
	vDir := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1TRANSFER01")
	if err := os.MkdirAll(vDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Large compressible danmaku XML (~35 KiB) + binary MP4 (8 KiB).
	var dmBuf strings.Builder
	dmBuf.WriteString(`<?xml version="1.0" encoding="UTF-8"?><i>`)
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&dmBuf, `<d p="%d.5,1,25,16777215,1732600000,0,abcdef,1">测试高密度弹幕传输压缩效果 %d</d>`, i, i)
	}
	dmBuf.WriteString(`</i>`)
	danmakuBytes := []byte(dmBuf.String())
	mp4Bytes := bytes.Repeat([]byte("MP4-BINARY-FRAME"), 512) // 8192 bytes

	if err := os.WriteFile(filepath.Join(vDir, "P01.danmaku.xml"), danmakuBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vDir, "P01.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	meta, err := backend.LibraryStore().SaveItem(vDir, library.ItemMetadata{
		Version: 1,
		ID:      "BV1TRANSFER01",
		Site:    "bilibili",
		Kind:    "video",
		Status:  "complete",
		Title:   "传输优化测试视频",
		URL:     "https://www.bilibili.com/video/BV1TRANSFER01",
		PubTs:   1732600000,
		Author:  library.ItemAuthor{Site: "bilibili", UID: "1001", Mid: 1001, Name: "UP"},
		Media: []library.MediaFile{
			{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hexSHA256(mp4Bytes)},
			{Role: "danmaku", Path: "P01.danmaku.xml", Bytes: int64(len(danmakuBytes)), SHA256: hexSHA256(danmakuBytes)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(ManagerOptions{
		DataDir:            filepath.Join(root, "data"),
		Channel:            companionapi.ChannelDev,
		NodeName:           "TransferPC",
		Version:            "0.2.0-dev",
		Backend:            backend,
		ListenOverrides:    []string{"127.0.0.1"},
		AdvertiseOverrides: []string{"127.0.0.1"},
		SleepInhibitor:     &mockSleepInhibitor{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(companionapi.ByeReasonExit)

	port := pickFreeLoopbackPort(t)
	if err := mgr.ApplySettings(true, port); err != nil {
		t.Fatal(err)
	}
	_, token, err := mgr.Store().AddDevice("Phone", "Pixel", "android", companionapi.ChannelDev, "127.0.0.1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	baseURL := fmt.Sprintf("https://127.0.0.1:%d", port)
	phone := newPinnedPhoneClient(mgr.Status().Fingerprint, baseURL)
	// Disable Go automatic gunzip on a separate raw transport to inspect wire Content-Encoding & size.
	rawTr := phone.httpCli.Transport.(*http.Transport).Clone()
	rawTr.DisableCompression = true
	rawCli := &http.Client{Timeout: 5 * time.Second, Transport: rawTr}

	doWire := func(path string, hdrs map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(companionapi.HeaderProtocol, companionapi.ProtocolVersion)
		req.Header.Set("Authorization", "Bearer "+token)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := rawCli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, body
	}

	// 1. Danmaku XML with Accept-Encoding: gzip -> compressed wire response + no-store + exact gunzip.
	dmPath := companionapi.MediaPath(meta.ItemKey, "P01.danmaku.xml")
	respGZ, gzBody := doWire(dmPath, map[string]string{"Accept-Encoding": "gzip"})
	if respGZ.StatusCode != http.StatusOK || respGZ.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("danmaku gzip status=%d encoding=%q", respGZ.StatusCode, respGZ.Header.Get("Content-Encoding"))
	}
	if respGZ.Header.Get("Cache-Control") != "no-store" || respGZ.Header.Get("Vary") != "Accept-Encoding" {
		t.Fatalf("unexpected headers: cc=%q vary=%q", respGZ.Header.Get("Cache-Control"), respGZ.Header.Get("Vary"))
	}
	if gzETag := respGZ.Header.Get("ETag"); !strings.HasSuffix(gzETag, `-gz"`) {
		t.Fatalf("expected gzip representation ETag ending in -gz\", got %q", gzETag)
	}
	if len(gzBody) >= len(danmakuBytes)/3 {
		t.Fatalf("expected strong gzip compression on danmaku XML: wire=%d orig=%d", len(gzBody), len(danmakuBytes))
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzBody))
	if err != nil {
		t.Fatal(err)
	}
	unpacked, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(unpacked, danmakuBytes) {
		t.Fatalf("gunzipped danmaku mismatch: err=%v len=%d want=%d", err, len(unpacked), len(danmakuBytes))
	}

	// 2. Danmaku XML with Range header -> MUST NOT gzip (206 raw byte range).
	respRangeDM, dmSlice := doWire(dmPath, map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-37"})
	if respRangeDM.StatusCode != http.StatusPartialContent || respRangeDM.Header.Get("Content-Encoding") != "" {
		t.Fatalf("range danmaku status=%d enc=%q", respRangeDM.StatusCode, respRangeDM.Header.Get("Content-Encoding"))
	}
	if !bytes.Equal(dmSlice, danmakuBytes[:38]) {
		t.Fatalf("range danmaku bytes mismatch: %q", string(dmSlice))
	}

	// 3. Binary MP4 with Accept-Encoding: gzip -> NEVER gzipped, strong ETag + If-Range supported.
	mp4Path := companionapi.MediaPath(meta.ItemKey, "P01.mp4")
	respMP4, bodyMP4 := doWire(mp4Path, map[string]string{"Accept-Encoding": "gzip"})
	if respMP4.StatusCode != http.StatusOK || respMP4.Header.Get("Content-Encoding") != "" {
		t.Fatalf("mp4 status=%d enc=%q", respMP4.StatusCode, respMP4.Header.Get("Content-Encoding"))
	}
	if !bytes.Equal(bodyMP4, mp4Bytes) {
		t.Fatalf("mp4 body mismatch: len=%d", len(bodyMP4))
	}
	etag := respMP4.Header.Get("ETag")
	if etag == "" || strings.HasPrefix(etag, "W/") {
		t.Fatalf("expected strong ETag on MP4, got %q", etag)
	}
	if respMP4.Header.Get("Accept-Ranges") != "bytes" || respMP4.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected MP4 headers: ar=%q cc=%q", respMP4.Header.Get("Accept-Ranges"), respMP4.Header.Get("Cache-Control"))
	}

	// Matching If-Range -> 206; mismatched If-Range -> 200 full file.
	respHit, sliceHit := doWire(mp4Path, map[string]string{"Range": "bytes=16-47", "If-Range": etag})
	if respHit.StatusCode != http.StatusPartialContent || !bytes.Equal(sliceHit, mp4Bytes[16:48]) {
		t.Fatalf("matching If-Range got status=%d len=%d", respHit.StatusCode, len(sliceHit))
	}
	respMiss, fullMiss := doWire(mp4Path, map[string]string{"Range": "bytes=16-47", "If-Range": `"stale-etag"`})
	if respMiss.StatusCode != http.StatusOK || !bytes.Equal(fullMiss, mp4Bytes) {
		t.Fatalf("mismatched If-Range got status=%d len=%d", respMiss.StatusCode, len(fullMiss))
	}
}

func TestLivePreviewIncrementalFMP4ScanMatchesFullScan(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	partPath := filepath.Join(dir, "part-001.mp4.part")

	initB, frags := buildSyntheticFMP4(5)
	var written []byte
	written = append(written, initB...)
	written = append(written, frags[0]...)
	written = append(written, frags[1]...)
	if err := os.WriteFile(partPath, written, 0o600); err != nil {
		t.Fatal(err)
	}

	info := service.LiveRecordingPreviewInfo{PartPath: partPath, PartIndex: 1}
	s1, err := scanLivePartSnapshot(partPath, info)
	if err != nil || len(s1.frags) != 2 || s1.committedEnd != int64(len(written)) {
		t.Fatalf("step 1 scan = (%+v, %v)", s1, err)
	}

	// Second call on unchanged file hits cache and matches identically.
	s1Cached, err := scanLivePartSnapshot(partPath, info)
	if err != nil || len(s1Cached.frags) != 2 || s1Cached.committedEnd != s1.committedEnd {
		t.Fatalf("cached scan = (%+v, %v)", s1Cached, err)
	}

	// Append frag 2 + half of frag 3 (incomplete trailing box).
	written = append(written, frags[2]...)
	halfFrag3 := frags[3][:len(frags[3])/2]
	partial := append(append([]byte(nil), written...), halfFrag3...)
	if err := os.WriteFile(partPath, partial, 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := scanLivePartSnapshot(partPath, info)
	if err != nil || len(s2.frags) != 3 || s2.committedEnd != int64(len(written)) {
		t.Fatalf("step 2 incremental scan with trailing partial = (%+v, %v), want 3 frags committed=%d", s2, err, len(written))
	}

	// Complete frag 3 + add frag 4.
	written = append(written, frags[3]...)
	written = append(written, frags[4]...)
	if err := os.WriteFile(partPath, written, 0o600); err != nil {
		t.Fatal(err)
	}
	s3, err := scanLivePartSnapshot(partPath, info)
	if err != nil {
		t.Fatalf("step 3 scan failed: %v", err)
	}

	// Compare incremental result against a brand-new full scan from offset 0.
	f, err := os.Open(partPath)
	if err != nil {
		t.Fatal(err)
	}
	full, err := scanLiveFMP4(f, int64(len(written)))
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if s3.initEnd != full.initEnd || s3.committedEnd != full.committedEnd || len(s3.frags) != len(full.frags) {
		t.Fatalf("incremental=%+v != full=%+v", s3, full)
	}
	for i := range full.frags {
		if s3.frags[i] != full.frags[i] {
			t.Fatalf("frag[%d] mismatch: incremental=%+v full=%+v", i, s3.frags[i], full.frags[i])
		}
	}

	// Truncating below 16 bytes must evict the stale scan cache entry so a fresh
	// recording at the same path cannot inherit old cached fragments.
	if err := os.WriteFile(partPath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	sEmpty, err := scanLivePartSnapshot(partPath, info)
	if err != nil || sEmpty.initEnd != 0 || len(sEmpty.frags) != 0 {
		t.Fatalf("truncated scan = (%+v, %v), want empty", sEmpty, err)
	}
	liveScanMu.Lock()
	_, stillCached := liveScanCache[filepath.Clean(partPath)]
	liveScanMu.Unlock()
	if stillCached {
		t.Fatal("expected liveScanCache entry to be evicted after truncation")
	}
}

func BenchmarkThumbCacheHotRAMHit(b *testing.B) {
	dir := b.TempDir()
	tc := newThumbCache(dir)
	pngPath := filepath.Join(dir, "bench.png")
	img := image.NewRGBA(image.Rect(0, 0, 1200, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1200; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(pngPath, buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	data, err := tc.GetOrBuildContext(context.Background(), "bili:bench", "cover.png", pngPath, 480)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tc.GetOrBuildContext(context.Background(), "bili:bench", "cover.png", pngPath, 480); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLivePreviewIncrementalScan(b *testing.B) {
	dir := b.TempDir()
	partPath := filepath.Join(dir, "bench.mp4.part")
	initB, frags := buildSyntheticFMP4(200)
	var written []byte
	written = append(written, initB...)
	for _, fr := range frags {
		written = append(written, fr...)
	}
	if err := os.WriteFile(partPath, written, 0o600); err != nil {
		b.Fatal(err)
	}
	info := service.LiveRecordingPreviewInfo{PartPath: partPath, PartIndex: 1}
	if _, err := scanLivePartSnapshot(partPath, info); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := scanLivePartSnapshot(partPath, info); err != nil {
			b.Fatal(err)
		}
	}
}
