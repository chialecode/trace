package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/storage"
)

// Stock Weibo single videos cached before media IDs were recorded pick up the
// ObjectID from their own video card link, and a pending conflict raised only
// because that identity was missing is dismissed, including one whose ID an
// interrupted earlier run already saved. Conflicts showing a newer remote edit
// (in either guard wording) or a different remote video, and media conflicts
// the guard did not raise, stay pending.
func TestStartupMediaIDBackfillDismissesConflictsExplainedByMissingID(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cacheDir := filepath.Join(tmp, "cache")
	loc := appdirs.Locations{
		AppName: "trace-test", Channel: "test", Mode: "test",
		DataDir: dataDir, DefaultCacheDir: cacheDir,
		CredentialsDir: filepath.Join(dataDir, "credentials"), LogsDir: filepath.Join(dataDir, "logs"),
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir); err != nil {
		t.Fatal(err)
	}
	seedSH, _ := json.Marshal(map[string]any{
		"version": 1,
		"markers": map[string]string{
			selfHealMarkerSwapV1:                      "2026-12-04T00:00:00Z",
			selfHealMarkerHashMismatchLocalModifiedV1: "2026-12-04T00:00:00Z",
		},
	})
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), seedSH)

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	mp4 := makeSelfHealMP4(t, 60)
	seed := func(rawID, objectID string, alreadyBackfilled bool) library.ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(cacheDir, "weibo", "2001", "posts", rawID)
		writeTestBytes(t, filepath.Join(itemDir, "video.mp4"), mp4)
		meta := library.ItemMetadata{
			Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:" + rawID, RawID: rawID,
			Status: "complete", Title: "旧清单视频", Text: "旧清单视频正文", Duration: 2, PubTs: 1700000200,
			Author:               library.ItemAuthor{Site: "weibo", UID: "2001", Name: "微博作者"},
			NeedsMediaIDBackfill: true,
			DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280, Bitrate: 500000},
			Media: []library.MediaFile{
				{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4)), SHA256: sha256HexSelfHealTest(mp4), Width: 720, Height: 1280},
			},
			Links: []library.ItemLink{{Label: "微博作者的微博视频", URL: "https://weibo.com/tv/show/" + objectID}},
		}
		if alreadyBackfilled {
			meta.NeedsMediaIDBackfill = false
			meta.DouyinVideo.MediaID = objectID
			meta.AssetIDs = []string{objectID}
		}
		saved, sErr := libStore.SaveItem(itemDir, meta)
		if sErr != nil {
			db.Close()
			t.Fatalf("SaveItem %s: %v", rawID, sErr)
		}
		return saved
	}
	unchanged := seed("595201", "1034:5952010000000001", false)
	edited := seed("595202", "1034:5952020000000002", false)
	otherVideo := seed("595203", "1034:5952030000000003", false)
	interrupted := seed("595204", "1034:5952040000000004", true)
	notGuard := seed("595205", "1034:5952050000000005", false)
	editedOldWording := seed("595206", "1034:5952060000000006", false)
	_ = db.Close()

	const guardSummary = "源站当前视频 1080p（旧清单缺少媒体标识，无法确认视频是否同源，已保护本地原文件）"
	conflict := func(meta library.ItemMetadata, objectID string, remoteEditCount int, remoteSummary string) cacheConflictRecord {
		return cacheConflictRecord{
			ID: makeConflictID(meta.ItemKey), ItemKey: meta.ItemKey, Site: "weibo", Kind: "dynamic",
			TargetID: meta.RawID, Title: meta.Title, DetectedAt: "2026-12-11T22:24:56Z", Origin: "full_cache",
			ReasonKind:        ConflictReasonMedia,
			LocalSummary:      "单段视频（视频，时长 2 秒）",
			RemoteSummary:     remoteSummary,
			RemoteFingerprint: download.WorkConflictFingerprint("weibo", "video", meta.RawID, []string{objectID}, remoteEditCount, 0, 2, meta.Text),
			State:             ConflictStatePending,
		}
	}
	conflictsDoc, _ := json.Marshal(cacheConflictsFile{
		Version: cacheConflictsSchemaVersion,
		Conflicts: []cacheConflictRecord{
			conflict(unchanged, "1034:5952010000000001", 0, guardSummary),
			conflict(edited, "1034:5952020000000002", 1, guardSummary),
			conflict(otherVideo, "1034:5952039999999999", 0, guardSummary),
			conflict(interrupted, "1034:5952040000000004", 0, guardSummary),
			conflict(notGuard, "1034:5952050000000005", 0, "源站当前视频 1080p（视频源文件已替换）"),
			// Guard wording used before 2026-12-10 quotes the remote edit count.
			conflict(editedOldWording, "1034:5952060000000006", 1, "旧清单缺少媒体标识且源站微博已编辑（第 1 次编辑），无法确认是否同源"),
		},
	})
	writeTestBytes(t, filepath.Join(dataDir, cacheConflictsFileName), conflictsDoc)

	backend, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer backend.Close()
	if err := backend.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	for _, want := range []struct {
		meta     library.ItemMetadata
		objectID string
	}{
		{unchanged, "1034:5952010000000001"},
		{edited, "1034:5952020000000002"},
		{otherVideo, "1034:5952030000000003"},
		{interrupted, "1034:5952040000000004"},
	} {
		got, ok, gErr := backend.lib.GetItem(want.meta.ItemKey)
		if gErr != nil || !ok || got.NeedsMediaIDBackfill || !slices.Equal(got.AssetIDs, []string{want.objectID}) {
			t.Fatalf("%s: expected ObjectID backfill, ok=%v err=%v assets=%v needs=%v", want.meta.ItemKey, ok, gErr, got.AssetIDs, got.NeedsMediaIDBackfill)
		}
	}

	remaining, err := backend.ListCacheConflicts()
	if err != nil {
		t.Fatal(err)
	}
	var remainingKeys []string
	for _, c := range remaining {
		remainingKeys = append(remainingKeys, c.ItemKey)
	}
	slices.Sort(remainingKeys)
	wantKeys := []string{edited.ItemKey, otherVideo.ItemKey, notGuard.ItemKey, editedOldWording.ItemKey}
	slices.Sort(wantKeys)
	if !slices.Equal(remainingKeys, wantKeys) {
		t.Fatalf("pending conflicts = %v, want %v (newer edit in both wordings, different video, not raised by the guard)", remainingKeys, wantKeys)
	}
	rec, ok := backend.selfHeal.marker(selfHealMarkerMediaIDOfflineBackfillV2)
	if !ok || rec.Stats["conflictsResolved"] != 2 {
		t.Fatalf("marker stats = %+v (ok=%v), want conflictsResolved=2", rec.Stats, ok)
	}
}
