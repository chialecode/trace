package live

import (
	"context"
	"net/http"
	"testing"

	"github.com/chialecode/trace/internal/site"
)

func TestLiveManagerAcquireIdleBarrierBlocksStartsAndRecovery(t *testing.T) {
	t.Parallel()
	mgr, _, _, _, _ := setupLiveTestHarness(t, http.NewServeMux())

	// 1. Busy start slot rejects AcquireIdleBarrier cleanly.
	releaseSlot, err := mgr.acquireStartSlot(context.Background(), site.Bilibili, "bili:room:10001")
	if err != nil {
		t.Fatalf("acquireStartSlot: %v", err)
	}
	if _, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindBadRequest) {
		releaseSlot()
		t.Fatalf("AcquireIdleBarrier while start slot busy err = %v, want ErrKindBadRequest", err)
	}
	releaseSlot()

	// 2. Active recovery dir rejects AcquireIdleBarrier cleanly.
	releaseRec, ok := mgr.acquireRecoverDir("synthetic/item-dir")
	if !ok {
		t.Fatal("acquireRecoverDir unexpectedly failed while idle")
	}
	if _, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindBadRequest) {
		releaseRec()
		t.Fatalf("AcquireIdleBarrier while recovering err = %v, want ErrKindBadRequest", err)
	}
	releaseRec()

	// 3. While idle, AcquireIdleBarrier succeeds, rejects double-acquire,
	//    blocks new start slots and new recovery dirs, and keeps read queries non-blocking.
	releaseBarrier, err := mgr.AcquireIdleBarrier()
	if err != nil {
		t.Fatalf("AcquireIdleBarrier when idle: %v", err)
	}
	defer releaseBarrier()

	if _, err := mgr.AcquireIdleBarrier(); !site.IsKind(err, site.ErrKindConflict) {
		t.Fatalf("second AcquireIdleBarrier err = %v, want ErrKindConflict", err)
	}
	if _, err := mgr.acquireStartSlot(context.Background(), site.Bilibili, "bili:room:10002"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("acquireStartSlot during barrier err = %v, want ErrKindBadRequest", err)
	}
	if _, err := mgr.acquireStartSlot(context.Background(), site.Douyin, "douyin:uid:sec1"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("douyin acquireStartSlot during barrier err = %v, want ErrKindBadRequest", err)
	}
	if rel, ok := mgr.acquireRecoverDir("synthetic/item-dir-2"); ok {
		rel()
		t.Fatal("acquireRecoverDir succeeded while migration barrier was held")
	}
	if rooms := mgr.ListRooms(); len(rooms) != 0 {
		t.Fatalf("ListRooms during barrier = %d, want 0", len(rooms))
	}

	// 4. After releasing the barrier, starts and recovery work again.
	releaseBarrier()
	releaseSlot2, err := mgr.acquireStartSlot(context.Background(), site.Bilibili, "bili:room:10002")
	if err != nil {
		t.Fatalf("acquireStartSlot after barrier release: %v", err)
	}
	releaseSlot2()

	releaseRec2, ok := mgr.acquireRecoverDir("synthetic/item-dir-2")
	if !ok {
		t.Fatal("acquireRecoverDir failed after barrier release")
	}
	releaseRec2()
}
