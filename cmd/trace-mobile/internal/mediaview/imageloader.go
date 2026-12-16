package mediaview

import (
	"container/list"
	"context"
	"sync"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"github.com/egoist/mygo/ui"
)

const (
	defaultMaxDecodedImages = 120
	maxConcurrentImageLoads = 8
	maxPendingInteractive   = 64
	maxPendingPrefetch      = 24
	uiUpdateCoalesceWindow  = 8 * time.Millisecond
)

type imagePriority uint8

const (
	imagePriorityPrefetch imagePriority = iota
	imagePriorityInteractive
)

type decodedEntry struct {
	path string
	src  ui.ImageSource
}

type pendingImageTask struct {
	path     string
	host     pagekit.Host
	gen      uint64
	priority imagePriority
	notifyUI bool
}

type imageFailState struct {
	until    time.Time
	attempts int
}

// ImageLoaderStats reports privacy-safe counters for decoded image loading.
type ImageLoaderStats struct {
	CachedItems      int
	InFlight         int
	QueuedVisible    int
	QueuedPrefetch   int
	CacheHits        int64
	CacheMisses      int64
	Loaded           int64
	Failures         int64
	DroppedStale     int64
	CoalescedUpdates int64
}

// ImageLoader manages bounded in-memory decoded ui.ImageSource objects fetched
// via Host.FetchImage. It uses a lazy bounded worker pool with LIFO priority
// scheduling for visible viewport items, a lower-priority prefetch tier,
// immediate cancellation on Clear(), progressive failure backoff, and coalesced
// UI invalidations. It never writes to disk (NFR-MOB-DATA-001).
type ImageLoader struct {
	mu             sync.Mutex
	maxItems       int
	gen            uint64
	sessionCtx     context.Context
	sessionCancel  context.CancelFunc
	lru            *list.List
	entries        map[string]*list.Element
	inflight       map[string]bool
	inflightNotify map[string]bool
	queued         map[string]*pendingImageTask
	interactive    []*pendingImageTask
	prefetch       []*pendingImageTask
	activeWorkers  int
	failed         map[string]imageFailState

	updateTimer   *time.Timer
	updatePending bool
	updateSeq     uint64
	updateHost    pagekit.Host

	cacheHits        int64
	cacheMisses      int64
	loaded           int64
	failures         int64
	droppedStale     int64
	coalescedUpdates int64
}

// NewImageLoader creates a bounded in-memory decoded image loader.
func NewImageLoader(maxItems int) *ImageLoader {
	if maxItems <= 0 {
		maxItems = defaultMaxDecodedImages
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ImageLoader{
		maxItems:       maxItems,
		sessionCtx:     ctx,
		sessionCancel:  cancel,
		lru:            list.New(),
		entries:        make(map[string]*list.Element, maxItems),
		inflight:       make(map[string]bool),
		inflightNotify: make(map[string]bool),
		queued:         make(map[string]*pendingImageTask),
		failed:         make(map[string]imageFailState),
	}
}

// Clear drops all decoded images, cancels all in-flight fetches, and discards
// queued tasks (called on disconnect or viewer close).
func (l *ImageLoader) Clear() {
	l.mu.Lock()
	l.gen++
	oldCancel := l.sessionCancel
	l.sessionCtx, l.sessionCancel = context.WithCancel(context.Background())
	l.lru.Init()
	clear(l.entries)
	clear(l.inflight)
	clear(l.inflightNotify)
	clear(l.queued)
	l.interactive = nil
	l.prefetch = nil
	clear(l.failed)
	if l.updateTimer != nil {
		l.updateTimer.Stop()
		l.updateTimer = nil
	}
	l.updatePending = false
	l.updateSeq++
	l.updateHost = nil
	l.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
}

// Len returns the number of decoded images currently in memory.
func (l *ImageLoader) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lru.Len()
}

// Stats returns a snapshot of cache/queue/loading metrics.
func (l *ImageLoader) Stats() ImageLoaderStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return ImageLoaderStats{
		CachedItems:      l.lru.Len(),
		InFlight:         len(l.inflight),
		QueuedVisible:    len(l.interactive),
		QueuedPrefetch:   len(l.prefetch),
		CacheHits:        l.cacheHits,
		CacheMisses:      l.cacheMisses,
		Loaded:           l.loaded,
		Failures:         l.failures,
		DroppedStale:     l.droppedStale,
		CoalescedUpdates: l.coalescedUpdates,
	}
}

