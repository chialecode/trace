package ui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/player"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
	xdraw "golang.org/x/image/draw"
)

// thumbMaxEdge bounds decoded thumbnails: a single post image or a card at
// most 480 px wide on a 200% display. gridThumbEdge is a grid cell's;
// avatarThumbEdge bounds local avatars and recent-parse sidebar thumbs.
const (
	thumbMaxEdge    = 960
	gridThumbEdge   = 480
	avatarThumbEdge = 256

	// viewerFitMaxEdge caps initial Fit-to-viewport decoding to 2560 px (2x HiDPI
	// panel) so large 16-60 MP photos decode fast and MyGo avoids main-thread
	// Bitmap.smaller() halve() passes on first paint. Zooming (>1x or 1:1) upgrades
	// the active slide asynchronously to viewerMaxBitmapEdge / viewerMaxBitmapPixels.
	viewerFitMaxEdge = 2560
	// viewerWindowRadius keeps decoded bitmaps on ImageViewerState within
	// [Index-2 .. Index+2] so large multi-image posts stay bounded in memory.
	viewerWindowRadius = 2
	// viewerCacheMaxEntries / viewerCacheMaxBytes bound the per-App reopen LRU
	// cache of decoded viewer bitmaps without evicting Home thumbnails in App.images.
	viewerCacheMaxEntries = 10
	viewerCacheMaxBytes   = 96 << 20
	// viewerNoWMCacheMaxEntries bounds cached companion path resolutions.
	viewerNoWMCacheMaxEntries = 128
)

// lookupLocalBitmap returns a registered local image as a thumbnail. The
// file is read, decoded and scaled down off the UI thread; until it is ready
// (or when it cannot be read) the caller draws its placeholder. Scrolling
// therefore never waits for a large original to decode.
func (a *App) lookupLocalBitmap(itemKey, relPath string) *ui.Bitmap {
	return a.lookupLocalBitmapEdge(itemKey, relPath, thumbMaxEdge)
}

// lookupLocalBitmapEdge is lookupLocalBitmap decoded to fit maxEdge pixels:
// the size it is drawn at, not the original's (DEC-057).
func (a *App) lookupLocalBitmapEdge(itemKey, relPath string, maxEdge int) *ui.Bitmap {
	if a.backend == nil || itemKey == "" || relPath == "" {
		return nil
	}
	key := itemKey + "::" + relPath
	if maxEdge != thumbMaxEdge {
		key += "@" + strconv.Itoa(maxEdge)
	}
	a.mu.Lock()
	if bmp, ok := a.images.get(key); ok {
		a.mu.Unlock()
		return bmp
	}
	a.images.reserve(key)
	a.mu.Unlock()
	backend := a.backend
	requestGuarded(a, "thumb:"+key, nil, func(ctx context.Context) (*ui.Bitmap, error) {
		select {
		case a.imageQueue <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-a.imageQueue }()
		fullPath, err := backend.MediaPath(itemKey, relPath)
		if err != nil || fullPath == "" {
			return nil, nil
		}
		return loadThumbBitmap(fullPath, maxEdge), nil
	}, func(bmp *ui.Bitmap) {
		a.mu.Lock()
		if !a.closed {
			a.images.fill(key, bmp)
		}
		a.mu.Unlock()
	}, func(error) {})
	a.mu.Lock()
	bmp, _ := a.images.get(key)
	a.mu.Unlock()
	return bmp
}

// lookupConflictStageBitmapEdge decodes a whitelisted pre-cached conflict V2
// image from ".trace-conflict-stage-*" off the UI thread (DEC-108).
func (a *App) lookupConflictStageBitmapEdge(conflictID, relPath string, maxEdge int) *ui.Bitmap {
	conflictID = strings.TrimSpace(conflictID)
	relPath = strings.TrimSpace(relPath)
	if a.backend == nil || conflictID == "" || relPath == "" {
		return nil
	}
	key := "conflict-stage::" + conflictID + "::" + relPath
	if maxEdge != thumbMaxEdge {
		key += "@" + strconv.Itoa(maxEdge)
	}
	a.mu.Lock()
	if bmp, ok := a.images.get(key); ok {
		a.mu.Unlock()
		return bmp
	}
	a.images.reserve(key)
	a.mu.Unlock()
	backend := a.backend
	requestGuarded(a, "thumb:"+key, nil, func(ctx context.Context) (*ui.Bitmap, error) {
		select {
		case a.imageQueue <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-a.imageQueue }()
		fullPath, err := backend.ConflictStageMediaPath(conflictID, relPath)
		if err != nil || fullPath == "" {
			return nil, nil
		}
		return loadThumbBitmap(fullPath, maxEdge), nil
	}, func(bmp *ui.Bitmap) {
		a.mu.Lock()
		if !a.closed {
			a.images.fill(key, bmp)
		}
		a.mu.Unlock()
	}, func(error) {})
	a.mu.Lock()
	bmp, _ := a.images.get(key)
	a.mu.Unlock()
	return bmp
}

// openConflictStageImageViewer opens a whitelisted staged V2 conflict image in
// ImageViewer strictly offline via Backend.ConflictStageMediaPath (DEC-108).
func (a *App) openConflictStageImageViewer(conflictID, relPath string) {
	if a.backend == nil || strings.TrimSpace(conflictID) == "" || strings.TrimSpace(relPath) == "" {
		return
	}
	fullPath, err := a.backend.ConflictStageMediaPath(conflictID, relPath)
	if err != nil || fullPath == "" {
		return
	}
	a.OpenImageViewer(nil, []string{fullPath}, 0)
}

// openConflictStageVideoPreview plays a whitelisted staged V2 conflict video
// strictly offline inside PlayerOverlay in read-only preview mode (hiding
// file-manager/system-player actions and cache CTAs so temp stage paths are
// never exposed, DEC-108).
func (a *App) openConflictStageVideoPreview(conflictID, relPath, title string, loopMuted bool) {
	if a.backend == nil || strings.TrimSpace(conflictID) == "" || strings.TrimSpace(relPath) == "" {
		return
	}
	a.cancelPlayerPreview()
	a.clearPlayerSpeedBoost()
	a.closePlayerPopovers()
	a.pauseBGM()
	a.closeLivePreview()
	a.setPlayerFullscreen(false)
	if a.player != nil {
		_ = a.player.Close()
	}

	a.PlayerOverlay.Open = true
	a.PlayerOverlay.LastActiveAt = time.Time{}
	a.PlayerOverlay.ControlsHidden = false
	a.PlayerOverlay.focusCanvas = true
	a.PlayerOverlay.volumeScrubbing = false
	a.PlayerOverlay.opacityScrubbing = false
	a.PlayerOverlay.seekScrubbing = false
	a.PlayerOverlay.osdText = ""
	a.PlayerOverlay.osdUntil = time.Time{}
	a.PlayerOverlay.ItemKey = ""
	a.resetWatchLaterPlayerState()
	a.PlayerOverlay.Title = firstNonEmptyStrUI(title, "预缓存新版视频预览")
	a.PlayerOverlay.Segments = nil
	a.PlayerOverlay.SegmentItems = nil
	a.PlayerOverlay.SegmentKind = ""
	a.PlayerOverlay.Segment = 0
	a.PlayerOverlay.Chapters = nil
	a.PlayerOverlay.PendingSeekSec = 0
	a.PlayerOverlay.DecoderMissing = false
	a.PlayerOverlay.MissingReason = ""
	a.PlayerOverlay.LoadError = ""
	a.PlayerOverlay.Loading = true
	a.PlayerOverlay.MediaPath = ""
	a.PlayerOverlay.SeekNormalized = 0
	a.PlayerOverlay.SubtitleOptions = []string{"关闭"}
	a.PlayerOverlay.LoopMuted = loopMuted
	a.PlayerOverlay.LoopPaused = false
	a.PlayerOverlay.PreviewMode = true
	a.PlayerOverlay.PreviewSite = ""
	a.PlayerOverlay.PreviewItemKey = ""
	a.PlayerOverlay.PreviewPendingKey = ""
	a.PlayerOverlay.PreviewCacheQueued = false
	a.PlayerOverlay.PreviewCacheError = ""
	a.PlayerOverlay.PreviewOnCache = nil

	a.playerOpenSeq++
	seq := a.playerOpenSeq
	backend := a.backend
	type stageOpened struct {
		path string
		dec  player.MediaDecoder
	}
	current := func() bool {
		return a.playerOpenSeq == seq && a.PlayerOverlay.Open
	}
	requestGuardedCleanup(a, fmt.Sprintf("player-conflict-stage-%d", seq), current, func(_ context.Context) (stageOpened, error) {
		fullPath, err := backend.ConflictStageMediaPath(conflictID, relPath)
		if err != nil {
			return stageOpened{}, err
		}
		dec, err := player.OpenMediaFile(fullPath)
		if err != nil {
			return stageOpened{}, err
		}
		return stageOpened{path: fullPath, dec: dec}, nil
	}, func(res stageOpened) {
		a.PlayerOverlay.Loading = false
		a.PlayerOverlay.MediaPath = res.path
		if err := a.player.LoadDecoder(res.path, res.dec); err != nil {
			a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
			if a.PlayerOverlay.DecoderMissing {
				a.PlayerOverlay.MissingReason = err.Error()
			} else {
				a.PlayerOverlay.MissingReason = ""
			}
			a.PlayerOverlay.LoadError = "无法预览预缓存视频：" + err.Error()
			return
		}
		a.applyPlayerPrefs()
		if a.PlayerOverlay.LoopMuted {
			a.player.SetMuted(true)
		}
		a.player.Play()
	}, func(err error) {
		a.PlayerOverlay.Loading = false
		a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
		if a.PlayerOverlay.DecoderMissing {
			a.PlayerOverlay.MissingReason = err.Error()
		} else {
			a.PlayerOverlay.MissingReason = ""
		}
		a.PlayerOverlay.LoadError = "无法预览预缓存视频：" + userErrorText(err)
	}, func(res stageOpened) {
		if res.dec != nil {
			_ = res.dec.Close()
		}
	})
}

