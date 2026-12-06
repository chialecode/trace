package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/storage"
)

func buildQuarantineTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 150, B: 230, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func findQuarantineDirs(t *testing.T, itemDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(itemDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", itemDir, err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), placeholderQuarantineDirPrefix) {
			dirs = append(dirs, e.Name())
		}
	}
	return dirs
}

// TestPlaceholderSignal3DoesNotTouchNonWeiboOrWeiboGIFSlot verifies issue #293:
// a local 480x360 single-frame grayscale GIF on a non-Weibo site (Bilibili,
// Douyin, X) OR on a Weibo GIF slot (manifest gif:true / .gif source URL) MUST
// NOT match Signal 3 and MUST survive auto-completion untouched even if the
// remote origin returns 404.
func TestPlaceholderSignal3DoesNotTouchNonWeiboOrWeiboGIFSlot(t *testing.T) {
	t.Parallel()
	gray480GIF := syntheticWeiboPlaceholderGIF480x360(t)
	graySum := sha256.Sum256(gray480GIF)
	graySHA := hex.EncodeToString(graySum[:])

	var originHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	mgr.SetImageCDNFallbackProviders(nil)
	dyPlanner := newFakeGenericWorkPlanner(site.Douyin)
	xPlanner := newFakeGenericWorkPlanner(site.X)
	wbPlanner := newFakeGenericWorkPlanner(site.Weibo)
	mgr.RegisterWorkPlanner(dyPlanner)
	mgr.RegisterWorkPlanner(xPlanner)
	mgr.RegisterWorkPlanner(wbPlanner)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// 1. Bilibili dynamic (non-Weibo, partial item so in-place findExistingValidImageSlot runs):
	const biliID = "993000000001"
	biliDir := filepath.Join(libStore.CacheDir(), "bilibili", "100293", "dynamics", biliID)
	if err := os.MkdirAll(filepath.Join(biliDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(biliDir, "images", "01.gif"), gray480GIF, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(biliDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + biliID, Site: "bilibili", Kind: "dynamic", Status: "partial",
		Title: "B 站单帧灰度 GIF", Text: "B 站单帧灰度 GIF",
		Author: library.ItemAuthor{Site: "bilibili", Mid: 100293, UID: "100293", Name: "SynthBili"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.gif", Bytes: int64(len(gray480GIF)), SHA256: graySHA, Width: 480, Height: 360, Source: srv.URL + "/bili/01.gif"},
		},
		Missing: []library.MissingRecord{{Item: "media", Reason: "旧补全占位"}},
	}); err != nil {
		t.Fatal(err)
	}
	tkBili, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
		DynamicID: biliID,
		Source:    "auto",
		Item: &bilibili.DynamicItem{
			ID:           biliID,
			Type:         "DYNAMIC_TYPE_DRAW",
			TypeLabel:    "图文动态",
			Author:       bilibili.AuthorInfo{Mid: 100293, Name: "SynthBili"},
			PubTs:        1763950000,
			Title:        "B 站单帧灰度 GIF",
			Text:         "B 站单帧灰度 GIF",
			CanonicalURL: "https://t.bilibili.com/" + biliID,
			Images:       []bilibili.DynamicMedia{{URL: srv.URL + "/bili/01.gif", Width: 480, Height: 360}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	doneBili := waitForTaskTerminal(t, mgr, tkBili.TaskID, 10*time.Second)
	if doneBili.Status != "completed" {
		t.Fatalf("Bilibili auto-completion status = %q (%q), want completed", doneBili.Status, doneBili.ErrorMessage)
	}
	gotBili, err := os.ReadFile(filepath.Join(biliDir, "images", "01.gif"))
	if err != nil || !bytes.Equal(gotBili, gray480GIF) {
		t.Fatalf("Bilibili local 480x360 grayscale GIF damaged or missing (err=%v len=%d)", err, len(gotBili))
	}

	// 2. Douyin note (non-Weibo, partial item so in-place findExistingValidImageSlot runs):
	const dyID = "7393000000000000001"
	dyDir := filepath.Join(libStore.CacheDir(), "douyin", "synthdy293", "works", dyID)
	if err := os.MkdirAll(filepath.Join(dyDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dyDir, "images", "01.gif"), gray480GIF, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(dyDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + dyID, Site: "douyin", Kind: "dynamic", Status: "partial",
		Title: "抖音单帧灰度 GIF", Desc: "抖音单帧灰度 GIF",
		Author: library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_synth_dy_293", Name: "SynthDY"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.gif", Bytes: int64(len(gray480GIF)), SHA256: graySHA, Width: 480, Height: 360},
		},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "dy_gif_01", Image: "images/01.gif", Width: 480, Height: 360}},
	}); err != nil {
		t.Fatal(err)
	}
	dyPlanner.setPlan(dyID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.Douyin, Kind: "dynamic", TargetID: dyID,
			AuthorUID: "MS4wLjABAAAA_synth_dy_293", AuthorName: "SynthDY",
			Title: "抖音单帧灰度 GIF", Desc: "抖音单帧灰度 GIF",
			Transport: localhostTransport(site.Douyin),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "dy_gif_01", Width: 480, Height: 360, ImageURLs: []string{srv.URL + "/dy/01.gif"}},
			},
		}, nil
	})
	tkDY, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: dyID, Source: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	doneDY := waitForTaskTerminal(t, mgr, tkDY.TaskID, 10*time.Second)
	if doneDY.Status != "completed" {
		t.Fatalf("Douyin auto-completion status = %q (%q), want completed", doneDY.Status, doneDY.ErrorMessage)
	}
	gotDY, err := os.ReadFile(filepath.Join(dyDir, "images", "01.gif"))
	if err != nil || !bytes.Equal(gotDY, gray480GIF) {
		t.Fatalf("Douyin local 480x360 grayscale GIF damaged or missing (err=%v len=%d)", err, len(gotDY))
	}

	// 3. X post (non-Weibo):
	const xID = "1993000000000000001"
	xDir := filepath.Join(libStore.CacheDir(), "x", "90000293", "posts", xID)
	if err := os.MkdirAll(filepath.Join(xDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xDir, "images", "01.gif"), gray480GIF, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(xDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + xID, Site: "x", Kind: "dynamic", Status: "partial",
		Title: "X 单帧灰度 GIF", Desc: "X 单帧灰度 GIF",
		Author: library.ItemAuthor{Site: "x", UID: "90000293", Name: "SynthX"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.gif", Bytes: int64(len(gray480GIF)), SHA256: graySHA, Width: 480, Height: 360},
		},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "x_gif_01", Image: "images/01.gif", Width: 480, Height: 360}},
	}); err != nil {
		t.Fatal(err)
	}
	xPlanner.setPlan(xID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, Kind: "dynamic", TargetID: xID,
			AuthorUID: "90000293", AuthorName: "SynthX",
			Title: "X 单帧灰度 GIF", Desc: "X 单帧灰度 GIF",
			Transport: localhostTransport(site.X),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "x_gif_01", Width: 480, Height: 360, ImageURLs: []string{srv.URL + "/x/01.gif"}},
			},
		}, nil
	})
	tkX, err := mgr.EnqueueXWork(ctx, XWorkEnqueueRequest{TargetID: xID, Source: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	doneX := waitForTaskTerminal(t, mgr, tkX.TaskID, 10*time.Second)
	if doneX.Status != "completed" {
		t.Fatalf("X auto-completion status = %q (%q), want completed", doneX.Status, doneX.ErrorMessage)
	}
	gotX, err := os.ReadFile(filepath.Join(xDir, "images", "01.gif"))
	if err != nil || !bytes.Equal(gotX, gray480GIF) {
		t.Fatalf("X local 480x360 grayscale GIF damaged or missing (err=%v len=%d)", err, len(gotX))
	}

	// 4. Weibo GIF slot (manifest gif:true, even with Status:"partial" triggering in-place findExistingValidImageSlot):
	const wbGifID = "5993000000000001"
	wbGifDir := filepath.Join(libStore.CacheDir(), "weibo", "2930000001", "posts", wbGifID)
	if err := os.MkdirAll(filepath.Join(wbGifDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbGifDir, "images", "01.gif"), gray480GIF, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(wbGifDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + wbGifID, Site: "weibo", Kind: "dynamic", Status: "partial",
		Title: "微博用户上传单帧灰度 GIF", Desc: "微博用户上传单帧灰度 GIF",
		Author: library.ItemAuthor{Site: "weibo", UID: "2930000001", Name: "SynthWB293"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.gif", Bytes: int64(len(gray480GIF)), SHA256: graySHA, Width: 480, Height: 360, GIF: true, Source: srv.URL + "/wb/user_gif.gif"},
		},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", GIF: true, MediaID: "wb_gif_01", Image: "images/01.gif", Width: 480, Height: 360}},
	}); err != nil {
		t.Fatal(err)
	}
	wbPlanner.setPlan(wbGifID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.Weibo, Kind: "dynamic", TargetID: wbGifID,
			AuthorUID: "2930000001", AuthorName: "SynthWB293",
			Title: "微博用户上传单帧灰度 GIF", Desc: "微博用户上传单帧灰度 GIF",
			Transport: localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "gif", MediaID: "wb_gif_01", Width: 480, Height: 360, ImageURLs: []string{srv.URL + "/wb/user_gif.gif"}},
			},
		}, nil
	})
	tkWB, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: wbGifID, Source: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	doneWB := waitForTaskTerminal(t, mgr, tkWB.TaskID, 10*time.Second)
	if doneWB.Status != "completed" {
		t.Fatalf("Weibo GIF slot auto-completion status = %q (%q), want completed", doneWB.Status, doneWB.ErrorMessage)
	}
	gotWB, err := os.ReadFile(filepath.Join(wbGifDir, "images", "01.gif"))
	if err != nil || !bytes.Equal(gotWB, gray480GIF) {
		t.Fatalf("Weibo GIF slot 480x360 grayscale GIF damaged or missing (err=%v len=%d)", err, len(gotWB))
	}

	if hits := originHits.Load(); hits != 0 {
		t.Fatalf("expected 0 origin refetch requests for valid non-Weibo/GIF-slot 480x360 GIFs, got %d", hits)
	}
}