// GetOrLoad returns a cached decoded image immediately, or schedules an
// asynchronous interactive-priority fetch via Host.FetchImage and notifies
// Host.Update on completion. Re-requesting a queued path promotes it to the
// front of the LIFO viewport queue so visible items always load first.
func (l *ImageLoader) GetOrLoad(h pagekit.Host, path string) (src ui.ImageSource, loading bool, failed bool) {
	if path == "" || h == nil {
		return nil, false, false
	}
	now := time.Now()
	l.mu.Lock()
	if elem, ok := l.entries[path]; ok {
		l.lru.MoveToFront(elem)
		l.cacheHits++
		src = elem.Value.(*decodedEntry).src
		l.mu.Unlock()
		return src, false, false
	}
	if fs, ok := l.failed[path]; ok && now.Before(fs.until) {
		l.mu.Unlock()
		return nil, false, true
	}
	if l.inflight[path] {
		// If a background prefetch is already in flight and now became visible,
		// ensure completion triggers a UI redraw.
		l.inflightNotify[path] = true
		l.mu.Unlock()
		return nil, true, false
	}
	if existing, ok := l.queued[path]; ok {
		existing.host = h
		existing.notifyUI = true
		l.promoteInteractiveLocked(existing)
		l.mu.Unlock()
		return nil, true, false
	}
	if h.Client() == nil {
		l.mu.Unlock()
		return nil, false, false
	}
	l.cacheMisses++
	task := &pendingImageTask{
		path:     path,
		host:     h,
		gen:      l.gen,
		priority: imagePriorityInteractive,
		notifyUI: true,
	}
	l.enqueueInteractiveLocked(task)
	l.maybeSpawnWorkerLocked()
	l.mu.Unlock()
	return nil, true, false
}

// Prefetch queues paths at low priority behind all visible viewport loads.
// Prefetched images warm the in-memory decoded cache silently without forcing
// unnecessary UI redraws unless promoted by GetOrLoad.
func (l *ImageLoader) Prefetch(h pagekit.Host, paths ...string) {
	if h == nil || len(paths) == 0 || h.Client() == nil {
		return
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := l.entries[path]; ok {
			continue
		}
		if l.inflight[path] {
			continue
		}
		if _, ok := l.queued[path]; ok {
			continue
		}
		if fs, ok := l.failed[path]; ok && now.Before(fs.until) {
			continue
		}
		task := &pendingImageTask{
			path:     path,
			host:     h,
			gen:      l.gen,
			priority: imagePriorityPrefetch,
			notifyUI: false,
		}
		l.enqueuePrefetchLocked(task)
		l.maybeSpawnWorkerLocked()
	}
}

// Retry clears any cached failure for path and triggers a fresh interactive load.
func (l *ImageLoader) Retry(h pagekit.Host, path string) {
	if path == "" {
		return
	}
	l.mu.Lock()
	delete(l.failed, path)
	l.mu.Unlock()
	l.GetOrLoad(h, path)
}

func (l *ImageLoader) enqueueInteractiveLocked(task *pendingImageTask) {
	if len(l.interactive) >= maxPendingInteractive {
		// Drop the oldest off-screen queued item so fast scrolling never builds
		// an unbounded backlog of scrolled-past thumbnails.
		oldest := l.interactive[0]
		copy(l.interactive, l.interactive[1:])
		l.interactive[len(l.interactive)-1] = nil
		l.interactive = l.interactive[:len(l.interactive)-1]
		delete(l.queued, oldest.path)
		l.droppedStale++
	}
	l.interactive = append(l.interactive, task)
	l.queued[task.path] = task
}

func (l *ImageLoader) enqueuePrefetchLocked(task *pendingImageTask) {
	if len(l.prefetch) >= maxPendingPrefetch {
		oldest := l.prefetch[0]
		copy(l.prefetch, l.prefetch[1:])
		l.prefetch[len(l.prefetch)-1] = nil
		l.prefetch = l.prefetch[:len(l.prefetch)-1]
		delete(l.queued, oldest.path)
		l.droppedStale++
	}
	l.prefetch = append(l.prefetch, task)
	l.queued[task.path] = task
}

func (l *ImageLoader) promoteInteractiveLocked(task *pendingImageTask) {
	if task.priority == imagePriorityPrefetch {
		l.prefetch = removePendingTask(l.prefetch, task)
		task.priority = imagePriorityInteractive
		l.enqueueInteractiveLocked(task)
		return
	}
	// Already interactive: move to top of LIFO stack if not already last.
	n := len(l.interactive)
	if n > 1 && l.interactive[n-1] != task {
		l.interactive = removePendingTask(l.interactive, task)
		l.interactive = append(l.interactive, task)
	}
}

func removePendingTask(slice []*pendingImageTask, target *pendingImageTask) []*pendingImageTask {
	for i, item := range slice {
		if item == target {
			copy(slice[i:], slice[i+1:])
			slice[len(slice)-1] = nil
			return slice[:len(slice)-1]
		}
	}
	return slice
}

