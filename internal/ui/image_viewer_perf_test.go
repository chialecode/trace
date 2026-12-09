package ui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

type countingViewerBackend struct {
	service.BackendAPI
	mu               sync.Mutex
	getItemCalls     int
	getMetaOnlyCalls int
	mediaPathRels    []string
	mediaPathBlock   <-chan struct{}
	mediaPathStarted chan string
}

func (b *countingViewerBackend) GetLibraryItem(key string) (library.ItemMetadata, bool, error) {
	b.mu.Lock()
	b.getItemCalls++
	b.mu.Unlock()
	return b.BackendAPI.GetLibraryItem(key)
}

func (b *countingViewerBackend) GetLibraryItemMetaOnly(key string) (library.ItemMetadata, bool, error) {
	b.mu.Lock()
	b.getMetaOnlyCalls++
	b.mu.Unlock()
	return b.BackendAPI.GetLibraryItemMetaOnly(key)
}

func (b *countingViewerBackend) MediaPath(key, relPath string) (string, error) {
	b.mu.Lock()
	b.mediaPathRels = append(b.mediaPathRels, relPath)
	block := b.mediaPathBlock
	started := b.mediaPathStarted
	b.mu.Unlock()
	if started != nil {
		select {
		case started <- relPath:
		default:
		}
	}
	if block != nil {
		<-block
	}
	return b.BackendAPI.MediaPath(key, relPath)
}

func (b *countingViewerBackend) snapshot() (getItem, getMetaOnly int, mediaRels []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.getItemCalls, b.getMetaOnlyCalls, append([]string(nil), b.mediaPathRels...)
}

func (b *countingViewerBackend) resetCounts() {
	b.mu.Lock()
	b.getItemCalls = 0
	b.getMetaOnlyCalls = 0
	b.mediaPathRels = nil
	b.mu.Unlock()
}

