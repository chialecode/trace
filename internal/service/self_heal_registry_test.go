package service

import (
	"context"
	"encoding/json"
	"errors"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/storage"
)

type syntheticStockMetadataPass struct {
	marker      string
	enabled     bool
	prepareErr  error
	eligibleFn  func(meta library.ItemMetadata, now time.Time) bool
	applyFn     func(ctx context.Context, b *Backend, meta *library.ItemMetadata, itemCtx stockMetadataHealItemContext) stockMetadataHealApplyResult
	finalizeFn  func(ctx context.Context, b *Backend) stockMetadataHealOutcome
	prepareFn   func(ctx context.Context, b *Backend) error
	enabledHits atomic.Int32
	prepareHits atomic.Int32
	eligHits    atomic.Int32
	applyHits   atomic.Int32
	finalHits   atomic.Int32
}

func (p *syntheticStockMetadataPass) Marker() string { return p.marker }

func (p *syntheticStockMetadataPass) Enabled(b *Backend) bool {
	p.enabledHits.Add(1)
	return p.enabled
}

func (p *syntheticStockMetadataPass) Prepare(ctx context.Context, b *Backend) error {
	p.prepareHits.Add(1)
	if p.prepareFn != nil {
		return p.prepareFn(ctx, b)
	}
	return p.prepareErr
}

func (p *syntheticStockMetadataPass) Eligible(meta library.ItemMetadata, now time.Time) bool {
	p.eligHits.Add(1)
	if p.eligibleFn != nil {
		return p.eligibleFn(meta, now)
	}
	return false
}

func (p *syntheticStockMetadataPass) Apply(
	ctx context.Context,
	b *Backend,
	meta *library.ItemMetadata,
	itemCtx stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	p.applyHits.Add(1)
	if p.applyFn != nil {
		return p.applyFn(ctx, b, meta, itemCtx)
	}
	return stockMetadataHealApplyResult{}
}

func (p *syntheticStockMetadataPass) Finalize(ctx context.Context, b *Backend) stockMetadataHealOutcome {
	p.finalHits.Add(1)
	if p.finalizeFn != nil {
		return p.finalizeFn(ctx, b)
	}
	return stockMetadataHealOutcome{MarkDone: true}
}

