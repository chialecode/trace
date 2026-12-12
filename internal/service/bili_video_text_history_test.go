package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/storage"
)

func TestBilibiliVideoQueueRecheckPreservesTextHistoryWithoutConflict(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	remoteTitle := "队列复查新标题 V2"
	remoteDesc := "队列复查完整新简介 V2：内容已更新"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"isLogin": true, "mid": 294001, "uname": "测试用户294",
					"wbi_img": map[string]any{
						"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
						"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
					},
				},
			})
		case "/x/web-interface/wbi/view":
			mu.Lock()
			title := remoteTitle
			desc := remoteDesc
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     "BV1Hist294Q01",
					"aid":      294901,
					"title":    title,
					"desc":     desc,
					"duration": 60,
					"pubdate":  1700000000,
					"owner":    map[string]any{"mid": 29402, "name": "UP294Q"},
					"pages": []map[string]any{
						{"cid": 2949011, "page": 1, "part": "P1", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					},
				},
			})
		case "/x/player/wbi/playurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{80},
					"dash": map[string]any{
						"video": []map[string]any{
							{"id": 80, "baseUrl": "https://upos-test.bilivideo.com/v80.m4s", "bandwidth": 2000000, "width": 1920, "height": 1080, "codecs": "avc1.640028", "codecid": 7},
						},
						"audio": []map[string]any{
							{"id": 30280, "baseUrl": "https://upos-test.bilivideo.com/a30280.m4s", "bandwidth": 192000, "codecs": "mp4a.40.2"},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := newDiffTestBackend(t, srv.URL)
	fixedNow := time.Date(2026, 12, 5, 14, 30, 0, 0, time.UTC)
	b.queue.clock = &fixedClock{t: fixedNow}
	if _, err := b.ImportCookie(context.Background(), "SESSDATA=synth_294; bili_jct=csrf_294; DedeUserID=294001", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	// Seed a complete at-ceiling Bilibili video (v4, old pubdate > 14d so Gate B normally skips).
	bvid := "BV1Hist294Q01"
	dir := filepath.Join(b.lib.CacheDir(), "bilibili", "29402", "videos", bvid)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mp4Data := []byte("synth-bili-mp4-data")
	dmData := []byte("<i></i>")
	coverData := []byte("synth-cover")
	if err := os.WriteFile(filepath.Join(dir, "P01.mp4"), mp4Data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "P01.danmaku.xml"), dmData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), coverData, 0o600); err != nil {
		t.Fatal(err)
	}
	curCfg := b.GetSettings()
	curCfg.Download.SaveCover = true
	curCfg.Download.SaveDanmaku = true
	curCfg.Download.SaveSubtitles = true
	curCfg.Download.IncludeAI = false
	curCfg.Download.PreferLosslessAudio = false
	curCfg.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curCfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	seeded, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version:              1,
		Site:                 "bilibili",
		Kind:                 "video",
		ID:                   "video:" + bvid,
		Status:               "complete",
		Title:                "原始投稿标题 V1",
		Desc:                 "原始完整投稿简介 V1：未编辑前",
		PubTs:                1700000000,
		Duration:             60,
		RemotePartCount:      1,
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		RecheckedAt:          fixedNow.Add(-24 * time.Hour).Format(time.RFC3339),
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 29402, UID: "29402", Name: "UP294Q"},
		ExpectedPages:        []int{1},
		Parts: []library.VideoPartRecord{{
			Page: 1, CID: 2949011, Title: "P1", Duration: 60, File: "P01.mp4",
			Danmaku: "P01.danmaku.xml", DanmakuState: "saved",
			SubtitleState: "saved", SubtitleIncludesAI: true, ChaptersChecked: true,
			Video:     library.PartVideoInfo{Quality: 80, QualityName: "1080P", Codecs: "avc1", Width: 1920, Height: 1080},
			Audio:     library.PartAudioInfo{Quality: 30280, Name: "192K", SavedAs: "P01.mp4"},
			Available: library.PartAvailableInfo{AcceptQuality: []int{80}, BestVideo: 80, BestAudio: 30280, Returned: []int{80}, ProbedAt: fixedNow.Add(-24 * time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Bytes: int64(len(coverData))},
			{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Data))},
			{Role: "danmaku", Path: "P01.danmaku.xml", Bytes: int64(len(dmData))},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}

	// 1. Gate A detects title/desc change even at ceiling and schedules paced probe.
	dec := b.inspectBilibiliCachedVideo(bilibili.UserVideoItem{
		BVID:        bvid,
		Title:       "队列复查新标题 V2",
		Description: "队列复查完整新简介 V2：内容已更新",
		DurationSec: 60,
	}, seeded, QueueOriginFullCache, 29402)
	if dec.action != inspectProbePaced || dec.enqueue == nil {
		t.Fatalf("expected Gate A to trigger inspectProbePaced on title/desc change, got %+v", dec)
	}

	enq, err := dec.enqueue(context.Background())
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo: %v", err)
	}
	if !enq.probedNoTask {
		var tkDetail any
		if len(enq.taskIDs) > 0 {
			tkDetail, _, _ = b.dl.GetTask(enq.taskIDs[0])
		}
		t.Fatalf("expected probedNoTask=true at ceiling, got %+v task=%+v seeded=%+v", enq, tkDetail, seeded)
	}
	if confs := mustListConflicts(t, b); len(confs) != 0 {
		t.Fatalf("expected 0 content conflicts on Bilibili video title/desc edit, got %+v", confs)
	}

	updated, ok, err := b.lib.GetItem(seeded.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem after probe: ok=%v err=%v", ok, err)
	}
	if updated.Title != "队列复查新标题 V2" || updated.Desc != "队列复查完整新简介 V2：内容已更新" {
		t.Fatalf("title/desc not updated by queue probe: %q / %q", updated.Title, updated.Desc)
	}
	if len(updated.TextHistory) != 1 ||
		updated.TextHistory[0].Title != "原始投稿标题 V1" ||
		updated.TextHistory[0].Desc != "原始完整投稿简介 V1：未编辑前" ||
		updated.TextHistory[0].ReplacedAt != fixedNow.Format(time.RFC3339) ||
		updated.TextHistory[0].Source != "queue_probe" {
		t.Fatalf("unexpected TextHistory after queue probe: %+v", updated.TextHistory)
	}

	// 2. Truncated prefix & empty/placeholder in list API must NOT trigger Gate A or enter TextHistory.
	decTrunc := b.inspectBilibiliCachedVideo(bilibili.UserVideoItem{
		BVID:        bvid,
		Title:       "队列复查新标题...",
		Description: "队列复查完整新简介 V2...",
		DurationSec: 60,
	}, updated, QueueOriginFullCache, 29402)
	if decTrunc.action != inspectSkipNoOp {
		t.Fatalf("expected Gate A to ignore truncated prefix list title/desc, got %+v", decTrunc)
	}
	mu.Lock()
	remoteTitle = ""
	remoteDesc = "队列复查完整新简介 V2..."
	mu.Unlock()
	if _, err := b.probeBilibiliCachedVideo(context.Background(), bilibili.UserVideoItem{BVID: bvid}, updated, QueueOriginFullCache, 29402); err != nil {
		t.Fatalf("probeBilibiliCachedVideo(trunc): %v", err)
	}
	afterTrunc, _, _ := b.lib.GetItem(seeded.ItemKey)
	if afterTrunc.Title != "队列复查新标题 V2" || afterTrunc.Desc != "队列复查完整新简介 V2：内容已更新" || len(afterTrunc.TextHistory) != 1 {
		t.Fatalf("truncated/empty remote mutated fuller text or TextHistory: title=%q desc=%q hist=%+v", afterTrunc.Title, afterTrunc.Desc, afterTrunc.TextHistory)
	}
}