// lookupHistoryThumbBitmap loads and caches a local parse-history thumbnail from
// <DataDir>/thumbs/. File decoding and resizing run off the UI thread via
// App.imageQueue when dispatch is bound; misses are cached so steady frames
// never re-hit disk until new thumbnails arrive or library/account events fire.
func (a *App) lookupHistoryThumbBitmap(thumbName string) *ui.Bitmap {
	if a.backend == nil || thumbName == "" {
		return nil
	}
	cacheKey := "hist-thumb::" + thumbName
	a.mu.Lock()
	if bmp, ok := a.images.get(cacheKey); ok {
		a.mu.Unlock()
		return bmp
	}
	a.mu.Unlock()

	fullPath, err := a.backend.HistoryThumbPath(thumbName)
	if err != nil || fullPath == "" {
		a.mu.Lock()
		if !a.closed {
			a.images.put(cacheKey, nil)
		}
		a.mu.Unlock()
		return nil
	}
	a.mu.Lock()
	a.images.reserve(cacheKey)
	a.mu.Unlock()

	requestGuarded(a, cacheKey, nil, func(ctx context.Context) (*ui.Bitmap, error) {
		select {
		case a.imageQueue <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-a.imageQueue }()
		return loadThumbBitmap(fullPath, avatarThumbEdge), nil
	}, func(bmp *ui.Bitmap) {
		a.mu.Lock()
		if !a.closed {
			a.images.fill(cacheKey, bmp)
		}
		a.mu.Unlock()
	}, func(error) {})
	a.mu.Lock()
	bmp, _ := a.images.get(cacheKey)
	a.mu.Unlock()
	return bmp
}

// lookupAccountAvatarBitmap loads and caches the local avatar of a subscribed
// account. Cache hits and misses never re-call AccountAvatarPath on steady
// frames, and existing local files are decoded and resized off the UI thread
// via App.imageQueue (setting pendingLocalAvatar while in-flight so
// renderAccountAvatar never falls back to a remote FetchImage for a local file).
func (a *App) lookupAccountAvatarBitmap(siteID, uid string) *ui.Bitmap {
	a.pendingLocalAvatar = false
	if a.backend == nil || uid == "" {
		return nil
	}
	normSite := normalizeSiteIDUI(siteID)
	cacheKey := "avatar::" + normSite + "::" + uid
	a.mu.Lock()
	if bmp, ok := a.images.get(cacheKey); ok {
		if bmp == nil && a.pending[cacheKey] {
			a.pendingLocalAvatar = true
		}
		a.mu.Unlock()
		return bmp
	}
	a.mu.Unlock()

	path := a.backend.AccountAvatarPath(normSite, uid)
	if path == "" {
		a.mu.Lock()
		if !a.closed {
			a.images.put(cacheKey, nil)
		}
		a.mu.Unlock()
		return nil
	}
	a.mu.Lock()
	a.images.reserve(cacheKey)
	a.mu.Unlock()

	requestGuarded(a, cacheKey, nil, func(ctx context.Context) (*ui.Bitmap, error) {
		select {
		case a.imageQueue <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-a.imageQueue }()
		return loadThumbBitmap(path, avatarThumbEdge), nil
	}, func(bmp *ui.Bitmap) {
		a.mu.Lock()
		if !a.closed {
			a.images.fill(cacheKey, bmp)
		}
		a.mu.Unlock()
	}, func(error) {})
	a.mu.Lock()
	bmp, _ := a.images.get(cacheKey)
	if bmp == nil && a.pending[cacheKey] {
		a.pendingLocalAvatar = true
	}
	a.mu.Unlock()
	return bmp
}

func findCompanionNoWatermarkRel(item *library.ItemMetadata, imageRel string) string {
	imageRel = strings.TrimSpace(filepath.ToSlash(imageRel))
	if item == nil || imageRel == "" {
		return ""
	}
	for _, pg := range item.NotePages {
		if strings.TrimSpace(filepath.ToSlash(pg.Image)) == imageRel && strings.TrimSpace(pg.NoWatermark) != "" {
			return strings.TrimSpace(filepath.ToSlash(pg.NoWatermark))
		}
	}
	ext := filepath.Ext(imageRel)
	stem := strings.TrimSuffix(imageRel, ext)
	if stem == "" {
		return ""
	}
	wantPrefix := stem + "_nowm."
	for _, mf := range item.Media {
		if mf.Role == "image_nowm" {
			p := strings.TrimSpace(filepath.ToSlash(mf.Path))
			if strings.HasPrefix(p, wantPrefix) {
				return p
			}
		}
	}
	return ""
}

func resolveCompanionNoWatermarkPathBackend(backend service.BackendAPI, itemKey string, item *library.ItemMetadata, imageRel, noWMRel string) string {
	if backend == nil || strings.TrimSpace(itemKey) == "" {
		return ""
	}
	candRel := strings.TrimSpace(filepath.ToSlash(noWMRel))
	if candRel == "" && item != nil {
		candRel = findCompanionNoWatermarkRel(item, imageRel)
	}
	if candRel == "" {
		return ""
	}
	full, err := backend.MediaPath(itemKey, candRel)
	if err != nil || full == "" {
		return ""
	}
	info, err := os.Stat(full)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return ""
	}
	return full
}

type viewerBitmapCacheEntry struct {
	bmp     *ui.Bitmap
	fullRes bool
	used    uint64
	bytes   int64
}

type viewerBitmapLRU struct {
	entries map[string]*viewerBitmapCacheEntry
	tick    uint64
	bytes   int64
}

func (c *viewerBitmapLRU) get(key string) (*ui.Bitmap, bool, bool) {
	if c == nil || key == "" {
		return nil, false, false
	}
	e, ok := c.entries[key]
	if !ok || e == nil || e.bmp == nil {
		return nil, false, false
	}
	c.tick++
	e.used = c.tick
	return e.bmp, e.fullRes, true
}

func (c *viewerBitmapLRU) put(key string, bmp *ui.Bitmap, fullRes bool) {
	if c == nil || key == "" || bmp == nil {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]*viewerBitmapCacheEntry)
	}
	if old, ok := c.entries[key]; ok {
		if old.fullRes && !fullRes {
			// Never downgrade a cached full-resolution bitmap to a Fit-capped one.
			c.tick++
			old.used = c.tick
			return
		}
		c.bytes -= old.bytes
	}
	c.tick++
	e := &viewerBitmapCacheEntry{
		bmp:     bmp,
		fullRes: fullRes,
		used:    c.tick,
		bytes:   bitmapBytes(bmp),
	}
	c.entries[key] = e
	c.bytes += e.bytes
	c.evict(key)
}

func (c *viewerBitmapLRU) evict(keep string) {
	for len(c.entries) > viewerCacheMaxEntries || c.bytes > viewerCacheMaxBytes {
		oldestKey, oldest := "", uint64(0)
		for k, e := range c.entries {
			if k == keep {
				continue
			}
			if oldestKey == "" || e.used < oldest {
				oldestKey, oldest = k, e.used
			}
		}
		if oldestKey == "" {
			return
		}
		c.bytes -= c.entries[oldestKey].bytes
		delete(c.entries, oldestKey)
	}
}

func (c *viewerBitmapLRU) clear() {
	c.entries = nil
	c.bytes = 0
}

type imageViewerSlideKey struct {
	index   int
	noWM    bool
	fullRes bool
}

type imageViewerSession struct {
	revision   uint64
	ctx        context.Context
	cancel     context.CancelFunc
	total      int
	itemKey    string
	relPaths   []string
	noWMRels   []string
	inlineRels []string
	localPaths []string
	noWMPaths  []string
	urls       []string
	fallbacks  [][]string
	libRev     int

	fullRes     []bool
	noWMFullRes []bool
	loading     map[imageViewerSlideKey]bool
}

func (s *imageViewerSession) slideCacheKey(idx int, noWM bool) string {
	if s == nil || idx < 0 || idx >= s.total {
		return ""
	}
	if noWM {
		if s.itemKey != "" && idx < len(s.noWMRels) && s.noWMRels[idx] != "" {
			return fmt.Sprintf("nowm:%d:%s::%s", s.libRev, s.itemKey, s.noWMRels[idx])
		}
		if idx < len(s.noWMPaths) && s.noWMPaths[idx] != "" {
			return fmt.Sprintf("nowmfile:%d:%s", s.libRev, s.noWMPaths[idx])
		}
		return ""
	}
	if s.itemKey != "" && idx < len(s.relPaths) && s.relPaths[idx] != "" {
		return fmt.Sprintf("item:%d:%s::%s", s.libRev, s.itemKey, s.relPaths[idx])
	}
	if idx < len(s.localPaths) && s.localPaths[idx] != "" {
		return fmt.Sprintf("file:%d:%s", s.libRev, s.localPaths[idx])
	}
	if idx < len(s.urls) && s.urls[idx] != "" {
		return "url:" + s.urls[idx]
	}
	return ""
}