func newIdleSelfHealTestBackend(t *testing.T, clockTime time.Time) (*Backend, string, string) {
	t.Helper()
	loc, _ := newSelfHealTestLocations(t)
	// Pre-seed all default markers so initial startup finishes immediately and
	// leaves the backend clean for focused registry runner tests.
	preMarkers := selfHealFile{
		Version: selfHealSchemaVersion,
		Markers: map[string]SelfHealMarkerRecord{
			selfHealMarkerSwapV1:                               {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerHashMismatchLocalModifiedV1:          {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerMediaIDOfflineBackfillV2:             {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerBiliVideoTextHistoryBackfillV1:       {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerStockQualityRecheckSeedV1:            {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerStockBiliProbedRecheckSeedV1:         {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerStockDyWbRetryRecheckSeedV1:          {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerWeiboBlockedCardCoverV1:              {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerDouyinStory25BackfillV1:              {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerWeiboVideoValidationBackfillV1:       {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1: {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerMP4ElstDurationBackfillV1:            {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerVideoQualityMetadataBackfillV1:       {CompletedAt: clockTime.Add(-24 * time.Hour).Format(time.RFC3339)},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(loc.DataDir, selfHealFileName), preMarkers, 0o600); err != nil {
		t.Fatalf("seed self-heal.json: %v", err)
	}
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: clockTime},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}
	return b, loc.DataDir, loc.DefaultCacheDir
}

func TestDefaultStockMetadataHealPassesRegistryValid(t *testing.T) {
	t.Parallel()
	passes1 := defaultStockMetadataHealPasses()
	passes2 := defaultStockMetadataHealPasses()
	wantMarkers := []string{
		selfHealMarkerMediaIDOfflineBackfillV2,
		selfHealMarkerBiliVideoTextHistoryBackfillV1,
		selfHealMarkerStockQualityRecheckSeedV1,
		selfHealMarkerStockBiliProbedRecheckSeedV1,
		selfHealMarkerStockDyWbRetryRecheckSeedV1,
		selfHealMarkerWeiboBlockedCardCoverV1,
		selfHealMarkerDouyinStory25BackfillV1,
		selfHealMarkerWeiboVideoValidationBackfillV1,
		selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1,
		selfHealMarkerMP4ElstDurationBackfillV1,
		selfHealMarkerVideoQualityMetadataBackfillV1,
	}
	if len(passes1) != len(wantMarkers) {
		t.Fatalf("defaultStockMetadataHealPasses len = %d, want %d", len(passes1), len(wantMarkers))
	}
	seen := make(map[string]bool, len(passes1))
	for i, p := range passes1 {
		if p == nil {
			t.Fatalf("pass[%d] is nil", i)
		}
		m := p.Marker()
		if m != wantMarkers[i] {
			t.Fatalf("pass[%d].Marker() = %q, want %q", i, m, wantMarkers[i])
		}
		if !selfHealSourcePattern.MatchString(m) {
			t.Fatalf("marker %q violates self-heal.json v1 marker pattern", m)
		}
		if seen[m] {
			t.Fatalf("duplicate marker %q in defaultStockMetadataHealPasses", m)
		}
		seen[m] = true
		if passes1[i] == passes2[i] {
			t.Fatalf("defaultStockMetadataHealPasses[%d] returned shared pointer across calls", i)
		}
	}
}

func TestStockMetadataHealRunnerCoalescesMultiplePassesSingleReadAndSave(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	b, dataDir, cacheDir := newIdleSelfHealTestBackend(t, now)

	img := makeSelfHealJPEG(t, 48, 36, color.RGBA{R: 70, G: 130, B: 210, A: 255})
	imgSHA := sha256HexSelfHealTest(img)

	saveDyn := func(id, title string) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, "bilibili", "901", "dynamics", id)
		writeTestBytes(t, filepath.Join(dir, "images", "01.jpg"), img)
		saved, err := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "dynamic", ID: id, Status: "complete",
			Title: title, PubTs: now.Add(-48 * time.Hour).Unix(), CachedAt: now.Add(-24 * time.Hour).Format(time.RFC3339),
			Author: library.ItemAuthor{Mid: 901, UID: "901", Name: "RegistryCreator"},
			Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: imgSHA, Width: 48, Height: 36}},
		})
		if err != nil {
			t.Fatalf("SaveItem(%s): %v", id, err)
		}
		return saved
	}

	itemBoth := saveDyn("990101", "Both Passes Eligible")
	itemReadOnly := saveDyn("990102", "ReadOnly Pass Only")
	itemUntouched := saveDyn("990103", "Untouched Item")

	// Inject a legacy raw Media[].Source into itemBoth's disk item.json to verify
	// the single disk read extracts RawMediaSources once and shares it with all passes.
	manifestPath := filepath.Join(itemBoth.ItemDir, "item.json")
	rawBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawBytes, &doc); err != nil {
		t.Fatal(err)
	}
	if mediaList, ok := doc["media"].([]any); ok && len(mediaList) > 0 {
		mObj, _ := mediaList[0].(map[string]any)
		mObj["source"] = "https://example.invalid/legacy-media-token"
	}
	patched, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeTestBytes(t, manifestPath, patched)

	// Also seed a live item and deliberately include it in the slice passed to
	// runStockMetadataHealPassesWithObserver to prove the runner enforces the
	// non-live invariant itself.
	liveDir := filepath.Join(cacheDir, "bilibili", "901", "lives", "901-1700990100")
	mp4 := makeSelfHealMP4(t, 30)
	writeTestBytes(t, filepath.Join(liveDir, "part-001.mp4"), mp4)
	itemLive, err := b.lib.SaveItem(liveDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "live", ID: "901-1700990100", Status: "complete",
		Title: "Live Item Must Be Skipped", PubTs: now.Add(-48 * time.Hour).Unix(),
		Author: library.ItemAuthor{Mid: 901, UID: "901", Name: "RegistryCreator"},
		Media:  []library.MediaFile{{Role: "video", Path: "part-001.mp4", Bytes: int64(len(mp4)), SHA256: sha256HexSelfHealTest(mp4)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu             sync.Mutex
		lockCounts     = make(map[string]int)
		diskReadCounts = make(map[string]int)
		saveCounts     = make(map[string]int)
		seenRawSources = make(map[string]string)
		committedA     int
		committedB     int
		committedC     []string
		liveSeenByPass bool
	)

	passA := &syntheticStockMetadataPass{
		marker:  "test_coalesce_mut_a_v1",
		enabled: true,
		eligibleFn: func(meta library.ItemMetadata, _ time.Time) bool {
			if meta.ItemKey == itemLive.ItemKey {
				liveSeenByPass = true
			}
			return meta.ItemKey == itemBoth.ItemKey
		},
		applyFn: func(_ context.Context, _ *Backend, meta *library.ItemMetadata, itemCtx stockMetadataHealItemContext) stockMetadataHealApplyResult {
			mu.Lock()
			seenRawSources["A"] = itemCtx.RawMediaSources["images/01.jpg"]
			mu.Unlock()
			meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
				At: itemCtx.NowRFC3339, Action: "test_pass_a", Reason: "pass A",
			})
			return stockMetadataHealApplyResult{
				Changed: true,
				OnCommitted: func(context.Context, *Backend, library.ItemMetadata) {
					committedA++
				},
			}
		},
		finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
			return stockMetadataHealOutcome{
				MarkerStats: map[string]int{"mutated": committedA},
				MarkDone:    true,
				SummaryLog:  "self-heal test_coalesce_mut_a_v1 summary: mutated=1",
			}
		},
	}

	passB := &syntheticStockMetadataPass{
		marker:  "test_coalesce_mut_b_v1",
		enabled: true,
		eligibleFn: func(meta library.ItemMetadata, _ time.Time) bool {
			if meta.ItemKey == itemLive.ItemKey {
				liveSeenByPass = true
			}
			return meta.ItemKey == itemBoth.ItemKey
		},
		applyFn: func(_ context.Context, _ *Backend, meta *library.ItemMetadata, itemCtx stockMetadataHealItemContext) stockMetadataHealApplyResult {
			mu.Lock()
			seenRawSources["B"] = itemCtx.RawMediaSources["images/01.jpg"]
			mu.Unlock()
			meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
				At: itemCtx.NowRFC3339, Action: "test_pass_b", Reason: "pass B",
			})
			return stockMetadataHealApplyResult{
				Changed: true,
				OnCommitted: func(context.Context, *Backend, library.ItemMetadata) {
					committedB++
				},
			}
		},
		finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
			return stockMetadataHealOutcome{
				MarkerStats: map[string]int{"mutated": committedB},
				MarkDone:    true,
				SummaryLog:  "self-heal test_coalesce_mut_b_v1 summary: mutated=1",
			}
		},
	}

	passC := &syntheticStockMetadataPass{
		marker:  "test_coalesce_readonly_c_v1",
		enabled: true,
		eligibleFn: func(meta library.ItemMetadata, _ time.Time) bool {
			if meta.ItemKey == itemLive.ItemKey {
				liveSeenByPass = true
			}
			return meta.ItemKey == itemBoth.ItemKey || meta.ItemKey == itemReadOnly.ItemKey
		},
		applyFn: func(_ context.Context, _ *Backend, _ *library.ItemMetadata, _ stockMetadataHealItemContext) stockMetadataHealApplyResult {
			return stockMetadataHealApplyResult{
				Changed: false,
				OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
					committedC = append(committedC, saved.ItemKey)
				},
			}
		},
		finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
			return stockMetadataHealOutcome{
				MarkerStats: map[string]int{"observed": len(committedC)},
				MarkDone:    true,
				SummaryLog:  "self-heal test_coalesce_readonly_c_v1 summary: observed=2",
			}
		},
	}

	observer := &stockMetadataHealObserver{
		onLock: func(itemKey string) {
			mu.Lock()
			lockCounts[itemKey]++
			mu.Unlock()
		},
		onDiskRead: func(itemKey string) {
			mu.Lock()
			diskReadCounts[itemKey]++
			mu.Unlock()
		},
		onSave: func(itemKey string, _ error) {
			mu.Lock()
			saveCounts[itemKey]++
			mu.Unlock()
		},
	}

	seqBefore := b.lib.MutationSeq()
	ok := b.runStockMetadataHealPassesWithObserver(
		context.Background(),
		[]library.ItemMetadata{itemBoth, itemReadOnly, itemUntouched, itemLive},
		now,
		[]stockMetadataHealPass{passA, passB, passC},
		observer,
	)
	seqAfter := b.lib.MutationSeq()
	if !ok {
		t.Fatal("runStockMetadataHealPassesWithObserver returned false, want true")
	}
	if liveSeenByPass {
		t.Fatal("live item must never be passed to stockMetadataHealPass.Eligible/Apply")
	}

	// Prove single-pass coalescing: 1 lock + 1 disk read + 1 SaveItemMetadataOnly for itemBoth!
	if lockCounts[itemBoth.ItemKey] != 1 || diskReadCounts[itemBoth.ItemKey] != 1 || saveCounts[itemBoth.ItemKey] != 1 {
		t.Fatalf("itemBoth counts = lock:%d read:%d save:%d, want 1/1/1",
			lockCounts[itemBoth.ItemKey], diskReadCounts[itemBoth.ItemKey], saveCounts[itemBoth.ItemKey])
	}
	// Prove read-only item gets 1 lock + 1 disk read + 0 saves.
	if lockCounts[itemReadOnly.ItemKey] != 1 || diskReadCounts[itemReadOnly.ItemKey] != 1 || saveCounts[itemReadOnly.ItemKey] != 0 {
		t.Fatalf("itemReadOnly counts = lock:%d read:%d save:%d, want 1/1/0",
			lockCounts[itemReadOnly.ItemKey], diskReadCounts[itemReadOnly.ItemKey], saveCounts[itemReadOnly.ItemKey])
	}
	// Prove untouched & live items trigger zero locks, zero disk reads, zero saves.
	for _, key := range []string{itemUntouched.ItemKey, itemLive.ItemKey} {
		if lockCounts[key] != 0 || diskReadCounts[key] != 0 || saveCounts[key] != 0 {
			t.Fatalf("skipped item %s counts = lock:%d read:%d save:%d, want 0/0/0",
				key, lockCounts[key], diskReadCounts[key], saveCounts[key])
		}
	}
	// Cross-check with library.Store's real MutationSeq counter: exactly 1 save across all 4 items!
	if delta := seqAfter - seqBefore; delta != 1 {
		t.Fatalf("library MutationSeq delta = %d, want 1 (coalesced single SaveItemMetadataOnly)", delta)
	}
	// Both mutating passes received the shared raw Media[].Source extracted on the single disk read.
	if seenRawSources["A"] != "https://example.invalid/legacy-media-token" || seenRawSources["B"] != "https://example.invalid/legacy-media-token" {
		t.Fatalf("shared RawMediaSources mismatch: %+v", seenRawSources)
	}

	// Both mutations persisted together onto itemBoth!
	gotBoth, found, err := b.lib.GetItemMetaOnly(itemBoth.ItemKey)
	if err != nil || !found || len(gotBoth.RepairRecords) != 2 ||
		gotBoth.RepairRecords[0].Action != "test_pass_a" ||
		gotBoth.RepairRecords[1].Action != "test_pass_b" {
		t.Fatalf("coalesced mutations on itemBoth missing: found=%v err=%v recs=%+v", found, err, gotBoth.RepairRecords)
	}
	if committedA != 1 || committedB != 1 || len(committedC) != 2 {
		t.Fatalf("commit counts = A:%d B:%d C:%v, want 1/1/len2", committedA, committedB, committedC)
	}

	// All 3 markers persisted in self-heal.json v1.
	rawSH, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		t.Fatal(err)
	}
	var shDoc selfHealFile
	if err := json.Unmarshal(rawSH, &shDoc); err != nil {
		t.Fatal(err)
	}
	if shDoc.Version != selfHealSchemaVersion {
		t.Fatalf("self-heal.json version = %d, want %d", shDoc.Version, selfHealSchemaVersion)
	}
	if rec, exists := shDoc.Markers["test_coalesce_mut_a_v1"]; !exists || rec.Stats["mutated"] != 1 {
		t.Fatalf("missing/wrong marker A: exists=%v rec=%+v", exists, rec)
	}
	if rec, exists := shDoc.Markers["test_coalesce_mut_b_v1"]; !exists || rec.Stats["mutated"] != 1 {
		t.Fatalf("missing/wrong marker B: exists=%v rec=%+v", exists, rec)
	}
	if rec, exists := shDoc.Markers["test_coalesce_readonly_c_v1"]; !exists || rec.Stats["observed"] != 2 {
		t.Fatalf("missing/wrong marker C: exists=%v rec=%+v", exists, rec)
	}
}