func seedMultiImageSavedItem(t *testing.T, app *App, idSuffix string, count, w, h int) (library.ItemMetadata, []string) {
	t.Helper()
	b := app.backend.(*service.Backend)
	if !b.HasAnyLogin() {
		if _, err := b.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
			t.Fatalf("ImportCookie: %v", err)
		}
	}
	cacheDir := b.GetSettings().CacheDir
	itemDir := filepath.Join(cacheDir, "weibo", "1000000002", "posts", "500000000001"+idSuffix)
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := makeValidColoredPNGBytes(t, w, h, color.RGBA{R: 70, G: 130, B: 200, A: 255})
	sum := sha256.Sum256(raw)
	sumHex := hex.EncodeToString(sum[:])

	rels := make([]string, count)
	media := make([]library.MediaFile, count)
	pages := make([]library.NotePageRecord, count)
	for i := 0; i < count; i++ {
		rel := fmt.Sprintf("images/%02d.png", i+1)
		rels[i] = rel
		if err := os.WriteFile(filepath.Join(itemDir, filepath.FromSlash(rel)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		media[i] = library.MediaFile{
			Role:   "image",
			Path:   rel,
			Bytes:  int64(len(raw)),
			SHA256: sumHex,
			Width:  w,
			Height: h,
		}
		pages[i] = library.NotePageRecord{
			Index:  i + 1,
			Kind:   "image",
			Image:  rel,
			Width:  w,
			Height: h,
		}
	}
	saved, err := b.LibraryStore().SaveItem(itemDir, library.ItemMetadata{
		Version:      1,
		ID:           "dynamic:500000000001" + idSuffix,
		Site:         "weibo",
		Kind:         "dynamic",
		Status:       "complete",
		Title:        "多图性能测试 " + idSuffix,
		Text:         "多图性能测试 " + idSuffix,
		DynamicType:  "draw",
		TypeLabel:    "图文",
		URL:          "https://weibo.com/1000000002/O0001" + idSuffix,
		PubTs:        1764001000,
		DirectCached: true,
		Author:       library.ItemAuthor{Site: "weibo", UID: "1000000002", Name: "性能测试博主"},
		Media:        media,
		NotePages:    pages,
	})
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	return saved, rels
}

func waitForPostedUntil(t *testing.T, posted <-chan func(), cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		select {
		case fn := <-posted:
			fn()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func TestImageViewerOpensCurrentSlideFirstWithoutUIThreadMediaPathStorm(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	saved, rels := seedMultiImageSavedItem(t, app, "01", 10, 48, 36)

	block := make(chan struct{})
	cb := &countingViewerBackend{
		BackendAPI:       app.backend,
		mediaPathBlock:   block,
		mediaPathStarted: make(chan string, 16),
	}
	app.backend = cb
	posted := make(chan func(), 16)
	app.dispatch = func(fn func()) { posted <- fn }

	// Click slide 4 (0-based) in a 10-image post.
	app.openPostImageViewer(saved.ItemKey, "weibo", nil, rels, nil, 4)

	// Verify UI thread never called GetLibraryItem or MediaPath synchronously, and
	// background image loading never triggers the foreground "正在加载…" banner.
	getItem, getMetaOnly, _ := cb.snapshot()
	if getItem != 0 {
		t.Fatalf("openPostImageViewer called GetLibraryItem %d times, want 0 (must use GetLibraryItemMetaOnly)", getItem)
	}
	if getMetaOnly != 1 {
		t.Fatalf("openPostImageViewer called GetLibraryItemMetaOnly %d times, want 1", getMetaOnly)
	}
	if app.hasForegroundPending() {
		t.Fatal("image viewer background decode unexpectedly set hasForegroundPending() = true")
	}

	// First off-thread MediaPath request MUST be the clicked slide (images/05.png).
	select {
	case firstRel := <-cb.mediaPathStarted:
		if firstRel != "images/05.png" {
			t.Fatalf("first MediaPath call = %q, want clicked slide images/05.png", firstRel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("clicked slide decode did not start off-thread")
	}

	// Unblock worker and run ONLY the first callback: slide 4 must be ready immediately
	// before any sibling finishes decoding.
	close(block)
	select {
	case fn := <-posted:
		fn()
	case <-time.After(2 * time.Second):
		t.Fatal("clicked slide did not dispatch completion")
	}
	if app.ImageViewer.Bitmaps[4] == nil {
		t.Fatal("expected clicked slide Bitmaps[4] to be populated by the first callback")
	}
	for _, distant := range []int{0, 1, 2, 7, 8, 9} {
		if app.ImageViewer.Bitmaps[distant] != nil {
			t.Fatalf("distant slide %d unexpectedly decoded on open", distant)
		}
	}

	// Drain neighbor prefetch callbacks (slides 5 and 3) and confirm distant slides are untouched.
	waitForPostedUntil(t, posted, func() bool {
		return app.ImageViewer.Bitmaps[5] != nil && app.ImageViewer.Bitmaps[3] != nil
	}, "immediate neighbor prefetch (slides 5 and 3)")

	_, _, allRels := cb.snapshot()
	allowed := map[string]bool{"images/04.png": true, "images/05.png": true, "images/06.png": true}
	for _, r := range allRels {
		if !allowed[r] {
			t.Fatalf("unexpected MediaPath decode for non-neighbor slide %q (all=%v)", r, allRels)
		}
	}

	// Also verify openNotePagesViewer uses GetLibraryItemMetaOnly and performs 0 synchronous MediaPath calls.
	app.closeImageViewer()
	app.libraryRev++
	cb.resetCounts()
	block2 := make(chan struct{})
	cb.mu.Lock()
	cb.mediaPathBlock = block2
	cb.mediaPathStarted = make(chan string, 16)
	cb.mu.Unlock()

	pages := buildDouyinNoteRenderPages(nil, &saved)
	app.openNotePagesViewer(saved.ItemKey, "weibo", pages, 4)
	getItem, _, _ = cb.snapshot()
	if getItem != 0 {
		t.Fatalf("openNotePagesViewer called GetLibraryItem %d times, want 0", getItem)
	}
	select {
	case firstRel := <-cb.mediaPathStarted:
		if firstRel != "images/05.png" {
			t.Fatalf("openNotePagesViewer first MediaPath = %q, want images/05.png", firstRel)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("openNotePagesViewer decode did not start")
	}
	close(block2)
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[4] != nil }, "openNotePagesViewer slide 4")
}

func TestImageViewerInstantPreviewBitmapAndSpinner(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	saved, rels := seedMultiImageSavedItem(t, app, "02", 2, 64, 48)

	block := make(chan struct{})
	cb := &countingViewerBackend{
		BackendAPI:     app.backend,
		mediaPathBlock: block,
	}
	app.backend = cb
	posted := make(chan func(), 8)
	app.dispatch = func(fn func()) { posted <- fn }

	// Seed already-decoded Home multi-image grid thumbnail in App.images (itemKey::rel@480).
	thumbBmp := decodeImageBytesToBitmap(makeValidPNGBytes(t, 32, 24))
	if thumbBmp == nil {
		t.Fatal("failed to build synthetic thumbnail bitmap")
	}
	app.mu.Lock()
	app.images.put(saved.ItemKey+"::"+rels[0]+"@480", thumbBmp)
	app.mu.Unlock()

	// Frame 0 on slide 0: full decode is still blocked, but cached Home thumbnail
	// provides an instant preview so no loading spinner flashes over the image.
	app.OpenItemImageViewer(saved.ItemKey, nil, rels, 0)
	if preview := app.lookupImageViewerPreviewBitmap(0); preview != thumbBmp {
		t.Fatal("expected lookupImageViewerPreviewBitmap(0) to return cached Home @480 thumbnail")
	}
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if _, found := tt.Find("看图图片加载中"); found {
		t.Fatal("loading spinner should not render when instant Home thumbnail preview is available")
	}

	// Cold open on slide 1 (no cached Home thumbnail): loading spinner renders until decode finishes.
	app.OpenItemImageViewer(saved.ItemKey, nil, rels, 1)
	if preview := app.lookupImageViewerPreviewBitmap(1); preview != nil {
		t.Fatal("expected nil preview bitmap for uncached slide 1")
	}
	tt.Frame()
	if _, found := tt.Find("看图图片加载中"); !found {
		t.Fatal("expected 看图图片加载中 spinner on cold open while decode is in flight")
	}

	close(block)
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[1] != nil }, "cold slide 1 decode")
	tt.Frame()
	if _, found := tt.Find("看图图片加载中"); found {
		t.Fatal("spinner remained visible after slide 1 finished decoding")
	}
}

func TestImageViewerOfflineViewingWithoutLogin(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	if app.backend.HasAnyLogin() {
		t.Fatal("expected fresh test app to start logged out")
	}
	imgPath := filepath.Join(t.TempDir(), "local_preview.png")
	if err := os.WriteFile(imgPath, makeValidPNGBytes(t, 40, 30), 0o600); err != nil {
		t.Fatal(err)
	}

	posted := make(chan func(), 8)
	app.dispatch = func(fn func()) { posted <- fn }

	// Direct local-path viewing must succeed even when backend.HasAnyLogin() == false
	// (no bogus HasAnyLogin() check inside ImageViewer's current() guard).
	app.OpenImageViewer(nil, []string{imgPath}, 0)
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[0] != nil }, "local OpenImageViewer decode without login")
	if app.ImageViewer.Errors[0] != "" {
		t.Fatalf("unexpected viewer error: %q", app.ImageViewer.Errors[0])
	}
	w, h := app.ImageViewer.Bitmaps[0].Size()
	if w != 40 || h != 30 {
		t.Fatalf("decoded size = %dx%d, want 40x30", w, h)
	}
}

