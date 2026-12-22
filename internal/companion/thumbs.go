package companion

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/storage"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	thumbMaxCacheBytes    int64 = 256 << 20 // 256 MiB disk LRU cache (docs/design/mobile.md §3)
	thumbEvictTargetBytes int64 = 216 << 20 // evict down to ~85% to avoid scanning on every miss
	thumbHotMemCacheBytes int64 = 32 << 20  // 32 MiB hot in-memory LRU (serves ?w=480 & ?w=2560)
	thumbMaxSourceByte    int64 = 64 << 20  // refuse decoding absurdly large source files
	thumbPassthroughMaxB  int64 = 2 << 20   // pass through small already-sized JPEGs without re-encode
	thumbMaxPixels        int64 = 100_000_000
	thumbJPEGQuality            = 82
	thumbChtimesThrottle        = 10 * time.Minute
)

type thumbMemEntry struct {
	key    string
	prefix string
	data   []byte
}

type thumbFlight struct {
	waiters int
	cancel  context.CancelFunc
	done    chan struct{}
	data    []byte
	err     error
}

// thumbCache generates and LRU-caches resized JPEG thumbnails under
// <DataDir>/cache/companion-thumbs/ (docs/design/mobile.md §3, §6), accelerated
// by a bounded 32 MiB hot RAM LRU, singleflight deduplication, bounded decode
// concurrency, and tracked disk accounting so cache misses never re-stat the
// entire cache directory.
type thumbCache struct {
	mu          sync.Mutex
	dir         string
	maxBytes    int64
	hotMaxBytes int64
	gen         uint64

	diskScanned bool
	diskBytes   int64

	hotBytes int64
	hotLRU   *list.List
	hotMap   map[string]*list.Element

	inflight map[string]*thumbFlight
	sem      chan struct{}
}

func thumbDecodeWorkerLimit() int {
	n := runtime.NumCPU() / 2
	if n < 2 {
		return 2
	}
	if n > 4 {
		return 4
	}
	return n
}

func newThumbCache(dataDir string) *thumbCache {
	return &thumbCache{
		dir:         filepath.Join(dataDir, filepath.FromSlash(ThumbsCacheRelDir)),
		maxBytes:    thumbMaxCacheBytes,
		hotMaxBytes: thumbHotMemCacheBytes,
		hotLRU:      list.New(),
		hotMap:      make(map[string]*list.Element),
		inflight:    make(map[string]*thumbFlight),
		sem:         make(chan struct{}, thumbDecodeWorkerLimit()),
	}
}

// isResizableImageExt reports whether relPath is a raster image suitable
// for ?w= JPEG resizing. GIF previews use the first frame (design §6).
func isResizableImageExt(relPath string) bool {
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif":
		return true
	default:
		return false
	}
}

// GetOrBuild returns resized JPEG bytes for srcPath scaled so its longest edge is <= maxEdge.
func (tc *thumbCache) GetOrBuild(itemKey, relPath, srcPath string, maxEdge int) ([]byte, error) {
	return tc.GetOrBuildContext(context.Background(), itemKey, relPath, srcPath, maxEdge)
}

// GetOrBuildContext returns resized JPEG bytes for srcPath scaled so its longest edge
// is <= maxEdge, respecting ctx cancellation while waiting for decode capacity.
// For w <= 480 (list thumbnails), results are also persisted under cache/companion-thumbs/
// keyed by itemKey prefix + content hash/mtime so deleting an item invalidates cleanly.
func (tc *thumbCache) GetOrBuildContext(ctx context.Context, itemKey, relPath, srcPath string, maxEdge int) ([]byte, error) {
	if maxEdge <= 0 {
		return nil, errors.New("invalid maxEdge")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		return nil, err
	}
	if info.Size() <= 0 || info.Size() > thumbMaxSourceByte {
		return nil, fmt.Errorf("image size out of bounds: %d", info.Size())
	}

	prefix := thumbKeyPrefix(itemKey)
	cacheKey := thumbFileName(itemKey, relPath, maxEdge, info.Size(), info.ModTime().UnixNano())
	cacheOnDisk := tc.dir != "" && maxEdge <= 480

	// 1. Hot in-memory LRU lookup (zero disk I/O).
	if raw, ok := tc.getHot(cacheKey); ok {
		return raw, nil
	}

	// 2. Context-aware singleflight coalescing across concurrent requests for the same key.
	tc.mu.Lock()
	tc.ensureInitLocked()
	if elem, ok := tc.hotMap[cacheKey]; ok {
		tc.hotLRU.MoveToFront(elem)
		raw := elem.Value.(*thumbMemEntry).data
		tc.mu.Unlock()
		return raw, nil
	}
	fl, joined := tc.inflight[cacheKey]
	if joined {
		fl.waiters++
		tc.mu.Unlock()
	} else {
		gen := tc.gen
		workCtx, workCancel := context.WithCancel(context.Background())
		fl = &thumbFlight{
			waiters: 1,
			cancel:  workCancel,
			done:    make(chan struct{}),
		}
		tc.inflight[cacheKey] = fl
		tc.mu.Unlock()

		go func() {
			defer workCancel()
			data, buildErr := tc.loadOrBuildSingle(workCtx, prefix, cacheKey, srcPath, info.Size(), maxEdge, cacheOnDisk, gen)
			fl.data = data
			fl.err = buildErr
			tc.mu.Lock()
			if tc.inflight[cacheKey] == fl {
				delete(tc.inflight, cacheKey)
			}
			tc.mu.Unlock()
			close(fl.done)
		}()
	}

	select {
	case <-fl.done:
		return fl.data, fl.err
	case <-ctx.Done():
		tc.mu.Lock()
		fl.waiters--
		var cancelFn context.CancelFunc
		if fl.waiters <= 0 {
			if tc.inflight[cacheKey] == fl {
				delete(tc.inflight, cacheKey)
			}
			cancelFn = fl.cancel
		}
		tc.mu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		return nil, ctx.Err()
	}
}