func TestStockMetadataHealRunnerCancelNeverMarksCompletion(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	b, _, cacheDir := newIdleSelfHealTestBackend(t, now)

	img := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 150, G: 60, B: 60, A: 255})
	imgSHA := sha256HexSelfHealTest(img)
	seedItem := func(id string) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, "bilibili", "902", "dynamics", id)
		writeTestBytes(t, filepath.Join(dir, "images", "01.jpg"), img)
		saved, err := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "dynamic", ID: id, Status: "complete",
			Title: "Cancel Item " + id, PubTs: now.Add(-24 * time.Hour).Unix(),
			Author: library.ItemAuthor{Mid: 902, UID: "902", Name: "CancelCreator"},
			Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: imgSHA, Width: 32, Height: 32}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	item1 := seedItem("990201")
	item2 := seedItem("990202")

	t.Run("cancel_during_prepare", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p := &syntheticStockMetadataPass{
			marker:  "test_cancel_prepare_v1",
			enabled: true,
			prepareFn: func(context.Context, *Backend) error {
				cancel()
				return context.Canceled
			},
			eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
		}
		if ok := b.runStockMetadataHealPasses(ctx, []library.ItemMetadata{item1}, now, []stockMetadataHealPass{p}); ok {
			t.Fatal("expected false on cancel during Prepare")
		}
		if p.applyHits.Load() != 0 || p.finalHits.Load() != 0 || b.selfHeal.hasMarker(p.marker) {
			t.Fatalf("cancel during Prepare leaked execution/marker: apply=%d final=%d marker=%v",
				p.applyHits.Load(), p.finalHits.Load(), b.selfHeal.hasMarker(p.marker))
		}
	})

	t.Run("cancel_mid_scan_in_apply", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p := &syntheticStockMetadataPass{
			marker:     "test_cancel_apply_v1",
			enabled:    true,
			eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
			applyFn: func(_ context.Context, _ *Backend, meta *library.ItemMetadata, _ stockMetadataHealItemContext) stockMetadataHealApplyResult {
				if meta.ItemKey == item2.ItemKey {
					cancel()
				}
				return stockMetadataHealApplyResult{Changed: false}
			},
		}
		if ok := b.runStockMetadataHealPasses(ctx, []library.ItemMetadata{item1, item2}, now, []stockMetadataHealPass{p}); ok {
			t.Fatal("expected false on cancel during Apply")
		}
		if p.finalHits.Load() != 0 || b.selfHeal.hasMarker(p.marker) {
			t.Fatalf("cancel during Apply stamped marker or ran Finalize: final=%d marker=%v",
				p.finalHits.Load(), b.selfHeal.hasMarker(p.marker))
		}
	})

	t.Run("cancel_while_waiting_on_dl_lock_item", func(t *testing.T) {
		unlock, err := b.dl.LockItem(context.Background(), item1.ItemKey)
		if err != nil {
			t.Fatalf("LockItem: %v", err)
		}
		defer unlock()

		ctx, cancel := context.WithCancel(context.Background())
		p := &syntheticStockMetadataPass{
			marker:     "test_cancel_lock_wait_v1",
			enabled:    true,
			eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
		}
		doneCh := make(chan bool, 1)
		go func() {
			doneCh <- b.runStockMetadataHealPasses(ctx, []library.ItemMetadata{item1}, now, []stockMetadataHealPass{p})
		}()
		cancel()
		select {
		case ok := <-doneCh:
			if ok {
				t.Fatal("expected false when cancelled while waiting on dl.LockItem")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("runStockMetadataHealPasses hung on dl.LockItem despite ctx cancellation")
		}
		if p.finalHits.Load() != 0 || b.selfHeal.hasMarker(p.marker) {
			t.Fatalf("cancel on lock wait ran Finalize or stamped marker: final=%d marker=%v",
				p.finalHits.Load(), b.selfHeal.hasMarker(p.marker))
		}
	})

	t.Run("cancel_during_finalize", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p1 := &syntheticStockMetadataPass{
			marker:     "test_cancel_final1_v1",
			enabled:    true,
			eligibleFn: func(library.ItemMetadata, time.Time) bool { return false },
			finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
				cancel()
				return stockMetadataHealOutcome{MarkDone: true}
			},
		}
		p2 := &syntheticStockMetadataPass{
			marker:     "test_cancel_final2_v1",
			enabled:    true,
			eligibleFn: func(library.ItemMetadata, time.Time) bool { return false },
		}
		if ok := b.runStockMetadataHealPasses(ctx, []library.ItemMetadata{item1}, now, []stockMetadataHealPass{p1, p2}); ok {
			t.Fatal("expected false on cancel during Finalize")
		}
		if b.selfHeal.hasMarker(p1.marker) || b.selfHeal.hasMarker(p2.marker) || p2.finalHits.Load() != 0 {
			t.Fatalf("cancel during Finalize stamped marker prematurely: m1=%v m2=%v p2Final=%d",
				b.selfHeal.hasMarker(p1.marker), b.selfHeal.hasMarker(p2.marker), p2.finalHits.Load())
		}
	})
}