func TestImageViewerFitCapAndZoomFullResUpgrade(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	// 2800x40 exceeds viewerFitMaxEdge (2560) while keeping synthetic PNG decode fast even under -race.
	saved, rels := seedMultiImageSavedItem(t, app, "04", 1, 2800, 40)

	posted := make(chan func(), 8)
	app.dispatch = func(fn func()) { posted <- fn }

	app.OpenItemImageViewer(saved.ItemKey, nil, rels, 0)
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[0] != nil }, "Fit-capped initial decode")

	fitW, fitH := app.ImageViewer.Bitmaps[0].Size()
	wantFitH := int(int64(40) * int64(viewerFitMaxEdge) / int64(2800))
	if fitW != viewerFitMaxEdge || fitH != wantFitH {
		t.Fatalf("initial Fit decode size = %dx%d, want %dx%d", fitW, fitH, viewerFitMaxEdge, wantFitH)
	}

	// Clicking "看图1:1" switches Fit=false and triggers async full-res upgrade to 2800x40.
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if err := tt.Click("看图1:1"); err != nil {
		t.Fatalf("click 看图1:1: %v", err)
	}
	tt.Frame()
	waitForPostedUntil(t, posted, func() bool {
		if app.ImageViewer.Bitmaps[0] == nil {
			return false
		}
		w, _ := app.ImageViewer.Bitmaps[0].Size()
		return w == 2800
	}, "full-res 1:1 upgrade")

	fullW, fullH := app.ImageViewer.Bitmaps[0].Size()
	if fullW != 2800 || fullH != 40 {
		t.Fatalf("upgraded 1:1 size = %dx%d, want 2800x40", fullW, fullH)
	}

	// Reopening the same slide hits the reopen cache and retains full-res bitmap (never downgrades).
	app.closeImageViewer()
	app.OpenItemImageViewer(saved.ItemKey, nil, rels, 0)
	if app.ImageViewer.Bitmaps[0] == nil {
		t.Fatal("expected immediate reopen cache hit after close")
	}
	reW, reH := app.ImageViewer.Bitmaps[0].Size()
	if reW != 2800 || reH != 40 {
		t.Fatalf("reopen cached size = %dx%d, want preserved 2800x40", reW, reH)
	}
}