func (s *imageViewerSession) noWMPathCacheKey(idx int) string {
	if s == nil || s.itemKey == "" || idx < 0 || idx >= len(s.noWMRels) || s.noWMRels[idx] == "" {
		return ""
	}
	return fmt.Sprintf("%d:%s::%s", s.libRev, s.itemKey, s.noWMRels[idx])
}

type imageViewerRuntime struct {
	mu            sync.Mutex
	disposed      bool
	stopAfterFunc func() bool
	cache         viewerBitmapLRU
	noWMPathCache map[string]string // key -> resolved path ("" marks verified missing)
	session       *imageViewerSession
}

var viewerRuntimes sync.Map // *App -> *imageViewerRuntime

func (a *App) viewerRuntime() *imageViewerRuntime {
	if a == nil {
		return &imageViewerRuntime{disposed: true}
	}
	if existing, ok := viewerRuntimes.Load(a); ok {
		return existing.(*imageViewerRuntime)
	}
	a.mu.Lock()
	closed := a.closed
	ctx := a.ctx
	a.mu.Unlock()
	if closed {
		return &imageViewerRuntime{disposed: true}
	}
	rt := &imageViewerRuntime{}
	actual, loaded := viewerRuntimes.LoadOrStore(a, rt)
	if !loaded {
		if ctx != nil {
			stop := context.AfterFunc(ctx, a.disposeImageViewerRuntime)
			rt.mu.Lock()
			if rt.disposed {
				rt.mu.Unlock()
				stop()
			} else {
				rt.stopAfterFunc = stop
				rt.mu.Unlock()
			}
		}
		if a.isClosed() {
			a.disposeImageViewerRuntime()
		}
	}
	return actual.(*imageViewerRuntime)
}

// disposeImageViewerRuntime synchronously cancels any active viewer session,
// clears cached viewer bitmaps, and removes the per-App runtime entry so
// CloseToTray() GC and working-set trimming reclaim memory immediately
// (DEC-030, INV-13).
func (a *App) disposeImageViewerRuntime() {
	if a == nil {
		return
	}
	val, ok := viewerRuntimes.LoadAndDelete(a)
	if !ok {
		return
	}
	r := val.(*imageViewerRuntime)
	r.mu.Lock()
	r.disposed = true
	stop := r.stopAfterFunc
	r.stopAfterFunc = nil
	if r.session != nil && r.session.cancel != nil {
		r.session.cancel()
	}
	r.session = nil
	r.cache.clear()
	r.noWMPathCache = nil
	r.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (a *App) clearImageViewerSession() {
	if a == nil {
		return
	}
	val, ok := viewerRuntimes.Load(a)
	if !ok {
		return
	}
	rt := val.(*imageViewerRuntime)
	rt.mu.Lock()
	if rt.session != nil && rt.session.cancel != nil {
		rt.session.cancel()
	}
	rt.session = nil
	rt.mu.Unlock()
}

type imageViewerOpenSpec struct {
	itemKey          string
	inlineSite       string
	urls             []string
	fallbackURLs     [][]string
	relPaths         []string
	localPaths       []string
	noWMRels         []string
	noWMPaths        []string
	inlinePageKinds  []string
	inlineMediaRels  []string
	inlineMediaPaths []string
	inlineMediaURLs  []string
	inlineDurations  []int
	inlineLoopMuted  []bool
	index            int
}

type viewerSlideTask struct {
	revision    uint64
	ctx         context.Context
	idx         int
	noWM        bool
	wantFullRes bool
	itemKey     string
	relPath     string
	localPath   string
	noWMRel     string
	noWMPath    string
	url         string
	fallbacks   []string
	cacheKey    string
	noWMKey     string
}

type viewerSlideResult struct {
	bmp               *ui.Bitmap
	fullRes           bool
	errMsg            string
	resolvedLocalPath string
	resolvedNoWMPath  string
	noWMMissing       bool
}

func padStringSlice(src []string, n int) []string {
	out := make([]string, n)
	for i := 0; i < n && i < len(src); i++ {
		out[i] = strings.TrimSpace(src[i])
	}
	return out
}

// OpenItemImageViewer resolves registered relative media paths via Backend.MediaPath (INV-08) and opens the image viewer.
// A live photo's cached motion clip plays inside the viewer (DEC-046 ①).
func (a *App) OpenItemImageViewer(itemKey string, urls []string, relPaths []string, index int) {
	a.openPostImageViewer(itemKey, "", urls, relPaths, nil, index)
}

// openPostImageViewer opens a post's images. liveURLs holds each image's
// online motion clip (实况) when the post is not cached; a cached clip is
// looked up in the library item and preferred. Live photos get the viewer's
// play button and play in place, cached or not (DEC-046 ①).
//
// Metadata lookup uses GetLibraryItemMetaOnly (no per-file disk scan) and
// per-slide MediaPath + companion stat checks run off the UI thread so opening
// a multi-image dynamic never stalls the click frame.
func (a *App) openPostImageViewer(itemKey, siteID string, urls, relPaths, liveURLs []string, index int) {
	n := maxInt(len(urls), len(relPaths))
	if n == 0 {
		return
	}
	if index < 0 {
		index = 0
	}
	index = min(index, n-1)

	kinds := make([]string, n)
	inlineRels := make([]string, n)
	inlinePaths := make([]string, n)
	inlineURLs := make([]string, n)
	durations := make([]int, n)
	noWMRels := make([]string, n)
	hasLive := false
	if a.backend != nil && itemKey != "" {
		if item, ok, err := a.backend.GetLibraryItemMetaOnly(itemKey); err == nil && ok {
			if siteID == "" {
				siteID = item.Site
			}
			for i := 0; i < n && i < len(relPaths); i++ {
				rel := relPaths[i]
				if rel == "" {
					continue
				}
				noWMRels[i] = findCompanionNoWatermarkRel(&item, rel)
				for _, m := range item.Media {
					if m.Path != rel || m.Motion == "" {
						continue
					}
					inlineRels[i] = m.Motion
					hasLive = true
					for _, clip := range item.Media {
						if clip.Path == m.Motion {
							durations[i] = clip.Duration
						}
					}
				}
			}
		}
	}
	for i := 0; i < n && i < len(liveURLs); i++ {
		if liveURLs[i] != "" {
			inlineURLs[i] = liveURLs[i]
			hasLive = true
		}
	}

	var specInlineKinds, specInlineRels, specInlinePaths, specInlineURLs []string
	var specInlineDurations []int
	var specInlineSite string
	if hasLive {
		for i := range kinds {
			kinds[i] = "image"
			if inlineRels[i] != "" || inlineURLs[i] != "" {
				kinds[i] = "live_photo"
			}
		}
		if viewerPageAutoplays(kinds[index]) && inlineRels[index] != "" && a.backend != nil && itemKey != "" {
			if p, err := a.backend.MediaPath(itemKey, inlineRels[index]); err == nil {
				inlinePaths[index] = p
			}
		}
		specInlineKinds = kinds
		specInlineRels = inlineRels
		specInlinePaths = inlinePaths
		specInlineURLs = inlineURLs
		specInlineDurations = durations
		specInlineSite = normalizeSiteIDUI(siteID)
	}

	a.openImageViewerSpec(imageViewerOpenSpec{
		itemKey:          itemKey,
		inlineSite:       specInlineSite,
		urls:             urls,
		relPaths:         relPaths,
		noWMRels:         noWMRels,
		inlinePageKinds:  specInlineKinds,
		inlineMediaRels:  specInlineRels,
		inlineMediaPaths: specInlinePaths,
		inlineMediaURLs:  specInlineURLs,
		inlineDurations:  specInlineDurations,
		index:            index,
	})
	if !a.ImageViewer.Open {
		return
	}
	if hasLive {
		if idx := a.ImageViewer.Index; idx >= 0 && idx < len(kinds) && viewerPageAutoplays(kinds[idx]) {
			a.startViewerInlinePage(idx)
		}
	}
}

// OpenImageViewer opens the in-app image viewer overlay, decoding local files or fetched image bytes.
func (a *App) OpenImageViewer(urls []string, localPaths []string, index int) {
	a.OpenImageViewerWithFallbacks(urls, nil, localPaths, index)
}

// OpenImageViewerWithFallbacks opens the in-app image viewer overlay with optional per-image fallback URLs.
func (a *App) OpenImageViewerWithFallbacks(urls []string, fallbackURLs [][]string, localPaths []string, index int) {
	a.openImageViewerWithCompanions(urls, fallbackURLs, localPaths, nil, index)
}

func (a *App) openImageViewerWithCompanions(urls []string, fallbackURLs [][]string, localPaths []string, noWatermarkPaths []string, index int) {
	a.openImageViewerSpec(imageViewerOpenSpec{
		urls:         urls,
		fallbackURLs: fallbackURLs,
		localPaths:   localPaths,
		noWMPaths:    noWatermarkPaths,
		index:        index,
	})
}

func (a *App) openImageViewerSpec(spec imageViewerOpenSpec) {
	total := maxInt(len(spec.urls), maxInt(len(spec.relPaths), len(spec.localPaths)))
	if total == 0 {
		return
	}
	a.closeImageViewer()
	revision := a.imageViewerRevision
	a.mu.Lock()
	parentCtx := a.ctx
	a.mu.Unlock()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	a.imageViewerCancel = cancel

	sanitizeViewerURL := func(u string) string {
		u = strings.TrimSpace(u)
		if strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "http://127.0.0.1") && !strings.HasPrefix(u, "http://localhost") {
			u = "https://" + strings.TrimPrefix(u, "http://")
		}
		return u
	}
	// Ensure URLs use https and never leak external Referer.
	cleanURLs := make([]string, len(spec.urls))
	for i, u := range spec.urls {
		cleanURLs[i] = sanitizeViewerURL(u)
	}
	var cleanFallbacks [][]string
	if len(spec.fallbackURLs) > 0 {
		cleanFallbacks = make([][]string, len(spec.fallbackURLs))
		for i, list := range spec.fallbackURLs {
			if len(list) == 0 {
				continue
			}
			cands := make([]string, 0, len(list))
			for _, u := range list {
				if cu := sanitizeViewerURL(u); cu != "" {
					cands = append(cands, cu)
				}
			}
			cleanFallbacks[i] = cands
		}
	}
	index := spec.index
	if index < 0 {
		index = 0
	}
	index = min(index, total-1)

	cleanRelPaths := padStringSlice(spec.relPaths, total)
	cleanLocalPaths := padStringSlice(spec.localPaths, total)
	cleanNoWMRels := padStringSlice(spec.noWMRels, total)
	cleanNoWMPaths := padStringSlice(spec.noWMPaths, total)
	cleanInlineRels := padStringSlice(spec.inlineMediaRels, total)

	var cleanInlinePaths []string
	if len(spec.inlineMediaPaths) > 0 || len(spec.inlineMediaRels) > 0 {
		cleanInlinePaths = padStringSlice(spec.inlineMediaPaths, total)
	}

	a.ImageViewer = ImageViewerState{
		Open:               true,
		ItemKey:            strings.TrimSpace(spec.itemKey),
		RelPaths:           cleanRelPaths,
		URLs:               cleanURLs,
		FallbackURLs:       cleanFallbacks,
		LocalPaths:         cleanLocalPaths,
		NoWatermarkPaths:   cleanNoWMPaths,
		ShowNoWatermark:    false,
		InlineSite:         spec.inlineSite,
		InlinePageKinds:    spec.inlinePageKinds,
		InlineMediaPaths:   cleanInlinePaths,
		InlineMediaURLs:    spec.inlineMediaURLs,
		InlineDurations:    spec.inlineDurations,
		InlineLoopMuted:    spec.inlineLoopMuted,
		InlinePageIndex:    -1,
		Index:              index,
		Zoom:               1,
		Fit:                true,
		Bitmaps:            make([]*ui.Bitmap, total),
		Errors:             make([]string, total),
		NoWatermarkBitmaps: make([]*ui.Bitmap, total),
		NoWatermarkErrors:  make([]string, total),
	}

	sess := &imageViewerSession{
		revision:    revision,
		ctx:         ctx,
		cancel:      cancel,
		total:       total,
		itemKey:     a.ImageViewer.ItemKey,
		relPaths:    cleanRelPaths,
		noWMRels:    cleanNoWMRels,
		inlineRels:  cleanInlineRels,
		localPaths:  cleanLocalPaths,
		noWMPaths:   cleanNoWMPaths,
		urls:        cleanURLs,
		fallbacks:   cleanFallbacks,
		libRev:      a.libraryRev,
		fullRes:     make([]bool, total),
		noWMFullRes: make([]bool, total),
		loading:     make(map[imageViewerSlideKey]bool),
	}

	rt := a.viewerRuntime()
	rt.mu.Lock()
	rt.session = sess
	// Pre-populate cached companion path availability for the active slide so
	// reopening a Weibo image shows the 原图/无水印 toggle with zero disk I/O.
	if noWMKey := sess.noWMPathCacheKey(index); noWMKey != "" && a.ImageViewer.NoWatermarkPaths[index] == "" {
		if resolved, ok := rt.noWMPathCache[noWMKey]; ok {
			if resolved != "" {
				a.ImageViewer.NoWatermarkPaths[index] = resolved
			} else {
				sess.noWMRels[index] = ""
			}
		}
	}
	rt.mu.Unlock()

	// Decode ONLY the clicked slide first; neighbors prefetch asynchronously once
	// the clicked slide is on screen, and _nowm companions decode lazily on toggle.
	a.loadViewerSlide(index, false, false, true)
}

