package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

func TestBilibiliDynamicImageKeyAndSupersetPureDeletionReconciliation(t *testing.T) {
	t.Parallel()

	// 1. Bilibili CDN shard rotation, scheme upgrade, protocol-relative URLs,
	//    query/fragment, and @... processing suffixes all canonicalize identically.
	wantHdslb := "https://hdslb.com/bfs/new_dyn/synth_01.jpg"
	for _, raw := range []string{
		"http://i0.hdslb.com/bfs/new_dyn/synth_01.jpg@1000w_1000h.webp?foo=1#frag",
		"https://i1.hdslb.com/bfs/new_dyn/synth_01.jpg",
		"https://i2.hdslb.com/bfs/new_dyn/synth_01.jpg@640w.avif",
		"//i0.hdslb.com/bfs/new_dyn/synth_01.jpg?x-expires=1",
		"HTTPS://I2.HDSLB.COM/bfs/new_dyn/synth_01.jpg",
	} {
		if got := BilibiliDynamicImageKey(raw); got != wantHdslb {
			t.Fatalf("BilibiliDynamicImageKey(%q) = %q, want %q", raw, got, wantHdslb)
		}
	}
	if gotA, gotB := BilibiliDynamicImageKey("http://archive.biliimg.com/bfs/album/x.png@200w.webp"),
		BilibiliDynamicImageKey("https://i0.biliimg.com/bfs/album/x.png"); gotA != gotB || gotA != "https://biliimg.com/bfs/album/x.png" {
		t.Fatalf("biliimg shard keys mismatch: %q vs %q", gotA, gotB)
	}
	// Loopback preserves http scheme and port.
	if got := BilibiliDynamicImageKey("http://127.0.0.1:18080/bfs/new_dyn/a.jpg@200w.webp"); got != "http://127.0.0.1:18080/bfs/new_dyn/a.jpg" {
		t.Fatalf("loopback key = %q", got)
	}
	if BilibiliDynamicImageKey("http://127.0.0.1:18080/bfs/new_dyn/a.jpg") == BilibiliDynamicImageKey("http://127.0.0.1:19090/bfs/new_dyn/a.jpg") {
		t.Fatal("distinct loopback ports must not collide")
	}

	// 2. Distinct third-party hosts sharing the same path MUST remain distinct
	//    (and never collide with hdslb.com either).
	if BilibiliDynamicImageKey("https://cdn-a.example/img/01.jpg") == BilibiliDynamicImageKey("https://cdn-b.example/img/01.jpg") {
		t.Fatal("distinct third-party hosts with identical path must not collide")
	}
	if BilibiliDynamicImageKey("https://i0.hdslb.com/bfs/new_dyn/synth_01.jpg") == BilibiliDynamicImageKey("https://other.example/bfs/new_dyn/synth_01.jpg") {
		t.Fatal("hdslb.com key must not collide with unrelated host sharing /bfs/ path")
	}

	// 3. Superset enrichment: matches across Bilibili CDN shards + scheme upgrade,
	//    rejects unrelated host swap even with identical path.
	localShardImgs := []library.MediaFile{
		{Role: "image", Path: "images/01.jpg", Source: "http://i0.hdslb.com/bfs/new_dyn/a.jpg@640w.webp"},
	}
	if !IsSafeBilibiliDynamicSupersetEnrichment(
		[]string{"video:BV1DUP1", "video:BV1DUP1"},
		localShardImgs,
		[]string{"https://i2.hdslb.com/bfs/new_dyn/a.jpg", "https://i1.hdslb.com/bfs/new_dyn/b.jpg"},
		[]string{"video:BV1DUP1", "video:BV1NEW2"},
	) {
		t.Fatal("expected superset enrichment across Bilibili CDN shards and deduped videos")
	}
	localHostA := []library.MediaFile{
		{Role: "image", Path: "images/01.jpg", Source: "https://cdn-a.example/img/01.jpg"},
	}
	if IsSafeBilibiliDynamicSupersetEnrichment(
		nil,
		localHostA,
		[]string{"https://cdn-b.example/img/01.jpg", "https://cdn-b.example/img/02.jpg"},
		nil,
	) {
		t.Fatal("distinct host sharing identical path must NOT qualify as safe superset")
	}

	// 4. Pure deletion: matches across Bilibili CDN shards, rejects unrelated host swap.
	localThreeShard := []library.MediaFile{
		{Role: "image", Path: "images/01.jpg", Source: "http://i0.hdslb.com/bfs/new_dyn/a.jpg"},
		{Role: "image", Path: "images/02.jpg", Source: "https://i1.hdslb.com/bfs/new_dyn/b.jpg"},
		{Role: "image", Path: "images/03.jpg", Source: "https://i2.hdslb.com/bfs/new_dyn/c.jpg@800w.webp"},
	}
	idxs, ok := MatchBilibiliDynamicPureDeletion(
		localThreeShard,
		[]string{"video:BV1AAA", "video:BV1AAA", "video:BV1BBB"},
		[]string{"https://i2.hdslb.com/bfs/new_dyn/a.jpg@320w.webp", "https://i0.hdslb.com/bfs/new_dyn/c.jpg"},
		[]string{"video:BV1AAA"},
	)
	if !ok || len(idxs) != 2 || idxs[0] != 0 || idxs[1] != 2 {
		t.Fatalf("pure deletion across Bilibili shards = (%v, %v), want ([0 2], true)", idxs, ok)
	}
	localTwoHostA := []library.MediaFile{
		{Role: "image", Path: "images/01.jpg", Source: "https://cdn-a.example/img/01.jpg"},
		{Role: "image", Path: "images/02.jpg", Source: "https://cdn-a.example/img/02.jpg"},
	}
	if _, ok := MatchBilibiliDynamicPureDeletion(
		localTwoHostA,
		nil,
		[]string{"https://cdn-b.example/img/01.jpg"},
		nil,
	); ok {
		t.Fatal("distinct host sharing identical path must NOT qualify as pure deletion")
	}

	// 5. classifyBilibiliDynamicVsLocal honors both rules consistently.
	dir := t.TempDir()
	imgBytes := buildSynthJPEG(t, 32, 32)
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "images", "01.jpg"), imgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	localShardMeta := library.ItemMetadata{
		Site: "bilibili", Kind: "dynamic", ID: "dynamic:997101", Status: "complete",
		Title: "动态", Text: "正文", ItemDir: dir,
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: "http://i0.hdslb.com/bfs/new_dyn/a.jpg@640w.webp", Bytes: int64(len(imgBytes))},
		},
	}
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localShardMeta, site.DynamicItem{
		ID: "997101", Title: "动态", Text: "正文",
		Images: []site.DynamicMedia{{URL: "https://i2.hdslb.com/bfs/new_dyn/a.jpg"}},
	}, nil, nil); err != nil || isConflict {
		t.Fatalf("shard rotation triggered false conflict: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}

	localThirdPartyMeta := localShardMeta
	localThirdPartyMeta.Media = []library.MediaFile{
		{Role: "image", Path: "images/01.jpg", Source: "https://cdn-a.example/img/01.jpg", Bytes: int64(len(imgBytes))},
	}
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localThirdPartyMeta, site.DynamicItem{
		ID: "997101", Title: "动态", Text: "正文",
		Images: []site.DynamicMedia{{URL: "https://cdn-b.example/img/01.jpg"}},
	}, nil, nil); err != nil || !isConflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("third-party host swap must trigger ConflictReasonMedia: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}

	// 6. dedupeDynamicImages folds hdslb.com shards while keeping distinct third-party hosts separate.
	dedupedShards := dedupeDynamicImages([]site.DynamicMedia{
		{URL: "http://i0.hdslb.com/bfs/new_dyn/dup01.jpg@640w.webp"},
		{URL: "https://i2.hdslb.com/bfs/new_dyn/dup01.jpg", LiveURL: "https://upos-sz-mirrorcos.bilivideo.com/live01.mp4", Width: 1080, Height: 1440},
	})
	if len(dedupedShards) != 1 || dedupedShards[0].LiveURL == "" || dedupedShards[0].Width != 1080 {
		t.Fatalf("dedupeDynamicImages(hdslb shards) = %+v, want 1 merged item with LiveURL/dims", dedupedShards)
	}
	dedupedHosts := dedupeDynamicImages([]site.DynamicMedia{
		{URL: "https://cdn-a.example/img/01.jpg"},
		{URL: "https://cdn-b.example/img/01.jpg"},
	})
	if len(dedupedHosts) != 2 {
		t.Fatalf("dedupeDynamicImages(distinct third-party hosts) = %d items, want 2", len(dedupedHosts))
	}
}

func TestBilibiliDynamicStagedShardRotationReusesStillAndPreservesMotion(t *testing.T) {
	t.Parallel()
	imgA := buildSynthJPEG(t, 48, 36)
	imgB := buildSynthJPEG(t, 64, 48)
	motionBytes := buildSynthSingleMP4ForTest(t, 24)

	mux := http.NewServeMux()
	mux.HandleFunc("/bfs/new_dyn/shardB.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgB)
	})
	mgr, lib, srv := setupDownloadEnv(t, mux, 1)

	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// Seed existing complete Bilibili dynamic on disk with http://i0.hdslb.com source + local LivePhoto motion clip.
	const dynID = "997201"
	itemDir := filepath.Join(lib.CacheDir(), "bilibili", "5104", "dynamics", dynID)
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "images", "01.jpg"), imgA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "images", "01_live.mp4"), motionBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sumImgA := sha256.Sum256(imgA)
	sumMotion := sha256.Sum256(motionBytes)
	if _, err := lib.SaveItem(itemDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + dynID,
		Site:                 "bilibili",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "B站分片复测",
		Text:                 "B站分片复测正文",
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 5104, UID: "5104", Name: "UP5104"},
		Media: []library.MediaFile{
			{
				Role:   "image",
				Path:   "images/01.jpg",
				Bytes:  int64(len(imgA)),
				SHA256: hex.EncodeToString(sumImgA[:]),
				Source: "http://i0.hdslb.com/bfs/new_dyn/shardA.jpg",
				Width:  48,
				Height: 36,
				Motion: "images/01_live.mp4",
			},
			{
				Role:   "motion",
				Path:   "images/01_live.mp4",
				Bytes:  int64(len(motionBytes)),
				SHA256: hex.EncodeToString(sumMotion[:]),
				Source: "https://upos-sz-mirrorcos.bilivideo.com/liveA.mp4",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Enqueue shard-rotated superset: image 1 rotated to https://i2.hdslb.com with NO LiveURL
	// (unreachable over the test HTTP client, proving reuse!) + image 2 served by local mux.
	tk, err := mgr.EnqueueDynamic(runCtx, DynamicEnqueueRequest{
		DynamicID: dynID,
		Item: &site.DynamicItem{
			ID: dynID, Type: "DYNAMIC_TYPE_DRAW", TypeLabel: "图文动态",
			Author: site.AuthorInfo{Mid: 5104, Name: "UP5104"}, PubTs: 1700000000,
			Title: "B站分片复测", Text: "B站分片复测正文",
			Images: []site.DynamicMedia{
				{URL: "https://i2.hdslb.com/bfs/new_dyn/shardA.jpg", Width: 48, Height: 36},
				{URL: srv.URL + "/bfs/new_dyn/shardB.jpg", Width: 64, Height: 48},
			},
			CanonicalURL: "https://t.bilibili.com/" + dynID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WaitTasks(runCtx, tk.TaskID); err != nil {
		t.Fatalf("staged shard-rotated superset WaitTasks: %v", err)
	}

	got, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "dynamic", dynID))
	if err != nil || !ok {
		t.Fatalf("GetItem after shard-rotated superset: ok=%v err=%v", ok, err)
	}
	if got.Status != "complete" || len(got.Missing) != 0 {
		t.Fatalf("expected complete item after shard-rotated superset, got status=%q missing=%+v", got.Status, got.Missing)
	}
	var img01, img02, motion01 *library.MediaFile
	for i := range got.Media {
		mf := &got.Media[i]
		switch mf.Path {
		case "images/01.jpg":
			img01 = mf
		case "images/02.jpg":
			img02 = mf
		case "images/01_live.mp4":
			motion01 = mf
		}
	}
	if img01 == nil || img01.SHA256 != hex.EncodeToString(sumImgA[:]) {
		t.Fatalf("images/01.jpg was not reused across shard rotation: %+v", img01)
	}
	if img01.Motion != "images/01_live.mp4" || motion01 == nil || motion01.SHA256 != hex.EncodeToString(sumMotion[:]) {
		t.Fatalf("local LivePhoto motion clip was dropped on shard-rotated reuse: img01=%+v motion01=%+v", img01, motion01)
	}
	if img02 == nil {
		t.Fatalf("newly added images/02.jpg missing after superset: %+v", got.Media)
	}
	diskMotion, err := os.ReadFile(filepath.Join(got.ItemDir, "images", "01_live.mp4"))
	if err != nil || !bytes.Equal(diskMotion, motionBytes) {
		t.Fatalf("preserved motion file mismatch on disk: err=%v len=%d", err, len(diskMotion))
	}
}

func TestCompareWeiboVideoQualityPure(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	if up, down := CompareWeiboVideoQuality("", nil, VideoStreamMetrics{Width: 1920, Height: 1080}, now); up || down {
		t.Fatalf("nil local = (%v, %v), want (false, false)", up, down)
	}

	// 5% bitrate hysteresis: +2.5% is no-op, +10% upgrades, -10% downgrades.
	base := &library.DouyinVideoInfo{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2_000_000}
	if up, down := CompareWeiboVideoQuality("", base, VideoStreamMetrics{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2_050_000}, now); up || down {
		t.Fatalf("+2.5%% bitrate within 5%% hysteresis = (%v, %v), want (false, false)", up, down)
	}
	if up, down := CompareWeiboVideoQuality("", base, VideoStreamMetrics{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2_200_000}, now); !up || down {
		t.Fatalf("+10%% bitrate = (%v, %v), want (true, false)", up, down)
	}
	if up, down := CompareWeiboVideoQuality("", base, VideoStreamMetrics{Width: 1920, Height: 1080, FPS: 30, Bitrate: 1_800_000}, now); up || !down {
		t.Fatalf("-10%% bitrate = (%v, %v), want (false, true)", up, down)
	}

	// Dynamic range ranking beats bitrate at same resolution.
	if up, down := CompareWeiboVideoQuality("", base, VideoStreamMetrics{Width: 1920, Height: 1080, FPS: 30, Bitrate: 1_500_000, DynamicRange: "HDR10"}, now); !up || down {
		t.Fatalf("SDR->HDR10 = (%v, %v), want (true, false)", up, down)
	}
	hdrLocal := &library.DouyinVideoInfo{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2_000_000, DynamicRange: "HDR10"}
	if up, down := CompareWeiboVideoQuality("", hdrLocal, VideoStreamMetrics{Width: 1920, Height: 1080, FPS: 30, Bitrate: 3_000_000}, now); up || !down {
		t.Fatalf("HDR10->SDR = (%v, %v), want (false, true)", up, down)
	}

	// Checked ceiling suppresses re-upgrade loop without causing false downgrade against raw disk metrics.
	ceiled := &library.DouyinVideoInfo{
		Width: 1920, Height: 1080, FPS: 30, Bitrate: 2_000_000,
		CheckedWidth: 3840, CheckedHeight: 2160, CheckedFPS: 30, CheckedBitrate: 6_000_000,
		CheckedReason: library.WeiboCheckedReasonVerifiedCeiling,
		CheckedAt:     now.Add(-time.Hour).Format(time.RFC3339),
	}
	if up, down := CompareWeiboVideoQuality("", ceiled, VideoStreamMetrics{Width: 3840, Height: 2160, FPS: 30, Bitrate: 6_000_000}, now); up || down {
		t.Fatalf("checked 4K ceiling vs 4K remote = (%v, %v), want (false, false)", up, down)
	}
	if up, down := CompareWeiboVideoQuality("", ceiled, VideoStreamMetrics{Width: 3840, Height: 2160, FPS: 30, Bitrate: 8_000_000}, now); !up || down {
		t.Fatalf("remote 4K bitrate above checked 6Mbps ceiling = (%v, %v), want (true, false)", up, down)
	}
	if up, down := CompareWeiboVideoQuality("", ceiled, VideoStreamMetrics{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2_000_000}, now); up || down {
		t.Fatalf("checked 4K ceiling must not cause false downgrade on raw 1080p match = (%v, %v)", up, down)
	}
	if up, down := CompareWeiboVideoQuality("", ceiled, VideoStreamMetrics{Width: 1280, Height: 720, FPS: 30, Bitrate: 1_200_000}, now); up || !down {
		t.Fatalf("raw 1080p vs 720p remote must still downgrade = (%v, %v)", up, down)
	}

	// On-disk MP4 probe overrides inflated manifest bitrate.
	dir := t.TempDir()
	mp4Bytes := buildSynthSingleMP4ForTest(t, 60)
	if err := os.WriteFile(filepath.Join(dir, "video.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	probed, _, ok := ProbeWeiboLocalVideoInfo(dir, library.DouyinVideoInfo{File: "video.mp4"})
	if !ok || probed.Bitrate <= 0 {
		t.Fatalf("ProbeWeiboLocalVideoInfo failed: ok=%v probed=%+v", ok, probed)
	}
	inflated := &library.DouyinVideoInfo{
		Width:   probed.Width,
		Height:  probed.Height,
		FPS:     probed.FPS,
		Bitrate: probed.Bitrate * 5,
	}
	if up, down := CompareWeiboVideoQuality(dir, inflated, VideoStreamMetrics{
		Width:   probed.Width,
		Height:  probed.Height,
		FPS:     probed.FPS,
		Bitrate: probed.Bitrate * 2,
	}, now); !up || down {
		t.Fatalf("inflated manifest bitrate (%d vs disk %d) must upgrade to %d, got (%v, %v)",
			inflated.Bitrate, probed.Bitrate, probed.Bitrate*2, up, down)
	}
}

func TestWeiboHasLocalPlaceholderGIFAndLazyVerifier(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	if err := os.WriteFile(filepath.Join(dir, "images", "01.gif"), placeholderGIF, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "images", "02.jpg"), buildSynthJPEG(t, 64, 64), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a genuine 2-frame animated GIF (must NOT trigger placeholder detection).
	var animBuf bytes.Buffer
	pal := color.Palette{color.RGBA{R: 20, G: 80, B: 200, A: 255}, color.RGBA{R: 220, G: 60, B: 40, A: 255}}
	f1 := image.NewPaletted(image.Rect(0, 0, 32, 32), pal)
	f2 := image.NewPaletted(image.Rect(0, 0, 32, 32), pal)
	for i := range f2.Pix {
		f2.Pix[i] = 1
	}
	if err := gif.EncodeAll(&animBuf, &gif.GIF{Image: []*image.Paletted{f1, f2}, Delay: []int{10, 10}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "images", "03.gif"), animBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Non-GIF item invokes verifier 0 times.
	nonGIF := library.ItemMetadata{
		ItemDir: dir,
		Media:   []library.MediaFile{{Role: "image", Path: "images/02.jpg"}},
	}
	verifyCalls := 0
	if WeiboHasLocalPlaceholderGIFWithVerifier(nonGIF, func() (string, error) {
		verifyCalls++
		return library.ValidateItemDirRead(dir)
	}) {
		t.Fatal("non-GIF item must not report placeholder GIF")
	}
	if verifyCalls != 0 {
		t.Fatalf("non-GIF item invoked verifier %d times, want 0", verifyCalls)
	}

	// 2. Active placeholder GIF returns true.
	withPH := library.ItemMetadata{
		ItemDir: dir,
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.gif", Source: "https://wx1.sinaimg.cn/large/001dead.jpg"}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.gif"},
		},
	}
	if !WeiboHasLocalPlaceholderGIF(withPH) {
		t.Fatal("expected WeiboHasLocalPlaceholderGIF=true for active placeholder GIF")
	}

	// 3. Same placeholder GIF recorded as unavailable in Missing is skipped.
	withUnavailable := withPH
	withUnavailable.Missing = []library.MissingRecord{
		{Item: "page_01", Reason: WeiboImageUnavailableReason},
	}
	if WeiboHasLocalPlaceholderGIF(withUnavailable) {
		t.Fatal("unavailable-marked placeholder GIF must be skipped")
	}

	// 4. Genuine animated GIF referenced in both Media and NotePages returns false
	//    and verifies ItemDir lazily at most once.
	validGIF := library.ItemMetadata{
		ItemDir: dir,
		Media:   []library.MediaFile{{Role: "image", Path: "images/03.gif", GIF: true}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "gif", GIF: true, Image: "images/03.gif"},
		},
	}
	verifyCalls = 0
	var verifiedDir string
	if WeiboHasLocalPlaceholderGIFWithVerifier(validGIF, func() (string, error) {
		if verifiedDir == "" {
			verifyCalls++
			var err error
			verifiedDir, err = library.ValidateItemDirRead(dir)
			return verifiedDir, err
		}
		return verifiedDir, nil
	}) {
		t.Fatal("genuine animated GIF must not be flagged as placeholder")
	}
	if verifyCalls != 1 {
		t.Fatalf("valid GIF invoked verifier %d times, want 1", verifyCalls)
	}
}
