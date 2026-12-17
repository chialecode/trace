package live

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
)

func TestLiveDirCoordCommitLockSerializationRefcountsAndIdleCleanup(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil, settings.LiveSettings{}, nil, nil)

	baseDir := filepath.Join(t.TempDir(), "bilibili", "1001", "lives", "9001-1700000000")
	aliasDir := filepath.Join(baseDir, "nested", "..")
	if runtime.GOOS == "windows" {
		aliasDir = strings.ToUpper(aliasDir)
	}
	otherDir := filepath.Join(t.TempDir(), "douyin", "author2", "lives", "9002")

	// Holding commitMu on baseDir must block AcquireIdleBarrier and keep commitRefs == 1.
	unlockA := mgr.lockItemDirCommit(baseDir)
	mgr.mu.Lock()
	coordA := mgr.dirCoordLocked(aliasDir)
	refs := 0
	if coordA != nil {
		refs = coordA.commitRefs
	}
	mgr.mu.Unlock()
	if coordA == nil || refs != 1 {
		unlockA()
		t.Fatalf("expected canonical liveDirCoord with commitRefs=1, got coord=%v refs=%d", coordA, refs)
	}
	if rel, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindBadRequest) {
		if rel != nil {
			rel()
		}
		unlockA()
		t.Fatalf("AcquireIdleBarrier while commitMu held = %v, want ErrKindBadRequest", err)
	}

	// A different itemDir must NOT block on baseDir's commitMu.
	otherAcquired := make(chan struct{})
	go func() {
		unlockB := mgr.lockItemDirCommit(otherDir)
		close(otherAcquired)
		unlockB()
	}()
	select {
	case <-otherAcquired:
	case <-time.After(3 * time.Second):
		unlockA()
		t.Fatal("commitMu on distinct itemDir unexpectedly blocked on baseDir")
	}

	// Double-unlock must be idempotent and prune baseDir cleanly.
	unlockA()
	unlockA()

	// Contended concurrent callers on canonical aliases of baseDir must serialize
	// strictly with zero overlap and prune dirCoords back to 0 when done.
	const workers = 12
	const iters = 15
	var inCritical atomic.Int32
	var maxConcurrent atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		dir := baseDir
		if i%2 == 1 {
			dir = aliasDir
		}
		go func(target string) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				unlock := mgr.lockItemDirCommit(target)
				cur := inCritical.Add(1)
				for {
					prev := maxConcurrent.Load()
					if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(100 * time.Microsecond)
				inCritical.Add(-1)
				unlock()
				unlock() // idempotent second release
			}
		}(dir)
	}
	wg.Wait()

	if maxConcurrent.Load() != 1 {
		t.Fatalf("commitMu allowed %d concurrent holders, want 1", maxConcurrent.Load())
	}
	mgr.mu.Lock()
	remainingCoords := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if remainingCoords != 0 {
		t.Fatalf("expected dirCoords pruned to 0 after commit locks released, got %d", remainingCoords)
	}

	// Blank pending names must not allocate an idle liveDirCoord entry.
	mgr.mu.Lock()
	mgr.markDirPartOwnedLocked(baseDir, "   ")
	blankCoords := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if blankCoords != 0 {
		t.Fatalf("expected blank markDirPartOwnedLocked to leave dirCoords empty, got %d", blankCoords)
	}

	rel, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier after commit unlock: %v", err)
	}
	rel()
}