func (a *App) viewerWantsFullRes() bool {
	return !a.ImageViewer.Fit || a.ImageViewer.Zoom > 1.001
}

func (a *App) viewerHasNoWatermark(idx int) bool {
	if idx < 0 {
		return false
	}
	if idx < len(a.ImageViewer.NoWatermarkPaths) && a.ImageViewer.NoWatermarkPaths[idx] != "" {
		return true
	}
	val, ok := viewerRuntimes.Load(a)
	if !ok {
		return false
	}
	rt := val.(*imageViewerRuntime)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.session == nil || rt.session.revision != a.imageViewerRevision || idx >= len(rt.session.noWMRels) {
		return false
	}
	return rt.session.noWMRels[idx] != ""
}

func (a *App) viewerHasInlineMedia(idx int) bool {
	if idx < 0 {
		return false
	}
	if idx < len(a.ImageViewer.InlineMediaPaths) && a.ImageViewer.InlineMediaPaths[idx] != "" {
		return true
	}
	if idx < len(a.ImageViewer.InlineMediaURLs) && a.ImageViewer.InlineMediaURLs[idx] != "" {
		return true
	}
	return a.viewerInlineRel(idx) != ""
}

func (a *App) viewerInlineRel(idx int) string {
	if idx < 0 {
		return ""
	}
	val, ok := viewerRuntimes.Load(a)
	if !ok {
		return ""
	}
	rt := val.(*imageViewerRuntime)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.session == nil || rt.session.revision != a.imageViewerRevision || idx >= len(rt.session.inlineRels) {
		return ""
	}
	return rt.session.inlineRels[idx]
}

func (a *App) viewerSlideIsLoading(idx int, noWM bool) bool {
	if idx < 0 {
		return false
	}
	val, ok := viewerRuntimes.Load(a)
	if !ok {
		return false
	}
	rt := val.(*imageViewerRuntime)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.session == nil || rt.session.revision != a.imageViewerRevision {
		return false
	}
	return rt.session.loading[imageViewerSlideKey{index: idx, noWM: noWM, fullRes: false}] ||
		rt.session.loading[imageViewerSlideKey{index: idx, noWM: noWM, fullRes: true}]
}

// lookupImageViewerPreviewBitmap returns an already-decoded Home/Library/remote
// thumbnail from App.images (pure in-memory map lookup, zero I/O) so Frame 0
// renders an immediate preview while the viewer slide decodes off-thread.
func (a *App) lookupImageViewerPreviewBitmap(idx int) *ui.Bitmap {
	if idx < 0 {
		return nil
	}
	var keys [3]string
	n := 0
	if a.ImageViewer.ItemKey != "" && idx < len(a.ImageViewer.RelPaths) && a.ImageViewer.RelPaths[idx] != "" {
		base := a.ImageViewer.ItemKey + "::" + a.ImageViewer.RelPaths[idx]
		keys[n] = base
		n++
		keys[n] = base + "@" + strconv.Itoa(gridThumbEdge)
		n++
	}
	if idx < len(a.ImageViewer.URLs) && a.ImageViewer.URLs[idx] != "" {
		keys[n] = "public-image:" + a.ImageViewer.URLs[idx]
		n++
	}
	if n == 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := 0; i < n; i++ {
		if bmp, ok := a.images.get(keys[i]); ok && bmp != nil {
			return bmp
		}
	}
	return nil
}

func (a *App) evictDistantViewerBitmaps() {
	cur := a.ImageViewer.Index
	n := len(a.ImageViewer.Bitmaps)
	if n <= viewerWindowRadius*2+1 {
		return
	}
	val, hasRT := viewerRuntimes.Load(a)
	var rt *imageViewerRuntime
	if hasRT {
		rt = val.(*imageViewerRuntime)
		rt.mu.Lock()
		defer rt.mu.Unlock()
	}
	for i := 0; i < n; i++ {
		if i >= cur-viewerWindowRadius && i <= cur+viewerWindowRadius {
			continue
		}
		a.ImageViewer.Bitmaps[i] = nil
		if i < len(a.ImageViewer.NoWatermarkBitmaps) {
			a.ImageViewer.NoWatermarkBitmaps[i] = nil
		}
		if rt != nil && rt.session != nil && rt.session.revision == a.imageViewerRevision {
			if i < len(rt.session.fullRes) {
				rt.session.fullRes[i] = false
			}
			if i < len(rt.session.noWMFullRes) {
				rt.session.noWMFullRes[i] = false
			}
		}
	}
}

func (a *App) ensureViewerSlideLoaded(idx int, wantFullRes bool) {
	a.loadViewerSlide(idx, false, wantFullRes, true)
}

func (a *App) ensureViewerNoWatermarkLoaded(idx int, wantFullRes bool) {
	a.loadViewerSlide(idx, true, wantFullRes, false)
}

