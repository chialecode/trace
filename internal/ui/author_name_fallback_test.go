package ui

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/live"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/subscription"
)

func TestUIAuthorDisplayFallbackAcrossViews(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	rawBackend := app.backend.(*service.Backend)
	if _, err := rawBackend.ImportCookie(context.Background(), "SESSDATA=synth_bili; bili_jct=csrf; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	app.Subscriptions = []subscription.Subscription{
		{
			ID:    "sub-group-1",
			Name:  "合成订阅分组",
			Mid:   710001,
			Uname: "合成大号",
			Face:  "https://i0.hdslb.com/bfs/face/synth_710001.jpg",
			Accounts: []subscription.AccountRef{
				{Site: "bilibili", UID: "710001", Name: "合成大号", Face: "https://i0.hdslb.com/bfs/face/synth_710001.jpg"},
				{Site: "bilibili", UID: "710002", Name: "合成小号", Face: "https://i0.hdslb.com/bfs/face/synth_710002.jpg"},
			},
		},
	}

	// 1. Home feed card: feed-only row with "UID 710002" resolves to exact account "合成小号", never group or sibling.
	feedOnlyCard := app.buildFeedPostCard(library.FeedEntry{
		FeedKey:    "bilibili:live:71020:1794060000",
		Site:       "bilibili",
		Kind:       "live",
		RawID:      "71020:1794060000",
		Mid:        710002,
		AuthorUID:  "710002",
		AuthorName: "UID 710002",
		Title:      "合成直播标题",
		PubTs:      1794060000,
	})
	if feedOnlyCard.AuthorName != "合成小号" || feedOnlyCard.AuthorFace != "https://i0.hdslb.com/bfs/face/synth_710002.jpg" {
		t.Fatalf("feed-only card author = (%q, %q), want (合成小号, synth_710002)", feedOnlyCard.AuthorName, feedOnlyCard.AuthorFace)
	}

	// 2. Home feed card with cached library item whose Author.Name is real (unsubscribed uid 710003) prefers libPtr.
	libDir := filepath.Join(rawBackend.LibraryStore().CacheDir(), "bilibili", "710003", "lives", "71030-1794061000")
	if err := os.MkdirAll(libDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libDir, "part-001.mp4"), []byte("synth"), 0o600); err != nil {
		t.Fatal(err)
	}
	savedLib, err := rawBackend.LibraryStore().SaveLiveItem(libDir, library.ItemMetadata{
		Version: 1, ID: "live:71030:1794061000", Site: "bilibili", Kind: "live", Status: "complete",
		Title: "库内已修复录像", PubTs: 1794061000,
		Author: library.ItemAuthor{Mid: 710003, Name: "合成库内主播", Face: "https://i0.hdslb.com/bfs/face/synth_710003.jpg"},
		Media:  []library.MediaFile{{Path: "part-001.mp4", Role: "live_segment", Bytes: 5}},
		Live:   &library.LiveRecordingInfo{RoomID: 71030, LiveSince: 1794061000, StartedAt: "2026-12-01T10:00:00Z"},
	})
	if err != nil {
		t.Fatalf("seed lib item: %v", err)
	}
	libCard := app.buildFeedPostCard(library.FeedEntry{
		FeedKey:    savedLib.ItemKey,
		ItemKey:    savedLib.ItemKey,
		Site:       "bilibili",
		Kind:       "live",
		RawID:      savedLib.RawID,
		Mid:        710003,
		AuthorUID:  "710003",
		AuthorName: "UID 710003",
		Title:      savedLib.Title,
		PubTs:      savedLib.PubTs,
		Cached:     true,
	})
	if libCard.AuthorName != "合成库内主播" || libCard.AuthorFace != "https://i0.hdslb.com/bfs/face/synth_710003.jpg" {
		t.Fatalf("cached card author = (%q, %q), want (合成库内主播, synth_710003)", libCard.AuthorName, libCard.AuthorFace)
	}

	// 3. Normal non-placeholder author name (e.g. co-author / collab) is never overwritten by subscription.
	collabCard := app.buildFeedPostCard(library.FeedEntry{
		FeedKey:    "bilibili:video:BV1synthCollab",
		Site:       "bilibili",
		Kind:       "video",
		RawID:      "BV1synthCollab",
		Mid:        710002,
		AuthorUID:  "710002",
		AuthorName: "真实合作昵称",
		Title:      "合作视频",
	})
	if collabCard.AuthorName != "真实合作昵称" {
		t.Fatalf("real author name overwritten: got %q, want 真实合作昵称", collabCard.AuthorName)
	}

	// 4. Unsubscribed unknown UID keeps "UID <mid>" rather than becoming blank.
	unknownCard := app.buildFeedPostCard(library.FeedEntry{
		FeedKey:    "bilibili:live:71999:1794062000",
		Site:       "bilibili",
		Kind:       "live",
		RawID:      "71999:1794062000",
		Mid:        719999,
		AuthorUID:  "719999",
		AuthorName: "UID 719999",
		Title:      "未订阅直播",
	})
	if unknownCard.AuthorName != "UID 719999" {
		t.Fatalf("unknown UID card author = %q, want UID 719999", unknownCard.AuthorName)
	}

	// 5. Library view detail + cachedDetailPost fallback for placeholder item.
	placeholderLibItem := library.ItemMetadata{
		ItemKey: "bilibili:live:71020:1794063000",
		Site:    "bilibili",
		Kind:    "live",
		RawID:   "71020:1794063000",
		Title:   "媒体库占位符录像",
		Status:  "complete",
		Author:  library.ItemAuthor{Mid: 710002, Name: "UID 710002"},
		Live:    &library.LiveRecordingInfo{RoomID: 71020, LiveSince: 1794063000, StartedAt: "2026-12-01T11:00:00Z"},
	}
	detailPost := app.cachedDetailPost(placeholderLibItem)
	if detailPost.AuthorName != "合成小号" {
		t.Fatalf("cachedDetailPost author = %q, want 合成小号", detailPost.AuthorName)
	}

	// 6. Tasks active live rows + live incidents view resolve placeholder room/item names via subscription.
	app.LiveRooms = []live.RoomState{
		{
			Site:      "bilibili",
			UID:       710002,
			RoomID:    71020,
			Uname:     "UID 710002",
			Title:     "正在录制直播",
			Recording: true,
		},
	}
	app.LibraryItems = []library.ItemMetadata{placeholderLibItem}
	activeRows := app.collectActiveLiveRows()
	if len(activeRows) != 1 || activeRows[0].Uname != "合成小号" || activeRows[0].Face != "https://i0.hdslb.com/bfs/face/synth_710002.jpg" {
		t.Fatalf("collectActiveLiveRows = %+v, want Uname=合成小号 Face=synth_710002", activeRows)
	}

	sessions := app.collectLiveSessions()
	if len(sessions) < 2 {
		t.Fatalf("collectLiveSessions len = %d, want >= 2", len(sessions))
	}
	for _, sess := range sessions {
		if sess.Mid == 710002 && sess.Uname != "合成小号" {
			t.Fatalf("collectLiveSessions session %s Uname = %q, want 合成小号", sess.Key, sess.Uname)
		}
	}
}