func TestLiveDirCoordConvertingAndRecoveringRefcountsAndBarrier(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil, settings.LiveSettings{}, nil, nil)
	dirA := filepath.Join(t.TempDir(), "live-a")
	dirB := filepath.Join(t.TempDir(), "live-b")

	// Nested convertingCount refcounts keep directory busy until all releasers finish.
	endConv1 := mgr.beginConvertingDir(dirA)
	endConv2 := mgr.beginConvertingDir(dirA)

	mgr.mu.Lock()
	coord := mgr.dirCoordLocked(dirA)
	convCount := 0
	activeWork := false
	if coord != nil {
		convCount = coord.convertingCount
		activeWork = coord.hasActiveWorkLocked()
	}
	mgr.mu.Unlock()
	if convCount != 2 || !activeWork {
		endConv1()
		endConv2()
		t.Fatalf("expected convertingCount=2 activeWork=true, got count=%d active=%v", convCount, activeWork)
	}
	if rel, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindBadRequest) {
		if rel != nil {
			rel()
		}
		endConv1()
		endConv2()
		t.Fatalf("AcquireIdleBarrier while converting = %v, want ErrKindBadRequest", err)
	}

	// Releasing first handle twice (idempotent) must leave convertingCount == 1.
	endConv1()
	endConv1()
	mgr.mu.Lock()
	convAfterFirst := mgr.dirCoordLocked(dirA).convertingCount
	mgr.mu.Unlock()
	if convAfterFirst != 1 {
		endConv2()
		t.Fatalf("convertingCount after double-release of first handle = %d, want 1", convAfterFirst)
	}
	if rel, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindBadRequest) {
		if rel != nil {
			rel()
		}
		endConv2()
		t.Fatalf("AcquireIdleBarrier with 1 conversion remaining = %v, want ErrKindBadRequest", err)
	}

	endConv2()
	endConv2()
	mgr.mu.Lock()
	coordsAfterConv := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if coordsAfterConv != 0 {
		t.Fatalf("expected dirCoords pruned to 0 after all conversions ended, got %d", coordsAfterConv)
	}

	// Recovering flag is exclusive per canonical dir, allows parallel other dirs,
	// blocks AcquireIdleBarrier, and prunes cleanly on release.
	relRecA, ok := mgr.acquireRecoverDir(dirA)
	if !ok {
		t.Fatal("acquireRecoverDir(dirA) unexpectedly failed")
	}
	if relDup, dupOK := mgr.acquireRecoverDir(dirA); dupOK {
		relDup()
		relRecA()
		t.Fatal("duplicate acquireRecoverDir(dirA) must fail while recovering")
	}
	relRecB, ok := mgr.acquireRecoverDir(dirB)
	if !ok {
		relRecA()
		t.Fatal("acquireRecoverDir(dirB) should succeed in parallel with dirA")
	}
	if rel, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindBadRequest) {
		if rel != nil {
			rel()
		}
		relRecA()
		relRecB()
		t.Fatalf("AcquireIdleBarrier while recovering = %v, want ErrKindBadRequest", err)
	}
	relRecA()
	relRecA() // idempotent
	relRecB()
	relRecB()

	mgr.mu.Lock()
	coordsAfterRec := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if coordsAfterRec != 0 {
		t.Fatalf("expected dirCoords pruned to 0 after recovery released, got %d", coordsAfterRec)
	}

	relBarrier, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier when idle: %v", err)
	}
	defer relBarrier()
	if rel, ok := mgr.acquireRecoverDir(dirA); ok {
		rel()
		t.Fatal("acquireRecoverDir must fail while migration barrier is held")
	}
}