// TestPlaceholderQuarantineBeforeReplaceSucceedsAndCleansQuarantine verifies that
// a Weibo non-GIF suspected placeholder image on disk is moved into an item-internal
// ".trace-quarantine-<ts>-<token>/" directory BEFORE refetching (never deleted early),
// and ONLY deleted AFTER the replacement image has been downloaded and verified valid.
func TestPlaceholderQuarantineBeforeReplaceSucceedsAndCleansQuarantine(t *testing.T) {
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	phSum := sha256.Sum256(placeholderGIF)
	realJPG := syntheticJPEGMini()

	const targetID = "5993000000000010"

	var (
		mu                   sync.Mutex
		events               []string
		sawQuarantinedAtHTTP bool
		quarantineDirName    string
		itemDir              string
	)
	prevHook := testQuarantineHook
	testQuarantineHook = func(event, origPath, quarantinePath string) error {
		mu.Lock()
		events = append(events, event)
		if event == "after_move" {
			// Verify quarantine directory matches .trace-quarantine-YYYYMMDD-HHMMSS-<8hex> and IsTempName.
			rel, err := filepath.Rel(itemDir, quarantinePath)
			if err == nil {
				top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
				quarantineDirName = top
			}
		}
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { testQuarantineHook = prevHook })

	mux := http.NewServeMux()
	mux.HandleFunc("/wb/replaced.jpg", func(w http.ResponseWriter, r *http.Request) {
		// At the exact moment the replacement HTTP request arrives, the suspected
		// placeholder MUST already be safely inside .trace-quarantine-*/images/01.gif
		// with exact original bytes (never deleted before replacement succeeds!).
		dirs := findQuarantineDirs(t, itemDir)
		if len(dirs) == 1 {
			qBytes, err := os.ReadFile(filepath.Join(itemDir, dirs[0], "images", "01.gif"))
			if err == nil && bytes.Equal(qBytes, placeholderGIF) {
				mu.Lock()
				sawQuarantinedAtHTTP = true
				mu.Unlock()
			}
		}
		serveRangeBytes(w, r, realJPG, "image/jpeg", 0, nil)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	mgr.SetImageCDNFallbackProviders(nil)
	wbPlanner := newFakeGenericWorkPlanner(site.Weibo)
	mgr.RegisterWorkPlanner(wbPlanner)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// Seed a partial Weibo item with only a suspected placeholder on disk (forces in-place quarantine path).
	itemDir = filepath.Join(libStore.CacheDir(), "weibo", "2930000010", "posts", targetID)
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "images", "01.gif"), placeholderGIF, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + targetID, Site: "weibo", Kind: "dynamic", Status: "partial",
		Title: "微博占位图隔离替换成功", Desc: "微博占位图隔离替换成功",
		Author: library.ItemAuthor{Site: "weibo", UID: "2930000010", Name: "SynthWB293"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.gif", Bytes: int64(len(placeholderGIF)), SHA256: hex.EncodeToString(phSum[:]), Width: 1080, Height: 1440},
		},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "wb_ph_replace_01", Image: "images/01.gif", Width: 1080, Height: 1440}},
		Missing:   []library.MissingRecord{{Item: "page_01", Reason: "旧占位图待替换"}},
	}); err != nil {
		t.Fatal(err)
	}

	wbPlanner.setPlan(targetID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.Weibo, Kind: "dynamic", TargetID: targetID,
			AuthorUID: "2930000010", AuthorName: "SynthWB293",
			Title: "微博占位图隔离替换成功", Desc: "微博占位图隔离替换成功",
			Transport: localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "wb_ph_replace_01", Width: 1080, Height: 1440, ImageURLs: []string{srv.URL + "/wb/replaced.jpg"}},
			},
		}, nil
	})

	tk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: targetID, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
	if done.Status != "completed" {
		t.Fatalf("status = %q (%q), want completed", done.Status, done.ErrorMessage)
	}

	mu.Lock()
	gotSawQ := sawQuarantinedAtHTTP
	gotQName := quarantineDirName
	gotEvents := append([]string(nil), events...)
	mu.Unlock()

	if !gotSawQ {
		t.Fatal("suspected placeholder was not safely present in .trace-quarantine-*/images/01.gif during refetch")
	}
	if !strings.HasPrefix(gotQName, placeholderQuarantineDirPrefix) || !storage.IsTempName(gotQName) {
		t.Fatalf("quarantine dir name %q must start with %q and satisfy storage.IsTempName", gotQName, placeholderQuarantineDirPrefix)
	}
	if strings.Join(gotEvents, ",") != "before_move,after_move,before_commit_delete" {
		t.Fatalf("unexpected quarantine lifecycle order: %v", gotEvents)
	}
	// After verified replacement succeeded, old placeholder and quarantine dir must be cleaned up.
	if _, err := os.Stat(filepath.Join(itemDir, "images", "01.gif")); !os.IsNotExist(err) {
		t.Fatalf("old images/01.gif must be removed after verified replacement (statErr=%v)", err)
	}
	if leftover := findQuarantineDirs(t, itemDir); len(leftover) != 0 {
		t.Fatalf("quarantine dirs must be cleaned up after verified replacement, leftover=%v", leftover)
	}
	gotNew, err := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg"))
	if err != nil || !bytes.Equal(gotNew, realJPG) {
		t.Fatalf("new verified replacement images/01.jpg mismatch (err=%v len=%d)", err, len(gotNew))
	}
	meta, ok, err := libStore.GetItem("weibo:dynamic:" + targetID)
	if err != nil || !ok || meta.Status != "complete" || len(meta.Missing) != 0 || len(meta.NotePages) != 1 || meta.NotePages[0].Image != "images/01.jpg" {
		t.Fatalf("unexpected manifest after replacement: ok=%v err=%v status=%q missing=%+v pages=%+v", ok, err, meta.Status, meta.Missing, meta.NotePages)
	}
}