func (a *App) maybeUpgradeCurrentViewerSlideFullRes() {
	if !a.ImageViewer.Open || !a.viewerWantsFullRes() {
		return
	}
	idx := a.ImageViewer.Index
	if a.ImageViewer.ShowNoWatermark && a.viewerHasNoWatermark(idx) {
		a.ensureViewerNoWatermarkLoaded(idx, true)
		return
	}
	a.ensureViewerSlideLoaded(idx, true)
}

func (a *App) onImageViewerPageChanged(nextIdx int) {
	a.evictDistantViewerBitmaps()
	a.ensureViewerSlideLoaded(nextIdx, false)
	if a.ImageViewer.ShowNoWatermark && a.viewerHasNoWatermark(nextIdx) {
		a.ensureViewerNoWatermarkLoaded(nextIdx, false)
	}
	a.persistWatchLaterImagePage(nextIdx)
}

func (a *App) prefetchViewerNeighbors(center int) {
	if !a.ImageViewer.Open || !a.hasDispatcher() {
		return
	}
	total := len(a.ImageViewer.Bitmaps)
	if total <= 1 {
		return
	}
	candidates := [2]int{center + 1, center - 1}
	rt := a.viewerRuntime()

	// First satisfy any neighbor already present in the reopen LRU cache with zero goroutines.
	var nextToFetch = -1
	for _, nb := range candidates {
		if nb < 0 || nb >= total {
			continue
		}
		if a.ImageViewer.Bitmaps[nb] != nil || (nb < len(a.ImageViewer.Errors) && a.ImageViewer.Errors[nb] != "") {
			continue
		}
		rt.mu.Lock()
		sess := rt.session
		if sess == nil || sess.revision != a.imageViewerRevision {
			rt.mu.Unlock()
			return
		}
		if key := sess.slideCacheKey(nb, false); key != "" {
			if bmp, fullRes, ok := rt.cache.get(key); ok {
				a.ImageViewer.Bitmaps[nb] = bmp
				sess.fullRes[nb] = fullRes
				if noWMKey := sess.noWMPathCacheKey(nb); noWMKey != "" && a.ImageViewer.NoWatermarkPaths[nb] == "" {
					if resolved, ok := rt.noWMPathCache[noWMKey]; ok {
						if resolved != "" {
							a.ImageViewer.NoWatermarkPaths[nb] = resolved
						} else {
							sess.noWMRels[nb] = ""
						}
					}
				}
				rt.mu.Unlock()
				continue
			}
		}
		// Keep at most one neighbor prefetch in flight at a time.
		if sess.loading[imageViewerSlideKey{index: nb, noWM: false, fullRes: false}] ||
			sess.loading[imageViewerSlideKey{index: nb, noWM: false, fullRes: true}] {
			rt.mu.Unlock()
			return
		}
		rt.mu.Unlock()
		if nextToFetch < 0 {
			nextToFetch = nb
		}
	}
	if nextToFetch >= 0 {
		a.loadViewerSlide(nextToFetch, false, false, true)
	}
}

func (a *App) loadViewerSlide(idx int, noWM bool, wantFullRes bool, triggerPrefetch bool) {
	if !a.ImageViewer.Open || idx < 0 {
		return
	}
	rt := a.viewerRuntime()
	rt.mu.Lock()
	sess := rt.session
	if sess == nil || sess.revision != a.imageViewerRevision || idx >= sess.total {
		rt.mu.Unlock()
		return
	}
	if !noWM {
		if idx < len(a.ImageViewer.Bitmaps) && a.ImageViewer.Bitmaps[idx] != nil && (!wantFullRes || sess.fullRes[idx]) {
			needNoWMResolve := sess.noWMRels[idx] != "" && a.ImageViewer.NoWatermarkPaths[idx] == ""
			if !needNoWMResolve {
				rt.mu.Unlock()
				if triggerPrefetch && idx == a.ImageViewer.Index {
					a.prefetchViewerNeighbors(idx)
				}
				return
			}
		}
	} else {
		if idx < len(a.ImageViewer.NoWatermarkBitmaps) && a.ImageViewer.NoWatermarkBitmaps[idx] != nil && (!wantFullRes || sess.noWMFullRes[idx]) {
			rt.mu.Unlock()
			return
		}
	}

	cacheKey := sess.slideCacheKey(idx, noWM)
	noWMKey := sess.noWMPathCacheKey(idx)
	if !noWM && noWMKey != "" && a.ImageViewer.NoWatermarkPaths[idx] == "" {
		if resolved, ok := rt.noWMPathCache[noWMKey]; ok {
			if resolved != "" {
				a.ImageViewer.NoWatermarkPaths[idx] = resolved
			} else {
				sess.noWMRels[idx] = ""
			}
		}
	}

	if cacheKey != "" {
		if bmp, fullRes, ok := rt.cache.get(cacheKey); ok && (!wantFullRes || fullRes) {
			needNoWMResolve := !noWM && sess.noWMRels[idx] != "" && a.ImageViewer.NoWatermarkPaths[idx] == ""
			if noWM {
				a.ImageViewer.NoWatermarkBitmaps[idx] = bmp
				a.ImageViewer.NoWatermarkErrors[idx] = ""
				sess.noWMFullRes[idx] = fullRes
				rt.mu.Unlock()
				a.evictDistantViewerBitmaps()
				return
			}
			a.ImageViewer.Bitmaps[idx] = bmp
			a.ImageViewer.Errors[idx] = ""
			sess.fullRes[idx] = fullRes
			if !needNoWMResolve {
				rt.mu.Unlock()
				a.evictDistantViewerBitmaps()
				if triggerPrefetch && idx == a.ImageViewer.Index {
					a.prefetchViewerNeighbors(idx)
				}
				return
			}
		}
	}

	sKey := imageViewerSlideKey{index: idx, noWM: noWM, fullRes: wantFullRes}
	if sess.loading[sKey] || (!wantFullRes && sess.loading[imageViewerSlideKey{index: idx, noWM: noWM, fullRes: true}]) {
		rt.mu.Unlock()
		return
	}
	sess.loading[sKey] = true

	var fbCopy []string
	if idx < len(sess.fallbacks) && len(sess.fallbacks[idx]) > 0 {
		fbCopy = append([]string(nil), sess.fallbacks[idx]...)
	}
	localPath := ""
	if idx < len(a.ImageViewer.LocalPaths) {
		localPath = a.ImageViewer.LocalPaths[idx]
	}
	noWMPath := ""
	if idx < len(a.ImageViewer.NoWatermarkPaths) {
		noWMPath = a.ImageViewer.NoWatermarkPaths[idx]
	}
	urlStr := ""
	if idx < len(sess.urls) {
		urlStr = sess.urls[idx]
	}
	task := viewerSlideTask{
		revision:    sess.revision,
		ctx:         sess.ctx,
		idx:         idx,
		noWM:        noWM,
		wantFullRes: wantFullRes,
		itemKey:     sess.itemKey,
		relPath:     sess.relPaths[idx],
		localPath:   localPath,
		noWMRel:     sess.noWMRels[idx],
		noWMPath:    noWMPath,
		url:         urlStr,
		fallbacks:   fbCopy,
		cacheKey:    cacheKey,
		noWMKey:     noWMKey,
	}
	rt.mu.Unlock()

	backend := a.backend
	reqKey := fmt.Sprintf("image-%d-%d-%t-%t", task.revision, idx, noWM, wantFullRes)
	requestGuarded(a, reqKey, func() bool {
		return a.ImageViewer.Open && a.imageViewerRevision == task.revision
	}, func(context.Context) (viewerSlideResult, error) {
		res := executeViewerSlideLoad(task.ctx, backend, task)
		rt.mu.Lock()
		if !rt.disposed && task.ctx.Err() == nil {
			if res.bmp != nil && task.cacheKey != "" {
				rt.cache.put(task.cacheKey, res.bmp, res.fullRes)
			}
			if task.noWMKey != "" && (res.resolvedNoWMPath != "" || res.noWMMissing) {
				if rt.noWMPathCache == nil {
					rt.noWMPathCache = make(map[string]string)
				}
				if len(rt.noWMPathCache) >= viewerNoWMCacheMaxEntries {
					clear(rt.noWMPathCache)
				}
				if res.resolvedNoWMPath != "" {
					rt.noWMPathCache[task.noWMKey] = res.resolvedNoWMPath
				} else {
					rt.noWMPathCache[task.noWMKey] = ""
				}
			}
		}
		if task.ctx.Err() != nil && rt.session != nil && rt.session.revision == task.revision {
			delete(rt.session.loading, sKey)
		}
		rt.mu.Unlock()
		return res, nil
	}, func(res viewerSlideResult) {
		rt.mu.Lock()
		activeSess := rt.session
		if activeSess != nil && activeSess.revision == task.revision {
			delete(activeSess.loading, sKey)
		}
		if task.noWM {
			if idx < len(a.ImageViewer.NoWatermarkPaths) {
				if res.resolvedNoWMPath != "" {
					a.ImageViewer.NoWatermarkPaths[idx] = res.resolvedNoWMPath
				} else if res.noWMMissing {
					a.ImageViewer.NoWatermarkPaths[idx] = ""
					if activeSess != nil && activeSess.revision == task.revision && idx < len(activeSess.noWMRels) {
						activeSess.noWMRels[idx] = ""
					}
				}
			}
			if idx < len(a.ImageViewer.NoWatermarkBitmaps) {
				if res.bmp != nil {
					if a.ImageViewer.NoWatermarkBitmaps[idx] == nil || res.fullRes || activeSess == nil || !activeSess.noWMFullRes[idx] {
						a.ImageViewer.NoWatermarkBitmaps[idx] = res.bmp
						if idx < len(a.ImageViewer.NoWatermarkErrors) {
							a.ImageViewer.NoWatermarkErrors[idx] = ""
						}
						if activeSess != nil && activeSess.revision == task.revision && idx < len(activeSess.noWMFullRes) {
							activeSess.noWMFullRes[idx] = res.fullRes
						}
					}
				} else if res.errMsg != "" && idx < len(a.ImageViewer.NoWatermarkErrors) {
					a.ImageViewer.NoWatermarkErrors[idx] = res.errMsg
				}
			}
			rt.mu.Unlock()
			a.evictDistantViewerBitmaps()
			if a.ImageViewer.Index == idx && a.ImageViewer.ShowNoWatermark && res.bmp != nil && !res.fullRes && a.viewerWantsFullRes() {
				a.ensureViewerNoWatermarkLoaded(idx, true)
			}
			return
		}

		if idx < len(a.ImageViewer.LocalPaths) && res.resolvedLocalPath != "" {
			a.ImageViewer.LocalPaths[idx] = res.resolvedLocalPath
		}
		if idx < len(a.ImageViewer.NoWatermarkPaths) {
			if res.resolvedNoWMPath != "" {
				a.ImageViewer.NoWatermarkPaths[idx] = res.resolvedNoWMPath
			} else if res.noWMMissing {
				a.ImageViewer.NoWatermarkPaths[idx] = ""
				if activeSess != nil && activeSess.revision == task.revision && idx < len(activeSess.noWMRels) {
					activeSess.noWMRels[idx] = ""
				}
			}
		}
		if idx < len(a.ImageViewer.Bitmaps) {
			if res.bmp != nil {
				if a.ImageViewer.Bitmaps[idx] == nil || res.fullRes || activeSess == nil || !activeSess.fullRes[idx] {
					a.ImageViewer.Bitmaps[idx] = res.bmp
					if idx < len(a.ImageViewer.Errors) {
						a.ImageViewer.Errors[idx] = ""
					}
					if activeSess != nil && activeSess.revision == task.revision && idx < len(activeSess.fullRes) {
						activeSess.fullRes[idx] = res.fullRes
					}
				}
			} else if res.errMsg != "" && idx < len(a.ImageViewer.Errors) {
				a.ImageViewer.Errors[idx] = res.errMsg
			}
		}
		rt.mu.Unlock()

		a.evictDistantViewerBitmaps()
		if a.ImageViewer.Index == idx && res.bmp != nil && !res.fullRes && a.viewerWantsFullRes() {
			a.ensureViewerSlideLoaded(idx, true)
		}
		if triggerPrefetch {
			a.prefetchViewerNeighbors(a.ImageViewer.Index)
		}
	}, nil)
}