func TestLiveDirCoordStagedPartsAccountingAndZeroLeak(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil, settings.LiveSettings{}, nil, nil)

	root := t.TempDir()
	hddDirA := filepath.Join(root, "hdd-shared", "item-a")
	hddDirB := filepath.Join(root, "hdd-shared", "item-b")
	hddOther := filepath.Join(root, "hdd-other", "item-c")
	stageRoot := filepath.Join(root, "ssd-staging")
	partA1 := filepath.Join(stageRoot, "aaaaaaaaaaaaaaaa", "part-001.mp4.part")
	partA2 := filepath.Join(stageRoot, "aaaaaaaaaaaaaaaa", "part-002.mp4.part")
	partB1 := filepath.Join(stageRoot, "bbbbbbbbbbbbbbbb", "part-001.mp4.part")
	partC1 := filepath.Join(stageRoot, "cccccccccccccccc", "part-001.mp4.part")

	mgr.mu.Lock()
	mgr.volumeProbeFunc = func(dir string) VolumeStorageInfo {
		clean := strings.ToLower(filepath.Clean(dir))
		if strings.Contains(clean, "hdd-shared") {
			return VolumeStorageInfo{VolumeID: "vol:hdd-shared", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true}
		}
		return VolumeStorageInfo{VolumeID: "vol:hdd-other", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true}
	}
	mgr.mu.Unlock()

	mgr.registerStagedPart(partA1, hddDirA, "vol:hdd-shared")
	mgr.registerStagedPart(partA2, hddDirA, "vol:hdd-shared")
	mgr.registerStagedPart(partB1, hddDirB, "vol:hdd-shared")
	mgr.registerStagedPart(partC1, hddOther, "vol:hdd-other")

	if !mgr.isTrackedStagedPart(partA1) || !mgr.isTrackedStagedPart(partB1) || !mgr.isTrackedStagedPart(partC1) {
		t.Fatal("expected registered staged parts to report tracked")
	}

	mgr.mu.Lock()
	mgr.updateStagedPartBytesForDirLocked(hddDirA, partA1, 100<<20)
	mgr.mu.Unlock()
	mgr.updateStagedPartBytes(partA2, 50<<20)
	mgr.updateStagedPartBytes(partB1, 200<<20)
	mgr.updateStagedPartBytes(partC1, 75<<20)

	if got := mgr.stagedBytesForDir(hddDirA); got != 350<<20 {
		t.Fatalf("stagedBytesForDir(hddDirA) = %d, want %d", got, uint64(350<<20))
	}
	if got := mgr.stagedBytesForDir(hddDirB); got != 350<<20 {
		t.Fatalf("stagedBytesForDir(hddDirB) = %d, want %d", got, uint64(350<<20))
	}
	if got := mgr.stagedBytesForDir(hddOther); got != 75<<20 {
		t.Fatalf("stagedBytesForDir(hddOther) = %d, want %d", got, uint64(75<<20))
	}

	// AcquireIdleBarrier must reject while staged parts remain tracked.
	if rel, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindBadRequest) {
		if rel != nil {
			rel()
		}
		t.Fatalf("AcquireIdleBarrier while stagedParts active = %v, want ErrKindBadRequest", err)
	}

	// Re-registering partC1 under hddDirB must remove it from hddOther's coord and prune hddOther cleanly.
	mgr.registerStagedPart(partC1, hddDirB, "vol:hdd-shared")
	mgr.updateStagedPartBytes(partC1, 25<<20)
	if got := mgr.stagedBytesForDir(hddOther); got != 0 {
		t.Fatalf("stagedBytesForDir(hddOther) after move = %d, want 0", got)
	}
	if got := mgr.stagedBytesForDir(hddDirA); got != 375<<20 {
		t.Fatalf("stagedBytesForDir(hddDirA) after move = %d, want %d", got, uint64(375<<20))
	}
	mgr.mu.Lock()
	otherCoord := mgr.dirCoordLocked(hddOther)
	mgr.mu.Unlock()
	if otherCoord != nil {
		t.Fatalf("expected old hddOther dirCoord pruned after part moved, got %+v", otherCoord)
	}

	// Unregister all staged parts and verify zero map entries remain.
	mgr.unregisterStagedPart(partA1)
	mgr.unregisterStagedPart(partA2)
	mgr.unregisterStagedPart(partB1)
	mgr.unregisterStagedPart(partC1)
	mgr.unregisterStagedPart(partC1) // idempotent

	if mgr.isTrackedStagedPart(partA1) || mgr.stagedBytesForDir(hddDirA) != 0 {
		t.Fatalf("expected staged bytes and tracking cleared after unregister")
	}
	mgr.mu.Lock()
	trackedCount := mgr.trackedStagedPartCountLocked()
	coordCount := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if trackedCount != 0 || coordCount != 0 {
		t.Fatalf("expected tracked=0 dirCoords=0 after unregister, got tracked=%d dirCoords=%d", trackedCount, coordCount)
	}
	rel, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier after unregistering staged parts: %v", err)
	}
	rel()
}