// TestPlaceholderQuarantineRestoresOnRefetchFailureAndNeverDeletes verifies that
// when refetching a Weibo non-GIF suspected placeholder fails (404, placeholder
// again, HTTP 500/network error, or even a simulated restore rename failure),
// the original file NEVER vanishes from disk, its manifest registration remains
// intact, and the missing/failure reason is recorded truthfully without faking complete.
func TestPlaceholderQuarantineRestoresOnRefetchFailureAndNeverDeletes(t *testing.T) {
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	phSum := sha256.Sum256(placeholderGIF)

	mux := http.NewServeMux()
	mux.HandleFunc("/wb/not_found.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/wb/placeholder_again.jpg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, placeholderGIF, "image/gif", 0, nil)
	})
	mux.HandleFunc("/wb/network_error.jpg", func(w http.ResponseWriter, r *http.Request) {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusBadGateway)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	mgr.SetImageCDNFallbackProviders(nil)
	wbPlanner := newFakeGenericWorkPlanner(site.Weibo)
	mgr.RegisterWorkPlanner(wbPlanner)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	seedWeiboSuspected := func(targetID, initialStatus string) string {
		t.Helper()
		itemDir := filepath.Join(libStore.CacheDir(), "weibo", "2930000020", "posts", targetID)
		if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "images", "01.gif"), placeholderGIF, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: "dynamic:" + targetID, Site: "weibo", Kind: "dynamic", Status: initialStatus,
			Title: "重取失败保留测试 " + targetID, Desc: "重取失败保留测试 " + targetID,
			Author: library.ItemAuthor{Site: "weibo", UID: "2930000020", Name: "SynthWB293"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.gif", Bytes: int64(len(placeholderGIF)), SHA256: hex.EncodeToString(phSum[:]), Width: 1080, Height: 1440},
			},
			NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "wb_fail_" + targetID, Image: "images/01.gif", Width: 1080, Height: 1440}},
		}); err != nil {
			t.Fatal(err)
		}
		return itemDir
	}

	cases := []struct {
		name          string
		targetID      string
		initialStatus string // "partial" exercises in-place quarantine+restore; "complete" exercises staged swap
		urlPath       string
		wantReasonSub string
	}{
		{name: "in_place_404", targetID: "5993000000000021", initialStatus: "partial", urlPath: "/wb/not_found.jpg", wantReasonSub: "下载失败"},
		{name: "in_place_placeholder_again", targetID: "5993000000000022", initialStatus: "partial", urlPath: "/wb/placeholder_again.jpg", wantReasonSub: WeiboImageUnavailableReason},
		{name: "in_place_network_error", targetID: "5993000000000026", initialStatus: "partial", urlPath: "/wb/network_error.jpg", wantReasonSub: "下载失败"},
		{name: "staged_404", targetID: "5993000000000023", initialStatus: "complete", urlPath: "/wb/not_found.jpg", wantReasonSub: "下载失败"},
		{name: "staged_placeholder_again", targetID: "5993000000000024", initialStatus: "complete", urlPath: "/wb/placeholder_again.jpg", wantReasonSub: WeiboImageUnavailableReason},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			itemDir := seedWeiboSuspected(tc.targetID, tc.initialStatus)
			wbPlanner.setPlan(tc.targetID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
				return WorkDownloadPlan{
					Site: site.Weibo, Kind: "dynamic", TargetID: tc.targetID,
					AuthorUID: "2930000020", AuthorName: "SynthWB293",
					Title: "重取失败保留测试 " + tc.targetID, Desc: "重取失败保留测试 " + tc.targetID,
					Transport: localhostTransport(site.Weibo),
					Pages: []PlannedNotePage{
						{Index: 1, Kind: "image", MediaID: "wb_fail_" + tc.targetID, Width: 1080, Height: 1440, ImageURLs: []string{srv.URL + tc.urlPath}},
					},
				}, nil
			})
			tk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: tc.targetID, Source: "manual"})
			if err != nil {
				t.Fatal(err)
			}
			done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
			if done.Status != "partial" {
				t.Fatalf("status = %q (%q), want partial", done.Status, done.ErrorMessage)
			}
			gotBytes, readErr := os.ReadFile(filepath.Join(itemDir, "images", "01.gif"))
			if readErr != nil || !bytes.Equal(gotBytes, placeholderGIF) {
				t.Fatalf("original images/01.gif vanished or corrupted on %s (err=%v len=%d)", tc.name, readErr, len(gotBytes))
			}
			if leftover := findQuarantineDirs(t, itemDir); len(leftover) != 0 {
				t.Fatalf("expected empty quarantine dir cleaned after successful restore, leftover=%v", leftover)
			}
			meta, ok, err := libStore.GetItem("weibo:dynamic:" + tc.targetID)
			if err != nil || !ok {
				t.Fatalf("GetItem: ok=%v err=%v", ok, err)
			}
			if meta.Status != "partial" || len(meta.Missing) != 1 || !strings.Contains(meta.Missing[0].Reason, tc.wantReasonSub) {
				t.Fatalf("manifest must be partial with truthful missing reason %q, got status=%q missing=%+v", tc.wantReasonSub, meta.Status, meta.Missing)
			}
			if len(meta.NotePages) != 1 || meta.NotePages[0].Image != "images/01.gif" || meta.NotePages[0].GIF {
				t.Fatalf("manifest must retain original images/01.gif registration (GIF=false), got pages=%+v", meta.NotePages)
			}
			hasMediaReg := false
			for _, mf := range meta.Media {
				if mf.Role == "image" && mf.Path == "images/01.gif" {
					hasMediaReg = true
					break
				}
			}
			if !hasMediaReg {
				t.Fatalf("manifest Media lost registration for preserved images/01.gif: %+v", meta.Media)
			}
		})
	}

	// 5. Non-Weibo (Bilibili) Signal 1 suspected placeholder (.jpg URL with local 1-frame GIF)
	// on refetch 404 MUST preserve the original file & manifest registration and record partial/missing
	// on BOTH the staged dynamic path and the in-place downloadBilibiliImageStaged quarantine path!
	t.Run("bilibili_signal1_preserves_and_quarantines_on_404", func(t *testing.T) {
		const biliSig1ID = "993000000027"
		biliDir := filepath.Join(libStore.CacheDir(), "bilibili", "100293", "dynamics", biliSig1ID)
		if err := os.MkdirAll(filepath.Join(biliDir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(biliDir, "images", "01.gif"), placeholderGIF, 0o600); err != nil {
			t.Fatal(err)
		}
		seededMeta := library.ItemMetadata{
			Version: 1, ID: "dynamic:" + biliSig1ID, Site: "bilibili", Kind: "dynamic", Status: "partial",
			Title: "B 站信号 1 隔离恢复", Text: "B 站信号 1 隔离恢复",
			Author: library.ItemAuthor{Site: "bilibili", Mid: 100293, UID: "100293", Name: "SynthBili"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.gif", Bytes: int64(len(placeholderGIF)), SHA256: hex.EncodeToString(phSum[:]), Width: 800, Height: 600, Source: srv.URL + "/wb/not_found.jpg"},
			},
			Missing: []library.MissingRecord{{Item: "media", Reason: "旧补全"}},
		}
		if _, err := libStore.SaveItem(biliDir, seededMeta); err != nil {
			t.Fatal(err)
		}

		// 5a. Staged dynamic task preserves original file & manifest entry while recording partial/missing.
		tk, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
			DynamicID: biliSig1ID,
			Source:    "manual",
			Item: &bilibili.DynamicItem{
				ID:           biliSig1ID,
				Type:         "DYNAMIC_TYPE_DRAW",
				TypeLabel:    "图文动态",
				Author:       bilibili.AuthorInfo{Mid: 100293, Name: "SynthBili"},
				PubTs:        1763950000,
				Title:        "B 站信号 1 隔离恢复",
				Text:         "B 站信号 1 隔离恢复",
				CanonicalURL: "https://t.bilibili.com/" + biliSig1ID,
				Images:       []bilibili.DynamicMedia{{URL: srv.URL + "/wb/not_found.jpg", Width: 800, Height: 600}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
		if done.Status != "partial" {
			t.Fatalf("status = %q (%q), want partial", done.Status, done.ErrorMessage)
		}
		got, err := os.ReadFile(filepath.Join(biliDir, "images", "01.gif"))
		if err != nil || !bytes.Equal(got, placeholderGIF) {
			t.Fatalf("Bilibili local file vanished or corrupted on 404 refetch (err=%v len=%d)", err, len(got))
		}
		meta, ok, err := libStore.GetItem("bilibili:dynamic:" + biliSig1ID)
		if err != nil || !ok || meta.Status != "partial" || len(meta.Missing) == 0 || len(meta.Media) != 1 || meta.Media[0].Path != "images/01.gif" {
			t.Fatalf("unexpected Bilibili manifest after restore: ok=%v err=%v status=%q missing=%+v media=%+v", ok, err, meta.Status, meta.Missing, meta.Media)
		}

		// 5b. Direct in-place downloadBilibiliImageStaged moves suspected file to .trace-quarantine-* and restores on 404.
		var sawMove, sawRestore atomic.Bool
		prevHook := testQuarantineHook
		testQuarantineHook = func(event, _, _ string) error {
			switch event {
			case "after_move":
				sawMove.Store(true)
			case "before_restore":
				sawRestore.Store(true)
			}
			return nil
		}
		defer func() { testQuarantineHook = prevHook }()

		inPlaceTask := &Task{Site: "bilibili", Kind: "dynamic", TargetID: biliSig1ID, ItemDir: biliDir}
		if _, dlErr := mgr.downloadBilibiliImageStaged(ctx, inPlaceTask, biliDir, meta, true, "image", "images/01.jpg", srv.URL+"/wb/not_found.jpg", 800, 600, false); dlErr == nil {
			t.Fatal("expected 404 error from in-place downloadBilibiliImageStaged")
		}
		if !sawMove.Load() || !sawRestore.Load() {
			t.Fatalf("expected quarantine move+restore on in-place Bilibili Signal 1 404, got move=%v restore=%v", sawMove.Load(), sawRestore.Load())
		}
		gotAfter, err := os.ReadFile(filepath.Join(biliDir, "images", "01.gif"))
		if err != nil || !bytes.Equal(gotAfter, placeholderGIF) {
			t.Fatalf("in-place Bilibili file not restored intact (err=%v len=%d)", err, len(gotAfter))
		}
		if leftover := findQuarantineDirs(t, biliDir); len(leftover) != 0 {
			t.Fatalf("expected quarantine dir cleaned after restore, got %v", leftover)
		}
	})

	// Subcase: simulated restore rename failure -> quarantined file MUST NEVER be deleted
	// and MUST remain safely inside .trace-quarantine-<ts>-<token>/images/01.gif!
	t.Run("restore_failure_preserves_quarantine_copy", func(t *testing.T) {
		const targetID = "5993000000000025"
		itemDir := seedWeiboSuspected(targetID, "partial")

		prevHook := testQuarantineHook
		testQuarantineHook = func(event, _, _ string) error {
			if event == "before_restore" {
				return errors.New("simulated rename lock on restore")
			}
			return nil
		}
		defer func() { testQuarantineHook = prevHook }()

		wbPlanner.setPlan(targetID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
			return WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: targetID,
				AuthorUID: "2930000020", AuthorName: "SynthWB293",
				Title: "恢复受阻保留隔离副本", Desc: "恢复受阻保留隔离副本",
				Transport: localhostTransport(site.Weibo),
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "wb_fail_" + targetID, Width: 1080, Height: 1440, ImageURLs: []string{srv.URL + "/wb/not_found.jpg"}},
				},
			}, nil
		})
		tk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: targetID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
		if done.Status != "partial" {
			t.Fatalf("status = %q (%q), want partial", done.Status, done.ErrorMessage)
		}
		qDirs := findQuarantineDirs(t, itemDir)
		if len(qDirs) != 1 {
			t.Fatalf("expected 1 quarantine dir preserved on restore failure, got %v", qDirs)
		}
		qBytes, err := os.ReadFile(filepath.Join(itemDir, qDirs[0], "images", "01.gif"))
		if err != nil || !bytes.Equal(qBytes, placeholderGIF) {
			t.Fatalf("quarantined file damaged or deleted when restore failed (err=%v len=%d)", err, len(qBytes))
		}
	})
}

