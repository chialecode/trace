package companion

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/storage"
)

// TestStoreReadsNonBlockingDuringDiskWrite verifies that Store.Authenticate,
// Store.Devices, Store.NodeID, Store.Count, and Store.TouchDevice never block
// behind a slow companion.json disk fsync (SaveHomePosition or async TouchDevice).
func TestStoreReadsNonBlockingDuringDiskWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := OpenStore(dir, "DeskPC")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t0 := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	dev, token, err := store.AddDevice("Phone", "Pixel", "android", companionapi.ChannelDev, "192.168.1.50", t0)
	if err != nil {
		t.Fatalf("AddDevice: %v", err)
	}

	writeStarted := make(chan struct{})
	writeRelease := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	store.writeJSON = func(path string, v any) error {
		startOnce.Do(func() { close(writeStarted) })
		<-writeRelease
		return storage.WriteJSONAtomic(path, v, 0o600)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(writeRelease) })
		store.WaitFlush()
	})

	saveErrCh := make(chan error, 1)
	go func() {
		saveErrCh <- store.SaveHomePosition(dev.ID, "all", companionapi.HomePosition{
			Site:     "all",
			Key:      "bilibili:video:BV1TEST",
			PubTs:    t0.Unix(),
			OffsetPx: 120,
		})
	}()

	select {
	case <-writeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("SaveHomePosition never entered disk write")
	}

	// While SaveHomePosition is blocked in fsync, all read operations AND
	// TouchDevice MUST return immediately without waiting for disk I/O.
	readsDone := make(chan struct{})
	go func() {
		defer close(readsDone)
		if rec, ok := store.Authenticate(token); !ok || rec.ID != dev.ID {
			t.Errorf("Authenticate failed while disk write blocked: ok=%v rec=%+v", ok, rec)
		}
		if devs := store.Devices(); len(devs) != 1 || devs[0].ID != dev.ID {
			t.Errorf("Devices() unexpected while disk write blocked: %+v", devs)
		}
		if store.Count() != 1 || store.NodeID() == "" {
			t.Errorf("Count/NodeID unexpected while disk write blocked")
		}
		store.TouchDevice(dev.ID, "192.168.1.51", t0.Add(time.Minute))
	}()

	select {
	case <-readsDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Store read/TouchDevice blocked waiting for companion.json fsync")
	}

	releaseOnce.Do(func() { close(writeRelease) })
	select {
	case sErr := <-saveErrCh:
		if sErr != nil {
			t.Fatalf("SaveHomePosition: %v", sErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SaveHomePosition")
	}
	store.WaitFlush()

	// Verify both the home position and newer TouchDevice address survived on disk.
	reloaded, err := OpenStore(dir, "DeskPC")
	if err != nil {
		t.Fatalf("reload OpenStore: %v", err)
	}
	devs := reloaded.Devices()
	if len(devs) != 1 || devs[0].LastAddr != "192.168.1.51" {
		t.Fatalf("reloaded device did not preserve TouchDevice addr: %+v", devs)
	}
	pos, err := reloaded.HomePositions(dev.ID)
	if err != nil || pos["all"].Key != "bilibili:video:BV1TEST" {
		t.Fatalf("reloaded HomePositions = (%+v, %v), want BV1TEST", pos, err)
	}
}

// TestEventFeedChangedCoalescesUnkeyedButPreservesKeyedReadSync verifies that
// unkeyed EventFeedChanged bursts (from batch downloads / live checkpoints)
// coalesce to 1/sec, while keyed read-sync events ("sub:...") stay immediate.
func TestEventFeedChangedCoalescesUnkeyedButPreservesKeyedReadSync(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 11, 30, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	cl := &wsClient{
		coalesce:   time.Second,
		now:        clock,
		lastProgAt: make(map[string]time.Time),
		pendingPrg: make(map[string]companionapi.EventFrame),
		notify:     make(chan struct{}, 1),
		done:       make(chan struct{}),
	}

	for i := 0; i < 50; i++ {
		cl.enqueue(companionapi.EventFrame{Type: companionapi.EventFeedChanged})
	}
	cl.enqueue(companionapi.EventFrame{Type: companionapi.EventFeedChanged, Key: "sub:sub-1"})
	cl.enqueue(companionapi.EventFrame{Type: companionapi.EventFeedChanged, Key: "sub:sub-2"})

	batch, closed := cl.popBatch()
	if closed {
		t.Fatal("unexpected closed")
	}
	// Expect 1 immediate unkeyed feed:changed + 2 immediate keyed read-sync frames.
	if len(batch) != 3 {
		t.Fatalf("batch len = %d, want 3 (1 coalesced unkeyed + 2 keyed): %+v", len(batch), batch)
	}
	if batch[0].Key != "" || batch[1].Key != "sub:sub-1" || batch[2].Key != "sub:sub-2" {
		t.Fatalf("unexpected batch keys: %+v", batch)
	}

	// Advancing clock by 1s flushes the single trailing coalesced unkeyed event.
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	trailing, _ := cl.popBatch()
	if len(trailing) != 1 || trailing[0].Type != companionapi.EventFeedChanged || trailing[0].Key != "" {
		t.Fatalf("trailing batch = %+v, want 1 coalesced unkeyed feed:changed", trailing)
	}
}

type blockingSleepInhibitor struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingSleepInhibitor) SetActive(bool) error {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return nil
}