func TestUnifiedSessionsBilibiliAndDouyinLifecycleAndIsolation(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil, settings.LiveSettings{}, nil, nil)
	now := time.Now().UTC()

	biliCtx, biliCancel := context.WithCancel(context.Background())
	defer biliCancel()
	dyCtx, dyCancel := context.WithCancel(context.Background())
	defer dyCancel()

	biliDir := filepath.Join(t.TempDir(), "bilibili", "1001", "lives", "77777-1700000000")
	dyDir := filepath.Join(t.TempDir(), "douyin", "author", "lives", "77777")

	biliSess := &recordSession{
		siteID:          string(site.Bilibili),
		roomID:          77777,
		uid:             1001,
		uname:           "BiliHost",
		title:           "Bili Live",
		sessionID:       "77777:1700000000",
		itemDir:         biliDir,
		startedAt:       now,
		reportAt:        now,
		streamTransport: string(site.LiveTransportHLSFMP4),
		previewSupport:  true,
		cancel:          biliCancel,
		doneCh:          make(chan struct{}),
	}
	dySess := &recordSession{
		siteID:          string(site.Douyin),
		accountUID:      "MS4wLjABAAAA_coord_test",
		roomID:          77777,
		roomIDStr:       "77777",
		webRID:          "web77777",
		stateKey:        "douyin:live:77777",
		uname:           "DouyinHost",
		title:           "Douyin Live",
		sessionID:       "77777",
		itemDir:         dyDir,
		startedAt:       now,
		reportAt:        now,
		streamTransport: string(site.LiveTransportHTTPFLV),
		previewSupport:  true,
		cancel:          dyCancel,
		doneCh:          make(chan struct{}),
	}

	mgr.mu.Lock()
	mgr.registerSessionLocked(biliSess)
	mgr.registerSessionLocked(dySess)
	totalSessions := len(mgr.sessions)
	mgr.mu.Unlock()
	if totalSessions != 2 {
		t.Fatalf("expected 2 coexisting unified sessions with same numeric room ID across sites, got %d", totalSessions)
	}

	// Per-site live activity lets Watch-Later keep caching other sites.
	for _, tc := range []struct {
		sid  site.ID
		want bool
	}{{site.Bilibili, true}, {site.Douyin, true}, {site.Weibo, false}, {site.X, false}} {
		if got := mgr.HasActiveRecordingsForSite(tc.sid); got != tc.want {
			t.Fatalf("HasActiveRecordingsForSite(%s) = %v, want %v", tc.sid, got, tc.want)
		}
	}

	// Starting slots and post-session conversions stay attributed to their site;
	// a coordinator never bound to a session (orphan recovery) blocks every site.
	probe := NewManager(nil, nil, nil, settings.LiveSettings{}, nil, nil)
	probe.mu.Lock()
	probe.starting = map[string]chan struct{}{"douyin:room:1": make(chan struct{})}
	probe.mu.Unlock()
	if !probe.HasActiveRecordingsForSite(site.Douyin) || probe.HasActiveRecordingsForSite(site.Weibo) {
		t.Fatal("douyin start slot must only mark douyin busy")
	}
	probe.mu.Lock()
	probe.starting = nil
	conv := probe.getOrCreateDirCoordLocked(filepath.Join(t.TempDir(), "conv"))
	conv.siteID = site.Douyin
	conv.convertingCount = 1
	probe.mu.Unlock()
	if !probe.HasActiveRecordingsForSite(site.Douyin) || probe.HasActiveRecordingsForSite(site.Bilibili) {
		t.Fatal("post-session douyin conversion must only mark douyin busy")
	}
	probe.mu.Lock()
	conv.siteID = ""
	probe.mu.Unlock()
	if !probe.HasActiveRecordingsForSite(site.Bilibili) {
		t.Fatal("unattributed busy coordinator must stay conservative for every site")
	}

	// O(1) directory lookup via liveDirCoord resolves each site independently.
	if got := mgr.activeSessionForDir(biliDir); got != biliSess {
		t.Fatalf("activeSessionForDir(biliDir) = %v, want biliSess", got)
	}
	if got := mgr.activeSessionForDir(dyDir); got != dySess {
		t.Fatalf("activeSessionForDir(dyDir) = %v, want dySess", got)
	}

	// ListRooms surfaces both sessions even when m.states/m.douyinStates are empty.
	rooms := mgr.ListRooms()
	if len(rooms) != 2 {
		t.Fatalf("ListRooms() len = %d, want 2: %+v", len(rooms), rooms)
	}

	// RecordingPreview resolves site-qualified keys to the matching session.
	pvB, okB := mgr.RecordingPreview("bilibili:live:77777")
	pvD, okD := mgr.RecordingPreview("douyin:live:77777")
	if !okB || pvB.Site != string(site.Bilibili) || !pvB.Recording || pvB.ItemDir != biliDir {
		t.Fatalf("RecordingPreview(bilibili:live:77777) = (%+v, %v)", pvB, okB)
	}
	if !okD || pvD.Site != string(site.Douyin) || !pvD.Recording || pvD.ItemDir != dyDir {
		t.Fatalf("RecordingPreview(douyin:live:77777) = (%+v, %v)", pvD, okD)
	}

	// Unsupported sites never cancel Bilibili or Douyin.
	mgr.CancelRecordingsForSite(site.Weibo, "auth_required")
	mgr.CancelRecordingsForSite(site.X, "auth_required")
	if biliCtx.Err() != nil || dyCtx.Err() != nil {
		t.Fatal("Weibo/X CancelRecordingsForSite must not cancel Bilibili or Douyin sessions")
	}

	// Site-scoped cancel touches ONLY Douyin and leaves Bilibili untouched.
	mgr.CancelRecordingsForSite(site.Douyin, "auth_required")
	if dyCtx.Err() == nil || dySess.stopReason != "auth_required" {
		t.Fatalf("expected Douyin session canceled with auth_required, got reason=%q err=%v", dySess.stopReason, dyCtx.Err())
	}
	if biliCtx.Err() != nil || biliSess.stopReason != "" {
		t.Fatalf("CancelRecordingsForSite(Douyin) affected Bilibili session: reason=%q err=%v", biliSess.stopReason, biliCtx.Err())
	}

	// Global CancelRecordings preserves Douyin's existing reason and cancels Bilibili.
	mgr.CancelRecordings("app_closed")
	if dySess.stopReason != "auth_required" {
		t.Fatalf("CancelRecordings overwrote Douyin stopReason: got %q, want auth_required", dySess.stopReason)
	}
	if biliCtx.Err() == nil || biliSess.stopReason != "app_closed" {
		t.Fatalf("expected Bilibili session canceled with app_closed, got reason=%q err=%v", biliSess.stopReason, biliCtx.Err())
	}

	mgr.unregisterSession(biliSess)
	mgr.unregisterSession(dySess)

	mgr.mu.Lock()
	remSess := len(mgr.sessions)
	remCoords := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if remSess != 0 || remCoords != 0 {
		t.Fatalf("expected 0 sessions and 0 dirCoords after unregister, got sessions=%d dirCoords=%d", remSess, remCoords)
	}
	rel, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier after unregistering all sessions: %v", err)
	}
	rel()
}