func TestStockMetadataHealRunnerSkipsDisabledCompletedAndFailedPreparePasses(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	b, _, cacheDir := newIdleSelfHealTestBackend(t, now)

	// Pre-mark one synthetic pass as already completed with custom stats.
	if err := b.selfHeal.markCompleted("test_already_done_v1", map[string]int{"kept": 7}); err != nil {
		t.Fatal(err)
	}
	prevDoneRec, ok := b.selfHeal.marker("test_already_done_v1")
	if !ok {
		t.Fatal("failed to read pre-seeded marker")
	}

	img := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 50, G: 180, B: 90, A: 255})
	dir := filepath.Join(cacheDir, "bilibili", "903", "dynamics", "990301")
	writeTestBytes(t, filepath.Join(dir, "images", "01.jpg"), img)
	item, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "990301", Status: "complete",
		Title: "Skip Matrix Item", PubTs: now.Add(-24 * time.Hour).Unix(),
		Author: library.ItemAuthor{Mid: 903, UID: "903", Name: "SkipCreator"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img)), SHA256: sha256HexSelfHealTest(img), Width: 32, Height: 32}},
	})
	if err != nil {
		t.Fatal(err)
	}

	passAlreadyDone := &syntheticStockMetadataPass{
		marker:     "test_already_done_v1",
		enabled:    true,
		eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
	}
	passDisabled := &syntheticStockMetadataPass{
		marker:     "test_disabled_v1",
		enabled:    false,
		eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
	}
	passPrepareErr := &syntheticStockMetadataPass{
		marker:     "test_prepare_err_v1",
		enabled:    true,
		prepareErr: errors.New("offline index unavailable"),
		eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
	}
	passNotMarkDone := &syntheticStockMetadataPass{
		marker:     "test_not_mark_done_v1",
		enabled:    true,
		eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
		finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
			return stockMetadataHealOutcome{
				MarkDone:   false,
				SummaryLog: "self-heal test_not_mark_done_v1 summary: deferred=1",
			}
		},
	}
	passActiveOK := &syntheticStockMetadataPass{
		marker:     "test_active_ok_v1",
		enabled:    true,
		eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
		finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
			return stockMetadataHealOutcome{
				MarkerStats: map[string]int{"seen": 1},
				MarkDone:    true,
				SummaryLog:  "self-heal test_active_ok_v1 summary: seen=1",
			}
		},
	}

	if ok := b.runStockMetadataHealPasses(
		context.Background(),
		[]library.ItemMetadata{item},
		now,
		[]stockMetadataHealPass{passAlreadyDone, passDisabled, passPrepareErr, passNotMarkDone, passActiveOK},
	); !ok {
		t.Fatal("runStockMetadataHealPasses returned false, want true")
	}

	// Already-completed pass skipped completely; prior marker record untouched.
	if passAlreadyDone.enabledHits.Load() != 0 || passAlreadyDone.prepareHits.Load() != 0 || passAlreadyDone.applyHits.Load() != 0 || passAlreadyDone.finalHits.Load() != 0 {
		t.Fatalf("already-completed pass was invoked: enabled=%d prepare=%d apply=%d final=%d",
			passAlreadyDone.enabledHits.Load(), passAlreadyDone.prepareHits.Load(), passAlreadyDone.applyHits.Load(), passAlreadyDone.finalHits.Load())
	}
	gotDoneRec, _ := b.selfHeal.marker("test_already_done_v1")
	if gotDoneRec.CompletedAt != prevDoneRec.CompletedAt || gotDoneRec.Stats["kept"] != 7 {
		t.Fatalf("existing marker overwritten: got=%+v want=%+v", gotDoneRec, prevDoneRec)
	}

	// Disabled pass skipped before Prepare and never marked.
	if passDisabled.enabledHits.Load() != 1 || passDisabled.prepareHits.Load() != 0 || passDisabled.applyHits.Load() != 0 || passDisabled.finalHits.Load() != 0 || b.selfHeal.hasMarker(passDisabled.marker) {
		t.Fatalf("disabled pass violated contract: enabled=%d prepare=%d apply=%d final=%d marker=%v",
			passDisabled.enabledHits.Load(), passDisabled.prepareHits.Load(), passDisabled.applyHits.Load(), passDisabled.finalHits.Load(), b.selfHeal.hasMarker(passDisabled.marker))
	}

	// Failed Prepare skipped before Eligible/Apply/Finalize and never marked.
	if passPrepareErr.prepareHits.Load() != 1 || passPrepareErr.eligHits.Load() != 0 || passPrepareErr.applyHits.Load() != 0 || passPrepareErr.finalHits.Load() != 0 || b.selfHeal.hasMarker(passPrepareErr.marker) {
		t.Fatalf("failed-Prepare pass violated contract: prepare=%d elig=%d apply=%d final=%d marker=%v",
			passPrepareErr.prepareHits.Load(), passPrepareErr.eligHits.Load(), passPrepareErr.applyHits.Load(), passPrepareErr.finalHits.Load(), b.selfHeal.hasMarker(passPrepareErr.marker))
	}

	// Finalize with MarkDone=false ran and logged, but did NOT write completion marker.
	if passNotMarkDone.applyHits.Load() != 1 || passNotMarkDone.finalHits.Load() != 1 || b.selfHeal.hasMarker(passNotMarkDone.marker) {
		t.Fatalf("MarkDone=false pass violated contract: apply=%d final=%d marker=%v",
			passNotMarkDone.applyHits.Load(), passNotMarkDone.finalHits.Load(), b.selfHeal.hasMarker(passNotMarkDone.marker))
	}

	// Sibling active pass completed and persisted its marker cleanly.
	if rec, exists := b.selfHeal.marker(passActiveOK.marker); !exists || rec.Stats["seen"] != 1 {
		t.Fatalf("active sibling pass marker missing/wrong: exists=%v rec=%+v", exists, rec)
	}
}