func (b *blockingSleepInhibitor) Close() error { return nil }

// TestManagerStatusAndEventBusNeverBlockOnSleepOrThumbIO verifies that:
//  1. Manager.Status() never blocks on sleepMu while SleepInhibitor.SetActive runs.
//  2. handleBackendEvent never blocks service.eventBus.Publish when thumbCache.mu
//     is contended during item deletion.
func TestManagerStatusAndEventBusNeverBlockOnSleepOrThumbIO(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	backend := newTestCompanionBackend(t, true)
	defer backend.Close()

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	inhib := &blockingSleepInhibitor{entered: entered, release: release}

	mgr, err := NewManager(ManagerOptions{
		DataDir:            root,
		Channel:            companionapi.ChannelDev,
		NodeName:           "NonBlockPC",
		Version:            "0.2.0-dev",
		Backend:            backend,
		ListenOverrides:    []string{"127.0.0.1"},
		AdvertiseOverrides: []string{"127.0.0.1"},
		SleepInhibitor:     inhib,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		mgr.Shutdown(companionapi.ByeReasonExit)
	})

	port := pickFreeLoopbackPort(t)
	if err := mgr.ApplySettings(true, port); err != nil {
		t.Fatalf("ApplySettings: %v", err)
	}
	_, token, err := mgr.Store().AddDevice("Phone", "Pixel", "android", companionapi.ChannelDev, "127.0.0.1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetPreventSleep(true)

	// Connect a WS client -> triggers async sleep reconcile which blocks inside inhib.SetActive.
	phone := newPinnedPhoneClient(mgr.Status().Fingerprint, fmt.Sprintf("https://127.0.0.1:%d", port))
	ws := phone.dialWS(t, companionapi.PathEvents, token)
	defer ws.Close()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("SleepInhibitor.SetActive was not invoked after WS connect")
	}

	// Manager.Status() MUST return immediately while sleepMu is held by SetActive!
	statusDone := make(chan struct{})
	go func() {
		_ = mgr.Status()
		close(statusDone)
	}()
	select {
	case <-statusDone:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("Manager.Status() blocked on sleepMu during SleepInhibitor.SetActive")
	}

	// Hold thumbCache.mu and verify handleBackendEvent returns immediately.
	mgr.thumbs.mu.Lock()
	evDone := make(chan struct{})
	go func() {
		mgr.handleBackendEvent(service.Event{Type: service.EventLibraryChanged, Message: "deleted:bilibili:video:BV1TEST"})
		mgr.handleBackendEvent(service.Event{Type: service.EventLibraryChanged, Message: "deleted_batch:5"})
		close(evDone)
	}()
	select {
	case <-evDone:
	case <-time.After(300 * time.Millisecond):
		mgr.thumbs.mu.Unlock()
		t.Fatal("handleBackendEvent blocked on thumbCache.mu during deleted event")
	}
	mgr.thumbs.mu.Unlock()
	releaseOnce.Do(func() { close(release) })
}

