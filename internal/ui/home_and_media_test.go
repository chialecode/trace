package ui

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo/ui"
)

type libraryCountingBackend struct {
	service.BackendAPI
	gets int
}

func (a *App) tagUseCount(tagID string) int {
	n := 0
	for _, sub := range a.Subscriptions {
		if subscription.HasTag(effectiveSubTags(sub), tagID) {
			n++
		}
	}
	return n
}

func (b *libraryCountingBackend) GetLibraryItem(key string) (library.ItemMetadata, bool, error) {
	b.gets++
	return b.BackendAPI.GetLibraryItem(key)
}

func (b *libraryCountingBackend) GetLibraryItemMetaOnly(key string) (library.ItemMetadata, bool, error) {
	b.gets++
	return b.BackendAPI.GetLibraryItemMetaOnly(key)
}

// DEC-040 (frame drops while scrolling Home): redrawing the timeline does
// not query the library for every visible post on every frame; a task or
// library event rebuilds the cards once.
func TestHomeRedrawsDoNotQueryTheLibraryPerFrame(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 40)
	backend := &libraryCountingBackend{BackendAPI: app.backend}
	app.backend = backend
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	viewport, _ := tt.Find("主页信息流列表")
	tt.Scroll(viewport.X+viewport.W/2, viewport.Y+300, 0, 200)
	tt.Frame()
	before := backend.gets
	for i := 0; i < 10; i++ {
		tt.Scroll(viewport.X+viewport.W/2, viewport.Y+300, 0, 1)
		tt.Scroll(viewport.X+viewport.W/2, viewport.Y+300, 0, -1)
		tt.Frame()
	}
	if backend.gets != before {
		t.Fatalf("redrawing the same posts queried the library %d times", backend.gets-before)
	}
	app.handleBackendEvent(service.Event{Type: service.EventLibraryChanged})
	tt.Frame()
	if backend.gets == before {
		t.Fatal("a library change did not rebuild the visible cards")
	}
}

// Local thumbnails are decoded off the UI thread and scaled down: a large
// original is not drawn at full size, and the first frame draws the
// placeholder instead of waiting.
func TestLocalThumbnailsLoadInTheBackgroundAndAreScaled(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 1)
	lib := app.backend.(interface{ LibraryStore() *library.Store }).LibraryStore()
	dir := filepath.Join(lib.CacheDir(), "dynamic", "thumbsrc")
	testutil.NoError(t, os.MkdirAll(dir, 0o755))
	img := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	for y := 0; y < 2000; y += 50 {
		for x := 0; x < 3000; x++ {
			img.Set(x, y, color.RGBA{200, 80, 40, 255})
		}
	}
	f, err := os.Create(filepath.Join(dir, "big.png"))
	testutil.NoError(t, err)
	testutil.NoError(t, png.Encode(f, img))
	f.Close()
	item, err := lib.SaveItem(dir, library.ItemMetadata{Site: "bilibili", Kind: "dynamic", ID: "thumbsrc", Title: "big image", PubTs: 99,
		Media: []library.MediaFile{{Role: "image", Path: "big.png", Width: 3000, Height: 2000}}})
	testutil.NoError(t, err)

	done := make(chan func(), 1)
	app.dispatch = func(fn func()) { done <- fn }
	if bmp := app.lookupLocalBitmap(item.ItemKey, "big.png"); bmp != nil {
		t.Fatal("the first request decoded the image on the calling thread")
	}
	if app.lookupLocalBitmap(item.ItemKey, "big.png") != nil || len(app.pending) != 1 {
		t.Fatal("a repeated request started a second decode")
	}
	// The decode runs on its own goroutine and posts the result back.
	(<-done)()
	bmp := app.lookupLocalBitmap(item.ItemKey, "big.png")
	if bmp == nil {
		t.Fatal("the decoded thumbnail was not kept")
	}
	if w, h := bmp.Size(); w > thumbMaxEdge || h > thumbMaxEdge || w != thumbMaxEdge {
		t.Fatalf("thumbnail is %dx%d, want it scaled to fit %d", w, h, thumbMaxEdge)
	}
	// A grid cell asks for a smaller decode, cached apart (DEC-057).
	if app.lookupLocalBitmapEdge(item.ItemKey, "big.png", gridThumbEdge) != nil {
		t.Fatal("the grid size reused the larger decode")
	}
	(<-done)()
	if small := app.lookupLocalBitmapEdge(item.ItemKey, "big.png", gridThumbEdge); small == nil {
		t.Fatal("the grid thumbnail was not kept")
	} else if w, _ := small.Size(); w != gridThumbEdge {
		t.Fatalf("grid thumbnail is %d wide, want %d", w, gridThumbEdge)
	}
}