func (tc *thumbCache) loadOrBuildSingle(
	ctx context.Context,
	prefix, cacheKey, srcPath string,
	srcSize int64,
	maxEdge int,
	cacheOnDisk bool,
	startGen uint64,
) ([]byte, error) {
	var cachePath string
	if cacheOnDisk {
		cachePath = filepath.Join(tc.dir, cacheKey)
		if st, sErr := os.Stat(cachePath); sErr == nil && st.Mode().IsRegular() && st.Size() > 0 {
			if raw, rErr := os.ReadFile(cachePath); rErr == nil && len(raw) > 0 {
				if time.Since(st.ModTime()) > thumbChtimesThrottle {
					now := time.Now()
					_ = os.Chtimes(cachePath, now, now)
				}
				tc.putHot(cacheKey, prefix, raw, startGen)
				return raw, nil
			}
		}
	}

	// Acquire bounded decode slot so concurrent mobile scroll bursts never spike
	// desktop RAM/CPU or stall desktop UI responsiveness.
	select {
	case tc.sem <- struct{}{}:
		defer func() { <-tc.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	jpegBytes, err := resizeImageToJPEG(srcPath, srcSize, maxEdge)
	if err != nil {
		return nil, err
	}

	tc.putHot(cacheKey, prefix, jpegBytes, startGen)

	if cacheOnDisk {
		tc.mu.Lock()
		if tc.gen == startGen {
			_ = os.MkdirAll(tc.dir, 0o700)
			if storage.WriteFileAtomic(cachePath, jpegBytes, 0o600) == nil {
				if !tc.diskScanned {
					tc.scanDiskBytesLocked()
				} else {
					tc.diskBytes += int64(len(jpegBytes))
				}
				if tc.diskBytes > tc.maxBytes {
					tc.evictLRULocked()
				}
			}
		}
		tc.mu.Unlock()
	}
	return jpegBytes, nil
}

func (tc *thumbCache) ensureInitLocked() {
	if tc.hotLRU == nil {
		tc.hotLRU = list.New()
	}
	if tc.hotMap == nil {
		tc.hotMap = make(map[string]*list.Element)
	}
	if tc.inflight == nil {
		tc.inflight = make(map[string]*thumbFlight)
	}
	if tc.sem == nil {
		tc.sem = make(chan struct{}, thumbDecodeWorkerLimit())
	}
	if tc.hotMaxBytes <= 0 {
		tc.hotMaxBytes = thumbHotMemCacheBytes
	}
}

func (tc *thumbCache) getHot(key string) ([]byte, bool) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.hotMap == nil {
		return nil, false
	}
	elem, ok := tc.hotMap[key]
	if !ok {
		return nil, false
	}
	tc.hotLRU.MoveToFront(elem)
	return elem.Value.(*thumbMemEntry).data, true
}

func (tc *thumbCache) putHot(key, prefix string, data []byte, expectGen uint64) {
	if len(data) == 0 {
		return
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.ensureInitLocked()
	if tc.gen != expectGen || int64(len(data)) > tc.hotMaxBytes {
		return
	}
	if elem, ok := tc.hotMap[key]; ok {
		ent := elem.Value.(*thumbMemEntry)
		tc.hotBytes -= int64(len(ent.data))
		ent.data = data
		tc.hotBytes += int64(len(data))
		tc.hotLRU.MoveToFront(elem)
	} else {
		elem := tc.hotLRU.PushFront(&thumbMemEntry{key: key, prefix: prefix, data: data})
		tc.hotMap[key] = elem
		tc.hotBytes += int64(len(data))
	}
	for tc.hotBytes > tc.hotMaxBytes {
		oldest := tc.hotLRU.Back()
		if oldest == nil {
			break
		}
		tc.hotLRU.Remove(oldest)
		ent := oldest.Value.(*thumbMemEntry)
		delete(tc.hotMap, ent.key)
		tc.hotBytes -= int64(len(ent.data))
	}
}

// InvalidateItem removes all cached thumbnails belonging to itemKey (design §3).
func (tc *thumbCache) InvalidateItem(itemKey string) {
	if tc == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	prefix := thumbKeyPrefix(itemKey)
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.gen++
	for k, elem := range tc.hotMap {
		ent := elem.Value.(*thumbMemEntry)
		if ent.prefix == prefix {
			tc.hotLRU.Remove(elem)
			delete(tc.hotMap, k)
			tc.hotBytes -= int64(len(ent.data))
		}
	}
	if tc.dir == "" {
		return
	}
	entries, err := os.ReadDir(tc.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			info, iErr := e.Info()
			if os.Remove(filepath.Join(tc.dir, e.Name())) == nil && iErr == nil && tc.diskScanned {
				tc.diskBytes -= info.Size()
				if tc.diskBytes < 0 {
					tc.diskBytes = 0
				}
			}
		}
	}
}

// ClearAll removes all cached thumbnails (used when a batch delete occurs without per-item keys).
func (tc *thumbCache) ClearAll() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	tc.gen++
	if tc.hotLRU != nil {
		tc.hotLRU.Init()
	}
	clear(tc.hotMap)
	tc.hotBytes = 0
	tc.diskBytes = 0
	tc.diskScanned = true
	if tc.dir == "" {
		return
	}
	entries, err := os.ReadDir(tc.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			_ = os.Remove(filepath.Join(tc.dir, e.Name()))
		}
	}
}