type auditCompanionBackend struct {
	service.BackendAPI
	mu            sync.Mutex
	metaOnlyKeys  []string
	listFilters   []library.FeedFilter
	diagCalls     atomic.Int32
	subCheckCalls atomic.Int32
	statsCalls    atomic.Int32
	worksCalls    atomic.Int32
	tasks         []download.Task
}

func (b *auditCompanionBackend) SubscriptionCheckStatus() string {
	b.subCheckCalls.Add(1)
	if p, ok := b.BackendAPI.(subscriptionCheckStatusProvider); ok {
		return p.SubscriptionCheckStatus()
	}
	return "空闲（共 0 个订阅）"
}

func (b *auditCompanionBackend) DiagnosticsSnapshot() service.Diagnostics {
	b.diagCalls.Add(1)
	return b.BackendAPI.DiagnosticsSnapshot()
}

func (b *auditCompanionBackend) LibraryStatistics() (library.Statistics, error) {
	b.statsCalls.Add(1)
	return b.BackendAPI.LibraryStatistics()
}

func (b *auditCompanionBackend) SubscriptionAccountWorks() map[string]service.AccountWorks {
	b.worksCalls.Add(1)
	return b.BackendAPI.SubscriptionAccountWorks()
}

func (b *auditCompanionBackend) ListDownloadTasks() ([]download.Task, error) {
	b.mu.Lock()
	out := append([]download.Task(nil), b.tasks...)
	b.mu.Unlock()
	return out, nil
}

func (b *auditCompanionBackend) GetLibraryItemMetaOnly(key string) (library.ItemMetadata, bool, error) {
	b.mu.Lock()
	b.metaOnlyKeys = append(b.metaOnlyKeys, key)
	b.mu.Unlock()
	return b.BackendAPI.GetLibraryItemMetaOnly(key)
}

func (b *auditCompanionBackend) ListLibraryItems(f library.FeedFilter) ([]library.ItemMetadata, error) {
	b.mu.Lock()
	b.listFilters = append(b.listFilters, f)
	b.mu.Unlock()
	return b.BackendAPI.ListLibraryItems(f)
}