func TestImageViewerSlidingWindowEvictionAndReopenCache(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	saved, rels := seedMultiImageSavedItem(t, app, "05", 10, 40, 30)

	cb := &countingViewerBackend{BackendAPI: app.backend}
	app.backend = cb
	posted := make(chan func(), 32)
	app.dispatch = func(fn func()) { posted <- fn }

	app.OpenItemImageViewer(saved.ItemKey, nil, rels, 0)
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[0] != nil }, "slide 0")

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	for target := 1; target <= 6; target++ {
		if err := tt.Click("看图下一张"); err != nil {
			t.Fatalf("click 看图下一张 to %d: %v", target, err)
		}
		tt.Frame()
		idx := target
		waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[idx] != nil }, fmt.Sprintf("slide %d", idx))
	}

	// At index 6, slides outside [6-viewerWindowRadius .. 6+viewerWindowRadius] = [4..8] must be evicted.
	for i := 0; i < 4; i++ {
		if app.ImageViewer.Bitmaps[i] != nil {
			t.Fatalf("expected distant slide %d evicted when viewing slide 6", i)
		}
	}
	if app.ImageViewer.Bitmaps[6] == nil {
		t.Fatal("expected active slide 6 bitmap retained")
	}

	// Drain any pending neighbor prefetch before measuring reopen cache hit.
	for {
		select {
		case fn := <-posted:
			fn()
		default:
			goto drained
		}
	}
drained:
	app.closeImageViewer()
	cb.resetCounts()

	// Reopen slide 6 -> instant cache hit with zero MediaPath calls for slide 6.
	app.OpenItemImageViewer(saved.ItemKey, nil, rels, 6)
	if app.ImageViewer.Bitmaps[6] == nil {
		t.Fatal("expected instant reopen cache hit for slide 6")
	}
	_, _, reopenRels := cb.snapshot()
	for _, r := range reopenRels {
		if r == "images/07.png" {
			t.Fatalf("reopen unexpectedly re-called MediaPath for cached slide 6 (%v)", reopenRels)
		}
	}

	// Bumping libraryRev invalidates the reopen cache (e.g., after recache/delete).
	app.closeImageViewer()
	app.libraryRev++
	cb.resetCounts()
	app.OpenItemImageViewer(saved.ItemKey, nil, rels, 6)
	if app.ImageViewer.Bitmaps[6] != nil {
		t.Fatal("expected libraryRev bump to invalidate viewer reopen cache")
	}
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[6] != nil }, "post-invalidation slide 6 decode")
}

func TestNotePagesGridUsesGridThumbEdgeForMultiImage(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	savedOne, _ := seedMultiImageSavedItem(t, app, "06", 1, 600, 600)
	savedTwo, _ := seedMultiImageSavedItem(t, app, "07", 2, 600, 600)

	singlePages := buildDouyinNoteRenderPages(nil, &savedOne)
	multiPages := buildDouyinNoteRenderPages(nil, &savedTwo)

	// Headless (dispatch == nil) decodes thumbs inline so we can inspect exact cache keys & sizes.
	singleTester := newTestTester(func(c *ui.Context) {
		app.renderNotePagesGrid(c, savedOne.ItemKey, "weibo", singlePages, false)
	}, 720, 600)
	singleTester.Frame()

	multiTester := newTestTester(func(c *ui.Context) {
		app.renderNotePagesGrid(c, savedTwo.ItemKey, "weibo", multiPages, false)
	}, 720, 600)
	multiTester.Frame()

	app.mu.Lock()
	defer app.mu.Unlock()
	if bmp, ok := app.images.get(savedOne.ItemKey + "::images/01.png"); !ok || bmp == nil {
		t.Fatal("expected single-image note grid to cache thumbMaxEdge (960) key")
	} else if w, h := bmp.Size(); w != 600 || h != 600 {
		t.Fatalf("single-image note thumb = %dx%d, want 600x600 (<=960)", w, h)
	}
	for _, rel := range []string{"images/01.png", "images/02.png"} {
		key := fmt.Sprintf("%s::%s@%d", savedTwo.ItemKey, rel, gridThumbEdge)
		bmp, ok := app.images.get(key)
		if !ok || bmp == nil {
			t.Fatalf("expected multi-image note grid to cache %q", key)
		}
		if w, h := bmp.Size(); w != gridThumbEdge || h != gridThumbEdge {
			t.Fatalf("multi-image note thumb %q = %dx%d, want %dx%d", key, w, h, gridThumbEdge, gridThumbEdge)
		}
		if _, wrong := app.images.get(savedTwo.ItemKey + "::" + rel); wrong {
			t.Fatalf("multi-image note grid unexpectedly populated 960px key for %q", rel)
		}
	}
	_ = context.Background()
}