func TestStockMetadataHealRunnerSaveFailureIsolatesMutatingAndReadOnlyPasses(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	b, _, cacheDir := newIdleSelfHealTestBackend(t, now)

	// Point ItemDir at a regular file so SaveItemMetadataOnly deterministically
	// fails on all OSes without touching permissions.
	blockerFile := filepath.Join(cacheDir, "not-a-directory-blocker")
	writeTestBytes(t, blockerFile, []byte("blocker"))
	unwritableItem := library.ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "dynamic",
		ID:      "990401",
		RawID:   "990401",
		ItemKey: "bilibili:dynamic:990401",
		ItemDir: blockerFile,
		Status:  "complete",
		Title:   "Unwritable Dir Item",
	}

	var mutCommitted, mutSaveFailed int
	var roCommitted, roSaveFailed int

	mutPass := &syntheticStockMetadataPass{
		marker:     "test_save_fail_mut_v1",
		enabled:    true,
		eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
		applyFn: func(_ context.Context, _ *Backend, meta *library.ItemMetadata, _ stockMetadataHealItemContext) stockMetadataHealApplyResult {
			meta.Title = "Mutated Title"
			return stockMetadataHealApplyResult{
				Changed: true,
				OnCommitted: func(context.Context, *Backend, library.ItemMetadata) {
					mutCommitted++
				},
				OnSaveFailed: func(context.Context, *Backend) {
					mutSaveFailed++
				},
			}
		},
		finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
			return stockMetadataHealOutcome{
				MarkerStats: map[string]int{"saveFailed": mutSaveFailed},
				MarkDone:    true,
				SummaryLog:  "self-heal test_save_fail_mut_v1 summary: saveFailed=1",
				Warn:        mutSaveFailed > 0,
			}
		},
	}

	roPass := &syntheticStockMetadataPass{
		marker:     "test_save_fail_ro_v1",
		enabled:    true,
		eligibleFn: func(library.ItemMetadata, time.Time) bool { return true },
		applyFn: func(_ context.Context, _ *Backend, _ *library.ItemMetadata, _ stockMetadataHealItemContext) stockMetadataHealApplyResult {
			return stockMetadataHealApplyResult{
				Changed: false,
				OnCommitted: func(_ context.Context, _ *Backend, snap library.ItemMetadata) {
					if snap.Title != "Unwritable Dir Item" {
						t.Errorf("read-only pass saw unsaved mutated title %q instead of disk snapshot", snap.Title)
					}
					roCommitted++
				},
				OnSaveFailed: func(context.Context, *Backend) {
					roSaveFailed++
				},
			}
		},
		finalizeFn: func(context.Context, *Backend) stockMetadataHealOutcome {
			return stockMetadataHealOutcome{
				MarkerStats: map[string]int{"observed": roCommitted},
				MarkDone:    true,
			}
		},
	}

	var saveErrObserved error
	ok := b.runStockMetadataHealPassesWithObserver(
		context.Background(),
		[]library.ItemMetadata{unwritableItem},
		now,
		[]stockMetadataHealPass{mutPass, roPass},
		&stockMetadataHealObserver{
			onSave: func(_ string, err error) {
				saveErrObserved = err
			},
		},
	)
	if !ok {
		t.Fatal("per-item save error must not abort runner")
	}
	if saveErrObserved == nil {
		t.Fatal("expected SaveItemMetadataOnly error for file-backed ItemDir")
	}
	if mutCommitted != 0 || mutSaveFailed != 1 {
		t.Fatalf("mutating pass callbacks = committed:%d saveFailed:%d, want 0/1", mutCommitted, mutSaveFailed)
	}
	if roCommitted != 1 || roSaveFailed != 0 {
		t.Fatalf("read-only pass callbacks = committed:%d saveFailed:%d, want 1/0", roCommitted, roSaveFailed)
	}
	if rec, exists := b.selfHeal.marker(mutPass.marker); !exists || rec.Stats["saveFailed"] != 1 {
		t.Fatalf("mutPass marker = (%v, %+v), want saveFailed=1", exists, rec)
	}
}