func TestLiveDirCoordActiveSessionAndOrphanRecoveryCoordination(t *testing.T) {
	t.Parallel()
	initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)
	partPayload := append(append([]byte(nil), initBytes...), fragBytes...)

	mgr, lib, _, _, _ := setupLiveTestHarness(t, http.NewServeMux())
	now := time.Now().UTC()
	const roomID int64 = 98801
	itemDir := filepath.Join(lib.CacheDir(), "bilibili", "98801", "lives", fmt.Sprintf("%d-%d", roomID, now.Unix()))
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphanPart := filepath.Join(itemDir, "part-001.mp4.part")
	if err := os.WriteFile(orphanPart, partPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	staleTemp := filepath.Join(itemDir, ".trace-live-stale-coord.part")
	if err := os.WriteFile(staleTemp, []byte("stale-temp"), 0o600); err != nil {
		t.Fatal(err)
	}

	saved, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "live",
		ID:           fmt.Sprintf("live:%d:%d", roomID, now.Unix()),
		Status:       "recording",
		Title:        "DirCoord Active+Orphan Recovery",
		PendingParts: []string{"part-001.mp4.part"},
		Live: &library.LiveRecordingInfo{
			RoomID:    roomID,
			LiveSince: now.Unix(),
			StartedAt: now.Format(time.RFC3339),
			Quality:   10000,
			Codec:     "avc",
		},
	})
	if err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &recordSession{
		siteID:          string(site.Bilibili),
		roomID:          roomID,
		uid:             98801,
		uname:           "CoordTester",
		title:           saved.Title,
		sessionID:       fmt.Sprintf("%d:%d", roomID, now.Unix()),
		itemDir:         itemDir,
		itemMeta:        saved,
		cancel:          cancel,
		doneCh:          make(chan struct{}),
		startedAt:       now,
		reportAt:        now,
		nextPart:        2,
		quality:         10000,
		qualityName:     "原画",
		codec:           "avc",
		streamTransport: string(site.LiveTransportHLSFMP4),
		slow:            newSlowDetector(),
	}
	mgr.mu.Lock()
	mgr.registerSessionLocked(sess)
	mgr.mu.Unlock()

	recEntered := make(chan struct{})
	recDone := make(chan struct{})
	mgr.wg.Add(1)
	go mgr.runSessionLoop(ctx, sess, sessionDriver{
		siteID:      site.Bilibili,
		saveCover:   func(context.Context) error { return nil },
		currentMeta: func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
		updateStateMeta: func(partStreamMeta) {
		},
		recordPart: func(_ context.Context, _ **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
			if err := beforeCreatePart(); err != nil {
				return 0, err
			}
			if err := os.WriteFile(partPath, partPayload, 0o600); err != nil {
				return 0, err
			}
			mgr.mu.Lock()
			sess.wroteMedia = true
			sess.selectionWroteMedia = true
			owned := mgr.isDirPartOwnedLocked(itemDir, "part-002.mp4.part")
			mgr.mu.Unlock()
			if !owned {
				return 0, fmt.Errorf("expected part-002.mp4.part owned in liveDirCoord")
			}
			close(recEntered)
			<-recDone
			return int64(len(partPayload)), nil
		},
		reportStopError: func(context.Context, error, string) {},
		reconnect:       func(context.Context) (reconnectOutcome, error) { return reconnectEnded, nil },
		finalizeState:   func(reason string, _ time.Time) RoomState { return RoomState{RoomID: roomID, StopReason: reason} },
		saveStateLocked: func(RoomState) {},
	})

	select {
	case <-recEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active session to create part-002.mp4.part")
	}

	// Run orphan recovery concurrently while active session owns part-002.mp4.part.
	// It must recover part-001.mp4.part, skip part-002.mp4.part, and leave staleTemp
	// untouched while the session is active.
	mgr.RecoverOrphanParts()

	if _, err := os.Stat(filepath.Join(itemDir, "part-001.mp4")); err != nil {
		t.Fatalf("expected orphan part-001.mp4 recovered during active session, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(itemDir, "part-002.mp4.part")); err != nil {
		t.Fatalf("expected active owned part-002.mp4.part untouched by recovery, stat err=%v", err)
	}
	if _, err := os.Stat(staleTemp); err != nil {
		t.Fatalf("expected stale temp NOT deleted while active session holds dir, stat err=%v", err)
	}

	close(recDone)
	select {
	case <-sess.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session to finish")
	}

	got, ok, err := lib.GetItem(saved.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem after session end: ok=%v err=%v", ok, err)
	}
	if got.Status != "complete" || len(got.PendingParts) != 0 || len(got.Media) != 2 {
		t.Fatalf("unexpected final item state: status=%q pending=%v media=%+v", got.Status, got.PendingParts, got.Media)
	}

	mgr.mu.Lock()
	remSess := len(mgr.sessions)
	remCoords := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if remSess != 0 || remCoords != 0 {
		t.Fatalf("expected 0 sessions and 0 dirCoords after session end, got sessions=%d dirCoords=%d", remSess, remCoords)
	}

	// Once idle, a subsequent RecoverOrphanParts sweeps staleTemp and prunes dirCoords again.
	mgr.RecoverOrphanParts()
	if _, err := os.Lstat(staleTemp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp swept once dirCoord became idle, stat err=%v", err)
	}
	mgr.mu.Lock()
	remCoordsAfterSweep := len(mgr.dirCoords)
	mgr.mu.Unlock()
	if remCoordsAfterSweep != 0 {
		t.Fatalf("expected 0 dirCoords after idle sweep, got %d", remCoordsAfterSweep)
	}
	rel, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier after full lifecycle: %v", err)
	}
	rel()
}