// TestStockSelfHealPreviouslyMissingSlotRetriesAndRecoversViaCDNFallback verifies
// issue #293 stock self-heal: when a previously deleted placeholder already left
// a missing record in item.json, the slot remains retryable (NeedsCompletion == true)
// and recovers via DEC-075 public CDN cache fallback when origin still returns 404/placeholder.
func TestStockSelfHealPreviouslyMissingSlotRetriesAndRecoversViaCDNFallback(t *testing.T) {
	t.Parallel()
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	recoveredPNG := buildQuarantineTestPNG(t, 640, 480)

	var fallbackHits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.URL.Hostname())
		if host == "fallback-cdn.example" && strings.HasPrefix(r.URL.Path, "/web/0id_/") {
			fallbackHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(recoveredPNG)))
			_, _ = w.Write(recoveredPNG)
			return
		}
		if strings.HasSuffix(host, ".sinaimg.cn") {
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Length", strconv.Itoa(len(placeholderGIF)))
			_, _ = w.Write(placeholderGIF)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	mgr.SetImageCDNFallbackProviders([]site.PublicImageCDNProvider{
		{
			Name:           "wayback-test",
			AllowedDomains: []string{"fallback-cdn.example"},
			MaxRedirects:   2,
			BuildURL: func(_ *url.URL, clean string) (string, bool) {
				return "https://fallback-cdn.example/web/0id_/" + clean, true
			},
		},
	})

	wbPlanner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(wbPlanner)

	const mid = "5993000000000030"
	itemKey := "weibo:dynamic:" + mid
	itemDir := filepath.Join(libStore.CacheDir(), "weibo", "2930000030", "posts", mid)
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Seed a previously-deleted placeholder slot: no images/01.* on disk, Missing record present.
	seeded, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + mid, Site: "weibo", Kind: "dynamic", Status: "partial",
		Title: "存量已删占位图槽位可经 CDN 回退补回", Desc: "存量已删占位图槽位可经 CDN 回退补回",
		Author:    library.ItemAuthor{Site: "weibo", UID: "2930000030", Name: "SynthWB293"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "wb_stock_missing_01", Width: 640, Height: 480}},
		Missing:   []library.MissingRecord{{Item: "page_01", Reason: "第 01 张" + WeiboImageUnavailableReason}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !library.NeedsCompletion(seeded) {
		t.Fatal("previously missing slot must remain retryable (NeedsCompletion == true)")
	}

	wbPlanner.setPlan(mid, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.Weibo,
			ItemKey:    itemKey,
			TargetID:   mid,
			Kind:       "image_note",
			AuthorUID:  "2930000030",
			AuthorName: "SynthWB293",
			Title:      "存量已删占位图槽位可经 CDN 回退补回",
			PubTs:      1763950000,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", Width: 640, Height: 480, ImageURLs: []string{"https://wx1.sinaimg.cn/large/001SynthStockMissing01.jpg"}},
			},
			Media: site.WeiboMediaTransport("TRACE-Test-UA", false),
		}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: mid, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
	if done.Status != "completed" {
		t.Fatalf("stock self-heal retry status = %q (%q), want completed via DEC-075 CDN fallback", done.Status, done.ErrorMessage)
	}
	if fallbackHits.Load() == 0 {
		t.Fatal("expected DEC-075 public CDN fallback provider to be queried")
	}
	got, err := os.ReadFile(filepath.Join(itemDir, "images", "01.png"))
	if err != nil || !bytes.Equal(got, recoveredPNG) {
		t.Fatalf("recovered images/01.png mismatch (err=%v len=%d)", err, len(got))
	}
	after, ok, err := libStore.GetItem(itemKey)
	if err != nil || !ok || after.Status != "complete" || len(after.Missing) != 0 || len(after.NotePages) != 1 || after.NotePages[0].Image != "images/01.png" {
		t.Fatalf("unexpected manifest after stock recovery: ok=%v err=%v status=%q missing=%+v pages=%+v", ok, err, after.Status, after.Missing, after.NotePages)
	}
}