func executeViewerSlideLoad(ctx context.Context, backend service.BackendAPI, task viewerSlideTask) viewerSlideResult {
	var res viewerSlideResult
	if ctx.Err() != nil {
		return res
	}
	maxEdge := viewerFitMaxEdge
	if task.wantFullRes {
		maxEdge = viewerMaxBitmapEdge
	}

	if task.noWM {
		path := task.noWMPath
		if path == "" && task.noWMRel != "" && task.itemKey != "" && backend != nil {
			path = resolveCompanionNoWatermarkPathBackend(backend, task.itemKey, nil, task.relPath, task.noWMRel)
			if path != "" {
				res.resolvedNoWMPath = path
			} else {
				res.noWMMissing = true
			}
		}
		if ctx.Err() != nil {
			return res
		}
		if path == "" {
			res.errMsg = "无水印伴侣图无法读取或格式不支持"
			return res
		}
		bmp, fullRes := loadBitmapFromFileCapped(path, maxEdge, viewerMaxBitmapPixels)
		if bmp == nil {
			res.errMsg = "无水印伴侣图无法读取或格式不支持"
			return res
		}
		res.bmp = bmp
		res.fullRes = fullRes
		return res
	}

	localPath := task.localPath
	if localPath == "" && task.relPath != "" && task.itemKey != "" && backend != nil {
		if p, err := backend.MediaPath(task.itemKey, task.relPath); err == nil && p != "" {
			localPath = p
			res.resolvedLocalPath = p
		}
	}
	if task.noWMPath == "" && task.noWMRel != "" && task.itemKey != "" && backend != nil && ctx.Err() == nil {
		if p := resolveCompanionNoWatermarkPathBackend(backend, task.itemKey, nil, task.relPath, task.noWMRel); p != "" {
			res.resolvedNoWMPath = p
		} else {
			res.noWMMissing = true
		}
	}
	if ctx.Err() != nil {
		return res
	}

	if localPath != "" {
		bmp, fullRes := loadBitmapFromFileCapped(localPath, maxEdge, viewerMaxBitmapPixels)
		if bmp == nil {
			res.errMsg = "本机图片无法读取或格式不支持"
			return res
		}
		res.bmp = bmp
		res.fullRes = fullRes
		return res
	}

	var cands []string
	seen := make(map[string]bool)
	addCand := func(u string) {
		if u != "" && !seen[u] {
			seen[u] = true
			cands = append(cands, u)
		}
	}
	addCand(task.url)
	for _, fb := range task.fallbacks {
		addCand(fb)
	}
	if len(cands) == 0 {
		res.errMsg = "图片未登记或路径不可访问"
		return res
	}
	if backend == nil {
		res.errMsg = "图片加载失败"
		return res
	}
	lastErr := ""
	for _, candURL := range cands {
		if ctx.Err() != nil {
			return res
		}
		raw, err := backend.FetchImage(ctx, candURL)
		if err != nil {
			lastErr = userErrorText(err)
			continue
		}
		if bmp, fullRes := decodeImageBytesToBitmapCapped(raw, maxEdge, viewerMaxBitmapPixels); bmp != nil {
			res.bmp = bmp
			res.fullRes = fullRes
			return res
		}
		lastErr = "图片格式不支持或文件损坏"
	}
	if lastErr != "" {
		res.errMsg = lastErr
	}
	return res
}

func loadBitmapFromFile(path string) *ui.Bitmap {
	bmp, _ := loadBitmapFromFileCapped(path, viewerMaxBitmapEdge, viewerMaxBitmapPixels)
	return bmp
}

func loadBitmapFromFileCapped(path string, maxEdge int, maxPixels int64) (*ui.Bitmap, bool) {
	raw := readBoundedImageFile(path)
	if len(raw) == 0 {
		return nil, false
	}
	return decodeImageBytesToBitmapCapped(raw, maxEdge, maxPixels)
}

func decodeImageBytesToBitmap(raw []byte) *ui.Bitmap {
	bmp, _ := decodeImageBytesToBitmapCapped(raw, viewerMaxBitmapEdge, viewerMaxBitmapPixels)
	return bmp
}

func decodeImageBytesToBitmapCapped(raw []byte, maxEdge int, maxPixels int64) (*ui.Bitmap, bool) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxImageDecodePixels {
		return nil, false
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil || img == nil {
		return nil, false
	}
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, false
	}
	if maxEdge <= 0 || maxEdge > viewerMaxBitmapEdge {
		maxEdge = viewerMaxBitmapEdge
	}
	if maxPixels <= 0 || maxPixels > viewerMaxBitmapPixels {
		maxPixels = viewerMaxBitmapPixels
	}
	w, h := srcW, srcH
	if w > maxEdge {
		h, w = max(1, int(int64(h)*int64(maxEdge)/int64(w))), maxEdge
	}
	if h > maxEdge {
		w, h = max(1, int(int64(w)*int64(maxEdge)/int64(h))), maxEdge
	}
	if int64(w)*int64(h) > maxPixels {
		ratio := math.Sqrt(float64(maxPixels) / float64(int64(w)*int64(h)))
		w = max(1, int(float64(w)*ratio))
		h = max(1, int(float64(h)*ratio))
		for int64(w)*int64(h) > maxPixels {
			if w >= h && w > 1 {
				w--
			} else if h > 1 {
				h--
			} else {
				break
			}
		}
	}
	fullRes := (w == srcW && h == srcH) || (maxEdge >= viewerMaxBitmapEdge && maxPixels >= viewerMaxBitmapPixels)
	if w == srcW && h == srcH {
		if rgba, ok := img.(*image.RGBA); ok && b.Min == (image.Point{}) {
			return ui.NewBitmap(rgba), true
		}
		rgba := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(rgba, rgba.Bounds(), img, b.Min, draw.Src)
		return ui.NewBitmap(rgba), true
	}
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.ApproxBiLinear.Scale(rgba, rgba.Bounds(), img, b, xdraw.Src, nil)
	return ui.NewBitmap(rgba), fullRes
}

// OpenPlayerOverlay opens the in-app media player overlay for an item, loading its registered MP4, danmaku XML, and subtitles via Backend.MediaPath.
func (a *App) OpenPlayerOverlay(item library.ItemMetadata) {
	a.openPlayerFile(item, "")
}

// openPlayerFile selects a registered file before opening the decoder once.
func (a *App) openPlayerFile(item library.ItemMetadata, selected string) {
	a.openPlayerFileAt(item, selected, 0)
}