// TestMobileConnectEndpointsAvoidFullScansAndRespectCancellation verifies the
// exact desktop companion server hot-path fixes that prevented mobile connect
// from starving library.db:
//  1. GET /api/v1/tasks/downloads NEVER passes a colon-less TargetID to
//     GetLibraryItemMetaOnly (eliminating unindexed `OR raw_id = ?` full scans)
//     and deduplicates repeated lookups within one request.
//  2. GET /api/v1/checks/plan uses SubscriptionCheckStatus() with ZERO
//     DiagnosticsSnapshot() / library.db queries.
//  3. GET /api/v1/live/recordings & /live/incidents pass SincePubTs > 0 and
//     MetaOnly == true, and GET /api/v1/library passes MetaOnly == true.
//  4. Pre-canceled requests bail before hitting backend queries.
func TestMobileConnectEndpointsAvoidFullScansAndRespectCancellation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	realBackend := newTestCompanionBackend(t, true)
	defer realBackend.Close()

	// Seed a cached weibo dynamic (for upgrade lookup) and a recent live recording.
	now := time.Now().UTC()
	cacheDir := realBackend.Locations().DefaultCacheDir
	wbDir := filepath.Join(cacheDir, "weibo", "5501", "posts", "5100001")
	if err := os.MkdirAll(wbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "01.jpg"), []byte("img"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := realBackend.LibraryStore().SaveItem(wbDir, library.ItemMetadata{
		Version:  1,
		Site:     "weibo",
		Kind:     "dynamic",
		ID:       "5100001",
		Status:   "complete",
		Title:    "Weibo Cached",
		PubTs:    now.Add(-time.Hour).Unix(),
		CachedAt: now.Format(time.RFC3339),
		Author:   library.ItemAuthor{Site: "weibo", UID: "5501", Name: "WeiboAuthor"},
		Media:    []library.MediaFile{{Role: "image", Path: "01.jpg"}},
	}); err != nil {
		t.Fatalf("SaveItem weibo: %v", err)
	}

	audit := &auditCompanionBackend{
		BackendAPI: realBackend,
		tasks: []download.Task{
			// Uncached queued/failed tasks with colon-less TargetIDs (used to cause full-table raw_id scans!).
			{TaskID: "t1", Site: "bilibili", Kind: "video", TargetID: "BV1UNCACHED01", Status: "queued"},
			{TaskID: "t2", Site: "bilibili", Kind: "video", TargetID: "BV1UNCACHED01", Status: "failed"}, // duplicate key: should hit per-request cache
			{TaskID: "t3", Site: "douyin", Kind: "video", TargetID: "7399999999999", Status: "queued"},
			{TaskID: "t4", Site: "x", Kind: "", TargetID: "1999999999999", Status: "paused"},
			// Upgrade task for cached weibo dynamic without ItemKey set: must resolve via canonical weibo:dynamic:5100001!
			{TaskID: "t5", Site: "weibo", Kind: "upgrade", TargetID: "5100001", Status: "failed"},
		},
	}

	store, err := OpenStore(root, "AuditPC")
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := store.AddDevice("Phone", "Pixel", "android", companionapi.ChannelDev, "192.168.1.9", now)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServerOptions{
		Backend:  audit,
		Store:    store,
		Pairing:  newPairingManager(func() time.Time { return now }, nil),
		Hub:      newEventHub(func() time.Time { return now }, nil),
		Channel:  companionapi.ChannelDev,
		NodeName: "AuditPC",
		Version:  "0.2.0-dev",
		Now:      func() time.Time { return now },
	})

	doReq := func(ctx context.Context, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		req.RemoteAddr = "192.168.1.9:54321"
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(companionapi.HeaderProtocol, "1")
		req.Header.Set(companionapi.HeaderChannel, companionapi.ChannelDev)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /api/v1/tasks/downloads
	recTasks := doReq(context.Background(), companionapi.PathTasksDownloads)
	if recTasks.Code != http.StatusOK {
		t.Fatalf("GET tasks/downloads = %d body=%s", recTasks.Code, recTasks.Body.String())
	}
	var tasksResp companionapi.DownloadTasksResponse
	if err := json.Unmarshal(recTasks.Body.Bytes(), &tasksResp); err != nil {
		t.Fatalf("decode tasks/downloads: %v", err)
	}
	if len(tasksResp.Items) != 5 {
		t.Fatalf("tasks count = %d, want 5", len(tasksResp.Items))
	}
	// Verify upgrade task t5 still resolved its canonical cached weibo dynamic!
	if tasksResp.Items[4].ItemKey != "weibo:dynamic:5100001" {
		t.Fatalf("upgrade task t5 ItemKey = %q, want weibo:dynamic:5100001", tasksResp.Items[4].ItemKey)
	}
	audit.mu.Lock()
	metaKeys := append([]string(nil), audit.metaOnlyKeys...)
	audit.mu.Unlock()
	biliUncachedLookups := 0
	for _, k := range metaKeys {
		if !strings.Contains(k, ":") {
			t.Fatalf("GetLibraryItemMetaOnly received colon-less key %q (triggers unindexed raw_id full-table scan)", k)
		}
		if k == "bilibili:video:BV1UNCACHED01" {
			biliUncachedLookups++
		}
	}
	if biliUncachedLookups != 1 {
		t.Fatalf("duplicate task target looked up %d times, want 1 via per-request cache", biliUncachedLookups)
	}

	// 2. GET /api/v1/checks/plan uses SubscriptionCheckStatus(), zero DiagnosticsSnapshot().
	recPlan := doReq(context.Background(), companionapi.PathChecksPlan)
	if recPlan.Code != http.StatusOK {
		t.Fatalf("GET checks/plan = %d body=%s", recPlan.Code, recPlan.Body.String())
	}
	if audit.diagCalls.Load() != 0 {
		t.Fatalf("GET checks/plan called DiagnosticsSnapshot %d times, want 0", audit.diagCalls.Load())
	}
	if audit.subCheckCalls.Load() != 1 {
		t.Fatalf("GET checks/plan called SubscriptionCheckStatus %d times, want 1", audit.subCheckCalls.Load())
	}

	// 3. GET /api/v1/live/recordings, /live/incidents, and /library use MetaOnly & SincePubTs.
	if rec := doReq(context.Background(), companionapi.PathLiveRecordings); rec.Code != http.StatusOK {
		t.Fatalf("GET live/recordings = %d", rec.Code)
	}
	if rec := doReq(context.Background(), companionapi.PathLiveIncidents); rec.Code != http.StatusOK {
		t.Fatalf("GET live/incidents = %d", rec.Code)
	}
	if rec := doReq(context.Background(), companionapi.PathLibrary+"?includeAuthors=1"); rec.Code != http.StatusOK {
		t.Fatalf("GET library = %d", rec.Code)
	}
	audit.mu.Lock()
	filters := append([]library.FeedFilter(nil), audit.listFilters...)
	audit.mu.Unlock()
	if len(filters) != 3 {
		t.Fatalf("expected 3 ListLibraryItems filters, got %d", len(filters))
	}
	for i, f := range filters[:2] {
		if f.Kind != "live" || f.SincePubTs <= 0 || !f.MetaOnly {
			t.Fatalf("live filter[%d] = %+v, want Kind=live SincePubTs>0 MetaOnly=true", i, f)
		}
	}
	if !filters[2].MetaOnly || !filters[2].MediaOnly {
		t.Fatalf("library list filter = %+v, want MetaOnly=true MediaOnly=true", filters[2])
	}

	// 4. Pre-canceled requests bail before running heavy queries.
	audit.statsCalls.Store(0)
	audit.worksCalls.Store(0)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = doReq(canceledCtx, companionapi.PathFeedSubscriptions)
	_ = doReq(canceledCtx, companionapi.PathSubscriptions)
	if audit.statsCalls.Load() != 0 || audit.worksCalls.Load() != 0 {
		t.Fatalf("canceled requests still queried backend: stats=%d works=%d", audit.statsCalls.Load(), audit.worksCalls.Load())
	}
}