func (l *ImageLoader) maybeSpawnWorkerLocked() {
	if l.activeWorkers >= maxConcurrentImageLoads {
		return
	}
	if len(l.interactive) == 0 && len(l.prefetch) == 0 {
		return
	}
	l.activeWorkers++
	go l.workerLoop()
}

func (l *ImageLoader) popNextTaskLocked() (*pendingImageTask, context.Context) {
	if n := len(l.interactive); n > 0 {
		// LIFO: serve the most recently visible item first.
		task := l.interactive[n-1]
		l.interactive[n-1] = nil
		l.interactive = l.interactive[:n-1]
		delete(l.queued, task.path)
		return task, l.sessionCtx
	}
	if n := len(l.prefetch); n > 0 {
		// FIFO for prefetch tier when interactive queue is idle.
		task := l.prefetch[0]
		copy(l.prefetch, l.prefetch[1:])
		l.prefetch[n-1] = nil
		l.prefetch = l.prefetch[:n-1]
		delete(l.queued, task.path)
		return task, l.sessionCtx
	}
	return nil, nil
}

func (l *ImageLoader) workerLoop() {
	for {
		l.mu.Lock()
		task, sessionCtx := l.popNextTaskLocked()
		if task == nil {
			l.activeWorkers--
			l.mu.Unlock()
			return
		}
		if task.gen != l.gen {
			l.mu.Unlock()
			continue
		}
		if _, cached := l.entries[task.path]; cached {
			l.mu.Unlock()
			continue
		}
		l.inflight[task.path] = true
		l.inflightNotify[task.path] = task.notifyUI
		l.mu.Unlock()

		l.executeTask(task, sessionCtx)
	}
}

func (l *ImageLoader) executeTask(task *pendingImageTask, sessionCtx context.Context) {
	ctx, cancel := context.WithTimeout(sessionCtx, 15*time.Second)
	defer cancel()

	var raw []byte
	var err error
	if ic := task.host.ImageCache(); ic != nil {
		if shared, ok := ic.GetShared(task.path); ok {
			raw = shared
		}
	}
	if len(raw) == 0 {
		raw, err = task.host.FetchImage(ctx, task.path)
	}

	var decoded ui.ImageSource
	if err == nil && len(raw) > 0 && ctx.Err() == nil {
		decoded, err = ui.DecodeImage(raw)
	}

	l.mu.Lock()
	if l.gen != task.gen {
		l.mu.Unlock()
		return
	}
	notifyUI := l.inflightNotify[task.path]
	delete(l.inflight, task.path)
	delete(l.inflightNotify, task.path)
	if err != nil || decoded == nil {
		l.failures++
		prev := l.failed[task.path]
		attempts := prev.attempts + 1
		l.failed[task.path] = imageFailState{
			until:    time.Now().Add(imageFailureCooldown(attempts)),
			attempts: attempts,
		}
		if notifyUI {
			l.scheduleUpdateLocked(task.host, task.gen)
		}
		l.mu.Unlock()
		return
	}

	l.loaded++
	delete(l.failed, task.path)
	if elem, ok := l.entries[task.path]; ok {
		elem.Value.(*decodedEntry).src = decoded
		l.lru.MoveToFront(elem)
	} else {
		elem := l.lru.PushFront(&decodedEntry{path: task.path, src: decoded})
		l.entries[task.path] = elem
		for l.lru.Len() > l.maxItems {
			oldest := l.lru.Back()
			if oldest == nil {
				break
			}
			l.lru.Remove(oldest)
			delete(l.entries, oldest.Value.(*decodedEntry).path)
		}
	}
	if notifyUI {
		l.scheduleUpdateLocked(task.host, task.gen)
	}
	l.mu.Unlock()
}

func (l *ImageLoader) scheduleUpdateLocked(h pagekit.Host, gen uint64) {
	if h == nil {
		return
	}
	l.updateHost = h
	if l.updatePending {
		l.coalescedUpdates++
		return
	}
	l.updatePending = true
	l.updateSeq++
	seq := l.updateSeq
	l.updateTimer = time.AfterFunc(uiUpdateCoalesceWindow, func() {
		l.mu.Lock()
		if !l.updatePending || l.gen != gen || l.updateSeq != seq {
			l.mu.Unlock()
			return
		}
		host := l.updateHost
		l.updatePending = false
		l.updateTimer = nil
		l.updateHost = nil
		l.mu.Unlock()
		if host != nil {
			host.Update(nil)
		}
	})
}

func imageFailureCooldown(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 3 * time.Second
	case attempts == 2:
		return 8 * time.Second
	default:
		return 15 * time.Second
	}
}