// DEC-040: a video opens in a floating panel over the app (not the whole
// window) and starts playing; clicking outside the panel closes it.
func TestPlayerFloatsOverTheAppAndAutoplays(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "windows" {
		t.Skip("needs Media Foundation")
	}
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 0)
	item := savePlayableItem(t, app)
	posted := make(chan func(), 4)
	app.dispatch = func(fn func()) { posted <- fn }
	app.OpenPlayerOverlay(item)
	nextPosted(t, posted)()
	if !app.player.Snapshot(640, 360).Playing {
		t.Fatal("the video did not start playing when it opened")
	}
	app.dispatch = nil
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	panel, ok := tt.Find("播放层")
	if !ok || panel.W >= 1280 || panel.H >= 860 || panel.X <= 0 || panel.Y <= 0 {
		t.Fatalf("the player is not a floating panel: %+v (%v)", panel, ok)
	}
	tt.ClickAt(panel.X/2, panel.Y+panel.H/2) // the dimmed app beside the panel
	tt.Frame()
	if app.PlayerOverlay.Open {
		t.Fatal("clicking outside the panel did not close the player")
	}
}

// DEC-070, DEC-080 & DEC-100: new subscriptions default to "完整存档" ("追踪：完整存档", all 7 tags);
// presets and expandable 7 atomic tags can be toggled directly in subscription detail,
// and Settings → 缓存标签 reflects per-tag counts immediately.
func TestCapabilityTagsToggleInSubscriptionDetailAndCountInSettings(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 1)
	var subs []subscription.Subscription
	for i, uid := range []string{"3001", "3002"} {
		sub, err := app.backend.CreateSubscription(fmt.Sprintf("订阅%d", i), "", []subscription.AccountRef{{Site: "bilibili", UID: uid}}, subscription.EmptySubRules())
		testutil.NoError(t, err)
		subs = append(subs, sub)
	}
	app.RefreshData()
	app.SettingsCategory = "rules"
	app.Navigate(RouteSettings)
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	for _, tag := range subscription.AllCapabilityTags() {
		if _, ok := tt.Find("功能图标：full_archive/" + tag.ID); !ok {
			t.Fatalf("missing capability icon %s in Settings", tag.ID)
		}
	}
	for _, legacy := range []string{"缓存规则：默认", "新建缓存规则", "规则名称", "保存缓存规则"} {
		if _, ok := tt.Find(legacy); ok {
			t.Fatalf("legacy named cache rule control %q still rendered", legacy)
		}
	}

	// Empty subscription shows "追踪：未设置"; expand custom atomic tags from menu and toggle tags.
	app.OpenSubscriptionDetail(subs[0])
	tt.Frame()
	if !tt.HasText("追踪：未设置") {
		t.Fatalf("empty subscription should display 追踪：未设置, texts=%v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("订阅缓存标签菜单"))
	tt.Frame()
	testutil.NoError(t, tt.ChooseMenuItem("调整本订阅规则"))
	tt.Frame()
	for _, label := range []string{"订阅原子标签：定时检查", "订阅原子标签：自动缓存视频", "订阅原子标签：自动缓存图文"} {
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %s: %v", label, err)
		}
		tt.Frame()
	}
	// [scheduled_check, cache_video, cache_draw] matches preset "追更并保存"!
	if !tt.HasText("追踪：单独设置") {
		t.Fatalf("expected legacy tag combination to classify as 自定义, texts=%v", tt.Texts())
	}
	// Removing 自动缓存图文 makes it a custom combination ([scheduled_check, cache_video]).
	testutil.NoError(t, tt.Click("订阅原子标签：自动缓存图文"))
	tt.Frame()
	if !tt.HasText("追踪：单独设置") {
		t.Fatalf("expected custom tracking mode after removing 自动缓存图文, texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("订阅缓存标签：自动缓存视频"); !ok {
		t.Fatalf("expected active chip 订阅缓存标签：自动缓存视频, texts=%v", tt.Texts())
	}

	// On subs[1], enable only cache_video (without scheduled_check) -> shows dependency warning!
	app.OpenSubscriptionDetail(subs[1])
	tt.Frame()
	testutil.NoError(t, tt.Click("订阅缓存标签菜单"))
	tt.Frame()
	testutil.NoError(t, tt.ChooseMenuItem("调整本订阅规则"))
	tt.Frame()
	testutil.NoError(t, tt.Click("订阅原子标签：自动缓存视频"))
	tt.Frame()
	if _, ok := tt.Find("订阅缓存标签：自动缓存视频"); !ok {
		t.Fatalf("expected active chip 订阅缓存标签：自动缓存视频, texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("自动缓存缺少定时检查提示"); !ok {
		t.Fatalf("expected dependency warning when cache_video is on without scheduled_check, texts=%v", tt.Texts())
	}

	listed, _ := app.backend.ListSubscriptions()
	for _, s := range listed {
		if !subscription.HasTag(s.Tags, subscription.TagCacheVideo) || !s.Rules.AutoCache.Enabled || s.Rules.AutoCache.Since == "" {
			t.Fatalf("%s missing cache_video tag or AutoCache.Since: tags=%v rules=%+v", s.Name, s.Tags, s.Rules)
		}
	}

	// Jump to Settings → 缓存标签 from the subscription tag menu item.
	testutil.NoError(t, tt.Click("订阅缓存标签菜单"))
	tt.Frame()
	testutil.NoError(t, tt.ChooseMenuItem("批量管理缓存标签"))
	tt.Frame()
	if app.CurrentRoute != RouteSettings || app.SettingsCategory != "rules" {
		t.Fatalf("expected navigation to Settings rules, got route=%s cat=%s", app.CurrentRoute, app.SettingsCategory)
	}
	if app.tagUseCount(subscription.TagCacheVideo) != 2 || app.tagUseCount(subscription.TagScheduledCheck) != 1 || app.tagUseCount(subscription.TagAutoRecord) != 0 {
		t.Fatalf("unexpected tag counts: video=%d sched=%d rec=%d",
			app.tagUseCount(subscription.TagCacheVideo),
			app.tagUseCount(subscription.TagScheduledCheck),
			app.tagUseCount(subscription.TagAutoRecord))
	}

	// "清空全部标签" in Subscription Detail resets tags to empty ("仅手动").
	app.OpenSubscriptionDetail(subs[1])
	tt.Frame()
	testutil.NoError(t, tt.Click("订阅缓存标签菜单"))
	tt.Frame()
	testutil.NoError(t, tt.ChooseMenuItem("清空全部标签"))
	tt.Frame()
	if !tt.HasText("追踪：未设置") || app.tagUseCount(subscription.TagCacheVideo) != 1 {
		t.Fatalf("expected 清空全部标签 to clear sub[1] tags; count=%d texts=%v", app.tagUseCount(subscription.TagCacheVideo), tt.Texts())
	}
}

// DEC-040: posts show images and videos as the site does. One image keeps its
// own proportions (a portrait is a fixed height and as wide as it is); several
// are square cells; a live photo is marked; a video's cover sits left of its
// title and description.
func TestPostImagesKeepTheirShapeAndVideosSitBesideTheirText(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	render := func(post PostCardData) *ui.Tester {
		return newTestTester(func(c *ui.Context) {
			ui.Column(c).Width(720).Children(func() { app.renderPostCard(c, post) })
		}, 900, 1200)
	}

	tt := render(PostCardData{Key: "portrait", Images: []PostImage{{Width: 1080, Height: 1440, Live: true}}})
	cell, ok := tt.Find("查看图片 1")
	if !ok || cell.H != singleImageHeight || cell.W != singleImageHeight*3/4 {
		t.Fatalf("portrait image cell %+v, want %vx%v", cell, singleImageHeight*3/4, singleImageHeight)
	}
	if !tt.HasText("实况") {
		t.Fatal("a live photo is not marked")
	}

	tt = render(PostCardData{Key: "wide", Images: []PostImage{{Width: 1600, Height: 900}}})
	cell, _ = tt.Find("查看图片 1")
	if cell.W != singleImageMaxWidth || cell.H < 269 || cell.H > 271 || tt.HasText("实况") {
		t.Fatalf("landscape image cell %+v, want %v wide at 16:9", cell, singleImageMaxWidth)
	}

	tt = render(PostCardData{Key: "grid", Images: []PostImage{{}, {}, {}, {}, {}}})
	first, _ := tt.Find("查看图片 1")
	fifth, _ := tt.Find("查看图片 5")
	if first.W != first.H || first.W < 150 || fifth.Y <= first.Y || fifth.X <= first.X {
		t.Fatalf("five images are not square cells in three columns: %+v %+v", first, fifth)
	}

	tt = render(PostCardData{Key: "video", Kind: "video", Video: &PostVideo{BVID: "BV1test", Title: "合成视频标题", Desc: "合成视频简介", Duration: "03:21"}})
	card, ok := tt.Find("播放视频卡片：BV1test")
	if !ok || card.H > videoCoverWidth*9/16+4 {
		t.Fatalf("video card is not one row: %+v", card)
	}
	if !tt.HasText("合成视频标题") || !tt.HasText("合成视频简介") || tt.HasText("播放 0") {
		t.Fatal("video card lacks its title or description, or shows counts")
	}
}