func TestImageViewerCloseReleasesRuntimeAndBitmapsSynchronously(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	saved := seedWeiboDualSavedItem(t, app)

	posted := make(chan func(), 16)
	app.dispatch = func(fn func()) { posted <- fn }

	app.OpenItemImageViewer(saved.ItemKey, nil, []string{"images/01.png", "images/02.png"}, 0)
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.Bitmaps[0] != nil }, "original slide 0 decode")

	// Also decode the lazy _nowm companion so both Bitmaps and NoWatermarkBitmaps + cache + noWMPathCache are populated.
	app.ImageViewer.ShowNoWatermark = true
	app.ensureViewerNoWatermarkLoaded(0, false)
	waitForPostedUntil(t, posted, func() bool { return app.ImageViewer.NoWatermarkBitmaps[0] != nil }, "companion _nowm decode")

	rtVal, ok := viewerRuntimes.Load(app)
	if !ok {
		t.Fatal("expected viewerRuntimes entry while viewer is active")
	}
	rt := rtVal.(*imageViewerRuntime)
	rt.mu.Lock()
	cachedBefore := len(rt.cache.entries)
	noWMCachedBefore := len(rt.noWMPathCache)
	rt.mu.Unlock()
	if cachedBefore == 0 || noWMCachedBefore == 0 {
		t.Fatalf("expected populated viewer caches before Close: bitmaps=%d noWMPaths=%d", cachedBefore, noWMCachedBefore)
	}

	// Close must release viewerRuntimes, LRU cache, and both bitmap slices synchronously
	// before returning (no race with CloseToTray() GC / TrimWorkingSet()).
	app.Close()

	if _, stillPresent := viewerRuntimes.Load(app); stillPresent {
		t.Fatal("viewerRuntimes still pins *App immediately after app.Close()")
	}
	rt.mu.Lock()
	disposed := rt.disposed
	sess := rt.session
	entriesAfter := len(rt.cache.entries)
	bytesAfter := rt.cache.bytes
	noWMAfter := len(rt.noWMPathCache)
	rt.mu.Unlock()
	if !disposed || sess != nil || entriesAfter != 0 || bytesAfter != 0 || noWMAfter != 0 {
		t.Fatalf("viewer runtime not cleared synchronously: disposed=%v sess=%v entries=%d bytes=%d noWM=%d",
			disposed, sess != nil, entriesAfter, bytesAfter, noWMAfter)
	}
	if app.ImageViewer.Bitmaps != nil || app.ImageViewer.NoWatermarkBitmaps != nil {
		t.Fatalf("expected ImageViewer bitmaps nil after Close, got bitmaps=%v nowm=%v",
			app.ImageViewer.Bitmaps, app.ImageViewer.NoWatermarkBitmaps)
	}

	// Calling viewerRuntime() on a closed App must not re-insert into viewerRuntimes.
	_ = app.viewerRuntime()
	if _, reinserted := viewerRuntimes.Load(app); reinserted {
		t.Fatal("viewerRuntime() re-inserted closed *App into viewerRuntimes")
	}

	// An App whose ctx is nil when viewerRuntime() is first called must still clean up cleanly on dispose.
	nilCtxApp := &App{}
	_ = nilCtxApp.viewerRuntime()
	if _, stored := viewerRuntimes.Load(nilCtxApp); !stored {
		t.Fatal("expected viewerRuntime() to store entry for open nil-ctx App")
	}
	nilCtxApp.disposeImageViewerRuntime()
	if _, leaked := viewerRuntimes.Load(nilCtxApp); leaked {
		t.Fatal("nil-ctx App leaked in viewerRuntimes after disposeImageViewerRuntime")
	}
}