func (tc *thumbCache) scanDiskBytesLocked() {
	entries, err := os.ReadDir(tc.dir)
	if err != nil {
		tc.diskBytes = 0
		tc.diskScanned = true
		return
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jpg") {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	tc.diskBytes = total
	tc.diskScanned = true
}

func (tc *thumbCache) evictLRULocked() {
	entries, err := os.ReadDir(tc.dir)
	if err != nil {
		return
	}
	type fileEntry struct {
		path    string
		size    int64
		modTime time.Time
	}
	var list []fileEntry
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jpg") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		list = append(list, fileEntry{
			path:    filepath.Join(tc.dir, e.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}
	tc.diskBytes = total
	tc.diskScanned = true
	if total <= tc.maxBytes {
		return
	}
	target := tc.maxBytes
	if tc.maxBytes == thumbMaxCacheBytes {
		target = thumbEvictTargetBytes
	} else {
		target = tc.maxBytes * 85 / 100
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].modTime.Before(list[j].modTime)
	})
	for _, f := range list {
		if total <= target {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
	if total < 0 {
		total = 0
	}
	tc.diskBytes = total
}

func thumbKeyPrefix(itemKey string) string {
	sum := sha256.Sum256([]byte(itemKey))
	return hex.EncodeToString(sum[:8]) + "_"
}

func thumbFileName(itemKey, relPath string, maxEdge int, size, modNano int64) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%d|%d|%d", itemKey, relPath, maxEdge, size, modNano)
	return thumbKeyPrefix(itemKey) + hex.EncodeToString(h.Sum(nil)[:12]) + ".jpg"
}

func resizeImageToJPEG(srcPath string, srcSize int64, maxEdge int) ([]byte, error) {
	f, err := os.Open(srcPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > thumbMaxPixels {
		return nil, errors.New("image dimensions out of bounds")
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	// Fast path: already-JPEG image within maxEdge and reasonable byte budget
	// needs neither full pixel decode nor lossy re-encode.
	if format == "jpeg" && cfg.Width <= maxEdge && cfg.Height <= maxEdge && srcSize > 0 && srcSize <= thumbPassthroughMaxB {
		raw, rErr := io.ReadAll(io.LimitReader(f, thumbPassthroughMaxB+1))
		if rErr == nil && int64(len(raw)) <= thumbPassthroughMaxB && len(raw) > 2 {
			return raw, nil
		}
		if _, sErr := f.Seek(0, io.SeekStart); sErr != nil {
			return nil, sErr
		}
	}

	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}

	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dstW, dstH := w, h
	if w > maxEdge || h > maxEdge {
		if w >= h {
			dstW = maxEdge
			dstH = max(1, int(int64(h)*int64(maxEdge)/int64(w)))
		} else {
			dstH = maxEdge
			dstW = max(1, int(int64(w)*int64(maxEdge)/int64(h)))
		}
	}

	var outImg image.Image = img
	if dstW != w || dstH != h {
		dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		draw.BiLinear.Scale(dst, dst.Bounds(), img, bounds, draw.Over, nil)
		outImg = dst
	}

	var buf bytes.Buffer
	buf.Grow(32 << 10)
	if err := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: thumbJPEGQuality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
