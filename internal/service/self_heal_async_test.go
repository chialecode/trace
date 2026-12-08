package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/credential"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
	"github.com/chialecode/trace/internal/storage"
	"github.com/chialecode/trace/internal/subscription"
)

type failOnHTTPTransport struct {
	t *testing.T
}

func (f failOnHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.t.Errorf("unexpected offline network request: %s %s", req.Method, req.URL.Path)
	return nil, fmt.Errorf("offline test blocks network requests")
}

func newSelfHealTestLocations(t *testing.T) (appdirs.Locations, string) {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	cacheDir := filepath.Join(base, "cache")
	loc := appdirs.Locations{
		AppName:         "trace-test",
		Channel:         "test",
		Mode:            "test",
		DataDir:         dataDir,
		DefaultCacheDir: cacheDir,
		CredentialsDir:  filepath.Join(dataDir, "credentials"),
		LogsDir:         filepath.Join(dataDir, "logs"),
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir); err != nil {
		t.Fatal(err)
	}
	return loc, base
}

func TestSelfHealNonBlockingStartupAndLiveMgrNotBlocked(t *testing.T) {
	loc, _ := newSelfHealTestLocations(t)
	dataDir := loc.DataDir
	cacheDir := loc.DefaultCacheDir

	// Seed synthetic Bilibili credential & auto-record subscription so liveMgr.Start(bgCtx)
	// immediately polls our local httptest server once NewBackend reaches worker startup.
	credMgr, _, err := credential.OpenManager(loc.CredentialsDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credMgr.Store(credential.SiteBilibili).SaveManual(
		"SESSDATA=synth_nonblock; bili_jct=synth_csrf; DedeUserID=55100",
		"",
	); err != nil {
		t.Fatal(err)
	}

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	updatesDB, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "updates.db"))
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	subMgr, err := subscription.NewManagerWithUpdatesDB(db, updatesDB, filepath.Join(dataDir, "subscriptions.json"), libStore, nil, nil, settings.Default(cacheDir).Subscription, nil)
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	if _, err := subMgr.Create(
		"SynthLiveCreator",
		"",
		[]subscription.AccountRef{{Site: "bilibili", UID: "55101", Name: "SynthLiveCreator"}},
		subscription.SubRules{AutoRecord: true},
	); err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}

	// 1. Phase 1 item: interrupted .trace-prev-* must recover synchronously BEFORE NewBackend returns.
	imgRestore := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 210, G: 40, B: 40, A: 255})
	dirPrev := filepath.Join(cacheDir, "bilibili", "55101", "dynamics", "931301")
	writeTestBytes(t, filepath.Join(dirPrev, "images", "01.jpg"), imgRestore)
	itemPrev, err := libStore.SaveItem(dirPrev, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "931301", Status: "complete",
		Title: "Phase 1 Prev Item", PubTs: 1700313001, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 55101, UID: "55101", Name: "SynthLiveCreator"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgRestore)), SHA256: sha256HexSelfHealTest(imgRestore), Width: 32, Height: 32}},
	})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	prevDir := filepath.Join(dirPrev, library.SwapPrevDirPrefix+"nb1")
	if err := os.MkdirAll(filepath.Join(prevDir, "images"), 0o700); err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dirPrev, "images", "01.jpg"), filepath.Join(prevDir, "images", "01.jpg.part")); err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}

	// 2. Phase 2 item: valid edited JPEG mismatching manifest SHA-256 -> audited asynchronously in Phase 2.
	imgOrig := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 40, G: 40, B: 210, A: 255})
	imgEdited := makeSelfHealJPEG(t, 80, 60, color.RGBA{R: 40, G: 210, B: 90, A: 255})
	dirEdit := filepath.Join(cacheDir, "bilibili", "55101", "dynamics", "931302")
	writeTestBytes(t, filepath.Join(dirEdit, "images", "01.jpg"), imgOrig)
	itemEdit, err := libStore.SaveItem(dirEdit, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "931302", Status: "complete",
		Title: "Phase 2 Edited Item", PubTs: 1700313002, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 55101, UID: "55101", Name: "SynthLiveCreator"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrig)), SHA256: sha256HexSelfHealTest(imgOrig), Width: 32, Height: 32}},
	})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirEdit, "images", "01.jpg"), imgEdited)

	// 3. Completed kind=="live" recordings (Bilibili + Douyin) with deliberate SHA-256 mismatch:
	// MUST be skipped completely (0 hash calls, never modified, never touches live dir).
	mp4LiveOrig := makeSelfHealMP4(t, 45)
	mp4LiveDiff := makeSelfHealMP4(t, 60)
	biliLiveDir := filepath.Join(cacheDir, "bilibili", "55101", "lives", "955101-1700313000")
	writeTestBytes(t, filepath.Join(biliLiveDir, "part-001.mp4"), mp4LiveOrig)
	biliLiveOrigSHA := sha256HexSelfHealTest(mp4LiveOrig)
	itemBiliLive, err := libStore.SaveItem(biliLiveDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "live", ID: "955101-1700313000", Status: "complete",
		Title: "Completed Bilibili Live", PubTs: 1700313000, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 55101, UID: "55101", Name: "SynthLiveCreator"},
		Media:  []library.MediaFile{{Role: "video", Path: "part-001.mp4", Bytes: int64(len(mp4LiveOrig)), SHA256: biliLiveOrigSHA}},
		Live: &library.LiveRecordingInfo{
			RoomID: 955101, LiveSince: 1700313000,
			Segments: []library.LiveSegmentInfo{{File: "part-001.mp4", Bytes: int64(len(mp4LiveOrig)), SHA256: biliLiveOrigSHA}},
		},
	})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	// Introduce deliberate disk mismatch AND a synthetic .trace-prev-* dir on the live item:
	// live recordings never participate in download swap/self-heal so neither Phase 1 nor Phase 2 should touch it!
	writeTestBytes(t, filepath.Join(biliLiveDir, "part-001.mp4"), mp4LiveDiff)
	liveDummyPrevFile := filepath.Join(biliLiveDir, library.SwapPrevDirPrefix+"liveignored", "dummy.bin")
	writeTestBytes(t, liveDummyPrevFile, []byte("untouched-live-prev"))

	dyLiveDir := filepath.Join(cacheDir, "douyin", "secLive1", "lives", "771001-1700313005")
	writeTestBytes(t, filepath.Join(dyLiveDir, "part-001.mp4"), mp4LiveOrig)
	itemDyLive, err := libStore.SaveItem(dyLiveDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "live", ID: "douyin:live:771001-1700313005", RawID: "771001-1700313005", Status: "complete",
		Title: "Completed Douyin Live", PubTs: 1700313005, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Site: "douyin", UID: "secLive1", Name: "SynthDyLive"},
		Media:  []library.MediaFile{{Role: "video", Path: "part-001.mp4", Bytes: int64(len(mp4LiveOrig)), SHA256: biliLiveOrigSHA}},
	})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dyLiveDir, "part-001.mp4"), mp4LiveDiff)

	_ = updatesDB.Close()
	_ = db.Close()

	// Local mock Bilibili server to prove liveMgr.Start(bgCtx) runs and polls while Phase 2 is still blocked.
	livePolledCh := make(chan struct{})
	var livePollOnce sync.Once
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/room/v1/Room/get_status_info_by_uids":
			livePollOnce.Do(func() { close(livePolledCh) })
			_, _ = w.Write([]byte(`{"code":0,"data":{"55101":{"uid":55101,"room_id":955101,"live_status":0,"title":"Offline Synth","uname":"SynthLiveCreator"}}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":55100,"uname":"Tester","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer biliSrv.Close()

	// Gate Phase 2 inside its first hash call so we can assert NewBackend() + liveMgr.Start()
	// complete BEFORE Phase 2 finishes!
	phase2EnteredCh := make(chan struct{})
	releasePhase2Ch := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	releasePhase2 := func() {
		releaseOnce.Do(func() { close(releasePhase2Ch) })
	}
	t.Cleanup(releasePhase2)

	var hashMu sync.Mutex
	hashCounts := make(map[string]int)
	restoreHook := setSelfHealHashHookForTest(func(ctx context.Context, itemKey, relPath, fullPath string) (string, error) {
		hashMu.Lock()
		hashCounts[itemKey+"|"+relPath]++
		hashMu.Unlock()
		enteredOnce.Do(func() { close(phase2EnteredCh) })
		select {
		case <-releasePhase2Ch:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return hashFileSHA256SelfHeal(ctx, fullPath)
	})
	defer restoreHook()

	clock := &fixedClock{t: time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)}
	start := time.Now()
	backend, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: false,
		CacheQueueClock:  clock,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:      biliSrv.URL,
				PassportBase: biliSrv.URL,
				WWWBase:      biliSrv.URL,
				SpaceBase:    biliSrv.URL,
				DynamicBase:  biliSrv.URL,
				LiveAPIBase:  biliSrv.URL,
				LiveWebBase:  biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
		DouyinOpts: douyin.ClientOptions{Transport: failOnHTTPTransport{t: t}},
		WeiboOpts:  weibo.ClientOptions{Transport: failOnHTTPTransport{t: t}},
		XOpts:      x.ClientOptions{Transport: failOnHTTPTransport{t: t}},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() {
		releasePhase2()
		_ = backend.Close()
	}()

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("NewBackend blocked for %v while Phase 2 hash gate was held", elapsed)
	}

	// Confirm Phase 2 actually started in background (blocked on releasePhase2Ch) AND
	// liveMgr.Start(bgCtx) actively polled our mock server WHILE Phase 2 is still blocked!
	select {
	case <-phase2EnteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase 2 background stock hash audit never started")
	}
	select {
	case <-livePolledCh:
	case <-time.After(5 * time.Second):
		t.Fatal("liveMgr.Start(bgCtx) was blocked from polling while Phase 2 hash audit was in flight")
	}

	// Verify Phase 1 interrupted .trace-prev-* recovery completed in background
	// before Phase 2 began, while Phase 2 is still blocked on releasePhase2Ch!
	waitSwapCtx, cancelSwapWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSwapWait()
	if err := backend.WaitStartupSwapRecovery(waitSwapCtx); err != nil {
		t.Fatalf("WaitStartupSwapRecovery: %v", err)
	}
	gotPrev, ok, err := backend.lib.GetItemMetaOnly(itemPrev.ItemKey)
	if err != nil || !ok || len(gotPrev.RepairRecords) == 0 || gotPrev.RepairRecords[0].Action != "restored_prev" {
		t.Fatalf("Phase 1 did not restore .trace-prev-* before Phase 2 began: ok=%v err=%v recs=%+v", ok, err, gotPrev.RepairRecords)
	}
	if _, err := os.Stat(prevDir); !os.IsNotExist(err) {
		t.Fatalf("Phase 1 expected prevDir removed before Phase 2 began, stat=%v", err)
	}

	// While Phase 2 is still blocked, completion markers must NOT be stamped yet.
	if backend.selfHeal.hasMarker(selfHealMarkerSwapV1) || backend.selfHeal.hasMarker(selfHealMarkerHashMismatchLocalModifiedV1) {
		t.Fatal("self-heal markers were stamped prematurely before background hash audit finished")
	}

	// Release Phase 2 and wait deterministically for completion.
	releasePhase2()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWait()
	if err := backend.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	// Assert Phase 2 adopted itemEdit cleanly in a single pass with LocallyModified=true.
	gotEdit, ok, err := backend.lib.GetItem(itemEdit.ItemKey)
	if err != nil || !ok || !gotEdit.Media[0].LocallyModified ||
		gotEdit.Media[0].SHA256 != sha256HexSelfHealTest(imgEdited) ||
		gotEdit.Media[0].Width != 80 || gotEdit.Media[0].Height != 60 {
		t.Fatalf("Phase 2 did not adopt edited item cleanly: ok=%v err=%v media=%+v", ok, err, gotEdit.Media)
	}
	if !backend.selfHeal.hasMarker(selfHealMarkerSwapV1) || !backend.selfHeal.hasMarker(selfHealMarkerHashMismatchLocalModifiedV1) {
		t.Fatal("expected both swap_recovery_v1 and hash_mismatch_local_modified_v1 markers after single-pass completion")
	}

	// Verify exact single-pass hashing (each non-live file hashed ONCE) and ZERO hash calls on live items!
	hashMu.Lock()
	defer hashMu.Unlock()
	if got := hashCounts[itemPrev.ItemKey+"|images/01.jpg"]; got != 1 {
		t.Fatalf("itemPrev images/01.jpg hash count = %d, want 1", got)
	}
	if got := hashCounts[itemEdit.ItemKey+"|images/01.jpg"]; got != 1 {
		t.Fatalf("itemEdit images/01.jpg hash count = %d, want 1", got)
	}
	for k, n := range hashCounts {
		if strings.HasPrefix(k, itemBiliLive.ItemKey+"|") || strings.HasPrefix(k, itemDyLive.ItemKey+"|") {
			t.Fatalf("live item %q was hashed %d times; live recordings must be skipped!", k, n)
		}
	}

	// Verify live items remain completely untouched (manifest SHA-256 unchanged, 0 repair records, dummy prev untouched).
	gotBiliLive, ok, err := backend.lib.GetItemMetaOnly(itemBiliLive.ItemKey)
	if err != nil || !ok || gotBiliLive.Media[0].SHA256 != biliLiveOrigSHA || len(gotBiliLive.RepairRecords) != 0 {
		t.Fatalf("Bilibili live item was unexpectedly mutated: ok=%v err=%v meta=%+v", ok, err, gotBiliLive)
	}
	if _, err := os.Stat(liveDummyPrevFile); err != nil {
		t.Fatalf("Phase 1 touched live recording directory unexpectedly: %v", err)
	}
	gotDyLive, ok, err := backend.lib.GetItemMetaOnly(itemDyLive.ItemKey)
	if err != nil || !ok || gotDyLive.Media[0].SHA256 != biliLiveOrigSHA || len(gotDyLive.RepairRecords) != 0 {
		t.Fatalf("Douyin live item was unexpectedly mutated: ok=%v err=%v meta=%+v", ok, err, gotDyLive)
	}
}

func TestSelfHealBackgroundSinglePassCancelResumeLockAndOffline(t *testing.T) {
	loc, base := newSelfHealTestLocations(t)
	dataDir := loc.DataDir
	cacheDir := loc.DefaultCacheDir

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Seed 4 non-live items covering all #291/#292 hash-audit scenarios + 1 completed live item:
	// Item A: valid edited JPEG -> adopt + LocallyModified=true
	imgOrigA := makeSelfHealJPEG(t, 32, 24, color.RGBA{R: 170, G: 40, B: 40, A: 255})
	imgEditA := makeSelfHealJPEG(t, 64, 48, color.RGBA{R: 40, G: 170, B: 60, A: 255})
	dirA := filepath.Join(cacheDir, "bilibili", "31301", "dynamics", "931311")
	writeTestBytes(t, filepath.Join(dirA, "images", "01.jpg"), imgOrigA)
	itemA, err := libStore.SaveItem(dirA, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "931311", Status: "complete",
		Title: "Item A Edited", PubTs: 1700313101, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 31301, UID: "31301", Name: "Creator313"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrigA)), SHA256: sha256HexSelfHealTest(imgOrigA), Width: 32, Height: 24}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirA, "images", "01.jpg"), imgEditA)

	// Item B: missing registered file -> marked missing_files + SwapLostMissingReason
	imgB := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 80, G: 80, B: 180, A: 255})
	dirB := filepath.Join(cacheDir, "bilibili", "31301", "dynamics", "931312")
	writeTestBytes(t, filepath.Join(dirB, "images", "01.jpg"), imgB)
	itemB, err := libStore.SaveItem(dirB, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "931312", Status: "complete",
		Title: "Item B Missing", PubTs: 1700313102, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 31301, UID: "31301", Name: "Creator313"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgB)), SHA256: sha256HexSelfHealTest(imgB), Width: 32, Height: 32}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dirB, "images", "01.jpg")); err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Item C: corrupt file -> NEVER deleted, marked missing_files + NeedsCompletion=true
	imgOrigC := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 130, G: 130, B: 50, A: 255})
	corruptC := []byte("corrupt-non-image-bytes-313")
	dirC := filepath.Join(cacheDir, "bilibili", "31301", "dynamics", "931313")
	writeTestBytes(t, filepath.Join(dirC, "images", "01.jpg"), imgOrigC)
	itemC, err := libStore.SaveItem(dirC, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "931313", Status: "complete",
		Title: "Item C Corrupt", PubTs: 1700313103, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 31301, UID: "31301", Name: "Creator313"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrigC)), SHA256: sha256HexSelfHealTest(imgOrigC), Width: 32, Height: 32}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirC, "images", "01.jpg"), corruptC)

	// Item D: second valid edited JPEG -> used to verify cancellation & LockItem serialization
	imgOrigD := makeSelfHealJPEG(t, 36, 28, color.RGBA{R: 90, G: 50, B: 190, A: 255})
	imgEditD := makeSelfHealJPEG(t, 72, 56, color.RGBA{R: 190, G: 50, B: 140, A: 255})
	dirD := filepath.Join(cacheDir, "bilibili", "31301", "dynamics", "931314")
	writeTestBytes(t, filepath.Join(dirD, "images", "01.jpg"), imgOrigD)
	itemD, err := libStore.SaveItem(dirD, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "931314", Status: "complete",
		Title: "Item D Edited", PubTs: 1700313104, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 31301, UID: "31301", Name: "Creator313"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrigD)), SHA256: sha256HexSelfHealTest(imgOrigD), Width: 36, Height: 28}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirD, "images", "01.jpg"), imgEditD)

	// Live item: completed live recording with hash mismatch -> must be skipped completely.
	liveMP4Orig := makeSelfHealMP4(t, 45)
	liveMP4Diff := makeSelfHealMP4(t, 75)
	liveDir := filepath.Join(cacheDir, "bilibili", "31301", "lives", "931301-1700313100")
	writeTestBytes(t, filepath.Join(liveDir, "part-001.mp4"), liveMP4Orig)
	liveOrigSHA := sha256HexSelfHealTest(liveMP4Orig)
	itemLive, err := libStore.SaveItem(liveDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "live", ID: "931301-1700313100", Status: "complete",
		Title: "Live Item Skipped", PubTs: 1700313100, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 31301, UID: "31301", Name: "Creator313"},
		Media:  []library.MediaFile{{Role: "video", Path: "part-001.mp4", Bytes: int64(len(liveMP4Orig)), SHA256: liveOrigSHA}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(liveDir, "part-001.mp4"), liveMP4Diff)
	_ = db.Close()

	offlineOpts := func(clock CacheQueueClock) Options {
		rt := failOnHTTPTransport{t: t}
		return Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clock,
			BilibiliOpts: bilibili.ClientOptions{
				WrapTransport: func(http.RoundTripper) http.RoundTripper { return rt },
			},
			DouyinOpts: douyin.ClientOptions{Transport: rt},
			WeiboOpts:  weibo.ClientOptions{Transport: rt},
			XOpts:      x.ClientOptions{Transport: rt},
		}
	}

	// --- Run #1: cancel mid-scan on the 3rd hashed item (Item B has no file on disk so 3 items hash: A, C, D) ---
	var mu1 sync.Mutex
	var hashedOrder1 []string
	var cancelledKey string
	onThirdHashCh := make(chan struct{})
	var thirdOnce sync.Once
	restore1 := setSelfHealHashHookForTest(func(ctx context.Context, itemKey, relPath, fullPath string) (string, error) {
		mu1.Lock()
		hashedOrder1 = append(hashedOrder1, itemKey)
		n := len(hashedOrder1)
		if n == 3 {
			cancelledKey = itemKey
		}
		mu1.Unlock()
		if n == 3 {
			thirdOnce.Do(func() { close(onThirdHashCh) })
			<-ctx.Done()
			return "", ctx.Err()
		}
		return hashFileSHA256SelfHeal(ctx, fullPath)
	})

	clock1 := &fixedClock{t: time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)}
	b1, err := NewBackend(offlineOpts(clock1))
	if err != nil {
		restore1()
		t.Fatalf("NewBackend run #1: %v", err)
	}
	select {
	case <-onThirdHashCh:
	case <-time.After(5 * time.Second):
		restore1()
		_ = b1.Close()
		t.Fatal("timed out waiting for Phase 2 to reach 3rd hashed item")
	}
	if err := b1.Close(); err != nil {
		restore1()
		t.Fatalf("b1.Close (cancel mid-scan): %v", err)
	}
	restore1()

	// Markers MUST NOT be stamped when cancelled mid-scan!
	if rawSH, rErr := os.ReadFile(filepath.Join(dataDir, selfHealFileName)); rErr == nil {
		var doc selfHealFile
		if err := json.Unmarshal(rawSH, &doc); err != nil {
			t.Fatalf("unmarshal self-heal.json after cancel: %v", err)
		}
		if _, ok := doc.Markers[selfHealMarkerSwapV1]; ok {
			t.Fatalf("swap_recovery_v1 marker prematurely written despite cancellation: %+v", doc.Markers)
		}
		if _, ok := doc.Markers[selfHealMarkerHashMismatchLocalModifiedV1]; ok {
			t.Fatalf("hash_mismatch_local_modified_v1 marker prematurely written despite cancellation: %+v", doc.Markers)
		}
	}

	// Verify sanitized cancellation log line exists and leaks no paths/URLs/IDs.
	rawLog1, err := os.ReadFile(filepath.Join(loc.LogsDir, "trace.log"))
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	if !strings.Contains(string(rawLog1), "self-heal background stock hash audit cancelled before completion:") {
		t.Fatalf("expected sanitized cancellation log line in trace.log:\n%s", string(rawLog1))
	}
	for _, line := range strings.Split(string(rawLog1), "\n") {
		if strings.Contains(line, "self-heal background stock hash audit cancelled") {
			for _, forbidden := range []string{"931311", "931312", "931313", "931314", base, "http://", "https://"} {
				if strings.Contains(line, forbidden) {
					t.Fatalf("cancellation log leaked %q: %s", forbidden, line)
				}
			}
		}
	}

	// --- Run #2: prove dlMgr.LockItem serialization AND clean idempotent resume ---
	// Pause Phase 2 at its first hash call so we can acquire dl.LockItem on cancelledKey
	// before Phase 2 reaches it, proving Phase 2 strictly serializes with downloader locks!
	mu1.Lock()
	lockedTargetKey := cancelledKey
	mu1.Unlock()
	if lockedTargetKey == "" {
		t.Fatal("expected cancelledKey to be recorded in run #1")
	}

	firstEnteredCh := make(chan struct{})
	releaseFirstCh := make(chan struct{})
	var firstOnce sync.Once
	var relFirstOnce sync.Once
	releaseFirst := func() { relFirstOnce.Do(func() { close(releaseFirstCh) }) }
	t.Cleanup(releaseFirst)

	var mu2 sync.Mutex
	hashCounts2 := make(map[string]int)
	secondHashedCh := make(chan struct{})
	var secondHashedOnce sync.Once
	targetHashedCh := make(chan struct{})
	var targetHashedOnce sync.Once
	restore2 := setSelfHealHashHookForTest(func(ctx context.Context, itemKey, relPath, fullPath string) (string, error) {
		firstOnce.Do(func() { close(firstEnteredCh) })
		select {
		case <-releaseFirstCh:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		mu2.Lock()
		hashCounts2[itemKey+"|"+relPath]++
		hashedDistinct := len(hashCounts2)
		mu2.Unlock()
		if hashedDistinct == 2 {
			secondHashedOnce.Do(func() { close(secondHashedCh) })
		}
		if itemKey == lockedTargetKey {
			targetHashedOnce.Do(func() { close(targetHashedCh) })
		}
		return hashFileSHA256SelfHeal(ctx, fullPath)
	})
	defer restore2()

	clock2 := &fixedClock{t: time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)}
	b2, err := NewBackend(offlineOpts(clock2))
	if err != nil {
		t.Fatalf("NewBackend run #2: %v", err)
	}
	defer func() {
		releaseFirst()
		_ = b2.Close()
	}()

	select {
	case <-firstEnteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("run #2 Phase 2 did not start")
	}

	// Acquire downloader's per-item lock on lockedTargetKey (3rd item in deterministic
	// item_key ASC order) BEFORE releasing Phase 2.
	lockAcquireCtx, cancelLockAcquire := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelLockAcquire()
	unlockTarget, err := b2.dl.LockItem(lockAcquireCtx, lockedTargetKey)
	if err != nil {
		t.Fatalf("LockItem(%s): %v", lockedTargetKey, err)
	}
	targetUnlocked := false
	defer func() {
		if !targetUnlocked {
			unlockTarget()
		}
	}()

	releaseFirst()

	// Wait deterministically until the 2nd item is reached, then verify Phase 2 stays
	// blocked on dl.LockItem(lockedTargetKey) rather than bypassing the lock.
	select {
	case <-secondHashedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("run #2 Phase 2 did not reach 2nd item after release")
	}
	select {
	case <-targetHashedCh:
		t.Fatalf("Phase 2 hashed %s while caller held dl.LockItem!", lockedTargetKey)
	case <-time.After(100 * time.Millisecond):
	}

	// Release lock -> Phase 2 immediately processes lockedTargetKey and completes!
	targetUnlocked = true
	unlockTarget()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWait()
	if err := b2.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal run #2: %v", err)
	}

	// Assert ALL 4 non-live items are healed cleanly with ZERO duplicate RepairRecords and ZERO file deletions!
	gotA, ok, err := b2.lib.GetItem(itemA.ItemKey)
	if err != nil || !ok || gotA.Status != "complete" || !gotA.Media[0].LocallyModified ||
		gotA.Media[0].SHA256 != sha256HexSelfHealTest(imgEditA) || gotA.Media[0].Width != 64 || gotA.Media[0].Height != 48 {
		t.Fatalf("Item A unexpected after resume: ok=%v err=%v meta=%+v", ok, err, gotA)
	}
	if len(gotA.RepairRecords) != 1 || gotA.RepairRecords[0].Action != "adopted_media" {
		t.Fatalf("Item A duplicate or wrong RepairRecords after cancel+resume: %+v", gotA.RepairRecords)
	}
	if diskA, err := os.ReadFile(filepath.Join(dirA, "images", "01.jpg")); err != nil || !bytes.Equal(diskA, imgEditA) {
		t.Fatalf("Item A file altered/deleted: err=%v", err)
	}

	gotB, ok, err := b2.lib.GetItem(itemB.ItemKey)
	if err != nil || !ok || gotB.Status != "missing_files" || !library.NeedsCompletion(gotB) ||
		len(gotB.Missing) != 1 || gotB.Missing[0].Reason != library.SwapLostMissingReason {
		t.Fatalf("Item B unexpected after resume: ok=%v err=%v meta=%+v", ok, err, gotB)
	}
	if len(gotB.RepairRecords) != 1 || gotB.RepairRecords[0].Action != "marked_missing" {
		t.Fatalf("Item B duplicate RepairRecords after cancel+resume: %+v", gotB.RepairRecords)
	}

	gotC, ok, err := b2.lib.GetItem(itemC.ItemKey)
	if err != nil || !ok || gotC.Status != "missing_files" || !library.NeedsCompletion(gotC) || len(gotC.Missing) == 0 {
		t.Fatalf("Item C unexpected after resume: ok=%v err=%v meta=%+v", ok, err, gotC)
	}
	if len(gotC.RepairRecords) != 1 || gotC.RepairRecords[0].Action != "marked_missing" {
		t.Fatalf("Item C duplicate RepairRecords after cancel+resume: %+v", gotC.RepairRecords)
	}
	if diskC, err := os.ReadFile(filepath.Join(dirC, "images", "01.jpg")); err != nil || !bytes.Equal(diskC, corruptC) {
		t.Fatalf("Item C corrupt file was deleted or modified: err=%v", err)
	}

	gotD, ok, err := b2.lib.GetItem(itemD.ItemKey)
	if err != nil || !ok || gotD.Status != "complete" || !gotD.Media[0].LocallyModified ||
		gotD.Media[0].SHA256 != sha256HexSelfHealTest(imgEditD) || gotD.Media[0].Width != 72 || gotD.Media[0].Height != 56 {
		t.Fatalf("Item D unexpected after resume: ok=%v err=%v meta=%+v", ok, err, gotD)
	}
	if len(gotD.RepairRecords) != 1 || gotD.RepairRecords[0].Action != "adopted_media" {
		t.Fatalf("Item D unexpected RepairRecords: %+v", gotD.RepairRecords)
	}
	if diskD, err := os.ReadFile(filepath.Join(dirD, "images", "01.jpg")); err != nil || !bytes.Equal(diskD, imgEditD) {
		t.Fatalf("Item D file altered/deleted: err=%v", err)
	}

	// Live item: 0 hash calls, completely untouched!
	gotLive, ok, err := b2.lib.GetItemMetaOnly(itemLive.ItemKey)
	if err != nil || !ok || gotLive.Media[0].SHA256 != liveOrigSHA || len(gotLive.RepairRecords) != 0 {
		t.Fatalf("live item was mutated: ok=%v err=%v meta=%+v", ok, err, gotLive)
	}
	if diskLive, err := os.ReadFile(filepath.Join(liveDir, "part-001.mp4")); err != nil || !bytes.Equal(diskLive, liveMP4Diff) {
		t.Fatalf("live recording file altered/deleted: err=%v", err)
	}

	// Single-pass assertion: every non-live on-disk file hashed ONCE in run #2, live hashed 0 times!
	mu2.Lock()
	for _, k := range []string{itemA.ItemKey + "|images/01.jpg", itemC.ItemKey + "|images/01.jpg", itemD.ItemKey + "|images/01.jpg"} {
		if hashCounts2[k] != 1 {
			mu2.Unlock()
			t.Fatalf("run #2 hash count for %s = %d, want 1", k, hashCounts2[k])
		}
	}
	for k, n := range hashCounts2 {
		if strings.HasPrefix(k, itemLive.ItemKey+"|") {
			mu2.Unlock()
			t.Fatalf("live item %s hashed %d times, want 0", k, n)
		}
	}
	mu2.Unlock()

	// Both markers MUST now be persisted in self-heal.json.
	if !b2.selfHeal.hasMarker(selfHealMarkerSwapV1) || !b2.selfHeal.hasMarker(selfHealMarkerHashMismatchLocalModifiedV1) {
		t.Fatal("expected both swap_recovery_v1 and hash_mismatch_local_modified_v1 markers persisted after resumed completion")
	}

	// --- Sub-check: LockItem wait honors ctx cancellation cleanly without hanging ---
	unlockA, err := b2.dl.LockItem(context.Background(), itemA.ItemKey)
	if err != nil {
		t.Fatalf("LockItem(A): %v", err)
	}
	lockCancelCtx, cancelLock := context.WithCancel(context.Background())
	auditDone := make(chan struct{})
	go func() {
		defer close(auditDone)
		b2.runBackgroundStockHashAudit(lockCancelCtx, &bgStockHashAuditPlan{
			runSwapStockHeal:     true,
			runLocalModStockHeal: true,
			itemKeys:             []string{itemA.ItemKey},
			now:                  clock2.Now(),
		})
	}()
	cancelLock()
	select {
	case <-auditDone:
	case <-time.After(3 * time.Second):
		unlockA()
		t.Fatal("runBackgroundStockHashAudit hung on dl.LockItem despite ctx cancellation")
	}
	unlockA()

	// --- Sub-check: chunked hashFileSHA256SelfHeal honors cancelled ctx immediately ---
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := hashFileSHA256SelfHeal(cancelledCtx, filepath.Join(dirA, "images", "01.jpg")); err == nil {
		t.Fatal("expected hashFileSHA256SelfHeal to fail immediately on cancelled ctx")
	}
}

func TestSelfHealOnlyLiveLibrarySkipsBackgroundScanAndMarksComplete(t *testing.T) {
	loc, _ := newSelfHealTestLocations(t)
	dataDir := loc.DataDir
	cacheDir := loc.DefaultCacheDir

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	mp4Orig := makeSelfHealMP4(t, 45)
	mp4Diff := makeSelfHealMP4(t, 60)
	liveDir := filepath.Join(cacheDir, "bilibili", "31399", "lives", "931399-1700313900")
	writeTestBytes(t, filepath.Join(liveDir, "part-001.mp4"), mp4Orig)
	origSHA := sha256HexSelfHealTest(mp4Orig)
	liveItem, err := libStore.SaveItem(liveDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "live", ID: "931399-1700313900", Status: "complete",
		Title: "Only Live Library", PubTs: 1700313900, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 31399, UID: "31399", Name: "LiveOnlyCreator"},
		Media:  []library.MediaFile{{Role: "video", Path: "part-001.mp4", Bytes: int64(len(mp4Orig)), SHA256: origSHA}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(liveDir, "part-001.mp4"), mp4Diff)
	_ = db.Close()

	restore := setSelfHealHashHookForTest(func(ctx context.Context, itemKey, relPath, fullPath string) (string, error) {
		t.Errorf("unexpected hash call on live-only library: item=%s rel=%s", itemKey, relPath)
		return "", fmt.Errorf("live item must never be hashed")
	})
	defer restore()

	rt := failOnHTTPTransport{t: t}
	backend, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)},
		BilibiliOpts: bilibili.ClientOptions{
			WrapTransport: func(http.RoundTripper) http.RoundTripper { return rt },
		},
		DouyinOpts: douyin.ClientOptions{Transport: rt},
		WeiboOpts:  weibo.ClientOptions{Transport: rt},
		XOpts:      x.ClientOptions{Transport: rt},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer backend.Close()

	// WaitBackgroundSelfHeal returns immediately because no background goroutine was needed.
	if err := backend.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}
	if !backend.selfHeal.hasMarker(selfHealMarkerSwapV1) || !backend.selfHeal.hasMarker(selfHealMarkerHashMismatchLocalModifiedV1) {
		t.Fatal("expected markers completed immediately for live-only library")
	}
	got, ok, err := backend.lib.GetItemMetaOnly(liveItem.ItemKey)
	if err != nil || !ok || got.Media[0].SHA256 != origSHA || len(got.RepairRecords) != 0 {
		t.Fatalf("live item was mutated: ok=%v err=%v meta=%+v", ok, err, got)
	}
}

func TestStartupSelfHealPhase1NonBlockingLiveAndGatesOnlyDownloads(t *testing.T) {
	loc, _ := newSelfHealTestLocations(t)
	dataDir := loc.DataDir
	cacheDir := loc.DefaultCacheDir

	credMgr, _, err := credential.OpenManager(loc.CredentialsDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credMgr.Store(credential.SiteBilibili).SaveManual(
		"SESSDATA=synth_p1gate; bili_jct=synth_csrf; DedeUserID=55200",
		"",
	); err != nil {
		t.Fatal(err)
	}

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	updatesDB, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "updates.db"))
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	subMgr, err := subscription.NewManagerWithUpdatesDB(db, updatesDB, filepath.Join(dataDir, "subscriptions.json"), libStore, nil, nil, settings.Default(cacheDir).Subscription, nil)
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	if _, err := subMgr.Create(
		"SynthLiveGateCreator",
		"",
		[]subscription.AccountRef{{Site: "bilibili", UID: "55201", Name: "SynthLiveGateCreator"}},
		subscription.SubRules{AutoRecord: true},
	); err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}

	// Seed an interrupted .trace-prev-* item to be recovered in Phase 1.
	imgRestore := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 200, G: 60, B: 60, A: 255})
	dirPrev := filepath.Join(cacheDir, "bilibili", "55201", "dynamics", "935101")
	writeTestBytes(t, filepath.Join(dirPrev, "images", "01.jpg"), imgRestore)
	itemPrev, err := libStore.SaveItem(dirPrev, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "935101", Status: "complete",
		Title: "Phase 1 Gate Item", PubTs: 1700351001, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 55201, UID: "55201", Name: "SynthLiveGateCreator"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgRestore)), SHA256: sha256HexSelfHealTest(imgRestore), Width: 32, Height: 32}},
	})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	prevDir := filepath.Join(dirPrev, library.SwapPrevDirPrefix+"gate1")
	if err := os.MkdirAll(filepath.Join(prevDir, "images"), 0o700); err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dirPrev, "images", "01.jpg"), filepath.Join(prevDir, "images", "01.jpg.part")); err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	_ = updatesDB.Close()
	_ = db.Close()

	livePolledCh := make(chan struct{})
	var livePollOnce sync.Once
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/room/v1/Room/get_status_info_by_uids":
			livePollOnce.Do(func() { close(livePolledCh) })
			_, _ = w.Write([]byte(`{"code":0,"data":{"55201":{"uid":55201,"room_id":955201,"live_status":0,"title":"Offline Gate","uname":"SynthLiveGateCreator"}}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":55200,"uname":"Tester","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer biliSrv.Close()

	phase1EnteredCh := make(chan struct{})
	releasePhase1Ch := make(chan struct{})
	var p1EnterOnce sync.Once
	var p1RelOnce sync.Once
	releasePhase1 := func() { p1RelOnce.Do(func() { close(releasePhase1Ch) }) }
	t.Cleanup(releasePhase1)

	restoreSwapHook := setSelfHealSwapDirHookForTest(func(ctx context.Context, itemKey, itemDir string) (bool, error) {
		p1EnterOnce.Do(func() { close(phase1EnteredCh) })
		select {
		case <-releasePhase1Ch:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		return library.HasInterruptedSwapDirs(itemDir), nil
	})
	defer restoreSwapHook()

	phase2EnteredCh := make(chan struct{})
	releasePhase2Ch := make(chan struct{})
	var p2EnterOnce sync.Once
	var p2RelOnce sync.Once
	releasePhase2 := func() { p2RelOnce.Do(func() { close(releasePhase2Ch) }) }
	t.Cleanup(releasePhase2)

	restoreHashHook := setSelfHealHashHookForTest(func(ctx context.Context, itemKey, relPath, fullPath string) (string, error) {
		p2EnterOnce.Do(func() { close(phase2EnteredCh) })
		select {
		case <-releasePhase2Ch:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return hashFileSHA256SelfHeal(ctx, fullPath)
	})
	defer restoreHashHook()

	start := time.Now()
	backend, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: false,
		CacheQueueClock:  &fixedClock{t: time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)},
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:      biliSrv.URL,
				PassportBase: biliSrv.URL,
				WWWBase:      biliSrv.URL,
				SpaceBase:    biliSrv.URL,
				DynamicBase:  biliSrv.URL,
				LiveAPIBase:  biliSrv.URL,
				LiveWebBase:  biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
		DouyinOpts: douyin.ClientOptions{Transport: failOnHTTPTransport{t: t}},
		WeiboOpts:  weibo.ClientOptions{Transport: failOnHTTPTransport{t: t}},
		XOpts:      x.ClientOptions{Transport: failOnHTTPTransport{t: t}},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() {
		releasePhase1()
		releasePhase2()
		_ = backend.Close()
	}()

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("NewBackend blocked for %v while Phase 1 swap scan was held", elapsed)
	}

	// Phase 1 must be actively paused AND liveMgr.Start(bgCtx) must ALREADY poll while Phase 1 is blocked!
	select {
	case <-phase1EnteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase 1 swap scan did not start in background")
	}
	select {
	case <-livePolledCh:
	case <-time.After(5 * time.Second):
		t.Fatal("liveMgr.Start(bgCtx) was blocked while Phase 1 swap scan was in flight")
	}

	// Enqueue a fresh text-only dynamic task while Phase 1 is STILL blocked:
	// download.Manager dispatch MUST stay gated until Phase 1 releases!
	task, err := backend.dl.EnqueueDynamic(context.Background(), download.DynamicEnqueueRequest{
		DynamicID: "935199",
		Source:    "manual",
		Item: &site.DynamicItem{
			ID:           "935199",
			Type:         "DYNAMIC_TYPE_WORD",
			TypeLabel:    "文字",
			Text:         "合成门控验证动态",
			CanonicalURL: "https://t.bilibili.com/935199",
			Author:       site.AuthorInfo{Mid: 55201, Name: "SynthLiveGateCreator"},
			PubTs:        1700351099,
		},
	})
	if err != nil {
		t.Fatalf("EnqueueDynamic: %v", err)
	}

	time.Sleep(120 * time.Millisecond)
	tkMid, ok, err := backend.dl.GetTask(task.TaskID)
	if err != nil || !ok {
		t.Fatalf("GetTask while Phase 1 held: ok=%v err=%v", ok, err)
	}
	if tkMid.Status != "queued" {
		t.Fatalf("download task dispatched before Phase 1 swap recovery finished: status=%q", tkMid.Status)
	}

	// Release Phase 1 -> swap recovery finishes and unblocks dlMgr dispatch EVEN WHILE Phase 2 stays blocked!
	releasePhase1()
	swapCtx, cancelSwap := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSwap()
	if err := backend.WaitStartupSwapRecovery(swapCtx); err != nil {
		t.Fatalf("WaitStartupSwapRecovery: %v", err)
	}

	select {
	case <-phase2EnteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase 2 did not enter after Phase 1 finished")
	}

	gotPrev, ok, err := backend.lib.GetItemMetaOnly(itemPrev.ItemKey)
	if err != nil || !ok || len(gotPrev.RepairRecords) == 0 || gotPrev.RepairRecords[0].Action != "restored_prev" {
		t.Fatalf("Phase 1 did not restore .trace-prev-*: ok=%v err=%v recs=%+v", ok, err, gotPrev.RepairRecords)
	}

	dlDeadline := time.Now().Add(5 * time.Second)
	var finalTaskStatus, finalTaskErr string
	for time.Now().Before(dlDeadline) {
		tkNow, ok, _ := backend.dl.GetTask(task.TaskID)
		if ok {
			finalTaskStatus = tkNow.Status
			finalTaskErr = tkNow.ErrorMessage
			if tkNow.Status == "completed" {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalTaskStatus != "completed" {
		t.Fatalf("download task did not complete after Phase 1 unblocked dlMgr while Phase 2 was held: status=%q err=%q", finalTaskStatus, finalTaskErr)
	}

	releasePhase2()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWait()
	if err := backend.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}
}

func TestStartupSelfHealMetadataPhase2NonBlockingAndCancelSafe(t *testing.T) {
	loc, _ := newSelfHealTestLocations(t)
	dataDir := loc.DataDir
	cacheDir := loc.DefaultCacheDir

	credMgr, _, err := credential.OpenManager(loc.CredentialsDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credMgr.Store(credential.SiteBilibili).SaveManual(
		"SESSDATA=synth_meta2; bili_jct=synth_csrf; DedeUserID=55300",
		"",
	); err != nil {
		t.Fatal(err)
	}

	// Pre-seed all earlier markers so ONLY weibo_blocked_card_cover_v1 runs in Phase 2A.
	seedSelfHeal := map[string]any{
		"version": 1,
		"markers": map[string]map[string]any{
			selfHealMarkerSwapV1:                         {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerHashMismatchLocalModifiedV1:    {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerMediaIDOfflineBackfillV1:       {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerBiliVideoTextHistoryBackfillV1: {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerStockQualityRecheckSeedV1:      {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerStockBiliProbedRecheckSeedV1:   {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerStockDyWbRetryRecheckSeedV1:    {"completedAt": "2026-12-07T00:00:00Z"},
		},
	}
	seedSHBytes, _ := json.Marshal(seedSelfHeal)
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), seedSHBytes)

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	updatesDB, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "updates.db"))
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	subMgr, err := subscription.NewManagerWithUpdatesDB(db, updatesDB, filepath.Join(dataDir, "subscriptions.json"), libStore, nil, nil, settings.Default(cacheDir).Subscription, nil)
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	if _, err := subMgr.Create(
		"SynthLiveMetaCreator",
		"",
		[]subscription.AccountRef{{Site: "bilibili", UID: "55301", Name: "SynthLiveMetaCreator"}},
		subscription.SubRules{AutoRecord: true},
	); err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}

	wbDir, err := library.WeiboPostDir(cacheDir, "1000000351", "5000000000003511", false)
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	wbItem, err := libStore.SaveItem(wbDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:5000000000003511",
		Site:        "weibo",
		Kind:        "dynamic",
		Status:      "partial",
		Title:       "合成卡片微博 3511",
		Desc:        "合成卡片微博正文",
		Text:        "合成卡片微博正文",
		DynamicType: "word",
		TypeLabel:   "文字",
		PubTs:       1765103511,
		CachedAt:    "2026-12-08T00:00:00Z",
		Author:      library.ItemAuthor{Site: "weibo", UID: "1000000351", Name: "合成博主"},
		Card:        &library.ItemRichCard{Kind: "webpage", Label: "网页链接", Title: "合成专栏", URL: "https://example.com/p"},
		Missing:     []library.MissingRecord{{Item: "cover", Reason: "封面保存失败 (blocked)"}},
	})
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	_ = updatesDB.Close()
	_ = db.Close()

	livePolledCh := make(chan struct{})
	var livePollOnce sync.Once
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/room/v1/Room/get_status_info_by_uids":
			livePollOnce.Do(func() { close(livePolledCh) })
			_, _ = w.Write([]byte(`{"code":0,"data":{"55301":{"uid":55301,"room_id":955301,"live_status":0,"title":"Offline Meta","uname":"SynthLiveMetaCreator"}}}`))
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":55300,"uname":"Tester","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		}
	}))
	defer biliSrv.Close()

	// Run #1: block inside weibo_blocked_card_cover_v1 metadata heal, prove NewBackend + liveMgr
	// do not wait for it, then cancel via Close() and confirm marker is NOT prematurely stamped.
	metaEnteredCh := make(chan struct{})
	var metaEnterOnce sync.Once
	restoreMeta := setSelfHealMetaItemHookForTest(func(ctx context.Context, itemKey string) error {
		metaEnterOnce.Do(func() { close(metaEnteredCh) })
		<-ctx.Done()
		return ctx.Err()
	})

	start := time.Now()
	b1, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: false,
		CacheQueueClock:  &fixedClock{t: time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)},
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:      biliSrv.URL,
				PassportBase: biliSrv.URL,
				WWWBase:      biliSrv.URL,
				SpaceBase:    biliSrv.URL,
				DynamicBase:  biliSrv.URL,
				LiveAPIBase:  biliSrv.URL,
				LiveWebBase:  biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
		DouyinOpts: douyin.ClientOptions{Transport: failOnHTTPTransport{t: t}},
		WeiboOpts:  weibo.ClientOptions{Transport: failOnHTTPTransport{t: t}},
		XOpts:      x.ClientOptions{Transport: failOnHTTPTransport{t: t}},
	})
	if err != nil {
		restoreMeta()
		t.Fatalf("NewBackend run #1: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		restoreMeta()
		_ = b1.Close()
		t.Fatalf("NewBackend blocked for %v while weibo_blocked_card_cover_v1 was held", elapsed)
	}

	select {
	case <-metaEnteredCh:
	case <-time.After(5 * time.Second):
		restoreMeta()
		_ = b1.Close()
		t.Fatal("Phase 2 metadata heal did not start in background")
	}
	select {
	case <-livePolledCh:
	case <-time.After(5 * time.Second):
		restoreMeta()
		_ = b1.Close()
		t.Fatal("liveMgr.Start(bgCtx) was blocked while Phase 2 metadata heal was in flight")
	}

	if err := b1.Close(); err != nil {
		restoreMeta()
		t.Fatalf("b1.Close: %v", err)
	}
	restoreMeta()

	rawSH1, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		t.Fatalf("read self-heal.json after cancel: %v", err)
	}
	var doc1 selfHealFile
	if err := json.Unmarshal(rawSH1, &doc1); err != nil {
		t.Fatalf("unmarshal self-heal.json after cancel: %v", err)
	}
	if _, ok := doc1.Markers[selfHealMarkerWeiboBlockedCardCoverV1]; ok {
		t.Fatalf("weibo_blocked_card_cover_v1 marker prematurely stamped after cancel: %+v", doc1.Markers)
	}

	// Run #2: restart without hook -> completes metadata heal and stamps marker cleanly.
	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: time.Date(2026, 12, 8, 15, 5, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatalf("NewBackend run #2: %v", err)
	}
	defer b2.Close()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	if err := b2.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal run #2: %v", err)
	}
	gotWB, ok, err := b2.lib.GetItemMetaOnly(wbItem.ItemKey)
	if err != nil || !ok || gotWB.Status != "complete" || len(gotWB.Missing) != 0 {
		t.Fatalf("resumed weibo_blocked_card_cover_v1 did not heal item: ok=%v err=%v status=%q missing=%+v", ok, err, gotWB.Status, gotWB.Missing)
	}
	if !b2.selfHeal.hasMarker(selfHealMarkerWeiboBlockedCardCoverV1) {
		t.Fatal("expected weibo_blocked_card_cover_v1 marker stamped after resumed completion")
	}
}