func TestLiveDirCoordConcurrentLifecycleStressNoLeakOrRace(t *testing.T) {
	t.Parallel()
	mgr := NewManager(nil, nil, nil, settings.LiveSettings{}, nil, nil)
	base := t.TempDir()
	dirs := []string{
		filepath.Join(base, "dir-0"),
		filepath.Join(base, "dir-1"),
		filepath.Join(base, "dir-2"),
	}
	stageRoot := filepath.Join(base, "staging")

	mgr.mu.Lock()
	mgr.volumeProbeFunc = func(dir string) VolumeStorageInfo {
		return VolumeStorageInfo{VolumeID: "vol:stress", DriveType: DriveTypeFixed, SeekPenaltyKnown: true, IncursSeekPenalty: true}
	}
	mgr.mu.Unlock()

	const workers = 8
	const rounds = 25
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				dir := dirs[(id+r)%len(dirs)]
				partPath := filepath.Join(stageRoot, fmt.Sprintf("w%02d", id), fmt.Sprintf("part-%03d.mp4.part", r))

				// 1. Commit lock + activeSession lookup.
				unlock := mgr.lockItemDirCommit(dir)
				_ = mgr.activeSessionForDir(dir)
				unlock()

				// 2. Converting refcount.
				endConv := mgr.beginConvertingDir(dir)
				endConv()

				// 3. Exclusive recovering flag.
				if relRec, ok := mgr.acquireRecoverDir(dir); ok {
					relRec()
				}

				// 4. Staged part accounting.
				mgr.registerStagedPart(partPath, dir, "vol:stress")
				mgr.updateStagedPartBytes(partPath, int64((r+1)*1024))
				_ = mgr.isTrackedStagedPart(partPath)
				_ = mgr.stagedBytesForDir(dir)
				mgr.unregisterStagedPart(partPath)

				// 5. Session register + ownedParts + unregister across separate lock
				// sections while concurrent ListRooms/RecordingPreview/AcquireIdleBarrier run.
				sessDir := filepath.Join(base, fmt.Sprintf("sess-dir-%d", id))
				sess := &recordSession{
					siteID:    string(site.Bilibili),
					roomID:    int64(50000 + id),
					uid:       int64(60000 + id),
					uname:     "StressUser",
					title:     "StressTitle",
					sessionID: fmt.Sprintf("%d:1700000000", 50000+id),
					itemDir:   sessDir,
					startedAt: time.Now().UTC(),
					reportAt:  time.Now().UTC(),
					doneCh:    make(chan struct{}),
				}
				mgr.mu.Lock()
				mgr.registerSessionLocked(sess)
				mgr.markDirPartOwnedLocked(sessDir, "part-001.mp4.part")
				mgr.mu.Unlock()

				_ = mgr.ListRooms()
				_, _ = mgr.RecordingPreview(fmt.Sprintf("bilibili:live:%d", 50000+id))
				_ = mgr.activeSessionForDir(sessDir)

				mgr.mu.Lock()
				_ = mgr.isDirPartOwnedLocked(sessDir, "part-001.mp4.part")
				mgr.unmarkDirPartOwnedLocked(sessDir, "part-001.mp4.part")
				mgr.unregisterSessionLocked(sess)
				mgr.mu.Unlock()

				// 6. Opportunistic AcquireIdleBarrier check (may succeed or reject cleanly).
				if rel, err := mgr.AcquireIdleBarrier(); err == nil {
					rel()
				}
			}
		}(w)
	}
	wg.Wait()

	mgr.mu.Lock()
	remSess := len(mgr.sessions)
	remCoords := len(mgr.dirCoords)
	remStaged := mgr.trackedStagedPartCountLocked()
	mgr.mu.Unlock()
	if remSess != 0 || remCoords != 0 || remStaged != 0 {
		t.Fatalf("expected clean quiescence (0/0/0), got sessions=%d dirCoords=%d staged=%d", remSess, remCoords, remStaged)
	}
	rel, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier at quiescence: %v", err)
	}
	rel()
}
