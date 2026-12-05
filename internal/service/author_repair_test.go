package service

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/subscription"
)

func TestBackendRepairPlaceholderAuthorNamesAndStartupHook(t *testing.T) {
	h := newDualSiteTestHarness(t)
	if _, err := h.backend.ImportCookie(context.Background(), "SESSDATA=synth_s; bili_jct=synth_j; DedeUserID=778899", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	// Multi-account subscription: two Bilibili accounts under one group.
	if _, err := h.backend.CreateSubscription("合成创作者分组", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "610001", Name: "合成主账号", Face: "https://i0.hdslb.com/bfs/face/synth_610001.jpg"},
		{Site: "bilibili", UID: "610002", Name: "合成直播小号", Face: "https://i0.hdslb.com/bfs/face/synth_610002.jpg"},
	}, subscription.SubRules{}); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// Seed a completed Bilibili live recording with placeholder "UID 610002".
	compDir := filepath.Join(h.backend.LibraryStore().CacheDir(), "bilibili", "610002", "lives", "61020-1794050000")
	if err := os.MkdirAll(compDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(compDir, "part-001.mp4"), []byte("synth-live"), 0o600); err != nil {
		t.Fatal(err)
	}
	compSaved, err := h.backend.LibraryStore().SaveLiveItem(compDir, library.ItemMetadata{
		Version: 1, ID: "live:61020:1794050000", Site: "bilibili", Kind: "live", Status: "complete",
		Title: "占位符历史录像", PubTs: 1794050000,
		Author: library.ItemAuthor{Mid: 610002, Name: "UID 610002", Face: ""},
		Media:  []library.MediaFile{{Path: "part-001.mp4", Role: "live_segment", Bytes: int64(len("synth-live"))}},
		Live:   &library.LiveRecordingInfo{RoomID: 61020, LiveSince: 1794050000, StartedAt: "2026-12-01T10:00:00Z"},
	})
	if err != nil {
		t.Fatalf("seed completed live item: %v", err)
	}

	// Seed an active recording live item for 610002 that must NOT be rewritten on disk.
	recDir := filepath.Join(h.backend.LibraryStore().CacheDir(), "bilibili", "610002", "lives", "61020-1794053600")
	if err := os.MkdirAll(recDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recDir, "part-001.mp4"), []byte("synth-live"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.LibraryStore().SaveLiveItem(recDir, library.ItemMetadata{
		Version: 1, ID: "live:61020:1794053600", Site: "bilibili", Kind: "live", Status: "recording",
		Title: "录制中直播", PubTs: 1794053600,
		Author: library.ItemAuthor{Mid: 610002, Name: "UID 610002", Face: ""},
		Media:  []library.MediaFile{{Path: "part-001.mp4", Role: "live_segment", Bytes: int64(len("synth-live"))}},
		Live:   &library.LiveRecordingInfo{RoomID: 61020, LiveSince: 1794053600, StartedAt: "2026-12-01T11:00:00Z"},
	}); err != nil {
		t.Fatalf("seed recording live item: %v", err)
	}

	var repairEvents atomic.Int32
	unsub := h.backend.SubscribeEvents(func(ev Event) {
		if ev.Type == EventLibraryChanged && ev.Message == "author_repaired" {
			repairEvents.Add(1)
		}
	})
	defer unsub()

	repaired, err := h.backend.RepairPlaceholderAuthorNames()
	if err != nil {
		t.Fatalf("RepairPlaceholderAuthorNames: %v", err)
	}
	if repaired == 0 {
		t.Fatalf("expected repaired > 0, got 0")
	}
	if repairEvents.Load() != 1 {
		t.Fatalf("author_repaired event count = %d, want 1", repairEvents.Load())
	}

	// Verify completed item got 610002's own account name (not sibling 610001 or group name).
	afterComp, ok, err := h.backend.LibraryStore().GetItemMetaOnly(compSaved.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItemMetaOnly(comp): ok=%v err=%v", ok, err)
	}
	if afterComp.Author.Name != "合成直播小号" || afterComp.Author.Face != "https://i0.hdslb.com/bfs/face/synth_610002.jpg" {
		t.Fatalf("repaired comp author = (%q, %q), want (合成直播小号, synth_610002)", afterComp.Author.Name, afterComp.Author.Face)
	}
	feedPage, err := h.backend.LibraryStore().FeedPage(library.FeedPageRequest{Site: "bilibili", Kind: "live", Limit: 20})
	if err != nil {
		t.Fatalf("FeedPage: %v", err)
	}
	for _, fe := range feedPage.Items {
		if fe.FeedKey == compSaved.ItemKey && fe.AuthorName != "合成直播小号" {
			t.Fatalf("repaired feed row author = %q, want 合成直播小号", fe.AuthorName)
		}
	}

	// Verify active recording item.json on disk stayed untouched.
	rawRec, err := os.ReadFile(filepath.Join(recDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	diskRec, err := library.ParseItemMetadata(rawRec)
	if err != nil {
		t.Fatal(err)
	}
	if diskRec.Author.Name != "UID 610002" {
		t.Fatalf("active recording item.json changed to %q, want UID 610002", diskRec.Author.Name)
	}

	// Second call is idempotent and emits no event.
	repaired2, err := h.backend.RepairPlaceholderAuthorNames()
	if err != nil {
		t.Fatalf("RepairPlaceholderAuthorNames #2: %v", err)
	}
	if repaired2 != 0 || repairEvents.Load() != 1 {
		t.Fatalf("second repair = (%d, events=%d), want (0, 1)", repaired2, repairEvents.Load())
	}

	// Verify startup async hook runs cleanly on NewBackend with DisableBgWorkers=false.
	// Seed another placeholder live item, close harness backend, and reopen with bg workers enabled.
	startupDir := filepath.Join(h.backend.LibraryStore().CacheDir(), "bilibili", "610001", "lives", "61010-1794059000")
	if err := os.MkdirAll(startupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(startupDir, "part-001.mp4"), []byte("synth-live"), 0o600); err != nil {
		t.Fatal(err)
	}
	startupSaved, err := h.backend.LibraryStore().SaveLiveItem(startupDir, library.ItemMetadata{
		Version: 1, ID: "live:61010:1794059000", Site: "bilibili", Kind: "live", Status: "complete",
		Title: "启动修复录像", PubTs: 1794059000,
		Author: library.ItemAuthor{Mid: 610001, Name: "UID 610001", Face: ""},
		Media:  []library.MediaFile{{Path: "part-001.mp4", Role: "live_segment", Bytes: int64(len("synth-live"))}},
		Live:   &library.LiveRecordingInfo{RoomID: 61010, LiveSince: 1794059000, StartedAt: "2026-12-01T12:00:00Z"},
	})
	if err != nil {
		t.Fatalf("seed startup item: %v", err)
	}
	if err := h.backend.Close(); err != nil {
		t.Fatalf("close initial backend: %v", err)
	}

	reopened, err := NewBackend(Options{
		Locations: h.loc,
		Desktop:   NewMockDesktop(),
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:      h.biliSrv.URL,
				PassportBase: h.biliSrv.URL,
				WWWBase:      h.biliSrv.URL,
				SpaceBase:    h.biliSrv.URL,
				DynamicBase:  h.biliSrv.URL,
				LiveAPIBase:  h.biliSrv.URL,
				LiveWebBase:  h.biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatalf("reopen backend: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		meta, ok, gErr := reopened.LibraryStore().GetItemMetaOnly(startupSaved.ItemKey)
		if gErr == nil && ok && meta.Author.Name == "合成主账号" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	meta, _, _ := reopened.LibraryStore().GetItemMetaOnly(startupSaved.ItemKey)
	t.Fatalf("startup async repair did not fix %s in time; author=%q", startupSaved.ItemKey, meta.Author.Name)
}