func collectPlayableSegments(item library.ItemMetadata, selected string) []string {
	var segments []string
	seen := make(map[string]bool)
	add := func(path string) {
		if path != "" && !seen[path] {
			segments = append(segments, path)
			seen[path] = true
		}
	}
	for _, part := range item.Parts {
		add(part.File)
	}
	if item.Live != nil {
		for _, seg := range item.Live.Segments {
			add(seg.File)
		}
	}
	if item.DouyinVideo != nil {
		add(item.DouyinVideo.File)
	}
	for _, np := range item.NotePages {
		if selected != "" && np.Motion != "" && np.Motion == selected {
			// A live photo's motion clip plays on its own.
			return []string{np.Motion}
		}
		add(np.Video)
		if np.VideoInfo != nil {
			add(np.VideoInfo.File)
		}
	}
	for _, m := range item.Media {
		if m.Role == "video" || m.Role == "live_segment" {
			add(m.Path)
		}
		if selected != "" && m.Role == "motion" && m.Path == selected {
			// A live photo's motion clip plays on its own.
			segments, seen = nil, map[string]bool{}
			add(m.Path)
			break
		}
	}
	return segments
}

func buildPlayerSegmentItems(item library.ItemMetadata, segments []string) (string, []PlayerSegmentItem) {
	if len(segments) == 0 {
		return "", nil
	}
	partByFile := make(map[string]library.VideoPartRecord, len(item.Parts))
	for _, p := range item.Parts {
		if p.File != "" {
			partByFile[p.File] = p
		}
	}
	liveByFile := make(map[string]library.LiveSegmentInfo)
	if item.Live != nil {
		for _, s := range item.Live.Segments {
			if s.File != "" {
				liveByFile[s.File] = s
			}
		}
	}
	mediaByFile := make(map[string]library.MediaFile, len(item.Media))
	hasLiveMedia := false
	for _, m := range item.Media {
		if m.Path != "" {
			mediaByFile[m.Path] = m
		}
		if m.Role == "live_segment" {
			hasLiveMedia = true
		}
	}

	kind := "video"
	if item.Kind == "live" || item.Live != nil || hasLiveMedia {
		kind = "live"
	} else if len(item.Parts) > 0 {
		kind = "part"
	}

	out := make([]PlayerSegmentItem, 0, len(segments))
	for i, path := range segments {
		mf := mediaByFile[path]
		switch kind {
		case "live":
			ls := liveByFile[path]
			dur := int(math.Round(ls.DurationSec))
			if dur <= 0 {
				dur = mf.Duration
			}
			bytes := ls.Bytes
			if bytes <= 0 {
				bytes = mf.Bytes
			}
			out = append(out, PlayerSegmentItem{
				File:        path,
				Kind:        "live",
				Number:      i + 1,
				Label:       fmt.Sprintf("第 %d 段", i+1),
				Title:       fmt.Sprintf("直播分段 %d", i+1),
				DurationSec: dur,
				Spec:        formatLiveRecordingSpec(item.Live, path),
				Bytes:       bytes,
			})
		case "part":
			p := partByFile[path]
			num := p.Page
			if num <= 0 {
				num = i + 1
			}
			title := strings.TrimSpace(p.Title)
			if title == "" {
				title = fmt.Sprintf("分 P %d", num)
			}
			dur := p.Duration
			if dur <= 0 {
				dur = mf.Duration
			}
			out = append(out, PlayerSegmentItem{
				File:        path,
				Kind:        "part",
				Number:      num,
				Label:       fmt.Sprintf("P%d", num),
				Title:       title,
				DurationSec: dur,
				Spec:        formatPartQualitySpec(p, true),
				Bytes:       mf.Bytes,
			})
		default:
			title := fmt.Sprintf("视频 %d", i+1)
			if len(segments) == 1 && strings.TrimSpace(item.Title) != "" {
				title = strings.TrimSpace(item.Title)
			}
			out = append(out, PlayerSegmentItem{
				File:        path,
				Kind:        "video",
				Number:      i + 1,
				Label:       fmt.Sprintf("第 %d 段", i+1),
				Title:       title,
				DurationSec: mf.Duration,
				Bytes:       mf.Bytes,
			})
		}
	}
	return kind, out
}

// openPlayerFileAt opens a registered video file in PlayerOverlay and optionally seeks to seekSec once ready.
func (a *App) openPlayerFileAt(item library.ItemMetadata, selected string, seekSec float64) {
	a.pauseBGM()
	a.setPlayerFullscreen(false)
	segments := collectPlayableSegments(item, selected)
	a.PlayerOverlay.Segments = segments
	a.PlayerOverlay.SegmentKind, a.PlayerOverlay.SegmentItems = buildPlayerSegmentItems(item, segments)
	index := 0
	if selected != "" {
		index = -1
		for i, path := range segments {
			if path == selected {
				index = i
				break
			}
		}
	}
	a.openPlayerSegmentAt(item, index, seekSec)
}

func isGIFLibrarySegment(item library.ItemMetadata, relPath string) bool {
	if relPath == "" {
		return false
	}
	for _, m := range item.Media {
		if m.Path == relPath && m.GIF {
			return true
		}
	}
	for _, np := range item.NotePages {
		if !np.GIF {
			continue
		}
		if np.Video == relPath || np.Image == relPath || (np.VideoInfo != nil && np.VideoInfo.File == relPath) {
			return true
		}
	}
	return false
}

func (a *App) openPlayerSegment(item library.ItemMetadata, index int) {
	a.openPlayerSegmentAt(item, index, 0)
}

func (a *App) openPlayerSegmentAt(item library.ItemMetadata, index int, seekSec float64) {
	a.cancelPlayerPreview()
	a.clearPlayerSpeedBoost()
	a.closePlayerPopovers()
	a.playerOpenSeq++
	seq := a.playerOpenSeq
	a.closeLivePreview()
	if a.player != nil {
		_ = a.player.Close()
	}
	if len(a.PlayerOverlay.Segments) == 0 {
		a.PlayerOverlay.Segments = collectPlayableSegments(item, "")
	}
	if len(a.PlayerOverlay.SegmentItems) != len(a.PlayerOverlay.Segments) {
		a.PlayerOverlay.SegmentKind, a.PlayerOverlay.SegmentItems = buildPlayerSegmentItems(item, a.PlayerOverlay.Segments)
	}
	a.PlayerOverlay.Open = true
	a.PlayerOverlay.LastActiveAt = time.Time{}
	a.PlayerOverlay.ControlsHidden = false
	a.PlayerOverlay.focusCanvas = true
	a.PlayerOverlay.volumeScrubbing = false
	a.PlayerOverlay.opacityScrubbing = false
	a.PlayerOverlay.seekScrubbing = false
	a.PlayerOverlay.osdText = ""
	a.PlayerOverlay.osdUntil = time.Time{}
	a.PlayerOverlay.ItemKey = item.ItemKey
	a.resetWatchLaterPlayerState()
	a.PlayerOverlay.Title = item.Title
	a.PlayerOverlay.Segment = index
	a.PlayerOverlay.Chapters = nil
	a.PlayerOverlay.PendingSeekSec = max(0, seekSec)
	a.PlayerOverlay.DecoderMissing = false
	a.PlayerOverlay.MissingReason = ""
	a.PlayerOverlay.LoadError = ""
	a.PlayerOverlay.Loading = false
	a.PlayerOverlay.MediaPath = ""
	a.PlayerOverlay.SeekNormalized = 0
	a.PlayerOverlay.SubtitleOptions = []string{"关闭"}
	a.PlayerOverlay.LoopMuted = false
	a.PlayerOverlay.LoopPaused = false
	a.PlayerOverlay.PreviewMode = false
	a.PlayerOverlay.PreviewSite = ""
	a.PlayerOverlay.PreviewItemKey = ""
	a.PlayerOverlay.PreviewPendingKey = ""
	a.PlayerOverlay.PreviewCacheQueued = false
	a.PlayerOverlay.PreviewCacheError = ""
	a.PlayerOverlay.PreviewOnCache = nil
	if index < 0 || index >= len(a.PlayerOverlay.Segments) {
		a.PlayerOverlay.LoadError = "没有已登记的可播放视频，请补全缓存或检查文件。"
		return
	}
	a.PlayerOverlay.LoopMuted = isGIFLibrarySegment(item, a.PlayerOverlay.Segments[index])
	mediaPath, err := a.backend.MediaPath(item.ItemKey, a.PlayerOverlay.Segments[index])
	if err != nil {
		a.PlayerOverlay.LoadError = "视频文件不可访问：" + err.Error()
		return
	}
	a.PlayerOverlay.MediaPath = mediaPath
	var part library.VideoPartRecord
	for _, candidate := range item.Parts {
		if candidate.File == a.PlayerOverlay.Segments[index] {
			part = candidate
			break
		}
	}
	if len(part.Chapters) > 0 {
		a.PlayerOverlay.Chapters = append([]library.VideoChapter(nil), part.Chapters...)
	}
	// Opening a file (Media Foundation, D3D11) and parsing its danmaku take
	// up to a few hundred milliseconds: they run off the UI thread, which
	// shows the dark layer and a spinner meanwhile.
	a.PlayerOverlay.Loading = true
	itemKey, backend := item.ItemKey, a.backend
	var danmakuPath string
	if part.Danmaku != "" {
		if path, err := backend.MediaPath(itemKey, part.Danmaku); err == nil {
			danmakuPath = path
		}
	}
	type subtitleFile struct{ lang, path string }
	var subtitleFiles []subtitleFile
	for _, rel := range part.Subtitles {
		if strings.ToLower(filepath.Ext(rel)) != ".vtt" {
			continue
		}
		path, err := backend.MediaPath(itemKey, rel)
		if err != nil {
			continue
		}
		lang := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
		if i := strings.IndexByte(lang, '.'); i >= 0 {
			lang = lang[i+1:]
		}
		subtitleFiles = append(subtitleFiles, subtitleFile{lang, path})
	}
	type opened struct {
		dec     player.MediaDecoder
		danmaku *player.DanmakuEngine
		tracks  []player.SubtitleTrack
	}
	current := func() bool {
		return a.playerOpenSeq == seq && a.PlayerOverlay.Open && a.PlayerOverlay.MediaPath == mediaPath
	}
	requestGuardedCleanup(a, fmt.Sprintf("player-open-%d", seq), current, func(ctx context.Context) (opened, error) {
		if err := ctx.Err(); err != nil {
			return opened{}, err
		}
		dec, err := player.OpenMediaFile(mediaPath)
		if err != nil {
			return opened{}, err
		}
		if err := ctx.Err(); err != nil {
			_ = dec.Close()
			return opened{}, err
		}
		out := opened{dec: dec}
		if danmakuPath != "" {
			if raw, err := os.ReadFile(danmakuPath); err == nil {
				if eng, err := player.ParseDanmakuXML(raw); err == nil {
					out.danmaku = eng
				}
			}
		}
		for _, f := range subtitleFiles {
			raw, err := os.ReadFile(f.path)
			if err != nil {
				continue
			}
			if cues := player.ParseWebVTT(raw); len(cues) > 0 {
				out.tracks = append(out.tracks, player.SubtitleTrack{Lang: f.lang, Label: f.lang, Cues: cues})
			}
		}
		return out, nil
	}, func(res opened) {
		a.PlayerOverlay.Loading = false
		if err := a.player.LoadDecoder(mediaPath, res.dec); err != nil {
			a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
			if a.PlayerOverlay.DecoderMissing {
				a.PlayerOverlay.MissingReason = err.Error()
			} else {
				a.PlayerOverlay.MissingReason = ""
			}
			a.PlayerOverlay.LoadError = "无法播放此文件：" + err.Error()
			return
		}
		if res.danmaku != nil {
			a.player.SetDanmakuEngine(res.danmaku)
		}
		for _, t := range res.tracks {
			a.PlayerOverlay.SubtitleOptions = append(a.PlayerOverlay.SubtitleOptions, t.Lang)
		}
		a.player.SetSubtitles(res.tracks)
		a.applyPlayerPrefs()
		if a.PlayerOverlay.LoopMuted {
			a.player.SetMuted(true)
		}
		if a.PlayerOverlay.PendingSeekSec > 0 {
			target := a.PlayerOverlay.PendingSeekSec
			a.PlayerOverlay.PendingSeekSec = 0
			_ = a.player.Seek(target)
		}
		a.player.Play() // videos start playing as soon as they open
	}, func(err error) {
		a.PlayerOverlay.Loading = false
		a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
		if a.PlayerOverlay.DecoderMissing {
			a.PlayerOverlay.MissingReason = err.Error()
		} else {
			a.PlayerOverlay.MissingReason = ""
		}
		a.PlayerOverlay.LoadError = "无法播放此文件：" + err.Error()
	}, func(res opened) {
		if res.dec != nil {
			_ = res.dec.Close()
		}
	})
}