func TestPreserveValidPreviousImagesDoesNotResurrectGIFReplacedByMP4(t *testing.T) {
	t.Parallel()
	itemDir := t.TempDir()
	stageDir := filepath.Join(itemDir, ".trace-stage-test-gif-mp4")
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stageDir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}

	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)
	realStillPNG := buildQuarantineTestPNG(t, 640, 480)
	realCoverPNG := buildQuarantineTestPNG(t, 320, 240)
	fakeMP4 := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'}

	// Old manifest has:
	// - images/01.gif (Role="image"): placeholder GIF on slot 1, now replaced by images/01.mp4
	// - images/02.png (Role="image"): genuine LivePhoto still on slot 2 (paired with images/02_live.mp4)
	// - images/03.png (Role="cover"): video cover on slot 3 (paired with images/03.mp4)
	writeFile := func(full string, data []byte) (int64, string) {
		t.Helper()
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
		sha, sz, err := hashFileSHA256(full)
		if err != nil {
			t.Fatal(err)
		}
		return sz, sha
	}
	gifSz, gifSHA := writeFile(filepath.Join(itemDir, "images", "01.gif"), placeholderGIF)
	liveImgSz, liveImgSHA := writeFile(filepath.Join(itemDir, "images", "02.png"), realStillPNG)
	covSz, covSHA := writeFile(filepath.Join(itemDir, "images", "03.png"), realCoverPNG)

	mp4Sz1, mp4SHA1 := writeFile(filepath.Join(stageDir, "images", "01.mp4"), fakeMP4)
	mp4Sz2, mp4SHA2 := writeFile(filepath.Join(stageDir, "images", "02_live.mp4"), fakeMP4)
	mp4Sz3, mp4SHA3 := writeFile(filepath.Join(stageDir, "images", "03.mp4"), fakeMP4)

	previous := library.ItemMetadata{
		Version: 1,
		Site:    string(site.Weibo),
		Kind:    "image_note",
		ID:      "5000000293099",
		ItemDir: itemDir,
		Status:  "complete",
		Media: []library.MediaFile{
			{Path: "images/01.gif", Role: "image", Bytes: gifSz, SHA256: gifSHA, Width: 480, Height: 360, Source: "https://wx1.sinaimg.cn/large/001ReplacedByMP4.jpg"},
			{Path: "images/02.png", Role: "image", Bytes: liveImgSz, SHA256: liveImgSHA, Width: 640, Height: 480, Source: "https://wx1.sinaimg.cn/large/002LiveStill.png"},
			{Path: "images/03.png", Role: "cover", Bytes: covSz, SHA256: covSHA, Width: 320, Height: 240, Source: "https://wx1.sinaimg.cn/large/003VideoCover.png"},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.gif", Width: 480, Height: 360},
			{Index: 2, Kind: "live_photo", Image: "images/02.png", Width: 640, Height: 480},
			{Index: 3, Kind: "video", Cover: "images/03.png", Width: 320, Height: 240},
		},
	}

	// New stage result replaced slot 1 with images/01.mp4 (GIFVideoURL), has LivePhoto motion
	// images/02_live.mp4 (suppose still image refetch failed), and video images/03.mp4 (cover refetch failed).
	newMedia := []library.MediaFile{
		{Path: "images/01.mp4", Role: "video", Bytes: mp4Sz1, SHA256: mp4SHA1, Width: 640, Height: 480},
		{Path: "images/02_live.mp4", Role: "video", Bytes: mp4Sz2, SHA256: mp4SHA2, Width: 640, Height: 480},
		{Path: "images/03.mp4", Role: "video", Bytes: mp4Sz3, SHA256: mp4SHA3, Width: 640, Height: 480},
	}
	newPages := []library.NotePageRecord{
		{Index: 1, Kind: "gif", Video: "images/01.mp4", GIF: true, Width: 640, Height: 480},
		{Index: 2, Kind: "live_photo", Motion: "images/02_live.mp4", Width: 640, Height: 480},
		{Index: 3, Kind: "video", Video: "images/03.mp4", Width: 640, Height: 480},
	}

	outMedia, outPages := preserveValidPreviousImagesForStage(itemDir, stageDir, previous, true, newMedia, newPages)

	hasPath := func(p string) bool {
		for _, mf := range outMedia {
			if mf.Path == p {
				return true
			}
		}
		return false
	}
	if hasPath("images/01.gif") {
		t.Fatalf("replaced images/01.gif MUST NOT be resurrected when images/01.mp4 replaces slot 1; media=%+v", outMedia)
	}
	if _, err := os.Stat(filepath.Join(stageDir, "images", "01.gif")); !os.IsNotExist(err) {
		t.Fatalf("replaced images/01.gif MUST NOT be copied into stageDir, stat err=%v", err)
	}
	if !hasPath("images/02.png") {
		t.Fatalf("LivePhoto still images/02.png must be preserved (images/02_live.mp4 has distinct stem); media=%+v", outMedia)
	}
	if !hasPath("images/03.png") {
		t.Fatalf("video cover images/03.png (Role=cover) must be preserved when images/03.mp4 is present; media=%+v", outMedia)
	}
	if outPages[0].Image != "" || outPages[0].Video != "images/01.mp4" {
		t.Fatalf("slot 1 page should remain video-only MP4, got %+v", outPages[0])
	}
	if outPages[1].Image != "images/02.png" {
		t.Fatalf("slot 2 LivePhoto page should retain preserved still images/02.png, got %+v", outPages[1])
	}

	// Also verify findExistingValidImageSlotWithSuspected respects hintURL ending in .gif
	// even when manifest mf.Source is empty and mf.GIF is false (protects legacy GIF slots
	// against both Signal 2 and Signal 3).
	gifHintDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gifHintDir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	hintGIFSz, hintGIFSHA := writeFile(filepath.Join(gifHintDir, "images", "01.gif"), placeholderGIF)
	hintPrev := library.ItemMetadata{
		Version: 1,
		Site:    string(site.Weibo),
		Kind:    "image_note",
		ID:      "5000000293097",
		ItemDir: gifHintDir,
		Status:  "complete",
		Media: []library.MediaFile{
			{Path: "images/01.gif", Role: "image", Bytes: hintGIFSz, SHA256: hintGIFSHA, Width: 480, Height: 360},
		},
	}
	var mgr Manager
	keptHint, susHint, okHint := mgr.findExistingValidImageSlotWithSuspected(
		&Task{Site: string(site.Weibo)},
		gifHintDir,
		hintPrev,
		true,
		"image",
		"images/01",
		"https://wx1.sinaimg.cn/large/001LegacyGifHint.gif",
		800, 600,
		false,
	)
	if !okHint || keptHint == nil || susHint != nil {
		t.Fatalf("legacy GIF slot identified via hintURL=.gif must be preserved valid (ok=%v kept=%v sus=%v)", okHint, keptHint, susHint)
	}

	// Also verify legacy no-NotePages unavailable placeholder slot skips infinite backfill loop.
	legacyMeta := library.ItemMetadata{
		Version: 1,
		Site:    string(site.Weibo),
		Kind:    "image_note",
		ID:      "5000000293098",
		ItemDir: itemDir,
		Status:  "partial",
		Media: []library.MediaFile{
			{Path: "images/01.gif", Role: "image", Bytes: gifSz, SHA256: gifSHA, Width: 480, Height: 360, Source: "https://wx1.sinaimg.cn/large/001LegacyDead.jpg"},
		},
		Missing: []library.MissingRecord{
			{Item: "page_01", Reason: WeiboImageUnavailableReason},
		},
	}
	if weiboBackfillHasUnresolvedV6Defects(legacyMeta) {
		t.Fatalf("legacy no-NotePages manifest with preserved unavailable placeholder in Missing must not trigger infinite backfill loop")
	}
}