type closeTrackingSleepInhibitor struct {
	mu               sync.Mutex
	closed           bool
	activeAfterClose atomic.Bool
}

func (c *closeTrackingSleepInhibitor) SetActive(bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		c.activeAfterClose.Store(true)
	}
	return nil
}

func (c *closeTrackingSleepInhibitor) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

// TestConcurrentBackgroundWorkersAndWaitNeverPanicOrRace stresses concurrent
// 0->1 background worker spawns against WaitFlush / waitThumbInvalidation /
// waitSleepReconcile / Shutdown (and same-second TouchDevice + SaveHomePosition)
// to prevent WaitGroup Add/Wait reuse panics or post-Shutdown SetActive calls.
func TestConcurrentBackgroundWorkersAndWaitNeverPanicOrRace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := OpenStore(dir, "RacePC")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	dev, _, err := store.AddDevice("Phone", "Pixel", "android", companionapi.ChannelDev, "192.168.1.10", t0)
	if err != nil {
		t.Fatalf("AddDevice: %v", err)
	}

	// 1. Hammer Store.TouchDevice (forcing repeated 0->1 flusher restarts) concurrently with WaitFlush.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				store.TouchDevice(dev.ID, fmt.Sprintf("192.168.%d.%d", worker+1, (i%200)+1), t0.Add(time.Duration(i)*time.Minute))
			}
		}(g)
	}
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				store.WaitFlush()
			}
		}()
	}
	wg.Wait()
	store.WaitFlush()

	// Verify same-second TouchDevice LastAddr update survives concurrent SaveHomePosition.
	sameSec := t0.Add(10 * time.Hour)
	store.TouchDevice(dev.ID, "192.168.99.1", sameSec)
	store.WaitFlush()
	writeEntered := make(chan struct{})
	writeRelease := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	store.writeJSON = func(path string, v any) error {
		enterOnce.Do(func() { close(writeEntered) })
		<-writeRelease
		return storage.WriteJSONAtomic(path, v, 0o600)
	}
	saveDone := make(chan error, 1)
	go func() {
		saveDone <- store.SaveHomePosition(dev.ID, "all", companionapi.HomePosition{
			Site:     "all",
			Key:      "bilibili:video:BV1SAME",
			PubTs:    sameSec.Unix(),
			OffsetPx: 10,
		})
	}()
	<-writeEntered
	// Update IP in the exact same RFC3339 second while SaveHomePosition is in persistState.
	store.TouchDevice(dev.ID, "192.168.99.2", sameSec)
	releaseOnce.Do(func() { close(writeRelease) })
	if sErr := <-saveDone; sErr != nil {
		t.Fatalf("SaveHomePosition same-second: %v", sErr)
	}
	store.WaitFlush()
	if devs := store.Devices(); len(devs) != 1 || devs[0].LastAddr != "192.168.99.2" {
		t.Fatalf("same-second TouchDevice LastAddr lost during SaveHomePosition: %+v", devs)
	}

	// 2. Hammer scheduleThumbInvalidation + waitThumbInvalidation AND
	// scheduleSleepReconcile + waitSleepReconcile + Shutdown concurrently.
	inhib := &closeTrackingSleepInhibitor{}
	mgr, err := NewManager(ManagerOptions{
		DataDir:         t.TempDir(),
		Channel:         companionapi.ChannelDev,
		NodeName:        "RaceMgr",
		Version:         "0.2.0-dev",
		ListenOverrides: []string{"127.0.0.1"},
		SleepInhibitor:  inhib,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	var mgrWg sync.WaitGroup
	for g := 0; g < 4; g++ {
		mgrWg.Add(1)
		go func(worker int) {
			defer mgrWg.Done()
			for i := 0; i < 50; i++ {
				mgr.scheduleThumbInvalidation(fmt.Sprintf("bilibili:video:BV%d_%d", worker, i), i%15 == 0)
				mgr.scheduleSleepReconcile()
			}
		}(g)
	}
	for g := 0; g < 3; g++ {
		mgrWg.Add(1)
		go func() {
			defer mgrWg.Done()
			for i := 0; i < 40; i++ {
				mgr.waitThumbInvalidation()
				mgr.waitSleepReconcile(false)
			}
		}()
	}
	mgrWg.Add(1)
	go func() {
		defer mgrWg.Done()
		time.Sleep(5 * time.Millisecond)
		mgr.Shutdown(companionapi.ByeReasonExit)
	}()
	mgrWg.Wait()

	// Late post-Shutdown scheduleSleepReconcile (e.g. from hijacked WS defer) must be a clean no-op.
	for i := 0; i < 20; i++ {
		mgr.scheduleSleepReconcile()
	}
	mgr.waitSleepReconcile(true)
	mgr.waitThumbInvalidation()

	if inhib.activeAfterClose.Load() {
		t.Fatal("SleepInhibitor.SetActive was invoked after Shutdown closed it")
	}
}