func TestStockMetadataHealRunnerRealPassesCoalesceAndNewBackendNonBlocking(t *testing.T) {
	// Not parallel because setSelfHealMetaItemHookForTest uses a package-level hook.
	loc, _ := newSelfHealTestLocations(t)
	dataDir := loc.DataDir
	cacheDir := loc.DefaultCacheDir

	now := time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)
	pubAt := now.Add(-5 * 24 * time.Hour)

	// Mark only Phase 2B hash passes completed so all 6 Phase 2A stock metadata
	// passes run in a single background scan on startup.
	preMarkers := selfHealFile{
		Version: selfHealSchemaVersion,
		Markers: map[string]SelfHealMarkerRecord{
			selfHealMarkerSwapV1:                      {CompletedAt: now.Add(-24 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerHashMismatchLocalModifiedV1: {CompletedAt: now.Add(-24 * time.Hour).Format(time.RFC3339)},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(dataDir, selfHealFileName), preMarkers, 0o600); err != nil {
		t.Fatal(err)
	}

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Seed ONE Bilibili video eligible for THREE real passes simultaneously:
	//   1) bili_video_text_history_backfill_v1 (mutating: feed_items has original V1 title)
	//   2) stock_bili_probed_recheck_seed_v1 (mutating: stale pre-72h Gate C cooldown + enqueue)
	//   3) stock_quality_recheck_seed_v1 (read-only: cached within 72h of publish + enqueue)
	mp4 := makeSelfHealMP4(t, 45)
	mp4SHA := sha256HexSelfHealTest(mp4)
	itemDir := filepath.Join(cacheDir, "bilibili", "90510", "videos", "BV1RegCoalesce1")
	writeTestBytes(t, filepath.Join(itemDir, "P01.mp4"), mp4)
	initialMeta := library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1RegCoalesce1", RawID: "BV1RegCoalesce1",
		Status: "complete", Title: "原始首版标题", Desc: "原始简介", PubTs: pubAt.Unix(), Duration: 2, RemotePartCount: 1,
		CachedAt:                 pubAt.Add(1 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion:     library.BilibiliVideoStandardVersion,
		RecheckedAt:              pubAt.Add(2 * time.Hour).Format(time.RFC3339),
		UpgradeCheckedAt:         pubAt.Add(2 * time.Hour).Format(time.RFC3339),
		RecheckedStandardVersion: library.BilibiliVideoStandardVersion,
		Author:                   library.ItemAuthor{Site: "bilibili", Mid: 90510, UID: "90510", Name: "CoalesceUP"},
		Parts: []library.VideoPartRecord{{
			CID: 905101, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4)), SHA256: mp4SHA}},
	}
	saved, err := libStore.SaveItem(itemDir, initialMeta)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	// Overwrite current title so feed_items retains "原始首版标题".
	saved.Title = "覆盖后的当前标题"
	if saved, err = libStore.SaveItem(itemDir, saved); err != nil {
		db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	t.Cleanup(release)

	var metaItemVisits atomic.Int32
	restoreHook := setSelfHealMetaItemHookForTest(func(ctx context.Context, itemKey string) error {
		if itemKey == saved.ItemKey {
			metaItemVisits.Add(1)
		}
		enterOnce.Do(func() { close(enteredCh) })
		select {
		case <-releaseCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	defer restoreHook()

	start := time.Now()
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: now},
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() {
		release()
		_ = b.Close()
	}()

	// Invariant: NewBackend() MUST NOT block on Phase 2A stock metadata heals!
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("NewBackend blocked for %v while Phase 2A metadata heal was gated", elapsed)
	}
	select {
	case <-enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase 2A metadata pass did not start in background")
	}

	// While Phase 2A is still gated, zero Phase 2A markers may be stamped yet.
	if b.selfHeal.hasMarker(selfHealMarkerBiliVideoTextHistoryBackfillV1) ||
		b.selfHeal.hasMarker(selfHealMarkerStockBiliProbedRecheckSeedV1) ||
		b.selfHeal.hasMarker(selfHealMarkerStockQualityRecheckSeedV1) {
		t.Fatal("Phase 2A markers stamped prematurely before scan finished")
	}

	release()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	// The item was visited ONCE in the single background scan even though 3 real passes matched it!
	if visits := metaItemVisits.Load(); visits != 1 {
		t.Fatalf("expected 1 single-pass visit for %s across 3 matching passes, got %d", saved.ItemKey, visits)
	}

	// Both real mutations (TextHistory backfill + Gate C cooldown release) persisted together!
	got, ok, err := b.lib.GetItemMetaOnly(saved.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItemMetaOnly: ok=%v err=%v", ok, err)
	}
	if len(got.TextHistory) != 1 || got.TextHistory[0].Title != "原始首版标题" {
		t.Fatalf("TextHistory backfill not applied: %+v", got.TextHistory)
	}
	if got.RecheckedAt != "" || got.UpgradeCheckedAt != "" || got.RecheckedStandardVersion != 0 {
		t.Fatalf("Gate C cooldown not cleared: rec=%q upg=%q std=%d",
			got.RecheckedAt, got.UpgradeCheckedAt, got.RecheckedStandardVersion)
	}

	// All 7 Phase 2A markers stamped with accurate counts.
	for _, m := range []string{
		selfHealMarkerMediaIDOfflineBackfillV2,
		selfHealMarkerBiliVideoTextHistoryBackfillV1,
		selfHealMarkerStockQualityRecheckSeedV1,
		selfHealMarkerStockBiliProbedRecheckSeedV1,
		selfHealMarkerStockDyWbRetryRecheckSeedV1,
		selfHealMarkerWeiboBlockedCardCoverV1,
		selfHealMarkerDouyinStory25BackfillV1,
		selfHealMarkerWeiboVideoValidationBackfillV1,
		selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1,
		selfHealMarkerMP4ElstDurationBackfillV1,
		selfHealMarkerVideoQualityMetadataBackfillV1,
	} {
		if !b.selfHeal.hasMarker(m) {
			t.Fatalf("missing expected Phase 2A marker %q", m)
		}
	}
	if rec, _ := b.selfHeal.marker(selfHealMarkerBiliVideoTextHistoryBackfillV1); rec.Stats["backfilled"] != 1 {
		t.Fatalf("unexpected bili text history stats: %+v", rec.Stats)
	}
	if rec, _ := b.selfHeal.marker(selfHealMarkerStockBiliProbedRecheckSeedV1); rec.Stats["total"] != 1 || rec.Stats["releasedGateC"] != 1 {
		t.Fatalf("unexpected bili probed recheck stats: %+v", rec.Stats)
	}
	if rec, _ := b.selfHeal.marker(selfHealMarkerStockQualityRecheckSeedV1); rec.Stats["total"] != 1 || rec.Stats["bilibili"] != 1 {
		t.Fatalf("unexpected stock quality recheck stats: %+v", rec.Stats)
	}

	// Verify trace.log contains sanitized summaries and zero leaked paths/BVIDs.
	rawLog, err := os.ReadFile(filepath.Join(loc.LogsDir, "trace.log"))
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	logStr := string(rawLog)
	for _, want := range []string{
		"self-heal bili_video_text_history_backfill_v1 summary: backfilled=1 fromFeed=1 fromHistory=0",
		"self-heal stock_bili_probed_recheck_seed_v1 summary: total=1 releasedGateC=1",
		"self-heal stock_quality_recheck_seed_v1 summary: total=1 bilibili=1 douyin=0 weibo=0 x=0",
	} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("trace.log missing %q:\n%s", want, logStr)
		}
	}
	if strings.Contains(logStr, "BV1RegCoalesce1") || strings.Contains(logStr, cacheDir) {
		t.Fatalf("trace.log leaked BVID or path:\n%s", logStr)
	}
}