func TestStartupStockSelfHealBiliVideoTextHistoryBackfill(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cacheDir := filepath.Join(tmp, "cache")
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

	// Pre-seed earlier self-heal markers so ONLY bili_video_text_history_backfill_v1 runs.
	seedSelfHeal := map[string]any{
		"version": 1,
		"markers": map[string]map[string]any{
			selfHealMarkerSwapV1:                      {"completedAt": "2026-12-04T00:00:00Z"},
			selfHealMarkerHashMismatchLocalModifiedV1: {"completedAt": "2026-12-04T00:00:00Z"},
			selfHealMarkerMediaIDOfflineBackfillV2:    {"completedAt": "2026-12-04T00:00:00Z"},
		},
	}
	seedSHBytes, _ := json.Marshal(seedSelfHeal)
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), seedSHBytes)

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
	mp4SHA := sha256HexSelfHealTest(mp4)

	seedBiliVideo := func(bvid, initialTitle, initialDesc, overwrittenTitle, overwrittenDesc string) library.ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(cacheDir, "bilibili", "29410", "videos", bvid)
		writeTestBytes(t, filepath.Join(itemDir, "P01.mp4"), mp4)
		baseMeta := library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "video:" + bvid, RawID: bvid,
			Status: "complete", Title: initialTitle, Desc: initialDesc, PubTs: 1700000100, Duration: 2,
			Author: library.ItemAuthor{Site: "bilibili", Mid: 29410, UID: "29410", Name: "UP294SelfHeal"},
			Parts:  []library.VideoPartRecord{{Page: 1, CID: 101, Title: "P1", Duration: 2, File: "P01.mp4"}},
			Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4)), SHA256: mp4SHA}},
		}
		saved, sErr := libStore.SaveItem(itemDir, baseMeta)
		if sErr != nil {
			db.Close()
			t.Fatalf("SaveItem initial %s: %v", bvid, sErr)
		}
		if overwrittenTitle != initialTitle || overwrittenDesc != initialDesc {
			// Second SaveItem overwrites item.json & library_items while upsertItemRowTx preserves original feed_items.title/summary!
			saved.Title = overwrittenTitle
			saved.Desc = overwrittenDesc
			saved, sErr = libStore.SaveItem(itemDir, saved)
			if sErr != nil {
				db.Close()
				t.Fatalf("SaveItem overwrite %s: %v", bvid, sErr)
			}
		}
		return saved
	}

	// 1. Overwritten title & desc where feed_items kept authentic original V1 title & summary.
	vFeed := seedBiliVideo("BV1HealFeed01", "原始首版标题", "原始首版详细简介", "覆盖后的新标题", "覆盖后的新简介")

	// 2. feed_items was also overwritten (simulating UpsertFeedEntry), while history.json retains earlier title.
	vHist := seedBiliVideo("BV1HealHist02", "历史页旧标题", "相同未改简介", "当前新标题", "相同未改简介")
	if err := libStore.UpsertFeedEntry(library.FeedEntry{
		Site: "bilibili", Kind: "video", RawID: "BV1HealHist02", Mid: 29410, AuthorName: "UP294SelfHeal",
		Title: "当前新标题", Summary: "相同未改简介", PubTs: 1700000100,
	}); err != nil {
		db.Close()
		t.Fatal(err)
	}

	// 3. Both feed_items and history.json hold the SAME old title -> must deduplicate to 1 revision.
	vDedup := seedBiliVideo("BV1HealDedp03", "重复来源旧标题", "重复来源旧简介", "最新当前标题", "最新当前简介")

	// 4. feed_items holds ONLY a truncated prefix summary & placeholder "-" -> must NOT enter TextHistory.
	vTrunc := seedBiliVideo("BV1HealTrunc4", "完整未改标题", "这是很长的完整简介前段...", "完整未改标题", "这是很长的完整简介前段，包含后面完整内容")

	// 5. feed_items & history match current -> untouched, zero fabricated history.
	vSame := seedBiliVideo("BV1HealSame05", "未变化标题", "未变化简介", "未变化标题", "未变化简介")

	// 6. Unchanged video whose desc contains public https:// URL + trailing prose -> zero fabricated history.
	vSameURL := seedBiliVideo(
		"BV1HealURL006",
		"未变化带外链标题",
		"项目源码：https://github.com/example/repo\n感谢观看",
		"未变化带外链标题",
		"项目源码：https://github.com/example/repo\n感谢观看",
	)

	// 7. Unchanged video whose desc has < 4 chars before public URL -> zero fabricated history.
	vSameShortURL := seedBiliVideo(
		"BV1HealURL007",
		"未变化短前缀外链标题",
		"见 https://example.com",
		"未变化短前缀外链标题",
		"见 https://example.com",
	)

	_ = db.Close()

	// Seed history.json with authentic titles for BV1HealHist02 (distinct), BV1HealDedp03 (same as feed), and BV1HealSame05 (same as current).
	histStore, _, err := storage.OpenHistory(filepath.Join(dataDir, "history.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, he := range []storage.HistoryEntry{
		{Site: "bilibili", Kind: "video", ID: "BV1HealHist02", Title: "历史页旧标题", Subtitle: "UP294SelfHeal", VisitedAt: "2026-12-01T00:00:00Z"},
		{Site: "bilibili", Kind: "video", ID: "BV1HealDedp03", Title: "重复来源旧标题", Subtitle: "UP294SelfHeal", VisitedAt: "2026-12-01T00:00:00Z"},
		{Site: "bilibili", Kind: "video", ID: "BV1HealSame05", Title: "未变化标题", Subtitle: "UP294SelfHeal", VisitedAt: "2026-12-01T00:00:00Z"},
	} {
		if err := histStore.Record(he); err != nil {
			t.Fatal(err)
		}
	}

	// Boot startup #1 (strictly offline, 0 network requests; no BilibiliBaseURL/client requests allowed).
	clock := &fixedClock{t: time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)}
	b1, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend startup #1: %v", err)
	}
	if err := b1.WaitBackgroundSelfHeal(context.Background()); err != nil {
		_ = b1.Close()
		t.Fatalf("WaitBackgroundSelfHeal startup #1: %v", err)
	}

	// Verify marker recorded in self-heal.json with accurate counts and zero leaks.
	rawSH, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		_ = b1.Close()
		t.Fatalf("read self-heal.json: %v", err)
	}
	var shDoc selfHealFile
	if err := json.Unmarshal(rawSH, &shDoc); err != nil {
		_ = b1.Close()
		t.Fatalf("unmarshal self-heal.json: %v", err)
	}
	rec, ok := shDoc.Markers[selfHealMarkerBiliVideoTextHistoryBackfillV1]
	if !ok {
		_ = b1.Close()
		t.Fatalf("missing marker %q in self-heal.json:\n%s", selfHealMarkerBiliVideoTextHistoryBackfillV1, string(rawSH))
	}
	if rec.Stats["backfilled"] != 3 || rec.Stats["fromFeed"] != 2 || rec.Stats["fromHistory"] != 1 {
		_ = b1.Close()
		t.Fatalf("unexpected self-heal stats: %+v", rec.Stats)
	}
	if strings.Contains(string(rawSH), tmp) || strings.Contains(string(rawSH), "BV1Heal") {
		_ = b1.Close()
		t.Fatalf("self-heal.json leaked path or BVID:\n%s", string(rawSH))
	}

	// Check each video item.
	gotFeed, _, _ := b1.lib.GetItem(vFeed.ItemKey)
	if gotFeed.Title != "覆盖后的新标题" || gotFeed.Desc != "覆盖后的新简介" || len(gotFeed.TextHistory) != 1 {
		_ = b1.Close()
		t.Fatalf("vFeed unexpected state: title=%q desc=%q hist=%+v", gotFeed.Title, gotFeed.Desc, gotFeed.TextHistory)
	}
	if gotFeed.TextHistory[0].Title != "原始首版标题" || gotFeed.TextHistory[0].Desc != "原始首版详细简介" || gotFeed.TextHistory[0].Source != "self_heal_feed" {
		_ = b1.Close()
		t.Fatalf("vFeed TextHistory[0] mismatch: %+v", gotFeed.TextHistory[0])
	}

	gotHist, _, _ := b1.lib.GetItem(vHist.ItemKey)
	if gotHist.Title != "当前新标题" || len(gotHist.TextHistory) != 1 ||
		gotHist.TextHistory[0].Title != "历史页旧标题" ||
		gotHist.TextHistory[0].Desc != "" ||
		gotHist.TextHistory[0].Source != "self_heal_history" {
		_ = b1.Close()
		t.Fatalf("vHist TextHistory mismatch (must not fabricate desc from author Subtitle): %+v", gotHist.TextHistory)
	}

	gotDedup, _, _ := b1.lib.GetItem(vDedup.ItemKey)
	if len(gotDedup.TextHistory) != 1 || gotDedup.TextHistory[0].Title != "重复来源旧标题" || gotDedup.TextHistory[0].Desc != "重复来源旧简介" {
		_ = b1.Close()
		t.Fatalf("vDedup expected 1 deduped revision, got %+v", gotDedup.TextHistory)
	}

	gotTrunc, _, _ := b1.lib.GetItem(vTrunc.ItemKey)
	if len(gotTrunc.TextHistory) != 0 {
		_ = b1.Close()
		t.Fatalf("vTrunc truncated prefix must NOT enter TextHistory, got %+v", gotTrunc.TextHistory)
	}

	gotSame, _, _ := b1.lib.GetItem(vSame.ItemKey)
	if len(gotSame.TextHistory) != 0 {
		_ = b1.Close()
		t.Fatalf("vSame must NOT fabricate history, got %+v", gotSame.TextHistory)
	}

	gotSameURL, _, _ := b1.lib.GetItem(vSameURL.ItemKey)
	if len(gotSameURL.TextHistory) != 0 {
		_ = b1.Close()
		t.Fatalf("vSameURL (unchanged desc with public URL + trailing prose) must NOT fabricate history, got %+v", gotSameURL.TextHistory)
	}

	gotSameShortURL, _, _ := b1.lib.GetItem(vSameShortURL.ItemKey)
	if len(gotSameShortURL.TextHistory) != 0 {
		_ = b1.Close()
		t.Fatalf("vSameShortURL (unchanged desc with <4 chars before URL) must NOT fabricate history, got %+v", gotSameShortURL.TextHistory)
	}

	// Verify media files untouched on disk.
	for _, dir := range []string{vFeed.ItemDir, vHist.ItemDir, vDedup.ItemDir, vTrunc.ItemDir, vSame.ItemDir, vSameURL.ItemDir, vSameShortURL.ItemDir} {
		if _, statErr := os.Stat(filepath.Join(dir, "P01.mp4")); statErr != nil {
			_ = b1.Close()
			t.Fatalf("media file missing in %s: %v", dir, statErr)
		}
	}

	// Mutate feed_items for vSame before startup #2 to prove the one-time marker prevents repeat execution.
	if err := b1.lib.UpsertFeedEntry(library.FeedEntry{
		Site: "bilibili", Kind: "video", RawID: "BV1HealSame05", Mid: 29410, AuthorName: "UP294SelfHeal",
		Title: "重启后才出现的测试标题", Summary: "重启后才出现的测试简介", PubTs: 1700000100,
	}); err != nil {
		_ = b1.Close()
		t.Fatal(err)
	}
	if err := b1.Close(); err != nil {
		t.Fatal(err)
	}

	// Startup #2: marker already exists -> vSame MUST stay untouched (idempotent one-time self-heal).
	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: clock.t.Add(time.Hour)},
	})
	if err != nil {
		t.Fatalf("NewBackend startup #2: %v", err)
	}
	defer func() { _ = b2.Close() }()
	if err := b2.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal startup #2: %v", err)
	}

	gotSame2, _, _ := b2.lib.GetItem(vSame.ItemKey)
	if len(gotSame2.TextHistory) != 0 {
		t.Fatalf("startup #2 re-ran one-time backfill despite marker: %+v", gotSame2.TextHistory)
	}
}