// previewCacheAction binds the active temporary video preview to the owning
// work/post's cache-to-library action in PlayerOverlay.
type previewCacheAction struct {
	ItemKey    string
	PendingKey string
	Enqueue    func(context.Context) error
}

// openRemoteVideoPreview stages an uncached online video via Backend.StagePreviewMedia
// (allowlisted CDN, zero Cookie) and plays it in PlayerOverlay.
func (a *App) openRemoteVideoPreview(siteID, title, rawURL string) {
	a.openRemoteVideoPreviewWithCache(siteID, title, rawURL, false, previewCacheAction{})
}

func (a *App) openRemoteVideoPreviewOpts(siteID, title, rawURL string, loopMuted bool) {
	a.openRemoteVideoPreviewWithCache(siteID, title, rawURL, loopMuted, previewCacheAction{})
}

func (a *App) openRemoteVideoPreviewWithCache(siteID, title, rawURL string, loopMuted bool, cache previewCacheAction) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || a.backend == nil {
		return
	}
	a.cancelPlayerPreview()
	a.clearPlayerSpeedBoost()
	a.closePlayerPopovers()
	a.pauseBGM()
	a.closeLivePreview()
	a.setPlayerFullscreen(false)
	if a.player != nil {
		_ = a.player.Close()
	}

	a.PlayerOverlay.Open = true
	a.PlayerOverlay.LastActiveAt = time.Time{}
	a.PlayerOverlay.ControlsHidden = false
	a.PlayerOverlay.focusCanvas = true
	a.PlayerOverlay.volumeScrubbing = false
	a.PlayerOverlay.opacityScrubbing = false
	a.PlayerOverlay.seekScrubbing = false
	a.PlayerOverlay.osdText = ""
	a.PlayerOverlay.osdUntil = time.Time{}
	a.PlayerOverlay.ItemKey = ""
	a.resetWatchLaterPlayerState()
	a.PlayerOverlay.Title = firstNonEmptyStrUI(title, "在线视频预览")
	a.PlayerOverlay.Segments = nil
	a.PlayerOverlay.SegmentItems = nil
	a.PlayerOverlay.SegmentKind = ""
	a.PlayerOverlay.Segment = 0
	a.PlayerOverlay.Chapters = nil
	a.PlayerOverlay.PendingSeekSec = 0
	a.PlayerOverlay.DecoderMissing = false
	a.PlayerOverlay.MissingReason = ""
	a.PlayerOverlay.LoadError = ""
	a.PlayerOverlay.Loading = true
	a.PlayerOverlay.MediaPath = ""
	a.PlayerOverlay.SeekNormalized = 0
	a.PlayerOverlay.SubtitleOptions = []string{"关闭"}
	a.PlayerOverlay.LoopMuted = loopMuted
	a.PlayerOverlay.LoopPaused = false
	a.PlayerOverlay.PreviewMode = true
	a.PlayerOverlay.PreviewSite = strings.TrimSpace(siteID)
	a.PlayerOverlay.PreviewItemKey = strings.TrimSpace(cache.ItemKey)
	a.PlayerOverlay.PreviewPendingKey = strings.TrimSpace(cache.PendingKey)
	a.PlayerOverlay.PreviewCacheQueued = false
	a.PlayerOverlay.PreviewCacheError = ""
	a.PlayerOverlay.PreviewOnCache = cache.Enqueue

	a.playerOpenSeq++
	seq := a.playerOpenSeq
	a.mu.Lock()
	parentCtx := a.ctx
	a.mu.Unlock()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	previewCtx, previewCancel := context.WithCancel(parentCtx)
	a.playerPreviewCancel = previewCancel

	backend := a.backend
	type previewOpened struct {
		path string
		dec  player.MediaDecoder
	}
	current := func() bool {
		return a.playerOpenSeq == seq && a.PlayerOverlay.Open
	}
	requestGuardedCleanup(a, fmt.Sprintf("player-preview-%d", seq), current, func(_ context.Context) (previewOpened, error) {
		defer previewCancel()
		stagedPath, err := backend.StagePreviewMedia(previewCtx, siteID, rawURL, ".mp4")
		if err != nil {
			return previewOpened{}, err
		}
		if err := previewCtx.Err(); err != nil {
			return previewOpened{}, err
		}
		dec, err := player.OpenMediaFile(stagedPath)
		if err != nil {
			return previewOpened{}, err
		}
		if err := previewCtx.Err(); err != nil {
			_ = dec.Close()
			return previewOpened{}, err
		}
		return previewOpened{path: stagedPath, dec: dec}, nil
	}, func(res previewOpened) {
		if a.playerOpenSeq == seq {
			a.playerPreviewCancel = nil
		}
		a.PlayerOverlay.Loading = false
		a.PlayerOverlay.MediaPath = res.path
		if err := a.player.LoadDecoder(res.path, res.dec); err != nil {
			a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
			if a.PlayerOverlay.DecoderMissing {
				a.PlayerOverlay.MissingReason = err.Error()
			} else {
				a.PlayerOverlay.MissingReason = ""
			}
			a.PlayerOverlay.LoadError = "无法预览此视频：" + err.Error()
			return
		}
		a.applyPlayerPrefs()
		if a.PlayerOverlay.LoopMuted {
			a.player.SetMuted(true)
		}
		a.player.Play()
	}, func(err error) {
		if a.playerOpenSeq == seq {
			a.playerPreviewCancel = nil
		}
		a.PlayerOverlay.Loading = false
		a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
		if a.PlayerOverlay.DecoderMissing {
			a.PlayerOverlay.MissingReason = err.Error()
		} else {
			a.PlayerOverlay.MissingReason = ""
		}
		a.PlayerOverlay.LoadError = "无法预览此视频：" + userErrorText(err)
	}, func(res previewOpened) {
		if res.dec != nil {
			_ = res.dec.Close()
		}
	})
}
